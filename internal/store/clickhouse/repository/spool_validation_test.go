package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

func TestSpoolBadDataKeepsWholeOriginal(t *testing.T) {
	for _, collision := range []bool{false, true} {
		t.Run(fmt.Sprint(collision), func(t *testing.T) {
			root := t.TempDir()
			s, err := OpenSpool[models.Events](root, "events", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			bad := []*models.Events{{Name: "secret"}, {CountryCode: "USA"}}
			if err := new(Events).BatchInsert(t.Context(), bad); err == nil {
				t.Fatal("expected preflight rejection")
			}
			if err := s.Save("secret-token", bad); err != nil {
				t.Fatal(err)
			}
			first := s.files[0]
			src := filepath.Join(s.dir, first.name)
			dst := filepath.Join(s.dir, "quarantine", first.name)
			original, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if collision {
				if err := os.Mkdir(filepath.Dir(dst), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("existing"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Save("next", []*models.Events{{Name: "ok", CountryCode: "US"}}); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)
			insert := func(_ context.Context, rows []*models.Events) error {
				if len(rows) != 1 || rows[0].Name != "ok" {
					t.Fatal("unexpected send")
				}
				return nil
			}
			for _, want := range []int{0, 1} {
				if n, err := s.replay(t.Context(), insert); err != nil || n != want {
					t.Fatalf("replay %d: %v", n, err)
				}
			}
			if log.Len() == 0 || bytes.Contains(log.Bytes(), []byte("secret")) || bytes.Contains(log.Bytes(), []byte("USA")) {
				t.Fatal("unsafe or missing alert")
			}
			if collision {
				if got, err := os.ReadFile(dst); err != nil || string(got) != "existing" || s.used != first.size {
					t.Fatal("collision or accounting")
				}
				dst = src
			} else if s.used != 0 {
				t.Fatal("budget not released")
			}
			if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, original) {
				t.Fatal("lost original")
			}
			reopened, err := OpenSpool[models.Events](root, "events", 1<<20)
			if err != nil || (len(reopened.files) == 1) != collision {
				t.Fatal("wrong restart state", err)
			}
		})
	}
}

func TestSpoolDriverFailuresNeverExpire(t *testing.T) {
	s := twoBatches(t)
	first := s.files[0]
	block := &proto.BlockError{Op: "AppendRow", ColumnName: "country_code", Err: &column.ColumnConverterError{Op: "AppendRow", From: "string", To: "UInt32"}}
	for _, cause := range []error{block, clickhouse.ErrBatchInvalid, &clickhouse.Exception{Code: 60}, &clickhouse.Exception{Code: 53}, context.Canceled, context.DeadlineExceeded, io.EOF, errors.New("country_code exceeds FixedString(2)"), errors.Join(block, io.EOF)} {
		failure := fmt.Errorf("append event: %w", cause)
		for range 5 {
			n, err := s.replay(t.Context(), func(ctx context.Context, rows []*int) error {
				want := clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{"insert_deduplication_token": "first"}))
				if !reflect.DeepEqual(ctx, want) {
					t.Fatal("driver context lost the original token")
				}
				if *rows[0] != 0 {
					t.Fatal("skipped head")
				}
				return failure
			})
			if n != 0 || !errors.Is(err, failure) || len(s.files) != 2 || s.files[0] != first {
				t.Fatal("retired uncertain batch")
			}
		}
	}
}

func TestSpoolDependencyPersistsWithoutPredecessor(t *testing.T) {
	for _, mode := range []string{"interrupted", "full", "io"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			open := func() *Spool[models.Sessions] {
				s, err := OpenSpool[models.Sessions](root, "sessions", 32768)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := open()
			bad := []*models.Sessions{{Sign: 1, Version: 1}, {Sign: 1, SessionId: 1, CountryCode: "USA", URL: strings.Repeat("x", 40000)}}
			if s.CheckBatch(bad) == nil {
				t.Fatal("accepted predecessor")
			}
			switch mode {
			case "full":
				if err := s.Save("large", bad); err == nil || err.Error() != "spool full" {
					t.Fatal(err)
				}
			case "io":
				dir := s.dir
				s.dir = filepath.Join(dir, "absent")
				bad[1].URL = ""
				if err := s.Save("failed", bad); !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				s.dir = dir
			}
			var wg sync.WaitGroup
			for v := uint64(1); v <= 4; v++ {
				rows := []*models.Sessions{{Sign: -1, Version: v}, {Sign: 1, Version: v + 1}}
				if !errors.Is(s.CheckBatch(rows), errDependency) {
					t.Fatal("chain lost")
				}
				wg.Go(func() {
					if err := s.Save(fmt.Sprint(v), rows); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			s = open()
			if len(s.files) != 0 || s.retained == 0 || s.CheckBatch([]*models.Sessions{{Sign: -1, Version: 5}}) == nil {
				t.Fatal("orphan after restart")
			}
			if err := s.Save("healthy", []*models.Sessions{{SessionId: 99, Sign: 1}}); err != nil {
				t.Fatal(err)
			}
			n, err := open().replay(t.Context(), func(ctx context.Context, rows []*models.Sessions) error {
				if len(rows) != 1 || rows[0].SessionId != 99 {
					t.Fatal("orphan replayed")
				}
				return nil
			})
			if n != 1 || err != nil {
				t.Fatal(n, err)
			}
		})
	}
}

func TestSpoolDamagedSessionHistory(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"1-null.json", `[{"sign":1,"version":1},null]`},
		{"invalid.json", `[{"sign":1,"version":1}]`},
		{"1-partial.json", `[{"sign":1,"version":1},`},
		{"1-type.json", `[{"sign":1,"version":1,"start":"oops"}]`},
		{"quarantine/1-old.json", `[{"sign":1,"version":1}]`},
		{"corrupt/1-old.json", `[null,{"sign":1,"version":1}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			open := func() *Spool[models.Sessions] {
				s, err := OpenSpool[models.Sessions](root, "sessions", 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			dir := open().dir
			for name, data := range map[string]string{tc.name: tc.data, "quarantine/2-unreadable.json": "{"} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := open()
			if len(s.files) > 0 {
				if _, err := s.replay(t.Context(), func(context.Context, []*models.Sessions) error { t.Fatal("sent corrupt batch"); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "3-update.json"), []byte(`[{"sign":-1,"version":1},{"sign":1,"version":2}]`), 0600); err != nil {
				t.Fatal(err)
			}
			s = open()
			if _, err := s.replay(t.Context(), func(context.Context, []*models.Sessions) error { t.Fatal("orphan cancellation"); return nil }); err != nil {
				t.Fatal(err)
			}
			if open().CheckBatch([]*models.Sessions{{Sign: -1, Version: 2}}) == nil {
				t.Fatal("second restart lost dependency")
			}
		})
	}
}

func TestSpoolIsolationLimits(t *testing.T) {
	root := t.TempDir()
	s, err := OpenSpool[models.Sessions](root, "sessions", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRejected("bad", []*models.Sessions{{Sign: 1, CountryCode: "bad"}}); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpool[models.Sessions](root, "sessions", s.retained)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save("next", []*models.Sessions{{Sign: 1}}); err == nil {
		t.Fatal("isolation bytes ignored")
	}
	for i := range maxGuardVersions + 2 {
		s.guard.mark(sessionVersion{version: uint64(i)})
	}
	if len(s.guard.missing) != maxGuardVersions || !errors.Is(s.CheckBatch([]*models.Sessions{{Sign: -1, Version: maxGuardVersions + 1}}), errGuardFull) {
		t.Fatal("index overflow failed open")
	}
	if s.CheckBatch([]*models.Sessions{{Sign: 1, SessionId: 8}}) != nil {
		t.Fatal("blocked unrelated insert")
	}
	s.limit = 1 << 20
	if err := s.SaveAttempted("uncertain", []*models.Sessions{{Sign: -1, Version: 99}, {Sign: 1, Version: 100}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.replay(t.Context(), func(context.Context, []*models.Sessions) error { t.Fatal("replayed with incomplete index"); return nil }); !errors.Is(err, errGuardFull) || len(s.files) != 1 {
		t.Fatal("lost uncertain send at capacity", err)
	}
	s, err = OpenSpool[models.Sessions](root, "sessions", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.replay(t.Context(), func(ctx context.Context, rows []*models.Sessions) error {
		want := clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{"insert_deduplication_token": "uncertain"}))
		if !reflect.DeepEqual(ctx, want) || len(rows) != 2 || rows[0].Sign != -1 || rows[1].Version != 100 {
			t.Fatal("changed attempted batch")
		}
		return nil
	})
	if err != nil || n != 2 {
		t.Fatal("did not recover after restart", err)
	}
}

func TestSpoolConfirmedCleanupRetry(t *testing.T) {
	s := twoBatches(t)
	path := filepath.Join(s.dir, s.files[0].name)
	calls := 0
	insert := func(context.Context, []*int) error {
		calls++
		if err := os.Rename(path, path+".hold"); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(path, "child"), 0700); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	for range 2 {
		if _, err := s.replay(t.Context(), insert); err == nil || len(s.files) != 2 {
			t.Fatal("cleanup failure ignored")
		}
	}
	if err := os.Remove(filepath.Join(path, "child")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".hold", path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.replay(t.Context(), insert); err != nil || calls != 1 || len(s.files) != 1 {
		t.Fatal("confirmed batch resent")
	}
}

func TestSpoolSessionDependenciesAcrossRestart(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			testSessionDependencies(t, blocked)
		})
	}
}

func testSessionDependencies(t *testing.T, blocked bool) {
	root := t.TempDir()
	open := func() *Spool[models.Sessions] {
		s, err := OpenSpool[models.Sessions](root, "sessions", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if blocked {
		if err := os.WriteFile(filepath.Join(s.dir, "quarantine"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	bad := []*models.Sessions{{Sign: 1, Version: 1, CountryCode: "USA"}}
	if err := new(Sessions).BatchInsert(t.Context(), bad); err == nil {
		t.Fatal("expected rejection")
	}
	update := []*models.Sessions{{Sign: -1, Version: 1}, {Sign: 1, Version: 2}, {SessionId: 7, Sign: 1, Version: 9}}
	next := []*models.Sessions{{SessionId: 7, Sign: -1, Version: 9}, {SessionId: 7, Sign: 1, Version: 10}}
	independent := []*models.Sessions{{SiteId: 1, Sign: -1, Version: 1}, {SiteId: 1, Sign: 1, Version: 2}}
	for i, rows := range [][]*models.Sessions{next, update, bad, independent} {
		if err := s.Save(fmt.Sprint(i), rows); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		if !blocked || i == 0 {
			s = open()
		}
		n, err := s.replay(t.Context(), func(_ context.Context, rows []*models.Sessions) error {
			if i != 3 || len(rows) != 2 || rows[0].SiteId != 1 {
				t.Fatal("dependent batch sent")
			}
			return nil
		})
		if err != nil || i < 3 && n != 0 || i == 3 && n != 2 {
			t.Fatal(i, n, err)
		}
	}
	s = open()
	if blocked && len(s.files) != 3 || !blocked && len(s.files) != 0 || s.CheckBatch([]*models.Sessions{{SessionId: 7, Sign: -1, Version: 10}}) == nil {
		t.Fatal("lost quarantine history")
	}
	if s.CheckBatch([]*models.Sessions{{SessionId: 7, Sign: -1, Version: 8}}) != nil {
		t.Fatal("unrelated version blocked")
	}
	live := []*models.Sessions{{SessionId: 99, Sign: 1, Version: 1, CountryCode: "USA"}}
	if s.CheckBatch(live) == nil || s.CheckBatch([]*models.Sessions{{SessionId: 99, Sign: -1, Version: 1}}) == nil {
		t.Fatal("live update bypassed guard")
	}
}
