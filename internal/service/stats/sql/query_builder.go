package sql

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/zenstats/zenstats/internal/service/stats/types"
)

// QueryBuilder builds SQL queries based on the analytics query specification
type QueryBuilder struct {
	fragmentGenerator *SQLFragmentGenerator
	// timezone 为站点时区（IANA 名，如 Asia/Shanghai）。时间维度分桶时用它把
	// UTC timestamp 转成本地时间，使日/周/月/时按站点本地时区划分（空或 UTC 则按 UTC）。
	timezone string
}

// tsExpr 返回用于时间维度分桶的 timestamp 表达式：非空且非 UTC 时按站点时区转换。
// 用 toTimeZone（ClickHouse 内置时区库，正确处理 DST），时区名经转义防注入。
func (qb *QueryBuilder) tsExpr() string {
	if qb.timezone == "" || qb.timezone == "UTC" {
		return "timestamp"
	}
	return fmt.Sprintf("toTimeZone(timestamp, '%s')", escapeCHString(qb.timezone))
}

// NewQueryBuilder creates a new QueryBuilder instance
func NewQueryBuilder() *QueryBuilder {
	return &QueryBuilder{
		fragmentGenerator: NewFragmentGenerator(),
	}
}

// Build constructs the complete SQL query based on the input query and site
func (qb *QueryBuilder) Build(query *types.Query, site *types.Site) (string, []any, error) {
	// 记录站点时区，供时间维度分桶按本地时区划分
	if query.Timezone != "" {
		qb.timezone = query.Timezone
	} else {
		qb.timezone = site.Timezone
	}
	qo := &QueryOptimizer{}
	query = qo.Optimize(query)
	splits := qo.Split(query)
	joinedSQL, params, err := qb.buildSplitQueries(site, query, splits)
	if err != nil {
		return "", nil, err
	}

	// Count result groups before applying the page limit.
	finalSQL := qb.paginate(qb.selectTotalRows(joinedSQL, query), query)

	return finalSQL, params, nil
}

func (qb *QueryBuilder) buildSplitQueries(site *types.Site, original *types.Query, splits []*SplitQuery) (string, []any, error) {
	if len(splits) == 0 {
		return "", nil, nil
	}

	sqlParts := make([]string, 0, len(splits))
	queries := make([]*types.Query, 0, len(splits))
	params := []any{}
	aliases := []string{"e", "s", "ss"}

	for _, split := range splits {
		var (
			sqlPart    string
			partParams []any
			err        error
		)
		switch split.TableType {
		case TableEvents:
			sqlPart, partParams, err = qb.buildEventsQuery(site, split.Query)
		case TableSessions:
			sqlPart, partParams, err = qb.buildSessionsQuery(site, split.Query)
		case TableSessionsSmeared:
			sqlPart, partParams, err = qb.buildSessionsSmearedQuery(site, split.Query)
		default:
			err = fmt.Errorf("unsupported split table type: %s", split.TableType)
		}
		if err != nil {
			return "", nil, err
		}
		if sqlPart == "" {
			continue
		}
		sqlParts = append(sqlParts, sqlPart)
		queries = append(queries, split.Query)
		params = append(params, partParams...)
	}

	if len(sqlParts) == 0 {
		return "", nil, nil
	}
	if len(sqlParts) == 1 {
		return qb.buildOrderBy(sqlParts[0], original), params, nil
	}

	joinType := original.SQLJoinType
	if joinType == "" {
		joinType = "LEFT"
	}
	selectClause := qb.buildMultiJoinSelectClause(aliases[:len(sqlParts)], queries)
	joined := fmt.Sprintf("(%s) AS %s", sqlParts[0], aliases[0])
	for i := 1; i < len(sqlParts); i++ {
		joined = fmt.Sprintf("%s %s JOIN (%s) AS %s ON %s", joined, joinType, sqlParts[i], aliases[i], qb.buildJoinCondition(aliases[0], aliases[i], original))
	}

	return qb.buildOrderBy(fmt.Sprintf("SELECT %s FROM %s", selectClause, joined), original), params, nil
}

// sampleClause 返回 SAMPLE 子句，当采样未启用时返回空字符串。
func (qb *QueryBuilder) sampleClause(query *types.Query) string {
	if query.SampleThreshold <= 0 {
		return ""
	}
	return fmt.Sprintf(" SAMPLE %d", query.SampleThreshold)
}

// buildEventsQuery constructs the SQL for event-based metrics
func (qb *QueryBuilder) buildEventsQuery(site *types.Site, eventQuery *types.Query) (string, []any, error) {
	if len(eventQuery.Metrics) == 0 {
		return "", nil, nil
	}

	// Initialize WHERE clause using WhereBuilder
	whereBuilder := NewWhereBuilder(site.ID)
	whereBuilder.FilterSiteTimeRange("events", eventQuery.UTCTimeRange.Start, eventQuery.UTCTimeRange.End)
	whereBuilder.userID = eventQuery.UserID

	// Add filters
	if err := whereBuilder.AddFilter("events", &types.Filter{Operator: "and", SubFilters: eventQuery.Filters}); err != nil {
		return "", nil, err
	}

	whereClause, params := whereBuilder.Build()

	// Base event query
	sqlBuilder := strings.Builder{}
	sqlBuilder.WriteString("SELECT ")
	sqlBuilder.WriteString(qb.selectEventMetrics(eventQuery))
	sqlBuilder.WriteString(" FROM events e")
	sqlBuilder.WriteString(qb.sampleClause(eventQuery))

	// // Add goal join if needed
	// goalJoinAdded := false
	// for _, dim := range eventQuery.Dimensions {
	// 	if dim == "event:goal" {
	// 		sqlBuilder.WriteString(" JOIN goals g ON e.goal_id = g.id")
	// 		goalJoinAdded = true
	// 		break
	// 	}
	// }

	// // Add hostname filter join if needed
	// if qb.needsHostnameFilter(eventQuery) && !goalJoinAdded {
	// 	sqlBuilder.WriteString(" JOIN sites s ON e.site_id = s.id")
	// }

	// Add session join if needed
	if qb.eventsJoinSessions(eventQuery) {
		sessionSubquery, subqParams, err := qb.buildSessionSubquery(eventQuery)
		if err != nil {
			return "", nil, err
		}
		sqlBuilder.WriteString(" JOIN (" + sessionSubquery + ") AS sq ON e.session_id = sq.session_id AND e.user_id = sq.session_user_id")
		// Session subquery params must come first since the subquery's ? placeholders appear first in SQL
		params = append(subqParams, params...)
	}

	if whereClause != "" {
		sqlBuilder.WriteString(" WHERE " + whereClause)
	} else {
		sqlBuilder.WriteString(" WHERE 1=1")
	}

	// 排除 engagement 事件以优化查询性能，除非需要 time_on_page / scroll_depth 指标
	sqlBuilder.WriteString(qb.derivedNameFilter(eventQuery))

	// Add grouping
	groupBy := qb.buildGroupBy("events", eventQuery)
	if groupBy != "" {
		sqlBuilder.WriteString(groupBy)
	}

	// Apply enterprise edition query hints
	sql := sqlBuilder.String()
	// Add special metrics
	sql = qb.addSpecialMetrics(sql, site, eventQuery)

	// Add time on page metrics
	sql = qb.addTimeOnPageMetrics(sql, eventQuery)

	return sql, params, nil
}

// selectEventMetrics generates the SELECT clause for event metrics
func (qb *QueryBuilder) selectEventMetrics(query *types.Query) string {
	samplingEnabled := query.SampleThreshold > 0
	metrics := make([]string, 0, len(query.Metrics))

	for _, metric := range query.Metrics {
		var sql string
		var err error
		// visits 在 events 表用 uniq(session_id) 代替 sum(sign)
		if metric == "visits" {
			frag := qb.fragmentGenerator.VisitsForEvent(samplingEnabled)
			sql = fmt.Sprintf("%s as visits", frag.ToSql())
		} else {
			sql, err = AvailableMetrics.GetMetricSQL(metric, samplingEnabled)
			if err != nil {
				slog.Error("GetMetricSQL error", "metric", metric, "error", err)
			}
		}
		metrics = append(metrics, sql)
	}

	// 添加维度字段到SELECT子句
	dimensions := make([]string, 0, len(query.Dimensions))
	for _, dim := range query.Dimensions {
		column := qb.DimensionToColumn(dim, "events", "select", query.UserID)
		if column != "" {
			dimensions = append(dimensions, column)
		}
	}

	if key := geoFilterKey(query); key != "" {
		dimensions = append(dimensions, key+" AS filter_value")
	}
	selectParts := append(dimensions, metrics...)
	return strings.Join(selectParts, ", ")
}

// selectSessionMetrics generates the SELECT clause for session metrics
func (qb *QueryBuilder) selectSessionMetrics(query *types.Query) string {
	if len(query.Metrics) == 0 {
		return "count(*) as visitors"
	}
	samplingEnabled := query.SampleThreshold > 0
	metrics := make([]string, 0, len(query.Metrics))
	for _, metric := range query.Metrics {
		sql, err := qb.getMetricSQLForTable(metric, "sessions", samplingEnabled)
		if err != nil {
			slog.Error("GetMetricSQL error", "metric", metric, "error", err)
		}
		metrics = append(metrics, sql)
	}
	dimensions := make([]string, 0, len(query.Dimensions))
	for _, dim := range query.Dimensions {
		column := qb.DimensionToColumn(dim, "sessions", "select", query.UserID)
		if override := sessionPageColumnSelect(dim, query); override != "" {
			column = override
		}
		if column != "" {
			dimensions = append(dimensions, column)
		}
	}

	if key := geoFilterKey(query); key != "" {
		dimensions = append(dimensions, key+" AS filter_value")
	}
	metrics = append(dimensions, metrics...)

	return strings.Join(metrics, ", ")
}

// sessionPageColumnSelect 当 query 设置了 SessionPageColumn 覆盖（如 exit_rate 按退出页归组）时，
// 返回 page 代理维度的 SELECT 列（"<col> as page"），否则返回空串表示不覆盖。
func sessionPageColumnSelect(dim string, query *types.Query) string {
	if query.SessionPageColumn != "" && dim == "visit:entry_page" {
		return query.SessionPageColumn + " as page"
	}
	return ""
}

// sessionPageColumnGroup 同 sessionPageColumnSelect，返回 GROUP BY 用的列名（不带别名）。
func sessionPageColumnGroup(dim string, query *types.Query) string {
	if query.SessionPageColumn != "" && dim == "visit:entry_page" {
		return query.SessionPageColumn
	}
	return ""
}

// selectSessionMetricsWithJoinAlias 生成带 JOIN 别名前缀的 session SELECT 子句。
// 当 session 查询 JOIN events 子查询时，event 维度需要从 eq 别名获取。
func (qb *QueryBuilder) selectSessionMetricsWithJoinAlias(query *types.Query, joinAlias string) string {
	if len(query.Metrics) == 0 {
		return "count(*) as visitors"
	}
	samplingEnabled := query.SampleThreshold > 0
	metrics := make([]string, 0, len(query.Metrics))
	for _, metric := range query.Metrics {
		sql, err := qb.getMetricSQLForTable(metric, "sessions", samplingEnabled)
		if err != nil {
			slog.Error("GetMetricSQL error", "metric", metric, "error", err)
		}
		metrics = append(metrics, sql)
	}
	dimensions := make([]string, 0, len(query.Dimensions))
	for _, dim := range query.Dimensions {
		column := qb.DimensionToColumn(dim, "sessions", "select", query.UserID)
		if column != "" {
			if isEventDimension(dim) {
				column = fmt.Sprintf("%s.%s AS %s", joinAlias, column, qb.DimensionAlias(dim))
			}
			dimensions = append(dimensions, column)
		}
	}

	metrics = append(dimensions, metrics...)
	return strings.Join(metrics, ", ")
}

func (qb *QueryBuilder) getMetricSQLForTable(metric, tableType string, samplingEnabled bool) (string, error) {
	if tableType == "sessions" && metric == "events" {
		fragment := qb.fragmentGenerator.EventsForSession(samplingEnabled)
		return fmt.Sprintf("%s as events", fragment.ToSql()), nil
	}

	return AvailableMetrics.GetMetricSQL(metric, samplingEnabled)
}

// Single-dimension rows display translated names, but drill-down must use
// stable IDs. Group by both to keep cities with the same name separate.
func geoFilterKey(query *types.Query) string {
	if len(query.Dimensions) != 1 {
		return ""
	}
	switch query.Dimensions[0] {
	case "visit:country":
		return "country_code"
	case "visit:region":
		return "continent_geoname_id"
	case "visit:city":
		return "city_geoname_id"
	}
	return ""
}

// buildGroupBy generates the GROUP BY clause based on dimensions
func (qb *QueryBuilder) buildGroupBy(tableType string, query *types.Query) string {
	if len(query.Dimensions) == 0 {
		return ""
	}

	groups := make([]string, 0, len(query.Dimensions))

	for _, dim := range query.Dimensions {
		column := qb.DimensionToColumn(dim, tableType, "group", query.UserID)
		if tableType == "sessions" {
			if override := sessionPageColumnGroup(dim, query); override != "" {
				column = override
			}
		}
		if column != "" {
			groups = append(groups, column)
		}
	}

	if key := geoFilterKey(query); key != "" {
		groups = append(groups, key)
	}
	if len(groups) == 0 {
		return ""
	}

	return " GROUP BY " + strings.Join(groups, ", ")
}

// buildGroupByWithJoinAlias 生成带 JOIN 别名前缀的 GROUP BY 子句。
// 当 session 查询 JOIN events 子查询时，event 维度需要从 joinAlias 获取。
func (qb *QueryBuilder) buildGroupByWithJoinAlias(tableType string, query *types.Query, joinAlias string) string {
	if len(query.Dimensions) == 0 {
		return ""
	}

	groups := make([]string, 0, len(query.Dimensions))

	for _, dim := range query.Dimensions {
		column := qb.DimensionToColumn(dim, tableType, "group", query.UserID)
		if column != "" {
			if isEventDimension(dim) {
				column = fmt.Sprintf("%s.%s", joinAlias, column)
			}
			groups = append(groups, column)
		}
	}

	if len(groups) == 0 {
		return ""
	}

	return " GROUP BY " + strings.Join(groups, ", ")
}

// isEventDimension 判断维度是否属于事件表
func isEventDimension(dim string) bool {
	return strings.HasPrefix(dim, "event:")
}

// addSpecialMetrics includes special metrics in the query
// Note: bounce_rate is handled by the metric SQL expression using sessions table (is_bounce * sign),
// so no special subquery transformation is needed here.
func (qb *QueryBuilder) addSpecialMetrics(sql string, site *types.Site, query *types.Query) string {
	return sql
}

func isExitColumn(dim string) bool {
	switch dim {
	case "visit:exit_page", "visit:exit_page_hostname", "exit_page", "exit_page_hostname":
		return true
	}
	return false
}

func filterNeedsFinal(f *types.Filter) bool {
	if f == nil {
		return false
	}
	if isExitColumn(f.Dimension) {
		return true
	}
	for _, child := range f.SubFilters {
		if filterNeedsFinal(child) {
			return true
		}
	}
	return false
}

// Signed sums cancel historical pairs; distinct visitors cannot subtract a
// cancelled user. Fold those rows before aggregation or time-slot expansion.
func sessionsQueryNeedsFinal(query *types.Query) bool {
	if containsMetric(query.Metrics, "visitors") || containsMetric(query.Metrics, "conversions") {
		return true
	}
	for _, dim := range query.Dimensions {
		if isExitColumn(dim) {
			return true
		}
	}
	return isExitColumn(query.SessionPageColumn) || filterNeedsFinal(&types.Filter{SubFilters: query.Filters})
}

// buildSessionsQuery constructs the SQL for session-based metrics
func (qb *QueryBuilder) buildSessionsQuery(site *types.Site, sessionsQuery *types.Query) (string, []any, error) {
	if len(sessionsQuery.Metrics) == 0 {
		return "", nil, nil
	}

	// Initialize WHERE clause using WhereBuilder
	whereBuilder := NewWhereBuilder(site.ID)
	whereBuilder.FilterSiteTimeRange("sessions", sessionsQuery.UTCTimeRange.Start, sessionsQuery.UTCTimeRange.End)
	whereBuilder.userID = sessionsQuery.UserID

	// Add filters
	if err := whereBuilder.AddFilter("sessions", &types.Filter{Operator: "and", SubFilters: sessionsQuery.Filters}); err != nil {
		return "", nil, err
	}

	whereClause, params := whereBuilder.Build()

	// Base session query
	sqlBuilder := strings.Builder{}
	sqlBuilder.WriteString("SELECT ")

	// Add event join if needed
	joinWithEvents := qb.sessionsJoinEvents(sessionsQuery)
	if joinWithEvents {
		sqlBuilder.WriteString(qb.selectSessionMetricsWithJoinAlias(sessionsQuery, "eq"))
	} else {
		sqlBuilder.WriteString(qb.selectSessionMetrics(sessionsQuery))
	}
	sqlBuilder.WriteString(" FROM sessions s")
	final := sessionsQueryNeedsFinal(sessionsQuery)
	if final {
		sqlBuilder.WriteString(" FINAL")
	}
	sqlBuilder.WriteString(qb.sampleClause(sessionsQuery))

	if joinWithEvents {
		eventSubquery, subqParams, err := qb.buildEventSubquery(sessionsQuery)
		if err != nil {
			return "", nil, err
		}
		sqlBuilder.WriteString(" JOIN (" + eventSubquery + ") AS eq ON s.session_id = eq.session_id AND s.user_id = eq.event_user_id")
		// Event subquery params must come first since the subquery's ? placeholders appear first in SQL
		params = append(subqParams, params...)
	}

	if whereClause != "" {
		sqlBuilder.WriteString(" WHERE " + whereClause)
	}

	// Add grouping
	var groupBy string
	if joinWithEvents {
		groupBy = qb.buildGroupByWithJoinAlias("sessions", sessionsQuery, "eq")
	} else {
		groupBy = qb.buildGroupBy("sessions", sessionsQuery)
	}
	if groupBy != "" {
		sqlBuilder.WriteString(groupBy)
		if !final {
			sqlBuilder.WriteString(" HAVING sum(sign) > 0")
		}
	}

	// Apply enterprise edition query hints
	sql := sqlBuilder.String()

	// Add special metrics
	sql = qb.addSpecialMetrics(sql, site, sessionsQuery)

	return sql, params, nil
}

func (qb *QueryBuilder) buildSessionsSmearedQuery(site *types.Site, sessionsQuery *types.Query) (string, []any, error) {
	if len(sessionsQuery.Metrics) == 0 {
		return "", nil, nil
	}
	whereBuilder := NewWhereBuilder(site.ID)
	whereBuilder.FilterSiteTimeRange("sessions", sessionsQuery.UTCTimeRange.Start, sessionsQuery.UTCTimeRange.End)
	whereBuilder.userID = sessionsQuery.UserID
	if err := whereBuilder.AddFilter("sessions", &types.Filter{Operator: "and", SubFilters: sessionsQuery.Filters}); err != nil {
		return "", nil, err
	}
	whereClause, params := whereBuilder.Build()

	joinWithEvents := qb.sessionsJoinEvents(sessionsQuery)

	base := strings.Builder{}
	base.WriteString("SELECT ")
	if joinWithEvents {
		base.WriteString(qb.selectSessionMetricsWithJoinAlias(sessionsQuery, "eq"))
	} else {
		base.WriteString(qb.selectSessionMetrics(sessionsQuery))
	}
	base.WriteString(" FROM (SELECT s.*, arrayJoin(")
	base.WriteString(qb.sessionTimeSlotsExpr(sessionsQuery))
	base.WriteString(") AS timestamp FROM sessions s")
	final := sessionsQueryNeedsFinal(sessionsQuery)
	if final {
		base.WriteString(" FINAL")
	}
	base.WriteString(qb.sampleClause(sessionsQuery))
	if joinWithEvents {
		eventSubquery, subqParams, err := qb.buildEventSubquery(sessionsQuery)
		if err != nil {
			return "", nil, err
		}
		base.WriteString(" JOIN (" + eventSubquery + ") AS eq ON s.session_id = eq.session_id AND s.user_id = eq.event_user_id")
		// Event subquery params must come first since the subquery's ? placeholders appear first in SQL
		params = append(subqParams, params...)
	}
	if whereClause != "" {
		base.WriteString(" WHERE " + whereClause)
	}
	base.WriteString(") s")
	var groupBy string
	if joinWithEvents {
		groupBy = qb.buildGroupByWithJoinAlias("sessions", sessionsQuery, "eq")
	} else {
		groupBy = qb.buildGroupBy("sessions", sessionsQuery)
	}
	if groupBy != "" {
		base.WriteString(groupBy)
		if !final {
			base.WriteString(" HAVING sum(sign) > 0")
		}
	}
	return base.String(), params, nil
}

func (qb *QueryBuilder) sessionTimeSlotsExpr(query *types.Query) string {
	step := "3600"
	if qb.hasDimension(query, "time:minute") {
		step = "60"
	}

	first := query.UTCTimeRange.Start.Format("2006-01-02 15:04:05")
	last := query.UTCTimeRange.End.Format("2006-01-02 15:04:05")

	// range(lower, upper, step) 生成 [lower, upper) 的值，所以 upper 需要 +step
	// lower: greatest(start, first) — 不早于查询开始时间
	// upper: least(greatest(timestamp, start), last) — 不晚于查询结束时间
	return fmt.Sprintf(
		"arrayMap(x -> toDateTime(x), "+
			"range("+
			"toUInt32(toStartOfInterval(greatest(start, toDateTime('%s')), INTERVAL %s second)), "+
			"toUInt32(toStartOfInterval(least(greatest(timestamp, start), toDateTime('%s')), INTERVAL %s second)) + %s, "+
			"%s"+
			"))",
		first, step,
		last, step, step,
		step,
	)
}

// Only these event dimensions require a lookup in sessions.
var joinedSessionColumns = map[string]string{
	"visit:entry_page":          "entry_page",
	"visit:entry_page_hostname": "entry_page_hostname",
	"visit:exit_page":           "exit_page",
	"visit:exit_page_hostname":  "exit_page_hostname",
	"visit:source":              "referrer_source",
	"visit:referrer":            "referrer",
}

// buildSessionSubquery creates a subquery for session joins in event queries.
// Includes session-only dimension columns (entry_page, exit_page, etc.) so the
// outer event query can GROUP BY them.
func (qb *QueryBuilder) buildSessionSubquery(query *types.Query) (string, []any, error) {
	whereBuilder := NewWhereBuilder(query.SiteID)
	whereBuilder.FilterSiteTimeRange("sessions", query.UTCTimeRange.Start, query.UTCTimeRange.End)

	whereClause, params := whereBuilder.Build()

	// Collect session-only dimension columns needed by the outer query.
	// Only mutable projections need the surviving version. For stable columns
	// the sign balance can be checked in the existing per-session grouping.
	final := false
	var extraCols []string
	for _, dim := range query.Dimensions {
		if col, ok := joinedSessionColumns[dim]; ok {
			if isExitColumn(col) || col == "entry_page" || col == "entry_page_hostname" {
				final = true
				field := col
				if col == "entry_page_hostname" || col == "exit_page_hostname" {
					field = "hostname"
				}
				extraCols = append(extraCols, fmt.Sprintf("argMax(%s, version) as %s", field, col))
			} else {
				extraCols = append(extraCols, fmt.Sprintf("any(%s) as %s", col, col))
			}
			if dim == "visit:source" {
				extraCols = append(extraCols, "any(utm_source) as utm_source")
			}
		}
	}

	selectClause := "session_id, user_id AS session_user_id"
	if len(extraCols) > 0 {
		selectClause += ", " + strings.Join(extraCols, ", ")
	}

	from, having := "sessions", " HAVING sum(sign) > 0"
	if final {
		from, having = "sessions FINAL", ""
		whereClause += " AND sign = 1"
	}
	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s GROUP BY user_id, session_id%s",
		selectClause, from, whereClause, having)
	return sql, params, nil
}

// buildEventSubquery creates a subquery for event joins in session queries.
// It selects both session_id and any event dimension columns needed by the outer query.
func (qb *QueryBuilder) buildEventSubquery(query *types.Query) (string, []any, error) {
	whereBuilder := NewWhereBuilder(query.SiteID)
	whereBuilder.FilterSiteTimeRange("events", query.UTCTimeRange.Start, query.UTCTimeRange.End)

	whereClause, params := whereBuilder.Build()

	// 排除 engagement 事件以优化查询性能
	whereClause += qb.derivedNameFilter(query)

	// Build SELECT clause: always include session_id, plus any event dimension columns
	selectCols := []string{"session_id", "user_id AS event_user_id"}
	for _, dim := range query.Dimensions {
		if isEventDimension(dim) {
			column := qb.DimensionToColumn(dim, "events", "select", query.UserID)
			if column != "" {
				selectCols = append(selectCols, column)
			}
		}
	}

	sql := fmt.Sprintf(
		"SELECT DISTINCT %s FROM events WHERE %s",
		strings.Join(selectCols, ", "),
		whereClause,
	)
	return sql, params, nil
}

// joinQueryResults combines event and session query results
func (qb *QueryBuilder) joinQueryResults(eventSQL string, eventQuery *types.Query, sessionSQL string, sessionQuery *types.Query) (string, []any, error) {
	// Handle cases where one of the queries is nil
	if eventSQL == "" && sessionSQL == "" {
		return "", nil, nil
	} else if eventSQL != "" && sessionSQL == "" {
		return qb.buildOrderBy(eventSQL, eventQuery), nil, nil
	} else if eventSQL == "" && sessionSQL != "" {
		return qb.buildOrderBy(sessionSQL, sessionQuery), nil, nil
	}

	tableDecider := &TableDecider{}
	// Determine join type and fields using TableDecider
	joinType := tableDecider.JoinType(eventQuery, sessionQuery)
	eFields := tableDecider.EventFields(eventQuery)
	sFields := tableDecider.SessionFields(sessionQuery)

	// Build SELECT clause with distinct fields
	selectClause := qb.buildJoinSelectClause(eFields, sFields)
	// Construct join query with dynamic join type
	joinSQL := fmt.Sprintf(
		"SELECT %s FROM (%s) AS e %s JOIN (%s) AS s ON %s",
		selectClause, eventSQL, joinType, sessionSQL, qb.buildGroupByJoin(eventQuery),
	)

	return qb.buildOrderBy(joinSQL, eventQuery), nil, nil
}

// buildOrderBy adds ORDER BY clause to the query
func (qb *QueryBuilder) buildOrderBy(sql string, query *types.Query) string {
	if len(query.OrderBy) == 0 {
		return sql
	}

	orderClauses := make([]string, 0, len(query.OrderBy))
	for _, ob := range query.OrderBy {
		// 方向仅允许 asc/desc，防止注入
		direction := "desc"
		if strings.EqualFold(strings.TrimSpace(ob.Direction), "asc") {
			direction = "asc"
		}
		// 排序字段必须是本次查询的 metric 或 dimension，否则丢弃
		if !qb.isOrderableField(ob.Dimension, query) {
			continue
		}
		orderClauses = append(orderClauses, fmt.Sprintf("%s %s", qb.shortName(ob.Dimension), direction))
	}
	if len(orderClauses) == 0 {
		return sql
	}

	// 始终追加独立的 ORDER BY 子句。不能用 strings.Contains(sql, "ORDER BY") 判断，
	// 因为窗口函数 OVER (... ORDER BY ...) 会误命中，导致把外层排序当成延续已有 ORDER BY
	// 而以逗号拼接，生成非法 SQL（如 "... ON e.page = s.page, visitors desc"）。
	// 当前所有调用点传入的外层 SQL 均无顶层 ORDER BY，直接追加即可。
	return sql + " ORDER BY " + strings.Join(orderClauses, ", ")
}

// onlyTimeDimensions 判断查询是否只按时间维度分桶。
// 时间桶数量由日期范围与颗粒度天然限定（并在 GetTimeSeries 中另有上限校验），
// 不适用默认 LIMIT：30d×hourly 有 720 个桶，默认 LIMIT 200 且无 ORDER BY 会
// 任意丢弃 520 个桶，补零后曲线完全错乱。
func onlyTimeDimensions(dims []string) bool {
	if len(dims) == 0 {
		return false
	}
	for _, d := range dims {
		if !strings.HasPrefix(d, "time:") {
			return false
		}
	}
	return true
}

// paginate applies LIMIT and OFFSET to the query
func (qb *QueryBuilder) paginate(sql string, query *types.Query) string {
	if query.Pagination == nil || query.Pagination.Limit <= 0 {
		// 有维度细分但未设置分页时，加默认 limit 防止返回海量数据；
		// 纯时间维度（时序曲线）除外，见 onlyTimeDimensions。
		if len(query.Dimensions) > 0 && !onlyTimeDimensions(query.Dimensions) {
			return sql + " LIMIT 200"
		}
		return sql
	}

	sql += fmt.Sprintf(" LIMIT %d", query.Pagination.Limit)
	if query.Pagination.Offset > 0 {
		sql += fmt.Sprintf(" OFFSET %d", query.Pagination.Offset)
	}

	return sql
}

// TotalRowsColumn is internal pagination metadata, removed by QueryRunner.
const TotalRowsColumn = "__zenstats_total_rows"

// Count grouped result rows before LIMIT in the same execution, avoiding a
// second full aggregation (including exact visitor sets) just for pagination.
func (qb *QueryBuilder) selectTotalRows(sql string, query *types.Query) string {
	if qb.NeedsTotalRows(query) {
		return strings.Replace(sql, "SELECT ", "SELECT count() OVER() AS "+TotalRowsColumn+", ", 1)
	}
	return sql
}

// NeedsTotalRows returns true when pagination is active and total_rows metadata should be collected.
func (qb *QueryBuilder) NeedsTotalRows(query *types.Query) bool {
	return query.Pagination != nil && query.Pagination.Limit > 0
}

// buildGroupByJoin creates join conditions based on query dimensions
func (qb *QueryBuilder) buildGroupByJoin(query *types.Query) string {
	if len(query.Dimensions) == 0 {
		return "1=1"
	}

	var conditions []string
	for _, dim := range query.Dimensions {
		shortName := qb.shortName(dim)
		condition := fmt.Sprintf("e.%s = s.%s", shortName, shortName)
		conditions = append(conditions, condition)
	}

	return strings.Join(conditions, " AND ")
}

func (qb *QueryBuilder) buildJoinCondition(leftAlias, rightAlias string, query *types.Query) string {
	if geoFilterKey(query) != "" {
		return leftAlias + ".filter_value = " + rightAlias + ".filter_value"
	}
	if len(query.Dimensions) == 0 {
		return "1=1"
	}
	conditions := make([]string, 0, len(query.Dimensions))
	for _, dim := range query.Dimensions {
		shortName := qb.shortName(dim)
		conditions = append(conditions, fmt.Sprintf("%s.%s = %s.%s", leftAlias, shortName, rightAlias, shortName))
	}
	return strings.Join(conditions, " AND ")
}

func (qb *QueryBuilder) buildMultiJoinSelectClause(aliases []string, queries []*types.Query) string {
	fields := []string{}
	if geoFilterKey(queries[0]) != "" {
		fields = append(fields, aliases[0]+".filter_value AS filter_value")
	}
	seen := map[string]bool{}
	for i, query := range queries {
		alias := aliases[i]
		for _, dim := range query.Dimensions {
			name := qb.shortName(dim)
			if seen[name] {
				continue
			}
			seen[name] = true
			fields = append(fields, fmt.Sprintf("%s.%s AS %s", alias, name, name))
		}
		for _, metric := range query.Metrics {
			name := qb.shortName(metric)
			if seen[name] {
				continue
			}
			seen[name] = true
			fields = append(fields, fmt.Sprintf("%s.%s AS %s", alias, name, name))
		}
	}
	return strings.Join(fields, ", ")
}

func (qb *QueryBuilder) hasDimension(query *types.Query, dimension string) bool {
	for _, dim := range query.Dimensions {
		if dim == dimension {
			return true
		}
	}
	return false
}

// shortName generates a short alias for metrics/dimensions
// isOrderableField 校验排序字段是否为本次查询声明的 metric 或 dimension，
// 防止 order_by 注入任意表达式。
func (qb *QueryBuilder) isOrderableField(field string, query *types.Query) bool {
	for _, m := range query.Metrics {
		if m == field {
			return true
		}
	}
	for _, d := range query.Dimensions {
		if d == field {
			return true
		}
	}
	return false
}

func (qb *QueryBuilder) shortName(dimension string) string {
	if dimension == "visit:source" || dimension == "event:page" || dimension == "visit:page" || dimension == "visit:entry_page" {
		return qb.DimensionAlias(dimension)
	}
	parts := strings.Split(dimension, ":")
	if len(parts) > 1 {
		return parts[1]
	}
	return dimension
}

// eventsJoinSessions determines if events need to join sessions
func (qb *QueryBuilder) eventsJoinSessions(query *types.Query) bool {
	// Check if any dimension requires session data
	for _, dim := range query.Dimensions {
		if _, ok := joinedSessionColumns[dim]; ok {
			return true
		}
	}
	return false
}

// sessionsJoinEvents determines if sessions need to join events
func (qb *QueryBuilder) sessionsJoinEvents(query *types.Query) bool {
	// Check if any dimension requires event data
	for _, dim := range query.Dimensions {
		if strings.HasPrefix(dim, "event:") && dim != "event:goal" {
			return true
		}
	}
	return false
}

// DimensionAlias returns the ClickHouse result column alias for a dimension.
// This is the name ClickHouse uses in result metadata, not the full SQL expression.
func (qb *QueryBuilder) DimensionAlias(dimension string) string {
	switch dimension {
	case "event:name":
		return "name"
	case "event:page", "visit:page":
		return "page"
	case "event:hostname":
		return "hostname"
	case "event:goal":
		return "name"
	case "event:referrer":
		return "referrer"
	case "event:referrer:domain":
		return "referrer_domain"
	case "event:utm_source":
		return "utm_source"
	case "event:utm_medium":
		return "utm_medium"
	case "event:utm_campaign":
		return "utm_campaign"
	case "event:utm_content":
		return "utm_content"
	case "event:utm_term":
		return "utm_term"
	case "event:browser":
		return "browser"
	case "event:browser_version":
		return "browser_version"
	case "event:os":
		return "os"
	case "event:os_version":
		return "os_version"
	case "event:device":
		return "device"
	case "event:screen_size":
		return "screen_size"
	case "event:country":
		return "country"
	case "event:region", "visit:region":
		return "region"
	case "event:city", "visit:city":
		return "city"
	case "visit:source":
		return "referrer_source"
	case "visit:referrer":
		return "referrer"
	case "visit:device":
		return "device"
	case "visit:browser":
		return "browser"
	case "visit:browser_version":
		return "browser_version"
	case "visit:os":
		return "os"
	case "visit:os_version":
		return "os_version"
	case "visit:country":
		return "country"
	case "visit:screen_size":
		return "screen_size"
	case "visit:entry_page":
		return "page"
	case "visit:entry_page_hostname":
		return "entry_page_hostname"
	case "visit:exit_page":
		return "exit_page"
	case "visit:exit_page_hostname":
		return "exit_page_hostname"
	case "time:minute":
		return "minute"
	case "time:hour":
		return "hour"
	case "time:day":
		return "day"
	case "time:week":
		return "week"
	case "time:month":
		return "month"
	case "time:quarter":
		return "quarter"
	case "time:year":
		return "year"
	case "time:day_of_week":
		return "day_of_week"
	case "time:day_of_year":
		return "day_of_year"
	default:
		if strings.HasPrefix(dimension, "event:props:") {
			return strings.TrimPrefix(dimension, "event:props:")
		}
		if strings.HasPrefix(dimension, "visit:entry_props:") {
			return strings.TrimPrefix(dimension, "visit:entry_props:")
		}
		parts := strings.Split(dimension, ":")
		if len(parts) > 1 {
			return parts[1]
		}
		return dimension
	}
}

// sessionOnlyColumns are columns that exist only in the sessions table,
// not in events. When querying from events with a session join, they need "sq." prefix.
var sessionOnlyColumns = map[string]bool{
	"entry_page": true, "exit_page": true,
	"entry_page_hostname": true, "exit_page_hostname": true,
	// visit: source/medium/referrer are stored in sessions, not events
	"referrer_source": true, "referrer": true,
}

func maybePrefix(col, tableType string) string {
	if tableType == "events" && sessionOnlyColumns[col] {
		return "sq." + col
	}
	return col
}

// DimensionToColumn converts dimension names to database column names
func (qb *QueryBuilder) DimensionToColumn(dimension, tableType, purpose string, userID int64) string {
	switch dimension {
	case "event:name":
		return "name"
	case "event:page", "visit:page":
		if purpose == "select" {
			return "pathname as page"
		}
		return "pathname"
	case "event:hostname":
		return "hostname"
	case "event:goal":
		return "g.name"
	case "event:referrer":
		return "referrer"
	case "event:referrer:domain":
		return "referrer_domain"
	case "event:utm_source", "visit:utm_source":
		return "utm_source"
	case "event:utm_medium", "visit:utm_medium":
		return "utm_medium"
	case "event:utm_campaign", "visit:utm_campaign":
		return "utm_campaign"
	case "event:utm_content", "visit:utm_content":
		return "utm_content"
	case "event:utm_term", "visit:utm_term":
		return "utm_term"
	case "event:browser":
		return "browser"
	case "event:browser_version":
		return "browser_version"
	case "event:os":
		return "os"
	case "event:os_version":
		return "os_version"
	case "event:device":
		return "device"
	case "event:screen_size":
		return "screen_size"
	case "event:country":
		if purpose == "group" {
			return "country_name"
		}
		return "country_name as country"
	case "event:region":
		if purpose == "group" {
			return "continent_name"
		}
		return "continent_name as region"
	case "event:city":
		if purpose == "group" {
			return "city_name"
		}
		return "city_name as city"
	case "visit:source":
		col := "referrer_source"
		alias := "s"
		if tableType == "events" {
			alias = "sq"
		}
		sourceClause, err := qb.getSourceClause(userID, alias)
		if err != nil {
			return maybePrefix(col, tableType) + " as " + col
		}
		if purpose == "group" {
			return sourceClause
		}
		return sourceClause + " as referrer_source"
	case "visit:referrer":
		col := "referrer"
		if tableType == "events" {
			if purpose == "group" {
				return "sq." + col
			}
			return "sq." + col + " as " + col
		}
		return col
	case "visit:device":
		return "device"
	case "visit:channel":
		return "channel"
	case "visit:browser":
		return "browser"
	case "visit:browser_version":
		return "browser_version"
	case "visit:os":
		return "os"
	case "visit:os_version":
		return "os_version"
	case "visit:country":
		if purpose == "group" {
			return "country_name"
		}
		return "country_name as country"
	case "visit:region":
		if purpose == "group" {
			return "continent_name"
		}
		return "continent_name as region"
	case "visit:city":
		if purpose == "group" {
			return "city_name"
		}
		return "city_name as city"
	case "visit:screen_size":
		return "screen_size"
	case "visit:entry_page":
		if purpose == "select" {
			return maybePrefix("entry_page", tableType) + " as page"
		}
		return maybePrefix("entry_page", tableType)
	case "visit:entry_page_hostname":
		return maybePrefix("entry_page_hostname", tableType)
	case "visit:exit_page":
		return maybePrefix("exit_page", tableType)
	case "visit:exit_page_hostname":
		if tableType == "sessions" {
			if purpose == "select" {
				return "hostname as exit_page_hostname"
			}
			return "hostname"
		}
		return maybePrefix("exit_page_hostname", tableType)
	case "time:minute":
		if purpose == "group" {
			return "minute"
		}
		return fmt.Sprintf("formatDateTime(toStartOfInterval(%s, INTERVAL 1 minute), '%%Y-%%m-%%d %%H:%%i') as minute", qb.tsExpr())
	case "time:hour":
		if purpose == "group" {
			return "hour"
		}
		return fmt.Sprintf("formatDateTime(toStartOfHour(%s), '%%Y-%%m-%%d %%H') as hour", qb.tsExpr())
	case "time:day":
		if purpose == "group" {
			return "day"
		}
		return fmt.Sprintf("formatDateTime(toStartOfDay(%s), '%%Y-%%m-%%d') as day", qb.tsExpr())
	case "time:week":
		if purpose == "group" {
			return "week"
		}
		// mode=1 => 周一为一周起点，与 Go 端 StartOfInterval(Weekly) 一致；
		// 标签用 '%Y-%m-%d'（周起始日期）与 fillMissingTimePoints 的 "2006-01-02" 布局一致，
		// 否则 gap-fill 键不匹配会把每个周/月桶都填成 0。
		return fmt.Sprintf("formatDateTime(toStartOfWeek(%s, 1), '%%Y-%%m-%%d') as week", qb.tsExpr())
	case "time:month":
		if purpose == "group" {
			return "month"
		}
		return fmt.Sprintf("formatDateTime(toStartOfMonth(%s), '%%Y-%%m-%%d') as month", qb.tsExpr())
	case "time:quarter":
		if purpose == "group" {
			return "quarter"
		}
		return fmt.Sprintf("formatDateTime(toStartOfQuarter(%s), '%%Y-Q%%q') as quarter", qb.tsExpr())
	case "time:year":
		if purpose == "group" {
			return "year"
		}
		return fmt.Sprintf("formatDateTime(toStartOfYear(%s), '%%Y') as year", qb.tsExpr())
	case "time:day_of_week":
		if purpose == "group" {
			return "day_of_week"
		}
		return fmt.Sprintf("formatDateTime(%s, '%%w') as day_of_week", qb.tsExpr())
	case "time:day_of_year":
		if purpose == "group" {
			return "day_of_year"
		}
		return fmt.Sprintf("formatDateTime(%s, '%%j') as day_of_year", qb.tsExpr())
	default:
		if strings.HasPrefix(dimension, "event:props:") {
			propName := strings.TrimPrefix(dimension, "event:props:")
			expr := fmt.Sprintf("meta.value[indexOf(meta.key, '%s')]", escapeCHString(propName))
			if purpose == "group" {
				return expr
			}
			return fmt.Sprintf("%s as %s", expr, safeAlias(propName))
		}
		if strings.HasPrefix(dimension, "visit:entry_props:") {
			propName := strings.TrimPrefix(dimension, "visit:entry_props:")
			expr := fmt.Sprintf("entry_meta.value[indexOf(entry_meta.key, '%s')]", escapeCHString(propName))
			if purpose == "group" {
				return expr
			}
			return fmt.Sprintf("%s as %s", expr, safeAlias(propName))
		}
		// if strings.HasPrefix(dimension, "visit:props:") {
		// 	propName := strings.TrimPrefix(dimension, "visit:props:")
		// 	return fmt.Sprintf("session_meta['%s']", propName)
		// }
		return dimension
	}
}

// addTimeOnPageMetrics 现为 no-op。
// time_on_page 指标已由 TimeOnPageForEvent 直接基于 engagement_time 计算
// （活跃时长增量之和 / pageviews），无需再用 LEAD 窗口子查询包裹。
// 旧的 LEAD 子查询包裹既未被任何指标使用（next_event_time / 子查询 time_on_page 列无引用），
// 又因 `SELECT e.* FROM events`（内层表未别名为 e）在 ClickHouse 报错，故移除。
func (qb *QueryBuilder) addTimeOnPageMetrics(sql string, query *types.Query) string {
	return sql
}

// buildJoinSelectClause creates a SELECT clause combining event and session fields
func (qb *QueryBuilder) buildJoinSelectClause(eventFields, sessionFields []string) string {
	// Prefix event fields with 'e.' and session fields with 's.'
	prefixedEvent := make([]string, len(eventFields))
	for i, field := range eventFields {
		prefixedEvent[i] = fmt.Sprintf("e.%s", field)
	}

	prefixedSession := make([]string, len(sessionFields))
	for i, field := range sessionFields {
		prefixedSession[i] = fmt.Sprintf("s.%s", field)
	}

	// Combine all fields, removing duplicates
	allFields := append(prefixedEvent, prefixedSession...)
	seen := make(map[string]bool)
	uniqueFields := []string{}

	for _, field := range allFields {
		if !seen[field] {
			seen[field] = true
			uniqueFields = append(uniqueFields, field)
		}
	}

	return strings.Join(uniqueFields, ", ")
}

// derivedNameFilter 根据查询上下文决定是否排除 engagement 事件。
// 规则：
//  1. 有 event:goal 过滤时不过滤（目标自己会加精确 name 条件）
//  2. 查询 time_on_page / scroll_depth 指标时不过滤（需要 engagement 事件）
//  3. 默认排除 engagement 事件以减少扫描量
func (qb *QueryBuilder) derivedNameFilter(query *types.Query) string {
	// Goal 过滤自己处理 name 条件
	if types.HasEventGoalFilter(query.Filters) {
		return ""
	}
	// time_on_page / scroll_depth 指标需要 engagement 事件
	for _, m := range query.Metrics {
		if m == "time_on_page" || m == "scroll_depth" {
			return ""
		}
	}
	return " AND name != 'engagement'"
}
