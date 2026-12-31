package logstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/bytedance/sonic"
	"gorm.io/gorm"
)

// The governance diagnostics dump asks the logs three questions about a set of counters: what each counter's
// rows add up to since its window started, what the rows of one root entity (a user, a virtual key, a provider
// or a model) add up to over the whole retention, and what those rows look like with every payload stripped.
// The totals are reduced by the database and use the usage sync's rules (usageSelect and usageSourceRow), so
// they agree with UsageTotals for the same counter and window.
//
// Every read is bounded: each query runs under its own timeout, the reads run one at a time on one connection,
// and the row and group reads are capped. There is no pause between reads: each query is bounded by an index or
// a row budget, and a dump makes about a hundred of them, so a pause per query cost the dump more time than the
// database spent on the reads. On PostgreSQL each read runs with JIT
// and parallel workers off (see governanceRead). A counter window over the row budget is skipped rather than read: PostgreSQL finds where the
// newest MaxRows rows of a table start by inc_number (see governanceInsertFloor), so the check costs two index
// probes and does not trust the planner's statistics, which on a busy logs table can be hours old; ClickHouse
// counts the window's rows; SQLite has neither here and relies on the timeout. The root totals over the whole
// retention are skipped on PostgreSQL when the root has more than MaxRows rows, counted up to one past it. The
// stripped rows walk the root's rows newest first (a provider or model root, every caller's) and look at no more
// than MaxRows of them per table (on ClickHouse, from the timestamp of its MaxRows-th newest row on). A query that fails or is skipped is reported with the table and counters it was
// for, never as a zero. A counter window skipped this way can be totalled exactly in time slices instead
// (GovernanceSlicedCounterUsage), or by its scope (GovernanceScopeUsage, PostgreSQL and ClickHouse).
//
// On PostgreSQL a totals query matches every counter of a kind at once: it joins each row's ids against the
// counters' (id, window start) list, passed as one JSON parameter, so a root with thousands of counters costs
// one scan of the window per table instead of one scan per GovernanceDiagnosticsMaxLikeIDs of them. The other
// dialects match GovernanceDiagnosticsMaxLikeIDs ids at a time by text.

// GovernanceDiagnosticsReader is implemented by stores that can answer the governance dump's log queries.
type GovernanceDiagnosticsReader interface {
	// GovernanceCounterUsage totals, per counter, the rows that charged it since the counter's window start and
	// before until, the caller's cutoff, split by table, node, day and status. A query that fails is returned as a failure naming its counters;
	// the other queries still run.
	GovernanceCounterUsage(ctx context.Context, counters []UsageCounter, until time.Time, limits GovernanceQueryLimits) ([]GovernanceUsageGroup, []GovernanceUsageFailure)
	// GovernanceSlicedCounterUsage totals each pass of counters on one table the same way, exactly, over the rows
	// before until, however many rows their windows hold, in one walk of time slices of at most limits.MaxRows rows (see governanceslices.go).
	// It is for the windows GovernanceCounterUsage skipped, and has no time limit of its own: ctx stops it. It
	// returns the groups of the slices it summed, per pass, and the walk, which says how far it got and why it
	// stopped early.
	GovernanceSlicedCounterUsage(ctx context.Context, table string, passes [][]UsageCounter, until time.Time, limits GovernanceQueryLimits) ([][]GovernanceUsageGroup, GovernanceSliceWalk)
	// GovernanceRootUsage totals the rows of one root entity over the whole retention, per counter they name,
	// split the same way. When counterIDs is not empty only those counters are totalled. It returns at most
	// maxGroups groups, newest first, and whether more existed. A skipped query returns an error wrapping
	// ErrGovernanceQuerySkipped.
	GovernanceRootUsage(ctx context.Context, root GovernanceLogRoot, counterIDs []string, maxGroups int, limits GovernanceQueryLimits) ([]GovernanceUsageGroup, bool, error)
	// GovernanceUsageRows streams to emit the stripped rows of root that name any of the ids, or with uncharged
	// set also those that name no budget and no rate limit, and are not older than since, newest first, at most limit of them, and returns whether more existed. An error from emit
	// stops the read and is returned. A read the row budget cut short emits the rows it read and returns an
	// error wrapping ErrGovernanceRowsCapped that says where it stopped looking. Only the first
	// GovernanceDiagnosticsMaxLikeIDs of each id list are matched, and a longer list returns that error too.
	GovernanceUsageRows(ctx context.Context, root GovernanceLogRoot, budgetIDs, rateLimitIDs []string, uncharged bool, since time.Time, limit int, limits GovernanceQueryLimits, emit func(GovernanceUsageRow) error) (bool, error)
	// GovernanceScopeUsage totals each counter window over the logs rows in its scope, from mv_logs_hourly's
	// whole hours plus raw rows for the rest of the window, or on ClickHouse, which has no view, from raw rows
	// only (see governancescopeusage.go). Every read ends at until; a zero until fails every usage. It returns one
	// usage per counter, in order; SQLite returns each with Err set.
	GovernanceScopeUsage(ctx context.Context, counters []GovernanceScopeCounter, until time.Time, limits GovernanceQueryLimits) []GovernanceScopeUsage
	// GovernanceLogViewsRefreshing reports whether any gateway instance is refreshing the materialized views of
	// the logs table now. It is false on a store without those views.
	GovernanceLogViewsRefreshing(ctx context.Context) (bool, error)
}

// GovernanceQueryLimits bounds the diagnostics reads so they never compete with the gateway for the database.
//
// MaxRows is the row count above which a counter window is skipped, and the most rows of the root's a stripped
// rows read looks at per table. On PostgreSQL root totals check it against a count of the root's rows that stops
// one past it, and the view part of a scope total against the planner's estimate (the view is small and
// refreshed); ClickHouse checks a count() everywhere.
type GovernanceQueryLimits struct {
	PerQuery time.Duration // timeout of each query; zero leaves the caller's context as it is
	MaxRows  int64         // row budget; zero disables it
}

// ErrGovernanceQuerySkipped marks a diagnostics query the row budget skipped.
var ErrGovernanceQuerySkipped = errors.New("skipped")

// ErrGovernanceRowsCapped marks a diagnostics read that is incomplete because of a cap: the row budget cut it
// short, so it returned the newest rows it could read and older rows were not read, or it was given more counter
// ids than one query matches.
var ErrGovernanceRowsCapped = errors.New("capped")

// GovernanceLogRoot selects the rows of one root entity through an indexed column. Exactly one kind of
// filter is set: UserID, VirtualKeyID, or Provider with an optional Model.
type GovernanceLogRoot struct {
	UserID       string
	VirtualKeyID string
	Provider     string
	Model        string
}

// GovernanceUsageGroup is what the rows of one table that name one counter add up to, for one node, one UTC
// day and one status. Cost, Tokens and Requests follow the usage sync's rules, so a processing row counts in
// Rows and adds nothing else. Kind is "budget" or "rate_limit" for root totals; for counter totals it is the
// counter's window: "budget", "rate_limit_tokens" or "rate_limit_requests", and only that window's value is
// set. NodeID is empty on tables that do not record the node.
type GovernanceUsageGroup struct {
	Table     string    `json:"table"`
	Kind      string    `json:"kind"`
	CounterID string    `json:"counter_id"`
	NodeID    string    `json:"node_id"`
	Day       string    `json:"day"`
	Status    string    `json:"status"`
	Rows      int64     `json:"rows"`
	Cost      float64   `json:"cost"`
	Tokens    int64     `json:"tokens"`
	Requests  int64     `json:"requests"`
	LastAt    time.Time `json:"last_at"`
	Since     time.Time `json:"since,omitzero"`
}

// GovernanceUsageRow is one log row stripped to the columns that explain a governance charge. Columns a table
// does not have are empty.
type GovernanceUsageRow struct {
	Table        string    `json:"table"`
	ID           string    `json:"id"`
	IncNumber    *int64    `json:"inc_number,omitempty"`
	Timestamp    time.Time `json:"timestamp"`
	NodeID       string    `json:"cluster_node_id,omitempty"`
	Status       string    `json:"status"`
	Cost         float64   `json:"cost"`
	TotalTokens  int64     `json:"total_tokens"`
	IsRequest    bool      `json:"is_request"`
	SkipRequests bool      `json:"skip_requests,omitempty"`
	SkipTokens   bool      `json:"skip_tokens,omitempty"`
	BudgetIDs    []string  `json:"budget_ids,omitempty"`
	RateLimitIDs []string  `json:"rate_limit_ids,omitempty"`
	UserID       string    `json:"user_id,omitempty"`
	VirtualKeyID string    `json:"virtual_key_id,omitempty"`
	Provider     string    `json:"provider,omitempty"`
	Model        string    `json:"model,omitempty"`
}

// GovernanceDiagnosticsMaxLikeIDs caps how many counter ids one query matches by text, which bounds each
// statement's size and per-row matching work. Outside PostgreSQL the totals read a larger set in several
// queries; GovernanceUsageRows reads the first this many of each kind only everywhere.
const GovernanceDiagnosticsMaxLikeIDs = 200

// GovernanceUsageKindName names a counter window the way groups and failures name it: budget,
// rate_limit_tokens or rate_limit_requests.
func GovernanceUsageKindName(kind UsageKind) string {
	switch kind {
	case UsageRateLimitTokens:
		return "rate_limit_tokens"
	case UsageRateLimitRequests:
		return "rate_limit_requests"
	default:
		return "budget"
	}
}

// governanceGroupRecord is one aggregated row as the database returns it.
type governanceGroupRecord struct {
	CounterID string
	NodeID    string
	Day       string
	Status    string
	RowCount  int64
	Cost      float64
	Tokens    int64
	Requests  int64
	LastAt    string
}

// governanceInnerSelect is the per-row select every diagnostics query reads from: the usage rules' columns
// (usageSelect) plus the node, which only logs records.
func (s *RDBLogStore) governanceInnerSelect(source usageSource) string {
	node := "''"
	if source.table == "logs" {
		node = "COALESCE(cluster_node_id, '')"
	}
	return s.usageSelect(source) + ", " + node + " AS node_id"
}

// governanceSinceCondition bounds rows to those not older than since on every dialect (see
// governanceTimeAtLeast). A zero since adds no bound.
func (s *RDBLogStore) governanceSinceCondition(query string, args []any, since time.Time) (string, []any) {
	if since.IsZero() {
		return query, args
	}
	condition, arg := s.governanceTimeAtLeast(since)
	return query + " AND " + condition, append(args, arg)
}

// governanceLikeCondition matches rows whose JSON id column names any of ids, as a quoted array element, encoded
// the way the row's hook wrote it. The array's opening bracket is read as a comma, so every element follows one. A
// quote inside a stored id is escaped and never follows a comma directly, so an id that contains a quoted one does not
// match for it. Backslash is the default LIKE escape on PostgreSQL and ClickHouse. SQLite's LIKE ignores ASCII case, so
// it searches for the text with instr instead.
func (s *RDBLogStore) governanceLikeCondition(column string, ids []string) (string, []any) {
	sqlite := s.db.Dialector.Name() == "sqlite"
	elements := "',' || substr(COALESCE(" + column + ", ''), 2)"
	parts := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		element, _ := sonic.MarshalString(id) // a string always encodes
		if sqlite {
			parts[i], args[i] = "instr("+elements+", ?) > 0", ","+element
			continue
		}
		parts[i], args[i] = elements+" LIKE ?", "%,"+escapeLike(element)+"%"
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// governanceExpand turns an inner per-row query into one row per distinct counter id the row names in idColumn,
// with the id as cid (see governanceAggregate).
func (s *RDBLogStore) governanceExpand(inner, idColumn string) string {
	switch s.db.Dialector.Name() {
	case "postgres":
		// The DISTINCT runs per row, inside the lateral, so PostgreSQL never sorts the window's rows with their id
		// columns (a DISTINCT over t.* would, on disk for a shared budget whose window matches every row). OFFSET 0
		// keeps the expansion a subquery of its own, so a join to it hashes the joined table once; pulled up, the
		// planner ran the join inside the per-row lateral loop, once per row of the window.
		return fmt.Sprintf("SELECT t.*, j.cid FROM (%s) t CROSS JOIN LATERAL (SELECT DISTINCT e.cid FROM jsonb_array_elements_text(CASE WHEN t.%s IS JSON ARRAY THEN t.%s::jsonb ELSE '[]'::jsonb END) AS e(cid)) AS j OFFSET 0", inner, idColumn, idColumn)
	case "clickhouse":
		return fmt.Sprintf("SELECT t.*, cid FROM (%s) t ARRAY JOIN arrayDistinct(JSONExtract(t.%s, 'Array(String)')) AS cid", inner, idColumn)
	default:
		return fmt.Sprintf("SELECT DISTINCT t.*, j.value AS cid FROM (%s) t, json_each(CASE WHEN json_valid(t.%s) AND json_type(t.%s) = 'array' THEN t.%s ELSE '[]' END) AS j", inner, idColumn, idColumn, idColumn)
	}
}

// governanceAggregate sums the rows of expand, one row per row of the logs and counter id it names (see
// governanceExpand), joined by join (see governanceWindowJoin) and filtered by the outer condition filter (on
// cid and the row's columns) when given, per group of cid, node, day and status, with the usage rules. The rules
// already ran in the inner select: a processing row adds no usage, a row marked skip_tokens adds no tokens, and a
// request is a row whose request column matched and that is not marked skip_requests.
func (s *RDBLogStore) governanceAggregate(expand, join, filter string, limit int) string {
	var day, last string
	newest := "MAX(timestamp)"
	switch s.db.Dialector.Name() {
	case "postgres":
		day = "to_char(timezone('UTC', timestamp), 'YYYY-MM-DD')"
		last = "to_char(timezone('UTC', MAX(timestamp)), 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')"
	case "clickhouse":
		day = "toString(toDate(timestamp, 'UTC'))"
		last = "formatDateTime(MAX(timestamp), '%Y-%m-%dT%H:%i:%S.%fZ', 'UTC')"
	default:
		day = "strftime('%Y-%m-%d', timestamp)"
		// SQLite stores a timestamp as text with its UTC offset, which does not order by time.
		newest = "MAX(julianday(timestamp))"
		last = "strftime('%Y-%m-%dT%H:%M:%fZ', " + newest + ")"
	}
	notProcessing := "status <> '" + processingStatus + "'"
	query := fmt.Sprintf(`SELECT cid AS counter_id, node_id, %s AS day, status, COUNT(*) AS row_count,
SUM(CASE WHEN %s THEN cost ELSE 0 END) AS cost,
SUM(CASE WHEN %s AND skip_tokens = 0 THEN total_tokens ELSE 0 END) AS tokens,
SUM(CASE WHEN %s AND is_request = 1 AND skip_requests = 0 THEN 1 ELSE 0 END) AS requests,
%s AS last_at
FROM (%s) e%s`, day, notProcessing, notProcessing, notProcessing, last, expand, join)
	if filter != "" {
		query += " WHERE " + filter
	}
	query += " GROUP BY cid, node_id, " + day + ", status ORDER BY " + newest + " DESC"
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}
	return query
}

// governanceWindowJoin is, on PostgreSQL, the join of the expanded rows of governanceAggregate to the counters
// they are read for, and its one argument: the ids with their window starts as a JSON array, which
// jsonb_to_recordset turns into a table PostgreSQL hashes once. A row counts for a counter when it names the
// counter's id and is not older than its window start; a counter with no start (nil sinces, or a zero start)
// counts every row. One parameter carries any number of counters, which a list of placeholders could not
// (PostgreSQL takes at most 65535 per statement), and the match costs a hash lookup per id a row names rather
// than one comparison per counter.
func governanceWindowJoin(ids []string, sinces map[string]time.Time) (string, any, error) {
	type window struct {
		ID    string     `json:"id"`
		Since *time.Time `json:"since"`
	}
	windows := make([]window, len(ids))
	for i, id := range ids {
		windows[i].ID = id
		if since := sinces[id]; !since.IsZero() {
			utc := since.UTC()
			windows[i].Since = &utc
		}
	}
	data, err := json.Marshal(windows)
	if err != nil {
		return "", nil, err
	}
	return " JOIN jsonb_to_recordset(?::jsonb) AS w(id text, since timestamptz) ON w.id = e.cid AND (w.since IS NULL OR e.timestamp >= w.since)", string(data), nil
}

// runGovernanceAggregate runs one aggregate as a diagnostics read (see governanceRead).
func (s *RDBLogStore) runGovernanceAggregate(ctx context.Context, query string, args []any, limits GovernanceQueryLimits) ([]governanceGroupRecord, error) {
	var records []governanceGroupRecord
	if err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		return db.Raw(query, args...).Scan(&records).Error
	}); err != nil {
		return nil, err
	}
	return records, nil
}

// governanceRead runs one diagnostics read under its own timeout. On PostgreSQL it runs in
// a transaction with JIT, sorts and parallel workers off. The reads are bounded scans the JIT compiler only slows down (it took
// 0.95 s of one logs_rows read on a busy logs table). Sorts off makes the planner group by hashing: on a recent
// window, whose statistics can be hours old, it estimated 9 rows where 183k were, and sorted the 734k expanded
// rows for the GROUP BY, spilling 240 MB to disk, where a hash keeps one entry per group. The reads need no
// other sort: the rows come in timestamp order from the index, and the groups are few. Without parallel workers a
// read uses one Postgres core at most: a dump may take longer, but must not take the cores the gateway's own
// writes need. SET LOCAL keeps the settings to this transaction, so the pooled connection goes back to the gateway as it was.
func (s *RDBLogStore) governanceRead(ctx context.Context, limits GovernanceQueryLimits, read func(db *gorm.DB) error) error {
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	db := s.db.WithContext(queryCtx)
	if s.db.Dialector.Name() != "postgres" {
		return read(db)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, setting := range []string{"SET LOCAL jit = off", "SET LOCAL enable_sort = off", "SET LOCAL max_parallel_workers_per_gather = 0"} {
			if err := tx.Exec(setting).Error; err != nil {
				return err
			}
		}
		return read(tx)
	})
}

// governanceQueryContext bounds one diagnostics query. A zero perQuery leaves ctx as it is.
func governanceQueryContext(ctx context.Context, perQuery time.Duration) (context.Context, context.CancelFunc) {
	if perQuery <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, perQuery)
}

// governanceEstimateRows is the row count the row budget is checked against for query, which selects the rows
// a read scans, and false when there is none: the guard is off or the dialect has none here (SQLite). On
// PostgreSQL it is the planner's estimate, and an EXPLAIN that fails gives no estimate and no error. On
// ClickHouse, which has no estimate, it is a count() of query's rows with FINAL off (see
// governanceClickHouseCount); a count that fails returns its error,
// so the read it guards is not run.
func (s *RDBLogStore) governanceEstimateRows(ctx context.Context, query string, args []any, limits GovernanceQueryLimits) (int64, bool, error) {
	if limits.MaxRows <= 0 {
		return 0, false, nil
	}
	dialect := s.db.Dialector.Name()
	if dialect == "clickhouse" {
		count, err := s.governanceClickHouseCount(ctx, query, args, limits)
		if err != nil {
			return 0, false, err
		}
		return count, true, nil
	}
	if dialect != "postgres" {
		return 0, false, nil
	}
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	var plan []byte
	if err := s.db.WithContext(queryCtx).Raw("EXPLAIN (FORMAT JSON) "+query, args...).Row().Scan(&plan); err != nil {
		return 0, false, nil
	}
	var parsed []struct {
		Plan struct {
			Rows float64 `json:"Plan Rows"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal(plan, &parsed); err != nil || len(parsed) == 0 {
		return 0, false, nil
	}
	return int64(parsed[0].Plan.Rows), true, nil
}

// governanceSkipError is the error of a query the row budget skipped.
func governanceSkipError(estimate int64) error {
	return fmt.Errorf("%w: window too large (est %d rows); the usage sync computes it exactly", ErrGovernanceQuerySkipped, estimate)
}

// governanceInsertFloor is, on PostgreSQL, the timestamp of the row inserted n rows before the newest row of
// table, by inc_number, and false when the table has no more than n rows. A window that starts at or before it holds more than
// about n rows: inc_number follows insert order, which follows timestamps up to the length of a request, and the
// gaps deleted rows leave only make a window smaller than the floor says. The read is two probes of the
// inc_number index, so it costs the same on any table size and, unlike the planner's estimate, does not depend
// on statistics, which on a busy logs table can be hours old (a 50-minute window estimated at 1 row while it
// held 0.8M). Rows written before inc_number existed have none. Until n rows have one, the floor is the n-th row
// before the newest by timestamp instead, which reads up to n entries of the timestamp index.
func (s *RDBLogStore) governanceInsertFloor(ctx context.Context, table string, n int64, limits GovernanceQueryLimits) (time.Time, bool, error) {
	var floor sql.NullTime
	err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		err := db.Raw("SELECT timestamp FROM "+table+" WHERE inc_number <= (SELECT MAX(inc_number) FROM "+table+") - ? ORDER BY inc_number DESC LIMIT 1", n).
			Row().Scan(&floor)
		if errors.Is(err, sql.ErrNoRows) {
			err = db.Raw("SELECT timestamp FROM "+table+" ORDER BY timestamp DESC OFFSET ? LIMIT 1", n).Row().Scan(&floor)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return time.Time{}, false, fmt.Errorf("finding where the newest %d rows of %s start: %w", n, table, err)
	}
	return floor.Time.UTC(), floor.Valid, nil
}

// governanceRowsOver reports whether table holds more than n rows matching where, as a diagnostics read (see
// governanceRead). It counts at most n+1 of them, so on an indexed filter it costs about n index entries however
// many rows match, and unlike the planner's estimate it does not depend on statistics.
func (s *RDBLogStore) governanceRowsOver(ctx context.Context, table, where string, args []any, n int64, limits GovernanceQueryLimits) (bool, error) {
	var count int64
	err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		return db.Raw(fmt.Sprintf("SELECT COUNT(*) FROM (SELECT 1 FROM %s WHERE %s LIMIT %d) bounded", table, where, n+1), args...).Row().Scan(&count)
	})
	return count > n, err
}

// governanceFloorSkipError is the error of a window governanceInsertFloor put over the row budget.
func governanceFloorSkipError(table string, since, floor time.Time, budget int64) error {
	return fmt.Errorf("%w: window too large: it starts at %s, at or before %s, the timestamp of the row %d rows before the newest of %s; the usage sync computes it exactly",
		ErrGovernanceQuerySkipped, since.UTC().Format(time.RFC3339Nano), floor.Format(time.RFC3339Nano), budget, table)
}

// governanceWindowSkips returns, for each counter of chunk whose window on source is over the row budget, the
// error it is skipped with. On PostgreSQL a window is over when it starts at or before the table's insert floor
// (governanceInsertFloor), read once per table and kept in floors for the rest of the call; on ClickHouse when
// its count is over the budget, every window of the chunk counted in one query (see
// governanceClickHouseWindowCounts). It returns nil when the guard is off or the dialect has none (SQLite), and
// the error of a floor read or count that failed.
func (s *RDBLogStore) governanceWindowSkips(ctx context.Context, source usageSource, chunk []string, sinces map[string]time.Time, floors map[string]*time.Time, limits GovernanceQueryLimits) (map[string]error, error) {
	if limits.MaxRows <= 0 {
		return nil, nil
	}
	skips := make(map[string]error)
	switch s.db.Dialector.Name() {
	case "postgres":
		floor, read := floors[source.table]
		if !read {
			at, ok, err := s.governanceInsertFloor(ctx, source.table, limits.MaxRows, limits)
			if err != nil {
				return nil, err
			}
			if ok {
				floor = &at
			}
			floors[source.table] = floor
		}
		if floor == nil {
			return skips, nil
		}
		for _, id := range chunk {
			// A window starting at the floor holds the floor row too, and any others that share its timestamp.
			if !sinces[id].After(*floor) {
				skips[id] = governanceFloorSkipError(source.table, sinces[id], *floor, limits.MaxRows)
			}
		}
	case "clickhouse":
		var starts []time.Time
		for _, id := range chunk {
			if !slices.ContainsFunc(starts, sinces[id].Equal) {
				starts = append(starts, sinces[id])
			}
		}
		counts, err := s.governanceClickHouseWindowCounts(ctx, source.table, starts, limits)
		if err != nil {
			return nil, err
		}
		for _, id := range chunk {
			if count := counts[slices.IndexFunc(starts, sinces[id].Equal)]; count > limits.MaxRows {
				skips[id] = governanceSkipError(count)
			}
		}
	default:
		return nil, nil
	}
	return skips, nil
}

// governanceGroup turns a record into a group of table, with the given kind.
func governanceGroup(table, kind string, record governanceGroupRecord) GovernanceUsageGroup {
	group := GovernanceUsageGroup{
		Table:     table,
		Kind:      kind,
		CounterID: record.CounterID,
		NodeID:    record.NodeID,
		Day:       record.Day,
		Status:    record.Status,
		Rows:      record.RowCount,
		Cost:      record.Cost,
		Tokens:    record.Tokens,
		Requests:  record.Requests,
	}
	if parsed, err := time.Parse(time.RFC3339Nano, record.LastAt); err == nil {
		group.LastAt = parsed.UTC()
	}
	return group
}

// GovernanceUsageFailure is one counter usage query that failed: the table, the window kind and the counters
// it was for. The other queries still ran, so only these counters' totals are missing.
// Skipped means the row budget skipped the query rather than the database failing it. Cause is the error Err
// was written from, so a caller can tell a skip (ErrGovernanceQuerySkipped) from a failure with errors.Is;
// every reader sets it.
type GovernanceUsageFailure struct {
	Table      string   `json:"table"`
	Kind       string   `json:"kind"`
	CounterIDs []string `json:"counter_ids"`
	Err        string   `json:"error"`
	Skipped    bool     `json:"skipped,omitempty"`
	Cause      error    `json:"-"`
}

// governanceTimeAtLeast is a per-row "timestamp >= since" in each dialect's terms. SQLite stores timestamps as text
// in the writer's offset, so it compares julianday values, which parse the offset and round both sides to the
// millisecond: a row at or after since always passes, and so can one up to a millisecond before it.
func (s *RDBLogStore) governanceTimeAtLeast(since time.Time) (string, any) {
	dialect := s.db.Dialector.Name()
	if dialect == "sqlite" {
		return "julianday(timestamp) >= julianday(?)", since.UTC().Format("2006-01-02 15:04:05.000000000Z07:00")
	}
	placeholder, arg := timestampBound(dialect, since, lowerTimeBound)
	return "timestamp >= " + placeholder, arg
}

// governanceTimeCompare is a per-row "timestamp < t" (op "<") or "timestamp > t" (op ">") in each dialect's terms.
// SQLite compares julianday values, like governanceTimeAtLeast. ClickHouse stores milliseconds, so t is rounded to
// the millisecond the comparison keeps exact: up for "<", down for ">".
func (s *RDBLogStore) governanceTimeCompare(op string, t time.Time) (string, any) {
	dialect := s.db.Dialector.Name()
	if dialect == "sqlite" {
		return "julianday(timestamp) " + op + " julianday(?)", t.UTC().Format("2006-01-02 15:04:05.000000000Z07:00")
	}
	side := lowerTimeBound
	if op == ">" {
		side = upperTimeBound
	}
	placeholder, arg := timestampBound(dialect, t, side)
	return "timestamp " + op + " " + placeholder, arg
}

// governanceCounterQuery is the totals query of chunk's counters on source, its args, and the earliest window
// start it scans from; a counter with no start reads everything. The rows are matched by text first when the
// chunk is small enough for it (GovernanceDiagnosticsMaxLikeIDs), which keeps a small root's scan from parsing
// every row's ids. Each counter then keeps only its own rows by (id, start): on PostgreSQL through
// governanceWindowJoin, elsewhere through one condition per counter. A non-zero from or before bounds the scan
// to the time slice [from, before) as well (see GovernanceSlicedCounterUsage); zero leaves that side unbounded.
func (s *RDBLogStore) governanceCounterQuery(source usageSource, column string, chunk []string, sinces map[string]time.Time, from, before time.Time) (string, []any, time.Time, error) {
	earliest := sinces[chunk[0]]
	for _, id := range chunk {
		if sinces[id].Before(earliest) {
			earliest = sinces[id]
		}
	}
	scanFrom := earliest
	if from.After(scanFrom) {
		scanFrom = from
	}
	conditions := []string{"1 = 1"}
	var args []any
	if len(chunk) <= GovernanceDiagnosticsMaxLikeIDs {
		like, likeArgs := s.governanceLikeCondition(column, chunk)
		conditions = []string{like}
		args = likeArgs
	}
	if !scanFrom.IsZero() && s.db.Dialector.Name() == "sqlite" {
		// A plain text bound the timestamp index can use, a day early so no stored offset can put a row in the
		// window on the wrong side of it; julianday below is the exact bound.
		conditions = append(conditions, "timestamp >= ?")
		args = append(args, scanFrom.UTC().Add(-24*time.Hour).Format("2006-01-02"))
	}
	if !before.IsZero() {
		condition, arg := s.governanceTimeCompare("<", before)
		conditions = append(conditions, condition)
		args = append(args, arg)
	}
	inner := fmt.Sprintf("SELECT %s FROM %s WHERE %s", s.governanceInnerSelect(source), source.table, strings.Join(conditions, " AND "))
	inner, args = s.governanceSinceCondition(inner, args, scanFrom)
	if s.db.Dialector.Name() == "postgres" {
		join, joinArg, err := governanceWindowJoin(chunk, sinces)
		if err != nil {
			return "", nil, earliest, err
		}
		return s.governanceAggregate(s.governanceExpand(inner, column), join, "", 0), append(args, joinArg), earliest, nil
	}
	var perCounter []string
	for _, id := range chunk {
		since := sinces[id]
		if since.IsZero() {
			perCounter = append(perCounter, "cid = ?")
			args = append(args, id)
			continue
		}
		condition, arg := s.governanceTimeAtLeast(since)
		perCounter = append(perCounter, "(cid = ? AND "+condition+")")
		args = append(args, id, arg)
	}
	return s.governanceAggregate(s.governanceExpand(inner, column), "", strings.Join(perCounter, " OR "), 0), args, earliest, nil
}

// GovernanceCounterUsage implements GovernanceDiagnosticsReader. It reads each table once per window kind and
// chunk of ids (on PostgreSQL the chunk is every id of the kind): the scan is bounded by the earliest window
// start in the chunk and by until, and each counter keeps only its own rows by its (id, start). A zero until is
// one failure for every table and kind, so no caller reads up to whenever its query happens to run. A counter whose window is over
// the budget (see governanceWindowSkips) is skipped on that table and reported, so the scan starts at the
// earliest window kept and reads at most about the budget; a failed query, floor read or count is reported.
// Either way the rest still run.
func (s *RDBLogStore) GovernanceCounterUsage(ctx context.Context, counters []UsageCounter, until time.Time, limits GovernanceQueryLimits) ([]GovernanceUsageGroup, []GovernanceUsageFailure) {
	byKind := make(map[UsageKind]map[string]time.Time)
	for _, counter := range counters {
		if byKind[counter.Kind] == nil {
			byKind[counter.Kind] = make(map[string]time.Time)
		}
		byKind[counter.Kind][counter.ID] = counter.Since
	}
	if until.IsZero() {
		cause := errors.New("totals: no cutoff to end the reads at")
		return nil, []GovernanceUsageFailure{{Table: "*", Kind: "*", Err: cause.Error(), Cause: cause}}
	}

	postgres := s.db.Dialector.Name() == "postgres"
	floors := make(map[string]*time.Time)
	var groups []GovernanceUsageGroup
	var failures []GovernanceUsageFailure
	for _, kind := range []UsageKind{UsageBudget, UsageRateLimitTokens, UsageRateLimitRequests} {
		sinces := byKind[kind]
		if len(sinces) == 0 {
			continue
		}
		column := "budget_ids"
		if kind != UsageBudget {
			column = "rate_limit_ids"
		}
		ids := make([]string, 0, len(sinces))
		for id := range sinces {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		chunkSize := GovernanceDiagnosticsMaxLikeIDs
		if postgres {
			chunkSize = len(ids)
		}
		for start := 0; start < len(ids); start += chunkSize {
			for _, source := range usageSources {
				if kind == UsageRateLimitTokens && !source.hasTokens {
					continue
				}
				chunk := ids[start:min(start+chunkSize, len(ids))]
				skips, err := s.governanceWindowSkips(ctx, source, chunk, sinces, floors, limits)
				if err != nil {
					cause := fmt.Errorf("%s totals: %w", source.table, err)
					failures = append(failures, GovernanceUsageFailure{
						Table: source.table, Kind: GovernanceUsageKindName(kind), CounterIDs: slices.Clone(chunk),
						Err: cause.Error(), Cause: cause,
					})
					continue
				}
				if len(skips) > 0 {
					var kept []string
					for _, id := range chunk {
						if skip := skips[id]; skip != nil {
							cause := fmt.Errorf("%s totals: %w", source.table, skip)
							failures = append(failures, GovernanceUsageFailure{
								Table: source.table, Kind: GovernanceUsageKindName(kind), CounterIDs: []string{id}, Skipped: true,
								Err: cause.Error(), Cause: cause,
							})
							continue
						}
						kept = append(kept, id)
					}
					if len(kept) == 0 {
						continue
					}
					chunk = kept
				}
				query, args, earliest, err := s.governanceCounterQuery(source, column, chunk, sinces, time.Time{}, until)
				var records []governanceGroupRecord
				if err == nil {
					records, err = s.runGovernanceAggregate(ctx, query, args, limits)
				}
				if err != nil {
					cause := fmt.Errorf("%s totals since %s: %w", source.table, earliest.UTC().Format(time.RFC3339), err)
					failures = append(failures, GovernanceUsageFailure{
						Table: source.table, Kind: GovernanceUsageKindName(kind), CounterIDs: slices.Clone(chunk),
						Err: cause.Error(), Cause: cause,
					})
					continue
				}
				for _, record := range records {
					group := governanceGroup(source.table, GovernanceUsageKindName(kind), record)
					group.Since = sinces[record.CounterID]
					switch kind {
					case UsageBudget:
						group.Tokens, group.Requests = 0, 0
					case UsageRateLimitTokens:
						group.Cost, group.Requests = 0, 0
					case UsageRateLimitRequests:
						group.Cost, group.Tokens = 0, 0
					}
					groups = append(groups, group)
				}
			}
		}
	}
	return groups, failures
}

// governanceRootCondition is the indexed filter of a root's rows on source, and false when the table cannot
// be filtered by it: only logs records the provider and model.
func governanceRootCondition(source usageSource, root GovernanceLogRoot) (string, []any, bool) {
	switch {
	case root.UserID != "":
		return "user_id = ?", []any{root.UserID}, true
	case root.VirtualKeyID != "":
		return "virtual_key_id = ?", []any{root.VirtualKeyID}, true
	case root.Provider != "" && source.table == "logs":
		if root.Model != "" {
			return "provider = ? AND model = ?", []any{root.Provider, root.Model}, true
		}
		return "provider = ?", []any{root.Provider}, true
	}
	return "", nil, false
}

// GovernanceRootUsage implements GovernanceDiagnosticsReader. On PostgreSQL the row budget is checked against the
// root's rows on each table, counted up to one past the budget (see governanceRowsOver), whether or not they name
// a counter, so it is an upper bound that costs about MaxRows index entries and does not trust the planner's
// statistics, which on a busy logs table can be hours old. On ClickHouse it is a count of the root's rows that name
// any counter; the LIKE on counterIDs is left out of both, so they are upper bounds. On PostgreSQL counterIDs are
// matched all at once through governanceWindowJoin; elsewhere GovernanceDiagnosticsMaxLikeIDs at a time. The groups
// of every table, kind and chunk are merged newest first and cut to maxGroups in all, each query reading at most
// one more than that.
func (s *RDBLogStore) GovernanceRootUsage(ctx context.Context, root GovernanceLogRoot, counterIDs []string, maxGroups int, limits GovernanceQueryLimits) ([]GovernanceUsageGroup, bool, error) {
	postgres := s.db.Dialector.Name() == "postgres"
	chunks := [][]string{nil}
	if len(counterIDs) > 0 {
		// An ID given twice would be matched twice, and its rows added up twice.
		counterIDs = slices.Compact(slices.Sorted(slices.Values(counterIDs)))
		chunkSize := GovernanceDiagnosticsMaxLikeIDs
		if postgres {
			chunkSize = len(counterIDs)
		}
		chunks = slices.Collect(slices.Chunk(counterIDs, chunkSize))
	}
	var groups []GovernanceUsageGroup
	truncated := false
	for _, source := range usageSources {
		condition, conditionArgs, ok := governanceRootCondition(source, root)
		if !ok {
			continue
		}
		if postgres && limits.MaxRows > 0 {
			over, err := s.governanceRowsOver(ctx, source.table, condition, conditionArgs, limits.MaxRows, limits)
			if err != nil {
				return groups, truncated, fmt.Errorf("%s totals over the root's rows: counting them: %w", source.table, err)
			}
			if over {
				return groups, truncated, fmt.Errorf("%s totals over the root's rows: %w: the root has more than %d rows in %s; the usage sync computes it exactly",
					source.table, ErrGovernanceQuerySkipped, limits.MaxRows, source.table)
			}
		}
		for _, column := range []string{"budget_ids", "rate_limit_ids"} {
			kind := "budget"
			if column == "rate_limit_ids" {
				kind = "rate_limit"
			}
			where := fmt.Sprintf("%s AND COALESCE(%s, '') NOT IN ('', '[]')", condition, column)
			if !postgres {
				estimate, ok, err := s.governanceEstimateRows(ctx, "SELECT 1 FROM "+source.table+" WHERE "+where, conditionArgs, limits)
				if err != nil {
					return groups, truncated, fmt.Errorf("%s %s totals over the root's rows: %w", source.table, kind, err)
				}
				if ok && estimate > limits.MaxRows {
					return groups, truncated, fmt.Errorf("%s %s totals over the root's rows: %w", source.table, kind, governanceSkipError(estimate))
				}
			}
			for _, chunk := range chunks {
				chunkWhere := where
				args := slices.Clone(conditionArgs)
				join, filter := "", ""
				if len(chunk) > 0 && len(chunk) <= GovernanceDiagnosticsMaxLikeIDs {
					like, likeArgs := s.governanceLikeCondition(column, chunk)
					chunkWhere += " AND " + like
					args = append(args, likeArgs...)
				}
				switch {
				case len(chunk) > 0 && postgres:
					var joinArg any
					var err error
					if join, joinArg, err = governanceWindowJoin(chunk, nil); err != nil {
						return groups, truncated, fmt.Errorf("%s %s totals over the root's rows: %w", source.table, kind, err)
					}
					args = append(args, joinArg)
				case len(chunk) > 0:
					filter = "cid IN (?" + strings.Repeat(", ?", len(chunk)-1) + ")"
					for _, id := range chunk {
						args = append(args, id)
					}
				}
				inner := fmt.Sprintf("SELECT %s FROM %s WHERE %s", s.governanceInnerSelect(source), source.table, chunkWhere)
				query := s.governanceAggregate(s.governanceExpand(inner, column), join, filter, maxGroups+1)
				chunkRecords, err := s.runGovernanceAggregate(ctx, query, args, limits)
				if err != nil {
					return groups, truncated, fmt.Errorf("%s %s totals over the root's rows: %w", source.table, kind, err)
				}
				for _, record := range chunkRecords {
					groups = append(groups, governanceGroup(source.table, kind, record))
				}
				// Cut after each query, so the groups held never pass twice the cap.
				slices.SortStableFunc(groups, func(a, b GovernanceUsageGroup) int { return b.LastAt.Compare(a.LastAt) })
				if len(groups) > maxGroups {
					groups = groups[:maxGroups]
					truncated = true
				}
			}
		}
	}
	return groups, truncated, nil
}

// governanceRowRecord is one stripped row as the database returns it, with the table it came from, in the order
// of GovernanceUsageRows' select list (see scan). ScanRank is the row's place among the root's rows the read
// walked on its table, newest first, and Matched is 0 for the row that is there only because it marks where that
// walk stopped (see GovernanceUsageRows).
type governanceRowRecord struct {
	SourceTable  string
	ID           string
	Timestamp    time.Time
	Status       string
	Cost         float64
	TotalTokens  int64
	BudgetIDs    string
	RateLimitIDs string
	IsRequest    int64
	SkipRequests int64
	SkipTokens   int64
	NodeID       string
	IncNumber    *int64
	UserID       string
	VirtualKeyID string
	Provider     string
	Model        string
	ScanRank     int64
	Matched      int64
}

// scan reads the current row of rows into r with a plain positional Scan. gorm's ScanRows matched the columns to
// fields by name through reflection on every row, which was most of what a provider dump allocated. The integer
// fields are int64 because each dialect returns the flags and ranks as a different integer type (ClickHouse
// UInt8 for the CASE and literal columns, PostgreSQL int4 and int8), and database/sql converts any of them into
// an int64.
func (r *governanceRowRecord) scan(rows *sql.Rows) error {
	return rows.Scan(&r.SourceTable, &r.ID, &r.Timestamp, &r.Status, &r.Cost, &r.TotalTokens, &r.BudgetIDs, &r.RateLimitIDs,
		&r.IsRequest, &r.SkipRequests, &r.SkipTokens, &r.NodeID, &r.IncNumber, &r.UserID, &r.VirtualKeyID, &r.Provider,
		&r.Model, &r.ScanRank, &r.Matched)
}

// GovernanceUsageRows implements GovernanceDiagnosticsReader. A table the root cannot filter (a provider or
// model root on a table without those columns) is not read. Every table is read in one query, merged newest
// first by the database, and the rows are streamed to emit as they arrive, so they are never held together.
// With uncharged set, the root's rows that name no budget and no rate limit are kept too, which is how a reader
// sees a request that nothing charged. The walk looks at those rows either way.
//
// The id LIKE cannot use an index, and the planner cannot estimate it (on a busy logs table it estimated 1,623
// matches where 2.94M existed, and planned a parallel scan and sort of the whole table). So each table walks the
// root's rows newest first through an index, looks at no more than MaxRows of them, and keeps the ones that name
// an id. A user or virtual key root walks its (user_id or virtual_key_id, timestamp) index on PostgreSQL, so the
// walk reads only the root's rows whatever the planner's statistics say (see the walk below). When there are
// more than MaxRows of them the call returns an error wrapping ErrGovernanceRowsCapped that names the table and the
// timestamp of the first row the walk did not look at: that row and older ones may match too, so the read is "the newest matching rows among the root's newest MaxRows rows", not the newest matching rows since
// since. The walk reads one row past MaxRows (ScanRank) and marks it as never matching, which is how the stop is
// seen; a root with exactly MaxRows rows has no such row and is read whole.
// A provider or model root walks every caller's rows of logs and keeps the root's matching ones, because no index
// has those columns with the timestamp: filtered in the walk, a root with few rows made it read the whole window.
// A user or virtual key root does the same on PostgreSQL's relay_logs, which has no such index either.
// On SQLite no index has the time as an instant (timestamps are text in the writer's offset), so the walk sorts the
// root's rows of the window before it stops, and the query's timeout is what bounds it.
//
// ClickHouse evaluates the LIKE on every row of the root's window, however few match, so there the budget is
// checked against a count of the root's rows since since (FINAL off, so an upper bound). A table whose window is
// over the budget is read from the timestamp of its MaxRows-th newest row on instead of from since, with an error
// saying so per table. A table whose count fails is left out and its error returned; the others are still read.
func (s *RDBLogStore) GovernanceUsageRows(ctx context.Context, root GovernanceLogRoot, budgetIDs, rateLimitIDs []string, uncharged bool, since time.Time, limit int, limits GovernanceQueryLimits, emit func(GovernanceUsageRow) error) (bool, error) {
	if len(budgetIDs) == 0 && len(rateLimitIDs) == 0 && !uncharged {
		return false, nil
	}
	var notes []error
	if n := len(budgetIDs); n > GovernanceDiagnosticsMaxLikeIDs {
		budgetIDs = budgetIDs[:GovernanceDiagnosticsMaxLikeIDs]
		notes = append(notes, fmt.Errorf("stripped rows: %w: matched the first %d of %d budget ids only", ErrGovernanceRowsCapped, GovernanceDiagnosticsMaxLikeIDs, n))
	}
	if n := len(rateLimitIDs); n > GovernanceDiagnosticsMaxLikeIDs {
		rateLimitIDs = rateLimitIDs[:GovernanceDiagnosticsMaxLikeIDs]
		notes = append(notes, fmt.Errorf("stripped rows: %w: matched the first %d of %d rate limit ids only", ErrGovernanceRowsCapped, GovernanceDiagnosticsMaxLikeIDs, n))
	}
	dialect := s.db.Dialector.Name()
	incNumber, order := "inc_number", "timestamp DESC"
	if dialect == "sqlite" {
		incNumber, order = "rowid", "julianday(timestamp) DESC"
	}
	clickhouse := dialect == "clickhouse"
	// walked is what each table's walk looks at, for the error of one that stops.
	walked := make(map[string]string)
	// keyColumn is, on PostgreSQL, the user or virtual key column a user or key root's walk orders by (see the
	// walk below), and "" otherwise.
	keyColumn, keyID := "", ""
	if dialect == "postgres" {
		switch {
		case root.UserID != "":
			keyColumn, keyID = "user_id", root.UserID
		case root.VirtualKeyID != "":
			keyColumn, keyID = "virtual_key_id", root.VirtualKeyID
		}
	}
	const owners = "COALESCE(user_id, '') AS user_id, COALESCE(virtual_key_id, '') AS virtual_key_id"
	var branches []string
	var args []any
	for _, source := range usageSources {
		rootCondition, rootArgs, ok := governanceRootCondition(source, root)
		if !ok {
			continue
		}
		var matches []string
		var matchArgs []any
		if len(budgetIDs) > 0 {
			condition, conditionArgs := s.governanceLikeCondition("budget_ids", budgetIDs)
			matches = append(matches, condition)
			matchArgs = append(matchArgs, conditionArgs...)
		}
		if len(rateLimitIDs) > 0 {
			condition, conditionArgs := s.governanceLikeCondition("rate_limit_ids", rateLimitIDs)
			matches = append(matches, condition)
			matchArgs = append(matchArgs, conditionArgs...)
		}
		if uncharged {
			matches = append(matches, "(COALESCE(budget_ids, '') IN ('', '[]') AND COALESCE(rate_limit_ids, '') IN ('', '[]'))")
		}
		match := "(" + strings.Join(matches, " OR ") + ")"
		identity := "'' AS user_id, '' AS virtual_key_id, '' AS provider, '' AS model"
		switch source.table {
		case "logs":
			identity = owners + ", provider, model"
		case "mcp_tool_logs":
			identity = owners + ", '' AS provider, '' AS model"
		case "relay_logs":
			identity = owners + ", '' AS provider, COALESCE(model, '') AS model"
		}
		// Of the tables read for a user or key root, relay_logs has its columns indexed without the timestamp.
		walksTable := root.Provider != "" || (keyColumn != "" && source.table == "relay_logs")
		walked[source.table] = "the root's newest %d rows"
		if walksTable {
			walked[source.table] = "the newest %d rows of every caller (no index of the table has the root's column with the timestamp)"
		}
		columns := fmt.Sprintf("'%s' AS source_table, %s, %s AS inc_number, %s", source.table, s.governanceInnerSelect(source), incNumber, identity)

		if clickhouse {
			from := since
			if limits.MaxRows > 0 {
				scan, scanArgs := s.governanceSinceCondition(rootCondition, slices.Clone(rootArgs), since)
				count, _, err := s.governanceEstimateRows(ctx, "SELECT 1 FROM "+source.table+" WHERE "+scan, scanArgs, limits)
				if err == nil && count > limits.MaxRows {
					from, err = s.governanceClickHouseNewestFrom(ctx, source.table, scan, scanArgs, limits.MaxRows, limits)
					if err == nil {
						notes = append(notes, fmt.Errorf("%s rows: %w: the root's rows since %s number %d, over the row budget of %d, so only rows from %s on were read; older rows were not read",
							source.table, ErrGovernanceRowsCapped, since.UTC().Format(time.RFC3339), count, limits.MaxRows, from.Format(time.RFC3339Nano)))
					}
				}
				if err != nil {
					notes = append(notes, fmt.Errorf("%s rows since %s: %w", source.table, since.UTC().Format(time.RFC3339), err))
					continue
				}
			}
			branch := fmt.Sprintf("SELECT %s, 0 AS scan_rank, 1 AS matched FROM %s WHERE %s AND %s", columns, source.table, match, rootCondition)
			branch, branchArgs := s.governanceSinceCondition(branch, append(slices.Clone(matchArgs), rootArgs...), from)
			branches = append(branches, branch)
			args = append(args, branchArgs...)
			continue
		}

		// A provider or model root has no index with the timestamp (the timestamp index is the only one the walk can
		// follow newest first), and neither has a user or key root on relay_logs, so a walk filtered by it reads every row of the window when the root is a small
		// share of the table (a model with 5% of the rows read the whole window, over 30 s). Such a root walks
		// every caller's rows instead, and the root filter goes with the id match, so the walk always stops after
		// MaxRows rows of the table.
		scanCondition, scanRootArgs, scanOrder := rootCondition, rootArgs, order
		switch {
		case walksTable:
			scanCondition, scanRootArgs = "1 = 1", nil
			match = "(" + rootCondition + " AND " + match + ")"
			matchArgs = append(slices.Clone(rootArgs), matchArgs...)
		case keyColumn != "":
			// With "virtual_key_id = ?" the planner may walk idx_logs_timestamp newest first and filter by the key:
			// both indexes give timestamp order once the key is fixed, and it picks by the key's share of the
			// table, which for a key that was busy weeks ago says a third of the rows. The walk then read the whole
			// window for a key with few recent rows and hit the timeout (10 s, no rows). Bounding the key by a
			// range keeps it in the order, and ordering by (key, timestamp) leaves the (key, timestamp) index the
			// only path without a sort, which governanceRead turns off, so the walk reads the root's rows only.
			// The range matches exactly the rows the equality does.
			scanCondition, scanRootArgs = keyColumn+" >= ? AND "+keyColumn+" <= ?", []any{keyID, keyID}
			scanOrder = source.table + "." + keyColumn + " DESC, " + source.table + ".timestamp DESC"
		}
		scan := fmt.Sprintf("SELECT %s, row_number() OVER (ORDER BY %s) AS scan_rank FROM %s WHERE %s", columns, scanOrder, source.table, scanCondition)
		scan, scanArgs := s.governanceSinceCondition(scan, slices.Clone(scanRootArgs), since)
		scan += " ORDER BY " + scanOrder
		stop := ""
		if limits.MaxRows > 0 {
			scan += fmt.Sprintf(" LIMIT %d", limits.MaxRows+1)
			match = fmt.Sprintf("scan_rank <= %d AND %s", limits.MaxRows, match)
			stop = fmt.Sprintf(" OR scan_rank = %d", limits.MaxRows+1)
		}
		branches = append(branches, fmt.Sprintf("SELECT * FROM (SELECT scanned.*, CASE WHEN %s THEN 1 ELSE 0 END AS matched FROM (%s) scanned) checked WHERE matched = 1%s", match, scan, stop))
		args = append(append(args, matchArgs...), scanArgs...)
	}
	if len(branches) == 0 {
		return false, errors.Join(notes...)
	}
	for i := range branches {
		branches[i] = fmt.Sprintf("SELECT * FROM (%s) b%d", branches[i], i)
	}
	// Room for every table's stop mark past the limit, so the marks never take a matching row's place.
	query := fmt.Sprintf("SELECT * FROM (%s) merged ORDER BY %s LIMIT %d", strings.Join(branches, " UNION ALL "), order, limit+1+len(branches))

	truncated := false
	err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		rows, err := db.Raw(query, args...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		matched := 0
		for rows.Next() {
			var record governanceRowRecord
			if err := record.scan(rows); err != nil {
				return err
			}
			if limits.MaxRows > 0 && record.ScanRank == limits.MaxRows+1 {
				notes = append(notes, fmt.Errorf("%s rows: %w: looked at "+walked[record.SourceTable]+" since %s only, newest first; the walk stopped before a row from %s, and that row and older ones were not looked at",
					record.SourceTable, ErrGovernanceRowsCapped, limits.MaxRows, since.UTC().Format(time.RFC3339), record.Timestamp.UTC().Format(time.RFC3339Nano)))
			}
			if record.Matched == 0 {
				continue
			}
			if matched++; matched > limit {
				truncated = true
				return nil
			}
			if err := emit(GovernanceUsageRow{
				Table:        record.SourceTable,
				ID:           record.ID,
				IncNumber:    record.IncNumber,
				Timestamp:    record.Timestamp.UTC(),
				NodeID:       record.NodeID,
				Status:       record.Status,
				Cost:         record.Cost,
				TotalTokens:  record.TotalTokens,
				IsRequest:    record.IsRequest == 1,
				SkipRequests: record.SkipRequests == 1,
				SkipTokens:   record.SkipTokens == 1,
				BudgetIDs:    distinctIDs(record.BudgetIDs),
				RateLimitIDs: distinctIDs(record.RateLimitIDs),
				UserID:       record.UserID,
				VirtualKeyID: record.VirtualKeyID,
				Provider:     record.Provider,
				Model:        record.Model,
			}); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	if err != nil {
		notes = append(notes, fmt.Errorf("stripped rows since %s: %w", since.UTC().Format(time.RFC3339), err))
	}
	return truncated, errors.Join(notes...)
}

// ClickHouse has no planner estimate to check the governance diagnostics' row budget against, so before a read
// that may be large the diagnostics count the rows it would scan (see governanceEstimateRows). The counts run
// with FINAL off: the connection turns FINAL on for every query (see buildClickHouseDSN), which makes even a
// count read the sort key and version columns of every row to collapse versions, and keeps the bloom filter skip
// indexes from pruning granules before ClickHouse 25.x. Without it a count of a timestamp range reads only the
// primary index and the timestamp column, and a count filtered by an indexed column can skip granules. It counts
// each stored version of a row that a merge has not collapsed yet, so it is an upper bound of the rows the read
// itself sees under FINAL.

// governanceClickHouseNoFinal is ctx with FINAL off for one query.
func governanceClickHouseNoFinal(ctx context.Context) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"final": 0}))
}

// governanceClickHouseCount counts the rows of query under the per-query timeout, with FINAL off.
func (s *RDBLogStore) governanceClickHouseCount(ctx context.Context, query string, args []any, limits GovernanceQueryLimits) (int64, error) {
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	var count int64
	if err := s.db.WithContext(governanceClickHouseNoFinal(queryCtx)).Raw("SELECT count() FROM ("+query+")", args...).Row().Scan(&count); err != nil {
		return 0, fmt.Errorf("counting rows: %w", err)
	}
	return count, nil
}

// governanceClickHouseWindowCounts counts, in one query, the rows of table at or after each start, with FINAL
// off; a zero start counts every row. The query reads the timestamp column from the earliest start on, through
// the sort key. It runs under the per-query timeout like any diagnostics read.
func (s *RDBLogStore) governanceClickHouseWindowCounts(ctx context.Context, table string, starts []time.Time, limits GovernanceQueryLimits) ([]int64, error) {
	columns := make([]string, len(starts))
	var args []any
	earliest := starts[0]
	for i, start := range starts {
		if start.IsZero() {
			columns[i] = "count()"
		} else {
			condition, arg := s.governanceTimeAtLeast(start)
			columns[i] = "countIf(" + condition + ")"
			args = append(args, arg)
		}
		if start.Before(earliest) {
			earliest = start
		}
	}
	query := "SELECT " + strings.Join(columns, ", ") + " FROM " + table
	if !earliest.IsZero() {
		condition, arg := s.governanceTimeAtLeast(earliest)
		query += " WHERE " + condition
		args = append(args, arg)
	}
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	counts := make([]int64, len(starts))
	dest := make([]any, len(starts))
	for i := range counts {
		dest[i] = &counts[i]
	}
	if err := s.db.WithContext(governanceClickHouseNoFinal(queryCtx)).Raw(query, args...).Row().Scan(dest...); err != nil {
		return nil, fmt.Errorf("counting window rows: %w", err)
	}
	return counts, nil
}

// governanceClickHouseNewestFrom is the earliest time from which table has at most n stored rows matching where,
// for a table with more: one millisecond (the timestamp column's precision) after the row past the nth newest, so
// rows that share that row's timestamp are left out together instead of passing n. The read walks the timestamp
// sort key from the newest end with FINAL off and runs under the per-query timeout like any diagnostics read.
func (s *RDBLogStore) governanceClickHouseNewestFrom(ctx context.Context, table, where string, args []any, n int64, limits GovernanceQueryLimits) (time.Time, error) {
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	var from time.Time
	query := fmt.Sprintf("SELECT timestamp FROM %s WHERE %s ORDER BY timestamp DESC LIMIT 1 OFFSET %d", table, where, n)
	if err := s.db.WithContext(governanceClickHouseNoFinal(queryCtx)).Raw(query, args...).Row().Scan(&from); err != nil {
		return time.Time{}, fmt.Errorf("finding where the newest %d rows start: %w", n, err)
	}
	return from.UTC().Add(time.Millisecond), nil
}
