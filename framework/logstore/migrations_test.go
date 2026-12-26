package logstore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestMigrationAddMCPRedactionMappingColumn verifies the MCP mapping column is additive, idempotent, and preserves existing rows.
func TestMigrationAddMCPRedactionMappingColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_tool_logs (id) VALUES (?)", "mcp-existing").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddMCPRedactionMappingColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&MCPToolLog{}, "RedactionMapping"))
	require.NoError(t, migrationAddMCPRedactionMappingColumn(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("mcp_tool_logs").Where("id = ?", "mcp-existing").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestMigrationAddMCPPluginLogsColumn verifies the MCP plugin-log column is additive, idempotent, and preserves existing rows.
func TestMigrationAddMCPPluginLogsColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_tool_logs (id) VALUES (?)", "mcp-existing").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddMCPPluginLogsColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&MCPToolLog{}, "PluginLogs"))
	require.NoError(t, migrationAddMCPPluginLogsColumn(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("mcp_tool_logs").Where("id = ?", "mcp-existing").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestMigrationAddMethodColumnToMCPToolLogs verifies the read-method column is additive, idempotent,
// and leaves existing rows (tool calls) null.
func TestMigrationAddMethodColumnToMCPToolLogs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_tool_logs (id) VALUES (?)", "mcp-existing").Error)

	ctx := context.Background()
	for range 2 {
		require.NoError(t, migrationAddMethodColumnToMCPToolLogs(ctx, db, testLogger{}))
	}
	require.True(t, db.Migrator().HasColumn(&MCPToolLog{}, "method"))
	var method *string
	require.NoError(t, db.Table("mcp_tool_logs").Select("method").Where("id = ?", "mcp-existing").Scan(&method).Error)
	assert.Nil(t, method)
}

// TestMigrationAddSessionIDColumn verifies that the session lookup
// column is additive, indexed, and preserves pre-existing request logs.
func TestMigrationAddSessionIDColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO logs (id) VALUES (?)", "existing-log").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddSessionIDColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&Log{}, "SessionID"))
	require.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_session_id"))
	require.NoError(t, migrationAddSessionIDColumn(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("logs").Where("id = ?", "existing-log").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

const parentRequestIDIndexPredicate = "WHERE parent_request_id IS NOT NULL"

func requireParentRequestIDIndexPredicate(t *testing.T, db *gorm.DB) {
	t.Helper()
	var ddl string
	require.NoError(t, db.Raw("SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?", "idx_logs_parent_request_id").Scan(&ddl).Error)
	require.Contains(t, ddl, parentRequestIDIndexPredicate, "HasIndex checks only the name, so the partial predicate is read from sqlite_master")
}

func TestMigrationAddParentRequestIDColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO logs (id) VALUES (?)", "existing-log").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddParentRequestIDColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&Log{}, "ParentRequestID"))
	require.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_parent_request_id"))
	requireParentRequestIDIndexPredicate(t, db)
	require.NoError(t, migrationAddParentRequestIDColumn(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("logs").Where("id = ?", "existing-log").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestMigrationEnsureDeclaredIndexesBackfillsExistingDatabase(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO logs (id) VALUES (?)", "existing-log").Error)
	require.NoError(t, migrationAddParentRequestIDColumn(ctx, db, testLogger{}))
	require.NoError(t, db.Migrator().DropIndex(&Log{}, "idx_logs_parent_request_id"))
	require.False(t, db.Migrator().HasIndex(&Log{}, "idx_logs_parent_request_id"))

	require.NoError(t, migrationAddParentRequestIDColumn(ctx, db, testLogger{}))
	require.False(t, db.Migrator().HasIndex(&Log{}, "idx_logs_parent_request_id"))

	require.NoError(t, migrationEnsureDeclaredIndexes(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_parent_request_id"))
	requireParentRequestIDIndexPredicate(t, db)
	require.NoError(t, migrationEnsureDeclaredIndexes(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("logs").Where("id = ?", "existing-log").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestMigrationEnsureDeclaredIndexes_NonRollbackable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)

	err = ensureDeclaredIndexesRollback(db)
	require.Error(t, err, "rollback must refuse on a dialect the backfill acts on")
	assert.Contains(t, err.Error(), "non-rollbackable")
}

func TestMigrationEnsureDeclaredIndexes_PostgresLeavesIndexesToPerformanceBuilder(t *testing.T) {
	_, db := setupPerfTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Exec("DROP INDEX IF EXISTS idx_logs_parent_request_id").Error)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = 'logs_ensure_declared_indexes'").Error)
	require.False(t, hfPGIndexExists(t, db, "idx_logs_parent_request_id"))

	require.NoError(t, migrationEnsureDeclaredIndexes(ctx, db, testLogger{}))

	var recorded int64
	require.NoError(t, db.Table("migrations").Where("id = ?", "logs_ensure_declared_indexes").Count(&recorded).Error)
	assert.Equal(t, int64(1), recorded, "the migration is recorded")
	assert.False(t, hfPGIndexExists(t, db, "idx_logs_parent_request_id"), "Postgres leaves the index to ensurePerformanceIndexes")
}

// pgTestSchema is this package's dedicated Postgres schema. Test packages
// (configstore, configstore/tables, logstore) run in parallel against the same
// database, so each one works in its own schema to avoid clobbering the
// others' tables and rows.
const pgTestSchema = "logstore_test"

// postgresDSN matches the postgres service in tests/docker-compose.yml and
// framework/docker-compose.yml.
const postgresDSN = "host=localhost user=bifrost password=bifrost_password dbname=bifrost port=5432 sslmode=disable search_path=" + pgTestSchema

// trySetupPostgresDB attempts to connect to Postgres and returns the connection.
// Returns nil if Postgres is unavailable.
func trySetupPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil
	}

	// Verify the connection is actually live before proceeding.
	sqlDB, err := db.DB()
	if err != nil {
		return nil
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := sqlDB.Ping(); err != nil {
		return nil
	}

	// All objects live in this package's dedicated schema (via search_path in
	// the DSN), isolated from other test packages sharing the same database.
	if err := db.Exec("CREATE SCHEMA IF NOT EXISTS " + pgTestSchema).Error; err != nil {
		return nil
	}

	return db
}

// setupLogsTableForGINIndexTest creates the logs table in a pre-migration state
// (with metadata column but without the GIN index) for testing the GIN index migration.
func setupLogsTableForGINIndexTest(t *testing.T, db *gorm.DB) {
	t.Helper()

	// Drop existing tables and migration tracking in the correct order.
	// Preserve the shared migrations table — only clear its rows.
	dropAllManagedMatViews(db)
	db.Exec("DROP INDEX IF EXISTS idx_logs_metadata_gin")
	db.Exec("DROP TABLE IF EXISTS logs")
	db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)")
	db.Exec("DELETE FROM migrations")

	// Create a minimal logs table with only the columns needed for the test
	err := db.Exec(`
		CREATE TABLE logs (
			id VARCHAR(255) PRIMARY KEY,
			timestamp TIMESTAMP NOT NULL,
			object_type VARCHAR(255) NOT NULL,
			provider VARCHAR(255) NOT NULL,
			model VARCHAR(255) NOT NULL,
			status VARCHAR(50) NOT NULL,
			metadata TEXT,
			created_at TIMESTAMP NOT NULL
		)
	`).Error
	require.NoError(t, err, "Failed to create logs table")

	// The migrator will create the migrations table automatically when it runs

	// Clean up tables after the test
	t.Cleanup(func() {
		dropAllManagedMatViews(db)
		db.Exec("DROP INDEX IF EXISTS idx_logs_metadata_gin")
		db.Exec("DROP TABLE IF EXISTS logs")
		db.Exec("DELETE FROM migrations")
	})
}

func dropAllManagedMatViews(db *gorm.DB) {
	for _, view := range allMatViewNames() {
		db.Exec("DROP MATERIALIZED VIEW IF EXISTS " + view + " CASCADE")
	}
	for _, view := range legacyMatViewNames {
		db.Exec("DROP MATERIALIZED VIEW IF EXISTS " + view + " CASCADE")
	}
}

// insertTestLog inserts a test log entry with the given metadata value.
func insertTestLog(t *testing.T, db *gorm.DB, id string, metadata *string) {
	t.Helper()
	now := time.Now()

	var metadataVal interface{}
	if metadata != nil {
		metadataVal = *metadata
	}

	err := db.Exec(`
		INSERT INTO logs (id, timestamp, object_type, provider, model, status, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id, now, "chat_completion", "openai", "gpt-4", "success", metadataVal, now).Error
	require.NoError(t, err, "Failed to insert test log %s", id)
}

// getMetadataValue retrieves the metadata value for a given log ID.
func getMetadataValue(t *testing.T, db *gorm.DB, id string) *string {
	t.Helper()
	var result struct {
		Metadata *string
	}
	err := db.Table("logs").Select("metadata").Where("id = ?", id).Scan(&result).Error
	require.NoError(t, err, "Failed to get metadata for log %s", id)
	return result.Metadata
}

// indexExists checks if the GIN index exists on the logs table.
func indexExists(t *testing.T, db *gorm.DB, indexName string) bool {
	t.Helper()
	var count int64
	err := db.Raw(`
		SELECT COUNT(*) FROM pg_indexes 
		WHERE tablename = 'logs' AND indexname = ?
	`, indexName).Scan(&count).Error
	require.NoError(t, err, "Failed to check index existence")
	return count > 0
}

func TestMigrationAddMetadataGINIndex_ValidJSON(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Insert logs with valid JSON object metadata (arrays are not supported)
	validJSON1 := `{"key": "value"}`
	validJSON2 := `{"nested": {"foo": "bar"}, "array": [1, 2, 3]}`
	validJSON3 := `{"empty": {}}`
	validJSON4 := `{"number": 42, "bool": true, "null": null}`

	insertTestLog(t, db, "log-valid-1", &validJSON1)
	insertTestLog(t, db, "log-valid-2", &validJSON2)
	insertTestLog(t, db, "log-valid-3", &validJSON3)
	insertTestLog(t, db, "log-valid-4", &validJSON4)

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Run the migration (cleanup only) then ensure the index is built.
	err = migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Migration should succeed")
	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed")

	// Verify all valid JSON object values are preserved
	meta1 := getMetadataValue(t, db, "log-valid-1")
	assert.NotNil(t, meta1, "Valid JSON object should be preserved")
	assert.Equal(t, validJSON1, *meta1)

	meta2 := getMetadataValue(t, db, "log-valid-2")
	assert.NotNil(t, meta2, "Valid JSON object should be preserved")
	assert.Equal(t, validJSON2, *meta2)

	meta3 := getMetadataValue(t, db, "log-valid-3")
	assert.NotNil(t, meta3, "Valid JSON object with nested empty object should be preserved")
	assert.Equal(t, validJSON3, *meta3)

	meta4 := getMetadataValue(t, db, "log-valid-4")
	assert.NotNil(t, meta4, "Valid JSON object with various types should be preserved")
	assert.Equal(t, validJSON4, *meta4)

	// Verify the GIN index was created
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should be created")
}

func TestMigrationAddMetadataGINIndex_InvalidJSON(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Insert logs with invalid JSON metadata (not valid JSON objects)
	invalid1 := `{"key": invalid}`     // Unquoted value
	invalid2 := `{key: "value"}`       // Unquoted key
	invalid3 := `{"key": "value",}`    // Trailing comma
	invalid4 := `just a string`        // Plain text
	invalid5 := ``                     // Empty string
	invalid6 := `{"unclosed": "brace"` // Unclosed brace
	invalid7 := `{"key": undefined}`   // JavaScript undefined
	invalid8 := `{'single': 'quotes'}` // Single quotes
	invalid9 := `[NULL]`               // Literal string [NULL] (not valid JSON)
	invalid10 := `NULL`                // Literal string NULL (not valid JSON)
	invalid11 := `null`                // Valid JSON but not a JSON object
	invalid12 := `[1, 2, 3]`           // Valid JSON array but not a JSON object

	insertTestLog(t, db, "log-invalid-1", &invalid1)
	insertTestLog(t, db, "log-invalid-2", &invalid2)
	insertTestLog(t, db, "log-invalid-3", &invalid3)
	insertTestLog(t, db, "log-invalid-4", &invalid4)
	insertTestLog(t, db, "log-invalid-5", &invalid5)
	insertTestLog(t, db, "log-invalid-6", &invalid6)
	insertTestLog(t, db, "log-invalid-7", &invalid7)
	insertTestLog(t, db, "log-invalid-8", &invalid8)
	insertTestLog(t, db, "log-invalid-9", &invalid9)
	insertTestLog(t, db, "log-invalid-10", &invalid10)
	insertTestLog(t, db, "log-invalid-11", &invalid11)
	insertTestLog(t, db, "log-invalid-12", &invalid12)
	insertTestLog(t, db, "log-actual-null", nil) // Actual SQL NULL
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// Run the migration (cleanup only) then ensure the index is built.
	err = migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Migration should succeed even with invalid JSON")
	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed after invalid JSON cleanup")

	// Verify all non-object values were set to NULL (only JSON objects are supported)
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("log-invalid-%d", i)
		meta := getMetadataValue(t, db, id)
		assert.Nil(t, meta, "Non-object JSON for %s should be set to NULL", id)
	}

	// Verify actual SQL NULL remains NULL
	metaActualNull := getMetadataValue(t, db, "log-actual-null")
	assert.Nil(t, metaActualNull, "Actual NULL should remain NULL")

	// Verify the GIN index was created
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should be created")
}

func TestMigrationAddMetadataGINIndex_MixedData(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Insert a mix of valid JSON, invalid JSON, and NULL metadata
	validJSON := `{"environment": "production", "version": "1.0.0"}`
	invalidJSON := `{"broken": invalid_value}`

	insertTestLog(t, db, "log-mixed-valid", &validJSON)
	insertTestLog(t, db, "log-mixed-invalid", &invalidJSON)
	insertTestLog(t, db, "log-mixed-null", nil)

	// Run the migration (cleanup only) then ensure the index is built.
	err := migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Migration should succeed")

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed")

	// Verify valid JSON is preserved
	metaValid := getMetadataValue(t, db, "log-mixed-valid")
	assert.NotNil(t, metaValid, "Valid JSON should be preserved")
	assert.Equal(t, validJSON, *metaValid)

	// Verify invalid JSON is cleaned to NULL
	metaInvalid := getMetadataValue(t, db, "log-mixed-invalid")
	assert.Nil(t, metaInvalid, "Invalid JSON should be set to NULL")

	// Verify NULL remains NULL
	metaNull := getMetadataValue(t, db, "log-mixed-null")
	assert.Nil(t, metaNull, "NULL metadata should remain NULL")

	// Verify the GIN index was created
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should be created")
}

func TestMigrationAddMetadataGINIndex_Idempotent(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Insert a log with valid JSON
	validJSON := `{"test": "idempotent"}`
	insertTestLog(t, db, "log-idempotent", &validJSON)

	// Run the migration (cleanup only) then ensure the index is built.
	err := migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "First migration should succeed")

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed")

	// Verify index exists
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should exist after first migration")

	// Verify metadata is preserved
	meta1 := getMetadataValue(t, db, "log-idempotent")
	assert.NotNil(t, meta1)
	assert.Equal(t, validJSON, *meta1)

	// Run the migration second time (should be idempotent due to gomigrate tracking)
	err = migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Second migration should succeed (idempotent)")
	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "ensureMetadataGINIndex should be a no-op when index already exists")

	// Verify index still exists
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should exist after second migration")

	// Verify metadata is still preserved
	meta2 := getMetadataValue(t, db, "log-idempotent")
	assert.NotNil(t, meta2)
	assert.Equal(t, validJSON, *meta2)
}

func TestMigrationAddMetadataGINIndex_EmptyTable(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Run the migration (cleanup only) then ensure the index is built.
	err := migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Migration should succeed on empty table")

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed on empty table")

	// Verify the GIN index was created
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should be created even on empty table")
}

func TestMigrationAddMetadataGINIndex_EdgeCases(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}

	setupLogsTableForGINIndexTest(t, db)
	ctx := context.Background()

	// Test edge cases that might be tricky (only JSON objects are supported)
	emptyObject := `{}`
	emptyArray := `[]`                       // Not a JSON object, should be nullified
	whitespaceJSON := `  {"key": "value"}  ` // Valid JSON with surrounding whitespace
	unicodeJSON := `{"emoji": "🎉", "chinese": "中文"}`
	largeNumber := `{"bignum": 99999999999999999999}`
	scientificNotation := `{"sci": 1.23e10}`

	insertTestLog(t, db, "log-edge-empty-obj", &emptyObject)
	insertTestLog(t, db, "log-edge-empty-arr", &emptyArray)
	insertTestLog(t, db, "log-edge-whitespace", &whitespaceJSON)
	insertTestLog(t, db, "log-edge-unicode", &unicodeJSON)
	insertTestLog(t, db, "log-edge-large-num", &largeNumber)
	insertTestLog(t, db, "log-edge-scientific", &scientificNotation)

	// Run the migration (cleanup only) then ensure the index is built.
	err := migrationAddMetadataGINIndex(ctx, db, testLogger{})
	require.NoError(t, err, "Migration should succeed")

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("Failed to get SQL DB: %v", err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Failed to get SQL connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	err = ensureMetadataGINIndex(ctx, conn)
	require.NoError(t, err, "GIN index creation should succeed")

	// Verify all edge cases are handled correctly
	// Empty object should be preserved, but empty array is not a JSON object
	assert.NotNil(t, getMetadataValue(t, db, "log-edge-empty-obj"), "Empty object should be preserved")
	assert.Nil(t, getMetadataValue(t, db, "log-edge-empty-arr"), "Empty array should be nullified (not a JSON object)")

	// Whitespace JSON should be preserved (Postgres handles it)
	meta := getMetadataValue(t, db, "log-edge-whitespace")
	assert.NotNil(t, meta, "Whitespace JSON object should be preserved")

	// Unicode should be preserved
	assert.NotNil(t, getMetadataValue(t, db, "log-edge-unicode"), "Unicode JSON object should be preserved")

	// Large numbers and scientific notation should be preserved
	assert.NotNil(t, getMetadataValue(t, db, "log-edge-large-num"), "Large number JSON object should be preserved")
	assert.NotNil(t, getMetadataValue(t, db, "log-edge-scientific"), "Scientific notation JSON object should be preserved")

	// Verify the GIN index was created
	assert.True(t, indexExists(t, db, "idx_logs_metadata_gin"), "GIN index should be created")
}

// TestCorrelationColumnsMigration verifies that all correlation columns are additive,
// indexed, idempotent, and preserve rows written before the migration.
func TestCorrelationColumnsMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO logs (id) VALUES (?)", "log-existing").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_tool_logs (id) VALUES (?)", "mcp-existing").Error)

	ctx := context.Background()
	require.NoError(t, migrationCreateAgentLogsTable(ctx, db, testLogger{}))
	for _, column := range []struct {
		model any
		field string
		index string
	}{
		{&Log{}, "AgentCorrelationID", "idx_logs_agent_correlation_id"},
		{&MCPToolLog{}, "SessionID", "idx_mcp_logs_session_id"},
		{&MCPToolLog{}, "AgentCorrelationID", "idx_mcp_logs_agent_correlation_id"},
	} {
		require.True(t, db.Migrator().HasColumn(column.model, column.field), "missing %s", column.field)
		require.True(t, db.Migrator().HasIndex(column.model, column.index), "missing %s", column.index)
	}
	require.NoError(t, migrationCreateAgentLogsTable(ctx, db, testLogger{}))

	var logCount, mcpCount int64
	require.NoError(t, db.Table("logs").Where("id = ?", "log-existing").Count(&logCount).Error)
	require.NoError(t, db.Table("mcp_tool_logs").Where("id = ?", "mcp-existing").Count(&mcpCount).Error)
	assert.Equal(t, int64(1), logCount)
	assert.Equal(t, int64(1), mcpCount)
}

func TestAgentLogsMigrationRollbackGuardsRecordedHistory(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, migrationCreateAgentLogsTable(ctx, db, testLogger{}))
	require.NoError(t, rollbackAgentLogsMigration(db, testLogger{}))
	assert.False(t, db.Migrator().HasTable(&AgentLog{}), "empty Agent history is safe to drop")

	require.NoError(t, db.AutoMigrate(&AgentLog{}))
	require.NoError(t, db.Create(&AgentLog{
		ID:         "agent-log-1",
		Timestamp:  time.Now(),
		RecordKind: "request",
		Status:     "completed",
		AgentName:  "test-agent",
		RequestID:  "request-1",
	}).Error)

	err = rollbackAgentLogsMigration(db, testLogger{})
	require.Error(t, err, "rollback must refuse while recorded Agent history exists")
	assert.Contains(t, err.Error(), "agent_logs_init is non-rollbackable")
	assert.True(t, db.Migrator().HasTable(&AgentLog{}), "a refused rollback must leave the table intact")

	var surviving int64
	require.NoError(t, db.Model(&AgentLog{}).Count(&surviving).Error)
	assert.EqualValues(t, 1, surviving, "the recorded Agent history must survive")
}

func TestAgentLogsMigrationRollbackGuardsCorrelationData(t *testing.T) {
	tests := []struct {
		name   string
		table  string
		column string
	}{
		{name: "LLM Agent correlation", table: "logs", column: "agent_correlation_id"},
		{name: "MCP session", table: "mcp_tool_logs", column: "session_id"},
		{name: "MCP Agent correlation", table: "mcp_tool_logs", column: "agent_correlation_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			require.NoError(t, db.Exec("CREATE TABLE logs (id TEXT PRIMARY KEY)").Error)
			require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
			require.NoError(t, migrationCreateAgentLogsTable(context.Background(), db, testLogger{}))
			require.NoError(t, db.Table(tt.table).Create(map[string]interface{}{"id": "correlated-log", tt.column: "correlation-1"}).Error)

			err = rollbackAgentLogsMigration(db, testLogger{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "agent_logs_init is non-rollbackable")
			assert.Contains(t, err.Error(), tt.table+"."+tt.column)
			assert.True(t, db.Migrator().HasTable(&AgentLog{}), "a refused rollback must leave the Agent log table intact")
			assert.True(t, db.Migrator().HasColumn(tt.table, tt.column), "a refused rollback must leave the populated correlation column intact")
		})
	}
}

// TestPerformanceIndexesCoverProjectIDs pins the project indexes to the background builders: the
// project column migrations add only the columns (addColumnIfNotExists never creates a field's
// index), so an upgraded deployment scans logs by project_id unindexed unless a builder carries
// them. logs gets the (project_id, timestamp) composite from ensureOwnerTimestampIndexes;
// mcp_tool_logs keeps its single-column entry in ensurePerformanceIndexes. A fresh database gets
// them from the model's index tags at table creation.
func TestPerformanceIndexesCoverProjectIDs(t *testing.T) {
	tables := map[string]string{}
	for _, idx := range performanceIndexes {
		tables[idx.name] = idx.table
	}
	for _, idx := range rankingNameTimestampIndexes {
		tables[idx.name] = idx.table
	}
	assert.Equal(t, "logs", tables["idx_logs_project_ts"])
	assert.Equal(t, "mcp_tool_logs", tables["idx_mcp_logs_project_id"])
}

// TestRankingIndexStepRunsBeforeModelRouterColumns pins a SQLite upgrade from a release older
// than the ranking index step: logs_add_ranking_name_timestamp_indexes runs before
// logs_add_model_routing_columns adds model_router_id, so it must not index that column, and
// logs_add_model_router_timestamp_index builds the router composite once the column exists.
func TestRankingIndexStepRunsBeforeModelRouterColumns(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	// The logs table as a release before model routers left it.
	require.NoError(t, db.Migrator().CreateTable(&Log{}))
	require.NoError(t, db.Migrator().DropIndex(&Log{}, "idx_logs_model_router_ts"))
	require.NoError(t, db.Migrator().DropColumn(&Log{}, "model_router_id"))

	require.NoError(t, migrationAddRankingNameTimestampIndexes(ctx, db, testLogger{}), "the ranking step only indexes columns an older table has")

	require.NoError(t, db.Migrator().AddColumn(&Log{}, "ModelRouterID"))
	require.NoError(t, migrationAddModelRouterTimestampIndex(ctx, db, testLogger{}))
	assert.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_model_router_ts"), "the last step builds the router composite")
}

// TestPerformanceIndexesHaveNoDuplicateColumns keeps the background builder from building the
// same index twice under two names: a second index on the same columns costs a full build on
// every upgraded deployment and a write on every insert, and the planner still picks one. A
// partial index counts as a duplicate of a full one on the same columns, since an equality
// filter on the column already implies its IS NOT NULL predicate.
func TestPerformanceIndexesHaveNoDuplicateColumns(t *testing.T) {
	onColumns := regexp.MustCompile(`(?i)\bON\s+(\w+)\s*(USING\s+\w+\s*)?\(([^)]*)\)`)
	seen := map[string]string{}
	for _, idx := range performanceIndexes {
		match := onColumns.FindStringSubmatch(idx.sql)
		require.NotNil(t, match, "cannot read the columns of %s from %q", idx.name, idx.sql)
		key := strings.ToLower(strings.TrimSpace(match[1]+" "+strings.TrimSpace(match[2])) + "(" + strings.Join(strings.Fields(match[3]), " ") + ")")
		if other, ok := seen[key]; ok {
			t.Errorf("%s and %s both index %s", other, idx.name, key)
			continue
		}
		seen[key] = idx.name
	}
}

func TestPerformanceIndexesCoverCorrelationIDs(t *testing.T) {
	tables := map[string]string{}
	for _, idx := range performanceIndexes {
		tables[idx.name] = idx.table
	}
	assert.Equal(t, "logs", tables["idx_logs_agent_correlation_id"])
	assert.Equal(t, "mcp_tool_logs", tables["idx_mcp_logs_session_id"])
	assert.Equal(t, "mcp_tool_logs", tables["idx_mcp_logs_agent_correlation_id"])
	// relay_logs_add_session_id adds only the column on Postgres, so the background builder must
	// carry the index or an upgraded deployment filters relay rows by session unindexed.
	assert.Equal(t, "relay_logs", tables["idx_relay_logs_session_id"])
	assert.Equal(t, "relay_logs", tables["idx_relay_logs_parent_request_id"])
	assert.Equal(t, "relay_logs", tables["idx_relay_logs_agent_correlation_id"])
}

// TestMigrationAddMCPGovernanceSnapshots verifies the attribution columns are
// additive, idempotent, and leave rows written before them intact — those rows
// keep their bare ids, which is the accepted cost of not rewriting history.
func TestMigrationAddMCPGovernanceSnapshots(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_tool_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_tool_logs (id) VALUES (?)", "mcp-existing").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddMCPGovernanceSnapshots(ctx, db, testLogger{}))
	for _, field := range []string{
		"UserName", "TeamName", "CustomerName", "BusinessUnitName",
		"TeamIDs", "TeamNames", "CustomerIDs", "CustomerNames",
		"BusinessUnitIDs", "BusinessUnitNames", "BudgetIDs", "RateLimitIDs",
	} {
		require.True(t, db.Migrator().HasColumn(&MCPToolLog{}, field), "missing column for %s", field)
	}
	require.NoError(t, migrationAddMCPGovernanceSnapshots(ctx, db, testLogger{}))

	var count int64
	require.NoError(t, db.Table("mcp_tool_logs").Where("id = ?", "mcp-existing").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestMCPGovernanceSnapshotsMigrationIsRegistered keeps the migration reachable:
// an unregistered step leaves the columns missing on every real deployment while
// every unit test that calls it directly still passes.
func TestMCPGovernanceSnapshotsMigrationIsRegistered(t *testing.T) {
	for _, step := range logstoreMigrationSteps {
		for _, id := range step.IDs {
			if id == "mcp_tool_logs_add_governance_snapshots" {
				return
			}
		}
	}
	t.Fatal("mcp_tool_logs_add_governance_snapshots is not registered in logstoreMigrationSteps")
}

// TestMigrationAddWarpConversationTables_NonRollbackable pins that rolling the
// history tables back is refused while they hold anything. warp_conversations
// and warp_messages are persistent user content - saved chats someone can
// reopen - so dropping them is not a schema reversal, it is deleting the data.
// An empty pair is still safe to drop, which keeps a failed upgrade reversible.
func TestMigrationAddWarpConversationTables_NonRollbackable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, migrationAddWarpConversationTables(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasTable(&WarpConversation{}))
	require.True(t, db.Migrator().HasTable(&WarpMessage{}))

	// Empty: the rollback is a genuine reversal and must be allowed.
	require.NoError(t, rollbackWarpConversationTables(db))
	require.False(t, db.Migrator().HasTable(&WarpConversation{}),
		"an empty history is safe to drop")

	// Re-create via AutoMigrate, not the migration: migration ids are write-once,
	// so a second run of the same id is recorded as already applied and does
	// nothing. Then seed a saved conversation, so the drop would destroy content.
	require.NoError(t, db.AutoMigrate(&WarpConversation{}, &WarpMessage{}))
	require.NoError(t, db.Create(&WarpConversation{
		ID: "c-1", OwnerID: "u-1", Title: "how much did we spend?",
	}).Error)

	err = rollbackWarpConversationTables(db)
	require.Error(t, err, "rollback must refuse while saved conversations exist")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasTable(&WarpConversation{}),
		"a refused rollback must leave the table intact")

	var surviving int64
	require.NoError(t, db.Model(&WarpConversation{}).Count(&surviving).Error)
	assert.EqualValues(t, 1, surviving, "the saved conversation must survive")
}

// TestMigrationAddWarpTopicTables_NonRollbackable pins that rolling the topic
// tables back is refused while warp_topics holds anything. Topics outlive the
// requests they were built from, and their names came from a model call, so a
// populated table cannot be rebuilt from the logs. Empty tables still drop.
func TestMigrationAddWarpTopicTables_NonRollbackable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, migrationAddWarpTopicTables(ctx, db, testLogger{}))
	require.NoError(t, rollbackWarpTopicTables(db))
	require.False(t, db.Migrator().HasTable(&WarpTopic{}), "empty topic tables are safe to drop")

	require.NoError(t, db.AutoMigrate(&WarpTopic{}, &WarpTopicAssignment{}, &WarpTopicUnmatched{}))
	now := time.Now().UTC()
	require.NoError(t, db.Create(&WarpTopic{
		ID: "t-1", Kind: WarpTopicKindTopic, Label: "Refunds", Status: WarpTopicStatusActive,
		EmbeddingSignature: "sig", CreatedAt: now, UpdatedAt: now,
	}).Error)

	err = rollbackWarpTopicTables(db)
	require.Error(t, err, "rollback must refuse while topics exist")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, model := range []any{&WarpTopic{}, &WarpTopicAssignment{}, &WarpTopicUnmatched{}} {
		assert.True(t, db.Migrator().HasTable(model), "a refused rollback leaves every topic table intact")
	}
}

// TestMigrationAddWarpMessageOutcomeColumns_RollbackGuardsRecordedUsage pins
// that rolling the outcome columns back is refused once they hold anything.
//
// These are not pure schema. finish_reason is what marks an answer partial, and
// total_tokens/cost are the recorded spend for a saved chat, so dropping a
// populated set destroys a record rather than reversing a migration. Empty is
// still reversible, which keeps a failed upgrade recoverable.
func TestMigrationAddWarpMessageOutcomeColumns_RollbackGuardsRecordedUsage(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&WarpConversation{}, &WarpMessage{}))
	require.NoError(t, migrationAddWarpMessageOutcomeColumns(ctx, db, testLogger{}))
	for _, column := range warpMessageOutcomeColumns {
		require.True(t, db.Migrator().HasColumn(&WarpMessage{}, column.column))
	}

	// A message with no recorded outcome: the rollback is a genuine reversal.
	require.NoError(t, db.Create(&WarpMessage{ID: "m-plain", ConversationID: "c-1", Role: "user", Content: "q"}).Error)
	require.NoError(t, rollbackWarpMessageOutcomeColumns(db))
	require.False(t, db.Migrator().HasColumn(&WarpMessage{}, "cost"),
		"columns holding nothing are safe to drop")

	// Re-add them, then record a turn's spend. Now the drop would destroy it.
	require.NoError(t, db.AutoMigrate(&WarpMessage{}))
	require.NoError(t, db.Create(&WarpMessage{
		ID: "m-answer", ConversationID: "c-1", Role: "assistant", Content: "a",
		FinishReason: "partial", TotalTokens: 1200, Cost: 0.042,
	}).Error)

	err = rollbackWarpMessageOutcomeColumns(db)
	require.Error(t, err, "rollback must refuse while a recorded outcome exists")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&WarpMessage{}, "cost"),
		"a refused rollback must leave the columns intact")

	var got WarpMessage
	require.NoError(t, db.Where("id = ?", "m-answer").First(&got).Error)
	assert.Equal(t, 1200, got.TotalTokens, "the recorded usage must survive")
	assert.InDelta(t, 0.042, got.Cost, 1e-9)
}

// The cross-owner sweep needs an index it can actually use.
//
// DeleteWarpConversationsOlderThan filters on updated_at alone, and the
// composite index leads with owner_id, so it cannot serve a bare range lookup -
// the sweep scans the whole table every hour on a deployment where most rows
// are not stale. AutoMigrate only creates the composite one, and the table
// migration is write-once, so existing installs never get this without a
// migration of its own.
func TestMigrationAddWarpConversationsUpdatedAtIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, migrationAddWarpConversationTables(ctx, db, testLogger{}))
	require.NoError(t, migrationAddWarpConversationsUpdatedAtIndex(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasIndex(&WarpConversation{}, "idx_warp_conversations_updated_at"),
		"the retention sweep filters on updated_at alone and needs it leading")

	// Idempotent: the helper runs on every boot and must not fail on an index
	// that is already there.
	require.NoError(t, migrationAddWarpConversationsUpdatedAtIndex(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasIndex(&WarpConversation{}, "idx_warp_conversations_updated_at"))
}

// sqlRecorder captures every statement gorm executes, so a test can assert on
// statement order - here, that rollback takes its locks in writer order.
type sqlRecorder struct {
	logger.Interface
	statements []string
}

func (r *sqlRecorder) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	sql, _ := fc()
	r.statements = append(r.statements, sql)
}

// The rollback must lock warp_conversations before warp_messages.
//
// AppendWarpMessages locks the conversation row first and then inserts
// messages, so a rollback that grabs ACCESS EXCLUSIVE on warp_messages first
// acquires the same two tables in the opposite order - a textbook PostgreSQL
// deadlock, with one side aborted by the server. The drop order stays
// child-before-parent; only the lock order follows the writers.
func TestWarpRollbackLocksTablesInWriterOrder(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}
	ctx := context.Background()

	// The table migration is ID-gated in the shared migrations table, and this
	// test calls the rollback function directly (no RollbackLast), so the ID row
	// must be cleared or a repeat run skips creation and finds no tables.
	db.Exec("DROP TABLE IF EXISTS warp_messages")
	db.Exec("DROP TABLE IF EXISTS warp_conversations")
	db.Exec("DELETE FROM migrations WHERE id = 'logs_add_warp_conversation_tables'")
	require.NoError(t, migrationAddWarpConversationTables(ctx, db, testLogger{}))
	t.Cleanup(func() {
		db.Exec("DROP TABLE IF EXISTS warp_messages")
		db.Exec("DROP TABLE IF EXISTS warp_conversations")
		db.Exec("DELETE FROM migrations WHERE id = 'logs_add_warp_conversation_tables'")
	})

	recorder := &sqlRecorder{Interface: logger.Default.LogMode(logger.Silent)}
	session := db.Session(&gorm.Session{Logger: recorder})
	require.NoError(t, session.Transaction(rollbackWarpConversationTables))

	conversationsLock, messagesLock := -1, -1
	for i, sql := range recorder.statements {
		switch sql {
		case "LOCK TABLE warp_conversations IN ACCESS EXCLUSIVE MODE":
			conversationsLock = i
		case "LOCK TABLE warp_messages IN ACCESS EXCLUSIVE MODE":
			messagesLock = i
		}
	}
	require.NotEqual(t, -1, conversationsLock, "rollback must lock warp_conversations")
	require.NotEqual(t, -1, messagesLock, "rollback must lock warp_messages")
	require.Less(t, conversationsLock, messagesLock,
		"locks must follow writer order (conversation first), or a concurrent append can deadlock the rollback")
}

// ========== Embedding Input Column Migration Tests ==========

// runEmbeddingInputColumnCases pins that the migration only adds the column and leaves existing rows NULL.
func runEmbeddingInputColumnCases(t *testing.T, db *gorm.DB) {
	t.Helper()
	db.Exec("DROP TABLE IF EXISTS logs")
	db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)")
	db.Exec("DELETE FROM migrations WHERE id = 'logs_add_embedding_input_column'")
	require.NoError(t, db.Exec(`CREATE TABLE logs (id VARCHAR(255) PRIMARY KEY, object_type VARCHAR(255) NOT NULL, input_history TEXT)`).Error)
	t.Cleanup(func() {
		db.Exec("DROP TABLE IF EXISTS logs")
		db.Exec("DELETE FROM migrations WHERE id = 'logs_add_embedding_input_column'")
	})

	history := `[{"role":"user","content":[{"type":"text","text":"hello"}]}]`
	require.NoError(t, db.Exec("INSERT INTO logs (id, object_type, input_history) VALUES (?, ?, ?)", "emb-1", "embedding", history).Error)

	ctx := context.Background()
	require.NoError(t, migrationAddEmbeddingInputColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&Log{}, "embedding_input"))

	var result struct {
		EmbeddingInput *string `gorm:"column:embedding_input"`
	}
	require.NoError(t, db.Table("logs").Select("embedding_input").Where("id = ?", "emb-1").Scan(&result).Error)
	assert.Nil(t, result.EmbeddingInput, "historical rows are not backfilled; the UI falls back to input_history")

	require.NoError(t, migrationAddEmbeddingInputColumn(ctx, db, testLogger{}), "re-run should be a no-op")
}

func TestMigrationAddEmbeddingInputColumn_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}
	runEmbeddingInputColumnCases(t, db)
}

func TestMigrationAddEmbeddingInputColumn_SQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	runEmbeddingInputColumnCases(t, db)
}

// TestAdvisoryKeyHalves pins how a bigint advisory key maps onto the
// (classid, objid) pair pg_locks reports, which the migration probe queries by.
func TestAdvisoryKeyHalves(t *testing.T) {
	classid, objid := advisoryKeyHalves(migrationAdvisoryLockKey)
	assert.Equal(t, int64(0), classid)
	assert.Equal(t, int64(migrationAdvisoryLockKey), objid)

	classid, objid = advisoryKeyHalves(int64(7)<<32 | 42)
	assert.Equal(t, int64(7), classid)
	assert.Equal(t, int64(42), objid)
}

// TestMigrationLockProbeNonPostgresNeverReportsMigration pins the fail-open
// defaults: no store, no database, or a non-Postgres dialect all read as
// "not migrating" without issuing any query.
func TestMigrationLockProbeNonPostgresNeverReportsMigration(t *testing.T) {
	var nilProbe *migrationLockProbe
	assert.False(t, nilProbe.inProgress(context.Background()))
	assert.False(t, newMigrationLockProbe(nil, testLogger{}).inProgress(context.Background()))

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "probe.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	store := &RDBLogStore{db: db, logger: testLogger{}}
	assert.False(t, store.MigrationInProgress(context.Background()))
	assert.False(t, MigrationInProgressFor(context.Background(), store))
	assert.False(t, MigrationInProgressFor(context.Background(), struct{}{}), "a value without the gate reads as not migrating")
}

// TestMigrationLockProbeCachesWithinTTL pins that one answer is reused for
// maintenanceCheckTTL so many pollers cost the database one query per TTL.
func TestMigrationLockProbeCachesWithinTTL(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	probe := &migrationLockProbe{now: func() time.Time { return now }, checkedAt: now, held: true}
	assert.True(t, probe.inProgress(context.Background()), "a fresh cached answer is served without a database")

	now = now.Add(maintenanceCheckTTL)
	assert.False(t, probe.inProgress(context.Background()), "an expired cache falls through to the (absent) database and fails open")
}

// TestMigrationInProgressTracksAdvisoryLockPostgres pins the live probe: it
// sees the migration lock held by another session, ignores other keys, clears
// when the holder goes away, and fails open when the database is unreachable.
func TestMigrationInProgressTracksAdvisoryLockPostgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}
	store := &RDBLogStore{db: db, logger: testLogger{}}
	fresh := func() bool {
		probe := store.migrationProbe()
		probe.mu.Lock()
		probe.checkedAt = time.Time{}
		probe.mu.Unlock()
		return store.MigrationInProgress(context.Background())
	}

	require.False(t, fresh(), "no lock held yet")

	holderDB, holder := acquireTestAdvisoryLockOnIsolatedPool(t, migrationAdvisoryLockKey)
	require.True(t, fresh(), "migration lock held by another session must be visible")
	assert.True(t, store.MigrationInProgress(context.Background()), "cached answer within the TTL")
	closeTestAdvisoryLockSession(t, holderDB, holder)
	require.Eventually(t, probeReports(store, false), 5*time.Second, 50*time.Millisecond, "lock must clear once the holder's session ends")

	indexDB, indexHolder := acquireTestAdvisoryLockOnIsolatedPool(t, indexAdvisoryLockKey)
	require.False(t, fresh(), "a different advisory key (background index build) must not read as a migration")
	closeTestAdvisoryLockSession(t, indexDB, indexHolder)

	closedDB := trySetupPostgresDB(t)
	require.NotNil(t, closedDB)
	closedSQL, err := closedDB.DB()
	require.NoError(t, err)
	require.NoError(t, closedSQL.Close())
	assert.False(t, newMigrationLockProbe(closedDB, testLogger{}).inProgress(context.Background()), "an unreachable database fails open")
}

// probeReports returns a poll function that resets the probe cache and reports
// whether MigrationInProgress equals want.
func probeReports(store *RDBLogStore, want bool) func() bool {
	return func() bool {
		probe := store.migrationProbe()
		probe.mu.Lock()
		probe.checkedAt = time.Time{}
		probe.mu.Unlock()
		return store.MigrationInProgress(context.Background()) == want
	}
}

// TestMigrationLockProbeCachesFromQueryCompletion pins that the TTL starts when
// the answer arrives, not when the query was issued: a slow probe must not leave
// an already-expired answer for the callers queued behind it, or each of them
// would run its own slow query in turn.
func TestMigrationLockProbeCachesFromQueryCompletion(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	queries := 0
	probe := &migrationLockProbe{
		now: func() time.Time { return now },
		query: func(context.Context) (bool, error) {
			queries++
			now = now.Add(maintenanceCheckTTL + 500*time.Millisecond) // a slow round trip
			return true, nil
		},
	}
	assert.True(t, probe.inProgress(context.Background()))
	assert.True(t, probe.inProgress(context.Background()), "the answer that just arrived is served from cache")
	assert.Equal(t, 1, queries, "a slow probe must not make the next caller query again")
}

// TestMigrationLockProbeWaitersHonourContext pins that a caller whose context
// ends while another caller's query is in flight returns at once (fail open)
// instead of waiting for that probe, so shutdown never waits on the database.
func TestMigrationLockProbeWaitersHonourContext(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer releaseOnce()
	probe := &migrationLockProbe{
		now: time.Now,
		query: func(context.Context) (bool, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return true, nil
		},
	}
	first := make(chan bool, 1)
	go func() { first <- probe.inProgress(context.Background()) }()
	<-entered

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	second := make(chan bool, 1)
	go func() { second <- probe.inProgress(cancelled) }()
	select {
	case got := <-second:
		assert.False(t, got, "a caller whose context ended must fail open")
	case <-time.After(time.Second):
		t.Fatal("a caller with an ended context waited for another caller's probe")
	}
	releaseOnce()
	assert.True(t, <-first, "the in-flight probe still completes normally")
}

// TestAgentRawCaptureMigration upgrades existing Agent log tables without replacing rows.
func TestAgentRawCaptureMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "raw-migration.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE agent_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO agent_logs (id) VALUES (?)", "existing").Error)
	for range 2 {
		require.NoError(t, migrationAddAgentRawPayloadColumns(context.Background(), db, testLogger{}))
	}
	require.True(t, db.Migrator().HasColumn(&AgentLog{}, "RawRequest"))
	require.True(t, db.Migrator().HasColumn(&AgentLog{}, "RawResponse"))
	var count int64
	require.NoError(t, db.Table("agent_logs").Where("id = ?", "existing").Count(&count).Error)
	require.Equal(t, int64(1), count)
}

// TestIndexBuildersIgnoreSameNamedIndexInOtherSchema pins that the index
// builders look for their index on this schema's table. A shared database can
// hold another schema with its own logs tables (another deployment, or a test
// package), and a valid same-named index there made the builders skip their
// build, leaving this schema's table unindexed (so the cost and latency sorts
// seq-scanned). The other schema is also on the search_path after this one, so
// an unqualified DROP INDEX of a missing index would resolve to its copy: the
// builders must leave it alone.
func TestIndexBuildersIgnoreSameNamedIndexInOtherSchema(t *testing.T) {
	const shadow = "logstore_test_shadow"
	_, db := setupPerfTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+shadow+" CASCADE").Error)
	require.NoError(t, db.Exec("CREATE SCHEMA "+shadow).Error)
	t.Cleanup(func() { _ = db.Exec("DROP SCHEMA IF EXISTS " + shadow + " CASCADE").Error })

	type index struct{ table, name string }
	indexes := []index{
		{"logs", "idx_logs_metadata_gin"},
		{"logs", "idx_logs_team_ids_gin"},
		{"logs", "idx_logs_business_unit_ids_gin"},
		{"logs", "idx_logs_customer_ids_gin"},
		{"logs", "idx_logs_histogram_cover"},
		{"mcp_tool_logs", "idx_mcp_logs_histogram_cover"},
	}
	for _, idx := range performanceIndexes {
		indexes = append(indexes, index{idx.table, idx.name})
	}

	// A valid same-named index in the shadow schema, and none in this one.
	for _, idx := range indexes {
		require.NoError(t, db.Exec(fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s.%s (id text)", shadow, idx.table)).Error)
		require.NoError(t, db.Exec(fmt.Sprintf("CREATE INDEX %s ON %s.%s (id)", idx.name, shadow, idx.table)).Error)
		require.NoError(t, db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %s.%s", pgTestSchema, idx.name)).Error)
	}

	conn := acquirePerfTestSQLConn(t, ctx, db)
	_, err := conn.ExecContext(ctx, fmt.Sprintf("SET search_path TO %s, %s", pgTestSchema, shadow))
	require.NoError(t, err)
	// Runs before the connection returns to the pool.
	t.Cleanup(func() { _, _ = conn.ExecContext(context.Background(), "SET search_path TO "+pgTestSchema) })

	require.NoError(t, ensureMetadataGINIndex(ctx, conn))
	require.NoError(t, ensureMultiTeamBusinessUnitGINIndexes(ctx, conn))
	require.NoError(t, ensureDashboardEnhancements(ctx, conn))
	require.NoError(t, ensurePerformanceIndexes(ctx, conn, testLogger{}))

	// Read pg_index directly rather than through pgIndexValid, which is the
	// check under test: the index must be valid on this schema's table.
	for _, idx := range indexes {
		var built bool
		require.NoError(t, db.Raw(`
			SELECT COALESCE(bool_and(pi.indisvalid), false)
			FROM pg_index pi
			JOIN pg_class ic ON ic.oid = pi.indexrelid
			WHERE pi.indrelid = to_regclass(?) AND ic.relname = ?
		`, pgTestSchema+"."+idx.table, idx.name).Scan(&built).Error)
		assert.True(t, built, "%s on %s.%s must be built despite a same-named index in %s", idx.name, pgTestSchema, idx.table, shadow)

		var shadowKept bool
		require.NoError(t, db.Raw("SELECT to_regclass(?) IS NOT NULL", shadow+"."+idx.name).Scan(&shadowKept).Error)
		assert.True(t, shadowKept, "the builders must not drop %s.%s", shadow, idx.name)
	}
}

// TestUsageIndexBuilderReplacesANonBtreeIndex pins that the builder and CheckUsageIndexes agree on the shape of
// the usage index: a valid whole-table BRIN index on (inc_number, timestamp, id) under the usage index's name is
// rebuilt as the btree, so readiness does not stay refused after a restart.
func TestUsageIndexBuilderReplacesANonBtreeIndex(t *testing.T) {
	_, db := setupPerfTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Exec("DROP INDEX IF EXISTS idx_logs_inc_number").Error)
	require.NoError(t, db.Exec("CREATE INDEX idx_logs_inc_number ON logs USING brin (inc_number, timestamp, id)").Error)

	conn := acquirePerfTestSQLConn(t, ctx, db)
	require.NoError(t, ensurePerformanceIndexes(ctx, conn, testLogger{}))

	var method string
	require.NoError(t, db.Raw(`
		SELECT am.amname
		FROM pg_index pi
		JOIN pg_class ic ON ic.oid = pi.indexrelid
		JOIN pg_am am ON am.oid = ic.relam
		WHERE pi.indrelid = to_regclass(?) AND ic.relname = 'idx_logs_inc_number' AND pi.indisvalid
	`, pgTestSchema+".logs").Scan(&method).Error)
	require.Equal(t, "btree", method, "the BRIN index is rebuilt as the btree the usage reads need")
	on, err := pgIndexOnColumns(ctx, conn, "logs", "idx_logs_inc_number", usageIndexColumns)
	require.NoError(t, err)
	require.True(t, on)
}

// parkedLogIndexBuild is a CREATE INDEX CONCURRENTLY that pod 1 started and that
// is still running, as the build of a killed pod keeps running in Postgres.
type parkedLogIndexBuild struct {
	pod2    *sql.Conn  // a connection from a second pool, standing in for the next pod
	done    chan error // pod 1's build result
	pid     int64      // backend running pod 1's build
	oid     uint32     // pg_class oid of the index pod 1 is building
	release func()     // commits the transaction the build is waiting on
}

// parkLogIndexBuild starts pod 1's build of idx_race_logs_v behind an open
// REPEATABLE READ transaction (an old pod serving traffic), so the build parks in
// "waiting for old snapshots" with its index already in pg_index as INVALID: the
// state the next pod finds after a pod is killed mid-migration.
func parkLogIndexBuild(t *testing.T) parkedLogIndexBuild {
	t.Helper()
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available, skipping test")
	}
	ctx := context.Background()
	require.NoError(t, db.Exec("DROP TABLE IF EXISTS race_logs").Error)
	t.Cleanup(func() { _ = db.Exec("DROP TABLE IF EXISTS race_logs").Error })
	require.NoError(t, db.Exec(`CREATE TABLE race_logs (id INTEGER PRIMARY KEY, v TEXT NOT NULL)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO race_logs SELECT g, 'v' || g FROM generate_series(1, 5000) g`).Error)

	pod2DB, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pod2SQL, err := pod2DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pod2SQL.Close() })
	pod2 := acquirePerfTestSQLConn(t, ctx, pod2DB)

	blocker := acquirePerfTestSQLConn(t, ctx, db)
	_, err = blocker.ExecContext(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ")
	require.NoError(t, err)
	_, err = blocker.ExecContext(ctx, "SELECT 1")
	require.NoError(t, err)
	var once sync.Once
	release := func() { once.Do(func() { _, _ = blocker.ExecContext(ctx, "COMMIT") }) }
	t.Cleanup(release)

	pod1 := acquirePerfTestSQLConn(t, ctx, db)
	build := parkedLogIndexBuild{pod2: pod2, done: make(chan error, 1), release: release}
	go func() {
		_, err := pod1.ExecContext(ctx, "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_race_logs_v ON race_logs (v)")
		build.done <- err
	}()
	require.Eventually(t, func() bool {
		return db.Raw(`SELECT COALESCE((SELECT pid FROM pg_stat_progress_create_index
			WHERE relid = to_regclass('race_logs') AND phase = 'waiting for old snapshots'), 0)`).Scan(&build.pid).Error == nil && build.pid != 0
	}, 20*time.Second, 50*time.Millisecond, "pod 1's build must park in 'waiting for old snapshots'")
	require.NoError(t, db.Raw(`SELECT to_regclass('idx_race_logs_v')::oid`).Scan(&build.oid).Error)
	valid, err := pgIndexValid(ctx, pod2, "race_logs", "idx_race_logs_v")
	require.NoError(t, err)
	require.False(t, valid, "a build still in progress must read as INVALID in pg_index")
	return build
}

// rebuildRaceLogIndex runs the sequence every pgDropIndexConcurrently caller runs:
// an INVALID index is dropped and rebuilt with CREATE INDEX CONCURRENTLY IF NOT EXISTS.
func rebuildRaceLogIndex(ctx context.Context, conn *sql.Conn) error {
	valid, err := pgIndexValid(ctx, conn, "race_logs", "idx_race_logs_v")
	if err != nil || valid {
		return err
	}
	if err := pgDropIndexConcurrently(ctx, conn, "idx_race_logs_v"); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_race_logs_v ON race_logs (v)")
	return err
}

// TestPgDropIndexConcurrentlyWaitsForLiveBuild pins that the next pod waits for a
// concurrent build another backend is still running instead of dropping it. A
// killed pod's idle advisory-lock session ends at once but its busy build keeps
// running, so the next pod holds the migration lock while that build is alive.
// Dropping it blocked behind the build and then failed one side with
// "tuple concurrently updated".
func TestPgDropIndexConcurrentlyWaitsForLiveBuild(t *testing.T) {
	ctx := context.Background()
	build := parkLogIndexBuild(t)
	pod2Done := make(chan error, 1)
	go func() { pod2Done <- rebuildRaceLogIndex(ctx, build.pod2) }()

	db := trySetupPostgresDB(t)
	var drops int64
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && drops == 0; time.Sleep(20 * time.Millisecond) {
		require.NoError(t, db.Raw(`SELECT COUNT(*) FROM pg_stat_activity
			WHERE query ILIKE 'DROP INDEX CONCURRENTLY%idx_race_logs_v%'`).Scan(&drops).Error)
	}
	build.release()
	pod1Err, pod2Err := <-build.done, <-pod2Done

	require.Zero(t, drops, "pod 2 issued DROP INDEX CONCURRENTLY against a build another backend was still running")
	require.NoError(t, pod1Err)
	require.NoError(t, pod2Err)
	valid, err := pgIndexValid(ctx, build.pod2, "race_logs", "idx_race_logs_v")
	require.NoError(t, err)
	require.True(t, valid)
	var finalOID uint32
	require.NoError(t, db.Raw(`SELECT to_regclass('idx_race_logs_v')::oid`).Scan(&finalOID).Error)
	require.Equal(t, build.oid, finalOID, "pod 1's finished build must be the index that remains, not a second rebuild")
}

// TestPgDropIndexConcurrentlyRebuildsAfterPeerBuildFails pins that waiting never
// keeps a broken index: when the build pod 2 waits on dies (cancelled here, as a
// terminated orphan would be), pod 2 drops the INVALID leftover and rebuilds.
func TestPgDropIndexConcurrentlyRebuildsAfterPeerBuildFails(t *testing.T) {
	ctx := context.Background()
	build := parkLogIndexBuild(t)
	pod2Done := make(chan error, 1)
	go func() { pod2Done <- rebuildRaceLogIndex(ctx, build.pod2) }()
	time.Sleep(500 * time.Millisecond)
	db := trySetupPostgresDB(t)
	require.NoError(t, db.Exec("SELECT pg_cancel_backend(?)", build.pid).Error)
	require.Error(t, <-build.done, "the cancelled build must fail and leave an INVALID index")

	build.release()
	require.NoError(t, <-pod2Done)
	valid, err := pgIndexValid(ctx, build.pod2, "race_logs", "idx_race_logs_v")
	require.NoError(t, err)
	require.True(t, valid)
}

// dropMatViewsForColumnDDL drops the materialized views, which select every logs column and so block
// a DROP COLUMN; setupPerfTestDB recreates them for the next test.
func dropMatViewsForColumnDDL(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, view := range append(allMatViewNames(), legacyMatViewNames...) {
		require.NoError(t, db.Exec("DROP MATERIALIZED VIEW IF EXISTS "+view+" CASCADE").Error)
	}
}

// TestIsPassthroughMigrationBoundsLockWait pins that adding is_passthrough cannot park at the head of
// the logs lock queue behind a long-running read (where every later query would wait on it): with a
// read holding the table, the migration fails fast on its own lock timeout, and succeeds once the
// read ends.
func TestIsPassthroughMigrationBoundsLockWait(t *testing.T) {
	_, db := setupPerfTestDB(t)
	dropMatViewsForColumnDDL(t, db)
	require.NoError(t, db.Exec("ALTER TABLE logs DROP COLUMN IF EXISTS is_passthrough").Error)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_is_passthrough_column").Error)

	holder := db.Begin()
	require.NoError(t, holder.Error)
	require.NoError(t, holder.Exec("SELECT 1 FROM logs LIMIT 1").Error)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	err := migrationAddIsPassthroughColumn(ctx, db, testLogger{})
	elapsed := time.Since(started)
	require.NoError(t, holder.Rollback().Error)

	require.Error(t, err, "the migration must not wait out a held table lock")
	require.Contains(t, err.Error(), "lock timeout", "it must fail on its own lock_timeout, not the caller's deadline")
	require.Less(t, elapsed, 15*time.Second)

	require.NoError(t, migrationAddIsPassthroughColumn(context.Background(), db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&Log{}, "is_passthrough"))
}

// TestIsPassthroughMigrationRollbackKeepsMarker pins that rolling the migration back does not drop
// is_passthrough: it is the only thing that tells a passthrough row stored under its inferred type
// apart from a typed request, so dropping it would silently erase that history.
func TestIsPassthroughMigrationRollbackKeepsMarker(t *testing.T) {
	_, db := setupPerfTestDB(t)
	require.NoError(t, db.Create(&Log{ID: "typed-passthrough", Timestamp: time.Now(), Object: "chat_completion", IsPassthrough: true, Provider: "openai", Status: "success"}).Error)
	dropMatViewsForColumnDDL(t, db)

	require.NoError(t, isPassthroughColumnMigration(context.Background(), testLogger{}).Rollback(db))

	require.True(t, db.Migrator().HasColumn(&Log{}, "is_passthrough"))
	var row Log
	require.NoError(t, db.First(&row, "id = ?", "typed-passthrough").Error)
	require.True(t, row.IsPassthrough)
}

// TestClientIPColumnMigration pins logs_add_client_ip_column: existing tables gain client_ip, a rerun is a no-op, and rollback drops it.
func TestClientIPColumnMigration(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "client-ip.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	for _, model := range clientIPColumnModels {
		require.True(t, db.Migrator().HasColumn(model, "client_ip"), "%T.client_ip is created", model)
		require.False(t, db.Migrator().HasColumn(model, "forwarded_for"), "%T has no forwarded_for column", model)
		require.NoError(t, db.Migrator().DropColumn(model, "client_ip"))
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_client_ip_column").Error)
	require.NoError(t, migrationAddClientIPColumn(ctx, db, testLogger{}))
	for _, model := range clientIPColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "client_ip"), "%T.client_ip is added to an existing table", model)
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_client_ip_column").Error)
	require.NoError(t, migrationAddClientIPColumn(ctx, db, testLogger{}), "a rerun over an existing column succeeds")

	require.NoError(t, clientIPColumnMigration(ctx, testLogger{}).Rollback(db))
	for _, model := range clientIPColumnModels {
		assert.False(t, db.Migrator().HasColumn(model, "client_ip"), "%T.client_ip is dropped on rollback", model)
	}
}

// TestRefuseRollbackWhileRecorded_LocksTablesOnPostgres pins that the rollback check takes the DROP COLUMN lock on every
// table before it reads, so no writer can commit a value between the check and the drop, and that a statement timeout
// bounds how long the check can hold those locks.
func TestRefuseRollbackWhileRecorded_LocksTablesOnPostgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("PostgreSQL not available")
	}
	require.NoError(t, db.AutoMigrate(clientIPColumnModels...))
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()

	_ = refuseRollbackWhileRecorded(tx, "logs_add_client_ip_column", clientIPColumnModels, "client_ip")

	var locked int64
	require.NoError(t, tx.Raw(`SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
		WHERE l.pid = pg_backend_pid() AND l.mode = 'AccessExclusiveLock' AND c.relname IN ('logs', 'mcp_tool_logs', 'relay_logs')`).Scan(&locked).Error)
	assert.EqualValues(t, 3, locked, "every table is locked against writers before its values are checked")

	// lock_timeout only bounds waiting for the locks; the scan that runs while they are held needs its own bound.
	var timeout string
	require.NoError(t, tx.Raw("SHOW statement_timeout").Scan(&timeout).Error)
	assert.Equal(t, "30s", timeout, "the recorded-value scan cannot hold the locks for longer than the statement timeout")
}

// TestClientIPColumnMigration_NonRollbackable pins that rolling logs_add_client_ip_column back is refused while any
// table holds a recorded address: the values cannot be recaptured, so the drop would delete data, not reverse a schema change.
func TestClientIPColumnMigration_NonRollbackable(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "client-ip.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	require.NoError(t, db.Create(&MCPToolLog{ID: "mcp-1", ToolName: "echo", Status: "success", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC()}).Error)
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Update("client_ip", "203.0.113.7").Error)

	err = clientIPColumnMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while client_ip holds a value")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, model := range clientIPColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "client_ip"), "%T.client_ip survives a refused rollback", model)
	}
	var stored string
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Pluck("client_ip", &stored).Error)
	assert.Equal(t, "203.0.113.7", stored)
}

// TestUserEmailColumnMigration pins logs_add_user_email_column: existing tables gain user_email, a rerun is a no-op, and rollback drops it.
func TestUserEmailColumnMigration(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "user-email.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	for _, model := range userEmailColumnModels {
		require.True(t, db.Migrator().HasColumn(model, "user_email"), "%T.user_email is created", model)
		require.NoError(t, db.Migrator().DropColumn(model, "user_email"))
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_user_email_column").Error)
	require.NoError(t, migrationAddUserEmailColumn(ctx, db, testLogger{}))
	for _, model := range userEmailColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "user_email"), "%T.user_email is added to an existing table", model)
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_user_email_column").Error)
	require.NoError(t, migrationAddUserEmailColumn(ctx, db, testLogger{}), "a rerun over existing columns succeeds")

	require.NoError(t, userEmailColumnMigration(ctx, testLogger{}).Rollback(db))
	for _, model := range userEmailColumnModels {
		assert.False(t, db.Migrator().HasColumn(model, "user_email"), "%T.user_email is dropped on rollback", model)
	}
}

func TestSafeguardsColumnMigration(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "safeguards.db")}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	db := store.db
	require.True(t, db.Migrator().HasColumn(&Log{}, "safeguards"))
	require.NoError(t, db.Migrator().DropColumn(&Log{}, "safeguards"))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_safeguards_column").Error)
	require.NoError(t, migrationAddSafeguardsColumn(ctx, db, testLogger{}))
	require.True(t, db.Migrator().HasColumn(&Log{}, "safeguards"), "added to an existing logs table")
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_safeguards_column").Error)
	require.NoError(t, migrationAddSafeguardsColumn(ctx, db, testLogger{}), "a rerun over an existing column succeeds")

	row := &Log{ID: "reviewed", Timestamp: time.Now().UTC(), Object: "responses", Provider: "openai", Model: "m", Status: "success",
		SafeguardsParsed: &LogSafeguards{Requested: true, Outcome: "flagged", ToolUses: map[string]string{"call": "flagged"}}}
	require.NoError(t, store.Create(ctx, row))
	got, err := store.FindByID(ctx, "reviewed")
	require.NoError(t, err)
	require.Equal(t, row.SafeguardsParsed, got.SafeguardsParsed)
	listed, err := store.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 5})
	require.NoError(t, err)
	require.Len(t, listed.Logs, 1)
	require.Equal(t, row.SafeguardsParsed, listed.Logs[0].SafeguardsParsed, "the list view selects the column")

	require.Error(t, safeguardsColumnMigration(ctx, testLogger{}).Rollback(db), "recorded verdicts cannot be regenerated")
	require.True(t, db.Migrator().HasColumn(&Log{}, "safeguards"))
	require.NoError(t, db.Exec("DELETE FROM logs").Error)
	require.NoError(t, safeguardsColumnMigration(ctx, testLogger{}).Rollback(db))
	require.False(t, db.Migrator().HasColumn(&Log{}, "safeguards"), "an empty column is dropped on rollback")
}

// TestUserEmailColumnMigration_NonRollbackable pins that rolling logs_add_user_email_column back is refused while any
// table holds a recorded email: the snapshot cannot be rebuilt (relay exports carry only bodies), so the drop would delete it.
func TestUserEmailColumnMigration_NonRollbackable(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "user-email.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	require.NoError(t, db.Create(&MCPToolLog{ID: "mcp-1", ToolName: "echo", Status: "success", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC()}).Error)
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Update("user_email", "ada@example.com").Error)

	err = userEmailColumnMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while user_email holds a value")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, model := range userEmailColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "user_email"), "%T.user_email survives a refused rollback", model)
	}
	var stored string
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Pluck("user_email", &stored).Error)
	assert.Equal(t, "ada@example.com", stored)
}

// TestMigrationAddRelayLogCorrelationColumns pins that a relay_logs table from before the
// correlation columns gains them and their indexes, keeps its rows, and survives a second run.
func TestMigrationAddRelayLogCorrelationColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE relay_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO relay_logs (id) VALUES (?)", "relay-existing").Error)

	ctx := context.Background()
	require.NoError(t, migrationAddRelayLogCorrelationColumns(ctx, db, testLogger{}))
	require.NoError(t, migrationAddRelayLogCorrelationColumns(ctx, db, testLogger{}), "the migration is idempotent")
	for field, index := range map[string]string{"ParentRequestID": "idx_relay_logs_parent_request_id", "AgentCorrelationID": "idx_relay_logs_agent_correlation_id"} {
		require.True(t, db.Migrator().HasColumn(&RelayLog{}, field), "missing column for %s", field)
		require.True(t, db.Migrator().HasIndex(&RelayLog{}, index), "missing index %s", index)
	}
	var count int64
	require.NoError(t, db.Table("relay_logs").Count(&count).Error)
	require.Equal(t, int64(1), count)
}

// TestMigrationAddRelayLogLargePayloadResponse pins that a relay_logs table from before the column
// gains is_large_payload_response, keeps its rows, and survives a second run.
func TestMigrationAddRelayLogLargePayloadResponse(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE relay_logs (id TEXT PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO relay_logs (id) VALUES (?)", "relay-existing").Error)
	ctx := context.Background()
	require.NoError(t, migrationAddRelayLogLargePayloadResponse(ctx, db, testLogger{}))
	require.NoError(t, migrationAddRelayLogLargePayloadResponse(ctx, db, testLogger{}), "the migration is idempotent")
	require.True(t, db.Migrator().HasColumn(&RelayLog{}, "IsLargePayloadResponse"))
	var count int64
	require.NoError(t, db.Table("relay_logs").Count(&count).Error)
	require.Equal(t, int64(1), count)
}

func TestCallerCorrelationIDColumnMigration(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "caller-correlation-id.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	require.True(t, db.Migrator().HasColumn(&AgentLog{}, "caller_correlation_id"), "the migration adds the column")
	require.True(t, db.Migrator().HasIndex(&AgentLog{}, "idx_agent_logs_caller_correlation_id"), "the migration adds the index")
	require.NoError(t, callerCorrelationIDColumnMigration(ctx, testLogger{}).Migrate(db), "the migration is idempotent")

	now := time.Now().UTC()
	caller := "task-parent"
	require.NoError(t, db.Create(&AgentLog{ID: "agent-1", Timestamp: now, CreatedAt: now, RecordKind: "request", Status: "success", AgentName: "fixture", RequestID: "req-1", CallerCorrelationID: &caller}).Error)
	err = callerCorrelationIDColumnMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while caller_correlation_id holds a value")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&AgentLog{}, "caller_correlation_id"), "caller_correlation_id survives a refused rollback")

	require.NoError(t, db.Model(&AgentLog{}).Where("id = ?", "agent-1").Update("caller_correlation_id", nil).Error)
	require.NoError(t, callerCorrelationIDColumnMigration(ctx, testLogger{}).Rollback(db), "an empty column rolls back")
	assert.False(t, db.Migrator().HasColumn(&AgentLog{}, "caller_correlation_id"))
}

func TestRoundTripIDColumnMigration_NonRollbackable(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "round-trip-id.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	require.NoError(t, db.Create(&MCPToolLog{ID: "mcp-1", ToolName: "echo", Status: "input_required", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC()}).Error)
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Update("round_trip_id", "0123456789abcdef").Error)

	err = roundTripIDColumnMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while round_trip_id holds a value")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&MCPToolLog{}, "round_trip_id"), "round_trip_id survives a refused rollback")
	var stored string
	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Pluck("round_trip_id", &stored).Error)
	assert.Equal(t, "0123456789abcdef", stored)

	require.NoError(t, db.Model(&MCPToolLog{}).Where("id = ?", "mcp-1").Update("round_trip_id", nil).Error)
	require.NoError(t, roundTripIDColumnMigration(ctx, testLogger{}).Rollback(db), "an empty column rolls back")
	assert.False(t, db.Migrator().HasColumn(&MCPToolLog{}, "round_trip_id"))
}

// TestModelRoutingColumnsMigration_NonRollbackable pins that rolling
// logs_add_model_routing_columns back is refused while any log records a
// router: that attribution cannot be recaptured, so the drop would
// delete data rather than reverse a schema change.
func TestModelRoutingColumnsMigration_NonRollbackable(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "model-routing.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	now := time.Now().UTC()
	require.NoError(t, db.Create(&Log{ID: "log-1", Timestamp: now, CreatedAt: now, Object: "chat_completion", Provider: "openai", Model: "m", Status: "success"}).Error)
	require.NoError(t, db.Model(&Log{}).Where("id = ?", "log-1").Update("model_router_name", "Support").Error)

	err = modelRoutingColumnsMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while a log records a model router")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, column := range modelRoutingColumns {
		assert.True(t, db.Migrator().HasColumn(&Log{}, column), "logs.%s survives a refused rollback", column)
	}

	require.NoError(t, db.Model(&Log{}).Where("id = ?", "log-1").Update("model_router_name", nil).Error)
	require.NoError(t, modelRoutingColumnsMigration(ctx, testLogger{}).Rollback(db), "with nothing recorded the rollback is a genuine reversal")
	assert.False(t, db.Migrator().HasColumn(&Log{}, "model_router_id"))
}

// pgRelOptions returns a table's reloptions (storage parameters), or nil when it has none.
func pgRelOptions(t *testing.T, db *gorm.DB, table string) []string {
	t.Helper()
	var opts []string
	require.NoError(t, db.Raw("SELECT unnest(reloptions) FROM pg_class WHERE oid = to_regclass(?)", table).Scan(&opts).Error)
	return opts
}

// Retention deletes rows hourly on Postgres. With the default autovacuum scale
// factor (20% dead rows) a large logs table bloats between vacuums, so the
// retention tables get per-table autovacuum settings that run vacuum after a
// small, bounded share of dead rows.
func TestMigrationTuneRetentionAutovacuum_Postgres(t *testing.T) {
	// setupRetentionPostgres recreates only logs and mcp_tool_logs, so the other
	// retention tables keep settings from an earlier run on a reused database.
	// Clear them first, or a broken migration still passes on those tables.
	if pre := trySetupPostgresDB(t); pre != nil {
		reset := "RESET (" + strings.Join(retentionAutovacuumOptionNames(), ", ") + ")"
		for _, table := range retentionAutovacuumTables {
			require.NoError(t, pre.Exec("ALTER TABLE IF EXISTS "+table+" "+reset).Error)
		}
	}

	_, db := setupRetentionPostgres(t, 0, 0)
	for _, table := range retentionAutovacuumTables {
		var exists bool
		require.NoError(t, db.Raw("SELECT to_regclass(?) IS NOT NULL", table).Scan(&exists).Error)
		require.True(t, exists, "%s is created by an earlier migration", table)
		assert.Subset(t, pgRelOptions(t, db, table), retentionAutovacuumOptions, "%s must vacuum after a bounded share of dead rows", table)
	}

	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, retentionAutovacuumMigration(context.Background(), testLogger{}).Rollback(tx))
	for _, table := range retentionAutovacuumTables {
		assert.Empty(t, pgRelOptions(t, tx, table), "rollback restores the server's autovacuum defaults on %s", table)
	}
}

// Every table the retention cleaner deletes from must get the autovacuum
// settings. Adding a retention table without tuning it fails here.
func TestRetentionAutovacuumTablesMatchCleaner(t *testing.T) {
	cleaned := make([]string, 0, len(retentionAdvisoryLockKeys))
	for table := range retentionAdvisoryLockKeys {
		cleaned = append(cleaned, table)
	}
	assert.ElementsMatch(t, cleaned, retentionAutovacuumTables)
}

// The settings are Postgres storage parameters; SQLite and MySQL skip the step.
func TestMigrationTuneRetentionAutovacuum_SQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, migrationTuneRetentionAutovacuum(context.Background(), db, testLogger{}))
}

// relay_logs.job_id becomes text, so a job id of any length fits the start and job rows; run again it
// changes nothing.
func TestMigrationRelayLogWidenJobID_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("postgres not available")
	}
	db.Exec("DROP TABLE IF EXISTS relay_logs CASCADE")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS relay_logs CASCADE") })
	require.NoError(t, db.Exec(`CREATE TABLE relay_logs (id VARCHAR(255) PRIMARY KEY, job_id VARCHAR(255))`).Error)
	require.NoError(t, db.Exec(`CREATE INDEX idx_relay_logs_job_id ON relay_logs (job_id)`).Error)
	db.Exec(`DELETE FROM migrations WHERE id = 'relay_logs_widen_job_id'`)
	long := strings.Repeat("j", 600)
	insert := `INSERT INTO relay_logs (id, job_id) VALUES (?, ?)`
	require.Error(t, db.Exec(insert, "a", long).Error, "varchar(255) refuses it before the migration")
	require.NoError(t, migrationRelayLogWidenJobID(context.Background(), db, testLogger{}))
	require.NoError(t, db.Exec(insert, "a", long).Error)
	var found int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM relay_logs WHERE job_id = ?`, long).Scan(&found).Error)
	assert.Equal(t, int64(1), found, "the row is found by its full job id")
	db.Exec(`DELETE FROM migrations WHERE id = 'relay_logs_widen_job_id'`)
	require.NoError(t, migrationRelayLogWidenJobID(context.Background(), db, testLogger{}), "running it again is a no-op")
}

// One migration adds job_debug and makes job_status text, so a status past 64 characters fits; run
// again it changes nothing.
func TestMigrationRelayLogJobColumns_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("postgres not available")
	}
	db.Exec("DROP TABLE IF EXISTS relay_logs CASCADE")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS relay_logs CASCADE") })
	require.NoError(t, db.Exec(`CREATE TABLE relay_logs (id VARCHAR(255) PRIMARY KEY, job_status VARCHAR(64))`).Error)
	db.Exec(`DELETE FROM migrations WHERE id = 'relay_logs_add_job_debug_widen_job_status'`)
	long := strings.Repeat("s", 200)
	insert := `INSERT INTO relay_logs (id, job_status) VALUES ('a', ?)`
	require.Error(t, db.Exec(insert, long).Error, "varchar(64) refuses it before the migration")
	require.NoError(t, migrationRelayLogJobColumns(context.Background(), db, testLogger{}))
	require.NoError(t, db.Exec(insert, long).Error)
	assert.True(t, db.Migrator().HasColumn(&RelayLog{}, "job_debug"), "job_debug is added in the same step")
	db.Exec(`DELETE FROM migrations WHERE id = 'relay_logs_add_job_debug_widen_job_status'`)
	require.NoError(t, migrationRelayLogJobColumns(context.Background(), db, testLogger{}), "running it again is a no-op")
}

// TestObjectStoreIDColumnMigration pins logs_add_object_store_id_column: every offloading table gains object_store_id,
// a rerun is a no-op, and rollback drops it.
func TestObjectStoreIDColumnMigration(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "object-store-id.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	for _, model := range objectStoreIDColumnModels {
		require.True(t, db.Migrator().HasColumn(model, "object_store_id"), "%T.object_store_id is created", model)
		require.NoError(t, db.Migrator().DropColumn(model, "object_store_id"))
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_object_store_id_column").Error)
	require.NoError(t, migrationAddObjectStoreIDColumn(ctx, db, testLogger{}))
	for _, model := range objectStoreIDColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "object_store_id"), "%T.object_store_id is added to an existing table", model)
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_object_store_id_column").Error)
	require.NoError(t, migrationAddObjectStoreIDColumn(ctx, db, testLogger{}), "a rerun over an existing column succeeds")

	require.NoError(t, objectStoreIDColumnMigration(ctx, testLogger{}).Rollback(db))
	for _, model := range objectStoreIDColumnModels {
		assert.False(t, db.Migrator().HasColumn(model, "object_store_id"), "%T.object_store_id is dropped on rollback", model)
	}
}

// TestObjectStoreIDColumnMigration_NonRollbackable pins that the rollback is refused while any row names a store:
// dropping the column would send that row's reads and deletes to the local bucket.
func TestObjectStoreIDColumnMigration_NonRollbackable(t *testing.T) {
	ctx := context.Background()
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "object-store-id.db")}, testLogger{})
	require.NoError(t, err)
	db := store.db
	now := time.Now().UTC()
	require.NoError(t, db.Create(&RelayLog{ID: "relay-1", RequestID: "relay-1", RelayName: "r", Status: RelayLogStatusSuccess, Timestamp: now, CreatedAt: now}).Error)
	require.NoError(t, db.Model(&RelayLog{}).Where("id = ?", "relay-1").Update("object_store_id", "eu").Error)

	err = objectStoreIDColumnMigration(ctx, testLogger{}).Rollback(db)
	require.Error(t, err, "rollback must refuse while object_store_id holds a value")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, model := range objectStoreIDColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "object_store_id"), "%T.object_store_id survives a refused rollback", model)
	}
}

// TestObjectStoreIDColumnMigration_Postgres runs the migration on Postgres tables that predate it.
func TestObjectStoreIDColumnMigration_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres not available")
	}
	ctx := context.Background()
	for _, model := range objectStoreIDColumnModels {
		require.NoError(t, db.Migrator().AutoMigrate(model))
		if db.Migrator().HasColumn(model, "object_store_id") {
			require.NoError(t, db.Migrator().DropColumn(model, "object_store_id"))
		}
	}
	require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_object_store_id_column").Error)
	require.NoError(t, migrationAddObjectStoreIDColumn(ctx, db, testLogger{}))
	for _, model := range objectStoreIDColumnModels {
		assert.True(t, db.Migrator().HasColumn(model, "object_store_id"), "%T.object_store_id is added on Postgres", model)
	}
}

// TestMigrationWidenModelRouterIDColumns_Postgres runs the step on logs tables
// shaped as before it and after it, each with the partial router index, a
// filter view that selects every column of logs, as the team, customer and
// business unit filter views do, and a filter view that names its columns.
func TestMigrationWidenModelRouterIDColumns_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("postgres not available")
	}
	const step = "logs_widen_model_router_id_columns"
	setup := func(t *testing.T, width int) {
		t.Helper()
		drop := func() {
			db.Exec("DROP MATERIALIZED VIEW IF EXISTS router_report")
			db.Exec("DROP TABLE IF EXISTS logs CASCADE")
			db.Exec("DROP TABLE IF EXISTS model_routing_suggestions CASCADE")
		}
		drop()
		t.Cleanup(drop)
		require.NoError(t, db.Exec(fmt.Sprintf(`CREATE TABLE logs (id VARCHAR(255) PRIMARY KEY, timestamp TIMESTAMP NOT NULL, team_id VARCHAR(255), model VARCHAR(255), model_router_id VARCHAR(%d))`, width)).Error)
		require.NoError(t, db.Exec(`CREATE INDEX idx_logs_model_router_id ON logs(model_router_id) WHERE model_router_id IS NOT NULL`).Error)
		require.NoError(t, db.Exec(`CREATE MATERIALIZED VIEW mv_filter_teams AS SELECT DISTINCT f.team_id AS id FROM (SELECT l.* FROM logs l) f`).Error)
		require.NoError(t, db.Exec(`CREATE MATERIALIZED VIEW mv_filter_models AS SELECT DISTINCT model FROM logs`).Error)
		require.NoError(t, db.Exec(fmt.Sprintf(`CREATE TABLE model_routing_suggestions (id VARCHAR(36) PRIMARY KEY, router_id VARCHAR(%d) NOT NULL)`, width)).Error)
		db.Exec(`DELETE FROM migrations WHERE id = ?`, step)
	}
	// Each statement the step runs, in order.
	var statements []string
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:capture_widen_statements", func(tx *gorm.DB) {
		statements = append(statements, tx.Statement.SQL.String())
	}))
	t.Cleanup(func() { _ = db.Callback().Raw().Remove("test:capture_widen_statements") })
	position := func(prefix string) int {
		for i, sql := range statements {
			if strings.HasPrefix(sql, prefix) {
				return i
			}
		}
		return -1
	}
	exists := func(kind, name string) bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = ? AND c.relkind = ?`, name, kind).Scan(&n).Error)
		return n > 0
	}
	width := func(table, column string) int64 {
		var n int64
		require.NoError(t, db.Raw(`SELECT character_maximum_length FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`, table, column).Scan(&n).Error)
		return n
	}
	long := strings.Repeat("r", 255)
	insert := `INSERT INTO logs (id, timestamp, model_router_id) VALUES (?, NOW(), ?)`

	t.Run("a column of 64 characters is widened once the index and views on it are gone", func(t *testing.T) {
		setup(t, 64)
		require.Error(t, db.Exec(insert, "before", long).Error, "varchar(64) refuses it before the migration")
		statements = nil
		require.NoError(t, migrationWidenModelRouterIDColumns(context.Background(), db, testLogger{}))

		alter := position("ALTER TABLE logs ")
		require.GreaterOrEqual(t, alter, 0, "logs is widened")
		assert.Less(t, position("DROP INDEX IF EXISTS idx_logs_model_router_id"), alter, "the partial index is dropped before the widening, which would otherwise rebuild it under the lock")
		assert.Less(t, position("DROP MATERIALIZED VIEW IF EXISTS mv_filter_teams"), alter, "the view reading the column is dropped before the widening, which it would otherwise block")
		assert.False(t, exists("i", "idx_logs_model_router_id"))
		assert.False(t, exists("m", "mv_filter_teams"), "the view upkeep makes it again after the migrations")
		assert.True(t, exists("m", "mv_filter_models"), "a view that names its columns is kept")
		assert.EqualValues(t, 255, width("logs", "model_router_id"))
		assert.EqualValues(t, 255, width("model_routing_suggestions", "router_id"))
		require.NoError(t, db.Exec(insert, "after", long).Error)
		rebuilt := false
		for _, idx := range modelRouterTimestampIndexes {
			rebuilt = rebuilt || (idx.column == "model_router_id" && idx.replaces == "idx_logs_model_router_id")
		}
		assert.True(t, rebuilt, "the background index build makes the router index again")
	})

	t.Run("a column already 255 characters wide is left as it is", func(t *testing.T) {
		setup(t, 255)
		var before, after int64
		require.NoError(t, db.Raw(`SELECT relfilenode FROM pg_class WHERE oid = to_regclass('idx_logs_model_router_id')`).Scan(&before).Error)
		statements = nil
		require.NoError(t, migrationWidenModelRouterIDColumns(context.Background(), db, testLogger{}))
		require.NoError(t, db.Raw(`SELECT relfilenode FROM pg_class WHERE oid = to_regclass('idx_logs_model_router_id')`).Scan(&after).Error)
		assert.Equal(t, before, after, "the index is kept, not rebuilt")
		assert.True(t, exists("m", "mv_filter_teams"), "the view is kept")
		assert.Negative(t, position("ALTER TABLE "), "nothing is altered")
	})

	t.Run("a view this store does not manage is left alone, and the step changes nothing", func(t *testing.T) {
		setup(t, 64)
		require.NoError(t, db.Exec(`CREATE MATERIALIZED VIEW router_report AS SELECT l.* FROM logs l`).Error)
		require.Error(t, migrationWidenModelRouterIDColumns(context.Background(), db, testLogger{}), "Postgres refuses the widening while that view reads the column")
		assert.True(t, exists("m", "router_report"))
		assert.True(t, exists("m", "mv_filter_teams"), "the step's drops roll back with it")
		assert.True(t, exists("i", "idx_logs_model_router_id"))
		assert.EqualValues(t, 64, width("logs", "model_router_id"))
	})
}

// incNumberModels is the model of each table incNumberStep covers.
var incNumberModels = map[string]any{"mcp_tool_logs": &MCPToolLog{}, "agent_logs": &AgentLog{}, "relay_logs": &RelayLog{}}

// forgetIncNumberMigrations clears the ledger rows of the inc_number steps so a test can run them again.
func forgetIncNumberMigrations(db *gorm.DB) {
	for table := range incNumberModels {
		db.Exec("DELETE FROM migrations WHERE id = ?", table+"_add_inc_number_column")
	}
}

// runIncNumberSteps runs the inc_number step of each table in order and stops at the first error.
func runIncNumberSteps(ctx context.Context, db *gorm.DB) error {
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		if err := incNumberStep(table, incNumberModels[table]).run(ctx, db, testLogger{}); err != nil {
			return err
		}
	}
	return nil
}

// TestMigrationAddIncNumberToLogTables_Postgres pins that the three log tables from before the column gain a
// nullable inc_number fed by a sequence of their own, keep their rows with a NULL number, number the rows
// written after it, survive a second run, and that the rollback takes the default, the sequence and the column
// away again.
func TestMigrationAddIncNumberToLogTables_Postgres(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("postgres not available")
	}
	drop := func() {
		for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
			db.Exec("DROP TABLE IF EXISTS " + table + " CASCADE")
		}
	}
	drop()
	t.Cleanup(drop)
	db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)")
	forgetIncNumberMigrations(db)
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		require.NoError(t, db.Exec("CREATE TABLE "+table+" (id VARCHAR(255) PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("INSERT INTO "+table+" (id) VALUES ('existing')").Error)
	}

	ctx := context.Background()
	require.NoError(t, runIncNumberSteps(ctx, db))
	forgetIncNumberMigrations(db)
	require.NoError(t, runIncNumberSteps(ctx, db), "the migration is idempotent")

	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		var sequence string
		require.NoError(t, db.Raw("SELECT COALESCE(pg_get_serial_sequence(?, 'inc_number'), '')", table).Scan(&sequence).Error)
		require.Contains(t, sequence, table+"_inc_number_seq", "the sequence is owned by the column")

		type numberedRow struct {
			ID        string
			IncNumber *int64
		}
		var existing []numberedRow
		require.NoError(t, db.Raw("SELECT id, inc_number FROM "+table+" WHERE id = 'existing'").Scan(&existing).Error)
		require.Len(t, existing, 1, "the row from before the column is kept in %s", table)
		require.Nil(t, existing[0].IncNumber, "the row from before the column has no number, and nothing was backfilled")

		require.NoError(t, db.Exec("INSERT INTO "+table+" (id) VALUES ('new1')").Error)
		require.NoError(t, db.Exec("INSERT INTO "+table+" (id) VALUES ('new2')").Error)
		var numbered []numberedRow
		require.NoError(t, db.Raw("SELECT id, inc_number FROM "+table+" WHERE id IN ('new1', 'new2') ORDER BY id").Scan(&numbered).Error)
		require.Len(t, numbered, 2)
		require.NotNil(t, numbered[0].IncNumber)
		require.NotNil(t, numbered[1].IncNumber)
		require.Positive(t, *numbered[0].IncNumber, "new1 takes a number from the sequence")
		require.Greater(t, *numbered[1].IncNumber, *numbered[0].IncNumber, "new2, inserted after new1, gets a larger number")
	}

	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		require.NoError(t, incNumberMigration(ctx, testLogger{}, table, incNumberModels[table]).Rollback(tx))
	}
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		var columns int
		require.NoError(t, tx.Raw("SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ? AND column_name = 'inc_number'", table).Scan(&columns).Error)
		require.Zero(t, columns, "rollback drops the column of %s", table)
		var sequences int
		require.NoError(t, tx.Raw("SELECT count(*) FROM pg_class WHERE relkind = 'S' AND relnamespace = to_regnamespace(current_schema()) AND relname = ?", table+"_inc_number_seq").Scan(&sequences).Error)
		require.Zero(t, sequences, "rollback drops the sequence of %s", table)
	}
}

// TestMigrationAddIncNumberToLogTables_SQLite pins that the column is added without a sequence, rows are
// kept, and a second run changes nothing. SQLite's cut uses the row id, as it does for logs.
func TestMigrationAddIncNumberToLogTables_SQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "migrations.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		require.NoError(t, db.Exec("CREATE TABLE "+table+" (id TEXT PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("INSERT INTO "+table+" (id) VALUES ('existing')").Error)
	}
	ctx := context.Background()
	require.NoError(t, runIncNumberSteps(ctx, db))
	require.NoError(t, runIncNumberSteps(ctx, db), "the migration is idempotent")
	for _, model := range []any{&MCPToolLog{}, &AgentLog{}, &RelayLog{}} {
		require.True(t, db.Migrator().HasColumn(model, "IncNumber"))
	}
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		var existing []struct {
			IncNumber *int64
		}
		require.NoError(t, db.Raw("SELECT inc_number FROM "+table+" WHERE id = 'existing'").Scan(&existing).Error)
		require.Len(t, existing, 1, "the row from before the column is kept in %s", table)
		require.Nil(t, existing[0].IncNumber, "the row from before the column has no number in %s", table)
	}
}

// TestIncNumberIndexesAreInThePerformanceBuilder pins that every log table's btree on inc_number is built by
// the background builder, which is what keeps the migration and the boot from waiting on a large table, and
// that the usage sync checks the index of each table it reads.
func TestIncNumberIndexesAreInThePerformanceBuilder(t *testing.T) {
	built := map[string]string{}
	for _, idx := range performanceIndexes {
		built[idx.name] = idx.table
		if strings.Contains(idx.sql, "(inc_number") {
			require.Contains(t, idx.sql, "CREATE INDEX CONCURRENTLY IF NOT EXISTS", idx.name)
			require.NotContains(t, idx.sql, "WHERE", "%s is not partial: the first round reads the rows without a number", idx.name)
		}
	}
	// The builder stops at the first failed index, so these go last: a failed build on logs must not block
	// the indexes of other features after it.
	for _, idx := range performanceIndexes[len(performanceIndexes)-4:] {
		require.Contains(t, idx.sql, "(inc_number", "%s is among the last four", idx.name)
	}
	// The three the sync reads walk the rows with no number by (timestamp, id), and are built gently.
	for _, idx := range performanceIndexes {
		if _, read := usageIndexes[idx.table]; read && idx.name == usageIndexes[idx.table] {
			require.Contains(t, idx.sql, "(inc_number, timestamp, id)", idx.name)
			require.Equal(t, usageIndexColumns, idx.columns, idx.name)
			require.True(t, idx.gentle, idx.name)
		}
	}
	assert.Equal(t, "logs", built["idx_logs_inc_number"])
	assert.Equal(t, "mcp_tool_logs", built["idx_mcp_logs_inc_number"])
	assert.Equal(t, "agent_logs", built["idx_agent_logs_inc_number"])
	assert.Equal(t, "relay_logs", built["idx_relay_logs_inc_number"])
	for _, source := range usageSources {
		assert.Equal(t, source.table, built[usageIndexes[source.table]], "the sync checks an index on %s", source.table)
	}
}

// TestMigrationAddIncNumberToLogTablesBoundsLockWait pins the boot behaviour on a busy table: a read that
// holds relay_logs makes the step fail on its own 5 s lock_timeout, as a lock-not-available error the step
// retry recognises, instead of queueing for the lock and stalling every query behind it. Each table is its own
// transaction, so the tables before the blocked one are already committed and hold no lock, and the blocked
// step succeeds once the read ends.
func TestMigrationAddIncNumberToLogTablesBoundsLockWait(t *testing.T) {
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("postgres not available")
	}
	drop := func() {
		for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
			db.Exec("DROP TABLE IF EXISTS " + table + " CASCADE")
		}
	}
	drop()
	t.Cleanup(drop)
	db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)")
	forgetIncNumberMigrations(db)
	for _, table := range []string{"mcp_tool_logs", "agent_logs", "relay_logs"} {
		require.NoError(t, db.Exec("CREATE TABLE "+table+" (id VARCHAR(255) PRIMARY KEY)").Error)
	}

	holder := db.Begin()
	require.NoError(t, holder.Error)
	require.NoError(t, holder.Exec("SELECT 1 FROM relay_logs LIMIT 1").Error)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	err := runIncNumberSteps(ctx, db)
	elapsed := time.Since(started)
	require.NoError(t, holder.Rollback().Error)

	require.Error(t, err, "the migration must not wait out a held table lock")
	require.True(t, postgresconn.IsLockNotAvailableError(err), "the step retry must recognise it: %v", err)
	require.Less(t, elapsed, 15*time.Second)
	require.True(t, db.Migrator().HasColumn("mcp_tool_logs", "inc_number"), "the tables before the blocked one are committed on their own")
	require.True(t, db.Migrator().HasColumn("agent_logs", "inc_number"))
	require.False(t, db.Migrator().HasColumn("relay_logs", "inc_number"))

	require.NoError(t, runIncNumberSteps(context.Background(), db))
	require.True(t, db.Migrator().HasColumn("relay_logs", "inc_number"))
}
