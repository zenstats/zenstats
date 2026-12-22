package session

import (
	"context"
	"crypto/rand"
	"fmt"
	"github.com/zenstats/zenstats/config"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zenstats/zenstats/internal/ingestion"

	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
	"github.com/zenstats/zenstats/internal/store/clickhouse/repository"
)

type visitorKey struct{ site, user uint64 }
type pendingState struct {
	row *models.Sessions
	pos uint64
}

type WriteBuffer struct {
	spool         *repository.Spool[models.Sessions]
	started       bool
	mu            sync.Mutex
	wg            sync.WaitGroup
	batchSize     int
	flushInterval time.Duration
	closed        int32 // atomic; Shutdown 置 1，阻止新的 flush goroutine 在 wg.Wait 后再 wg.Add

	buffer []*models.Sessions
	// Positions before head are in flight: visible to readers, never mutable.
	head     uint64
	pending  map[visitorKey]map[uint64]pendingState
	flushSem chan struct{} // 限制并发 flush goroutine 数量，防止下游阻塞时无界堆积

	shutdownChan chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc

	batchPool     sync.Pool
	monitor       *ingestion.Monitor
	maxBufferSize int
}

// maxConcurrentFlushes 限制同时进行的 flush goroutine 数量。
const maxConcurrentFlushes = 8

func NewWriteBuffer(ctx context.Context, batchSize int, flushInterval time.Duration) *WriteBuffer {
	batchSize = max(batchSize, 1)
	ctx, cancel := context.WithCancel(ctx)

	wb := &WriteBuffer{
		monitor:       ingestion.Default,
		maxBufferSize: max(50000, batchSize*50),
		batchSize:     batchSize,
		flushInterval: flushInterval,
		flushSem:      make(chan struct{}, maxConcurrentFlushes),
		buffer:        make([]*models.Sessions, 0, batchSize),
		pending:       make(map[visitorKey]map[uint64]pendingState),
		shutdownChan:  make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
	}
	wb.batchPool.New = func() any {
		s := make([]*models.Sessions, 0, wb.batchSize)
		return &s
	}

	return wb
}

func (wb *WriteBuffer) Add(session *models.Sessions) error {
	return wb.AddMany(session)
}

// AddMany admits the old/new session pair together, before cache mutation.
func (wb *WriteBuffer) AddMany(sessions ...*models.Sessions) error {
	// Shutdown 后拒绝新 session，避免 wg.Add 与 wg.Wait 竞态导致 panic
	if atomic.LoadInt32(&wb.closed) == 1 {
		wb.monitor.Unretained("sessions", len(sessions), false)
		return fmt.Errorf("session buffer closed")
	}

	wb.mu.Lock()
	defer wb.mu.Unlock()
	if atomic.LoadInt32(&wb.closed) == 1 {
		wb.monitor.Unretained("sessions", len(sessions), false)
		return fmt.Errorf("session buffer closed")
	}
	// (+v, -v, +v2) within the unsent queue is equivalent to (+v2).
	// If +v is already in flight we must retain both -v and +v2.
	if len(sessions) == 2 {
		old, next := sessions[0], sessions[1]
		key := visitorKey{old.SiteId, old.UserId}
		states := wb.pending[key]
		prev, ok := states[old.SessionId]
		if ok && prev.pos >= wb.head && old.Sign == -1 && next.Sign == 1 &&
			next.SiteId == old.SiteId && next.UserId == old.UserId && next.SessionId == old.SessionId &&
			prev.row.Version == old.Version && next.Version > old.Version &&
			prev.row.Start.Equal(old.Start) && next.Start.Equal(old.Start) {
			wb.buffer[prev.pos-wb.head] = next
			states[old.SessionId] = pendingState{next, prev.pos}
			wb.monitor.Count("session_updates_coalesced", 1)
			return nil
		}
	}
	if len(wb.buffer)+len(sessions) > wb.maxBufferSize {
		wb.monitor.Unretained("sessions", len(sessions), false)
		return fmt.Errorf("session buffer full")
	}
	for i, row := range sessions {
		if row.Sign != 1 {
			continue
		}
		key := visitorKey{row.SiteId, row.UserId}
		if wb.pending[key] == nil {
			wb.pending[key] = make(map[uint64]pendingState)
		}
		if prev, ok := wb.pending[key][row.SessionId]; !ok || prev.row.Version < row.Version {
			wb.pending[key][row.SessionId] = pendingState{row, wb.head + uint64(len(wb.buffer)+i)}
		}
	}
	wb.buffer = append(wb.buffer, sessions...)
	wb.monitor.QueueRows("sessions", len(sessions))
	shouldFlush := len(wb.buffer) >= wb.batchSize
	if shouldFlush && wb.started {
		// 独立 goroutine 写入，不阻塞调用方（session manager 的 balancer worker）；
		// 并发数受 flushSem 限制，达到上限则跳过，交由 flushWorker 定时器兜底。
		select {
		case wb.flushSem <- struct{}{}:
			wb.wg.Add(1)
			go func() {
				defer wb.wg.Done()
				defer func() { <-wb.flushSem }()
				wb.flushAndWrite()
			}()
		default:
		}
	}
	return nil
}

// flushAndWrite 从 buffer 取出数据并直接写入 ClickHouse，无需 channel 中转。
// 并发调用安全：每次取有限批次，并保留相邻的会话抵消/新状态行。
func (wb *WriteBuffer) flushAndWrite() {
	wb.mu.Lock()
	if len(wb.buffer) == 0 {
		wb.mu.Unlock()
		return
	}
	batch := wb.batchPool.Get().(*[]*models.Sessions)
	n := min(len(wb.buffer), wb.batchSize)
	// Keep adjacent cancellation/state rows in one batch.
	if n < len(wb.buffer) && n > 0 && wb.buffer[n-1].Sign == -1 {
		n++
	}
	*batch = append(*batch, wb.buffer[:n]...)
	copy(wb.buffer, wb.buffer[n:])
	clear(wb.buffer[len(wb.buffer)-n:])
	wb.buffer = wb.buffer[:len(wb.buffer)-n]
	wb.head += uint64(n)
	wb.monitor.StartWrite("sessions", n)
	healthy, rejected, reason := wb.partition(*batch)
	wb.mu.Unlock()

	if len(healthy) > 0 {
		wb.flushGroup(healthy, nil)
	}
	if len(rejected) > 0 {
		wb.flushGroup(rejected, reason)
	}

	wb.mu.Lock()
	wb.forgetBatch(*batch)
	wb.mu.Unlock()
	clear(*batch)
	*batch = (*batch)[:0]
	wb.batchPool.Put(batch)
}

// Called in dequeue order before allocating any token. Never split a
// cancellation from its replacement or repartition an attempted batch.
func (wb *WriteBuffer) partition(rows []*models.Sessions) (healthy, rejected []*models.Sessions, reason error) {
	for i := 0; i < len(rows); {
		end := i + 1
		if rows[i].Sign == -1 && end < len(rows) && rows[end].Sign == 1 {
			end++
		}
		group := rows[i:end]
		if err := wb.spool.CheckBatch(group); err != nil {
			if reason == nil {
				healthy = make([]*models.Sessions, i, len(rows))
				copy(healthy, rows[:i])
				reason = err
			}
			rejected = append(rejected, group...)
		} else if reason != nil {
			healthy = append(healthy, group...)
		}
		i = end
	}
	if reason == nil {
		healthy = rows
	}
	return
}

func (wb *WriteBuffer) flushGroup(rows []*models.Sessions, err error) {
	started := time.Now()
	token := rand.Text()
	rejected := err != nil
	if !rejected {
		err = wb.writeBatch(rows, token)
	}
	n := len(rows)
	if err != nil {
		f := ingestion.FailedWrite{Started: started, Preflight: rejected}
		if saveErr := wb.spool.RetainFailure(token, rows, f); saveErr != nil {
			wb.monitor.FinishFailed("sessions", n, f, nil)
		}
	} else {
		wb.monitor.FinishWrite("sessions", n, time.Since(started), nil)
	}
}

// Called under mu. A newer version may already be queued or in flight.
func (wb *WriteBuffer) forgetBatch(batch []*models.Sessions) {
	for _, row := range batch {
		if row.Sign != 1 {
			continue
		}
		key := visitorKey{row.SiteId, row.UserId}
		states := wb.pending[key]
		if states[row.SessionId].row == row {
			delete(states, row.SessionId)
			if len(states) == 0 {
				delete(wb.pending, key)
			}
		}
	}
}

// FindPendingAt returns immutable state, including batches being flushed.
func (wb *WriteBuffer) FindPendingAt(userID, siteID uint64, timestamp time.Time) *models.Sessions {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	var best *models.Sessions
	for _, state := range wb.pending[visitorKey{siteID, userID}] {
		s := state.row
		if sessionContainsEvent(s, timestamp) && (best == nil || s.Start.After(best.Start) || (s.Start.Equal(best.Start) && s.Version > best.Version)) {
			best = s
		}
	}
	return best
}

func (wb *WriteBuffer) Start() {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if wb.started || atomic.LoadInt32(&wb.closed) != 0 {
		return
	}
	wb.started = true
	// OpenMonitoredSpool reports initialization failure through the monitor.
	wb.spool, _ = repository.OpenMonitoredSpool[models.Sessions](config.Conf.DataPath, "sessions", config.Conf.SpoolMaxBytes/2, wb.monitor)
	if wb.spool == nil {
		// Keep version protection even without writable recovery storage.
		wb.spool = new(repository.Spool[models.Sessions])
	} else {
		wb.wg.Add(1)
		go func() {
			defer wb.wg.Done()
			wb.spool.Run(wb.ctx, wb.shutdownChan, func(ctx context.Context, rows []*models.Sessions) error {
				repo := repository.GetSessionsRepository()
				if repo == nil {
					return fmt.Errorf("sessions repository not initialized")
				}
				return repo.BatchInsert(ctx, rows)
			})
		}()
	}
	wb.wg.Add(1)
	go wb.flushWorker()
}

func (wb *WriteBuffer) flushWorker() {
	defer wb.wg.Done()

	ticker := time.NewTicker(wb.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			wb.monitor.CheckSpoolAlerts("sessions")
			wb.drain()

		case <-wb.shutdownChan:
			wb.drain()
			return

		case <-wb.ctx.Done():
			wb.drain()
			return
		}
	}
}

func (wb *WriteBuffer) drain() {
	for {
		wb.mu.Lock()
		empty := len(wb.buffer) == 0
		wb.mu.Unlock()
		if empty {
			return
		}
		wb.flushAndWrite()
	}
}

func (wb *WriteBuffer) writeBatch(batch []*models.Sessions, token string) error {
	repo := repository.GetSessionsRepository()
	if repo == nil {
		return fmt.Errorf("sessions repository not initialized")
	}

	retries := 3
	var err error

	// 一次批次生成一个去重 token，所有重试复用它，避免重试重复插入 ±1 会话行破坏 collapse 计数。
	insertCtx := repository.WithBatchToken(wb.ctx, token)

	for i := range retries {
		attemptCtx, cancel := context.WithTimeout(insertCtx, 5*time.Second)
		err = repo.BatchInsert(attemptCtx, batch)
		cancel()
		wb.monitor.WriteAttempt("sessions", i > 0, err != nil)
		if err == nil {
			return nil
		}

		if i == retries-1 {
			break
		}
		select {
		case <-time.After(time.Second * time.Duration(i+1)):
		case <-wb.ctx.Done():
			return wb.ctx.Err()
		}
	}
	return err
}

func (wb *WriteBuffer) Shutdown() {
	// 先置 closed，确保 wg.Wait 之后不再有新的 flush goroutine 调用 wg.Add
	wb.mu.Lock()
	if atomic.SwapInt32(&wb.closed, 1) == 0 {
		close(wb.shutdownChan)
	}
	wb.mu.Unlock()
	wb.wg.Wait()
	wb.cancel()
}
