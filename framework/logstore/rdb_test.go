package logstore

import (
	"context"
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
// took it, that a list row names it, and that a router filter keeps the hourly
// view's aggregates, which carry the router.
func TestModelRoutingColumnsFilter(t *testing.T) {
	store, db := newFanoutTestStore(t)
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
	// The logs table shows the router, so a list row carries its id and name,
	// as the by-id read does.
	require.NotNil(t, res.Logs[0].ModelRouterName, "/api/logs names the router on a list row")
	assert.Equal(t, "Support", *res.Logs[0].ModelRouterName)
	got, err := store.FindByID(ctx, res.Logs[0].ID)
	require.NoError(t, err)
	require.NotNil(t, got.ModelRouterName)
	assert.Equal(t, "Support", *got.ModelRouterName)

	assert.True(t, canUseMatViewFilters(byRouter), "a router filter is served from the hourly view, which carries model_router_id")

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

	// The same logged IDs can appear in another dimension. Neither its SQL
	// nor its rows change, even with the router mapping on the context.
	groups := make(RouterRankingGroups)
	groups.Add("support", []string{"support", "general"})
	groups.Add("SIMPLE", []string{"SIMPLE", "COMPLEX"})
	grouped := WithRouterRankingGroups(ctx, groups)
	capture := hfCaptureQueries(t, db)
	for _, dim := range []RankingDimension{RankingDimensionModelRouter, RankingDimensionComplexityTier} {
		offset := len(capture.snapshot())
		plain, err := store.GetDimensionRankings(ctx, filters, dim)
		require.NoError(t, err)
		baseline := capture.snapshot()[offset:]
		require.Len(t, baseline, 2, "one grouped read per period")
		got, err := store.GetDimensionRankings(grouped, filters, dim)
		require.NoError(t, err)
		queries := capture.snapshot()[offset+len(baseline):]
		require.Len(t, queries, len(baseline))
		if dim == RankingDimensionModelRouter {
			require.Len(t, got.Rankings, 1)
			require.EqualValues(t, 3, got.Rankings[0].TotalRequests)
			require.False(t, got.Rankings[0].Trend.HasPreviousPeriod)
		} else {
			require.Equal(t, plain, got)
			require.Equal(t, baseline, queries)
		}
	}
}

// TestModelRouterReadsLogsFromBeforeRouters pins how a log written before model routers replaced
// routing rules (or by a node still on that release) reads: a row with no router is filtered,
// ranked and listed under its routing rule, which the router it became kept as its id or lists in
// its meta, and reads as stored. Nothing is written to the logs table; a row that has both keeps
// its router.
func TestModelRouterReadsLogsFromBeforeRouters(t *testing.T) {
	store, _ := newFanoutTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	cost := 1.0
	rowAt := func(id string, at time.Time, cols map[string]any) {
		require.NoError(t, store.Create(ctx, &Log{
			ID: id, Timestamp: at, CreatedAt: at, Object: "chat_completion", Provider: "openai", Model: "m",
			Status: "success", Cost: &cost, TotalTokens: 10,
		}))
		// The routing rule columns are read only, so the release before routers is played by SQL.
		for column, value := range cols {
			require.NoError(t, store.db.Exec("UPDATE logs SET "+column+" = ? WHERE id = ?", value, id).Error)
		}
	}
	row := func(id string, cols map[string]any) { rowAt(id, base, cols) }
	// Written by the release before routers: the rule only.
	row("req-1001", map[string]any{"routing_rule_id": "eu-azure", "routing_rule_name": "EU to Azure"})
	row("req-1002", map[string]any{"routing_rule_id": "tier-medium", "routing_rule_name": "Medium tier"})
	// A rule and a v2.6 router both acted: the router decided last.
	row("req-1003", map[string]any{"routing_rule_id": "eu-azure", "routing_rule_name": "EU to Azure", "model_router_id": "support", "model_router_name": "Support desk"})
	// Written since: the router only.
	row("req-2001", map[string]any{"model_router_id": "tier-simple", "model_router_name": "Simple tier"})
	row("req-2002", map[string]any{"model_router_id": "eu-azure", "model_router_name": "EU to Azure"})

	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	search := func(routers, ruleIDs []string) []string {
		res, err := store.SearchLogs(ctx, SearchFilters{StartTime: &start, EndTime: &end, ModelRouterIDs: routers, RoutingRuleIDs: ruleIDs}, PaginationOptions{Limit: 10})
		require.NoError(t, err)
		ids := make([]string, 0, len(res.Logs))
		for _, l := range res.Logs {
			ids = append(ids, l.ID)
		}
		return ids
	}
	// The caller names each router with the rules in its meta, which hold its own id when it kept one.
	assert.ElementsMatch(t, []string{"req-1001", "req-2002"}, search([]string{"eu-azure"}, []string{"eu-azure"}), "a rule that kept its id: its old rows and the router's new ones")
	assert.ElementsMatch(t, []string{"req-1002", "req-2001"}, search([]string{"tier-simple"}, []string{"tier-simple", "tier-medium"}),
		"a merged router takes the rows of every rule in its meta")
	assert.ElementsMatch(t, []string{"req-1003"}, search([]string{"support"}, nil), "a router never made from a rule: its rows only")
	assert.ElementsMatch(t, []string{"req-1002"}, search(nil, []string{"tier-medium"}), "a rule on its own matches the rows that name it")

	// The list reads a router's rule rows only when one of them falls in its window, and lists the
	// same rows, and counts them the same, either way. A request ID is looked up outside the window.
	rowAt("req-0901", base.Add(-48*time.Hour), map[string]any{"routing_rule_id": "eu-azure", "routing_rule_name": "EU to Azure"})
	rowAt("req-2003", base.Add(30*time.Hour), map[string]any{"model_router_id": "eu-azure", "model_router_name": "EU to Azure"})
	euAzure := func(from, to time.Time, requestID string) SearchFilters {
		return SearchFilters{StartTime: &from, EndTime: &to, RequestID: requestID, ModelRouterIDs: []string{"eu-azure"}, RoutingRuleIDs: []string{"eu-azure"}}
	}
	list := func(f SearchFilters) ([]string, int64) {
		res, err := store.SearchLogs(ctx, f, PaginationOptions{Limit: 10})
		require.NoError(t, err)
		ids := make([]string, 0, len(res.Logs))
		for _, l := range res.Logs {
			ids = append(ids, l.ID)
		}
		return ids, res.Pagination.TotalCount
	}
	later := euAzure(base.Add(29*time.Hour), base.Add(31*time.Hour), "")
	assert.Nil(t, store.routerFilterForRawReads(ctx, later).RoutingRuleIDs, "no rule row in the window: the router column alone")
	ids, total := list(later)
	assert.Equal(t, []string{"req-2003"}, ids)
	assert.EqualValues(t, 1, total)
	earlier := euAzure(base.Add(-49*time.Hour), base.Add(-47*time.Hour), "")
	assert.Equal(t, []string{"eu-azure"}, store.routerFilterForRawReads(ctx, earlier).RoutingRuleIDs, "a rule row in the window keeps the rules")
	ids, total = list(earlier)
	assert.Equal(t, []string{"req-0901"}, ids)
	assert.EqualValues(t, 1, total)
	ids, _ = list(euAzure(start, end, "req-0901"))
	assert.Equal(t, []string{"req-0901"}, ids, "a request ID lookup finds a rule row outside the window")

	// A row reads as stored, on the list and by id: its rule, and no router. Where logs are shown
	// (the logs API, Warp) such a row is shown under its router.
	got, err := store.FindByID(ctx, "req-1002")
	require.NoError(t, err)
	assert.Nil(t, got.ModelRouterID, "a row from before routers reads with no router")
	require.NotNil(t, got.RoutingRuleID)
	assert.Equal(t, "tier-medium", *got.RoutingRuleID)
	assert.Equal(t, "Medium tier", *got.RoutingRuleName)
	res, err := store.SearchLogs(ctx, SearchFilters{StartTime: &start, EndTime: &end, RoutingRuleIDs: []string{"tier-medium"}}, PaginationOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, res.Logs, 1)
	assert.Nil(t, res.Logs[0].ModelRouterID, "a list row reads the same")
	assert.Equal(t, "tier-medium", *res.Logs[0].RoutingRuleID)

	type storedRouting struct{ ModelRouterID, RoutingRuleID, RoutingRuleName *string }
	routingOf := func(id string) storedRouting {
		var row storedRouting
		require.NoError(t, store.db.Model(&Log{}).Select("model_router_id", "routing_rule_id", "routing_rule_name").Where("id = ?", id).Scan(&row).Error)
		return row
	}
	require.NoError(t, store.Update(ctx, "req-1002", map[string]any{"status": "success", "routing_rule_id": "changed", "routing_rule_name": "Changed"}))
	updated := routingOf("req-1002")
	assert.Nil(t, updated.ModelRouterID, "an update never writes a router")
	assert.Equal(t, "tier-medium", *updated.RoutingRuleID, "and never changes a row's rule")

	// A store that updates a row by inserting it again (as ClickHouse does) writes it as it was
	// read, which is as it was stored: no router, and its rule.
	again := *got
	again.ID = "req-1002-again"
	again.Timestamp = base.Add(-24 * time.Hour) // outside the window the ranking below reads
	require.NoError(t, store.db.Session(&gorm.Session{SkipHooks: true}).Create(&again).Error)
	written := routingOf("req-1002-again")
	assert.Nil(t, written.ModelRouterID, "no router is written")
	require.NotNil(t, written.RoutingRuleID)
	assert.Equal(t, "tier-medium", *written.RoutingRuleID, "the rule is inserted again")
	assert.Equal(t, "Medium tier", *written.RoutingRuleName)

	// The router ranking and the filter list read the same way.
	rankings, err := store.GetDimensionRankings(ctx, SearchFilters{StartTime: &start, EndTime: &end}, RankingDimensionModelRouter)
	require.NoError(t, err)
	counts := map[string]int64{}
	for _, entry := range rankings.Rankings {
		counts[entry.ID] = entry.TotalRequests
	}
	assert.Equal(t, map[string]int64{"eu-azure": 2, "tier-medium": 1, "support": 1, "tier-simple": 1}, counts,
		"ranked by router, else rule; the handler adds a merged rule's rows to its router")
	pairs, err := store.GetDistinctKeyPairs(ctx, ModelRouterOrRuleID, ModelRouterOrRuleName, 10, "")
	require.NoError(t, err)
	listed := map[string]string{}
	for _, p := range pairs {
		listed[p.ID] = p.Name
	}
	assert.Equal(t, map[string]string{"eu-azure": "EU to Azure", "tier-medium": "Medium tier", "support": "Support desk", "tier-simple": "Simple tier"}, listed)
}

// TestModelRouterFilterListReadsItsMatView checks that on Postgres the model router filter list is
// served by mv_filter_model_routers, like every other filter list, reading each log's router, else
// its routing rule: it still lists every value once the logs are gone, until the next refresh.
func TestModelRouterFilterListReadsItsMatView(t *testing.T) {
	store, db := setupPerfTestDB(t)
	store.matViewsReady.Store(true)
	ctx := context.Background()
	now := time.Now().UTC()
	insert := func(id, ruleID, ruleName, routerID, routerName string) {
		nz := func(s string) any {
			if s == "" {
				return nil
			}
			return s
		}
		require.NoError(t, db.Exec(`
			INSERT INTO logs (id, timestamp, object_type, provider, model, status, routing_rule_id, routing_rule_name, model_router_id, model_router_name, created_at)
			VALUES (?, ?, 'chat_completion', 'openai', 'gpt-4', 'success', ?, ?, ?, ?, ?)`,
			id, now, nz(ruleID), nz(ruleName), nz(routerID), nz(routerName), now).Error)
	}
	insert("req-1001", "eu-azure", "EU to Azure", "", "")                    // the release before routers: the rule only
	insert("req-1003", "eu-azure", "EU to Azure", "support", "Support desk") // a rule and a router: the router decided last
	insert("req-2001", "", "", "tier-simple", "Simple tier")                 // since routers: the router only
	refreshTestMatViews(t, db)
	require.NoError(t, db.Exec("DELETE FROM logs").Error)

	pairs, err := store.GetDistinctKeyPairs(ctx, ModelRouterOrRuleID, ModelRouterOrRuleName, 100, "")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"eu-azure": "EU to Azure", "support": "Support desk", "tier-simple": "Simple tier"}, keyPairsByID(pairs))
}

// TestModelRouterRankingReadsTheHourlyView checks that on Postgres the model router ranking is
// served by mv_logs_hourly, grouped by each log's router, else its routing rule, with names from
// mv_filter_model_routers: it still ranks every router once the logs are gone, until the next
// refresh. A row with a rule and a router counts for its router.
func TestModelRouterRankingReadsTheHourlyView(t *testing.T) {
	store, db := setupPerfTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	at := now.Add(-24 * time.Hour)
	insert := func(id, ruleID, ruleName, routerID, routerName string) {
		nz := func(s string) any {
			if s == "" {
				return nil
			}
			return s
		}
		require.NoError(t, db.Exec(`
			INSERT INTO logs (id, timestamp, object_type, provider, model, status, routing_rule_id, routing_rule_name, model_router_id, model_router_name, created_at, total_tokens, cost)
			VALUES (?, ?, 'chat_completion', 'openai', 'gpt-4', 'success', ?, ?, ?, ?, ?, 10, 0.01)`,
			id, at, nz(ruleID), nz(ruleName), nz(routerID), nz(routerName), at).Error)
	}
	insert("req-1001", "eu-azure", "EU to Azure", "", "")
	insert("req-1003", "eu-azure", "EU to Azure", "support", "Support desk")
	insert("req-2001", "", "", "tier-simple", "Simple tier")
	insert("req-2002", "", "", "tier-simple", "Simple tier")
	at = now.Add(-72 * time.Hour)
	insert("previous-only", "tier-medium", "Medium tier", "", "")
	refreshTestMatViews(t, db)
	store.matViewsReady.Store(true)
	require.NoError(t, db.Exec("DELETE FROM logs").Error)

	start, end := now.Add(-48*time.Hour), now
	filters := SearchFilters{StartTime: &start, EndTime: &end}
	require.True(t, store.canUseMatViewForFreshAggregate(filters))
	rankings, err := store.GetDimensionRankings(ctx, filters, RankingDimensionModelRouter)
	require.NoError(t, err)
	counts, names := map[string]int64{}, map[string]string{}
	for _, entry := range rankings.Rankings {
		counts[entry.ID], names[entry.ID] = entry.TotalRequests, entry.Name
	}
	assert.Equal(t, map[string]int64{"tier-simple": 2, "eu-azure": 1, "support": 1}, counts)
	assert.Equal(t, map[string]string{"tier-simple": "Simple tier", "eu-azure": "EU to Azure", "support": "Support desk"}, names)

	filters.ModelRouterIDs = []string{"tier-simple"}
	filters.RoutingRuleIDs = []string{"tier-simple", "tier-medium"}
	capture := hfCaptureQueries(t, db)
	baseline, err := store.GetDimensionRankings(ctx, filters, RankingDimensionModelRouter)
	require.NoError(t, err)
	require.Len(t, baseline.Rankings, 1)
	require.False(t, baseline.Rankings[0].Trend.HasPreviousPeriod)
	queries := capture.snapshot()
	require.Len(t, queries, 3, "two hourly aggregates and one name lookup")
	groups := make(RouterRankingGroups)
	groups.Add("tier-simple", filters.RoutingRuleIDs)
	ranked, err := store.GetDimensionRankings(WithRouterRankingGroups(ctx, groups), filters, RankingDimensionModelRouter)
	require.NoError(t, err)
	require.Len(t, ranked.Rankings, 1)
	require.Equal(t, 100.0, ranked.Rankings[0].Trend.RequestsTrend, "two now, one on a different rule before")
	require.Equal(t, queries, capture.snapshot()[len(queries):], "merging uses exactly the same queries")
	for _, q := range queries {
		require.Contains(t, q.sql, "mv_", "the ranking and name lookup must stay on views")
	}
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
