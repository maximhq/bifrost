package logstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestCountUsageRowsCountsOnlyRowsThatNameACounter checks the total a read is shown against: rows of the
// table that carry budget or rate limit ids, and on PostgreSQL only those inside the window. A store with
// dense numbers reports no expected rows, since its Lag tells.
func TestCountUsageRowsCountsOnlyRowsThatNameACounter(t *testing.T) {
	for name, store := range usageTestStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			rows := usageRows{t: t, store: store}
			rows.log("in-1", now.Add(-time.Hour), "success", 1, 10, nil)
			rows.log("in-2", now.Add(-2*time.Hour), "error", 1, 10, nil)
			rows.log("too-old", now.Add(-72*time.Hour), "success", 1, 10, nil)
			cost := 0.5
			require.NoError(t, store.Create(ctx, &Log{
				ID: "plain", Timestamp: now.Add(-time.Hour), Object: "chat.completion", Provider: "openai", Model: "m", Status: "success", Cost: &cost, TotalTokens: 10,
			}))
			rows.mcp("tool", now.Add(-time.Hour), "success", 1)

			all, err := store.CountUsageRows(ctx, "logs", time.Time{})
			require.NoError(t, err)
			require.EqualValues(t, 3, all, "the row that names no counter is not counted")
			tools, err := store.CountUsageRows(ctx, "mcp_tool_logs", time.Time{})
			require.NoError(t, err)
			require.EqualValues(t, 1, tools)
			if name == "postgres" {
				windowed, err := store.CountUsageRows(ctx, "logs", now.Add(-48*time.Hour))
				require.NoError(t, err)
				require.EqualValues(t, 2, windowed, "rows older than the window are not counted")
			}
			_, err = store.CountUsageRows(ctx, "agent_logs", time.Time{})
			require.Error(t, err, "a table the sync does not read is refused")

			expected, sparse, err := NewUsageTotals(store, usageTestCounters(now.Add(-48*time.Hour))).ExpectedRows(ctx)
			require.NoError(t, err)
			require.False(t, sparse)
			require.Zero(t, expected, "dense numbers tell the total through Lag")
		})
	}
}

// TestClickHouseExpectedRowsMatchesTheFirstCatchUp checks that on ClickHouse, where Lag cannot tell, the
// expected rows are the rows the first CatchUp passes: every table's rows inside the oldest window that name
// a counter. After that CatchUp nothing more is expected.
func TestClickHouseExpectedRowsMatchesTheFirstCatchUp(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 200 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	for i := 0; i < 5; i++ {
		require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: fmt.Sprintf("in-%d", i), Timestamp: now.Add(-time.Duration(i+1) * time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
			Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))
	}
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "too-old", Timestamp: now.Add(-72 * time.Hour), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "plain", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10}))
	budgets, limits := `["b1"]`, `["r1"]`
	require.NoError(t, ch.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{{ID: "tool", Timestamp: now.Add(-10 * time.Minute), ToolName: "t", ServerLabel: "s", Status: "success", Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits, CreatedAt: now}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	expected, sparse, err := totals.ExpectedRows(ctx)
	require.NoError(t, err)
	require.True(t, sparse)
	require.EqualValues(t, 6, expected, "five logs and the tool call; not the old row, nor the one that names no counter")

	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, totals.Rows(), "the total is what the read passes")
	expected, sparse, err = totals.ExpectedRows(ctx)
	require.NoError(t, err)
	require.True(t, sparse)
	require.Zero(t, expected, "nothing more is expected once the first read ran")
}
