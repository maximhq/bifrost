package logstore

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEntityRankingsRankAnyEntityType ranks a custom type's records from entity_ids, honours the
// ranking limit and the entity filter, and sends built-in types through their column dimension.
func TestEntityRankingsRankAnyEntityType(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cost := 0.5
	teamID := "t1"
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 10, TeamID: &teamID, EntityIDsParsed: []string{"region:emea", "team:t1"}},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 5, EntityIDsParsed: []string{"region:emea", "region:apac"}},
		{ID: "c", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 1},
	}))
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	filters := SearchFilters{StartTime: &start, EndTime: &end}

	result, err := store.GetDimensionRankings(ctx, filters, EntityRankingDimension("region"))
	require.NoError(t, err)
	assert.Equal(t, EntityRankingDimension("region"), result.Dimension)
	require.Len(t, result.Rankings, 2)
	assert.Equal(t, "emea", result.Rankings[0].ID)
	assert.EqualValues(t, 2, result.Rankings[0].TotalRequests)
	assert.EqualValues(t, 15, result.Rankings[0].TotalTokens)
	assert.Equal(t, "apac", result.Rankings[1].ID)
	assert.EqualValues(t, 3, result.TotalActualRequests, "every request in the window, counted once")
	assert.EqualValues(t, 3, result.TotalAttributedRequests, "one per (request, record) pair")

	limit := 1
	limited := filters
	limited.RankingLimit = &limit
	result, err = store.GetDimensionRankings(ctx, limited, EntityRankingDimension("region"))
	require.NoError(t, err)
	require.Len(t, result.Rankings, 1)
	assert.EqualValues(t, 3, result.TotalAttributedRequests, "the attributed total covers rows past the limit")

	filtered := filters
	filtered.EntityIDs = []string{"region:apac"}
	result, err = store.GetDimensionRankings(ctx, filtered, EntityRankingDimension("region"))
	require.NoError(t, err)
	byID := map[string]int64{}
	for _, row := range result.Rankings {
		byID[row.ID] = row.TotalRequests
	}
	assert.Equal(t, map[string]int64{"emea": 1, "apac": 1}, byID, "the entity filter narrows the rows before ranking")

	result, err = store.GetDimensionRankings(ctx, filters, EntityRankingDimension("team"))
	require.NoError(t, err)
	assert.Equal(t, RankingDimensionTeam, result.Dimension, "a built-in type uses its column dimension")

	assert.True(t, IsValidRankingDimension(EntityRankingDimension("region")))
	assert.False(t, IsValidRankingDimension("entity:bad slug"))
	assert.False(t, IsValidRankingDimension("entity:"))
}

// TestDistinctEntityIDsListRecordsSeenInLogs lists every record recent logs carry in entity_ids,
// once each, narrowed by a search over the key and capped by the limit.
func TestDistinctEntityIDsListRecordsSeenInLogs(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:emea", "team:t1"}},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:emea", "department:sales"}},
		{ID: "c", Timestamp: now.AddDate(0, 0, -(defaultFilterDataCutoffDays + 1)), Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:old"}},
	}))

	all, err := store.GetDistinctEntityIDs(ctx, 50, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"department:sales", "region:emea", "team:t1"}, all, "rows past the filter-data window are left out")

	regions, err := store.GetDistinctEntityIDs(ctx, 50, "REGION")
	require.NoError(t, err)
	assert.Equal(t, []string{"region:emea"}, regions, "a search keeps only keys containing it")

	capped, err := store.GetDistinctEntityIDs(ctx, 1, "")
	require.NoError(t, err)
	assert.Len(t, capped, 1)
	assert.Equal(t, []string{"a:b"}, splitEntityIDValues([]string{`["a:b"]`, "not json"}, "", 0, nil), "a malformed row is skipped")
}

// TestEntityReadsRespectTheDimensionCeiling reads rows a caller may see that also carry records it may
// not: usage and tool counts leave those records out, rankings sum them into one Other row, and the
// filter list never names them.
func TestEntityReadsRespectTheDimensionCeiling(t *testing.T) {
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cost := 0.5
	team := "t1"
	require.NoError(t, store.BatchCreateIfNotExists(context.Background(), []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 10, TeamID: &team, EntityIDsParsed: []string{"team:t1", "region:emea", "region:apac"}},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 5, EntityIDsParsed: []string{"region:latam"}},
		{ID: "c", Timestamp: now.Add(-90 * time.Minute), Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 5, EntityIDsParsed: []string{"region:latam"}},
	}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(context.Background(), []*MCPToolLog{
		{ID: "m1", Timestamp: now, ToolName: "search", ServerLabel: "s", Status: "success", EntityIDsParsed: []string{"region:emea", "region:apac"}},
	}))
	ctx := queryscope.WithDimensionScope(context.Background(), func(col string) ([]string, bool) {
		switch col {
		case "entity:region":
			return []string{"emea"}, true
		case "team_id":
			return nil, true
		}
		return nil, false
	})
	start, end := now.Add(-time.Hour), now.Add(time.Second)
	filters := SearchFilters{StartTime: &start, EndTime: &end}

	usage, err := store.GetEntityUsage(ctx, filters, "region", nil, false)
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, "emea", usage[0].ID)
	usage, err = store.GetEntityUsage(ctx, filters, "region", []string{"apac"}, false)
	require.NoError(t, err)
	assert.Empty(t, usage, "asking for a hidden record by id returns nothing")
	usage, err = store.GetEntityUsage(ctx, filters, "team", nil, false)
	require.NoError(t, err)
	assert.Empty(t, usage, "a built-in type is bounded by its own column's ceiling")

	tools, err := store.GetMCPToolCountsByEntity(ctx, MCPToolLogSearchFilters{StartTime: &start, EndTime: &end}, "region", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"emea": 1}, tools)

	result, err := store.GetDimensionRankings(ctx, filters, EntityRankingDimension("region"))
	require.NoError(t, err)
	require.Len(t, result.Rankings, 2)
	other := result.Rankings[0]
	assert.Equal(t, otherDimensionID, other.ID)
	assert.Equal(t, otherDimensionName, other.Name)
	assert.EqualValues(t, 2, other.TotalRequests)
	assert.EqualValues(t, 15, other.TotalTokens)
	assert.True(t, other.Trend.HasPreviousPeriod)
	assert.InDelta(t, 100, other.Trend.RequestsTrend, 1e-9)
	assert.Equal(t, "emea", result.Rankings[1].ID)
	assert.EqualValues(t, 3, result.TotalAttributedRequests)

	keys, err := store.GetDistinctEntityIDs(ctx, 50, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"region:emea"}, keys)

	keys, err = store.GetDistinctEntityIDs(context.Background(), 50, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"region:apac", "region:emea", "region:latam", "team:t1"}, keys, "no ceiling lists every record")
	result, err = store.GetDimensionRankings(context.Background(), filters, EntityRankingDimension("region"))
	require.NoError(t, err)
	for _, row := range result.Rankings {
		assert.NotEqual(t, otherDimensionID, row.ID, "nothing is hidden from an unbounded caller")
	}
}
