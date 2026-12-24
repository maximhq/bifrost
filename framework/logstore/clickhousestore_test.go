package logstore

import (
	"context"
	"errors"
	"fmt"
	"github.com/ClickHouse/clickhouse-go/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	gormschema "gorm.io/gorm/schema"
)

// ClickHouse test connection defaults match the clickhouse service in
// framework/docker-compose.yml (native protocol on host port 9001; host 9000
// is taken by Weaviate). Each value can be overridden through the
// BIFROST_TEST_CLICKHOUSE_* environment variables so the suite can target
// another local instance (for example one whose ports collide with 9001).
// The suite TRUNCATEs the log tables and rewrites their TTL, so the default
// "bifrost" database is accepted only for the stock docker-compose target:
// setting any override, even just the host or port, requires
// BIFROST_TEST_CLICKHOUSE_DB to name a database containing "test"
// (requireDedicatedClickHouseTestDB fails the test otherwise). For example:
//
//	BIFROST_TEST_CLICKHOUSE_PORT=9011 BIFROST_TEST_CLICKHOUSE_DB=bifrost_test
const (
	clickhouseTestHost     = "localhost"
	clickhouseTestPort     = "9001"
	clickhouseTestDatabase = "bifrost"
	clickhouseTestUser     = "bifrost"
	clickhouseTestPassword = "bifrost_password"
)

// chTestEnv returns the environment override for key, or def when unset.
func chTestEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// chTestOverridden reports whether any BIFROST_TEST_CLICKHOUSE_* override is
// set, meaning the suite is pointed away from the stock docker-compose target.
func chTestOverridden() bool {
	for _, k := range []string{"HOST", "PORT", "DB", "USER", "PASSWORD"} {
		if os.Getenv("BIFROST_TEST_CLICKHOUSE_"+k) != "" {
			return true
		}
	}
	return false
}

// chTestTargetIsDedicated reports whether the suite may run its destructive
// setup (TRUNCATE of every log table, TTL rewrites) against cfg. The stock
// docker-compose target is dedicated by definition; an overridden target is
// accepted only when its database name marks it as a test database.
func chTestTargetIsDedicated(cfg *ClickHouseConfig, overridden bool) bool {
	if !overridden {
		return true
	}
	return strings.Contains(strings.ToLower(cfg.Database.GetValue()), "test")
}

// requireDedicatedClickHouseTestDB fails the test before any connection is
// opened when the configured target is not safe to truncate.
func requireDedicatedClickHouseTestDB(t testing.TB, cfg *ClickHouseConfig) {
	t.Helper()
	if !chTestTargetIsDedicated(cfg, chTestOverridden()) {
		t.Fatalf("refusing to run destructive ClickHouse tests against database %q: BIFROST_TEST_CLICKHOUSE_* overrides must point at a database whose name contains \"test\" (the suite truncates logs, mcp_tool_logs, agent_logs, async_jobs and webhook_deliveries and rewrites their TTL)", cfg.Database.GetValue())
	}
}

func clickhouseTestConfig() *ClickHouseConfig {
	return &ClickHouseConfig{
		Host:     schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_HOST", clickhouseTestHost)),
		Port:     schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_PORT", clickhouseTestPort)),
		Database: schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_DB", clickhouseTestDatabase)),
		Username: schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_USER", clickhouseTestUser)),
		Password: schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_PASSWORD", clickhouseTestPassword)),
	}
}

// trySetupClickHouseStore connects to the docker-compose ClickHouse, runs
// migrations, and truncates the log tables for a clean slate. Skips the test
// when ClickHouse is unavailable locally; in CI (the CI env var is set by
// GitHub Actions and tests/docker-compose.yml provides the service) an
// unreachable ClickHouse is a failure, so the suite can never silently skip.
func trySetupClickHouseStore(t testing.TB) *ClickHouseLogStore {
	t.Helper()
	ctx := context.Background()
	cfg := clickhouseTestConfig()
	requireDedicatedClickHouseTestDB(t, cfg)
	store, err := newClickHouseLogStore(ctx, cfg, 0, testLogger{})
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("ClickHouse not available in CI (is the clickhouse service in tests/docker-compose.yml up?): %v", err)
		}
		t.Skipf("ClickHouse not available, skipping test: %v", err)
	}
	ch := store.(*ClickHouseLogStore)
	for _, table := range []string{"logs", "mcp_tool_logs", "agent_logs", "async_jobs", "webhook_deliveries"} {
		require.NoError(t, ch.db.Exec("TRUNCATE TABLE "+table).Error)
	}
	t.Cleanup(func() { _ = ch.Close(context.Background()) })
	return ch
}

func chTestLog(id string, ts time.Time) *Log {
	return &Log{
		ID:        id,
		Timestamp: ts,
		Object:    "chat.completion",
		Provider:  "openai",
		Model:     "gpt-4o",
		Status:    "processing",
		CreatedAt: ts,
	}
}

type clickHouseExtensionTestRow struct {
	ID        string
	Value     string
	CreatedAt time.Time
}

func (clickHouseExtensionTestRow) TableName() string { return "extension_test_events" }

func TestClickHouseEnsureExtensionTable(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	require.NoError(t, store.db.Exec("DROP TABLE IF EXISTS extension_test_events").Error)
	t.Cleanup(func() {
		_ = store.db.Exec("DROP TABLE IF EXISTS extension_test_events").Error
	})

	table := "extension_test_events"
	partitionBy := "toYYYYMM(created_at)"
	orderBy := "(created_at, id)"
	ttl := "toDateTime(created_at) + INTERVAL 30 DAY"
	skipIndexes := []string{"INDEX idx_extension_value lower(value) TYPE bloom_filter(0.01) GRANULARITY 1"}
	require.NoError(t, store.EnsureClickHouseTable(ctx, &clickHouseExtensionTestRow{}, table, partitionBy, orderBy, ttl, skipIndexes))
	require.NoError(t, (&HybridLogStore{inner: store}).EnsureClickHouseTable(ctx, &clickHouseExtensionTestRow{}, table, partitionBy, orderBy, ttl, skipIndexes))

	row := clickHouseExtensionTestRow{ID: "event-1", Value: "matched", CreatedAt: time.Now().UTC()}
	require.NoError(t, store.db.WithContext(ctx).Create(&row).Error)

	var count int64
	require.NoError(t, store.db.WithContext(ctx).Model(&clickHouseExtensionTestRow{}).Where("value = ?", "matched").Count(&count).Error)
	assert.Equal(t, int64(1), count)

	var createQuery string
	require.NoError(t, store.db.WithContext(ctx).
		Raw("SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", table).
		Scan(&createQuery).Error)
	assert.Contains(t, createQuery, "ReplacingMergeTree")
	assert.Contains(t, createQuery, "TTL")
	assert.Contains(t, createQuery, "idx_extension_value")
}

// chCountRows counts logical rows visible for an id; with the connection-level
// final=1 setting, ReplacingMergeTree duplicates must collapse to one.
func chCountRows(t *testing.T, db *gorm.DB, table, id string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Raw(fmt.Sprintf("SELECT count() FROM `%s` WHERE id = ?", table), id).Scan(&count).Error)
	return count
}

// --- Pure unit tests (no server required) ---

func TestBuildClickHouseDSN(t *testing.T) {
	t.Run("NativeDefaults", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local")})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(dsn, "clickhouse://ch.local:9000/default?"), dsn)
		assert.Contains(t, dsn, "final=1")
		assert.Contains(t, dsn, "mutations_sync=1")
		assert.Contains(t, dsn, "prefer_column_name_to_alias=1")
		assert.Contains(t, dsn, "dial_timeout=10s")
		assert.Contains(t, dsn, "max_query_size=16777216")
		assert.NotContains(t, dsn, "secure=")
	})

	t.Run("MaxQuerySizeOverride", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), MaxQuerySize: 4194304})
		require.NoError(t, err)
		assert.Contains(t, dsn, "max_query_size=4194304")
	})

	t.Run("NativeSecureUsesTLSPort", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), Secure: true})
		require.NoError(t, err)
		assert.Contains(t, dsn, "ch.local:9440")
		assert.Contains(t, dsn, "secure=true")
	})

	t.Run("HTTPProtocol", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), Protocol: "http"})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(dsn, "http://ch.local:8123/default?"), dsn)
	})

	t.Run("HTTPSecureUsesHTTPSScheme", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), Protocol: "http", Secure: true})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(dsn, "https://ch.local:8443/default?"), dsn)
		assert.Contains(t, dsn, "secure=true")
	})

	t.Run("CredentialsPortAndDatabase", func(t *testing.T) {
		// A literal config (not clickhouseTestConfig) so the assertion stays
		// deterministic when BIFROST_TEST_CLICKHOUSE_* overrides are set.
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{
			Host:     schemas.NewSecretVar("localhost"),
			Port:     schemas.NewSecretVar("9001"),
			Database: schemas.NewSecretVar("bifrost"),
			Username: schemas.NewSecretVar("bifrost"),
			Password: schemas.NewSecretVar("bifrost_password"),
		})
		require.NoError(t, err)
		assert.Contains(t, dsn, "bifrost:bifrost_password@localhost:9001/bifrost")
	})

	t.Run("DialTimeoutMilliseconds", func(t *testing.T) {
		dsn, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), DialTimeout: 2500})
		require.NoError(t, err)
		assert.Contains(t, dsn, "dial_timeout=2.5s")
	})

	t.Run("MissingHost", func(t *testing.T) {
		_, err := buildClickHouseDSN(&ClickHouseConfig{})
		require.Error(t, err)
	})

	t.Run("UnsupportedProtocol", func(t *testing.T) {
		_, err := buildClickHouseDSN(&ClickHouseConfig{Host: schemas.NewSecretVar("ch.local"), Protocol: "grpc"})
		require.Error(t, err)
	})
}

func TestChEscapeIdentifier(t *testing.T) {
	assert.Equal(t, "prod_cluster", chEscapeIdentifier("prod_cluster"))
	assert.Equal(t, "a``b", chEscapeIdentifier("a`b"))
	assert.Equal(t, "````", chEscapeIdentifier("``"))
}

// chUnitSchemaDB returns a gorm.DB usable for schema parsing without a live
// connection (chParseSchema only needs the naming strategy).
func chUnitSchemaDB() *gorm.DB {
	return &gorm.DB{Config: &gorm.Config{NamingStrategy: gormschema.NamingStrategy{}}}
}

func TestChTestTargetIsDedicated(t *testing.T) {
	cfg := func(db string) *ClickHouseConfig { return &ClickHouseConfig{Database: schemas.NewSecretVar(db)} }
	assert.True(t, chTestTargetIsDedicated(cfg("bifrost"), false), "stock compose target is always allowed")
	assert.True(t, chTestTargetIsDedicated(cfg("bifrost_test"), true))
	assert.True(t, chTestTargetIsDedicated(cfg("TestLogs"), true), "case-insensitive")
	assert.False(t, chTestTargetIsDedicated(cfg("bifrost"), true), "an override onto a non-test database is refused")
	assert.False(t, chTestTargetIsDedicated(cfg(""), true))

	t.Setenv("BIFROST_TEST_CLICKHOUSE_PORT", "9011")
	assert.True(t, chTestOverridden())
}

func TestChServerVersionSupported(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{"26.6.1.1193", true},
		{"24.8.14.39", true},
		{"24.4.1.1", true},
		{"24.3.9.5", false},
		{"23.8.2.7", false},
		{" 25.1 ", true},
	} {
		ok, err := chServerVersionSupported(tc.version)
		require.NoError(t, err, tc.version)
		assert.Equal(t, tc.ok, ok, tc.version)
	}
	for _, bad := range []string{"", "26", "x.y.z", "24.four"} {
		_, err := chServerVersionSupported(bad)
		assert.Error(t, err, bad)
	}
}

func TestClickHouseReconcileAgentCorrelation(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	taskID, contextID := "task-clickhouse", "context-clickhouse"
	requestBody, responseBody := `{"message":"original request"}`, `{"message":"original response"}`
	request := &AgentLog{ID: "ch-a2a-request", Timestamp: now, RecordKind: "request", Status: "success", AgentName: "fixture", RequestID: "ch-request-id", RequestBody: &requestBody, ResponseBody: &responseBody}
	event := &AgentLog{ID: "ch-a2a-event", Timestamp: now.Add(time.Millisecond), RecordKind: "event", Status: "success", AgentName: "fixture", RequestID: "ch-request-id", TaskID: &taskID, ContextID: &contextID}

	_, err := store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{request})
	require.NoError(t, err)
	require.NoError(t, store.ReconcileAgentCorrelation(ctx, []*AgentLog{request}))
	require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{event})))
	require.NoError(t, store.ReconcileAgentCorrelation(ctx, []*AgentLog{event}))

	found, err := store.FindAgentLog(ctx, request.ID)
	require.NoError(t, err)
	require.Equal(t, taskID, *found.TaskID)
	require.Equal(t, contextID, *found.ContextID)
	require.Equal(t, &requestBody, found.RequestBody)
	require.Equal(t, &responseBody, found.ResponseBody)
	require.Equal(t, request.Timestamp, found.Timestamp)

	// A different request for the same task inherits context through the task
	// pass. Its event body must survive the metadata-only correlation scan too.
	eventBody := `{"artifact":"keep this payload"}`
	taskOnly := &AgentLog{ID: "ch-a2a-task-only", Timestamp: now.Add(2 * time.Millisecond), RecordKind: "event", Status: "success", AgentName: "fixture", RequestID: "another-request", TaskID: &taskID, EventBody: &eventBody, HasObject: true}
	require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{taskOnly})))
	require.NoError(t, store.ReconcileAgentCorrelation(ctx, []*AgentLog{taskOnly}))
	found, err = store.FindAgentLog(ctx, taskOnly.ID)
	require.NoError(t, err)
	require.Equal(t, contextID, *found.ContextID)
	require.Equal(t, &eventBody, found.EventBody)
	require.True(t, found.HasObject)

	// Complete groups require no rewrite, even when reconciliation repeats.
	require.NoError(t, store.ReconcileAgentCorrelation(ctx, []*AgentLog{request, event, taskOnly}))
	found, err = store.FindAgentLog(ctx, request.ID)
	require.NoError(t, err)
	require.Equal(t, &requestBody, found.RequestBody)
	require.Equal(t, &responseBody, found.ResponseBody)
}

// TestClickHouseReconcileAgentCorrelationReusedID keeps rows with the same ID
// at different millisecond timestamps isolated in both reconciliation passes.
func TestClickHouseReconcileAgentCorrelationReusedID(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second).Add(123 * time.Millisecond)
	for _, pass := range []string{"request", "task"} {
		t.Run(pass, func(t *testing.T) {
			taskID, contextID := "task-"+pass, "context-"+pass
			oldBody, targetBody := "old payload", "target payload"
			old := &AgentLog{ID: "reused-" + pass, Timestamp: now.Add(-time.Hour), RecordKind: "event", Status: "success", AgentName: "other-agent", RequestID: "other-request", EventBody: &oldBody, HasObject: true}
			target := &AgentLog{ID: old.ID, Timestamp: now, RecordKind: "event", Status: "success", AgentName: "fixture-" + pass, RequestID: "target-" + pass, EventBody: &targetBody}
			source := &AgentLog{ID: "source-" + pass, Timestamp: now.Add(time.Millisecond), RecordKind: "event", Status: "success", AgentName: target.AgentName, RequestID: target.RequestID, TaskID: &taskID, ContextID: &contextID}
			if pass == "task" {
				target.TaskID = &taskID
				source.RequestID = "different-request"
			}
			// Separate creates exercise the API's timestamp-bounded existence check.
			require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{old})))
			require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{target, source})))
			require.NoError(t, store.ReconcileAgentCorrelation(ctx, []*AgentLog{target, source}))
			var rows []AgentLog
			require.NoError(t, store.db.Where("id = ?", old.ID).Order("timestamp").Find(&rows).Error)
			require.Len(t, rows, 2)
			require.Equal(t, old.Timestamp, rows[0].Timestamp)
			require.Empty(t, rows[0].TaskID)
			require.Empty(t, rows[0].ContextID)
			require.Equal(t, &oldBody, rows[0].EventBody)
			require.True(t, rows[0].HasObject)
			require.Equal(t, target.Timestamp, rows[1].Timestamp)
			require.Equal(t, &taskID, rows[1].TaskID)
			require.Equal(t, &contextID, rows[1].ContextID)
			require.Equal(t, &targetBody, rows[1].EventBody)
			require.False(t, rows[1].HasObject)
		})
	}
}

func TestChTTLDays(t *testing.T) {
	t.Run("EngineFull", func(t *testing.T) {
		// Fixtures copied verbatim from system.tables.engine_full on ClickHouse 26.6.
		days, ok := chTTLDaysFromEngineFull("ReplacingMergeTree(ver) ORDER BY id TTL toDateTime(created_at) + toIntervalDay(7) SETTINGS index_granularity = 8192")
		assert.True(t, ok)
		assert.Equal(t, 7, days)

		days, ok = chTTLDaysFromEngineFull("ReplacingMergeTree(ver) PARTITION BY toYYYYMM(timestamp) ORDER BY (timestamp, id) SETTINGS index_granularity = 8192")
		assert.False(t, ok, "no TTL")
		assert.Equal(t, 0, days)

		_, ok = chTTLDaysFromEngineFull("ReplacingMergeTree(ver) ORDER BY id TTL timestamp + toIntervalDay(3) SETTINGS index_granularity = 8192")
		assert.False(t, ok, "a TTL Bifrost did not write is not managed")
	})
	t.Run("Clause", func(t *testing.T) {
		days, ok := chTTLDaysFromClause(chLogsTTL(3))
		assert.True(t, ok)
		assert.Equal(t, 3, days)

		_, ok = chTTLDaysFromClause(chLogsTTL(0))
		assert.False(t, ok, "retention < 1 is unmanaged")

		_, ok = chTTLDaysFromClause("toDateTime(created_at) + INTERVAL 3 DAY DELETE WHERE status = 'x'")
		assert.False(t, ok, "only the exact clause shape is managed")
	})
}

// countingRetentionManager is a LogRetentionManager stub that returns a
// scripted count per call and records how often it was asked.
type countingRetentionManager struct {
	counts []int64
	calls  int
}

func (m *countingRetentionManager) DeleteLogsBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	m.calls++
	if m.calls > len(m.counts) {
		return 0, nil
	}
	return m.counts[m.calls-1], nil
}

// TestLogsCleanerStopsAfterOversizedBatch pins the loop contract ClickHouse
// relies on: a store that deletes the whole expired range in one statement
// returns a count above batchSize, and the cleaner must stop there instead of
// issuing the delete again.
func TestLogsCleanerStopsAfterOversizedBatch(t *testing.T) {
	t.Run("OversizedCountEndsTheLoop", func(t *testing.T) {
		m := &countingRetentionManager{counts: []int64{batchSize + 150}}
		NewLogsCleaner(m, CleanerConfig{RetentionDays: 3}, testLogger{}).cleanupOldLogs(context.Background())
		assert.Equal(t, 1, m.calls, "a count above batchSize means the store already deleted everything")
	})
	t.Run("FullBatchesKeepGoing", func(t *testing.T) {
		m := &countingRetentionManager{counts: []int64{batchSize, batchSize, 40}}
		NewLogsCleaner(m, CleanerConfig{RetentionDays: 3}, testLogger{}).cleanupOldLogs(context.Background())
		assert.Equal(t, 4, m.calls, "SQL stores keep going until a batch deletes nothing")
	})
	t.Run("ExactBatchThenEmpty", func(t *testing.T) {
		m := &countingRetentionManager{counts: []int64{batchSize, 0}}
		NewLogsCleaner(m, CleanerConfig{RetentionDays: 3}, testLogger{}).cleanupOldLogs(context.Background())
		assert.Equal(t, 2, m.calls, "a full batch is followed by one more probe that finds nothing")
	})
}

// The cleaner calls again after a short count. On a replicated cluster that
// count can reach a replica that has not applied the first delete yet, so a
// repeat call for a cutoff already deleted must not touch the database at all.
// The store has no connection here: any query it sent would panic.
func TestClickHouseRetentionDeleteRunsOncePerCutoff(t *testing.T) {
	s := &ClickHouseLogStore{}
	cutoff := time.Now().UTC().AddDate(0, 0, -30)
	for _, table := range []string{"logs", "relay_logs", "warp_topic_assignments", "warp_topic_unmatched"} {
		s.retentionCutoffs.Store(table, cutoff)
	}
	ctx := context.Background()
	for name, deleteBatch := range map[string]func(context.Context, time.Time, int) (int64, error){
		"logs":                   s.DeleteLogsBatch,
		"relay_logs":             s.DeleteRelayLogsBatch,
		"warp_topic_assignments": s.DeleteWarpTopicAssignmentsBatch,
		"warp_topic_unmatched":   s.DeleteWarpTopicUnmatchedBatch,
	} {
		var deleted int64
		var err error
		require.NotPanics(t, func() { deleted, err = deleteBatch(ctx, cutoff, batchSize) }, "%s: a repeat call must not query", name)
		require.NoError(t, err, name)
		assert.Zero(t, deleted, name)
	}
}

func TestChApplyUpdateMapSkipsDedupKeys(t *testing.T) {
	ctx := context.Background()
	st, err := chParseSchema(chUnitSchemaDB(), &Log{})
	require.NoError(t, err)

	ts := time.Now().UTC().Truncate(time.Millisecond)
	row := *chTestLog("log-1", ts)
	dest := reflect.ValueOf(&row).Elem()

	err = chApplyUpdateMap(ctx, st, dest, map[string]interface{}{
		"status":    "success",
		"id":        "hijacked",
		"timestamp": ts.Add(time.Hour),
		"cost":      0.42,
	})
	require.NoError(t, err)

	assert.Equal(t, "success", row.Status)
	require.NotNil(t, row.Cost)
	assert.Equal(t, 0.42, *row.Cost)
	// Dedup key columns must survive untouched.
	assert.Equal(t, "log-1", row.ID)
	assert.Equal(t, ts, row.Timestamp)
}

func TestChApplyStructUpdateSkipsDedupKeys(t *testing.T) {
	ctx := context.Background()
	st, err := chParseSchema(chUnitSchemaDB(), &Log{})
	require.NoError(t, err)

	ts := time.Now().UTC().Truncate(time.Millisecond)
	row := *chTestLog("log-1", ts)
	dest := reflect.ValueOf(&row).Elem()

	update := Log{ID: "hijacked", Timestamp: ts.Add(time.Hour), Status: "error", Model: "gpt-4o-mini"}
	require.NoError(t, chApplyStructUpdate(ctx, st, dest, reflect.ValueOf(&update).Elem()))

	assert.Equal(t, "error", row.Status)
	assert.Equal(t, "gpt-4o-mini", row.Model)
	assert.Equal(t, "log-1", row.ID)
	assert.Equal(t, ts, row.Timestamp)
	// Zero-valued fields in the update struct must not clobber existing values.
	assert.Equal(t, "openai", row.Provider)
}

// --- Integration tests (require docker-compose clickhouse) ---

func TestClickHouseCreateAndFind(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-create-1", ts)))

	found, err := store.FindByID(ctx, "ch-create-1")
	require.NoError(t, err)
	assert.Equal(t, "openai", found.Provider)
	assert.Equal(t, "gpt-4o", found.Model)
	assert.Equal(t, "processing", found.Status)

	present, err := store.IsLogEntryPresent(ctx, "ch-create-1")
	require.NoError(t, err)
	assert.True(t, present)

	_, err = store.FindByID(ctx, "does-not-exist")
	assert.ErrorIs(t, err, ErrNotFound)

	hasLogs, err := store.HasLogs(ctx)
	require.NoError(t, err)
	assert.True(t, hasLogs)

	require.NoError(t, store.Ping(ctx))
}

// chSelectedParts returns how many parts ClickHouse read for the most recent
// finished SELECT on logs whose text contains marker. Fails the test when no
// such query was logged, so a lookup that stops being issued cannot pass.
func chSelectedParts(t *testing.T, db *gorm.DB, marker string) uint64 {
	t.Helper()
	require.NoError(t, db.Exec("SYSTEM FLUSH LOGS").Error)
	var parts []uint64
	require.NoError(t, db.Raw(`SELECT ProfileEvents['SelectedParts'] FROM system.query_log
		WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND query_kind = 'Select'
		AND has(tables, currentDatabase() || '.logs') AND position(query, ?) > 0
		AND event_time > now() - INTERVAL 5 MINUTE
		ORDER BY event_time_microseconds DESC LIMIT 1`, marker).Scan(&parts).Error)
	require.Len(t, parts, 1, "no finished SELECT on logs containing %q in system.query_log", marker)
	return parts[0]
}

// TestClickHouseIDLookupsPruneParts covers #9316: a lookup by id alone could
// use neither the monthly partitions nor the (timestamp, id) sort key, so
// FindByID and every update's read-modify-write read scanned all of logs.
//
// Every part holds rows at more than one timestamp, as real parts do: a part
// with a single timestamp lets the sort key bound its ids and hides the scan.
// A bloom filter is sized by its granule's row count, so a two-row filler part
// would false-positive often; 64 rows keeps it near its 2.5% design rate, and
// the hashes are deterministic, so these fixed ids never flake.
func TestClickHouseIDLookupsPruneParts(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	months := []time.Time{now.AddDate(0, -2, 0), now.AddDate(0, -1, 0), now}
	for i, ts := range months {
		filler := make([]*Log, 0, 64)
		for j := range 64 {
			filler = append(filler, chTestLog(fmt.Sprintf("ch-prune-filler-%d-%d", i, j), ts.Add(-time.Hour+time.Duration(j)*time.Second)))
		}
		require.NoError(t, store.BatchCreateIfNotExists(ctx, filler))
	}
	target := months[1]
	ids := map[string]time.Time{
		"ch-prune-hinted":    target.Add(time.Minute),
		"ch-prune-id-only":   target.Add(2 * time.Minute),
		"ch-prune-update":    target.Add(3 * time.Minute),
		"ch-prune-stale":     target.Add(4 * time.Minute),
		"ch-prune-companion": target.Add(5 * time.Minute),
	}
	batch := make([]*Log, 0, len(ids))
	for id, ts := range ids {
		batch = append(batch, chTestLog(id, ts))
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, batch))
	var parts uint64
	require.NoError(t, store.db.Raw("SELECT count() FROM system.parts WHERE database = currentDatabase() AND table = 'logs' AND active").Scan(&parts).Error)
	require.Equal(t, uint64(4), parts, "rows must land in four parts for pruning to be observable")

	hinted := context.WithValue(ctx, LogTimestampContextKey, ids["ch-prune-hinted"])
	found, err := store.FindByID(hinted, "ch-prune-hinted")
	require.NoError(t, err)
	assert.Equal(t, "ch-prune-hinted", found.ID)
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, "WHERE id = 'ch-prune-hinted'"), "timestamp hint must prune to the row's part")

	found, err = store.FindByID(ctx, "ch-prune-id-only")
	require.NoError(t, err)
	assert.Equal(t, "ch-prune-id-only", found.ID)
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, "WHERE id = 'ch-prune-id-only'"), "id bloom filter must prune an unhinted lookup under FINAL")

	require.NoError(t, store.Update(ctx, "ch-prune-update", map[string]interface{}{"status": "success"}))
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, "WHERE id = 'ch-prune-update'"), "Update's read must prune by id")

	usage, err := store.ReadUsageRowsByID(ctx, "logs", []string{"ch-prune-companion"})
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, "WHERE id IN ('ch-prune-companion')"), "the usage sync's read of pending rows must prune by id")

	// A hint that misses the row (an old link, a client clock) still finds it.
	stale := context.WithValue(ctx, LogTimestampContextKey, months[0])
	found, err = store.FindByID(stale, "ch-prune-stale")
	require.NoError(t, err)
	assert.Equal(t, "ch-prune-stale", found.ID)
	assert.True(t, found.Timestamp.Equal(ids["ch-prune-stale"]))

	_, err = store.FindByID(hinted, "does-not-exist")
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestClickHouseFindByIDChildAggregatesPruneParts covers the child rollup that
// FindByID attaches. Its `parent_request_id IN ?` predicate cannot use the sort
// key, and that index is unsafe under FINAL (parent_request_id can change
// between versions), so on 24.x it scanned all of logs. Children that move to
// or away from the parent after insert must still be counted by their newest
// version.
func TestClickHouseFindByIDChildAggregatesPruneParts(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	months := []time.Time{now.AddDate(0, -2, 0), now.AddDate(0, -1, 0), now}
	for i, ts := range months {
		filler := make([]*Log, 0, 64)
		for j := range 64 {
			filler = append(filler, chTestLog(fmt.Sprintf("ch-agg-filler-%d-%d", i, j), ts.Add(-time.Hour+time.Duration(j)*time.Second)))
		}
		require.NoError(t, store.BatchCreateIfNotExists(ctx, filler))
	}
	parent, elsewhere := "ch-agg-parent", "ch-agg-elsewhere"
	target := months[1]
	child := func(id string, offset time.Duration, parentID string, cost float64) *Log {
		l := chTestLog(id, target.Add(offset))
		l.ParentRequestID = &parentID
		l.Cost = &cost
		return l
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		chTestLog(parent, target),
		child("ch-agg-child-1", time.Minute, parent, 1),
		child("ch-agg-child-2", 2*time.Minute, parent, 2),
		child("ch-agg-moves-away", 3*time.Minute, parent, 4),
		child("ch-agg-moves-in", 4*time.Minute, elsewhere, 8),
	}))
	var parts uint64
	require.NoError(t, store.db.Raw("SELECT count() FROM system.parts WHERE database = currentDatabase() AND table = 'logs' AND active").Scan(&parts).Error)
	require.Equal(t, uint64(4), parts, "rows must land in four parts for pruning to be observable")

	found, err := store.FindByID(ctx, parent)
	require.NoError(t, err)
	assert.Equal(t, int64(3), found.ChildCount)
	assert.Equal(t, 7.0, found.ChildrenCost)
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, "child_count"), "the child rollup must prune to the children's part")
	assert.Equal(t, uint64(1), chSelectedParts(t, store.db, fmt.Sprintf("LIMIT %d", chChildCandidateLimit+1)), "the child candidate read must prune by the parent_request_id index")

	require.NoError(t, store.Update(ctx, "ch-agg-moves-away", map[string]interface{}{"parent_request_id": elsewhere}))
	require.NoError(t, store.Update(ctx, "ch-agg-moves-in", map[string]interface{}{"parent_request_id": parent}))
	found, err = store.FindByID(ctx, parent)
	require.NoError(t, err)
	assert.Equal(t, int64(3), found.ChildCount, "children are counted by their newest version")
	assert.Equal(t, 11.0, found.ChildrenCost)
}

// TestClickHouseScopedFindByIDSeesNewestVersion pins that the id lookup's skip
// indexes cannot hide a row's newest version from FINAL. Once an update moves a
// log out of the caller's scope, the user_id bloom filter would prune the part
// holding the new version and FINAL would return the old, in-scope one.
func TestClickHouseScopedFindByIDSeesNewestVersion(t *testing.T) {
	store := trySetupClickHouseStore(t)
	require.True(t, store.idLookupSkipIndexes)
	assert.Contains(t, store.idLookupIgnoredIndexes, "`idx_logs_user_id`")
	assert.NotContains(t, store.idLookupIgnoredIndexes, "`idx_logs_id`")
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	before, after := "ch-scope-before", "ch-scope-after"
	rows := make([]*Log, 0, 64)
	for j := range 63 {
		rows = append(rows, chTestLog(fmt.Sprintf("ch-scope-filler-%d", j), ts.Add(-time.Duration(j+1)*time.Second)))
	}
	moved := chTestLog("ch-scope-moved", ts)
	moved.UserID = &before
	rows = append(rows, moved)
	require.NoError(t, store.BatchCreateIfNotExists(ctx, rows))
	require.NoError(t, store.Update(ctx, "ch-scope-moved", map[string]interface{}{"user_id": after}))

	scoped := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
		return db.Where("user_id = ?", before)
	})
	_, err := store.FindByID(scoped, "ch-scope-moved")
	assert.ErrorIs(t, err, ErrNotFound, "unhinted lookup must not return the out-of-scope row's old version")
	_, err = store.FindByID(context.WithValue(scoped, LogTimestampContextKey, ts), "ch-scope-moved")
	assert.ErrorIs(t, err, ErrNotFound, "hinted lookup must not return the out-of-scope row's old version")

	found, err := store.FindByID(ctx, "ch-scope-moved")
	require.NoError(t, err)
	require.NotNil(t, found.UserID)
	assert.Equal(t, after, *found.UserID)
}

// BenchmarkChIDLookupContext measures what each ClickHouse id read (FindByID
// and every update's read-modify-write) pays to carry its query setting.
func BenchmarkChIDLookupContext(b *testing.B) {
	ctx := context.Background()
	store := &ClickHouseLogStore{idLookupSkipIndexes: true, idLookupIgnoredIndexes: "`idx_logs_provider`,`idx_logs_user_id`"}
	b.ReportAllocs()
	for b.Loop() {
		_ = store.idLookupContext(ctx)
	}
}

// TestClickHouseReconcileSkipIndexesMaterializesNewIndex covers the upgrade
// path for #9316: an index added to a table that already holds data must be
// backfilled onto the existing parts, once, without blocking startup.
func TestClickHouseReconcileSkipIndexesMaterializesNewIndex(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	for _, idx := range []string{"idx_logs_id", "idx_logs_parent_request_id", "idx_agent_logs_id", "idx_relay_logs_id", "idx_mcp_logs_id"} {
		var n int64
		require.NoError(t, store.db.Raw("SELECT count() FROM system.data_skipping_indices WHERE database = currentDatabase() AND name = ?", idx).Scan(&n).Error)
		assert.Equal(t, int64(1), n, "migration must create skip index %s", idx)
	}

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-materialize-1", time.Now().UTC())))
	require.NoError(t, store.db.Exec("ALTER TABLE logs DROP INDEX IF EXISTS idx_logs_id").Error)
	indexes := []string{"INDEX idx_logs_id id TYPE bloom_filter GRANULARITY 1"}

	before := chMutationIDs(t, store.db, "logs")
	start := time.Now().UnixMicro()
	require.NoError(t, clickhouseReconcileSkipIndexes(ctx, store.db, "logs", "", indexes, testLogger{}))
	cmds := chNewMutationCommands(t, store.db, "logs", before)
	require.Len(t, cmds, 1, "re-adding the index must submit exactly one backfill")
	assert.Contains(t, cmds[0], "MATERIALIZE INDEX idx_logs_id")

	// Later boots skip an index that exists, so the add and its backfill must be
	// one ALTER: a stop between two statements would leave it unbackfilled.
	require.NoError(t, store.db.Exec("SYSTEM FLUSH LOGS").Error)
	var alters []string
	require.NoError(t, store.db.Raw(`SELECT query FROM system.query_log
		WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND query_kind = 'Alter'
		AND position(query, 'idx_logs_id') > 0 AND event_time_microseconds >= fromUnixTimestamp64Micro(?)
		ORDER BY event_time_microseconds`, start).Scan(&alters).Error)
	require.Len(t, alters, 1, "the index must be added and backfilled by a single ALTER, got %q", alters)
	assert.Contains(t, alters[0], "ADD INDEX")
	assert.Contains(t, alters[0], "MATERIALIZE INDEX")

	before = chMutationIDs(t, store.db, "logs")
	require.NoError(t, clickhouseReconcileSkipIndexes(ctx, store.db, "logs", "", indexes, testLogger{}))
	assert.Empty(t, chNewMutationCommands(t, store.db, "logs", before), "an index already on the table must not be backfilled again")
}

// TestClickHouseReconcileSkipIndexesRetriesAFailedBackfill covers an ALTER that adds the index and then fails,
// followed by a separate MATERIALIZE that fails too. The index is dropped again, so the next boot adds and
// backfills it instead of skipping an index that was never backfilled. The failures are injected through
// callbacks on a separate gorm handle, so the shared store's handle is untouched.
func TestClickHouseReconcileSkipIndexesRetriesAFailedBackfill(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	// A table of this run's own, so the cleanup never drops one something else made.
	table := fmt.Sprintf("reconcile_fail_test_%d", time.Now().UnixNano())
	require.NoError(t, store.db.Exec("CREATE TABLE "+table+" (id String, n UInt64) ENGINE = MergeTree ORDER BY id").Error)
	t.Cleanup(func() {
		if err := store.db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
			t.Errorf("dropping %s: %v", table, err)
		}
	})
	require.NoError(t, store.db.Exec("INSERT INTO "+table+" VALUES ('a', 1)").Error)
	indexes := []string{"INDEX idx_reconcile_fail_n n TYPE minmax GRANULARITY 1"}

	// The store opens ClickHouse from a DSN, so this handle gets its own connection pool, which the test closes.
	failing, err := gorm.Open(store.db.Dialector, &gorm.Config{})
	require.NoError(t, err)
	failingPool, err := failing.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = failingPool.Close() })
	injected := errors.New("injected failure")
	// The combined ALTER fails after its metadata step: the index is added, its MATERIALIZE is not submitted,
	// and the statement reports an error. Running the real combined ALTER instead would submit the backfill,
	// and a DROP INDEX is refused while that mutation runs.
	require.NoError(t, failing.Callback().Raw().Before("gorm:raw").Register("test:fail_add", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "ADD INDEX") {
			require.NoError(t, store.db.Exec("ALTER TABLE "+table+" ADD INDEX IF NOT EXISTS idx_reconcile_fail_n n TYPE minmax GRANULARITY 1").Error)
			_ = tx.AddError(injected)
		}
	}))
	// The separate MATERIALIZE never runs.
	require.NoError(t, failing.Callback().Raw().Before("gorm:raw").Register("test:fail_materialize", func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if strings.Contains(sql, "MATERIALIZE INDEX") && !strings.Contains(sql, "ADD INDEX") {
			_ = tx.AddError(injected)
		}
	}))

	present := func() int64 {
		t.Helper()
		var n int64
		require.NoError(t, store.db.Raw("SELECT count() FROM system.data_skipping_indices WHERE database = currentDatabase() AND table = ? AND name = 'idx_reconcile_fail_n'", table).Scan(&n).Error)
		return n
	}
	err = clickhouseReconcileSkipIndexes(ctx, failing, table, "", indexes, testLogger{})
	require.ErrorIs(t, err, injected)
	require.ErrorContains(t, err, "dropped it so the next boot adds it again")
	require.Zero(t, present(), "the unbackfilled index is dropped, so the next boot does not skip it")

	before := chMutationIDs(t, store.db, table)
	require.NoError(t, clickhouseReconcileSkipIndexes(ctx, store.db, table, "", indexes, testLogger{}))
	require.EqualValues(t, 1, present())
	cmds := chNewMutationCommands(t, store.db, table, before)
	require.Len(t, cmds, 1, "the next boot adds the index and submits its backfill")
	assert.Contains(t, cmds[0], "MATERIALIZE INDEX idx_reconcile_fail_n")
}

func TestClickHouseIdempotentCreate(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	entry := chTestLog("ch-idem-1", ts)
	require.NoError(t, store.CreateIfNotExists(ctx, entry))
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-idem-1", ts)))

	// final=1 must collapse the duplicate inserts into a single logical row.
	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", "ch-idem-1"))
}

func TestClickHouseCreateIfNotExistsKeepsExistingRow(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-keep-1", ts)))
	require.NoError(t, store.Update(ctx, "ch-keep-1", map[string]interface{}{
		"status":     "success",
		"has_object": true,
	}))

	// A retried insert of the initial "processing" entry must be a no-op:
	// ReplacingMergeTree alone would keep the newest ver and resurrect the
	// stale row, dropping status and has_object.
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-keep-1", ts)))
	found, err := store.FindByID(ctx, "ch-keep-1")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	assert.True(t, found.HasObject)

	// Batch variant: existing id skipped, new id inserted.
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		chTestLog("ch-keep-1", ts),
		chTestLog("ch-keep-2", ts.Add(time.Millisecond)),
	}))
	found, err = store.FindByID(ctx, "ch-keep-1")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	assert.True(t, found.HasObject)
	_, err = store.FindByID(ctx, "ch-keep-2")
	require.NoError(t, err)

	// MCP variant.
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{chTestMCPToolLog("ch-keep-mcp-1", ts)}))
	require.NoError(t, store.UpdateMCPToolLog(ctx, "ch-keep-mcp-1", map[string]interface{}{"status": "success", "has_object": true}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{chTestMCPToolLog("ch-keep-mcp-1", ts)}))
	foundMCP, err := store.FindMCPToolLog(ctx, "ch-keep-mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "success", foundMCP.Status)
	assert.True(t, foundMCP.HasObject)
}

func TestClickHouseBatchCreate(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	entries := []*Log{
		chTestLog("ch-batch-1", ts),
		chTestLog("ch-batch-2", ts.Add(time.Millisecond)),
		chTestLog("ch-batch-3", ts.Add(2*time.Millisecond)),
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, entries))
	require.NoError(t, store.BatchCreateIfNotExists(ctx, nil)) // no-op

	for _, id := range []string{"ch-batch-1", "ch-batch-2", "ch-batch-3"} {
		_, err := store.FindByID(ctx, id)
		require.NoError(t, err)
	}
}

func TestClickHouseUpdateWithMap(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-upd-map", ts)))
	require.NoError(t, store.Update(ctx, "ch-upd-map", map[string]interface{}{
		"status": "success",
		"cost":   1.25,
	}))

	found, err := store.FindByID(ctx, "ch-upd-map")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	require.NotNil(t, found.Cost)
	assert.Equal(t, 1.25, *found.Cost)
	// Untouched columns must survive the re-insert.
	assert.Equal(t, "openai", found.Provider)
	assert.Equal(t, "gpt-4o", found.Model)
	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", "ch-upd-map"))

	assert.ErrorIs(t, store.Update(ctx, "missing-id", map[string]interface{}{"status": "success"}), ErrNotFound)
}

func TestClickHouseUpdateWithStruct(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-upd-struct", ts)))

	latency := 123.5
	require.NoError(t, store.Update(ctx, "ch-upd-struct", &Log{Status: "success", Latency: &latency}))

	found, err := store.FindByID(ctx, "ch-upd-struct")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	require.NotNil(t, found.Latency)
	assert.Equal(t, 123.5, *found.Latency)
	assert.Equal(t, "gpt-4o", found.Model)
}

func TestClickHouseUpdateCannotRewriteDedupKey(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-upd-key", ts)))

	// An update that tries to move the dedup key must not fork a second
	// logical row (the table ORDER BY is (timestamp, id)).
	require.NoError(t, store.Update(ctx, "ch-upd-key", map[string]interface{}{
		"timestamp": ts.Add(time.Hour),
		"id":        "ch-upd-key-forged",
		"status":    "success",
	}))

	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", "ch-upd-key"))
	assert.Equal(t, int64(0), chCountRows(t, store.db, "logs", "ch-upd-key-forged"))

	found, err := store.FindByID(ctx, "ch-upd-key")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	assert.Equal(t, ts.UnixMilli(), found.Timestamp.UnixMilli())
}

func TestClickHouseConcurrentUpdatesPreserveBothPatches(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	// The object-offload path (has_object) racing the completion path
	// (status/cost) is the exact lost-update scenario the per-id RMW locks
	// exist for; without them one patch silently vanishes.
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("ch-race-%d", i)
		ts := time.Now().UTC().Truncate(time.Millisecond)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))

		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs[0] = store.Update(ctx, id, map[string]interface{}{"status": "success", "cost": 0.5})
		}()
		go func() {
			defer wg.Done()
			errs[1] = store.Update(ctx, id, map[string]interface{}{"has_object": true})
		}()
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])

		found, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "success", found.Status, "status patch lost for %s", id)
		assert.True(t, found.HasObject, "has_object patch lost for %s", id)
	}
}

func TestClickHouseBulkUpdateCost(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	updates := map[string]CostUpdate{}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("ch-cost-%d", i)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts.Add(time.Duration(i)*time.Millisecond))))
		total := float64(i) * 0.1
		updates[id] = CostUpdate{Total: total, Input: total * 0.6, Output: total * 0.3, Additional: total * 0.1}
	}
	// Unknown ids must be ignored, not error.
	updates["ch-cost-missing"] = CostUpdate{Total: 9.9, Input: 9.9}

	require.NoError(t, store.BulkUpdateCost(ctx, updates))
	require.NoError(t, store.BulkUpdateCost(ctx, nil)) // no-op

	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("ch-cost-%d", i)
		total := float64(i) * 0.1
		found, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, found.Cost, "cost missing for %s", id)
		assert.InDelta(t, total, *found.Cost, 1e-9)
		// The per-category split is reprice too, reconciling to the total.
		assert.InDelta(t, total*0.6, found.InputCost, 1e-9)
		assert.InDelta(t, total*0.3, found.OutputCost, 1e-9)
		assert.InDelta(t, total*0.1, found.AdditionalCost, 1e-9)
		assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", id))
	}
}

// TestClickHouseUpdatesKeepAnOldRowAsStored pins that updating a log written before model routers
// replaced routing rules (a rule and no router) writes the row back as it was stored: ClickHouse
// updates by reading the row and inserting it again, so the read must not add a router and the
// insert must carry the rule over.
func TestClickHouseUpdatesKeepAnOldRowAsStored(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	type routing struct {
		ModelRouterID   *string `gorm:"column:model_router_id"`
		RoutingRuleID   *string `gorm:"column:routing_rule_id"`
		RoutingRuleName *string `gorm:"column:routing_rule_name"`
	}
	stored := func(id string) routing {
		t.Helper()
		var row routing
		require.NoError(t, store.db.Raw("SELECT model_router_id, routing_rule_id, routing_rule_name FROM `logs` FINAL WHERE id = ?", id).Scan(&row).Error)
		return row
	}
	for i, id := range []string{"ch-old-update", "ch-old-cost"} {
		entry := chTestLog(id, ts.Add(time.Duration(i)*time.Millisecond))
		rule, name := "tier-medium", "Medium tier"
		entry.RoutingRuleID, entry.RoutingRuleName = &rule, &name
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
	}

	require.NoError(t, store.Update(ctx, "ch-old-update", map[string]interface{}{"status": "success"}))
	require.NoError(t, store.BulkUpdateCost(ctx, map[string]CostUpdate{"ch-old-cost": {Total: 0.5, Input: 0.5}}))
	for _, id := range []string{"ch-old-update", "ch-old-cost"} {
		row := stored(id)
		assert.Nil(t, row.ModelRouterID, "%s: no router is written", id)
		require.NotNil(t, row.RoutingRuleID, id)
		assert.Equal(t, "tier-medium", *row.RoutingRuleID, "%s keeps its rule", id)
		assert.Equal(t, "Medium tier", *row.RoutingRuleName, id)
		found, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, found.ModelRouterID, "%s reads as stored", id)
		require.NotNil(t, found.RoutingRuleID, id)
		assert.Equal(t, "tier-medium", *found.RoutingRuleID, id)
	}
}

func TestClickHouseSearchAndStats(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	for i := 0; i < 3; i++ {
		entry := chTestLog(fmt.Sprintf("ch-search-%d", i), ts.Add(time.Duration(i)*time.Second))
		entry.Status = "success"
		if i == 2 {
			entry.Provider = "anthropic"
			entry.Model = "claude-sonnet-4-5"
		}
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
	}

	result, err := store.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, result.Logs, 3)

	filtered, err := store.SearchLogs(ctx, SearchFilters{Providers: []string{"anthropic"}}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, filtered.Logs, 1)

	stats, err := store.GetStats(ctx, SearchFilters{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), stats.TotalRequests)

	models, err := store.GetDistinctModels(ctx, 10, "")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"gpt-4o", "claude-sonnet-4-5"}, models)

	// ClickHouse LIKE is case-sensitive; the filterdata search must not be.
	upper, err := store.GetDistinctModels(ctx, 10, "GPT")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"gpt-4o"}, upper)
}

// The driver binds a time.Time at seconds precision, so a window bound inside a
// second used to widen to that second's start and narrow to its end's start.
// Warp's backfill resumes from a millisecond cursor, and every page re-read the
// rows earlier in that second and embedded them again.
func TestClickHouseSearchWindowKeepsMilliseconds(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	second := time.Now().UTC().Truncate(time.Second)

	for _, offset := range []time.Duration{100, 400, 700} {
		entry := chTestLog(fmt.Sprintf("ch-window-%d", offset), second.Add(offset*time.Millisecond))
		entry.Status = "success"
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
	}

	ids := func(filters SearchFilters) []string {
		result, err := store.SearchLogs(ctx, filters, PaginationOptions{Limit: 10, SortBy: "timestamp", Order: "asc"})
		require.NoError(t, err)
		out := make([]string, 0, len(result.Logs))
		for _, entry := range result.Logs {
			out = append(out, entry.ID)
		}
		return out
	}

	start := second.Add(400 * time.Millisecond)
	assert.Equal(t, []string{"ch-window-400", "ch-window-700"}, ids(SearchFilters{StartTime: &start}),
		"a start inside a second must not reach back to rows earlier in it")
	end := second.Add(400 * time.Millisecond)
	assert.Equal(t, []string{"ch-window-100", "ch-window-400"}, ids(SearchFilters{EndTime: &end}),
		"an end inside a second must still include the rows up to it")
	assert.Equal(t, []string{"ch-window-400"}, ids(SearchFilters{StartTime: &start, EndTime: &end}))
}

func TestClickHouseDimensionFiltersMatchFanoutRankings(t *testing.T) {
	store := trySetupClickHouseStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	assertFilterMatchesFanoutRankings(t, store.RDBLogStore, func(idCol, id, scalarID, scalarName, arrayIDs, arrayNames string) {
		insertDimensionLog(t, store.db, idCol, id, now, scalarID, scalarName, arrayIDs, arrayNames)
	}, now)
}

// The agent-log team, customer and business-unit filters bound the ids as a
// bare list inside hasAny, which ClickHouse refuses as a string, so every one
// of them failed on this backend.
func TestClickHouseA2AAttributionFilters(t *testing.T) {
	store := trySetupClickHouseStore(t)
	assertA2AAttributionFilters(t, store.RDBLogStore, store.BatchCreateAgentLogsIfNotExists)
}

// The MCP tool log team, customer and business-unit filters go through the same hasAny membership
// SQL as agent logs, so they are pinned on this backend too.
func TestClickHouseMCPAttributionFilters(t *testing.T) {
	store := trySetupClickHouseStore(t)
	assertMCPAttributionFilters(t, store.RDBLogStore, store.BatchCreateMCPToolLogsIfNotExists)
}

// The MCP filter options fan out over the JSON-array columns through this backend's own ARRAY JOIN.
func TestClickHouseMCPKeyPairs(t *testing.T) {
	store := trySetupClickHouseStore(t)
	assertMCPKeyPairs(t, store.RDBLogStore, store.BatchCreateMCPToolLogsIfNotExists)
}

// The MCP latency histogram reads its percentiles from ClickHouse's own quantile functions.
func TestClickHouseMCPStatsAndHistograms(t *testing.T) {
	store := trySetupClickHouseStore(t)
	assertMCPFinishedCallAggregates(t, store.RDBLogStore, store.BatchCreateMCPToolLogsIfNotExists)
}

// The keyset cursor bound its timestamp as a time.Time, which the driver sends
// at seconds precision. Ascending, every page re-read the rows earlier in the
// cursor's second, and a second holding a full page never advanced; descending,
// the rows between that second's start and the cursor were skipped. Cost
// recalculation pages through logs this way.
//
// Three rows share the 200ms timestamp, and with two rows a page a boundary
// falls inside that group in both directions (after 200-a ascending, after
// 200-c descending), so only the id comparison decides what the next page
// starts with.
func TestClickHouseKeysetCursorKeepsMilliseconds(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	second := time.Now().UTC().Truncate(time.Second)

	var ascending []string
	for _, row := range []struct {
		offset int
		suffix string
	}{{100, "a"}, {200, "a"}, {200, "b"}, {200, "c"}, {300, "a"}} {
		entry := chTestLog(fmt.Sprintf("ch-keyset-%d-%s", row.offset, row.suffix), second.Add(time.Duration(row.offset)*time.Millisecond))
		entry.Status = "success"
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
		ascending = append(ascending, entry.ID)
	}
	descending := slices.Clone(ascending)
	slices.Reverse(descending)

	walk := func(order string) []string {
		var seen []string
		pagination := PaginationOptions{Limit: 2, SortBy: "timestamp", Order: order}
		for page := 0; page < 10; page++ {
			result, err := store.SearchLogs(ctx, SearchFilters{}, pagination)
			require.NoError(t, err)
			if len(result.Logs) == 0 {
				return seen
			}
			for _, entry := range result.Logs {
				seen = append(seen, entry.ID)
			}
			last := result.Logs[len(result.Logs)-1]
			cursor := last.Timestamp
			pagination.AfterTimestamp, pagination.AfterID = &cursor, last.ID
		}
		t.Fatalf("%s paging did not finish in 10 pages: %v", order, seen)
		return nil
	}
	assert.Equal(t, ascending, walk("asc"), "every row once, in order")
	assert.Equal(t, descending, walk("desc"), "every row once, in order")
}

func TestClickHouseDeleteLogs(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	for _, id := range []string{"ch-del-1", "ch-del-2", "ch-del-3"} {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
	}

	require.NoError(t, store.DeleteLog(ctx, "ch-del-1"))
	require.NoError(t, store.DeleteLogs(ctx, []string{"ch-del-2", "ch-del-3"}))

	for _, id := range []string{"ch-del-1", "ch-del-2", "ch-del-3"} {
		_, err := store.FindByID(ctx, id)
		assert.ErrorIs(t, err, ErrNotFound, "log %s should be deleted", id)
	}
}

func TestClickHouseDeleteAgentLogsAppliesScopeToRequestedAndCorrelatedRows(t *testing.T) {
	store := trySetupClickHouseStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	alice, bob := "alice", "bob"
	rows := []*AgentLog{
		{ID: "ch-alice-request", Timestamp: now, RecordKind: "request", Status: "success", AgentName: "fixture", RequestID: "ch-shared-request", UserID: &alice},
		{ID: "ch-alice-event", Timestamp: now.Add(time.Millisecond), RecordKind: "event", Status: "success", AgentName: "fixture", RequestID: "ch-shared-request", UserID: &alice},
		{ID: "ch-bob-shared-event", Timestamp: now.Add(2 * time.Millisecond), RecordKind: "event", Status: "success", AgentName: "fixture", RequestID: "ch-shared-request", UserID: &bob},
		{ID: "ch-bob-request", Timestamp: now.Add(3 * time.Millisecond), RecordKind: "request", Status: "success", AgentName: "fixture", RequestID: "ch-bob-request", UserID: &bob},
	}
	require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(context.Background(), rows)))
	ctx := queryscope.WithQueryScope(context.Background(), func(db *gorm.DB) *gorm.DB {
		return db.Where("user_id = ?", alice)
	})

	require.NoError(t, store.DeleteAgentLogs(ctx, []string{"ch-alice-request", "ch-bob-request"}))

	var remaining []string
	require.NoError(t, store.db.Model(&AgentLog{}).Order("id").Pluck("id", &remaining).Error)
	require.Equal(t, []string{"ch-bob-request", "ch-bob-shared-event"}, remaining)
}

func TestClickHouseDeleteLogsBatch(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	old := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	fresh := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-old", old)))
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-fresh", fresh)))

	deleted, err := store.DeleteLogsBatch(ctx, time.Now().UTC().Add(-24*time.Hour), 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted, "cleaner pacing relies on an accurate deleted count")

	_, err = store.FindByID(ctx, "ch-old")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = store.FindByID(ctx, "ch-fresh")
	assert.NoError(t, err)
}

// chMutationIDs snapshots the mutation ids ClickHouse has recorded for table.
// system.mutations keeps finished entries (and trims them in the background),
// so tests diff a before/after snapshot instead of asserting absolute counts.
func chMutationIDs(t *testing.T, db *gorm.DB, table string) map[string]struct{} {
	t.Helper()
	var ids []string
	require.NoError(t, db.Raw("SELECT mutation_id FROM system.mutations WHERE database = currentDatabase() AND table = ?", table).Scan(&ids).Error)
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// chNewMutationCommands returns the command text of every mutation recorded
// for table since the before snapshot, in creation order.
func chNewMutationCommands(t *testing.T, db *gorm.DB, table string, before map[string]struct{}) []string {
	t.Helper()
	type row struct {
		MutationID string
		Command    string
	}
	var rows []row
	require.NoError(t, db.Raw("SELECT mutation_id, command FROM system.mutations WHERE database = currentDatabase() AND table = ? ORDER BY create_time, mutation_id", table).Scan(&rows).Error)
	var cmds []string
	for _, r := range rows {
		if _, seen := before[r.MutationID]; seen {
			continue
		}
		cmds = append(cmds, r.Command)
	}
	return cmds
}

// chLightweightDeletePrefix is how ClickHouse records a lightweight DELETE in
// system.mutations (the command column wraps each command in parentheses).
// A heavyweight ALTER TABLE ... DELETE is recorded as "(DELETE WHERE ...)"
// and rewrites every column of every affected part.
const chLightweightDeletePrefix = "UPDATE _row_exists = 0"

func assertLightweightMutations(t *testing.T, table string, cmds []string) {
	t.Helper()
	for _, cmd := range cmds {
		assert.True(t, strings.HasPrefix(strings.TrimLeft(cmd, "("), chLightweightDeletePrefix), "%s: expected a lightweight delete mutation, got %q", table, cmd)
		assert.NotContains(t, cmd, "DELETE WHERE", "%s: heavyweight ALTER TABLE ... DELETE rewrites whole parts (#7098)", table)
	}
}

// TestClickHouseDeleteLogsBatchIsSingleLightweightMutation covers #7098: one
// retention sweep must cost one lightweight mutation, not one heavyweight
// part rewrite per 100 rows. It drives the same loop LogsCleaner runs.
func TestClickHouseDeleteLogsBatchIsSingleLightweightMutation(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	old := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	entries := make([]*Log, 0, 250)
	for i := range 250 {
		entries = append(entries, chTestLog(fmt.Sprintf("ch-sweep-%03d", i), old.Add(time.Duration(i)*time.Millisecond)))
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, entries))
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-sweep-fresh", time.Now().UTC().Truncate(time.Millisecond))))

	before := chMutationIDs(t, store.db, "logs")
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	var total int64
	for {
		deleted, err := store.DeleteLogsBatch(ctx, cutoff, batchSize)
		require.NoError(t, err)
		total += deleted
		// The cleaner's stop rule: only an empty batch or one above batchSize ends the drain.
		if deleted == 0 || deleted > int64(batchSize) {
			break
		}
	}
	assert.Equal(t, int64(250), total, "cleaner logging relies on an accurate deleted count")

	_, err := store.FindByID(ctx, "ch-sweep-fresh")
	assert.NoError(t, err, "rows newer than the cutoff must survive")
	_, err = store.FindByID(ctx, "ch-sweep-000")
	assert.ErrorIs(t, err, ErrNotFound)

	cmds := chNewMutationCommands(t, store.db, "logs", before)
	require.Len(t, cmds, 1, "one sweep must issue exactly one mutation, got %v", cmds)
	assertLightweightMutations(t, "logs", cmds)
}

// TestClickHouseFlushIsLightweightAndSkipsWhenEmpty covers the minute sweep
// from plugins/logging: LLM, MCP and A2A cleanup must use lightweight
// deletes and must not issue any mutation when nothing is left to flush.
func TestClickHouseFlushIsLightweightAndSkipsWhenEmpty(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	old := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Millisecond)
	stuck := chTestLog("ch-flush-stuck", old)
	done := chTestLog("ch-flush-done", old)
	done.Status = "success"
	require.NoError(t, store.CreateIfNotExists(ctx, stuck))
	require.NoError(t, store.CreateIfNotExists(ctx, done))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{chTestMCPToolLog("ch-flush-mcp", old)}))
	agents := []*AgentLog{
		{ID: "ch-flush-agent", Timestamp: old, CreatedAt: old, Status: "processing"},
		{ID: "ch-flush-agent-done", Timestamp: old, CreatedAt: old, Status: "success"},
		{ID: "ch-flush-agent-fresh", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC(), Status: "processing"},
	}
	require.NoError(t, agentLogsCreateError(store.BatchCreateAgentLogsIfNotExists(ctx, agents)))

	logsBefore := chMutationIDs(t, store.db, "logs")
	mcpBefore := chMutationIDs(t, store.db, "mcp_tool_logs")
	agentBefore := chMutationIDs(t, store.db, "agent_logs")
	since := time.Now().UTC().Add(-30 * time.Minute)
	require.NoError(t, store.Flush(ctx, since))
	require.NoError(t, store.FlushMCPToolLogs(ctx, since))
	require.NoError(t, store.FlushAgentLogs(ctx, since))
	_, err := store.FindAgentLog(ctx, "ch-flush-agent")
	assert.ErrorIs(t, err, ErrNotFound)
	for _, id := range []string{"ch-flush-agent-done", "ch-flush-agent-fresh"} {
		_, err := store.FindAgentLog(ctx, id)
		assert.NoError(t, err, "completed and fresh A2A rows must survive")
	}

	_, err = store.FindByID(ctx, "ch-flush-stuck")
	assert.ErrorIs(t, err, ErrNotFound, "stale processing row must be flushed")
	_, err = store.FindByID(ctx, "ch-flush-done")
	assert.NoError(t, err, "completed rows must survive the flush")
	_, err = store.FindMCPToolLog(ctx, "ch-flush-mcp")
	assert.ErrorIs(t, err, ErrNotFound, "stale processing MCP row must be flushed")

	logsCmds := chNewMutationCommands(t, store.db, "logs", logsBefore)
	require.Len(t, logsCmds, 1, "logs: one flush must issue exactly one mutation, got %v", logsCmds)
	assertLightweightMutations(t, "logs", logsCmds)
	mcpCmds := chNewMutationCommands(t, store.db, "mcp_tool_logs", mcpBefore)
	require.Len(t, mcpCmds, 1, "mcp_tool_logs: one flush must issue exactly one mutation, got %v", mcpCmds)
	assertLightweightMutations(t, "mcp_tool_logs", mcpCmds)
	agentCmds := chNewMutationCommands(t, store.db, "agent_logs", agentBefore)
	require.Len(t, agentCmds, 1)
	assertLightweightMutations(t, "agent_logs", agentCmds)

	// Nothing left to flush: the once-a-minute sweep must not touch the
	// tables at all (the issue counted ~1,440 mutations per table per day).
	logsBefore = chMutationIDs(t, store.db, "logs")
	mcpBefore = chMutationIDs(t, store.db, "mcp_tool_logs")
	agentBefore = chMutationIDs(t, store.db, "agent_logs")
	require.NoError(t, store.Flush(ctx, since))
	require.NoError(t, store.FlushMCPToolLogs(ctx, since))
	require.NoError(t, store.FlushAgentLogs(ctx, since))
	assert.Empty(t, chNewMutationCommands(t, store.db, "logs", logsBefore), "empty flush must not issue a mutation")
	assert.Empty(t, chNewMutationCommands(t, store.db, "mcp_tool_logs", mcpBefore), "empty flush must not issue a mutation")
	assert.Empty(t, chNewMutationCommands(t, store.db, "agent_logs", agentBefore), "empty A2A flush must not issue a mutation")
}

// TestClickHouseFlushSkipsSupersededProcessingRow: a log created as processing
// and then updated to success leaves the old version physically in place until
// merge. The minute sweep must not treat that superseded version as stale, or
// it would issue a mutation every run until the part merged.
func TestClickHouseFlushSkipsSupersededProcessingRow(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Millisecond)
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("ch-flush-superseded", old)))
	require.NoError(t, store.Update(ctx, "ch-flush-superseded", map[string]interface{}{"status": "success"}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{chTestMCPToolLog("ch-flush-superseded-mcp", old)}))
	require.NoError(t, store.UpdateMCPToolLog(ctx, "ch-flush-superseded-mcp", map[string]interface{}{"status": "success"}))

	logsBefore := chMutationIDs(t, store.db, "logs")
	mcpBefore := chMutationIDs(t, store.db, "mcp_tool_logs")
	since := time.Now().UTC().Add(-30 * time.Minute)
	require.NoError(t, store.Flush(ctx, since))
	require.NoError(t, store.FlushMCPToolLogs(ctx, since))
	assert.Empty(t, chNewMutationCommands(t, store.db, "logs", logsBefore), "superseded processing version must not trigger a flush mutation")
	assert.Empty(t, chNewMutationCommands(t, store.db, "mcp_tool_logs", mcpBefore), "superseded processing version must not trigger a flush mutation")

	found, err := store.FindByID(ctx, "ch-flush-superseded")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	mcp, err := store.FindMCPToolLog(ctx, "ch-flush-superseded-mcp")
	require.NoError(t, err)
	assert.Equal(t, "success", mcp.Status)
}

// TestClickHouseFinalAfterLightweightDelete proves the _row_exists mask left
// by a lightweight delete cannot resurrect an older ReplacingMergeTree version
// of the row under the connection-level final=1 setting, and that the
// user-triggered deletes are lightweight too.
func TestClickHouseFinalAfterLightweightDelete(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	// A background ReplacingMergeTree merge can collapse the two versions
	// written below at any moment, flaking the "both versions on disk"
	// preconditions. Stop merges while the versions are written and counted.
	// Merges must run again before the deletes: a lightweight DELETE is a
	// mutation, mutations do not execute while merges are stopped, and the
	// connection's mutations_sync=1 would make the delete hang forever
	// (verified against a live server).
	require.NoError(t, store.db.Exec("SYSTEM STOP MERGES logs").Error)
	startMerges := sync.OnceFunc(func() {
		require.NoError(t, store.db.Exec("SYSTEM START MERGES logs").Error)
	})
	t.Cleanup(startMerges)

	for _, id := range []string{"ch-final-1", "ch-final-2", "ch-final-3"} {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
		// A second ReplacingMergeTree version of the same id via read-modify-write.
		require.NoError(t, store.Update(ctx, id, map[string]interface{}{"status": "success"}))
		// Two physical versions must exist (FINAL would hide the older one),
		// otherwise the resurrection case below is not actually exercised.
		require.EqualValues(t, 2, chCountIDsNoFinal(t, store, "logs", []string{id}), "expected both versions of %s on disk before the delete", id)
		require.Equal(t, int64(1), chCountRows(t, store.db, "logs", id), "FINAL collapses them to one logical row")
	}
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{chTestMCPToolLog("ch-final-mcp", ts)}))
	startMerges()

	logsBefore := chMutationIDs(t, store.db, "logs")
	mcpBefore := chMutationIDs(t, store.db, "mcp_tool_logs")
	require.NoError(t, store.DeleteLog(ctx, "ch-final-1"))
	require.NoError(t, store.DeleteLogs(ctx, []string{"ch-final-2", "ch-final-3"}))
	require.NoError(t, store.DeleteMCPToolLogs(ctx, []string{"ch-final-mcp"}))

	for _, id := range []string{"ch-final-1", "ch-final-2", "ch-final-3"} {
		_, err := store.FindByID(ctx, id)
		assert.ErrorIs(t, err, ErrNotFound, "log %s should be deleted", id)
		assert.Equal(t, int64(0), chCountRows(t, store.db, "logs", id), "no version of %s may survive under FINAL", id)
		assert.EqualValues(t, 0, chCountIDsNoFinal(t, store, "logs", []string{id}), "both physical versions of %s must be masked, not just the newest", id)
	}
	_, err := store.FindMCPToolLog(ctx, "ch-final-mcp")
	assert.ErrorIs(t, err, ErrNotFound)

	logsCmds := chNewMutationCommands(t, store.db, "logs", logsBefore)
	require.Len(t, logsCmds, 2, "DeleteLog + DeleteLogs must issue one mutation each, got %v", logsCmds)
	assertLightweightMutations(t, "logs", logsCmds)
	mcpCmds := chNewMutationCommands(t, store.db, "mcp_tool_logs", mcpBefore)
	require.Len(t, mcpCmds, 1, "DeleteMCPToolLogs must issue one mutation, got %v", mcpCmds)
	assertLightweightMutations(t, "mcp_tool_logs", mcpCmds)
}

func chEngineFull(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var engineFull string
	require.NoError(t, db.Raw("SELECT engine_full FROM system.tables WHERE database = currentDatabase() AND name = ?", table).Scan(&engineFull).Error)
	return engineFull
}

// TestClickHouseTTLReconciledOnExistingTables covers the second half of
// #7098: CREATE TABLE IF NOT EXISTS never updates the TTL of an existing
// table, so a changed logs_store.retention_days must be reconciled with
// MODIFY TTL / REMOVE TTL at startup.
func TestClickHouseTTLReconciledOnExistingTables(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	retained := []string{"logs", "mcp_tool_logs", "webhook_deliveries"}
	// removeTTLs strips any TTL from the shared tables. REMOVE TTL errors on
	// a table that has none (BAD_ARGUMENTS), so it is only issued when one is
	// present. It runs before the initial-state check, because retention 0
	// deliberately preserves whatever an interrupted earlier run left behind,
	// and again on cleanup so every other test still sees TTL-free tables.
	removeTTLs := func() {
		t.Helper()
		for _, table := range retained {
			if strings.Contains(chEngineFull(t, store.db, table), "TTL ") {
				require.NoError(t, store.db.Exec("ALTER TABLE `"+table+"` REMOVE TTL").Error, "%s: reset TTL", table)
			}
		}
	}
	removeTTLs()
	t.Cleanup(removeTTLs)
	// managedDays asserts the table carries exactly one Bifrost-managed TTL of
	// want days, using the production parser so an appended or leftover rule
	// cannot satisfy a looser substring check.
	managedDays := func(table string, want int) {
		t.Helper()
		engineFull := chEngineFull(t, store.db, table)
		days, ok := chTTLDaysFromEngineFull(engineFull)
		require.True(t, ok, "%s: expected a managed TTL, got %q", table, engineFull)
		assert.Equal(t, want, days, "%s: %q", table, engineFull)
		assert.Equal(t, 1, strings.Count(engineFull, "TTL "), "%s: exactly one TTL clause expected in %q", table, engineFull)
	}

	for _, table := range retained {
		require.NotContains(t, chEngineFull(t, store.db, table), "TTL", "%s: fixture tables are created without retention", table)
	}

	withTTL, err := newClickHouseLogStore(ctx, clickhouseTestConfig(), 3, testLogger{})
	require.NoError(t, err)
	require.NoError(t, withTTL.Close(ctx))
	for _, table := range retained {
		managedDays(table, 3)
	}
	managedDays("async_jobs", 7)

	// A different retention replaces the TTL in place.
	longer, err := newClickHouseLogStore(ctx, clickhouseTestConfig(), 5, testLogger{})
	require.NoError(t, err)
	require.NoError(t, longer.Close(ctx))
	for _, table := range retained {
		managedDays(table, 5)
	}
	// Snapshot the complete definitions so the retention-zero restart is
	// proven to leave them byte-for-byte unchanged, not merely still matching.
	before := map[string]string{}
	for _, table := range append(retained, "async_jobs") {
		before[table] = chEngineFull(t, store.db, table)
	}

	// Retention 0 (the default when the field is omitted) means "not managed
	// by Bifrost": an existing TTL, including one an operator applied by hand
	// as the #7098 workaround, must survive a restart.
	unmanaged, err := newClickHouseLogStore(ctx, clickhouseTestConfig(), 0, testLogger{})
	require.NoError(t, err)
	require.NoError(t, unmanaged.Close(ctx))
	for table, want := range before {
		assert.Equal(t, want, chEngineFull(t, store.db, table), "%s: retention_days=0 must leave the table definition untouched", table)
	}
}

func chTestMCPToolLog(id string, ts time.Time) *MCPToolLog {
	return &MCPToolLog{
		ID:        id,
		Timestamp: ts,
		ToolName:  "search_web",
		Status:    "processing",
		CreatedAt: ts,
	}
}

func TestClickHouseMCPToolLogs(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	entries := []*MCPToolLog{
		chTestMCPToolLog("ch-mcp-1", ts),
		chTestMCPToolLog("ch-mcp-2", ts.Add(time.Millisecond)),
	}
	entries[0].RedactionMapping = `plain:{"input":{"EMAIL-1":"private@example.com"}}`
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, entries))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, nil)) // no-op

	found, err := store.FindMCPToolLog(ctx, "ch-mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "search_web", found.ToolName)
	assert.Equal(t, entries[0].RedactionMapping, found.RedactionMapping)

	// Map update.
	latency := 42.0
	require.NoError(t, store.UpdateMCPToolLog(ctx, "ch-mcp-1", map[string]interface{}{
		"status":            "success",
		"latency":           latency,
		"redaction_mapping": `plain:{"output":{"EMAIL-2":"result@example.com"}}`,
	}))
	found, err = store.FindMCPToolLog(ctx, "ch-mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	require.NotNil(t, found.Latency)
	assert.Equal(t, 42.0, *found.Latency)
	assert.Contains(t, found.RedactionMapping, "result@example.com")
	assert.Equal(t, int64(1), chCountRows(t, store.db, "mcp_tool_logs", "ch-mcp-1"))

	// Struct update preserves untouched fields and the dedup key.
	require.NoError(t, store.UpdateMCPToolLog(ctx, "ch-mcp-2", &MCPToolLog{Status: "error", Timestamp: ts.Add(time.Hour)}))
	found, err = store.FindMCPToolLog(ctx, "ch-mcp-2")
	require.NoError(t, err)
	assert.Equal(t, "error", found.Status)
	assert.Equal(t, "search_web", found.ToolName)
	assert.Equal(t, ts.Add(time.Millisecond).UnixMilli(), found.Timestamp.UnixMilli())
	assert.Equal(t, int64(1), chCountRows(t, store.db, "mcp_tool_logs", "ch-mcp-2"))

	assert.ErrorIs(t, store.UpdateMCPToolLog(ctx, "missing-id", map[string]interface{}{"status": "success"}), ErrNotFound)

	hasLogs, err := store.HasMCPToolLogs(ctx)
	require.NoError(t, err)
	assert.True(t, hasLogs)

	result, err := store.SearchMCPToolLogs(ctx, MCPToolLogSearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, result.Logs, 2)
}

// TestClickHouseHybridHasObjectSurvivesDuplicateCreate exercises the full
// HybridLogStore-over-ClickHouse flow that hybrid mode depends on: create a
// payload-bearing entry, let the async upload worker flip has_object, apply
// the completion update, then retry the initial create. The completed status,
// the has_object flag, and payload hydration must all survive the retry.
func TestClickHouseHybridHasObjectSurvivesDuplicateCreate(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objStore := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(ch, objStore, "test", hybridTestLogger{}, nil, nil)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	input := "hello from clickhouse hybrid"
	mkEntry := func() *Log {
		entry := chTestLog("ch-hybrid-1", ts)
		entry.InputHistoryParsed = []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}},
		}
		return entry
	}

	require.NoError(t, hybrid.CreateIfNotExists(ctx, mkEntry()))

	// The upload worker sets has_object asynchronously after the S3 put.
	waitForUploads(t, func() bool {
		log, err := ch.FindByID(ctx, "ch-hybrid-1")
		return err == nil && log.HasObject
	})

	// Completion update from the logging plugin's write path.
	require.NoError(t, hybrid.Update(ctx, "ch-hybrid-1", map[string]interface{}{"status": "success"}))

	// Duplicate create retry must not resurrect the stale processing row.
	require.NoError(t, hybrid.CreateIfNotExists(ctx, mkEntry()))

	found, err := hybrid.FindByID(ctx, "ch-hybrid-1")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	assert.True(t, found.HasObject)
	assert.NotEmpty(t, found.InputHistory, "payload should hydrate from the object store")
	assert.Contains(t, found.ContentSummary, input)

	require.NoError(t, hybrid.Close(ctx))
}

// TestClickHouseNodeUsageCursorDoesNotRewind guards the budget-usage gossip
// cursor against the GORM ClickHouse driver's seconds-truncation of time.Time
// args: a truncated cursor bound would rewind to the start of its second and
// double-count every row already aggregated on the previous scan.
func TestClickHouseNodeUsageCursorDoesNotRewind(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	// Sub-second offsets are the point of this test: rows land mid-second.
	base := time.Now().UTC().Truncate(time.Second).Add(288 * time.Millisecond)

	nodeID := "node-1"
	budgetIDs := `["b1"]`
	mk := func(id string, ts time.Time, cost float64) *Log {
		l := chTestLog(id, ts)
		l.Status = "success"
		l.ClusterNodeID = &nodeID
		l.BudgetIDs = &budgetIDs
		l.Cost = &cost
		return l
	}
	require.NoError(t, store.CreateIfNotExists(ctx, mk("ch-usage-1", base, 1.0)))
	require.NoError(t, store.CreateIfNotExists(ctx, mk("ch-usage-2", base.Add(200*time.Millisecond), 2.0)))
	// The scan leaves rows numbered within ClickHouseLateWindow and ClickHouseMaxClockSkew for a later scan.
	// Zero for both reads every row numbered so far, so the test does not depend on how far the server's
	// number generator runs ahead.
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 0, 0
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })

	first, err := store.GetNodeUsageAfter(ctx, nodeID, NodeUsageCursor{Timestamp: base.Add(-time.Hour)}, NodeUsageWindows{})
	require.NoError(t, err)
	assert.Equal(t, 2, first.RowCount)
	assert.InDelta(t, 3.0, first.BudgetCosts["b1"], 1e-9)

	// Re-scan from the advanced cursor: nothing new, so nothing may be
	// re-aggregated - a rewound (seconds-truncated) cursor would return both
	// rows again and double-count the budget spend.
	second, err := store.GetNodeUsageAfter(ctx, nodeID, first.NextCursor, NodeUsageWindows{})
	require.NoError(t, err)
	assert.Equal(t, 0, second.RowCount, "cursor must not rewind into already-counted rows")
	assert.Empty(t, second.BudgetCosts)
}

func TestClickHouseAsyncJobs(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	job := &AsyncJob{
		ID:          "ch-job-1",
		Status:      schemas.AsyncJobStatusProcessing,
		RequestType: schemas.ChatCompletionRequest,
		CreatedAt:   now,
	}
	require.NoError(t, store.CreateAsyncJob(ctx, job))

	found, err := store.FindAsyncJobByID(ctx, "ch-job-1")
	require.NoError(t, err)
	assert.Equal(t, schemas.AsyncJobStatusProcessing, found.Status)

	completedAt := now.Add(time.Second)
	require.NoError(t, store.UpdateAsyncJob(ctx, "ch-job-1", map[string]interface{}{
		"status":       string(schemas.AsyncJobStatusCompleted),
		"response":     `{"ok":true}`,
		"completed_at": completedAt,
	}))
	found, err = store.FindAsyncJobByID(ctx, "ch-job-1")
	require.NoError(t, err)
	assert.Equal(t, schemas.AsyncJobStatusCompleted, found.Status)
	assert.Equal(t, `{"ok":true}`, found.Response)
	assert.Equal(t, int64(1), chCountRows(t, store.db, "async_jobs", "ch-job-1"))

	// Expired job cleanup.
	expiredAt := now.Add(-time.Hour)
	expired := &AsyncJob{
		ID:          "ch-job-expired",
		Status:      schemas.AsyncJobStatusCompleted,
		RequestType: schemas.ChatCompletionRequest,
		ExpiresAt:   &expiredAt,
		CreatedAt:   now.Add(-2 * time.Hour),
	}
	require.NoError(t, store.CreateAsyncJob(ctx, expired))
	_, err = store.DeleteExpiredAsyncJobs(ctx)
	require.NoError(t, err)
	_, err = store.FindAsyncJobByID(ctx, "ch-job-expired")
	assert.Error(t, err, "expired job should be deleted")

	// Stale processing job cleanup.
	stale := &AsyncJob{
		ID:          "ch-job-stale",
		Status:      schemas.AsyncJobStatusProcessing,
		RequestType: schemas.ChatCompletionRequest,
		CreatedAt:   now.Add(-48 * time.Hour),
	}
	require.NoError(t, store.CreateAsyncJob(ctx, stale))
	_, err = store.DeleteStaleAsyncJobs(ctx, now.Add(-24*time.Hour))
	require.NoError(t, err)
	_, err = store.FindAsyncJobByID(ctx, "ch-job-stale")
	assert.Error(t, err, "stale processing job should be deleted")

	// The completed job must survive both cleanups.
	_, err = store.FindAsyncJobByID(ctx, "ch-job-1")
	assert.NoError(t, err)
}

func TestClickHouseHistograms(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	for i := 0; i < 4; i++ {
		entry := chTestLog(fmt.Sprintf("ch-hist-%d", i), ts.Add(time.Duration(i)*time.Second))
		entry.Status = "success"
		cost := 0.25
		entry.Cost = &cost
		entry.TotalTokens = 100
		entry.PromptTokens = 60
		entry.CompletionTokens = 40
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
	}

	hist, err := store.GetHistogram(ctx, SearchFilters{}, 60)
	require.NoError(t, err)
	require.NotNil(t, hist)

	costHist, err := store.GetCostHistogram(ctx, SearchFilters{}, 60)
	require.NoError(t, err)
	require.NotNil(t, costHist)

	tokenHist, err := store.GetTokenHistogram(ctx, SearchFilters{}, 60)
	require.NoError(t, err)
	require.NotNil(t, tokenHist)

	modelRankings, err := store.GetModelRankings(ctx, SearchFilters{})
	require.NoError(t, err)
	require.NotNil(t, modelRankings)
}

// The Warp history tables reach ClickHouse as generated DDL, and a wrong column
// list there only fails against a real server - which most runs do not have.
//
// The specific hazard is WarpConversation.Messages. It is a GORM association,
// not a column, and emitting it would produce DDL ClickHouse rejects at startup
// on every deployment that uses this store. This asserts the generated columns
// directly so the mistake is caught here instead.
func TestClickHouseWarpConversationDDLOmitsAssociations(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	cols, err := clickhouseColumnDefs(db, &WarpConversation{})
	require.NoError(t, err)
	names := chColumnNames(cols)
	assert.Equal(t, []string{"id", "owner_id", "title", "created_at", "updated_at"}, names)
	assert.NotContains(t, names, "messages", "the transcript is an association, not a column")

	cols, err = clickhouseColumnDefs(db, &WarpMessage{})
	require.NoError(t, err)
	assert.Equal(t,
		[]string{
			"id", "conversation_id", "created_at", "position", "role", "content",
			"tool_calls_json", "question_json", "error", "finish_reason", "total_tokens", "cost",
		},
		chColumnNames(cols))
}

// chColumnNames pulls the identifiers out of generated column definitions.
func chColumnNames(cols []string) []string {
	names := make([]string, 0, len(cols))
	for _, col := range cols {
		name, _, found := strings.Cut(strings.TrimPrefix(col, "`"), "`")
		if !found {
			continue
		}
		names = append(names, name)
	}
	return names
}

// fakeDistributedLocker stands in for the config-store lock every replica
// shares: one mutex per key, whichever store instance asks.
type fakeDistributedLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (f *fakeDistributedLocker) Acquire(ctx context.Context, key string) (context.Context, func(), error) {
	f.mu.Lock()
	if f.locks == nil {
		f.locks = map[string]*sync.Mutex{}
	}
	lock, ok := f.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		f.locks[key] = lock
	}
	f.mu.Unlock()
	lock.Lock()
	return ctx, lock.Unlock, nil
}

// Two Bifrost instances on one ClickHouse do not share rmwLocks, so a delete on
// one could land inside another's append - after its existence re-check, before
// its re-insert - and bring the deleted thread back, or an empty-thread cleanup
// could take a turn another instance was appending. Every Warp write must wait
// on the owner's shared lock, whichever instance holds it.
func TestClickHouseWarpWritesWaitForTheSharedOwnerLock(t *testing.T) {
	holder := trySetupClickHouseStore(t)
	ctx := context.Background()
	other, err := newClickHouseLogStore(ctx, clickhouseTestConfig(), 0, testLogger{})
	require.NoError(t, err)
	replica := other.(*ClickHouseLogStore)
	t.Cleanup(func() { _ = replica.Close(context.Background()) })
	locker := &fakeDistributedLocker{}
	holder.SetDistributedLocker(locker)
	replica.SetDistributedLocker(locker)

	owner := fmt.Sprintf("user:lock-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	seed := func(id string, at time.Time, messages int) {
		require.NoError(t, holder.CreateWarpConversation(ctx, &WarpConversation{ID: id, OwnerID: owner, Title: id, CreatedAt: at, UpdatedAt: at}))
		if messages > 0 {
			batch := make([]WarpMessage, 0, messages)
			for i := range messages {
				batch = append(batch, WarpMessage{ID: fmt.Sprintf("%s-m%d", id, i), Role: "user", Content: "q", CreatedAt: at})
			}
			require.NoError(t, holder.AppendWarpMessages(ctx, owner, id, batch))
		}
	}
	// Each write runs on the replica while the holder has the owner's lock, and
	// must not finish until the holder lets go.
	waitsForLock := func(t *testing.T, write func() error) {
		t.Helper()
		_, release, err := locker.Acquire(ctx, warpHistoryLockKey(owner))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			release()
			t.Fatalf("write finished while another instance held the owner's lock (err=%v)", err)
		case <-time.After(300 * time.Millisecond):
		}
		release()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("write never finished after the lock was released")
		}
	}

	t.Run("append", func(t *testing.T) {
		seed(owner+"-append", now, 0)
		waitsForLock(t, func() error {
			return replica.AppendWarpMessages(ctx, owner, owner+"-append", []WarpMessage{{ID: owner + "-append-m", Role: "user", Content: "q", CreatedAt: now}})
		})
	})
	t.Run("swap question", func(t *testing.T) {
		seed(owner+"-swap", now, 1)
		waitsForLock(t, func() error {
			_, err := replica.SwapWarpQuestion(ctx, owner, owner+"-swap", owner+"-swap-m0", "", `{}`)
			return err
		})
	})
	t.Run("delete if empty", func(t *testing.T) {
		seed(owner+"-empty", now, 0)
		waitsForLock(t, func() error {
			_, err := replica.DeleteWarpConversationIfEmpty(ctx, owner, owner+"-empty")
			return err
		})
	})
	t.Run("delete", func(t *testing.T) {
		seed(owner+"-delete", now, 1)
		waitsForLock(t, func() error { return replica.DeleteWarpConversation(ctx, owner, owner+"-delete") })
	})
	t.Run("prune", func(t *testing.T) {
		seed(owner+"-prune-old", now.Add(-time.Hour), 1)
		seed(owner+"-prune-new", now, 1)
		waitsForLock(t, func() error {
			_, err := replica.PruneWarpConversations(ctx, owner, 1)
			return err
		})
	})
	t.Run("age sweep", func(t *testing.T) {
		stale := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		seed(owner+"-stale", stale, 1)
		waitsForLock(t, func() error {
			_, err := replica.DeleteWarpConversationsOlderThan(ctx, stale.Add(time.Hour))
			return err
		})
	})
}

// A question swap writes only while the stored value is the expected one, on
// the owner's own thread, so a confirmation card is claimed once.
// On a cluster the claim path writes with a replica quorum and reads with
// sequential consistency, so a second Confirm answered by another replica sees
// the first claim. Run here against one node with the store marked clustered:
// the settings reach the server on every Warp write and swap read, and the
// claim still holds exactly once.
func TestClickHouseWarpSwapQuestionOnCluster(t *testing.T) {
	require.Equal(t, clickhouse.Settings{"insert_quorum": "auto", "insert_quorum_parallel": 0}, warpReplicaSettings(true))
	require.Equal(t, clickhouse.Settings{"select_sequential_consistency": 1}, warpReplicaSettings(false))
	single := &ClickHouseLogStore{}
	ctx := context.Background()
	require.Equal(t, ctx, single.warpReplicaContext(ctx, true), "single-node Warp queries carry no replica settings")

	store := trySetupClickHouseStore(t)
	locker := &keyRecordingLocker{}
	store.SetDistributedLocker(locker)
	store.cluster = "warp-test-cluster"
	t.Cleanup(func() { store.cluster = "" })
	owner := fmt.Sprintf("user:swap-cluster-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	require.NoError(t, store.CreateWarpConversation(ctx, &WarpConversation{ID: owner + "-c", OwnerID: owner, Title: "t", CreatedAt: now, UpdatedAt: now}))
	card := WarpMessage{ID: owner + "-card", Role: "assistant", Content: "a", QuestionJSON: `{"pending":{"token":"t"}}`, CreatedAt: now}
	require.NoError(t, store.AppendWarpMessages(ctx, owner, owner+"-c", []WarpMessage{card}))

	swapped, err := store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{}`)
	require.NoError(t, err)
	require.True(t, swapped)
	swapped, err = store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{"again":true}`)
	require.NoError(t, err)
	require.False(t, swapped, "the second claim loses")

	// With insert_quorum_parallel = 0 a replicated table takes one quorum insert
	// at a time, so writes for different owners, under different owner locks,
	// would fail each other; every quorum write also takes the one shared lock.
	// The append writes twice (messages, then the thread row), the winning claim once.
	require.Equal(t, 3, locker.count(warpQuorumWriteLockKey), "every Warp quorum write takes the shared quorum lock")

	// The delete waits for every replica (lightweight_deletes_sync = 2); the server
	// takes the setting, and the thread is gone once it returns.
	require.NoError(t, store.DeleteWarpConversation(ctx, owner, owner+"-c"))
	_, err = store.GetWarpConversation(ctx, owner, owner+"-c")
	require.ErrorIs(t, err, ErrWarpConversationNotFound)
}

// A Warp history delete on a cluster waits for every replica, so once the owner's
// lock is released no replica still shows the thread: a Confirm answered there
// would otherwise claim the card and re-insert the message, bringing it back.
// Other deletes, and every delete single-node, wait for the current replica only.
func TestClickHouseWarpHistoryDeletesWaitForEveryReplica(t *testing.T) {
	single := &ClickHouseLogStore{}
	clustered := &ClickHouseLogStore{cluster: "warp-test-cluster"}
	for _, table := range []string{"warp_messages", "warp_conversations"} {
		require.Contains(t, single.chLightweightDeleteStmt(table, "id = ?"), "lightweight_deletes_sync = 1", table)
		require.Contains(t, clustered.chLightweightDeleteStmt(table, "id = ?"), "lightweight_deletes_sync = 2", table)
	}
	require.Contains(t, clustered.chLightweightDeleteStmt("logs", "id = ?"), "lightweight_deletes_sync = 1", "only the Warp history tables wait for every replica")
	require.Contains(t, clustered.chLightweightDeleteStmt("warp_topics", "id = ?"), "lightweight_deletes_sync = 1")
}

// keyRecordingLocker is a fakeDistributedLocker that counts acquisitions per key.
type keyRecordingLocker struct {
	fakeDistributedLocker
	seenMu sync.Mutex
	seen   map[string]int
}

func (k *keyRecordingLocker) Acquire(ctx context.Context, key string) (context.Context, func(), error) {
	k.seenMu.Lock()
	if k.seen == nil {
		k.seen = map[string]int{}
	}
	k.seen[key]++
	k.seenMu.Unlock()
	return k.fakeDistributedLocker.Acquire(ctx, key)
}

func (k *keyRecordingLocker) count(key string) int {
	k.seenMu.Lock()
	defer k.seenMu.Unlock()
	return k.seen[key]
}

// A card a later turn has overtaken is not claimed, checked under the owner's
// lock that appends take.
func TestClickHouseWarpSwapQuestionRefusesOvertakenCard(t *testing.T) {
	store := trySetupClickHouseStore(t)
	store.SetDistributedLocker(&fakeDistributedLocker{})
	ctx := context.Background()
	owner := fmt.Sprintf("user:swap-overtaken-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	require.NoError(t, store.CreateWarpConversation(ctx, &WarpConversation{ID: owner + "-c", OwnerID: owner, Title: "t", CreatedAt: now, UpdatedAt: now}))
	card := WarpMessage{ID: owner + "-card", Role: "assistant", Content: "a", QuestionJSON: `{"pending":{"token":"t"}}`, CreatedAt: now}
	require.NoError(t, store.AppendWarpMessages(ctx, owner, owner+"-c", []WarpMessage{card}))
	require.NoError(t, store.AppendWarpMessages(ctx, owner, owner+"-c", []WarpMessage{{ID: owner + "-later", Role: "user", Content: "never mind", CreatedAt: now.Add(time.Second)}}))

	swapped, err := store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{}`)
	require.NoError(t, err)
	require.False(t, swapped, "an overtaken card is not claimed")
}

func TestClickHouseWarpSwapQuestion(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	owner := fmt.Sprintf("user:swap-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	require.NoError(t, store.CreateWarpConversation(ctx, &WarpConversation{ID: owner + "-c", OwnerID: owner, Title: "t", CreatedAt: now, UpdatedAt: now}))
	card := WarpMessage{ID: owner + "-card", Role: "assistant", Content: "a", QuestionJSON: `{"pending":{"token":"t"}}`, CreatedAt: now}
	require.NoError(t, store.AppendWarpMessages(ctx, owner, owner+"-c", []WarpMessage{card}))

	// Without a distributed locker the claim is refused: this process's lock
	// cannot keep a replica sharing the ClickHouse from claiming the card too.
	_, err := store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{}`)
	require.ErrorIs(t, err, ErrWarpClaimNeedsSharedLock)
	store.SetDistributedLocker(&fakeDistributedLocker{})

	swapped, err := store.SwapWarpQuestion(ctx, "other", owner+"-c", card.ID, card.QuestionJSON, `{}`)
	require.NoError(t, err)
	require.False(t, swapped, "another owner's thread is not touched")
	swapped, err = store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{}`)
	require.NoError(t, err)
	require.True(t, swapped)
	swapped, err = store.SwapWarpQuestion(ctx, owner, owner+"-c", card.ID, card.QuestionJSON, `{"again":true}`)
	require.NoError(t, err)
	require.False(t, swapped, "the second claim loses")

	thread, err := store.GetWarpConversation(ctx, owner, owner+"-c")
	require.NoError(t, err)
	require.Len(t, thread.Messages, 1, "the re-insert replaces the card rather than adding a row")
	require.Equal(t, `{}`, thread.Messages[0].QuestionJSON)
}

// lostLeaseLocker grants the lock but reports it lost at once, the way the
// config-store lock does when its lease expires mid-write.
type lostLeaseLocker struct{}

func (lostLeaseLocker) Acquire(ctx context.Context, _ string) (context.Context, func(), error) {
	held, lose := context.WithCancelCause(ctx)
	lose(errors.New("lease lost"))
	return held, func() {}, nil
}

// A write must run on the lock's context, so losing the lease stops it rather
// than letting it finish without the protection it waited for.
func TestClickHouseWarpWriteStopsWhenTheLeaseIsLost(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	owner := fmt.Sprintf("user:lease-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	require.NoError(t, store.CreateWarpConversation(ctx, &WarpConversation{ID: owner + "-c", OwnerID: owner, Title: "c", CreatedAt: now, UpdatedAt: now}))

	store.SetDistributedLocker(lostLeaseLocker{})
	err := store.AppendWarpMessages(ctx, owner, owner+"-c", []WarpMessage{{ID: owner + "-m", Role: "user", Content: "q", CreatedAt: now}})
	require.ErrorIs(t, err, context.Canceled)

	store.SetDistributedLocker(nil)
	counts, err := store.CountWarpMessages(ctx, []string{owner + "-c"})
	require.NoError(t, err)
	require.Zero(t, counts[owner+"-c"], "nothing was written without the lock")
}

func TestClickHouseBatchUpdate(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)

	for i := 0; i < 3; i++ {
		entry := chTestLog(fmt.Sprintf("ch-upd-%d", i), ts.Add(time.Duration(i)*time.Millisecond))
		entry.Status = "processing"
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
	}
	before, err := store.FindByID(ctx, "ch-upd-0")
	require.NoError(t, err)

	output := "late output"
	require.NoError(t, store.BatchUpdate(ctx, []*Log{
		// Two entries for one id in a single batch: both overlays must apply, in order.
		{ID: "ch-upd-0", TotalTokens: 15},
		{ID: "ch-upd-0", Status: "success", OutputMessageParsed: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &output}}},
		{ID: "ch-upd-1", Status: "error", ContentHidden: true},
		{ID: "ch-upd-missing", Status: "success"}, // skipped, never inserted
		nil,
	}))
	require.NoError(t, store.BatchUpdate(ctx, nil)) // no-op

	found, err := store.FindByID(ctx, "ch-upd-0")
	require.NoError(t, err)
	assert.Equal(t, "success", found.Status)
	assert.Equal(t, 15, found.TotalTokens)
	assert.Contains(t, found.OutputMessage, output)
	// Only non-zero fields overlay; the rest of the row is reproduced as it was.
	assert.Equal(t, before.Provider, found.Provider)
	assert.Equal(t, before.Model, found.Model)
	assert.Equal(t, before.InputHistory, found.InputHistory)
	assert.Equal(t, before.ContentSummary, found.ContentSummary, "content_summary is left as the row had it")
	assert.True(t, before.Timestamp.Equal(found.Timestamp))
	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", "ch-upd-0"), "re-insert supersedes the old row")

	errRow, err := store.FindByID(ctx, "ch-upd-1")
	require.NoError(t, err)
	assert.Equal(t, "error", errRow.Status)
	assert.True(t, errRow.ContentHidden)

	// A final visible decision clears the flag again.
	require.NoError(t, store.BatchUpdate(ctx, []*Log{{ID: "ch-upd-1", ContentHidden: false}}))
	errRow, err = store.FindByID(ctx, "ch-upd-1")
	require.NoError(t, err)
	assert.False(t, errRow.ContentHidden, "content_hidden is written even when false")

	untouched, err := store.FindByID(ctx, "ch-upd-2")
	require.NoError(t, err)
	assert.Equal(t, "processing", untouched.Status)

	_, err = store.FindByID(ctx, "ch-upd-missing")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestClickHouseUserAgentMappingsCRUD(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	require.NoError(t, store.db.Exec("TRUNCATE TABLE user_agent_mappings").Error)

	mime := "image/png"
	mapping := &UserAgentMapping{ID: "ch-uam-1", Pattern: "my-cli/", MatchType: "prefix", App: "My CLI", Logo: []byte{0x89, 'P', 'N', 'G'}, LogoMime: &mime, IsActive: true}
	require.NoError(t, store.CreateUserAgentMapping(ctx, mapping))

	listed, err := store.ListUserAgentMappings(ctx, false)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "My CLI", listed[0].App)
	assert.Equal(t, []byte{0x89, 'P', 'N', 'G'}, listed[0].Logo)

	require.NoError(t, store.UpdateUserAgentMapping(ctx, "ch-uam-1", &UserAgentMapping{Pattern: "my-cli/", MatchType: "prefix", App: "Renamed", IsActive: false}))
	listed, err = store.ListUserAgentMappings(ctx, false)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "Renamed", listed[0].App)
	assert.False(t, listed[0].IsActive)
	assert.Nil(t, listed[0].LogoMime)

	active, err := store.ListUserAgentMappings(ctx, true)
	require.NoError(t, err)
	assert.Empty(t, active)

	assert.ErrorIs(t, store.UpdateUserAgentMapping(ctx, "missing", &UserAgentMapping{}), gorm.ErrRecordNotFound)
	assert.ErrorIs(t, store.DeleteUserAgentMapping(ctx, "missing"), gorm.ErrRecordNotFound)

	require.NoError(t, store.DeleteUserAgentMapping(ctx, "ch-uam-1"))
	listed, err = store.ListUserAgentMappings(ctx, false)
	require.NoError(t, err)
	assert.Empty(t, listed)
}

// Update reads then re-inserts, so a delete from another instance landing in
// between would bring the mapping back. Both must wait on the shared per-id lock.
func TestClickHouseUserAgentMappingWritesWaitForTheSharedLock(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	require.NoError(t, store.db.Exec("TRUNCATE TABLE user_agent_mappings").Error)
	locker := &fakeDistributedLocker{}
	store.SetDistributedLocker(locker)
	t.Cleanup(func() { store.SetDistributedLocker(nil) })
	require.NoError(t, store.CreateUserAgentMapping(ctx, &UserAgentMapping{ID: "ch-uam-lock", Pattern: "x", MatchType: "prefix", App: "X", IsActive: true}))

	waitsForLock := func(t *testing.T, write func() error) {
		t.Helper()
		_, release, err := locker.Acquire(ctx, userAgentMappingLockKey("ch-uam-lock"))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			release()
			t.Fatalf("write finished while another instance held the mapping lock (err=%v)", err)
		case <-time.After(300 * time.Millisecond):
		}
		release()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("write never finished after the lock was released")
		}
	}

	waitsForLock(t, func() error {
		return store.UpdateUserAgentMapping(ctx, "ch-uam-lock", &UserAgentMapping{Pattern: "x", MatchType: "prefix", App: "Y", IsActive: true})
	})
	waitsForLock(t, func() error { return store.DeleteUserAgentMapping(ctx, "ch-uam-lock") })

	store.SetDistributedLocker(lostLeaseLocker{})
	assert.ErrorIs(t, store.UpdateUserAgentMapping(ctx, "ch-uam-lock", &UserAgentMapping{}), context.Canceled)
}

// The assignments table is read like logs, by time range first, so it is laid
// out like logs and expires with them. Topics must not expire at all: they
// outlive the requests they were built from.
func TestClickHouseWarpTopicTablesFollowLogsRetention(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	expiring := []string{"warp_topic_assignments", "warp_topic_unmatched"}
	removeTTLs := func() {
		t.Helper()
		for _, table := range expiring {
			if strings.Contains(chEngineFull(t, store.db, table), "TTL ") {
				require.NoError(t, store.db.Exec("ALTER TABLE `"+table+"` REMOVE TTL").Error, "%s: reset TTL", table)
			}
		}
	}
	removeTTLs()
	t.Cleanup(removeTTLs)

	assignments := chEngineFull(t, store.db, "warp_topic_assignments")
	assert.Contains(t, assignments, "PARTITION BY toYYYYMM(timestamp)")
	assert.Contains(t, assignments, "ORDER BY (timestamp, log_id)", "the sort key is also the identity a rewritten assignment replaces")
	assert.Contains(t, chEngineFull(t, store.db, "warp_topic_unmatched"), "ORDER BY log_id")
	assert.Contains(t, chEngineFull(t, store.db, "warp_topics"), "ORDER BY id")

	// Retention configured after the tables exist is applied to them, and a
	// change of retention replaces the rule instead of adding a second.
	for _, days := range []int{30, 7} {
		require.NoError(t, migrationClickHouseWarpTopicTables(ctx, store.db, "", days, testLogger{}))
		for _, table := range expiring {
			engineFull := chEngineFull(t, store.db, table)
			got, ok := chTTLDaysFromEngineFull(engineFull)
			require.True(t, ok, "%s: expected a managed TTL, got %q", table, engineFull)
			assert.Equal(t, days, got, "%s: %q", table, engineFull)
			assert.Equal(t, 1, strings.Count(engineFull, "TTL "), "%s: exactly one TTL clause expected in %q", table, engineFull)
		}
		assert.NotContains(t, chEngineFull(t, store.db, "warp_topics"), "TTL ", "topics never expire")
	}
}

// TestClickHouseUpdateTimestampHint: Update bounds its read with the row
// timestamp hint, and a hint that matches no row (wrong timestamp) falls back
// to the id alone instead of reporting the row missing.
func TestClickHouseUpdateTimestampHint(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("hint-row", ts)))

	require.NoError(t, store.Update(withLogTimestamp(ctx, ts), "hint-row", map[string]interface{}{"has_object": true}))
	row, err := store.FindByID(ctx, "hint-row")
	require.NoError(t, err)
	assert.True(t, row.HasObject, "update with the matching hint must apply")

	require.NoError(t, store.Update(withLogTimestamp(ctx, ts.Add(24*time.Hour)), "hint-row", map[string]interface{}{"status": "success"}))
	row, err = store.FindByID(ctx, "hint-row")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status, "a hint that matches nothing must fall back to the id lookup")
	assert.True(t, row.HasObject)

	err = store.Update(withLogTimestamp(ctx, ts), "hint-missing", map[string]interface{}{"has_object": true})
	assert.ErrorIs(t, err, ErrNotFound)
}

// chRowVer returns the ver of a logs row's newest version, which changes on
// every re-insert. Counting stored versions instead races background merges.
func chRowVer(t *testing.T, store *ClickHouseLogStore, id string) string {
	t.Helper()
	var ver string
	require.NoError(t, store.db.Raw("SELECT toString(ver) FROM logs WHERE id = ?", id).Scan(&ver).Error)
	require.NotEmpty(t, ver, id)
	return ver
}

// TestClickHouseMarkHasObject: one call flags every listed row whatever its
// timestamp hint (exact, zero, or wrong), reports ids with no row once, and
// leaves already-flagged rows without a new version.
func TestClickHouseMarkHasObject(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-72 * time.Hour).Truncate(time.Millisecond)
	for _, id := range []string{"mark-exact", "mark-zero", "mark-wrong", "mark-done"} {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
	}
	require.NoError(t, store.Update(ctx, "mark-done", map[string]interface{}{"has_object": true}))
	doneVer, exactVer := chRowVer(t, store, "mark-done"), chRowVer(t, store, "mark-exact")

	result, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{
		{ID: "mark-exact", Timestamp: ts},
		{ID: "mark-zero"},
		{ID: "mark-wrong", Timestamp: ts.Add(48 * time.Hour)},
		{ID: "mark-done", Timestamp: ts},
		{ID: "mark-absent", Timestamp: ts},
		{ID: "mark-absent", Timestamp: ts},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"mark-absent"}, result.Missing)
	assert.Empty(t, result.Superseded, "logs rows track no object reference, so no mark is superseded")
	for _, id := range []string{"mark-exact", "mark-zero", "mark-wrong", "mark-done"} {
		row, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.True(t, row.HasObject, id)
	}
	assert.Equal(t, doneVer, chRowVer(t, store, "mark-done"), "an already-flagged row must not be re-inserted")
	assert.NotEqual(t, exactVer, chRowVer(t, store, "mark-exact"))

	_, err = store.MarkHasObject(ctx, "warp_topics", []HasObjectMark{{ID: "x"}})
	assert.Error(t, err)
}

// TestClickHouseHybridBatchesHasObjectFlips: over ClickHouse the hybrid store
// flips has_object through the batcher, and every offloaded row ends flagged
// and hydrates.
func TestClickHouseHybridBatchesHasObjectFlips(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	hybrid := newHybridLogStore(ch, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	require.NotNil(t, hybrid.markQueue, "ClickHouse must take the batched has_object path")
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	input := "batched flip"
	entries := make([]*Log, 0, 40)
	for i := range 40 {
		e := chTestLog(fmt.Sprintf("ch-batch-%d", i), ts.Add(time.Duration(i)*time.Millisecond))
		e.InputHistoryParsed = []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}},
		}
		entries = append(entries, e)
	}
	require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, entries))
	waitForUploads(t, func() bool {
		var flagged int64
		err := ch.db.Raw("SELECT count() FROM logs WHERE id LIKE 'ch-batch-%' AND has_object").Scan(&flagged).Error
		return err == nil && flagged == 40
	})
	found, err := hybrid.FindByID(ctx, "ch-batch-7")
	require.NoError(t, err)
	assert.NotEmpty(t, found.InputHistory, "payload should hydrate from the object store")
	assert.Zero(t, hybrid.DroppedUploads())
	require.NoError(t, hybrid.Close(ctx))
}

// TestClickHouseHybridFlushMarksMissingRows: a relay flip whose row is gone
// deletes the uploaded object at once; any other flip whose row is missing is
// retried, and when the retries run out its object is deleted too, since the
// row was inserted before the upload was queued.
func TestClickHouseHybridFlushMarksMissingRows(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(ch, objects, "test", hybridTestLogger{}, nil, nil)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	relayKey := hybrid.relayLogKey(ts, "gone-relay")
	logKey := hybrid.logKey(ts, "gone-log")
	require.NoError(t, objects.Put(ctx, relayKey, []byte("{}"), nil))
	require.NoError(t, objects.Put(ctx, logKey, []byte("{}"), nil))

	retry := hybrid.flushMarks([]hasObjectMark{
		{kind: uploadKindRelay, logID: "gone-relay", timestamp: ts, key: relayKey},
		{kind: uploadKindLog, logID: "gone-log", timestamp: ts, key: logKey},
	}, false)
	_, err := objects.Get(ctx, relayKey)
	assert.ErrorIs(t, err, objectstore.ErrNotFound, "the deleted relay row's object must be removed")
	require.Len(t, retry, 1)
	assert.Equal(t, "gone-log", retry[0].logID)
	assert.Equal(t, 1, retry[0].attempts)
	assert.True(t, retry[0].retryAt.After(time.Now()))
	_, err = objects.Get(ctx, logKey)
	require.NoError(t, err, "the object stays while the row may still appear")

	assert.Empty(t, hybrid.flushMarks(retry, true))
	_, err = objects.Get(ctx, logKey)
	assert.ErrorIs(t, err, objectstore.ErrNotFound, "a row still missing after the retries was deleted, so its object goes too")
	assert.Zero(t, hybrid.DroppedUploads(), "removing a deleted row's object is not a dropped upload")
}

// TestClickHouseHybridAgentDeletedBeforeFlagRemovesObject: an A2A row deleted
// after its object was written but before the batched has_object flip ran is
// deleted with has_object=false, so DeleteAgentLogs leaves the object. The
// flip that finds the row gone must remove it.
func TestClickHouseHybridAgentDeletedBeforeFlagRemovesObject(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(ch, objects, "test", hybridTestLogger{}, nil, nil)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	body := `{"message":"to be deleted"}`
	entry := &AgentLog{
		ID: "agent-deleted-early", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-deleted-early",
		RequestBody: &body,
	}
	key := hybrid.agentLogKey(ts, entry.ID)
	dbEntry := *entry
	PrepareAgentLogDBEntry(&dbEntry, key)
	_, err := ch.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{&dbEntry})
	require.NoError(t, err)
	// The upload worker's Put has run; its flip is still queued.
	require.NoError(t, objects.Put(ctx, key, []byte(`{"request_body":"to be deleted"}`), nil))

	require.NoError(t, hybrid.DeleteAgentLogs(ctx, []string{entry.ID}))
	_, err = objects.Get(ctx, key)
	require.NoError(t, err, "DeleteAgentLogs skips the object while has_object is false")

	mark := hasObjectMark{kind: uploadKindAgent, logID: entry.ID, timestamp: ts, key: key}
	for attempt := 1; attempt <= markMaxAttempts; attempt++ {
		retry := hybrid.flushMarks([]hasObjectMark{mark}, false)
		if attempt < markMaxAttempts {
			require.Len(t, retry, 1)
			mark = retry[0]
		} else {
			assert.Empty(t, retry)
		}
	}
	_, err = objects.Get(ctx, key)
	assert.ErrorIs(t, err, objectstore.ErrNotFound, "the deleted row's object must not outlive it")
	assert.Zero(t, hybrid.DroppedUploads())
}

// TestClickHouseHybridSupersededAgentMarkLeavesFlag: payload A is written and
// its flip is still queued when an update moves the row to payload B, whose
// upload then fails. A's delayed flip must not set has_object, since the row's
// object (B) does not exist; reads must show B's bodies, and A's object, which
// no row references, must be gone.
func TestClickHouseHybridSupersededAgentMarkLeavesFlag(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newHybridLogStore(ch, objects, "test", hybridTestLogger{}, nil, nil)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	bodyA := `{"message":"payload A"}`
	bodyB := `{"message":"payload B"}`
	entry := &AgentLog{
		ID: "agent-superseded-mark", Timestamp: ts, RecordKind: "request",
		Operation: "SendMessage", Status: "success", AgentName: "fixture", RequestID: "req-agent-superseded-mark",
		RequestBody: &bodyA,
	}
	keyA := hybrid.agentLogKey(ts, entry.ID)
	dbEntry := *entry
	PrepareAgentLogDBEntry(&dbEntry, keyA)
	_, err := ch.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{&dbEntry})
	require.NoError(t, err)
	payloadA, err := MarshalAgentLogPayload(entry)
	require.NoError(t, err)
	require.NoError(t, objects.Put(ctx, keyA, payloadA, nil)) // A's Put ran; its flip is queued

	objects.PutErr = assert.AnError
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"request_body": bodyB}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })
	objects.PutErr = nil

	assert.Empty(t, hybrid.flushMarks([]hasObjectMark{{kind: uploadKindAgent, logID: entry.ID, timestamp: ts, key: keyA}}, false))
	row, err := ch.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject, "a mark for a superseded object must not flag the row")
	require.NotNil(t, row.PayloadReference)
	assert.NotEqual(t, keyA, *row.PayloadReference)
	found, err := hybrid.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	require.NotNil(t, found.RequestBody)
	assert.Equal(t, bodyB, *found.RequestBody)
	_, err = objects.Get(ctx, keyA)
	assert.ErrorIs(t, err, objectstore.ErrNotFound, "the superseded object must be deleted")

	// A mark for the object the row does reference still applies.
	result, err := ch.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts, Key: *row.PayloadReference}})
	require.NoError(t, err)
	assert.Empty(t, result.Superseded)
	row, err = ch.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.True(t, row.HasObject)
}

// BenchmarkClickHouseUpdateHasObject measures the hybrid store's has_object
// flip on a logs table with many active parts, with and without the row
// timestamp hint the upload worker now passes. Merges are stopped so the part
// count stays fixed, matching a server whose merges lag the insert rate.
// Without the hint the read is the bare id lookup Update made before.
//
// batched_per_row runs MarkHasObject over chRMWBatchChunk rows at a time, and
// b.N counts rows, so its ns/op and allocs/op are per row like the others.
//
// Size the table with BENCH_CH_ROWS (default 1,000,000) and BENCH_CH_PARTS
// (default 200 seed inserts).
func BenchmarkClickHouseUpdateHasObject(b *testing.B) {
	store := trySetupClickHouseStore(b)
	ctx := context.Background()
	rows, parts := 1_000_000, 200
	if v := os.Getenv("BENCH_CH_ROWS"); v != "" {
		_, _ = fmt.Sscan(v, &rows)
	}
	if v := os.Getenv("BENCH_CH_PARTS"); v != "" {
		_, _ = fmt.Sscan(v, &parts)
	}
	base := time.Now().Add(-90 * 24 * time.Hour).Truncate(time.Millisecond)
	stepMs := int64(90*24*time.Hour/time.Millisecond) / int64(rows)
	require.NoError(b, store.db.Exec("SYSTEM STOP MERGES logs").Error)
	b.Cleanup(func() { _ = store.db.Exec("SYSTEM START MERGES logs").Error })
	perPart := rows / parts
	for p := 0; p < parts; p++ {
		// Interleave rows across parts so every part spans the whole 90 days, like
		// re-inserted updates and late completions do on a live table.
		require.NoError(b, store.db.Exec(fmt.Sprintf(`INSERT INTO logs (id, timestamp, created_at, object_type, provider, model, status, content_summary)
SELECT concat('bench-', toString(n)), fromUnixTimestamp64Milli(toInt64(%d + n * %d)), fromUnixTimestamp64Milli(toInt64(%d + n * %d)),
       'chat.completion', 'openai', 'gpt-4o', 'success', repeat('x', 1024)
FROM (SELECT number * %d + %d AS n FROM numbers(%d))`,
			base.UnixMilli(), stepMs, base.UnixMilli(), stepMs, parts, p, perPart)).Error)
	}
	var active int64
	require.NoError(b, store.db.Raw("SELECT count() FROM system.parts WHERE database = currentDatabase() AND table = 'logs' AND active").Scan(&active).Error)
	var version string
	require.NoError(b, store.db.Raw("SELECT version()").Scan(&version).Error)
	b.Logf("clickhouse %s, %d rows, %d active parts, skip indexes under FINAL: %v", version, rows, active, store.idLookupSkipIndexes)

	// Go runs every sub-benchmark more than once (a b.N=1 probe, then the
	// measured run), so rows are drawn from cursors that survive those reruns:
	// no row is flagged twice, and every measured batch writes all its rows.
	// The per-row cases take rows from the first half of the table and the
	// batched case from the second, scattered by a stride coprime with each range.
	total := perPart * parts
	half := total / 2
	blocks := half / chRMWBatchChunk
	const stride = 7919
	if half%stride == 0 || blocks%stride == 0 {
		b.Fatalf("pick BENCH_CH_ROWS so that %d does not divide the row or block count", stride)
	}
	rowAt := func(n int) (string, time.Time) {
		return fmt.Sprintf("bench-%d", n), base.Add(time.Duration(int64(n)*stepMs) * time.Millisecond)
	}
	rowCursor := 0
	nextRow := func(b *testing.B) (string, time.Time) {
		if rowCursor >= half {
			b.Fatalf("per-row cases used all %d rows of their half; raise BENCH_CH_ROWS", half)
		}
		n := (rowCursor*stride + 13) % half
		rowCursor++
		return rowAt(n)
	}
	update := map[string]interface{}{"has_object": true}
	b.Run("no_hint", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, _ := nextRow(b)
			if err := store.Update(ctx, id, update); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("timestamp_hint", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, ts := nextRow(b)
			if err := store.Update(withLogTimestamp(ctx, ts), id, update); err != nil {
				b.Fatal(err)
			}
		}
	})
	// What the upload batcher does: one MarkHasObject per chRMWBatchChunk rows
	// that finished uploading close together, so their timestamps are near.
	// b.N counts rows, so the last call of a run carries only the rows left
	// in b.N; Go divides the time by b.N, and a full-size last batch would
	// spread more rows' work over fewer counted ones.
	blockCursor, rowsSent := 0, 0
	b.Run("batched_per_row", func(b *testing.B) {
		b.ReportAllocs()
		marks := make([]HasObjectMark, chRMWBatchChunk)
		for i := 0; i < b.N; i += chRMWBatchChunk {
			if blockCursor >= blocks {
				b.Fatalf("batched case used all %d blocks; raise BENCH_CH_ROWS", blocks)
			}
			first := half + ((blockCursor*stride+13)%blocks)*chRMWBatchChunk
			blockCursor++
			batch := marks[:min(chRMWBatchChunk, b.N-i)]
			for j := range batch {
				id, ts := rowAt(first + j)
				batch[j] = HasObjectMark{ID: id, Timestamp: ts}
			}
			rowsSent += len(batch)
			if result, err := store.MarkHasObject(ctx, "logs", batch); err != nil || len(result.Missing) > 0 {
				b.Fatalf("MarkHasObject: missing %v, err %v", result.Missing, err)
			}
		}
		b.StopTimer()
		var flagged int64
		require.NoError(b, store.db.Raw("SELECT count() FROM logs WHERE has_object AND toUInt64(substring(id, 7)) >= ?", half).Scan(&flagged).Error)
		require.EqualValues(b, rowsSent, flagged, "every row sent must be a fresh row flagged once")
	})
}

// TestClickHouseMarkHasObjectRecordsStoreID: the batched flip writes the store id with has_object, re-inserts a row
// only when the id changes, and leaves the column unset for a mark without one.
func TestClickHouseMarkHasObjectRecordsStoreID(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-24 * time.Hour).Truncate(time.Millisecond)
	for _, id := range []string{"store-eu", "store-none", "store-moved"} {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
	}

	_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{
		{ID: "store-eu", Timestamp: ts, StoreID: "eu"},
		{ID: "store-none", Timestamp: ts},
		{ID: "store-moved", Timestamp: ts, StoreID: "eu"},
	})
	require.NoError(t, err)
	for id, want := range map[string]string{"store-eu": "eu", "store-moved": "eu"} {
		row, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.True(t, row.HasObject, id)
		require.NotNil(t, row.ObjectStoreID, id)
		assert.Equal(t, want, *row.ObjectStoreID, id)
	}
	none, err := store.FindByID(ctx, "store-none")
	require.NoError(t, err)
	assert.True(t, none.HasObject)
	assert.Nil(t, none.ObjectStoreID, "a mark without a store id leaves the column unset")

	sameVer := chRowVer(t, store, "store-eu")
	movedVer := chRowVer(t, store, "store-moved")
	_, err = store.MarkHasObject(ctx, "logs", []HasObjectMark{
		{ID: "store-eu", Timestamp: ts, StoreID: "eu"},
		{ID: "store-moved", Timestamp: ts, StoreID: "us"},
	})
	require.NoError(t, err)
	assert.Equal(t, sameVer, chRowVer(t, store, "store-eu"), "the same store id does not re-insert the row")
	assert.NotEqual(t, movedVer, chRowVer(t, store, "store-moved"), "a new store id does")
	moved, err := store.FindByID(ctx, "store-moved")
	require.NoError(t, err)
	assert.Equal(t, "us", *moved.ObjectStoreID)
}

// sharedMarkerInner is sharedInner over a store that batches has_object flips, keeping the batched path.
type sharedMarkerInner struct {
	sharedInner
	marker hasObjectMarker
}

func (s sharedMarkerInner) MarkHasObject(ctx context.Context, table string, marks []HasObjectMark) (HasObjectMarkResult, error) {
	return s.marker.MarkHasObject(ctx, table, marks)
}

// TestClickHouseHybridReadsPeerStore: over ClickHouse, a row offloaded by one region names its store through the
// batched flip, and another region reads and deletes it there.
func TestClickHouseHybridReadsPeerStore(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	ctx := context.Background()
	euBucket := objectstore.NewInMemoryObjectStore()
	usBucket := objectstore.NewInMemoryObjectStore()
	eu := newTestRegion(sharedMarkerInner{sharedInner{ch}, ch}, "eu", euBucket)
	us := newTestRegion(sharedMarkerInner{sharedInner{ch}, ch}, "us", usBucket)
	us.peers = map[string]*objectTarget{"eu": {id: "eu", objects: euBucket, prefix: "eu-logs", objectExt: jsonObjectExt}}
	defer eu.Close(ctx)
	defer us.Close(ctx)
	require.NotNil(t, eu.markQueue, "ClickHouse must take the batched has_object path")

	entry := newChatLog("ch-eu", "bonjour")
	entry.Timestamp = entry.Timestamp.Truncate(time.Millisecond)
	require.NoError(t, eu.CreateIfNotExists(ctx, entry))
	waitForUploads(t, func() bool {
		row, err := ch.FindByID(ctx, "ch-eu")
		return err == nil && row.HasObject && row.ObjectStoreID != nil && *row.ObjectStoreID == "eu"
	})

	found, err := us.FindByID(ctx, "ch-eu")
	require.NoError(t, err)
	assert.Contains(t, found.OutputMessage, "bonjour")

	require.NoError(t, us.DeleteLogs(ctx, []string{"ch-eu"}))
	assert.Equal(t, 0, euBucket.Len())
	assert.Equal(t, 0, usBucket.Len())
}

// TestClickHouseUsageTotalsReadsAroundTheCut checks the usage read on ClickHouse: chunks of rows in snowflake
// order, the window bound, a row whose inc_number is the column default rather than its own (read once, by
// timestamp), and a second CatchUp that reads only the rows logged since.
func TestClickHouseUsageTotalsReadsAroundTheCut(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	// The test drops and re-adds mcp_tool_logs.inc_number. The test database may be fresh or upgraded, so the
	// cleanup puts back the definition the test found.
	var column struct {
		Type              string
		DefaultExpression string
	}
	require.NoError(t, ch.db.Raw("SELECT type, default_expression FROM system.columns WHERE database = currentDatabase() AND table = 'mcp_tool_logs' AND name = 'inc_number'").Scan(&column).Error)
	require.NotEmpty(t, column.Type)
	t.Cleanup(func() {
		restore := "ALTER TABLE mcp_tool_logs ADD COLUMN inc_number " + column.Type
		if column.DefaultExpression != "" {
			restore += " DEFAULT " + column.DefaultExpression
		}
		for _, statement := range []string{
			"ALTER TABLE mcp_tool_logs DROP INDEX IF EXISTS idx_mcp_logs_inc_number",
			"ALTER TABLE mcp_tool_logs DROP COLUMN IF EXISTS inc_number",
			restore,
			"ALTER TABLE mcp_tool_logs ADD INDEX idx_mcp_logs_inc_number inc_number TYPE minmax GRANULARITY 1",
			// ADD INDEX leaves the parts already on the table unindexed, and startup reconciliation skips an
			// index that is already defined, so the restore backfills them itself.
			"ALTER TABLE mcp_tool_logs MATERIALIZE INDEX idx_mcp_logs_inc_number SETTINGS mutations_sync = 2",
		} {
			if err := ch.db.Exec(statement).Error; err != nil {
				t.Errorf("restoring mcp_tool_logs.inc_number: %s: %v", statement, err)
			}
		}
	})
	oldSpan, oldWindow, oldSkew := UsageChunkSpan, ClickHouseLateWindow, ClickHouseMaxClockSkew
	UsageChunkSpan, ClickHouseLateWindow = 2, 200*time.Millisecond
	t.Cleanup(func() { UsageChunkSpan, ClickHouseLateWindow, ClickHouseMaxClockSkew = oldSpan, oldWindow, oldSkew })
	ctx := context.Background()
	now := time.Now().UTC()

	logRow := func(id string, when time.Time, status string, cost float64, tokens int) {
		t.Helper()
		require.NoError(t, ch.CreateIfNotExists(ctx, &Log{
			ID: id, Timestamp: when, Object: "chat.completion", Provider: "openai", Model: "m", Status: status,
			Cost: &cost, TotalTokens: tokens, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"},
		}))
	}
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		logRow(id, now.Add(-time.Duration(i+1)*time.Minute), "success", 1, 10)
	}
	logRow("too-old", now.Add(-72*time.Hour), "success", 100, 1000)
	// mcp_tool_logs as an older release left it: rows and no inc_number. Adding the column the way the
	// migration does leaves the legacy row NULL and numbers the rows inserted after.
	require.NoError(t, ch.db.Exec("ALTER TABLE mcp_tool_logs DROP INDEX IF EXISTS idx_mcp_logs_inc_number").Error)
	require.NoError(t, ch.db.Exec("ALTER TABLE mcp_tool_logs DROP COLUMN inc_number").Error)
	// Three legacy rows, two of them with one timestamp, so with chunks of two the paged read splits the tie and
	// goes on by id.
	require.NoError(t, ch.db.Exec(`INSERT INTO mcp_tool_logs (id, timestamp, tool_name, server_label, status, cost, budget_ids, rate_limit_ids, created_at)
VALUES ('legacy', now64(3) - INTERVAL 2 HOUR, 't', 's', 'success', 2, '["b1"]', '["r1"]', now64(3) - INTERVAL 2 HOUR),
       ('legacy-b', now64(3) - INTERVAL 1 HOUR, 't', 's', 'success', 2, '["b1"]', '["r1"]', now64(3) - INTERVAL 1 HOUR),
       ('legacy-c', now64(3) - INTERVAL 1 HOUR, 't', 's', 'success', 2, '["b1"]', '["r1"]', now64(3) - INTERVAL 1 HOUR)`).Error)
	existing, err := clickhouseExistingColumns(ctx, ch.db, "mcp_tool_logs")
	require.NoError(t, err)
	require.NoError(t, clickhouseAddIncNumber(ctx, ch.db, "mcp_tool_logs", "", existing, testLogger{}))
	budgets, limits, cost := `["b1"]`, `["r1"]`, 3.0
	require.NoError(t, ch.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{{ID: "tool", Timestamp: now.Add(-10 * time.Minute), ToolName: "t", ServerLabel: "s", Status: "success", Cost: &cost, BudgetIDs: &budgets, RateLimitIDs: &limits, CreatedAt: now}}))
	var nulls []string
	require.NoError(t, ch.db.Raw("SELECT id FROM mcp_tool_logs WHERE ifNull(inc_number, -1) = -1").Scan(&nulls).Error)
	require.ElementsMatch(t, []string{"legacy", "legacy-b", "legacy-c"}, nulls, "only the rows from before the column are unnumbered")

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 14, 50, 9, "five numbered logs and the numbered tool call in chunks of two, plus each legacy row once")
	require.EqualValues(t, 9, totals.Rows())
	first := progress.Cut["logs"]
	lag, err := totals.Lag(ctx)
	require.NoError(t, err)
	require.Zero(t, lag)

	logRow("late", now.Add(-30*time.Minute), "success", 1, 10)
	progress, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	require.Greater(t, progress.Cut["logs"], first)
	requireTotals(t, totals, 15, 60, 10, "the second catch-up reads the late row only, and not the legacy rows again")

	// The ghost reader leaves rows numbered within ClickHouseLateWindow and ClickHouseMaxClockSkew for the next
	// scan. The rows take numbers two hours apart around the server's current number, against a window and
	// then a skew of an hour that drop to zero between the scans, so no step depends on how long the test takes.
	ClickHouseLateWindow, ClickHouseMaxClockSkew = time.Hour, 0
	var current int64
	require.NoError(t, ch.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&current).Error)
	ghost := func(id string, number int64) {
		t.Helper()
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, budget_ids, cluster_node_id, inc_number)
VALUES (?, now64(3), 'chat.completion', 'openai', 'm', 'success', 1, '["b1"]', 'n1', ?)`, id, number).Error)
	}
	ghost("ghost-old", current-((2*time.Hour).Milliseconds()<<22))
	ghost("ghost-fresh", current)
	agg, err := ch.GetNodeUsageAfter(ctx, "n1", NodeUsageCursor{Timestamp: now.Add(-time.Hour)}, NodeUsageWindows{})
	require.NoError(t, err)
	require.Equal(t, 1, agg.RowCount, "the row numbered within the window waits for the next scan")
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 0, time.Hour
	agg, err = ch.GetNodeUsageAfter(ctx, "n1", agg.NextCursor, NodeUsageWindows{})
	require.NoError(t, err)
	require.Zero(t, agg.RowCount, "the row numbered within the skew waits too")
	ClickHouseMaxClockSkew = 0
	agg, err = ch.GetNodeUsageAfter(ctx, "n1", agg.NextCursor, NodeUsageWindows{})
	require.NoError(t, err)
	require.Equal(t, 1, agg.RowCount, "the next scan picks it up, by inc_number")
}

// chVerMillis is the unix millisecond, on the test server's clock, of the snowflake millisecond of number
// shifted by delta, for writing a row's ver as if it was inserted then.
func chVerMillis(t *testing.T, ch *ClickHouseLogStore, number int64, delta time.Duration) int64 {
	t.Helper()
	var offset int64
	require.NoError(t, ch.db.Raw("SELECT bitShiftRight(toInt64(generateSnowflakeID()), 22) - toUnixTimestamp64Milli(now64(3))").Scan(&offset).Error)
	return number>>22 - offset + delta.Milliseconds()
}

// TestClickHouseSweepLateFindsRowsThatAppearBelowACut checks the late-row sweep: a row that takes a number
// below a cut and was inserted before it, but becomes readable after the cut was read, as an insert on
// another replica can, is found once the window has passed. Its usage goes to the counters still followed
// and is returned for the counters already retired, and a second sweep finds nothing.
func TestClickHouseSweepLateFindsRowsThatAppearBelowACut(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the on-time row")
	require.True(t, totals.Pending())
	// The budget's batch is committed; the rate limit's is not yet.
	totals.Retire(UsageBudget, "b1")

	// A row numbered just below the cut, inserted before it on another replica, that only now becomes readable.
	cut := progress.Cut["logs"]
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('late', now64(3) - INTERVAL 30 SECOND, 'chat.completion', 'openai', 'm', 'success', 5, 7, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`, cut-1, chVerMillis(t, ch, cut, -time.Second)).Error)

	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.False(t, totals.Pending())
	require.Len(t, late, 1)
	require.Equal(t, UsageBudget, late[0].Kind)
	require.Equal(t, "b1", late[0].ID)
	require.Equal(t, 5.0, late[0].Value)
	got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 17.0, got, "the followed rate limit gets the late row's tokens")
	got, _, _ = totals.Value(UsageRateLimitRequests, "r1")
	require.Equal(t, 2.0, got)

	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	late, err = totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Empty(t, late, "a row found once is not found again")
	got, _, _ = totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 17.0, got)
}

// TestClickHouseSweepLateReachesBackByTheClockSkew checks that the sweep also finds a late row numbered below
// the cut by more than ClickHouseLateWindow but within ClickHouseMaxClockSkew, as a row inserted on a server
// whose clock is behind gets, and not one numbered further back than both.
func TestClickHouseSweepLateReachesBackByTheClockSkew(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 300*time.Millisecond, 5*time.Second
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the on-time row")

	// Rows that only now become readable: one numbered 2s below the cut, past the window but within the
	// skew, and one numbered 6s below it, past both.
	cut := progress.Cut["logs"]
	for id, back := range map[string]time.Duration{"skewed": 2 * time.Second, "too-far": 6 * time.Second} {
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number)
VALUES (?, now64(3) - INTERVAL 30 SECOND, 'chat.completion', 'openai', 'm', 'success', 5, 7, '["b1"]', '["r1"]', ?)`, id, cut-(back.Milliseconds()<<22)).Error)
	}

	_, err = totals.SweepLate(ctx, true)
	require.NoError(t, err)
	requireTotals(t, totals, 6, 17, 2, "only the row within the skew is swept")
}

// TestClickHouseUsageReadsTheMarkers checks the ClickHouse marker match: a marked row counts no request or
// no tokens, and a caller's key of a marker's name marks nothing.
func TestClickHouseUsageReadsTheMarkers(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	ctx := context.Background()
	now := time.Now().UTC()
	write := func(id string, skipRequests, skipTokens bool, metadata map[string]any) {
		t.Helper()
		cost := 1.0
		require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: id, Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
			Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"},
			MetadataParsed: metadata, GovernanceSkipRequests: skipRequests, GovernanceSkipTokens: skipTokens}))
	}
	write("settlement", true, false, map[string]any{MetadataSkipRequests: false})
	write("stored run read", false, true, nil)
	write("labelled", false, false, map[string]any{MetadataSkipRequests: true, MetadataSkipTokens: "true"})
	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 3, 20, 2, "the settlement counts no request, the stored run read no tokens")

	// Each marker drops only its own count, on its own row, and caller metadata sets neither.
	rows, err := ch.ReadUsageRowsByID(ctx, "logs", []string{"settlement", "stored run read", "labelled"})
	require.NoError(t, err)
	got := make(map[string][2]int64, len(rows))
	for _, row := range rows {
		got[row.ID] = [2]int64{row.Requests, row.Tokens}
	}
	require.Equal(t, map[string][2]int64{
		"settlement":      {0, 10},
		"stored run read": {1, 0},
		"labelled":        {1, 10},
	}, got, "requests and tokens per row")
}

// TestClickHouseUsageReadsTheCachedReads checks that the ClickHouse reads carry a row's cached reads, by range
// and by id, so a counter that leaves them out adds the row's tokens less them.
func TestClickHouseUsageReadsTheCachedReads(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	ctx := context.Background()
	now := time.Now().UTC()
	row := chTestLog("cached", now.Add(-time.Minute))
	row.Status, row.TotalTokens, row.CachedReadTokens = "success", 100, 60
	row.RateLimitIDsParsed = []string{"r1", "r2"}
	require.NoError(t, ch.CreateIfNotExists(ctx, row))
	since := now.Add(-48 * time.Hour)
	totals := NewUsageTotals(ch, []UsageCounter{
		{Kind: UsageRateLimitTokens, ID: "r1", Since: since},
		{Kind: UsageRateLimitTokens, ID: "r2", Since: since, ExcludeCachedReads: true},
	})
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	gross, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.EqualValues(t, 100, gross)
	net, _, _ := totals.Value(UsageRateLimitTokens, "r2")
	require.EqualValues(t, 40, net)
	rows, err := ch.ReadUsageRowsByID(ctx, "logs", []string{"cached"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 60, rows[0].CachedReads)
}

// TestClickHouseUsageReadsTheLimitRefs checks that the ClickHouse reads return and count a row that names nothing but
// limits with windows, and that a retired counter's late row comes back in every unit.
func TestClickHouseUsageReadsTheLimitRefs(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	ctx, now := context.Background(), time.Now().UTC()
	row := chTestLog("refs", now.Add(-time.Minute))
	row.Status, row.TotalTokens, row.CachedReadTokens, row.LimitRefs = "success", 100, 60, schemas.LimitRefs{consumerRef("ana"), consumerRef("bo")}
	row.BudgetIDsParsed, row.RateLimitIDsParsed = nil, nil
	require.NoError(t, ch.CreateIfNotExists(ctx, row))
	ana, bo := consumerWindow("day", "ana", now.Add(-24*time.Hour)), consumerWindow("day", "bo", now.Add(-24*time.Hour))
	bo.ExcludeCachedReads = true
	totals := NewUsageTotals(ch, nil)
	totals.Follow(ana, bo)
	rows, _, err := totals.ExpectedRows(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, rows)
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	got, _, _ := totals.WindowValue(ana.UsageWindowKey)
	require.EqualValues(t, 100, got.Tokens)
	require.EqualValues(t, 1, got.Requests)
	got, _, _ = totals.WindowValue(bo.UsageWindowKey)
	require.EqualValues(t, 40, got.Tokens)
	byID, err := ch.ReadUsageRowsByID(ctx, "logs", []string{"refs"})
	require.NoError(t, err)
	require.Len(t, byID, 1)
	require.Equal(t, row.LimitRefs, byID[0].LimitRefs)
}

// failingSweepReader fails one read of the logs table once armed, so a test can stop a sweep partway.
type failingSweepReader struct {
	UsageCutReader
	armed  bool
	reads  int
	failAt int
	afters []int64 // the after of each read of logs once armed
}

// ReadUsageRows fails the failAt-th read of logs after the reader is armed, and reads through otherwise.
func (r *failingSweepReader) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	if r.armed && table == "logs" {
		r.afters = append(r.afters, after)
		r.reads++
		if r.reads == r.failAt {
			return nil, 0, errors.New("read failed")
		}
	}
	return r.UsageCutReader.ReadUsageRows(ctx, table, after, upTo, since)
}

// TestClickHouseSweepLateReturnsPartialChargesOnce checks that a sweep that fails partway returns the charges
// it found before the error, and that the retry returns only the rest, not those again.
func TestClickHouseSweepLateReturnsPartialChargesOnce(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldSpan, oldWindow, oldSkew := UsageChunkSpan, ClickHouseLateWindow, ClickHouseMaxClockSkew
	UsageChunkSpan, ClickHouseLateWindow, ClickHouseMaxClockSkew = 2, 300*time.Millisecond, 5*time.Second
	t.Cleanup(func() { UsageChunkSpan, ClickHouseLateWindow, ClickHouseMaxClockSkew = oldSpan, oldWindow, oldSkew })
	ctx := context.Background()
	now := time.Now().UTC()
	// The on-time row is numbered a minute back, below any window the sweep reads, so where it sorts among
	// the late rows does not depend on how long the test takes.
	var current int64
	require.NoError(t, ch.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&current).Error)
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number)
VALUES ('on-time', now64(3) - INTERVAL 1 MINUTE, 'chat.completion', 'openai', 'm', 'success', 1, 10, '["b1"]', '["r1"]', ?)`, current-(time.Minute.Milliseconds()<<22)).Error)

	reader := &failingSweepReader{UsageCutReader: ch, failAt: 2}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	totals.Retire(UsageBudget, "b1")

	// Two rows inserted before the cut that only now become readable, 3s and 1s below it. The sweep reads them in separate
	// chunks, and the second chunk's read fails the first time.
	cut := progress.Cut["logs"]
	for id, row := range map[string]struct {
		back time.Duration
		cost float64
	}{"late-1": {3 * time.Second, 5}, "late-2": {time.Second, 7}} {
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES (?, now64(3) - INTERVAL 30 SECOND, 'chat.completion', 'openai', 'm', 'success', ?, 1, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`, id, row.cost, cut-(row.back.Milliseconds()<<22), chVerMillis(t, ch, cut, -row.back)).Error)
	}

	reader.armed = true
	late, err := totals.SweepLate(ctx, true)
	require.Error(t, err)
	require.Len(t, late, 1, "the charge found before the error comes back with it")
	require.Equal(t, 5.0, late[0].Value)
	require.True(t, totals.Pending(), "the window the error stopped stays queued")
	failed := reader.afters[reader.failAt-1]

	late, err = totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Equal(t, failed, reader.afters[reader.failAt], "the retry starts at the chunk that failed")
	require.Len(t, late, 1, "the retry returns only the charge not returned yet")
	require.Equal(t, 7.0, late[0].Value)
	require.False(t, totals.Pending())
}

// TestClickHouseSweepLateSetsProcessingRowsAside checks that a late row the sweep finds still processing is
// set aside like one CatchUp reads: once final, the next CatchUp adds it to the counters still followed, and
// a retired counter gets nothing from it, since the request charges that counter itself when it finishes.
func TestClickHouseSweepLateSetsProcessingRowsAside(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 1, 10, 1, "the on-time row")
	totals.Retire(UsageBudget, "b1")

	// A row numbered just below the cut that becomes readable late, while its request is still running. The
	// request started 30s before the cut and its final version records that it ended a second after it.
	stamp := chVerMillis(t, ch, progress.Cut["logs"], -30*time.Second)
	late := func(status string, cost float64, tokens int, latency *float64) {
		t.Helper()
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, latency, budget_ids, rate_limit_ids, inc_number)
VALUES ('late', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', ?, ?, ?, ?, '["b1"]', '["r1"]', ?)`, stamp, status, cost, tokens, latency, progress.Cut["logs"]-1).Error)
	}
	late("processing", 0, 0, nil)
	found, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Empty(t, found, "a processing row charges no retired counter")

	// The request finishes; the next CatchUp settles the row into the counter still followed.
	latency := 31000.0
	late("success", 5, 7, &latency)
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 17.0, got)
	got, _, _ = totals.Value(UsageRateLimitRequests, "r1")
	require.Equal(t, 2.0, got)
	_, _, ok := totals.Value(UsageBudget, "b1")
	require.False(t, ok, "the retired budget is not followed")
	found, err = totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Empty(t, found, "the settled row is not found again as late")
}

// TestClickHouseLaggedProcessingRowChargesRetiredCounter checks a read replica that lags: a request completes
// before the cut, and charged its counter live, but the read still sees its row processing. The batch installs
// the counter without that usage and retires it. When the row is then read final, by the next CatchUp's
// settling or by the final late sweep, its request ended before the cut, so its usage is returned for the
// retired counter, once. The row is numbered a minute back, as a request that started long before the cut is,
// below every sweep window, so only the read by id can find it.
func TestClickHouseLaggedProcessingRowChargesRetiredCounter(t *testing.T) {
	for _, settleBy := range []string{"catch-up", "final sweep"} {
		t.Run(settleBy, func(t *testing.T) {
			ch := trySetupClickHouseStore(t)
			require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
			oldWindow := ClickHouseLateWindow
			ClickHouseLateWindow = 300 * time.Millisecond
			t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
			ctx := context.Background()
			now := time.Now().UTC()
			stamp := now.Add(-30 * time.Second).UnixMilli()
			// The processing version, with a version time well before the cut, so the final version below is newer.
			var number int64
			require.NoError(t, ch.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&number).Error)
			number -= time.Minute.Milliseconds() << 22
			require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('lagged', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', 'processing', 0, 0, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`, stamp, number, now.Add(-10*time.Second).UnixMilli()).Error)

			totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
			progress, err := totals.CatchUp(ctx)
			require.NoError(t, err)
			requireTotals(t, totals, 0, 0, 0, "the read sees the row processing")
			totals.Retire(UsageBudget, "b1")

			// The final version, inserted just before the cut, becomes readable only now.
			cut := progress.Cut["logs"]
			require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('lagged', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', 'success', 5, 7, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`, stamp, number, chVerMillis(t, ch, cut, -time.Millisecond)).Error)

			if settleBy == "catch-up" {
				_, err = totals.CatchUp(ctx)
				require.NoError(t, err)
				require.True(t, totals.Pending(), "the late charge waits for SweepLate")
			}
			late, err := totals.SweepLate(ctx, true)
			require.NoError(t, err)
			require.Len(t, late, 1)
			require.Equal(t, UsageBudget, late[0].Kind)
			require.Equal(t, "b1", late[0].ID)
			require.Equal(t, 5.0, late[0].Value)
			got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
			require.Equal(t, 7.0, got, "the rate limit still followed gets the final row's tokens")

			_, err = totals.CatchUp(ctx)
			require.NoError(t, err)
			late, err = totals.SweepLate(ctx, true)
			require.NoError(t, err)
			require.Empty(t, late, "the row is charged once")
			got, _, _ = totals.Value(UsageRateLimitTokens, "r1")
			require.Equal(t, 7.0, got)
		})
	}
}

// TestClickHouseSweepLateSkipsRowsChargedAfterTheCut checks that a late row whose request ended after a retired
// counter's cut is not returned for that counter. Its request was in flight at the cut with
// no ticket yet, so it waited for the counter's thaw and charged it live, then wrote its final row, which
// keeps its number below the cut. Returning it would charge the counter twice.
func TestClickHouseSweepLateSkipsRowsChargedAfterTheCut(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	totals.Retire(UsageBudget, "b1")

	// The request's processing row, numbered below the cut and inserted before it on a replica the read
	// missed, and its final row, inserted after the thaw with the same number.
	// Both versions share one timestamp, so they have the same sort key and FINAL keeps only the newer one.
	// The request started 30s before the cut and its final version records that it ended a second after it.
	cut := progress.Cut["logs"]
	stamp := chVerMillis(t, ch, cut, -30*time.Second)
	version := func(status string, cost float64, latency *float64, ver time.Duration) {
		t.Helper()
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, latency, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('charged-live', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', ?, ?, 7, ?, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`, stamp, status, cost, latency, cut-1, chVerMillis(t, ch, cut, ver)).Error)
	}
	latency := 31000.0
	version("processing", 0, nil, -time.Second)
	version("success", 5, &latency, time.Second)
	var versions int64
	require.NoError(t, ch.db.Raw("SELECT count() FROM logs FINAL WHERE id = 'charged-live'").Scan(&versions).Error)
	require.EqualValues(t, 1, versions, "the success version replaces the processing one")

	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Empty(t, late, "the request charged the retired budget itself")
	got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 17.0, got, "the rate limit still followed gets the final row's tokens")
}

// TestClickHouseUsageVersionIgnoresTheGeneratorLead checks that a row read twice gets the same end time on the
// snowflake clock, even when a burst of ids pushed the generator ahead of the clock between the
// reads, so its side of a saved cut cannot change.
func TestClickHouseUsageVersionIgnoresTheGeneratorLead(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	cost, latency := 1.0, 1500.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "lead", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, Latency: &latency, BudgetIDsParsed: []string{"b1"}}))
	read := func() UsageRow {
		t.Helper()
		rows, err := ch.ReadUsageRowsByID(ctx, "logs", []string{"lead"})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	// lead is how far the generator is ahead of the server clock, in milliseconds, up to a constant.
	lead := func() int64 {
		t.Helper()
		var ms int64
		require.NoError(t, ch.db.Raw("SELECT bitShiftRight(toInt64(generateSnowflakeID()), 22) - toUnixTimestamp64Milli(now64(3))").Scan(&ms).Error)
		return ms
	}
	first := read()
	require.NotZero(t, first.End)
	before := lead()
	// About half a second of ids in one burst puts the generator that far ahead of the clock.
	require.NoError(t, ch.db.Exec("SELECT count() FROM numbers(2000000) WHERE generateSnowflakeID(number) != 0").Error)
	// A read that sampled the offset again would only see a different clock while the generator still leads, so
	// the case proves nothing once the lead has decayed.
	if ahead := lead() - before; ahead < 100 {
		t.Skipf("the generator led the clock by only %dms after the burst", ahead)
	}
	second := read()
	require.Equal(t, first.End, second.End)
}

// TestClickHouseSweepLateDecidesByTheRequestEnd checks that the sweep tells a late row from a live charge by
// when the request ended, not by its newest version. A late row whose request ended before the cut, re-inserted
// after the cut as the hybrid store's has_object update does, is still returned for the retired counter, and so
// is an aggregate job row, which has no latency and ended at its timestamp. A row whose request ended after the
// cut was charged live and is not, even when its version is older.
func TestClickHouseSweepLateDecidesByTheRequestEnd(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	progress, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	totals.Retire(UsageBudget, "b1")

	cut := progress.Cut["logs"]
	start := chVerMillis(t, ch, cut, -30*time.Second)
	row := func(id string, latency time.Duration, cost float64, ver time.Duration) {
		t.Helper()
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, latency, budget_ids, rate_limit_ids, inc_number, ver)
VALUES (?, fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', 'success', ?, 7, ?, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`,
			id, start, cost, float64(latency.Milliseconds()), cut-1, chVerMillis(t, ch, cut, ver)).Error)
	}
	// Ended a second before the cut; its only readable version was re-inserted a second after it.
	row("late-reinserted", 29*time.Second, 3, time.Second)
	// Ended a second after the cut, with a version from before it.
	row("charged-live", 31*time.Second, 5, -time.Second)
	// An aggregate job row has no latency and is stamped when the job settled, two seconds before the cut. Its
	// only readable version was re-inserted a second after the cut.
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('settled-job', fromUnixTimestamp64Milli(?), 'batch', 'openai', 'm', 'success', 11, 7, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`,
		chVerMillis(t, ch, cut, -2*time.Second), cut-1, chVerMillis(t, ch, cut, time.Second)).Error)

	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	var values []float64
	for _, usage := range late {
		require.Equal(t, UsageBudget, usage.Kind)
		require.Equal(t, "b1", usage.ID)
		values = append(values, usage.Value)
	}
	require.ElementsMatch(t, []float64{3, 11}, values, "only the rows whose request ended before the cut are late")
}

// legacySettleReader stands in for a legacy request that completes during a CatchUp: the unnumbered read sees
// the logs row "legacy" processing, and its final version, numbered, is then written where settling by id
// reaches it but the numbered read, while hide is set, does not. The final version takes the number number,
// with a version from before the cut, and the cut of logs is just above it, so the late sweep's window holds
// the row however long the test takes.
type legacySettleReader struct {
	*ClickHouseLogStore
	t    *testing.T
	hide bool
	// hideByID keeps "legacy" from the by-id read too, so it settles only once cleared.
	hideByID bool
	number   int64
	// swept is the ids of the logs rows the reads return once hide is cleared, which only the sweep reads.
	swept []string
}

// ReadUnnumberedUsageRows returns "legacy" processing for logs, then writes its final version with a number.
func (r *legacySettleReader) ReadUnnumberedUsageRows(_ context.Context, table string, _ time.Time, _ UsageRowKey) ([]UsageRow, error) {
	if table != "logs" {
		return nil, nil
	}
	stamp := time.Now().Add(-30 * time.Second)
	require.NoError(r.t, r.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&r.number).Error)
	require.NoError(r.t, r.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('legacy', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', 'success', 5, 7, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`,
		stamp.UnixMilli(), r.number, chVerMillis(r.t, r.ClickHouseLogStore, r.number, -time.Second)).Error)
	return []UsageRow{{Table: table, ID: "legacy", Timestamp: stamp, Processing: true, BudgetIDs: []string{"b1"}, RateLimitIDs: []string{"r1"}}}, nil
}

// GetUsageCut takes the store's cut and puts the cut of logs just above the final version's number.
func (r *legacySettleReader) GetUsageCut(ctx context.Context) (*UsageCut, error) {
	cut, err := r.ClickHouseLogStore.GetUsageCut(ctx)
	if err != nil {
		return nil, err
	}
	cut.Seq["logs"] = r.number + 1
	return cut, nil
}

// ReadUsageRows reads through, leaving out "legacy" while hide is set, and records the logs ids it returns
// once hide is cleared.
func (r *legacySettleReader) ReadUsageRows(ctx context.Context, table string, after, upTo int64, since time.Time) ([]UsageRow, int64, error) {
	rows, reached, err := r.ClickHouseLogStore.ReadUsageRows(ctx, table, after, upTo, since)
	if !r.hide {
		if table == "logs" {
			for _, row := range rows {
				r.swept = append(r.swept, row.ID)
			}
		}
		return rows, reached, err
	}
	var kept []UsageRow
	for _, row := range rows {
		if row.ID != "legacy" {
			kept = append(kept, row)
		}
	}
	return kept, reached, err
}

// ReadUsageRowsByID leaves out "legacy" while hideByID is set.
func (r *legacySettleReader) ReadUsageRowsByID(ctx context.Context, table string, ids []string) ([]UsageRow, error) {
	rows, err := r.ClickHouseLogStore.ReadUsageRowsByID(ctx, table, ids)
	if !r.hideByID {
		return rows, err
	}
	var kept []UsageRow
	for _, row := range rows {
		if row.ID != "legacy" {
			kept = append(kept, row)
		}
	}
	return kept, err
}

// TestClickHouseLegacyRowCorrectsOnlyCountersThatMissedIt checks that a legacy row read processing and
// unnumbered, which settles after one counter retired, is returned late for that counter only: the counter
// still followed when it settled includes it, and the sweep that finds it again at its new number charges that
// one nothing once it retires.
func TestClickHouseLegacyRowCorrectsOnlyCountersThatMissedIt(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	reader := &legacySettleReader{ClickHouseLogStore: ch, t: t, hide: true, hideByID: true}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 0, 0, 0, "the legacy row is still pending")
	// The token window's batch is installed without the row, which had already ended.
	totals.Retire(UsageRateLimitTokens, "r1")

	reader.hideByID = false
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	cost, _, _ := totals.Value(UsageBudget, "b1")
	require.Equal(t, 5.0, cost, "the budget still followed counts the row when it settles")
	totals.Retire(UsageBudget, "b1")

	reader.hide = false
	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	// Each CatchUp queued a window and the windows overlap, so the row can be read more than once; a read
	// after the first finds it seen and skips it.
	require.Contains(t, reader.swept, "legacy", "the sweep reads the settled row again")
	require.Len(t, late, 1, "only the counter retired before the row settled is corrected")
	require.Equal(t, UsageRateLimitTokens, late[0].Kind)
	require.Equal(t, "r1", late[0].ID)
	require.Equal(t, 7.0, late[0].Value)
}

// TestClickHouseSweepLateSkipsASettledLegacyRow checks that a legacy row read processing and unnumbered, settled
// by id into a counter still followed, is not charged to that counter again when it retires and the sweep
// finds the row at the number it took when it completed.
func TestClickHouseSweepLateSkipsASettledLegacyRow(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	reader := &legacySettleReader{ClickHouseLogStore: ch, t: t, hide: true}
	totals := NewUsageTotals(reader, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 5, 7, 1, "settling counts the completed legacy row")
	totals.Retire(UsageBudget, "b1")

	reader.hide = false
	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Equal(t, []string{"legacy"}, reader.swept, "the sweep reads the settled row again")
	require.Empty(t, late, "the retired budget already holds the row")
	got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 7.0, got, "the followed rate limit does not count it again")
}

// TestClickHouseSweepLateSkipsRowsChargedAfterAnEarlierBatch checks the same across batches: a counter retired
// at one batch's cut gets nothing from a row a later batch's sweep finds, when the row's request ended after the
// counter's own cut, since the request charged the counter live by then.
func TestClickHouseSweepLateSkipsRowsChargedAfterAnEarlierBatch(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldWindow := ClickHouseLateWindow
	ClickHouseLateWindow = 300 * time.Millisecond
	t.Cleanup(func() { ClickHouseLateWindow = oldWindow })
	ctx := context.Background()
	now := time.Now().UTC()
	cost := 1.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "on-time", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "success", Cost: &cost, TotalTokens: 10, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	first, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	totals.Retire(UsageBudget, "b1")
	_, err = totals.SweepLate(ctx, true)
	require.NoError(t, err)

	// The next batch's cut, and a row numbered just below it whose final version came after the first cut.
	time.Sleep(5 * time.Millisecond)
	second, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	require.Greater(t, second.Cut["logs"]>>22, first.Cut["logs"]>>22)
	// Its request started 30s earlier and ended a millisecond before the second cut.
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, latency, budget_ids, rate_limit_ids, inc_number, ver)
VALUES ('charged-live', fromUnixTimestamp64Milli(?), 'chat.completion', 'openai', 'm', 'success', 5, 7, 29999, '["b1"]', '["r1"]', ?, fromUnixTimestamp64Milli(?))`,
		chVerMillis(t, ch, second.Cut["logs"], -30*time.Second), second.Cut["logs"]-1, chVerMillis(t, ch, second.Cut["logs"], -time.Millisecond)).Error)

	late, err := totals.SweepLate(ctx, true)
	require.NoError(t, err)
	require.Empty(t, late, "the budget retired at the first cut was charged live")
	got, _, _ := totals.Value(UsageRateLimitTokens, "r1")
	require.Equal(t, 17.0, got, "the rate limit still followed gets the row")
}

// TestClickHouseUsageReadKeepsRowsThatShareANumber checks that rows two replicas gave the same number are all
// read when a full chunk ends among them.
func TestClickHouseUsageReadKeepsRowsThatShareANumber(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	require.NoError(t, ch.db.Exec("TRUNCATE TABLE relay_logs").Error)
	oldSpan := UsageChunkSpan
	UsageChunkSpan = 2
	t.Cleanup(func() { UsageChunkSpan = oldSpan })
	ctx := context.Background()
	var current int64
	require.NoError(t, ch.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&current).Error)
	// One row on its own, then two rows sharing the next number: the first chunk of two ends between them.
	for i, number := range []int64{current - 2<<22, current - 1<<22, current - 1<<22} {
		require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids, inc_number)
VALUES (?, now64(3) - INTERVAL 1 MINUTE, 'chat.completion', 'openai', 'm', 'success', 1, 10, '["b1"]', '["r1"]', ?)`, fmt.Sprintf("tie-%d", i), number).Error)
	}
	totals := NewUsageTotals(ch, usageTestCounters(time.Now().Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 3, 30, 3, "all three rows, including the two that share a number")
}

// TestClickHouseUsageReadSkipsByIndex checks that a chunk of the usage read touches only the granules of its
// number span, through idx_logs_inc_number, instead of the whole table.
func TestClickHouseUsageReadSkipsByIndex(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	ctx := context.Background()
	require.NoError(t, ch.CheckUsageIndexes(ctx))
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, cost, total_tokens, budget_ids, rate_limit_ids)
SELECT concat('s', toString(number)), now64(3) - toIntervalSecond(number % 3600), 'chat.completion', 'openai', 'm', 'success', 0.5, 3, '["b1"]', '["r1"]' FROM numbers(200000)`).Error)
	// Rows inserted in one block share their snowflake time, so the old rows go in as an earlier, separate block.
	var cut int64
	require.NoError(t, ch.db.Raw("SELECT toInt64(generateSnowflakeID())").Scan(&cut).Error)
	// The row after the cut takes a number one second into the span, set here so the test does not depend on
	// how long it runs. It is processing and names no counter yet, like a request still running, which the read
	// returns so settling can read it again once it is final.
	require.NoError(t, ch.db.Exec(`INSERT INTO logs (id, timestamp, object_type, provider, model, status, inc_number)
VALUES ('after-cut', now64(3), 'chat.completion', 'openai', 'gpt-4o', 'processing', ?)`, cut+(1000<<22)).Error)
	source, err := usageSourceOf("logs")
	require.NoError(t, err)
	var rows int64
	require.NoError(t, ch.db.Raw("SELECT count() FROM logs WHERE inc_number > ? AND inc_number <= ?", cut, cut+(5000<<22)).Scan(&rows).Error)
	require.EqualValues(t, 1, rows)
	read, reached, err := ch.readClickHouseUsageRows(ctx, source, cut, cut+(5000<<22), time.Time{})
	require.NoError(t, err)
	require.Len(t, read, 1, "the read returns only the row after the cut")
	require.Equal(t, "after-cut", read[0].ID)
	require.True(t, read[0].Processing)
	require.Equal(t, cut+(5000<<22), reached)
	require.NoError(t, ch.db.Exec("SYSTEM FLUSH LOGS").Error)
	// The driver writes the bound numbers into the query text, so the read under test is the one query that
	// names this cut.
	var scanned []int64
	require.NoError(t, ch.db.Raw(`SELECT read_rows FROM system.query_log WHERE type = 'QueryFinish' AND query LIKE ? AND event_time > now() - 300`,
		fmt.Sprintf("SELECT id, timestamp%%inc_number > %d AND inc_number <= %d%%", cut, cut+(5000<<22))).Scan(&scanned).Error)
	require.Len(t, scanned, 1, "the query log records the read")
	require.Less(t, scanned[0], int64(100000), "the minmax index skips the 200k rows outside the span")
}

// TestClickHouseUsageInsertPattern checks which insert texts the ClickHouse cut waits for, and the database
// each one names.
func TestClickHouseUsageInsertPattern(t *testing.T) {
	pattern := regexp.MustCompile(clickHouseUsageInsert())
	for query, database := range map[string]string{
		"INSERT INTO `logs` (`id`, `timestamp`) VALUES":         "",
		"insert into logs(id) values":                           "",
		"Insert Into logs (id) VALUES":                          "",
		"INSERT INTO logs":                                      "",
		"/* writer */ INSERT INTO TABLE mcp_tool_logs SELECT 1": "",
		"INSERT INTO bifrost_test.logs (id) VALUES":             "bifrost_test",
		"INSERT INTO `bifrost_test`.`relay_logs` FORMAT Native": "bifrost_test",
	} {
		match := pattern.FindStringSubmatch(query)
		require.NotNil(t, match, query)
		require.Equal(t, database, match[1], query)
	}
	for _, query := range []string{
		"INSERT INTO logs_archive SELECT * FROM logs",
		"INSERT INTO Logs SELECT 1",
		"INSERT INTO other.some_logs SELECT 1",
		"INSERT INTO async_jobs (id) VALUES",
		"SELECT * FROM logs",
	} {
		require.Nil(t, pattern.FindStringSubmatch(query), query)
	}
}

// TestClickHouseUsageCutWaitsOnlyForUsageInserts checks that a cut waits for a running insert into a usage
// table of its database, and not for a longer insert into another table whose name starts like one.
func TestClickHouseUsageCutWaitsOnlyForUsageInserts(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	// A table of this run's own, so the cleanup never drops one something else made.
	archive := fmt.Sprintf("logs_archive_cut_test_%d", time.Now().UnixNano())
	require.NoError(t, ch.db.Exec("CREATE TABLE "+archive+" (n UInt64) ENGINE = Null").Error)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := ch.db.WithContext(ctx).Exec("DROP TABLE IF EXISTS " + archive).Error; err != nil {
			t.Errorf("dropping %s: %v", archive, err)
		}
	})
	// Both inserts sleep on every row and keep none, so they run a known time and write nothing. They run under
	// a context the test owns, with a deadline, and the cleanup cancels it before it joins them.
	// Each insert has its own query_id, so the poll and the kill below touch only this test's inserts.
	// The deadline covers the bounded steps below one after another (about 36 seconds at worst) and stays under
	// the inserts' own 60 seconds, so neither ends on its own while the test still holds it.
	insertCtx, cancelInserts := context.WithTimeout(context.Background(), 40*time.Second)
	unrelatedID := fmt.Sprintf("usage-cut-test-unrelated-%d", time.Now().UnixNano())
	usageID := fmt.Sprintf("usage-cut-test-usage-%d", time.Now().UnixNano())
	var inserts sync.WaitGroup
	t.Cleanup(func() {
		cancelInserts()
		// Cancelling stops the client; the kill stops the server from sleeping through the rest. It has its own
		// deadline, since insertCtx is already cancelled, so a stuck kill cannot keep the join below from running.
		killCtx, cancelKill := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelKill()
		if err := ch.db.WithContext(killCtx).Exec("KILL QUERY WHERE query_id IN (?, ?) SYNC", unrelatedID, usageID).Error; err != nil {
			t.Errorf("killing the test's inserts: %v", err)
		}
		finished := make(chan struct{})
		go func() { inserts.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("an insert of the test never finished")
		}
	})
	run := func(queryID, query string) <-chan error {
		done := make(chan error, 1)
		inserts.Add(1)
		go func() {
			defer inserts.Done()
			done <- ch.db.WithContext(clickhouse.Context(insertCtx, clickhouse.WithQueryID(queryID))).Exec(query).Error
		}()
		return done
	}
	// Each insert sleeps on every row for longer than the test runs, so it ends only when the test kills it or
	// cancels insertCtx. The test holds both and releases the insert into logs itself.
	unrelated := run(unrelatedID, "INSERT INTO "+archive+" SELECT number FROM numbers(120) WHERE sleepEachRow(0.5) != 0 SETTINGS max_block_size = 1")
	// Unqualified, so the insert goes to the current database whatever its name. TestClickHouseUsageInsertPattern
	// covers the qualified names.
	usage := run(usageID, "INSERT INTO logs (id) SELECT toString(number) FROM numbers(120) WHERE sleepEachRow(0.5) != 0 SETTINGS max_block_size = 1")
	require.Eventually(t, func() bool {
		pollCtx, cancelPoll := context.WithTimeout(context.Background(), time.Second)
		defer cancelPoll()
		var running int64
		err := ch.db.WithContext(pollCtx).Raw("SELECT count() FROM system.processes WHERE query_id IN (?, ?)", unrelatedID, usageID).Scan(&running).Error
		return err == nil && running == 2
	}, 5*time.Second, 20*time.Millisecond, "both inserts start")

	cutCtx, cancelCut := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelCut()
	cut, err := ch.GetUsageCut(cutCtx)
	require.NoError(t, err)
	require.Equal(t, []string{usageID}, cut.writers, "only the insert into logs holds the cut")
	// The wait outlives the hold, a slow release (up to 10 seconds) and the check after it.
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- ch.WaitUsageCut(waitCtx, cut) }()

	// While the test holds the insert into logs, the wait holds too.
	select {
	case err := <-waited:
		t.Fatalf("the cut stopped waiting while the insert into logs ran (err %v)", err)
	case <-time.After(time.Second):
	}

	// Releasing the insert into logs ends the wait, while the unrelated insert is still held.
	releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRelease()
	require.NoError(t, ch.db.WithContext(releaseCtx).Exec("KILL QUERY WHERE query_id = ? SYNC", usageID).Error)
	select {
	case err := <-waited:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the cut kept waiting after the insert into logs ended")
	}
	select {
	case <-usage:
	case <-time.After(5 * time.Second):
		t.Fatal("the killed insert into logs never returned")
	}
	select {
	case err := <-unrelated:
		t.Fatalf("the unrelated insert ended before the test released it (err %v)", err)
	default:
	}
}

// TestClickHouseUpdateKeepsTheRowNumber checks that completing a processing row through the store keeps its
// number. An update re-inserts the row, and a re-insert that dropped the number would give it a new one above
// the cut, so the next catch-up would count the final row once at that number and again through its pending id.
func TestClickHouseUpdateKeepsTheRowNumber(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 0, 0
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	ctx := context.Background()
	now := time.Now().UTC()
	zero := 0.0
	require.NoError(t, ch.CreateIfNotExists(ctx, &Log{ID: "completes", Timestamp: now.Add(-time.Minute), Object: "chat.completion", Provider: "openai", Model: "m",
		Status: "processing", Cost: &zero, BudgetIDsParsed: []string{"b1"}, RateLimitIDsParsed: []string{"r1"}}))
	number := func() int64 {
		t.Helper()
		var n *int64
		require.NoError(t, ch.db.Raw("SELECT inc_number FROM logs FINAL WHERE id = 'completes'").Scan(&n).Error)
		require.NotNil(t, n)
		return *n
	}
	created := number()

	totals := NewUsageTotals(ch, usageTestCounters(now.Add(-48*time.Hour)))
	_, err := totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 0, 0, 0, "the processing row is set aside")

	cost := 2.0
	require.NoError(t, ch.Update(ctx, "completes", &Log{Status: "success", Cost: &cost, TotalTokens: 10}))
	require.Equal(t, created, number(), "the update keeps the number the row was created with")

	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)
	requireTotals(t, totals, 2, 10, 1, "the completed row counts once")
}

// TestClickHouseUsageIndexMustBeOnIncNumber checks that a skip index with the usage index's name but another
// expression is refused, since it cannot bound a read by number, and that the check passes once it is rebuilt.
func TestClickHouseUsageIndexMustBeOnIncNumber(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	ctx := context.Background()
	// mutations_sync = 2 makes each DROP INDEX wait for its mutation, which the readiness check would otherwise
	// still see as pending.
	restore := []string{
		"ALTER TABLE relay_logs DROP INDEX IF EXISTS idx_relay_logs_inc_number SETTINGS mutations_sync = 2",
		"ALTER TABLE relay_logs ADD INDEX idx_relay_logs_inc_number inc_number TYPE minmax GRANULARITY 1",
		// The shared table may already hold parts, which ADD INDEX leaves unindexed, as the migration's backfill does not.
		"ALTER TABLE relay_logs MATERIALIZE INDEX idx_relay_logs_inc_number SETTINGS mutations_sync = 2",
	}
	// restored is set once the test has rebuilt the index and the readiness check passed on it, so the cleanup
	// rebuilds it only when the test stopped before that.
	restored := false
	t.Cleanup(func() {
		if restored {
			return
		}
		for _, statement := range restore {
			if err := ch.db.Exec(statement).Error; err != nil {
				t.Errorf("restoring idx_relay_logs_inc_number: %s: %v", statement, err)
			}
		}
	})
	require.NoError(t, ch.db.Exec("ALTER TABLE relay_logs DROP INDEX IF EXISTS idx_relay_logs_inc_number SETTINGS mutations_sync = 2").Error)
	require.NoError(t, ch.db.Exec("ALTER TABLE relay_logs ADD INDEX idx_relay_logs_inc_number timestamp TYPE minmax GRANULARITY 1").Error)
	err := ch.CheckUsageIndexes(ctx)
	require.ErrorIs(t, err, ErrUsageIndexNotReady)
	require.ErrorContains(t, err, "not a minmax skip index on inc_number: idx_relay_logs_inc_number")
	for _, statement := range restore {
		require.NoError(t, ch.db.Exec(statement).Error, statement)
	}
	require.NoError(t, ch.CheckUsageIndexes(ctx))
	restored = true
}
