package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zenstats/zenstats/internal/ingestion"
)

type spoolEntry struct {
	isolated   bool
	name       string
	size       int64
	confirmed  bool
	rows       int
	unreadable bool
}

// Spool is a per-table failed-batch queue. One API process owns its data directory.
// The file name carries the original token; replays never change batch boundaries.
type Spool[T any] struct {
	mu           sync.Mutex
	dir, table   string
	limit, used  int64
	retained     int64
	files        []spoolEntry
	firstPending int
	guard        sessionGuard
	monitor      *ingestion.Monitor
	stock        ingestion.SpoolStock
}

func OpenSpool[T any](root, table string, limit int64) (*Spool[T], error) {
	return OpenMonitoredSpool[T](root, table, limit, ingestion.Default)
}

func OpenMonitoredSpool[T any](root, table string, limit int64, m *ingestion.Monitor) (*Spool[T], error) {
	if limit <= 0 {
		m.InitSpool(table, "disabled", ingestion.SpoolStock{})
		return nil, nil
	}
	s := &Spool[T]{dir: filepath.Join(root, "failed-batches", table), table: table, limit: limit, monitor: m}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		m.InitSpool(table, "unavailable", ingestion.SpoolStock{})
		return nil, err
	}
	if err := s.scan(); err != nil {
		m.InitSpool(table, "unavailable", ingestion.SpoolStock{})
		return nil, err
	}
	slices.SortFunc(s.files, func(a, b spoolEntry) int { return strings.Compare(a.name, b.name) })
	m.InitSpool(table, "enabled", s.stock, s.usage())
	return s, nil
}

// Called under the queue lock or during startup. The cursor advances past
// housekeeping entries once, never during an admin snapshot.
func (s *Spool[T]) usage() ingestion.SpoolUsage {
	u := ingestion.SpoolUsage{LimitBytes: s.limit, UsedBytes: s.used + min(s.retained, math.MaxInt64-s.used)}
	u.QueueFull = len(s.files) >= maxQueuedFiles
	for s.firstPending < len(s.files) {
		entry := s.files[s.firstPending]
		if !entry.confirmed && !entry.isolated {
			stamp, _, _ := strings.Cut(entry.name, "-")
			if ns, err := strconv.ParseInt(stamp, 10, 64); err == nil {
				u.Oldest = time.Unix(0, ns)
			}
			break
		}
		s.firstPending++
	}
	return u
}

func (s *Spool[T]) inventory(entry spoolEntry, isolated bool, delta int) {
	if isolated {
		s.stock.IsolatedBatches += delta
		s.stock.IsolatedRows += entry.rows * delta
		if entry.unreadable {
			s.stock.UnreadableIsolatedBatches += delta
		}
	} else {
		s.stock.PendingBatches += delta
		s.stock.PendingRows += entry.rows * delta
		if entry.unreadable {
			s.stock.UnreadablePendingBatches += delta
		}
	}
}

const maxQueuedFiles = 65536

// Walk in pages: a long-lived isolation directory need not fit in memory.
func walkSpool(dir string, visit func(os.FileInfo) error) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if err := visit(info); err != nil {
				return err
			}
		}
	}
}

func spoolToken(name string) (string, bool) {
	stamp, token, ok := strings.Cut(strings.TrimSuffix(name, ".json"), "-")
	_, err := strconv.ParseUint(stamp, 10, 63)
	return token, ok && err == nil && validSpoolToken(token)
}

func validSpoolToken(token string) bool {
	return filepath.IsLocal(token) && filepath.Base(token) == token && token != "."
}

func (s *Spool[T]) Save(token string, rows []*T) error {
	// A dependency may reach disk before its predecessor, or be the only
	// file that fits. Persist the decision in the same rename as the data.
	reason := s.CheckBatch(rows)
	return s.save(token, rows, errors.Is(reason, errDependency) || errors.Is(reason, errGuardFull), nil)
}

// SaveRejected stores a preflight rejection, never a retry candidate.
func (s *Spool[T]) SaveRejected(token string, rows []*T) error {
	return s.save(token, rows, true, nil)
}

// SaveAttempted retains an uncertain send unchanged, even if the live
// dependency index reached its limit while the request was in flight.
func (s *Spool[T]) SaveAttempted(token string, rows []*T) error {
	return s.save(token, rows, false, nil)
}

// RetainFailure publishes inventory and finishes the in-flight batch before
// making the file available to the consumer. The caller handles save errors.
func (s *Spool[T]) RetainFailure(token string, rows []*T, f ingestion.FailedWrite) error {
	return s.save(token, rows, f.Preflight, &f)
}

func (s *Spool[T]) save(token string, rows []*T, blocked bool, failure *ingestion.FailedWrite) error {
	if s == nil || s.dir == "" {
		return errors.New("spool unavailable")
	}
	if !validSpoolToken(token) {
		return errors.New("invalid batch token")
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	usage := s.usage()
	if int64(len(data)) > s.limit-usage.UsedBytes {
		s.monitor.CapacityRejected(s.table)
		return errors.New("spool full")
	}
	if !blocked && usage.QueueFull {
		return errors.New("spool full")
	}
	f, err := os.CreateTemp(s.dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	name := fmt.Sprintf("%019d-%s.json", time.Now().UnixNano(), token)
	if blocked {
		name += ".blocked"
	}
	if err = os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	entry := spoolEntry{name: name, size: int64(len(data)), rows: len(rows)}
	for _, row := range rows {
		if row == nil {
			entry.rows--
			entry.unreadable = true
		}
	}
	if entry.size > maxIndexFile {
		entry.rows = 0
		entry.unreadable = true
	}
	s.inventory(entry, blocked, 1)
	if blocked {
		s.retained += int64(len(data))
	} else {
		s.used += int64(len(data))
		s.files = append(s.files, entry)
	}
	if failure != nil {
		s.monitor.FinishFailed(s.table, len(rows), *failure, &s.stock, s.usage())
	} else {
		s.monitor.UpdateSpool(s.table, s.stock, 0, s.usage())
	}
	return nil
}

// One consumer per table. Never hold the queue lock across ClickHouse I/O.
func (s *Spool[T]) replay(ctx context.Context, insert func(context.Context, []*T) error) (int, error) {
	s.mu.Lock()
	if len(s.files) == 0 {
		s.mu.Unlock()
		return 0, nil
	}
	entry := s.files[0]
	s.mu.Unlock()
	path := filepath.Join(s.dir, entry.name)
	if entry.confirmed {
		return 0, s.cleanup(path)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.pop()
		return 0, nil
	}
	if err != nil {
		s.monitor.ReplayError(s.table, false)
		return 0, err
	}
	var rows []*T
	err = json.Unmarshal(data, &rows)
	token, ok := spoolToken(entry.name)
	if err == nil && (!ok || len(rows) == 0) {
		err = errors.New("invalid spool record")
	}
	if err == nil {
		for _, row := range rows {
			if row == nil {
				err = errors.New("empty spool row")
				break
			}
		}
	}
	if err != nil {
		s.quarantine(s.inspectIsolation(entry, data), "corrupt", "invalid_record")
		return 0, nil
	}
	if reason := s.CheckBatch(rows); reason != nil {
		if errors.Is(reason, errGuardFull) {
			s.monitor.ReplayError(s.table, false)
			return 0, reason
		}
		s.quarantine(s.inspectIsolation(entry, data), "quarantine", reason.Error())
		return 0, nil
	}
	if entry.isolated {
		s.quarantine(s.inspectIsolation(entry, data), "quarantine", "previously_isolated")
		return 0, nil
	}
	// Keep the head until cleanup succeeds: session deltas depend on FIFO.
	if err := insert(WithBatchToken(ctx, token), rows); err != nil {
		s.monitor.ReplayFailed(s.table)
		return 0, err
	}
	s.mu.Lock()
	s.files[0].confirmed = true
	s.inventory(entry, false, -1)
	s.monitor.UpdateSpool(s.table, s.stock, len(rows), s.usage())
	s.mu.Unlock()
	return len(rows), s.cleanup(path)
}

func (s *Spool[T]) cleanup(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.mu.Lock()
		s.stock.CleanupPendingBatches = 1
		s.monitor.UpdateSpool(s.table, s.stock, 0, s.usage())
		s.mu.Unlock()
		return err
	}
	s.pop()
	return nil
}

func (s *Spool[T]) quarantine(entry spoolEntry, folder, reason string) {
	dir := filepath.Join(s.dir, folder)
	dst := filepath.Join(dir, entry.name)
	err := os.MkdirAll(dir, 0700)
	if err == nil {
		if info, statErr := os.Lstat(dir); statErr != nil || !info.IsDir() {
			err = os.ErrInvalid
		}
	}
	if err == nil {
		// Single owner. Never replace a previously isolated original.
		if _, err = os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			err = os.Rename(filepath.Join(s.dir, entry.name), dst)
		} else if err == nil {
			err = os.ErrExist
		}
	}
	if err != nil {
		if _, statErr := os.Lstat(filepath.Join(s.dir, entry.name)); errors.Is(statErr, os.ErrNotExist) {
			slog.Error("spool original missing during isolation", "table", s.table)
			s.pop()
			return
		}
		// Keep its bytes charged and rediscover the original on restart.
		slog.Error("spool quarantine failed; retained in place", "table", s.table, "reason", reason)
	} else {
		slog.Error("spool batch quarantined", "table", s.table, "reason", reason, "bytes", entry.size)
	}
	s.retire(&entry, err != nil)
}

func (s *Spool[T]) pop() { s.retire(nil, false) }

func (s *Spool[T]) retire(isolated *spoolEntry, inPlace bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.files[0]
	s.used -= entry.size
	if entry.confirmed {
		s.stock.CleanupPendingBatches = 0
	} else {
		s.inventory(entry, entry.isolated, -1)
		if isolated != nil {
			if inPlace {
				s.used += isolated.size
			} else {
				s.retained += isolated.size
			}
			s.inventory(*isolated, true, 1)
		}
	}
	s.files[0] = spoolEntry{}
	if len(s.files) == 1 {
		s.files = s.files[:0]
	} else {
		s.files = s.files[1:]
	}
	s.firstPending = max(0, s.firstPending-1)
	s.monitor.RetireSpoolHead(s.table, s.stock, s.usage())
}

func (s *Spool[T]) Run(ctx context.Context, stop <-chan struct{}, insert func(context.Context, []*T) error) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-timer.C:
			s.monitor.CheckSpoolAlerts(s.table)
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			n, err := s.replay(attempt, insert)
			cancel()
			delay := time.Second
			if n == 0 && err == nil {
				s.mu.Lock()
				if len(s.files) > 0 {
					delay = 0
				}
				s.mu.Unlock()
			}
			if err != nil {
				s.monitor.Count(s.table+"_spool_retry_failed", 1)
				delay = 15 * time.Second
			}
			timer.Reset(delay)
		}
	}
}
