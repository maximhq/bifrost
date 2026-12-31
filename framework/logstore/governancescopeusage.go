package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// A shared counter's window can hold millions of log rows, so the per-counter totals skip it on the row
// budget (see GovernanceCounterUsage). On PostgreSQL the dump can still total such a counter by its scope
// instead of by the counter ids on rows, when its scope is a set of the columns mv_logs_hourly groups by (all
// rows, a provider, a virtual key, a user, a project). The whole hours the view already counted come from the
// view, and the rest of the window from the raw logs table under a row budget and the usual timeouts. The view
// is read only up to the hour its last recorded refresh covers (see governanceMatViewCoveredUntil), so a stale
// view shifts rows into the raw tail rather than losing them.
//
// The numbers are scope totals, not counter totals: a row in the scope is counted whether or not it named the
// counter. They also follow the view's population rather than the usage sync's rules (see governanceScopeSums),
// and cover the logs table only.
//
// ClickHouse has no mv_logs_hourly, so there each window is one raw part over the logs rows in the scope, from
// the window start on, read whole when its counted rows are within governanceScopeRawRowCap, and its oldest rows
// up to the cap otherwise.

// governanceMatViewSettleMargin is how long after its timestamp a logs row is taken to be final. A row's
// timestamp is when its request started, and the row only becomes final (and visible to a refresh as a
// success, error or cancelled row) when the request ends and the writer flushes it; the logging plugin
// deletes rows still processing after 30 minutes. The view is trusted only for rows at least this much older
// than its refresh, so a request that ran for less than this and ended after the refresh lands in the raw
// tail instead of being missed.
const governanceMatViewSettleMargin = time.Hour

// governanceScopeRawRowCap is how many logs rows a raw part reads on ClickHouse. A part whose count is over it
// reads its oldest rows up to the cap, by timestamp, and says where it stopped; any other is read whole. It holds whatever the
// caller's row budget is.
// It is a variable so tests can lower it.
var governanceScopeRawRowCap int64 = 1000000

// governanceScopeKeyRowBudget is, on PostgreSQL, the most rows a raw part of one user's or virtual key's scope may
// hold to be read, when it is under the caller's row budget. One key's rows are spread over the table, about one
// per page, so each costs a page read, where a part read by time finds several rows on a page: under load the
// database read about 35,000 such pages in the 10 s a query has. It is a variable so tests can lower it.
var governanceScopeKeyRowBudget int64 = 20000

// Part sources of a scope total.
const (
	governanceScopeSourceMatView = "mv_logs_hourly"
	governanceScopeSourceLogs    = "logs"
)

// GovernanceLogScope selects logs rows by columns mv_logs_hourly groups by. An empty field does not filter,
// so the zero scope is every row. There is no model field: a counter of one model has no scope, and must not be
// totalled by its provider alone.
type GovernanceLogScope struct {
	Provider     string `json:"provider,omitempty"`
	VirtualKeyID string `json:"virtual_key_id,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
}

// GovernanceScopeCounter is a counter window to total by its scope.
type GovernanceScopeCounter struct {
	Counter UsageCounter
	Scope   GovernanceLogScope
}

// GovernanceScopeUsage is what the logs rows in a counter's scope add up to over its window up to the cutoff, in
// parts: the raw rows of the partial first hour, the view's whole hours, and the raw rows after the hours the view
// covers, up to the cutoff. Sums says which rows and which column each part adds, and what the view part can be missing. Total is
// the sum of the parts' values, set only when every part was read whole; the view part is still only as fresh as
// its last refresh. Err is why the view could not be used at all; there are no parts then.
//
// ApproxParts are view reads that stand in for the raw parts that were not read (see governanceScopeStandIn), each
// saying in Approx how it differs from the rows it replaces. ApproxTotal adds them to the parts that were read, and
// is set only when every part that was not read has a stand-in that was.
type GovernanceScopeUsage struct {
	Kind      string                  `json:"kind"`
	CounterID string                  `json:"counter_id"`
	Since     time.Time               `json:"since,omitzero"`
	Scope     GovernanceLogScope      `json:"scope"`
	Sums      string                  `json:"sums"`
	MatView   *GovernanceMatViewState `json:"matview,omitempty"`
	Parts     []GovernanceScopePart   `json:"parts,omitempty"`
	Total     *float64                `json:"total,omitempty"`

	ApproxParts []GovernanceScopePart `json:"approx_parts,omitempty"`
	ApproxTotal *float64              `json:"approx_total,omitempty"`

	Err string `json:"error,omitempty"`
}

// GovernanceMatViewState is mv_logs_hourly's refresh record as the split read it, and the hour the split
// took the view to cover up to (exclusive).
type GovernanceMatViewState struct {
	LastSuccessAt  time.Time `json:"last_success_at"`
	LastDurationMs int64     `json:"last_duration_ms"`
	LastStatus     string    `json:"last_status"`
	SettleMarginMs int64     `json:"settle_margin_ms"`
	CoveredUntil   time.Time `json:"covered_until"`
}

// GovernanceScopePart is one read of a scope total over [From, To). A zero From has no lower bound. Every part
// ends at the cutoff of its call or before it. Rows is how many logs rows the part counted. NotRead is set when the
// part was skipped on the row budget or its query failed; Rows and Value are zero then. Capped is set when, on
// ClickHouse, a raw part read only its oldest governanceScopeRawRowCap rows: Rows and Value cover every row before
// ReadUntil and at least one at it. Other rows at ReadUntil may not be read, and rows after it were not. Approx is set on a stand-in part, and says which
// rows it counts that the part it replaces does not, or the other way round.
type GovernanceScopePart struct {
	Source    string    `json:"source"`
	From      time.Time `json:"from,omitzero"`
	To        time.Time `json:"to,omitzero"`
	Rows      int64     `json:"rows"`
	Value     float64   `json:"value"`
	NotRead   string    `json:"not_read,omitempty"`
	Capped    string    `json:"capped,omitempty"`
	ReadUntil time.Time `json:"read_until,omitzero"`
	Approx    string    `json:"approx,omitempty"`
}

// governanceScopeRecord is one part's sums as the database returns them.
type governanceScopeRecord struct {
	RowCount  int64
	Cost      float64
	Tokens    int64
	Requests  int64
	ReadUntil sql.NullTime
	// capped is why a raw part on ClickHouse read only its oldest rows, or "".
	capped string `gorm:"-"`
}

// governanceScopeSums describes what a scope total of kind adds, for the reader of the dump.
func governanceScopeSums(kind UsageKind) string {
	const rows = "logs table rows in the scope with status success, error or cancelled (the statuses mv_logs_hourly keeps), whether or not they name the counter"
	switch kind {
	case UsageRateLimitTokens:
		return "SUM(total_tokens) of " + rows + "; rows marked governance_skip_tokens are included"
	case UsageRateLimitRequests:
		return "COUNT of the status success " + rows + "; rows marked governance_skip_requests are included"
	default:
		return "SUM(cost) of " + rows
	}
}

// governanceScopeMatViewSums is added to Sums on PostgreSQL: what changed in the view's hours after its last refresh.
const governanceScopeMatViewSums = "; the mv_logs_hourly part is as of that view's last refresh: a cost recalculated after it is not in the part, and neither is a request that ran for longer than settle_margin_ms and ended after it"

// governanceScopeClickHouseSums is added to Sums on ClickHouse, which has no view.
const governanceScopeClickHouseSums = "; read from the logs table only: ClickHouse has no mv_logs_hourly, so the whole window is one raw part"

// governanceMatViewCoveredUntil is the hour (exclusive) up to which mv_logs_hourly is taken to hold every
// final row. REFRESH ... CONCURRENTLY reads one snapshot taken when the statement starts; the refresh record
// keeps when that refresh ended (last_success_at, database clock) and how long it took (last_duration_ms,
// measured around the statement), so the snapshot is no earlier than their difference. The settle margin is
// taken off that, and the result is rounded down to a whole UTC hour.
func governanceMatViewCoveredUntil(lastSuccessAt time.Time, lastDuration time.Duration) time.Time {
	return lastSuccessAt.Add(-lastDuration - governanceMatViewSettleMargin).UTC().Truncate(time.Hour)
}

// governanceMatViewSnapshotAt is when the snapshot behind mv_logs_hourly was taken, or slightly before (see
// governanceMatViewCoveredUntil).
func governanceMatViewSnapshotAt(state *GovernanceMatViewState) time.Time {
	return state.LastSuccessAt.Add(-time.Duration(state.LastDurationMs) * time.Millisecond)
}

// governanceScopeSpans splits the window [since, until) into the parts a scope total reads, without their
// values: the raw rows of the partial first hour when since is not on an hour, the view's whole hours from
// the first hour at or after since up to coveredUntil, and the raw rows from there up to until. A view that
// covers hours past until is read only up to the hour until falls in, so no part reads past the cutoff. A zero
// since has no first part and the view part has no lower bound. When the view covers no whole hour of the
// window, such as a window that opened after the view's last settled hour, the whole window is one raw part.
func governanceScopeSpans(since, coveredUntil, until time.Time) []GovernanceScopePart {
	since, until = since.UTC(), until.UTC()
	firstHour := since.Truncate(time.Hour)
	if firstHour.Before(since) {
		firstHour = firstHour.Add(time.Hour)
	}
	if coveredUntil.After(until) {
		coveredUntil = until.Truncate(time.Hour)
	}
	if !coveredUntil.After(firstHour) {
		return []GovernanceScopePart{{Source: governanceScopeSourceLogs, From: since, To: until}}
	}
	var parts []GovernanceScopePart
	if since.Before(firstHour) {
		parts = append(parts, GovernanceScopePart{Source: governanceScopeSourceLogs, From: since, To: firstHour})
	}
	parts = append(parts,
		GovernanceScopePart{Source: governanceScopeSourceMatView, From: firstHour, To: coveredUntil},
		GovernanceScopePart{Source: governanceScopeSourceLogs, From: coveredUntil, To: until})
	return parts
}

// governanceScopeCondition is the scope's filter, on columns logs and mv_logs_hourly share, and its args.
func governanceScopeCondition(scope GovernanceLogScope) (string, []any) {
	var conditions []string
	var args []any
	for _, column := range []struct {
		name  string
		value string
	}{
		{"provider", scope.Provider},
		{"virtual_key_id", scope.VirtualKeyID},
		{"user_id", scope.UserID},
		{"project_id", scope.ProjectID},
	} {
		if column.value != "" {
			conditions = append(conditions, column.name+" = ?")
			args = append(args, column.value)
		}
	}
	return strings.Join(conditions, " AND "), args
}

// governanceMatViewState reads mv_logs_hourly's refresh record and decides the hour the view covers up to, or
// returns why the view cannot be used: the store is not PostgreSQL (SQLite has no view, and ClickHouse does not
// read it, see GovernanceScopeUsage), the
// view is not ready, its hours are not whole UTC hours, or the record does not say when the snapshot behind
// the view was taken. A record whose last attempt failed is not used: the failed attempt overwrote
// last_duration_ms, so the start of the refresh that built the view is not known. That includes an attempt running
// after a failed one: last_error stays set until a refresh succeeds.
func (s *RDBLogStore) governanceMatViewState(ctx context.Context, limits GovernanceQueryLimits) (*GovernanceMatViewState, error) {
	if dialect := s.db.Dialector.Name(); dialect != "postgres" {
		return nil, fmt.Errorf("mv_logs_hourly exists only on PostgreSQL; this log store is %s", dialect)
	}
	if !s.matViewsReady.Load() {
		return nil, errors.New("mv_logs_hourly is not ready on this node (not created or not populated yet)")
	}
	queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
	defer cancel()
	if !s.matViewHoursOnUTCHours(queryCtx) {
		if err := queryCtx.Err(); err != nil {
			return nil, fmt.Errorf("checking that mv_logs_hourly's hours are whole UTC hours: %w", err)
		}
		return nil, errors.New("mv_logs_hourly's hours are not whole UTC hours (the database session time zone has a fractional-hour offset)")
	}
	var lastSuccess sql.NullTime
	var lastDuration sql.NullInt64
	var status string
	var lastError sql.NullString
	err := s.db.WithContext(queryCtx).Raw("SELECT last_success_at, last_duration_ms, last_status, last_error FROM matview_refresh_state WHERE view_name = ?", "mv_logs_hourly").
		Row().Scan(&lastSuccess, &lastDuration, &status, &lastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("matview_refresh_state has no row for mv_logs_hourly")
	}
	if err != nil {
		return nil, fmt.Errorf("reading mv_logs_hourly's refresh record: %w", err)
	}
	if !lastSuccess.Valid || !lastDuration.Valid {
		return nil, fmt.Errorf("mv_logs_hourly's refresh record has no successful refresh with a duration (last_status %q)", status)
	}
	if status != matViewRefreshStatusSuccess && status != matViewRefreshStatusRunning {
		return nil, fmt.Errorf("mv_logs_hourly's last refresh attempt has last_status %q; its last_duration_ms is that attempt's, so when the view's snapshot was taken is not known", status)
	}
	if lastError.Valid {
		return nil, fmt.Errorf("mv_logs_hourly's last finished refresh attempt failed and the next one is still running (last_status %q); its last_duration_ms is the failed attempt's, so when the view's snapshot was taken is not known", status)
	}
	duration := time.Duration(lastDuration.Int64) * time.Millisecond
	return &GovernanceMatViewState{
		LastSuccessAt:  lastSuccess.Time.UTC(),
		LastDurationMs: lastDuration.Int64,
		LastStatus:     status,
		SettleMarginMs: governanceMatViewSettleMargin.Milliseconds(),
		CoveredUntil:   governanceMatViewCoveredUntil(lastSuccess.Time, duration),
	}, nil
}

// governanceScopeRead reads one part's sums over the rows in scope. The view part is checked against the
// planner's estimate (on ClickHouse there is none) and is not run over the row budget; the view is small and
// refreshed, so its statistics are not the logs table's. On PostgreSQL a raw part is read only when a count of the
// rows it has to look at, stopped one past the budget, is within it (see governanceScopeRawScan), so it never runs
// into the timeout on a window it cannot finish. On ClickHouse a raw part is read in timestamp order up to
// governanceScopeRawRowCap rows when its count is over the cap, and records where it stopped. It returns the
// reason the part was not read, a ClickHouse count that failed included, or "".
func (s *RDBLogStore) governanceScopeRead(ctx context.Context, part GovernanceScopePart, scope GovernanceLogScope, limits GovernanceQueryLimits) (governanceScopeRecord, string) {
	if part.Source == governanceScopeSourceLogs && s.db.Dialector.Name() == "postgres" {
		return s.governanceScopeRawScan(ctx, part, scope, limits)
	}
	timeColumn := "timestamp"
	sums := governanceScopeRawSums
	conditions := []string{governanceScopeRawStatus}
	if part.Source == governanceScopeSourceMatView {
		timeColumn = "hour"
		sums = "COALESCE(SUM(count), 0) AS row_count, COALESCE(SUM(total_cost), 0) AS cost, COALESCE(SUM(total_tokens), 0) AS tokens, " +
			"COALESCE(SUM(success_count), 0) AS requests"
		conditions = nil
	}
	// Both bounds round up on ClickHouse: To is exclusive, so a row before it is one before the next whole millisecond.
	bound, from := timestampBound(s.db.Dialector.Name(), part.From, lowerTimeBound)
	_, to := timestampBound(s.db.Dialector.Name(), part.To, lowerTimeBound)
	var args []any
	if !part.From.IsZero() {
		conditions = append(conditions, timeColumn+" >= "+bound)
		args = append(args, from)
	}
	if !part.To.IsZero() {
		conditions = append(conditions, timeColumn+" < "+bound)
		args = append(args, to)
	}
	if condition, conditionArgs := governanceScopeCondition(scope); condition != "" {
		conditions = append(conditions, condition)
		args = append(args, conditionArgs...)
	}
	where := strings.Join(conditions, " AND ")
	query := "SELECT " + sums + " FROM " + part.Source + " WHERE " + where
	countQuery := "SELECT 1 FROM " + part.Source + " WHERE " + where
	var rows int64
	overCap := false
	if part.Source == governanceScopeSourceMatView {
		estimate, counted, err := s.governanceEstimateRows(ctx, countQuery, args, limits)
		if err != nil {
			return governanceScopeRecord{}, err.Error()
		}
		if counted && estimate > limits.MaxRows {
			return governanceScopeRecord{}, governanceSkipError(estimate).Error()
		}
	} else {
		// A raw part only gets here on ClickHouse (PostgreSQL returned above, and SQLite reads no parts).
		var err error
		if rows, err = s.governanceClickHouseCount(ctx, countQuery, args, limits); err != nil {
			return governanceScopeRecord{}, err.Error()
		}
		if overCap = rows > governanceScopeRawRowCap; overCap {
			query = "SELECT " + sums + ", MAX(timestamp) AS read_until FROM (SELECT cost, total_tokens, status, timestamp FROM logs WHERE " +
				where + " ORDER BY timestamp LIMIT ?) capped"
			args = append(args, governanceScopeRawRowCap)
		}
	}
	var record governanceScopeRecord
	if err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		return db.Raw(query, args...).Scan(&record).Error
	}); err != nil {
		return governanceScopeRecord{}, err.Error()
	}
	if overCap && record.RowCount >= governanceScopeRawRowCap {
		record.capped = fmt.Sprintf("read the oldest %d rows only (est %d rows); rows after read_until were not read, and other rows at read_until may not have been", governanceScopeRawRowCap, rows)
	}
	return record, ""
}

// governanceScopeRawSums and governanceScopeRawStatus are what a raw part adds up and the statuses it keeps, the
// ones mv_logs_hourly keeps.
const (
	governanceScopeRawSums = "COUNT(*) AS row_count, COALESCE(SUM(cost), 0) AS cost, COALESCE(SUM(total_tokens), 0) AS tokens, " +
		"COALESCE(SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END), 0) AS requests"
	governanceScopeRawStatus = "status IN ('success', 'error', 'cancelled')"
)

// governanceScopeRawScan reads one raw part's sums on PostgreSQL, or returns why it was not read. It walks one
// index over the part's window: a user's or virtual key's scope its (key, timestamp) index, any other scope
// idx_logs_timestamp, over every caller's rows of the window. The key is a range and the walk is ordered for the
// reason GovernanceUsageRows gives: the planner's statistics otherwise put a key that was busy weeks ago on an
// index led by the timestamp, which reads every caller's rows of the window to find a few of the key's.
//
// The rows of that walk are counted first, stopping one past the budget, and the part is skipped when there are
// more. The count leaves out the scope's other columns and the status, which no index bounds: a provider's share
// of the window says nothing about how many rows are read to find it.
func (s *RDBLogStore) governanceScopeRawScan(ctx context.Context, part GovernanceScopePart, scope GovernanceLogScope, limits GovernanceQueryLimits) (governanceScopeRecord, string) {
	var walk []string
	var args []any
	order, walked, budget := "timestamp DESC", "logs rows of every caller", limits.MaxRows
	keyColumn, keyID := "", ""
	switch {
	case scope.UserID != "":
		keyColumn, keyID = "user_id", scope.UserID
	case scope.VirtualKeyID != "":
		keyColumn, keyID = "virtual_key_id", scope.VirtualKeyID
	}
	if keyColumn != "" {
		walk, args = append(walk, keyColumn+" >= ?", keyColumn+" <= ?"), append(args, keyID, keyID)
		order, walked, budget = keyColumn+" DESC, timestamp DESC", "logs rows with this "+keyColumn, min(budget, governanceScopeKeyRowBudget)
	}
	if !part.From.IsZero() {
		walk, args = append(walk, "timestamp >= ?"), append(args, part.From)
	}
	if !part.To.IsZero() {
		walk, args = append(walk, "timestamp < ?"), append(args, part.To)
	}
	if len(walk) == 0 {
		walk = append(walk, "1 = 1")
	}
	where := strings.Join(walk, " AND ")
	if limits.MaxRows > 0 {
		over, err := s.governanceRowsOver(ctx, "logs", where+" ORDER BY "+order, args, budget, limits)
		if err != nil {
			return governanceScopeRecord{}, fmt.Sprintf("counting the part's rows: %v", err)
		}
		if over {
			return governanceScopeRecord{}, fmt.Sprintf("%v: the part's time range holds more than %d %s, the row budget; the usage sync computes it exactly", ErrGovernanceQuerySkipped, budget, walked)
		}
	}
	filter := governanceScopeRawStatus
	if condition, conditionArgs := governanceScopeCondition(scope); condition != "" {
		filter += " AND " + condition
		args = append(args, conditionArgs...)
	}
	// The filter stays outside the ordered walk, so its equality on the key cannot free the planner from the order.
	query := "SELECT " + governanceScopeRawSums + " FROM (SELECT cost, total_tokens, status, provider, virtual_key_id, user_id, project_id FROM logs WHERE " +
		where + " ORDER BY " + order + " OFFSET 0) walked WHERE " + filter
	var record governanceScopeRecord
	if err := s.governanceRead(ctx, limits, func(db *gorm.DB) error {
		return db.Raw(query, args...).Scan(&record).Error
	}); err != nil {
		return governanceScopeRecord{}, err.Error()
	}
	return record, ""
}

// governanceScopeStandIn reads the view in place of a raw part that was not read, which on a busy gateway is most
// of them: one hour of its rows is over the row budget. The view answers in whole hours, so a part that starts
// inside an hour gets that whole hour. The part of the first hour is one view read. The part that ends at until,
// the cutoff, is the view's hours up to its last refresh and the raw rows from that refresh up to until, which
// are few. A request that started before the refresh and ended after it is in neither. A refresh taken after until
// has no raw rows to add, and its view hours count the rows of until's hour up to that refresh.
//
// A refresh that finishes between reading its record and reading the view would count the rows between the two
// refreshes twice, so the record is read again after the view, and the pair is read once more when it moved. The
// refresh record is written just after the refresh commits, and that gap is not covered.
//
// It returns nil when the view cannot help: the part starts after the last refresh, or the record is unusable.
func (s *RDBLogStore) governanceScopeStandIn(ctx context.Context, part GovernanceScopePart, until time.Time, scope GovernanceLogScope, limits GovernanceQueryLimits) []governanceScopeStandInPart {
	view := GovernanceScopePart{Source: governanceScopeSourceMatView, From: part.From.Truncate(time.Hour), To: part.To}
	if view.From.Before(part.From) {
		view.Approx = fmt.Sprintf("the view answers in whole hours, so this also counts rows from %s up to %s, before the window started. ",
			view.From.Format(time.RFC3339), part.From.Format(time.RFC3339))
	}
	if part.To.Before(until) {
		view.Approx = strings.TrimSpace(view.Approx)
		record, notRead := s.governanceScopeRead(ctx, view, scope, limits)
		return []governanceScopeStandInPart{{part: view, record: record, notRead: notRead}}
	}
	for range 2 {
		before, err := s.governanceMatViewState(ctx, limits)
		if err != nil {
			return nil
		}
		snapshotAt := governanceMatViewSnapshotAt(before)
		if !snapshotAt.After(part.From) {
			return nil
		}
		record, notRead := s.governanceScopeRead(ctx, view, scope, limits)
		after, err := s.governanceMatViewState(ctx, limits)
		if err != nil {
			return nil
		}
		if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
			continue
		}
		view.Approx += fmt.Sprintf("the view as of its refresh at %s: requests that started before then and ended after it are not counted",
			snapshotAt.Format(time.RFC3339Nano))
		if !snapshotAt.Before(until) {
			// The view's hour that until falls in holds that hour's rows up to the refresh or the hour's end.
			untilHour := until.Truncate(time.Hour)
			if untilHour.Before(until) {
				counted := untilHour.Add(time.Hour)
				if snapshotAt.Before(counted) {
					counted = snapshotAt
				}
				view.Approx += fmt.Sprintf("; the refresh was after the cutoff and the view answers in whole hours, so this also counts rows from %s up to %s, after the cutoff",
					until.Format(time.RFC3339Nano), counted.Format(time.RFC3339Nano))
			}
			return []governanceScopeStandInPart{{part: view, record: record, notRead: notRead}}
		}
		tail := GovernanceScopePart{Source: governanceScopeSourceLogs, From: snapshotAt, To: until}
		tailRecord, tailNotRead := s.governanceScopeRead(ctx, tail, scope, limits)
		return []governanceScopeStandInPart{{part: view, record: record, notRead: notRead}, {part: tail, record: tailRecord, notRead: tailNotRead}}
	}
	return nil
}

// governanceScopeStandInPart is one read of a stand-in: the part, its sums, and why it was not read, if it was not.
type governanceScopeStandInPart struct {
	part    GovernanceScopePart
	record  governanceScopeRecord
	notRead string
}

// value is the sum a window of kind adds: tokens or requests for a rate limit's windows, cost for a budget.
func (r governanceScopeRecord) value(kind UsageKind) float64 {
	switch kind {
	case UsageRateLimitTokens:
		return float64(r.Tokens)
	case UsageRateLimitRequests:
		return float64(r.Requests)
	default:
		return r.Cost
	}
}

// GovernanceScopeUsage implements GovernanceDiagnosticsReader. Every part ends at until, and a zero until fails
// every usage, so no total reads up to whenever its query happens to run. The refresh record is read once for the call. Each
// distinct part (scope, source, from, to) is read once and gives every window kind's value: cost for a budget, tokens and requests for a rate
// limit's windows. Windows of one scope share their view and tail parts whatever their starts, since those begin
// at the hour the view covers up to, and share the stand-ins of those that were not read. On ClickHouse no view is read: MatView stays nil, each window is one raw
// logs part from its start to until, and Sums says so.
func (s *RDBLogStore) GovernanceScopeUsage(ctx context.Context, counters []GovernanceScopeCounter, until time.Time, limits GovernanceQueryLimits) []GovernanceScopeUsage {
	usages := make([]GovernanceScopeUsage, len(counters))
	for i, counter := range counters {
		usages[i] = GovernanceScopeUsage{
			Kind: GovernanceUsageKindName(counter.Counter.Kind), CounterID: counter.Counter.ID, Since: counter.Counter.Since,
			Scope: counter.Scope, Sums: governanceScopeSums(counter.Counter.Kind),
		}
	}
	if until.IsZero() {
		for i := range usages {
			usages[i].Err = "no cutoff to end the reads at"
		}
		return usages
	}
	var state *GovernanceMatViewState
	if s.db.Dialector.Name() == "clickhouse" {
		for i := range usages {
			usages[i].Sums += governanceScopeClickHouseSums
		}
	} else {
		var err error
		if state, err = s.governanceMatViewState(ctx, limits); err != nil {
			for i := range usages {
				usages[i].Err = err.Error()
			}
			return usages
		}
		for i := range usages {
			usages[i].Sums += governanceScopeMatViewSums
		}
	}

	type readKey struct {
		scope    GovernanceLogScope
		source   string
		from, to int64
	}
	type partRead struct {
		record  governanceScopeRecord
		notRead string
	}
	reads := make(map[readKey]partRead)
	standIns := make(map[readKey][]governanceScopeStandInPart)
	for i, counter := range counters {
		usages[i].MatView = state
		parts := []GovernanceScopePart{{Source: governanceScopeSourceLogs, From: counter.Counter.Since.UTC(), To: until.UTC()}}
		if state != nil {
			parts = governanceScopeSpans(counter.Counter.Since, state.CoveredUntil, until)
		}
		total, complete := 0.0, true
		// approx follows total with the stand-ins added, and approxComplete is false once a part has none.
		approx, approxComplete := 0.0, true
		for j, part := range parts {
			key := readKey{scope: counter.Scope, source: part.Source, from: part.From.UnixNano(), to: part.To.UnixNano()}
			read, done := reads[key]
			if !done {
				read.record, read.notRead = s.governanceScopeRead(ctx, part, counter.Scope, limits)
				reads[key] = read
			}
			if read.notRead != "" {
				parts[j].NotRead = read.notRead
				complete = false
				if part.Source != governanceScopeSourceLogs || state == nil || ctx.Err() != nil {
					approxComplete = false
					continue
				}
				standIn, done := standIns[key]
				if !done {
					standIn = s.governanceScopeStandIn(ctx, part, until.UTC(), counter.Scope, limits)
					standIns[key] = standIn
				}
				approxComplete = approxComplete && len(standIn) > 0
				for _, stand := range standIn {
					stand.part.NotRead = stand.notRead
					stand.part.Rows, stand.part.Value = stand.record.RowCount, stand.record.value(counter.Counter.Kind)
					usages[i].ApproxParts = append(usages[i].ApproxParts, stand.part)
					approxComplete = approxComplete && stand.notRead == ""
					approx += stand.part.Value
				}
				continue
			}
			parts[j].Rows = read.record.RowCount
			if read.record.capped != "" {
				parts[j].Capped = read.record.capped
				if read.record.ReadUntil.Valid {
					parts[j].ReadUntil = read.record.ReadUntil.Time.UTC()
				}
				complete, approxComplete = false, false
			}
			parts[j].Value = read.record.value(counter.Counter.Kind)
			total += parts[j].Value
			approx += parts[j].Value
		}
		usages[i].Parts = parts
		if complete {
			usages[i].Total = &total
		} else if approxComplete {
			usages[i].ApproxTotal = &approx
		}
	}
	return usages
}

// GovernanceLogViewsRefreshing implements GovernanceDiagnosticsReader. It looks for a session, of any instance,
// that holds the advisory lock of a refresh pass and is running a REFRESH. The lock alone is not enough, since a
// migration holds it to pause the refreshes (see PauseMatViewMaintenance), and neither is the refresh record: an
// instance killed mid-refresh leaves its row at "running".
func (s *RDBLogStore) GovernanceLogViewsRefreshing(ctx context.Context) (bool, error) {
	if s.db.Dialector.Name() != "postgres" {
		return false, nil
	}
	var refreshing bool
	// pg_locks splits a bigint advisory key into classid (high half) and objid (low half), with objsubid 1.
	err := s.db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
		AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND ((l.classid::bigint << 32) | l.objid::bigint) = ?
		AND a.state = 'active' AND ltrim(a.query) ILIKE 'REFRESH MATERIALIZED VIEW%')`, matviewRefreshAdvisoryLockKey).Scan(&refreshing).Error
	return refreshing, err
}
