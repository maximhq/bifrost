package logstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestModelRoutingColumnsFilter pins that a log records the model router that
// took it, and that the router filters the log list from the raw table rather
// than the hourly view, which does not carry it.
func TestModelRoutingColumnsFilter(t *testing.T) {
	store, _ := newFanoutTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	row := func(id, router, routerName, tier string) {
		opt := func(v string) *string {
			if v == "" {
				return nil
			}
			return &v
		}
		cost := 1.0
		require.NoError(t, store.Create(ctx, &Log{
			ID: id, Timestamp: base, CreatedAt: base, Object: "chat_completion", Provider: "openai", Model: "m",
			Status: "success", Cost: &cost, TotalTokens: 10,
			ModelRouterID: opt(router), ModelRouterName: opt(routerName), ComplexityTier: opt(tier),
		}))
	}
	row("a", "support", "Support", "SIMPLE")
	row("b", "support", "Support", "COMPLEX")
	row("c", "general", "General", "SIMPLE")
	row("d", "", "", "")

	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	filters := SearchFilters{StartTime: &start, EndTime: &end}
	search := func(f SearchFilters) []string {
		res, err := store.SearchLogs(ctx, f, PaginationOptions{Limit: 10})
		require.NoError(t, err)
		ids := make([]string, 0, len(res.Logs))
		for _, l := range res.Logs {
			ids = append(ids, l.ID)
		}
		return ids
	}

	byRouter := filters
	byRouter.ModelRouterIDs = []string{"support"}
	assert.ElementsMatch(t, []string{"a", "b"}, search(byRouter))

	res, err := store.SearchLogs(ctx, byRouter, PaginationOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, res.Logs, 1)
	// The router columns are detail-only: the list row leaves them out and
	// the by-id read returns them.
	assert.Nil(t, res.Logs[0].ModelRouterName, "/api/logs leaves model_router_name to the detail read")
	got, err := store.FindByID(ctx, res.Logs[0].ID)
	require.NoError(t, err)
	require.NotNil(t, got.ModelRouterName)
	assert.Equal(t, "Support", *got.ModelRouterName)

	assert.False(t, canUseMatViewFilters(byRouter), "a router filter must not be served from the hourly view")

	// The Model Routers page ranks requests by router.
	assert.True(t, ValidRankingDimensions[RankingDimensionModelRouter], "the rankings endpoint accepts model_router")
	rankings, err := store.GetDimensionRankings(ctx, filters, RankingDimensionModelRouter)
	require.NoError(t, err)
	counts := make(map[string]int64, len(rankings.Rankings))
	names := make(map[string]string, len(rankings.Rankings))
	for _, entry := range rankings.Rankings {
		counts[entry.ID], names[entry.ID] = entry.TotalRequests, entry.Name
	}
	assert.Equal(t, map[string]int64{"support": 2, "general": 1}, counts, "a request no router took is not ranked")
	assert.Equal(t, "Support", names["support"])

	// A router's page splits its requests by tier: only that router's rows count.
	assert.True(t, ValidRankingDimensions[RankingDimensionComplexityTier], "the rankings endpoint accepts complexity_tier")
	tiers, err := store.GetDimensionRankings(ctx, byRouter, RankingDimensionComplexityTier)
	require.NoError(t, err)
	tierCounts := make(map[string]int64, len(tiers.Rankings))
	for _, entry := range tiers.Rankings {
		tierCounts[entry.ID] = entry.TotalRequests
	}
	assert.Equal(t, map[string]int64{"SIMPLE": 1, "COMPLEX": 1}, tierCounts, "another router's tiers are not counted")
}

// seedExpiredLogs inserts total rows where every keepEvery-th is fresh and the
// rest are 60 days old, each with a payload large enough to fill pages.
func seedExpiredLogs(t *testing.T, store *RDBLogStore, total, keepEvery int) {
	t.Helper()
	payload := strings.Repeat("x", 4000)
	old := time.Now().UTC().Add(-60 * 24 * time.Hour)
	fresh := time.Now().UTC()
	for i := 0; i < total; i += 500 {
		entries := make([]*Log, 500)
		for j := range entries {
			ts := old
			if (i+j)%keepEvery == 0 {
				ts = fresh
			}
			entries[j] = &Log{ID: fmt.Sprintf("id-%07d", i+j), Timestamp: ts, CreatedAt: ts, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion", InputHistory: payload}
		}
		require.NoError(t, store.BatchCreateIfNotExists(context.Background(), entries))
	}
}

func drainRetention(t *testing.T, store *RDBLogStore) {
	t.Helper()
	cutoff := time.Now().UTC().AddDate(0, 0, -30)
	for {
		n, err := store.DeleteLogsBatch(context.Background(), cutoff, 1000)
		require.NoError(t, err)
		if n == 0 {
			return
		}
	}
}

func dbFileSize(t *testing.T, store *RDBLogStore, path string) int64 {
	t.Helper()
	require.NoError(t, store.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error)
	st, err := os.Stat(path)
	require.NoError(t, err)
	return st.Size()
}

// TestSQLiteReclaimSpace_ShrinksFileAfterRetention pins issue #9738: on a new
// logs.db, retention deletes must be followed by a file that shrinks.
func TestSQLiteReclaimSpace_ShrinksFileAfterRetention(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	var mode int
	require.NoError(t, store.db.Raw("PRAGMA auto_vacuum").Scan(&mode).Error)
	require.Equal(t, 2, mode, "new databases must use auto_vacuum=INCREMENTAL")

	seedExpiredLogs(t, store, 20000, 10)
	peak := dbFileSize(t, store, path)
	drainRetention(t, store)
	require.Equal(t, peak, dbFileSize(t, store, path), "deletes alone must not shrink the file")

	var freeBefore int64
	require.NoError(t, store.db.Raw("PRAGMA freelist_count").Scan(&freeBefore).Error)
	released, err := store.ReclaimSpace(ctx, 500)
	require.NoError(t, err)
	require.Equal(t, freeBefore, released, "released pages are counted from incremental_vacuum itself")

	after := dbFileSize(t, store, path)
	require.Less(t, after, peak/5, "file should shrink to roughly the live data (peak=%d after=%d)", peak, after)

	var left, free int64
	require.NoError(t, store.db.Model(&Log{}).Count(&left).Error)
	require.EqualValues(t, 2000, left)
	require.NoError(t, store.db.Raw("PRAGMA freelist_count").Scan(&free).Error)
	require.Zero(t, free)
}

// TestSQLiteAutoVacuum_LegacyDatabaseIsMigrated pins that a file created before
// the change (auto_vacuum=NONE) is converted on open with a one-off VACUUM, keeps
// its data, and then shrinks after retention like a new file.
func TestSQLiteAutoVacuum_LegacyDatabaseIsMigrated(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	legacy, err := gorm.Open(sqlite.Open(path))
	require.NoError(t, err)
	require.NoError(t, legacy.Exec("CREATE TABLE legacy_marker (id INTEGER)").Error)
	require.NoError(t, legacy.Exec("INSERT INTO legacy_marker VALUES (42)").Error)
	sqlDB, err := legacy.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	var mode int
	require.NoError(t, store.db.Raw("PRAGMA auto_vacuum").Scan(&mode).Error)
	require.Equal(t, 2, mode, "an existing NONE database must be migrated to INCREMENTAL")
	var marker int
	require.NoError(t, store.db.Raw("SELECT id FROM legacy_marker").Scan(&marker).Error)
	require.Equal(t, 42, marker, "VACUUM must keep existing data")

	seedExpiredLogs(t, store, 5000, 10)
	peak := dbFileSize(t, store, path)
	drainRetention(t, store)
	released, err := store.ReclaimSpace(ctx, 500)
	require.NoError(t, err)
	require.Positive(t, released)
	require.Less(t, dbFileSize(t, store, path), peak/5)
}

// TestSQLiteAutoVacuum_CancelledContextStopsMigration pins that the one-off
// VACUUM of a legacy file follows the constructor context: a cancelled start
// returns the context error and leaves the file in NONE mode for the next start.
func TestSQLiteAutoVacuum_CancelledContextStopsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	legacy, err := gorm.Open(sqlite.Open(path))
	require.NoError(t, err)
	require.NoError(t, legacy.Exec("CREATE TABLE legacy_marker (id INTEGER)").Error)
	sqlDB, err := legacy.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.ErrorIs(t, err, context.Canceled)

	check, err := gorm.Open(sqlite.Open(path))
	require.NoError(t, err)
	checkDB, err := check.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = checkDB.Close() })
	var mode int
	require.NoError(t, check.Raw("PRAGMA auto_vacuum").Scan(&mode).Error)
	require.Zero(t, mode, "a cancelled start must not run the VACUUM")
}

// TestSQLiteReclaimSpace_ShrinksWithoutManualCheckpoint pins that ReclaimSpace
// itself checkpoints the WAL: the main file shrinks while the store stays open
// and no one else checkpoints.
func TestSQLiteReclaimSpace_ShrinksWithoutManualCheckpoint(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	seedExpiredLogs(t, store, 4000, 1000)
	drainRetention(t, store)
	peak := dbFileSize(t, store, path) // checkpoints, so the file holds the full peak

	released, err := store.ReclaimSpace(ctx, 500)
	require.NoError(t, err)
	require.Positive(t, released)

	st, err := os.Stat(path) // no checkpoint here
	require.NoError(t, err)
	require.Less(t, st.Size(), peak/2, "ReclaimSpace must leave the file shrunk (peak=%d after=%d)", peak, st.Size())
}

// TestSQLiteAutoVacuum_FullDatabaseKeepsFull pins that reopening a database in
// auto_vacuum=FULL does not switch it to INCREMENTAL, which would stop it
// shrinking on every commit.
func TestSQLiteAutoVacuum_FullDatabaseKeepsFull(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	full, err := gorm.Open(sqlite.Open(path))
	require.NoError(t, err)
	require.NoError(t, full.Exec("PRAGMA auto_vacuum = FULL").Error)
	require.NoError(t, full.Exec("CREATE TABLE legacy_marker (id INTEGER)").Error)
	sqlDB, err := full.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	var mode int
	require.NoError(t, store.db.Raw("PRAGMA auto_vacuum").Scan(&mode).Error)
	require.Equal(t, 1, mode)
}

// TestSQLiteDSN_NewConnectionReadsWhileWriterIsOpen pins that opening a new
// connection with the pool DSN needs no write lock: a reader must not wait on a
// transaction that is writing.
func TestSQLiteDSN_NewConnectionReadsWhileWriterIsOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	tx := store.db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { tx.Rollback() })
	now := time.Now().UTC()
	require.NoError(t, tx.Create(&Log{ID: "writer-open", Timestamp: now, CreatedAt: now, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion"}).Error)

	reader, err := gorm.Open(sqlite.Open(sqliteDSN(path, 100)))
	require.NoError(t, err)
	readerDB, err := reader.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = readerDB.Close() })

	var n int64
	require.NoError(t, reader.Model(&Log{}).Count(&n).Error)
	require.Zero(t, n)
}

// TestSQLiteReclaimSpace_EmptyFreelistDoesNotWaitForWriter pins that a reclaim
// with nothing to free returns at once instead of waiting for the write lock
// that incremental_vacuum would take while a writer holds a transaction open.
func TestSQLiteReclaimSpace_EmptyFreelistDoesNotWaitForWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	tx := store.db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { tx.Rollback() })
	now := time.Now().UTC()
	require.NoError(t, tx.Create(&Log{ID: "writer-open", Timestamp: now, CreatedAt: now, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion"}).Error)

	limited, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	released, err := store.ReclaimSpace(limited, 500)
	require.NoError(t, err)
	require.Zero(t, released)
	require.Less(t, time.Since(start), time.Second)
}

// TestSQLiteReclaimSpace_WALShrinksAfterBusyReclaim pins that a reclaim run
// while readers and writers are busy does not leave logs.db-wal at its peak:
// the pages it moves can grow the WAL far past its usual size, and once a later
// checkpoint resets it the file must be cut back to the journal size limit
// instead of staying that large until the store is closed.
func TestSQLiteReclaimSpace_WALShrinksAfterBusyReclaim(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "logs.db")
	walPath := path + "-wal"
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	var limit int64
	require.NoError(t, store.db.Raw("PRAGMA journal_size_limit").Scan(&limit).Error)
	require.EqualValues(t, sqliteJournalSizeLimit, limit, "every pooled connection must carry the journal size limit")

	seedExpiredLogs(t, store, 60000, 3)
	drainRetention(t, store)

	insert := func(id string) error {
		now := time.Now().UTC()
		return store.Create(ctx, &Log{ID: id, Timestamp: now, CreatedAt: now, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion", InputHistory: strings.Repeat("y", 2000)})
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var writerErr, readerErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := insert(fmt.Sprintf("during-%d", i)); err != nil {
				writerErr = err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			var n int64
			if err := store.db.Raw("SELECT count(*) FROM logs").Scan(&n).Error; err != nil {
				readerErr = err
				return
			}
		}
	}()
	// A read that stays open across the reclaim, like a slow dashboard query,
	// keeps every checkpoint from resetting the WAL until it ends.
	snapshot := store.db.Begin()
	require.NoError(t, snapshot.Error)
	var seen int64
	require.NoError(t, snapshot.Raw("SELECT count(*) FROM logs").Scan(&seen).Error)
	released, err := store.ReclaimSpace(ctx, 500)
	walPeak, statErr := os.Stat(walPath)
	snapshot.Rollback()
	close(stop)
	wg.Wait()
	require.NoError(t, err)
	require.NoError(t, writerErr)
	require.NoError(t, readerErr)
	require.Positive(t, released)
	require.NoError(t, statErr)
	require.Greater(t, walPeak.Size(), int64(sqliteJournalSizeLimit), "the reclaim must push the WAL past the limit for this test to mean anything")

	// Later traffic checkpoints the WAL through the auto-checkpoint and starts
	// writing it from the top again; that reset is where the file is cut back.
	for i := 0; i < 100; i++ {
		require.NoError(t, insert(fmt.Sprintf("after-%d", i)))
	}
	st, err := os.Stat(walPath)
	require.NoError(t, err)
	t.Logf("logs.db-wal: %d bytes at the reclaim, %d after", walPeak.Size(), st.Size())
	require.LessOrEqual(t, st.Size(), int64(sqliteJournalSizeLimit), "logs.db-wal stayed at %d bytes after the reclaim (peak %d)", st.Size(), walPeak.Size())
}

// BenchmarkSQLiteLogInsert measures one log insert on a pooled SQLite
// connection, the write path every request's log takes.
func BenchmarkSQLiteLogInsert(b *testing.B) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(b.TempDir(), "logs.db")}, testLogger{})
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close(ctx) })
	payload := strings.Repeat("x", 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := time.Now().UTC()
		if err := store.Create(ctx, &Log{ID: fmt.Sprintf("bench-%d", i), Timestamp: now, CreatedAt: now, Provider: "openai", Model: "gpt-4o", Status: "success", Object: "chat.completion", InputHistory: payload}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSQLiteUsageEventsDurableProjection(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/usage.db"
	open := func() (*RDBLogStore, func()) {
		t.Helper()
		store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: path}, testLogger{})
		require.NoError(t, err)
		sqlDB, err := store.db.DB()
		require.NoError(t, err)
		return store, func() { require.NoError(t, sqlDB.Close()) }
	}
	store, closeDB := open()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	log := func(id, status string, cost *float64) *Log {
		vk := "vk-a"
		return &Log{ID: id, Timestamp: base, CreatedAt: base, Object: "chat_completion", Provider: "openai", Model: "m", VirtualKeyID: &vk, SelectedKeyID: "key-a", Status: status, Cost: cost, PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6}
	}
	get := func(id string) *UsageEvent {
		t.Helper()
		event, err := store.GetUsageEvent(ctx, id)
		require.NoError(t, err)
		return event
	}
	require.NoError(t, store.Create(ctx, log("pending", "processing", nil)))
	_, err := store.GetUsageEvent(ctx, "pending")
	require.ErrorIs(t, err, ErrNotFound)
	zero := 0.0
	require.NoError(t, store.Update(ctx, "pending", map[string]any{"status": "success", "cost": zero}))
	require.Equal(t, &zero, get("pending").Cost)
	require.Equal(t, 6, get("pending").TotalTokens)
	require.Equal(t, "vk-a", *get("pending").VirtualKeyID)
	require.Equal(t, "key-a", *get("pending").SelectedKeyID)
	require.NoError(t, store.Create(ctx, log("cancelled", "cancelled", nil)))
	require.Equal(t, "cancelled", get("cancelled").Status)
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{log("batch", "error", nil), log("pending", "error", nil)}))
	require.Nil(t, get("batch").Cost)
	require.Equal(t, "success", get("pending").Status)
	require.NoError(t, store.BatchUpdate(ctx, []*Log{{ID: "batch", Status: "success", Provider: "anthropic", Model: "new"}}))
	require.Equal(t, "anthropic", get("batch").Provider)
	require.NoError(t, store.BulkUpdateCost(ctx, map[string]CostUpdate{"batch": {Total: 1.25, Input: 1, Output: .25}}))
	require.Equal(t, 1.25, *get("batch").Cost)
	require.Equal(t, 1.0, get("batch").InputCost)
	NewLogsCleaner(store, CleanerConfig{RetentionDays: 7}, testLogger{}).cleanupOldLogs(ctx)
	_, err = store.FindByID(ctx, "batch")
	require.Error(t, err)
	require.Equal(t, "anthropic", get("batch").Provider)
	err = store.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(log("rolled-back", "success", nil)).Error; err != nil {
			return err
		}
		return errors.New("rollback")
	})
	require.EqualError(t, err, "rollback")
	_, err = store.GetUsageEvent(ctx, "rolled-back")
	require.ErrorIs(t, err, ErrNotFound)
	closeDB()
	store, closeDB = open()
	defer closeDB()
	require.Equal(t, 1.25, *get("batch").Cost)
	require.NoError(t, store.db.Exec("DROP TRIGGER logs_usage_events_insert").Error)
	require.NoError(t, store.db.Exec("DROP TRIGGER logs_usage_events_update").Error)
	require.NoError(t, store.Create(ctx, log("legacy", "success", nil)))
	_, err = store.GetUsageEvent(ctx, "legacy")
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, store.db.Exec("DELETE FROM migrations WHERE id = ?", "logs_sqlite_usage_events_v1").Error)
	require.NoError(t, migrationSQLiteUsageEvents(ctx, store.db, testLogger{}))
	require.Nil(t, get("legacy").Cost)
	require.Equal(t, "m", get("legacy").Model)
	require.NoError(t, migrationSQLiteUsageEvents(ctx, store.db, testLogger{}))
	var count int64
	require.NoError(t, store.db.Table("usage_events").Where("log_id = ?", "legacy").Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, store.CreateIfNotExists(ctx, log("single", "error", nil)))
	require.NoError(t, store.CreateIfNotExists(ctx, log("single", "success", &zero)))
	require.Equal(t, "error", get("single").Status)
	require.Nil(t, get("single").Cost)
	require.NoError(t, store.Update(ctx, "single", map[string]any{"status": "success", "cost": zero}))
	require.Equal(t, &zero, get("single").Cost)
}
