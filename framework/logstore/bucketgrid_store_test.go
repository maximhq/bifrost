package logstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// zoneSpend is one request: its time and cost.
type zoneSpend struct {
	at   time.Time
	cost float64
}

// zoneSpendFixture puts requests either side of local midnights that differ from UTC ones: the
// evening before a UTC midnight in New York, the hour repeated when New York clocks go back, and
// the half hour either side of midnight in Kolkata.
func zoneSpendFixture() []zoneSpend {
	at := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			panic(err)
		}
		return ts
	}
	return []zoneSpend{
		{at("2026-11-29T23:30:00Z"), 1},  // Nov 29 18:30 New York
		{at("2026-11-30T00:30:00Z"), 2},  // Nov 29 19:30 New York, Nov 30 UTC
		{at("2026-11-30T05:30:00Z"), 4},  // Nov 30 00:30 New York
		{at("2026-11-01T04:30:00Z"), 8},  // Nov 1 00:30 EDT
		{at("2026-11-01T05:30:00Z"), 16}, // Nov 1 01:30 EDT
		{at("2026-11-01T06:30:00Z"), 32}, // Nov 1 01:30 EST, the repeated hour
		{at("2026-11-02T04:30:00Z"), 64}, // Nov 1 23:30 EST, the 25th hour of Nov 1
		{at("2026-11-02T05:30:00Z"), 128},
		{at("2026-11-29T18:15:00Z"), 256}, // Nov 29 23:45 Kolkata
		{at("2026-11-29T18:45:00Z"), 512}, // Nov 30 00:15 Kolkata
	}
}

func seedZoneSpend(t *testing.T, s LogStore) {
	t.Helper()
	for i, r := range zoneSpendFixture() {
		cost := r.cost
		require.NoError(t, s.Create(context.Background(), &Log{
			ID:        fmt.Sprintf("zone-%02d", i),
			Timestamp: r.at,
			CreatedAt: r.at,
			Object:    "chat.completion",
			Provider:  "openai",
			Model:     "gpt-4o",
			Status:    "success",
			Cost:      &cost,
		}))
	}
}

// assertZoneDailySpend checks a daily cost histogram against the local calendar: every bucket
// starts at a local midnight and holds exactly the requests made on that local day.
func assertZoneDailySpend(t *testing.T, s LogStore, zone string) {
	t.Helper()
	loc := mustLoad(t, zone)
	start, end := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	ctx := WithBucketLocation(context.Background(), loc)
	res, err := s.GetCostHistogram(ctx, SearchFilters{StartTime: &start, EndTime: &end}, secondsPerDay)
	require.NoError(t, err)

	want := map[int64]float64{}
	for _, r := range zoneSpendFixture() {
		bucket, _ := referenceBucket(loc, start, secondsPerDay, r.at.Unix())
		want[bucket] += r.cost
	}
	got := map[int64]float64{}
	var prev time.Time
	for i, b := range res.Buckets {
		local := b.Timestamp.In(loc)
		assert.True(t, local.Hour() == 0 && local.Minute() == 0, "bucket %s does not start at local midnight", local)
		if i > 0 {
			assert.Equal(t, civilDays(prev, loc)+1, civilDays(b.Timestamp, loc), "buckets %s and %s are not consecutive days", prev.In(loc), local)
		}
		prev = b.Timestamp
		if b.TotalCost != 0 {
			got[b.Timestamp.Unix()] = b.TotalCost
		}
	}
	assert.Equal(t, want, got)
	require.NotEmpty(t, res.Buckets)
	assert.Equal(t, civilDays(start, loc), civilDays(res.Buckets[0].Timestamp, loc))
	assert.Equal(t, civilDays(end, loc), civilDays(res.Buckets[len(res.Buckets)-1].Timestamp, loc))
}

func TestCostHistogramFollowsTimezoneSQLite(t *testing.T) {
	s := newTestSQLiteStore(t)
	seedZoneSpend(t, s)
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "UTC"} {
		t.Run(zone, func(t *testing.T) { assertZoneDailySpend(t, s, zone) })
	}
}

func TestCostHistogramFollowsTimezoneClickHouse(t *testing.T) {
	s := trySetupClickHouseStore(t)
	seedZoneSpend(t, s)
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "UTC"} {
		t.Run(zone, func(t *testing.T) { assertZoneDailySpend(t, s, zone) })
	}
}

// postgresStoreInZone sets up the test schema and returns a store whose sessions run in zone, the
// Postgres TimeZone date_trunc('hour') and so mv_logs_hourly follow.
func postgresStoreInZone(t *testing.T, zone string) (*RDBLogStore, *gorm.DB) {
	t.Helper()
	setupPerfTestDB(t)
	db, err := gorm.Open(postgres.Open(postgresDSN+" TimeZone="+zone), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &RDBLogStore{db: db, logger: testLogger{}}, db
}

// Postgres is checked on the raw table and through mv_logs_hourly, which serves whole-hour zones
// and must hand half-hour zones back to the raw table.
func TestCostHistogramFollowsTimezonePostgres(t *testing.T) {
	store, db := postgresStoreInZone(t, "UTC")
	seedZoneSpend(t, store)
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "UTC"} {
		t.Run("raw/"+zone, func(t *testing.T) { assertZoneDailySpend(t, store, zone) })
	}
	refreshTestMatViews(t, db)
	store.matViewsReady.Store(true)
	require.True(t, store.matViewHoursOnUTCHours(context.Background()))
	start, end := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	filters := SearchFilters{StartTime: &start, EndTime: &end}
	require.True(t, store.canUseMatViewHistogram(WithBucketLocation(context.Background(), mustLoad(t, "America/New_York")), filters, secondsPerDay))
	require.False(t, store.canUseMatViewHistogram(WithBucketLocation(context.Background(), mustLoad(t, "Asia/Kolkata")), filters, secondsPerDay))
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "UTC"} {
		t.Run("matview/"+zone, func(t *testing.T) { assertZoneDailySpend(t, store, zone) })
	}
	// Remove the raw rows: whole-hour zones must now be answered from the matview alone.
	require.NoError(t, db.Exec("DELETE FROM logs").Error)
	for _, zone := range []string{"America/New_York", "UTC"} {
		t.Run("matview only/"+zone, func(t *testing.T) { assertZoneDailySpend(t, store, zone) })
	}
}

// A Postgres session in a half-hour zone builds mv_logs_hourly on :30 boundaries, so even UTC days
// cannot be read from it; histograms fall back to the raw table and stay exact.
func TestCostHistogramSkipsHalfHourMatViewGrid(t *testing.T) {
	store, db := postgresStoreInZone(t, "Asia/Kolkata")
	seedZoneSpend(t, store)
	refreshTestMatViews(t, db)
	store.matViewsReady.Store(true)

	var phase int64
	require.NoError(t, db.Raw("SELECT CAST(EXTRACT(EPOCH FROM MIN(hour)) AS BIGINT) % 3600 FROM mv_logs_hourly").Scan(&phase).Error)
	require.EqualValues(t, 1800, phase, "the matview should be on the session's :30 grid")
	assert.False(t, store.matViewHoursOnUTCHours(context.Background()))
	for _, zone := range []string{"UTC", "America/New_York"} {
		t.Run(zone, func(t *testing.T) { assertZoneDailySpend(t, store, zone) })
	}
}
