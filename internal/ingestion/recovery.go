package ingestion

import "time"

// SpoolStock is a copy of the spool owner's inventory. Snapshots never call
// into the queue or hold the monitor lock over filesystem operations.
type SpoolStock struct {
	CleanupPendingBatches     int `json:"cleanup_pending_batches"`
	PendingBatches            int `json:"pending_batches"`
	PendingRows               int `json:"pending_rows"`
	UnreadablePendingBatches  int `json:"unreadable_pending_batches"`
	IsolatedBatches           int `json:"isolated_batches"`
	IsolatedRows              int `json:"isolated_rows"`
	UnreadableIsolatedBatches int `json:"unreadable_isolated_batches"`
}

type RecoveryTotals struct {
	RecoveredBatches          uint64 `json:"recovered_batches"`
	RecoveredRows             uint64 `json:"recovered_rows"`
	IsolatedBatches           uint64 `json:"isolated_batches"`
	IsolatedRows              uint64 `json:"isolated_rows"`
	UnreadableIsolatedBatches uint64 `json:"unreadable_isolated_batches"`
	UnknownUnretainedRows     uint64 `json:"unknown_unretained_rows"`
	ConfirmedDroppedRows      uint64 `json:"confirmed_dropped_rows"`
}

type Recovery struct {
	Status     string         `json:"status"`
	Stock      SpoolStock     `json:"stock"`
	SinceStart RecoveryTotals `json:"since_start"`
}

func (m *Monitor) InitSpool(table, status string, stock SpoolStock, usage ...SpoolUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.recovery[table]; r != nil {
		r.Status = status
		r.Stock = stock
		a := m.signals[table]
		a.usage = SpoolUsage{}
		if len(usage) > 0 {
			a.usage = usage[0]
		}
		a.replayFailed = false
		a.rejected = time.Time{}
		m.checkSpoolLocked(table, time.Now())
	}
}

// Publish a single inventory transition and its corresponding flow together.
// Initial scans use InitSpool instead, so old files never create new history.
func (m *Monitor) UpdateSpool(table string, stock SpoolStock, recovered int, usage ...SpoolUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateSpoolLocked(table, stock, recovered, usage...)
}

// An in-place isolation can leave the queue without changing pending counts.
// Publish that progress atomically with the new head's inventory.
func (m *Monitor) RetireSpoolHead(table string, stock SpoolStock, usage SpoolUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.signals[table]; a != nil {
		a.replayFailed = false
		m.updateSpoolLocked(table, stock, 0, usage)
	}
}

func (m *Monitor) updateSpoolLocked(table string, stock SpoolStock, recovered int, usage ...SpoolUsage) {
	r := m.recovery[table]
	if r == nil {
		return
	}
	t := &r.SinceStart
	if stock.IsolatedBatches > r.Stock.IsolatedBatches {
		t.IsolatedBatches += uint64(stock.IsolatedBatches - r.Stock.IsolatedBatches)
		t.IsolatedRows += uint64(max(0, stock.IsolatedRows-r.Stock.IsolatedRows))
		t.UnreadableIsolatedBatches += uint64(max(0, stock.UnreadableIsolatedBatches-r.Stock.UnreadableIsolatedBatches))
	}
	a := m.signals[table]
	if len(usage) > 0 {
		if usage[0].UsedBytes < a.usage.UsedBytes {
			a.rejected = time.Time{}
		}
		a.usage = usage[0]
	}
	if recovered > 0 {
		a.replayFailed = false
	}
	r.Stock = stock
	m.checkSpoolLocked(table, time.Now())
	if recovered > 0 {
		t.RecoveredBatches++
		t.RecoveredRows += uint64(recovered)
		now := time.Now().UTC()
		m.writers[table].LastSuccessAt = &now
		m.countLocked(table+"_spool_recovered", uint64(recovered), now)
	}
}

// Replay failures affect database health, not the direct writer's retry
// counters. File errors and local validation never call this method.
func (m *Monitor) ReplayFailed(table string) {
	m.ReplayError(table, true)
}

func (m *Monitor) ReplayError(table string, database bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.writers[table]; w != nil {
		now := time.Now().UTC()
		if database {
			w.LastFailureAt = &now
		}
		m.signals[table].replayFailed = true
		m.checkSpoolLocked(table, now)
	}
}

// FailedWrite is consumed synchronously. Record handles are not stored in
// the spool; only the aggregate inventory survives this handoff.
type FailedWrite struct {
	Started   time.Time
	Preflight bool
	Records   []*Record
}

func (m *Monitor) FinishFailed(table string, n int, f FailedWrite, stock *SpoolStock, usage ...SpoolUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reason := "write_failed"
	if stock != nil {
		m.updateSpoolLocked(table, *stock, 0, usage...)
		m.countLocked(table+"_spooled", uint64(n), time.Now())
		reason = "spooled_for_retry"
		if f.Preflight {
			reason = "preflight_isolated"
		}
	} else {
		r := m.recovery[table]
		if table == "sessions" || r.Status != "disabled" {
			m.countLocked(table+"_spool_dropped", uint64(n), time.Now())
		}
		if f.Preflight {
			reason = "preflight_dropped"
		}
		m.unretainedLocked(table, uint64(n), !f.Preflight)
	}
	m.finishWriteLocked(table, n, time.Since(f.Started), true, f.Preflight)
	for _, r := range f.Records {
		if r != nil && r.monitor == m {
			r.finishLocked("failed", reason)
		}
	}
}

func (m *Monitor) Unretained(table string, n int, attempted bool) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unretainedLocked(table, uint64(n), attempted)
}
