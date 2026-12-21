package repository

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

func TestFailedBatchRestartAndReplay(t *testing.T) {
	root := t.TempDir()
	open := func() *Spool[models.Sessions] {
		s, err := OpenSpool[models.Sessions](root, "sessions", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	rows := []*models.Sessions{{Sign: -1, Version: 41, SessionId: 1<<63 + 3}, {Sign: 1, Version: 42, SessionId: 1<<63 + 3}}
	if err := s.Save("stable-token", rows); err != nil {
		t.Fatal(err)
	}
	s = open()
	if len(s.files) != 1 || s.used == 0 {
		t.Fatal("missing batch after restart")
	}
	s.limit = s.used
	if err := s.Save("second", rows); err == nil {
		t.Fatal("disk budget not enforced")
	}
	failed := errors.New("offline")
	if _, err := s.replay(context.Background(), func(context.Context, []*models.Sessions) error { return failed }); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	s = open()
	n, err := s.replay(context.Background(), func(_ context.Context, got []*models.Sessions) error {
		if len(got) != 2 || got[0].SessionId != rows[0].SessionId || got[0].Sign != -1 || got[1].Version != 42 {
			t.Fatalf("bad replay: %+v", got)
		}
		return nil
	})
	if err != nil || n != 2 || s.used != 0 || len(open().files) != 0 {
		t.Fatalf("replay %d: %v", n, err)
	}
}

func TestSpoolRetainsCorruptBatchWithoutBlocking(t *testing.T) {
	s, err := OpenSpool[models.Events](t.TempDir(), "events", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.dir+"/1-invalid.json", []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpool[models.Events](s.dir+"/../..", "events", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save("valid", []*models.Events{{Name: "pageview"}}); err != nil {
		t.Fatal(err)
	}
	insert := func(_ context.Context, rows []*models.Events) error { return nil }
	if n, err := s.replay(context.Background(), insert); err != nil || n != 0 || len(s.files) != 1 || s.used != s.files[0].size {
		t.Fatalf("invalid JSON not retired: %d %v, used=%d", n, err, s.used)
	}
	if data, err := os.ReadFile(filepath.Join(s.dir, "corrupt", "1-invalid.json")); err != nil || string(data) != "{" {
		t.Fatalf("missing quarantine: %q %v", data, err)
	}
	if n, err := s.replay(context.Background(), insert); err != nil || n != 1 || len(s.files) != 0 || s.used != 0 {
		t.Fatalf("blocked replay: %d %v", n, err)
	}
}

func twoBatches(t *testing.T) *Spool[int] {
	t.Helper()
	s, err := OpenSpool[int](t.TempDir(), "sessions", 1024)
	if err != nil {
		t.Fatal(err)
	}
	for i, token := range []string{"first", "second"} {
		if err := s.Save(token, []*int{&i}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestSpoolRetryFIFO(t *testing.T) {
	s := twoBatches(t)
	offline := errors.New("offline")
	for i, want := range []int{0, 0, 1} {
		n, err := s.replay(context.Background(), func(_ context.Context, rows []*int) error {
			if *rows[0] != want {
				t.Fatalf("attempt %d: got %d, want %d", i, *rows[0], want)
			}
			if i == 0 {
				return offline
			}
			return nil
		})
		if i == 0 && !errors.Is(err, offline) || i > 0 && (n != 1 || err != nil) {
			t.Fatalf("attempt %d: %d %v", i, n, err)
		}
	}
}

func TestSpoolExternalDeletion(t *testing.T) {
	s := twoBatches(t)
	removeHead := func() {
		if err := os.Remove(filepath.Join(s.dir, s.files[0].name)); err != nil {
			t.Fatal(err)
		}
	}
	removeHead()
	insert := func(_ context.Context, rows []*int) error {
		if *rows[0] != 1 {
			t.Fatal("replayed deleted file")
		}
		removeHead()
		return nil
	}
	if n, err := s.replay(context.Background(), insert); n != 0 || err != nil || len(s.files) != 1 || s.used != s.files[0].size {
		t.Fatalf("missing file: %d %v used=%d", n, err, s.used)
	}
	if n, err := s.replay(context.Background(), insert); n != 1 || err != nil || len(s.files) != 0 || s.used != 0 {
		t.Fatalf("cleanup: %d %v used=%d", n, err, s.used)
	}
}
