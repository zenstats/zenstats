package ingestion

import (
	"bytes"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSpoolCapacityLevelsAndLogs(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)
	m := NewMonitor()
	limit := int64(math.MaxInt64)
	threshold := limit - limit/5
	for _, step := range []struct {
		used  int64
		level string
	}{
		{threshold - 1, ""}, {threshold, "warning"}, {threshold + 1, "warning"}, {limit, "critical"}, {limit, "critical"}, {threshold, "warning"}, {0, ""},
	} {
		m.InitSpool("events", "enabled", SpoolStock{}, SpoolUsage{UsedBytes: step.used, LimitBytes: limit})
		m.CheckSpoolAlerts("events")
		h := m.Snapshot().SpoolHealth
		if h["events"].Alerts["capacity"] != step.level || len(h["sessions"].Alerts) != 0 {
			t.Fatal(h)
		}
		h["events"].Alerts["capacity"] = "mutated"
	}
	if strings.Count(log.String(), "code=capacity") != 4 || strings.Count(log.String(), "resolved") != 1 {
		t.Fatal(log.String())
	}
	m.CapacityRejected("events")
	m.CapacityRejected("events")
	if m.Snapshot().SpoolHealth["events"].Alerts["capacity"] != "critical" {
		t.Fatal("missing refusal")
	}
	m.UpdateSpool("events", SpoolStock{}, 0, SpoolUsage{UsedBytes: 1, LimitBytes: limit})
	m.CapacityRejected("events")
	if m.Snapshot().SpoolHealth["events"].Alerts["capacity"] != "critical" || strings.Count(log.String(), "code=capacity") != 5 {
		t.Fatal("smaller save reset capacity rejection or retriggered logs")
	}
	if m.snapshotAt(time.Now().Add(alertWindow)).SpoolHealth["events"].Alerts["capacity"] != "" {
		t.Fatal("refusal did not expire")
	}
	m.UpdateSpool("events", SpoolStock{}, 0, SpoolUsage{LimitBytes: limit})
	if len(m.Snapshot().SpoolHealth["events"].Alerts) != 0 {
		t.Fatal("did not clear refusal after freeing space")
	}
}

func TestReplayErrorRequiresHeadProgress(t *testing.T) {
	m := NewMonitor()
	m.InitSpool("events", "enabled", SpoolStock{})
	m.ReplayError("events", false)
	m.UpdateSpool("events", SpoolStock{IsolatedBatches: 2}, 0)
	s := m.Snapshot()
	if s.SpoolHealth["events"].Alerts["replay"] != "critical" || s.Writers["events"].LastFailureAt != nil {
		t.Fatal("inventory update masked file error or marked database failure")
	}
	m.RetireSpoolHead("events", s.Recovery["events"].Stock, SpoolUsage{})
	if len(m.Snapshot().SpoolHealth["events"].Alerts) != 0 {
		t.Fatal("isolated head did not clear replay error")
	}
	m.QueueRows("sessions", 2)
	m.StartWrite("sessions", 2)
	m.FinishFailed("sessions", 2, FailedWrite{Started: time.Now(), Preflight: true}, nil)
	s = m.Snapshot()
	if s.SpoolHealth["sessions"].Alerts["dropped"] != "critical" || len(s.SpoolHealth["sessions"].Alerts) != 1 || s.Writers["sessions"].LastFailureAt != nil {
		t.Fatal("preflight misclassified")
	}
}

func TestSpoolSignalsAndExpiry(t *testing.T) {
	m := NewMonitor()
	now := time.Now()
	m.InitSpool("events", "enabled", SpoolStock{PendingBatches: 1}, SpoolUsage{Oldest: now})
	check := func(at time.Time) SpoolHealth { return m.snapshotAt(at).SpoolHealth["events"] }
	if check(now.Add(-time.Hour)).OldestPendingSeconds != 0 || check(now.Add(alertWindow)).Alerts["backlog"] != "" || check(now.Add(alertWindow + time.Nanosecond)).Alerts["backlog"] != "warning" {
		t.Fatal("backlog boundary")
	}
	m.ReplayFailed("events")
	m.FinishWrite("events", 0, 0, nil)
	if check(now).Alerts["replay"] != "critical" {
		t.Fatal("direct success masked failed replay")
	}
	m.UpdateSpool("events", SpoolStock{CleanupPendingBatches: 1}, 1, SpoolUsage{})
	h := check(now.Add(time.Hour))
	if h.Alerts["cleanup"] != "critical" || len(h.Alerts) != 1 || h.OldestPendingSeconds != 0 {
		t.Fatal(h)
	}
	m.UpdateSpool("events", SpoolStock{}, 0)
	m.Unretained("events", 1, true)
	m.Unretained("events", 1, false)
	h = check(time.Now())
	if h.Alerts["unknown"] != "critical" || h.Alerts["dropped"] != "critical" || len(h.Alerts) != 2 {
		t.Fatal(h)
	}
	expired := time.Now().Add(alertWindow)
	m.checkSpoolLocked("events", expired)
	if len(check(expired).Alerts) > 0 || len(m.signals["events"].last) != 0 {
		t.Fatal("cumulative count kept alerts active")
	}
	m.InitSpool("sessions", "unavailable", SpoolStock{})
	if m.Snapshot().SpoolHealth["sessions"].Alerts["unavailable"] != "critical" {
		t.Fatal("unavailable")
	}
	m.InitSpool("sessions", "disabled", SpoolStock{})
	if len(m.Snapshot().SpoolHealth["sessions"].Alerts) != 0 {
		t.Fatal("disabled")
	}
}

func TestSpoolTransitionLogsWithoutPolling(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)
	m := NewMonitor()
	m.InitSpool("sessions", "enabled", SpoolStock{PendingBatches: 1}, SpoolUsage{Oldest: time.Now()})
	at := time.Now().Add(6 * time.Minute)
	m.checkSpoolLocked("sessions", at)
	m.checkSpoolLocked("sessions", at)
	m.UpdateSpool("sessions", SpoolStock{}, 1, SpoolUsage{})
	if strings.Count(log.String(), "code=backlog") != 2 || strings.Count(log.String(), "resolved") != 1 {
		t.Fatal(log.String())
	}
}
