package ingestion

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestEventLifecycleAndFailedAdmission(t *testing.T) {
	m := NewMonitor()
	errFull := errors.New("full")
	if err := m.Accept(3, func([]*Record) error { return errFull }); !errors.Is(err, errFull) {
		t.Fatal(err)
	}
	if s := m.Snapshot(); s.Pending.Events != 0 || s.Counters["accepted"] != 0 {
		t.Fatalf("failed admission leaked records: %+v", s)
	}
	var records []*Record
	if err := m.Accept(3, func(r []*Record) error { records = r; return nil }); err != nil {
		t.Fatal(err)
	}
	records[0].Stage("processing")
	records[0].Stage("buffered")
	records[0].Stage("writing")
	records[0].Finish("persisted", "")
	records[0].Finish("failed", "write_failed")
	records[0].Stage("buffered")
	records[1].Finish("filtered", "bot")
	records[2].Finish("failed", "buffer_full")
	s := m.Snapshot()
	if s.Pending.Events != 0 || s.Counters["accepted"] != 3 || s.Counters["persisted"] != 1 || s.Counters["failed"] != 1 || s.Counters["filtered"] != 1 || s.Counters["buffered"] != 1 {
		t.Fatalf("incorrect final outcomes: %+v", s.Counters)
	}
	if len(s.Reasons) != 2 {
		t.Fatalf("duplicate terminal reason: %+v", s.Reasons)
	}
}

func TestRecoveryHistory(t *testing.T) {
	m := NewMonitor()
	now := time.Now()
	m.countLocked("failed", 3, now.Add(-10*time.Minute))
	m.Count("persisted", 10)
	m.QueueRows("events", 10)
	m.StartWrite("events", 10)
	m.FinishWrite("events", 10, 0, nil)
	m.UpdateSpool("events", SpoolStock{}, 3)
	m.UpdateSpool("sessions", SpoolStock{}, 5)
	m.Unretained("sessions", 3, true)
	m.Unretained("events", 2, false)
	s := m.Snapshot()
	if len(s.History) != 60 || s.History[49].Counters["failed"] != 3 || s.History[49].Counters["events_spool_recovered"] != 0 || s.History[59].Counters["events_spool_recovered"] != 3 || s.Counters["persisted"] != 10 || s.Writers["events"].WrittenRows != 10 {
		t.Fatal("wrong recovery minute or direct count")
	}
	for _, minute := range s.History {
		if _, ok := minute.Counters["events_spool_recovered"]; !ok {
			t.Fatal("missing zero bucket")
		}
		if _, ok := minute.Counters["sessions_spool_recovered"]; ok {
			t.Fatal("session rows leaked into events")
		}
	}
	if s.Recovery["events"].SinceStart.ConfirmedDroppedRows != 2 || s.Recovery["sessions"].SinceStart.UnknownUnretainedRows != 3 {
		t.Fatal(s.Recovery)
	}
}

func TestRecoveryTransitions(t *testing.T) {
	m := NewMonitor()
	m.InitSpool("events", "enabled", SpoolStock{IsolatedBatches: 3, IsolatedRows: 12, UnreadableIsolatedBatches: 2})
	m.UpdateSpool("events", SpoolStock{IsolatedBatches: 6, IsolatedRows: 2}, 0)
	if got := m.Snapshot().Recovery["events"].SinceStart; got != (RecoveryTotals{IsolatedBatches: 3}) {
		t.Fatal(got)
	}
	m.WriteAttempt("sessions", false, true)
	m.WriteAttempt("events", false, true)
	m.UpdateSpool("events", SpoolStock{}, 2)
	s := m.Snapshot()
	w := s.Writers["events"]
	if w.LastSuccessAt == nil || w.LastSuccessAt.Before(*w.LastFailureAt) || w.WrittenRows != 0 || w.SucceededBatches != 0 || s.Writers["sessions"].LastSuccessAt != nil {
		t.Fatal(s.Writers)
	}
	m.QueueRows("events", 1)
	m.StartWrite("events", 1)
	m.FinishFailed("events", 1, FailedWrite{Preflight: true, Started: time.Now()}, nil)
	if got := m.Snapshot().Writers["events"]; !got.LastFailureAt.Equal(*w.LastFailureAt) || got.FailedAttempts != 1 || got.InflightRows != 0 {
		t.Fatal(got)
	}
}

func TestConcurrentCompletionAndSnapshots(t *testing.T) {
	m := NewMonitor()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var record *Record
			_ = m.Accept(1, func(r []*Record) error { record = r[0]; return nil })
			record.Stage("processing")
			_ = m.Snapshot()
			var finish sync.WaitGroup
			for j := 0; j < 4; j++ {
				finish.Add(1)
				go func() { defer finish.Done(); record.Finish("persisted", "") }()
			}
			finish.Wait()
		}()
	}
	wg.Wait()
	s := m.Snapshot()
	if s.Pending.Events != 0 || s.Counters["accepted"] != 100 || s.Counters["persisted"] != 100 {
		t.Fatalf("concurrent accounting: %+v", s.Counters)
	}
}

func TestHistoryWindowAndSnapshotIsolation(t *testing.T) {
	m := NewMonitor()
	now := time.Now().UTC().Truncate(time.Minute)
	m.mu.Lock()
	m.countLocked("received", 2, now.Add(-60*time.Minute))
	m.countLocked("received", 3, now.Add(-59*time.Minute))
	m.countLocked("received", 4, now)
	m.mu.Unlock()
	m.QueueRows("events", 2)
	m.StartWrite("events", 2)
	m.WriteAttempt("events", false, true)
	m.WriteAttempt("events", true, false)
	m.FinishWrite("events", 2, 10*time.Millisecond, nil)
	m.QueueRows("sessions", 3)
	m.StartWrite("sessions", 3)
	m.FinishWrite("sessions", 3, time.Second, errors.New("timeout"))
	s := m.snapshotAt(now)
	if len(s.History) != 60 || s.History[0].Counters["received"] != 3 || s.History[59].Counters["received"] != 4 || s.Counters["received"] != 9 {
		t.Fatalf("history did not rotate: %+v", s.History)
	}
	w := s.Writers["events"]
	if w.QueuedRows != 0 || w.InflightRows != 0 || w.WrittenRows != 2 || w.RetryAttempts != 1 || w.FailedAttempts != 1 || w.SucceededBatches != 1 || w.FailedRows != 0 {
		t.Fatalf("incorrect writer accounting: %+v", w)
	}
	if w := s.Writers["sessions"]; w.FailedRows != 3 || w.WrittenRows != 0 || w.InflightRows != 0 || w.FailedBatches != 1 {
		t.Fatalf("unconfirmed rows reported as written: %+v", w)
	}
	s.Counters["received"] = 999
	s.History[59].Counters["received"] = 999
	*w.LastSuccessAt = time.Time{}
	*w.LastFailureAt = time.Time{}
	s = m.snapshotAt(now)
	if s.Counters["received"] != 9 || s.History[59].Counters["received"] != 4 || s.Writers["events"].LastSuccessAt.IsZero() || s.Writers["events"].LastFailureAt.IsZero() {
		t.Fatal("snapshot mutation changed the monitor")
	}
	s = m.snapshotAt(now.Add(time.Hour))
	for _, minute := range s.History {
		if minute.Counters["received"] != 0 {
			t.Fatal("expired bucket retained in history")
		}
	}
}
