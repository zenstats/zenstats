package ingestion

import (
	"log/slog"
	"time"
)

const alertWindow = 5 * time.Minute

type SpoolUsage struct {
	UsedBytes  int64     `json:"used_bytes"`
	LimitBytes int64     `json:"limit_bytes"`
	Oldest     time.Time `json:"-"`
	QueueFull  bool      `json:"-"`
}

type SpoolHealth struct {
	SpoolUsage
	OldestPendingSeconds float64           `json:"oldest_pending_seconds"`
	Alerts               map[string]string `json:"alerts"`
}

type spoolSignals struct {
	usage                      SpoolUsage
	rejected, unknown, dropped time.Time
	replayFailed               bool
	last                       map[string]string
}

func (m *Monitor) healthLocked(table string, now time.Time) SpoolHealth {
	a := m.signals[table]
	r := m.recovery[table]
	h := SpoolHealth{SpoolUsage: a.usage, Alerts: make(map[string]string)}
	if r.Status == "unavailable" {
		h.Alerts["unavailable"] = "critical"
	}
	if r.Status == "enabled" {
		// ceil(4*limit/5), without overflowing even for MaxInt64.
		if h.LimitBytes > 0 {
			switch {
			case h.QueueFull || h.UsedBytes >= h.LimitBytes || now.Before(a.rejected):
				h.Alerts["capacity"] = "critical"
			case h.UsedBytes >= h.LimitBytes-h.LimitBytes/5:
				h.Alerts["capacity"] = "warning"
			}
		}
		if r.Stock.PendingBatches > 0 && !a.usage.Oldest.IsZero() {
			age := max(time.Duration(0), now.Sub(a.usage.Oldest))
			h.OldestPendingSeconds = age.Seconds()
			if age > alertWindow {
				h.Alerts["backlog"] = "warning"
			}
		}
		if r.Stock.CleanupPendingBatches > 0 {
			h.Alerts["cleanup"] = "critical"
		}
		if a.replayFailed {
			h.Alerts["replay"] = "critical"
		}
	}
	if now.Before(a.unknown) {
		h.Alerts["unknown"] = "critical"
	}
	if now.Before(a.dropped) {
		h.Alerts["dropped"] = "critical"
	}
	return h
}

// Both the existing writer ticks and state transitions drive logs. Polling
// the admin endpoint only reads state and never emits notifications.
func (m *Monitor) CheckSpoolAlerts(table string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checkSpoolLocked(table, time.Now())
}

func (m *Monitor) checkSpoolLocked(table string, now time.Time) {
	a := m.signals[table]
	if a == nil {
		return
	}
	next := m.healthLocked(table, now).Alerts
	for code, level := range next {
		if a.last[code] == level {
			continue
		}
		log := slog.Warn
		if level == "critical" {
			log = slog.Error
		}
		log("spool alert", "table", table, "code", code, "severity", level)
	}
	for code := range a.last {
		if next[code] == "" {
			slog.Info("spool alert resolved", "table", table, "code", code)
		}
	}
	a.last = next
}

func (m *Monitor) CapacityRejected(table string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.signals[table]; a != nil {
		now := time.Now()
		a.rejected = now.Add(alertWindow)
		m.checkSpoolLocked(table, now)
	}
}

func (m *Monitor) unretainedLocked(table string, n uint64, attempted bool) {
	a := m.signals[table]
	t := &m.recovery[table].SinceStart
	now := time.Now()
	if attempted {
		t.UnknownUnretainedRows += n
		a.unknown = now.Add(alertWindow)
	} else {
		t.ConfirmedDroppedRows += n
		a.dropped = now.Add(alertWindow)
	}
	m.checkSpoolLocked(table, now)
}
