package session

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
	"github.com/zenstats/zenstats/internal/store/clickhouse/repository"
)

func TestSessionBufferAdmitsAndFlushesCancellationPairsTogether(t *testing.T) {
	m := ingestion.NewMonitor()
	wb := NewWriteBuffer(context.Background(), 2, time.Hour)
	wb.monitor = m
	wb.maxBufferSize = 3
	for i := 0; i < cap(wb.flushSem); i++ {
		wb.flushSem <- struct{}{}
	}
	if err := wb.Add(&models.Sessions{Sign: 1}); err != nil {
		t.Fatal(err)
	}
	if err := wb.AddMany(&models.Sessions{Sign: -1}, &models.Sessions{Sign: 1}); err != nil {
		t.Fatal(err)
	}
	if err := wb.AddMany(&models.Sessions{Sign: -1}, &models.Sessions{Sign: 1}); err == nil {
		t.Fatal("full buffer accepted a pair")
	}
	if len(wb.buffer) != 3 {
		t.Fatal("partial pair admitted")
	}
	wb.Start()
	wb.Shutdown()
	if err := wb.Add(&models.Sessions{Sign: 1}); err == nil {
		t.Fatal("closed buffer accepted a row")
	}
	w := m.Snapshot().Writers["sessions"]
	if w.FailedRows != 3 || w.FailedBatches != 1 || w.QueuedRows != 0 || w.InflightRows != 0 {
		t.Fatalf("cancellation pair split across batches or incorrect row accounting: %+v", w)
	}
}

// TestMain absorbs the ClickHouse connection panic that fires on the first
// repository initialisation attempt. After this, GetSessionsRepository() returns
// nil safely and writeBatch returns "not initialized" errors instead of panicking.
func TestMain(m *testing.M) {
	func() {
		defer func() { recover() }()
		_ = repository.GetSessionsRepository()
	}()
	os.Exit(m.Run())
}

// TestSessionWriteBufferWriteBatchReturnsErrorForNilRepo verifies the nil-repository
// guard: writeBatch returns an error rather than panicking.
func TestSessionWriteBufferWriteBatchReturnsErrorForNilRepo(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 10, time.Minute)
	err := wb.writeBatch([]*models.Sessions{{Sign: 1}}, "test-token")
	if err == nil {
		t.Fatal("expected error when sessions repository is not initialized, got nil")
	}
}

// TestSessionWriteBufferShutdownDrainsAndCompletes verifies that Shutdown flushes
// remaining sessions and returns without deadlocking.
func TestSessionWriteBufferShutdownDrainsAndCompletes(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 100, time.Minute)
	wb.Start()

	for i := 0; i < 5; i++ {
		wb.Add(&models.Sessions{Sign: 1, UserId: uint64(i)})
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		wb.Shutdown()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown timed out — possible deadlock")
	}

	wb.mu.Lock()
	remaining := len(wb.buffer)
	wb.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected empty buffer after Shutdown, got %d items", remaining)
	}
}

// TestSessionWriteBufferAddBelowBatchSizeDoesNotFlush verifies that adding fewer
// items than the batch threshold does not trigger an early flush.
func TestSessionWriteBufferAddBelowBatchSizeDoesNotFlush(t *testing.T) {
	const batchSize = 10
	wb := NewWriteBuffer(context.Background(), batchSize, time.Minute)
	wb.Start()

	for i := 0; i < batchSize-1; i++ {
		wb.Add(&models.Sessions{Sign: 1})
	}

	time.Sleep(20 * time.Millisecond)

	wb.mu.Lock()
	buffered := len(wb.buffer)
	wb.mu.Unlock()

	if buffered != batchSize-1 {
		t.Fatalf("expected %d items still buffered (no premature flush), got %d", batchSize-1, buffered)
	}

	wb.Shutdown()
}

// TestSessionWriteBufferSizeTriggerDrainsBuffer verifies that reaching the batch
// threshold spawns a flush that drains the buffer.
func TestSessionWriteBufferSizeTriggerDrainsBuffer(t *testing.T) {
	const batchSize = 4
	wb := NewWriteBuffer(context.Background(), batchSize, time.Minute)
	wb.Start()

	for i := 0; i < batchSize; i++ {
		wb.Add(&models.Sessions{Sign: 1})
	}

	wb.Shutdown()

	wb.mu.Lock()
	remaining := len(wb.buffer)
	wb.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected empty buffer after size-triggered flush + shutdown, got %d", remaining)
	}
}

func TestPendingCompactionAndInflight(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 100, time.Minute)
	now := time.Now()
	row := func(v uint64, sign int8) *models.Sessions {
		return &models.Sessions{SiteId: 1, UserId: 9, SessionId: 8, Sign: sign, Version: v, Timestamp: now, Start: now}
	}
	if err := wb.Add(row(1, 1)); err != nil {
		t.Fatal(err)
	}
	if err := wb.AddMany(row(1, -1), row(2, 1)); err != nil {
		t.Fatal(err)
	}
	if len(wb.buffer) != 1 || wb.buffer[0].Version != 2 || wb.FindPendingAt(9, 2, now) != nil {
		t.Fatal("bad initial compaction or site isolation")
	}
	batch := wb.buffer
	wb.head++
	wb.buffer = nil
	if got := wb.FindPendingAt(9, 1, now); got == nil || got.Version != 2 {
		t.Fatal("missing inflight state")
	}
	for v := uint64(2); v < 5; v++ {
		if err := wb.AddMany(row(v, -1), row(v+1, 1)); err != nil {
			t.Fatal(err)
		}
	}
	wb.forgetBatch(batch)
	if len(wb.buffer) != 2 || wb.buffer[0].Sign != -1 || wb.buffer[0].Version != 2 || wb.buffer[1].Version != 5 || batch[0].Version != 2 {
		t.Fatal("lost cancellation or changed inflight state")
	}
	if got := wb.FindPendingAt(9, 1, now); got == nil || got.Version != 5 {
		t.Fatal("newer state removed")
	}
	wb.forgetBatch(wb.buffer)
	if len(wb.pending) != 0 {
		t.Fatal("index leaked")
	}
}

func BenchmarkPendingMiss(b *testing.B) {
	wb := NewWriteBuffer(context.Background(), 10000, time.Minute)
	for i := range 5000 {
		wb.Add(&models.Sessions{Sign: 1, UserId: uint64(i)})
	}
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		wb.FindPendingAt(9000, 1, now)
	}
}
