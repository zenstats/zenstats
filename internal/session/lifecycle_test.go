package session

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

func testLifecycleManager() *SessionManager {
	return &SessionManager{cache: expirable.NewLRU[string, *models.Sessions](10, nil, sessionCacheTTL), writeBuffer: NewWriteBuffer(context.Background(), 1000, time.Hour)}
}

func TestColdSessionUsesOnlyMemory(t *testing.T) {
	sm := testLifecycleManager()
	event := &models.Events{SiteId: 1, UserId: 2, Name: "engagement", Timestamp: time.Now()}
	if got, err := sm.handleEvent(event, nil); err != nil || got != nil || sm.findSession(event) != nil {
		t.Fatalf("engagement should not create a session: %v, %v", got, err)
	}
	event.Name = "pageview"
	first, err := sm.handleEvent(event, nil)
	if err != nil || first == nil || sm.findSession(event) != first {
		t.Fatalf("cold pageview: %v, %v", first, err)
	}
	sm.cache.Purge()
	event.Timestamp = event.Timestamp.Add(time.Minute)
	next, err := sm.handleEvent(event, sm.findSession(event))
	if err != nil || next == nil || next.SessionId != first.SessionId || next.PageViews != 2 {
		t.Fatalf("pending state not reused: %v, %v", next, err)
	}
	event.Timestamp = event.Timestamp.Add(31 * time.Minute)
	fresh, err := sm.handleEvent(event, sm.findSession(event))
	if err != nil || fresh == nil || fresh.SessionId == first.SessionId {
		t.Fatalf("expired session reused: %v, %v", fresh, err)
	}
}

func TestEngagementCoalescesWithoutLosingDuration(t *testing.T) {
	sm := testLifecycleManager()
	start := time.Now()
	e := &models.Events{SiteId: 1, UserId: 1, Name: "pageview", Timestamp: start}
	for i, name := range []string{"pageview", "engagement", "engagement", "pageview", "engagement"} {
		e.Name = name
		e.Timestamp = start.Add(time.Duration(i) * time.Second)
		if _, err := sm.handleEvent(e, sm.findSession(e)); err != nil {
			t.Fatal(err)
		}
	}
	if len(sm.writeBuffer.buffer) != 1 {
		t.Fatal("expected one consolidated row")
	}
	row := sm.writeBuffer.buffer[0]
	if row.Sign != 1 || row.Duration != 4 || row.PageViews != 2 || row.Events != 2 || row.IsBounce != 0 {
		t.Fatalf("bad consolidated session: %+v", row)
	}
}

func TestSessionInactivityUsesEventTime(t *testing.T) {
	start := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	session := &models.Sessions{Start: start, Timestamp: start.Add(time.Minute)}
	for _, tc := range []struct {
		offset time.Duration
		want   bool
	}{
		{29 * time.Minute, true}, {30 * time.Minute, true}, {31 * time.Minute, false}, {45 * time.Minute, false},
	} {
		if got := sessionContainsEvent(session, session.Timestamp.Add(tc.offset)); got != tc.want {
			t.Errorf("gap=%s contains=%v", tc.offset, got)
		}
	}
	if sessionContainsEvent(session, start.Add(-time.Second)) {
		t.Fatal("late event was attached to a session starting later")
	}
	sm := testLifecycleManager()
	sm.writeBuffer.Add(&models.Sessions{SessionId: 1, SiteId: 1, UserId: 1, Sign: 1, Version: 1, Start: start, Timestamp: start})
	if got := sm.writeBuffer.FindPendingAt(1, 1, start.Add(45*time.Minute)); got != nil {
		t.Fatal("expired pending session was restored")
	}
}

func TestLateEventsPreserveSessionEndAndCache(t *testing.T) {
	sm := testLifecycleManager()
	start := time.Now().Add(-20 * time.Minute)
	old := sm.newSession(&models.Events{SiteId: 1, UserId: 1, Name: "pageview", Timestamp: start, PathName: "/entry"})
	old.Timestamp = start.Add(10 * time.Minute)
	old.Duration = 600
	old.ExitPage = "/latest"
	old.IsBounce = 0
	sm.writeBuffer.Add(old)
	late := &models.Events{SiteId: 1, UserId: 1, Name: "pageview", Timestamp: start.Add(5 * time.Minute), PathName: "/older"}
	current := sm.newSession(&models.Events{SiteId: 1, UserId: 1, Name: "pageview", Timestamp: time.Now().Add(time.Hour)})
	sm.updateSessionCache(current)
	got, err := sm.handleEvent(late, current)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionId != old.SessionId || got.Duration != 600 || got.ExitPage != "/latest" || !got.Timestamp.Equal(old.Timestamp) || got.PageViews != old.PageViews+1 {
		t.Fatalf("late event corrupted session: %+v", got)
	}
	if cached := sm.findSession(late); cached.SessionId != current.SessionId {
		t.Fatal("late event replaced current session cache")
	}
	engagement := sm.updateSession(got, &models.Events{Name: "engagement", Timestamp: start.Add(3 * time.Minute)})
	if engagement.Duration != 600 || engagement.ExitPage != "/latest" {
		t.Fatal("late engagement regressed duration or exit page")
	}
}

func TestEngagementPreservesBounceAndTombstoneVersion(t *testing.T) {
	sm := testLifecycleManager()
	now := time.Now()
	old := sm.newSession(&models.Events{SiteId: 1, UserId: 1, Name: "pageview", Timestamp: now.Add(-time.Minute)})
	got, err := sm.handleEvent(&models.Events{SiteId: 1, UserId: 1, Name: "engagement", Interactive: true, Timestamp: now}, old)
	if err != nil {
		t.Fatal(err)
	}
	if got.IsBounce != 1 || got.PageViews != 1 || got.Events != 1 {
		t.Fatalf("engagement changed bounce/pageview semantics: %+v", got)
	}
	if len(sm.writeBuffer.buffer) != 2 || sm.writeBuffer.buffer[0].Sign != -1 || sm.writeBuffer.buffer[0].Version != old.Version || got.Version <= old.Version {
		t.Fatal("session update did not produce matching tombstone and newer state")
	}
}
