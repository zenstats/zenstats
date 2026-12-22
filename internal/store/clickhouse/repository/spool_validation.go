package repository

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

// Only reject values we can prove cannot be appended locally. A driver's
// BlockError can also mean schema drift; even a server exception from Send
// does not establish that no part of the batch was committed.
func validateBatch[T any](rows []*T) error {
	for _, row := range rows {
		if row == nil {
			return errors.New("empty row")
		}
		var country string
		switch r := any(row).(type) {
		case *models.Events:
			country = r.CountryCode
		case *models.Sessions:
			country = r.CountryCode
		}
		// The FixedString appender can panic on overlong byte strings.
		if len(country) > 2 {
			return errors.New("country_code exceeds FixedString(2)")
		}
	}
	return nil
}

type sessionVersion struct{ site, user, session, version uint64 }

func versionOf(r *models.Sessions) sessionVersion {
	return sessionVersion{r.SiteId, r.UserId, r.SessionId, r.Version}
}

type sessionGuard struct {
	sync.Mutex
	missing map[sessionVersion]bool
	full    bool
}

const maxGuardVersions = 262144

var (
	errDependency = errors.New("depends on quarantined session version")
	errGuardFull  = errors.New("session dependency index full; cancellations paused")
)

func (g *sessionGuard) mark(k sessionVersion) bool {
	if g.full || g.missing[k] {
		return false
	}
	if len(g.missing) >= maxGuardVersions {
		g.full = true
		slog.Error(errGuardFull.Error())
		return false
	}
	if g.missing == nil {
		g.missing = make(map[sessionVersion]bool)
	}
	g.missing[k] = true
	return true
}

// CheckBatch must run in dequeue order, before concurrent session sends.
// If any cancellation lacks its positive row, withhold the entire token,
// including positive rows of other sessions that later batches may cancel.
func (s *Spool[T]) CheckBatch(rows []*T) error {
	err := validateBatch(rows)
	sessions, ok := any(rows).([]*models.Sessions)
	if !ok || s == nil {
		return err
	}
	g := &s.guard
	g.Lock()
	defer g.Unlock()
	if err == nil {
		for _, r := range sessions {
			if r.Sign == -1 && g.full {
				return errGuardFull
			}
			if r.Sign == -1 && g.missing[versionOf(r)] {
				err = errDependency
				break
			}
		}
	}
	if err != nil {
		for _, r := range sessions {
			if r != nil && r.Sign == 1 {
				g.mark(versionOf(r))
			}
		}
	}
	return err
}

// Parse one row at a time, so a truncated tail or a bad field does not hide
// identifiable positives. Only identity fields are needed from a damaged row.
type sessionLinks struct {
	entryIndex         int
	positive, negative []sessionVersion
	invalid            bool
	rows               int
	unreadable         bool
}

func readLinks[T any](r io.Reader) (links sessionLinks) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		links.unreadable = true
		links.invalid = true
		return
	}
	for dec.More() {
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			links.unreadable = true
			links.invalid = true
			return
		}
		var value *T
		if json.Unmarshal(raw, &value) != nil || value == nil {
			links.unreadable = true
			links.invalid = true
			var id struct {
				Site    uint64 `json:"site_id"`
				User    uint64 `json:"user_id"`
				Session uint64 `json:"session_id"`
				Version uint64 `json:"version"`
				Sign    int8   `json:"sign"`
			}
			if json.Unmarshal(raw, &id) == nil && id.Sign == 1 {
				links.positive = append(links.positive, sessionVersion{id.Site, id.User, id.Session, id.Version})
			}
		} else {
			links.rows++
			if validateBatch([]*T{value}) != nil {
				links.invalid = true
			}
			row, ok := any(value).(*models.Sessions)
			if !ok {
				continue
			}
			switch row.Sign {
			case 1:
				links.positive = append(links.positive, versionOf(row))
			case -1:
				links.negative = append(links.negative, versionOf(row))
			}
		}
		if len(links.positive)+len(links.negative) > maxGuardVersions {
			links.unreadable = true
			return
		}
	}
	if _, err := dec.Token(); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		links.unreadable = true
		links.invalid = true
	}
	return
}

func (s *Spool[T]) inspectIsolation(entry spoolEntry, data []byte) spoolEntry {
	entry.size = int64(len(data))
	links := readLinks[T](bytes.NewReader(data))
	entry.rows, entry.unreadable = links.rows, links.unreadable
	if entry.size > maxIndexFile {
		entry.rows = 0
		entry.unreadable = true
	}
	if _, ok := any(new(T)).(*models.Sessions); !ok {
		return entry
	}
	s.guard.Lock()
	defer s.guard.Unlock()
	for _, k := range links.positive {
		s.guard.mark(k)
	}
	return entry
}

const maxIndexFile = 64 << 20

// Concurrent failures can reach disk out of order. Index only version edges,
// then propagate missing positives once per dependent batch, not per pair.
func (s *Spool[T]) scan() error {
	_, sessions := any(new(T)).(*models.Sessions)
	g := &s.guard
	deps := make(map[sessionVersion][]*sessionLinks)
	edges := 0
	var queue []sessionVersion
	mark := func(keys []sessionVersion) {
		for _, k := range keys {
			if g.mark(k) {
				queue = append(queue, k)
			}
		}
	}
	for _, folder := range []string{"corrupt", "quarantine", ""} {
		dir := filepath.Join(s.dir, folder)
		err := walkSpool(dir, func(info os.FileInfo) error {
			name := info.Name()
			if !strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".json.blocked") {
				return nil
			}
			isolated := folder != "" || strings.HasSuffix(name, ".json.blocked")
			if isolated {
				s.retained += info.Size()
			} else if strings.HasSuffix(name, ".json") {
				if len(s.files) >= maxQueuedFiles {
					return errors.New("spool queue file limit exceeded")
				}
				s.used += info.Size()
			} else {
				return nil
			}
			entry := spoolEntry{name: name, size: info.Size(), unreadable: true}
			defer func() {
				if isolated {
					s.inventory(entry, true, 1)
				} else {
					s.files = append(s.files, entry)
				}
			}()
			if info.Size() > maxIndexFile {
				if !sessions {
					return nil
				}
				g.full = true
				slog.Error("oversized session spool record; cancellations paused")
				return nil
			}
			f, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				if !sessions {
					return nil
				}
				g.full = true
				slog.Error("session spool record inaccessible; cancellations paused")
				return nil
			}
			links := readLinks[T](io.LimitReader(f, maxIndexFile))
			entry.rows, entry.unreadable = links.rows, links.unreadable
			if err := f.Close(); err != nil {
				return err
			}
			_, valid := spoolToken(name)
			entry.isolated = !valid || links.invalid || (links.rows == 0 && !links.unreadable)
			if !sessions || g.full {
				return nil
			}
			if len(links.positive)+len(links.negative) > maxGuardVersions {
				g.full = true
				slog.Error(errGuardFull.Error())
			} else if isolated || !valid || links.invalid {
				if links.invalid && isolated {
					slog.Warn("damaged or rejected session spool record; retaining identifiable versions")
				}
				mark(links.positive)
			} else if len(links.negative) > 0 {
				links.entryIndex = len(s.files)
				edges += len(links.positive) + len(links.negative)
				if edges > maxGuardVersions*4 {
					g.full = true
					slog.Error(errGuardFull.Error())
					return nil
				}
				for _, k := range links.negative {
					deps[k] = append(deps[k], &links)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for len(queue) > 0 && !g.full {
		k := queue[0]
		queue = queue[1:]
		for _, links := range deps[k] {
			s.files[links.entryIndex].isolated = true
			mark(links.positive)
			links.positive = nil
		}
	}
	// A failed move leaves an isolated original at the queue root. Retry
	// housekeeping, but don't publish that old rejection as a new failure.
	for _, entry := range s.files {
		s.inventory(entry, entry.isolated, 1)
	}
	return nil
}
