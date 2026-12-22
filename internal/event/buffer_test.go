package event

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenstats/zenstats/config"
	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
	"github.com/zenstats/zenstats/internal/store/clickhouse/repository"
)

func TestEventSpoolOutcomes(t *testing.T) {
	oldPath, oldLimit := config.Conf.DataPath, config.Conf.SpoolMaxBytes
	defer func() { config.Conf.DataPath, config.Conf.SpoolMaxBytes = oldPath, oldLimit }()
	for _, tc := range []struct {
		name             string
		limit            int64
		reason           string
		spooled, dropped uint64
	}{
		{"disabled", 1, "write_failed", 0, 0},
		{"full", 2, "write_failed", 0, 1},
		{"unavailable", 1 << 20, "write_failed", 0, 1},
		{"queued", 1 << 20, "spooled_for_retry", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.Conf.DataPath, config.Conf.SpoolMaxBytes = t.TempDir(), tc.limit
			if tc.name == "unavailable" {
				config.Conf.DataPath += "/file"
				if err := os.WriteFile(config.Conf.DataPath, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			m := ingestion.NewMonitor()
			wb := NewWriteBuffer(context.Background(), 2, time.Hour)
			wb.monitor = m
			var record *ingestion.Record
			_ = m.Accept(1, func(r []*ingestion.Record) error { record = r[0]; return nil })
			wb.Start()
			wb.Add(&models.Events{Name: "pageview", Collection: record})
			wb.Shutdown()
			s := m.Snapshot()
			r := s.Recovery["events"]
			if r.Stock.PendingRows != int(tc.spooled) || r.SinceStart.UnknownUnretainedRows != 1-tc.spooled || r.SinceStart.ConfirmedDroppedRows != 0 {
				t.Fatal(r)
			}
			if tc.name == "unavailable" && r.Status != "unavailable" || tc.name == "disabled" && r.Status != "disabled" {
				t.Fatal(r.Status)
			}
			if s.Counters["events_spooled"] != tc.spooled || s.Counters["events_spool_dropped"] != tc.dropped || len(s.Reasons) != 1 || s.Reasons[0].Reason != tc.reason {
				t.Fatalf("counters=%v reasons=%v", s.Counters, s.Reasons)
			}
		})
	}
}

func TestWriteBufferInvalidEventPreflight(t *testing.T) {
	wb := NewWriteBuffer(t.Context(), 100, time.Hour)
	wb.monitor = ingestion.NewMonitor()
	batch := []*models.Events{{CountryCode: "US"}, {CountryCode: "USA"}}
	if err := wb.writeBatch(batch, "test"); err == nil || err.Error() != "country_code exceeds FixedString(2)" {
		t.Fatal("preflight did not run before repository access", err)
	}
	w := wb.monitor.Snapshot().Writers["events"]
	if w.FailedAttempts != 0 || w.RetryAttempts != 0 {
		t.Fatal("preflight counted as database retry", w)
	}
}

func TestWriteBufferConcurrentStart(t *testing.T) {
	oldPath, oldLimit := config.Conf.DataPath, config.Conf.SpoolMaxBytes
	defer func() { config.Conf.DataPath, config.Conf.SpoolMaxBytes = oldPath, oldLimit }()
	config.Conf.DataPath, config.Conf.SpoolMaxBytes = t.TempDir(), 1<<20
	wb := NewWriteBuffer(t.Context(), 1, time.Hour)
	wb.monitor = ingestion.NewMonitor()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() { wb.Add(&models.Events{CountryCode: "bad"}) })
	}
	wg.Go(wb.Start)
	wg.Wait()
	wb.Shutdown()
	wb.Add(&models.Events{})
	s := wb.monitor.Snapshot()
	r := s.Recovery["events"]
	if r.Stock.IsolatedRows != 12 || r.SinceStart.ConfirmedDroppedRows != 1 || s.Writers["events"].LastFailureAt != nil || s.Writers["events"].InflightRows != 0 {
		t.Fatal(r, s.Writers)
	}
}

func TestRecoveryEventPreflight(t *testing.T) {
	oldPath, oldLimit := config.Conf.DataPath, config.Conf.SpoolMaxBytes
	defer func() { config.Conf.DataPath, config.Conf.SpoolMaxBytes = oldPath, oldLimit }()
	for _, limit := range []int64{0, 2, 1 << 20} {
		config.Conf.DataPath, config.Conf.SpoolMaxBytes = t.TempDir(), limit
		wb := NewWriteBuffer(t.Context(), 100, time.Hour)
		wb.monitor = ingestion.NewMonitor()
		var records []*ingestion.Record
		if err := wb.monitor.Accept(2, func(r []*ingestion.Record) error { records = r; return nil }); err != nil {
			t.Fatal(err)
		}
		wb.Start()
		wb.Add(&models.Events{Collection: records[0], CountryCode: "US"})
		wb.Add(&models.Events{Collection: records[1], CountryCode: "USA"})
		wb.Shutdown()
		s := wb.monitor.Snapshot()
		r := s.Recovery["events"]
		if s.Writers["events"].FailedAttempts != 0 || r.Stock.PendingRows != 0 || r.SinceStart.UnknownUnretainedRows != 0 || s.Counters["failed"] != 2 || len(s.Reasons) != 1 {
			t.Fatal(r)
		}
		if limit > 2 {
			if r.Stock.IsolatedRows != 2 || r.SinceStart.IsolatedRows != 2 || r.SinceStart.ConfirmedDroppedRows != 0 || s.Reasons[0].Reason != "preflight_isolated" {
				t.Fatal(r)
			}
		} else if r.SinceStart.ConfirmedDroppedRows != 2 || r.Stock.IsolatedRows != 0 || s.Reasons[0].Reason != "preflight_dropped" {
			t.Fatal(r)
		}
	}
}

func TestWriteBufferQualityAccountsForFullClosedAndFailedBatches(t *testing.T) {
	m := ingestion.NewMonitor()
	wb := NewWriteBuffer(context.Background(), 2, time.Hour)
	wb.monitor = m
	wb.maxBufferSize = 5
	// Occupy the flush slots so admission reaches its actual capacity limit.
	for i := 0; i < cap(wb.flushSem); i++ {
		wb.flushSem <- struct{}{}
	}
	var records []*ingestion.Record
	_ = m.Accept(7, func(r []*ingestion.Record) error { records = r; return nil })
	for _, r := range records[:6] {
		wb.Add(&models.Events{Name: "pageview", Collection: r})
	}
	if s := m.Snapshot(); s.Pending.Events != 6 || s.Counters["failed"] != 1 || s.Writers["events"].QueuedRows != 5 {
		t.Fatalf("full buffer accounting: %+v", s)
	}
	wb.Start()
	wb.Shutdown()
	wb.Add(&models.Events{Collection: records[6]})
	s := m.Snapshot()
	w := s.Writers["events"]
	if s.Pending.Events != 0 || s.Counters["failed"] != 7 || s.Counters["persisted"] != 0 || w.FailedRows != 5 || w.FailedBatches != 3 || w.QueuedRows != 0 || w.InflightRows != 0 {
		t.Fatalf("failed/closed buffer accounting: counters=%+v pending=%+v writer=%+v", s.Counters, s.Pending, w)
	}
}

func TestWriteBufferConcurrentShutdownAccountsForEveryEvent(t *testing.T) {
	m := ingestion.NewMonitor()
	wb := NewWriteBuffer(context.Background(), 2, time.Hour)
	wb.monitor = m
	wb.Start()
	var records []*ingestion.Record
	_ = m.Accept(100, func(r []*ingestion.Record) error { records = r; return nil })
	var wg sync.WaitGroup
	for _, r := range records {
		wg.Add(1)
		go func() { defer wg.Done(); wb.Add(&models.Events{Collection: r}) }()
	}
	wb.Shutdown()
	wg.Wait()
	if s := m.Snapshot(); s.Pending.Events != 0 || s.Counters["failed"] != 100 {
		t.Fatalf("shutdown lost accounting: %+v", s.Counters)
	}
}

// TestMain absorbs the ClickHouse connection panic that fires on the first
// repository initialisation attempt. After this, GetEventsRepository() returns
// nil safely and writeBatch returns "not initialized" errors instead of panicking.
func TestMain(m *testing.M) {
	func() {
		defer func() { recover() }()
		_ = repository.GetEventsRepository()
	}()
	os.Exit(m.Run())
}

// TestWriteBufferRejectsAddsAfterShutdown verifies the closed-flag fix:
// Add called after Shutdown must be a no-op (no wg.Add call, no buffer append).
func TestWriteBufferRejectsAddsAfterShutdown(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 100, time.Minute)
	wb.Start()
	wb.Shutdown()

	wb.Add(&models.Events{Name: "pageview"})
	wb.Add(&models.Events{Name: "pageview"})

	wb.mu.Lock()
	n := len(wb.buffer)
	wb.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected 0 buffered items after closed=1, got %d", n)
	}
}

// TestWriteBufferClosedFlagRejectsAddsImmediately tests the closed field directly.
func TestWriteBufferClosedFlagRejectsAddsImmediately(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 100, time.Minute)
	atomic.StoreInt32(&wb.closed, 1)

	wb.Add(&models.Events{Name: "pageview"})

	wb.mu.Lock()
	n := len(wb.buffer)
	wb.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected Add to be rejected when closed=1, got %d buffered items", n)
	}
}

// TestWriteBufferShutdownCompletesCleanly verifies that Shutdown returns without
// deadlocking after concurrent Add calls.
func TestWriteBufferShutdownCompletesCleanly(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 5, 10*time.Millisecond)
	wb.Start()

	var addWg sync.WaitGroup
	for i := 0; i < 10; i++ {
		addWg.Add(1)
		go func() {
			defer addWg.Done()
			wb.Add(&models.Events{Name: "pageview"})
		}()
	}
	addWg.Wait()

	done := make(chan struct{})
	go func() {
		defer close(done)
		wb.Shutdown()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not complete — possible WaitGroup deadlock")
	}
}

// TestWriteBufferDrainsOnSizeTrigger verifies that size-triggered flushes drain
// the in-memory buffer (writeBatch logs an error but buffer is emptied first).
func TestWriteBufferDrainsOnSizeTrigger(t *testing.T) {
	const batchSize = 3
	wb := NewWriteBuffer(context.Background(), batchSize, time.Minute)
	wb.Start()

	for i := 0; i < batchSize; i++ {
		wb.Add(&models.Events{Name: "pageview"})
	}

	// Shutdown waits for all flush goroutines to complete.
	wb.Shutdown()

	wb.mu.Lock()
	remaining := len(wb.buffer)
	wb.mu.Unlock()

	if remaining != 0 {
		t.Fatalf("expected empty buffer after shutdown, got %d items", remaining)
	}
}

// TestWriteBufferWriteBatchReturnsErrorForNilRepo verifies the nil-repository
// guard: writeBatch returns an error rather than panicking.
// (TestMain has pre-absorbed the ClickHouse connection panic so GetEventsRepository
// now returns nil safely.)
func TestWriteBufferWriteBatchReturnsErrorForNilRepo(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 10, time.Minute)
	err := wb.writeBatch([]*models.Events{{Name: "test"}}, "test-token")
	if err == nil {
		t.Fatal("expected error when events repository is not initialized, got nil")
	}
}

// TestWriteBufferClosedFlagPreventsWaitGroupRace verifies that after Shutdown
// sets closed=1 and wg.Wait() returns, subsequent Add calls cannot call wg.Add.
// Run with -race to surface WaitGroup concurrent-use panics.
func TestWriteBufferClosedFlagPreventsWaitGroupRace(t *testing.T) {
	for i := 0; i < 10; i++ {
		wb := NewWriteBuffer(context.Background(), 2, time.Minute)
		wb.Start()

		var wg sync.WaitGroup
		for j := 0; j < 4; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wb.Add(&models.Events{Name: "pageview"})
			}()
		}
		wg.Wait()
		wb.Shutdown()
	}
}

// TestWriteBufferIntervalFlush verifies the ticker-driven flush path drains the buffer.
func TestWriteBufferIntervalFlush(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 1000, 20*time.Millisecond)
	wb.Start()

	for i := 0; i < 5; i++ {
		wb.Add(&models.Events{Name: "pageview"})
	}

	// Wait for at least one ticker-driven flush.
	time.Sleep(80 * time.Millisecond)

	wb.mu.Lock()
	remaining := len(wb.buffer)
	wb.mu.Unlock()

	if remaining != 0 {
		t.Fatalf("expected empty buffer after interval flush, got %d items", remaining)
	}

	wb.Shutdown()
}

// TestWriteBufferAdjustsBatchSize verifies the dynamic batch-size tuning path
// executes without panicking.
func TestWriteBufferAdjustsBatchSize(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 50, time.Minute)
	wb.Start()

	// Force the adjustBatchSize path (triggered at every 1000th event).
	atomic.StoreInt64(&wb.eventCounter, 999)
	wb.Add(&models.Events{Name: "pageview"}) // 1000th event triggers goroutine

	time.Sleep(30 * time.Millisecond)

	size := atomic.LoadInt32(&wb.batchSize)
	if size <= 0 {
		t.Fatalf("expected positive batchSize after adjustment, got %d", size)
	}

	wb.Shutdown()
}

// TestWriteBufferAddAppendsToBuffer verifies basic in-memory append behaviour.
func TestWriteBufferAddAppendsToBuffer(t *testing.T) {
	wb := NewWriteBuffer(context.Background(), 100, time.Minute)
	// Don't call Start — no ticker, no flush goroutine.

	for i := 0; i < 5; i++ {
		wb.Add(&models.Events{Name: "pageview"})
	}

	wb.mu.Lock()
	n := len(wb.buffer)
	wb.mu.Unlock()
	if n != 5 {
		t.Fatalf("expected 5 buffered items, got %d", n)
	}

	// Clean up without calling Shutdown (buffer is non-empty, which is fine
	// here because closed=1 stops the flush path).
	atomic.StoreInt32(&wb.closed, 1)
	wb.cancel()
}
