package sql

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zenstats/zenstats/internal/service/stats/types"
)

func TestFilterOperatorRegressions(t *testing.T) {
	for _, op := range []string{"is_not", "contains", "contains_not", "matches", "matches_not", "matches_wildcard", "matches_wildcard_not"} {
		t.Run("event_name_"+op, func(t *testing.T) {
			wb := NewWhereBuilder("1")
			if err := wb.AddFilter("events", &types.Filter{Operator: op, Dimension: "event:name", Values: []any{"signup"}}); err != nil {
				t.Fatal(err)
			}
			condition, _ := wb.Build()
			if condition == "name = ?" {
				t.Fatalf("%s was reduced to equality", op)
			}
			if strings.Contains(op, "not") && !strings.Contains(condition, "NOT") {
				t.Fatalf("exclusion lost: %s", condition)
			}
		})
	}
	for _, tc := range []struct {
		pattern, value string
		match          bool
	}{
		{"/docs/*", "/docs/intro", true}, {"*/docs", "/a/docs", true}, {"*docs*", "/a/docs/b", true},
		{"*", "/anything", true}, {"/file?.txt", "/file1.txt", true}, {"/docs/*", "/other", false},
		{"/a.b", "/axb", false},
	} {
		if got := regexp.MustCompile(wildcardToRegex(tc.pattern)).MatchString(tc.value); got != tc.match {
			t.Errorf("pattern=%q value=%q match=%v", tc.pattern, tc.value, got)
		}
	}
	wb := NewWhereBuilder("1")
	if err := wb.AddFilter("events", &types.Filter{Operator: "matches_wildcard", Dimension: "event:page", Values: []any{"/DOCS/*"}, Modifiers: map[string]string{"case_sensitive": "false"}}); err != nil {
		t.Fatal(err)
	}
	_, args := wb.Build()
	if !regexp.MustCompile(args[0].([]string)[0]).MatchString("/docs/intro") {
		t.Fatal("case-insensitive wildcard did not normalize pattern")
	}
}

func TestCrossTableFiltersKeepScopeAndBooleanTree(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ metric, dimension, value string }{
		{"bounce_rate", "event:name", "signup"}, {"pageviews", "visit:entry_page", "/landing"},
		{"pageviews", "visit:exit_page_hostname", "example.com"},
	} {
		q := &types.Query{SiteID: "42", Metrics: []string{tc.metric}, Timezone: "UTC", Now: now, UTCTimeRange: types.TimeRange{Start: now.Add(-time.Hour), End: now}, Filters: []*types.Filter{{Operator: "is", Dimension: tc.dimension, Values: []any{tc.value}}}}
		statement, args, err := NewQueryBuilder().Build(q, &types.Site{ID: "42", Timezone: "UTC"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(statement, "(user_id, session_id) IN (SELECT user_id, session_id FROM") {
			t.Fatalf("missing membership filter: %s", statement)
		}
		found := false
		sites := 0
		for _, arg := range args {
			if arg == tc.value {
				found = true
			}
			if arg == "42" {
				sites++
			}
		}
		if !found || sites < 2 {
			t.Fatalf("foreign predicate or tenant scope lost: %v", args)
		}
	}
	wb := NewWhereBuilder("42")
	wb.FilterSiteTimeRange("events", now.Add(-time.Hour), now)
	err := wb.AddFilter("events", &types.Filter{Operator: "or", SubFilters: []*types.Filter{
		{Operator: "is", Dimension: "event:name", Values: []any{"signup"}},
		{Operator: "is", Dimension: "visit:entry_page", Values: []any{"/landing"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	condition, args := wb.Build()
	if !strings.Contains(condition, " OR ") || !strings.Contains(condition, "FROM sessions WHERE") || !strings.Contains(condition, "HAVING sum(sign) > 0") || len(args) < 7 {
		t.Fatalf("mixed OR lost scope or branch: %s %v", condition, args)
	}
}

func TestSessionsFinalRouting(t *testing.T) {
	qb := NewQueryBuilder()
	site := &types.Site{ID: "42", Timezone: "UTC"}
	nested := func(dim string) []*types.Filter {
		return []*types.Filter{{Operator: "and", SubFilters: []*types.Filter{
			{Operator: "or", SubFilters: []*types.Filter{{Operator: "is", Dimension: dim, Values: []any{"/x"}}}},
		}}}
	}
	for _, tc := range []struct {
		dim, filter, override string
		final                 bool
	}{
		{"time:day", "visit:entry_page", "", false},
		{"visit:country", "", "", false},
		{"visit:entry_page", "", "", false},
		{"visit:exit_page", "", "", true},
		{"visit:exit_page_hostname", "", "", true},
		{"visit:entry_page", "", "exit_page", true},
		{"time:day", "visit:exit_page", "", true},
		{"time:day", "visit:exit_page_hostname", "", true},
	} {
		q := &types.Query{SiteID: site.ID, Metrics: []string{"visits"}, Dimensions: []string{tc.dim}, SessionPageColumn: tc.override}
		if tc.filter != "" {
			q.Filters = nested(tc.filter)
		}
		for _, build := range []func(*types.Site, *types.Query) (string, []any, error){qb.buildSessionsQuery, qb.buildSessionsSmearedQuery} {
			sql, _, err := build(site, q)
			if err != nil || !strings.Contains(sql, "FROM sessions s") || strings.Contains(sql, "FROM sessions s FINAL") != tc.final {
				t.Errorf("%+v: %s %v", tc, sql, err)
			}
		}
	}
	for _, dim := range []string{"visit:entry_page", "visit:exit_page", "visit:exit_page_hostname"} {
		wb := NewWhereBuilder(site.ID)
		if err := wb.addSessionMembership("sessions", nested(dim)[0], false); err != nil {
			t.Fatal(err)
		}
		sql, _ := wb.Build()
		if strings.Contains(sql, "sign = 1") || !strings.Contains(sql, "GROUP BY user_id, session_id HAVING sum(sign) > 0") {
			t.Errorf("%s: %s", dim, sql)
		}
	}
}

func TestSessionSubqueryLatestExit(t *testing.T) {
	sql, _, err := NewQueryBuilder().buildSessionSubquery(&types.Query{SiteID: "42", Dimensions: []string{"visit:exit_page", "visit:exit_page_hostname"}})
	if err != nil || !strings.Contains(sql, "FROM sessions FINAL") {
		t.Fatalf("%s %v", sql, err)
	}
	for _, part := range []string{"argMax(exit_page, version)", "argMax(hostname, version) as exit_page_hostname", "sign = 1 GROUP BY user_id, session_id"} {
		if !strings.Contains(sql, part) {
			t.Errorf("missing %s: %s", part, sql)
		}
	}
}

func TestEventDimensionsAvoidUnnecessarySessionJoins(t *testing.T) {
	qb := NewQueryBuilder()
	for _, dim := range []string{"visit:country", "visit:browser", "visit:device", "visit:utm_source"} {
		q := &types.Query{SiteID: "42", Metrics: []string{"pageviews"}, Dimensions: []string{dim}}
		sql, _, err := qb.Build(q, &types.Site{ID: q.SiteID, Timezone: "UTC"})
		if err != nil || strings.Contains(sql, "FROM sessions") || !strings.Contains(sql, "FROM events") {
			t.Errorf("%s: %s %v", dim, sql, err)
		}
	}
}
