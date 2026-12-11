package logstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClickHouseEntityIDsReachExistingTables starts from log tables created before entity_ids
// existed: the boot migration must add the column, and the entity filter and usage reader must
// then work on rows written afterwards.
func TestClickHouseEntityIDsReachExistingTables(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	tables := []string{"logs", "mcp_tool_logs", "agent_logs", "relay_logs"}
	for _, table := range tables {
		require.NoError(t, store.db.Exec("ALTER TABLE `"+table+"` DROP COLUMN IF EXISTS entity_ids").Error)
		cols, err := clickhouseExistingColumns(ctx, store.db, table)
		require.NoError(t, err)
		require.NotContains(t, cols, "entity_ids", "precondition: %s starts without entity_ids", table)
	}

	require.NoError(t, triggerClickHouseMigrations(ctx, store.db, "", 0, testLogger{}))
	for _, table := range tables {
		cols, err := clickhouseExistingColumns(ctx, store.db, table)
		require.NoError(t, err)
		assert.Contains(t, cols, "entity_ids", "%s gains entity_ids on boot", table)
	}

	ts := time.Now().UTC().Truncate(time.Millisecond)
	tagged := chTestLog("ch-entity-1", ts)
	tagged.Status = "success"
	tagged.TotalTokens = 10
	tagged.EntityIDsParsed = []string{"team:t1", "region:emea"}
	other := chTestLog("ch-entity-2", ts.Add(time.Millisecond))
	other.Status = "success"
	other.EntityIDsParsed = []string{"region:apac"}
	require.NoError(t, store.CreateIfNotExists(ctx, tagged))
	require.NoError(t, store.CreateIfNotExists(ctx, other))

	start, end := ts.Add(-time.Minute), ts.Add(time.Minute)
	result, err := store.SearchLogs(ctx, SearchFilters{StartTime: &start, EndTime: &end, EntityIDs: []string{"region:emea"}}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Logs, 1)
	assert.Equal(t, "ch-entity-1", result.Logs[0].ID)

	usage, err := store.GetEntityUsage(ctx, SearchFilters{StartTime: &start, EndTime: &end}, "region", nil, false)
	require.NoError(t, err)
	byID := map[string]int64{}
	for _, entry := range usage {
		byID[entry.ID] = entry.TotalRequests
	}
	assert.Equal(t, map[string]int64{"emea": 1, "apac": 1}, byID)

	rankings, err := store.GetDimensionRankings(ctx, SearchFilters{StartTime: &start, EndTime: &end}, EntityRankingDimension("region"))
	require.NoError(t, err)
	require.Len(t, rankings.Rankings, 2)
	assert.EqualValues(t, 2, rankings.TotalActualRequests)
}
