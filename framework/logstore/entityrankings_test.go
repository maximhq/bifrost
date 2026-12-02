package logstore

import (
	"context"
	"testing"
	"time"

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
	assert.Equal(t, []string{"a:b"}, splitEntityIDValues([]string{`["a:b"]`, "not json"}, "", 0), "a malformed row is skipped")
}
