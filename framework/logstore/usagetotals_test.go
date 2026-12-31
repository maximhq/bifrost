package logstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newUsageSQLiteStore returns a SQLite store the usage reads accept, which they refuse outside tests. The
// store closes when the test ends, after the cleanups registered later, such as those joining a worker.
func newUsageSQLiteStore(t *testing.T) *RDBLogStore {
	t.Helper()
	AllowSQLiteUsageReads = true
	t.Cleanup(func() { AllowSQLiteUsageReads = false })
	store := newTestSQLiteStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// usageTestStores returns the stores the usage cursor runs on: SQLite always, and PostgreSQL when the test
// database is reachable.
func usageTestStores(t *testing.T) map[string]*RDBLogStore {
	t.Helper()
	stores := map[string]*RDBLogStore{"sqlite": newUsageSQLiteStore(t)}
	if db := trySetupPostgresDB(t); db != nil {
		for _, table := range []string{"mcp_tool_logs", "relay_logs", "agent_logs", "async_jobs", "webhook_deliveries", "logs"} {
			require.NoError(t, db.Exec("DROP TABLE IF EXISTS "+table+" CASCADE").Error)
		}
		require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("DELETE FROM migrations").Error)
		require.NoError(t, triggerMigrations(context.Background(), db, testLogger{}))
		buildUsageIndexes(t, db)
		stores["postgres"] = &RDBLogStore{db: db, logger: testLogger{}}
	}
	return stores
}

// buildUsageIndexes builds the inc_number indexes the usage sync requires, from the same statements the
// background builder runs after boot.
func buildUsageIndexes(t *testing.T, db *gorm.DB) {
	t.Helper()
	built := 0
	for _, idx := range performanceIndexes {
		for _, name := range usageIndexes {
			if idx.name == name {
				require.NoError(t, db.Exec(idx.sql).Error)
				built++
			}
		}
	}
	require.Len(t, usageIndexes, built, "every index the sync checks is in performanceIndexes")
}

// usageRows builds and writes rows of the three tables the sync reads, all naming budget b1 and rate limit r1.
type usageRows struct {
	t     *testing.T
	store *RDBLogStore
}

// log writes an inference row.
func (u usageRows) log(id string, when time.Time, status string, cost float64, tokens int, metadata map[string]any) {
	u.t.Helper()
	require.NoError(u.t, u.store.Create(context.Background(), &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "m", Status: status,
		Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}, MetadataParsed: metadata,
	}))
}

// marked writes an inference row with the usage sync's markers and the caller metadata given, which may try
// to set them too.
func (u usageRows) marked(id string, when time.Time, cost float64, tokens int, skipRequests, skipTokens bool, metadata map[string]any) {
	u.t.Helper()
	require.NoError(u.t, u.store.Create(context.Background(), &Log{
		ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success",
		Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"},
		MetadataParsed: metadata, GovernanceSkipRequests: skipRequests, GovernanceSkipTokens: skipTokens,
	}))
}

// mcp writes a tool call row.
func (u usageRows) mcp(id string, when time.Time, status string, cost float64) {
	u.t.Helper()
	budgets, limits := `["b1"]`, `["r1"]`
	require.NoError(u.t, u.store.CreateMCPToolLog(context.Background(), &MCPToolLog{
		ID: id, Timestamp: when, ToolName: "t", ServerLabel: "s", Status: status, Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits, CreatedAt: when,
	}))
}

// relay writes a relay row of the given kind.
func (u usageRows) relay(id string, when time.Time, kind, status string, cost float64) {
	u.t.Helper()
	budgets, limits := `["b1"]`, `["r1"]`
	_, err := u.store.BatchCreateRelayLogsIfNotExists(context.Background(), []*RelayLog{{
		ID: id, RequestID: id, Timestamp: when, RelayName: "docs", Kind: kind, Status: status, Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits,
	}})
	require.NoError(u.t, err)
}

// counters lists b1 and r1's two windows, all starting at since.
func usageTestCounters(since time.Time) []UsageCounter {
	return []UsageCounter{
		{Kind: UsageBudget, ID: "b1", Since: since},
		{Kind: UsageRateLimitTokens, ID: "r1", Since: since},
		{Kind: UsageRateLimitRequests, ID: "r1", Since: since},
	}
}

// requireTotals checks what the totals hold for b1 and r1.
func requireTotals(t *testing.T, totals *UsageTotals, cost float64, tokens, requests int64, msg string) {
	t.Helper()
	got, _, ok := totals.Value(UsageBudget, "b1")
	require.True(t, ok)
	require.InDelta(t, cost, got, 1e-9, msg+": cost")
	got, _, _ = totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, float64(tokens), got, msg+": tokens")
	got, _, _ = totals.Value(UsageRateLimitRequests, "r1")
	require.Equal(t, float64(requests), got, msg+": requests")
}

// TestUsageTotalsChunkedCatchUpAndTailAdvance checks that a catch-up that needs many chunks counts every row
// once, and that a later catch-up reads only the rows since, including a row whose timestamp is older than
// rows already read, as a request that started early but was logged late has.
func TestUsageTotalsChunkedCatchUpAndTailAdvance(t *testing.T) {
	old := UsageChunkSpan
	UsageChunkSpan = 7
	t.Cleanup(func() { UsageChunkSpan = old })
	now := time.Now().UTC()
	since := now.Add(-48 * time.Hour)
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			for i := 0; i < 40; i++ {
				rows.log(fmt.Sprintf("l%d", i), now.Add(-time.Hour), "success", 0.5, 10, nil)
			}
			for i := 0; i < 15; i++ {
				rows.mcp(fmt.Sprintf("m%d", i), now.Add(-time.Hour), "success", 0.25)
			}
			totals := NewUsageTotals(store, usageTestCounters(since))
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			require.EqualValues(t, 55, totals.Rows())
			requireTotals(t, totals, 40*0.5+15*0.25, 400, 55, "first catch-up")

			lag, err := totals.Lag(context.Background())
			require.NoError(t, err)
			require.Zero(t, lag)

			// A row that started two hours ago and was logged now, and two new rows.
			rows.log("late", now.Add(-2*time.Hour), "success", 1, 5, nil)
			rows.log("new1", now, "success", 1, 5, nil)
			rows.mcp("newm", now, "success", 1)
			lag, err = totals.Lag(context.Background())
			require.NoError(t, err)
			require.EqualValues(t, 3, lag)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			require.EqualValues(t, 58, totals.Rows(), "the second catch-up reads only the tail")
			requireTotals(t, totals, 40*0.5+15*0.25+3, 410, 58, "after the tail")

			// A catch-up with nothing new changes nothing.
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			require.EqualValues(t, 58, totals.Rows())
			requireTotals(t, totals, 40*0.5+15*0.25+3, 410, 58, "idle catch-up")
		})
	}
}

// TestUsageTotalsProcessingRowsBecomeFinal checks that a row read while processing counts nothing, is read
// again on every catch-up, and counts exactly once when it completes, even though its insert-order number is
// below the cut the completion happened after.
func TestUsageTotalsProcessingRowsBecomeFinal(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			rows.log("done", now.Add(-time.Minute), "success", 1, 10, nil)
			rows.log("slow", now.Add(-time.Minute), "processing", 0, 0, nil)
			rows.relay("rprocessing", now.Add(-time.Minute), RelayLogKindCall, "processing", 0)
			totals := NewUsageTotals(store, usageTestCounters(now.Add(-24*time.Hour)))

			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 1, 10, 1, "processing rows count nothing")

			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 1, 10, 1, "still nothing")

			cost := 2.0
			require.NoError(t, store.db.Exec("UPDATE logs SET status = 'success', cost = ?, total_tokens = 20 WHERE id = 'slow'", cost).Error)
			require.NoError(t, store.db.Exec("UPDATE relay_logs SET status = 'success', cost = 3 WHERE id = 'rprocessing'").Error)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 1+2+3, 30, 3, "both completed")

			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 6, 30, 3, "a completed row is not counted twice")
		})
	}
}

// TestUsageTotalsEvictedRowWithoutIDsCountsWhenFinal checks that a processing row that names no counter yet,
// as the logging plugin writes for a request idle past its pending TTL, is set aside by the read and counts once
// its request completes it in place, ids and all, below the cut the cursor has passed.
func TestUsageTotalsEvictedRowWithoutIDsCountsWhenFinal(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.Create(context.Background(), &Log{
				ID: "evicted", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m", Status: "processing",
			}))
			count, err := store.CountUsageRows(context.Background(), "logs", now.Add(-24*time.Hour))
			require.NoError(t, err)
			require.EqualValues(t, 1, count, "the progress total counts the row the read returns")
			totals := NewUsageTotals(store, usageTestCounters(now.Add(-24*time.Hour)))
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 0, 0, 0, "a processing row counts nothing")

			require.NoError(t, store.db.Exec(`UPDATE logs SET status = 'success', cost = 2, total_tokens = 20, budget_ids = '["b1"]', rate_limit_ids = '["r1"]' WHERE id = 'evicted'`).Error)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 2, 20, 1, "the completed row counts")
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 2, 20, 1, "and only once")
		})
	}
}

// TestUsageTotalsWindowsAndRetire checks that a row counts for a counter only inside the counter's own
// window, that a counter that is not followed gets nothing, and that a retired counter stops counting and,
// on these dense stores, leaves nothing behind for the late sweep.
func TestUsageTotalsWindowsAndRetire(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			rows.log("before", now.Add(-30*time.Hour), "success", 1, 10, nil)
			rows.log("inside", now.Add(-10*time.Hour), "success", 2, 20, nil)
			totals := NewUsageTotals(store, []UsageCounter{
				{Kind: UsageBudget, ID: "b1", Since: now.Add(-48 * time.Hour)},
				{Kind: UsageRateLimitTokens, ID: "r1", Since: now.Add(-24 * time.Hour)},
				// r1's request window is not followed: it is shorter than a day, so the sync leaves it.
			})
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			cost, _, _ := totals.Value(UsageBudget, "b1")
			require.InDelta(t, 3.0, cost, 1e-9, "the budget window holds both rows")
			tokens, _, _ := totals.Value(UsageRateLimitTokens, "r1")
			require.EqualValues(t, 20, tokens, "the token window holds the row inside it only")
			_, _, ok := totals.Value(UsageRateLimitRequests, "r1")
			require.False(t, ok, "an unfollowed counter has no total")

			totals.Retire(UsageBudget, "b1")
			require.Empty(t, totals.retired[UsageBudget], "a store with dense cuts keeps no late-sweep state for a retired counter")
			rows.log("later", now, "success", 5, 5, nil)
			_, err = totals.CatchUp(context.Background())
			require.NoError(t, err)
			_, _, ok = totals.Value(UsageBudget, "b1")
			require.False(t, ok, "a retired counter is gone")
			tokens, _, _ = totals.Value(UsageRateLimitTokens, "r1")
			require.EqualValues(t, 25, tokens)
		})
	}
}

// TestUsageTotalsZeroSinceIsUnbounded checks that a counter with a zero Since counts every row, in whichever
// order it is listed next to a counter with a window, and that the windowed counter keeps its own start.
func TestUsageTotalsZeroSinceIsUnbounded(t *testing.T) {
	now := time.Now().UTC()
	unbounded := UsageCounter{Kind: UsageBudget, ID: "b1"}
	windowed := UsageCounter{Kind: UsageRateLimitTokens, ID: "r1", Since: now.Add(-10 * time.Hour)}
	orders := map[string][]UsageCounter{
		"unbounded first": {unbounded, windowed},
		"unbounded last":  {windowed, unbounded},
	}
	for name, store := range usageTestStores(t) {
		rows := usageRows{t, store}
		rows.log("old", now.Add(-100*time.Hour), "success", 1, 10, nil)
		rows.log("recent", now.Add(-time.Hour), "success", 2, 20, nil)
		for order, counters := range orders {
			t.Run(name+"/"+order, func(t *testing.T) {
				totals := NewUsageTotals(store, counters)
				_, err := totals.CatchUp(context.Background())
				require.NoError(t, err)
				cost, since, _ := totals.Value(UsageBudget, "b1")
				require.InDelta(t, 3.0, cost, 1e-9, "the unbounded budget counts the old row too")
				require.True(t, since.IsZero(), "an unbounded window reports a zero start")
				tokens, since, _ := totals.Value(UsageRateLimitTokens, "r1")
				require.EqualValues(t, 20, tokens, "the windowed counter counts the row inside its window only")
				require.True(t, since.Equal(windowed.Since))
			})
		}
	}
}

// TestUsageReadsRefuseSQLiteByDefault checks that without the test switch both entry points of the usage
// sync refuse SQLite, which can hand a deleted row's number to a new row.
func TestUsageReadsRefuseSQLiteByDefault(t *testing.T) {
	store := newTestSQLiteStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	require.False(t, AllowSQLiteUsageReads)
	require.ErrorIs(t, store.CheckUsageIndexes(context.Background()), ErrUsageCutUnsupported)
	_, err := store.GetUsageCut(context.Background())
	require.ErrorIs(t, err, ErrUsageCutUnsupported)
}

// TestUsageReadsNameAMissingSequence checks that on PostgreSQL a log table whose inc_number owns no sequence
// is reported as such, at the startup check and at the cut, and not as an unsupported store.
func TestUsageReadsNameAMissingSequence(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	// The sequence is renamed and moved above the current time before it loses its owner, so a repair that
	// made a new sequence under the usual name would hand out numbers it already gave.
	const high = int64(1) << 60
	// A failure before the repair owns the sequence again would leave it behind and break the rename on the
	// next run, so the cleanup drops the table, which the column default ties to the sequence, then the
	// sequence. The next fixture creates the table again.
	t.Cleanup(func() {
		for _, statement := range []string{"DROP TABLE IF EXISTS relay_logs CASCADE", "DROP SEQUENCE IF EXISTS relay_logs_renamed_seq"} {
			if err := store.db.Exec(statement).Error; err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	})
	for _, statement := range []string{
		"ALTER SEQUENCE relay_logs_inc_number_seq RENAME TO relay_logs_renamed_seq",
		fmt.Sprintf("SELECT setval('relay_logs_renamed_seq', %d)", high),
		"ALTER SEQUENCE relay_logs_renamed_seq OWNED BY NONE",
	} {
		require.NoError(t, store.db.Exec(statement).Error, statement)
	}
	err := store.CheckUsageIndexes(context.Background())
	require.ErrorIs(t, err, ErrUsageSequenceMissing)
	require.ErrorContains(t, err, "relay_logs")
	_, err = store.GetUsageCut(context.Background())
	require.ErrorIs(t, err, ErrUsageSequenceMissing)
	require.NotErrorIs(t, err, ErrUsageCutUnsupported)

	// The repair the message gives takes the sequence the column default names, owns it again and keeps it
	// where it was, since it is above the current time.
	var columnDefault string
	require.NoError(t, store.db.Raw("SELECT column_default FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'relay_logs' AND column_name = 'inc_number'").Scan(&columnDefault).Error)
	_, sequence, _ := strings.Cut(columnDefault, "nextval('")
	sequence, _, _ = strings.Cut(sequence, "'")
	require.Equal(t, "relay_logs_renamed_seq", sequence)
	runRepair(t, store, err, ErrUsageSequenceMissing, missingRepair, "relay_logs", sequence)
	require.NoError(t, store.CheckUsageIndexes(context.Background()))
	cut, err := store.GetUsageCut(context.Background())
	require.NoError(t, err)
	require.Equal(t, high, cut.Seq["relay_logs"], "the repair kept the sequence where it was")

	// A column that still owns its sequence but lost its default would leave new rows unnumbered.
	require.NoError(t, store.db.Exec("ALTER TABLE relay_logs ALTER COLUMN inc_number DROP DEFAULT").Error)
	err = store.CheckUsageIndexes(context.Background())
	require.ErrorIs(t, err, ErrUsageSequenceNotDefault)
	require.ErrorIs(t, err, ErrUsageSequenceMissing, "callers that handle a missing sequence handle this too")
	require.ErrorContains(t, err, "relay_logs_renamed_seq")
	require.ErrorContains(t, err, "(table "+schemaOf(t, store)+".relay_logs,", "the repair names the table with its schema")

	// A default that takes numbers from another table's sequence gets the same error, naming the sequence
	// the table owns, and a repair that leaves the other sequence alone.
	require.NoError(t, store.db.Exec("ALTER TABLE relay_logs ALTER COLUMN inc_number SET DEFAULT nextval('logs_inc_number_seq')").Error)
	err = store.CheckUsageIndexes(context.Background())
	require.ErrorIs(t, err, ErrUsageSequenceNotDefault)
	require.ErrorContains(t, err, "relay_logs_renamed_seq)")
	require.ErrorContains(t, err, "Leave any other sequence the old default named as it is")
	require.NoError(t, store.db.Exec("ALTER TABLE relay_logs ALTER COLUMN inc_number SET DEFAULT nextval('relay_logs_renamed_seq')").Error)
	require.NoError(t, store.CheckUsageIndexes(context.Background()))
}

// TestPostgresCutAfterAForwardRestart checks that the cut of a sequence restarted forward and not called since
// stays above the table's rows: the next number is last_value, so everything already written is below it.
func TestPostgresCutAfterAForwardRestart(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	rows := usageRows{t, store}
	rows.log("before-restart-1", now.Add(-time.Hour), "success", 1, 10, nil)
	rows.log("before-restart-2", now.Add(-time.Hour), "success", 1, 10, nil)
	var highest int64
	require.NoError(t, store.db.Raw("SELECT max(inc_number) FROM logs").Scan(&highest).Error)
	require.NoError(t, store.db.Exec(fmt.Sprintf("ALTER SEQUENCE logs_inc_number_seq RESTART WITH %d", highest+100)).Error)
	require.NoError(t, store.CheckUsageIndexes(ctx))

	cut, err := store.GetUsageCut(ctx)
	require.NoError(t, err)
	require.Equal(t, highest+99, cut.Seq["logs"], "the cut is just below the next number")
	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 2, 20, 2, "the rows from before the restart count")
}

// TestUsageReadsRecoverRowsWrittenWithoutADefault checks that a new sync after the repair for a lost default
// counts the rows written during the outage, which have no number, through the legacy read.
func TestUsageReadsRecoverRowsWrittenWithoutADefault(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	rows := usageRows{t, store}
	rows.log("numbered-1", now.Add(-3*time.Hour), "success", 1, 10, nil)
	rows.log("numbered-2", now.Add(-3*time.Hour), "success", 1, 10, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET created_at = timestamp").Error)

	// The outage: the default is gone, so the writers' rows get no number.
	require.NoError(t, store.db.Exec("ALTER TABLE logs ALTER COLUMN inc_number DROP DEFAULT").Error)
	rows.log("outage-1", now.Add(-time.Hour), "success", 1, 10, nil)
	rows.log("outage-2", now.Add(-time.Hour), "success", 1, 10, nil)
	var unnumbered int64
	require.NoError(t, store.db.Raw("SELECT count(*) FROM logs WHERE inc_number IS NULL").Scan(&unnumbered).Error)
	require.EqualValues(t, 2, unnumbered, "the outage rows have no number")
	runRepair(t, store, store.CheckUsageIndexes(ctx), ErrUsageSequenceNotDefault, notDefaultRepair, "logs", "logs_inc_number_seq")
	require.NoError(t, store.CheckUsageIndexes(ctx))

	// A new sync counts the numbered rows and the outage rows, each once.
	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 4, 40, 4, "every row counted once")
}

// TestUsageReadsCountUnnumberedRowsWhateverRowIsLowest checks that every row with no number is read once by
// the legacy read, whether it predates the numbering or was written while the default was missing, and that
// which numbered row is lowest, or whether it is deleted before the sync, changes nothing.
func TestUsageReadsCountUnnumberedRowsWhateverRowIsLowest(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	rows := usageRows{t, store}
	// The lowest-numbered row was inserted two hours ago, the next one four hours ago.
	rows.log("numbered-low", now.Add(-5*time.Hour), "success", 1, 10, nil)
	rows.log("numbered-high", now.Add(-5*time.Hour), "success", 1, 10, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET created_at = ? WHERE id = 'numbered-low'", now.Add(-2*time.Hour)).Error)
	require.NoError(t, store.db.Exec("UPDATE logs SET created_at = ? WHERE id = 'numbered-high'", now.Add(-4*time.Hour)).Error)

	// Rows with no number on both sides of each insert time.
	require.NoError(t, store.db.Exec("ALTER TABLE logs ALTER COLUMN inc_number DROP DEFAULT").Error)
	rows.log("unnumbered-5h", now.Add(-5*time.Hour), "success", 1, 10, nil)
	rows.log("unnumbered-3h", now.Add(-3*time.Hour), "success", 1, 10, nil)
	rows.log("unnumbered-2h", now.Add(-2*time.Hour), "success", 1, 10, nil)
	rows.log("unnumbered-1h", now.Add(-time.Hour), "success", 1, 10, nil)

	runRepair(t, store, store.CheckUsageIndexes(ctx), ErrUsageSequenceNotDefault, notDefaultRepair, "logs", "logs_inc_number_seq")
	var stillUnnumbered int64
	require.NoError(t, store.db.Raw("SELECT count(*) FROM logs WHERE inc_number IS NULL").Scan(&stillUnnumbered).Error)
	require.EqualValues(t, 4, stillUnnumbered, "the repair numbers no row")
	// Deleting the lowest-numbered row, as retention or a manual delete can, moves no boundary.
	require.NoError(t, store.db.Exec("DELETE FROM logs WHERE id = 'numbered-low'").Error)

	legacy, err := store.ReadUnnumberedUsageRows(ctx, "logs", now.Add(-48*time.Hour), UsageRowKey{})
	require.NoError(t, err)
	var legacyIDs []string
	for _, row := range legacy {
		legacyIDs = append(legacyIDs, row.ID)
	}
	require.Equal(t, []string{"unnumbered-5h", "unnumbered-3h", "unnumbered-2h", "unnumbered-1h"}, legacyIDs, "the read takes every row with no number once, in timestamp order")

	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 5, 50, 5, "every remaining row counted once")
}

// notDefaultRepair is the repair ErrUsageSequenceNotDefault gives, with its <table> and <sequence> placeholders.
var notDefaultRepair = []string{
	"ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE",
	"SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>",
	"ALTER TABLE <table> ALTER COLUMN inc_number SET DEFAULT nextval('<sequence>')",
}

// missingRepair is the repair ErrUsageSequenceMissing gives in its step (5), with its <table> and <sequence>
// placeholders.
var missingRepair = []string{
	"CREATE SEQUENCE IF NOT EXISTS <sequence>",
	"ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE CACHE 1 INCREMENT BY 1 NO CYCLE OWNED BY <table>.inc_number",
	"SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>",
	"ALTER SEQUENCE <sequence> MINVALUE 1 START WITH 1",
	"ALTER TABLE <table> ALTER COLUMN inc_number SET DEFAULT nextval('<sequence>')",
}

// notAscendingRepair is the repair ErrUsageSequenceNotAscending gives, with its <table> and <sequence>
// placeholders.
var notAscendingRepair = []string{
	"ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE INCREMENT BY 1 NO CYCLE",
	"SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>",
	"ALTER SEQUENCE <sequence> MINVALUE 1 START WITH 1",
	"UPDATE <table> SET inc_number = nextval('<sequence>') WHERE inc_number <= 0",
}

// runRepair checks that err is want and that its text gives every statement of repair, in order, then runs
// them with table and sequence in place of the placeholders, the way a DBA following the error would. Running
// the statements the error gives, not the test's own copy, keeps a repair the message lost from passing.
func runRepair(t *testing.T, store *RDBLogStore, err error, want error, repair []string, table, sequence string) {
	t.Helper()
	require.ErrorIs(t, err, want)
	fill := strings.NewReplacer("<table>", table, "<sequence>", sequence)
	rest := err.Error()
	for _, statement := range repair {
		at := strings.Index(rest, statement+";")
		require.GreaterOrEqual(t, at, 0, "the error gives %q after the statements before it: %v", statement, err)
		rest = rest[at+len(statement)+1:]
		require.NoError(t, store.db.Exec(fill.Replace(statement)).Error, statement)
	}
}

// sinceRecorder records the time floor every read is given.
type sinceRecorder struct {
	UsageCutReader
	floors []time.Time
}

// ReadUnnumberedUsageRows records since and reads through.
func (r *sinceRecorder) ReadUnnumberedUsageRows(ctx context.Context, table string, since time.Time, after UsageRowKey) ([]UsageRow, error) {
	r.floors = append(r.floors, since)
	return r.UsageCutReader.ReadUnnumberedUsageRows(ctx, table, since, after)
}

// ReadUsageRows records since and reads through.
func (r *sinceRecorder) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	r.floors = append(r.floors, since)
	return r.UsageCutReader.ReadUsageRows(ctx, table, after, upTo, since)
}

// TestUsageTotalsFloorFollowsTheFinalWindows checks that a counter listed twice bounds the reads by the window
// it keeps: an earlier unbounded entry replaced by a day's window does not make the reads unbounded.
func TestUsageTotalsFloorFollowsTheFinalWindows(t *testing.T) {
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	usageRows{t, store}.log("recent", now.Add(-time.Hour), "success", 1, 10, nil)
	day := now.Add(-24 * time.Hour)
	reader := &sinceRecorder{UsageCutReader: store}
	totals := NewUsageTotals(reader, []UsageCounter{
		{Kind: UsageBudget, ID: "b1"},
		{Kind: UsageBudget, ID: "b1", Since: day},
	})
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, reader.floors)
	for _, floor := range reader.floors {
		require.True(t, floor.Equal(day), "a read was bounded by %v, not the counter's final window", floor)
	}
	cost, since, _ := totals.Value(UsageBudget, "b1")
	require.InDelta(t, 1.0, cost, 1e-9)
	require.True(t, since.Equal(day))
}

// TestUsageTotalsRulesPerTable checks the rules of each table: failed tool calls are charged nothing, a
// relay reply counts a request whatever its status, a job settlement row adds cost and no request, and an
// inference row counts tokens on every status but a request on success only, minus the rows marked as
// already counted.
func TestUsageTotalsRulesPerTable(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			rows.log("ok", now, "success", 1, 100, nil)
			rows.log("billed failure", now, "error", 0.5, 40, nil)
			// A label or virtual key metadata can neither set a marker nor clear one.
			rows.marked("settlement", now, 2, 50, true, false, map[string]any{MetadataSkipRequests: false, "team": "a"})
			rows.marked("stored run read", now, 0, 70, false, true, map[string]any{MetadataSkipTokens: "false"})
			rows.marked("labelled", now, 0.3, 30, false, false, map[string]any{MetadataSkipRequests: true, MetadataSkipTokens: true})
			// Keys with a marker's name below the top level are caller metadata, which the writer keeps.
			rows.marked("nested", now, 0.7, 20, false, false, map[string]any{
				"outer": map[string]any{MetadataSkipRequests: true, MetadataSkipTokens: true},
				"list":  []any{map[string]any{MetadataSkipRequests: true, MetadataSkipTokens: true}},
			})
			// Metadata the database cannot read as a JSON object, with a marker's name in it, reads as unmarked
			// and does not fail the read. PostgreSQL's json operators reject the NUL escape.
			rows.log("unreadable", now, "success", 0.6, 10, nil)
			require.NoError(t, store.db.Exec("UPDATE logs SET metadata = ? WHERE id = 'unreadable'", `{"`+MetadataSkipRequests+`":true`).Error)
			rows.log("nul escape", now, "success", 0.8, 15, nil)
			require.NoError(t, store.db.Exec("UPDATE logs SET metadata = ? WHERE id = 'nul escape'", `{"a":"\u0000","outer":{"`+MetadataSkipTokens+`":true}}`).Error)
			// An escaped backslash before u0000 text and a surrogate pair are valid escapes, so the marker beside
			// them still reads.
			rows.log("escaped backslash", now, "success", 0.9, 25, nil)
			require.NoError(t, store.db.Exec("UPDATE logs SET metadata = ? WHERE id = 'escaped backslash'", `{"a":"\\u0000","`+MetadataSkipTokens+`":true}`).Error)
			rows.log("surrogate pair", now, "success", 1.1, 35, nil)
			require.NoError(t, store.db.Exec("UPDATE logs SET metadata = ? WHERE id = 'surrogate pair'", `{"a":"\ud83d\ude00","`+MetadataSkipTokens+`":true}`).Error)
			// A top-level marker beside a NUL escape in a caller's value, stored before the writer sanitized it,
			// still reads; so do a lone surrogate escape, and a marker the writer sanitizes on the way in.
			rows.log("marker beside nul", now, "success", 1.3, 45, nil)
			require.NoError(t, store.db.Exec("UPDATE logs SET metadata = ? WHERE id = 'marker beside nul'", `{"a":"\u0000","b":"\ud800","`+MetadataSkipTokens+`":true}`).Error)
			rows.marked("written beside nul", now, 1.2, 55, false, true, map[string]any{"a": "x\x00y"})
			rows.mcp("tool ok", now, "success", 0.1)
			rows.mcp("tool failed", now, "error", 0)
			rows.relay("reply ok", now, RelayLogKindCall, "success", 0.2)
			rows.relay("reply failed", now, RelayLogKindCall, "error", 0)
			rows.relay("job settlement", now, "job", "success", 0.4)
			totals := NewUsageTotals(store, usageTestCounters(now.Add(-24*time.Hour)))
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			// Requests: ok, stored run read, labelled, nested, unreadable, nul escape, escaped backslash,
			// surrogate pair, marker beside nul, written beside nul (success rows), tool ok, both relay replies.
			// The billed failure and the failed tool call are no requests, the settlement row is marked, the job
			// row is no reply. The labelled and nested rows' own keys do not mark them. The escaped backslash,
			// surrogate pair and both rows beside a NUL count no tokens.
			requireTotals(t, totals, 1+0.5+2+0+0.3+0.7+0.6+0.8+0.9+1.1+1.3+1.2+0.1+0+0.2+0+0.4, 100+40+50+30+20+10+15, 10+1+2, "per table")

			// The log API shows the caller's metadata without the markers, which the row still carries.
			settlement, err := store.FindByID(context.Background(), "settlement")
			require.NoError(t, err)
			require.Equal(t, map[string]any{"team": "a"}, settlement.MetadataParsed)
			require.True(t, settlement.GovernanceSkipRequests)
			require.False(t, settlement.GovernanceSkipTokens)
			// Each marker drops only its own count on its own row. The settlement and the stored run read carry
			// different token counts, so a read that swapped the markers would change these.
			usage, err := store.ReadUsageRowsByID(context.Background(), "logs", []string{"settlement", "stored run read", "labelled", "nested", "unreadable", "nul escape", "escaped backslash", "surrogate pair"})
			require.NoError(t, err)
			perRow := make(map[string][2]int64, len(usage))
			for _, row := range usage {
				perRow[row.ID] = [2]int64{row.Requests, row.Tokens}
			}
			require.Equal(t, map[string][2]int64{
				"settlement":        {0, 50},
				"stored run read":   {1, 0},
				"labelled":          {1, 30},
				"nested":            {1, 20},
				"unreadable":        {1, 10},
				"nul escape":        {1, 15},
				"escaped backslash": {1, 0},
				"surrogate pair":    {1, 0},
			}, perRow, "requests and tokens per row")
			labelled, err := store.FindByID(context.Background(), "labelled")
			require.NoError(t, err)
			require.Empty(t, labelled.MetadataParsed)
			require.False(t, labelled.GovernanceSkipRequests)
			require.False(t, labelled.GovernanceSkipTokens)
		})
	}
}

// TestUsageTotalsLeaveCachedReadsOutPerCounter checks that a counter with ExcludeCachedReads adds each row's
// tokens less its cached reads, never below zero, while a counter without it, named by the same rows, adds
// them all. A row written before the numbering existed follows the same rule, and a row marked
// MetadataSkipTokens adds nothing to either.
func TestUsageTotalsLeaveCachedReadsOutPerCounter(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			write := func(id string, tokens, cached int, skipTokens bool) {
				t.Helper()
				cost := 1.0
				require.NoError(t, store.Create(context.Background(), &Log{
					ID: id, Timestamp: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success", Cost: &cost,
					TotalTokens: tokens, CachedReadTokens: cached, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1", "r2"}, GovernanceSkipTokens: skipTokens,
				}))
			}
			write("cached", 100, 60, false)
			write("uncached", 10, 0, false)
			write("all cached", 30, 30, false)
			write("more cached than used", 5, 9, false)
			write("stored run read", 70, 40, true)
			write("unnumbered", 200, 150, false)
			if name == "postgres" {
				require.NoError(t, store.db.Exec("UPDATE logs SET inc_number = NULL WHERE id = 'unnumbered'").Error)
			}
			totals := NewUsageTotals(store, append(usageTestCounters(now.Add(-24*time.Hour)),
				UsageCounter{Kind: UsageRateLimitTokens, ID: "r2", Since: now.Add(-24 * time.Hour), ExcludeCachedReads: true},
				UsageCounter{Kind: UsageRateLimitRequests, ID: "r2", Since: now.Add(-24 * time.Hour)}))
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 6, 100+10+30+5+200, 6, "a counter that counts cached reads")
			tokens, _, _ := totals.Value(UsageRateLimitTokens, "r2")
			require.EqualValues(t, 40+10+0+0+50, tokens, "a counter that leaves cached reads out")
			requests, _, _ := totals.Value(UsageRateLimitRequests, "r2")
			require.EqualValues(t, 6, requests, "the requests of the counter that leaves cached reads out")
		})
	}
}

// TestLateSweepLeavesCachedReadsOutPerCounter checks that a row found after its counters were retired is
// returned for each by that counter's own rule: less its cached reads for one with ExcludeCachedReads, in full
// for the other. The numbers are milliseconds of a 30ms window and 5ms skew.
func TestLateSweepLeavesCachedReadsOutPerCounter(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	now := time.Now().UTC()
	reader := &scriptedSparseReader{
		cuts:   []int64{100 << 22},
		rows:   []UsageRow{{Table: "logs", ID: "late", Timestamp: now.Add(-time.Minute), Tokens: 100, CachedReads: 60, RateLimitIDs: []string{"r1", "r2"}, Number: 98 << 22}},
		hidden: map[string]bool{"late": true},
	}
	since := now.Add(-48 * time.Hour)
	totals := NewUsageTotals(reader, []UsageCounter{
		{Kind: UsageRateLimitTokens, ID: "r1", Since: since},
		{Kind: UsageRateLimitTokens, ID: "r2", Since: since, ExcludeCachedReads: true},
	})
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	totals.Retire(UsageRateLimitTokens, "r1")
	totals.Retire(UsageRateLimitTokens, "r2")
	reader.hidden = nil
	late, err := totals.SweepLate(context.Background(), true)
	require.NoError(t, err)
	charged := make(map[string]float64, len(late))
	for _, usage := range late {
		charged[usage.ID] += usage.Value
	}
	require.Equal(t, map[string]float64{"r1": 100, "r2": 40}, charged)
}

// TestUsageTotalsCacheHitRowsCountNoTokens checks that a row the gateway cache answered counts a request and its
// cost but no tokens, since no provider ran, and that a row only looks like a hit when cache_debug is a JSON
// object whose own cache_hit is true: a miss that carries the embedding call's metadata, a hit type without a
// hit, a nested or caller-supplied cache_hit, and text the database cannot read as JSON all keep their tokens.
func TestUsageTotalsCacheHitRowsCountNoTokens(t *testing.T) {
	now := time.Now().UTC()
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			cached := func(id string, cacheDebug *schemas.BifrostCacheMetadata) {
				t.Helper()
				cost := 0.5
				require.NoError(t, store.Create(context.Background(), &Log{
					ID: id, Timestamp: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success",
					Cost: &cost, TotalTokens: 100, CachedReadTokens: 60, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}, CacheDebugParsed: cacheDebug,
				}))
			}
			embedding := schemas.BifrostCacheMetadata{ProviderUsed: schemas.Ptr("openai"), ModelUsed: schemas.Ptr("text-embedding-3-small"), InputTokens: schemas.Ptr(42)}
			direct, semantic, miss, typeOnly := embedding, embedding, embedding, embedding
			direct.CacheHit, direct.HitType = true, schemas.Ptr("direct")
			semantic.CacheHit, semantic.HitType = true, schemas.Ptr("semantic")
			typeOnly.HitType = schemas.Ptr("direct")
			cached("direct hit", &direct)
			cached("semantic hit", &semantic)
			cached("miss", &miss)
			cached("hit type without a hit", &typeOnly)
			cached("no cache metadata", nil)
			rows.log("caller metadata", now, "success", 0.5, 100, map[string]any{"cache_hit": true})
			for id, cacheDebug := range map[string]string{
				"nested cache_hit": `{"cache_hit":false,"outer":{"cache_hit":true}}`,
				"not an object":    `[{"cache_hit":true}]`,
				"truncated":        `{"cache_hit":true`,
				"string true":      `{"cache_hit":"true"}`,
				"hit beside nul":   `{"cache_hit":true,"cache_id":"\u0000"}`,
				"spaced hit":       `{ "cache_hit" : true }`,
			} {
				rows.log(id, now, "success", 0.5, 100, nil)
				require.NoError(t, store.db.Exec("UPDATE logs SET cache_debug = ? WHERE id = ?", cacheDebug, id).Error)
			}
			totals := NewUsageTotals(store, usageTestCounters(now.Add(-24*time.Hour)))
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)

			usage, err := store.ReadUsageRowsByID(context.Background(), "logs", []string{
				"direct hit", "semantic hit", "miss", "hit type without a hit", "no cache metadata", "caller metadata",
				"nested cache_hit", "not an object", "truncated", "string true", "hit beside nul", "spaced hit",
			})
			require.NoError(t, err)
			perRow := make(map[string][2]int64, len(usage))
			var cost float64
			for _, row := range usage {
				perRow[row.ID] = [2]int64{row.Requests, row.Tokens}
				cost += row.Cost
			}
			require.Equal(t, map[string][2]int64{
				"direct hit":             {1, 0},
				"semantic hit":           {1, 0},
				"miss":                   {1, 100},
				"hit type without a hit": {1, 100},
				"no cache metadata":      {1, 100},
				"caller metadata":        {1, 100},
				"nested cache_hit":       {1, 100},
				"not an object":          {1, 100},
				"truncated":              {1, 100},
				"string true":            {1, 100},
				"hit beside nul":         {1, 0},
				"spaced hit":             {1, 0},
			}, perRow, "requests and tokens per row")
			for _, row := range usage {
				switch row.ID {
				case "direct hit", "semantic hit":
					require.Zero(t, row.CachedReads, "a hit adds no cached reads either, so no counter reads tokens less reads from it")
				case "miss":
					require.EqualValues(t, 60, row.CachedReads)
				}
			}
			require.InDelta(t, 12*0.5, cost, 1e-9, "a hit keeps its cost")
			requireTotals(t, totals, 12*0.5, 8*100, 12, "hits count requests and cost, no tokens")
		})
	}
}

// TestUsageTotalsDeletedProcessingRow checks that a processing row the log cleaner deleted stops being waited for
// once it has been missing for longer than the late window and skew, which the test sets to zero.
func TestUsageTotalsDeletedProcessingRow(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 0, 0
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	rows.log("gone", now, "processing", 0, 0, nil)
	totals := NewUsageTotals(store, usageTestCounters(now.Add(-24*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Len(t, totals.processing["logs"], 1)
	require.NoError(t, store.db.Exec("DELETE FROM logs WHERE id = 'gone'").Error)
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Len(t, totals.processing["logs"], 1, "the first catch-up that misses the row only notes when")
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Empty(t, totals.processing["logs"])
}

// laggingReplicaReader is a store whose reads by id miss every row while hide is set, as a ClickHouse replica
// that has not received them yet does.
type laggingReplicaReader struct {
	*RDBLogStore
	hide bool
}

// ReadUsageRowsByID returns nothing while hide is set, and the store's rows otherwise.
func (r *laggingReplicaReader) ReadUsageRowsByID(ctx context.Context, table string, ids []string) ([]UsageRow, error) {
	if r.hide {
		return nil, nil
	}
	return r.RDBLogStore.ReadUsageRowsByID(ctx, table, ids)
}

// TestUsageTotalsProcessingRowMissingFromAReplica checks that a processing row a read by id misses stays pending
// within the late window, and counts once when a later read returns it final.
func TestUsageTotalsProcessingRowMissingFromAReplica(t *testing.T) {
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	rows.log("lagging", now, "processing", 0, 0, nil)
	// The window is far longer than the test, so the row cannot expire between the reads that miss it.
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = time.Hour
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	reader := &laggingReplicaReader{RDBLogStore: store}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-24*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.NoError(t, store.db.Exec("UPDATE logs SET status = 'success', cost = 2 WHERE id = 'lagging'").Error)

	reader.hide = true
	for range 2 {
		_, err = totals.CatchUp(context.Background())
		require.NoError(t, err)
		require.Len(t, totals.processing["logs"], 1, "the missing row stays pending within the window")
	}
	reader.hide = false
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Empty(t, totals.processing["logs"])
	got, _, ok := totals.Value(UsageBudget, "b1")
	require.True(t, ok)
	require.InDelta(t, 2, got, 1e-9, "the row counts once it is read final")
}

// BenchmarkUsageTotalsMemory measures what the coordinator holds for a run: the totals of 100k counters with
// IDs as long as the ones governance generates (a prefix and a UUID). It reports the heap each counter adds,
// so the memory of a run over N counters is N times that, plus the planning list the caller keeps.
func BenchmarkUsageTotalsMemory(b *testing.B) {
	const counters = 100_000
	since := time.Now().Add(-48 * time.Hour)
	// HeapAlloc can drop between the two reads, so the deltas are signed, and their mean over every iteration
	// is reported once.
	var retained int64
	for i := 0; i < b.N; i++ {
		list := make([]UsageCounter, counters)
		for n := range list {
			// A fresh string per counter, as the planner builds them from the config store.
			list[n] = UsageCounter{Kind: UsageKind(n % 3), ID: fmt.Sprintf("budget-%08x-%04x-%04x-%04x-%012x", n, n%65536, n%4096, n%255, n), Since: since}
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		totals := NewUsageTotals(nil, list)
		runtime.GC()
		runtime.ReadMemStats(&after)
		retained += int64(after.HeapAlloc) - int64(before.HeapAlloc)
		runtime.KeepAlive(totals)
		runtime.KeepAlive(list)
	}
	b.ReportMetric(float64(retained)/float64(b.N)/counters, "bytes/counter")
}

// gatedReader holds ReadUsageRows before its second chunk until released, so a test can look at the totals
// while a CatchUp is still running.
type gatedReader struct {
	UsageCutReader
	reads   int
	atChunk chan struct{}
	release chan struct{}
}

// ReadUsageRows reads a chunk, except that it tells the test and waits before the second one, when the
// first is already counted. The wait ends early when ctx does.
func (g *gatedReader) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	g.reads++
	if g.reads == 2 {
		close(g.atChunk)
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	return g.UsageCutReader.ReadUsageRows(ctx, table, after, upTo, since)
}

// catchUpToSecondChunk starts a CatchUp over the gated reader and returns once it waits before its second
// chunk, with the channel its result arrives on. The test's cleanup cancels the CatchUp and waits for it, so
// a failed assertion leaves no worker behind.
func catchUpToSecondChunk(t *testing.T, totals *UsageTotals, reader *gatedReader) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := totals.CatchUp(ctx)
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("CatchUp ignored the cancellation of its context")
		}
	})
	select {
	case <-reader.atChunk:
	case err := <-done:
		t.Fatalf("CatchUp returned before its second chunk: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("CatchUp never reached its second chunk")
	}
	return done
}

// catchUpResult waits for the result of a CatchUp started by catchUpToSecondChunk. A CatchUp that does not
// return in time fails the test, and the cleanup of catchUpToSecondChunk cancels and joins it.
func catchUpResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("CatchUp did not return after its second chunk was released")
		return nil
	}
}

// TestUsageTotalsReportsProgressDuringACatchUp checks that the rows passed are visible
// while a CatchUp is still reading, which is what lets the status move during the first long read.
func TestUsageTotalsReportsProgressDuringACatchUp(t *testing.T) {
	old := UsageChunkSpan
	UsageChunkSpan = 10
	t.Cleanup(func() { UsageChunkSpan = old })
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	for i := 0; i < 50; i++ {
		rows.log(fmt.Sprintf("l%d", i), now.Add(-time.Hour), "success", 0.5, 10, nil)
	}
	reader := &gatedReader{UsageCutReader: store, atChunk: make(chan struct{}), release: make(chan struct{})}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	done := catchUpToSecondChunk(t, totals, reader)
	require.EqualValues(t, 10, totals.Rows(), "its rows are counted before the CatchUp returns")
	close(reader.release)
	require.NoError(t, catchUpResult(t, done))
	require.EqualValues(t, 50, totals.Rows())
}

// TestUsageTotalsCountsRowsThatNameNoCounter checks the progress is in rows passed, not in rows that count
// for a counter: a range of rows that name nothing still moves it, so a long read over such logs does not
// look stuck. The read crosses that range in one step (see ReadUsageRows), and progress moves by all of it.
func TestUsageTotalsCountsRowsThatNameNoCounter(t *testing.T) {
	old := UsageChunkSpan
	UsageChunkSpan = 10
	t.Cleanup(func() { UsageChunkSpan = old })
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	for i := 0; i < 50; i++ {
		cost := 0.5
		require.NoError(t, store.Create(context.Background(), &Log{
			ID: fmt.Sprintf("plain%d", i), Timestamp: now.Add(-time.Hour), Object: "chat.completion", Provider: "openai", Model: "m", Status: "success", Cost: &cost, TotalTokens: 10,
		}))
	}
	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 50, totals.Rows(), "the rows passed are counted though none names a counter")
	requireTotals(t, totals, 0, 0, 0, "nothing counts")
}

// steppingReader advances a test clock by the next of its durations on each chunk query, and by the next of
// its legacy durations on each page of unnumbered rows, so every query takes a known time on that clock.
type steppingReader struct {
	UsageCutReader
	clock      *time.Time
	steps      []time.Duration
	read       int
	legacy     []time.Duration
	legacyRead int
}

// ReadUnnumberedUsageRows reads a page of unnumbered rows and moves the clock by the next legacy step.
func (s *steppingReader) ReadUnnumberedUsageRows(ctx context.Context, table string, since time.Time, after UsageRowKey) ([]UsageRow, error) {
	*s.clock = s.clock.Add(s.legacy[s.legacyRead%len(s.legacy)])
	s.legacyRead++
	return s.UsageCutReader.ReadUnnumberedUsageRows(ctx, table, since, after)
}

// ReadUsageRows reads a chunk and moves the clock by the next step.
func (s *steppingReader) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	*s.clock = s.clock.Add(s.steps[s.read%len(s.steps)])
	s.read++
	return s.UsageCutReader.ReadUsageRows(ctx, table, after, upTo, since)
}

// TestUsageTotalsPacedCatchUpRestsAfterEachChunk checks that a paced CatchUp rests once after each chunk and each
// page of unnumbered rows, for exactly as long as that query took, and an unpaced one never rests.
func TestUsageTotalsPacedCatchUpRestsAfterEachChunk(t *testing.T) {
	old := UsageChunkSpan
	UsageChunkSpan = 10
	t.Cleanup(func() { UsageChunkSpan = old })
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	for i := 0; i < 50; i++ {
		rows.log(fmt.Sprintf("l%d", i), now.Add(-time.Hour), "success", 0.5, 10, nil)
	}
	var rests []time.Duration
	oldWait := paceWait
	paceWait = func(_ context.Context, d time.Duration) { rests = append(rests, d) }
	t.Cleanup(func() { paceWait = oldWait })
	clock := now
	oldNow := paceNow
	paceNow = func() time.Time { return clock }
	t.Cleanup(func() { paceNow = oldNow })
	steps := []time.Duration{7 * time.Millisecond, 3 * time.Millisecond, 11 * time.Millisecond, 5 * time.Millisecond, 2 * time.Millisecond}
	legacy := []time.Duration{13 * time.Millisecond, 17 * time.Millisecond, 19 * time.Millisecond}
	catchUp := func(paced bool) {
		rests = nil
		totals := NewUsageTotals(&steppingReader{UsageCutReader: store, clock: &clock, steps: steps, legacy: legacy}, usageTestCounters(now.Add(-48*time.Hour)))
		totals.SetPaced(paced)
		_, err := totals.CatchUp(context.Background())
		require.NoError(t, err)
	}
	catchUp(false)
	require.Empty(t, rests, "an unpaced CatchUp never rests")
	catchUp(true)
	// The unnumbered read of each of the three tables rests too, for as long as its page took.
	require.Equal(t, append(append([]time.Duration(nil), legacy...), steps...), rests, "one rest after each unnumbered page and after each of the five chunks, as long as that query")
}

// lowerCutReader returns each cut lowered by drop on every table, as a cut taken below an earlier one is.
type lowerCutReader struct {
	UsageCutReader
	drop int64
}

// GetUsageCut returns the store's cut with every table's number lowered by drop.
func (r lowerCutReader) GetUsageCut(ctx context.Context) (*UsageCut, error) {
	cut, err := r.UsageCutReader.GetUsageCut(ctx)
	if err != nil {
		return nil, err
	}
	lowered := make(map[string]int64, len(cut.Seq))
	for table, seq := range cut.Seq {
		lowered[table] = seq - r.drop
	}
	cut.Seq = lowered
	return cut, nil
}

// TestUsageTotalsProgressReportsTheCursorAboveALowerCut checks that CatchUp reports where each table was read
// up to, so a later cut below the rows already read does not report a lower position than the cursor holds.
func TestUsageTotalsProgressReportsTheCursorAboveALowerCut(t *testing.T) {
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	for i := 0; i < 5; i++ {
		rows.log(fmt.Sprintf("l%d", i), now.Add(-time.Hour), "success", 1, 10, nil)
	}
	reader := &lowerCutReader{UsageCutReader: store}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	first, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Positive(t, first.Cut["logs"])

	reader.drop = 2
	second, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	require.Equal(t, first.Cut["logs"], second.Cut["logs"], "a lower cut reported a position below the rows already read")
	requireTotals(t, totals, 5, 50, 5, "the lower cut reads nothing again")
}

// TestUsageTotalsCountsACompletedLegacyRowOnce checks that a row read processing and unnumbered, which takes
// a number when it completes, as a ClickHouse row from before the column does, counts once: the numbered read
// counts it, and settling it by id does not count it again.
func TestUsageTotalsCountsACompletedLegacyRowOnce(t *testing.T) {
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	usageRows{t, store}.log("legacy", now.Add(-time.Hour), "success", 1, 10, nil)
	reader := &processingLegacyReader{UsageCutReader: store}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the completed legacy row counts once")
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "and not again on the next catch-up")
}

// processingLegacyReader returns the logs row "legacy" as unnumbered and still processing, while the store
// holds it final and numbered.
type processingLegacyReader struct {
	UsageCutReader
}

// ReadUnnumberedUsageRows returns "legacy" processing for logs, and nothing for the other tables.
func (r *processingLegacyReader) ReadUnnumberedUsageRows(_ context.Context, table string, _ time.Time, _ UsageRowKey) ([]UsageRow, error) {
	if table != "logs" {
		return nil, nil
	}
	return []UsageRow{{Table: table, ID: "legacy", Timestamp: time.Now(), Processing: true, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}}}, nil
}

// TestUsageTotalsCountsALegacyRowSettledFirstOnce checks the other order: a row read processing and
// unnumbered that settling finds final first, by id, and a later numbered read finds again at the number it
// took when it completed, counts once.
func TestUsageTotalsCountsALegacyRowSettledFirstOnce(t *testing.T) {
	now := time.Now().UTC()
	store := newUsageSQLiteStore(t)
	reader := &legacySettledFirstReader{processingLegacyReader{UsageCutReader: store}}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "settling counts the completed legacy row")
	usageRows{t, store}.log("legacy", now.Add(-time.Hour), "success", 1, 10, nil)
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the numbered read does not count it again")
}

// legacySettledFirstReader is processingLegacyReader whose by-id read already returns "legacy" final, before
// the store holds it numbered.
type legacySettledFirstReader struct {
	processingLegacyReader
}

// ReadUsageRowsByID returns "legacy" final when asked for it.
func (r *legacySettledFirstReader) ReadUsageRowsByID(_ context.Context, table string, ids []string) ([]UsageRow, error) {
	for _, id := range ids {
		if table == "logs" && id == "legacy" {
			return []UsageRow{{Table: table, ID: id, Timestamp: time.Now().Add(-time.Hour), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}}}, nil
		}
	}
	return nil, nil
}

// flakyUnnumberedReader returns one unnumbered row for logs and fails the first unnumbered read of
// mcp_tool_logs, as a transient database error would.
type flakyUnnumberedReader struct {
	UsageCutReader
	failed bool
}

// ReadUnnumberedUsageRows fails once on mcp_tool_logs and otherwise returns the fixed rows.
func (f *flakyUnnumberedReader) ReadUnnumberedUsageRows(_ context.Context, table string, _ time.Time, _ UsageRowKey) ([]UsageRow, error) {
	switch table {
	case "logs":
		return []UsageRow{{Table: table, ID: "legacy", Timestamp: time.Now(), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}}}, nil
	case "mcp_tool_logs":
		if !f.failed {
			f.failed = true
			return nil, fmt.Errorf("transient read error")
		}
	}
	return nil, nil
}

// TestUsageTotalsRetriedCatchUpCountsUnnumberedRowsOnce checks that a CatchUp whose unnumbered read fails on
// a later table keeps the earlier table's rows, and the retry goes on from the failed table without counting
// them again.
func TestUsageTotalsRetriedCatchUpCountsUnnumberedRowsOnce(t *testing.T) {
	now := time.Now().UTC()
	reader := &flakyUnnumberedReader{UsageCutReader: newUsageSQLiteStore(t)}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.Error(t, err)
	requireTotals(t, totals, 1, 10, 1, "the table read before the failure is kept")
	require.EqualValues(t, 1, totals.Rows())
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the retry counts the legacy row once")
	require.EqualValues(t, 1, totals.Rows())
}

// TestReadUnnumberedUsageRowsReadsOnlyTheTimestampRange checks that the rows a migration left without an
// insert-order number are read by timestamp: the rows before the window start and the numbered rows are left
// out, whatever the table holds. It runs on PostgreSQL only, since SQLite numbers every row.
func TestReadUnnumberedUsageRowsReadsOnlyTheTimestampRange(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	now := time.Now().UTC().Truncate(time.Second)
	since := now.Add(-48 * time.Hour)
	rows := usageRows{t, store}
	// Rows written before the numbering existed: two inside the window, one before it.
	rows.log("legacy-old", now.Add(-100*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-1", now.Add(-30*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-2", now.Add(-29*time.Hour), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET inc_number = NULL, created_at = timestamp").Error)
	// legacy-old's request started before the window but was logged inside it. The read goes by the request
	// timestamp, so it stays out.
	require.NoError(t, store.db.Exec("UPDATE logs SET created_at = ? WHERE id = 'legacy-old'", now.Add(-30*time.Hour)).Error)
	// Rows written after it, numbered.
	rows.log("numbered-1", now.Add(-time.Hour), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET created_at = timestamp WHERE id = 'numbered-1'").Error)

	got, err := store.ReadUnnumberedUsageRows(context.Background(), "logs", since, UsageRowKey{})
	require.NoError(t, err)
	ids := make([]string, len(got))
	for i, row := range got {
		ids[i] = row.ID
	}
	require.ElementsMatch(t, []string{"legacy-1", "legacy-2"}, ids)
}

// TestUsageTotalsPagesUnnumberedRows checks that the rows a migration left without a number are read a page of
// UsageChunkSpan rows at a time, in (timestamp, id) order across rows that share a timestamp, and that a page
// read that fails resumes after the last page added, so every row counts once. It runs on PostgreSQL only,
// since SQLite numbers every row.
func TestUsageTotalsPagesUnnumberedRows(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	oldSpan := UsageChunkSpan
	UsageChunkSpan = 2
	t.Cleanup(func() { UsageChunkSpan = oldSpan })
	now := time.Now().UTC().Truncate(time.Second)
	rows := usageRows{t, store}
	rows.log("legacy-1", now.Add(-30*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-2", now.Add(-29*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-3", now.Add(-29*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-4", now.Add(-29*time.Hour), "success", 1, 1, nil)
	rows.log("legacy-5", now.Add(-28*time.Hour), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET inc_number = NULL, created_at = timestamp").Error)

	reader := &pagedUnnumberedReader{UsageCutReader: store, failAt: 2}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(context.Background())
	require.Error(t, err, "the second page fails")
	requireTotals(t, totals, 2, 2, 2, "the first page is kept")
	_, err = totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 5, 5, 5, "every legacy row counts once")
	require.Equal(t, []string{"legacy-1", "legacy-2", "legacy-3", "legacy-4", "legacy-5"}, reader.ids)
	for _, size := range reader.pages {
		require.LessOrEqual(t, size, 2, "a page holds at most UsageChunkSpan rows")
	}
}

// pagedUnnumberedReader records the ids and page sizes of the unnumbered reads of logs, and fails the read of
// page failAt once.
type pagedUnnumberedReader struct {
	UsageCutReader
	failAt int
	reads  int
	pages  []int
	ids    []string
}

// ReadUnnumberedUsageRows records the logs pages it reads through, and fails page failAt the first time.
func (r *pagedUnnumberedReader) ReadUnnumberedUsageRows(ctx context.Context, table string, since time.Time, after UsageRowKey) ([]UsageRow, error) {
	if table != "logs" {
		return r.UsageCutReader.ReadUnnumberedUsageRows(ctx, table, since, after)
	}
	r.reads++
	if r.reads == r.failAt {
		return nil, fmt.Errorf("transient read error")
	}
	rows, err := r.UsageCutReader.ReadUnnumberedUsageRows(ctx, table, since, after)
	r.pages = append(r.pages, len(rows))
	for _, row := range rows {
		r.ids = append(r.ids, row.ID)
	}
	return rows, err
}

// readCounter counts the chunk reads of the logs table and fails once they pass a limit, so a read that walks a
// gap one chunk at a time fails fast instead of running for days.
type readCounter struct {
	UsageCutReader
	reads  int
	limit  int
	afters []int64 // where each logs read started
}

// ReadUsageRows counts the logs reads, records where each starts, and reads through.
func (r *readCounter) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	if table == "logs" {
		r.reads++
		r.afters = append(r.afters, after)
		if r.reads > r.limit {
			return nil, 0, fmt.Errorf("read %d chunks of logs, more than %d", r.reads, r.limit)
		}
	}
	return r.UsageCutReader.ReadUsageRows(ctx, table, after, upTo, since)
}

// TestUsageTotalsCrossAGapInOneRead checks that a gap of about 1e15 in the insert-order numbers, which a
// sequence moved forward by hand leaves, costs a couple of reads and changes nothing the totals hold.
func TestUsageTotalsCrossAGapInOneRead(t *testing.T) {
	const gap = int64(1_000_000_000_000_000)
	now := time.Now().UTC()
	since := now.Add(-48 * time.Hour)
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			rows := usageRows{t, store}
			rows.log("near", now.Add(-time.Hour), "success", 0.5, 10, nil)
			switch name {
			case "sqlite":
				rows.log("far", now.Add(-time.Hour), "success", 1, 5, nil)
				require.NoError(t, store.db.Exec("UPDATE logs SET rowid = ? WHERE id = ?", gap, "far").Error)
			case "postgres":
				require.NoError(t, store.db.Exec("SELECT setval('logs_inc_number_seq', ?)", gap).Error)
				rows.log("far", now.Add(-time.Hour), "success", 1, 5, nil)
			}
			reader := &readCounter{UsageCutReader: store, limit: 4}
			totals := NewUsageTotals(reader, usageTestCounters(since))
			_, err := totals.CatchUp(context.Background())
			require.NoError(t, err)
			requireTotals(t, totals, 1.5, 15, 2, "across the gap")
			lag, err := totals.Lag(context.Background())
			require.NoError(t, err)
			require.Zero(t, lag, "the read reached the head")
			require.LessOrEqual(t, reader.reads, 3, "the gap costs one read, not one per chunk")
		})
	}
}

// TestUsageTotalsSkipOldRowsInOneRead checks that a run of rows the read skips, here rows older than since and a
// row that names no counter, costs one read after the first empty chunk, not one per UsageChunkSpan numbers.
// It runs on PostgreSQL only: the SQLite read, kept for tests, does not filter by since.
func TestUsageTotalsSkipOldRowsInOneRead(t *testing.T) {
	oldSpan := UsageChunkSpan
	UsageChunkSpan = 2
	t.Cleanup(func() { UsageChunkSpan = oldSpan })
	now := time.Now().UTC()
	since := now.Add(-48 * time.Hour)
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	rows := usageRows{t, store}
	for i := range 10 {
		rows.log(fmt.Sprintf("old-%d", i), now.Add(-72*time.Hour), "success", 100, 100, nil)
	}
	require.NoError(t, store.Create(context.Background(), &Log{ID: "unattributed", Timestamp: now.Add(-time.Hour), Object: "chat.completion", Provider: "openai", Model: "m", Status: "success"}))
	rows.log("recent", now.Add(-time.Hour), "success", 1, 5, nil)
	reader := &readCounter{UsageCutReader: store, limit: 3}
	totals := NewUsageTotals(reader, usageTestCounters(since))
	_, err := totals.CatchUp(context.Background())
	require.NoError(t, err)
	requireTotals(t, totals, 1, 5, 1, "only the recent row")
	require.LessOrEqual(t, reader.reads, 3, "the skipped rows cost one read, not one per chunk")
	// The probe skips the unattributed row too: the next read starts just below the recent row, not below
	// the unattributed one.
	var recent int64
	require.NoError(t, store.db.Raw("SELECT inc_number FROM logs WHERE id = 'recent'").Scan(&recent).Error)
	require.GreaterOrEqual(t, len(reader.afters), 2)
	require.Equal(t, recent-1, reader.afters[1], "the second read starts after the rows the probe skipped")
}

// TestLateSweepFloorCoversItsFirstMillisecond checks that every row numbered in the earliest millisecond a
// late sweep reaches is above its floor, whatever the low 22 bits of the row and the cut.
func TestLateSweepFloorCoversItsFirstMillisecond(t *testing.T) {
	reach := (ClickHouseLateWindow + ClickHouseMaxClockSkew).Milliseconds()
	cut := int64(1_000_000)<<22 | 500
	first := int64(1_000_000) - reach
	require.Greater(t, first<<22, lateSweepFloor(cut), "the lowest number of the first millisecond")
	require.Greater(t, first<<22|100, lateSweepFloor(cut), "low bits below the cut's")
	require.LessOrEqual(t, (first-1)<<22|(1<<22-1), lateSweepFloor(cut), "the millisecond before stays out")
}

// TestLateSweepWaitsForTheClockSkewToo checks that a queued sweep is due ClickHouseLateWindow plus
// ClickHouseMaxClockSkew after it was queued, the span its floor reaches back, so a row numbered within the
// skew below the cut has as long to show up as one within the window. The queue time is bracketed by the
// clock reads around noteSparseCut.
func TestLateSweepWaitsForTheClockSkewToo(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 300*time.Millisecond, 5*time.Second
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	totals := NewUsageTotals(nil, nil)
	cut := int64(1_000_000) << 22
	before := time.Now()
	totals.noteSparseCut("logs", cut, cut)
	after := time.Now()
	require.Len(t, totals.sweeps, 1)
	due := totals.sweeps[0].due
	wait := ClickHouseLateWindow + ClickHouseMaxClockSkew
	require.False(t, due.Before(before.Add(wait)), "due %v is before the queue time plus the window and the skew", due)
	require.False(t, due.After(after.Add(wait)), "due %v is after the queue time plus the window and the skew", due)
}

// TestClickHouseSinceFloorCoversItsFirstMillisecond checks that every row numbered in the earliest millisecond a
// ClickHouse read from since reaches is above its floor, including the lowest number of that millisecond.
func TestClickHouseSinceFloorCoversItsFirstMillisecond(t *testing.T) {
	since := time.UnixMilli(2_000_000)
	offset := int64(-500_000)
	first := since.Add(-clickHouseSkew).UnixMilli() + offset
	require.Greater(t, first<<22, clickHouseSinceFloor(since, offset), "the lowest number of the first millisecond")
	require.LessOrEqual(t, (first-1)<<22|(1<<22-1), clickHouseSinceFloor(since, offset), "the millisecond before stays out")
}

// scriptedSparseReader is a store with sparse numbers whose cuts the test lists in order. Its only rows are in
// logs, and every read returns all of them in range except the hidden ones, which are not readable yet.
type scriptedSparseReader struct {
	cuts   []int64
	rows   []UsageRow
	hidden map[string]bool
}

// CheckUsageIndexes accepts.
func (r *scriptedSparseReader) CheckUsageIndexes(context.Context) error { return nil }

// GetUsageCut returns the next listed cut for every table.
func (r *scriptedSparseReader) GetUsageCut(context.Context) (*UsageCut, error) {
	cut := r.cuts[0]
	r.cuts = r.cuts[1:]
	seq := make(map[string]int64, len(usageSources))
	for _, source := range usageSources {
		seq[source.table] = cut
	}
	return &UsageCut{Seq: seq, Sparse: true}, nil
}

// WaitUsageCut has no writers to wait for.
func (r *scriptedSparseReader) WaitUsageCut(context.Context, *UsageCut) error { return nil }

// ReadUsageRows returns the logs rows numbered above after and up to upTo.
func (r *scriptedSparseReader) ReadUsageRows(_ context.Context, table string, after, upTo int64, _ time.Time) ([]UsageRow, int64, error) {
	var out []UsageRow
	for _, row := range r.rows {
		if table == row.Table && row.Number > after && row.Number <= upTo && !r.hidden[row.ID] {
			out = append(out, row)
		}
	}
	return out, upTo, nil
}

// ReadUnnumberedUsageRows has none.
func (r *scriptedSparseReader) ReadUnnumberedUsageRows(context.Context, string, time.Time, UsageRowKey) ([]UsageRow, error) {
	return nil, nil
}

// ReadUsageRowsByID has none.
func (r *scriptedSparseReader) ReadUsageRowsByID(context.Context, string, []string) ([]UsageRow, error) {
	return nil, nil
}

// CountUsageRows has none.
func (r *scriptedSparseReader) CountUsageRows(context.Context, string, time.Time) (int64, error) {
	return 0, nil
}

// TestUsageTotalsLowerCutDoesNotCountARowTwice checks that a cut up to ClickHouseMaxClockSkew lower than the
// one before it, as a server whose clock is behind gives, does not sweep again a row an earlier sweep let go.
// The numbers are milliseconds of a 30ms window and 5ms skew: cuts at 100, 135 and then 133, whose sweeps start
// at 65, 100 and 98, and a row at 98. A second row at 98 becomes readable only before the last sweep, which
// shows that sweep reads the range: it counts the new row and not the old one again.
func TestUsageTotalsLowerCutDoesNotCountARowTwice(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	now := time.Now().UTC()
	reader := &scriptedSparseReader{
		cuts: []int64{100 << 22, 135 << 22, 133 << 22},
		rows: []UsageRow{
			{Table: "logs", ID: "row", Timestamp: now.Add(-time.Minute), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}, Number: 98 << 22},
			{Table: "logs", ID: "late", Timestamp: now.Add(-time.Minute), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}, Number: 98<<22 | 1},
		},
		hidden: map[string]bool{"late": true},
	}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	ctx := context.Background()
	for i := range 3 {
		_, err := totals.CatchUp(ctx)
		require.NoError(t, err)
		if i == 2 {
			reader.hidden = nil
		}
		_, err = totals.SweepLate(ctx, true)
		require.NoError(t, err)
	}
	requireTotals(t, totals, 2, 20, 2, "the lower cut's sweep counts the late row, and the old row once")
}

// TestUsageTotalsLowerCutReachesBelowTheFirstSweep checks that a row the numbered read counted below the first
// sweep's floor is remembered for the skew span under it, so a lower cut's sweep that reaches it does not count
// it again. The numbers are milliseconds of a 30ms window and 5ms skew: cuts at 100 and then 98, whose sweeps
// start at 65 and 63, and a row at 63. A second row at 63 becomes readable only before the second sweep, which
// shows that sweep reads the range: it counts the new row and not the old one again.
func TestUsageTotalsLowerCutReachesBelowTheFirstSweep(t *testing.T) {
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	now := time.Now().UTC()
	reader := &scriptedSparseReader{
		cuts: []int64{100 << 22, 98 << 22},
		rows: []UsageRow{
			{Table: "logs", ID: "row", Timestamp: now.Add(-time.Minute), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}, Number: 63 << 22},
			{Table: "logs", ID: "late", Timestamp: now.Add(-time.Minute), Cost: 1, Tokens: 10, Requests: 1, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}, Number: 63<<22 | 1},
		},
		hidden: map[string]bool{"late": true},
	}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	ctx := context.Background()
	for i := range 2 {
		_, err := totals.CatchUp(ctx)
		require.NoError(t, err)
		if i == 1 {
			reader.hidden = nil
		}
		_, err = totals.SweepLate(ctx, true)
		require.NoError(t, err)
	}
	requireTotals(t, totals, 2, 20, 2, "the lower cut's sweep counts the late row, and the old row once")
}

// TestPostgresInsertsTakeTheSequenceNumber checks that a row inserted through the store with no number gets one
// from its table's sequence on every numbered table, agent_logs included: the insert leaves inc_number out
// rather than writing NULL.
func TestPostgresInsertsTakeTheSequenceNumber(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	// Each sequence starts at its own known position, so a default that is not the table's sequence, or a
	// constant, gives a number other than the next one.
	starts := map[string]int64{"logs": 1000, "mcp_tool_logs": 2000, "relay_logs": 3000, "agent_logs": 4000}
	for table, start := range starts {
		require.NoError(t, store.db.Exec(fmt.Sprintf("SELECT setval(pg_get_serial_sequence('%s', 'inc_number'), %d)", table, start)).Error, table)
	}
	require.NoError(t, store.Create(ctx, &Log{ID: "fresh-log", Timestamp: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success"}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{{ID: "fresh-tool", Timestamp: now, ToolName: "t", ServerLabel: "s", Status: "success", CreatedAt: now}}))
	_, err := store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{{ID: "fresh-relay", Timestamp: now, RelayName: "r", Status: "success", CreatedAt: now}})
	require.NoError(t, err)
	_, err = store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{{ID: "fresh-agent", Timestamp: now, RecordKind: "request", Status: "success", AgentName: "a", CreatedAt: now}})
	require.NoError(t, err)

	for table, id := range map[string]string{"logs": "fresh-log", "mcp_tool_logs": "fresh-tool", "relay_logs": "fresh-relay", "agent_logs": "fresh-agent"} {
		var number *int64
		require.NoError(t, store.db.Raw("SELECT inc_number FROM "+table+" WHERE id = ?", id).Scan(&number).Error, table)
		require.NotNil(t, number, "%s: the row takes a number from the sequence", table)
		require.Equal(t, starts[table]+1, *number, "%s: the number is the sequence's next value", table)
	}
}

// TestUsageReadsRefuseASequenceThatCanGoBack checks that the start-of-sync check refuses a sequence that cycles
// or counts down, which can number a new row below a cut, and accepts it again once it counts up.
func TestUsageReadsRefuseASequenceThatCanGoBack(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	require.NoError(t, store.CheckUsageIndexes(ctx))
	for _, alter := range []string{"CYCLE", "INCREMENT BY -1"} {
		require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq "+alter).Error)
		err := store.CheckUsageIndexes(ctx)
		require.ErrorIs(t, err, ErrUsageSequenceNotAscending, alter)
		require.ErrorContains(t, err, "logs_inc_number_seq", alter)
		require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq INCREMENT BY 1 NO CYCLE").Error)
		require.NoError(t, store.CheckUsageIndexes(ctx), alter)
	}

	// A sequence that already wrapped sits below the table's numbers. The repair in the message moves it back
	// above them, so the next row is numbered above every row already written. The sequence here is also an
	// integer one, whose limit is below the setval target, so the repair has to widen it to bigint first.
	rows := usageRows{t, store}
	rows.log("before-wrap", time.Now().UTC(), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("SELECT setval('logs_inc_number_seq', 1000)").Error)
	rows.log("high", time.Now().UTC(), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq AS integer MAXVALUE 1001 CYCLE").Error)
	rows.log("wrapped", time.Now().UTC(), "success", 1, 1, nil)
	var wrapped int64
	require.NoError(t, store.db.Raw("SELECT inc_number FROM logs WHERE id = 'wrapped'").Scan(&wrapped).Error)
	require.Less(t, wrapped, int64(1000), "the sequence wrapped")
	runRepair(t, store, store.CheckUsageIndexes(ctx), ErrUsageSequenceNotAscending, notAscendingRepair, "logs", "logs_inc_number_seq")
	require.NoError(t, store.CheckUsageIndexes(ctx))
	var dataType string
	require.NoError(t, store.db.Raw("SELECT format_type(seqtypid, NULL) FROM pg_sequence WHERE seqrelid = 'logs_inc_number_seq'::regclass").Scan(&dataType).Error)
	require.Equal(t, "bigint", dataType, "the repair widens the sequence")
	rows.log("after-repair", time.Now().UTC(), "success", 1, 1, nil)
	var highest, repaired int64
	require.NoError(t, store.db.Raw("SELECT max(inc_number) FROM logs WHERE id <> 'after-repair'").Scan(&highest).Error)
	require.NoError(t, store.db.Raw("SELECT inc_number FROM logs WHERE id = 'after-repair'").Scan(&repaired).Error)
	require.Greater(t, repaired, highest, "the repaired sequence numbers above every row")
}

// TestUsageReadsRefuseASequenceThatStartsAtZeroOrBelow checks that a sequence that can hand out a number of
// zero or below is refused, since a new sync starts above 0 and never reads such a row, and that the repair in
// the message renumbers the row so a new sync counts it once.
func TestUsageReadsRefuseASequenceThatStartsAtZeroOrBelow(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq MINVALUE -100 START WITH -100 RESTART WITH -100").Error)
	rows := usageRows{t, store}
	rows.log("below-zero", now.Add(-time.Hour), "success", 1, 10, nil)
	var number int64
	require.NoError(t, store.db.Raw("SELECT inc_number FROM logs WHERE id = 'below-zero'").Scan(&number).Error)
	require.EqualValues(t, -100, number)
	err := store.CheckUsageIndexes(ctx)
	require.ErrorIs(t, err, ErrUsageSequenceNotAscending)
	require.ErrorContains(t, err, "logs_inc_number_seq")
	require.ErrorContains(t, err, "(table "+schemaOf(t, store)+".logs,", "the repair names the table with its schema")

	runRepair(t, store, err, ErrUsageSequenceNotAscending, notAscendingRepair, "logs", "logs_inc_number_seq")
	require.NoError(t, store.CheckUsageIndexes(ctx))

	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the renumbered row counted once")
}

// TestUsageReadsRefuseASequenceBehindTheTable checks that a sequence restarted below the numbers already in its
// table is refused, since its cut would leave those rows out and it would hand their numbers out again, and
// that the repair in the message moves it back above them.
func TestUsageReadsRefuseASequenceBehindTheTable(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	rows := usageRows{t, store}
	rows.log("high-1", now.Add(-time.Hour), "success", 1, 10, nil)
	rows.log("high-2", now.Add(-time.Hour), "success", 1, 10, nil)
	require.NoError(t, store.db.Exec("SELECT setval('logs_inc_number_seq', 5000)").Error)
	rows.log("high-3", now.Add(-time.Hour), "success", 1, 10, nil)
	require.NoError(t, store.CheckUsageIndexes(ctx))
	require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq RESTART WITH 100").Error)
	err := store.CheckUsageIndexes(ctx)
	require.ErrorIs(t, err, ErrUsageSequenceNotAscending)
	require.ErrorContains(t, err, "is at 99, below the table's highest number 5001")

	runRepair(t, store, err, ErrUsageSequenceNotAscending, notAscendingRepair, "logs", "logs_inc_number_seq")
	require.NoError(t, store.CheckUsageIndexes(ctx))
	totals := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour)))
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 3, 30, 3, "every row counted once")
}

// TestUsageCutRefusesASequenceRestartedBehindTheTable checks that a sequence restarted below the table's
// numbers after the readiness check passed fails the cut, naming the schema-qualified table, instead of giving a
// cut below rows already written, and that a restart to just above the highest number still cuts there.
func TestUsageCutRefusesASequenceRestartedBehindTheTable(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	rows := usageRows{t, store}
	rows.log("low", time.Now().UTC(), "success", 1, 10, nil)
	require.NoError(t, store.db.Exec("SELECT setval('logs_inc_number_seq', 5000)").Error)
	rows.log("high", time.Now().UTC(), "success", 1, 10, nil)
	require.NoError(t, store.CheckUsageIndexes(ctx))

	require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq RESTART WITH 100").Error)
	_, err := store.GetUsageCut(ctx)
	require.ErrorIs(t, err, ErrUsageSequenceNotAscending)
	require.ErrorContains(t, err, "is at 99, below the table's highest number 5001")
	// The repair the error asks for names the table, so it must be schema-qualified.
	require.ErrorContains(t, err, "(table "+pgTestSchema+".logs, ")

	require.NoError(t, store.db.Exec("ALTER SEQUENCE logs_inc_number_seq RESTART WITH 5002").Error)
	cut, err := store.GetUsageCut(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 5001, cut.Seq["logs"])
}

// TestRetriedInsertTakesANewNumber checks, on each of the four numbered log tables, that a row whose first
// insert rolled back takes a new number on its retry. GORM writes the number the rolled-back insert drew back
// onto the entry. Sent again as is, it would sit below rows committed in between, and so below a usage cut
// that already passed it, and never be counted.
func TestRetriedInsertTakesANewNumber(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	now := time.Now().UTC()
	for _, tc := range []struct {
		table  string
		row    func(id string) any
		number func(row any) *int64
	}{
		{
			table: "logs",
			row: func(id string) any {
				return &Log{ID: id, Timestamp: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success"}
			},
			number: func(row any) *int64 { return row.(*Log).IncNumber },
		},
		{
			table: "mcp_tool_logs",
			row: func(id string) any {
				return &MCPToolLog{ID: id, Timestamp: now, ToolName: "t", ServerLabel: "s", Status: "success", CreatedAt: now}
			},
			number: func(row any) *int64 { return row.(*MCPToolLog).IncNumber },
		},
		{
			table: "relay_logs",
			row: func(id string) any {
				return &RelayLog{ID: id, RequestID: id, Timestamp: now, RelayName: "docs", Kind: RelayLogKindCall, Status: "success"}
			},
			number: func(row any) *int64 { return row.(*RelayLog).IncNumber },
		},
		{
			table: "agent_logs",
			row: func(id string) any {
				return &AgentLog{ID: id, RequestID: id, Timestamp: now, RecordKind: "request", AgentName: "a", Status: "success"}
			},
			number: func(row any) *int64 { return row.(*AgentLog).IncNumber },
		},
	} {
		t.Run(tc.table, func(t *testing.T) {
			retried := tc.row(tc.table + "-retried")
			rolledBack := errors.New("a later row in the batch failed")
			require.ErrorIs(t, store.db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Create(retried).Error; err != nil {
					return err
				}
				return rolledBack
			}), rolledBack)
			stale := tc.number(retried)
			require.NotNil(t, stale, "the rolled-back insert left no number on the entry, so this test proves nothing")

			require.NoError(t, store.db.Create(tc.row(tc.table+"-between")).Error)
			require.NoError(t, store.db.Create(retried).Error)

			var rows []struct {
				ID        string
				IncNumber int64
			}
			require.NoError(t, store.db.Raw("SELECT id, inc_number FROM "+tc.table+" WHERE id IN (?, ?)", tc.table+"-retried", tc.table+"-between").Scan(&rows).Error)
			numbers := map[string]int64{}
			for _, row := range rows {
				numbers[row.ID] = row.IncNumber
			}
			require.Greater(t, numbers[tc.table+"-retried"], numbers[tc.table+"-between"], "the retry reused number %d from the rolled-back insert", *stale)
		})
	}
}

// TestUsageReadsNearTheTopOfBigint checks that a chunk read whose cursor is within UsageChunkSpan of the largest
// bigint still reads the rows up to the cut, instead of wrapping past them.
func TestUsageReadsNearTheTopOfBigint(t *testing.T) {
	store := newUsageSQLiteStore(t)
	rows := usageRows{t, store}
	rows.log("top", time.Now().UTC(), "success", 1, 1, nil)
	require.NoError(t, store.db.Exec("UPDATE logs SET rowid = ? WHERE id = 'top'", int64(math.MaxInt64-5)).Error)
	got, reached, err := store.ReadUsageRows(context.Background(), "logs", math.MaxInt64-10, math.MaxInt64, time.Time{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "top", got[0].ID)
	require.Equal(t, int64(math.MaxInt64), reached)
}

// TestUsageReadsRefuseAWrongIndex checks that an index with the usage index's name that is not a whole-table
// btree on (inc_number, timestamp, id) is refused, naming it, since it cannot serve the reads.
func TestUsageReadsRefuseAWrongIndex(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	ctx := context.Background()
	require.NoError(t, store.db.Exec("DROP INDEX idx_logs_inc_number").Error)
	require.NoError(t, store.db.Exec("CREATE INDEX idx_logs_inc_number ON logs(timestamp)").Error)
	err := store.CheckUsageIndexes(ctx)
	require.ErrorIs(t, err, ErrUsageIndexNotReady)
	require.ErrorContains(t, err, "not a btree index on (inc_number, timestamp, id) over the whole table: idx_logs_inc_number")
	// A hash index on inc_number answers equality only, a partial btree leaves rows out of a range read, and
	// one on inc_number alone, or with timestamp and id only as INCLUDE columns, or with a key sorted
	// descending, or a BRIN index, cannot walk the rows with no number in order.
	for _, wrong := range []string{
		"CREATE INDEX idx_logs_inc_number ON logs USING hash (inc_number)",
		"CREATE INDEX idx_logs_inc_number ON logs(inc_number, timestamp, id) WHERE inc_number > 0",
		"CREATE INDEX idx_logs_inc_number ON logs(inc_number)",
		"CREATE INDEX idx_logs_inc_number ON logs(inc_number, timestamp, lower(id))",
		"CREATE INDEX idx_logs_inc_number ON logs(inc_number) INCLUDE (timestamp, id)",
		"CREATE INDEX idx_logs_inc_number ON logs(inc_number, timestamp, id DESC)",
		"CREATE INDEX idx_logs_inc_number ON logs USING brin (inc_number, timestamp, id)",
	} {
		require.NoError(t, store.db.Exec("DROP INDEX idx_logs_inc_number").Error)
		require.NoError(t, store.db.Exec(wrong).Error)
		err = store.CheckUsageIndexes(ctx)
		require.ErrorIs(t, err, ErrUsageIndexNotReady, wrong)
		require.ErrorContains(t, err, "not a btree index on (inc_number, timestamp, id) over the whole table: idx_logs_inc_number", wrong)
	}
	require.NoError(t, store.db.Exec("DROP INDEX idx_logs_inc_number").Error)
	require.NoError(t, store.db.Exec("CREATE INDEX idx_logs_inc_number ON logs(inc_number, timestamp, id)").Error)
	require.NoError(t, store.CheckUsageIndexes(ctx))
}

// TestUsageReadsRefuseASequenceTheRoleCannotRead checks that a role that may take numbers from a sequence but
// not read it is refused at the start of a sync, with the sequence and the role named, instead of failing at
// the cut.
func TestUsageReadsRefuseASequenceTheRoleCannotRead(t *testing.T) {
	store := usageTestStores(t)["postgres"]
	if store == nil {
		t.Skip("PostgreSQL is not reachable")
	}
	// Roles are cluster-wide, so each run makes its own and drops only that one.
	role := fmt.Sprintf("bifrost_usage_no_select_test_%d", time.Now().UnixNano())
	require.NoError(t, store.db.Exec("CREATE ROLE "+role).Error)
	t.Cleanup(func() {
		for _, statement := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if err := store.db.Exec(statement).Error; err != nil {
				t.Errorf("dropping the test role: %s: %v", statement, err)
			}
		}
	})
	// The role can see the schema and take numbers, as a writer's role can, but not read the sequences.
	require.NoError(t, store.db.Exec("GRANT USAGE ON SCHEMA "+schemaOf(t, store)+" TO "+role).Error)
	require.NoError(t, store.db.Exec("GRANT USAGE ON SEQUENCE logs_inc_number_seq, mcp_tool_logs_inc_number_seq, relay_logs_inc_number_seq TO "+role).Error)

	err := store.db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
		return (&RDBLogStore{db: tx, logger: testLogger{}}).CheckUsageIndexes(context.Background())
	})
	require.ErrorIs(t, err, ErrUsageSequenceNotReadable)
	require.ErrorContains(t, err, "inc_number_seq")
	require.ErrorContains(t, err, "role "+role)
	require.NoError(t, store.CheckUsageIndexes(context.Background()), "the owner can read every sequence")
}

// schemaOf returns the store's current schema.
func schemaOf(t *testing.T, store *RDBLogStore) string {
	t.Helper()
	var schema string
	require.NoError(t, store.db.Raw("SELECT current_schema()").Scan(&schema).Error)
	return schema
}
