package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zenstats/zenstats/internal/ingestion"
)

type spoolEntry struct {
	name string
	size int64
}

// Spool is a per-table failed-batch queue. One API process owns its data directory.
// The file name carries the original token; replays never change batch boundaries.
type Spool[T any] struct {
	mu          sync.Mutex
	dir, table  string
	limit, used int64
	files       []spoolEntry
}

func OpenSpool[T any](root, table string, limit int64) (*Spool[T], error) {
	if limit <= 0 {
		return nil, nil
	}
	s := &Spool[T]{dir: filepath.Join(root, "failed-batches", table), table: table, limit: limit}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		s.files = append(s.files, spoolEntry{name: entry.Name(), size: info.Size()})
		s.used += info.Size()
	}
	return s, nil
}

func validSpoolToken(token string) bool {
	return filepath.IsLocal(token) && filepath.Base(token) == token && token != "."
}

func (s *Spool[T]) Save(token string, rows []*T) error {
	if s == nil {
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
	if int64(len(data)) > s.limit-s.used {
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
	if err = os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	s.used += int64(len(data))
	s.files = append(s.files, spoolEntry{name: name, size: int64(len(data))})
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
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.pop()
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var rows []*T
	err = json.Unmarshal(data, &rows)
	stamp, token, ok := strings.Cut(strings.TrimSuffix(entry.name, ".json"), "-")
	_, stampErr := strconv.ParseUint(stamp, 10, 63)
	if err == nil && (!ok || stampErr != nil || !validSpoolToken(token) || len(rows) == 0) {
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
		dir := filepath.Join(s.dir, "corrupt")
		moveErr := os.MkdirAll(dir, 0700)
		if moveErr == nil {
			moveErr = os.Rename(path, filepath.Join(dir, entry.name))
		}
		// Even if quarantine is unavailable, leave the original for inspection
		// and keep this process's queue moving.
		if moveErr != nil && !errors.Is(moveErr, os.ErrNotExist) {
			slog.Error("cannot quarantine corrupt spool file", "path", path, "error", moveErr)
		} else if moveErr == nil {
			slog.Error("quarantined corrupt spool file", "table", s.table, "file", entry.name, "error", err)
		}
		s.pop()
		return 0, nil
	}
	// Keep the head until cleanup succeeds: session deltas depend on FIFO.
	if err := insert(WithBatchToken(ctx, token), rows); err != nil {
		return 0, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	s.pop()
	return len(rows), nil
}

func (s *Spool[T]) pop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used -= s.files[0].size
	s.files[0] = spoolEntry{}
	if len(s.files) == 1 {
		s.files = s.files[:0]
	} else {
		s.files = s.files[1:]
	}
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
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			n, err := s.replay(attempt, insert)
			cancel()
			delay := time.Second
			if err != nil {
				slog.Error("failed to replay ClickHouse batch; retained on disk", "table", s.table, "error", err)
				ingestion.Default.Count(s.table+"_spool_retry_failed", 1)
				delay = 15 * time.Second
			} else if n > 0 {
				ingestion.Default.Count(s.table+"_spool_recovered", n)
			}
			timer.Reset(delay)
		}
	}
}
