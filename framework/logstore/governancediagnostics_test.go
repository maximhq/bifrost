package logstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// governanceDiagnosticsStores returns the stores the diagnostics queries are checked on: SQLite always, and
// PostgreSQL only when GOVDIAG_TEST_PG_DSN names a database the test may wipe. It never falls back to the
// shared test database other suites use.
func governanceDiagnosticsStores(t *testing.T) map[string]*RDBLogStore {
	t.Helper()
	stores := map[string]*RDBLogStore{"sqlite": newUsageSQLiteStore(t)}
	dsn := os.Getenv("GOVDIAG_TEST_PG_DSN")
	if dsn == "" {
		return stores
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	for _, table := range []string{"mcp_tool_logs", "relay_logs", "agent_logs", "async_jobs", "webhook_deliveries", "logs"} {
		require.NoError(t, db.Exec("DROP TABLE IF EXISTS "+table+" CASCADE").Error)
	}
	require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("DELETE FROM migrations").Error)
	require.NoError(t, triggerMigrations(context.Background(), db, testLogger{}))
	buildUsageIndexes(t, db)
	stores["postgres"] = &RDBLogStore{db: db, logger: testLogger{}}
	return stores
}

// governanceDiagRows writes rows for the diagnostics tests.
type governanceDiagRows struct {
	t     *testing.T
	store *RDBLogStore
}

// log writes an inference row naming budgets and rate limits, charged by node for user and key.
func (g governanceDiagRows) log(id string, when time.Time, status, node, user, key string, cost float64, tokens int, budgets, limits []string, skipRequests, skipTokens bool) {
	g.t.Helper()
	entry := &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: status,
		Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: budgets, RateLimitIDsParsed: limits,
		GovernanceSkipRequests: skipRequests, GovernanceSkipTokens: skipTokens,
	}
	if node != "" {
		entry.ClusterNodeID = &node
	}
	if user != "" {
		entry.UserID = &user
	}
	if key != "" {
		entry.VirtualKeyID = &key
	}
	require.NoError(g.t, g.store.Create(context.Background(), entry))
}

// governanceRows reads the stripped rows the way the dump does, through emit, and returns them in order.
func governanceRows(ctx context.Context, reader GovernanceDiagnosticsReader, root GovernanceLogRoot, budgetIDs, rateLimitIDs []string, since time.Time, limit int, limits GovernanceQueryLimits) ([]GovernanceUsageRow, bool, error) {
	var rows []GovernanceUsageRow
	truncated, err := reader.GovernanceUsageRows(ctx, root, budgetIDs, rateLimitIDs, false, since, limit, limits, func(row GovernanceUsageRow) error {
		rows = append(rows, row)
		return nil
	})
	return rows, truncated, err
}

// checkGovernanceIDMatch writes rows naming ids that JSON escapes, that hold LIKE wildcards, and that differ only in
// case or contain another one in quotes, and checks that a read by one of them finds its own row and no other. Every
// second row names its id after another one. log writes a row to store.
func checkGovernanceIDMatch(t *testing.T, store GovernanceDiagnosticsReader, log func(id string, when time.Time, status, node, user, key string, cost float64, tokens int, budgets, limits []string, skipRequests, skipTokens bool)) {
	t.Helper()
	ctx := context.Background()
	since := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 1000}
	ids := []string{`a"b\c`, `a%_b`, "aXXb", "case", "CASE", "a<&>b", "b1", `x"b1`, `x,"b1"`, `x","b1`, `x["b1"]`}
	for i, id := range ids {
		named := []string{id}
		if i%2 == 1 {
			named = []string{"first", id}
		}
		log(fmt.Sprintf("row%d", i), since.Add(time.Duration(i+1)*time.Minute), "success", "n1", "u1", "vk1", 1, 10, named, named, false, false)
	}
	for i, id := range ids {
		groups, failures := store.GovernanceCounterUsage(ctx, []UsageCounter{{Kind: UsageBudget, ID: id, Since: since}}, limits)
		require.Empty(t, failures, id)
		require.Equal(t, map[string]float64{"budget:" + id: 1}, governanceSums(groups), id)
		for _, match := range [][2][]string{{{id}, nil}, {nil, {id}}} {
			rows, _, err := governanceRows(ctx, store, GovernanceLogRoot{UserID: "u1"}, match[0], match[1], since, 10, limits)
			require.NoError(t, err, id)
			require.Len(t, rows, 1, id)
			require.Equal(t, fmt.Sprintf("row%d", i), rows[0].ID, id)
		}
	}
}

// TestGovernanceIDMatch runs checkGovernanceIDMatch on SQLite and PostgreSQL.
func TestGovernanceIDMatch(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) { checkGovernanceIDMatch(t, store, governanceDiagRows{t: t, store: store}.log) })
	}
}

// TestGovernanceUsageRowsUncharged checks that the root's rows naming no budget and no rate limit are kept only when
// asked for, next to the matching ones, that a row naming only another counter stays out, and that they are read
// even when the root has no counter at all.
func TestGovernanceUsageRowsUncharged(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
			limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 1000}
			g := governanceDiagRows{t: t, store: store}
			g.log("charged", base.Add(time.Minute), "success", "n1", "u1", "vk1", 1, 10, []string{"b1"}, nil, false, false)
			g.log("free", base.Add(2*time.Minute), "success", "n1", "u1", "vk1", 1, 10, nil, nil, false, false)
			g.log("other", base.Add(3*time.Minute), "success", "n1", "u1", "vk1", 1, 10, nil, []string{"r9"}, false, false)
			g.log("notmine", base.Add(4*time.Minute), "success", "n1", "u2", "vk2", 1, 10, nil, nil, false, false)

			for _, test := range []struct {
				budgets   []string
				uncharged bool
				since     time.Time
				want      []string
			}{
				{[]string{"b1"}, false, base, []string{"charged"}},
				{[]string{"b1"}, true, base, []string{"free", "charged"}},
				{nil, true, time.Time{}, []string{"free"}},
				{nil, false, base, nil},
			} {
				var got []string
				_, err := store.GovernanceUsageRows(ctx, GovernanceLogRoot{UserID: "u1"}, test.budgets, nil, test.uncharged, test.since, 10, limits, func(row GovernanceUsageRow) error {
					got = append(got, row.ID)
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, test.want, got)
			}
		})
	}
}

// TestGovernanceCounterUsageMatchesUsageTotals checks the parity the dump depends on: for every counter and
// window, the database-reduced totals summed over their splits equal what UsageTotals counts from the same
// rows. The rows cover every rule: failed rows that still cost, processing rows, both markers, tool calls,
// relay calls and jobs, a row naming a counter twice, rows outside the window, and rows of other counters.
func TestGovernanceCounterUsageMatchesUsageTotals(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			since := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
			lateSince := since.Add(36 * time.Hour)
			g := governanceDiagRows{t: t, store: store}
			u := usageRows{t: t, store: store}

			g.log("old", since.Add(-time.Hour), "success", "n1", "u1", "vk1", 5, 500, []string{"b1"}, []string{"r1"}, false, false)
			g.log("a", since.Add(time.Hour), "success", "n1", "u1", "vk1", 1.25, 100, []string{"b1", "b2"}, []string{"r1"}, false, false)
			g.log("b", since.Add(2*time.Hour), "error", "n2", "u1", "vk1", 0.5, 40, []string{"b1"}, []string{"r1"}, false, false)
			g.log("c", since.Add(3*time.Hour), "processing", "n2", "u1", "vk1", 9, 900, []string{"b1"}, []string{"r1"}, false, false)
			g.log("d", since.Add(40*time.Hour), "success", "n1", "u2", "vk2", 2, 200, []string{"b1", "b1"}, []string{"r1", "r2"}, true, false)
			g.log("e", since.Add(41*time.Hour), "success", "n3", "u1", "", 3, 300, []string{"b2"}, []string{"r1"}, false, true)
			g.log("f", since.Add(42*time.Hour), "success", "n3", "u3", "", 7, 700, []string{"zz"}, []string{"zz"}, false, false)
			g.log("g", since.Add(43*time.Hour), "success", "n3", "u3", "", 0, 400, nil, []string{"r1"}, false, false)
			require.NoError(t, store.db.Exec("UPDATE logs SET cache_debug = ? WHERE id = ?", `{"cache_hit":true}`, "g").Error)
			u.mcp("m1", since.Add(4*time.Hour), "success", 0.75)
			u.mcp("m2", since.Add(5*time.Hour), "error", 0)
			u.relay("rl1", since.Add(6*time.Hour), "call", "error", 0.2)
			u.relay("rl2", since.Add(7*time.Hour), "job", "success", 0.3)

			counters := []UsageCounter{
				{Kind: UsageBudget, ID: "b1", Since: since},
				{Kind: UsageBudget, ID: "b2", Since: lateSince},
				{Kind: UsageRateLimitTokens, ID: "r1", Since: since},
				{Kind: UsageRateLimitRequests, ID: "r1", Since: lateSince},
				{Kind: UsageRateLimitTokens, ID: "r2", Since: since},
				{Kind: UsageRateLimitRequests, ID: "r2", Since: since},
			}

			groups, failures := store.GovernanceCounterUsage(ctx, counters, GovernanceQueryLimits{PerQuery: 10 * time.Second})
			require.Empty(t, failures)
			sums := map[string]float64{}
			for _, group := range groups {
				key := group.Kind + ":" + group.CounterID
				sums[key] += group.Cost + float64(group.Tokens) + float64(group.Requests)
			}

			totals := NewUsageTotals(store, counters)
			_, err := totals.CatchUp(ctx)
			require.NoError(t, err)
			for _, counter := range counters {
				want, _, ok := totals.Value(counter.Kind, counter.ID)
				require.True(t, ok)
				key := GovernanceUsageKindName(counter.Kind) + ":" + counter.ID
				require.InDelta(t, want, sums[key], 1e-9, key)
			}
			// The values themselves, so the parity check cannot pass on two equally wrong answers.
			require.InDelta(t, 1.25+0.5+2+0.75+0.2+0.3, sums["budget:b1"], 1e-9)
			require.InDelta(t, 3.0, sums["budget:b2"], 1e-9)
			// e is marked skip_tokens and g was answered by the gateway cache, so they add none.
			require.InDelta(t, 100+40+200.0, sums["rate_limit_tokens:r1"], 1e-9)
			// Window from lateSince: d skips requests, e and g count one each, and no tool or relay row is that late.
			require.InDelta(t, 2.0, sums["rate_limit_requests:r1"], 1e-9)

			// The split by node keeps each node's share apart.
			var n2 float64
			for _, group := range groups {
				if group.Kind == "budget" && group.CounterID == "b1" && group.NodeID == "n2" {
					n2 += group.Cost
					require.Equal(t, "2026-03-10", group.Day)
				}
			}
			require.InDelta(t, 0.5, n2, 1e-9)
		})
	}
}

// TestGovernanceCounterUsageReportsFailedQueries: a query that fails is returned with the counters it was for,
// and the call does not stop at it.
func TestGovernanceCounterUsageReportsFailedQueries(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			counters := []UsageCounter{{Kind: UsageBudget, ID: "b1"}, {Kind: UsageRateLimitRequests, ID: "r1", Since: time.Now()}}
			groups, failures := store.GovernanceCounterUsage(ctx, counters, GovernanceQueryLimits{PerQuery: time.Second})
			require.Empty(t, groups)
			// Every table was tried for both windows: three for the budget, three for the requests window.
			require.Len(t, failures, 6)
			require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
			require.Equal(t, "rate_limit_requests", failures[5].Kind)
			// The cause keeps the error the text was written from: a cancelled query, not a skip.
			for _, failure := range failures {
				require.ErrorIs(t, failure.Cause, context.Canceled)
				require.NotErrorIs(t, failure.Cause, ErrGovernanceQuerySkipped)
				require.Equal(t, failure.Err, failure.Cause.Error())
			}
		})
	}
}

// TestGovernanceRootUsageAndRows checks the root totals find every id the root's rows name, including ids no
// counter set would list, and that the stripped rows come newest first and stop at the cap.
func TestGovernanceRootUsageAndRows(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
			g := governanceDiagRows{t: t, store: store}
			limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
			g.log("x1", base, "success", "n1", "u1", "vk1", 1, 10, []string{"b1"}, []string{"r1"}, false, false)
			g.log("x2", base.Add(time.Minute), "success", "n2", "u1", "vk9", 2, 20, []string{"ghost"}, nil, false, false)
			g.log("x3", base.Add(2*time.Minute), "success", "n2", "u2", "vk1", 4, 40, []string{"b1"}, nil, false, false)

			groups, truncated, err := store.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 100, limits)
			require.NoError(t, err)
			require.False(t, truncated)
			seen := map[string]float64{}
			for _, group := range groups {
				seen[group.Kind+":"+group.CounterID] += group.Cost
			}
			require.Equal(t, map[string]float64{"budget:b1": 1, "budget:ghost": 2, "rate_limit:r1": 1}, seen)

			groups, _, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, nil, 100, limits)
			require.NoError(t, err)
			require.NotEmpty(t, groups)

			// Limited to the set's counters, the other ids the rows name drop out.
			groups, _, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, []string{"b1"}, 100, limits)
			require.NoError(t, err)
			seen = map[string]float64{}
			for _, group := range groups {
				seen[group.Kind+":"+group.CounterID] += group.Cost
			}
			require.Equal(t, map[string]float64{"budget:b1": 5}, seen)

			// More ids than one query matches: b1 sits in the second chunk and still counts, and the chunks'
			// groups are merged newest first, so a cut keeps x3's group, not the first chunk's ghost group.
			many := []string{"ghost"}
			for i := range GovernanceDiagnosticsMaxLikeIDs + 20 {
				many = append(many, fmt.Sprintf("pad%d", i))
			}
			many = append(many, "b1")
			groups, truncated, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, many, 100, limits)
			require.NoError(t, err)
			require.False(t, truncated)
			seen = map[string]float64{}
			for _, group := range groups {
				seen[group.Kind+":"+group.CounterID] += group.Cost
			}
			require.Equal(t, map[string]float64{"budget:b1": 5, "budget:ghost": 2}, seen)
			groups, truncated, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, many, 1, limits)
			require.NoError(t, err)
			require.True(t, truncated)
			require.Len(t, groups, 1)
			require.Equal(t, "b1", groups[0].CounterID)
			require.Equal(t, "n2", groups[0].NodeID)

			// An ID given twice counts once.
			groups, _, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, []string{"b1", "b1"}, 100, limits)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.InDelta(t, 1, groups[0].Cost, 1e-9)

			// The cut is over every table and kind together: u1's newest group is x2's ghost budget, and x1's
			// budget and rate limit groups go.
			groups, truncated, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 1, limits)
			require.NoError(t, err)
			require.True(t, truncated)
			require.Len(t, groups, 1)
			require.Equal(t, "ghost", groups[0].CounterID)

			rows, truncated, err := governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, base, 1, limits)
			require.NoError(t, err)
			require.True(t, truncated)
			require.Len(t, rows, 1)
			require.Equal(t, "x3", rows[0].ID)
			require.Equal(t, "n2", rows[0].NodeID)
			require.Equal(t, "u2", rows[0].UserID)

			rows, truncated, err = governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, base, 10, limits)
			require.NoError(t, err)
			require.False(t, truncated)
			require.Len(t, rows, 2)
			require.True(t, rows[0].Timestamp.After(rows[1].Timestamp))

			// Filtered by the root, another user's rows charging the same counter drop out.
			rows, _, err = governanceRows(ctx, store, GovernanceLogRoot{UserID: "u1"}, []string{"b1"}, nil, base, 10, limits)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "x1", rows[0].ID)

			// The walk looks at the root's newest MaxRows rows only: x3 and x2. x3 matches; x1 names b1 too but is
			// not looked at, and the error says where the walk stopped.
			walk := limits
			walk.MaxRows = 2
			rows, truncated, err = governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, base, 10, walk)
			require.ErrorIs(t, err, ErrGovernanceRowsCapped)
			require.Contains(t, err.Error(), "logs rows: capped: looked at the newest 2 rows of every caller (no index of the table has the root's column with the timestamp) since "+base.Format(time.RFC3339)+" only")
			require.Contains(t, err.Error(), "the walk stopped before a row from "+base.Format(time.RFC3339Nano))
			require.False(t, truncated)
			require.Len(t, rows, 1)
			require.Equal(t, "x3", rows[0].ID)

			// A budget of exactly the rows there are reads them all, and nothing is reported.
			walk.MaxRows = 3
			rows, _, err = governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, base, 10, walk)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			walk.MaxRows = 2

			// More ids than one query matches: the ones past the cap are not matched, and the error says so.
			ids := make([]string, GovernanceDiagnosticsMaxLikeIDs, GovernanceDiagnosticsMaxLikeIDs+1)
			for i := range ids {
				ids[i] = fmt.Sprintf("pad%d", i)
			}
			for _, lists := range [][2][]string{{append(ids, "b1"), nil}, {nil, append(ids, "b1")}} {
				rows, _, err = governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai"}, lists[0], lists[1], base, 10, limits)
				require.ErrorIs(t, err, ErrGovernanceRowsCapped)
				require.Contains(t, err.Error(), "matched the first 200 of 201")
				require.Empty(t, rows)
			}

			// An error from emit stops the read and comes back.
			stop := errors.New("room ran out")
			emitted := 0
			_, err = store.GovernanceUsageRows(ctx, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, false, base, 10, limits, func(GovernanceUsageRow) error {
				emitted++
				return stop
			})
			require.ErrorIs(t, err, stop)
			require.Equal(t, 1, emitted)

			// A user root walks its own rows: of u1's x2 and x1, the walk of one row stops at x2.
			one := limits
			one.MaxRows = 1
			_, _, err = governanceRows(ctx, store, GovernanceLogRoot{UserID: "u1"}, []string{"b1"}, nil, base, 10, one)
			require.ErrorIs(t, err, ErrGovernanceRowsCapped)
			require.Contains(t, err.Error(), "looked at the root's newest 1 rows since")

			// A model root walks every caller's rows: a newer row of another model takes a place in the walk and,
			// though it names b1, is not the root's.
			mini := 9.0
			require.NoError(t, store.Create(ctx, &Log{ID: "y1", Timestamp: base.Add(3 * time.Minute), Object: "chat.completion", Provider: "openai", Model: "gpt-4o-mini",
				Status: "success", Cost: &mini, BudgetIDsParsed: []string{"b1"}}))
			rows, _, err = governanceRows(ctx, store, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, []string{"b1"}, nil, base, 10, walk)
			require.ErrorIs(t, err, ErrGovernanceRowsCapped)
			require.Contains(t, err.Error(), "the walk stopped before a row from "+base.Add(time.Minute).Format(time.RFC3339Nano))
			require.Len(t, rows, 1)
			require.Equal(t, "x3", rows[0].ID)

			// On PostgreSQL the root totals count the root's rows up to one past the budget and skip over it: u1
			// has two rows.
			if name == "postgres" {
				_, _, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 100, one)
				require.ErrorIs(t, err, ErrGovernanceQuerySkipped)
				require.Contains(t, err.Error(), "the root has more than 1 rows in logs")
				two := limits
				two.MaxRows = 2
				_, _, err = store.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 100, two)
				require.NoError(t, err)
			}
		})
	}
}

// TestGovernanceRootUsageOrdersByTimeAcrossOffsets checks that the group cut keeps the newest group when rows were
// written with different UTC offsets: 23:00 at +09:00 is 14:00 UTC, older than 15:00 UTC, though its text sorts
// after it on SQLite.
func TestGovernanceRootUsageOrdersByTimeAcrossOffsets(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			g := governanceDiagRows{t: t, store: store}
			g.log("older", time.Date(2026, 4, 1, 23, 0, 0, 0, time.FixedZone("", 9*3600)), "success", "n1", "u1", "vk1", 1, 10, []string{"older"}, nil, false, false)
			g.log("newer", time.Date(2026, 4, 1, 15, 0, 0, 0, time.UTC), "success", "n1", "u1", "vk1", 1, 10, []string{"newer"}, nil, false, false)
			groups, truncated, err := store.GovernanceRootUsage(context.Background(), GovernanceLogRoot{UserID: "u1"}, nil, 1, GovernanceQueryLimits{PerQuery: 10 * time.Second})
			require.NoError(t, err)
			require.True(t, truncated)
			require.Len(t, groups, 1)
			require.Equal(t, "newer", groups[0].CounterID)
		})
	}
}

// TestGovernanceCounterUsageWindowStartsInsideAMillisecond: a window that starts half a millisecond after a row leaves
// it out, and one that starts at a row between two milliseconds keeps it.
func TestGovernanceCounterUsageWindowStartsInsideAMillisecond(t *testing.T) {
	for name, store := range governanceDiagnosticsStores(t) {
		t.Run(name, func(t *testing.T) {
			base := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
			between := base.Add(time.Second + 300*time.Microsecond)
			g := governanceDiagRows{t: t, store: store}
			g.log("start", base, "success", "n1", "u1", "vk1", 1, 10, []string{"b1", "b2"}, nil, false, false)
			g.log("between", between, "success", "n1", "u1", "vk1", 2, 10, []string{"b1", "b2"}, nil, false, false)
			groups, failures := store.GovernanceCounterUsage(context.Background(), []UsageCounter{
				{Kind: UsageBudget, ID: "b1", Since: base.Add(500 * time.Microsecond)},
				{Kind: UsageBudget, ID: "b2", Since: between},
			}, GovernanceQueryLimits{PerQuery: 10 * time.Second})
			require.Empty(t, failures)
			require.Equal(t, map[string]float64{"budget:b1": 2, "budget:b2": 2}, governanceSums(groups))
		})
	}
}

// TestGovernanceCounterUsageSkipsWindowsBeforeTheInsertFloor: on PostgreSQL a window that starts at or
// before the timestamp of the row inserted MaxRows rows before the newest is skipped on that table, without trusting the
// planner's statistics, and the windows after it are still totalled exactly, also when more ids than one text
// match takes go through the id join.
func TestGovernanceCounterUsageSkipsWindowsBeforeTheInsertFloor(t *testing.T) {
	store, ok := governanceDiagnosticsStores(t)["postgres"]
	if !ok {
		t.Skip("GOVDIAG_TEST_PG_DSN is not set")
	}
	ctx := context.Background()
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	g := governanceDiagRows{t: t, store: store}
	// Written oldest first, so inc_number follows the timestamps: r0 .. r9, a minute apart.
	for i := range 10 {
		g.log(fmt.Sprintf("r%d", i), base.Add(time.Duration(i)*time.Minute), "success", "n1", "u1", "vk1", 1, 10, []string{"b1", "b2"}, nil, false, false)
	}
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 4}
	// The floor is r5's timestamp: r5 is 4 rows before r9, the newest.
	counters := []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: base.Add(2 * time.Minute)},
		{Kind: UsageBudget, ID: "b2", Since: base.Add(6 * time.Minute)},
	}
	groups, failures := store.GovernanceCounterUsage(ctx, counters, limits)
	require.Len(t, failures, 1)
	require.Equal(t, "logs", failures[0].Table)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.True(t, failures[0].Skipped)
	require.ErrorIs(t, failures[0].Cause, ErrGovernanceQuerySkipped)
	require.Contains(t, failures[0].Err, "before "+base.Add(5*time.Minute).Format(time.RFC3339Nano)+", the timestamp of the row 4 rows before the newest of logs")
	require.Equal(t, map[string]float64{"budget:b2": 4}, governanceSums(groups))

	// A window starting at the floor itself holds r5 too, five rows, so it is over; one starting right after is not.
	groups, failures = store.GovernanceCounterUsage(ctx, []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: base.Add(5 * time.Minute)},
		{Kind: UsageBudget, ID: "b2", Since: base.Add(5*time.Minute + time.Millisecond)},
	}, limits)
	require.Len(t, failures, 1)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.True(t, failures[0].Skipped)
	require.Equal(t, map[string]float64{"budget:b2": 4}, governanceSums(groups))

	// More ids than one text match takes: every counter goes through the id join, and the totals are the same.
	many := slices.Clone(counters)
	for i := range GovernanceDiagnosticsMaxLikeIDs + 50 {
		many = append(many, UsageCounter{Kind: UsageBudget, ID: fmt.Sprintf("pad%03d", i), Since: base.Add(7 * time.Minute)})
	}
	groups, failures = store.GovernanceCounterUsage(ctx, many, limits)
	require.Len(t, failures, 1)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.Equal(t, map[string]float64{"budget:b2": 4}, governanceSums(groups))

	// Without the budget nothing is skipped, and the join's per-counter window starts still hold.
	groups, failures = store.GovernanceCounterUsage(ctx, many, GovernanceQueryLimits{PerQuery: 10 * time.Second})
	require.Empty(t, failures)
	require.Equal(t, map[string]float64{"budget:b1": 8, "budget:b2": 4}, governanceSums(groups))

	// Rows that share the floor's timestamp are all in a window that starts at it, so it is over the budget too.
	require.NoError(t, store.db.Exec("UPDATE logs SET timestamp = ? WHERE id IN ('r3', 'r4')", base.Add(5*time.Minute)).Error)
	groups, failures = store.GovernanceCounterUsage(ctx, []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: base.Add(5 * time.Minute)},
		{Kind: UsageBudget, ID: "b2", Since: base.Add(5*time.Minute + time.Millisecond)},
	}, limits)
	require.Len(t, failures, 1)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.Equal(t, map[string]float64{"budget:b2": 4}, governanceSums(groups))

	// Rows written before inc_number existed have none. The floor then comes from the timestamps, and is the same.
	require.NoError(t, store.db.Exec("UPDATE logs SET inc_number = NULL WHERE id <> 'r9'").Error)
	groups, failures = store.GovernanceCounterUsage(ctx, counters, limits)
	require.Len(t, failures, 1)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.Contains(t, failures[0].Err, "before "+base.Add(5*time.Minute).Format(time.RFC3339Nano))
	require.Equal(t, map[string]float64{"budget:b2": 4}, governanceSums(groups))
}

// TestGovernanceUsageRowsKeyWalkUsesKeyIndex pins the virtual key and user walks to their (key, timestamp)
// indexes on PostgreSQL when the statistics point the other way: vk-a holds over a third of the table, but all of it
// a month ago, and has five rows in the window, where vk-b's 20,000 recent rows are. Walked by idx_logs_timestamp
// with a key filter, the read looks at every row of the window to find vk-a's five. The raw part of a key's scope
// total has the same choice and is pinned the same way.
func TestGovernanceUsageRowsKeyWalkUsesKeyIndex(t *testing.T) {
	store, ok := governanceDiagnosticsStores(t)["postgres"]
	if !ok {
		t.Skip("GOVDIAG_TEST_PG_DSN is not set")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	// Rows go in by time, as the gateway writes them, and the old rows of vk-a and vk-c alternate, so the
	// timestamp index follows the table's pages and the key indexes do not. That, with vk-a's share of the table,
	// is what makes the planner prefer the timestamp index.
	insert := `INSERT INTO logs (id, timestamp, object_type, provider, model, status, created_at, virtual_key_id, user_id, budget_ids)
		SELECT ? || g, ?::timestamptz + g * ?::interval, 'chat.completion', 'openai', 'gpt-4o', 'success', ?::timestamptz,
			CASE WHEN g % 2 = 0 THEN 'vk-a' ELSE ? END, CASE WHEN g % 2 = 0 THEN 'u-a' ELSE ? END, '["b1"]'
		FROM generate_series(1, ?) AS g WHERE g % ? = 0`
	require.NoError(t, store.db.Exec(insert, "old-", now.Add(-30*24*time.Hour), "1 second", now, "vk-c", "u-c", 60000, 1).Error)
	require.NoError(t, store.db.Exec(strings.ReplaceAll(insert, "g % 2 = 0", "false"), "busy-", now.Add(-50*time.Minute), "0.14 seconds", now, "vk-b", "u-b", 20000, 1).Error)
	require.NoError(t, store.db.Exec(insert, "new-", now.Add(-time.Minute), "1 second", now, "", "", 10, 2).Error)
	// Relay rows of another caller, after one of vk-a and u-a.
	require.NoError(t, store.db.Exec(`INSERT INTO relay_logs (id, request_id, timestamp, relay_name, kind, status, created_at, virtual_key_id, user_id, budget_ids)
		SELECT 'relay-' || g, 'relay-' || g, ?::timestamptz + g * interval '1 second', 'docs', 'call', 'success', ?::timestamptz,
			CASE WHEN g = 1 THEN 'vk-a' WHEN g % 2 = 0 THEN 'vk-z' END, CASE WHEN g = 1 THEN 'u-a' WHEN g % 2 = 0 THEN 'u-z' END, '["b1"]'
		FROM generate_series(1, 2000) AS g`, now.Add(-50*time.Minute), now).Error)
	require.NoError(t, store.db.Exec("ANALYZE logs, relay_logs").Error)

	var walk string
	var walkArgs []any
	require.NoError(t, store.db.Callback().Row().After("gorm:row").Register("govdiag:capture", func(tx *gorm.DB) {
		if sql := tx.Statement.SQL.String(); strings.Contains(sql, "scan_rank") {
			walk, walkArgs = sql, slices.Clone(tx.Statement.Vars)
		}
	}))
	t.Cleanup(func() { _ = store.db.Callback().Row().Remove("govdiag:capture") })

	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
	for _, c := range []struct {
		root  GovernanceLogRoot
		index string
	}{
		{GovernanceLogRoot{VirtualKeyID: "vk-a"}, "idx_logs_vk_ts"},
		{GovernanceLogRoot{UserID: "u-a"}, "idx_logs_user_ts"},
	} {
		rows, truncated, err := governanceRows(ctx, store, c.root, []string{"b1"}, nil, now.Add(-time.Hour), 100, limits)
		require.NoError(t, err)
		require.False(t, truncated)
		require.Len(t, rows, 6)
		require.Equal(t, "new-10", rows[0].ID)
		require.Equal(t, "relay-1", rows[5].ID)
		require.Equal(t, c.root.UserID, rows[5].UserID[:len(c.root.UserID)])
		// relay_logs has no index of the key with the timestamp, so its walk is by time and stops at the budget.
		tight := limits
		tight.MaxRows = 1000
		rows, _, err = governanceRows(ctx, store, c.root, []string{"b1"}, nil, now.Add(-time.Hour), 100, tight)
		require.ErrorIs(t, err, ErrGovernanceRowsCapped)
		require.Contains(t, err.Error(), "relay_logs rows: capped: looked at the newest 1000 rows of every caller")
		require.NotContains(t, err.Error(), "mcp_tool_logs")
		require.Len(t, rows, 5, "relay-1 is older than the walk's stop")

		var plan []string
		require.NoError(t, store.db.Transaction(func(tx *gorm.DB) error {
			for _, setting := range []string{"SET LOCAL jit = off", "SET LOCAL enable_sort = off"} {
				if err := tx.Exec(setting).Error; err != nil {
					return err
				}
			}
			return tx.Raw("EXPLAIN "+walk, walkArgs...).Scan(&plan).Error
		}))
		joined := strings.Join(plan, "\n")
		require.Contains(t, joined, "idx_relay_logs_timestamp", "plan:\n%s", joined)
		require.Contains(t, joined, c.index, "plan:\n%s", joined)
		require.NotContains(t, joined, "idx_logs_timestamp", "plan:\n%s", joined)

		// The raw part of the key's scope total, over the same hour, and the count before it.
		sqls := &governanceSQLLog{Interface: logger.Default.LogMode(logger.Silent)}
		traced := &RDBLogStore{db: store.db.Session(&gorm.Session{Logger: sqls}), logger: testLogger{}}
		record, notRead := traced.governanceScopeRawScan(ctx, GovernanceScopePart{Source: "logs", From: now.Add(-time.Hour)},
			GovernanceLogScope{UserID: c.root.UserID, VirtualKeyID: c.root.VirtualKeyID}, limits)
		require.Empty(t, notRead)
		require.Equal(t, int64(5), record.RowCount)
		read := 0
		for _, statement := range sqls.sqls {
			if !strings.Contains(statement, "FROM logs") {
				continue
			}
			read++
			plan = nil
			require.NoError(t, store.governanceRead(ctx, limits, func(db *gorm.DB) error {
				return db.Raw("EXPLAIN " + statement).Scan(&plan).Error
			}))
			joined := strings.Join(plan, "\n")
			require.Contains(t, joined, c.index, "plan:\n%s", joined)
			require.NotContains(t, joined, "idx_logs_timestamp", "plan:\n%s", joined)
		}
		require.Equal(t, 2, read, "the count and the read: %v", sqls.sqls)
	}
}

// chGovernanceRows writes rows for the ClickHouse diagnostics tests through the ClickHouse store's own writers.
type chGovernanceRows struct {
	t  *testing.T
	ch *ClickHouseLogStore
}

// entry builds an inference row naming budgets and rate limits, charged by node for user and key, with request
// and response content the stripped rows must never carry.
func (c chGovernanceRows) entry(id string, when time.Time, status, node, user, key string, cost float64, tokens int, budgets, limits []string, skipRequests, skipTokens bool) *Log {
	entry := &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: status,
		Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: budgets, RateLimitIDsParsed: limits,
		GovernanceSkipRequests: skipRequests, GovernanceSkipTokens: skipTokens, CreatedAt: when,
		ContentSummary: "PAYLOAD-SUMMARY", RawRequest: "PAYLOAD-REQUEST", RawResponse: "PAYLOAD-RESPONSE",
		MetadataParsed: map[string]any{"note": "PAYLOAD-METADATA"},
	}
	if node != "" {
		entry.ClusterNodeID = &node
	}
	if user != "" {
		entry.UserID = &user
	}
	if key != "" {
		entry.VirtualKeyID = &key
		name := "PAYLOAD-KEY-NAME"
		entry.VirtualKeyName = &name
	}
	return entry
}

// log writes one inference row (see entry).
func (c chGovernanceRows) log(id string, when time.Time, status, node, user, key string, cost float64, tokens int, budgets, limits []string, skipRequests, skipTokens bool) {
	c.t.Helper()
	require.NoError(c.t, c.ch.CreateIfNotExists(context.Background(), c.entry(id, when, status, node, user, key, cost, tokens, budgets, limits, skipRequests, skipTokens)))
}

// mcp writes a tool call row naming b1 and r1.
func (c chGovernanceRows) mcp(id string, when time.Time, status string, cost float64) {
	c.t.Helper()
	budgets, limits := `["b1"]`, `["r1"]`
	require.NoError(c.t, c.ch.BatchCreateMCPToolLogsIfNotExists(context.Background(), []*MCPToolLog{{
		ID: id, Timestamp: when, ToolName: "t", ServerLabel: "s", Status: status, Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits, CreatedAt: when,
	}}))
}

// relay writes a relay row of the given kind naming b1 and r1.
func (c chGovernanceRows) relay(id string, when time.Time, kind, status string, cost float64) {
	c.t.Helper()
	budgets, limits := `["b1"]`, `["r1"]`
	_, err := c.ch.BatchCreateRelayLogsIfNotExists(context.Background(), []*RelayLog{{
		ID: id, RequestID: id, Timestamp: when, RelayName: "docs", Kind: kind, Status: status, Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits,
	}})
	require.NoError(c.t, err)
}

// setupClickHouseGovernanceStore is trySetupClickHouseStore with relay_logs emptied too, since the diagnostics
// read it.
func setupClickHouseGovernanceStore(t *testing.T) (*ClickHouseLogStore, chGovernanceRows) {
	t.Helper()
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	return ch, chGovernanceRows{t: t, ch: ch}
}

// governanceSums adds up groups per window kind and counter.
func governanceSums(groups []GovernanceUsageGroup) map[string]float64 {
	sums := map[string]float64{}
	for _, group := range groups {
		sums[group.Kind+":"+group.CounterID] += group.Cost + float64(group.Tokens) + float64(group.Requests)
	}
	return sums
}

// TestClickHouseGovernanceCounterUsage checks on ClickHouse the parity the dump depends on: the counter totals,
// summed over their splits, equal what UsageTotals counts from the same rows and the sums written out by hand,
// with the row budget's count on. Over the budget a counter is reported as skipped on that table, not totalled
// as zero, and a count that fails is reported with its counters.
func TestClickHouseGovernanceCounterUsage(t *testing.T) {
	ch, c := setupClickHouseGovernanceStore(t)
	ctx := context.Background()
	// A UTC midnight, so the n2 rows below fall on since's day.
	since := time.Now().UTC().Add(-72 * time.Hour).Truncate(24 * time.Hour)
	lateSince := since.Add(36 * time.Hour)

	c.log("old", since.Add(-time.Hour), "success", "n1", "u1", "vk1", 5, 500, []string{"b1"}, []string{"r1"}, false, false)
	c.log("a", since.Add(time.Hour), "success", "n1", "u1", "vk1", 1.25, 100, []string{"b1", "b2"}, []string{"r1"}, false, false)
	c.log("b", since.Add(2*time.Hour), "error", "n2", "u1", "vk1", 0.5, 40, []string{"b1"}, []string{"r1"}, false, false)
	c.log("c", since.Add(3*time.Hour), "processing", "n2", "u1", "vk1", 9, 900, []string{"b1"}, []string{"r1"}, false, false)
	c.log("d", since.Add(40*time.Hour), "success", "n1", "u2", "vk2", 2, 200, []string{"b1", "b1"}, []string{"r1", "r2"}, true, false)
	c.log("e", since.Add(41*time.Hour), "success", "n3", "u1", "", 3, 300, []string{"b2"}, []string{"r1"}, false, true)
	c.log("f", since.Add(42*time.Hour), "success", "n3", "u3", "", 7, 700, []string{"zz"}, []string{"zz"}, false, false)
	c.mcp("m1", since.Add(4*time.Hour), "success", 0.75)
	c.mcp("m2", since.Add(5*time.Hour), "error", 0)
	c.relay("rl1", since.Add(6*time.Hour), "call", "error", 0.2)
	c.relay("rl2", since.Add(7*time.Hour), "job", "success", 0.3)

	counters := []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: since},
		{Kind: UsageBudget, ID: "b2", Since: lateSince},
		{Kind: UsageRateLimitTokens, ID: "r1", Since: since},
		{Kind: UsageRateLimitRequests, ID: "r1", Since: lateSince},
		{Kind: UsageRateLimitTokens, ID: "r2", Since: since},
		{Kind: UsageRateLimitRequests, ID: "r2", Since: since},
	}
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
	groups, failures := ch.GovernanceCounterUsage(ctx, counters, limits)
	require.Empty(t, failures)
	sums := governanceSums(groups)

	totals := NewUsageTotals(ch, counters)
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	for _, counter := range counters {
		want, _, ok := totals.Value(counter.Kind, counter.ID)
		require.True(t, ok)
		key := GovernanceUsageKindName(counter.Kind) + ":" + counter.ID
		require.InDelta(t, want, sums[key], 1e-9, key)
	}
	require.InDelta(t, 1.25+0.5+2+0.75+0.2+0.3, sums["budget:b1"], 1e-9)
	require.InDelta(t, 3.0, sums["budget:b2"], 1e-9)
	require.InDelta(t, 100+40+200.0, sums["rate_limit_tokens:r1"], 1e-9)
	require.InDelta(t, 1.0, sums["rate_limit_requests:r1"], 1e-9)
	var n2 float64
	for _, group := range groups {
		if group.Kind == "budget" && group.CounterID == "b1" && group.NodeID == "n2" {
			n2 += group.Cost
			require.Equal(t, since.Format("2006-01-02"), group.Day)
		}
	}
	require.InDelta(t, 0.5, n2, 1e-9)

	// The logs window from since holds 6 rows, from lateSince 3. With a budget of 4 the windows from since are
	// skipped on logs and reported by counter; the late ones are still totalled. The other tables hold fewer
	// rows, so they are read.
	tight := limits
	tight.MaxRows = 4
	groups, failures = ch.GovernanceCounterUsage(ctx, counters, tight)
	skipped := map[string]bool{}
	for _, failure := range failures {
		require.True(t, failure.Skipped, failure.Err)
		require.ErrorIs(t, failure.Cause, ErrGovernanceQuerySkipped)
		require.Equal(t, failure.Err, failure.Cause.Error())
		require.Equal(t, "logs", failure.Table)
		require.Contains(t, failure.Err, "window too large (est 6 rows)")
		require.Len(t, failure.CounterIDs, 1)
		skipped[failure.Kind+":"+failure.CounterIDs[0]] = true
	}
	require.Equal(t, map[string]bool{"budget:b1": true, "rate_limit_tokens:r1": true, "rate_limit_tokens:r2": true, "rate_limit_requests:r2": true}, skipped)
	for _, group := range groups {
		require.False(t, group.Table == "logs" && skipped[group.Kind+":"+group.CounterID], "a skipped window has no logs groups: %+v", group)
	}
	sums = governanceSums(groups)
	require.InDelta(t, 3.0, sums["budget:b2"], 1e-9)
	require.InDelta(t, 0.75+0.2+0.3, sums["budget:b1"], 1e-9, "b1 keeps its tool and relay rows")

	// A count that fails is a failure naming the chunk, never a zero: every table for both windows.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	groups, failures = ch.GovernanceCounterUsage(cancelled, []UsageCounter{{Kind: UsageBudget, ID: "b1"}, {Kind: UsageRateLimitRequests, ID: "r1", Since: since}}, limits)
	require.Empty(t, groups)
	require.Len(t, failures, 6)
	require.Equal(t, []string{"b1"}, failures[0].CounterIDs)
	require.Equal(t, "rate_limit_requests", failures[5].Kind)
}

// TestClickHouseGovernanceIDMatch runs checkGovernanceIDMatch on ClickHouse.
func TestClickHouseGovernanceIDMatch(t *testing.T) {
	ch, c := setupClickHouseGovernanceStore(t)
	checkGovernanceIDMatch(t, ch, c.log)
}

// TestClickHouseGovernanceRootUsageAndRows checks the root totals and the stripped rows on ClickHouse: the root
// totals find every id its rows name, the rows come newest first, stop at the limit, carry no request,
// response or metadata content and no names, and a root over the row budget is skipped rather than totalled.
func TestClickHouseGovernanceRootUsageAndRows(t *testing.T) {
	ch, c := setupClickHouseGovernanceStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 200000}
	c.log("x1", base, "success", "n1", "u1", "vk1", 1, 10, []string{"b1"}, []string{"r1"}, false, false)
	c.log("x2", base.Add(time.Minute), "success", "n2", "u1", "vk9", 2, 20, []string{"ghost"}, nil, false, false)
	c.log("x3", base.Add(2*time.Minute), "success", "n2", "u2", "vk1", 4, 40, []string{"b1"}, nil, false, false)

	groups, truncated, err := ch.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 100, limits)
	require.NoError(t, err)
	require.False(t, truncated)
	seen := map[string]float64{}
	for _, group := range groups {
		seen[group.Kind+":"+group.CounterID] += group.Cost
	}
	require.Equal(t, map[string]float64{"budget:b1": 1, "budget:ghost": 2, "rate_limit:r1": 1}, seen)

	groups, _, err = ch.GovernanceRootUsage(ctx, GovernanceLogRoot{Provider: "openai", Model: "gpt-4o"}, []string{"b1"}, 100, limits)
	require.NoError(t, err)
	seen = map[string]float64{}
	for _, group := range groups {
		seen[group.Kind+":"+group.CounterID] += group.Cost
	}
	require.Equal(t, map[string]float64{"budget:b1": 5}, seen)

	// u1 has 2 rows naming a budget; a budget of 1 skips the root's totals instead of returning a short total.
	tight := limits
	tight.MaxRows = 1
	groups, _, err = ch.GovernanceRootUsage(ctx, GovernanceLogRoot{UserID: "u1"}, nil, 100, tight)
	require.ErrorIs(t, err, ErrGovernanceQuerySkipped)
	require.Contains(t, err.Error(), "logs budget totals over the root's rows")
	require.Empty(t, groups)

	rows, truncated, err := governanceRows(ctx, ch, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, nil, base, 1, limits)
	require.NoError(t, err)
	require.True(t, truncated)
	require.Len(t, rows, 1)
	require.Equal(t, "x3", rows[0].ID)
	require.Equal(t, "n2", rows[0].NodeID)
	require.Equal(t, "u2", rows[0].UserID)
	require.NotNil(t, rows[0].IncNumber)

	rows, truncated, err = governanceRows(ctx, ch, GovernanceLogRoot{Provider: "openai"}, []string{"b1"}, []string{"r1"}, base, 10, limits)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, rows, 2)
	require.True(t, rows[0].Timestamp.After(rows[1].Timestamp))
	require.True(t, base.Equal(rows[1].Timestamp), rows[1].Timestamp)
	require.Equal(t, []string{"b1"}, rows[1].BudgetIDs)
	require.Equal(t, []string{"r1"}, rows[1].RateLimitIDs)
	require.InDelta(t, 1.0, rows[1].Cost, 1e-9)
	require.Equal(t, int64(10), rows[1].TotalTokens)
	require.True(t, rows[1].IsRequest)
	// The rows are stripped: none of the seeded content or names comes back.
	encoded, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "PAYLOAD")

	rows, _, err = governanceRows(ctx, ch, GovernanceLogRoot{UserID: "u1"}, []string{"b1"}, nil, base, 10, limits)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "x1", rows[0].ID)
}

// TestClickHouseGovernanceUsageRowsCapsTheWindow: when the root's rows since since are over the row budget on
// ClickHouse, only the newest of them are read, rows that share a timestamp included, and the call says where the read started instead of passing the
// short read off as complete.
func TestClickHouseGovernanceUsageRowsCapsTheWindow(t *testing.T) {
	ch, c := setupClickHouseGovernanceStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	entries := make([]*Log, 0, 10)
	for i := range 10 {
		budgets := []string{"other"}
		if i%2 == 0 {
			budgets = []string{"b1"}
		}
		entries = append(entries, c.entry(fmt.Sprintf("w%d", i), base.Add(time.Duration(i)*time.Minute), "success", "n1", "u1", "vk1", 1, 10, budgets, nil, false, false))
	}
	require.NoError(t, ch.BatchCreateIfNotExists(ctx, entries))

	// The window holds 10 of u1's rows; a budget of 4 reads only the 4 newest (w6..w9), of which w6 and w8
	// name b1.
	limits := GovernanceQueryLimits{PerQuery: 10 * time.Second, MaxRows: 4}
	rows, truncated, err := governanceRows(ctx, ch, GovernanceLogRoot{UserID: "u1"}, []string{"b1"}, nil, base, 100, limits)
	require.Error(t, err)
	require.Contains(t, err.Error(), "logs rows: capped: the root's rows since")
	require.ErrorIs(t, err, ErrGovernanceRowsCapped)
	require.Contains(t, err.Error(), "number 10, over the row budget of 4")
	require.Contains(t, err.Error(), base.Add(5*time.Minute+time.Millisecond).Format(time.RFC3339Nano))
	require.False(t, truncated)
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	require.Equal(t, []string{"w8", "w6"}, ids)

	// Within the budget the whole window is read and nothing is reported.
	limits.MaxRows = 10
	rows, _, err = governanceRows(ctx, ch, GovernanceLogRoot{UserID: "u1"}, []string{"b1"}, nil, base, 100, limits)
	require.NoError(t, err)
	require.Len(t, rows, 5)

	// Five of u2's rows share a timestamp and one is newer. A budget of 3 cuts inside the shared timestamp, so all
	// five are left out rather than read past the budget.
	entries = entries[:0]
	for i := range 6 {
		when := base
		if i == 5 {
			when = base.Add(time.Minute)
		}
		entries = append(entries, c.entry(fmt.Sprintf("t%d", i), when, "success", "n1", "u2", "vk1", 1, 10, []string{"b1"}, nil, false, false))
	}
	require.NoError(t, ch.BatchCreateIfNotExists(ctx, entries))
	limits.MaxRows = 3
	rows, _, err = governanceRows(ctx, ch, GovernanceLogRoot{UserID: "u2"}, []string{"b1"}, nil, base.Add(-time.Minute), 100, limits)
	require.ErrorIs(t, err, ErrGovernanceRowsCapped)
	require.Len(t, rows, 1)
	require.Equal(t, "t5", rows[0].ID)
}
