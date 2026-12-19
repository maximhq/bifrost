package logstore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// gridCase is a zone, a bucket size and a window around something that makes local days uneven.
type gridCase struct {
	name  string
	zone  string
	size  int64
	start time.Time
	days  int
}

func gridCases() []gridCase {
	d := func(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 7, 13, 0, 0, time.UTC) }
	const day = secondsPerDay
	return []gridCase{
		{"new york daily, clocks back", "America/New_York", day, d(2026, 10, 25), 12},
		{"new york daily, clocks forward", "America/New_York", day, d(2026, 3, 3), 12},
		{"kolkata daily, half-hour offset", "Asia/Kolkata", day, d(2026, 11, 22), 10},
		{"kathmandu daily, 45-minute offset", "Asia/Kathmandu", day, d(2026, 11, 22), 10},
		{"chatham daily, 45-minute offset with DST", "Pacific/Chatham", day, d(2026, 3, 30), 12},
		{"lord howe daily, 30-minute DST", "Australia/Lord_Howe", day, d(2026, 3, 30), 12},
		{"adelaide daily, half-hour offset with DST", "Australia/Adelaide", day, d(2026, 9, 28), 12},
		{"havana daily, midnight skipped", "America/Havana", day, d(2026, 3, 4), 10},
		{"santiago daily, midnight skipped", "America/Santiago", day, d(2026, 9, 2), 10},
		{"amman daily, midnight repeated", "Asia/Amman", day, d(2021, 10, 25), 10},
		{"apia daily, whole day skipped", "Pacific/Apia", day, d(2011, 12, 25), 12},
		{"apia 2-day, whole day skipped", "Pacific/Apia", 2 * day, d(2011, 12, 21), 16},
		{"kiritimati daily, +14", "Pacific/Kiritimati", day, d(2026, 11, 22), 8},
		{"honolulu daily, -10", "Pacific/Honolulu", day, d(2026, 11, 22), 8},
		{"utc daily", "UTC", day, d(2026, 11, 22), 8},
		{"london weekly over both DST changes", "Europe/London", 7 * day, d(2026, 2, 1), 300},
		{"utc weekly", "UTC", 7 * day, d(2026, 2, 1), 120},
		{"new york 3-day", "America/New_York", 3 * day, d(2026, 9, 1), 90},
		{"sydney 30-day over a year", "Australia/Sydney", 30 * day, d(2026, 1, 1), 400},
		{"new york 8-hour", "America/New_York", 8 * 3600, d(2026, 10, 30), 5},
		{"kolkata hourly", "Asia/Kolkata", 3600, d(2026, 11, 29), 2},
		{"kathmandu 10-minute", "Asia/Kathmandu", 600, d(2026, 11, 29), 1},
		{"new york hourly, clocks back", "America/New_York", 3600, d(2026, 10, 31), 2},
	}
}

func (c gridCase) window() (time.Time, time.Time) {
	return c.start, c.start.Add(time.Duration(c.days) * 24 * time.Hour)
}

func (c gridCase) grid(t *testing.T) bucketGrid {
	loc, err := time.LoadLocation(c.zone)
	require.NoError(t, err)
	start, end := c.window()
	return newBucketGridIn(loc, &start, &end, c.size)
}

// localDateStart is the first instant whose local date is on or after the civil date daysSinceEpoch.
// It is found by bisection on the wall clock alone, so it shares no code with bucketGrid.
func localDateStart(loc *time.Location, daysSinceEpoch int64) int64 {
	target := time.Unix(daysSinceEpoch*secondsPerDay, 0).UTC().Format("2006-01-02")
	lo, hi := daysSinceEpoch*secondsPerDay-40*3600, daysSinceEpoch*secondsPerDay+40*3600
	for lo < hi {
		mid := lo + (hi-lo)/2
		if time.Unix(mid, 0).In(loc).Format("2006-01-02") >= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

func civilDays(t time.Time, loc *time.Location) int64 {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / secondsPerDay
}

// referenceBucket is the bucket an instant belongs to by definition: calendar buckets hold whole
// local days counted from 1970-01-01 (Mondays for weekly ones); shorter buckets are fixed lengths
// that start on the window start's local hour grid.
func referenceBucket(loc *time.Location, windowStart time.Time, size, unix int64) (start, end int64) {
	if size%secondsPerDay == 0 {
		days := size / secondsPerDay
		anchor := int64(0)
		if size%secondsPerWeek == 0 {
			anchor = 4
		}
		first := civilDays(time.Unix(unix, 0), loc) - anchor
		first = first - floorMod(first, days) + anchor
		return localDateStart(loc, first), localDateStart(loc, first+days)
	}
	_, offset := windowStart.In(loc).Zone()
	phase := floorMod(int64(offset), size)
	s := unix + phase - floorMod(unix+phase, size) - phase
	return s, s + size
}

func gridSamples(c gridCase) []int64 {
	start, end := c.window()
	step := int64(7*60 + 11)
	if c.size >= secondsPerWeek {
		step = 3*3600 + 7*60 + 11
	}
	var out []int64
	for u := start.Unix(); u <= end.Unix(); u += step {
		out = append(out, u)
	}
	return append(out, end.Unix())
}

func TestBucketGridMatchesLocalCalendar(t *testing.T) {
	for _, c := range gridCases() {
		t.Run(c.name, func(t *testing.T) {
			loc, err := time.LoadLocation(c.zone)
			require.NoError(t, err)
			g := c.grid(t)
			start, end := c.window()
			listed := g.timestamps(&start, &end)
			require.NotEmpty(t, listed)
			require.True(t, sort.SliceIsSorted(listed, func(i, j int) bool { return listed[i] < listed[j] }))
			index := make(map[int64]int, len(listed))
			for i, ts := range listed {
				_, dup := index[ts]
				require.False(t, dup, "bucket %d listed twice", ts)
				index[ts] = i
			}
			for _, u := range gridSamples(c) {
				wantStart, wantEnd := referenceBucket(loc, start, c.size, u)
				got := g.startOf(u)
				require.Equal(t, wantStart, got, "bucket of %s", time.Unix(u, 0).In(loc))
				i, ok := index[got]
				require.True(t, ok, "bucket %s of %s is not in the zero-filled list", time.Unix(got, 0).In(loc), time.Unix(u, 0).In(loc))
				if i+1 < len(listed) {
					assert.Equal(t, wantEnd, listed[i+1], "bucket after %s", time.Unix(got, 0).In(loc))
				}
			}
			assert.Equal(t, g.startOf(start.Unix()), listed[0])
			assert.LessOrEqual(t, listed[len(listed)-1], end.Unix())
			assert.Greater(t, g.next(listed[len(listed)-1]), end.Unix())
		})
	}
}

// The original UTC SQL is kept whenever the grid is the epoch grid, so nothing changes for callers
// that send no zone.
func TestBucketGridKeepsUTCSQL(t *testing.T) {
	start := time.Date(2026, 11, 22, 7, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)
	for _, dialect := range []string{"sqlite", "postgres", "mysql", "clickhouse"} {
		assert.Equal(t, utcBucketSQL(dialect, "timestamp", secondsPerDay), newBucketGrid(context.Background(), &start, &end, secondsPerDay).expr(dialect, "timestamp"))
		assert.Equal(t, utcBucketSQL(dialect, "timestamp", 3600), newBucketGridIn(mustLoad(t, "America/New_York"), &start, &end, 3600).expr(dialect, "timestamp"))
	}
}

func TestBucketGridHourAlignment(t *testing.T) {
	start := time.Date(2026, 11, 22, 7, 0, 0, 0, time.UTC)
	end := start.Add(10 * 24 * time.Hour)
	for zone, want := range map[string]bool{"UTC": true, "America/New_York": true, "Europe/London": true, "Asia/Kolkata": false, "Asia/Kathmandu": false, "Australia/Adelaide": false} {
		assert.Equal(t, want, newBucketGridIn(mustLoad(t, zone), &start, &end, secondsPerDay).hourAligned(), zone)
	}
	// Lord Howe's whole-hour standard offset changes by 30 minutes for DST.
	lhStart := time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)
	lhEnd := lhStart.Add(12 * 24 * time.Hour)
	assert.False(t, newBucketGridIn(mustLoad(t, "Australia/Lord_Howe"), &lhStart, &lhEnd, secondsPerDay).hourAligned())
	// Sub-day buckets in a whole-hour zone line up with the hours only when their size does too.
	paris := mustLoad(t, "Europe/Paris")
	for size, want := range map[int64]bool{3600: true, 2 * 3600: true, 8 * 3600: true, 5400: false, 16200: false} {
		assert.Equal(t, want, newBucketGridIn(paris, &start, &end, size).hourAligned(), "Europe/Paris, %ds buckets", size)
	}
}

func TestBucketLocationDefaultsToUTC(t *testing.T) {
	assert.Equal(t, time.UTC, BucketLocation(context.Background()))
	ny := mustLoad(t, "America/New_York")
	assert.Equal(t, ny, BucketLocation(WithBucketLocation(context.Background(), ny)))
}

func mustLoad(t *testing.T, zone string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	return loc
}

// assertGridSQL evaluates the grid's SQL on every sample instant and compares it with startOf.
// literal renders an instant as an expression of the dialect's timestamp type.
// sqlGrid is a grid and the instants its SQL is checked on.
type sqlGrid struct {
	name    string
	grid    bucketGrid
	samples []int64
}

func sqlGrids(t *testing.T) []sqlGrid {
	var out []sqlGrid
	for _, c := range gridCases() {
		out = append(out, sqlGrid{c.name, c.grid(t), gridSamples(c)})
	}
	open, openSamples := openStartGrid(t)
	out = append(out, sqlGrid{"new york daily, no start", open, openSamples})
	long, longSamples := longWindowGrid(t)
	return append(out, sqlGrid{"new york 31-day over 424 years", long, longSamples})
}

// openStartGrid is a New York day grid with no start time, sampled around local midnights back to 2001.
func openStartGrid(t *testing.T) (bucketGrid, []int64) {
	end := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	g := newBucketGridIn(mustLoad(t, "America/New_York"), nil, &end, secondsPerDay)
	var samples []int64
	for u := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); u < end.Unix(); u += 37*secondsPerDay + 3600 {
		samples = append(samples, u-1800, u, u+1800, u+4*3600+1800)
	}
	return g, samples
}

// longWindowGrid is the longest window a bucket_size override allows, 5000 buckets of 31 days, in a
// DST zone and reaching past both ends of the years logs can be in.
func longWindowGrid(t *testing.T) (bucketGrid, []int64) {
	start := time.Date(1931, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 5000*31)
	g := newBucketGridIn(mustLoad(t, "America/New_York"), &start, &end, 31*secondsPerDay)
	// Samples stay inside the years every dialect's timestamp type holds.
	var samples []int64
	for u := time.Date(1971, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); u < time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); u += 97*secondsPerDay + 5*3600 + 7 {
		samples = append(samples, u)
	}
	return g, samples
}

// Rows older than a year still land in their own local day when a histogram has no start time.
func TestBucketGridOpenStartCoversOlderRows(t *testing.T) {
	loc := mustLoad(t, "America/New_York")
	g, samples := openStartGrid(t)
	for _, u := range samples {
		want, _ := referenceBucket(loc, time.Unix(u, 0), secondsPerDay, u)
		require.Equal(t, want, g.startOf(u), "bucket of %s", time.Unix(u, 0).In(loc))
	}
}

// Offsets are worked out only for the years logs can be in, so even a window of centuries keeps the
// bucket SQL far below ClickHouse's 256 KiB default max_query_size.
func TestBucketGridSQLStaysSmall(t *testing.T) {
	g, _ := longWindowGrid(t)
	for _, dialect := range []string{"sqlite", "postgres", "mysql", "clickhouse"} {
		assert.Less(t, len(g.expr(dialect, "timestamp")), 64<<10, dialect)
	}
}

func assertGridSQL(t *testing.T, db *gorm.DB, dialect string, literal func(time.Time) string) {
	for _, c := range sqlGrids(t) {
		t.Run(c.name, func(t *testing.T) {
			g := c.grid
			samples := c.samples
			for len(samples) > 0 {
				n := min(len(samples), 150)
				chunk := samples[:n]
				samples = samples[n:]
				parts := make([]string, len(chunk))
				for i, u := range chunk {
					parts[i] = fmt.Sprintf("SELECT %d AS i, %s AS ts", i, literal(time.Unix(u, 0).UTC()))
				}
				query := fmt.Sprintf("SELECT i, %s AS b FROM (%s) samples ORDER BY i", g.expr(dialect, "ts"), strings.Join(parts, " UNION ALL "))
				var rows []struct {
					I int64 `gorm:"column:i"`
					B int64 `gorm:"column:b"`
				}
				require.NoError(t, db.Raw(query).Scan(&rows).Error)
				require.Len(t, rows, len(chunk))
				for _, r := range rows {
					u := chunk[r.I]
					require.Equal(t, g.startOf(u), r.B, "%s bucket of %s", dialect, time.Unix(u, 0).UTC())
				}
			}
		})
	}
}

func TestBucketGridSQLSQLite(t *testing.T) {
	store := newTestSQLiteStore(t)
	assertGridSQL(t, store.db, "sqlite", func(ts time.Time) string {
		return "'" + ts.Format("2006-01-02 15:04:05.000-07:00") + "'"
	})
}

func TestBucketGridSQLPostgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping")
	}
	assertGridSQL(t, db, "postgres", func(ts time.Time) string {
		return "TIMESTAMPTZ '" + ts.Format("2006-01-02 15:04:05.000-07:00") + "'"
	})
}

func TestBucketGridSQLClickHouse(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	assertGridSQL(t, ch.db, "clickhouse", func(ts time.Time) string {
		return "toDateTime64('" + ts.Format("2006-01-02 15:04:05.000") + "', 3, 'UTC')"
	})
}
