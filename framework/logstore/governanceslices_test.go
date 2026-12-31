package logstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// governanceSliceRow is one logs row the slice tests wrote, with what the usage rules read from it.
type governanceSliceRow struct {
	at           time.Time
	status       string
	cost         float64
	tokens       int
	budgets      []string
	limits       []string
	skipRequests bool
	skipTokens   bool
}

// governanceSliceTarget is a store the slice tests run on, with the writers of its own dialect. update is the
// store's own Update, which on ClickHouse writes a new version of the row.
type governanceSliceTarget struct {
	store  *RDBLogStore
	update func(ctx context.Context, id string, entry any) error
	log    func(id string, when time.Time, status, node, user, key string, cost float64, tokens int, budgets, limits []string, skipRequests, skipTokens bool)
	mcp    func(id string, when time.Time, status string, cost float64)
	relay  func(id string, when time.Time, kind, status string, cost float64)
}

// governanceSliceTargets returns, by dialect, a setup of each store the slice tests run on: those of
// governanceDiagnosticsStores, and ClickHouse, whose setup skips its subtest when no ClickHouse is reachable (see
// trySetupClickHouseStore). Each setup is called inside its subtest with that subtest's t.
func governanceSliceTargets(t *testing.T) map[string]func(t *testing.T) governanceSliceTarget {
	t.Helper()
	targets := make(map[string]func(t *testing.T) governanceSliceTarget)
	for name, store := range governanceDiagnosticsStores(t) {
		targets[name] = func(t *testing.T) governanceSliceTarget {
			g, u := governanceDiagRows{t: t, store: store}, usageRows{t: t, store: store}
			return governanceSliceTarget{store: store, update: store.Update, log: g.log, mcp: u.mcp, relay: u.relay}
		}
	}
	targets["clickhouse"] = func(t *testing.T) governanceSliceTarget {
		ch, c := setupClickHouseGovernanceStore(t)
		return governanceSliceTarget{store: ch.RDBLogStore, update: ch.Update, log: c.log, mcp: c.mcp, relay: c.relay}
	}
	return targets
}

// writeGovernanceSliceRows writes logs, mcp_tool_logs and relay_logs rows over about three days: logs rows seven
// to a timestamp, so slice edges fall inside groups of rows that share one, and a block of 120 logs rows at one
// timestamp, more than a slice of 50 holds. Some logs rows are written at +05:30, which SQLite stores as text in
// that offset. Costs are multiples of 0.25, so sums in any order are exact. It returns the logs rows.
func writeGovernanceSliceRows(t *testing.T, target governanceSliceTarget, base time.Time) []governanceSliceRow {
	t.Helper()
	india := time.FixedZone("", 5*3600+1800)
	var rows []governanceSliceRow
	write := func(id string, row governanceSliceRow, node string) {
		target.log(id, row.at, row.status, node, "u1", "vk1", row.cost, row.tokens, row.budgets, row.limits, row.skipRequests, row.skipTokens)
		rows = append(rows, row)
	}
	for i := range 420 {
		row := governanceSliceRow{
			at:     base.Add(time.Duration(i/7) * time.Hour),
			status: "success", cost: 0.25 * float64(i%4+1), tokens: 10 * (i%3 + 1),
			budgets: []string{"b1"}, limits: []string{"r2"},
			skipRequests: i%13 == 0, skipTokens: i%17 == 0,
		}
		switch {
		case i%11 == 0:
			row.status = "processing"
		case i%5 == 0:
			row.status = "error"
		}
		if i%3 == 0 {
			row.budgets = append(row.budgets, "b2")
		}
		if i%2 == 0 {
			row.limits = append(row.limits, "r1")
		}
		if i%4 == 1 {
			row.at = row.at.In(india)
		}
		node := []string{"n1", "n2", ""}[i%3]
		write(fmt.Sprintf("l%03d", i), row, node)
	}
	for i := range 120 {
		row := governanceSliceRow{at: base.Add(10 * time.Hour), status: "success", cost: 0.5, tokens: 7,
			budgets: []string{"b1", "b2"}, limits: []string{"r1", "r2"}}
		write(fmt.Sprintf("same%03d", i), row, []string{"n1", "n2"}[i%2])
	}
	for i := range 130 {
		status := "success"
		if i%4 == 0 {
			status = "error"
		}
		target.mcp(fmt.Sprintf("m%03d", i), base.Add(time.Duration(i)*20*time.Minute), status, 0.25)
		kind := "call"
		if i%3 == 0 {
			kind = "job"
		}
		target.relay(fmt.Sprintf("rl%03d", i), base.Add(time.Duration(i)*20*time.Minute+time.Minute), kind, "success", 0.75)
	}
	return rows
}

// governanceSliceBase is where the slice tests' rows start: a UTC midnight three to four days ago, so every row
// is in the past and younger than the 5-day TTL other ClickHouse tests leave on relay_logs, which would drop older
// rows as they are written.
func governanceSliceBase() time.Time {
	return time.Now().UTC().Truncate(24 * time.Hour).Add(-72 * time.Hour)
}

// governanceSliceCounters are the windows the slice tests total: starting before every row, inside the data,
// at the timestamp the 120-row block shares, and with no start at all.
func governanceSliceCounters(base time.Time) []UsageCounter {
	return []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: base.Add(-time.Hour)},
		{Kind: UsageBudget, ID: "b2", Since: base.Add(5*time.Hour + 30*time.Minute)},
		{Kind: UsageRateLimitTokens, ID: "r1", Since: base},
		{Kind: UsageRateLimitRequests, ID: "r1", Since: base.Add(20 * time.Hour)},
		{Kind: UsageRateLimitTokens, ID: "r2", Since: base.Add(10 * time.Hour)},
		{Kind: UsageRateLimitRequests, ID: "r2"},
	}
}

// governanceGroupsByKey keys groups by everything that identifies them, LastAt in UTC, so two group lists can be
// compared whatever their order and time zones.
func governanceGroupsByKey(t *testing.T, groups []GovernanceUsageGroup) map[string]GovernanceUsageGroup {
	t.Helper()
	byKey := make(map[string]GovernanceUsageGroup, len(groups))
	for _, group := range groups {
		key := strings.Join([]string{group.Table, group.Kind, group.CounterID, group.NodeID, group.Day, group.Status}, "|")
		require.NotContains(t, byKey, key, "one group per key")
		group.LastAt = group.LastAt.UTC()
		group.Since = group.Since.UTC()
		byKey[key] = group
	}
	return byKey
}

// governanceSliceSyncCounters are governanceSliceCounters as the dump asks for them since a usage sync at
// syncAt: a window that started before it starts at it instead.
func governanceSliceSyncCounters(base, syncAt time.Time) []UsageCounter {
	counters := governanceSliceCounters(base)
	for i := range counters {
		if counters[i].Since.Before(syncAt) {
			counters[i].Since = syncAt
		}
	}
	return counters
}

// countGovernanceAggregates counts the aggregate queries store runs from now on.
func countGovernanceAggregates(t *testing.T, store *RDBLogStore) *int {
	t.Helper()
	count := new(int)
	require.NoError(t, store.db.Callback().Row().After("gorm:row").Register("govdiag:count_aggregates", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "AS counter_id") {
			*count++
		}
	}))
	return count
}

// TestGovernanceSlicedCounterUsageMatchesOneQuery: on every table the dump reads, the sliced totals of each pass
// equal what one unsliced query per kind returns for the same windows, group for group, with slices of 50 rows
// over hundreds. Rows that share a timestamp at an edge are counted once, a block of rows sharing one timestamp
// larger than a slice is summed whole, windows start inside slices or have no start, and a second pass names the
// same counters with later starts. Rows updated after their write, which ClickHouse keeps as two versions until
// a merge, count once. The walk holds no more groups than the unsliced queries return. On PostgreSQL each slice
// runs one aggregate for every window of both passes.
func TestGovernanceSlicedCounterUsageMatchesOneQuery(t *testing.T) {
	for name, setup := range governanceSliceTargets(t) {
		t.Run(name, func(t *testing.T) {
			target := setup(t)
			store := target.store
			ctx := context.Background()
			base := governanceSliceBase()
			writeGovernanceSliceRows(t, target, base)
			// Half the processing rows complete, as the gateway's own update would: on ClickHouse each is a second
			// version of its row, which the edge probe counts (FINAL off) and the totals must not.
			for i := 0; i < 420; i += 22 {
				require.NoError(t, target.update(ctx, fmt.Sprintf("l%03d", i), map[string]interface{}{"status": "success"}))
			}
			passes := [][]UsageCounter{governanceSliceCounters(base), governanceSliceSyncCounters(base, base.Add(30*time.Hour+15*time.Minute))}

			limits := GovernanceQueryLimits{PerQuery: 30 * time.Second, MaxRows: 50}
			minSlices := map[string]int{"logs": 540 / 50, "mcp_tool_logs": 130 / 50, "relay_logs": 130 / 50}
			aggregates := countGovernanceAggregates(t, store)
			sliced := make([][]GovernanceUsageGroup, len(passes))
			slicesRun := 0
			for _, source := range usageSources {
				groups, walk := store.GovernanceSlicedCounterUsage(ctx, source.table, passes, time.Now(), limits)
				require.Empty(t, walk.Err, source.table)
				require.Nil(t, walk.To, source.table)
				require.Equal(t, source.table, walk.Table)
				require.True(t, walk.From.IsZero(), "r2's requests window has no start")
				require.GreaterOrEqual(t, walk.Slices, minSlices[source.table], source.table)
				require.Len(t, groups, len(passes))
				for pass := range passes {
					sliced[pass] = append(sliced[pass], groups[pass]...)
				}
				slicesRun += walk.Slices
			}
			t.Logf("%d aggregate queries for %d slices", *aggregates, slicesRun)
			if name == "postgres" {
				require.Equal(t, slicesRun, *aggregates, "one aggregate per slice")
			}
			for pass, counters := range passes {
				whole, failures := store.GovernanceCounterUsage(ctx, counters, time.Now(), GovernanceQueryLimits{PerQuery: 30 * time.Second})
				require.Empty(t, failures)
				require.Equal(t, governanceGroupsByKey(t, whole), governanceGroupsByKey(t, sliced[pass]), "pass %d", pass)
				require.Len(t, sliced[pass], len(whole), "the walk returns as many groups as the unsliced queries")
				require.Positive(t, governanceSums(sliced[pass])["rate_limit_tokens:r2"])
			}
			require.Less(t, governanceSums(sliced[1])["budget:b1"], governanceSums(sliced[0])["budget:b1"], "the passes keep their own starts")
		})
	}
}

// TestGovernanceSlicedCounterUsageStopsWhenCancelled: a context that ends stops the walk between queries, and the
// groups it returns are exactly the rows before the edge it reports, so "summed from From up to To" is a fact. A
// context ended before the start sums nothing. TestGovernanceSlicePauseReportsTheWait covers a cancel during a wait.
func TestGovernanceSlicedCounterUsageStopsWhenCancelled(t *testing.T) {
	for name, setup := range governanceSliceTargets(t) {
		t.Run(name, func(t *testing.T) {
			target := setup(t)
			store := target.store
			base := governanceSliceBase()
			rows := writeGovernanceSliceRows(t, target, base)
			counters := []UsageCounter{{Kind: UsageBudget, ID: "b1", Since: base.Add(-time.Hour)}, {Kind: UsageRateLimitTokens, ID: "r2", Since: base}}
			limits := GovernanceQueryLimits{PerQuery: 30 * time.Second, MaxRows: 50}

			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			passes, walk := store.GovernanceSlicedCounterUsage(cancelled, "logs", [][]UsageCounter{counters}, time.Now(), limits)
			require.Equal(t, [][]GovernanceUsageGroup{nil}, passes)
			require.Zero(t, walk.Slices)
			require.NotNil(t, walk.To)
			require.True(t, walk.To.Equal(base.Add(-time.Hour)))
			require.ErrorIs(t, walk.Cause, context.Canceled)
			require.Contains(t, walk.Err, "logs totals in time slices: summed 0 slices from "+base.Add(-time.Hour).Format(time.RFC3339Nano))

			// Cancel as the second slice's edge probe starts: the first slice has been summed by then, so the walk
			// must stop with exactly its rows, whatever the speed of the database.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mainProbe := fmt.Sprintf("LIMIT 1 OFFSET %d", limits.MaxRows)
			probes := 0
			hook := "test:cancel_at_second_slice"
			require.NoError(t, store.db.Callback().Row().Before("gorm:row").Register(hook, func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), mainProbe) {
					if probes++; probes == 2 {
						cancel()
					}
				}
			}))
			t.Cleanup(func() { _ = store.db.Callback().Row().Remove(hook) })
			passes, walk = store.GovernanceSlicedCounterUsage(ctx, "logs", [][]UsageCounter{counters}, time.Now(), limits)
			require.Equal(t, 2, probes, "the walk probed a second slice")
			require.Equal(t, 1, walk.Slices)
			require.NotNil(t, walk.To)
			require.ErrorIs(t, walk.Cause, context.Canceled)
			var cost, tokens float64
			for _, row := range rows {
				if !row.at.Before(*walk.To) || row.status == "processing" {
					continue
				}
				cost += row.cost
				if !row.skipTokens && row.at.Compare(base) >= 0 {
					tokens += float64(row.tokens)
				}
			}
			sums := governanceSums(passes[0])
			require.Equal(t, cost, sums["budget:b1"], "b1 up to %s", walk.To)
			require.Equal(t, tokens, sums["rate_limit_tokens:r2"], "r2 up to %s", walk.To)
		})
	}
}

// TestGovernanceSlicePauseReportsTheWait: a pause returns the time it actually waited, both when it runs out and
// when the context cuts it short, so PausedMs counts an interrupted pause too.
func TestGovernanceSlicePauseReportsTheWait(t *testing.T) {
	waited, err := governanceSlicePause(context.Background(), 20*time.Millisecond)
	require.NoError(t, err)
	require.GreaterOrEqual(t, waited, 20*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	waited, err = governanceSlicePause(ctx, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, waited, 40*time.Millisecond, "the cut-short wait is counted")
	require.Less(t, waited, 10*time.Second, "the wait ends when the context does")
}

// TestGovernanceSlicedCounterUsageEndsAtUntil: the walk, and the unsliced read, sum only the rows before until,
// the caller's cutoff, so rows logged while they run are not added. A cutoff at the timestamp the 120-row block shares leaves the whole
// block out, and the walk says where it ended.
func TestGovernanceSlicedCounterUsageEndsAtUntil(t *testing.T) {
	for name, setup := range governanceSliceTargets(t) {
		t.Run(name, func(t *testing.T) {
			target := setup(t)
			store := target.store
			base := governanceSliceBase()
			rows := writeGovernanceSliceRows(t, target, base)
			counters := []UsageCounter{{Kind: UsageBudget, ID: "b1", Since: base.Add(-time.Hour)}, {Kind: UsageRateLimitTokens, ID: "r2", Since: base}}
			limits := GovernanceQueryLimits{PerQuery: 30 * time.Second, MaxRows: 50}
			until := base.Add(10 * time.Hour)

			passes, walk := store.GovernanceSlicedCounterUsage(context.Background(), "logs", [][]UsageCounter{counters}, until, limits)
			require.Empty(t, walk.Err)
			require.Nil(t, walk.To)
			require.True(t, walk.Until.Equal(until))
			var cost, tokens float64
			for _, row := range rows {
				if !row.at.Before(until) || row.status == "processing" {
					continue
				}
				cost += row.cost
				if !row.skipTokens && row.at.Compare(base) >= 0 {
					tokens += float64(row.tokens)
				}
			}
			sums := governanceSums(passes[0])
			require.Equal(t, cost, sums["budget:b1"], "b1 before %s", until)
			require.Equal(t, tokens, sums["rate_limit_tokens:r2"], "r2 before %s", until)

			unsliced, failures := store.GovernanceCounterUsage(context.Background(), counters, until, GovernanceQueryLimits{PerQuery: 30 * time.Second})
			require.Empty(t, failures)
			var unslicedLogs []GovernanceUsageGroup
			for _, group := range unsliced {
				if group.Table == "logs" {
					unslicedLogs = append(unslicedLogs, group)
				}
			}
			require.Equal(t, governanceGroupsByKey(t, unslicedLogs), governanceGroupsByKey(t, passes[0]), "the unsliced read ends at the same cutoff")
			_, failures = store.GovernanceCounterUsage(context.Background(), counters, time.Time{}, limits)
			require.Len(t, failures, 1)
			require.ErrorContains(t, failures[0].Cause, "no cutoff")

			_, whole := store.GovernanceSlicedCounterUsage(context.Background(), "logs", [][]UsageCounter{counters}, time.Now(), limits)
			require.Less(t, walk.Slices, whole.Slices, "the walk stops at the cutoff instead of reading on")

			_, none := store.GovernanceSlicedCounterUsage(context.Background(), "logs", [][]UsageCounter{counters}, time.Time{}, limits)
			require.ErrorContains(t, none.Cause, "no cutoff")
		})
	}
}

// TestGovernanceSliceEdgeUsesTheTimestampIndex pins the edge probe on PostgreSQL to the timestamp index, without a
// sort or a scan of the table, under the settings every diagnostics read runs with.
func TestGovernanceSliceEdgeUsesTheTimestampIndex(t *testing.T) {
	store, ok := governanceDiagnosticsStores(t)["postgres"]
	if !ok {
		t.Skip("GOVDIAG_TEST_PG_DSN is not set")
	}
	now := time.Now().UTC()
	require.NoError(t, store.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, created_at, budget_ids)
		SELECT 'row-' || g, ?::timestamptz + g * interval '10 milliseconds', 'chat.completion', 'openai', 'gpt-4o', 'success', ?::timestamptz, '["b1"]'
		FROM generate_series(1, 100000) AS g`, now.Add(-time.Hour), now).Error)
	require.NoError(t, store.db.Exec("VACUUM ANALYZE logs").Error)

	limits := GovernanceQueryLimits{PerQuery: 30 * time.Second, MaxRows: 20000}
	var plan []string
	require.NoError(t, store.governanceRead(context.Background(), limits, func(db *gorm.DB) error {
		rows, err := db.Raw("EXPLAIN (ANALYZE, BUFFERS) SELECT timestamp FROM logs WHERE timestamp >= ? ORDER BY timestamp LIMIT 1 OFFSET 20000", now.Add(-50*time.Minute)).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan = append(plan, line)
		}
		return rows.Err()
	}))
	joined := strings.Join(plan, "\n")
	t.Log(joined)
	require.Contains(t, joined, "Index Only Scan using idx_logs_timestamp", "plan:\n%s", joined)
	require.NotContains(t, joined, "Seq Scan", "plan:\n%s", joined)
	require.NotContains(t, joined, "Sort", "plan:\n%s", joined)

	edge, bounded, err := store.governanceSliceEdge(context.Background(), "logs", now.Add(-50*time.Minute), 20000, limits)
	require.NoError(t, err)
	require.True(t, bounded)
	var below int64
	require.NoError(t, store.db.Raw("SELECT COUNT(*) FROM logs WHERE timestamp >= ? AND timestamp < ?", now.Add(-50*time.Minute), edge).Row().Scan(&below))
	require.Equal(t, int64(20000), below, "the slice before the edge holds exactly the budget when no rows share a timestamp")
}
