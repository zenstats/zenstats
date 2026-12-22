package repository

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

func TestSpoolLongOutage(t *testing.T) {
	t.Run("events", func(t *testing.T) {
		outage(t, "events", [][]*models.Events{
			{{Name: "a"}, {Name: "b"}},
			{{Name: "c"}},
		})
	})
	t.Run("sessions", func(t *testing.T) {
		outage(t, "sessions", [][]*models.Sessions{
			{{SessionId: 7, Sign: 1, Version: 1}},
			{{SessionId: 7, Sign: -1, Version: 1}, {SessionId: 7, Sign: 1, Version: 2}},
		})
	})
}

func outage[T any](t *testing.T, table string, batches [][]*T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		tokens := []string{"first-token", "second-token"}
		var bytes int64
		for _, rows := range batches {
			data, err := json.Marshal(rows)
			if err != nil {
				t.Fatal(err)
			}
			bytes += int64(len(data))
		}
		m := ingestion.NewMonitor()
		open := func() *Spool[T] {
			s, err := OpenMonitoredSpool[T](root, table, bytes, m)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		s := open()
		for i, rows := range batches {
			if err := s.SaveAttempted(tokens[i], rows); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
		if err := s.SaveAttempted("overflow", batches[0]); err == nil {
			t.Fatal("overwrote a full spool")
		}
		attempts, confirmed := 0, 0
		recoverAt := time.Now().Add(24*time.Hour + time.Minute)
		insert := func(ctx context.Context, rows []*T) error {
			attempts++
			if confirmed >= len(batches) || !reflect.DeepEqual(rows, batches[confirmed]) {
				t.Error("lost FIFO, changed a row, or split a batch")
				return errors.New("bad batch")
			}
			// Compare the actual driver options inherited by the replay callback,
			// not just the filename or an application-side context key.
			clickhouse.Context(ctx, func(got *clickhouse.QueryOptions) error {
				var want clickhouse.QueryOptions
				clickhouse.WithSettings(clickhouse.Settings{"insert_deduplication_token": tokens[confirmed]})(&want)
				if !reflect.DeepEqual(*got, want) {
					t.Error("replay changed the driver token")
				}
				return nil
			})
			if time.Now().Before(recoverAt) {
				return context.DeadlineExceeded
			}
			confirmed++
			return nil
		}
		stop := make(chan struct{})
		go s.Run(t.Context(), stop, insert)
		time.Sleep(24 * time.Hour)
		close(stop)
		synctest.Wait()
		before := m.Snapshot()
		h := before.SpoolHealth[table]
		if attempts != 5760 || confirmed != 0 || before.Counters[table+"_spool_retry_failed"] != 5760 ||
			h.UsedBytes != bytes || h.Alerts["capacity"] != "critical" || h.Alerts["backlog"] != "warning" || h.Alerts["replay"] != "critical" ||
			before.Recovery[table].Stock.PendingBatches != 2 || before.Recovery[table].SinceStart.RecoveredRows != 0 {
			t.Fatal(attempts, confirmed, h, before.Recovery[table])
		}

		m = ingestion.NewMonitor()
		s = open()
		restarted := m.Snapshot()
		if restarted.Recovery[table].Stock.PendingRows != 3 || restarted.SpoolHealth[table].OldestPendingSeconds < 86400 || restarted.Counters[table+"_spool_retry_failed"] != 0 {
			t.Fatal("restart lost inventory or invented historical attempts")
		}
		stop = make(chan struct{})
		go s.Run(t.Context(), stop, insert)
		time.Sleep(time.Minute)
		synctest.Wait()
		if m.Snapshot().Counters[table+"_spool_retry_failed"] != 4 {
			t.Fatal("restarted queue skipped the failing head")
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		mid := m.Snapshot()
		if mid.Recovery[table].SinceStart.RecoveredBatches != 1 || mid.Recovery[table].Stock.PendingRows != len(batches[1]) || mid.SpoolHealth[table].Alerts["backlog"] != "warning" || len(mid.SpoolHealth[table].Alerts) != 1 {
			t.Fatal("first recovery did not preserve the aged successor", mid.SpoolHealth[table])
		}
		time.Sleep(30 * time.Second)
		close(stop)
		synctest.Wait()
		after := m.Snapshot()
		r := after.Recovery[table]
		if attempts != 5766 || confirmed != 2 || r.Stock.PendingBatches != 0 || r.SinceStart.RecoveredBatches != 2 || r.SinceStart.RecoveredRows != 3 ||
			after.SpoolHealth[table].UsedBytes != 0 || len(after.SpoolHealth[table].Alerts) != 0 || after.Writers[table].WrittenRows != 0 || after.Counters["persisted"] != 0 {
			t.Fatal(attempts, confirmed, r, after.SpoolHealth[table])
		}
	})
}
