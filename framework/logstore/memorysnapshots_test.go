package logstore

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forEachMemorySnapshotStore runs test against every backend, built the way
// production builds it, so memory_snapshots exists only if the migration that
// creates it is registered. Postgres and ClickHouse skip when unreachable.
func forEachMemorySnapshotStore(t *testing.T, test func(t *testing.T, store LogStore)) {
	t.Run("sqlite", func(t *testing.T) {
		store, err := newSqliteLogStore(context.Background(), &SQLiteConfig{
			Path: filepath.Join(t.TempDir(), "snapshots.db"),
		}, testLogger{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close(context.Background()) })
		test(t, store)
	})
	t.Run("postgres", func(t *testing.T) {
		db := trySetupPostgresDB(t)
		if db == nil {
			t.Skip("Postgres not available")
		}
		dropAllManagedMatViews(db)
		tables := append([]string{"mcp_tool_logs", "async_jobs", "webhook_deliveries", "logs", "memory_snapshots"}, warpTopicTables...)
		for _, table := range tables {
			require.NoError(t, db.Exec("DROP TABLE IF EXISTS "+table+" CASCADE").Error)
		}
		require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("DELETE FROM migrations").Error)
		require.NoError(t, triggerMigrations(context.Background(), db, testLogger{}))
		test(t, &RDBLogStore{db: db, logger: testLogger{}})
	})
	t.Run("clickhouse", func(t *testing.T) {
		store := trySetupClickHouseStore(t)
		require.NoError(t, store.db.Exec("TRUNCATE TABLE memory_snapshots").Error)
		test(t, store)
	})
}

// memorySnapshotTestTime is a fixed instant with a millisecond part, so a
// backend that dropped sub-second precision would show it.
func memorySnapshotTestTime() time.Time {
	return time.Date(2026, 9, 1, 12, 0, 0, 250_000_000, time.UTC)
}

// testMemorySnapshot builds a snapshot of node observed at at, with two
// structures whose sizes derive from rss so rows can be told apart.
func testMemorySnapshot(t *testing.T, node string, at time.Time, rss int64) *MemorySnapshot {
	t.Helper()
	structures := []MemoryStructure{
		{Name: "virtual_keys", Kind: "collection", Entries: rss / 10, Bytes: rss / 2, SizeEstimated: true},
		{Name: "mcp_clients", Kind: "table", Entries: 3},
	}
	encoded, err := EncodeMemoryStructures(structures)
	require.NoError(t, err)
	return &MemorySnapshot{
		NodeID: node, ObservedAt: at, IntervalSeconds: 60,
		RSSBytes: rss, HeapInuseBytes: rss / 2, MemoryLimitBytes: 8 << 30, MemoryLimitSource: "cgroup_v2",
		DataBytes: rss / 2, Entries: rss/10 + 3, Structures: encoded,
	}
}

// insertMemorySnapshots writes the snapshots one by one.
func insertMemorySnapshots(t *testing.T, store LogStore, snapshots ...*MemorySnapshot) {
	t.Helper()
	for _, snapshot := range snapshots {
		require.NoError(t, store.InsertMemorySnapshot(context.Background(), snapshot))
	}
}

// memorySnapshotRSS lists each snapshot's RSSBytes, which the tests use as a
// row's identity.
func memorySnapshotRSS(snapshots []MemorySnapshot) []int64 {
	out := make([]int64, len(snapshots))
	for i, snapshot := range snapshots {
		out[i] = snapshot.RSSBytes
	}
	return out
}

// Structures are written as compact arrays and read back exactly, counts past
// the 2^53 a float64 holds exactly included.
func TestMemoryStructuresCodecRoundTrip(t *testing.T) {
	huge := int64(1)<<60 + 1
	structures := []MemoryStructure{
		{Name: "virtual_keys", Kind: "collection", Entries: huge, Bytes: huge + 2, SizeEstimated: true},
		{Name: `quoted "name"`, Kind: "table", Entries: 7, Bytes: 0, SizeEstimated: false},
	}
	encoded, err := EncodeMemoryStructures(structures)
	require.NoError(t, err)
	assert.Equal(t, `[["virtual_keys","collection",1152921504606846977,1152921504606846979,1],["quoted \"name\"","table",7,0,0]]`, encoded)

	decoded, err := DecodeMemoryStructures(encoded)
	require.NoError(t, err)
	assert.Equal(t, structures, decoded)

	empty, err := EncodeMemoryStructures(nil)
	require.NoError(t, err)
	decoded, err = DecodeMemoryStructures(empty)
	require.NoError(t, err)
	assert.Empty(t, decoded)

	decoded, err = DecodeMemoryStructures("")
	require.NoError(t, err)
	assert.Nil(t, decoded, "a snapshot read without its structures decodes to none")

	decoded, err = DecodeMemoryStructures(`[["pool","interned",4,64,1,"a field added later"]]`)
	require.NoError(t, err)
	assert.Equal(t, []MemoryStructure{{Name: "pool", Kind: "interned", Entries: 4, Bytes: 64, SizeEstimated: true}}, decoded)

	_, err = DecodeMemoryStructures(`[["pool","interned",4]]`)
	assert.Error(t, err, "a structure missing fields is refused")
	_, err = DecodeMemoryStructures(`[["pool","interned",4.5,64,1]]`)
	assert.Error(t, err, "a count that is not an integer is refused")
}

// The newest snapshot at or before an instant comes back whole; before the
// node's first snapshot there is none, and another node's never answers.
func TestLatestMemorySnapshot(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		t0 := memorySnapshotTestTime()
		first := testMemorySnapshot(t, "node-a", t0, 1000)
		second := testMemorySnapshot(t, "node-a", t0.Add(5*time.Minute), 2000)
		third := testMemorySnapshot(t, "node-a", t0.Add(10*time.Minute), 3000)
		other := testMemorySnapshot(t, "node-b", t0.Add(6*time.Minute), 9000)
		insertMemorySnapshots(t, store, first, second, third, other)

		none, err := store.LatestMemorySnapshot(ctx, "node-a", t0.Add(-time.Millisecond))
		require.NoError(t, err)
		assert.Nil(t, none, "nothing before the node's first snapshot")

		atMark, err := store.LatestMemorySnapshot(ctx, "node-a", t0.Add(5*time.Minute))
		require.NoError(t, err)
		require.NotNil(t, atMark)
		assert.Equal(t, int64(2000), atMark.RSSBytes, "a snapshot taken exactly at the instant counts")
		assert.Equal(t, second.ID, atMark.ID)
		assert.True(t, atMark.ObservedAt.Equal(t0.Add(5*time.Minute)), "observed at %s", atMark.ObservedAt)
		assert.Equal(t, 60, atMark.IntervalSeconds)
		assert.Equal(t, int64(1000), atMark.HeapInuseBytes)
		assert.Equal(t, int64(8<<30), atMark.MemoryLimitBytes)
		assert.Equal(t, "cgroup_v2", atMark.MemoryLimitSource)
		assert.Equal(t, int64(1000), atMark.DataBytes)
		assert.Equal(t, int64(203), atMark.Entries)
		structures, err := DecodeMemoryStructures(atMark.Structures)
		require.NoError(t, err)
		assert.Equal(t, []MemoryStructure{
			{Name: "virtual_keys", Kind: "collection", Entries: 200, Bytes: 1000, SizeEstimated: true},
			{Name: "mcp_clients", Kind: "table", Entries: 3},
		}, structures)

		between, err := store.LatestMemorySnapshot(ctx, "node-a", t0.Add(7*time.Minute))
		require.NoError(t, err)
		require.NotNil(t, between)
		assert.Equal(t, int64(2000), between.RSSBytes, "the newest before the instant, not node-b's newer one")

		latest, err := store.LatestMemorySnapshot(ctx, "node-a", t0.Add(24*time.Hour))
		require.NoError(t, err)
		require.NotNil(t, latest)
		assert.Equal(t, int64(3000), latest.RSSBytes)

		unknown, err := store.LatestMemorySnapshot(ctx, "", t0.Add(24*time.Hour))
		require.NoError(t, err)
		assert.Nil(t, unknown, "a node with no snapshots has none")
	})
}

// Every node with a snapshot in the window is listed by ID, the unnamed node
// of a single-node gateway included, each with its first and newest snapshot
// there. Snapshots outside the window do not count.
func TestListMemorySnapshotNodes(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		t0 := memorySnapshotTestTime()
		start, end := t0, t0.Add(time.Hour)

		before := testMemorySnapshot(t, "", t0.Add(-time.Minute), 1)
		single1 := testMemorySnapshot(t, "", t0, 100)
		single2 := testMemorySnapshot(t, "", t0.Add(30*time.Minute), 200)
		single2.IntervalSeconds = 300
		a1 := testMemorySnapshot(t, "node-a", t0.Add(10*time.Minute), 300)
		a2 := testMemorySnapshot(t, "node-a", t0.Add(time.Hour), 400)
		a2.MemoryLimitBytes = 4 << 30
		after := testMemorySnapshot(t, "node-a", t0.Add(time.Hour+time.Minute), 2)
		b1 := testMemorySnapshot(t, "node-b", t0.Add(20*time.Minute), 500)
		gone := testMemorySnapshot(t, "node-c", t0.Add(-2*time.Hour), 600)
		insertMemorySnapshots(t, store, before, single1, single2, a1, a2, after, b1, gone)

		nodes, err := store.ListMemorySnapshotNodes(ctx, start, end)
		require.NoError(t, err)
		require.Len(t, nodes, 3)

		assert.Equal(t, "", nodes[0].NodeID)
		assert.True(t, nodes[0].FirstSeenAt.Equal(t0), "first seen %s", nodes[0].FirstSeenAt)
		assert.True(t, nodes[0].LastSeenAt.Equal(t0.Add(30*time.Minute)), "last seen %s", nodes[0].LastSeenAt)
		assert.Equal(t, 300, nodes[0].LastIntervalSeconds)
		assert.Equal(t, int64(200), nodes[0].LastRSSBytes)
		assert.Equal(t, int64(100), nodes[0].LastDataBytes)
		assert.Equal(t, int64(8<<30), nodes[0].LastMemoryLimitBytes)

		assert.Equal(t, "node-a", nodes[1].NodeID)
		assert.True(t, nodes[1].FirstSeenAt.Equal(t0.Add(10*time.Minute)), "first seen %s", nodes[1].FirstSeenAt)
		assert.True(t, nodes[1].LastSeenAt.Equal(t0.Add(time.Hour)), "the window's end is inclusive, got %s", nodes[1].LastSeenAt)
		assert.Equal(t, int64(400), nodes[1].LastRSSBytes)
		assert.Equal(t, int64(4<<30), nodes[1].LastMemoryLimitBytes, "each node reports its own newest limit")

		assert.Equal(t, "node-b", nodes[2].NodeID)
		assert.True(t, nodes[2].FirstSeenAt.Equal(nodes[2].LastSeenAt), "one snapshot is both first and newest")
		assert.Equal(t, int64(500), nodes[2].LastRSSBytes)

		empty, err := store.ListMemorySnapshotNodes(ctx, t0.Add(48*time.Hour), t0.Add(49*time.Hour))
		require.NoError(t, err)
		assert.Empty(t, empty)
	})
}

// A series past maxPoints keeps the newest snapshot in each of maxPoints equal
// buckets of the window, oldest first; one that fits comes back whole. The
// structures are read only when asked for.
func TestMemorySnapshotSeries(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		t0 := memorySnapshotTestTime()
		start, end := t0, t0.Add(20*time.Minute)
		// One snapshot a minute, each half a minute into its minute, so none
		// sits on a bucket boundary.
		for i := range 20 {
			insertMemorySnapshots(t, store, testMemorySnapshot(t, "node-a", t0.Add(30*time.Second+time.Duration(i)*time.Minute), int64(1000+i)))
		}
		insertMemorySnapshots(t, store,
			testMemorySnapshot(t, "node-b", t0.Add(5*time.Minute), 9000),
			testMemorySnapshot(t, "node-a", t0.Add(25*time.Minute), 9001))

		// Five buckets of four minutes: the newest in each is minute 3, 7, 11,
		// 15 and 19.
		thinned, err := store.MemorySnapshotSeries(ctx, "node-a", start, end, 5, false)
		require.NoError(t, err)
		assert.Equal(t, []int64{1003, 1007, 1011, 1015, 1019}, memorySnapshotRSS(thinned))
		for _, snapshot := range thinned {
			assert.Empty(t, snapshot.Structures, "structures are left out unless asked for")
			assert.Equal(t, 60, snapshot.IntervalSeconds)
			assert.Equal(t, snapshot.RSSBytes/2, snapshot.DataBytes)
			assert.NotEmpty(t, snapshot.ID)
		}

		withStructures, err := store.MemorySnapshotSeries(ctx, "node-a", start, end, 5, true)
		require.NoError(t, err)
		require.Len(t, withStructures, 5)
		for _, snapshot := range withStructures {
			structures, err := DecodeMemoryStructures(snapshot.Structures)
			require.NoError(t, err)
			require.Len(t, structures, 2)
			assert.Equal(t, snapshot.RSSBytes/10, structures[0].Entries)
		}

		whole, err := store.MemorySnapshotSeries(ctx, "node-a", start, end, 100, false)
		require.NoError(t, err)
		want := make([]int64, 20)
		for i := range want {
			want[i] = int64(1000 + i)
		}
		assert.Equal(t, want, memorySnapshotRSS(whole), "a series that fits is not thinned")
		for i := 1; i < len(whole); i++ {
			assert.True(t, whole[i-1].ObservedAt.Before(whole[i].ObservedAt), "oldest first")
		}

		one, err := store.MemorySnapshotSeries(ctx, "node-a", start, end, 1, false)
		require.NoError(t, err)
		assert.Equal(t, []int64{1019}, memorySnapshotRSS(one), "one point is the window's newest")

		none, err := store.MemorySnapshotSeries(ctx, "node-c", start, end, 5, false)
		require.NoError(t, err)
		assert.Empty(t, none)

		_, err = store.MemorySnapshotSeries(ctx, "node-a", start, end, 0, false)
		assert.Error(t, err, "maxPoints must be positive")
	})
}

// The retention delete removes only snapshots written before the cutoff,
// drained the way LogsCleaner drains: until a batch comes back short.
func TestDeleteMemorySnapshotsBatch(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Millisecond)
		cutoff := now.AddDate(0, 0, -7)
		for i := range 5 {
			old := testMemorySnapshot(t, "node-a", now.AddDate(0, 0, -10).Add(time.Duration(i)*time.Second), int64(i))
			old.CreatedAt = old.ObservedAt
			insertMemorySnapshots(t, store, old)
		}
		for i := range 2 {
			fresh := testMemorySnapshot(t, "node-a", now.AddDate(0, 0, -2).Add(time.Duration(i)*time.Second), int64(100+i))
			fresh.CreatedAt = fresh.ObservedAt
			insertMemorySnapshots(t, store, fresh)
		}
		count, err := store.MemorySnapshotRowCount(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(7), count)

		drain := func() int64 {
			const batch = 2
			var total int64
			for range 10 {
				deleted, err := store.DeleteMemorySnapshotsBatch(ctx, cutoff, batch)
				require.NoError(t, err)
				total += deleted
				if deleted != batch {
					return total
				}
			}
			t.Fatal("retention never finished")
			return total
		}
		assert.EqualValues(t, 5, drain())
		count, err = store.MemorySnapshotRowCount(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(2), count)
		left, err := store.MemorySnapshotSeries(ctx, "node-a", now.AddDate(0, 0, -30), now, 100, false)
		require.NoError(t, err)
		assert.Equal(t, []int64{100, 101}, memorySnapshotRSS(left))

		assert.Zero(t, drain(), "a second pass finds nothing")
	})
}

// The cleaner expires memory snapshots on their own retention, whatever the
// logs' is, and a changed snapshot retention applies from the next pass.
func TestLogsCleanerExpiresMemorySnapshotsOnTheirOwnRetention(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Millisecond)
		snapshotAt := func(days int, rss int64) *MemorySnapshot {
			snapshot := testMemorySnapshot(t, "node-a", now.AddDate(0, 0, -days), rss)
			snapshot.CreatedAt = snapshot.ObservedAt
			return snapshot
		}
		insertMemorySnapshots(t, store, snapshotAt(10, 10), snapshotAt(3, 3))
		oldLog := now.AddDate(0, 0, -10)
		require.NoError(t, store.Create(ctx, &Log{
			ID: "log-10-days", Timestamp: oldLog, CreatedAt: oldLog,
			Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "success",
		}))
		remaining := func() []int64 {
			t.Helper()
			left, err := store.MemorySnapshotSeries(ctx, "node-a", now.AddDate(0, 0, -30), now, 100, false)
			require.NoError(t, err)
			return memorySnapshotRSS(left)
		}

		// Logs kept one day, snapshots thirty: the log goes, both snapshots stay.
		cleaner := NewLogsCleaner(store, CleanerConfig{RetentionDays: 1, MemorySnapshotRetentionDays: 30}, testLogger{})
		cleaner.cleanupOldLogs(ctx)
		present, err := store.IsLogEntryPresent(ctx, "log-10-days")
		require.NoError(t, err)
		assert.False(t, present, "the log is past the logs retention")
		assert.Equal(t, []int64{10, 3}, remaining(), "snapshots keep their own retention")

		// The default snapshot retention, seven days, drops only the older one.
		cleaner.UpdateMemorySnapshotRetentionDays(0)
		cleaner.cleanupOldLogs(ctx)
		assert.Equal(t, []int64{3}, remaining())

		// A shorter retention applies from the next pass.
		cleaner.UpdateMemorySnapshotRetentionDays(2)
		cleaner.cleanupOldLogs(ctx)
		assert.Empty(t, remaining())
	})
}

// The migration creates memory_snapshots with its two indexes, is registered
// for every SQL store, and runs again as a no-op.
func TestMigrationAddMemorySnapshotsTable(t *testing.T) {
	registered := false
	for _, step := range logstoreMigrationSteps {
		registered = registered || slices.Contains(step.IDs, "logs_add_memory_snapshots_table")
	}
	require.True(t, registered, "logs_add_memory_snapshots_table is not registered in logstoreMigrationSteps")

	db := newRunStepsTestDB(t)
	ctx := context.Background()
	require.NoError(t, migrationAddMemorySnapshotsTable(ctx, db, testLogger{}))
	require.NoError(t, migrationAddMemorySnapshotsTable(ctx, db, testLogger{}))
	assert.True(t, db.Migrator().HasTable(&MemorySnapshot{}))
	assert.True(t, db.Migrator().HasIndex(&MemorySnapshot{}, "idx_memory_snapshots_node_observed_at"))
	assert.True(t, db.Migrator().HasIndex(&MemorySnapshot{}, "idx_memory_snapshots_created_at"))
}

// The TTL reconcile succeeds on every backend; on ClickHouse it sets the
// table's TTL from the retention, and a retention below 1 leaves it as it is.
func TestReconcileMemorySnapshotTTL(t *testing.T) {
	forEachMemorySnapshotStore(t, func(t *testing.T, store LogStore) {
		ctx := context.Background()
		ch, isClickHouse := store.(*ClickHouseLogStore)
		if isClickHouse {
			t.Cleanup(func() {
				if strings.Contains(chEngineFull(t, ch.db, "memory_snapshots"), "TTL ") {
					_ = ch.db.Exec("ALTER TABLE `memory_snapshots` REMOVE TTL").Error
				}
			})
		}
		require.NoError(t, store.ReconcileMemorySnapshotTTL(ctx, 7))
		require.NoError(t, store.ReconcileMemorySnapshotTTL(ctx, 0))
		if !isClickHouse {
			return
		}
		days, ok := chTTLDaysFromEngineFull(chEngineFull(t, ch.db, "memory_snapshots"))
		require.True(t, ok, "memory_snapshots carries a managed TTL")
		assert.Equal(t, 7, days, "a retention below 1 leaves the TTL as it is")
	})
}
