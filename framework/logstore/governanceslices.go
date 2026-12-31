package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// A counter window over the row budget is skipped by GovernanceCounterUsage, because one query over it would
// scan every row of the window: the id columns are JSON text without an index. GovernanceSlicedCounterUsage
// totals such windows exactly anyway, by cutting the table into time slices of at most MaxRows rows each and
// running the aggregate over one slice at a time. The slice edges come from the timestamp index: the edge after
// from is the timestamp of the row MaxRows rows on in timestamp order. Slices are half-open, [from, edge), so
// rows that share the edge's timestamp all fall in the next slice and no row is in two slices or none. The walk
// ends at until, the caller's cutoff: the last slice is [from, until), so rows logged while the walk runs, which
// can take hours, are not added to totals that are compared with counters read before it started.
//
// On PostgreSQL one query per slice totals every window of the walk, of every kind and pass: each window is
// keyed by its pass, its kind and its id (governanceSliceKeyOf), the row's budget and rate limit ids are expanded
// into those keys, and the join to the windows keeps a row for a window only from that window's own start
// (governanceWindowJoin). The other dialects run one query per pass and kind, as GovernanceCounterUsage does.
//
// The groups of a slice are added to the groups of the slices before it under the aggregate's own group key
// (pass, window, counter, node, day, status), so the walk holds at most as many groups as the unsliced queries
// over the same windows would return, and never a raw row. After each slice the walk waits as long as the slice
// took, so it keeps the database at most about half busy. It has no time limit of its own: each query keeps the
// per-query timeout, and the caller's context stops the walk between queries and during a wait.

// GovernanceSliceWalk is what one GovernanceSlicedCounterUsage call did, as facts: the table, how many counter
// windows it totalled over all passes, where the first slice started and the cutoff the last one ended at, how
// many slices it summed, and how long it took and waited. To and Err are set when the walk stopped before its last slice: the rows from From up to
// To (exclusive) were summed, and the rows from To on were not.
type GovernanceSliceWalk struct {
	Table   string `json:"table"`
	Windows int    `json:"windows"`
	// From is the first slice's lower edge, the earliest window start; zero when a window has no start.
	From time.Time `json:"from"`
	// Until is the cutoff the caller gave: rows at or after it are not summed.
	Until     time.Time  `json:"until"`
	Slices    int        `json:"slices"`
	To        *time.Time `json:"to,omitempty"`
	ElapsedMs int64      `json:"elapsed_ms"`
	PausedMs  int64      `json:"paused_ms"`
	Err       string     `json:"error,omitempty"`
	// Cause is the error Err was written from, for errors.Is.
	Cause error `json:"-"`
}

// governanceSliceWindow is one counter window of a walk: the pass it was asked in, its kind, id and start.
type governanceSliceWindow struct {
	pass  int
	kind  UsageKind
	id    string
	since time.Time
}

// governanceSliceKey is the group key of the aggregate (see governanceAggregate), with the pass and the window
// kind.
type governanceSliceKey struct {
	pass      int
	kind      string
	counterID string
	nodeID    string
	day       string
	status    string
}

// governanceSliceGroup is one aggregated group of a slice, with the pass it is for.
type governanceSliceGroup struct {
	pass  int
	group GovernanceUsageGroup
}

// governanceSliceLetters names each window kind by one letter in a window's key in the one-query slice.
var governanceSliceLetters = map[UsageKind]string{UsageBudget: "b", UsageRateLimitTokens: "t", UsageRateLimitRequests: "q"}

// governanceSliceKeyOf is a window's key in the one-query slice: its pass, its kind's letter, a colon and its id,
// such as "0b:budget-1". The prefix ends at the first colon, so any id reads back whole.
func governanceSliceKeyOf(window governanceSliceWindow) string {
	return strconv.Itoa(window.pass) + governanceSliceLetters[window.kind] + ":" + window.id
}

// GovernanceSlicedCounterUsage totals each pass of counters on table exactly like GovernanceCounterUsage, whatever
// the size of their windows, over the rows before until, in one walk of time slices of at most limits.MaxRows
// rows (see the top of this file). A pass is one set of windows, such as every counter since its last reset, and the same counter may be
// in several passes with different starts. It returns the groups of each pass, in the order of passes, and the
// walk. A slice whose probe or query fails, or a context that ends, stops the walk: the groups are those of the
// slices before it, and the walk says up to where they go and why it stopped. A rate limit tokens window on a
// table without tokens is left out, as GovernanceCounterUsage does.
func (s *RDBLogStore) GovernanceSlicedCounterUsage(ctx context.Context, table string, passes [][]UsageCounter, until time.Time, limits GovernanceQueryLimits) ([][]GovernanceUsageGroup, GovernanceSliceWalk) {
	started := time.Now()
	walk := GovernanceSliceWalk{Table: table, Until: until}
	totals := make(map[governanceSliceKey]*GovernanceUsageGroup)
	// stop ends the walk at at, the lower edge of the slice it could not sum, with the groups summed so far.
	stop := func(at time.Time, err error) ([][]GovernanceUsageGroup, GovernanceSliceWalk) {
		walk.To = &at
		walk.Cause = fmt.Errorf("%s totals in time slices: summed %d slices from %s up to %s, then: %w",
			table, walk.Slices, walk.From.UTC().Format(time.RFC3339Nano), at.UTC().Format(time.RFC3339Nano), err)
		walk.Err = walk.Cause.Error()
		walk.ElapsedMs = time.Since(started).Milliseconds()
		return governanceSliceGroups(table, len(passes), totals), walk
	}

	i := slices.IndexFunc(usageSources, func(source usageSource) bool { return source.table == table })
	if i < 0 {
		return stop(time.Time{}, errors.New("no such table"))
	}
	if limits.MaxRows <= 0 {
		return stop(time.Time{}, errors.New("no row budget to size the slices by"))
	}
	if until.IsZero() {
		return stop(time.Time{}, errors.New("no cutoff to end the walk at"))
	}
	source := usageSources[i]
	var windows []governanceSliceWindow
	// A window asked twice in one pass is read once, with its last start, as GovernanceCounterUsage reads it.
	seen := make(map[string]int)
	for pass, counters := range passes {
		for _, counter := range counters {
			if counter.Kind == UsageRateLimitTokens && !source.hasTokens {
				continue
			}
			window := governanceSliceWindow{pass: pass, kind: counter.Kind, id: counter.ID, since: counter.Since}
			if at, ok := seen[governanceSliceKeyOf(window)]; ok {
				windows[at] = window
				continue
			}
			seen[governanceSliceKeyOf(window)] = len(windows)
			windows = append(windows, window)
		}
	}
	for i, window := range windows {
		if i == 0 || window.since.Before(walk.From) {
			walk.From = window.since
		}
	}
	walk.Windows = len(windows)
	if walk.Windows == 0 {
		walk.ElapsedMs = time.Since(started).Milliseconds()
		return governanceSliceGroups(table, len(passes), totals), walk
	}

	from := walk.From
	for {
		if err := ctx.Err(); err != nil {
			return stop(from, err)
		}
		sliceStarted := time.Now()
		edge, bounded, err := s.governanceSliceEdge(ctx, table, from, limits.MaxRows, limits)
		if err != nil {
			return stop(from, err)
		}
		// The slice that reaches the cutoff is the last one, and ends at it.
		last := !bounded || !edge.Before(until)
		if last {
			edge = until
		}
		before := edge
		// A window that starts at or after the edge has no rows in this slice.
		var included []governanceSliceWindow
		for _, window := range windows {
			if window.since.Before(edge) {
				included = append(included, window)
			}
		}
		// A slice's groups are added only once all its queries answered, so the walk's groups always cover
		// whole slices.
		pending, err := s.governanceSliceRead(ctx, source, included, from, before, limits)
		if err != nil {
			return stop(from, err)
		}
		for _, sliced := range pending {
			governanceSliceAdd(totals, sliced)
		}
		walk.Slices++
		if last {
			walk.ElapsedMs = time.Since(started).Milliseconds()
			return governanceSliceGroups(table, len(passes), totals), walk
		}
		from = edge
		waited, err := governanceSlicePause(ctx, time.Since(sliceStarted))
		walk.PausedMs += waited.Milliseconds()
		if err != nil {
			return stop(from, err)
		}
	}
}

// governanceSlicePause waits for d or until ctx ends, whichever comes first, and returns how long it actually
// waited, with ctx's error when ctx ended the wait.
func governanceSlicePause(ctx context.Context, d time.Duration) (time.Duration, error) {
	started := time.Now()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return time.Since(started), ctx.Err()
	case <-timer.C:
		return time.Since(started), nil
	}
}

// governanceSliceRead runs the aggregate of windows over the slice [from, before) of source (before zero: no
// upper edge) and returns its groups: on PostgreSQL in one query (governanceSliceQuery), elsewhere in one query per
// pass, kind and chunk of ids (governanceCounterQuery).
func (s *RDBLogStore) governanceSliceRead(ctx context.Context, source usageSource, windows []governanceSliceWindow, from, before time.Time, limits GovernanceQueryLimits) ([]governanceSliceGroup, error) {
	if len(windows) == 0 {
		return nil, nil
	}
	var groups []governanceSliceGroup
	if s.db.Dialector.Name() == "postgres" {
		byKey := make(map[string]governanceSliceWindow, len(windows))
		for _, window := range windows {
			byKey[governanceSliceKeyOf(window)] = window
		}
		query, args, err := s.governanceSliceQuery(source, windows, from, before)
		var records []governanceGroupRecord
		if err == nil {
			records, err = s.runGovernanceAggregate(ctx, query, args, limits)
		}
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			window, ok := byKey[record.CounterID]
			if !ok {
				return nil, errors.New("the slice query returned a key it was not asked for")
			}
			record.CounterID = window.id
			group := governanceGroup(source.table, GovernanceUsageKindName(window.kind), record)
			group.Since = window.since
			groups = append(groups, governanceSliceGroup{pass: window.pass, group: group})
		}
		return groups, nil
	}
	type passKind struct {
		pass int
		kind UsageKind
	}
	sinces := make(map[passKind]map[string]time.Time)
	var order []passKind
	for _, window := range windows {
		key := passKind{window.pass, window.kind}
		if sinces[key] == nil {
			sinces[key] = make(map[string]time.Time)
			order = append(order, key)
		}
		sinces[key][window.id] = window.since
	}
	for _, key := range order {
		ids := make([]string, 0, len(sinces[key]))
		for id := range sinces[key] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		column := "budget_ids"
		if key.kind != UsageBudget {
			column = "rate_limit_ids"
		}
		for chunk := range slices.Chunk(ids, GovernanceDiagnosticsMaxLikeIDs) {
			query, args, _, err := s.governanceCounterQuery(source, column, chunk, sinces[key], from, before)
			var records []governanceGroupRecord
			if err == nil {
				records, err = s.runGovernanceAggregate(ctx, query, args, limits)
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", GovernanceUsageKindName(key.kind), err)
			}
			for _, record := range records {
				group := governanceGroup(source.table, GovernanceUsageKindName(key.kind), record)
				group.Since = sinces[key][record.CounterID]
				groups = append(groups, governanceSliceGroup{pass: key.pass, group: group})
			}
		}
	}
	return groups, nil
}

// governanceSliceQuery is, on PostgreSQL, the one totals query of every window of a slice [from, before) of
// source (before zero: no upper edge), and its args. Each row's budget ids are expanded into the keys of the
// budget windows they could be (governanceSliceKeyOf, one per pass), and its rate limit ids into those of the
// tokens and requests windows, each id once per row and key prefix as governanceExpand does. The join keeps a key
// only from its window's start, so each window counts exactly the rows the per-kind query would. The rows are
// matched by text first when each id column has at most GovernanceDiagnosticsMaxLikeIDs ids, as in
// governanceCounterQuery, with the two columns' matches joined by OR.
func (s *RDBLogStore) governanceSliceQuery(source usageSource, windows []governanceSliceWindow, from, before time.Time) (string, []any, error) {
	prefixes := map[string][]string{}
	columnIDs := map[string][]string{}
	keys := make([]string, 0, len(windows))
	sinces := make(map[string]time.Time, len(windows))
	earliest := windows[0].since
	for _, window := range windows {
		column := "budget_ids"
		if window.kind != UsageBudget {
			column = "rate_limit_ids"
		}
		prefix := strconv.Itoa(window.pass) + governanceSliceLetters[window.kind] + ":"
		if !slices.Contains(prefixes[column], prefix) {
			prefixes[column] = append(prefixes[column], prefix)
		}
		if !slices.Contains(columnIDs[column], window.id) {
			columnIDs[column] = append(columnIDs[column], window.id)
		}
		key := governanceSliceKeyOf(window)
		keys = append(keys, key)
		sinces[key] = window.since
		if window.since.Before(earliest) {
			earliest = window.since
		}
	}
	scanFrom := earliest
	if from.After(scanFrom) {
		scanFrom = from
	}
	columns := []string{"budget_ids", "rate_limit_ids"}
	var likes []string
	var args []any
	for _, column := range columns {
		if len(columnIDs[column]) == 0 {
			continue
		}
		if len(columnIDs[column]) > GovernanceDiagnosticsMaxLikeIDs {
			likes, args = nil, nil
			break
		}
		like, likeArgs := s.governanceLikeCondition(column, columnIDs[column])
		likes = append(likes, like)
		args = append(args, likeArgs...)
	}
	conditions := []string{"1 = 1"}
	if len(likes) > 0 {
		conditions = []string{"(" + strings.Join(likes, " OR ") + ")"}
	}
	if !before.IsZero() {
		condition, arg := s.governanceTimeCompare("<", before)
		conditions = append(conditions, condition)
		args = append(args, arg)
	}
	inner := fmt.Sprintf("SELECT %s FROM %s WHERE %s", s.governanceInnerSelect(source), source.table, strings.Join(conditions, " AND "))
	inner, args = s.governanceSinceCondition(inner, args, scanFrom)

	// The prefixes are digits, a letter and a colon, written here, so they go in the query as literals.
	var parts []string
	for _, column := range columns {
		if len(prefixes[column]) == 0 {
			continue
		}
		values := make([]string, len(prefixes[column]))
		for i, prefix := range prefixes[column] {
			values[i] = "('" + prefix + "')"
		}
		parts = append(parts, fmt.Sprintf("SELECT p.prefix || x.id FROM jsonb_array_elements_text(CASE WHEN t.%s IS JSON ARRAY THEN t.%s::jsonb ELSE '[]'::jsonb END) AS x(id) CROSS JOIN (VALUES %s) AS p(prefix)",
			column, column, strings.Join(values, ", ")))
	}
	// As in governanceExpand: the DISTINCT runs per row inside the lateral, and OFFSET 0 keeps the expansion a
	// subquery of its own so the join hashes the windows once.
	expand := fmt.Sprintf("SELECT t.*, j.cid FROM (%s) t CROSS JOIN LATERAL (SELECT DISTINCT e.cid FROM (%s) AS e(cid)) AS j OFFSET 0", inner, strings.Join(parts, " UNION ALL "))
	join, joinArg, err := governanceWindowJoin(keys, sinces)
	if err != nil {
		return "", nil, err
	}
	return s.governanceAggregate(expand, join, "", 0), append(args, joinArg), nil
}

// governanceSliceAdd adds one slice's group to the walk's group of the same key.
func governanceSliceAdd(totals map[governanceSliceKey]*GovernanceUsageGroup, sliced governanceSliceGroup) {
	group := sliced.group
	key := governanceSliceKey{pass: sliced.pass, kind: group.Kind, counterID: group.CounterID, nodeID: group.NodeID, day: group.Day, status: group.Status}
	total := totals[key]
	if total == nil {
		totals[key] = &group
		return
	}
	total.Rows += group.Rows
	total.Cost += group.Cost
	total.Tokens += group.Tokens
	total.Requests += group.Requests
	if group.LastAt.After(total.LastAt) {
		total.LastAt = group.LastAt
	}
}

// governanceSliceGroups returns the walk's groups of each of passes passes in a fixed order, each with only its
// window's value set, as GovernanceCounterUsage returns them.
func governanceSliceGroups(table string, passes int, totals map[governanceSliceKey]*GovernanceUsageGroup) [][]GovernanceUsageGroup {
	groups := make([][]GovernanceUsageGroup, passes)
	for key, total := range totals {
		group := *total
		group.Table = table
		switch group.Kind {
		case "budget":
			group.Tokens, group.Requests = 0, 0
		case "rate_limit_tokens":
			group.Cost, group.Requests = 0, 0
		case "rate_limit_requests":
			group.Cost, group.Tokens = 0, 0
		}
		groups[key.pass] = append(groups[key.pass], group)
	}
	for _, list := range groups {
		slices.SortFunc(list, func(a, b GovernanceUsageGroup) int {
			return strings.Compare(a.Kind+"\x00"+a.CounterID+"\x00"+a.NodeID+"\x00"+a.Day+"\x00"+a.Status,
				b.Kind+"\x00"+b.CounterID+"\x00"+b.NodeID+"\x00"+b.Day+"\x00"+b.Status)
		})
	}
	return groups
}

// governanceSliceEdge is the upper edge of the time slice of table that starts at from (zero: the table's
// oldest row): the timestamp of the row n rows on from it in timestamp order, so [from, edge) holds at most n
// rows. When more than n rows share from's timestamp, that row is at from itself, and the edge is the next later
// timestamp instead, so the slice holds those rows, more than n, and the walk moves past them. It returns false
// when no row is that far on: the slice is the last, and has no upper edge.
//
// Each probe reads up to n+1 entries of the timestamp index and no row's id columns. On ClickHouse it walks the
// timestamp sort key with FINAL off (see governanceClickHouseNoFinal), so it counts unmerged versions of a row
// too and a slice may hold fewer than n rows. On SQLite it orders by julianday, which no index has; SQLite is
// never skipped by the row budget, so only the tests slice it.
func (s *RDBLogStore) governanceSliceEdge(ctx context.Context, table string, from time.Time, n int64, limits GovernanceQueryLimits) (time.Time, bool, error) {
	dialect := s.db.Dialector.Name()
	order := "timestamp"
	if dialect == "sqlite" {
		order = "julianday(timestamp)"
	}
	where, args := "1 = 1", []any(nil)
	if !from.IsZero() {
		condition, arg := s.governanceTimeAtLeast(from)
		where, args = condition, []any{arg}
	}
	probe := func(db *gorm.DB, where string, args []any, offset int64) (time.Time, bool, error) {
		var at time.Time
		err := db.Raw(fmt.Sprintf("SELECT timestamp FROM %s WHERE %s ORDER BY %s LIMIT 1 OFFSET %d", table, where, order, offset), args...).Row().Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return at.UTC(), err == nil, err
	}
	var edge time.Time
	var bounded bool
	read := func(db *gorm.DB) error {
		var err error
		edge, bounded, err = probe(db, where, args, n)
		if err != nil || !bounded || from.IsZero() || edge.After(from) {
			return err
		}
		after, arg := s.governanceTimeCompare(">", from)
		edge, bounded, err = probe(db, after, []any{arg}, 0)
		return err
	}
	var err error
	if dialect == "clickhouse" {
		queryCtx, cancel := governanceQueryContext(ctx, limits.PerQuery)
		defer cancel()
		err = read(s.db.WithContext(governanceClickHouseNoFinal(queryCtx)))
	} else {
		err = s.governanceRead(ctx, limits, read)
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("finding where the slice from %s ends: %w", from.UTC().Format(time.RFC3339Nano), err)
	}
	return edge, bounded, nil
}
