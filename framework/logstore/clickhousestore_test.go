package logstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"github.com/ClickHouse/clickhouse-go/v2"
	"math"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clickhousedriver "gorm.io/driver/clickhouse"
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
	for _, k := range []string{"HOST", "PORT", "HTTP_PORT", "DB", "USER", "PASSWORD"} {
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

// TestChTestOverriddenByHTTPPort pins that pointing only the HTTP port
// elsewhere counts as an override, so the suite then requires a test database
// before it migrates or writes anything over HTTP.
func TestChTestOverriddenByHTTPPort(t *testing.T) {
	for _, k := range []string{"HOST", "PORT", "HTTP_PORT", "DB", "USER", "PASSWORD"} {
		t.Setenv("BIFROST_TEST_CLICKHOUSE_"+k, "")
	}
	assert.False(t, chTestOverridden(), "the stock compose target is not an override")
	t.Setenv("BIFROST_TEST_CLICKHOUSE_HTTP_PORT", "8124")
	assert.True(t, chTestOverridden(), "an HTTP port override alone counts")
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

// TestClickHouseHybridBatchesHasObjectFlips: over ClickHouse the hybrid store
// flips has_object through the batcher, and every offloaded row ends flagged
// and hydrates.
func TestClickHouseHybridBatchesHasObjectFlips(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	hybrid := newHybridLogStore(ch, objectstore.NewInMemoryObjectStore(), "test", hybridTestLogger{}, nil, nil)
	require.NotNil(t, hybrid.marker, "ClickHouse must take the batched has_object path")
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

// BenchmarkClickHouseUpdateHasObject measures the hybrid store's has_object
// flip on a logs table with many active parts, with and without the row
// timestamp hint the upload worker now passes. Merges are stopped so the part
// count stays fixed, matching a server whose merges lag the insert rate.
// Without the hint the read is the bare id lookup Update made before.
//
// batched_per_row runs MarkHasObject, one mutation, over chRMWBatchChunk rows
// at a time, and b.N counts rows, so its ns/op and allocs/op are per row like
// the others.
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
	// MarkHasObject sends ALTER TABLE ... UPDATE mutations, which wait while
	// merges are stopped, so merges are started again before the batched case;
	// the part count it starts from is logged.
	require.NoError(b, store.db.Exec("SYSTEM START MERGES logs").Error)
	require.NoError(b, store.db.Raw("SELECT count() FROM system.parts WHERE database = currentDatabase() AND table = 'logs' AND active").Scan(&active).Error)
	b.Logf("batched case starts on %d active parts", active)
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

// TestClickHouseMarkHasObjectRecordsStoreID: the batched flip writes the store id with has_object, rewrites a
// flagged row only when the id changes, and leaves the column unset for a mark without one.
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
	assert.Equal(t, movedVer, chRowVer(t, store, "store-moved"), "a new store id is written in place by the mutation, keeping the row's version")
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
	require.NotNil(t, eu.marker, "ClickHouse must take the batched has_object path")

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

// --- Connection reuse after a timed-out read ---

// chHoldProxy is a TCP forwarder between the ClickHouse driver and the test
// server. It counts accepted client connections and can hold everything the
// server sends on one connection until the client has given up on its read and
// written its next statement. That replays, deterministically, a server whose
// reply to a slow query arrives after the client's socket read timed out: the
// late bytes reach the client only once it is already waiting for the reply to
// the next statement on the same connection.
type chHoldProxy struct {
	ln       net.Listener
	target   string
	accepted atomic.Int32
	acceptWG sync.WaitGroup // the accept loop
	pumpWG   sync.WaitGroup // every forwarding goroutine

	mu        sync.Mutex
	conns     []*chHoldProxyConn
	closed    bool
	holdConn  int  // 1-based index of the connection whose server bytes are held; 0 = none
	timedOut  bool // the test saw the held statement return, so the client gave up on it
	released  bool
	heldBytes int

	buffered chan struct{} // closed once the held connection has buffered server bytes
	retired  chan struct{} // closed once the client closed the held connection
}

// chHoldProxyConn is one forwarded client connection and its server leg.
type chHoldProxyConn struct {
	index  int
	client net.Conn
	server net.Conn
	held   []byte     // server bytes held back; guarded by the proxy's mu
	wmu    sync.Mutex // serializes writes to client
}

// chProxyIOTimeout bounds every dial and write the proxy makes.
const chProxyIOTimeout = 5 * time.Second

// newCHHoldProxy starts a proxy on a free loopback port that forwards to
// target, and closes it with the test.
func newCHHoldProxy(t *testing.T, target string) *chHoldProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &chHoldProxy{ln: ln, target: target, buffered: make(chan struct{}), retired: make(chan struct{})}
	p.acceptWG.Add(1)
	go p.acceptLoop()
	t.Cleanup(p.close)
	return p
}

// port returns the proxy's listening port.
func (p *chHoldProxy) port() string {
	return strconv.Itoa(p.ln.Addr().(*net.TCPAddr).Port)
}

// acceptLoop accepts client connections until the listener closes and starts
// both forwarding directions for each. A connection accepted while the proxy
// closes is closed at once instead of tracked.
func (p *chHoldProxy) acceptLoop() {
	defer p.acceptWG.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.DialTimeout("tcp", p.target, chProxyIOTimeout)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = client.Close()
			_ = server.Close()
			return
		}
		c := &chHoldProxyConn{index: len(p.conns) + 1, client: client, server: server}
		p.conns = append(p.conns, c)
		p.pumpWG.Add(2)
		p.mu.Unlock()
		p.accepted.Add(1)
		go p.pumpClientToServer(c)
		go p.pumpServerToClient(c)
	}
}

// writeClient writes b to the connection's client under its write lock and a
// write deadline.
func (c *chHoldProxyConn) writeClient(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.client.SetWriteDeadline(time.Now().Add(chProxyIOTimeout))
	_, err := c.client.Write(b)
	return err
}

// pumpClientToServer forwards client bytes. The first client bytes on the held
// connection after the test reported the timeout are the next statement: the
// held server bytes are written to the client before that statement is
// forwarded, so they arrive while the client waits for its new reply. When the
// client closes the held connection, retired is closed.
func (p *chHoldProxy) pumpClientToServer(c *chHoldProxyConn) {
	defer p.pumpWG.Done()
	defer c.server.Close()
	defer c.client.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := c.client.Read(buf)
		if n > 0 {
			var stale []byte
			p.mu.Lock()
			if p.holdConn == c.index && p.timedOut && !p.released {
				p.released = true
				p.heldBytes = len(c.held)
				stale, c.held = c.held, nil
			}
			p.mu.Unlock()
			if stale != nil {
				_ = c.writeClient(stale)
			}
			_ = c.server.SetWriteDeadline(time.Now().Add(chProxyIOTimeout))
			if _, werr := c.server.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			p.mu.Lock()
			if p.holdConn == c.index {
				select {
				case <-p.retired:
				default:
					close(p.retired)
				}
			}
			p.mu.Unlock()
			return
		}
	}
}

// pumpServerToClient forwards server bytes, buffering them instead while the
// connection is held, and closes buffered on the first bytes it holds.
func (p *chHoldProxy) pumpServerToClient(c *chHoldProxyConn) {
	defer p.pumpWG.Done()
	defer c.client.Close()
	defer c.server.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := c.server.Read(buf)
		if n > 0 {
			p.mu.Lock()
			hold := p.holdConn == c.index && !p.released
			if hold {
				if len(c.held) == 0 {
					close(p.buffered)
				}
				c.held = append(c.held, buf[:n]...)
			}
			p.mu.Unlock()
			if !hold {
				if werr := c.writeClient(buf[:n]); werr != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// holdLatest starts holding the server bytes of the most recently accepted
// connection and returns its index.
func (p *chHoldProxy) holdLatest() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holdConn = len(p.conns)
	return p.holdConn
}

// markTimedOut records that the held statement has returned to the caller, so
// the next client bytes on the held connection belong to a new statement.
func (p *chHoldProxy) markTimedOut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.timedOut = true
}

// releaseState reports whether the held bytes were delivered on the held
// connection and how many there were.
func (p *chHoldProxy) releaseState() (bool, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.released, p.heldBytes
}

// close stops and joins the accept loop, then closes every tracked socket and
// joins the forwarding goroutines.
func (p *chHoldProxy) close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.ln.Close()
	p.acceptWG.Wait()
	p.mu.Lock()
	conns := append([]*chHoldProxyConn(nil), p.conns...)
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.client.Close()
		_ = c.server.Close()
	}
	p.pumpWG.Wait()
}

// chWaitClosed reports whether ch is closed within d.
func chWaitClosed(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// openProxiedClickHouseStore opens a ClickHouse log store whose single pooled
// connection goes through proxy, with the given driver read timeout. The
// schema already exists (the direct store migrated it), so no migration runs.
func openProxiedClickHouseStore(t *testing.T, proxy *chHoldProxy, readTimeout time.Duration) *ClickHouseLogStore {
	t.Helper()
	cfg := clickhouseTestConfig()
	cfg.Host = schemas.NewSecretVar("127.0.0.1")
	cfg.Port = schemas.NewSecretVar(proxy.port())
	dsn, err := buildClickHouseDSN(cfg)
	require.NoError(t, err)
	dsn += "&read_timeout=" + readTimeout.String()
	db, err := gorm.Open(clickhousedriver.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &ClickHouseLogStore{RDBLogStore: &RDBLogStore{db: db, logger: testLogger{}}}
}

// TestClickHouseInsertAfterTimedOutReadUsesCleanConnection reproduces a read
// whose reply arrives after the driver's socket read timed out. The pool holds
// one connection, the read runs under a context with no deadline (so only the
// driver read timeout bounds it), and the server's reply is delivered late, in
// the middle of the next statement on that connection. The next statement is a
// real batch insert through the store. The connection that timed out must not
// be reused: the insert has to land on a clean connection, and its rows must be
// readable afterwards. Reusing it makes the insert consume the stale reply and
// fail.
func TestClickHouseInsertAfterTimedOutReadUsesCleanConnection(t *testing.T) {
	direct := trySetupClickHouseStore(t)
	cfg := clickhouseTestConfig()
	target := net.JoinHostPort(cfg.Host.GetValue(), cfg.Port.GetValue())
	proxy := newCHHoldProxy(t, target)
	store := openProxiedClickHouseStore(t, proxy, time.Second)
	ctx := context.Background()

	// Warm the pool so the single connection exists and is idle.
	var one int
	require.NoError(t, store.db.WithContext(ctx).Raw("SELECT 1").Scan(&one).Error)
	require.Equal(t, int32(1), proxy.accepted.Load(), "warm-up must open exactly one connection")
	held := proxy.holdLatest()
	require.Equal(t, 1, held)

	// The read the server answers too late: an id-only lookup like the store's
	// fallback reads. No context deadline, so the driver read timeout fires.
	var ids []string
	readErr := store.db.WithContext(ctx).Raw("SELECT id FROM logs WHERE id = ?", "absent-id").Scan(&ids).Error
	t.Logf("timed-out read returned: %v (connections accepted so far: %d)", readErr, proxy.accepted.Load())
	// The read may still succeed: the driver can retire the connection and
	// database/sql then runs the read again on a fresh one. Either way the
	// server's reply must really be held on connection one, and that
	// connection must be closed by the client before the next statement runs.
	require.True(t, chWaitClosed(proxy.buffered, 5*time.Second), "the proxy must have held the server's reply on connection one")
	proxy.markTimedOut()
	require.True(t, chWaitClosed(proxy.retired, 5*time.Second),
		"the client must retire the connection whose read timed out before the next statement (connections accepted: %d)", proxy.accepted.Load())

	now := time.Now().UTC().Truncate(time.Millisecond)
	entries := []*Log{chTestLog("after-timeout-1", now), chTestLog("after-timeout-2", now.Add(time.Millisecond))}
	insertErr := store.BatchCreateIfNotExists(ctx, entries)
	released, heldBytes := proxy.releaseState()
	accepted := proxy.accepted.Load()
	t.Logf("insert after timeout: err=%v, connections accepted=%d, stale reply delivered on the timed-out connection=%v (%d bytes)", insertErr, accepted, released, heldBytes)

	require.NoError(t, insertErr, "the insert after a timed-out read must succeed on a clean connection (connections accepted: %d; stale reply delivered into the reused connection: %v)", accepted, released)
	for _, e := range entries {
		got, err := direct.FindByID(ctx, e.ID)
		require.NoError(t, err, "row %s must be readable after the insert", e.ID)
		assert.Equal(t, e.ID, got.ID)
	}
	assert.GreaterOrEqual(t, accepted, int32(2), "the timed-out connection must be retired and a new one opened")
}

// TestClickHouseHTTPProtocolReadsAndWrites opens the store over the HTTP
// protocol (port 8123, or BIFROST_TEST_CLICKHOUSE_HTTP_PORT) and runs a write,
// a read, a read-modify-write update and a has_object mark through it.
func TestClickHouseHTTPProtocolReadsAndWrites(t *testing.T) {
	trySetupClickHouseStore(t) // skips, or fails in CI, when ClickHouse is not running
	ctx := context.Background()
	cfg := clickhouseTestConfig()
	cfg.Protocol = clickHouseProtocolHTTP
	cfg.Port = schemas.NewSecretVar(chTestEnv("BIFROST_TEST_CLICKHOUSE_HTTP_PORT", "8123"))
	opened, err := newClickHouseLogStore(ctx, cfg, 0, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close(context.Background()) })
	store := opened.(*ClickHouseLogStore)

	id := fmt.Sprintf("http-protocol-%d", time.Now().UnixNano())
	ts := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
	row, err := store.FindByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "processing", row.Status)
	assert.True(t, ts.Equal(row.Timestamp), "the timestamp keeps millisecond precision over HTTP")

	require.NoError(t, store.Update(ctx, id, map[string]any{"status": "success"}))
	_, err = store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: id, Timestamp: ts, StoreID: "eu"}})
	require.NoError(t, err)
	row, err = store.FindByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
	assert.True(t, row.HasObject)
	require.NotNil(t, row.ObjectStoreID)
	assert.Equal(t, "eu", *row.ObjectStoreID)
	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", id))
}

// --- Server-side time budget on read-modify-write reads ---

// chLoggedQuery is one statement the server recorded in system.query_log,
// with the per-query settings the client sent that this suite checks.
type chLoggedQuery struct {
	Kind             string
	Query            string
	MaxExecutionTime string
	SkipIndexesFinal string
	IgnoredIndexes   string
}

// chQueriesMentioning flushes the server's query log and returns, in start
// order, every client statement in this database whose text contains marker.
// Ids are bound into the statement text, so a unique id marks the statements
// one store call sent.
func chQueriesMentioning(t *testing.T, store *ClickHouseLogStore, marker string) []chLoggedQuery {
	t.Helper()
	require.NoError(t, store.db.Exec("SYSTEM FLUSH LOGS").Error)
	var rows []chLoggedQuery
	require.NoError(t, store.db.Raw(`SELECT toString(query_kind) AS kind, query,
			Settings['max_execution_time'] AS max_execution_time,
			Settings['use_skip_indexes_if_final'] AS skip_indexes_final,
			Settings['ignore_data_skipping_indices'] AS ignored_indexes
		FROM system.query_log
		WHERE type = 'QueryStart' AND is_initial_query AND current_database = currentDatabase()
			AND position(query, ?) > 0 AND position(query, 'system.query_log') = 0
		ORDER BY event_time_microseconds`, marker).Scan(&rows).Error)
	return rows
}

// chQueriesOfKind filters logged statements to one query kind ("Select", "Insert").
func chQueriesOfKind(qs []chLoggedQuery, kind string) []chLoggedQuery {
	var out []chLoggedQuery
	for _, q := range qs {
		if q.Kind == kind {
			out = append(out, q)
		}
	}
	return out
}

// chUniqueID returns an id no earlier run of the suite has written, so it can
// mark the statements of one store call in the server's query log.
func chUniqueID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// chSeedLog inserts one log row through the store and returns it.
func chSeedLog(t *testing.T, store *ClickHouseLogStore, id string) *Log {
	t.Helper()
	entry := chTestLog(id, time.Now().UTC().Truncate(time.Millisecond))
	require.NoError(t, store.BatchCreateIfNotExists(context.Background(), []*Log{entry}))
	return entry
}

// chServerMicros returns the server clock in microseconds, the clock
// system.query_log stamps statements with.
func chServerMicros(t *testing.T, store *ClickHouseLogStore) int64 {
	t.Helper()
	var us int64
	require.NoError(t, store.db.Raw("SELECT toUnixTimestamp64Micro(now64(6))").Scan(&us).Error)
	return us
}

// chCapture runs fn and returns the SELECTs whose text contains marker that
// fn sent, and every INSERT into logs the server started while fn ran. A
// native-protocol INSERT carries its rows as data blocks, not in the statement
// text, so inserts are found by time window instead of by marker; the
// ClickHouse tests in this package do not run in parallel.
func chCapture(t *testing.T, store *ClickHouseLogStore, marker string, fn func()) (selects, inserts []chLoggedQuery) {
	t.Helper()
	before := len(chQueriesMentioning(t, store, marker))
	t0 := chServerMicros(t, store)
	fn()
	t1 := chServerMicros(t, store)
	qs := chQueriesMentioning(t, store, marker)
	if before <= len(qs) {
		qs = qs[before:]
	}
	selects = chQueriesOfKind(qs, "Select")
	require.NoError(t, store.db.Raw(`SELECT toString(query_kind) AS kind, query,
			Settings['max_execution_time'] AS max_execution_time,
			Settings['use_skip_indexes_if_final'] AS skip_indexes_final,
			Settings['ignore_data_skipping_indices'] AS ignored_indexes
		FROM system.query_log
		WHERE type = 'QueryStart' AND is_initial_query AND current_database = currentDatabase()
			AND query_kind = 'Insert' AND has(tables, currentDatabase() || '.logs')
			AND toUnixTimestamp64Micro(event_time_microseconds) BETWEEN ? AND ?
		ORDER BY event_time_microseconds`, t0, t1).Scan(&inserts).Error)
	return selects, inserts
}

// chIsExistenceProbe reports whether q is the id-only existence probe
// chFilterMissing sends before an insert (it reads the id column alone).
func chIsExistenceProbe(q chLoggedQuery) bool {
	return strings.HasPrefix(q.Query, "SELECT `id` FROM")
}

// TestClickHouseReadModifyWriteSelectsCarryExecutionBudget pins the server-side
// time budget on the reads of a read-modify-write (the existence probe before
// an insert, the row read before an update, a batch update and a cost
// backfill). Under a context with no deadline each such SELECT carries
// max_execution_time equal to the store budget (30s), so a slow or lagging
// server cancels the read itself instead of leaving the socket waiting; under
// a shorter caller deadline it carries the remaining time rounded up, never
// below 1s. The id skip-index settings stay on the reads that use them, and
// ordinary reads and inserts carry no budget.
func TestClickHouseReadModifyWriteSelectsCarryExecutionBudget(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()

	// requireBudget asserts every SELECT carries want and no INSERT carries a budget.
	requireBudget := func(t *testing.T, selects, inserts []chLoggedQuery, want string) {
		t.Helper()
		require.NotEmpty(t, selects, "expected at least one read-modify-write SELECT")
		for _, q := range selects {
			assert.Equal(t, want, q.MaxExecutionTime, "read-modify-write SELECT must carry max_execution_time=%s: %s", want, q.Query)
		}
		for _, q := range inserts {
			assert.Empty(t, q.MaxExecutionTime, "INSERT must not carry max_execution_time: %s", q.Query)
		}
	}
	// requireBudgetWithin asserts every read-modify-write SELECT carries a
	// max_execution_time between low and high seconds, for budgets taken from a
	// caller deadline that a slow runner may have shortened, and that no INSERT
	// carries one.
	requireBudgetWithin := func(t *testing.T, selects, inserts []chLoggedQuery, low, high int) {
		t.Helper()
		require.NotEmpty(t, selects, "expected at least one read-modify-write SELECT")
		for _, q := range selects {
			got, err := strconv.Atoi(q.MaxExecutionTime)
			require.NoError(t, err, "read-modify-write SELECT must carry max_execution_time: %s", q.Query)
			assert.True(t, got >= low && got <= high, "max_execution_time=%d must be within [%d, %d]: %s", got, low, high, q.Query)
		}
		for _, q := range inserts {
			assert.Empty(t, q.MaxExecutionTime, "INSERT must not carry max_execution_time: %s", q.Query)
		}
	}
	// requireSkipIndexes asserts the row reads (not the existence probe) keep the id skip-index setting.
	requireSkipIndexes := func(t *testing.T, selects []chLoggedQuery) {
		t.Helper()
		require.True(t, store.idLookupSkipIndexes, "the test server must report its skip-index list")
		require.NotEmpty(t, store.idLookupIgnoredIndexes, "the logs table must have a skip index on a mutable column")
		rowReads := 0
		for _, q := range selects {
			if chIsExistenceProbe(q) {
				continue
			}
			rowReads++
			assert.Equal(t, "1", q.SkipIndexesFinal, "id lookup must keep use_skip_indexes_if_final: %s", q.Query)
			assert.Equal(t, store.idLookupIgnoredIndexes, q.IgnoredIndexes, "id lookup must keep ignoring every skip index not on id: %s", q.Query)
		}
		require.NotZero(t, rowReads, "expected a row read among %+v", selects)
	}

	t.Run("ExistenceProbeNoDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-probe")
		selects, inserts := chCapture(t, store, id, func() {
			require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{chTestLog(id, time.Now().UTC())}))
		})
		require.NotEmpty(t, inserts, "the insert must have run")
		requireBudget(t, selects, inserts, "30")
	})

	t.Run("FindForUpdateNoDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-update")
		chSeedLog(t, store, id)
		selects, inserts := chCapture(t, store, id, func() {
			require.NoError(t, store.Update(ctx, id, map[string]any{"status": "success"}))
		})
		require.NotEmpty(t, inserts, "the re-insert must have run")
		requireBudget(t, selects, inserts, "30")
		requireSkipIndexes(t, selects)
	})

	t.Run("BatchUpdateNoDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-batch")
		seed := chSeedLog(t, store, id)
		patch := *seed
		patch.Status = "success"
		selects, inserts := chCapture(t, store, id, func() {
			require.NoError(t, store.BatchUpdate(ctx, []*Log{&patch}))
		})
		require.NotEmpty(t, inserts, "the write must have run")
		requireBudget(t, selects, inserts, "30")
		requireSkipIndexes(t, selects)
	})

	t.Run("BulkUpdateCostNoDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-cost")
		chSeedLog(t, store, id)
		selects, inserts := chCapture(t, store, id, func() {
			require.NoError(t, store.BulkUpdateCost(ctx, map[string]CostUpdate{id: {Total: 1.5, Input: 1, Output: 0.5}}))
		})
		require.NotEmpty(t, inserts, "the write must have run")
		requireBudget(t, selects, inserts, "30")
		requireSkipIndexes(t, selects)
	})

	t.Run("ShorterCallerDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-deadline")
		chSeedLog(t, store, id)
		var low int
		selects, inserts := chCapture(t, store, id, func() {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			require.NoError(t, store.Update(dctx, id, map[string]any{"status": "success"}))
			deadline, _ := dctx.Deadline()
			low = int(math.Ceil(time.Until(deadline).Seconds()))
		})
		// The read sends the time left rounded up: at most 10, and at least what
		// remained once the call returned; the reinsert runs, without a budget.
		require.NotEmpty(t, inserts, "the update must reinsert the row")
		requireBudgetWithin(t, selects, inserts, max(low, 1), 10)
		requireSkipIndexes(t, selects)
	})

	t.Run("SubSecondCallerDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-subsecond")
		selects, inserts := chCapture(t, store, id, func() {
			// The context always reports 900ms left and never ends, so the
			// budget is taken from that while neither the store nor the
			// driver's socket deadlines can expire the call
			// (TestCHBudgetSeconds pins the rounding).
			dctx := chSlidingDeadlineContext{Context: ctx, left: 900 * time.Millisecond}
			require.NoError(t, store.BatchCreateIfNotExists(dctx, []*Log{chTestLog(id, time.Now().UTC())}))
		})
		require.NotEmpty(t, inserts, "the write must have run")
		requireBudget(t, selects, inserts, "1")
	})

	t.Run("ExpiredContextSendsNoQuery", func(t *testing.T) {
		dctx, cancel := context.WithCancel(ctx)
		cancel()
		id := chUniqueID("rmw-expired")
		selects, inserts := chCapture(t, store, id, func() {
			require.ErrorIs(t, store.BatchCreateIfNotExists(dctx, []*Log{chTestLog(id, time.Now().UTC())}), context.Canceled)
		})
		assert.Empty(t, selects, "an expired context must send no query")
		assert.Empty(t, inserts, "an expired context must send no insert")

		uid := chUniqueID("rmw-expired-update")
		chSeedLog(t, store, uid)
		selects, inserts = chCapture(t, store, uid, func() {
			require.ErrorIs(t, store.Update(dctx, uid, map[string]any{"status": "success"}), context.Canceled)
		})
		assert.Empty(t, selects, "an expired context must send no query")
		assert.Empty(t, inserts, "an expired context must send no insert")
	})

	t.Run("OrdinaryReadCarriesNoBudget", func(t *testing.T) {
		id := chUniqueID("rmw-read")
		chSeedLog(t, store, id)
		selects, _ := chCapture(t, store, id, func() {
			_, err := store.FindByID(ctx, id)
			require.NoError(t, err)
		})
		require.NotEmpty(t, selects)
		for _, q := range selects {
			assert.Empty(t, q.MaxExecutionTime, "an ordinary read must not carry max_execution_time: %s", q.Query)
		}
	})

	t.Run("OrdinaryReadCarriesTheCallerDeadline", func(t *testing.T) {
		id := chUniqueID("rmw-read-deadline")
		chSeedLog(t, store, id)
		low := 1
		selects, _ := chCapture(t, store, id, func() {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err := store.FindByID(dctx, id)
			require.NoError(t, err)
			deadline, _ := dctx.Deadline()
			low = max(int(math.Ceil(time.Until(deadline).Seconds())), 1)
		})
		lookups := 0
		for _, q := range selects {
			if strings.Contains(q.Query, "WHERE id = ") {
				lookups++
				got, err := strconv.Atoi(q.MaxExecutionTime)
				require.NoError(t, err, "the id lookup under a deadline carries max_execution_time: %s", q.Query)
				assert.True(t, got >= low && got <= 10, "the id lookup carries the time left, within [%d, 10], got %d: %s", low, got, q.Query)
			}
		}
		require.NotZero(t, lookups, "expected the id lookup among %+v", selects)
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// throw is the server default, so the query log does not show it; the
		// settings the lookup sends must carry it to override a profile's break.
		assert.Equal(t, "throw", store.idLookupReadSettings(dctx)["timeout_overflow_mode"], "the id lookup fails at its limit rather than returning partial rows")
		assert.NotContains(t, store.idLookupReadSettings(ctx), "timeout_overflow_mode", "without a deadline there is no limit and nothing to override")
	})

	t.Run("FallbackReadGetsItsOwnBudget", func(t *testing.T) {
		id := chUniqueID("rmw-fallback")
		chSeedLog(t, store, id)
		slow := openSecondClickHouseStore(t, store, "", "", testLogger{})
		// The hinted read misses (the hint is an hour off) and takes 2.5s, so
		// the id-only read after it starts with about 7.5s of the caller's 10s left.
		require.NoError(t, slow.db.Callback().Query().After("gorm:query").Register("test:slow-hinted-read", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "timestamp BETWEEN") {
				time.Sleep(2500 * time.Millisecond)
			}
		}))
		// The time left right after the fallback read, which ran fast: its
		// budget, taken from the time left when it was dispatched, rounded up,
		// can be no less than this rounded up.
		var callDeadline time.Time
		var fallbackLeft time.Duration
		require.NoError(t, slow.db.Callback().Query().After("gorm:query").Register("test:slow-hinted-read-left", func(tx *gorm.DB) {
			if !callDeadline.IsZero() && fallbackLeft == 0 && !strings.Contains(tx.Statement.SQL.String(), "timestamp BETWEEN") {
				fallbackLeft = time.Until(callDeadline)
			}
		}))
		var low int
		selects, inserts := chCapture(t, store, id, func() {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			callDeadline, _ = dctx.Deadline()
			require.NoError(t, slow.Update(withLogTimestamp(dctx, time.Now().Add(time.Hour)), id, map[string]any{"status": "success"}))
			low = max(int(math.Ceil(fallbackLeft.Seconds())), 1)
		})
		require.Len(t, selects, 2, "a hinted read and the id-only fallback: %+v", selects)
		require.NotEmpty(t, inserts, "the update must reinsert the row")
		for _, q := range inserts {
			assert.Empty(t, q.MaxExecutionTime, "the reinsert carries no budget: %s", q.Query)
		}
		assert.Contains(t, selects[0].Query, "timestamp BETWEEN")
		hinted, err := strconv.Atoi(selects[0].MaxExecutionTime)
		require.NoError(t, err, "the hinted read carries a budget: %+v", selects[0])
		assert.LessOrEqual(t, hinted, 10, "the hinted read gets at most the caller's 10s")
		fallback, err := strconv.Atoi(selects[1].MaxExecutionTime)
		require.NoError(t, err, "the fallback read carries a budget: %+v", selects[1])
		assert.GreaterOrEqual(t, fallback, low, "the fallback read's budget is the time left at its dispatch, rounded up")
		assert.LessOrEqual(t, fallback, hinted-2, "the fallback read's budget is what was left when it started, not the hinted read's %ds", hinted)
	})

	t.Run("ConstrainedProfileRunsReadsWithoutBudget", func(t *testing.T) {
		user := chConstrainedUser(t, store, "max_execution_time MAX 20")
		logger := &chErrorCountingLogger{}
		constrained := openSecondClickHouseStore(t, store, user, "pw", logger)

		// The first read the profile refuses is an update of an absent id: the
		// read without the budget completes and finds no row.
		absent := chUniqueID("rmw-constrained-absent")
		require.ErrorIs(t, constrained.Update(ctx, absent, map[string]any{"status": "success"}), ErrNotFound, "the read's own result is returned")
		assert.True(t, constrained.rmwBudgetRefused.Load(), "a completed read that finds no row is enough to remember the refusal")
		assert.Equal(t, int32(1), logger.errors.Load(), "one Error names the constraint")

		id := chUniqueID("rmw-constrained")
		chSeedLog(t, store, id)
		var reads atomic.Int32
		require.NoError(t, constrained.db.Callback().Query().After("gorm:query").Register("test:count-reads", func(*gorm.DB) { reads.Add(1) }))
		selects, _ := chCapture(t, store, id, func() {
			require.NoError(t, constrained.Update(ctx, id, map[string]any{"status": "success"}), "a refused budget must not stop the update")
		})
		assert.Equal(t, int32(1), reads.Load(), "after the refusal an update sends one read, not a refused read and a retry")
		require.NotEmpty(t, selects)
		for _, q := range selects {
			assert.Empty(t, q.MaxExecutionTime, "the read that ran carries no budget: %s", q.Query)
		}
		row, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "success", row.Status)
		assert.Equal(t, int32(1), logger.errors.Load(), "still one Error, not one per read")
	})

	t.Run("IDReadRetriesWithoutRefusedBudget", func(t *testing.T) {
		user := chConstrainedUser(t, store, "max_execution_time MAX 20")
		logger := &chErrorCountingLogger{}
		constrained := openSecondClickHouseStore(t, store, user, "pw", logger)
		id := chUniqueID("id-read-refused")
		chSeedLog(t, store, id)
		// A deadline far past the 30 s store cap: the lookup's budget is the
		// cap, which the profile refuses, however long the runner pauses.
		dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		row, err := constrained.FindByID(dctx, id)
		require.NoError(t, err, "an id read under a deadline the profile refuses runs again without the budget")
		assert.Equal(t, id, row.ID)
		assert.True(t, constrained.rmwBudgetRefused.Load(), "the refusal is remembered")
		assert.Equal(t, int32(1), logger.errors.Load())
	})

	t.Run("IDReadFallbackGetsItsOwnBudget", func(t *testing.T) {
		id := chUniqueID("id-read-fallback")
		chSeedLog(t, store, id)
		slow := openSecondClickHouseStore(t, store, "", "", testLogger{})
		// The hinted read misses (the hint is an hour off) and takes 2.5s, so
		// the id-only read after it starts with about 7.5s of the caller's 10s left.
		require.NoError(t, slow.db.Callback().Query().After("gorm:query").Register("test:slow-hinted-id-read", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "timestamp BETWEEN") {
				time.Sleep(2500 * time.Millisecond)
			}
		}))
		// The time left right after the fallback read, which ran fast: its
		// budget, taken from the time left when it was dispatched, rounded up,
		// can be no less than this rounded up.
		var callDeadline time.Time
		var fallbackLeft time.Duration
		require.NoError(t, slow.db.Callback().Query().After("gorm:query").Register("test:slow-hinted-id-read-left", func(tx *gorm.DB) {
			if !callDeadline.IsZero() && fallbackLeft == 0 && !strings.Contains(tx.Statement.SQL.String(), "timestamp BETWEEN") {
				fallbackLeft = time.Until(callDeadline)
			}
		}))
		var low int
		selects, _ := chCapture(t, store, id, func() {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			callDeadline, _ = dctx.Deadline()
			_, err := slow.FindByID(withLogTimestamp(dctx, time.Now().Add(time.Hour)), id)
			require.NoError(t, err)
			low = max(int(math.Ceil(fallbackLeft.Seconds())), 1)
		})
		var lookups []chLoggedQuery
		for _, q := range selects {
			if strings.Contains(q.Query, "WHERE id = ") {
				lookups = append(lookups, q)
			}
		}
		require.Len(t, lookups, 2, "a hinted read and the id-only fallback: %+v", selects)
		hinted, err := strconv.Atoi(lookups[0].MaxExecutionTime)
		require.NoError(t, err, "the hinted read carries a budget: %+v", lookups[0])
		assert.LessOrEqual(t, hinted, 10, "the hinted read gets at most the caller's 10s")
		fallback, err := strconv.Atoi(lookups[1].MaxExecutionTime)
		require.NoError(t, err, "the fallback carries a budget: %+v", lookups[1])
		assert.GreaterOrEqual(t, fallback, low, "the fallback's budget is the time left at its dispatch, rounded up")
		assert.LessOrEqual(t, fallback, hinted-2, "the fallback's budget is what was left when it started, not the hinted read's %ds", hinted)
	})

	t.Run("RepeatedUnrelatedRefusalSetsNothing", func(t *testing.T) {
		user := chConstrainedUser(t, store, "use_skip_indexes_if_final READONLY")
		logger := &chErrorCountingLogger{}
		constrained := openSecondClickHouseStore(t, store, user, "pw", logger)
		require.True(t, constrained.idLookupSkipIndexes, "the row read sends use_skip_indexes_if_final")
		id := chUniqueID("rmw-unrelated")
		chSeedLog(t, store, id)
		err := constrained.Update(ctx, id, map[string]any{"status": "success"})
		require.Error(t, err)
		assert.True(t, isClickHouseSettingConstraint(err), "the refusal of the other setting is returned: %v", err)
		assert.False(t, constrained.rmwBudgetRefused.Load(), "a refusal the read without the budget repeats does not drop the budget")
		assert.Zero(t, logger.errors.Load())
	})

	t.Run("BudgetedReadAtItsLimitFailsUnderABreakProfile", func(t *testing.T) {
		user := chConstrainedUser(t, store, "timeout_overflow_mode = 'break'")
		constrained := openSecondClickHouseStore(t, store, user, "pw", testLogger{})
		const slow = "SELECT count() FROM numbers(1000000000000)"
		// Positive control: under this profile, a limit alone stops the read
		// early and reports no error.
		// Each scan gets a client deadline well past its one-second server
		// limit, so a server that stops enforcing the limit fails the test
		// promptly instead of waiting for the driver's read timeout.
		var partial int64
		breakClientCtx, cancelBreak := context.WithTimeout(ctx, 30*time.Second)
		defer cancelBreak()
		breakCtx := clickhouse.Context(breakClientCtx, clickhouse.WithSettings(clickhouse.Settings{"max_execution_time": 1}))
		require.NoError(t, constrained.db.WithContext(breakCtx).Raw(slow).Scan(&partial).Error, "the profile's break mode returns without an error")
		require.Less(t, partial, int64(1_000_000_000_000), "break mode must stop the scan early and return an incomplete count")
		// The store's budget sets timeout_overflow_mode=throw, so the same read fails.
		throwClientCtx, cancelThrow := context.WithTimeout(ctx, 30*time.Second)
		defer cancelThrow()
		budgetCtx, seconds, err := chRMWReadContext(throwClientCtx, nil, time.Second)
		require.NoError(t, err)
		require.Equal(t, 1, seconds)
		var n int64
		err = constrained.db.WithContext(budgetCtx).Raw(slow).Scan(&n).Error
		require.Error(t, err, "a budgeted read that hits its limit must fail, not return %d partial rows", n)
		var exc *clickhouse.Exception
		require.ErrorAs(t, err, &exc)
		assert.Equal(t, int32(159), exc.Code, "TIMEOUT_EXCEEDED")
	})

	t.Run("ProfileForbiddingThrowFallsBackWithoutBudget", func(t *testing.T) {
		user := chConstrainedUser(t, store, "timeout_overflow_mode = 'break' READONLY")
		logger := &chErrorCountingLogger{}
		constrained := openSecondClickHouseStore(t, store, user, "pw", logger)
		id := chUniqueID("rmw-no-throw")
		chSeedLog(t, store, id)
		require.NoError(t, constrained.Update(ctx, id, map[string]any{"status": "success"}), "the read runs again without the budget")
		row, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "success", row.Status)
		assert.True(t, constrained.rmwBudgetRefused.Load(), "the refusal of timeout_overflow_mode is remembered like a refused limit")
		assert.Equal(t, int32(1), logger.errors.Load())
	})
}

// TestCHBudgetSeconds pins the rounding of a read budget from the time left on
// the caller's deadline, with exact durations: rounded up to whole seconds,
// never below 1, and capped at the budget before rounding so a deadline the
// rounding would overflow still gets the full budget.
func TestCHBudgetSeconds(t *testing.T) {
	for _, tc := range []struct {
		name string
		left time.Duration
		want int
	}{
		{"sub-second rounds up to 1", 900 * time.Millisecond, 1},
		{"already passed is 1", -time.Second, 1},
		{"exact seconds stay", 8 * time.Second, 8},
		{"fraction rounds up", 7*time.Second + time.Millisecond, 8},
		{"longer than the budget is the budget", time.Hour, 30},
		{"largest duration is the budget", time.Duration(math.MaxInt64), 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chBudgetSeconds(tc.left, chRMWReadBudget))
		})
	}
	t.Run("distant deadline on the id lookup", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Duration(math.MaxInt64)))
		defer cancel()
		store := &ClickHouseLogStore{}
		assert.Equal(t, 30, store.idLookupReadSettings(ctx)["max_execution_time"])
		_, seconds, err := chRMWReadContext(ctx, nil, chRMWReadBudget)
		require.NoError(t, err)
		assert.Equal(t, 30, seconds)
	})
}

// chConstrainedUser creates a settings profile with the given constraint and a
// user on it with read and insert grants on the logs table, both dropped with
// the test, and returns the user (password "pw"). Each access-management step
// skips when the test user cannot manage access, fails in CI, and fails on any
// other error (chAccessStep); a cleanup that cannot drop what it created
// reports it by name.
func chConstrainedUser(t *testing.T, store *ClickHouseLogStore, constraint string) string {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	profile, user := "bifrost_test_rmw_profile_"+suffix, "bifrost_test_rmw_user_"+suffix
	chAccessStep(t, store, "CREATE SETTINGS PROFILE "+profile+" SETTINGS "+constraint)
	t.Cleanup(func() {
		if err := store.db.Exec("DROP SETTINGS PROFILE IF EXISTS " + profile).Error; err != nil {
			t.Errorf("could not drop the test settings profile %s; drop it by hand: %v", profile, err)
		}
	})
	chAccessStep(t, store, "CREATE USER "+user+" IDENTIFIED WITH plaintext_password BY 'pw' SETTINGS PROFILE '"+profile+"'")
	t.Cleanup(func() {
		if err := store.db.Exec("DROP USER IF EXISTS " + user).Error; err != nil {
			t.Errorf("could not drop the test user %s; drop it by hand: %v", user, err)
		}
	})
	// The table the constrained reads and reinserts reach, in the current
	// database, so no database name is quoted into the statement.
	chAccessStep(t, store, "GRANT SELECT, INSERT ON logs TO "+user)
	return user
}

// chAccessStep runs one access-management statement for a settings profile
// case: it skips when the test user cannot manage access, fails in CI, and
// fails on any other error.
func chAccessStep(t *testing.T, store *ClickHouseLogStore, statement string) {
	t.Helper()
	err := store.db.Exec(statement).Error
	if err == nil {
		return
	}
	if !chAccessManagementUnavailable(err) {
		t.Fatalf("%s failed for a reason other than access management: %v", strings.Fields(statement)[0]+" "+strings.Fields(statement)[1], err)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("the ClickHouse test user cannot manage access (CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT in tests/docker-compose.yml): %v", err)
	}
	t.Skipf("the ClickHouse test user cannot manage access; these cases need the clickhouse service of tests/docker-compose.yml (access management on), recreated: %v", err)
}

// chAccessManagementUnavailable reports whether err says the test user cannot
// manage access (ACCESS_DENIED, or read-only access storage), the one reason a
// settings profile case may skip; a syntax or other error is a broken test.
func chAccessManagementUnavailable(err error) bool {
	var exc *clickhouse.Exception
	if !errors.As(err, &exc) {
		return false
	}
	const accessStorageReadonly, accessDenied = 495, 497
	return exc.Code == accessStorageReadonly || exc.Code == accessDenied
}

// chSlidingDeadlineContext reports a deadline left ahead of every call to
// Deadline and never ends: code that sizes a budget from the time left sees
// left, while the driver, which sets each socket deadline from Deadline when
// it starts an I/O, gets left again for every read and write, so a slow runner
// cannot expire the call.
type chSlidingDeadlineContext struct {
	context.Context
	left time.Duration
}

// Deadline reports left from now.
func (c chSlidingDeadlineContext) Deadline() (time.Time, bool) { return time.Now().Add(c.left), true }

// chContextSettings returns the ClickHouse settings ctx carries. The driver
// keeps them in query options it does not export, so they are read through
// the context key of a probe context and the options' settings field.
func chContextSettings(t *testing.T, ctx context.Context) clickhouse.Settings {
	t.Helper()
	field := func(v reflect.Value, name string) reflect.Value {
		f := v.FieldByName(name)
		require.True(t, f.IsValid(), "the driver's context has no %s field", name)
		return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	}
	probe := clickhouse.Context(context.Background())
	key := field(reflect.ValueOf(probe).Elem(), "key").Interface()
	options, ok := ctx.Value(key).(clickhouse.QueryOptions)
	if !ok {
		return nil
	}
	settings, _ := field(reflect.ValueOf(&options).Elem(), "settings").Interface().(clickhouse.Settings)
	return settings
}

// TestClickHouseRMWReadLatchesOnlyAfterACompletedRetry pins when a refused
// budget (code 452) is remembered, for both budgeted reads (rmwRead and
// idRead, which retries on its own path): only when the read sent without it
// completed, with a result or with no row found. A retry cancelled, timed out,
// cut by a connection error or refused again proves nothing: its error is
// returned, the budget stays on, and the next read attempts it again.
func TestClickHouseRMWReadLatchesOnlyAfterACompletedRetry(t *testing.T) {
	refused := &clickhouse.Exception{Code: chCodeSettingConstraintViolation, Name: "SETTING_CONSTRAINT_VIOLATION"}
	cases := []struct {
		name  string
		retry error
		latch bool
	}{
		{"Result", nil, true},
		{"NoRowFound", gorm.ErrRecordNotFound, true},
		{"Cancelled", context.Canceled, false},
		{"DeadlineExceeded", context.DeadlineExceeded, false},
		{"BadConnection", driver.ErrBadConn, false},
		{"NetworkError", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}, false},
		// The retry's own refusal is a distinct exception, so a reader that
		// returned the first one would fail the ErrorIs check.
		{"RefusedAgain", &clickhouse.Exception{Code: chCodeSettingConstraintViolation, Name: "SETTING_CONSTRAINT_VIOLATION", Message: "refused again"}, false},
	}
	readers := []struct {
		name string
		read func(s *ClickHouseLogStore, ctx context.Context, read func(context.Context) error) error
	}{
		{"rmwRead", func(s *ClickHouseLogStore, ctx context.Context, read func(context.Context) error) error {
			return s.rmwRead(ctx, false, read)
		}},
		{"idRead", func(s *ClickHouseLogStore, ctx context.Context, read func(context.Context) error) error {
			return s.idRead(ctx, read)
		}},
	}
	for _, r := range readers {
		for _, c := range cases {
			t.Run(r.name+"/"+c.name, func(t *testing.T) {
				// A deadline makes idRead attempt a budget; rmwRead attempts one either way.
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				logger := &chErrorCountingLogger{}
				s := &ClickHouseLogStore{RDBLogStore: &RDBLogStore{logger: logger}}
				calls := 0
				var first, retry clickhouse.Settings
				err := r.read(s, ctx, func(readCtx context.Context) error {
					calls++
					if calls == 1 {
						first = chContextSettings(t, readCtx)
						return refused
					}
					retry = chContextSettings(t, readCtx)
					return c.retry
				})
				assert.Equal(t, 2, calls, "the refused read runs once more without the budget")
				require.Contains(t, first, "max_execution_time", "the first read carries the budget")
				assert.Equal(t, "throw", first["timeout_overflow_mode"], "the first read fails at its limit rather than returning partial rows")
				assert.NotContains(t, retry, "max_execution_time", "the retry carries no time limit")
				assert.NotContains(t, retry, "timeout_overflow_mode", "the retry carries no overflow mode")
				if c.retry == nil {
					assert.NoError(t, err)
				} else {
					assert.ErrorIs(t, err, c.retry, "the retry's own result is returned")
				}
				assert.Equal(t, c.latch, s.rmwBudgetRefused.Load())
				if c.latch {
					assert.Equal(t, int32(1), logger.errors.Load())
				} else {
					assert.Zero(t, logger.errors.Load())
				}

				// The next read attempts the budget again unless the refusal latched:
				// a refused first attempt is then followed by a retry without it.
				next := 0
				var nextFirst clickhouse.Settings
				_ = r.read(s, ctx, func(readCtx context.Context) error {
					next++
					if next == 1 {
						nextFirst = chContextSettings(t, readCtx)
						return refused
					}
					return nil
				})
				if c.latch {
					assert.Equal(t, 1, next, "a latched refusal sends later reads without the budget")
					assert.NotContains(t, nextFirst, "max_execution_time", "after the latch the next read carries no time limit")
					assert.NotContains(t, nextFirst, "timeout_overflow_mode", "after the latch the next read carries no overflow mode")
				} else {
					assert.Equal(t, 2, next, "a later read still attempts the budget")
					assert.Contains(t, nextFirst, "max_execution_time", "without the latch the next read attempts the budget")
					assert.Equal(t, "throw", nextFirst["timeout_overflow_mode"], "without the latch the next read fails at its limit")
				}
			})
		}
	}
}

// chErrorCountingLogger is a test logger that counts Error lines.
type chErrorCountingLogger struct {
	testLogger
	errors atomic.Int32
}

// Error counts the line.
func (l *chErrorCountingLogger) Error(string, ...any) { l.errors.Add(1) }

// openSecondClickHouseStore opens another ClickHouse log store on the test
// server, as user (the test user when empty), sharing direct's schema and
// skip-index settings, with its own GORM instance so a test can add callbacks.
func openSecondClickHouseStore(t *testing.T, direct *ClickHouseLogStore, user, password string, logger schemas.Logger) *ClickHouseLogStore {
	t.Helper()
	cfg := clickhouseTestConfig()
	if user != "" {
		cfg.Username = schemas.NewSecretVar(user)
		cfg.Password = schemas.NewSecretVar(password)
	}
	dsn, err := buildClickHouseDSN(cfg)
	require.NoError(t, err)
	db, err := gorm.Open(clickhousedriver.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &ClickHouseLogStore{
		RDBLogStore:            &RDBLogStore{db: db, logger: logger},
		idLookupIgnoredIndexes: direct.idLookupIgnoredIndexes,
		idLookupSkipIndexes:    direct.idLookupSkipIndexes,
	}
}

// --- has_object mark worker over ClickHouse ---

// newPassDrivenHybrid returns a hybrid store over ch whose mark worker never
// ticks on its own, so the test runs each pass with markPass.
func newPassDrivenHybrid(t *testing.T, ch *ClickHouseLogStore, objects objectstore.ObjectStore) *HybridLogStore {
	t.Helper()
	opts := defaultMarkWorkerOptions()
	opts.tick = make(chan time.Time)
	hybrid := newHybridLogStoreWithMarkOptions(ch, objects, "test", hybridTestLogger{}, opts)
	// Stops the upload and mark workers even when an assertion fails first; a
	// test that closed the hybrid itself is left alone.
	t.Cleanup(func() {
		if !hybrid.closed.Load() {
			_ = hybrid.Close(context.Background())
		}
	})
	return hybrid
}

// TestClickHouseHybridFlushMarksMissingRows pins that a mark whose row is not
// there, relay or not, never deletes the uploaded object, during a pass or at
// shutdown. A missing row can be a lagging replica's answer, and an orphaned
// object is left to the bucket's lifecycle rule.
func TestClickHouseHybridFlushMarksMissingRows(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newPassDrivenHybrid(t, ch, objects)
	ctx := context.Background()
	ts := time.Now().UTC().Truncate(time.Millisecond)
	relayKey := hybrid.relayLogKey(ts, "gone-relay")
	logKey := hybrid.logKey(ts, "gone-log")
	require.NoError(t, objects.Put(ctx, relayKey, []byte("{}"), nil))
	require.NoError(t, objects.Put(ctx, logKey, []byte("{}"), nil))

	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindRelay, logID: "gone-relay", timestamp: ts, key: relayKey}))
	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindLog, logID: "gone-log", timestamp: ts, key: logKey}))
	hybrid.markPass(ctx)
	for _, key := range []string{relayKey, logKey} {
		_, err := objects.Get(ctx, key)
		require.NoError(t, err, "the mark path must not delete %s", key)
	}

	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindLog, logID: "gone-log", timestamp: ts, key: logKey}))
	require.NoError(t, hybrid.Close(ctx))
	_, err := objects.Get(ctx, logKey)
	assert.NoError(t, err, "shutdown must not delete it either")
	assert.Zero(t, hybrid.DroppedUploads(), "a mark that matched no row is not a dropped upload")
}

// TestClickHouseHybridAgentDeletedBeforeFlagKeepsObject pins that an A2A row
// deleted after its object was written but before its mark ran is deleted with
// has_object=false, so DeleteAgentLogs leaves the object; the mark that then
// matches no row leaves it too, for the bucket's lifecycle rule.
func TestClickHouseHybridAgentDeletedBeforeFlagKeepsObject(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newPassDrivenHybrid(t, ch, objects)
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
	require.NoError(t, objects.Put(ctx, key, []byte(`{"request_body":"to be deleted"}`), nil))
	require.NoError(t, hybrid.DeleteAgentLogs(ctx, []string{entry.ID}))

	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindAgent, logID: entry.ID, timestamp: ts, key: key}))
	hybrid.markPass(ctx)
	_, err = objects.Get(ctx, key)
	assert.NoError(t, err, "the mark path does not delete objects")
	assert.Zero(t, hybrid.DroppedUploads())
}

// TestClickHouseHybridSupersededAgentMarkLeavesFlag: payload A is written and
// its mark is pending when an update moves the row to payload B, whose upload
// then fails. A's mark must not set has_object, since the row's object (B) does not exist; reads show B's
// bodies. The update itself removes A's object; one written again later is
// left for the bucket's lifecycle rule, since the mark path deletes nothing.
func TestClickHouseHybridSupersededAgentMarkLeavesFlag(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	objects := objectstore.NewInMemoryObjectStore()
	hybrid := newPassDrivenHybrid(t, ch, objects)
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
	require.NoError(t, objects.Put(ctx, keyA, payloadA, nil))

	objects.PutErr = assert.AnError
	require.NoError(t, hybrid.UpdateAgentLog(ctx, entry.ID, map[string]interface{}{"request_body": bodyB}))
	waitForUploads(t, func() bool { return hybrid.DroppedUploads() == 1 })
	objects.PutErr = nil
	_, err = objects.Get(ctx, keyA)
	require.ErrorIs(t, err, objectstore.ErrNotFound, "the update removes the object the row no longer references")
	// Put A back, as an upload that finished after the update would, so the
	// pass below shows whether the mark path deletes it.
	require.NoError(t, objects.Put(ctx, keyA, payloadA, nil))

	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindAgent, logID: entry.ID, timestamp: ts, key: keyA}))
	hybrid.markPass(ctx)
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
	assert.NoError(t, err, "the mark path leaves a superseded object to the bucket's lifecycle rule")

	_, err = ch.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts, Key: *row.PayloadReference}})
	require.NoError(t, err)
	row, err = ch.FindAgentLog(ctx, entry.ID)
	require.NoError(t, err)
	assert.True(t, row.HasObject, "a mark for the object the row references still applies")
}

// TestClickHouseWithoutObjectStorageHasNoMarkPath: a ClickHouse log store
// configured without object storage is the plain store, so no mark worker runs
// and a log written and updated through it keeps has_object false and no store id.
func TestClickHouseWithoutObjectStorageHasNoMarkPath(t *testing.T) {
	trySetupClickHouseStore(t) // skips, or fails in CI, when ClickHouse is not running
	ctx := context.Background()
	opened, err := NewLogStore(ctx, &Config{Enabled: true, Type: LogStoreTypeClickHouse, Config: clickhouseTestConfig()}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close(context.Background()) })
	_, hybrid := opened.(*HybridLogStore)
	require.False(t, hybrid, "without object storage the store is not wrapped")
	store, ok := opened.(*ClickHouseLogStore)
	require.True(t, ok, "got %T", opened)

	ts := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	entry := chTestLog("no-object-storage", ts)
	require.NoError(t, store.CreateIfNotExists(ctx, entry))
	require.NoError(t, store.Update(ctx, entry.ID, map[string]any{"status": "success"}))
	row, err := store.FindByID(ctx, entry.ID)
	require.NoError(t, err)
	assert.False(t, row.HasObject)
	assert.Nil(t, row.ObjectStoreID)
}

// --- has_object update without a read ---

// chStatementsDuring runs fn and returns every client statement the server
// started in this database while fn ran (selects, inserts and mutations), in
// start order, leaving out the bookkeeping statements this helper sends itself.
func chStatementsDuring(t *testing.T, store *ClickHouseLogStore, fn func()) []chLoggedQuery {
	t.Helper()
	t0 := chServerMicros(t, store)
	fn()
	t1 := chServerMicros(t, store)
	require.NoError(t, store.db.Exec("SYSTEM FLUSH LOGS").Error)
	var rows []chLoggedQuery
	require.NoError(t, store.db.Raw(`SELECT toString(query_kind) AS kind, query,
			Settings['max_execution_time'] AS max_execution_time,
			Settings['use_skip_indexes_if_final'] AS skip_indexes_final
		FROM system.query_log
		WHERE type = 'QueryStart' AND is_initial_query AND current_database = currentDatabase()
			AND toUnixTimestamp64Micro(event_time_microseconds) > ? AND toUnixTimestamp64Micro(event_time_microseconds) < ?
			AND position(query, 'now64(6)') = 0 AND position(query, 'system.query_log') = 0
		ORDER BY event_time_microseconds`, t0, t1).Scan(&rows).Error)
	return rows
}

// chSummarize renders statements as their kind and the first 100 bytes of
// their text, so a failure message stays readable.
func chSummarize(qs []chLoggedQuery) []string {
	out := make([]string, 0, len(qs))
	for _, q := range qs {
		text := q.Query
		if len(text) > 100 {
			text = text[:100] + "..."
		}
		out = append(out, q.Kind+": "+text)
	}
	return out
}

// chSeedAgentLog inserts one agent_logs row whose payload_reference is key.
func chSeedAgentLog(t *testing.T, store *ClickHouseLogStore, id string, ts time.Time, key string) {
	t.Helper()
	body := `{"message":"seed"}`
	entry := &AgentLog{
		ID: id, Timestamp: ts, RecordKind: "request", Operation: "SendMessage", Status: "success",
		AgentName: "fixture", RequestID: "req-" + id, RequestBody: &body,
	}
	PrepareAgentLogDBEntry(entry, key)
	_, err := store.BatchCreateAgentLogsIfNotExists(context.Background(), []*AgentLog{entry})
	require.NoError(t, err)
}

// TestClickHouseMarkHasObjectWithoutRead pins the has_object update as one
// mutation per table and nothing else: no SELECT, not even for an absent id, no
// re-insert, and exactly one ALTER ... UPDATE for a nonempty table. Marks that
// cannot be matched exactly (a zero timestamp, an agent mark without a key)
// send nothing, and the result never reports missing or superseded marks: the
// update does not read, so it cannot know.
func TestClickHouseMarkHasObjectWithoutRead(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-6 * time.Hour).Truncate(time.Millisecond)

	t.Run("LogsOneMutationNoSelectNoInsert", func(t *testing.T) {
		for _, id := range []string{"noread-a", "noread-b"} {
			require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
		}
		var result HasObjectMarkResult
		stmts := chStatementsDuring(t, store, func() {
			var err error
			result, err = store.MarkHasObject(ctx, "logs", []HasObjectMark{
				{ID: "noread-a", Timestamp: ts},
				{ID: "noread-b", Timestamp: ts},
				// An absent id with a timestamp: it is matched in the same mutation,
				// matches nothing, and causes no read.
				{ID: "noread-absent", Timestamp: ts},
			})
			require.NoError(t, err)
		})
		selects, inserts, alters := chQueriesOfKind(stmts, "Select"), chQueriesOfKind(stmts, "Insert"), chQueriesOfKind(stmts, "Alter")
		for _, q := range selects {
			if !strings.Contains(q.Query, "timestamp") {
				t.Logf("id-only fallback read: %s", q.Query)
			}
		}
		assert.Empty(t, chSummarize(selects), "the mark must not read")
		assert.Empty(t, chSummarize(inserts), "the mark must not re-insert rows")
		require.Len(t, alters, 1, "one mutation for the table, got %v", chSummarize(stmts))
		assert.Contains(t, alters[0].Query, "UPDATE")
		assert.Contains(t, alters[0].Query, "has_object")
		assert.Empty(t, result.Missing, "the update does not read, so it reports no missing ids")
		assert.Empty(t, result.Superseded)
	})

	t.Run("ZeroTimestampOnlySendsNothing", func(t *testing.T) {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("noread-zero", ts)))
		var result HasObjectMarkResult
		stmts := chStatementsDuring(t, store, func() {
			var err error
			result, err = store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "noread-zero"}})
			require.NoError(t, err)
		})
		assert.Empty(t, chSummarize(chMentioning(stmts, "noread-zero")), "a mark with no timestamp cannot be matched exactly, so nothing is sent")
		assert.Empty(t, result.Missing)
		assert.Equal(t, 1, result.Skipped, "the skipped mark is returned to the caller")
		row, err := store.FindByID(ctx, "noread-zero")
		require.NoError(t, err)
		assert.False(t, row.HasObject, "a zero-timestamp mark is skipped, not applied by id alone")
	})

	t.Run("AgentMarkWithoutKeySendsNothing", func(t *testing.T) {
		chSeedAgentLog(t, store, "noread-agent-nokey", ts, "agent/key-current")
		var result HasObjectMarkResult
		stmts := chStatementsDuring(t, store, func() {
			var err error
			result, err = store.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: "noread-agent-nokey", Timestamp: ts}})
			require.NoError(t, err)
		})
		assert.Empty(t, chSummarize(chMentioning(stmts, "noread-agent-nokey")), "an agent mark without a key cannot be matched to its object, so nothing is sent")
		assert.Equal(t, 1, result.Skipped, "the skipped mark is returned to the caller")
	})

	t.Run("AgentStaleKeyOneMutationNoSuperseded", func(t *testing.T) {
		chSeedAgentLog(t, store, "noread-agent-stale", ts, "agent/key-current")
		var result HasObjectMarkResult
		stmts := chStatementsDuring(t, store, func() {
			var err error
			result, err = store.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: "noread-agent-stale", Timestamp: ts, Key: "agent/key-old"}})
			require.NoError(t, err)
		})
		assert.Empty(t, chSummarize(chQueriesOfKind(stmts, "Select")), "the mark must not read")
		assert.Empty(t, chSummarize(chQueriesOfKind(stmts, "Insert")), "the mark must not re-insert rows")
		assert.Len(t, chQueriesOfKind(stmts, "Alter"), 1, "one mutation for the table, got %v", chSummarize(stmts))
		assert.Empty(t, result.Superseded, "the update does not read, so it reports no superseded keys")
		row, err := store.FindAgentLog(ctx, "noread-agent-stale")
		require.NoError(t, err)
		assert.False(t, row.HasObject, "a mark for an object the row no longer references must not flag it")
	})
}

// TestClickHouseMarkHasObjectKeepsRowsIntact guards what the has_object update
// must keep doing whatever its SQL: an exact-timestamp mark flags the row and
// leaves every other column as it was, an already-flagged row keeps its
// version, a mark flags only the row at its own timestamp when one id has rows
// at two timestamps, and an agent mark whose key the row no longer references
// leaves the flag alone.
func TestClickHouseMarkHasObjectKeepsRowsIntact(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-6 * time.Hour).Truncate(time.Millisecond)

	t.Run("ExactTimestampFlagsAndKeepsOtherColumns", func(t *testing.T) {
		entry := chTestLog("intact-exact", ts)
		entry.Status = "success"
		cost := 0.25
		entry.Cost = &cost
		entry.ContentSummary = "summary kept"
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
		before, err := store.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		_, err = store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts}})
		require.NoError(t, err)
		after, err := store.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, after.HasObject)
		assert.Equal(t, before.Status, after.Status)
		assert.Equal(t, before.Provider, after.Provider)
		assert.Equal(t, before.Model, after.Model)
		require.NotNil(t, after.Cost)
		assert.Equal(t, *before.Cost, *after.Cost)
		assert.Equal(t, before.ContentSummary, after.ContentSummary)
		assert.True(t, before.Timestamp.Equal(after.Timestamp))
		assert.True(t, before.CreatedAt.Equal(after.CreatedAt))
		assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", entry.ID), "the flip must not add a row")
	})

	t.Run("AlreadyFlaggedKeepsVersion", func(t *testing.T) {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("intact-done", ts)))
		require.NoError(t, store.Update(ctx, "intact-done", map[string]any{"has_object": true}))
		ver := chRowVer(t, store, "intact-done")
		_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "intact-done", Timestamp: ts}})
		require.NoError(t, err)
		assert.Equal(t, ver, chRowVer(t, store, "intact-done"), "an already-flagged row keeps its version")
	})

	t.Run("SameIDAtTwoTimestampsFlagsOnlyTheMatchingRow", func(t *testing.T) {
		other := ts.Add(48 * time.Hour)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("intact-dup", ts)))
		// CreateIfNotExists skips an id it already holds, so the second row is inserted directly.
		require.NoError(t, store.db.WithContext(ctx).Omit("inc_number").Create(chTestLog("intact-dup", other)).Error)
		_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "intact-dup", Timestamp: ts}})
		require.NoError(t, err)
		var rows []struct {
			TS        int64 `gorm:"column:ts"`
			HasObject bool  `gorm:"column:has_object"`
		}
		require.NoError(t, store.db.Raw("SELECT toUnixTimestamp64Milli(timestamp) AS ts, has_object FROM logs WHERE id = ? ORDER BY timestamp", "intact-dup").Scan(&rows).Error)
		require.Len(t, rows, 2)
		assert.Equal(t, ts.UnixMilli(), rows[0].TS)
		assert.True(t, rows[0].HasObject, "the row at the mark's timestamp is flagged")
		assert.Equal(t, other.UnixMilli(), rows[1].TS)
		assert.False(t, rows[1].HasObject, "the row at the other timestamp is not")
	})

	t.Run("AgentStaleKeyNotFlagged", func(t *testing.T) {
		chSeedAgentLog(t, store, "intact-agent", ts, "agent/key-current")
		_, err := store.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: "intact-agent", Timestamp: ts, Key: "agent/key-old"}})
		require.NoError(t, err)
		row, err := store.FindAgentLog(ctx, "intact-agent")
		require.NoError(t, err)
		assert.False(t, row.HasObject, "a stale key must not flag the row")
		_, err = store.MarkHasObject(ctx, "agent_logs", []HasObjectMark{{ID: "intact-agent", Timestamp: ts, Key: "agent/key-current"}})
		require.NoError(t, err)
		row, err = store.FindAgentLog(ctx, "intact-agent")
		require.NoError(t, err)
		assert.True(t, row.HasObject, "the current key flags the row")
	})
}

// badConnAfterExecDriver is a database/sql driver whose every ALTER fails with
// driver.ErrBadConn after the statement was sent, the way a connection that
// broke mid-statement answers. database/sql retries a statement that failed
// with ErrBadConn on another pooled connection, so a test can count how many
// times the server would have received it. Reads fail, every other statement
// succeeds.
type badConnAfterExecDriver struct {
	mu      sync.Mutex
	alters  int
	queries int
}

// Connect opens a fake connection.
func (d *badConnAfterExecDriver) Connect(context.Context) (driver.Conn, error) {
	return &badConnAfterExecConn{d: d}, nil
}

// Driver returns the connector itself.
func (d *badConnAfterExecDriver) Driver() driver.Driver { return d }

// Open opens a fake connection.
func (d *badConnAfterExecDriver) Open(string) (driver.Conn, error) {
	return &badConnAfterExecConn{d: d}, nil
}

// counts returns how many ALTER statements and reads were sent.
func (d *badConnAfterExecDriver) counts() (alters, queries int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.alters, d.queries
}

// badConnAfterExecConn is one fake connection of badConnAfterExecDriver.
type badConnAfterExecConn struct{ d *badConnAfterExecDriver }

// Prepare is not supported.
func (c *badConnAfterExecConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake driver: prepare not supported")
}

// Close closes nothing.
func (c *badConnAfterExecConn) Close() error { return nil }

// Begin is not supported.
func (c *badConnAfterExecConn) Begin() (driver.Tx, error) {
	return nil, errors.New("fake driver: transactions not supported")
}

// CheckNamedValue accepts every argument as is.
func (c *badConnAfterExecConn) CheckNamedValue(*driver.NamedValue) error { return nil }

// ExecContext counts ALTER statements and fails each with driver.ErrBadConn.
func (c *badConnAfterExecConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(strings.TrimSpace(strings.ToUpper(query)), "ALTER") {
		c.d.mu.Lock()
		c.d.alters++
		c.d.mu.Unlock()
		return nil, driver.ErrBadConn
	}
	return driver.RowsAffected(0), nil
}

// QueryContext counts reads and fails them.
func (c *badConnAfterExecConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	c.d.queries++
	c.d.mu.Unlock()
	return nil, errors.New("fake driver: reads not supported")
}

// TestClickHouseMarkHasObjectMutationSentOnce pins that the has_object
// mutation is sent exactly once even when its connection reports
// driver.ErrBadConn after sending it. A mutation stays queued on the server
// after its connection breaks, so a silent re-send by database/sql on another
// connection would queue a second copy behind the first; the store runs the
// statement on one checked-out connection and returns the error instead.
func TestClickHouseMarkHasObjectMutationSentOnce(t *testing.T) {
	fake := &badConnAfterExecDriver{}
	sqlDB := sql.OpenDB(fake)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(clickhousedriver.New(clickhousedriver.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)
	store := &ClickHouseLogStore{RDBLogStore: &RDBLogStore{db: db, logger: testLogger{}}}

	ts := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	_, err = store.MarkHasObject(context.Background(), "logs", []HasObjectMark{{ID: "once-a", Timestamp: ts}, {ID: "once-b", Timestamp: ts}})
	require.Error(t, err, "a broken connection is reported to the caller")
	alters, queries := fake.counts()
	assert.Equal(t, 1, alters, "the mutation must be sent exactly once (reads sent: %d)", queries)
	assert.Zero(t, queries, "the mark must not read")
}

// TestClickHouseMarkHasObject pins that one mutation flags the rows matched by
// exact (timestamp, id); a zero or wrong timestamp matches nothing and is not
// applied by id alone; an already-flagged row keeps its version; an absent id
// is not an error; Missing and Superseded stay empty, and Skipped counts only
// marks that could not be sent.
func TestClickHouseMarkHasObject(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-72 * time.Hour).Truncate(time.Millisecond)
	for _, id := range []string{"mark-exact", "mark-zero", "mark-wrong", "mark-done"} {
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
	}
	require.NoError(t, store.Update(ctx, "mark-done", map[string]interface{}{"has_object": true}))
	doneVer := chRowVer(t, store, "mark-done")

	result, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{
		{ID: "mark-exact", Timestamp: ts},
		{ID: "mark-zero"},
		{ID: "mark-wrong", Timestamp: ts.Add(48 * time.Hour)},
		{ID: "mark-done", Timestamp: ts},
		{ID: "mark-absent", Timestamp: ts},
		{ID: "mark-absent", Timestamp: ts},
	})
	require.NoError(t, err)
	assert.Empty(t, result.Missing, "the update does not read, so it reports no missing ids")
	assert.Empty(t, result.Superseded)
	for id, want := range map[string]bool{"mark-exact": true, "mark-zero": false, "mark-wrong": false, "mark-done": true} {
		row, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, row.HasObject, id)
	}
	assert.Equal(t, doneVer, chRowVer(t, store, "mark-done"), "an already-flagged row keeps its version")

	_, err = store.MarkHasObject(ctx, "warp_topics", []HasObjectMark{{ID: "x", Timestamp: ts}})
	assert.Error(t, err)
}

// TestClickHouseMarkStatementFitsItsEstimate checks the mark worker's size
// estimate against the statements MarkHasObject really sends: for logs ids and
// for agent_logs keys of realistic length, each rendered ALTER is no longer
// than the sum of markSQLBytes over its marks plus a fixed header, so the
// worker's byte bound holds for the SQL the server and Keeper store.
func TestClickHouseMarkStatementFitsItsEstimate(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-3 * time.Hour).Truncate(time.Millisecond)
	cases := []struct {
		table string
		kind  uploadKind
	}{{"logs", uploadKindLog}, {"agent_logs", uploadKindAgent}}
	for _, c := range cases {
		t.Run(c.table, func(t *testing.T) {
			marks := make([]HasObjectMark, 0, 200)
			estimate := chMarkHeaderBytes(c.table, "store-a")
			for i := range 200 {
				id := fmt.Sprintf("%08d-0000-4000-8000-%012d", i, time.Now().UnixNano()%1_000_000_000_000)
				key := ""
				if c.kind == uploadKindAgent {
					key = "logs/agent-logs/2026/12/11/10/" + id + "-" + strings.Repeat("r", 120) + ".json.gz"
				}
				marks = append(marks, HasObjectMark{ID: id, Timestamp: ts.Add(time.Duration(i) * time.Millisecond), Key: key, StoreID: "store-a"})
				estimate += markSQLBytes(hasObjectMark{kind: c.kind, logID: id, timestamp: ts, key: key})
			}
			stmts := chStatementsDuring(t, store, func() {
				_, err := store.MarkHasObject(ctx, c.table, marks)
				require.NoError(t, err)
			})
			alters := chMentioning(chQueriesOfKind(stmts, "Alter"), marks[0].ID)
			require.Len(t, alters, 1, "one statement for 200 marks, got %v", chSummarize(stmts))
			rendered := len(alters[0].Query)
			t.Logf("%s: rendered %d bytes for 200 marks (%.1f per mark), bound %d", c.table, rendered, float64(rendered)/200, estimate)
			assert.LessOrEqual(t, rendered, estimate, "the rendered statement must fit the bound the worker and the store count")
		})
	}
}

// --- has_object marks on rows an earlier version wrote ---

// TestClickHouseMarkHasObjectOnRowsWrittenBeforeTheUpgrade pins how a mark
// treats rows an earlier version left behind: a flagged row without a store id
// takes the store id a mark names and keeps the column unset when the mark
// names none, and an unflagged row keeps the store id it already has when the
// mark names none.
func TestClickHouseMarkHasObjectOnRowsWrittenBeforeTheUpgrade(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-12 * time.Hour).Truncate(time.Millisecond)

	t.Run("FlaggedRowWithoutStoreIDTakesTheMarkedStoreID", func(t *testing.T) {
		entry := chTestLog("upgrade-flagged-null", ts)
		entry.HasObject = true
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
		_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts, StoreID: "eu"}})
		require.NoError(t, err)
		row, err := store.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject)
		require.NotNil(t, row.ObjectStoreID, "a flagged row without a store id takes the one the mark names")
		assert.Equal(t, "eu", *row.ObjectStoreID)
		assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", entry.ID))
	})

	t.Run("FlaggedRowWithoutStoreIDIsLeftAloneWhenNoStoreIDIsMarked", func(t *testing.T) {
		entry := chTestLog("upgrade-flagged-null-plain", ts)
		entry.HasObject = true
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
		ver := chRowVer(t, store, entry.ID)
		_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts}})
		require.NoError(t, err)
		row, err := store.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject)
		assert.Nil(t, row.ObjectStoreID, "a mark without a store id leaves the column unset")
		assert.Equal(t, ver, chRowVer(t, store, entry.ID), "an already-flagged row is not rewritten")
	})

	t.Run("UnflaggedRowKeepsItsStoreIDWhenNoStoreIDIsMarked", func(t *testing.T) {
		entry := chTestLog("upgrade-unflagged-eu", ts)
		eu := "eu"
		entry.ObjectStoreID = &eu
		require.NoError(t, store.CreateIfNotExists(ctx, entry))
		_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: entry.ID, Timestamp: ts}})
		require.NoError(t, err)
		row, err := store.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject)
		require.NotNil(t, row.ObjectStoreID, "a mark without a store id keeps the row's store id")
		assert.Equal(t, "eu", *row.ObjectStoreID)
	})
}

// TestClickHouseMarkHasObjectFlagsEveryOffloadedTable: a mark on mcp_tool_logs
// and on relay_logs flags its row and records the store id, and leaves an
// unmarked row of the same table as it was.
func TestClickHouseMarkHasObjectFlagsEveryOffloadedTable(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-3 * time.Hour).Truncate(time.Millisecond)

	t.Run("MCPToolLogs", func(t *testing.T) {
		require.NoError(t, store.CreateMCPToolLog(ctx, chTestMCPToolLog("mark-mcp", ts)))
		require.NoError(t, store.CreateMCPToolLog(ctx, chTestMCPToolLog("mark-mcp-other", ts)))
		_, err := store.MarkHasObject(ctx, "mcp_tool_logs", []HasObjectMark{{ID: "mark-mcp", Timestamp: ts, StoreID: "eu"}})
		require.NoError(t, err)
		row, err := store.FindMCPToolLog(ctx, "mark-mcp")
		require.NoError(t, err)
		assert.True(t, row.HasObject)
		require.NotNil(t, row.ObjectStoreID)
		assert.Equal(t, "eu", *row.ObjectStoreID)
		other, err := store.FindMCPToolLog(ctx, "mark-mcp-other")
		require.NoError(t, err)
		assert.False(t, other.HasObject, "an unmarked row stays unflagged")
	})

	t.Run("RelayLogs", func(t *testing.T) {
		// relay_logs is not truncated by the suite setup, so the ids are unique per run.
		id := fmt.Sprintf("mark-relay-%d", time.Now().UnixNano())
		otherID := id + "-other"
		// Registered before the insert, so the rows go even when an assertion fails.
		t.Cleanup(func() {
			_ = store.db.Exec("DELETE FROM relay_logs WHERE id IN (?, ?)", id, otherID).Error
		})
		_, err := store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{
			{ID: id, RequestID: id, Timestamp: ts, RelayName: "docs", Status: RelayLogStatusSuccess},
			{ID: otherID, RequestID: otherID, Timestamp: ts, RelayName: "docs", Status: RelayLogStatusSuccess},
		})
		require.NoError(t, err)
		_, err = store.MarkHasObject(ctx, "relay_logs", []HasObjectMark{{ID: id, Timestamp: ts, StoreID: "eu"}})
		require.NoError(t, err)
		row, err := store.FindRelayLog(ctx, id)
		require.NoError(t, err)
		assert.True(t, row.HasObject)
		require.NotNil(t, row.ObjectStoreID)
		assert.Equal(t, "eu", *row.ObjectStoreID)
		other, err := store.FindRelayLog(ctx, otherID)
		require.NoError(t, err)
		assert.False(t, other.HasObject, "an unmarked row stays unflagged")
	})
}

// TestClickHouseUpdateAfterMarkKeepsHasObject: a read-modify-write update of a
// row after its has_object mark keeps the flag and the store id, so a later
// status or cost write does not hide the offloaded payload.
func TestClickHouseUpdateAfterMarkKeepsHasObject(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	ts := time.Now().Add(-2 * time.Hour).Truncate(time.Millisecond)
	require.NoError(t, store.CreateIfNotExists(ctx, chTestLog("mark-then-update", ts)))
	_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "mark-then-update", Timestamp: ts, StoreID: "eu"}})
	require.NoError(t, err)

	require.NoError(t, store.Update(ctx, "mark-then-update", map[string]any{"status": "success"}))
	row, err := store.FindByID(ctx, "mark-then-update")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
	assert.True(t, row.HasObject, "the update keeps the flag the mark set")
	require.NotNil(t, row.ObjectStoreID)
	assert.Equal(t, "eu", *row.ObjectStoreID)
	assert.Equal(t, int64(1), chCountRows(t, store.db, "logs", "mark-then-update"))
}

// chMentioning keeps the logged statements whose text contains marker.
func chMentioning(qs []chLoggedQuery, marker string) []chLoggedQuery {
	var out []chLoggedQuery
	for _, q := range qs {
		if strings.Contains(q.Query, marker) {
			out = append(out, q)
		}
	}
	return out
}

// chFullQueryLogContext returns ctx with the query log keeping statements of
// any length, so a test can measure what the store really sent.
func chFullQueryLogContext(ctx context.Context) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"log_queries_cut_to_length": 4 << 20}))
}

// TestClickHouseMarkStatementBoundIsEnforced pins the 256 KiB statement limit
// on the SQL the server receives: with keys and a store id full of characters
// the driver escapes, every statement renders within chMarkStatementMaxBytes
// and within the bound counted for it, rows whose key holds such characters
// are still matched, and a mark too large for a statement on its own is not
// sent and is returned as skipped.
func TestClickHouseMarkStatementBoundIsEnforced(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := chFullQueryLogContext(context.Background())
	ts := time.Now().Add(-2 * time.Hour).Truncate(time.Millisecond)
	storeID := `eu'\region`
	run := strconv.FormatInt(time.Now().UnixNano(), 36)

	escapedKey := func(i int) string {
		return fmt.Sprintf("agent-logs/%s/%d-", run, i) + strings.Repeat(`'\`, 100)
	}
	seededID := "bound-seeded-" + run
	chSeedAgentLog(t, store, seededID, ts, escapedKey(-1))
	marks := []HasObjectMark{{ID: seededID, Timestamp: ts, Key: escapedKey(-1), StoreID: storeID}}
	bound := chMarkHeaderBytes("agent_logs", storeID) + chMarkTupleBytes(seededID, escapedKey(-1), true)
	for i := range 1500 {
		id := fmt.Sprintf("bound-%s-%04d", run, i)
		marks = append(marks, HasObjectMark{ID: id, Timestamp: ts.Add(time.Duration(i) * time.Millisecond), Key: escapedKey(i), StoreID: storeID})
		bound += chMarkTupleBytes(id, escapedKey(i), true)
	}
	huge := HasObjectMark{ID: "bound-huge-" + run, Timestamp: ts, Key: strings.Repeat("k", chMarkStatementMaxBytes), StoreID: storeID}
	marks = append(marks, huge)

	var result HasObjectMarkResult
	stmts := chStatementsDuring(t, store, func() {
		var err error
		result, err = store.MarkHasObject(ctx, "agent_logs", marks)
		require.NoError(t, err)
	})
	// Every ALTER naming this run is checked: the seeded row's, the batch's
	// and any the oversized mark would have been sent in.
	alters := chMentioning(chQueriesOfKind(stmts, "Alter"), run)
	require.GreaterOrEqual(t, len(alters), 2, "1,501 escaped marks need more than one statement")
	total := 0
	for _, a := range alters {
		assert.LessOrEqual(t, len(a.Query), chMarkStatementMaxBytes, "a statement renders within the limit")
		assert.Greater(t, len(a.Query), chMarkStatementMaxBytes/2, "statements are filled toward the limit, not split early")
		assert.NotContains(t, a.Query, huge.ID, "the oversized mark is never sent")
		total += len(a.Query)
	}
	assert.LessOrEqual(t, total, bound, "the statements together stay within the bound counted for their marks")
	assert.Equal(t, 1, result.Skipped, "the oversized mark is returned as skipped")

	row, err := store.FindAgentLog(context.Background(), seededID)
	require.NoError(t, err)
	assert.True(t, row.HasObject, "a key with escaped characters still matches its row")
	require.NotNil(t, row.ObjectStoreID)
	assert.Equal(t, storeID, *row.ObjectStoreID)
}

// TestClickHouseMarkHasObjectSubMillisecondTimestamps pins that marks whose
// timestamp carries digits below the millisecond still match the row stored
// at that timestamp, through MarkHasObject directly and through the hybrid's
// upload and mark path.
func TestClickHouseMarkHasObjectSubMillisecondTimestamps(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	base := time.Now().Add(-90 * time.Minute).Truncate(time.Millisecond)
	offsets := []time.Duration{600 * time.Microsecond, 999_999 * time.Nanosecond}

	t.Run("Direct", func(t *testing.T) {
		for i, off := range offsets {
			id := fmt.Sprintf("submilli-direct-%d-%d", i, base.UnixNano())
			ts := base.Add(time.Duration(i) * time.Second).Add(off)
			require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, ts)))
			_, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: id, Timestamp: ts}})
			require.NoError(t, err)
			row, err := store.FindByID(ctx, id)
			require.NoError(t, err)
			assert.True(t, row.HasObject, "a mark at %s matches its row", ts.Format(time.RFC3339Nano))
		}
	})

	t.Run("Hybrid", func(t *testing.T) {
		hybrid := newPassDrivenHybrid(t, store, objectstore.NewInMemoryObjectStore())
		t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
		input := "sub-millisecond"
		ids := make([]string, 0, len(offsets))
		for i, off := range offsets {
			id := fmt.Sprintf("submilli-hybrid-%d-%d", i, base.UnixNano())
			e := chTestLog(id, base.Add(time.Duration(i+5)*time.Second).Add(off))
			e.InputHistoryParsed = []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}}
			require.NoError(t, hybrid.Create(ctx, e))
			ids = append(ids, id)
		}
		require.Eventually(t, func() bool { return hybrid.pendingMarks() == len(ids) }, 10*time.Second, 5*time.Millisecond, "both uploads hand their mark to the worker")
		hybrid.markPass(ctx)
		for _, id := range ids {
			row, err := store.FindByID(ctx, id)
			require.NoError(t, err)
			assert.True(t, row.HasObject, "%s ends flagged", id)
		}
		assert.Zero(t, hybrid.DroppedUploads())
	})
}

// chDeadlineDriver is a database/sql driver whose ExecContext records the
// deadline of each context it gets, counts the statements, and blocks until
// that context ends.
type chDeadlineDriver struct {
	mu        sync.Mutex
	deadlines []time.Time
}

// Connect returns a connection of this driver.
func (d *chDeadlineDriver) Connect(context.Context) (driver.Conn, error) {
	return &chDeadlineConn{d: d}, nil
}

// Driver returns d.
func (d *chDeadlineDriver) Driver() driver.Driver { return d }

// Open returns a connection of this driver.
func (d *chDeadlineDriver) Open(string) (driver.Conn, error) { return &chDeadlineConn{d: d}, nil }

// seen returns the deadlines recorded so far.
func (d *chDeadlineDriver) seen() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.deadlines...)
}

// chDeadlineConn is a chDeadlineDriver connection.
type chDeadlineConn struct{ d *chDeadlineDriver }

// Prepare is not supported.
func (c *chDeadlineConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}

// Close does nothing.
func (c *chDeadlineConn) Close() error { return nil }

// Begin is not supported.
func (c *chDeadlineConn) Begin() (driver.Tx, error) { return nil, errors.New("not supported") }

// CheckNamedValue accepts every value.
func (c *chDeadlineConn) CheckNamedValue(*driver.NamedValue) error { return nil }

// ExecContext records ctx's deadline and waits for ctx to end.
func (c *chDeadlineConn) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	deadline, _ := ctx.Deadline()
	c.d.mu.Lock()
	c.d.deadlines = append(c.d.deadlines, deadline)
	c.d.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

// chExpiringContext is a context whose deadline passes when expire is called:
// Done closes and Err reports context.DeadlineExceeded, as at a real deadline.
type chExpiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

// newChExpiringContext returns a context that has not expired yet.
func newChExpiringContext() *chExpiringContext {
	return &chExpiringContext{Context: context.Background(), done: make(chan struct{})}
}

// Deadline reports a deadline an hour away, so callers treat the context as bounded.
func (c *chExpiringContext) Deadline() (time.Time, bool) { return time.Now().Add(time.Hour), true }

// Done closes once expire was called.
func (c *chExpiringContext) Done() <-chan struct{} { return c.done }

// Err reports context.DeadlineExceeded once expire was called.
func (c *chExpiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// expire makes the deadline pass.
func (c *chExpiringContext) expire() { c.once.Do(func() { close(c.done) }) }

// TestClickHouseMarkHasObjectBoundsItsOwnTime pins that MarkHasObject gives
// its statements at most chMarkTimeout even when the caller allows much more,
// and sends no further statement once its time is up.
func TestClickHouseMarkHasObjectBoundsItsOwnTime(t *testing.T) {
	open := func(t *testing.T) (*ClickHouseLogStore, *chDeadlineDriver) {
		fake := &chDeadlineDriver{}
		sqlDB := sql.OpenDB(fake)
		t.Cleanup(func() { _ = sqlDB.Close() })
		db, err := gorm.Open(clickhousedriver.New(clickhousedriver.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{Logger: gormlogger.Discard})
		require.NoError(t, err)
		return &ClickHouseLogStore{RDBLogStore: &RDBLogStore{db: db, logger: testLogger{}}}, fake
	}
	ts := time.Now().Truncate(time.Millisecond)

	t.Run("LongerCallerDeadline", func(t *testing.T) {
		store, fake := open(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		go func() { _, _ = store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "own-time", Timestamp: ts}}) }()
		require.Eventually(t, func() bool { return len(fake.seen()) == 1 }, 5*time.Second, time.Millisecond)
		left := time.Until(fake.seen()[0])
		assert.LessOrEqual(t, left, chMarkTimeout, "the statement gets at most chMarkTimeout, not the caller's 10 minutes")
		assert.Greater(t, left, chMarkTimeout-5*time.Second)
	})

	// markWhileCancelled runs MarkHasObject and cancels its context once the
	// first statement is inside ExecContext, so a slow runner cannot end the
	// call before anything is sent.
	markWhileCancelled := func(t *testing.T, store *ClickHouseLogStore, fake *chDeadlineDriver, marks []HasObjectMark) (HasObjectMarkResult, error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type outcome struct {
			result HasObjectMarkResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := store.MarkHasObject(ctx, "logs", marks)
			done <- outcome{result, err}
		}()
		require.Eventually(t, func() bool { return len(fake.seen()) == 1 }, 5*time.Second, time.Millisecond, "the first statement starts")
		cancel()
		select {
		case o := <-done:
			return o.result, o.err
		case <-time.After(5 * time.Second):
			t.Fatal("MarkHasObject did not return after its context ended")
			return HasObjectMarkResult{}, nil
		}
	}

	t.Run("NoStatementAfterTheCallEnds", func(t *testing.T) {
		store, fake := open(t)
		_, err := markWhileCancelled(t, store, fake, []HasObjectMark{{ID: "a", Timestamp: ts, StoreID: "eu"}, {ID: "b", Timestamp: ts, StoreID: "us"}})
		require.ErrorIs(t, err, context.Canceled)
		assert.Len(t, fake.seen(), 1, "the second store id's statement is not sent once the call's context ended")
	})

	t.Run("PreCancelledCallReturnsTheContextError", func(t *testing.T) {
		store, fake := open(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: "no-ts"}, {ID: "no-ts-2"}})
		require.ErrorIs(t, err, context.Canceled, "a cancelled call with only invalid marks still reports the cancellation")
		assert.Zero(t, result.Skipped, "nothing is prepared")
		assert.Empty(t, fake.seen())
	})

	t.Run("ExpiryDuringAFullStatementStopsAtOnce", func(t *testing.T) {
		store, fake := open(t)
		marks := make([]HasObjectMark, 0, chMarkStatementCap+1)
		for i := range chMarkStatementCap + 1 {
			marks = append(marks, HasObjectMark{ID: fmt.Sprintf("full-%d", i), Timestamp: ts})
		}
		// The deadline passes only once the first statement is inside the
		// driver, so a slow runner cannot expire the call before it sends.
		ctx := newChExpiringContext()
		done := make(chan error, 1)
		go func() {
			_, err := store.MarkHasObject(ctx, "logs", marks)
			done <- err
		}()
		require.Eventually(t, func() bool { return len(fake.seen()) == 1 }, 5*time.Second, time.Millisecond, "the first statement starts")
		ctx.expire()
		var err error
		select {
		case err = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("MarkHasObject did not return after its deadline passed")
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, strings.Count(err.Error(), "deadline exceeded"), "the context error is returned once: %v", err)
		assert.Len(t, fake.seen(), 1, "only the full statement was sent")
	})

	t.Run("CancelledPartwayStopsPreparing", func(t *testing.T) {
		store, fake := open(t)
		result, err := markWhileCancelled(t, store, fake, []HasObjectMark{
			{ID: "eu-invalid", StoreID: "eu"},
			{ID: "eu-a", Timestamp: ts, StoreID: "eu"},
			{ID: "us-invalid", StoreID: "us"},
			{ID: "us-a", Timestamp: ts, StoreID: "us"},
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, strings.Count(err.Error(), "context canceled"), "the context error is returned once: %v", err)
		assert.Equal(t, 1, result.Skipped, "the partial result covers what was prepared before the cancellation, not the second store id's marks")
		assert.Len(t, fake.seen(), 1)
	})
}

// TestClickHouseMarkStatementSplitsAndBounds pins the configured statement
// limits on the SQL the server receives: the 4,096-mark count cap splits a
// batch of short ids, the byte bound limits a batch of UUIDs, and the
// timestamp range carries the lowest and highest millisecond of unsorted marks.
func TestClickHouseMarkStatementSplitsAndBounds(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := chFullQueryLogContext(context.Background())
	ts := time.Now().Add(-100 * time.Minute).Truncate(time.Millisecond)
	run := strconv.FormatInt(time.Now().UnixNano(), 36)
	tuples := regexp.MustCompile(`\(-?\d+, '`)
	require.Equal(t, 4096, chMarkStatementCap)
	require.Equal(t, chMarkStatementCap, markStatementCap, "the worker and the store share the count cap")

	t.Run("CountCapSplitsShortIDs", func(t *testing.T) {
		marks := make([]HasObjectMark, 0, chMarkStatementCap+1)
		for i := range chMarkStatementCap + 1 {
			marks = append(marks, HasObjectMark{ID: fmt.Sprintf("c%s%d", run, i), Timestamp: ts})
		}
		stmts := chStatementsDuring(t, store, func() {
			_, err := store.MarkHasObject(ctx, "logs", marks)
			require.NoError(t, err)
		})
		alters := chMentioning(chQueriesOfKind(stmts, "Alter"), "c"+run)
		require.Len(t, alters, 2, "4,097 short marks make two statements")
		assert.Equal(t, chMarkStatementCap, len(tuples.FindAllString(alters[0].Query, -1)), "the first statement holds exactly the count cap")
		assert.Equal(t, 1, len(tuples.FindAllString(alters[1].Query, -1)))
	})

	t.Run("ByteBoundLimitsUUIDs", func(t *testing.T) {
		// Every id ends with the same 12-digit run identifier, so both
		// statements of this batch can be found by it.
		uuidRun := fmt.Sprintf("%012d", time.Now().UnixNano()%1_000_000_000_000)
		marks := make([]HasObjectMark, 0, 4000)
		for i := range 4000 {
			marks = append(marks, HasObjectMark{ID: fmt.Sprintf("%08d-0000-4000-8000-%s", i, uuidRun), Timestamp: ts, StoreID: "eu"})
		}
		require.Len(t, marks[0].ID, 36)
		stmts := chStatementsDuring(t, store, func() {
			_, err := store.MarkHasObject(ctx, "logs", marks)
			require.NoError(t, err)
		})
		alters := chMentioning(chQueriesOfKind(stmts, "Alter"), uuidRun)
		require.Len(t, alters, 2, "4,000 UUID marks make two statements")
		assert.Equal(t, 3850, len(tuples.FindAllString(alters[0].Query, -1)), "the byte bound fits 3,850 UUID marks with store id eu in one logs statement")
		assert.Equal(t, 150, len(tuples.FindAllString(alters[1].Query, -1)), "the rest go in the second statement")
	})

	t.Run("RangeCarriesTheEndpointsOfUnsortedMarks", func(t *testing.T) {
		offsets := []time.Duration{5, 1, 9, 3}
		marks := make([]HasObjectMark, 0, len(offsets))
		for i, off := range offsets {
			marks = append(marks, HasObjectMark{ID: fmt.Sprintf("range-%s-%d", run, i), Timestamp: ts.Add(off * time.Millisecond)})
		}
		stmts := chStatementsDuring(t, store, func() {
			_, err := store.MarkHasObject(ctx, "logs", marks)
			require.NoError(t, err)
		})
		alters := chMentioning(chQueriesOfKind(stmts, "Alter"), "range-"+run)
		require.Len(t, alters, 1)
		lo, hi := ts.Add(time.Millisecond).UnixMilli(), ts.Add(9*time.Millisecond).UnixMilli()
		assert.Contains(t, alters[0].Query, fmt.Sprintf("timestamp >= fromUnixTimestamp64Milli(%d) AND timestamp <= fromUnixTimestamp64Milli(%d)", lo, hi))
	})
}

// chLevelRecordingLogger records every warning and error with its level.
type chLevelRecordingLogger struct {
	hybridTestLogger
	mu    sync.Mutex
	lines []string
}

// Warn records the line as a warning.
func (l *chLevelRecordingLogger) Warn(msg string, args ...any) {
	l.record("WARN " + fmt.Sprintf(msg, args...))
}

// Error records the line as an error.
func (l *chLevelRecordingLogger) Error(msg string, args ...any) {
	l.record("ERROR " + fmt.Sprintf(msg, args...))
}

// record appends one line.
func (l *chLevelRecordingLogger) record(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

// snapshot returns the recorded lines.
func (l *chLevelRecordingLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// TestClickHouseMarkAccessDeniedLogsOneError pins the handling of a ClickHouse
// user without the ALTER grant: a refused has_object statement is logged once,
// as an error naming the table, the count, the code and the grant needed, and
// the hybrid adds no warning of its own for the same statement.
func TestClickHouseMarkAccessDeniedLogsOneError(t *testing.T) {
	store := trySetupClickHouseStore(t)
	user := "bifrost_test_no_alter_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := store.db.Exec("CREATE USER " + user + " IDENTIFIED WITH plaintext_password BY 'pw'").Error; err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("the ClickHouse test user cannot create users (CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT in tests/docker-compose.yml): %v", err)
		}
		t.Skipf("the ClickHouse test user cannot create users; recreate the compose service: %v", err)
	}
	t.Cleanup(func() { _ = store.db.Exec("DROP USER IF EXISTS " + user).Error })
	// The grant names only the table the marks reach, in the current database,
	// so no database name is quoted into the statement.
	require.NoError(t, store.db.Exec("GRANT SELECT, INSERT ON logs TO "+user).Error)

	logger := &chLevelRecordingLogger{}
	denied := openSecondClickHouseStore(t, store, user, "pw", logger)
	opts := defaultMarkWorkerOptions()
	opts.tick = make(chan time.Time)
	hybrid := newHybridLogStoreWithMarkOptions(denied, objectstore.NewInMemoryObjectStore(), "test", logger, opts)
	t.Cleanup(func() { _ = hybrid.Close(context.Background()) })
	ts := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindLog, logID: "denied-1", timestamp: ts, key: "k1"}))
	require.True(t, hybrid.enqueueMark(hasObjectMark{kind: uploadKindLog, logID: "denied-2", timestamp: ts, key: "k2"}))
	hybrid.markPass(context.Background())

	lines := logger.snapshot()
	require.Len(t, lines, 1, "one line for the refused statement: %v", lines)
	assert.True(t, strings.HasPrefix(lines[0], "ERROR "), lines[0])
	for _, want := range []string{"logs", "497", "2 has_object marks", "grant ALTER UPDATE"} {
		assert.Contains(t, lines[0], want)
	}
	assert.Equal(t, int64(2), hybrid.DroppedUploads(), "the refused marks are counted")
}

// TestChMarkMonth pins when a has_object statement may name one month: both
// its lowest timestamp minus 14 hours and its highest plus 14 hours fall in
// the same UTC month.
func TestChMarkMonth(t *testing.T) {
	ms := func(s string) int64 {
		ts, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return ts.UnixMilli()
	}
	assert.Equal(t, 202612, chMarkMonth(ms("2026-12-10T00:00:00Z"), ms("2026-12-20T00:00:00Z")))
	assert.Equal(t, 202612, chMarkMonth(ms("2026-12-01T14:00:00Z"), ms("2026-12-31T09:59:59Z")), "exactly 14h inside both ends")
	assert.Zero(t, chMarkMonth(ms("2026-12-01T13:59:59Z"), ms("2026-12-10T00:00:00Z")), "within 14h after the month starts")
	assert.Zero(t, chMarkMonth(ms("2026-12-10T00:00:00Z"), ms("2026-12-31T10:00:00Z")), "within 14h before the month ends")
	assert.Zero(t, chMarkMonth(ms("2026-11-20T00:00:00Z"), ms("2026-12-10T00:00:00Z")), "two months")
	assert.Zero(t, chMarkMonth(ms("2025-12-20T00:00:00Z"), ms("2026-12-20T00:00:00Z")), "the same month of another year")
}

// openClickHouseStoreOnDatabase opens a ClickHouse log store on database of
// the test server, without migrations, reading its partition keys as startup
// does, closed with the test.
func openClickHouseStoreOnDatabase(t *testing.T, database string) *ClickHouseLogStore {
	t.Helper()
	cfg := clickhouseTestConfig()
	cfg.Database = schemas.NewSecretVar(database)
	dsn, err := buildClickHouseDSN(cfg)
	require.NoError(t, err)
	db, err := gorm.Open(clickhousedriver.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	monthly, err := chMonthlyMarkTables(context.Background(), db)
	require.NoError(t, err)
	return &ClickHouseLogStore{RDBLogStore: &RDBLogStore{db: db, logger: testLogger{}}, markMonthly: monthly}
}

// TestClickHouseMarkHasObjectPartitionScope pins when a has_object statement
// names its month with IN PARTITION: for marks in one month, away from its
// edges, on a table partitioned by toYYYYMM(timestamp). Within 14 hours of a
// month boundary, across months, and on a table with another partition key it
// is sent unscoped. Rows end flagged either way, and a row with the same id in
// another partition is left as it was.
func TestClickHouseMarkHasObjectPartitionScope(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	run := strconv.FormatInt(time.Now().UnixNano(), 36)
	now := time.Now().UTC()
	// mid is the 15th, noon UTC, of the month before the current one.
	mid := time.Date(now.Year(), now.Month(), 15, 12, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	monthOf := func(ts time.Time) string { return ts.UTC().Format("200601") }
	flagged := func(t *testing.T, s *ClickHouseLogStore, id string, ts time.Time) bool {
		var rows []struct {
			HasObject bool `gorm:"column:has_object"`
		}
		require.NoError(t, s.db.Raw("SELECT has_object FROM logs FINAL WHERE id = ? AND toUnixTimestamp64Milli(timestamp) = ?", id, ts.UnixMilli()).Scan(&rows).Error)
		require.Len(t, rows, 1, "row %s at %s", id, ts)
		return rows[0].HasObject
	}
	mark := func(t *testing.T, s *ClickHouseLogStore, marks []HasObjectMark) chLoggedQuery {
		stmts := chStatementsDuring(t, s, func() {
			_, err := s.MarkHasObject(ctx, "logs", marks)
			require.NoError(t, err)
		})
		alters := chMentioning(chQueriesOfKind(stmts, "Alter"), marks[0].ID)
		require.Len(t, alters, 1, "%v", chSummarize(stmts))
		return alters[0]
	}

	t.Run("SameMonthIsScoped", func(t *testing.T) {
		a, b := "scope-a-"+run, "scope-b-"+run
		sibling := mid.AddDate(0, -1, 0)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(a, mid)))
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(b, mid.Add(time.Hour))))
		// The same id in the month before: CreateIfNotExists skips an id it holds.
		require.NoError(t, store.db.WithContext(ctx).Omit("inc_number").Create(chTestLog(a, sibling)).Error)
		var siblingVer string
		require.NoError(t, store.db.Raw("SELECT toString(ver) FROM logs FINAL WHERE id = ? AND toUnixTimestamp64Milli(timestamp) = ?", a, sibling.UnixMilli()).Scan(&siblingVer).Error)

		alter := mark(t, store, []HasObjectMark{{ID: a, Timestamp: mid, StoreID: "eu"}, {ID: b, Timestamp: mid.Add(time.Hour), StoreID: "eu"}})
		assert.Contains(t, alter.Query, "IN PARTITION "+monthOf(mid)+" WHERE", "a same-month batch names its month")
		assert.True(t, flagged(t, store, a, mid))
		assert.True(t, flagged(t, store, b, mid.Add(time.Hour)))
		assert.False(t, flagged(t, store, a, sibling), "the same id in another partition is left alone")
		var ver string
		require.NoError(t, store.db.Raw("SELECT toString(ver) FROM logs FINAL WHERE id = ? AND toUnixTimestamp64Milli(timestamp) = ?", a, sibling.UnixMilli()).Scan(&ver).Error)
		assert.Equal(t, siblingVer, ver)
	})

	t.Run("NearMonthBoundaryIsUnscoped", func(t *testing.T) {
		id := "scope-edge-" + run
		edge := time.Date(mid.Year(), mid.Month(), 1, 5, 0, 0, 0, time.UTC)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, edge)))
		alter := mark(t, store, []HasObjectMark{{ID: id, Timestamp: edge}})
		assert.NotContains(t, alter.Query, "IN PARTITION", "within 14h of a month boundary the month depends on the server's zone")
		assert.True(t, flagged(t, store, id, edge))
	})

	t.Run("MultiMonthIsUnscoped", func(t *testing.T) {
		a, b := "scope-m1-"+run, "scope-m2-"+run
		earlier := mid.AddDate(0, -1, 0)
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(a, mid)))
		require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(b, earlier)))
		alter := mark(t, store, []HasObjectMark{{ID: a, Timestamp: mid}, {ID: b, Timestamp: earlier}})
		assert.NotContains(t, alter.Query, "IN PARTITION")
		assert.True(t, flagged(t, store, a, mid))
		assert.True(t, flagged(t, store, b, earlier))
	})

	t.Run("OtherPartitionKeyIsUnscoped", func(t *testing.T) {
		database := "bifrost_test_partkey_" + run
		require.NoError(t, store.db.Exec("CREATE DATABASE "+database).Error)
		t.Cleanup(func() { _ = store.db.Exec("DROP DATABASE IF EXISTS " + database + " SYNC").Error })
		source := "`" + chEscapeIdentifier(clickhouseTestConfig().Database.GetValue()) + "`" // quoted: the configured name may hold a hyphen
		require.NoError(t, store.db.Exec("CREATE TABLE "+database+".logs AS "+source+
			".logs ENGINE = ReplacingMergeTree(ver) PARTITION BY toYYYYMMDD(timestamp) ORDER BY (timestamp, id)").Error)
		daily := openClickHouseStoreOnDatabase(t, database)
		id := "scope-daily-" + run
		require.NoError(t, daily.CreateIfNotExists(ctx, chTestLog(id, mid)))
		alter := mark(t, daily, []HasObjectMark{{ID: id, Timestamp: mid}})
		assert.NotContains(t, alter.Query, "IN PARTITION", "a table partitioned another way keeps the unscoped statement")
		assert.True(t, flagged(t, daily, id, mid))
	})
}

// TestClickHouseMarkHasObjectScopedOnEveryTable: a same-month has_object
// statement on each offloaded table names its month with IN PARTITION, with
// and without a store id, flags the marked row (matching agent_logs rows by
// their payload key too), records the store id, and leaves an unmarked row of
// the same month as it was. Marks for a month that holds no partition succeed
// and change nothing.
func TestClickHouseMarkHasObjectScopedOnEveryTable(t *testing.T) {
	store := trySetupClickHouseStore(t)
	ctx := context.Background()
	run := strconv.FormatInt(time.Now().UnixNano(), 36)
	now := time.Now().UTC()
	mid := time.Date(now.Year(), now.Month(), 15, 12, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	month := mid.Format("200601")

	type state struct {
		HasObject bool   `gorm:"column:has_object"`
		StoreID   string `gorm:"column:store_id"`
	}
	read := func(t *testing.T, table, id string) state {
		var rows []state
		require.NoError(t, store.db.Raw("SELECT has_object, ifNull(object_store_id, '') AS store_id FROM `"+table+"` FINAL WHERE id = ?", id).Scan(&rows).Error)
		require.Len(t, rows, 1, "row %s in %s", id, table)
		return rows[0]
	}
	seed := map[string]func(t *testing.T, id string){
		"logs": func(t *testing.T, id string) {
			require.NoError(t, store.CreateIfNotExists(ctx, chTestLog(id, mid)))
		},
		"mcp_tool_logs": func(t *testing.T, id string) {
			require.NoError(t, store.CreateMCPToolLog(ctx, chTestMCPToolLog(id, mid)))
		},
		"agent_logs": func(t *testing.T, id string) {
			chSeedAgentLog(t, store, id, mid, "agent/"+id)
		},
		"relay_logs": func(t *testing.T, id string) {
			// created_at is set to now: relay_logs keeps rows for 5 days after
			// created_at, and the mutation that flags a row applies that TTL.
			_, err := store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{
				{ID: id, RequestID: id, Timestamp: mid, CreatedAt: time.Now(), RelayName: "docs", Status: RelayLogStatusSuccess},
			})
			require.NoError(t, err)
		},
	}

	for _, table := range []string{"logs", "mcp_tool_logs", "agent_logs", "relay_logs"} {
		for _, storeID := range []string{"eu", ""} {
			name := table + "/WithStoreID"
			if storeID == "" {
				name = table + "/WithoutStoreID"
			}
			t.Run(name, func(t *testing.T) {
				id := "scoped-" + strings.ReplaceAll(table, "_", "") + "-" + storeID + "-" + run
				other := id + "-other"
				seed[table](t, id)
				seed[table](t, other)
				mark := HasObjectMark{ID: id, Timestamp: mid, StoreID: storeID}
				if table == "agent_logs" {
					mark.Key = "agent/" + id
				}
				stmts := chStatementsDuring(t, store, func() {
					result, err := store.MarkHasObject(ctx, table, []HasObjectMark{mark})
					require.NoError(t, err)
					assert.Zero(t, result.Skipped)
				})
				alters := chMentioning(chQueriesOfKind(stmts, "Alter"), id)
				require.Len(t, alters, 1, "%v", chSummarize(stmts))
				assert.Contains(t, alters[0].Query, "IN PARTITION "+month+" WHERE", "a same-month statement names its month")
				got := read(t, table, id)
				assert.True(t, got.HasObject, "the marked row is flagged")
				assert.Equal(t, storeID, got.StoreID)
				assert.False(t, read(t, table, other).HasObject, "an unmarked row of the same month stays unflagged")
			})
		}
	}

	t.Run("MonthWithoutAPartitionSucceeds", func(t *testing.T) {
		empty := time.Date(2001, time.March, 15, 12, 0, 0, 0, time.UTC)
		id := "scoped-absent-" + run
		stmts := chStatementsDuring(t, store, func() {
			result, err := store.MarkHasObject(ctx, "logs", []HasObjectMark{{ID: id, Timestamp: empty, StoreID: "eu"}})
			require.NoError(t, err, "a month with no partition is not an error")
			assert.Zero(t, result.Skipped)
		})
		alters := chMentioning(chQueriesOfKind(stmts, "Alter"), id)
		require.Len(t, alters, 1, "%v", chSummarize(stmts))
		assert.Contains(t, alters[0].Query, "IN PARTITION 200103 WHERE")
		assert.Zero(t, chCountRows(t, store.db, "logs", id), "nothing is written for a row that does not exist")
	})
}

// TestClickHouseHybridDefaultsMissingTimestamps pins that agent and relay logs
// written through the hybrid without a timestamp are flagged once uploaded:
// the hybrid gives the entry its timestamp before it copies it, builds the
// object key and queues the mark, so the mark matches the stored row exactly
// and the row hydrates from its object. A supplied timestamp is kept.
func TestClickHouseHybridDefaultsMissingTimestamps(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	hybrid := newPassDrivenHybrid(t, ch, objectstore.NewInMemoryObjectStore())
	ctx := context.Background()
	run := strconv.FormatInt(time.Now().UnixNano(), 36)

	agentBody := `{"message":"agent payload ` + strings.Repeat("a", 300) + `"}`
	agent := &AgentLog{
		ID: "default-ts-agent-" + run, RecordKind: "request", Operation: "SendMessage", Status: "success",
		AgentName: "fixture", RequestID: "req-default-ts-" + run, RequestBody: &agentBody,
	}
	_, err := hybrid.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{agent})
	require.NoError(t, err)
	relay := relayLogWithBodies("default-ts-relay-"+run, time.Time{}, `{"query":"`+strings.Repeat("q", 2000)+`"}`, `{"results":"ok"}`)
	relay.CreatedAt = time.Now().UTC() // relay_logs expires rows by created_at
	_, err = hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{relay})
	require.NoError(t, err)
	supplied := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	kept := relayLogWithBodies("supplied-ts-relay-"+run, supplied, `{"query":"`+strings.Repeat("s", 2000)+`"}`, `{"results":"ok"}`)
	kept.CreatedAt = time.Now().UTC()
	_, err = hybrid.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{kept})
	require.NoError(t, err)
	assert.False(t, agent.Timestamp.IsZero(), "the hybrid gives a missing timestamp a value")
	assert.False(t, relay.Timestamp.IsZero())
	assert.True(t, supplied.Equal(kept.Timestamp), "a supplied timestamp is kept")

	require.Eventually(t, func() bool { return hybrid.pendingMarks() == 3 }, 10*time.Second, 5*time.Millisecond, "every upload hands its mark to the worker")
	hybrid.markPass(ctx)

	agentRow, err := ch.FindAgentLog(ctx, agent.ID)
	require.NoError(t, err)
	assert.True(t, agentRow.HasObject, "the agent row written without a timestamp ends flagged")
	foundAgent, err := hybrid.FindAgentLog(ctx, agent.ID)
	require.NoError(t, err)
	require.NotNil(t, foundAgent.RequestBody)
	assert.Equal(t, agentBody, *foundAgent.RequestBody, "and hydrates from its object")

	for _, r := range []*RelayLog{relay, kept} {
		row, err := ch.FindRelayLog(ctx, r.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject, "relay row %s ends flagged", r.ID)
		found, err := hybrid.FindRelayLog(ctx, r.ID)
		require.NoError(t, err)
		require.NotNil(t, found.RequestBody)
		assert.Equal(t, *r.RequestBody, *found.RequestBody, "relay row %s hydrates from its object", r.ID)
	}
}

// TestClickHouseHybridDefaultsMissingTimestampsOnEveryCreatePath pins the same
// for the LLM and MCP create paths: each gives an entry without a timestamp a
// value, and the row it writes ends flagged after a mark pass and hydrates
// from its object.
func TestClickHouseHybridDefaultsMissingTimestampsOnEveryCreatePath(t *testing.T) {
	ch := trySetupClickHouseStore(t)
	ctx := context.Background()
	run := strconv.FormatInt(time.Now().UnixNano(), 36)
	reply := "reply " + strings.Repeat("r", 300)
	argument := strings.Repeat("m", 300)
	llm := func(id string) *Log {
		entry := newChatLog(id, reply)
		entry.Timestamp, entry.CreatedAt = time.Time{}, time.Now().UTC()
		return entry
	}
	mcp := func(id string) *MCPToolLog {
		return &MCPToolLog{
			ID: id, RequestID: "req-" + id, ToolName: "echo", ServerLabel: "local", Status: "success", CreatedAt: time.Now().UTC(),
			ArgumentsParsed: map[string]any{"input": argument}, ResultParsed: map[string]any{"ok": true},
		}
	}
	checkLog := func(t *testing.T, hybrid *HybridLogStore, entry *Log) {
		t.Helper()
		row, err := ch.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject, "the row written without a timestamp ends flagged")
		found, err := hybrid.FindByID(ctx, entry.ID)
		require.NoError(t, err)
		require.NotNil(t, found.OutputMessageParsed)
		require.NotNil(t, found.OutputMessageParsed.Content)
		assert.Equal(t, reply, *found.OutputMessageParsed.Content.ContentStr, "and hydrates from its object")
	}
	checkMCP := func(t *testing.T, hybrid *HybridLogStore, entry *MCPToolLog) {
		t.Helper()
		row, err := ch.FindMCPToolLog(ctx, entry.ID)
		require.NoError(t, err)
		assert.True(t, row.HasObject, "the row written without a timestamp ends flagged")
		found, err := hybrid.FindMCPToolLog(ctx, entry.ID)
		require.NoError(t, err)
		args, ok := found.ArgumentsParsed.(map[string]any)
		require.True(t, ok, "and hydrates from its object: %T", found.ArgumentsParsed)
		assert.Equal(t, argument, args["input"])
	}
	cases := []struct {
		name  string
		write func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore))
	}{
		{"Create", func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore)) {
			entry := llm(id)
			require.NoError(t, hybrid.Create(ctx, entry))
			return &entry.Timestamp, func(t *testing.T, h *HybridLogStore) { checkLog(t, h, entry) }
		}},
		{"CreateIfNotExists", func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore)) {
			entry := llm(id)
			require.NoError(t, hybrid.CreateIfNotExists(ctx, entry))
			return &entry.Timestamp, func(t *testing.T, h *HybridLogStore) { checkLog(t, h, entry) }
		}},
		{"BatchCreateIfNotExists", func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore)) {
			entry := llm(id)
			require.NoError(t, hybrid.BatchCreateIfNotExists(ctx, []*Log{entry}))
			return &entry.Timestamp, func(t *testing.T, h *HybridLogStore) { checkLog(t, h, entry) }
		}},
		{"CreateMCPToolLog", func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore)) {
			entry := mcp(id)
			require.NoError(t, hybrid.CreateMCPToolLog(ctx, entry))
			return &entry.Timestamp, func(t *testing.T, h *HybridLogStore) { checkMCP(t, h, entry) }
		}},
		{"BatchCreateMCPToolLogsIfNotExists", func(t *testing.T, hybrid *HybridLogStore, id string) (*time.Time, func(*testing.T, *HybridLogStore)) {
			entry := mcp(id)
			require.NoError(t, hybrid.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{entry}))
			return &entry.Timestamp, func(t *testing.T, h *HybridLogStore) { checkMCP(t, h, entry) }
		}},
	}
	// One hybrid and one mark pass for every path: the hybrid's Close also
	// closes the store it wraps, and a table gets one statement per pass.
	hybrid := newPassDrivenHybrid(t, ch, objectstore.NewInMemoryObjectStore())
	checks := make([]func(*testing.T, *HybridLogStore), len(cases))
	for i, c := range cases {
		ts, check := c.write(t, hybrid, "default-ts-"+strings.ToLower(c.name)+"-"+run)
		assert.False(t, ts.IsZero(), "%s gives a missing timestamp a value", c.name)
		checks[i] = check
	}
	require.Eventually(t, func() bool { return hybrid.pendingMarks() == len(cases) }, 10*time.Second, 5*time.Millisecond, "every upload hands its mark to the worker")
	hybrid.markPass(ctx)
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) { checks[i](t, hybrid) })
	}
}
