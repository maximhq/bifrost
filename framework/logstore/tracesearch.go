package logstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
)

// TraceFilters narrows the trace list, the span list and the Tracing overview. ProjectIDs is the
// caller's visible projects; an empty list means every project.
type TraceFilters struct {
	ProjectIDs   []string `json:"project_ids,omitempty"`
	Sources      []string `json:"sources,omitempty"`
	Kinds        []string `json:"kinds,omitempty"`  // span list only
	Models       []string `json:"models,omitempty"` // span list only
	Environments []string `json:"environments,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	UserID       string   `json:"user_id,omitempty"`
	ExperimentID string   `json:"experiment_id,omitempty"`
	TraceID      string   `json:"trace_id,omitempty"`
	Name         string   `json:"name,omitempty"`           // exact name
	ParentSpanID string   `json:"parent_span_id,omitempty"` // span list only
	RootOnly     bool     `json:"-"`                        // span list only: spans with no parent span
	NonRootOnly  bool     `json:"-"`                        // span list only: spans with a parent span
	// ExcludeErrors leaves out error spans, keeping those whose status is ok or not set.
	ExcludeErrors bool `json:"-"`
	// ExcludeTraceRows leaves out the span that stands for a Langfuse trace object: a Langfuse span
	// whose span id is the trace id.
	ExcludeTraceRows bool `json:"-"`
	// TraceAttribution makes SessionID and UserID also match a span whose Langfuse trace row
	// carries them (span list only): Langfuse sets both on the trace, not on each observation.
	TraceAttribution bool       `json:"-"`
	Status           string     `json:"status,omitempty"` // "error" = with errors, "ok" = without, "in_progress"
	Search           string     `json:"search,omitempty"` // name, input and output
	StartTime        *time.Time `json:"start_time,omitempty"`
	EndTime          *time.Time `json:"end_time,omitempty"`
	EndTimeExclusive bool       `json:"-"` // EndTime is an exclusive bound: start_time < EndTime
	MinCost          *float64   `json:"min_cost,omitempty"`
	MinTokens        *int       `json:"min_tokens,omitempty"`
	MinDuration      *float64   `json:"min_duration_ms,omitempty"`
}

// TraceSearchResult is one page of traces.
type TraceSearchResult struct {
	Traces     []*Trace          `json:"traces"`
	Pagination PaginationOptions `json:"pagination"`
}

// TraceSpanSearchResult is one page of spans across traces.
type TraceSpanSearchResult struct {
	Spans      []*TraceSpan      `json:"spans"`
	Pagination PaginationOptions `json:"pagination"`
}

// TraceStats is the Tracing overview. Every figure counts a model call once: linked spans with the
// gateway's numbers, the rest with the SDK's.
type TraceStats struct {
	TraceCount        int64   `json:"trace_count"`
	SpanCount         int64   `json:"span_count"`
	LLMSpanCount      int64   `json:"llm_span_count"`
	LinkedSpanCount   int64   `json:"linked_span_count"` // model calls served by this gateway
	ErrorTraceCount   int64   `json:"error_trace_count"`
	InProgressCount   int64   `json:"in_progress_count"`
	TotalTokens       int64   `json:"total_tokens"`
	PromptTokens      int64   `json:"prompt_tokens"`
	CompletionTokens  int64   `json:"completion_tokens"`
	CachedReadTokens  int64   `json:"cached_read_tokens"`
	TotalCost         float64 `json:"total_cost"`
	EstimatedCost     float64 `json:"estimated_cost"`      // the share of TotalCost priced by Bifrost
	UnpricedSpanCount int64   `json:"unpriced_span_count"` // model calls with tokens and no price
	AvgDurationMs     float64 `json:"avg_duration_ms"`
}

// TraceHistogramBucket is one time bucket of the trace histogram.
type TraceHistogramBucket struct {
	Timestamp   time.Time `json:"timestamp"`
	Count       int64     `json:"count"`
	Errors      int64     `json:"errors"`
	TotalTokens int64     `json:"total_tokens"`
	TotalCost   float64   `json:"total_cost"`
}

// TraceHistogramResult is the trace histogram.
type TraceHistogramResult struct {
	Buckets           []TraceHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                  `json:"bucket_size_seconds"`
}

// TraceBreakdownRow is the overview's figures for one project or one source.
type TraceBreakdownRow struct {
	Key             string  `gorm:"column:key_value" json:"key"`
	TraceCount      int64   `json:"trace_count"`
	TotalTokens     int64   `json:"total_tokens"`
	TotalCost       float64 `json:"total_cost"`
	ErrorTraceCount int64   `json:"error_trace_count"`
	LLMSpanCount    int64   `json:"llm_span_count"`
	LinkedSpanCount int64   `json:"linked_span_count"`
}

// TraceSession is the traces that share one session id, as one conversation.
type TraceSession struct {
	ProjectID   string    `json:"project_id"`
	SessionID   string    `json:"session_id"`
	TraceCount  int64     `json:"trace_count"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
	TotalTokens int64     `json:"total_tokens"`
	TotalCost   float64   `json:"total_cost"`
	ErrorCount  int64     `json:"error_count"`
	UserID      string    `json:"user_id,omitempty"`
}

// TraceSessionSearchResult is one page of trace sessions.
type TraceSessionSearchResult struct {
	Sessions   []*TraceSession   `json:"sessions"`
	Pagination PaginationOptions `json:"pagination"`
}

// TraceFilterData is the distinct values the filter bar offers.
type TraceFilterData struct {
	Sources      []string `json:"sources"`
	Environments []string `json:"environments"`
	Models       []string `json:"models"`
	Kinds        []string `json:"kinds"`
}

// TraceReadStore is the read side of the trace store, used by the dashboard API.
type TraceReadStore interface {
	SearchTraces(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSearchResult, error)
	SearchTraceSpans(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSpanSearchResult, error)
	GetTraceStats(ctx context.Context, filters TraceFilters) (*TraceStats, error)
	GetTraceScoreMeans(ctx context.Context, filters TraceFilters) (map[string]float64, error)
	GetTraceHistogram(ctx context.Context, filters TraceFilters, bucketSizeSeconds int64) (*TraceHistogramResult, error)
	GetTraceBreakdown(ctx context.Context, filters TraceFilters, dimension string) ([]TraceBreakdownRow, error)
	SearchTraceSessions(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSessionSearchResult, error)
	GetTraceFilterData(ctx context.Context, projectIDs []string) (*TraceFilterData, error)
	ListTraceUploads(ctx context.Context, projectID string, ids []string) ([]*TraceUpload, error)
	ListProjectTraceKeys(ctx context.Context, projectID string, limit int) ([]TraceKey, error)
	SearchTraceScores(ctx context.Context, filters TraceScoreFilters, limit, offset int) ([]*TraceScore, error)
}

// TraceScoreFilters narrows a listing of scores across the traces of one project.
type TraceScoreFilters struct {
	ProjectID string
	IDs       []string
	Names     []string
	Sources   []string
	TraceIDs  []string
	SpanIDs   []string
	From      *time.Time
	To        *time.Time // exclusive: created_at < To
	// DataTypes is any of the TraceScoreType* values. Values and StringValues match exactly; ValueMin
	// and ValueMax bound the numeric value, inclusive.
	DataTypes    []string
	Values       []float64
	StringValues []string
	ValueMin     *float64
	ValueMax     *float64
	// BoolValues matches a value the way a boolean score is rendered: true for any value but zero,
	// false for zero.
	BoolValues []bool
}

// Score types, as a score is rendered: a boolean carries a numeric value and the boolean data type,
// a numeric score any other value; a text score carries the text data type, a categorical score
// any other string.
const (
	TraceScoreTypeNumeric     = "numeric"
	TraceScoreTypeBoolean     = "boolean"
	TraceScoreTypeCategorical = "categorical"
	TraceScoreTypeText        = "text"
	TraceScoreTypeCorrection  = "correction"
)

// traceScoreTypeClause is the predicate that selects one score type.
func traceScoreTypeClause(scoreType string) string {
	const dataType = "LOWER(COALESCE(data_type, ''))"
	switch scoreType {
	case TraceScoreTypeNumeric:
		return "(value IS NOT NULL AND " + dataType + " <> 'boolean')"
	case TraceScoreTypeBoolean:
		return "(value IS NOT NULL AND " + dataType + " = 'boolean')"
	case TraceScoreTypeText:
		return "(value IS NULL AND " + dataType + " = 'text')"
	case TraceScoreTypeCorrection:
		return "(value IS NULL AND " + dataType + " = 'correction')"
	case TraceScoreTypeCategorical:
		return "(value IS NULL AND " + dataType + " NOT IN ('text', 'correction'))"
	}
	return "1 = 0"
}

// MaxTraceSearchRunes caps a search term or tag in a trace filter. On SQLite each letter becomes a
// GLOB class of up to a dozen bytes and the engine refuses patterns past 50,000 bytes, so an
// unbounded term would fail the query instead of matching.
const MaxTraceSearchRunes = 1000

// traceContains returns the clause and argument that match a column holding before+literal as a
// substring, ignoring case. SQLite's LOWER and LIKE fold only ASCII, so it matches with GLOB and a
// pattern that lists each letter's case variants; the other dialects lowercase both sides.
func (s *RDBLogStore) traceContains(column, before, literal string) (string, string) {
	if s.db.Dialector.Name() == "sqlite" {
		return column + " GLOB ?", "*" + globLiteral(before) + globFold(literal) + "*"
	}
	pattern := "%" + strings.ToLower(escapeLike(before+literal)) + "%"
	switch s.db.Dialector.Name() {
	case "postgres":
		return column + " ILIKE ?", pattern
	case "clickhouse":
		return "lowerUTF8(" + column + ") LIKE ?", pattern
	default:
		return "LOWER(" + column + ") LIKE ?", pattern
	}
}

// globLiteral escapes the characters GLOB treats as wildcards.
func globLiteral(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r == '*' || r == '?' || r == '[' {
			b.WriteString("[" + string(r) + "]")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// globFold is a GLOB pattern matching v in any letter case: each letter becomes a class of its
// lower, upper and title forms.
func globFold(v string) string {
	var b strings.Builder
	for _, r := range v {
		variants := []rune{r}
		for _, alt := range []rune{unicode.ToLower(r), unicode.ToUpper(r), unicode.ToTitle(r)} {
			if !slices.Contains(variants, alt) {
				variants = append(variants, alt)
			}
		}
		if len(variants) == 1 {
			b.WriteString(globLiteral(string(r)))
			continue
		}
		b.WriteString("[" + string(variants) + "]")
	}
	return b.String()
}

// traceLike adds a case-insensitive substring match on the given columns, OR-ed together.
func (s *RDBLogStore) traceLike(query *gorm.DB, term string, columns ...string) *gorm.DB {
	clauses := make([]string, len(columns))
	args := make([]any, len(columns))
	for i, column := range columns {
		clauses[i], args[i] = s.traceContains(column, "", term)
	}
	return query.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

// traceTagMatch adds a case-insensitive match of one whole element of the stored tags JSON array.
// The array is stored compact, so an element starts right after "[" or ",". Inside a string every
// quote is escaped, so the encoded tag after one of those two can only be an element's start, and
// its closing quote can only be that element's end.
func (s *RDBLogStore) traceTagMatch(query *gorm.DB, tag string) *gorm.DB {
	encoded := traceTagPattern(tag)
	afterOpen, openArg := s.traceContains("tags", "[", encoded)
	afterComma, commaArg := s.traceContains("tags", ",", encoded)
	return query.Where("("+afterOpen+" OR "+afterComma+")", openArg, commaArg)
}

// applyTraceFilters narrows a query on the traces table.
func (s *RDBLogStore) applyTraceFilters(query *gorm.DB, filters TraceFilters) *gorm.DB {
	if len(filters.ProjectIDs) > 0 {
		query = query.Where("project_id IN ?", filters.ProjectIDs)
	}
	if len(filters.Sources) > 0 {
		query = query.Where("source IN ?", filters.Sources)
	}
	if len(filters.Environments) > 0 {
		query = query.Where("environment IN ?", filters.Environments)
	}
	// Kind and model live on spans: a trace matches when one of its spans matches both, as the
	// spans view matches them. A row-value IN works the same on Postgres, SQLite and ClickHouse,
	// which has no correlated subqueries. The subquery repeats the project filter so it reads only
	// the selected projects' spans.
	if len(filters.Kinds) > 0 || len(filters.Models) > 0 {
		var conditions []string
		var args []any
		if len(filters.ProjectIDs) > 0 {
			conditions = append(conditions, "project_id IN ?")
			args = append(args, filters.ProjectIDs)
		}
		if len(filters.Kinds) > 0 {
			conditions = append(conditions, "kind IN ?")
			args = append(args, filters.Kinds)
		}
		if len(filters.Models) > 0 {
			conditions = append(conditions, "model IN ?")
			args = append(args, filters.Models)
		}
		query = query.Where("(project_id, trace_id) IN (SELECT project_id, trace_id FROM trace_spans WHERE "+strings.Join(conditions, " AND ")+")", args...)
	}
	for _, tag := range filters.Tags {
		query = s.traceTagMatch(query, tag)
	}
	if filters.SessionID != "" {
		query = query.Where("session_id = ?", filters.SessionID)
	}
	if filters.UserID != "" {
		query = query.Where("user_id = ?", filters.UserID)
	}
	if filters.ExperimentID != "" {
		query = query.Where("experiment_id = ?", filters.ExperimentID)
	}
	if filters.TraceID != "" {
		query = query.Where("trace_id = ?", filters.TraceID)
	}
	if filters.Name != "" {
		query = query.Where("name = ?", filters.Name)
	}
	switch filters.Status {
	case TraceSpanStatusError:
		query = query.Where("error_count > 0")
	case TraceSpanStatusOK:
		query = query.Where("error_count = 0")
	case "in_progress":
		query = query.Where("in_progress = ?", true)
	}
	if filters.Search != "" {
		query = s.traceLike(query, filters.Search, "name", "input", "output")
	}
	query = s.traceTimeRange(query, "start_time", filters.StartTime, filters.EndTime, filters.EndTimeExclusive)
	if filters.MinCost != nil {
		query = query.Where("cost >= ?", *filters.MinCost)
	}
	if filters.MinTokens != nil {
		query = query.Where("total_tokens >= ?", *filters.MinTokens)
	}
	if filters.MinDuration != nil {
		query = query.Where("duration_ms >= ?", *filters.MinDuration)
	}
	return query
}

// traceSortColumns maps the API's sort keys onto columns. Anything else sorts by start time.
var traceSortColumns = map[string]string{"timestamp": "start_time", "duration": "duration_ms", "latency": "duration_ms", "tokens": "total_tokens", "cost": "cost", "name": "name"}

// traceOrder sorts by the requested column, then by every column of the row's identity in the
// same direction, so rows that tie on the sort column keep one order across pages.
func traceOrder(pagination PaginationOptions, identity ...string) string {
	column, ok := traceSortColumns[pagination.SortBy]
	if !ok {
		column = "start_time"
	}
	direction := "DESC"
	if strings.EqualFold(pagination.Order, "asc") {
		direction = "ASC"
	}
	var order strings.Builder
	order.WriteString(column + " " + direction)
	for _, key := range identity {
		order.WriteString(", " + key + " " + direction)
	}
	return order.String()
}

// traceTagPattern is how a tag appears inside the stored tags JSON array: JSON-encoded, so a
// quote or a backslash in the tag matches its escaped form.
func traceTagPattern(tag string) string {
	encoded, err := schemas.MarshalSorted(tag)
	if err != nil {
		return `"` + tag + `"`
	}
	return string(encoded)
}

func tracePage(pagination PaginationOptions) (limit, offset int) {
	limit = pagination.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	return limit, max(pagination.Offset, 0)
}

// SearchTraces returns one page of trace rollups, newest first by default.
func (s *RDBLogStore) SearchTraces(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSearchResult, error) {
	base := func() *gorm.DB { return s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters) }
	if err := base().Count(&pagination.TotalCount).Error; err != nil {
		return nil, fmt.Errorf("failed to count traces: %w", err)
	}
	limit, offset := tracePage(pagination)
	var traces []*Trace
	if err := base().Order(traceOrder(pagination, "project_id", "trace_id")).Limit(limit).Offset(offset).Find(&traces).Error; err != nil {
		return nil, fmt.Errorf("failed to search traces: %w", err)
	}
	pagination.Limit, pagination.Offset = limit, offset
	return &TraceSearchResult{Traces: traces, Pagination: pagination}, nil
}

// applyTraceSpanFilters narrows a query on the trace_spans table.
func (s *RDBLogStore) applyTraceSpanFilters(query *gorm.DB, filters TraceFilters) *gorm.DB {
	if len(filters.ProjectIDs) > 0 {
		query = query.Where("project_id IN ?", filters.ProjectIDs)
	}
	if len(filters.Sources) > 0 {
		query = query.Where("source IN ?", filters.Sources)
	}
	if len(filters.Kinds) > 0 {
		query = query.Where("kind IN ?", filters.Kinds)
	}
	if len(filters.Models) > 0 {
		query = query.Where("model IN ?", filters.Models)
	}
	if len(filters.Environments) > 0 {
		query = query.Where("environment IN ?", filters.Environments)
	}
	for _, tag := range filters.Tags {
		query = s.traceTagMatch(query, tag)
	}
	if filters.SessionID != "" {
		query = traceAttributed(query, "session_id", filters.SessionID, filters)
	}
	if filters.UserID != "" {
		query = traceAttributed(query, "user_id", filters.UserID, filters)
	}
	if filters.ExperimentID != "" {
		query = query.Where("experiment_id = ?", filters.ExperimentID)
	}
	if filters.TraceID != "" {
		query = query.Where("trace_id = ?", filters.TraceID)
	}
	if filters.Name != "" {
		query = query.Where("name = ?", filters.Name)
	}
	if filters.ParentSpanID != "" {
		// A Langfuse observation with no parent observation sits under its trace's own row, which is
		// not an observation, so that id is no parent here. A Braintrust root with the trace's id is.
		query = query.Where("parent_span_id = ? AND NOT (parent_span_id = trace_id AND source = ?)", filters.ParentSpanID, TraceSourceLangfuse)
	}
	if filters.RootOnly {
		// A Langfuse trace is stored as a root span whose id is the trace id: a Langfuse span under it
		// is still a root. A Braintrust root can also carry its trace's id, and is a real parent.
		query = query.Where("(parent_span_id IS NULL OR parent_span_id = '' OR (parent_span_id = trace_id AND source = ?))", TraceSourceLangfuse)
	}
	if filters.NonRootOnly {
		query = query.Where("(parent_span_id IS NOT NULL AND parent_span_id <> '' AND (parent_span_id <> trace_id OR source <> ?))", TraceSourceLangfuse)
	}
	if filters.ExcludeTraceRows {
		// Only a Langfuse trace object is stored as a span whose id is the trace id: a Braintrust
		// root can carry its trace's id and is a real span.
		query = query.Where("(span_id <> trace_id OR source <> ?)", TraceSourceLangfuse)
	}
	if filters.ExcludeErrors {
		query = query.Where("(status IS NULL OR status <> ?)", TraceSpanStatusError)
	}
	switch filters.Status {
	case TraceSpanStatusError, TraceSpanStatusOK:
		query = query.Where("status = ?", filters.Status)
	case "in_progress":
		// A span is running while a part is missing (partial) or no part has reported its end.
		query = query.Where("(partial = ? OR end_time IS NULL)", true)
	}
	if filters.Search != "" {
		query = s.traceLike(query, filters.Search, "name", "input", "output")
	}
	query = s.traceTimeRange(query, "start_time", filters.StartTime, filters.EndTime, filters.EndTimeExclusive)
	if filters.MinCost != nil {
		query = query.Where("cost >= ?", *filters.MinCost)
	}
	if filters.MinTokens != nil {
		query = query.Where("total_tokens >= ?", *filters.MinTokens)
	}
	if filters.MinDuration != nil {
		query = query.Where("duration_ms >= ?", *filters.MinDuration)
	}
	return query
}

// traceAttributed matches spans whose column holds value. With filters.TraceAttribution it also
// matches the spans of a trace whose Langfuse trace row (the span whose id is the trace id) holds
// it, since Langfuse sets the session and user on the trace rather than on each observation. A
// span that holds a value of its own is matched by that value only, as the observation reports it.
// column is one of the fixed column names the span filters pass, never request input.
func traceAttributed(query *gorm.DB, column, value string, filters TraceFilters) *gorm.DB {
	if !filters.TraceAttribution {
		return query.Where(column+" = ?", value)
	}
	traceRows := "SELECT project_id, trace_id FROM trace_spans WHERE " + column + " = ? AND span_id = trace_id AND source = ?"
	args := []any{value, value, TraceSourceLangfuse}
	if len(filters.ProjectIDs) > 0 {
		traceRows += " AND project_id IN ?"
		args = append(args, filters.ProjectIDs)
	}
	return query.Where("("+column+" = ? OR (("+column+" IS NULL OR "+column+" = '') AND (project_id, trace_id) IN ("+traceRows+")))", args...)
}

// SearchTraceSpans returns one page of spans across traces, newest first by default.
func (s *RDBLogStore) SearchTraceSpans(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSpanSearchResult, error) {
	base := func() *gorm.DB { return s.applyTraceSpanFilters(s.db.WithContext(ctx).Model(&TraceSpan{}), filters) }
	if err := base().Count(&pagination.TotalCount).Error; err != nil {
		return nil, fmt.Errorf("failed to count trace spans: %w", err)
	}
	limit, offset := tracePage(pagination)
	var spans []*TraceSpan
	if err := base().Order(traceOrder(pagination, "project_id", "trace_id", "span_id")).Limit(limit).Offset(offset).Find(&spans).Error; err != nil {
		return nil, fmt.Errorf("failed to search trace spans: %w", err)
	}
	pagination.Limit, pagination.Offset = limit, offset
	return &TraceSpanSearchResult{Spans: spans, Pagination: pagination}, nil
}

// GetTraceStats sums the rollups of the matching traces.
func (s *RDBLogStore) GetTraceStats(ctx context.Context, filters TraceFilters) (*TraceStats, error) {
	var stats TraceStats
	err := s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters).Select(`
		COUNT(*) AS trace_count,
		COALESCE(SUM(span_count), 0) AS span_count,
		COALESCE(SUM(llm_span_count), 0) AS llm_span_count,
		COALESCE(SUM(linked_span_count), 0) AS linked_span_count,
		COALESCE(SUM(CASE WHEN error_count > 0 THEN 1 ELSE 0 END), 0) AS error_trace_count,
		COALESCE(SUM(CASE WHEN in_progress THEN 1 ELSE 0 END), 0) AS in_progress_count,
		COALESCE(SUM(total_tokens), 0) AS total_tokens,
		COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
		COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(cached_read_tokens), 0) AS cached_read_tokens,
		COALESCE(SUM(cost), 0) AS total_cost,
		COALESCE(SUM(estimated_cost), 0) AS estimated_cost,
		COALESCE(SUM(unpriced_span_count), 0) AS unpriced_span_count,
		COALESCE(AVG(duration_ms), 0) AS avg_duration_ms`).Scan(&stats).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get trace stats: %w", err)
	}
	return &stats, nil
}

// GetTraceScoreMeans returns, for each numeric score name, the mean over the matching traces of
// each trace's own mean: the same figure as averaging the traces' rollup scores, in one query.
func (s *RDBLogStore) GetTraceScoreMeans(ctx context.Context, filters TraceFilters) (map[string]float64, error) {
	traces := s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters).Select("project_id, trace_id")
	// A trace is its project and its id: the same id in two projects is two traces.
	perTrace := s.db.WithContext(ctx).Model(&TraceScore{}).
		Select("project_id, trace_id, name, AVG(value) AS trace_mean").
		Where("value IS NOT NULL").Where("(project_id, trace_id) IN (?)", traces).
		// An expired score is left out before retention deletes it, as the trace rollup leaves it out.
		Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC())
	if len(filters.ProjectIDs) > 0 {
		perTrace = perTrace.Where("project_id IN ?", filters.ProjectIDs)
	}
	perTrace = perTrace.Group("project_id, trace_id, name")
	var rows []struct {
		Name      string
		ScoreMean float64
	}
	if err := s.db.WithContext(ctx).Table("(?) AS per_trace", perTrace).Select("name, AVG(trace_mean) AS score_mean").Group("name").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to average trace scores: %w", err)
	}
	means := make(map[string]float64, len(rows))
	for _, row := range rows {
		means[row.Name] = row.ScoreMean
	}
	return means, nil
}

// traceBucketExpr buckets start_time into bucketSizeSeconds-wide unix buckets.
func traceBucketExpr(dialect string, bucketSizeSeconds int64) string {
	switch dialect {
	case "sqlite":
		return sqliteFloorBucket("start_time", bucketSizeSeconds)
	case "clickhouse":
		// toUnixTimestamp returns UInt32 (overflows before 1970) and intDiv truncates toward zero;
		// floor DateTime64 milliseconds to signed seconds and subtract positiveModulo so every
		// bucket aligns downward like SQLite and Postgres.
		sec := "intDiv(toUnixTimestamp64Milli(start_time) - positiveModulo(toUnixTimestamp64Milli(start_time), 1000), 1000)"
		return fmt.Sprintf("toInt64(%[1]s - positiveModulo(%[1]s, toInt64(%[2]d)))", sec, bucketSizeSeconds)
	default:
		return fmt.Sprintf("CAST(FLOOR(EXTRACT(EPOCH FROM start_time) / %d) * %d AS BIGINT)", bucketSizeSeconds, bucketSizeSeconds)
	}
}

// MaxTraceHistogramBuckets caps the buckets one histogram returns, bounded or not.
const MaxTraceHistogramBuckets = 2000

// ErrTooManyHistogramBuckets is returned when the bucket size splits the matching traces into more
// than MaxTraceHistogramBuckets buckets.
var ErrTooManyHistogramBuckets = errors.New("bucket_size_seconds is too small for this time range")

// ErrHistogramRangeOutOfBounds is returned when the bucket size aligns the range's first bucket
// before year 0, which a JSON timestamp cannot encode.
var ErrHistogramRangeOutOfBounds = errors.New("bucket_size_seconds aligns the time range outside the supported years")

// The first and last Unix second whose year a JSON timestamp can encode.
var (
	minHistogramUnix = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	maxHistogramUnix = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC).Unix()
)

// traceHistogramEncodable reports whether the first aligned bucket of a range starting at from is
// a year a JSON timestamp can encode.
func traceHistogramEncodable(from time.Time, bucketSizeSeconds int64) bool {
	start := from.Unix() - bucketRemainder(from.Unix(), bucketSizeSeconds)
	return start >= minHistogramUnix
}

// GetTraceHistogram counts traces per time bucket. Empty buckets inside the filter's time range
// are returned as zeros, so the chart has no gaps.
func (s *RDBLogStore) GetTraceHistogram(ctx context.Context, filters TraceFilters, bucketSizeSeconds int64) (*TraceHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	if filters.StartTime != nil && filters.EndTime != nil && traceHistogramBucketCount(*filters.StartTime, *filters.EndTime, bucketSizeSeconds) > MaxTraceHistogramBuckets {
		return nil, ErrTooManyHistogramBuckets
	}
	if filters.StartTime != nil && filters.EndTime != nil && !traceHistogramEncodable(*filters.StartTime, bucketSizeSeconds) {
		return nil, ErrHistogramRangeOutOfBounds
	}
	var rows []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Count           int64   `gorm:"column:count"`
		Errors          int64   `gorm:"column:errors"`
		TotalTokens     int64   `gorm:"column:total_tokens"`
		TotalCost       float64 `gorm:"column:total_cost"`
	}
	selectClause := fmt.Sprintf(`%s AS bucket_timestamp, COUNT(*) AS count,
		COALESCE(SUM(CASE WHEN error_count > 0 THEN 1 ELSE 0 END), 0) AS errors,
		COALESCE(SUM(total_tokens), 0) AS total_tokens, COALESCE(SUM(cost), 0) AS total_cost`, traceBucketExpr(s.db.Dialector.Name(), bucketSizeSeconds))
	query := s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters).Select(selectClause).Group("bucket_timestamp").Order("bucket_timestamp ASC")
	// A bounded range was capped above from the range alone. Without both bounds only the data
	// limits the bucket count, so one row past the cap is read to detect the overflow.
	unbounded := filters.StartTime == nil || filters.EndTime == nil
	if unbounded {
		query = query.Limit(MaxTraceHistogramBuckets + 1)
	}
	if err := query.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to get trace histogram: %w", err)
	}
	if unbounded && len(rows) > MaxTraceHistogramBuckets {
		return nil, ErrTooManyHistogramBuckets
	}
	byTimestamp := make(map[int64]TraceHistogramBucket, len(rows))
	for _, row := range rows {
		if row.BucketTimestamp < minHistogramUnix || row.BucketTimestamp > maxHistogramUnix {
			return nil, ErrHistogramRangeOutOfBounds
		}
		byTimestamp[row.BucketTimestamp] = TraceHistogramBucket{Timestamp: time.Unix(row.BucketTimestamp, 0).UTC(), Count: row.Count, Errors: row.Errors, TotalTokens: row.TotalTokens, TotalCost: row.TotalCost}
	}
	result := &TraceHistogramResult{BucketSizeSeconds: bucketSizeSeconds}
	if timestamps := generateBucketTimestamps(filters.StartTime, filters.EndTime, bucketSizeSeconds); len(timestamps) > 0 {
		for _, ts := range timestamps {
			bucket, ok := byTimestamp[ts]
			if !ok {
				bucket = TraceHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
			}
			result.Buckets = append(result.Buckets, bucket)
		}
		return result, nil
	}
	for _, row := range rows {
		result.Buckets = append(result.Buckets, byTimestamp[row.BucketTimestamp])
	}
	return result, nil
}

// traceHistogramBucketCount is how many buckets a bounded histogram fills: from the boundary at or
// before from to the bucket that holds to, both included. It counts in Unix seconds, so bounds
// centuries apart cannot overflow a time.Duration.
func traceHistogramBucketCount(from, to time.Time, bucketSizeSeconds int64) int64 {
	start := from.Unix() - bucketRemainder(from.Unix(), bucketSizeSeconds)
	end := to.Unix()
	if end < start {
		return 0
	}
	return (end-start)/bucketSizeSeconds + 1
}

// bucketRemainder is the remainder of a divided by b, never negative for a positive b.
func bucketRemainder(a, b int64) int64 {
	r := a % b
	if r < 0 {
		r += b
	}
	return r
}

// GetTraceBreakdown splits the overview by "project" or "source".
func (s *RDBLogStore) GetTraceBreakdown(ctx context.Context, filters TraceFilters, dimension string) ([]TraceBreakdownRow, error) {
	column := map[string]string{"project": "project_id", "source": "source", "environment": "environment"}[dimension]
	if column == "" {
		return nil, fmt.Errorf("unknown trace breakdown dimension %q", dimension)
	}
	var rows []TraceBreakdownRow
	err := s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters).Select(column + ` AS key_value, COUNT(*) AS trace_count,
		COALESCE(SUM(total_tokens), 0) AS total_tokens, COALESCE(SUM(cost), 0) AS total_cost,
		COALESCE(SUM(CASE WHEN error_count > 0 THEN 1 ELSE 0 END), 0) AS error_trace_count,
		COALESCE(SUM(llm_span_count), 0) AS llm_span_count, COALESCE(SUM(linked_span_count), 0) AS linked_span_count`).
		Group(column).Order("trace_count DESC").Limit(100).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get trace breakdown: %w", err)
	}
	return rows, nil
}

// SearchTraceSessions groups the matching traces that carry a session id into sessions, most
// recently active first.
func (s *RDBLogStore) SearchTraceSessions(ctx context.Context, filters TraceFilters, pagination PaginationOptions) (*TraceSessionSearchResult, error) {
	base := func() *gorm.DB {
		return s.applyTraceFilters(s.db.WithContext(ctx).Model(&Trace{}), filters).Where("session_id <> ''")
	}
	// Counted in the database over the grouped sessions, with no cap and no rows loaded.
	if err := s.db.WithContext(ctx).Table("(?) AS sessions", base().Select("project_id, session_id").Group("project_id, session_id")).
		Count(&pagination.TotalCount).Error; err != nil {
		return nil, fmt.Errorf("failed to count trace sessions: %w", err)
	}
	limit, offset := tracePage(pagination)
	var rows []struct {
		ProjectID, SessionID, UserID string
		TraceCount, TotalTokens      int64
		ErrorCount                   int64
		TotalCost                    float64
		FirstSeen, LastSeen          aggregatedTime
	}
	err := base().Select(`project_id, session_id, COUNT(*) AS trace_count, MIN(start_time) AS first_seen, MAX(start_time) AS last_seen,
		COALESCE(SUM(total_tokens), 0) AS total_tokens, COALESCE(SUM(cost), 0) AS total_cost,
		COALESCE(SUM(CASE WHEN error_count > 0 THEN 1 ELSE 0 END), 0) AS error_count, MAX(user_id) AS user_id`).
		Group("project_id, session_id").Order("last_seen DESC, session_id DESC, project_id DESC").Limit(limit).Offset(offset).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to search trace sessions: %w", err)
	}
	sessions := make([]*TraceSession, len(rows))
	for i, row := range rows {
		sessions[i] = &TraceSession{
			ProjectID: row.ProjectID, SessionID: row.SessionID, UserID: row.UserID, TraceCount: row.TraceCount, TotalTokens: row.TotalTokens,
			ErrorCount: row.ErrorCount, TotalCost: row.TotalCost, FirstSeen: time.Time(row.FirstSeen), LastSeen: time.Time(row.LastSeen),
		}
	}
	pagination.Limit, pagination.Offset = limit, offset
	return &TraceSessionSearchResult{Sessions: sessions, Pagination: pagination}, nil
}

// aggregatedTime scans the result of MIN or MAX over a time column. SQLite returns such an
// aggregate as text, because the column's declared type does not carry through the aggregate.
type aggregatedTime time.Time

func (t *aggregatedTime) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*t = aggregatedTime{}
	case time.Time:
		*t = aggregatedTime(v)
	case []byte:
		return t.parse(string(v))
	case string:
		return t.parse(v)
	default:
		return fmt.Errorf("cannot scan %T into a time", value)
	}
	return nil
}

func (t *aggregatedTime) parse(text string) error {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999Z07:00", time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			*t = aggregatedTime(parsed.UTC())
			return nil
		}
	}
	return fmt.Errorf("cannot parse %q as a time", text)
}

// GetTraceFilterData returns the distinct values the filter bar offers for the given projects.
func (s *RDBLogStore) GetTraceFilterData(ctx context.Context, projectIDs []string) (*TraceFilterData, error) {
	distinct := func(model any, column string) ([]string, error) {
		query := s.db.WithContext(ctx).Model(model).Where(column + " <> ''")
		if len(projectIDs) > 0 {
			query = query.Where("project_id IN ?", projectIDs)
		}
		var values []string
		if err := query.Distinct(column).Order(column).Limit(200).Pluck(column, &values).Error; err != nil {
			return nil, fmt.Errorf("failed to list trace %s values: %w", column, err)
		}
		return values, nil
	}
	var data TraceFilterData
	var err error
	if data.Sources, err = distinct(&Trace{}, "source"); err != nil {
		return nil, err
	}
	if data.Environments, err = distinct(&Trace{}, "environment"); err != nil {
		return nil, err
	}
	if data.Models, err = distinct(&TraceSpan{}, "model"); err != nil {
		return nil, err
	}
	if data.Kinds, err = distinct(&TraceSpan{}, "kind"); err != nil {
		return nil, err
	}
	return &data, nil
}

// ListTraceUploads returns the named uploads of a project, without their bytes.
func (s *RDBLogStore) ListTraceUploads(ctx context.Context, projectID string, ids []string) ([]*TraceUpload, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var uploads []*TraceUpload
	err := s.db.WithContext(ctx).Omit("data").Where("project_id = ? AND id IN ?", projectID, ids).Find(&uploads).Error
	return uploads, err
}

// ListProjectTraceKeys returns up to limit traces of a project, for deleting a project's data in
// batches.
//
// Every table a delete clears is read, not only the rollups: spans and parts are stored before the
// first rollup runs, so a trace can exist with no rollup row yet, scores and comments can outlive
// every other row of their trace, and a delete that failed part way can leave only links.
func (s *RDBLogStore) ListProjectTraceKeys(ctx context.Context, projectID string, limit int) ([]TraceKey, error) {
	seen := make(map[TraceKey]struct{})
	var keys []TraceKey
	for _, table := range traceChildTables {
		if len(keys) >= limit {
			break
		}
		var found []TraceKey
		if err := s.db.WithContext(ctx).Table(table).Distinct("project_id", "trace_id").
			Where("project_id = ?", projectID).Limit(limit).Scan(&found).Error; err != nil {
			return nil, err
		}
		for _, key := range found {
			if _, dup := seen[key]; dup || len(keys) >= limit {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// traceTimeRange bounds a timestamp column: inclusive below, and inclusive or exclusive above. The
// bounds go through timestampBound, so a bound inside a second keeps its fraction on ClickHouse.
// They are bound in UTC, as the trace tables store their times: SQLite compares the text, so a
// bound written with another offset would compare its clock reading rather than its instant.
func (s *RDBLogStore) traceTimeRange(query *gorm.DB, column string, from, to *time.Time, toExclusive bool) *gorm.DB {
	dialect := s.db.Dialector.Name()
	if from != nil {
		placeholder, arg := timestampBound(dialect, from.UTC(), lowerTimeBound)
		query = query.Where(column+" >= "+placeholder, arg)
	}
	if to != nil {
		if toExclusive {
			// column < to holds for a whole-millisecond column exactly when column < to rounded up.
			placeholder, arg := timestampBound(dialect, to.UTC(), lowerTimeBound)
			query = query.Where(column+" < "+placeholder, arg)
		} else {
			placeholder, arg := timestampBound(dialect, to.UTC(), upperTimeBound)
			query = query.Where(column+" <= "+placeholder, arg)
		}
	}
	return query
}

// SearchTraceScores lists a project's scores, newest first.
func (s *RDBLogStore) SearchTraceScores(ctx context.Context, filters TraceScoreFilters, limit, offset int) ([]*TraceScore, error) {
	query := s.db.WithContext(ctx).Where("project_id = ?", filters.ProjectID)
	for column, values := range map[string][]string{"id": filters.IDs, "name": filters.Names, "source": filters.Sources, "trace_id": filters.TraceIDs, "span_id": filters.SpanIDs} {
		if len(values) > 0 {
			query = query.Where(column+" IN ?", values)
		}
	}
	query = s.traceTimeRange(query, "created_at", filters.From, filters.To, true)
	if len(filters.DataTypes) > 0 {
		clauses := make([]string, len(filters.DataTypes))
		for i, scoreType := range filters.DataTypes {
			clauses[i] = traceScoreTypeClause(scoreType)
		}
		query = query.Where("(" + strings.Join(clauses, " OR ") + ")")
	}
	if len(filters.Values) > 0 {
		query = query.Where("value IN ?", filters.Values)
	}
	if len(filters.StringValues) > 0 {
		query = query.Where("string_value IN ?", filters.StringValues)
	}
	if len(filters.BoolValues) > 0 {
		clauses := make([]string, 0, 2)
		for _, value := range filters.BoolValues {
			if value {
				clauses = append(clauses, "value <> 0")
			} else {
				clauses = append(clauses, "value = 0")
			}
		}
		query = query.Where("(" + strings.Join(clauses, " OR ") + ")")
	}
	if filters.ValueMin != nil {
		query = query.Where("value >= ?", *filters.ValueMin)
	}
	if filters.ValueMax != nil {
		query = query.Where("value <= ?", *filters.ValueMax)
	}
	var scores []*TraceScore
	if err := query.Order("created_at DESC, id DESC").Limit(limit).Offset(offset).Find(&scores).Error; err != nil {
		return nil, fmt.Errorf("failed to search trace scores: %w", err)
	}
	return scores, nil
}
