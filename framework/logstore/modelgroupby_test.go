package logstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedModelGroupByLogs inserts one model served by three providers (two
// through an alias carrying canonical_model_name, one bare), a second model,
// and previous-period rows for the trend. Returns the query window.
func seedModelGroupByLogs(t *testing.T, db *gorm.DB) SearchFilters {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	insert := func(id, provider, model, canonicalName string, latency float64, offset time.Duration) {
		var canonical any
		if canonicalName != "" {
			canonical = canonicalName
		}
		err := db.Exec(`
			INSERT INTO logs (id, timestamp, object_type, provider, model, status, canonical_model_name, latency, total_tokens, completion_tokens, cost, created_at)
			VALUES (?, ?, 'chat_completion', ?, ?, 'success', ?, ?, 10, 5, 0.01, ?)
		`, id, now.Add(offset), provider, model, canonical, latency, now.Add(offset)).Error
		require.NoError(t, err, "failed to insert log %q", id)
	}
	insert("gb-1", "openai", "gpt-6-luna", "", 100, -10*time.Second)
	insert("gb-2", "openai", "gpt-6-luna", "", 100, -20*time.Second)
	insert("gb-3", "azure", "gpt-6-luna-paygo", "gpt-6-luna", 400, -30*time.Second)
	insert("gb-4", "bedrock", "openai.gpt-6-luna", "gpt-6-luna", 100, -40*time.Second)
	insert("gb-5", "openai", "gpt-6.1-terra", "", 100, -50*time.Second)
	insert("gb-prev-1", "openai", "gpt-6-luna", "", 100, -2*time.Hour)
	insert("gb-prev-2", "azure", "gpt-6-luna-paygo", "gpt-6-luna", 100, -2*time.Hour)

	start := now.Add(-time.Hour)
	end := now.Add(time.Hour)
	return SearchFilters{StartTime: &start, EndTime: &end, ModelGroupBy: ModelGroupByModel}
}

// assertModelGroupByRankings checks that rows merge across providers by
// canonical name, falling back to the wire model.
func assertModelGroupByRankings(t *testing.T, res *ModelRankingResult) {
	t.Helper()
	require.Len(t, res.Rankings, 2, "one row per model across providers")

	luna := res.Rankings[0]
	assert.Equal(t, "gpt-6-luna", luna.Model)
	assert.Empty(t, luna.Provider)
	assert.Equal(t, []string{"azure", "bedrock", "openai"}, luna.Providers)
	assert.Equal(t, int64(4), luna.TotalRequests)
	assert.Equal(t, int64(4), luna.SuccessCount)
	assert.Equal(t, int64(40), luna.TotalTokens)
	assert.InDelta(t, 0.04, luna.TotalCost, 1e-9)
	assert.InDelta(t, 175, luna.AvgLatency, 1e-6, "latency is weighted by request count")
	assert.InDelta(t, 20/0.7, luna.Throughput, 1e-6, "throughput sums tokens and latency across providers")
	require.NotNil(t, luna.CanonicalModelName)
	assert.Equal(t, "gpt-6-luna", *luna.CanonicalModelName)
	assert.True(t, luna.Trend.HasPreviousPeriod)
	assert.InDelta(t, 100, luna.Trend.RequestsTrend, 1e-6, "previous period merges across providers too")

	terra := res.Rankings[1]
	assert.Equal(t, "gpt-6.1-terra", terra.Model)
	assert.Equal(t, []string{"openai"}, terra.Providers)
	assert.Equal(t, int64(1), terra.TotalRequests)
	assert.False(t, terra.Trend.HasPreviousPeriod)
}

// assertModelGroupByLimit checks the ranking limit applies after merging: per
// (model, provider) the top row would hold 2 requests, merged it holds 4.
func assertModelGroupByLimit(t *testing.T, res *ModelRankingResult) {
	t.Helper()
	require.Len(t, res.Rankings, 1)
	assert.Equal(t, "gpt-6-luna", res.Rankings[0].Model)
	assert.Equal(t, int64(4), res.Rankings[0].TotalRequests)
}

func assertModelGroupByHistogram(t *testing.T, res *ModelHistogramResult) {
	t.Helper()
	assert.ElementsMatch(t, []string{"gpt-6-luna", "gpt-6.1-terra"}, res.Models)
	var luna, terra int64
	for _, b := range res.Buckets {
		luna += b.ByModel["gpt-6-luna"].Total
		terra += b.ByModel["gpt-6.1-terra"].Total
	}
	assert.Equal(t, int64(4), luna)
	assert.Equal(t, int64(1), terra)
	assert.Nil(t, res.CanonicalModelNames, "merged keys already are the canonical name")
}

// wantCanonicalNames maps each aliased wire model in the seed to its canonical name.
var wantCanonicalNames = map[string]string{"gpt-6-luna-paygo": "gpt-6-luna", "openai.gpt-6-luna": "gpt-6-luna"}

// assertPerProviderHistogram checks the default grouping keeps wire models as
// keys and maps each aliased one to its canonical name.
func assertPerProviderHistogram(t *testing.T, res *ModelHistogramResult) {
	t.Helper()
	assert.ElementsMatch(t, []string{"gpt-6-luna", "gpt-6-luna-paygo", "openai.gpt-6-luna", "gpt-6.1-terra"}, res.Models)
	assert.Equal(t, wantCanonicalNames, res.CanonicalModelNames)
}

// assertCostHistogramNames checks the cost histogram maps aliased wire models to canonical names.
func assertCostHistogramNames(t *testing.T, res *CostHistogramResult) {
	t.Helper()
	assert.ElementsMatch(t, []string{"gpt-6-luna", "gpt-6-luna-paygo", "openai.gpt-6-luna", "gpt-6.1-terra"}, res.Models)
	assert.Equal(t, wantCanonicalNames, res.CanonicalModelNames)
}

func perProviderFilters(f SearchFilters) SearchFilters {
	f.ModelGroupBy = ModelGroupByModelProvider
	return f
}

func limitOne(f SearchFilters) SearchFilters {
	one := 1
	f.RankingLimit = &one
	return f
}

func TestModelGroupBy_SQLite(t *testing.T) {
	store := newTestSQLiteStore(t)
	defer store.Close(context.Background())
	filters := seedModelGroupByLogs(t, store.db)
	ctx := context.Background()

	res, err := store.GetModelRankings(ctx, filters)
	require.NoError(t, err)
	assertModelGroupByRankings(t, res)

	res, err = store.GetModelRankings(ctx, limitOne(filters))
	require.NoError(t, err)
	assertModelGroupByLimit(t, res)

	hist, err := store.GetModelHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertModelGroupByHistogram(t, hist)

	hist, err = store.GetModelHistogram(ctx, perProviderFilters(filters), 3600)
	require.NoError(t, err)
	assertPerProviderHistogram(t, hist)

	cost, err := store.GetCostHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertCostHistogramNames(t, cost)

	perProvider := filters
	perProvider.ModelGroupBy = ModelGroupByModelProvider
	res, err = store.GetModelRankings(ctx, perProvider)
	require.NoError(t, err)
	assert.Len(t, res.Rankings, 4, "default grouping stays per (model, provider)")
	for _, r := range res.Rankings {
		assert.NotEmpty(t, r.Provider)
		assert.Nil(t, r.Providers)
	}
}

func TestModelGroupBy_PostgresRaw(t *testing.T) {
	store, db := setupPerfTestDB(t)
	filters := seedModelGroupByLogs(t, db)
	ctx := context.Background()

	res, err := store.GetModelRankings(ctx, filters)
	require.NoError(t, err)
	assertModelGroupByRankings(t, res)

	res, err = store.GetModelRankings(ctx, limitOne(filters))
	require.NoError(t, err)
	assertModelGroupByLimit(t, res)

	hist, err := store.GetModelHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertModelGroupByHistogram(t, hist)

	hist, err = store.GetModelHistogram(ctx, perProviderFilters(filters), 3600)
	require.NoError(t, err)
	assertPerProviderHistogram(t, hist)

	cost, err := store.GetCostHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertCostHistogramNames(t, cost)
}

func TestModelGroupBy_PostgresMatView(t *testing.T) {
	store, db := setupPerfTestDB(t)
	filters := seedModelGroupByLogs(t, db)
	refreshTestMatViews(t, db)
	ctx := context.Background()

	res, err := store.getModelRankingsFromMatView(ctx, filters)
	require.NoError(t, err)
	assertModelGroupByRankings(t, res)

	res, err = store.getModelRankingsFromMatView(ctx, limitOne(filters))
	require.NoError(t, err)
	assertModelGroupByLimit(t, res)

	hist, err := store.getModelHistogramFromMatView(ctx, filters, 3600)
	require.NoError(t, err)
	assertModelGroupByHistogram(t, hist)

	hist, err = store.getModelHistogramFromMatView(ctx, perProviderFilters(filters), 3600)
	require.NoError(t, err)
	assertPerProviderHistogram(t, hist)

	cost, err := store.getCostHistogramFromMatView(ctx, filters, 3600)
	require.NoError(t, err)
	assertCostHistogramNames(t, cost)
}

func TestModelGroupBy_ClickHouse(t *testing.T) {
	store := trySetupClickHouseStore(t)
	filters := seedModelGroupByLogs(t, store.db)
	ctx := context.Background()

	res, err := store.GetModelRankings(ctx, filters)
	require.NoError(t, err)
	assertModelGroupByRankings(t, res)

	res, err = store.GetModelRankings(ctx, limitOne(filters))
	require.NoError(t, err)
	assertModelGroupByLimit(t, res)

	hist, err := store.GetModelHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertModelGroupByHistogram(t, hist)

	hist, err = store.GetModelHistogram(ctx, perProviderFilters(filters), 3600)
	require.NoError(t, err)
	assertPerProviderHistogram(t, hist)

	cost, err := store.GetCostHistogram(ctx, filters, 3600)
	require.NoError(t, err)
	assertCostHistogramNames(t, cost)
}
