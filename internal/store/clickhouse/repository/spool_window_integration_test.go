package repository

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/zenstats/zenstats/internal/ingestion"
	"github.com/zenstats/zenstats/internal/store/clickhouse/models"
)

// ZENSTATS_TEST_SPOOL_DOCKER=1 go test -race -count=1 -v ./internal/store/clickhouse/repository -run '^TestSpoolDedupWindow$'
// No database address is accepted. Use only a locally cached, disposable server.
func TestSpoolDedupWindow(t *testing.T) {
	if testing.Short() || os.Getenv("ZENSTATS_TEST_SPOOL_DOCKER") != "1" {
		t.Skip("opt in to an isolated local ClickHouse container")
	}
	opts := spoolTestServer(t)
	for _, window := range []int{1000, 2} {
		t.Run(fmt.Sprintf("window_%d", window), func(t *testing.T) {
			testWindow(t, opts, window)
		})
	}
}

func spoolTestServer(t *testing.T) clickhouse.Options {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	endpoint, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	host := strings.TrimSpace(string(endpoint))
	if err != nil || !strings.HasPrefix(host, "unix:///") {
		t.Fatal("local Docker Unix socket required")
	}
	docker := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "docker", append([]string{"--host", host}, args...)...)
	}
	const image = "clickhouse/clickhouse-server:25.11.5.8-alpine"
	name := "zenstats-spool-" + strings.ToLower(rand.Text())
	password := rand.Text()
	run := docker(ctx, "run", "--detach", "--rm", "--pull=never", "--name", name,
		"--tmpfs", "/var/lib/clickhouse:rw,size=1g", "--tmpfs", "/var/log/clickhouse-server:rw,size=128m",
		"--publish", "127.0.0.1::9000", "--env", "CLICKHOUSE_USER=spool_test", "--env", "CLICKHOUSE_PASSWORD", image)
	run.Env = append(os.Environ(), "CLICKHOUSE_PASSWORD="+password)
	if err := run.Run(); err != nil {
		t.Fatalf("start disposable %s: %v", image, err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := docker(cleanup, "stop", "--time", "5", name).Run(); err != nil {
			t.Errorf("stop disposable ClickHouse: %v", err)
		}
	})
	port, err := docker(ctx, "port", name, "9000/tcp").Output()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.TrimSpace(string(port))
	ip, _, err := net.SplitHostPort(addr)
	if err != nil || ip != "127.0.0.1" {
		t.Fatal("expected a loopback-only published port")
	}
	opts := clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "spool_test", Password: password, Database: "default"}, DialTimeout: time.Second, ReadTimeout: 5 * time.Second}
	conn, err := clickhouse.Open(&opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var version string
	for conn.QueryRow(ctx, "SELECT version()").Scan(&version) != nil {
		select {
		case <-ctx.Done():
			t.Fatal("temporary ClickHouse did not start")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !strings.HasPrefix(version, "25.11.") {
		t.Fatal("unexpected ClickHouse version", version)
	}
	t.Log("ClickHouse", version)
	for _, db := range []string{"window_1000", "window_2"} {
		if err := conn.Exec(ctx, "CREATE DATABASE "+db); err != nil {
			t.Fatal(err)
		}
	}
	return opts
}

// Use the production insert column types and sorting keys, without the
// GeoIP dictionary aliases or TTLs. No merges: count actual submitted rows.
func testWindow(t *testing.T, opts clickhouse.Options, window int) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	opts.Auth.Database = fmt.Sprintf("window_%d", window)
	conn, err := clickhouse.Open(&opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	common := `timestamp DateTime, site_id UInt64, user_id UInt64, session_id UInt64,
 url String, hostname String, pathname String, referrer String, referrer_source String,
 operating_system LowCardinality(String), screen_size LowCardinality(String),
 utm_medium String, utm_source String, utm_content String, utm_term String, utm_campaign String,
 browser LowCardinality(String), browser_version String, user_agent String,
 operating_system_version LowCardinality(String), ipv4 IPv4, country_code FixedString(2),
 continent_geoname_id String, city_geoname_id String, coordinates Tuple(Float64,Float64),
 ipv6 IPv6, channel LowCardinality(String),`
	setting := fmt.Sprintf(" SETTINGS non_replicated_deduplication_window=%d", window)
	for _, query := range []string{
		"CREATE TABLE events (" + common + ` name LowCardinality(String), "meta.key" Array(String), "meta.value" Array(String),
  engagement_time UInt32, scroll_depth UInt8, revenue Nullable(Float64), revenue_currency LowCardinality(String))
  ENGINE=MergeTree PARTITION BY toYYYYMM(timestamp) ORDER BY (site_id,toDate(timestamp),name,user_id,timestamp)` + setting,
		"CREATE TABLE sessions (" + common + ` start DateTime, version UInt64, sign Int8, is_bounce UInt8,
  entry_page String, exit_page String, pageviews Int32, events Int32, duration UInt32,
  "entry_meta.key" Array(String), "entry_meta.value" Array(String))
  ENGINE=VersionedCollapsingMergeTree(sign,version) PARTITION BY toYYYYMM(start)
  ORDER BY (site_id,toDate(start),user_id,session_id)` + setting,
		"SYSTEM STOP MERGES events", "SYSTEM STOP MERGES sessions",
	} {
		if err := conn.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	events := &Events{conn: conn}
	sessions := &Sessions{conn: conn}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	event := func(id uint64, name string) *models.Events {
		return &models.Events{Timestamp: at, SiteId: 1, UserId: 1, SessionId: id, Name: name}
	}
	state := func(id, v uint64, sign int8, views int32) *models.Sessions {
		return &models.Sessions{Timestamp: at, Start: at, SiteId: 1, UserId: 1, SessionId: id, Version: v, Sign: sign, PageViews: views}
	}
	if err := sessions.BatchInsert(WithBatchToken(ctx, "seed"), []*models.Sessions{state(7, 1, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	replayEvents := loseACK(t, ctx, "events", []*models.Events{event(7, "a"), event(7, "b")}, events.BatchInsert)
	replaySessions := loseACK(t, ctx, "sessions", []*models.Sessions{state(7, 1, -1, 1), state(7, 2, 1, 3)}, sessions.BatchInsert)
	check := func(stage string, copies uint64) {
		t.Helper()
		var a, b, negative, positive uint64
		var views int64
		if err := conn.QueryRow(ctx, "SELECT countIf(name='a'),countIf(name='b') FROM events WHERE session_id=7").Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRow(ctx, "SELECT countIf(sign=-1 AND version=1),countIf(sign=1 AND version=2),sum(sign*pageviews) FROM sessions WHERE session_id=7").Scan(&negative, &positive, &views); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: events=%d, -v1=%d, +v2=%d, signed pageviews=%d", stage, a+b, negative, positive, views)
		if a != copies || b != copies || negative != copies || positive != copies || views != 1+2*int64(copies) {
			t.Fatal("unexpected replay effect")
		}
	}
	check("committed without application ACK", 1)
	replayEvents(false)
	replaySessions(false)
	check("immediate retry with another lost ACK", 1)
	// Same block traffic for both tables in both databases.
	// Distinct tokens and data advance the block window, not a wall-clock sleep.
	for i := range 8 {
		id := uint64(i + 100)
		tok := fmt.Sprintf("advance-%d", i)
		if err := events.BatchInsert(WithBatchToken(ctx, tok), []*models.Events{event(id, tok)}); err != nil {
			t.Fatal(err)
		}
		if err := sessions.BatchInsert(WithBatchToken(ctx, tok), []*models.Sessions{state(id, 1, 1, 1)}); err != nil {
			t.Fatal(err)
		}
	}
	replayEvents(true)
	replaySessions(true)
	copies := uint64(1)
	if window == 2 {
		copies = 2
	}
	check("after 8 intervening blocks and original-token replay", copies)
}

func loseACK[T any](t *testing.T, ctx context.Context, table string, rows []*T, insert func(context.Context, []*T) error) func(bool) {
	t.Helper()
	root := t.TempDir()
	open := func() *Spool[T] {
		s, err := OpenMonitoredSpool[T](root, table, 1<<20, ingestion.NewMonitor())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := open().SaveAttempted("original-"+table, rows); err != nil {
		t.Fatal(err)
	}
	// Deterministically discard the successful Send result at the spool boundary.
	withoutACK := func(ctx context.Context, batch []*T) error {
		if err := insert(ctx, batch); err != nil {
			t.Fatal(err)
		}
		return context.DeadlineExceeded
	}
	replay := func(ack bool) {
		t.Helper()
		if !ack {
			n, err := open().replay(ctx, withoutACK)
			if n != 0 || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("expected missing ACK", err)
			}
			return
		}
		n, err := open().replay(ctx, insert)
		if err != nil || n != len(rows) || len(open().files) != 0 {
			t.Fatal("failed to replay original batch", n, err)
		}
	}
	replay(false)
	return replay
}
