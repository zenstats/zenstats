package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestRecoveryInventoryRestart(t *testing.T) {
	root := t.TempDir()
	m := ingestion.NewMonitor()
	open := func() *Spool[models.Events] {
		s, err := OpenMonitoredSpool[models.Events](root, "events", 1<<20, m)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	rows := []*models.Events{{}, {}, {}}
	if err := s.SaveAttempted("one", rows); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAttempted("two", rows[:2]); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRejected("blocked", rows[:2]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.dir, "corrupt"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "corrupt", "invalid.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().Recovery["events"].SinceStart.IsolatedRows != 2 {
		t.Fatal("lost new isolation")
	}
	m = ingestion.NewMonitor()
	s = open()
	r := m.Snapshot().Recovery["events"]
	if r.Status != "enabled" || r.Stock != (ingestion.SpoolStock{PendingBatches: 2, PendingRows: 5, IsolatedBatches: 2, IsolatedRows: 2, UnreadableIsolatedBatches: 1}) || r.SinceStart != (ingestion.RecoveryTotals{}) {
		t.Fatal(r)
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*models.Events) error { return context.DeadlineExceeded }); !errors.Is(err, context.DeadlineExceeded) || m.Snapshot().Recovery["events"] != r {
		t.Fatal("retry counted as recovery")
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*models.Events) error { return nil }); err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	w := snap.Writers["events"]
	if w.LastFailureAt == nil || w.LastSuccessAt == nil || w.LastSuccessAt.Before(*w.LastFailureAt) || w.FailedAttempts != 0 {
		t.Fatal(w)
	}
	r = snap.Recovery["events"]
	if r.Stock.PendingRows != 2 || r.Stock.PendingBatches != 1 || r.SinceStart.RecoveredRows != 3 || r.SinceStart.RecoveredBatches != 1 || snap.Counters["events_spool_recovered"] != 3 || snap.Counters["persisted"] != 0 || snap.Writers["events"].WrittenRows != 0 || snap.Recovery["sessions"].SinceStart.RecoveredRows != 0 {
		t.Fatal(r)
	}
}

func TestRecoveryIsolationAndCleanup(t *testing.T) {
	m := ingestion.NewMonitor()
	s, err := OpenMonitoredSpool[models.Sessions](t.TempDir(), "sessions", 1<<20, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save("bad", []*models.Sessions{{Sign: 1, CountryCode: "USA"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAttempted("good", []*models.Sessions{{Sign: 1, SessionId: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*models.Sessions) error { t.Fatal("sent rejection"); return nil }); err != nil {
		t.Fatal(err)
	}
	r := m.Snapshot().Recovery["sessions"]
	if r.Stock.PendingRows != 1 || r.Stock.IsolatedRows != 1 || r.SinceStart.IsolatedBatches != 1 {
		t.Fatal(r)
	}
	path := filepath.Join(s.dir, s.files[0].name)
	charged := s.used + s.retained
	calls := 0
	for range 2 {
		_, err = s.replay(t.Context(), func(context.Context, []*models.Sessions) error {
			calls++
			if err := os.Rename(path, path+".backup"); err != nil {
				t.Fatal(err)
			}
			return os.MkdirAll(filepath.Join(path, "busy"), 0700)
		})
		if err == nil {
			t.Fatal("expected cleanup error")
		}
	}
	snap := m.Snapshot()
	r = snap.Recovery["sessions"]
	if h := snap.SpoolHealth["sessions"]; h.UsedBytes != charged || h.OldestPendingSeconds != 0 || h.Alerts["cleanup"] != "critical" || len(h.Alerts) != 1 {
		t.Fatal(h)
	}
	if calls != 1 || r.Stock.CleanupPendingBatches != 1 || r.Stock.PendingRows != 0 || r.Stock.PendingBatches != 0 || r.SinceStart.RecoveredRows != 1 || snap.Counters["sessions_spool_recovered"] != 1 || snap.Counters["events_spool_recovered"] != 0 {
		t.Fatal(r)
	}
	if err := os.Remove(filepath.Join(path, "busy")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*models.Sessions) error { t.Fatal("resent confirmed batch"); return nil }); err != nil {
		t.Fatal(err)
	}
	r = m.Snapshot().Recovery["sessions"]
	if h := m.Snapshot().SpoolHealth["sessions"]; h.UsedBytes != s.retained || len(h.Alerts) != 0 {
		t.Fatal(h)
	}
	if r.Stock.CleanupPendingBatches != 0 || r.SinceStart.RecoveredRows != 1 {
		t.Fatal(r)
	}
}

func TestRecoveryDamagedOriginal(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		checkDamagedOriginal[models.Events](t, "events", blocked)
		checkDamagedOriginal[models.Sessions](t, "sessions", blocked)
	}
}

func TestSpoolReadFailureOnIsolatedHead(t *testing.T) {
	for _, pending := range []int{0, 1} {
		root := t.TempDir()
		m := ingestion.NewMonitor()
		open := func() *Spool[int] {
			s, err := OpenMonitoredSpool[int](root, "events", 1024, m)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		path := filepath.Join(open().dir, "1-corrupt.json")
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		s := open()
		if pending == 1 {
			if err := s.SaveAttempted("next", []*int{new(int)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(path, path+".hold"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		send := func(context.Context, []*int) error { t.Fatal("sent isolated original"); return nil }
		if _, err := s.replay(t.Context(), send); err == nil {
			t.Fatal("expected read error")
		}
		if err := s.SaveRejected("another", []*int{new(int)}); err != nil {
			t.Fatal(err)
		}
		if m.Snapshot().SpoolHealth["events"].Alerts["replay"] != "critical" {
			t.Fatal("unrelated save resolved failure")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".hold", path); err != nil {
			t.Fatal(err)
		}
		if _, err := s.replay(t.Context(), send); err != nil {
			t.Fatal(err)
		}
		snap := m.Snapshot()
		if snap.SpoolHealth["events"].Alerts["replay"] != "" || snap.Recovery["events"].Stock.PendingBatches != pending {
			t.Fatal("stale alert or changed pending count")
		}
	}
}

func TestSpoolCapacityRefusalAndConcurrentSnapshots(t *testing.T) {
	m := ingestion.NewMonitor()
	s, err := OpenMonitoredSpool[int](t.TempDir(), "events", 256, m)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)
	if err := s.SaveAttempted("private-token", make([]*int, 100)); err == nil {
		t.Fatal("accepted oversized batch")
	}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			token := fmt.Sprintf("private-%d", i)
			save := s.SaveAttempted
			if i%2 == 0 {
				save = s.SaveRejected
			}
			if err := save(token, []*int{new(int)}); err != nil {
				t.Error(err)
			}
			if m.Snapshot().SpoolHealth["events"].Alerts["capacity"] != "critical" {
				t.Error("lost capacity rejection")
			}
		})
	}
	wg.Wait()
	if strings.Count(log.String(), "code=capacity") != 1 || strings.Contains(log.String(), "private-") {
		t.Fatal("duplicate or unsafe log")
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().SpoolHealth["events"].Alerts["capacity"] != "" || strings.Count(log.String(), "resolved") != 1 {
		t.Fatal("release did not resolve")
	}
}

func TestSpoolRunAlertsWithoutSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		defer slog.SetDefault(previous)
		s, err := OpenMonitoredSpool[int](t.TempDir(), "events", 1024, ingestion.NewMonitor())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SaveAttempted("private-token", []*int{new(int)}); err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		start := time.Now()
		go s.Run(t.Context(), stop, func(context.Context, []*int) error {
			if time.Since(start) < 6*time.Minute {
				return errors.New("private-driver-error")
			}
			return nil
		})
		time.Sleep(7 * time.Minute)
		close(stop)
		synctest.Wait()
		if strings.Count(log.String(), "code=backlog") != 2 || strings.Count(log.String(), "code=replay") != 2 || strings.Count(log.String(), "resolved") != 2 || strings.Contains(log.String(), "private-") {
			t.Fatal("expected one sanitized onset and recovery per alert")
		}
	})
}

func TestSpoolFileLimitReleasedByIsolation(t *testing.T) {
	m := ingestion.NewMonitor()
	s, err := OpenMonitoredSpool[int](t.TempDir(), "events", 1024, m)
	if err != nil {
		t.Fatal(err)
	}
	// Only the head needs to exist on disk to exercise the file-count limit.
	s.files = make([]spoolEntry, maxQueuedFiles)
	s.files[0] = spoolEntry{name: "1-invalid.json", size: 1, unreadable: true}
	s.used = 1
	s.stock.PendingBatches = maxQueuedFiles
	s.stock.UnreadablePendingBatches = 1
	if err := os.WriteFile(filepath.Join(s.dir, s.files[0].name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	m.UpdateSpool("events", s.stock, 0, s.usage())
	if err := s.SaveAttempted("extra", []*int{new(int)}); err == nil {
		t.Fatal("queue accepted an extra file")
	}
	if err := s.SaveRejected("held", []*int{new(int)}); err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().SpoolHealth["events"].Alerts["capacity"] != "critical" {
		t.Fatal("queue still full")
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*int) error { t.Fatal("sent damaged record"); return nil }); err != nil {
		t.Fatal(err)
	}
	if h := m.Snapshot().SpoolHealth["events"]; h.UsedBytes != 4 || h.Alerts["capacity"] != "" {
		t.Fatal(h)
	}
}

func TestSpoolHealthRestartAndProgress(t *testing.T) {
	root := t.TempDir()
	m := ingestion.NewMonitor()
	open := func(limit int64) *Spool[int] {
		s, err := OpenMonitoredSpool[int](root, "events", limit, m)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open(100)
	now := time.Now()
	for i, data := range []string{"{", "[1]", "[2]"} {
		name := fmt.Sprintf("%019d-test.json", now.Add(time.Duration(i-2)*10*time.Minute).UnixNano())
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveRejected("held", []*int{new(int)}); err != nil {
		t.Fatal(err)
	}
	s = open(12)
	health := func() ingestion.SpoolHealth { return m.Snapshot().SpoolHealth["events"] }
	h := health()
	if h.UsedBytes != 10 || h.LimitBytes != 12 || h.Alerts["capacity"] != "warning" || h.Alerts["backlog"] != "warning" || h.OldestPendingSeconds < 600 || h.OldestPendingSeconds > 620 {
		t.Fatal(h)
	}
	if err := s.SaveAttempted("refused", []*int{new(int)}); err == nil || health().Alerts["capacity"] != "critical" {
		t.Fatal("missing refusal")
	}
	send := func(context.Context, []*int) error { return nil }
	if _, err := s.replay(t.Context(), send); err != nil || health().UsedBytes != 10 {
		t.Fatal("quarantine billing")
	}
	if _, err := s.replay(t.Context(), send); err != nil {
		t.Fatal(err)
	}
	h = health()
	if h.UsedBytes != 7 || len(h.Alerts) != 0 || h.OldestPendingSeconds >= 60 {
		t.Fatal(h)
	}
	if _, err := s.replay(t.Context(), send); err != nil {
		t.Fatal(err)
	}
	if h = health(); h.UsedBytes != 4 || h.OldestPendingSeconds != 0 {
		t.Fatal(h)
	}
}

func checkDamagedOriginal[T any](t *testing.T, table string, blocked bool) {
	t.Helper()
	root := t.TempDir()
	m := ingestion.NewMonitor()
	open := func() *Spool[T] {
		s, err := OpenMonitoredSpool[T](root, table, 1<<20, m)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.SaveAttempted("test", []*T{new(T), new(T), new(T)}); err != nil {
		t.Fatal(err)
	}
	name := s.files[0].name
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if blocked {
		if err := os.WriteFile(filepath.Join(s.dir, "corrupt"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	replay := func() {
		if _, err := s.replay(t.Context(), func(context.Context, []*T) error { t.Fatal("sent corrupt batch"); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	replay()
	r := m.Snapshot().Recovery[table]
	if r.Stock != (ingestion.SpoolStock{IsolatedBatches: 1, UnreadableIsolatedBatches: 1}) || r.SinceStart != (ingestion.RecoveryTotals{IsolatedBatches: 1, UnreadableIsolatedBatches: 1}) || s.used+s.retained != 1 {
		t.Fatal(table, blocked, r, s.used, s.retained)
	}
	if h := m.Snapshot().SpoolHealth[table]; h.UsedBytes != 1 || h.OldestPendingSeconds != 0 {
		t.Fatal(h)
	}
	dir := filepath.Join(s.dir, "corrupt")
	if blocked {
		dir = s.dir
	}
	if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != "{" {
		t.Fatal("original not retained")
	}
	if err := s.SaveRejected("nil", []*T{new(T), nil}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.dir, "quarantine"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "quarantine", ".DS_Store"), []byte("ignored"), 0600); err != nil {
		t.Fatal(err)
	}
	want := ingestion.SpoolStock{IsolatedBatches: 2, IsolatedRows: 1, UnreadableIsolatedBatches: 2}
	if got := m.Snapshot().Recovery[table].Stock; got != want {
		t.Fatal(got)
	}
	for range 2 {
		m = ingestion.NewMonitor()
		s = open()
		check := func() {
			r := m.Snapshot().Recovery[table]
			if r.Stock != want || r.SinceStart != (ingestion.RecoveryTotals{}) {
				t.Fatal(table, blocked, r)
			}
		}
		check()
		replay()
		check()
	}
}
