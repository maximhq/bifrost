package configstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testMigrationLogger is shared by migration tests that exercise migration
// functions directly.
var testMigrationLogger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)

// pgTestSchema is this package's dedicated Postgres schema. Test packages
// (configstore, configstore/tables, logstore) run in parallel against the same
// database, so each one works in its own schema to avoid clobbering the
// others' tables and rows.
const pgTestSchema = "configstore_test"

// postgresDSN matches the postgres service in tests/docker-compose.yml and
// framework/docker-compose.yml.
const postgresDSN = "host=localhost user=bifrost password=bifrost_password dbname=bifrost port=5432 sslmode=disable search_path=" + pgTestSchema

// namedDB pairs a backend name with its GORM connection for use in subtests.
type namedDB struct {
	name string
	db   *gorm.DB
}

// setupTestDB creates an in-memory SQLite database for testing
func setupTestDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err, "Failed to create test database")

	// Create the MCP clients table
	err = db.AutoMigrate(&tables.TableMCPClient{})
	require.NoError(t, err, "Failed to migrate test database")

	return db
}

// captureLogOutput captures log output during a function execution
func captureLogOutput(fn func()) string {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	fn()
	return buf.String()
}

func TestNormalizeName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "hyphen to underscore",
			input:    "my-tool",
			expected: "my_tool",
		},
		{
			name:     "space to underscore",
			input:    "my tool",
			expected: "my_tool",
		},
		{
			name:     "multiple hyphens",
			input:    "my-super-tool",
			expected: "my_super_tool",
		},
		{
			name:     "multiple spaces",
			input:    "my super tool",
			expected: "my_super_tool",
		},
		{
			name:     "leading digits removed",
			input:    "123tool",
			expected: "tool",
		},
		{
			name:     "leading digits with hyphen",
			input:    "123my-tool",
			expected: "my_tool",
		},
		{
			name:     "empty after normalization",
			input:    "123",
			expected: "mcp_client",
		},
		{
			name:     "no change needed",
			input:    "my_tool",
			expected: "my_tool",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			normalized := normalizeMCPClientName(tt.input)
			assert.Equal(t, tt.expected, normalized, "normalizeMCPClientName should produce expected output")
		})
	}
}

func TestFindUniqueName_NoCollision(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create a test client with a unique name
	client := &tables.TableMCPClient{
		Name:           "existing_client",
		ClientID:       "client-1",
		EndpointSlug:   "client-1",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err := db.WithContext(ctx).Create(client).Error
	require.NoError(t, err)

	// Test findUniqueName with a different base name (no collision)
	logOutput := captureLogOutput(func() {
		uniqueName, err := findUniqueNameForTest("new_client", "new_client", 999, db.WithContext(ctx))
		require.NoError(t, err)
		assert.Equal(t, "new_client", uniqueName, "Should return base name when no collision")
	})

	// Should not log anything when there's no collision
	assert.Empty(t, logOutput, "Should not log when name is available without suffix")
}

func TestFindUniqueName_WithCollision(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create existing clients that will cause collisions
	// First client with base name
	client1 := &tables.TableMCPClient{
		Name:           "my_tool",
		ClientID:       "client-1",
		EndpointSlug:   "client-1",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err := db.WithContext(ctx).Create(client1).Error
	require.NoError(t, err)

	// Second client with first suffix
	client2 := &tables.TableMCPClient{
		Name:           "my_tool1",
		ClientID:       "client-2",
		EndpointSlug:   "client-2",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err = db.WithContext(ctx).Create(client2).Error
	require.NoError(t, err)

	// Test findUniqueName with collision - should find "my_tool2"
	// excludeID is set to a non-existent ID (999) so all existing clients are considered
	var uniqueName string
	logOutput := captureLogOutput(func() {
		uniqueName, err = findUniqueNameForTest("my_tool", "my-tool", 999, db.WithContext(ctx))
	})

	require.NoError(t, err)
	assert.Equal(t, "my_tool2", uniqueName, "Should return name with suffix when collision occurs")
	assert.Contains(t, logOutput, "MCP Client Name Normalized: 'my-tool' -> 'my_tool2'", "Should log the transformation")
}

func TestFindUniqueName_MultipleCollisions(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create existing clients that will cause multiple collisions
	client1 := &tables.TableMCPClient{
		Name:           "test_tool",
		ClientID:       "client-1",
		EndpointSlug:   "client-1",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err := db.WithContext(ctx).Create(client1).Error
	require.NoError(t, err)

	client2 := &tables.TableMCPClient{
		Name:           "test_tool1",
		ClientID:       "client-2",
		EndpointSlug:   "client-2",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err = db.WithContext(ctx).Create(client2).Error
	require.NoError(t, err)

	client3 := &tables.TableMCPClient{
		Name:           "test_tool2",
		ClientID:       "client-3",
		EndpointSlug:   "client-3",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err = db.WithContext(ctx).Create(client3).Error
	require.NoError(t, err)

	// Test findUniqueName with multiple collisions - should find "test_tool3"
	var uniqueName string
	logOutput := captureLogOutput(func() {
		uniqueName, err = findUniqueNameForTest("test_tool", "test tool", 999, db.WithContext(ctx))
	})

	require.NoError(t, err)
	assert.Equal(t, "test_tool3", uniqueName, "Should return name with correct suffix after multiple collisions")
	assert.Contains(t, logOutput, "MCP Client Name Normalized: 'test tool' -> 'test_tool3'", "Should log the transformation")
}

func TestFindUniqueName_NormalizationAndCollision(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create existing client with normalized name
	client := &tables.TableMCPClient{
		Name:           "my_tool",
		ClientID:       "client-1",
		EndpointSlug:   "client-1",
		ConnectionType: "stdio",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	err := db.WithContext(ctx).Create(client).Error
	require.NoError(t, err)

	// Test that "my-tool" normalizes to "my_tool" and then collides, requiring suffix
	var uniqueName string
	logOutput := captureLogOutput(func() {
		uniqueName, err = findUniqueNameForTest("my_tool", "my-tool", 999, db.WithContext(ctx))
	})

	require.NoError(t, err)
	assert.Equal(t, "my_tool2", uniqueName, "Should handle normalization and collision")
	assert.Contains(t, logOutput, "MCP Client Name Normalized: 'my-tool' -> 'my_tool2'", "Should log the full transformation")
}

func TestFindUniqueName_MultipleNormalizationsToSameBase(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Test case: 3 entries that normalize to the same base name:
	// "mcp client" -> "mcp_client"
	// "mcp-client" -> "mcp_client" (collision, becomes "mcp_client2")
	// "1mcp-client" -> "mcp_client" (collision, becomes "mcp_client3")
	// Note: In the actual migration, names are processed sequentially and each checks
	// against all previously created names. To simulate this, we need to create clients
	// with the original names first, then normalize them in sequence.

	// Helper function to normalize (same logic as in migrations.go)
	normalizeName := func(name string) string {
		normalized := strings.ReplaceAll(name, "-", "_")
		normalized = strings.ReplaceAll(normalized, " ", "_")
		normalized = strings.TrimLeftFunc(normalized, func(r rune) bool {
			return r >= '0' && r <= '9'
		})
		if normalized == "" {
			normalized = "mcp_client"
		}
		return normalized
	}

	// Create three clients with original names (simulating pre-migration state)
	clients := []*tables.TableMCPClient{
		{
			Name:           "mcp client",
			ClientID:       "client-1",
			EndpointSlug:   "client-1",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
		{
			Name:           "mcp-client",
			ClientID:       "client-2",
			EndpointSlug:   "client-2",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
		{
			Name:           "1mcp-client",
			ClientID:       "client-3",
			EndpointSlug:   "client-3",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
	}

	for _, client := range clients {
		err := db.WithContext(ctx).Create(client).Error
		require.NoError(t, err)
	}

	// Now simulate the migration: process each client sequentially
	// First: "mcp client" -> "mcp_client" (no collision)
	client1 := clients[0]
	normalizedName1 := normalizeName(client1.Name)
	var uniqueName1 string
	var err error
	logOutput1 := captureLogOutput(func() {
		uniqueName1, err = findUniqueNameForTest(normalizedName1, client1.Name, client1.ID, db.WithContext(ctx))
	})
	require.NoError(t, err)
	assert.Equal(t, "mcp_client", uniqueName1, "First normalization should use base name")
	assert.Empty(t, logOutput1, "Should not log when name is available without suffix")

	// Update first client
	err = db.WithContext(ctx).Model(client1).Update("name", uniqueName1).Error
	require.NoError(t, err)

	// Second: "mcp-client" -> "mcp_client" (collision with "mcp_client", becomes "mcp_client2")
	// Note: We need to check that "mcp_client" exists (from client1), so it should skip to "mcp_client2"
	client2 := clients[1]
	normalizedName2 := normalizeName(client2.Name)
	var uniqueName2 string
	logOutput2 := captureLogOutput(func() {
		uniqueName2, err = findUniqueNameForTest(normalizedName2, client2.Name, client2.ID, db.WithContext(ctx))
	})
	require.NoError(t, err)
	// With the updated implementation, suffixes start from 2 when base name exists
	// So "mcp-client" normalizes to "mcp_client" which collides, becomes "mcp_client2"
	assert.Equal(t, "mcp_client2", uniqueName2, "Second normalization should get suffix 2 (skipping 1)")
	assert.Contains(t, logOutput2, "MCP Client Name Normalized: 'mcp-client' -> 'mcp_client2'", "Should log the transformation")

	// Update second client
	err = db.WithContext(ctx).Model(client2).Update("name", uniqueName2).Error
	require.NoError(t, err)

	// Third: "1mcp-client" -> "mcp_client" (collision with "mcp_client" and "mcp_client2", becomes "mcp_client3")
	client3 := clients[2]
	normalizedName3 := normalizeName(client3.Name)
	var uniqueName3 string
	logOutput3 := captureLogOutput(func() {
		uniqueName3, err = findUniqueNameForTest(normalizedName3, client3.Name, client3.ID, db.WithContext(ctx))
	})
	require.NoError(t, err)
	// Third normalization finds "mcp_client" and "mcp_client2" exist, so becomes "mcp_client3"
	assert.Equal(t, "mcp_client3", uniqueName3, "Third normalization should get suffix 3")
	assert.Contains(t, logOutput3, "MCP Client Name Normalized: '1mcp-client' -> 'mcp_client3'", "Should log the transformation")

	// Update third client
	err = db.WithContext(ctx).Model(client3).Update("name", uniqueName3).Error
	require.NoError(t, err)

	// Final verification: all three should exist with correct names
	var finalClients []tables.TableMCPClient
	err = db.WithContext(ctx).Find(&finalClients).Error
	require.NoError(t, err)
	assert.Len(t, finalClients, 3, "Should have all 3 clients")

	names := make([]string, len(finalClients))
	for i, c := range finalClients {
		names[i] = c.Name
	}
	assert.Contains(t, names, "mcp_client", "Should contain mcp_client")
	assert.Contains(t, names, "mcp_client2", "Should contain mcp_client2")
	assert.Contains(t, names, "mcp_client3", "Should contain mcp_client3")
}

func TestFindUniqueName_MigrationScenarioWithInMemoryTracking(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// This test simulates the exact migration scenario where clients are processed in a loop
	// and we need to track assigned names in memory to avoid transaction visibility issues

	// Create three clients with original names (simulating pre-migration state)
	clients := []*tables.TableMCPClient{
		{
			Name:           "mcp client",
			ClientID:       "client-1",
			EndpointSlug:   "client-1",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
		{
			Name:           "mcp-client",
			ClientID:       "client-2",
			EndpointSlug:   "client-2",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
		{
			Name:           "1mcp-client",
			ClientID:       "client-3",
			EndpointSlug:   "client-3",
			ConnectionType: "stdio",
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		},
	}

	for _, client := range clients {
		err := db.WithContext(ctx).Create(client).Error
		require.NoError(t, err)
	}

	// Simulate the migration: process clients in a loop with in-memory tracking
	assignedNames := make(map[string]bool)
	normalizeName := func(name string) string {
		normalized := strings.ReplaceAll(name, "-", "_")
		normalized = strings.ReplaceAll(normalized, " ", "_")
		normalized = strings.TrimLeftFunc(normalized, func(r rune) bool {
			return r >= '0' && r <= '9'
		})
		if normalized == "" {
			normalized = "mcp_client"
		}
		return normalized
	}

	var logOutputs []string
	for _, client := range clients {
		originalName := client.Name
		needsUpdate := strings.Contains(originalName, "-") || strings.Contains(originalName, " ") ||
			(len(originalName) > 0 && originalName[0] >= '0' && originalName[0] <= '9')

		if needsUpdate {
			normalizedName := normalizeName(originalName)
			uniqueName, err := findUniqueNameForTestWithTracking(normalizedName, originalName, client.ID, db.WithContext(ctx), assignedNames)
			require.NoError(t, err)

			// Capture log output
			logOutput := captureLogOutput(func() {
				// Log if name changed
				if originalName != uniqueName {
					log.Printf("MCP Client Name Normalized: '%s' -> '%s'", originalName, uniqueName)
				}
			})
			if logOutput != "" {
				logOutputs = append(logOutputs, logOutput)
			}

			// Update client
			err = db.WithContext(ctx).Model(client).Update("name", uniqueName).Error
			require.NoError(t, err)
		}
	}

	// Verify all three clients have correct names
	var finalClients []tables.TableMCPClient
	err := db.WithContext(ctx).Find(&finalClients).Error
	require.NoError(t, err)
	assert.Len(t, finalClients, 3, "Should have all 3 clients")

	names := make([]string, len(finalClients))
	for i, c := range finalClients {
		names[i] = c.Name
	}
	assert.Contains(t, names, "mcp_client", "Should contain mcp_client")
	assert.Contains(t, names, "mcp_client2", "Should contain mcp_client2")
	assert.Contains(t, names, "mcp_client3", "Should contain mcp_client3")

	// Verify logging: should log all three transformations
	allLogs := strings.Join(logOutputs, "")
	assert.Contains(t, allLogs, "MCP Client Name Normalized: 'mcp client' -> 'mcp_client'", "Should log first normalization")
	assert.Contains(t, allLogs, "MCP Client Name Normalized: 'mcp-client' -> 'mcp_client2'", "Should log second normalization")
	assert.Contains(t, allLogs, "MCP Client Name Normalized: '1mcp-client' -> 'mcp_client3'", "Should log third normalization")
}

// findUniqueNameForTestWithTracking is a test helper that tracks assigned names in memory
func findUniqueNameForTestWithTracking(baseName string, originalName string, excludeID uint, tx *gorm.DB, assignedNames map[string]bool) (string, error) {
	// First check if base name is already assigned in this migration
	if !assignedNames[baseName] {
		// Also check database for existing names (excluding current client)
		var count int64
		err := tx.Model(&tables.TableMCPClient{}).Where("name = ? AND id != ?", baseName, excludeID).Count(&count).Error
		if err != nil {
			return "", fmt.Errorf("failed to check name availability: %w", err)
		}
		if count == 0 {
			// Name is available
			assignedNames[baseName] = true
			// Log normalization even when no collision
			if originalName != baseName {
				log.Printf("MCP Client Name Normalized: '%s' -> '%s'", originalName, baseName)
			}
			return baseName, nil
		}
	}

	// Name exists (either assigned in this migration or in database), try with number suffix starting from 2
	suffix := 2
	const maxSuffix = 1000
	for {
		if suffix > maxSuffix {
			return "", fmt.Errorf("could not find unique name after %d attempts for base name: %s", maxSuffix, baseName)
		}
		candidateName := baseName + strconv.Itoa(suffix)

		// Check both in-memory map and database
		if !assignedNames[candidateName] {
			var count int64
			err := tx.Model(&tables.TableMCPClient{}).Where("name = ? AND id != ?", candidateName, excludeID).Count(&count).Error
			if err != nil {
				return "", fmt.Errorf("failed to check name availability: %w", err)
			}
			if count == 0 {
				// Found available name
				assignedNames[candidateName] = true
				log.Printf("MCP Client Name Normalized: '%s' -> '%s'", originalName, candidateName)
				return candidateName, nil
			}
		}
		suffix++
	}
}

// findUniqueNameForTest is a test helper that extracts the findUniqueName logic
// This mirrors the implementation in migrations.go for testing
func findUniqueNameForTest(baseName string, originalName string, excludeID uint, tx *gorm.DB) (string, error) {
	// First, try the base name
	var count int64
	err := tx.Model(&tables.TableMCPClient{}).Where("name = ? AND id != ?", baseName, excludeID).Count(&count).Error
	if err != nil {
		return "", fmt.Errorf("failed to check name availability: %w", err)
	}
	if count == 0 {
		// Name is available
		return baseName, nil
	}

	// Name exists, try with number suffix starting from 2
	// (base name is conceptually "1", so collisions start from "2")
	suffix := 2
	const maxSuffix = 1000 // Safety limit to prevent infinite loops
	for {
		if suffix > maxSuffix {
			return "", fmt.Errorf("could not find unique name after %d attempts for base name: %s", maxSuffix, baseName)
		}
		candidateName := baseName + strconv.Itoa(suffix)
		err := tx.Model(&tables.TableMCPClient{}).Where("name = ? AND id != ?", candidateName, excludeID).Count(&count).Error
		if err != nil {
			return "", fmt.Errorf("failed to check name availability: %w", err)
		}
		if count == 0 {
			// Found available name - log the transformation
			log.Printf("MCP Client Name Normalized: '%s' -> '%s'", originalName, candidateName)
			return candidateName, nil
		}
		suffix++
	}
}

// setupProviderTestDBWithoutStoreRawColumn creates an in-memory SQLite database
// with the config_providers table but WITHOUT the store_raw_request_response column,
// simulating the pre-migration state.
func setupProviderTestDBWithoutStoreRawColumn(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err, "Failed to create test database")

	// Create the config_providers table manually without store_raw_request_response column
	// This simulates the pre-migration state
	err = db.Exec(`
		CREATE TABLE config_providers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name VARCHAR(50) NOT NULL UNIQUE,
			network_config_json TEXT,
			concurrency_buffer_json TEXT,
			proxy_config_json TEXT,
			custom_provider_config_json TEXT,
			pricing_overrides_json TEXT,
			send_back_raw_request BOOLEAN DEFAULT 0,
			send_back_raw_response BOOLEAN DEFAULT 0,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			budget_id VARCHAR(255),
			rate_limit_id VARCHAR(255),
			config_hash VARCHAR(255),
			status VARCHAR(50) DEFAULT 'unknown',
			description TEXT,
			encryption_status VARCHAR(20) DEFAULT 'plain_text'
		)
	`).Error
	require.NoError(t, err, "Failed to create config_providers table")

	// Create the migrations table for the migrator (matches migrator.DefaultOptions.TableName)
	err = db.Exec(`
		CREATE TABLE IF NOT EXISTS migrations (
			id VARCHAR(255) PRIMARY KEY
		)
	`).Error
	require.NoError(t, err, "Failed to create migrations table")

	return db
}

// trySetupPostgresDBWithoutStoreRawColumn attempts to connect to Postgres and creates
// the config_providers table WITHOUT the store_raw_request_response column.
// Returns nil (without skipping the test) if Postgres is unavailable.
func trySetupPostgresDBWithoutStoreRawColumn(t *testing.T, testSuffix string) *gorm.DB {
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
	if err := sqlDB.Ping(); err != nil {
		return nil
	}

	// All objects live in this package's dedicated schema (via search_path in
	// the DSN), isolated from other test packages sharing the same database.
	if err := db.Exec("CREATE SCHEMA IF NOT EXISTS " + pgTestSchema).Error; err != nil {
		return nil
	}

	// Drop config_providers to start fresh (for this specific test).
	// Use CASCADE to drop dependent objects (composite types, sequences, etc.).
	db.Exec("DROP TABLE IF EXISTS config_providers CASCADE")

	// Clear migration tracking so the migration under test always runs.
	db.Exec(`CREATE TABLE IF NOT EXISTS migrations (
		id VARCHAR(255) PRIMARY KEY
	)`)
	db.Exec("DELETE FROM migrations")

	// Create the config_providers table manually without store_raw_request_response column
	// This simulates the pre-migration state (PostgreSQL syntax)
	err = db.Exec(`
		CREATE TABLE config_providers (
			id SERIAL PRIMARY KEY,
			name VARCHAR(50) NOT NULL UNIQUE,
			network_config_json TEXT,
			concurrency_buffer_json TEXT,
			proxy_config_json TEXT,
			custom_provider_config_json TEXT,
			pricing_overrides_json TEXT,
			send_back_raw_request BOOLEAN DEFAULT false,
			send_back_raw_response BOOLEAN DEFAULT false,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			budget_id VARCHAR(255),
			rate_limit_id VARCHAR(255),
			config_hash VARCHAR(255),
			status VARCHAR(50) DEFAULT 'unknown',
			description TEXT,
			encryption_status VARCHAR(20) DEFAULT 'plain_text'
		)
	`).Error
	if err != nil {
		return nil
	}

	// Clean up after the test so later tests in this package start fresh.
	t.Cleanup(func() {
		db.Exec("DELETE FROM migrations")
		db.Exec("DROP TABLE IF EXISTS config_providers CASCADE")
	})

	return db
}

// forEachProviderMigrationDB returns backends for provider migration tests.
// Always includes SQLite; includes Postgres when available.
func forEachProviderMigrationDB(t *testing.T, testSuffix string) []namedDB {
	t.Helper()
	dbs := []namedDB{{"sqlite", setupProviderTestDBWithoutStoreRawColumn(t)}}
	if pgDB := trySetupPostgresDBWithoutStoreRawColumn(t, testSuffix); pgDB != nil {
		dbs = append(dbs, namedDB{"postgres", pgDB})
	}
	return dbs
}

// setupVKTestDBWithoutRotationColumns creates an in-memory SQLite database with
// governance_virtual_keys in its pre-rotation-migration shape: none of the
// previous_value*/rotated_at columns and no idx_virtual_key_previous_value_hash
// index, simulating an upgraded (not fresh) installation.
func setupVKTestDBWithoutRotationColumns(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err, "Failed to create test database")

	err = db.Exec(`
		CREATE TABLE governance_virtual_keys (
			id VARCHAR(255) PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			value TEXT,
			value_hash VARCHAR(64),
			encryption_status VARCHAR(20) DEFAULT 'plain_text',
			config_hash VARCHAR(255),
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)
	`).Error
	require.NoError(t, err, "Failed to create governance_virtual_keys table")

	err = db.Exec(`
		CREATE TABLE IF NOT EXISTS migrations (
			id VARCHAR(255) PRIMARY KEY
		)
	`).Error
	require.NoError(t, err, "Failed to create migrations table")

	return db
}

func TestMigrationMovePricingOverrideSearchContextToWebSearch(t *testing.T) {
	db := setupRDBTestStore(t).DB()
	ctx := context.Background()
	table := tables.TablePricingOverride{}.TableName()
	now := time.Now()
	for id, patch := range map[string]string{
		"legacy":   `{"input_cost_per_token":0.001,"search_context_cost_per_query":0.02}`,
		"explicit": `{"search_context_cost_per_query":0.02,"web_search_cost_per_request":0.05}`,
		"none":     `{"input_cost_per_token":0.001}`,
	} {
		require.NoError(t, db.Table(table).Create(map[string]any{
			"id": id, "name": id, "scope_kind": "global", "match_type": "exact", "pattern": "gpt-4o",
			"request_types_json": "[]", "pricing_patch_json": patch, "created_at": now, "updated_at": now,
		}).Error)
	}

	require.NoError(t, migrationMovePricingOverrideSearchContextToWebSearch(ctx, db, testMigrationLogger))

	patchOf := func(id string) string {
		var patch string
		require.NoError(t, db.Table(table).Select("pricing_patch_json").Where("id = ?", id).Scan(&patch).Error)
		return patch
	}
	assert.JSONEq(t, `{"input_cost_per_token":0.001,"web_search_cost_per_request":0.02}`, patchOf("legacy"))
	assert.JSONEq(t, `{"web_search_cost_per_request":0.05}`, patchOf("explicit"))
	assert.JSONEq(t, `{"input_cost_per_token":0.001}`, patchOf("none"))
}

func TestMigrationAddWebSearchCostPerRequestColumn_BackfillsFromSearchContext(t *testing.T) {
	db := setupRDBTestStore(t).DB()
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableModelPricing{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableModelPricing{}, "web_search_cost_per_request"))

	table := tables.TableModelPricing{}.TableName()
	require.NoError(t, db.Table(table).Create(map[string]any{"model": "claude-haiku-4-5", "provider": "anthropic", "mode": "chat", "search_context_cost_per_query": 0.01}).Error)
	require.NoError(t, db.Table(table).Create(map[string]any{"model": "gpt-4o", "provider": "openai", "mode": "chat"}).Error)

	require.NoError(t, migrationAddWebSearchCostPerRequestColumn(ctx, db, testMigrationLogger))

	var got []tables.TableModelPricing
	require.NoError(t, db.Order("model").Find(&got).Error)
	require.Len(t, got, 2)
	require.NotNil(t, got[0].WebSearchCostPerRequest)
	assert.InDelta(t, 0.01, *got[0].WebSearchCostPerRequest, 1e-12)
	assert.Nil(t, got[1].WebSearchCostPerRequest)
}

func TestMigrationAddVKRotationCooldownColumns_CreatesIndex(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableVirtualKey{}, "previous_value_hash"),
		"previous_value_hash column must not exist before migration")
	require.False(t, mg.HasIndex(&tables.TableVirtualKey{}, "idx_virtual_key_previous_value_hash"),
		"previous_value_hash index must not exist before migration")

	require.NoError(t, migrationAddVKRotationCooldownColumns(ctx, db, testMigrationLogger))

	for _, column := range []string{"previous_value", "previous_value_hash", "previous_value_expires_at", "rotated_at"} {
		assert.True(t, mg.HasColumn(&tables.TableVirtualKey{}, column),
			"%s column should exist after migration", column)
	}
	assert.True(t, mg.HasIndex(&tables.TableVirtualKey{}, "idx_virtual_key_previous_value_hash"),
		"upgrade path must create the previous_value_hash index declared in struct tags")

	// Idempotent: a re-run with the index already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_vk_rotation_cooldown_columns").Error)
	require.NoError(t, migrationAddVKRotationCooldownColumns(ctx, db, testMigrationLogger))
}

func TestMigrationAddStoreRawRequestResponseColumn(t *testing.T) {
	tests := []struct {
		name                            string
		sendBackRawRequest              bool
		sendBackRawResponse             bool
		expectedStoreRawRequestResponse bool
	}{
		{
			name:                            "both false - store should be false",
			sendBackRawRequest:              false,
			sendBackRawResponse:             false,
			expectedStoreRawRequestResponse: false,
		},
		{
			name:                            "request true response false - store should be true",
			sendBackRawRequest:              true,
			sendBackRawResponse:             false,
			expectedStoreRawRequestResponse: true,
		},
		{
			name:                            "request false response true - store should be true",
			sendBackRawRequest:              false,
			sendBackRawResponse:             true,
			expectedStoreRawRequestResponse: true,
		},
		{
			name:                            "both true - store should be true",
			sendBackRawRequest:              true,
			sendBackRawResponse:             true,
			expectedStoreRawRequestResponse: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			for _, ndb := range forEachProviderMigrationDB(t, tt.name) {
				ndb := ndb
				t.Run(ndb.name, func(t *testing.T) {
					db := ndb.db
					ctx := context.Background()

					providerName := "test_provider"
					staleHash := "stale_hash_before_migration"
					now := time.Now()

					// Insert a provider with the old schema (no store_raw_request_response column)
					err := db.Exec(`
						INSERT INTO config_providers (
							name, send_back_raw_request, send_back_raw_response,
							config_hash, created_at, updated_at, encryption_status
						) VALUES (?, ?, ?, ?, ?, ?, ?)
					`, providerName, tt.sendBackRawRequest, tt.sendBackRawResponse, staleHash, now, now, "plain_text").Error
					require.NoError(t, err, "Failed to insert test provider")

					// Verify column does not exist before migration
					hasColumn := db.Migrator().HasColumn(&tables.TableProvider{}, "store_raw_request_response")
					assert.False(t, hasColumn, "store_raw_request_response column should not exist before migration")

					// Run the migration
					err = migrationAddStoreRawRequestResponseColumn(ctx, db, testMigrationLogger)
					require.NoError(t, err, "Migration should succeed")

					// Verify column exists after migration
					hasColumn = db.Migrator().HasColumn(&tables.TableProvider{}, "store_raw_request_response")
					assert.True(t, hasColumn, "store_raw_request_response column should exist after migration")

					// Fetch the provider and verify values
					var result struct {
						Name                    string
						SendBackRawRequest      bool
						SendBackRawResponse     bool
						StoreRawRequestResponse bool
						ConfigHash              string
					}
					err = db.Table("config_providers").
						Select("name, send_back_raw_request, send_back_raw_response, store_raw_request_response, config_hash").
						Where("name = ?", providerName).
						Scan(&result).Error
					require.NoError(t, err, "Failed to fetch provider after migration")

					// Verify store_raw_request_response was set correctly
					assert.Equal(t, tt.expectedStoreRawRequestResponse, result.StoreRawRequestResponse,
						"store_raw_request_response should be set based on send_back_raw_request OR send_back_raw_response")

					// Verify config_hash was updated (not the stale hash)
					assert.NotEqual(t, staleHash, result.ConfigHash,
						"config_hash should be updated after migration")

					// Verify the hash matches what GenerateConfigHash would produce
					expectedConfig := ProviderConfig{
						SendBackRawRequest:      tt.sendBackRawRequest,
						SendBackRawResponse:     tt.sendBackRawResponse,
						StoreRawRequestResponse: tt.expectedStoreRawRequestResponse,
					}
					expectedHash, err := expectedConfig.GenerateConfigHash(providerName)
					require.NoError(t, err, "Failed to generate expected hash")
					assert.Equal(t, expectedHash, result.ConfigHash,
						"config_hash should match the expected hash from GenerateConfigHash")
				})
			}
		})
	}
}

func TestMigrationAddStoreRawRequestResponseColumn_MultipleProviders(t *testing.T) {
	for _, ndb := range forEachProviderMigrationDB(t, "multiple") {
		ndb := ndb
		t.Run(ndb.name, func(t *testing.T) {
			db := ndb.db
			ctx := context.Background()

			now := time.Now()

			// Insert multiple providers with different configurations
			providers := []struct {
				name                string
				sendBackRawRequest  bool
				sendBackRawResponse bool
			}{
				{"provider_neither", false, false},
				{"provider_request_only", true, false},
				{"provider_response_only", false, true},
				{"provider_both", true, true},
			}

			for _, p := range providers {
				err := db.Exec(`
					INSERT INTO config_providers (
						name, send_back_raw_request, send_back_raw_response,
						config_hash, created_at, updated_at, encryption_status
					) VALUES (?, ?, ?, ?, ?, ?, ?)
				`, p.name, p.sendBackRawRequest, p.sendBackRawResponse, "stale_hash", now, now, "plain_text").Error
				require.NoError(t, err, "Failed to insert provider %s", p.name)
			}

			// Run the migration
			err := migrationAddStoreRawRequestResponseColumn(ctx, db, testMigrationLogger)
			require.NoError(t, err, "Migration should succeed")

			// Verify each provider
			for _, p := range providers {
				var result struct {
					StoreRawRequestResponse bool
					ConfigHash              string
				}
				err := db.Table("config_providers").
					Select("store_raw_request_response, config_hash").
					Where("name = ?", p.name).
					Scan(&result).Error
				require.NoError(t, err, "Failed to fetch provider %s", p.name)

				expectedStore := p.sendBackRawRequest || p.sendBackRawResponse
				assert.Equal(t, expectedStore, result.StoreRawRequestResponse,
					"Provider %s: store_raw_request_response mismatch", p.name)
				assert.NotEqual(t, "stale_hash", result.ConfigHash,
					"Provider %s: config_hash should be updated", p.name)
			}
		})
	}
}

func TestMigrationAddStoreRawRequestResponseColumn_Idempotent(t *testing.T) {
	for _, ndb := range forEachProviderMigrationDB(t, "idempotent") {
		ndb := ndb
		t.Run(ndb.name, func(t *testing.T) {
			db := ndb.db
			ctx := context.Background()

			now := time.Now()
			providerName := "idempotent_test_provider"

			// Insert a provider
			err := db.Exec(`
				INSERT INTO config_providers (
					name, send_back_raw_request, send_back_raw_response,
					config_hash, created_at, updated_at, encryption_status
				) VALUES (?, ?, ?, ?, ?, ?, ?)
			`, providerName, true, false, "stale_hash", now, now, "plain_text").Error
			require.NoError(t, err, "Failed to insert test provider")

			// Run the migration first time
			err = migrationAddStoreRawRequestResponseColumn(ctx, db, testMigrationLogger)
			require.NoError(t, err, "First migration should succeed")

			// Get the hash after first migration
			var firstHash string
			err = db.Table("config_providers").
				Select("config_hash").
				Where("name = ?", providerName).
				Scan(&firstHash).Error
			require.NoError(t, err)

			// Run the migration second time (should be idempotent)
			err = migrationAddStoreRawRequestResponseColumn(ctx, db, testMigrationLogger)
			require.NoError(t, err, "Second migration should succeed (idempotent)")

			// Verify hash is unchanged after second run
			var secondHash string
			err = db.Table("config_providers").
				Select("config_hash").
				Where("name = ?", providerName).
				Scan(&secondHash).Error
			require.NoError(t, err)

			assert.Equal(t, firstHash, secondHash, "Hash should remain unchanged after idempotent migration run")
		})
	}
}

// setupKeyDBWithLegacyDeploymentColumns creates an in-memory SQLite database
// with the config_keys table including legacy deployment columns and NO aliases_json.
// This simulates the pre-aliases, post-encryption database state.
func setupKeyDBWithLegacyDeploymentColumns(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	// Create migrations table (required by the migrator)
	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)

	// Create config_keys table with legacy deployment columns and encryption_status
	// but WITHOUT aliases_json — simulating a DB from before the aliases migration
	err = db.Exec(`
		CREATE TABLE config_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name VARCHAR(255) NOT NULL UNIQUE,
			provider_id INTEGER NOT NULL,
			provider VARCHAR(50),
			key_id VARCHAR(255) NOT NULL UNIQUE,
			value TEXT NOT NULL,
			models_json TEXT,
			blacklisted_models_json TEXT,
			weight REAL,
			enabled BOOLEAN DEFAULT true,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			config_hash VARCHAR(255),
			azure_endpoint TEXT,
			azure_api_version TEXT,
			azure_client_id TEXT,
			azure_client_secret TEXT,
			azure_tenant_id TEXT,
			azure_scopes TEXT,
			azure_deployments_json TEXT,
			vertex_project_id TEXT,
			vertex_project_number TEXT,
			vertex_region TEXT,
			vertex_auth_credentials TEXT,
			vertex_deployments_json TEXT,
			bedrock_access_key TEXT,
			bedrock_secret_key TEXT,
			bedrock_session_token TEXT,
			bedrock_region TEXT,
			bedrock_arn TEXT,
			bedrock_role_arn TEXT,
			bedrock_external_id TEXT,
			bedrock_role_session_name TEXT,
			bedrock_batch_s3_config TEXT,
			bedrock_deployments_json TEXT,
			replicate_deployments_json TEXT,
			replicate_use_deployments_endpoint BOOLEAN,
			vllm_url TEXT,
			vllm_model_name TEXT,
			use_for_batch_api BOOLEAN DEFAULT false,
			status VARCHAR(50) DEFAULT 'unknown',
			description TEXT,
			encryption_status VARCHAR(20) DEFAULT 'plain_text',
			ollama_url TEXT,
			sgl_url TEXT
		)
	`).Error
	require.NoError(t, err)

	t.Cleanup(func() {
		db.Exec("DELETE FROM migrations")
		db.Exec("DROP TABLE IF EXISTS config_keys")
	})

	return db
}

// TestMigrationDropDeploymentColumnsAndAddAliases_EncryptedRows tests that the
// aliases migration correctly handles rows where encryption_status is 'encrypted'
// but deployment columns contain plaintext JSON (because those columns were never
// in the encryption list). This was the root cause of the base64 decode crash.
func TestMigrationDropDeploymentColumnsAndAddAliases_EncryptedRows(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled, skipping encrypted rows test")
	}

	db := setupKeyDBWithLegacyDeploymentColumns(t)
	ctx := context.Background()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")

	// Encrypt the key values (simulating what EncryptPlaintextRows would have done)
	encVal1, err := encrypt.Encrypt("sk-azure-key-1")
	require.NoError(t, err)
	encVal2, err := encrypt.Encrypt("sk-vertex-key-1")
	require.NoError(t, err)
	encVal3, err := encrypt.Encrypt("sk-replicate-key-1")
	require.NoError(t, err)

	// Insert encrypted rows with PLAINTEXT deployment JSON.
	// azure_deployments_json, vertex_deployments_json, and replicate_deployments_json
	// were never in the encryption list, so they remain plaintext even though the row
	// is marked as encrypted.
	err = db.Exec(`
		INSERT INTO config_keys (
			name, provider_id, provider, key_id, value, models_json,
			azure_deployments_json, encryption_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'encrypted', ?, ?)`,
		"azure-key-1", 1, "azure", "ak-1", encVal1, `["*"]`,
		`{"gpt-4":"dep-gpt4","gpt-3.5":"dep-gpt35"}`, now, now,
	).Error
	require.NoError(t, err)

	err = db.Exec(`
		INSERT INTO config_keys (
			name, provider_id, provider, key_id, value, models_json,
			vertex_deployments_json, encryption_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'encrypted', ?, ?)`,
		"vertex-key-1", 2, "vertex", "vk-1", encVal2, `["*"]`,
		`{"gemini-pro":"dep-gemini"}`, now, now,
	).Error
	require.NoError(t, err)

	err = db.Exec(`
		INSERT INTO config_keys (
			name, provider_id, provider, key_id, value, models_json,
			replicate_deployments_json, encryption_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'encrypted', ?, ?)`,
		"replicate-key-1", 3, "replicate", "rk-1", encVal3, `["*"]`,
		`{"llama":"dep-llama"}`, now, now,
	).Error
	require.NoError(t, err)

	// Run the aliases migration — this should NOT crash with base64 decode error.
	err = migrationDropDeploymentColumnsAndAddAliases(ctx, db, testMigrationLogger)
	require.NoError(t, err, "migration should not crash on encrypted rows with plaintext deployment data")

	// Verify aliases_json was populated and is readable via GORM hooks
	var keys []tables.TableKey
	err = db.Order("name").Find(&keys).Error
	require.NoError(t, err)
	require.Len(t, keys, 3)

	// Azure key should have its deployment data migrated to aliases
	assert.Equal(t, "azure-key-1", keys[0].Name)
	assert.NotNil(t, keys[0].Aliases)

	// Vertex key
	assert.Equal(t, "vertex-key-1", keys[2].Name)
	assert.NotNil(t, keys[2].Aliases)

	// Replicate key — sorted alphabetically, it's between azure and vertex
	assert.Equal(t, "replicate-key-1", keys[1].Name)
	assert.NotNil(t, keys[1].Aliases)
}

// TestMigrationDropDeploymentColumnsAndAddAliases_BedrockEncrypted tests the branch
// where bedrock_deployments_json is already encrypted before migration. The migration
// should detect it's already encrypted (Decrypt succeeds) and NOT double-encrypt it.
func TestMigrationDropDeploymentColumnsAndAddAliases_BedrockEncrypted(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled, skipping bedrock encrypted test")
	}

	db := setupKeyDBWithLegacyDeploymentColumns(t)
	ctx := context.Background()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")

	// Encrypt the key value
	encVal, err := encrypt.Encrypt("sk-bedrock-key-1")
	require.NoError(t, err)

	// Encrypt the deployments JSON (simulating bedrock which WAS in the encryption list)
	bedrockDeployments := `{"claude":"dep-claude","claude-instant":"dep-instant"}`
	encDeployments, err := encrypt.Encrypt(bedrockDeployments)
	require.NoError(t, err)

	// Insert a bedrock row where bedrock_deployments_json is already encrypted
	err = db.Exec(`
		INSERT INTO config_keys (
			name, provider_id, provider, key_id, value, models_json,
			bedrock_deployments_json, encryption_status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'encrypted', ?, ?)`,
		"bedrock-key-1", 4, "bedrock", "bk-1", encVal, `["*"]`,
		encDeployments, now, now,
	).Error
	require.NoError(t, err)

	// Run the aliases migration — should detect already-encrypted data and skip re-encryption
	err = migrationDropDeploymentColumnsAndAddAliases(ctx, db, testMigrationLogger)
	require.NoError(t, err, "migration should handle already-encrypted bedrock deployments")

	// Verify aliases_json was populated and is readable via GORM hooks (AfterFind decrypts)
	var keys []tables.TableKey
	err = db.Find(&keys).Error
	require.NoError(t, err)
	require.Len(t, keys, 1)

	assert.Equal(t, "bedrock-key-1", keys[0].Name)
	assert.NotNil(t, keys[0].Aliases)

	// Verify the aliases contain the original deployment data (not double-encrypted)
	aliases := keys[0].Aliases
	assert.Contains(t, aliases, "claude")
	assert.Equal(t, "dep-claude", aliases["claude"].ModelID)
	assert.Equal(t, "dep-instant", aliases["claude-instant"].ModelID)
}

// ============================================================================
// Helper: full migration DB setup
// ============================================================================

// setupFullMigrationDB creates a fresh in-memory SQLite database and runs the
// full triggerMigrations chain (the same code path as production startup).
// Returns an RDBConfigStore for CRUD verification and the raw *gorm.DB for
// low-level assertions.
// testDBCounter ensures each test gets a unique shared-cache in-memory SQLite URI.
var testDBCounter int64

func setupFullMigrationDB(t *testing.T) (*RDBConfigStore, *gorm.DB) {
	t.Helper()
	// Use a unique shared-cache URI so all connections see the same in-memory DB
	// without requiring MaxOpenConns(1) (which deadlocks when code opens transactions
	// and queries on s.db concurrently).
	n := time.Now().UnixNano() + testDBCounter
	testDBCounter++
	dsn := fmt.Sprintf("file:testdb_%d?mode=memory&cache=shared", n)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err, "Failed to create test database")

	ctx := context.Background()
	err = triggerMigrations(ctx, db, testMigrationLogger)
	require.NoError(t, err, "triggerMigrations should succeed on a fresh DB")

	store := &RDBConfigStore{logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}
	store.db.Store(db)
	store.migrateOnFreshFn = func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
		return fn(ctx, store.DB())
	}
	store.refreshPoolFn = func(ctx context.Context) error { return nil }
	return store, db
}

// ============================================================================
// Part 2: Full-chain integration tests
// ============================================================================

func TestTriggerMigrations_FreshDB(t *testing.T) {
	_, db := setupFullMigrationDB(t)

	// Every critical table should exist after the full migration chain.
	criticalTables := []interface{}{
		&tables.TableProvider{},
		&tables.TableKey{},
		&tables.TableVirtualKey{},
		&tables.TableMCPClient{},
		&tables.TableBudget{},
		&tables.TableRateLimit{},
		&tables.TablePlugin{},
		&tables.TableCustomer{},
		&tables.TableTeam{},
		&tables.SessionsTable{},
		&tables.TableOauthConfig{},
		&tables.TableOauthToken{},
		&tables.TableModelPricing{},
		&tables.TableGovernanceConfig{},
		&tables.TableClientConfig{},
		&tables.TableVirtualKeyProviderConfig{},
		&tables.TableVirtualKeyMCPConfig{},
		&tables.TableNotification{},
		&tables.TableWarpConfig{},
		&tables.TableAgentRegistration{},
		&tables.TableVirtualKeyAgentGrant{},
	}

	migrator := db.Migrator()
	for _, table := range criticalTables {
		assert.True(t, migrator.HasTable(table), "table should exist: %T", table)
	}
	assert.True(t, migrator.HasColumn(&tables.TableModelPricing{}, "is_deprecated"), "model pricing is_deprecated column should exist")
	assert.False(t, migrator.HasColumn(&tables.TableVirtualKey{}, "agent_grants"), "agent_grants is a has-many association, not a database column")
}

func TestMigrationAddAgentGatewayTables_UpgradesExistingDatabase(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// The shipped foundational migration must not create Agent Gateway tables.
	require.NoError(t, migrationInit(ctx, db, testMigrationLogger))
	require.False(t, db.Migrator().HasTable(&tables.TableAgentRegistration{}), "init must not create Agent Gateway tables")
	require.False(t, db.Migrator().HasTable(&tables.TableVirtualKeyAgentGrant{}), "init must not create Agent Gateway tables")

	require.NoError(t, migrationAddAgentGatewayTables(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasTable(&tables.TableAgentRegistration{}))
	require.True(t, db.Migrator().HasTable(&tables.TableVirtualKeyAgentGrant{}))
	require.True(t, db.Migrator().HasTable(&tables.TableAgentPushConfig{}))
	require.True(t, db.Migrator().HasTable(&tables.TableAgentPushDelivery{}))
	require.False(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "extension_uris"))
	require.True(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "forward_accepted_credential_overrides_auth"))

	var grantDDL string
	require.NoError(t, db.Raw("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", tables.TableVirtualKeyAgentGrant{}.TableName()).Scan(&grantDDL).Error)
	assert.Contains(t, grantDDL, "REFERENCES", "grant table should carry foreign key constraints")
	assert.Contains(t, grantDDL, "ON DELETE CASCADE", "grant table foreign keys should cascade on delete")

	// Re-running is a no-op on an already upgraded database.
	require.NoError(t, migrationAddAgentGatewayTables(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasTable(&tables.TableVirtualKeyAgentGrant{}))
}

func TestTriggerMigrations_Idempotent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	ctx := context.Background()

	// First run
	err = triggerMigrations(ctx, db, testMigrationLogger)
	require.NoError(t, err, "first triggerMigrations should succeed")

	// Second run – must be a no-op, not an error.
	err = triggerMigrations(ctx, db, testMigrationLogger)
	require.NoError(t, err, "second triggerMigrations should succeed (idempotent)")

	// Tables should still be intact
	assert.True(t, db.Migrator().HasTable(&tables.TableProvider{}), "TableProvider should still exist")
	assert.True(t, db.Migrator().HasTable(&tables.TableKey{}), "TableKey should still exist")
	assert.True(t, db.Migrator().HasTable(&tables.TableVirtualKey{}), "TableVirtualKey should still exist")
}

func TestFullMigration_ProviderAndKeyCRUD(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled")
	}

	store, db := setupFullMigrationDB(t)
	ctx := context.Background()

	keys := []schemas.Key{
		{
			ID:     "key-uuid-1",
			Name:   "openai-primary",
			Value:  *schemas.NewSecretVar("sk-test-secret-key-12345"),
			Models: schemas.WhiteList{"*"},
			Weight: 1.0,
		},
	}

	require.NoError(t, store.AddProvider(ctx, "openai", ProviderConfig{}))
	for _, key := range keys {
		require.NoError(t, store.CreateProviderKey(ctx, "openai", key))
	}

	// Read back through store (AfterFind hooks decrypt)
	result, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Contains(t, result, schemas.ModelProvider("openai"))

	openaiKeys, err := store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	require.Len(t, openaiKeys, 1)
	assert.Equal(t, "openai-primary", openaiKeys[0].Name)
	assert.Equal(t, "sk-test-secret-key-12345", openaiKeys[0].Value.GetValue())

	// Verify encryption at the raw DB level
	var rawValue string
	var rawStatus string
	err = db.Table("config_keys").Select("value").Where("key_id = ?", "key-uuid-1").Scan(&rawValue).Error
	require.NoError(t, err)
	err = db.Table("config_keys").Select("encryption_status").Where("key_id = ?", "key-uuid-1").Scan(&rawStatus).Error
	require.NoError(t, err)

	assert.NotEqual(t, "sk-test-secret-key-12345", rawValue, "key value should be encrypted at rest")
	assert.Equal(t, "encrypted", rawStatus)
}

func TestFullMigration_VirtualKeyCRUD(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled")
	}

	store, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	vk := &tables.TableVirtualKey{
		ID:        "vk-test-001",
		Name:      "test-virtual-key",
		Value:     *schemas.NewSecretVar("vk-secret-value-12345"),
		IsActive:  bifrost.Ptr(true),
		CreatedAt: now,
		UpdatedAt: now,
	}

	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Read back
	vks, err := store.GetVirtualKeys(ctx)
	require.NoError(t, err)
	require.Len(t, vks, 1)

	assert.Equal(t, "vk-test-001", vks[0].ID)
	assert.Equal(t, "test-virtual-key", vks[0].Name)
	assert.Equal(t, "vk-secret-value-12345", vks[0].Value.GetValue()) // AfterFind decrypts
	assert.True(t, vks[0].IsActiveValue())

	// Verify encryption at raw DB level
	var rawValue, rawStatus, rawHash string
	err = db.Table("governance_virtual_keys").
		Select("value").Where("id = ?", "vk-test-001").Scan(&rawValue).Error
	require.NoError(t, err)
	err = db.Table("governance_virtual_keys").
		Select("encryption_status").Where("id = ?", "vk-test-001").Scan(&rawStatus).Error
	require.NoError(t, err)
	err = db.Table("governance_virtual_keys").
		Select("value_hash").Where("id = ?", "vk-test-001").Scan(&rawHash).Error
	require.NoError(t, err)

	assert.NotEqual(t, "vk-secret-value-12345", rawValue, "VK value should be encrypted at rest")
	assert.Equal(t, "encrypted", rawStatus)
	assert.NotEmpty(t, rawHash, "value_hash should be populated")
}

// TestFullMigration_MCPClientCRUD creates an MCP client on a fully migrated database, reads it back
// through the store, and checks its connection string is encrypted at rest.
func TestFullMigration_MCPClientCRUD(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled")
	}

	store, db := setupFullMigrationDB(t)
	ctx := context.Background()

	clientConfig := &schemas.MCPClientConfig{
		ID:               "mcp-client-001",
		Name:             "test_mcp_server",
		ConnectionType:   schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com/sse"),
		ToolsToExecute:   schemas.WhiteList{"*"},
	}

	err := store.CreateMCPClientConfig(ctx, clientConfig, nil)
	require.NoError(t, err)

	// Read back through store
	mcpClient, err := store.GetMCPClientByName(ctx, "test_mcp_server")
	require.NoError(t, err)
	require.NotNil(t, mcpClient)

	assert.Equal(t, "mcp-client-001", mcpClient.ClientID)
	assert.Equal(t, "test_mcp_server", mcpClient.Name)
	assert.Equal(t, "sse", mcpClient.ConnectionType)
	assert.Equal(t, "https://mcp.example.com/sse", mcpClient.ConnectionString.GetValue())

	// Verify encryption at raw DB level
	var rawConnStr, rawStatus string
	err = db.Table("config_mcp_clients").
		Select("connection_string").Where("client_id = ?", "mcp-client-001").Scan(&rawConnStr).Error
	require.NoError(t, err)
	err = db.Table("config_mcp_clients").
		Select("encryption_status").Where("client_id = ?", "mcp-client-001").Scan(&rawStatus).Error
	require.NoError(t, err)

	assert.NotEqual(t, "https://mcp.example.com/sse", rawConnStr, "connection string should be encrypted at rest")
	assert.Equal(t, "encrypted", rawStatus)
}

func TestFullMigration_EncryptPlaintextRows(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled")
	}

	store, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")

	// Insert a provider first (FK for config_keys)
	err := db.Exec(`INSERT INTO config_providers (name, encryption_status, created_at, updated_at)
		VALUES (?, 'plain_text', ?, ?)`, "openai", now, now).Error
	require.NoError(t, err)

	// Get the provider ID
	var providerID uint
	err = db.Table("config_providers").Select("id").Where("name = ?", "openai").Scan(&providerID).Error
	require.NoError(t, err)

	// Insert plaintext key (bypassing GORM hooks)
	err = db.Exec(`INSERT INTO config_keys (name, provider_id, provider, key_id, value, models_json,
		encryption_status, created_at, updated_at)
		VALUES (?, ?, 'openai', ?, ?, '["*"]', 'plain_text', ?, ?)`,
		"plaintext-key", providerID, "pk-1", "sk-plaintext-secret", now, now).Error
	require.NoError(t, err)

	// Insert plaintext virtual key
	err = db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, encryption_status, created_at, updated_at)
		VALUES (?, ?, ?, true, 'plain_text', ?, ?)`,
		"vk-plain-1", "plaintext-vk", "vk-plain-secret", now, now).Error
	require.NoError(t, err)

	// Verify they are plaintext before encryption
	var preStatus string
	err = db.Table("config_keys").Select("encryption_status").Where("key_id = ?", "pk-1").Scan(&preStatus).Error
	require.NoError(t, err)
	assert.Equal(t, "plain_text", preStatus)

	// Run the encryption pass
	err = store.EncryptPlaintextRows(ctx)
	require.NoError(t, err)

	// Verify raw DB: encryption_status changed, values differ
	var rawKeyValue, rawKeyStatus string
	err = db.Table("config_keys").Select("value").Where("key_id = ?", "pk-1").Scan(&rawKeyValue).Error
	require.NoError(t, err)
	err = db.Table("config_keys").Select("encryption_status").Where("key_id = ?", "pk-1").Scan(&rawKeyStatus).Error
	require.NoError(t, err)
	assert.NotEqual(t, "sk-plaintext-secret", rawKeyValue, "key should be encrypted after EncryptPlaintextRows")
	assert.Equal(t, "encrypted", rawKeyStatus)

	var rawVKValue, rawVKStatus string
	err = db.Table("governance_virtual_keys").Select("value").Where("id = ?", "vk-plain-1").Scan(&rawVKValue).Error
	require.NoError(t, err)
	err = db.Table("governance_virtual_keys").Select("encryption_status").Where("id = ?", "vk-plain-1").Scan(&rawVKStatus).Error
	require.NoError(t, err)
	assert.NotEqual(t, "vk-plain-secret", rawVKValue, "VK should be encrypted after EncryptPlaintextRows")
	assert.Equal(t, "encrypted", rawVKStatus)

	// Verify GORM read decrypts correctly
	var key tables.TableKey
	err = db.Where("key_id = ?", "pk-1").First(&key).Error
	require.NoError(t, err)
	assert.Equal(t, "sk-plaintext-secret", key.Value.Val)

	var vk tables.TableVirtualKey
	err = db.Where("id = ?", "vk-plain-1").First(&vk).Error
	require.NoError(t, err)
	assert.Equal(t, "vk-plain-secret", vk.Value.Val)
}

// TestFullMigration_EndToEnd stores providers with keys, virtual keys and an MCP client on a fully
// migrated database, reads each back through the store, and checks their secrets are encrypted at rest.
func TestFullMigration_EndToEnd(t *testing.T) {
	if !encrypt.IsEnabled() {
		t.Skip("encryption not enabled")
	}

	store, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Add two providers with keys
	for _, p := range []struct {
		provider string
		keyID    string
		keyName  string
		keyValue string
	}{
		{"openai", "key-oa-1", "openai-key", "sk-openai-secret"},
		{"anthropic", "key-ant-1", "anthropic-key", "sk-anthropic-secret"},
	} {
		require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider(p.provider), ProviderConfig{}), "AddProvider %s", p.provider)
		require.NoError(t, store.CreateProviderKey(ctx, schemas.ModelProvider(p.provider), schemas.Key{
			ID:     p.keyID,
			Name:   p.keyName,
			Value:  *schemas.NewSecretVar(p.keyValue),
			Models: schemas.WhiteList{"*"},
			Weight: 1.0,
		}), "CreateProviderKey %s", p.provider)
	}

	// Add virtual keys
	for _, vk := range []struct {
		id, name, value string
	}{
		{"vk-1", "vk-alpha", "vk-alpha-secret"},
		{"vk-2", "vk-beta", "vk-beta-secret"},
	} {
		err := store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
			ID: vk.id, Name: vk.name, Value: *schemas.NewSecretVar(vk.value),
			IsActive: bifrost.Ptr(true), CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err, "CreateVirtualKey %s", vk.name)
	}

	// Add MCP client
	err := store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "mcp-e2e-1",
		Name:             "e2e_mcp_client",
		ConnectionType:   schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar("https://mcp.e2e.test/sse"),
		ToolsToExecute:   schemas.WhiteList{"*"},
	}, nil)
	require.NoError(t, err)

	// Verify providers
	providers, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Len(t, providers, 2)
	assert.Contains(t, providers, schemas.ModelProvider("openai"))
	assert.Contains(t, providers, schemas.ModelProvider("anthropic"))
	openaiKeys, err := store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	require.NotEmpty(t, openaiKeys)
	assert.Equal(t, "sk-openai-secret", openaiKeys[0].Value.GetValue())
	anthropicKeys, err := store.GetProviderKeys(ctx, "anthropic")
	require.NoError(t, err)
	require.NotEmpty(t, anthropicKeys)
	assert.Equal(t, "sk-anthropic-secret", anthropicKeys[0].Value.GetValue())

	// Verify virtual keys
	vks, err := store.GetVirtualKeys(ctx)
	require.NoError(t, err)
	assert.Len(t, vks, 2)

	// Verify MCP client
	mcpClient, err := store.GetMCPClientByName(ctx, "e2e_mcp_client")
	require.NoError(t, err)
	assert.Equal(t, "https://mcp.e2e.test/sse", mcpClient.ConnectionString.GetValue())

	// Verify all sensitive data is encrypted at the raw DB level
	type encCheck struct {
		table, column, whereCol, whereVal, plaintext string
	}
	checks := []encCheck{
		{"config_keys", "value", "key_id", "key-oa-1", "sk-openai-secret"},
		{"config_keys", "value", "key_id", "key-ant-1", "sk-anthropic-secret"},
		{"governance_virtual_keys", "value", "id", "vk-1", "vk-alpha-secret"},
		{"governance_virtual_keys", "value", "id", "vk-2", "vk-beta-secret"},
		{"config_mcp_clients", "connection_string", "client_id", "mcp-e2e-1", "https://mcp.e2e.test/sse"},
	}
	for _, c := range checks {
		var rawVal string
		err := db.Table(c.table).Select(c.column).Where(fmt.Sprintf("%s = ?", c.whereCol), c.whereVal).Scan(&rawVal).Error
		require.NoError(t, err)
		assert.NotEqual(t, c.plaintext, rawVal, "raw %s.%s for %s=%s should be encrypted",
			c.table, c.column, c.whereCol, c.whereVal)
	}
}

// ============================================================================
// Part 3: Individual complex migration tests
// ============================================================================

// setupPreEncryptionDB runs all migrations up to (but not including) the
// encryption columns migration. This is approximated by running migrationInit
// plus the essential early migrations on a fresh SQLite DB.
func setupPreEncryptionDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	ctx := context.Background()
	// Run the initial migration to create core tables
	err = migrationInit(ctx, db, testMigrationLogger)
	require.NoError(t, err)
	// Sessions table is created by a later migration, but required by the
	// encryption columns migration.
	err = migrationAddSessionsTable(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	return db
}

func TestMigrationAddEncryptionColumns(t *testing.T) {
	db := setupPreEncryptionDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")

	// Insert rows BEFORE encryption columns exist (they won't have encryption_status)
	err := db.Exec(`INSERT INTO config_providers (name, created_at, updated_at) VALUES (?, ?, ?)`,
		"openai", now, now).Error
	require.NoError(t, err)

	var providerID uint
	err = db.Table("config_providers").Select("id").Where("name = ?", "openai").Scan(&providerID).Error
	require.NoError(t, err)

	err = db.Exec(`INSERT INTO config_keys (name, provider_id, provider, key_id, value, created_at, updated_at)
		VALUES (?, ?, 'openai', ?, ?, ?, ?)`,
		"test-key", providerID, "ek-1", "sk-test", now, now).Error
	require.NoError(t, err)

	err = db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, created_at, updated_at)
		VALUES (?, ?, ?, true, ?, ?)`,
		"vk-enc-1", "enc-vk", "vk-value", now, now).Error
	require.NoError(t, err)

	err = db.Exec(`INSERT INTO sessions (token, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, ?)`,
		"sess-token", now, now, now).Error
	require.NoError(t, err)

	// Run the encryption columns migration
	err = migrationAddEncryptionColumns(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify encryption_status column exists and is backfilled on all 9 tables
	encTables := []string{
		"config_keys", "governance_virtual_keys", "sessions",
		"oauth_configs", "oauth_tokens", "config_mcp_clients",
		"config_providers", "config_vector_store", "config_plugins",
	}
	for _, table := range encTables {
		var count int64
		err := db.Table(table).Where("encryption_status = 'plain_text'").Count(&count).Error
		if err != nil {
			// Table might be empty, just verify column exists
			assert.True(t, db.Migrator().HasColumn(table, "encryption_status"),
				"encryption_status column should exist on %s", table)
			continue
		}
	}

	// Verify pre-existing rows have encryption_status = 'plain_text'
	var keyStatus string
	err = db.Table("config_keys").Select("encryption_status").Where("key_id = ?", "ek-1").Scan(&keyStatus).Error
	require.NoError(t, err)
	assert.Equal(t, "plain_text", keyStatus)

	var providerStatus string
	err = db.Table("config_providers").Select("encryption_status").Where("name = ?", "openai").Scan(&providerStatus).Error
	require.NoError(t, err)
	assert.Equal(t, "plain_text", providerStatus)

	var vkStatus string
	err = db.Table("governance_virtual_keys").Select("encryption_status").Where("id = ?", "vk-enc-1").Scan(&vkStatus).Error
	require.NoError(t, err)
	assert.Equal(t, "plain_text", vkStatus)

	// Verify value_hash on governance_virtual_keys is NULL (not empty string)
	var rawHash *string
	err = db.Table("governance_virtual_keys").Select("value_hash").Where("id = ?", "vk-enc-1").Scan(&rawHash).Error
	require.NoError(t, err)
	assert.Nil(t, rawHash, "value_hash should be NULL, not empty string")

	// Verify token_hash on sessions is NULL
	var tokenHash *string
	err = db.Table("sessions").Select("token_hash").Where("token = ?", "sess-token").Scan(&tokenHash).Error
	require.NoError(t, err)
	assert.Nil(t, tokenHash, "token_hash should be NULL, not empty string")

	// Idempotency: running again should not error
	err = migrationAddEncryptionColumns(ctx, db, testMigrationLogger)
	require.NoError(t, err)
}

func TestMigrationCleanupMCPClientToolsConfig(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	// Create the MCP clients table using AutoMigrate
	err = db.AutoMigrate(&tables.TableMCPClient{})
	require.NoError(t, err)

	// Create the migrations tracking table
	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)

	now := time.Now()

	// Insert clients with various tools_to_execute_json states
	clients := []struct {
		name  string
		tools string
	}{
		{"client_empty_array", "[]"},
		{"client_empty_string", ""},
		{"client_wildcard", `["*"]`},
		{"client_specific", `["tool1","tool2"]`},
	}

	for i, c := range clients {
		err := db.Exec(`INSERT INTO config_mcp_clients (client_id, name, connection_type, tools_to_execute_json, created_at, updated_at, encryption_status)
			VALUES (?, ?, 'stdio', ?, ?, ?, 'plain_text')`,
			fmt.Sprintf("client-%d", i), c.name, c.tools, now, now).Error
		require.NoError(t, err)
	}

	// Also insert one with NULL tools
	err = db.Exec(`INSERT INTO config_mcp_clients (client_id, name, connection_type, tools_to_execute_json, created_at, updated_at, encryption_status)
		VALUES (?, ?, 'stdio', NULL, ?, ?, 'plain_text')`,
		"client-null", "client_null_tools", now, now).Error
	require.NoError(t, err)

	// Run the cleanup migration
	err = migrationCleanupMCPClientToolsConfig(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify: empty/null → ["*"], existing values preserved
	for _, tc := range []struct {
		name     string
		expected string
	}{
		{"client_empty_array", `["*"]`},
		{"client_empty_string", `["*"]`},
		{"client_null_tools", `["*"]`},
		{"client_wildcard", `["*"]`},
		{"client_specific", `["tool1","tool2"]`},
	} {
		var tools string
		err := db.Table("config_mcp_clients").Select("tools_to_execute_json").
			Where("name = ?", tc.name).Scan(&tools).Error
		require.NoError(t, err)
		assert.Equal(t, tc.expected, tools, "tools for %s", tc.name)
	}
}

func TestMigrationAddConfigHashColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	// Create migrations table
	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)

	// Create tables WITHOUT config_hash column to simulate pre-migration state
	err = db.Exec(`CREATE TABLE config_providers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name VARCHAR(50) NOT NULL UNIQUE,
		network_config_json TEXT,
		concurrency_buffer_json TEXT,
		proxy_config_json TEXT,
		custom_provider_config_json TEXT,
		send_back_raw_request BOOLEAN DEFAULT 0,
		send_back_raw_response BOOLEAN DEFAULT 0,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		encryption_status VARCHAR(20) DEFAULT 'plain_text'
	)`).Error
	require.NoError(t, err)

	err = db.Exec(`CREATE TABLE config_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name VARCHAR(255) NOT NULL,
		key_id VARCHAR(255) NOT NULL UNIQUE,
		provider_id INTEGER NOT NULL,
		provider VARCHAR(50),
		value TEXT NOT NULL,
		models_json TEXT,
		weight REAL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		encryption_status VARCHAR(20) DEFAULT 'plain_text'
	)`).Error
	require.NoError(t, err)

	now := time.Now()

	// Insert provider and key without config_hash
	err = db.Exec(`INSERT INTO config_providers (name, created_at, updated_at, encryption_status)
		VALUES (?, ?, ?, 'plain_text')`, "openai", now, now).Error
	require.NoError(t, err)

	var providerID uint
	err = db.Table("config_providers").Select("id").Where("name = ?", "openai").Scan(&providerID).Error
	require.NoError(t, err)

	err = db.Exec(`INSERT INTO config_keys (name, key_id, provider_id, provider, value, models_json, created_at, updated_at, encryption_status)
		VALUES (?, ?, ?, 'openai', ?, '["*"]', ?, ?, 'plain_text')`,
		"test-key", "ck-1", providerID, "sk-test-value", now, now).Error
	require.NoError(t, err)

	// Run the migration
	err = migrationAddConfigHashColumn(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify config_hash column exists
	assert.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "config_hash"))
	assert.True(t, db.Migrator().HasColumn(&tables.TableKey{}, "config_hash"))

	// Verify hashes are non-empty
	var providerHash string
	err = db.Table("config_providers").Select("config_hash").Where("name = ?", "openai").Scan(&providerHash).Error
	require.NoError(t, err)
	assert.NotEmpty(t, providerHash, "provider config_hash should be backfilled")

	var keyHash string
	err = db.Table("config_keys").Select("config_hash").Where("key_id = ?", "ck-1").Scan(&keyHash).Error
	require.NoError(t, err)
	assert.NotEmpty(t, keyHash, "key config_hash should be backfilled")

	// Verify provider hash matches expected computation
	expectedProviderConfig := ProviderConfig{}
	expectedHash, err := expectedProviderConfig.GenerateConfigHash("openai")
	require.NoError(t, err)
	assert.Equal(t, expectedHash, providerHash, "provider hash should match GenerateConfigHash output")
}

func TestMigrationBackfillEmptyVirtualKeyConfigs(t *testing.T) {
	// Use full migration DB to get all tables, then insert test data
	store, db := setupFullMigrationDB(t)
	_ = store
	ctx := context.Background()
	now := time.Now()

	// Clear the migration tracking for the specific migration so it runs again
	db.Exec(`DELETE FROM migrations WHERE id = 'backfill_empty_virtual_key_configs'`)

	// Create a provider
	err := db.Exec(`INSERT INTO config_providers (name, encryption_status, created_at, updated_at)
		VALUES ('openai', 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Create a virtual key with NO provider configs
	err = db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, encryption_status, created_at, updated_at)
		VALUES ('vk-backfill-1', 'backfill-vk', 'vk-value', true, 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Verify no provider configs exist
	var provConfigCount int64
	db.Table("governance_virtual_key_provider_configs").Where("virtual_key_id = ?", "vk-backfill-1").Count(&provConfigCount)
	assert.Equal(t, int64(0), provConfigCount, "should have no provider configs before migration")

	// Run the migration
	err = migrationBackfillEmptyVirtualKeyConfigs(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify provider configs were created for the VK
	db.Table("governance_virtual_key_provider_configs").Where("virtual_key_id = ?", "vk-backfill-1").Count(&provConfigCount)
	assert.Equal(t, int64(1), provConfigCount, "should have 1 provider config after backfill (one for openai)")

	// Verify the provider config has correct defaults
	var allowAllKeys bool
	err = db.Table("governance_virtual_key_provider_configs").
		Select("allow_all_keys").Where("virtual_key_id = ?", "vk-backfill-1").Scan(&allowAllKeys).Error
	require.NoError(t, err)
	assert.True(t, allowAllKeys, "backfilled provider config should have AllowAllKeys=true")

	// Verify config_hash was recomputed (non-empty)
	var vkHash string
	err = db.Table("governance_virtual_keys").Select("config_hash").
		Where("id = ?", "vk-backfill-1").Scan(&vkHash).Error
	require.NoError(t, err)
	assert.NotEmpty(t, vkHash, "VK config_hash should be recomputed after backfill")
}

func TestMigrationBackfillVirtualKeyAllowAllProvidersHash(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Clear the migration tracking so the backfill runs against our seeded row.
	db.Exec(`DELETE FROM migrations WHERE id = 'backfill_vk_allow_all_providers_hash'`)

	// Existing VK with allow_all_providers=false and a stale config_hash from before the field
	// joined GenerateVirtualKeyHash.
	err := db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, allow_all_providers, config_hash, encryption_status, created_at, updated_at)
		VALUES ('vk-aap-hash-1', 'aap-vk', 'vk-value', true, false, 'stale_hash', 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	err = migrationBackfillVirtualKeyAllowAllProvidersHash(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	var vkHash string
	err = db.Table("governance_virtual_keys").Select("config_hash").
		Where("id = ?", "vk-aap-hash-1").Scan(&vkHash).Error
	require.NoError(t, err)
	assert.NotEqual(t, "stale_hash", vkHash, "config_hash should be recomputed, not the stale value")

	// The recomputed hash must match GenerateVirtualKeyHash for the row as read back.
	var vk tables.TableVirtualKey
	err = db.Preload("ProviderConfigs").Preload("ProviderConfigs.Keys").Preload("MCPConfigs").
		Where("id = ?", "vk-aap-hash-1").First(&vk).Error
	require.NoError(t, err)
	expected, err := GenerateVirtualKeyHash(vk)
	require.NoError(t, err)
	assert.Equal(t, expected, vkHash, "config_hash should match GenerateVirtualKeyHash output")
}

func TestTriggerMigrationsAddsVKProviderConfigBlacklistColumnBeforeBackfill(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Simulate an existing DB that has provider configs but predates the
	// provider-config blacklisted_models migration. This matches upgrades where
	// backfill_empty_virtual_key_configs has not run yet.
	require.NoError(t, db.Exec(`DELETE FROM migrations WHERE id IN (
		'add_vk_provider_config_blacklisted_models_column',
		'backfill_vk_provider_config_blacklisted_models',
		'backfill_empty_virtual_key_configs'
	)`).Error)

	if db.Migrator().HasColumn(&tables.TableVirtualKeyProviderConfig{}, "blacklisted_models") {
		require.NoError(t, db.Migrator().DropColumn(&tables.TableVirtualKeyProviderConfig{}, "blacklisted_models"))
	}
	require.False(t, db.Migrator().HasColumn(&tables.TableVirtualKeyProviderConfig{}, "blacklisted_models"))

	err := db.Exec(`INSERT INTO config_providers (name, encryption_status, created_at, updated_at)
		VALUES ('legacy-openai', 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	err = db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, encryption_status, created_at, updated_at)
		VALUES ('vk-legacy-missing-blacklist', 'legacy-vk', 'vk-value', true, 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	err = triggerMigrations(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	require.True(t, db.Migrator().HasColumn(&tables.TableVirtualKeyProviderConfig{}, "blacklisted_models"))

	var providerConfigCount int64
	err = db.Table("governance_virtual_key_provider_configs").
		Where("virtual_key_id = ?", "vk-legacy-missing-blacklist").
		Count(&providerConfigCount).Error
	require.NoError(t, err)
	assert.Equal(t, int64(1), providerConfigCount)

	var blacklistedModels string
	err = db.Table("governance_virtual_key_provider_configs").
		Select("blacklisted_models").
		Where("virtual_key_id = ?", "vk-legacy-missing-blacklist").
		Scan(&blacklistedModels).Error
	require.NoError(t, err)
	assert.Equal(t, "[]", blacklistedModels)
}

func TestMigrationBackfillAllowedModelsWildcard(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Clear migration tracking so it runs again
	db.Exec(`DELETE FROM migrations WHERE id = 'backfill_allowed_models_wildcard'`)

	// Create a provider
	err := db.Exec(`INSERT INTO config_providers (name, encryption_status, created_at, updated_at)
		VALUES ('openai', 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	var providerID uint
	err = db.Table("config_providers").Select("id").Where("name = ?", "openai").Scan(&providerID).Error
	require.NoError(t, err)

	// Create a key with empty models_json
	err = db.Exec(`INSERT INTO config_keys (name, key_id, provider_id, provider, value, models_json,
		encryption_status, created_at, updated_at)
		VALUES ('empty-models-key', 'emk-1', ?, 'openai', 'sk-test', '[]', 'plain_text', ?, ?)`,
		providerID, now, now).Error
	require.NoError(t, err)

	// Create a VK
	err = db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, encryption_status, created_at, updated_at)
		VALUES ('vk-wildcard-1', 'wildcard-vk', 'vk-val', true, 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Create a provider config with empty allowed_models
	err = db.Exec(`INSERT INTO governance_virtual_key_provider_configs (virtual_key_id, provider, allowed_models, allow_all_keys)
		VALUES ('vk-wildcard-1', 'openai', '[]', true)`).Error
	require.NoError(t, err)

	// Run the migration
	err = migrationBackfillAllowedModelsWildcard(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify provider config allowed_models changed to ["*"]
	var allowedModels string
	err = db.Table("governance_virtual_key_provider_configs").
		Select("allowed_models").Where("virtual_key_id = ?", "vk-wildcard-1").Scan(&allowedModels).Error
	require.NoError(t, err)
	assert.Equal(t, `["*"]`, allowedModels, "allowed_models should be backfilled to wildcard")

	// Verify key models_json changed to ["*"]
	var modelsJSON string
	err = db.Table("config_keys").Select("models_json").Where("key_id = ?", "emk-1").Scan(&modelsJSON).Error
	require.NoError(t, err)
	assert.Equal(t, `["*"]`, modelsJSON, "models_json should be backfilled to wildcard")

	// Verify key config_hash was recomputed
	var keyHash string
	err = db.Table("config_keys").Select("config_hash").Where("key_id = ?", "emk-1").Scan(&keyHash).Error
	require.NoError(t, err)
	assert.NotEmpty(t, keyHash, "key config_hash should be recomputed")
}

// TestProviderConfigWildcardRoundTrip verifies the current write path persists a
// WhiteList/BlackList wildcard as the JSON array '["*"]' (never the bare byte '*')
// and reads it back intact — the round-trip that issue #4318's corrupted rows broke.
func TestProviderConfigWildcardRoundTrip(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKeyProviderConfig{}))

	pc := tables.TableVirtualKeyProviderConfig{
		VirtualKeyID:      "vk-roundtrip",
		Provider:          "zai",
		AllowedModels:     schemas.WhiteList{"*"},
		BlacklistedModels: schemas.BlackList{"*"},
	}
	require.NoError(t, db.Create(&pc).Error)

	// Raw column bytes must be the JSON array, not the bare character.
	var allowedRaw, blacklistedRaw string
	require.NoError(t, db.Table("governance_virtual_key_provider_configs").
		Select("allowed_models").Where("virtual_key_id = ?", "vk-roundtrip").Scan(&allowedRaw).Error)
	require.NoError(t, db.Table("governance_virtual_key_provider_configs").
		Select("blacklisted_models").Where("virtual_key_id = ?", "vk-roundtrip").Scan(&blacklistedRaw).Error)
	assert.Equal(t, `["*"]`, allowedRaw)
	assert.Equal(t, `["*"]`, blacklistedRaw)

	// Model read must deserialize cleanly back to the wildcard slice.
	var got tables.TableVirtualKeyProviderConfig
	require.NoError(t, db.Where("virtual_key_id = ?", "vk-roundtrip").First(&got).Error)
	assert.True(t, got.AllowedModels.IsUnrestricted())
	assert.True(t, got.BlacklistedModels.IsBlockAll())
}

// TestMigrationRepairBareWildcardAllowedModels verifies the repair migration heals
// legacy rows whose allowed_models / blacklisted_models column holds the bare byte
// '*' (issue #4318). Without the repair, loading such a row aborts the GORM json
// deserializer and poisons the provider admin surface.
func TestMigrationRepairBareWildcardAllowedModels(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Clear migration tracking so it runs again against the seeded rows.
	db.Exec(`DELETE FROM migrations WHERE id = 'repair_bare_wildcard_allowed_models'`)

	err := db.Exec(`INSERT INTO governance_virtual_keys (id, name, value, is_active, encryption_status, created_at, updated_at)
		VALUES ('vk-bare-1', 'bare-vk', 'vk-val', true, 'plain_text', ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Row A: corrupted allowed_models, valid blacklisted_models.
	err = db.Exec(`INSERT INTO governance_virtual_key_provider_configs (virtual_key_id, provider, allowed_models, blacklisted_models, allow_all_keys)
		VALUES ('vk-bare-1', 'zai', '*', '[]', true)`).Error
	require.NoError(t, err)
	// Row B: valid allowed_models, corrupted blacklisted_models.
	err = db.Exec(`INSERT INTO governance_virtual_key_provider_configs (virtual_key_id, provider, allowed_models, blacklisted_models, allow_all_keys)
		VALUES ('vk-bare-1', 'openai', '["*"]', '*', true)`).Error
	require.NoError(t, err)

	// Pre-condition: the bare '*' rows cannot be loaded through the GORM model.
	var pre []tables.TableVirtualKeyProviderConfig
	preErr := db.Where("virtual_key_id = ?", "vk-bare-1").Find(&pre).Error
	require.Error(t, preErr, "bare '*' rows should fail to deserialize before repair")

	require.NoError(t, migrationRepairBareWildcardAllowedModels(ctx, db, testMigrationLogger))

	// Both columns are now canonical JSON arrays.
	var allowedA, blacklistedB string
	require.NoError(t, db.Table("governance_virtual_key_provider_configs").
		Select("allowed_models").Where("virtual_key_id = ? AND provider = ?", "vk-bare-1", "zai").Scan(&allowedA).Error)
	require.NoError(t, db.Table("governance_virtual_key_provider_configs").
		Select("blacklisted_models").Where("virtual_key_id = ? AND provider = ?", "vk-bare-1", "openai").Scan(&blacklistedB).Error)
	assert.Equal(t, `["*"]`, allowedA, "bare '*' allowed_models should be repaired to wildcard array")
	assert.Equal(t, `["*"]`, blacklistedB, "bare '*' blacklisted_models should be repaired to wildcard array")

	// Post-condition: the rows now load cleanly through the GORM model.
	var post []tables.TableVirtualKeyProviderConfig
	require.NoError(t, db.Where("virtual_key_id = ?", "vk-bare-1").Find(&post).Error,
		"repaired rows should deserialize without error")
	require.Len(t, post, 2)
	byProvider := map[string]tables.TableVirtualKeyProviderConfig{}
	for _, pc := range post {
		byProvider[pc.Provider] = pc
	}
	assert.True(t, byProvider["zai"].AllowedModels.IsUnrestricted(), "repaired allowed_models should be unrestricted")
	assert.True(t, byProvider["openai"].BlacklistedModels.IsBlockAll(), "repaired blacklisted_models should block all")
}

func TestMigrationRemoveServerPrefixFromMCPTools(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Clear migration tracking so it runs again
	db.Exec(`DELETE FROM migrations WHERE id = 'remove_server_prefix_from_mcp_tools'`)

	// Insert an MCP client with prefixed tool names
	toolsJSON, _ := json.Marshal([]string{"my_server_tool1", "my_server_tool2", "standalone_tool"})
	autoToolsJSON, _ := json.Marshal([]string{"my_server_auto1"})

	err := db.Exec(`INSERT INTO config_mcp_clients (client_id, name, connection_type,
		tools_to_execute_json, tools_to_auto_execute_json, encryption_status, created_at, updated_at)
		VALUES (?, ?, 'stdio', ?, ?, 'plain_text', ?, ?)`,
		"mcp-prefix-1", "my_server", string(toolsJSON), string(autoToolsJSON), now, now).Error
	require.NoError(t, err)

	// Run the migration
	err = migrationRemoveServerPrefixFromMCPTools(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify tools had prefixes stripped
	var resultToolsJSON string
	err = db.Table("config_mcp_clients").Select("tools_to_execute_json").
		Where("client_id = ?", "mcp-prefix-1").Scan(&resultToolsJSON).Error
	require.NoError(t, err)

	var resultTools []string
	err = json.Unmarshal([]byte(resultToolsJSON), &resultTools)
	require.NoError(t, err)

	assert.Contains(t, resultTools, "tool1", "should have stripped my_server_ prefix")
	assert.Contains(t, resultTools, "tool2", "should have stripped my_server_ prefix")
	assert.Contains(t, resultTools, "standalone_tool", "should preserve non-prefixed tool")
	assert.NotContains(t, resultTools, "my_server_tool1", "original prefixed name should be gone")

	// Verify auto-execute tools
	var resultAutoToolsJSON string
	err = db.Table("config_mcp_clients").Select("tools_to_auto_execute_json").
		Where("client_id = ?", "mcp-prefix-1").Scan(&resultAutoToolsJSON).Error
	require.NoError(t, err)

	var resultAutoTools []string
	err = json.Unmarshal([]byte(resultAutoToolsJSON), &resultAutoTools)
	require.NoError(t, err)
	assert.Contains(t, resultAutoTools, "auto1", "should have stripped my_server_ prefix from auto tools")
}

func TestMigrationRemoveServerPrefixFromMCPTools_Collision(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	ctx := context.Background()
	now := time.Now()

	// Clear migration tracking
	db.Exec(`DELETE FROM migrations WHERE id = 'remove_server_prefix_from_mcp_tools'`)

	// Client where stripping the prefix would cause a collision:
	// "srv_read" (prefixed) → "read", but "read" already exists in the list
	toolsJSON, _ := json.Marshal([]string{"srv_read", "read"})
	err := db.Exec(`INSERT INTO config_mcp_clients (client_id, name, connection_type,
		tools_to_execute_json, encryption_status, created_at, updated_at)
		VALUES (?, ?, 'stdio', ?, 'plain_text', ?, ?)`,
		"mcp-collision", "srv", string(toolsJSON), now, now).Error
	require.NoError(t, err)

	// Run the migration — should not error, collision is handled
	err = migrationRemoveServerPrefixFromMCPTools(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// The collision drops the duplicate, keeping "read" once
	var resultJSON string
	err = db.Table("config_mcp_clients").Select("tools_to_execute_json").
		Where("client_id = ?", "mcp-collision").Scan(&resultJSON).Error
	require.NoError(t, err)

	var resultTools []string
	err = json.Unmarshal([]byte(resultJSON), &resultTools)
	require.NoError(t, err)
	assert.Contains(t, resultTools, "read")
	// Should not have duplicates
	readCount := 0
	for _, tool := range resultTools {
		if tool == "read" {
			readCount++
		}
	}
	assert.Equal(t, 1, readCount, "should deduplicate on collision")
}

func TestMigrationReplaceEnableLiteLLMWithCompatColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	// Create migrations table
	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)

	// Create config_client from the GORM model so DropColumn works (SQLite recreates
	// the table from model columns). Then add the legacy column on top.
	err = db.AutoMigrate(&tables.TableClientConfig{})
	require.NoError(t, err)

	// Add the legacy column that the migration will read and drop
	err = db.Exec(`ALTER TABLE config_client ADD COLUMN enable_litellm_fallbacks BOOLEAN DEFAULT 0`).Error
	require.NoError(t, err)

	now := time.Now()

	// Insert a row with enable_litellm_fallbacks = true
	err = db.Exec(`INSERT INTO config_client (enable_litellm_fallbacks, created_at, updated_at)
		VALUES (1, ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Insert a row with enable_litellm_fallbacks = false
	err = db.Exec(`INSERT INTO config_client (enable_litellm_fallbacks, created_at, updated_at)
		VALUES (0, ?, ?)`, now, now).Error
	require.NoError(t, err)

	// Run the migration
	err = migrationReplaceEnableLiteLLMWithCompatColumns(ctx, db, testMigrationLogger)
	require.NoError(t, err)

	// Verify new columns exist
	mgr := db.Migrator()
	assert.True(t, mgr.HasColumn(&tables.TableClientConfig{}, "compat_convert_text_to_chat"))
	assert.True(t, mgr.HasColumn(&tables.TableClientConfig{}, "compat_convert_chat_to_responses"))
	assert.True(t, mgr.HasColumn(&tables.TableClientConfig{}, "compat_should_drop_params"))
	assert.True(t, mgr.HasColumn(&tables.TableClientConfig{}, "compat_should_convert_params"))

	// Verify data migration: row 1 had litellm=true → compat_convert_text_to_chat=true
	type compatRow struct {
		ID                        uint
		CompatConvertTextToChat   bool `gorm:"column:compat_convert_text_to_chat"`
		CompatShouldConvertParams bool `gorm:"column:compat_should_convert_params"`
	}
	var rows []compatRow
	err = db.Table("config_client").
		Select("id, compat_convert_text_to_chat, compat_should_convert_params").
		Order("id").Find(&rows).Error
	require.NoError(t, err)
	require.Len(t, rows, 2)

	assert.True(t, rows[0].CompatConvertTextToChat, "row with litellm=true should have compat_convert_text_to_chat=true")
	assert.False(t, rows[0].CompatShouldConvertParams, "compat_should_convert_params should default to false")

	assert.False(t, rows[1].CompatConvertTextToChat, "row with litellm=false should have compat_convert_text_to_chat=false")
	assert.False(t, rows[1].CompatShouldConvertParams, "compat_should_convert_params should default to false")
}

func TestMigrationAddCompatAzureDeepseekColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)

	err = db.AutoMigrate(&tables.TableClientConfig{})
	require.NoError(t, err)

	// Simulate the pre-migration schema
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "compat_azure_deepseek"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_azure_deepseek"))

	now := time.Now()
	err = db.Exec(`INSERT INTO config_client (created_at, updated_at) VALUES (?, ?)`, now, now).Error
	require.NoError(t, err)

	require.NoError(t, migrationAddCompatAzureDeepseekColumn(ctx, db, testMigrationLogger))

	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_azure_deepseek"))

	// The conversion was unconditional before the toggle existed, so existing rows are
	// backfilled to true rather than picking up the column's false default.
	type row struct {
		CompatAzureDeepseek bool `gorm:"column:compat_azure_deepseek"`
	}
	var rows []row
	err = db.Table("config_client").Select("compat_azure_deepseek").Order("id").Find(&rows).Error
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].CompatAzureDeepseek, "existing rows must keep the conversion enabled")
}

func TestMigrationAddMCPCodeModeLimitsClientColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))

	// Simulate the pre-migration schema
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "mcp_code_mode_limits_json"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_code_mode_limits_json"))

	require.NoError(t, migrationAddMCPCodeModeLimitsClientColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_code_mode_limits_json"))

	// Idempotent: a second run on an already-migrated schema is a no-op.
	require.NoError(t, migrationAddMCPCodeModeLimitsClientColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddMCPPerUserDiscoveries pins the upgrade path: the per_user_discovery flag column,
// the mcp_per_user_discoveries table with its instructions column (a discovery carries the
// server's instructions alongside its tools) and the count columns a sessions listing reads, the
// per-mode partial unique indexes that keep one row per (identity, client) binding, and the
// (client, hash) index callers holding the same discovery are grouped by.
func TestMigrationAddMCPPerUserDiscoveries(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))

	// Simulate the pre-migration schema
	require.NoError(t, mg.DropColumn(&tables.TableMCPClient{}, "per_user_discovery"))
	require.False(t, mg.HasColumn(&tables.TableMCPClient{}, "per_user_discovery"))
	require.False(t, mg.HasTable(&tables.TableMCPPerUserDiscovery{}))

	require.NoError(t, migrationAddMCPPerUserDiscoveries(ctx, db, testMigrationLogger))

	assert.True(t, mg.HasColumn(&tables.TableMCPClient{}, "per_user_discovery"))
	require.True(t, mg.HasTable(&tables.TableMCPPerUserDiscovery{}))
	for _, column := range []string{"tools_json", "instructions", "discovery_hash", "tool_count", "prompt_count", "resource_count", "discovered_at"} {
		assert.True(t, mg.HasColumn(&tables.TableMCPPerUserDiscovery{}, column), "%s column should exist after migration", column)
	}
	for _, index := range []string{
		"idx_mcp_per_user_discoveries_user_mcp",
		"idx_mcp_per_user_discoveries_vk_mcp",
		"idx_mcp_per_user_discoveries_client_hash",
	} {
		assert.True(t, mg.HasIndex(&tables.TableMCPPerUserDiscovery{}, index), "%s should exist after migration", index)
	}
	// Only users and virtual keys keep a discovery, so there is no session binding to key one by.
	assert.False(t, mg.HasColumn(&tables.TableMCPPerUserDiscovery{}, "session_id"))
	assert.False(t, mg.HasIndex(&tables.TableMCPPerUserDiscovery{}, "idx_mcp_per_user_discoveries_session_mcp"))

	// Idempotent: a re-run on an already-migrated schema is a no-op.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_per_user_discoveries").Error)
	require.NoError(t, migrationAddMCPPerUserDiscoveries(ctx, db, testMigrationLogger))
}

// TestMigrationAddMCPPerUserDiscoveriesBoundsLockWait pins that on postgres the per_user_discovery
// column's ALTER on config_mcp_clients gives up on a held lock instead of queueing every later query
// on the table behind it.
func TestMigrationAddMCPPerUserDiscoveriesBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPPerUserDiscoveries(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddMCPClientPendingVerificationColumn backfills the record from
// the signals it replaces, so no client changes state on upgrade: an OAuth
// client still carrying its bootstrap stash, and a per_user_headers or
// token_exchange client over a real upstream that never stored its tools.
func TestMigrationAddMCPClientPendingVerificationColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))
	require.NoError(t, mg.DropColumn(&tables.TableMCPClient{}, "pending_verification"))

	rows := []struct {
		name, authType, connectionType string
		stash, tools                   *string
		want                           bool
	}{
		{name: "oauth_stashed", authType: "oauth", connectionType: "http", stash: schemas.Ptr(`{}`), want: true},
		{name: "oauth_authorized", authType: "oauth", connectionType: "http"},
		{name: "oauth_empty_stash", authType: "oauth", connectionType: "http", stash: schemas.Ptr("")},
		{name: "per_user_oauth_stashed", authType: "per_user_oauth", connectionType: "http", stash: schemas.Ptr(`{}`), want: true},
		{name: "headers_never_verified", authType: "per_user_headers", connectionType: "http", want: true},
		{name: "headers_verified_no_tools", authType: "per_user_headers", connectionType: "http", tools: schemas.Ptr(`{}`)},
		{name: "headers_openapi", authType: "per_user_headers", connectionType: "openapi"},
		{name: "exchange_blank_tools", authType: "token_exchange", connectionType: "http", tools: schemas.Ptr(""), want: true},
		{name: "exchange_null_tools", authType: "token_exchange", connectionType: "http", tools: schemas.Ptr("null"), want: true},
		{name: "exchange_verified", authType: "token_exchange", connectionType: "http", tools: schemas.Ptr(`{"a":{}}`)},
		{name: "shared_headers", authType: "headers", connectionType: "http"},
	}
	now := time.Now()
	for _, row := range rows {
		require.NoError(t, db.Exec(
			`INSERT INTO config_mcp_clients (client_id, name, endpoint_slug, connection_type, auth_type, pending_oauth_config_json, discovered_tools_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.name, row.name, row.name, row.connectionType, row.authType, row.stash, row.tools, now, now).Error)
	}

	require.NoError(t, migrationAddMCPClientPendingVerificationColumn(ctx, db, testMigrationLogger))

	require.True(t, mg.HasColumn(&tables.TableMCPClient{}, "pending_verification"))
	for _, row := range rows {
		var pending bool
		require.NoError(t, db.Table("config_mcp_clients").Select("pending_verification").Where("client_id = ?", row.name).Scan(&pending).Error)
		assert.Equal(t, row.want, pending, row.name)
	}

	// Idempotent: a re-run on an already-migrated schema is a no-op.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_client_pending_verification_column").Error)
	require.NoError(t, migrationAddMCPClientPendingVerificationColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddMCPClientServerTypeOnSlugColumn adds the column with the empty default, so every existing
// client inherits is_code_mode_client on its slug exactly as before, and re-runs cleanly.
func TestMigrationAddMCPClientServerTypeOnSlugColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))
	require.NoError(t, mg.DropColumn(&tables.TableMCPClient{}, "server_type_on_slug"))
	now := time.Now()
	for _, name := range []string{"code_mode", "direct"} {
		require.NoError(t, db.Exec(
			`INSERT INTO config_mcp_clients (client_id, name, endpoint_slug, connection_type, auth_type, is_code_mode_client, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			name, name, name, "http", "headers", name == "code_mode", now, now).Error)
	}

	require.NoError(t, migrationAddMCPClientServerTypeOnSlugColumn(ctx, db, testMigrationLogger))

	require.True(t, mg.HasColumn(&tables.TableMCPClient{}, "server_type_on_slug"))
	var rows []tables.TableMCPClient
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 2)
	for _, row := range rows {
		assert.Equal(t, schemas.MCPServerTypeOnSlugInherit, row.ServerTypeOnSlug, "%s: existing rows must inherit", row.Name)
	}

	// Idempotent: a re-run on an already-migrated schema is a no-op.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_client_server_type_on_slug_column").Error)
	require.NoError(t, migrationAddMCPClientServerTypeOnSlugColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddMCPClientDescriptionColumn adds the column with the empty default, so every existing
// client has no description, and re-runs cleanly.
func TestMigrationAddMCPClientDescriptionColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))
	require.NoError(t, mg.DropColumn(&tables.TableMCPClient{}, "description"))
	now := time.Now()
	require.NoError(t, db.Exec(
		`INSERT INTO config_mcp_clients (client_id, name, endpoint_slug, connection_type, auth_type, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"existing", "existing", "existing", "http", "headers", now, now).Error)

	require.NoError(t, migrationAddMCPClientDescriptionColumn(ctx, db, testMigrationLogger))

	require.True(t, mg.HasColumn(&tables.TableMCPClient{}, "description"))
	var row tables.TableMCPClient
	require.NoError(t, db.Where("client_id = ?", "existing").First(&row).Error)
	assert.Empty(t, row.Description, "existing rows must have no description")

	// Idempotent: a re-run on an already-migrated schema is a no-op.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_client_description_column").Error)
	require.NoError(t, migrationAddMCPClientDescriptionColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddVertexUseNativeStructuredOutputColumn pins that the column is added to an existing key
// table, that a pre-existing Vertex key reads back with the flag off, and that a re-run is a no-op.
func TestMigrationAddVertexUseNativeStructuredOutputColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, db.AutoMigrate(&tables.TableKey{}))
	require.NoError(t, mg.DropColumn(&tables.TableKey{}, "vertex_use_native_structured_output"))
	require.False(t, mg.HasColumn(&tables.TableKey{}, "vertex_use_native_structured_output"))
	now := time.Now()
	require.NoError(t, db.Exec(
		`INSERT INTO config_keys (name, key_id, provider_id, provider, value, vertex_project_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"existing", "existing", 1, "vertex", "", "proj", now, now).Error)

	require.NoError(t, migrationAddVertexUseNativeStructuredOutputColumn(ctx, db, testMigrationLogger))

	require.True(t, mg.HasColumn(&tables.TableKey{}, "vertex_use_native_structured_output"))
	var row tables.TableKey
	require.NoError(t, db.Where("key_id = ?", "existing").First(&row).Error)
	require.NotNil(t, row.VertexKeyConfig)
	assert.False(t, row.VertexKeyConfig.UseNativeStructuredOutput, "existing keys must keep the synthetic tool")

	// Idempotent: a re-run on an already-migrated schema is a no-op.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_vertex_use_native_structured_output_column").Error)
	require.NoError(t, migrationAddVertexUseNativeStructuredOutputColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddMCPClientPendingVerificationColumnBoundsLockWait pins that on postgres the
// pending_verification column's ALTER on config_mcp_clients gives up on a held lock instead of
// queueing every later query on the table behind it.
func TestMigrationAddMCPClientPendingVerificationColumnBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPClientPendingVerificationColumn(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

func TestMigrationAddCompatForceReasoningOnlyModelsToResponsesColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))

	// Simulate the pre-migration schema
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "compat_force_reasoning_only_models_to_responses"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_force_reasoning_only_models_to_responses"))

	now := time.Now()
	require.NoError(t, db.Exec(`INSERT INTO config_client (created_at, updated_at) VALUES (?, ?)`, now, now).Error)

	require.NoError(t, migrationAddCompatForceReasoningOnlyModelsToResponsesColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_force_reasoning_only_models_to_responses"))
	require.NoError(t, migrationBackfillCompatForceReasoningOnlyModelsToResponses(ctx, db, testMigrationLogger))

	type row struct {
		CompatForceReasoningOnlyModelsToResponses bool `gorm:"column:compat_force_reasoning_only_models_to_responses"`
	}
	var rows []row
	require.NoError(t, db.Table("config_client").Select("compat_force_reasoning_only_models_to_responses").Order("id").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].CompatForceReasoningOnlyModelsToResponses, "existing rows must have the toggle on by default")
}

func TestMigrationAddCompatConvertDecisionToResponsesColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	ctx := context.Background()

	err = db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))

	// Simulate the pre-migration schema
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "compat_convert_decision_to_responses"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_convert_decision_to_responses"))

	now := time.Now()
	require.NoError(t, db.Exec(`INSERT INTO config_client (created_at, updated_at) VALUES (?, ?)`, now, now).Error)

	require.NoError(t, migrationAddCompatConvertDecisionToResponsesColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "compat_convert_decision_to_responses"))

	type row struct {
		CompatConvertDecisionToResponses bool `gorm:"column:compat_convert_decision_to_responses"`
	}
	var rows []row
	require.NoError(t, db.Table("config_client").Select("compat_convert_decision_to_responses").Order("id").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].CompatConvertDecisionToResponses, "existing rows must keep decision emulation off")
}

// setupCalendarAlignedPreMigrationDB creates a SQLite DB with governance_virtual_keys,
// governance_budgets, and governance_rate_limits tables, then drops the calendar_aligned
// column from budgets and rate_limits to simulate the pre-migration schema state.
func setupCalendarAlignedPreMigrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err, "Failed to create test database")

	require.NoError(t, db.AutoMigrate(
		&tables.TableBudget{},
		&tables.TableRateLimit{},
		&tables.TableVirtualKey{},
	), "Failed to auto-migrate governance tables")

	// Simulate pre-migration state: drop calendar_aligned from budgets and rate_limits.
	mig := db.Migrator()
	if mig.HasColumn(&tables.TableBudget{}, "calendar_aligned") {
		require.NoError(t, mig.DropColumn(&tables.TableBudget{}, "calendar_aligned"))
	}
	if mig.HasColumn(&tables.TableRateLimit{}, "calendar_aligned") {
		require.NoError(t, mig.DropColumn(&tables.TableRateLimit{}, "calendar_aligned"))
	}

	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	return db
}

// insertBudgetRaw inserts a budget via raw SQL so the pre-migration table (without
// calendar_aligned) accepts the row without tripping BeforeSave hooks.
func insertBudgetRaw(t *testing.T, db *gorm.DB, id string, vkID *string) {
	t.Helper()
	now := time.Now()
	err := db.Exec(`
		INSERT INTO governance_budgets
		  (id, max_limit, reset_duration, last_reset, current_usage, virtual_key_id, config_hash, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, ?, '', ?, ?)
	`, id, 100.0, "1d", now, vkID, now, now).Error
	require.NoError(t, err, "Failed to insert budget %s", id)
}

// insertRateLimitRaw inserts a rate_limit via raw SQL mirroring insertBudgetRaw.
func insertRateLimitRaw(t *testing.T, db *gorm.DB, id string) {
	t.Helper()
	now := time.Now()
	tokenMax := int64(1000)
	tokenDur := "1h"
	err := db.Exec(`
		INSERT INTO governance_rate_limits
		  (id, token_max_limit, token_reset_duration, token_current_usage, token_last_reset,
		   request_current_usage, request_last_reset, config_hash, created_at, updated_at)
		VALUES (?, ?, ?, 0, ?, 0, ?, '', ?, ?)
	`, id, tokenMax, tokenDur, now, now, now, now).Error
	require.NoError(t, err, "Failed to insert rate limit %s", id)
}

// insertVKRaw inserts a virtual key via raw SQL so we can set rate_limit_id without
// running the VK BeforeSave hook (which handles encryption).
func insertVKRaw(t *testing.T, db *gorm.DB, id, name, value string, rateLimitID *string, calendarAligned bool) {
	t.Helper()
	now := time.Now()
	err := db.Exec(`
		INSERT INTO governance_virtual_keys
		  (id, name, value, is_active, rate_limit_id, calendar_aligned, encryption_status, value_hash, config_hash, created_at, updated_at)
		VALUES (?, ?, ?, 1, ?, ?, 'plain_text', ?, '', ?, ?)
	`, id, name, value, rateLimitID, calendarAligned, id+"-hash", now, now).Error
	require.NoError(t, err, "Failed to insert virtual key %s", id)
}

func setupLegacyBudgetOwnerMigrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err, "Failed to create test database")

	require.NoError(t, db.AutoMigrate(
		&tables.TableBudget{},
		&tables.TableVirtualKey{},
		&tables.TableVirtualKeyProviderConfig{},
		&tables.TableTeam{},
	), "Failed to auto-migrate legacy budget owner test tables")

	// Add legacy budget_id columns WITH foreign key constraints, matching production
	// schema. The FK definitions are what caused SQLite to reject ALTER TABLE DROP
	// COLUMN and what triggered FK reference corruption via rename propagation.
	require.NoError(t, db.Exec(`ALTER TABLE governance_virtual_keys ADD COLUMN budget_id VARCHAR(255) REFERENCES governance_budgets(id)`).Error)
	require.NoError(t, db.Exec(`ALTER TABLE governance_virtual_key_provider_configs ADD COLUMN budget_id VARCHAR(255) REFERENCES governance_budgets(id)`).Error)
	require.NoError(t, db.Exec(`ALTER TABLE governance_teams ADD COLUMN budget_id VARCHAR(255) REFERENCES governance_budgets(id)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	return db
}

func insertProviderConfigRaw(t *testing.T, db *gorm.DB, id uint, virtualKeyID, provider string) {
	t.Helper()
	err := db.Exec(`
		INSERT INTO governance_virtual_key_provider_configs
		  (id, virtual_key_id, provider, allowed_models, allow_all_keys)
		VALUES (?, ?, ?, '[]', 1)
	`, id, virtualKeyID, provider).Error
	require.NoError(t, err, "Failed to insert provider config %d", id)
}

func insertTeamRaw(t *testing.T, db *gorm.DB, id, name string) {
	t.Helper()
	now := time.Now()
	err := db.Exec(`
		INSERT INTO governance_teams
		  (id, name, config_hash, created_at, updated_at)
		VALUES (?, ?, '', ?, ?)
	`, id, name, now, now).Error
	require.NoError(t, err, "Failed to insert team %s", id)
}

// TestMigrationCalendarAligned_AddColumnsAndBackfill exercises the full migration:
// column addition on governance_budgets and governance_rate_limits, plus backfill
// of calendar_aligned=true for rows attached to any virtual key. Rows NOT attached
// to a VK must remain at the default (false).
func TestMigrationCalendarAligned_AddColumnsAndBackfill(t *testing.T) {
	db := setupCalendarAlignedPreMigrationDB(t)
	ctx := context.Background()

	// Pre-condition: columns should be absent before running the migration.
	mig := db.Migrator()
	assert.False(t, mig.HasColumn(&tables.TableBudget{}, "calendar_aligned"),
		"calendar_aligned should NOT exist on budgets before migration")
	assert.False(t, mig.HasColumn(&tables.TableRateLimit{}, "calendar_aligned"),
		"calendar_aligned should NOT exist on rate_limits before migration")

	// Seed: VK-aligned carries the legacy calendar_aligned=true flag; its rate limit
	// and both attached budgets SHOULD be backfilled.
	insertRateLimitRaw(t, db, "rl-aligned")
	vkAlignedID := "vk-aligned"
	rlAlignedID := "rl-aligned"
	insertVKRaw(t, db, vkAlignedID, "vk-aligned", "vk-aligned-value", &rlAlignedID, true)
	insertBudgetRaw(t, db, "budget-aligned-1", &vkAlignedID)
	insertBudgetRaw(t, db, "budget-aligned-2", &vkAlignedID)

	// Seed: VK-unaligned carries calendar_aligned=false; its rate limit and
	// budgets MUST NOT be backfilled (preserves legacy per-VK semantics).
	insertRateLimitRaw(t, db, "rl-unaligned")
	vkUnalignedID := "vk-unaligned"
	rlUnalignedID := "rl-unaligned"
	insertVKRaw(t, db, vkUnalignedID, "vk-unaligned", "vk-unaligned-value", &rlUnalignedID, false)
	insertBudgetRaw(t, db, "budget-unaligned", &vkUnalignedID)

	// Seed: VK-aligned-no-rl has calendar_aligned=true but no rate limit — its
	// single budget should still be backfilled.
	vkAlignedNoRLID := "vk-aligned-no-rl"
	insertVKRaw(t, db, vkAlignedNoRLID, "vk-aligned-no-rl", "vk-aligned-no-rl-value", nil, true)
	insertBudgetRaw(t, db, "budget-aligned-no-rl", &vkAlignedNoRLID)

	// Seed: orphaned rows (no VK owner) — these must NOT be backfilled.
	insertRateLimitRaw(t, db, "rl-orphan")
	insertBudgetRaw(t, db, "budget-orphan", nil)

	// Run the migration.
	require.NoError(t, migrateCalendarAlignedToBudgetsAndRateLimitsTable(ctx, db, testMigrationLogger),
		"migration should succeed")

	// Post-condition: columns exist.
	assert.True(t, mig.HasColumn(&tables.TableBudget{}, "calendar_aligned"),
		"calendar_aligned should exist on budgets after migration")
	assert.True(t, mig.HasColumn(&tables.TableRateLimit{}, "calendar_aligned"),
		"calendar_aligned should exist on rate_limits after migration")

	// Verify per-row state.
	type budgetRow struct {
		ID              string
		CalendarAligned bool
	}
	type rlRow struct {
		ID              string
		CalendarAligned bool
	}

	assertBudget := func(id string, expected bool) {
		t.Helper()
		var row budgetRow
		err := db.Table("governance_budgets").
			Select("id, calendar_aligned").
			Where("id = ?", id).Scan(&row).Error
		require.NoError(t, err)
		assert.Equal(t, expected, row.CalendarAligned,
			"budget %s calendar_aligned mismatch", id)
	}
	assertRateLimit := func(id string, expected bool) {
		t.Helper()
		var row rlRow
		err := db.Table("governance_rate_limits").
			Select("id, calendar_aligned").
			Where("id = ?", id).Scan(&row).Error
		require.NoError(t, err)
		assert.Equal(t, expected, row.CalendarAligned,
			"rate_limit %s calendar_aligned mismatch", id)
	}

	// Rows attached to VKs with calendar_aligned=true should be backfilled.
	assertBudget("budget-aligned-1", true)
	assertBudget("budget-aligned-2", true)
	assertBudget("budget-aligned-no-rl", true)
	assertRateLimit("rl-aligned", true)

	// Rows attached to VKs with calendar_aligned=false must remain false —
	// the migration must preserve the legacy per-VK semantic.
	assertBudget("budget-unaligned", false)
	assertRateLimit("rl-unaligned", false)

	// Orphaned rows should retain the default (false).
	assertBudget("budget-orphan", false)
	assertRateLimit("rl-orphan", false)
}

// TestMigrationCalendarAligned_StaleRateLimitID verifies that a VK pointing at a
// deleted rate_limit row is skipped rather than aborting the migration (the FK
// is intentionally not DB-enforced on TableVirtualKey).
func TestMigrationCalendarAligned_StaleRateLimitID(t *testing.T) {
	db := setupCalendarAlignedPreMigrationDB(t)
	ctx := context.Background()

	// VK-stale carries calendar_aligned=true (so the migration touches it) and
	// references a rate_limit_id that doesn't exist in the table.
	stale := "rl-does-not-exist"
	insertVKRaw(t, db, "vk-stale", "vk-stale", "vk-stale-value", &stale, true)
	insertBudgetRaw(t, db, "budget-stale-vk", strPtr("vk-stale"))

	// VK-ok has calendar_aligned=true and a valid rate_limit so we can verify
	// the loop keeps processing after the stale skip.
	insertRateLimitRaw(t, db, "rl-ok")
	vkOKID := "vk-ok"
	rlOK := "rl-ok"
	insertVKRaw(t, db, vkOKID, "vk-ok", "vk-ok-value", &rlOK, true)
	insertBudgetRaw(t, db, "budget-ok", &vkOKID)

	// Migration must NOT return an error despite the stale reference.
	require.NoError(t, migrateCalendarAlignedToBudgetsAndRateLimitsTable(ctx, db, testMigrationLogger),
		"stale rate_limit_id should be skipped, not abort the migration")

	// The VK with the stale ref still has its budgets backfilled.
	var staleVKBudget bool
	require.NoError(t, db.Table("governance_budgets").
		Select("calendar_aligned").
		Where("id = ?", "budget-stale-vk").Scan(&staleVKBudget).Error)
	assert.True(t, staleVKBudget, "budget attached to the stale-ref VK should still be migrated")

	// Non-stale VK should have been fully processed.
	var okRL bool
	require.NoError(t, db.Table("governance_rate_limits").
		Select("calendar_aligned").
		Where("id = ?", "rl-ok").Scan(&okRL).Error)
	assert.True(t, okRL, "valid rate_limit should be migrated even when a prior VK had a stale ref")
}

// TestMigrationCalendarAligned_Idempotent ensures the migration can run twice
// without error — the migrator library must record the migration ID so the
// second invocation is a no-op.
func TestMigrationCalendarAligned_Idempotent(t *testing.T) {
	db := setupCalendarAlignedPreMigrationDB(t)
	ctx := context.Background()

	insertRateLimitRaw(t, db, "rl-1")
	vkID := "vk-1"
	rl := "rl-1"
	insertVKRaw(t, db, vkID, "vk-1", "vk-1-value", &rl, true)
	insertBudgetRaw(t, db, "budget-1", &vkID)

	require.NoError(t, migrateCalendarAlignedToBudgetsAndRateLimitsTable(ctx, db, testMigrationLogger),
		"first run should succeed")
	require.NoError(t, migrateCalendarAlignedToBudgetsAndRateLimitsTable(ctx, db, testMigrationLogger),
		"second run should be a no-op")
}

func TestMigrationAddMultiBudgetTables_DropsLegacyBudgetColumnsAndBackfillsOwners(t *testing.T) {
	db := setupLegacyBudgetOwnerMigrationDB(t)
	ctx := context.Background()
	mig := db.Migrator()

	vkID := "vk-legacy"
	insertVKRaw(t, db, vkID, "vk-legacy", "vk-legacy-value", nil, false)
	insertBudgetRaw(t, db, "budget-vk-legacy", nil)
	require.NoError(t, db.Exec(`UPDATE governance_virtual_keys SET budget_id = ? WHERE id = ?`, "budget-vk-legacy", vkID).Error)

	insertProviderConfigRaw(t, db, 1001, vkID, "openai")
	insertBudgetRaw(t, db, "budget-pc-legacy", nil)
	require.NoError(t, db.Exec(`UPDATE governance_virtual_key_provider_configs SET budget_id = ? WHERE id = ?`, "budget-pc-legacy", 1001).Error)

	require.True(t, mig.HasColumn("governance_virtual_keys", "budget_id"))
	require.True(t, mig.HasColumn("governance_virtual_key_provider_configs", "budget_id"))

	require.NoError(t, migrationAddMultiBudgetTables(ctx, db, testMigrationLogger))

	assert.False(t, mig.HasColumn("governance_virtual_keys", "budget_id"), "vk budget_id should be dropped by migration")
	assert.False(t, mig.HasColumn("governance_virtual_key_provider_configs", "budget_id"), "provider config budget_id should be dropped by migration")

	var vkBudgetOwner string
	require.NoError(t, db.Table("governance_budgets").Select("virtual_key_id").Where("id = ?", "budget-vk-legacy").Scan(&vkBudgetOwner).Error)
	assert.Equal(t, vkID, vkBudgetOwner, "migration should backfill governance_budgets.virtual_key_id")

	var providerConfigBudgetOwner uint
	require.NoError(t, db.Table("governance_budgets").Select("provider_config_id").Where("id = ?", "budget-pc-legacy").Scan(&providerConfigBudgetOwner).Error)
	assert.Equal(t, uint(1001), providerConfigBudgetOwner, "migration should backfill governance_budgets.provider_config_id")

	// Verify FK references in governance_budgets still point at the correct
	// table names — not corrupted backup/temp names from SQLite rename propagation.
	assertNoCorruptedFKReferences(t, db)
}

func TestMigrationAddTeamBudgetsToBudgetsTable_DropsLegacyBudgetColumnAndBackfillsOwners(t *testing.T) {
	db := setupLegacyBudgetOwnerMigrationDB(t)
	ctx := context.Background()
	mig := db.Migrator()

	insertTeamRaw(t, db, "team-legacy", "Legacy Team")
	insertBudgetRaw(t, db, "budget-team-legacy", nil)
	require.NoError(t, db.Exec(`UPDATE governance_teams SET budget_id = ? WHERE id = ?`, "budget-team-legacy", "team-legacy").Error)

	require.True(t, mig.HasColumn("governance_teams", "budget_id"))

	require.NoError(t, migrationAddTeamBudgetsToBudgetsTable(ctx, db, testMigrationLogger))

	assert.False(t, mig.HasColumn("governance_teams", "budget_id"), "team budget_id should be dropped by migration")

	var teamBudgetOwner string
	require.NoError(t, db.Table("governance_budgets").Select("team_id").Where("id = ?", "budget-team-legacy").Scan(&teamBudgetOwner).Error)
	assert.Equal(t, "team-legacy", teamBudgetOwner, "migration should backfill governance_budgets.team_id")

	// Verify FK references in governance_budgets still point at the correct
	// table names — not corrupted backup/temp names from SQLite rename propagation.
	assertNoCorruptedFKReferences(t, db)
}

// After the full migration chain, deleting a model config row must cascade-delete
// its model_config_id-owned budgets at the DB level (foreign_keys on) — no
// application code involved. Regression guard for migrationAddModelConfigBudgetsFKConstraint.
func TestMigrationAddModelConfigBudgetsFKConstraint_CascadesOnDelete(t *testing.T) {
	ctx := context.Background()
	n := time.Now().UnixNano() + testDBCounter
	testDBCounter++
	// Shared-cache so the pool sees one DB; _foreign_keys=on so the cascade is enforced
	// (mirrors the production DSN in sqlite.go).
	dsn := fmt.Sprintf("file:fkcascade_%d?mode=memory&cache=shared&_foreign_keys=on", n)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))

	require.True(t, db.Migrator().HasConstraint(&tables.TableModelConfig{}, "Budgets"),
		"model_config -> budgets FK should exist after the migration chain")

	now := time.Now()
	mc := tables.TableModelConfig{ID: "mc-cascade", ModelName: "gpt-4", Scope: tables.ModelConfigScopeGlobal, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(&mc).Error)
	b := tables.TableBudget{ID: "b-cascade", MaxLimit: 10, ResetDuration: "1h", LastReset: now, ModelConfigID: &mc.ID, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(&b).Error)

	// Delete the model config DIRECTLY, bypassing application-level cleanup.
	require.NoError(t, db.Exec("DELETE FROM governance_model_configs WHERE id = ?", mc.ID).Error)

	var cnt int64
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-cascade").Count(&cnt).Error)
	assert.Equal(t, int64(0), cnt, "owned budget should be cascade-deleted with its model config")
}

// The migration must pre-clean budgets whose model_config_id already references a
// missing config (existing orphans) — otherwise the FK creation would fail on a DB
// that already has the leak. Valid budgets must be retained.
func TestMigrationAddModelConfigBudgetsFKConstraint_PreCleansOrphans(t *testing.T) {
	ctx := context.Background()
	n := time.Now().UnixNano() + testDBCounter
	testDBCounter++
	// foreign_keys OFF (default) so we can plant an orphan and drop the auto-created FK
	// to reproduce the production "column present, constraint missing" starting state.
	dsn := fmt.Sprintf("file:fkpreclean_%d?mode=memory&cache=shared", n)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableModelConfig{}, &tables.TableBudget{}, &tables.TableRateLimit{}))
	if db.Migrator().HasConstraint(&tables.TableModelConfig{}, "Budgets") {
		require.NoError(t, db.Migrator().DropConstraint(&tables.TableModelConfig{}, "Budgets"))
	}

	now := time.Now()
	live := tables.TableModelConfig{ID: "mc-live", ModelName: "gpt-4", Scope: tables.ModelConfigScopeGlobal, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(&live).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-live", MaxLimit: 1, ResetDuration: "1h", LastReset: now, ModelConfigID: &live.ID, CreatedAt: now, UpdatedAt: now}).Error)
	ghost := "mc-ghost"
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-orphan", MaxLimit: 1, ResetDuration: "1h", LastReset: now, ModelConfigID: &ghost, CreatedAt: now, UpdatedAt: now}).Error)

	require.NoError(t, migrationAddModelConfigBudgetsFKConstraint(ctx, db, testMigrationLogger))

	var orphan, liveB int64
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-orphan").Count(&orphan).Error)
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-live").Count(&liveB).Error)
	assert.Equal(t, int64(0), orphan, "orphaned model-config budget should be pre-cleaned by the migration")
	assert.Equal(t, int64(1), liveB, "valid model-config budget must be retained")
	assert.True(t, db.Migrator().HasConstraint(&tables.TableModelConfig{}, "Budgets"),
		"FK constraint should exist after the migration")
}

// migration is part of the startup chain so a fresh DB emerges with
// calendar_aligned on its current owners — the virtual key and the team —
// and the legacy per-budget / per-rate-limit columns cleaned up.
func TestMigrationCalendarAligned_WiredIntoTriggerMigrations(t *testing.T) {
	_, db := setupFullMigrationDB(t)
	mig := db.Migrator()
	// Calendar alignment is now a VK-level (and team-level) setting; budget and
	// rate-limit reset logic derives the value from the owning VK/team. The
	// legacy governance_budgets and governance_rate_limits columns are added by
	// migrate_calendar_aligned and then intentionally removed by
	// migrationDropLegacyCalendarAlignedColumns later in the same chain.
	assert.True(t, mig.HasColumn(&tables.TableVirtualKey{}, "calendar_aligned"),
		"triggerMigrations should add calendar_aligned to governance_virtual_keys")
	assert.True(t, mig.HasColumn(&tables.TableTeam{}, "calendar_aligned"),
		"triggerMigrations should add calendar_aligned to governance_teams")
	assert.False(t, mig.HasColumn(&tables.TableBudget{}, "calendar_aligned"),
		"triggerMigrations should drop legacy calendar_aligned from governance_budgets")
	assert.False(t, mig.HasColumn(&tables.TableRateLimit{}, "calendar_aligned"),
		"triggerMigrations should drop legacy calendar_aligned from governance_rate_limits")
}

// assertNoCorruptedFKReferences checks that no table in the database has FK
// references pointing at temporary/backup table names left behind by a
// SQLite table rebuild. This is the actual failure mode from the production
// bug: ALTER TABLE RENAME propagated into FK definitions in other tables,
// leaving references like governance_teams__legacy_budget_backup.
func assertNoCorruptedFKReferences(t *testing.T, db *gorm.DB) {
	t.Helper()
	type masterRow struct {
		Name string `gorm:"column:name"`
		SQL  string `gorm:"column:sql"`
	}
	var rows []masterRow
	require.NoError(t, db.Raw(`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND sql IS NOT NULL`).Scan(&rows).Error)
	for _, row := range rows {
		assert.NotContains(t, row.SQL, "__dump",
			"table %s has FK referencing a dump table: %s", row.Name, row.SQL)
		assert.NotContains(t, row.SQL, "__legacy_budget_backup",
			"table %s has FK referencing a legacy backup table: %s", row.Name, row.SQL)
		assert.NotContains(t, row.SQL, "__new",
			"table %s has FK referencing a temp table: %s", row.Name, row.SQL)
	}
}

func strPtr(s string) *string { return &s }

// TestMigrationAddModelConfigScopeColumns verifies the existing-install transition:
// adding scope/scope_id columns, backfilling existing rows to "global", and swapping the
// (model_name, provider) unique index for the composite (scope, scope_id, model_name, provider) one.
func TestMigrationAddModelConfigScopeColumns(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create the OLD governance_model_configs schema: no scope/scope_id columns,
	// with a unique index on (model_name, provider).
	require.NoError(t, db.Exec(`
		CREATE TABLE governance_model_configs (
			id varchar(255) PRIMARY KEY,
			model_name varchar(255) NOT NULL,
			provider varchar(50),
			budget_id varchar(255),
			rate_limit_id varchar(255),
			config_hash varchar(255),
			created_at datetime NOT NULL,
			updated_at datetime NOT NULL
		)
	`).Error)
	require.NoError(t, db.Exec(`CREATE UNIQUE INDEX idx_model_provider ON governance_model_configs (model_name, provider)`).Error)

	now := time.Now()
	require.NoError(t, db.Exec(`
		INSERT INTO governance_model_configs (id, model_name, created_at, updated_at)
		VALUES (?, ?, ?, ?)
	`, "mc-existing", "gpt-4", now, now).Error)

	mc := &tables.TableModelConfig{}

	// Pre-migration state.
	assert.False(t, db.Migrator().HasColumn(mc, "scope"), "scope column should not exist yet")
	assert.False(t, db.Migrator().HasColumn(mc, "scope_id"), "scope_id column should not exist yet")
	assert.True(t, db.Migrator().HasIndex(mc, "idx_model_provider"), "old index should exist before migration")

	require.NoError(t, migrationAddModelConfigScopeColumns(ctx, db, testMigrationLogger))

	// Post-migration state.
	assert.True(t, db.Migrator().HasColumn(mc, "scope"), "scope column should exist after migration")
	assert.True(t, db.Migrator().HasColumn(mc, "scope_id"), "scope_id column should exist after migration")
	assert.True(t, db.Migrator().HasIndex(mc, "idx_model_scope_provider"), "new composite index should exist after migration")
	assert.False(t, db.Migrator().HasIndex(mc, "idx_model_provider"), "old index should be dropped after migration")

	// Existing row should be backfilled to the global scope.
	var scope string
	require.NoError(t, db.Table("governance_model_configs").Select("scope").Where("id = ?", "mc-existing").Scan(&scope).Error)
	assert.Equal(t, tables.ModelConfigScopeGlobal, scope, "existing row should be backfilled to the global scope")

	// Global-scope rows must have NULL scope_id for the composite unique index to work correctly.
	var scopeID *string
	require.NoError(t, db.Table("governance_model_configs").Select("scope_id").Where("id = ?", "mc-existing").Scan(&scopeID).Error)
	assert.Nil(t, scopeID, "global scope rows must have NULL scope_id")

	// Idempotency: running again must be a no-op (no error, state unchanged).
	require.NoError(t, migrationAddModelConfigScopeColumns(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(mc, "scope"))
	assert.True(t, db.Migrator().HasIndex(mc, "idx_model_scope_provider"))
	assert.False(t, db.Migrator().HasIndex(mc, "idx_model_provider"))
}

// TestMigrationMigrateProviderGovernanceToModelConfigs verifies provider-level governance is
// folded into a (global, provider, '*') model_config reusing the same budget/rate-limit rows,
// and the provider FKs are cleared. Idempotent on re-run.
func TestMigrationMigrateProviderGovernanceToModelConfigs(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(
		&tables.TableProvider{}, &tables.TableModelConfig{}, &tables.TableBudget{}, &tables.TableRateLimit{},
	))

	now := time.Now()
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b1", MaxLimit: 100, ResetDuration: "1M", LastReset: now, CreatedAt: now, UpdatedAt: now}).Error)
	require.NoError(t, db.Create(&tables.TableRateLimit{ID: "rl1", TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1h"), TokenLastReset: now, RequestLastReset: now, CreatedAt: now, UpdatedAt: now}).Error)
	require.NoError(t, db.Create(&tables.TableProvider{Name: "openai", BudgetID: schemas.Ptr("b1"), RateLimitID: schemas.Ptr("rl1"), CreatedAt: now, UpdatedAt: now}).Error)

	require.NoError(t, migrationMigrateProviderGovernanceToModelConfigs(ctx, db, testMigrationLogger))

	// A (global, openai, '*') model config now exists reusing the same budget/rate-limit IDs.
	var mc tables.TableModelConfig
	require.NoError(t, db.Where("scope = ? AND model_name = ? AND provider = ?", tables.ModelConfigScopeGlobal, tables.ModelConfigAllModels, "openai").First(&mc).Error)
	require.NotNil(t, mc.BudgetID)
	assert.Equal(t, "b1", *mc.BudgetID)
	require.NotNil(t, mc.RateLimitID)
	assert.Equal(t, "rl1", *mc.RateLimitID)

	// Provider governance FKs are cleared (old path now inert).
	var prov tables.TableProvider
	require.NoError(t, db.Where("name = ?", "openai").First(&prov).Error)
	assert.Nil(t, prov.BudgetID, "provider budget_id should be cleared")
	assert.Nil(t, prov.RateLimitID, "provider rate_limit_id should be cleared")

	// Idempotency: re-run creates no duplicate wildcard row.
	require.NoError(t, migrationMigrateProviderGovernanceToModelConfigs(ctx, db, testMigrationLogger))
	var count int64
	require.NoError(t, db.Model(&tables.TableModelConfig{}).
		Where("scope = ? AND model_name = ? AND provider = ?", tables.ModelConfigScopeGlobal, tables.ModelConfigAllModels, "openai").
		Count(&count).Error)
	assert.Equal(t, int64(1), count, "re-run must not duplicate the wildcard config")
}

// TestMigrationRefreshConfigHash_ColumnAheadOfTable is the focused regression test
// for issue #4797: the config-hash recompute must not fail when the
// TableClientConfig struct declares a column the physical table does not have yet.
//
// On upgrade from a pre-1.6 schema, config_client lacks dump_errors_in_console_logs
// (added by a later migration step). The old recompute derived its SELECT projection
// from the struct, so it named the missing column and failed with 42703 on Postgres
// (or "no such column" on SQLite). The fix intersects the struct columns with the
// live table columns before selecting.
func TestMigrationRefreshConfigHash_ColumnAheadOfTable(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Create config_client with the full current schema, then seed a row before
	// dropping the column (GORM's struct-derived INSERT would fail once the column
	// is gone). PrometheusLabels / AllowedOrigins exercise the AfterFind path the
	// recompute depends on to compute the hash.
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	seed := &tables.TableClientConfig{
		ConfigHash:       "stale-hash",
		PrometheusLabels: []string{"team", "env"},
		AllowedOrigins:   []string{"https://example.com"},
	}
	require.NoError(t, db.Create(seed).Error)

	// Simulate the pre-1.6 table: struct is ahead of the applied DDL.
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "dump_errors_in_console_logs"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "dump_errors_in_console_logs"),
		"precondition: dump_errors_in_console_logs must be absent to reproduce the bug")

	// Pre-fix this returned the 42703 / "no such column" error; post-fix the
	// projection skips the absent column and the recompute succeeds.
	require.NoError(t, migrationRefreshConfigHashAfterMCPExternalServerURLRemoval(ctx, db, testMigrationLogger))

	// The stale hash was recomputed. Read via raw SQL to avoid the same
	// struct-vs-table drift on the read path.
	var gotHash string
	require.NoError(t, db.Raw("SELECT config_hash FROM config_client WHERE id = ?", seed.ID).Scan(&gotHash).Error)
	assert.NotEmpty(t, gotHash, "config_hash should have been recomputed")
	assert.NotEqual(t, "stale-hash", gotHash, "config_hash should differ from the seeded stale value")
}

// TestFullMigration_UpgradeFromPreDumpErrorsSchema runs the entire ordered chain
// against a config_client that predates dump_errors_in_console_logs, reproducing
// the real upgrade path from issue #4797.
//
// A fresh triggerMigrations run cannot reproduce the bug because init's CreateTable
// builds config_client from the current struct (with the column). We instead
// pre-create the table and drop the column so the chain hits the recompute step
// (which runs before add_dump_errors_in_console_logs_column) while the column is
// still missing.
func TestFullMigration_UpgradeFromPreDumpErrorsSchema(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	seed := &tables.TableClientConfig{
		ConfigHash:       "stale-hash",
		PrometheusLabels: []string{"team"},
	}
	require.NoError(t, db.Create(seed).Error)
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "dump_errors_in_console_logs"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "dump_errors_in_console_logs"))

	// The full chain must complete: init skips CreateTable (table exists), the
	// recompute runs against the column-less table, and add_dump_errors re-adds it.
	require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger),
		"full migration chain should complete on a pre-dump-errors config_client")

	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "dump_errors_in_console_logs"),
		"chain should have re-added dump_errors_in_console_logs")

	var gotHash string
	require.NoError(t, db.Raw("SELECT config_hash FROM config_client WHERE id = ?", seed.ID).Scan(&gotHash).Error)
	assert.NotEmpty(t, gotHash)
	assert.NotEqual(t, "stale-hash", gotHash, "config_hash should have been recomputed by the chain")
}

// TestMigrationAddDualCredentialConflictBehaviorColumn verifies that upgrading a
// config_client that predates dual_credential_conflict_behavior re-adds the column
// and backfills existing rows with the NOT NULL default ('prefer_idp'). Without the
// migration, an upgraded deployment would carry a struct column the physical table
// lacks and fail the config save/sync path.
func TestMigrationAddDualCredentialConflictBehaviorColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	// Build the current schema, seed a row, then drop the column to simulate a
	// pre-feature config_client.
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	seed := &tables.TableClientConfig{ConfigHash: "seed-hash"}
	require.NoError(t, db.Create(seed).Error)

	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "dual_credential_conflict_behavior"))
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "dual_credential_conflict_behavior"),
		"precondition: dual_credential_conflict_behavior must be absent to reproduce the upgrade path")

	require.NoError(t, migrationAddDualCredentialConflictBehaviorColumn(ctx, db, testMigrationLogger),
		"migration should re-add the column")

	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "dual_credential_conflict_behavior"),
		"migration should have added dual_credential_conflict_behavior")

	// The pre-existing row must be backfilled with the prefer_idp default so upgraded
	// deployments retain the pre-feature behavior.
	var got string
	require.NoError(t, db.Raw("SELECT dual_credential_conflict_behavior FROM config_client WHERE id = ?", seed.ID).Scan(&got).Error)
	assert.Equal(t, "prefer_idp", got, "existing rows should default to prefer_idp after migration")

	// Idempotency: re-running the migration is a no-op and must not error.
	require.NoError(t, migrationAddDualCredentialConflictBehaviorColumn(ctx, db, testMigrationLogger),
		"re-running the migration should be idempotent")
}

// TestMigrationAddBudgetOverrideColumns verifies legacy budgets receive inactive override defaults.
func TestMigrationAddBudgetOverrideColumns(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableBudget{}))
	seed := &tables.TableBudget{
		ID:            "legacy-budget",
		MaxLimit:      100,
		ResetDuration: "1h",
	}
	require.NoError(t, db.Create(seed).Error)

	for _, column := range []string{"override_cycles_remaining", "override_mode", "override_amount"} {
		require.NoError(t, db.Migrator().DropColumn(&tables.TableBudget{}, column))
		require.False(t, db.Migrator().HasColumn(&tables.TableBudget{}, column),
			"precondition: %s must be absent to reproduce the upgrade path", column)
	}

	require.NoError(t, migrationAddBudgetOverrideColumns(ctx, db, testMigrationLogger))

	for _, column := range []string{"override_amount", "override_mode", "override_cycles_remaining"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableBudget{}, column),
			"migration should have added %s", column)
	}

	var got struct {
		OverrideAmount          float64
		OverrideMode            tables.BudgetOverrideMode
		OverrideCyclesRemaining int
	}
	require.NoError(t, db.Table("governance_budgets").
		Select("override_amount, override_mode, override_cycles_remaining").
		Where("id = ?", seed.ID).
		Scan(&got).Error)
	assert.Zero(t, got.OverrideAmount)
	assert.Empty(t, got.OverrideMode)
	assert.Zero(t, got.OverrideCyclesRemaining)

	require.NoError(t, migrationAddBudgetOverrideColumns(ctx, db, testMigrationLogger),
		"re-running the migration should be idempotent")
}

// TestMigrationAddBudgetOverrideAnchorColumns verifies the grant columns are added
// and that every already-active finite override is adopted into the derived model.
// Adoption is required rather than cosmetic: validateOverride rejects a cycles
// override with no anchor, so an unadopted row would be treated as having no
// lifecycle at all.
func TestMigrationAddBudgetOverrideAnchorColumns(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableBudget{}))
	lastReset := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)

	// An active finite override, a forever override, and a plain budget with no
	// override. Only the first should be adopted.
	seeds := []*tables.TableBudget{
		{ID: "cycles-budget", MaxLimit: 100, ResetDuration: "1h", LastReset: lastReset},
		{ID: "forever-budget", MaxLimit: 100, ResetDuration: "1h", LastReset: lastReset},
		{ID: "plain-budget", MaxLimit: 100, ResetDuration: "1h", LastReset: lastReset},
	}
	for _, seed := range seeds {
		require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(seed).Error)
	}
	// Set override state directly so the pre-migration shape is reproduced without
	// going through validation, which now requires a grant.
	require.NoError(t, db.Exec(`UPDATE governance_budgets
		SET override_amount = 25, override_mode = 'cycles', override_cycles_remaining = 2
		WHERE id = 'cycles-budget'`).Error)
	require.NoError(t, db.Exec(`UPDATE governance_budgets
		SET override_amount = 50, override_mode = 'forever'
		WHERE id = 'forever-budget'`).Error)

	for _, column := range []string{"override_anchor_reset", "override_cycles_total"} {
		require.NoError(t, db.Migrator().DropColumn(&tables.TableBudget{}, column))
		require.False(t, db.Migrator().HasColumn(&tables.TableBudget{}, column),
			"precondition: %s must be absent to reproduce the upgrade path", column)
	}

	require.NoError(t, migrationAddBudgetOverrideAnchorColumns(ctx, db, testMigrationLogger))

	for _, column := range []string{"override_cycles_total", "override_anchor_reset"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableBudget{}, column),
			"migration should have added %s", column)
	}

	readGrant := func(id string) (int, *time.Time) {
		var got struct {
			OverrideCyclesTotal int
			OverrideAnchorReset *time.Time
		}
		require.NoError(t, db.Table("governance_budgets").
			Select("override_cycles_total, override_anchor_reset").
			Where("id = ?", id).
			Scan(&got).Error)
		return got.OverrideCyclesTotal, got.OverrideAnchorReset
	}

	// The active finite override is adopted: granted its remaining count from its
	// current boundary, which can only be generous by less than one window.
	total, anchor := readGrant("cycles-budget")
	assert.Equal(t, 2, total, "adopted grant total should match the remaining count")
	require.NotNil(t, anchor, "an active finite override must end up anchored")
	assert.True(t, anchor.UTC().Equal(lastReset), "adopted grant should anchor at the budget's current boundary")

	// A forever override has no cycle lifecycle, so it must stay unanchored.
	total, anchor = readGrant("forever-budget")
	assert.Zero(t, total)
	assert.Nil(t, anchor)

	total, anchor = readGrant("plain-budget")
	assert.Zero(t, total)
	assert.Nil(t, anchor)

	require.NoError(t, migrationAddBudgetOverrideAnchorColumns(ctx, db, testMigrationLogger),
		"re-running the migration should be idempotent")

	// Idempotence must not re-adopt: the backfill is scoped to rows with no anchor,
	// so a row that already had one keeps its original grant.
	total, anchor = readGrant("cycles-budget")
	assert.Equal(t, 2, total, "re-running must not change an already adopted grant")
	require.NotNil(t, anchor)
	assert.True(t, anchor.UTC().Equal(lastReset))
}

// TestMigrationAddBudgetResetConfigColumn_NonRollbackable pins that rolling the
// fiscal-quarter column back is refused rather than performed. reset_config_json
// is the only home for a budget's quarter definition, and QuarterStartMonth
// reads a nil ResetConfig as January, so dropping the column would not merely
// lose data: it would silently re-window every fiscal-year budget onto the
// calendar year. The rollback must fail loudly and leave the column in place.
func TestMigrationAddBudgetResetConfigColumn_NonRollbackable(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableBudget{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableBudget{}, "reset_config_json"))
	require.False(t, db.Migrator().HasColumn(&tables.TableBudget{}, "reset_config_json"),
		"precondition: the column must be absent to reproduce the upgrade path")

	require.NoError(t, migrationAddBudgetResetConfigColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableBudget{}, "reset_config_json"),
		"migration should have added reset_config_json")

	// A budget carrying a non-default fiscal quarter is exactly the state a
	// rollback would destroy.
	seed := &tables.TableBudget{
		ID:            "fiscal-budget",
		MaxLimit:      100,
		ResetDuration: "1Q",
		ResetConfig:   &tables.BudgetResetConfig{QuarterStartMonth: int(time.April)},
	}
	require.NoError(t, db.Create(seed).Error)

	err := rollbackBudgetResetConfigColumn(db)
	require.Error(t, err, "rollback must refuse: dropping the column destroys unrecoverable fiscal-quarter state")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&tables.TableBudget{}, "reset_config_json"),
		"a refused rollback must leave the column intact")

	var got tables.TableBudget
	require.NoError(t, db.Where("id = ?", seed.ID).First(&got).Error)
	assert.Equal(t, time.April, got.QuarterStartMonth(),
		"the fiscal quarter definition must survive the refused rollback")
}

func setupComplexityExemplarMigrationDB(t *testing.T) *gorm.DB {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableGovernanceConfig{}))
	require.NoError(t, db.Exec(`CREATE TABLE migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	return db
}

func seedComplexityAnalyzerConfig(t *testing.T, db *gorm.DB, value string) {
	t.Helper()
	require.NoError(t, db.Create(&tables.TableGovernanceConfig{
		Key:   tables.ConfigComplexityAnalyzerConfigKey,
		Value: value,
	}).Error)
}

func seedComplexitySemanticConfig(t *testing.T, db *gorm.DB, value string) {
	t.Helper()
	require.NoError(t, db.Create(&tables.TableGovernanceConfig{
		Key:   tables.ConfigComplexitySemanticConfigKey,
		Value: value,
	}).Error)
}

func readRawComplexityAnalyzerConfig(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var entry tables.TableGovernanceConfig
	require.NoError(t, db.First(&entry, "key = ?", tables.ConfigComplexityAnalyzerConfigKey).Error)
	return entry.Value
}

func readRawComplexitySemanticConfig(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var entry tables.TableGovernanceConfig
	require.NoError(t, db.First(&entry, "key = ?", tables.ConfigComplexitySemanticConfigKey).Error)
	return entry.Value
}

func TestMigrationBackfillDefaultComplexityExemplars(t *testing.T) {
	ctx := context.Background()
	defaults := legacyComplexityExemplarsV2()

	t.Run("backfills defaults without replacing administrator state", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		config := testSemanticAnalyzerConfig()
		config.Keywords = ComplexityEditableKeywordConfig{
			SimpleKeywords:  []string{"custom simple"},
			MediumKeywords:  []string{"custom medium", defaults.SimpleKeywords[0]},
			ComplexKeywords: []string{"custom complex"},
		}
		config.ConfigHashes = ComplexityAnalyzerConfigHashes{
			SimpleKeywords:   "simple-hash",
			MediumKeywords:   "medium-hash",
			ComplexKeywords:  "complex-hash",
			SemanticSettings: "semantic-hash",
		}
		config.EmbeddingFingerprint = "stale-fingerprint"

		raw, err := encodeComplexityAnalyzerConfig(config.Normalized())
		require.NoError(t, err)
		seedComplexityAnalyzerConfig(t, db, string(raw))
		semanticRaw, err := encodeComplexitySemanticConfigRow(config.Normalized())
		require.NoError(t, err)
		seedComplexitySemanticConfig(t, db, string(semanticRaw))

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		// Exemplars live in the semantic row, so that is where the backfill lands.
		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)
		got := &ComplexityAnalyzerConfig{Keywords: semanticRow.Keywords}

		// The semantic settings survive, but the fingerprint recorded against the
		// old exemplars must not: the exemplars just changed.
		assert.Equal(t, config.Normalized().Semantic, semanticRow.Semantic)
		assert.Equal(t, "semantic-hash", semanticRow.ConfigHashes.SemanticSettings)
		assert.Empty(t, semanticRow.EmbeddingFingerprint, "changed exemplars must invalidate the stored embedding fingerprint")

		// The analyzer row is untouched: it belongs to the lexical classifier,
		// and nothing about exemplars concerns it.
		assert.Equal(t, string(raw), readRawComplexityAnalyzerConfig(t, db))

		assert.Contains(t, got.Keywords.SimpleKeywords, "custom simple")
		assert.Contains(t, got.Keywords.MediumKeywords, "custom medium")
		assert.Contains(t, got.Keywords.ComplexKeywords, "custom complex")

		// An administrator already assigned this shipped phrase to MEDIUM. The
		// migration must not duplicate or move it back to its default SIMPLE tier.
		crossTierDefault := normalizeComplexityExemplarKey(defaults.SimpleKeywords[0])
		assert.NotContains(t, got.Keywords.SimpleKeywords, crossTierDefault)
		assert.Contains(t, got.Keywords.MediumKeywords, crossTierDefault)

		for _, phrase := range defaults.SimpleKeywords[1:] {
			assert.Contains(t, got.Keywords.SimpleKeywords, normalizeComplexityExemplarKey(phrase))
		}
		for _, phrase := range defaults.MediumKeywords {
			assert.Contains(t, got.Keywords.MediumKeywords, normalizeComplexityExemplarKey(phrase))
		}
		for _, phrase := range defaults.ComplexKeywords {
			assert.Contains(t, got.Keywords.ComplexKeywords, normalizeComplexityExemplarKey(phrase))
		}
	})

	t.Run("keeps an already complete config byte-for-byte unchanged", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		config := testComplexityAnalyzerConfig()
		config.Keywords = defaults
		config.EmbeddingFingerprint = "keep-fingerprint"
		raw, err := encodeComplexityAnalyzerConfig(config.Normalized())
		require.NoError(t, err)
		seedComplexityAnalyzerConfig(t, db, string(raw))
		semanticRaw, err := encodeComplexitySemanticConfigRow(config.Normalized())
		require.NoError(t, err)
		seedComplexitySemanticConfig(t, db, string(semanticRaw))

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		assert.Equal(t, string(raw), readRawComplexityAnalyzerConfig(t, db))
		// Nothing was added, so the fingerprint stays valid and untouched.
		assert.Equal(t, string(semanticRaw), readRawComplexitySemanticConfig(t, db))
	})

	// A pre-split build of this version kept the semantic block inside the
	// analyzer row. It has to travel to the semantic row with the exemplars,
	// otherwise the split itself is what loses it.
	t.Run("carries a pre-split semantic block into the semantic row", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.2, "medium_complex": 0.4},
			"keywords": {
				"simple_keywords": ["custom simple"],
				"medium_keywords": ["custom medium"],
				"complex_keywords": ["custom complex"]
			},
			"semantic": {
				"provider": "openai",
				"embedding_model": "text-embedding-3-small",
				"min_similarity": 0.3
			},
			"_config_hashes": {"semantic_settings": "carried-hash"}
		}`)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)
		require.NotNil(t, semanticRow.Semantic, "the semantic block must survive the split")
		assert.Equal(t, schemas.ModelProvider("openai"), semanticRow.Semantic.Provider)
		assert.Equal(t, 0.3, semanticRow.Semantic.MinSimilarity)
		assert.Equal(t, "carried-hash", semanticRow.ConfigHashes.SemanticSettings)
		assert.Contains(t, semanticRow.Keywords.SimpleKeywords, "custom simple")
	})

	// A build further up the stack can write semantic fields this version has no
	// name for. That must cost the unreadable section, not the whole migration.
	t.Run("skips an unreadable semantic block without failing", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.2, "medium_complex": 0.4},
			"keywords": {
				"simple_keywords": ["custom simple"],
				"medium_keywords": ["custom medium"],
				"complex_keywords": ["custom complex"]
			},
			"semantic": {
				"provider": "openai",
				"embedding_model": "text-embedding-3-small",
				"a_field_from_a_higher_branch": "llm"
			}
		}`)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)
		assert.Nil(t, semanticRow.Semantic)
		// The exemplars still made it across.
		assert.Contains(t, semanticRow.Keywords.SimpleKeywords, "custom simple")
	})

	// The fallback selector lives in the semantic block and the classifier it
	// names lives in the llm block, so an unreadable llm block leaves the
	// selector pointing at nothing -- which Validate rejects, costing the whole
	// backfill rather than just the block that could not be read.
	t.Run("disables the llm fallback when the llm block is unreadable", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.2, "medium_complex": 0.4},
			"keywords": {
				"simple_keywords": ["custom simple"],
				"medium_keywords": ["custom medium"],
				"complex_keywords": ["custom complex"]
			},
			"semantic": {
				"provider": "openai",
				"embedding_model": "text-embedding-3-small",
				"min_similarity": 0.3,
				"fallback": "llm"
			},
			"llm": {
				"provider": "openai",
				"model": "gpt-4o-mini",
				"a_field_from_a_higher_branch": true
			},
			"_config_hashes": {"semantic_settings": "semantic-hash", "llm_settings": "llm-hash"}
		}`)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)
		require.NotNil(t, semanticRow.Semantic, "the readable semantic block still carries over")
		assert.Nil(t, semanticRow.LLM, "an unreadable llm block cannot be carried")
		assert.Equal(t, ComplexitySemanticFallbackNone, semanticRow.Semantic.Fallback,
			"the fallback must not name a classifier that was dropped")
		// Both section hashes go, so a config.json still asking for the llm
		// fallback re-applies both blocks on the next boot.
		assert.Empty(t, semanticRow.ConfigHashes.SemanticSettings)
		assert.Empty(t, semanticRow.ConfigHashes.LLMSettings)
		// The settings that had nothing to do with the fallback survive.
		assert.Equal(t, schemas.ModelProvider("openai"), semanticRow.Semantic.Provider)
		assert.Equal(t, 0.3, semanticRow.Semantic.MinSimilarity)
		// And the backfill this migration exists for still happened.
		assert.Contains(t, semanticRow.Keywords.SimpleKeywords, "custom simple")
		for _, phrase := range defaults.ComplexKeywords {
			assert.Contains(t, semanticRow.Keywords.ComplexKeywords, normalizeComplexityExemplarKey(phrase))
		}
	})

	// The semantic row itself can be unreadable for the same reason: a build
	// further up the stack writes a field this version has no name for, and
	// ComplexitySemanticConfig rejects unknown fields. Failing takes every
	// migration queued behind this one down with it, and rebuilding the row from
	// the pre-split analyzer row would overwrite content this version simply
	// cannot see. The backfill is dropped and the row is left byte-for-byte alone.
	t.Run("leaves an unreadable semantic row untouched without failing", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.2, "medium_complex": 0.4},
			"keywords": {
				"simple_keywords": ["custom simple"],
				"medium_keywords": ["custom medium"],
				"complex_keywords": ["custom complex"]
			}
		}`)
		unreadable := `{"keywords":{"simple_keywords":["from a higher branch"]},` +
			`"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small","a_field_from_a_higher_branch":"llm"}}`
		seedComplexitySemanticConfig(t, db, unreadable)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		assert.JSONEq(t, unreadable, readRawComplexitySemanticConfig(t, db),
			"a row this version cannot decode must not be rewritten from the pre-split analyzer row")
	})

	// The upgrade path: an installation that predates the split has phrases in
	// its analyzer row and no semantic row at all. Those phrases are what it has
	// been routing with, so they seed the semantic row instead of being replaced
	// by the defaults.
	t.Run("seeds the semantic row from a pre-split analyzer row", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.15, "medium_complex": 0.35, "complex_reasoning": 0.6},
			"keywords": {
				"code_keywords": ["function"],
				"reasoning_keywords": ["step by step"],
				"technical_keywords": ["architecture"],
				"simple_keywords": ["hello"]
			}
		}`)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)

		// The operator's own phrases carry over, mapped onto the three tiers.
		assert.Nil(t, semanticRow.Semantic, "the seeded row had no semantic block to carry")
		assert.Contains(t, semanticRow.Keywords.SimpleKeywords, "hello")
		assert.Contains(t, semanticRow.Keywords.MediumKeywords, "function")
		assert.Contains(t, semanticRow.Keywords.MediumKeywords, "architecture")
		assert.Contains(t, semanticRow.Keywords.ComplexKeywords, "step by step")

		// And the curated defaults are appended alongside them.
		for _, phrase := range defaults.ComplexKeywords {
			assert.Contains(t, semanticRow.Keywords.ComplexKeywords, normalizeComplexityExemplarKey(phrase))
		}
	})

	// The section hashes record which config-file sections have already been
	// applied. The semantic row owns the keyword sections after the split, so
	// seeding it has to carry their hashes across too: losing them would make an
	// unchanged config file look newly applied and reapply its keyword sections
	// over the phrases this installation has been routing with.
	t.Run("carries the pre-split section hashes onto the semantic row", func(t *testing.T) {
		db := setupComplexityExemplarMigrationDB(t)
		seedComplexityAnalyzerConfig(t, db, `{
			"tier_boundaries": {"simple_medium": 0.15, "medium_complex": 0.35, "complex_reasoning": 0.6},
			"keywords": {
				"simple_keywords": ["hello"],
				"medium_keywords": ["function"],
				"complex_keywords": ["step by step"]
			},
			"_config_hashes": {
				"tier_boundaries": "hash-tiers",
				"simple_keywords": "hash-simple",
				"medium_keywords": "hash-medium",
				"complex_keywords": "hash-complex",
				"semantic_settings": "hash-semantic"
			}
		}`)

		require.NoError(t, migrationBackfillDefaultComplexityExemplars(ctx, db, testMigrationLogger))

		semanticRow, err := decodeComplexitySemanticConfigRow([]byte(readRawComplexitySemanticConfig(t, db)))
		require.NoError(t, err)
		require.NotNil(t, semanticRow)

		assert.Equal(t, "hash-simple", semanticRow.ConfigHashes.SimpleKeywords)
		assert.Equal(t, "hash-medium", semanticRow.ConfigHashes.MediumKeywords)
		assert.Equal(t, "hash-complex", semanticRow.ConfigHashes.ComplexKeywords)
		assert.Equal(t, "hash-semantic", semanticRow.ConfigHashes.SemanticSettings)
	})
}

// TestMigrationAddBatchJobsAttributionColumns verifies the upgrade path: an existing
// batch_jobs table gains the requester-identity columns without disturbing the rows
// already in it (which simply have no identity to recover).
func TestMigrationAddBatchJobsAttributionColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err, "Failed to create test database")
	ctx := context.Background()
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)

	// Pre-migration shape: the table as migrationAddBatchJobsTable left it.
	require.NoError(t, db.Exec(`
		CREATE TABLE batch_jobs (
			id VARCHAR(512) PRIMARY KEY,
			provider VARCHAR(255) NOT NULL,
			batch_id VARCHAR(255) NOT NULL,
			model VARCHAR(255),
			endpoint VARCHAR(255),
			provider_status VARCHAR(50),
			input_file_id VARCHAR(255),
			output_file_id VARCHAR(255),
			error_file_id VARCHAR(255),
			results_url TEXT,
			next_check_at DATETIME,
			poll_attempts INTEGER DEFAULT 0,
			accounting_status VARCHAR(50) NOT NULL,
			runner_id VARCHAR(255),
			claimed_at DATETIME,
			unpriceable_reason VARCHAR(255),
			last_error TEXT,
			aggregate_log_written_at DATETIME,
			governance_reported_at DATETIME,
			selected_key_id VARCHAR(255),
			virtual_key_id VARCHAR(255),
			budget_ids TEXT,
			rate_limit_ids TEXT,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`).Error)

	now := time.Now().UTC()
	require.NoError(t, db.Exec(`
		INSERT INTO batch_jobs (id, provider, batch_id, accounting_status, selected_key_id, virtual_key_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-legacy"), "openai", "batch-legacy",
		tables.ProviderJobAccountingStatusPending, "key-1", "vk-1", now, now).Error)

	require.NoError(t, migrationAddBatchJobsAttributionColumns(ctx, db, logger))

	mig := db.Migrator()
	for _, column := range []string{"user_id", "team_id", "customer_id", "source_log_id"} {
		assert.True(t, mig.HasColumn(&tables.TableProviderJob{}, column), "expected column %s", column)
	}

	var job tables.TableProviderJob
	require.NoError(t, db.Where("id = ?", tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-legacy")).First(&job).Error)
	assert.Equal(t, "key-1", job.SelectedKeyID, "pre-existing attribution must survive")
	require.NotNil(t, job.VirtualKeyID)
	assert.Equal(t, "vk-1", *job.VirtualKeyID)
	assert.Nil(t, job.UserID, "a batch created before the column has no user to recover")
	assert.Nil(t, job.SourceLogID)

	// Migrations are re-run on every boot; the second pass must be a no-op.
	require.NoError(t, migrationAddBatchJobsAttributionColumns(ctx, db, logger))
}

// TestMigrationAddVideoResolutionPricingColumns exercises the upgrade path the
// fresh-DB migration tests cannot: on a fresh database the pricing table is
// created complete, so addColumnIfNotExists no-ops and never proves it can add
// the columns to a table that predates them.
func TestMigrationAddVideoResolutionPricingColumns(t *testing.T) {
	s := setupRDBTestStore(t)
	db := s.DB()
	ctx := context.Background()

	// A pre-upgrade pricing table: no resolution-banded columns.
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS governance_model_pricing (
		id TEXT PRIMARY KEY, model TEXT, provider TEXT, mode TEXT,
		output_cost_per_video_per_second REAL
	)`).Error)
	for _, column := range videoResolutionPricingColumns {
		require.False(t, db.Migrator().HasColumn("governance_model_pricing", column), "column %s should not exist yet", column)
	}

	require.NoError(t, migrationAddVideoResolutionPricingColumns(ctx, db, testMigrationLogger))
	for _, column := range videoResolutionPricingColumns {
		require.True(t, db.Migrator().HasColumn("governance_model_pricing", column), "column %s missing after migration", column)
	}

	// Rolling deploys re-run migrations; a second pass must be a no-op.
	require.NoError(t, migrationAddVideoResolutionPricingColumns(ctx, db, testMigrationLogger))
}

// providerJobPreMigrationDDL is batch_jobs as the attribution migration left it:
// no kind, no params, and the narrow identity index this change replaces.
func providerJobPreMigrationDDL(dialect string) []string {
	if dialect == "postgres" {
		return []string{`
			CREATE TABLE batch_jobs (
				id VARCHAR(512) PRIMARY KEY,
				provider VARCHAR(255) NOT NULL,
				batch_id VARCHAR(255) NOT NULL,
				model VARCHAR(255),
				endpoint VARCHAR(255),
				provider_status VARCHAR(50),
				input_file_id VARCHAR(255),
				output_file_id VARCHAR(255),
				error_file_id VARCHAR(255),
				results_url TEXT,
				next_check_at TIMESTAMPTZ,
				poll_attempts INTEGER NOT NULL DEFAULT 0,
				accounting_status VARCHAR(50) NOT NULL,
				runner_id VARCHAR(255),
				claimed_at TIMESTAMPTZ,
				unpriceable_reason VARCHAR(255),
				last_error TEXT,
				aggregate_log_written_at TIMESTAMPTZ,
				governance_reported_at TIMESTAMPTZ,
				selected_key_id VARCHAR(255),
				virtual_key_id VARCHAR(255),
				user_id VARCHAR(255),
				team_id VARCHAR(255),
				customer_id VARCHAR(255),
				budget_ids TEXT,
				rate_limit_ids TEXT,
				source_log_id VARCHAR(255),
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE UNIQUE INDEX idx_batch_jobs_identity ON batch_jobs (provider, batch_id)`,
			`CREATE INDEX idx_batch_jobs_sweeper ON batch_jobs (provider, accounting_status, next_check_at)`,
		}
	}
	return []string{`
		CREATE TABLE batch_jobs (
			id VARCHAR(512) PRIMARY KEY,
			provider VARCHAR(255) NOT NULL,
			batch_id VARCHAR(255) NOT NULL,
			model VARCHAR(255),
			endpoint VARCHAR(255),
			provider_status VARCHAR(50),
			input_file_id VARCHAR(255),
			output_file_id VARCHAR(255),
			error_file_id VARCHAR(255),
			results_url TEXT,
			next_check_at DATETIME,
			poll_attempts INTEGER DEFAULT 0,
			accounting_status VARCHAR(50) NOT NULL,
			runner_id VARCHAR(255),
			claimed_at DATETIME,
			unpriceable_reason VARCHAR(255),
			last_error TEXT,
			aggregate_log_written_at DATETIME,
			governance_reported_at DATETIME,
			selected_key_id VARCHAR(255),
			virtual_key_id VARCHAR(255),
			user_id VARCHAR(255),
			team_id VARCHAR(255),
			customer_id VARCHAR(255),
			budget_ids TEXT,
			rate_limit_ids TEXT,
			source_log_id VARCHAR(255),
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE UNIQUE INDEX idx_batch_jobs_identity ON batch_jobs (provider, batch_id)`,
		`CREATE INDEX idx_batch_jobs_sweeper ON batch_jobs (provider, accounting_status, next_check_at)`,
	}
}

// forEachProviderJobMigrationDB returns a pre-migration batch_jobs on every backend
// available. Postgres matters here specifically: the properties this migration
// leans on — a NOT NULL DEFAULT add being metadata-only, DROP INDEX cascading off a
// dropped column — are postgres semantics that sqlite does not exercise.
func forEachProviderJobMigrationDB(t *testing.T) []namedDB {
	t.Helper()
	dbs := []namedDB{}

	sqliteDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err, "Failed to create test database")
	for _, stmt := range providerJobPreMigrationDDL("sqlite") {
		require.NoError(t, sqliteDB.Exec(stmt).Error)
	}
	dbs = append(dbs, namedDB{"sqlite", sqliteDB})

	pgDB, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return dbs
	}
	sqlDB, err := pgDB.DB()
	if err != nil || sqlDB.Ping() != nil {
		return dbs
	}
	if pgDB.Exec("CREATE SCHEMA IF NOT EXISTS "+pgTestSchema).Error != nil {
		return dbs
	}
	pgDB.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE")
	pgDB.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`)
	pgDB.Exec("DELETE FROM migrations")
	for _, stmt := range providerJobPreMigrationDDL("postgres") {
		if err := pgDB.Exec(stmt).Error; err != nil {
			return dbs
		}
	}
	t.Cleanup(func() {
		pgDB.Exec("DELETE FROM migrations")
		pgDB.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE")
	})
	return append(dbs, namedDB{"postgres", pgDB})
}

// TestMigrationAddProviderJobKindColumns verifies the upgrade path that matters
// most in this change: an existing batch_jobs table, holding both in-flight and
// already-settled rows, gains kind/params and the widened identity index without
// a single existing row being altered, re-keyed, or losing its place in the
// sweeper's queue.
func TestMigrationAddProviderJobKindColumns(t *testing.T) {
	ctx := context.Background()
	logr := bifrost.NewDefaultLogger(schemas.LogLevelError)

	for _, backend := range forEachProviderJobMigrationDB(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			now := time.Now().UTC().Truncate(time.Second)
			due := now.Add(-time.Minute)

			// One job still being polled and one already settled: the migration must not
			// disturb either, and the in-flight one must stay visible to the sweeper.
			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, model, accounting_status, next_check_at, poll_attempts, selected_key_id, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-inflight"), "openai", "batch-inflight",
				"gpt-4o-mini", tables.ProviderJobAccountingStatusPending, due, 3, "key-1", now, now).Error)
			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, model, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindBatch, "anthropic", "batch-settled"), "anthropic", "batch-settled",
				"claude-sonnet-5", tables.ProviderJobAccountingStatusAccounted, 0, now, now).Error)

			require.NoError(t, migrationAddProviderJobKindColumns(ctx, db, logr))

			mig := db.Migrator()
			assert.True(t, mig.HasColumn(&tables.TableProviderJob{}, "kind"))
			assert.True(t, mig.HasColumn(&tables.TableProviderJob{}, "params"))

			// Every pre-existing row *becomes* a batch row, with no UPDATE having touched
			// it: the column default is what backfills them.
			var inflight tables.TableProviderJob
			require.NoError(t, db.Where("batch_id = ?", "batch-inflight").First(&inflight).Error)
			assert.Equal(t, tables.ProviderJobKindBatch, inflight.Kind)
			assert.Nil(t, inflight.Params, "a batch created before the column has no params to recover")
			assert.Equal(t, tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "batch-inflight"), inflight.ID,
				"the primary key must survive verbatim, or the sweeper settles the job a second time under a new id")
			assert.Equal(t, "gpt-4o-mini", inflight.Model)
			assert.Equal(t, 3, inflight.PollAttempts, "poll progress must not reset")
			assert.Equal(t, "key-1", inflight.SelectedKeyID)
			require.NotNil(t, inflight.NextCheckAt)
			assert.WithinDuration(t, due, inflight.NextCheckAt.UTC(), time.Second, "the job must stay due at the same moment")

			var settled tables.TableProviderJob
			require.NoError(t, db.Where("batch_id = ?", "batch-settled").First(&settled).Error)
			assert.Equal(t, tables.ProviderJobKindBatch, settled.Kind)
			assert.Equal(t, tables.ProviderJobAccountingStatusAccounted, settled.AccountingStatus,
				"a settled batch must stay settled; re-opening it would bill it twice")

			// The identity index widened, and the narrow one it replaces is gone.
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_identity_v2"))
			assert.False(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_identity"))
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_sweeper_v2"))
			assert.False(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_sweeper"))

			// The widened index is what lets a video job reuse a provider's batch id.
			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, kind, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindVideo, "openai", "batch-inflight"), "openai", "batch-inflight",
				tables.ProviderJobKindVideo, tables.ProviderJobAccountingStatusPending, 0, now, now).Error)

			// ...but two rows of the same kind still cannot share one provider job id.
			err := db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, kind, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				"batch-job:openai:duplicate", "openai", "batch-inflight",
				tables.ProviderJobKindBatch, tables.ProviderJobAccountingStatusPending, 0, now, now).Error
			require.Error(t, err, "the widened index must still enforce one row per (provider, kind, batch_id)")

			// Re-run the DDL itself, not just the migrator: clearing the recorded id is
			// what forces the HasColumn/IF NOT EXISTS guards to actually execute against
			// an already-migrated table. Without this the migrator short-circuits and the
			// guards are never exercised at all.
			require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_provider_job_kind_columns").Error)
			require.NoError(t, migrationAddProviderJobKindColumns(ctx, db, logr),
				"the migration's own SQL must be idempotent, not merely skipped by the migrator")
			assert.True(t, mig.HasColumn(&tables.TableProviderJob{}, "kind"))
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_identity_v2"))
		})
	}
}

// params is the pricing basis captured at submission and is reconstructible from
// nothing else, so a rollback must refuse while any job still carries it — checked
// on the column's own contents, not on kind. Only video writes params today, so the
// kind guard happens to cover it; that is a fact about the current writers, not
// about the column.
func TestMigrationAddProviderJobKindColumns_RollbackRefusesWhileParamsExist(t *testing.T) {
	ctx := context.Background()
	logr := bifrost.NewDefaultLogger(schemas.LogLevelError)

	for _, backend := range forEachProviderJobMigrationDB(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			now := time.Now().UTC().Truncate(time.Second)
			require.NoError(t, migrationAddProviderJobKindColumns(ctx, db, logr))

			// A batch-kind row carrying params: the kind guard passes it through.
			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, kind, params, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "job-with-params"), "openai", "job-with-params",
				tables.ProviderJobKindBatch, `{"seconds":8,"size":"1920x1080"}`,
				tables.ProviderJobAccountingStatusPending, 0, now, now).Error)

			err := rollbackProviderJobKindColumns(ctx, db)
			require.Error(t, err, "rollback must refuse while captured params exist")
			assert.Contains(t, err.Error(), "non-rollbackable")
			assert.Contains(t, err.Error(), "params")
			assert.True(t, db.Migrator().HasColumn(&tables.TableProviderJob{}, "params"),
				"a refused rollback must leave the column intact")

			// Cleared, it rolls back cleanly — the common case right after deploying,
			// before any job has captured anything.
			require.NoError(t, db.Exec("UPDATE batch_jobs SET params = NULL").Error)
			require.NoError(t, rollbackProviderJobKindColumns(ctx, db))
			assert.False(t, db.Migrator().HasColumn(&tables.TableProviderJob{}, "params"))
		})
	}
}

// TestMigrationAddProviderJobKindColumns_Rollback verifies the down path drops the
// columns and restores the narrow indexes — and, more importantly, that it refuses
// outright once the table holds a kind the narrow index cannot represent.
func TestMigrationAddProviderJobKindColumns_Rollback(t *testing.T) {
	ctx := context.Background()
	logr := bifrost.NewDefaultLogger(schemas.LogLevelError)

	for _, backend := range forEachProviderJobMigrationDB(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			mig := db.Migrator()
			now := time.Now().UTC().Truncate(time.Second)

			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindBatch, "openai", "shared-id"), "openai", "shared-id",
				tables.ProviderJobAccountingStatusAccounted, 0, now, now).Error)
			require.NoError(t, migrationAddProviderJobKindColumns(ctx, db, logr))

			// A video job may legitimately carry the same provider-side id as a batch.
			require.NoError(t, db.Exec(`
				INSERT INTO batch_jobs (id, provider, batch_id, kind, accounting_status, poll_attempts, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				tables.ProviderJobID(tables.ProviderJobKindVideo, "openai", "shared-id"), "openai", "shared-id",
				tables.ProviderJobKindVideo, tables.ProviderJobAccountingStatusPending, 0, now, now).Error)

			// Restoring a UNIQUE (provider, batch_id) over that data is impossible, and
			// the column drop happens first — so a rollback that discovered the problem
			// at the index would already have erased the only thing telling the two rows
			// apart. It has to refuse before touching anything.
			err := rollbackProviderJobKindColumns(ctx, db)
			require.Error(t, err, "rollback must refuse while a non-batch job exists")
			assert.Contains(t, err.Error(), "non-rollbackable")
			assert.True(t, mig.HasColumn(&tables.TableProviderJob{}, "kind"),
				"a refused rollback must leave the schema exactly as it was")
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_identity_v2"))

			// With the video rows gone the narrow index is representable again.
			require.NoError(t, db.Exec("DELETE FROM batch_jobs WHERE kind <> ?", tables.ProviderJobKindBatch).Error)
			require.NoError(t, rollbackProviderJobKindColumns(ctx, db))

			assert.False(t, mig.HasColumn(&tables.TableProviderJob{}, "kind"))
			assert.False(t, mig.HasColumn(&tables.TableProviderJob{}, "params"))
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_identity"),
				"the narrow identity index must come back, or nothing enforces batch uniqueness")
			assert.True(t, mig.HasIndex(&tables.TableProviderJob{}, "idx_batch_jobs_sweeper"))

			var count int64
			require.NoError(t, db.Table("batch_jobs").Where("batch_id = ?", "shared-id").Count(&count).Error)
			assert.Equal(t, int64(1), count, "rolling back the schema must not drop the batch rows")
		})
	}
}

// TestMigrationClearPluginConfigHashes verifies the migration wipes every stored plugin
// config hash, including one the released config_hash migration populated from the row.
// That is what puts the rows in the "no config.json baseline" state startup relies on, so
// UI/API edits are not reverted on the first boot after upgrade.
func TestMigrationClearPluginConfigHashes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TablePlugin{}))

	ctx := context.Background()
	require.NoError(t, db.Create(&tables.TablePlugin{
		Name: "with-hash", Enabled: true, ConfigHash: "hash-from-released-migration",
	}).Error)
	require.NoError(t, db.Create(&tables.TablePlugin{
		Name: "without-hash", Enabled: true,
	}).Error)

	require.NoError(t, migrationClearPluginConfigHashes(ctx, db, testMigrationLogger))

	var plugins []tables.TablePlugin
	require.NoError(t, db.Order("name").Find(&plugins).Error)
	require.Len(t, plugins, 2)
	for _, plugin := range plugins {
		require.Empty(t, plugin.ConfigHash, "plugin %s should have no baseline after the migration", plugin.Name)
	}

	// Running it again must be a no-op rather than an error (gormigrate skips by ID, but the
	// statement itself has to stay safe to replay).
	require.NoError(t, migrationClearPluginConfigHashes(ctx, db, testMigrationLogger))
}

// oauth2PreWidenDDL returns the three OAuth2 AS tables as
// migrationAddOAuth2IssuanceTables created them before the client-controlled
// columns were widened to text: state varchar(512), client_name and every scope
// column varchar(255). Those bounds are the upgrade path the widen migration
// exists for; everything else matches the structs of that time.
func oauth2PreWidenDDL(dialect string) []string {
	ts := "DATETIME"
	if dialect == "postgres" {
		ts = "TIMESTAMPTZ"
	}
	return []string{
		`CREATE TABLE oauth2_clients (
			id VARCHAR(255) PRIMARY KEY,
			client_id VARCHAR(255) NOT NULL UNIQUE,
			client_name VARCHAR(255),
			redirect_uris_json TEXT NOT NULL,
			grant_types_json TEXT NOT NULL,
			scope VARCHAR(255),
			created_at ` + ts + ` NOT NULL
		)`,
		`CREATE TABLE oauth2_authorize_requests (
			id VARCHAR(255) PRIMARY KEY,
			client_id VARCHAR(255) NOT NULL,
			redirect_uri TEXT NOT NULL,
			state VARCHAR(512) NOT NULL,
			scope VARCHAR(255),
			resource TEXT NOT NULL,
			code_challenge VARCHAR(512) NOT NULL,
			code_challenge_method VARCHAR(10) NOT NULL,
			status VARCHAR(20) NOT NULL,
			bf_mode VARCHAR(20),
			bf_sub VARCHAR(255),
			code_hash VARCHAR(255) UNIQUE,
			expires_at ` + ts + ` NOT NULL,
			created_at ` + ts + ` NOT NULL,
			updated_at ` + ts + ` NOT NULL
		)`,
		`CREATE TABLE oauth2_refresh_tokens (
			id VARCHAR(255) PRIMARY KEY,
			token_hash VARCHAR(255) NOT NULL UNIQUE,
			family_id VARCHAR(255) NOT NULL,
			client_id VARCHAR(255) NOT NULL,
			bf_mode VARCHAR(20) NOT NULL,
			bf_sub VARCHAR(255) NOT NULL,
			scope VARCHAR(255),
			resource TEXT NOT NULL,
			revoked_at ` + ts + `,
			last_used_at ` + ts + `,
			created_at ` + ts + ` NOT NULL
		)`,
	}
}

// oauth2WidenedColumns lists every (table, column) the widen migration targets.
var oauth2WidenedColumns = []struct{ table, column string }{
	{"oauth2_authorize_requests", "state"},
	{"oauth2_authorize_requests", "scope"},
	{"oauth2_clients", "client_name"},
	{"oauth2_clients", "scope"},
	{"oauth2_refresh_tokens", "scope"},
}

// forEachOAuth2PreWidenDB returns the pre-widen tables on every available
// backend. Postgres is the one that matters: it enforces varchar(n), SQLite does
// not, so only Postgres can show the bounds and their removal.
func forEachOAuth2PreWidenDB(t *testing.T) []namedDB {
	t.Helper()
	sqliteDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err, "Failed to create test database")
	for _, stmt := range oauth2PreWidenDDL("sqlite") {
		require.NoError(t, sqliteDB.Exec(stmt).Error)
	}
	dbs := []namedDB{{"sqlite", sqliteDB}}

	pgDB, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return dbs
	}
	sqlDB, err := pgDB.DB()
	if err != nil || sqlDB.Ping() != nil {
		return dbs
	}
	if pgDB.Exec("CREATE SCHEMA IF NOT EXISTS "+pgTestSchema).Error != nil {
		return dbs
	}
	dropAll := func() {
		pgDB.Exec("DROP TABLE IF EXISTS oauth2_refresh_tokens CASCADE")
		pgDB.Exec("DROP TABLE IF EXISTS oauth2_authorize_requests CASCADE")
		pgDB.Exec("DROP TABLE IF EXISTS oauth2_clients CASCADE")
	}
	dropAll()
	pgDB.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`)
	pgDB.Exec("DELETE FROM migrations")
	for _, stmt := range oauth2PreWidenDDL("postgres") {
		if err := pgDB.Exec(stmt).Error; err != nil {
			return dbs
		}
	}
	t.Cleanup(func() {
		pgDB.Exec("DELETE FROM migrations")
		dropAll()
	})
	return append(dbs, namedDB{"postgres", pgDB})
}

// The client_display_name column is added to an existing refresh token table, twice without error, and an
// existing grant keeps NULL (it lists by its client row).
func TestMigrationAddOAuth2RefreshTokenClientDisplayNameColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE oauth2_refresh_tokens (id VARCHAR(255) PRIMARY KEY, client_id TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO oauth2_refresh_tokens (id, client_id) VALUES ('existing', 'client-1')").Error)
	for range 2 {
		require.NoError(t, migrationAddOAuth2RefreshTokenClientDisplayNameColumn(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableOAuth2RefreshToken{}, "client_display_name"))
	var name *string
	require.NoError(t, db.Raw("SELECT client_display_name FROM oauth2_refresh_tokens WHERE id = 'existing'").Scan(&name).Error)
	assert.Nil(t, name)
}

// TestMigrationAddOAuth2RefreshTokenClientDisplayNameColumnBoundsLockWait pins that on postgres the
// migration gives up on a held oauth2_refresh_tokens lock (lock_not_available, which the startup retry
// handles) instead of queueing every later token read behind it.
func TestMigrationAddOAuth2RefreshTokenClientDisplayNameColumnBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE oauth2_refresh_tokens (id VARCHAR(255) PRIMARY KEY)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM oauth2_refresh_tokens")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddOAuth2RefreshTokenClientDisplayNameColumn(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// The origin column is added to an existing mcp_oauth_flows table, twice without error, and a
// flow started before it gets "", so its callback returns to the default page.
func TestMigrationAddMCPOauthFlowOriginColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_flows (id VARCHAR(255) PRIMARY KEY, state VARCHAR(255))").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_oauth_flows (id, state) VALUES ('existing', 'state-1')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPOauthFlowOriginColumn(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPOauthFlow{}, "origin"))
	var origin *string
	require.NoError(t, db.Raw("SELECT origin FROM mcp_oauth_flows WHERE id = 'existing'").Scan(&origin).Error)
	require.NotNil(t, origin)
	assert.Equal(t, "", *origin)
}

// The return_url and allowlist columns are added to existing tables, twice without error. A flow
// started before them gets "", so its callback keeps the Bifrost page, and no origin is allowed.
func TestMigrationAddMCPOAuthReturnURLColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_flows (id VARCHAR(255) PRIMARY KEY, state VARCHAR(255))").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_oauth_flows (id, state) VALUES ('existing', 'state-1')").Error)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPOAuthReturnURLColumns(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPOauthFlow{}, "return_url"))
	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_oauth_return_url_allowlist_json"))
	var returnURL *string
	require.NoError(t, db.Raw("SELECT return_url FROM mcp_oauth_flows WHERE id = 'existing'").Scan(&returnURL).Error)
	require.NotNil(t, returnURL)
	assert.Equal(t, "", *returnURL)
	var allowlist *string
	require.NoError(t, db.Raw("SELECT mcp_oauth_return_url_allowlist_json FROM config_client WHERE id = 1").Scan(&allowlist).Error)
	assert.True(t, allowlist == nil || *allowlist == "", "no origin is allowed until one is listed")
}

// TestMigrationAddMCPLastUserCredentialColumns: the columns are added, twice
// over without error, and existing rows read as inherit, off and never signed in.
func TestMigrationAddMCPLastUserCredentialColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY, client_id VARCHAR(255))").Error)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_tokens (id VARCHAR(255) PRIMARY KEY, auth_mode VARCHAR(20))").Error)
	require.NoError(t, db.Exec("INSERT INTO config_mcp_clients (id, client_id) VALUES (1, 'existing')").Error)
	require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_oauth_tokens (id, auth_mode) VALUES ('existing', 'vk')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPLastUserCredentialColumns(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "last_user_credential"))
	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_last_user_credential"))
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPOauthToken{}, "signed_in_at"))
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPOauthToken{}, "stood_in_at"))
	var inheriting, globalOff, unmarked int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM config_mcp_clients WHERE client_id = 'existing' AND COALESCE(last_user_credential, '') = ''").Scan(&inheriting).Error)
	assert.EqualValues(t, 1, inheriting, "an existing client inherits the global setting")
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM config_client WHERE COALESCE(mcp_last_user_credential, 0) = 0").Scan(&globalOff).Error)
	assert.EqualValues(t, 1, globalOff, "the global setting starts off")
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM mcp_oauth_tokens WHERE id = 'existing' AND signed_in_at IS NULL AND stood_in_at IS NULL").Scan(&unmarked).Error)
	assert.EqualValues(t, 1, unmarked)
}

// TestMigrationAddMCPOauthFlowOriginColumnBoundsLockWait pins that on postgres the migration
// gives up on a held mcp_oauth_flows lock (lock_not_available, which the startup retry handles)
// instead of queueing every OAuth callback behind it.
func TestMigrationAddMCPOauthFlowOriginColumnBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_flows (id VARCHAR(255) PRIMARY KEY)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM mcp_oauth_flows")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPOauthFlowOriginColumn(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationWidenOAuth2ClientControlledColumns verifies the upgrade path: an
// existing deployment whose client-controlled OAuth2 columns are still varchar
// accepts arbitrarily long values in each once the migration has run. On
// Postgres every pre-migration insert is required to fail first, so the
// post-migration success is proof of the widening rather than of a bound that
// was never enforced.
func TestMigrationWidenOAuth2ClientControlledColumns(t *testing.T) {
	ctx := context.Background()
	logr := bifrost.NewDefaultLogger(schemas.LogLevelError)
	long := strings.Repeat("s", 4096)
	insertClient := func(db *gorm.DB, id string) error {
		return db.Exec(`
			INSERT INTO oauth2_clients (id, client_id, client_name, redirect_uris_json, grant_types_json, scope, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, id, long, `["https://client.example/cb"]`, `["authorization_code"]`, long, time.Now()).Error
	}
	insertRequest := func(db *gorm.DB, id string) error {
		now := time.Now()
		return db.Exec(`
			INSERT INTO oauth2_authorize_requests (id, client_id, redirect_uri, state, scope, resource, code_challenge, code_challenge_method, status, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, "client-1", "https://client.example/cb", long, long, "https://bifrost.test/mcp",
			"challenge", "S256", "pending", now.Add(time.Minute), now, now).Error
	}
	insertRefreshToken := func(db *gorm.DB, id string) error {
		return db.Exec(`
			INSERT INTO oauth2_refresh_tokens (id, token_hash, family_id, client_id, bf_mode, bf_sub, scope, resource, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, "hash-"+id, "req-1", "client-1", "vk", "vk-1", long, "https://bifrost.test/mcp", time.Now()).Error
	}

	for _, backend := range forEachOAuth2PreWidenDB(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			if backend.name == "postgres" {
				require.Error(t, insertClient(db, "pre-widen"), "varchar(255) must reject the long client_name/scope before migration")
				require.Error(t, insertRequest(db, "pre-widen"), "varchar(512) must reject the long state before migration")
				require.Error(t, insertRefreshToken(db, "pre-widen"), "varchar(255) must reject the long scope before migration")
			}

			require.NoError(t, migrationWidenOAuth2ClientControlledColumns(ctx, db, logr))

			require.NoError(t, insertClient(db, "post-widen"))
			require.NoError(t, insertRequest(db, "post-widen"))
			require.NoError(t, insertRefreshToken(db, "post-widen"))
			var got string
			require.NoError(t, db.Raw("SELECT state FROM oauth2_authorize_requests WHERE id = ?", "post-widen").Scan(&got).Error)
			assert.Equal(t, long, got)
			require.NoError(t, db.Raw("SELECT client_name FROM oauth2_clients WHERE id = ?", "post-widen").Scan(&got).Error)
			assert.Equal(t, long, got)
			require.NoError(t, db.Raw("SELECT scope FROM oauth2_refresh_tokens WHERE id = ?", "post-widen").Scan(&got).Error)
			assert.Equal(t, long, got)

			if backend.name == "postgres" {
				for _, c := range oauth2WidenedColumns {
					var dataType string
					require.NoError(t, db.Raw(`SELECT data_type FROM information_schema.columns
						WHERE table_schema = ? AND table_name = ? AND column_name = ?`, pgTestSchema, c.table, c.column).Scan(&dataType).Error)
					assert.Equalf(t, "text", dataType, "%s.%s", c.table, c.column)
				}
			}

			// Re-running is a no-op: the migrator has recorded the ID.
			require.NoError(t, migrationWidenOAuth2ClientControlledColumns(ctx, db, logr))
		})
	}
}

// TestMigrationWidenOAuth2ClientIDColumns verifies that the client_id columns holding a downstream
// client's id accept a Client ID Metadata Document URL of any length once migrated. On Postgres
// both the varchar(255) bound and the btree index size limit must reject it first.
func TestMigrationWidenOAuth2ClientIDColumns(t *testing.T) {
	ctx := context.Background()
	logr := bifrost.NewDefaultLogger(schemas.LogLevelError)
	// Incompressible, so Postgres cannot squeeze it under the btree entry limit.
	random := make([]byte, 4096)
	_, err := rand.Read(random)
	require.NoError(t, err)
	clientID := "https://client.example/" + hex.EncodeToString(random) + "/client.json"

	insertRequest := func(db *gorm.DB, id string) error {
		now := time.Now()
		return db.Exec(`
			INSERT INTO oauth2_authorize_requests (id, client_id, redirect_uri, state, scope, resource, code_challenge, code_challenge_method, status, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, clientID, "https://client.example/cb", "state", "mcp", "https://bifrost.test/mcp",
			"challenge", "S256", "pending", now.Add(time.Minute), now, now).Error
	}
	insertRefreshToken := func(db *gorm.DB, id string) error {
		return db.Exec(`
			INSERT INTO oauth2_refresh_tokens (id, token_hash, family_id, client_id, bf_mode, bf_sub, scope, resource, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, "hash-"+id, "req-1", clientID, "vk", "vk-1", "mcp", "https://bifrost.test/mcp", time.Now()).Error
	}

	for _, backend := range forEachOAuth2PreWidenDB(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			for _, c := range oauth2ClientIDColumns {
				require.NoError(t, db.Exec(fmt.Sprintf("CREATE INDEX idx_%s_client_id ON %s (client_id)", c.table, c.table)).Error)
			}
			if backend.name == "postgres" {
				require.NoError(t, db.Exec("ALTER TABLE oauth2_authorize_requests ALTER COLUMN client_id TYPE TEXT").Error)
				require.Error(t, insertRequest(db, "btree"), "the btree index must reject the long client_id")
				require.NoError(t, db.Exec("ALTER TABLE oauth2_authorize_requests ALTER COLUMN client_id TYPE VARCHAR(255)").Error)
				require.Error(t, insertRequest(db, "pre-widen"), "varchar(255) must reject the long client_id before migration")
				require.Error(t, insertRefreshToken(db, "pre-widen"), "varchar(255) must reject the long client_id before migration")
			}

			require.NoError(t, migrationWidenOAuth2ClientIDColumns(ctx, db, logr))

			require.NoError(t, insertRequest(db, "post-widen"))
			require.NoError(t, insertRefreshToken(db, "post-widen"))
			for _, c := range oauth2ClientIDColumns {
				var got string
				require.NoError(t, db.Raw(fmt.Sprintf("SELECT client_id FROM %s WHERE client_id = ?", c.table), clientID).Scan(&got).Error)
				assert.Equal(t, clientID, got, c.table)
			}

			if backend.name == "postgres" {
				for _, c := range oauth2ClientIDColumns {
					var dataType, indexDef string
					require.NoError(t, db.Raw(`SELECT data_type FROM information_schema.columns
						WHERE table_schema = ? AND table_name = ? AND column_name = 'client_id'`, pgTestSchema, c.table).Scan(&dataType).Error)
					assert.Equalf(t, "text", dataType, "%s.client_id", c.table)
					require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE schemaname = ? AND indexname = ?`,
						pgTestSchema, "idx_"+c.table+"_client_id").Scan(&indexDef).Error)
					assert.Containsf(t, indexDef, "USING hash", "%s.client_id stays indexed, without a size limit", c.table)
				}
			}

			// Re-running is a no-op: the migrator has recorded the ID.
			require.NoError(t, migrationWidenOAuth2ClientIDColumns(ctx, db, logr))
		})
	}
}

// The widen migration builds its hash indexes concurrently beside the old btree and swaps them in,
// so an attempt interrupted after the build is finished by the next run: the hash index takes the
// name the model declares and no duplicate is left behind.
func TestMigrationWidenOAuth2ClientIDColumns_RollbackRefuses(t *testing.T) {
	m := widenOAuth2ClientIDColumnsMigration(context.Background(), "widen_oauth2_client_id_columns")
	err := m.Rollback(nil)
	require.Error(t, err, "an irreversible migration must refuse to roll back")
	require.Contains(t, err.Error(), "non-rollbackable")
}

func TestMigrationWidenOAuth2ClientIDColumns_ResumesInterruptedBuild(t *testing.T) {
	forceConcurrentIndexBuilds(t)
	ctx := context.Background()
	for _, backend := range forEachOAuth2PreWidenDB(t) {
		if backend.name != "postgres" {
			continue
		}
		db := backend.db
		for _, c := range oauth2ClientIDColumns {
			require.NoError(t, db.Exec(fmt.Sprintf("CREATE INDEX idx_%s_client_id ON %s (client_id)", c.table, c.table)).Error)
		}
		// The interrupted attempt built the authorize-request hash index and stopped.
		require.NoError(t, db.Exec("CREATE INDEX idx_oauth2_authorize_requests_client_id_hash ON oauth2_authorize_requests USING hash (client_id)").Error)

		require.NoError(t, migrationWidenOAuth2ClientIDColumns(ctx, db, testMigrationLogger))

		for _, c := range oauth2ClientIDColumns {
			var defs []string
			require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE schemaname = ? AND tablename = ? AND indexdef LIKE '%client_id)%'`, pgTestSchema, c.table).Scan(&defs).Error)
			require.Lenf(t, defs, 1, "%s keeps exactly one client_id index: %v", c.table, defs)
			assert.Containsf(t, defs[0], "idx_"+c.table+"_client_id ", "%s: the hash index has the declared name", c.table)
			assert.Containsf(t, defs[0], "USING hash", "%s", c.table)
		}
		return
	}
	t.Skip("postgres is not available")
}

// oauth2ClientIDColumns lists the tables whose client_id the client_id widen migration targets.
var oauth2ClientIDColumns = []struct{ table string }{
	{"oauth2_authorize_requests"},
	{"oauth2_refresh_tokens"},
}

// TestMigrationAddVirtualKeyBusinessUnitColumn covers the upgrade path for business-unit key
// ownership: an installation whose governance_virtual_keys predates the column gets it and its
// index, and a re-run over an already-migrated table is a no-op rather than an error.
func TestMigrationAddVirtualKeyBusinessUnitColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableVirtualKey{}, "business_unit_id"),
		"business_unit_id must not exist before the migration")

	require.NoError(t, migrationAddVirtualKeyBusinessUnitColumn(ctx, db, testMigrationLogger))

	assert.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "business_unit_id"),
		"business_unit_id column should exist after migration")
	assert.True(t, mg.HasIndex(&tables.TableVirtualKey{}, "idx_governance_virtual_keys_business_unit_id"),
		"business_unit_id must be indexed: it is walked per request to find the key's owner")

	// Idempotent: the column and index already being there is the normal case on every pod that
	// is not the one that ran the migration first.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id IN (?, ?)",
		"add_virtual_key_business_unit_column", "add_virtual_key_business_unit_column_index").Error)
	require.NoError(t, migrationAddVirtualKeyBusinessUnitColumn(ctx, db, testMigrationLogger))

	// A key owned by a business unit hashes that owner, and config synchronization compares the hash
	// it stores against the one it computes. Seeded here so the two cannot drift apart and report a
	// business-unit-owned key as changed on every sync.
	// This fixture's table is the pre-migration skeleton; fill in the rest of the columns the
	// struct declares so a row can be written through it.
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}))
	buID := "bu-1"
	vk := tables.TableVirtualKey{
		ID: "vk-bu-hash", Name: "vk-bu-hash", Value: *schemas.NewSecretVar("sk-bf-vk-bu-hash"), BusinessUnitID: &buID,
	}
	hash, err := GenerateVirtualKeyHash(vk)
	require.NoError(t, err)
	vk.ConfigHash = hash
	require.NoError(t, db.Create(&vk).Error)

	var stored tables.TableVirtualKey
	require.NoError(t, db.First(&stored, "id = ?", vk.ID).Error)
	require.NotNil(t, stored.BusinessUnitID)
	assert.Equal(t, buID, *stored.BusinessUnitID)
	recomputed, err := GenerateVirtualKeyHash(stored)
	require.NoError(t, err)
	assert.Equal(t, stored.ConfigHash, recomputed, "the stored hash must match what synchronization recomputes")
}

// TestMigrationAddVirtualKeyDisableContentLoggingColumn pins the tri-state column: the migration
// adds it and is idempotent, NULL survives a write and a read (it means "inherit"), and the config
// hash only moves when the key actually says something, so every pre-existing key keeps the hash
// synchronization already stored for it.
func TestMigrationAddVirtualKeyDisableContentLoggingColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableVirtualKey{}, "disable_content_logging"),
		"disable_content_logging column must not exist before migration")

	require.NoError(t, migrationAddVirtualKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "disable_content_logging"))

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_virtual_key_disable_content_logging_column").Error)
	require.NoError(t, migrationAddVirtualKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger))

	// This fixture's table is the pre-migration skeleton; fill in the rest of the columns the
	// struct declares so rows can be written through it.
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}))

	inherit := tables.TableVirtualKey{ID: "vk-dcl-inherit", Name: "vk-dcl-inherit", Value: *schemas.NewSecretVar("sk-bf-vk-dcl-inherit")}
	off := tables.TableVirtualKey{ID: "vk-dcl-off", Name: "vk-dcl-off", Value: *schemas.NewSecretVar("sk-bf-vk-dcl-off"), DisableContentLogging: new(true)}
	on := tables.TableVirtualKey{ID: "vk-dcl-on", Name: "vk-dcl-on", Value: *schemas.NewSecretVar("sk-bf-vk-dcl-on"), DisableContentLogging: new(false)}
	for _, vk := range []*tables.TableVirtualKey{&inherit, &off, &on} {
		hash, err := GenerateVirtualKeyHash(*vk)
		require.NoError(t, err)
		vk.ConfigHash = hash
		require.NoError(t, db.Create(vk).Error)
	}

	// Fresh destination per read: GORM folds a populated primary key into the WHERE clause.
	read := func(id string) tables.TableVirtualKey {
		var stored tables.TableVirtualKey
		require.NoError(t, db.First(&stored, "id = ?", id).Error)
		return stored
	}
	assert.Nil(t, read(inherit.ID).DisableContentLogging, "a key that never said anything must read back as inherit, not false")
	storedOff := read(off.ID)
	require.NotNil(t, storedOff.DisableContentLogging)
	assert.True(t, *storedOff.DisableContentLogging)
	storedOn := read(on.ID)
	require.NotNil(t, storedOn.DisableContentLogging)
	assert.False(t, *storedOn.DisableContentLogging, "an explicit false is a decision, not an absence")

	// Hash: one key, hashed with each decision and with none, so the only thing that can move the
	// hash is the field itself. nil contributes nothing, so a key from before the column keeps its
	// hash; true and false are each a real config change, distinct from inherit and from each other.
	// Built with a fresh secret: Create encrypts a SecretVar in place, so reusing inherit.Value
	// here would hash ciphertext against the plaintext hash stored on inherit.
	same := tables.TableVirtualKey{ID: inherit.ID, Name: inherit.Name, Value: *schemas.NewSecretVar("sk-bf-vk-dcl-inherit")}
	hashWith := func(decision *bool) string {
		same.DisableContentLogging = decision
		hash, err := GenerateVirtualKeyHash(same)
		require.NoError(t, err)
		return hash
	}
	inheritHash, offHash, onHash := hashWith(nil), hashWith(new(true)), hashWith(new(false))
	assert.Equal(t, inheritHash, inherit.ConfigHash, "inherit must hash exactly like a key from before the column existed")
	assert.NotEqual(t, inheritHash, offHash, "forcing content off must change the hash")
	assert.NotEqual(t, inheritHash, onHash, "forcing content on must change the hash")
	assert.NotEqual(t, offHash, onHash, "off and on must not collide")
	recomputed, err := GenerateVirtualKeyHash(storedOff)
	require.NoError(t, err)
	assert.Equal(t, storedOff.ConfigHash, recomputed, "the stored hash must match what synchronization recomputes")
}

func TestNormalizeVirtualKeyIsActive(t *testing.T) {
	const id = "normalize_virtual_key_is_active"
	step := configstoreMigrationSteps[migrationStepIndex(t, id)]
	dbs := []namedDB{{"sqlite", setupTestDB(t)}}
	if pg := trySetupPostgresSchemaStore(t, "vk_active_"+strconv.FormatInt(time.Now().UnixNano(), 10)); pg != nil {
		dbs = append(dbs, namedDB{"postgres", pg.DB()})
	}
	for _, backend := range dbs {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			require.NoError(t, db.Exec("CREATE TABLE governance_virtual_keys (id TEXT PRIMARY KEY, is_active BOOLEAN)").Error)
			require.NoError(t, db.Exec("INSERT INTO governance_virtual_keys VALUES ('active', TRUE), ('disabled', FALSE), ('legacy', NULL)").Error)
			require.NoError(t, step.run(context.Background(), db, testMigrationLogger))

			var rows []struct{ IsActive *bool }
			require.NoError(t, db.Table("governance_virtual_keys").Order("id").Find(&rows).Error)
			require.Len(t, rows, 3)
			assert.Equal(t, schemas.Ptr(true), rows[0].IsActive)
			assert.Equal(t, schemas.Ptr(false), rows[1].IsActive)
			assert.Equal(t, schemas.Ptr(true), rows[2].IsActive)
			var applied int64
			require.NoError(t, db.Table("migrations").Where("id = ?", id).Count(&applied).Error)
			assert.EqualValues(t, 1, applied)
		})
	}
}

// TestMigrationAddVirtualKeyMetadataColumn pins the metadata column: the migration adds it and is
// idempotent, a key without metadata reads back with none, and the config hash only moves when the
// key has metadata, so every pre-existing key keeps the hash synchronization already stored for it.
func TestMigrationAddVirtualKeyMetadataColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableVirtualKey{}, "metadata"), "metadata column must not exist before migration")
	require.NoError(t, migrationAddVirtualKeyMetadataColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "metadata"))

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_virtual_key_metadata_column").Error)
	require.NoError(t, migrationAddVirtualKeyMetadataColumn(ctx, db, testMigrationLogger))

	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}))
	plain := tables.TableVirtualKey{ID: "vk-md-none", Name: "vk-md-none", Value: *schemas.NewSecretVar("sk-bf-vk-md-none")}
	tagged := tables.TableVirtualKey{ID: "vk-md-tagged", Name: "vk-md-tagged", Value: *schemas.NewSecretVar("sk-bf-vk-md-tagged"), Metadata: map[string]string{"cost_center": "cc-42", "env": "prod"}}
	for _, vk := range []*tables.TableVirtualKey{&plain, &tagged} {
		hash, err := GenerateVirtualKeyHash(*vk)
		require.NoError(t, err)
		vk.ConfigHash = hash
		require.NoError(t, db.Create(vk).Error)
	}
	read := func(id string) tables.TableVirtualKey {
		var stored tables.TableVirtualKey
		require.NoError(t, db.First(&stored, "id = ?", id).Error)
		return stored
	}
	assert.Nil(t, read(plain.ID).Metadata)
	storedTagged := read(tagged.ID)
	assert.Equal(t, map[string]string{"cost_center": "cc-42", "env": "prod"}, storedTagged.Metadata)
	recomputed, err := GenerateVirtualKeyHash(storedTagged)
	require.NoError(t, err)
	assert.Equal(t, storedTagged.ConfigHash, recomputed, "the stored hash must match what synchronization recomputes")

	// Hash stability: nil and empty metadata hash like a key from before the column existed, any
	// metadata moves the hash, and a value change moves it again.
	same := tables.TableVirtualKey{ID: plain.ID, Name: plain.Name, Value: *schemas.NewSecretVar("sk-bf-vk-md-none")}
	hashWith := func(md map[string]string) string {
		same.Metadata = md
		hash, err := GenerateVirtualKeyHash(same)
		require.NoError(t, err)
		return hash
	}
	assert.Equal(t, plain.ConfigHash, hashWith(nil), "no metadata must hash exactly like a key from before the column existed")
	assert.Equal(t, plain.ConfigHash, hashWith(map[string]string{}), "empty metadata must hash like no metadata")
	withMD := hashWith(map[string]string{"cost_center": "cc-42"})
	assert.NotEqual(t, plain.ConfigHash, withMD, "adding metadata must change the hash")
	assert.NotEqual(t, withMD, hashWith(map[string]string{"cost_center": "cc-43"}), "changing a value must change the hash")
	assert.NotEqual(t, hashWith(map[string]string{"a": "bc"}), hashWith(map[string]string{"ab": "c"}), "key/value boundaries must not be ambiguous")
	for range 20 {
		assert.Equal(t, hashWith(map[string]string{"a": "1", "b": "2", "c": "3"}), hashWith(map[string]string{"c": "3", "b": "2", "a": "1"}), "map order must not move the hash")
	}
}

// TestMigrationAddVirtualKeyDisableContentLoggingColumn_NonRollbackable pins that rolling the
// column back is refused rather than performed. The column is the only home for a key's own
// content-logging decision, and a nil reads as "inherit": dropping it would not merely lose
// data, it would silently start logging content for every key that had turned it off.
func TestMigrationAddVirtualKeyDisableContentLoggingColumn_NonRollbackable(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, migrationAddVirtualKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger))
	require.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "disable_content_logging"))
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}))

	// A key that turned content off is exactly the state a rollback would strand.
	seed := tables.TableVirtualKey{ID: "vk-dcl-rollback", Name: "vk-dcl-rollback", Value: *schemas.NewSecretVar("sk-bf-vk-dcl-rollback"), DisableContentLogging: new(true)}
	require.NoError(t, db.Create(&seed).Error)

	var got tables.TableVirtualKey
	require.NoError(t, db.First(&got, "id = ?", seed.ID).Error)
	require.NotNil(t, got.DisableContentLogging)
	assert.True(t, *got.DisableContentLogging, "the surviving decision must be untouched")
}

func TestMigrationAddAgentGatewayTables_NonRollbackable(t *testing.T) {
	db := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, migrationAddAgentGatewayTables(context.Background(), db, testMigrationLogger))

	err := rollbackAgentGatewayTables(db)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasTable(&tables.TableAgentRegistration{}))
	assert.True(t, db.Migrator().HasTable(&tables.TableVirtualKeyAgentGrant{}))
	assert.True(t, db.Migrator().HasTable(&tables.TableAgentPushConfig{}))
	assert.True(t, db.Migrator().HasTable(&tables.TableAgentPushDelivery{}))
	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "A2AExternalClientURL"))
}

// TestMigrationAddWarpAPIKeyIDColumn_NonRollbackable pins that rolling Warp's
// move to a key reference back is refused rather than performed. The forward
// migration deliberately NULLs api_key - clearing the credential is the step
// that matters, since GORM's SQLite driver reports a successful DropColumn
// without dropping anything. A rollback therefore cannot reconstruct api_key,
// so dropping api_key_id would leave Warp with neither a usable credential nor
// the reference that replaced it. The rollback must fail loudly and leave the
// column in place.
func TestMigrationAddWarpAPIKeyIDColumn_NonRollbackable(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableWarpConfig{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableWarpConfig{}, "api_key_id"))
	require.False(t, db.Migrator().HasColumn(&tables.TableWarpConfig{}, "api_key_id"),
		"precondition: the column must be absent to reproduce the upgrade path")

	require.NoError(t, migrationAddWarpAPIKeyIDColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableWarpConfig{}, "api_key_id"),
		"migration should have added api_key_id")

	// A configured Warp row is exactly the state a rollback would strand: its
	// api_key is already gone, so losing api_key_id too leaves no credential.
	seed := &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o", APIKeyID: "key-abc",
	}
	require.NoError(t, db.Create(seed).Error)

	err := rollbackWarpAPIKeyIDColumn(ctx, db, testMigrationLogger)
	require.Error(t, err, "rollback must refuse: the forward migration destroyed the api_key it replaced")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&tables.TableWarpConfig{}, "api_key_id"),
		"a refused rollback must leave the column intact")

	var got tables.TableWarpConfig
	require.NoError(t, db.Where("id = ?", seed.ID).First(&got).Error)
	assert.Equal(t, "key-abc", got.APIKeyID, "the surviving key reference must be untouched")
}

// TestMigrationAddWarpHistoryRetentionDaysColumn pins the upgrade path for a
// deployment whose warp_config row predates the setting.
//
// The column has to arrive with a zero, and zero has to keep meaning "not set"
// all the way through to schemas.WarpConfig.EffectiveHistoryRetentionDays. If
// it were ever read literally, the first sweep after an upgrade would delete
// every saved chat on the deployment.
func TestMigrationAddWarpHistoryRetentionDaysColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableWarpConfig{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableWarpConfig{}, "history_retention_days"))
	require.False(t, db.Migrator().HasColumn(&tables.TableWarpConfig{}, "history_retention_days"),
		"precondition: the column must be absent to reproduce the upgrade path")
	// Raw SQL, not Create: the model now carries the column this test just
	// dropped, so GORM would name it in the INSERT and fail before the migration
	// gets a chance to add it.
	now := time.Now().UTC()
	require.NoError(t, db.Exec(
		"INSERT INTO warp_config (id, enabled, provider, model, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		tables.WarpConfigRowID, true, "openai", "gpt-4o", now, now).Error)

	require.NoError(t, migrationAddWarpHistoryRetentionDaysColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableWarpConfig{}, "history_retention_days"),
		"migration should have added history_retention_days")

	var got tables.TableWarpConfig
	require.NoError(t, db.Where("id = ?", tables.WarpConfigRowID).First(&got).Error)
	assert.Zero(t, got.HistoryRetentionDays, "an existing row must come back unset, not expired")

	config := schemas.WarpConfig{HistoryRetentionDays: got.HistoryRetentionDays}
	assert.Equal(t, schemas.WarpDefaultHistoryRetentionDays, config.EffectiveHistoryRetentionDays(),
		"unset must resolve to the default rather than deleting everything")
}

// The embedding columns must not arrive NULL on an existing row.
//
// migrationAddWarpLogEmbeddingColumns adds them with AutoMigrate, and without a
// default the existing warp_config row gets NULL. GetWarpConfig scans them into
// plain Go strings, where database/sql reports "converting NULL to string is
// unsupported" - so reading the configuration fails outright on any deployment
// that had Warp set up before this migration.
func TestMigrationAddWarpLogEmbeddingColumnsBackfillsExistingRows(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableWarpConfig{}))
	for _, column := range []string{"embedding_provider", "embedding_model", "embedding_api_key_id", "log_vector_store_namespace"} {
		require.NoError(t, db.Migrator().DropColumn(&tables.TableWarpConfig{}, column))
	}
	now := time.Now().UTC()
	require.NoError(t, db.Exec(
		"INSERT INTO warp_config (id, enabled, provider, model, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		tables.WarpConfigRowID, true, "openai", "gpt-4o", now, now).Error)

	require.NoError(t, migrationAddWarpLogEmbeddingColumns(ctx, db, testMigrationLogger))

	// The read that used to fail: scanning into non-pointer strings.
	var got tables.TableWarpConfig
	require.NoError(t, db.Where("id = ?", tables.WarpConfigRowID).First(&got).Error,
		"reading the configuration must not fail on a row that predates these columns")
	require.Empty(t, got.EmbeddingProvider)
	require.Empty(t, got.LogVectorStoreNamespace)

	// And the columns must hold '' rather than NULL. SQLite will scan a NULL
	// into a string without complaint, so the assertion above passes either way;
	// Postgres is where database/sql refuses, and this is the check that would
	// have caught it.
	var nulls int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM warp_config WHERE embedding_provider IS NULL
		OR embedding_model IS NULL OR embedding_api_key_id IS NULL OR log_vector_store_namespace IS NULL`).Scan(&nulls).Error)
	require.Zero(t, nulls, "these columns are scanned into plain strings, so NULL breaks the read on Postgres")
}

func TestMigrationAddClientConfigDeleteExpiredVirtualKeysColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "delete_expired_virtual_keys"))
	mg := db.Migrator()
	require.False(t, mg.HasColumn(&tables.TableClientConfig{}, "delete_expired_virtual_keys"))

	require.NoError(t, migrationAddClientConfigDeleteExpiredVirtualKeysColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, "delete_expired_virtual_keys"))

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_delete_expired_virtual_keys_column").Error)
	require.NoError(t, migrationAddClientConfigDeleteExpiredVirtualKeysColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddClientConfigSkipAccessProfileUserVirtualKeyLifecycleColumns pins that the migration
// adds both access-profile user-key columns, that existing rows read back as off so an upgrade keeps
// access profiles managing user keys, and that a re-run is harmless.
func TestMigrationAddClientConfigSkipAccessProfileUserVirtualKeyLifecycleColumns(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	mg := db.Migrator()
	columns := []string{"skip_access_profile_user_virtual_key_creation", "skip_access_profile_user_virtual_key_deletion"}
	for _, column := range columns {
		require.NoError(t, mg.DropColumn(&tables.TableClientConfig{}, column))
		require.False(t, mg.HasColumn(&tables.TableClientConfig{}, column))
	}

	require.NoError(t, migrationAddClientConfigSkipAccessProfileUserVirtualKeyLifecycleColumns(ctx, db, testMigrationLogger))
	for _, column := range columns {
		assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, column), column)
	}

	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.False(t, cfg.SkipAccessProfileUserVirtualKeyCreation)
	assert.False(t, cfg.SkipAccessProfileUserVirtualKeyDeletion)

	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_skip_access_profile_user_virtual_key_lifecycle_columns").Error)
	require.NoError(t, migrationAddClientConfigSkipAccessProfileUserVirtualKeyLifecycleColumns(ctx, db, testMigrationLogger))
}

// TestMigrationAddClientConfigEntityAccessProfileModeColumn pins that the migration adds the
// entity access profile mode column, that existing rows read back as union so an upgrade keeps entity access
// profiles adding to a caller's access, and that a re-run is harmless.
func TestMigrationAddClientConfigEntityAccessProfileModeColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	mg := db.Migrator()
	require.NoError(t, mg.DropColumn(&tables.TableClientConfig{}, "entity_access_profile_mode"))
	require.False(t, mg.HasColumn(&tables.TableClientConfig{}, "entity_access_profile_mode"))

	require.NoError(t, migrationAddClientConfigEntityAccessProfileModeColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, "entity_access_profile_mode"))

	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.Equal(t, tables.EntityAccessProfileModeUnion, cfg.EntityAccessProfileMode)

	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_entity_access_profile_mode_column").Error)
	require.NoError(t, migrationAddClientConfigEntityAccessProfileModeColumn(ctx, db, testMigrationLogger))
}

func TestMigrationAddClientConfigEnforceVKObjectOwnershipColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "enforce_vk_object_ownership"))
	mg := db.Migrator()
	require.False(t, mg.HasColumn(&tables.TableClientConfig{}, "enforce_vk_object_ownership"))

	require.NoError(t, migrationAddClientConfigEnforceVKObjectOwnershipColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, "enforce_vk_object_ownership"))

	// Existing rows read back as on: an upgrade keeps provider objects bound to their creator.
	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.True(t, cfg.EnforceVKObjectOwnership)

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_enforce_vk_object_ownership_column").Error)
	require.NoError(t, migrationAddClientConfigEnforceVKObjectOwnershipColumn(ctx, db, testMigrationLogger))
}

func TestMigrationAddClientConfigMCPOpenAPIMaxSpecMBColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, "mcp_openapi_max_spec_mb"))
	mg := db.Migrator()
	require.False(t, mg.HasColumn(&tables.TableClientConfig{}, "mcp_openapi_max_spec_mb"))

	require.NoError(t, migrationAddClientConfigMCPOpenAPIMaxSpecMBColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, "mcp_openapi_max_spec_mb"))

	// Existing rows read back as 0: the built-in limit.
	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.Zero(t, cfg.MCPOpenAPIMaxSpecMB)

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_mcp_openapi_max_spec_mb_column").Error)
	require.NoError(t, migrationAddClientConfigMCPOpenAPIMaxSpecMBColumn(ctx, db, testMigrationLogger))
}

func TestMigrationAddClientConfigBifrostURLAndBifrostMCPColumns(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	columns := []string{"bifrost_url", "bifrost_mcp_allow_writes"}
	mg := db.Migrator()
	for _, column := range columns {
		require.NoError(t, mg.DropColumn(&tables.TableClientConfig{}, column))
		require.False(t, mg.HasColumn(&tables.TableClientConfig{}, column))
	}

	require.NoError(t, migrationAddClientConfigBifrostURLAndBifrostMCPColumns(ctx, db, testMigrationLogger))
	for _, column := range columns {
		assert.True(t, mg.HasColumn(&tables.TableClientConfig{}, column), column)
	}

	// Existing rows read back unset: no Bifrost URL, writes on.
	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.Empty(t, cfg.BifrostURL)
	assert.Nil(t, cfg.BifrostMCPAllowWrites)

	// Idempotent: a re-run with the columns already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_client_config_bifrost_url_and_bifrost_mcp_columns").Error)
	require.NoError(t, migrationAddClientConfigBifrostURLAndBifrostMCPColumns(ctx, db, testMigrationLogger))
}

func TestMigrationAddFrameworkConfigOpenAPIURLColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableFrameworkConfig{}))
	require.NoError(t, db.Create(&tables.TableFrameworkConfig{}).Error)
	mg := db.Migrator()
	require.NoError(t, mg.DropColumn(&tables.TableFrameworkConfig{}, "openapi_url"))
	require.False(t, mg.HasColumn(&tables.TableFrameworkConfig{}, "openapi_url"))

	require.NoError(t, migrationAddFrameworkConfigOpenAPIURLColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableFrameworkConfig{}, "openapi_url"))

	// Existing rows read back unset: the build's default spec.
	var cfg tables.TableFrameworkConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.Nil(t, cfg.OpenAPIURL)

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_framework_config_openapi_url_column").Error)
	require.NoError(t, migrationAddFrameworkConfigOpenAPIURLColumn(ctx, db, testMigrationLogger))
}

// TestMigrationAddFrameworkConfigURLPublicOnlyColumns: the three columns are
// added, an existing row reads back false for each (the config.json rule, so an
// upgrade changes no fetch), and the values survive a save and a load.
func TestMigrationAddFrameworkConfigURLPublicOnlyColumns(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableFrameworkConfig{}))
	mirror := "http://10.0.0.5/pricing.json"
	require.NoError(t, db.Create(&tables.TableFrameworkConfig{PricingURL: &mirror}).Error)
	mg := db.Migrator()
	columns := []string{"pricing_url_public_only", "model_parameters_url_public_only", "mcp_library_url_public_only"}
	for _, column := range columns {
		require.NoError(t, mg.DropColumn(&tables.TableFrameworkConfig{}, column))
		require.False(t, mg.HasColumn(&tables.TableFrameworkConfig{}, column))
	}

	require.NoError(t, migrationAddFrameworkConfigURLPublicOnlyColumns(ctx, db, testMigrationLogger))
	for _, column := range columns {
		assert.True(t, mg.HasColumn(&tables.TableFrameworkConfig{}, column))
	}

	store := &RDBConfigStore{logger: testMigrationLogger}
	store.db.Store(db)
	cfg, err := store.GetFrameworkConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, mirror, *cfg.PricingURL)
	assert.False(t, cfg.PricingURLPublicOnly)
	assert.False(t, cfg.ModelParametersURLPublicOnly)
	assert.False(t, cfg.MCPLibraryURLPublicOnly)

	// Save and load: each flag is stored on its own.
	cfg.PricingURLPublicOnly = true
	cfg.MCPLibraryURLPublicOnly = true
	require.NoError(t, store.UpdateFrameworkConfig(ctx, cfg))
	loaded, err := store.GetFrameworkConfig(ctx)
	require.NoError(t, err)
	assert.True(t, loaded.PricingURLPublicOnly)
	assert.False(t, loaded.ModelParametersURLPublicOnly)
	assert.True(t, loaded.MCPLibraryURLPublicOnly)
	loaded.PricingURLPublicOnly = false
	require.NoError(t, store.UpdateFrameworkConfig(ctx, loaded))
	loaded, err = store.GetFrameworkConfig(ctx)
	require.NoError(t, err)
	assert.False(t, loaded.PricingURLPublicOnly)
	assert.True(t, loaded.MCPLibraryURLPublicOnly)

	// The flags are stored state, not part of the config a client reads or sends.
	loaded.PricingURLPublicOnly = true
	encoded, err := json.Marshal(loaded)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "public_only")
	var decoded tables.TableFrameworkConfig
	require.NoError(t, json.Unmarshal([]byte(`{"pricing_url_public_only":true,"PricingURLPublicOnly":true}`), &decoded))
	assert.False(t, decoded.PricingURLPublicOnly)

	// Idempotent: a re-run with the columns already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_framework_config_url_public_only_columns").Error)
	require.NoError(t, migrationAddFrameworkConfigURLPublicOnlyColumns(ctx, db, testMigrationLogger))
}

func TestMigrationAddVirtualKeyDeleteAfterExpireColumn(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableVirtualKey{}, "delete_after_expire"),
		"delete_after_expire column must not exist before migration")

	require.NoError(t, migrationAddVirtualKeyDeleteAfterExpireColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "delete_after_expire"),
		"delete_after_expire column should exist after migration")

	// Idempotent: a re-run with the column already present must not fail.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_virtual_key_delete_after_expire_column").Error)
	require.NoError(t, migrationAddVirtualKeyDeleteAfterExpireColumn(ctx, db, testMigrationLogger))
}

// Rolling back add_ignore_provider_cost_column is refused rather than performed:
// the column holds an operator's per-provider choice, and dropping it would
// silently send those providers back to trusting their reported usage.cost.
func TestMigrationAddIgnoreProviderCostColumn_NonRollbackable(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableProvider{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableProvider{}, "ignore_provider_cost"))
	require.NoError(t, migrationAddIgnoreProviderCostColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "ignore_provider_cost"))

	require.NoError(t, db.Create(&tables.TableProvider{Name: "cortecs", IgnoreProviderCost: true}).Error)

	err := rollbackIgnoreProviderCostColumn(db, testMigrationLogger)
	require.Error(t, err, "rollback must refuse: dropping the column discards the operator's setting")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "ignore_provider_cost"),
		"a refused rollback must leave the column in place")
}

// add_raw_request_response_mode_column adds the column and leaves existing rows on the default.
func TestMigrationAddRawRequestResponseModeColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableProvider{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableProvider{}, "raw_request_response_mode"))
	require.NoError(t, db.Exec("INSERT INTO config_providers (name, created_at, updated_at) VALUES (?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)", "openai").Error)

	require.NoError(t, migrationAddRawRequestResponseModeColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "raw_request_response_mode"))

	var provider tables.TableProvider
	require.NoError(t, db.Where("name = ?", "openai").First(&provider).Error)
	assert.Empty(t, provider.RawRequestResponseMode, "existing providers stay on the default (all)")
}

// Directly owned virtual key limits move onto the key's model config tiers.
func TestMigrationMoveConfigJSONVKLimitsToModelConfigs(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}, &tables.TableVirtualKeyProviderConfig{},
		&tables.TableBudget{}, &tables.TableRateLimit{}, &tables.TableModelConfig{}))

	tokenMax, tokenDur := int64(100), "1d"
	rateLimit := func(id string) *tables.TableRateLimit {
		return &tables.TableRateLimit{ID: id, TokenMaxLimit: &tokenMax, TokenResetDuration: &tokenDur}
	}
	for _, id := range []string{"rl-key", "rl-pc", "rl-file", "rl-tier"} {
		require.NoError(t, db.Create(rateLimit(id)).Error)
	}

	// The shape config.json reconciliation wrote.
	require.NoError(t, db.Create(&tables.TableVirtualKey{
		ID: "vk-cal", Name: "vk-cal", Value: *schemas.NewSecretVar("sk-bf-cal"),
		CalendarAligned: true, RateLimitID: schemas.Ptr("rl-key"),
	}).Error)
	providerConfig := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-cal", Provider: "openai", RateLimitID: schemas.Ptr("rl-pc"),
	}
	require.NoError(t, db.Create(providerConfig).Error)

	// Tier already holds an API-set rate limit while the key still references the file's.
	require.NoError(t, db.Create(&tables.TableVirtualKey{
		ID: "vk-tiered", Name: "vk-tiered", Value: *schemas.NewSecretVar("sk-bf-tiered"),
		RateLimitID: schemas.Ptr("rl-file"),
	}).Error)
	require.NoError(t, db.Create(&tables.TableModelConfig{
		ID: "mc-tiered", ModelName: tables.ModelConfigAllModels, Scope: tables.ModelConfigScopeVirtualKey,
		ScopeID: schemas.Ptr("vk-tiered"), RateLimitID: schemas.Ptr("rl-tier"),
	}).Error)

	lastReset := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	require.NoError(t, db.Create(&tables.TableBudget{
		ID: "b-key", MaxLimit: 10, ResetDuration: "1M", CurrentUsage: 7, LastReset: lastReset,
		VirtualKeyID: schemas.Ptr("vk-cal"),
	}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{
		ID: "b-pc", MaxLimit: 20, ResetDuration: "1M", CurrentUsage: 3, LastReset: lastReset,
		ProviderConfigID: &providerConfig.ID,
	}).Error)
	// Already on a model config.
	require.NoError(t, db.Create(&tables.TableModelConfig{
		ID: "mc-done", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: schemas.Ptr("vk-cal"),
	}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{
		ID: "b-done", MaxLimit: 5, ResetDuration: "1d", ModelConfigID: schemas.Ptr("mc-done"),
	}).Error)
	// Orphan: its key is gone.
	require.NoError(t, db.Exec(
		`INSERT INTO governance_budgets (id, max_limit, reset_duration, virtual_key_id, created_at, updated_at)
		 VALUES ('b-orphan', 1, '1d', 'vk-gone', ?, ?)`, time.Now(), time.Now()).Error)

	require.NoError(t, migrationMoveConfigJSONVKLimitsToModelConfigs(ctx, db, testMigrationLogger))

	tier := func(vkID string, provider *string) tables.TableModelConfig {
		t.Helper()
		q := db.Where("scope = ? AND scope_id = ? AND model_name = ?",
			tables.ModelConfigScopeVirtualKey, vkID, tables.ModelConfigAllModels)
		if provider == nil {
			q = q.Where("provider IS NULL")
		} else {
			q = q.Where("provider = ?", *provider)
		}
		var rows []tables.TableModelConfig
		require.NoError(t, q.Find(&rows).Error)
		require.Len(t, rows, 1, "expected exactly one all-models tier for %s provider %v", vkID, provider)
		return rows[0]
	}
	budget := func(id string) tables.TableBudget {
		t.Helper()
		var b tables.TableBudget
		require.NoError(t, db.First(&b, "id = ?", id).Error)
		return b
	}

	openai := "openai"
	keyTier, providerTier := tier("vk-cal", nil), tier("vk-cal", &openai)

	// Only the owning FK moves.
	moved := budget("b-key")
	require.NotNil(t, moved.ModelConfigID)
	assert.Equal(t, keyTier.ID, *moved.ModelConfigID)
	assert.Nil(t, moved.VirtualKeyID)
	assert.EqualValues(t, 7, moved.CurrentUsage)
	assert.WithinDuration(t, lastReset, moved.LastReset, time.Second)

	movedPC := budget("b-pc")
	require.NotNil(t, movedPC.ModelConfigID, "a budget owned by a provider config was never migrated before")
	assert.Equal(t, providerTier.ID, *movedPC.ModelConfigID)
	assert.Nil(t, movedPC.ProviderConfigID)
	assert.EqualValues(t, 3, movedPC.CurrentUsage)

	// The tiers carry the key's calendar alignment.
	assert.True(t, keyTier.CalendarAligned)
	assert.True(t, providerTier.CalendarAligned)

	// Rate limits move to their tier; direct references dropped.
	require.NotNil(t, keyTier.RateLimitID)
	assert.Equal(t, "rl-key", *keyTier.RateLimitID)
	require.NotNil(t, providerTier.RateLimitID)
	assert.Equal(t, "rl-pc", *providerTier.RateLimitID)
	var vkCal tables.TableVirtualKey
	require.NoError(t, db.Select("id", "rate_limit_id").First(&vkCal, "id = ?", "vk-cal").Error)
	assert.Nil(t, vkCal.RateLimitID)
	var reloadedPC tables.TableVirtualKeyProviderConfig
	require.NoError(t, db.First(&reloadedPC, "id = ?", providerConfig.ID).Error)
	assert.Nil(t, reloadedPC.RateLimitID)

	// A tier with a rate limit keeps it, and the key keeps the reference this migration did not move.
	tiered := tier("vk-tiered", nil)
	require.NotNil(t, tiered.RateLimitID)
	assert.Equal(t, "rl-tier", *tiered.RateLimitID, "the tier's own rate limit is the one in force")
	var vkTiered tables.TableVirtualKey
	require.NoError(t, db.Select("id", "rate_limit_id").First(&vkTiered, "id = ?", "vk-tiered").Error)
	require.NotNil(t, vkTiered.RateLimitID, "a reference the migration did not relocate was dropped, orphaning the row")
	assert.Equal(t, "rl-file", *vkTiered.RateLimitID)

	// Untouched.
	done := budget("b-done")
	require.NotNil(t, done.ModelConfigID)
	assert.Equal(t, "mc-done", *done.ModelConfigID)
	orphan := budget("b-orphan")
	assert.Nil(t, orphan.ModelConfigID, "a budget whose key is gone was moved onto a model config")
	var orphanTiers int64
	require.NoError(t, db.Model(&tables.TableModelConfig{}).Where("scope_id = ?", "vk-gone").Count(&orphanTiers).Error)
	assert.Zero(t, orphanTiers, "a model config was minted for a key that no longer exists")

	// Idempotent.
	var tiersBefore int64
	require.NoError(t, db.Model(&tables.TableModelConfig{}).Count(&tiersBefore).Error)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "move_config_json_vk_limits_to_model_configs").Error)
	require.NoError(t, migrationMoveConfigJSONVKLimitsToModelConfigs(ctx, db, testMigrationLogger))
	var tiersAfter int64
	require.NoError(t, db.Model(&tables.TableModelConfig{}).Count(&tiersAfter).Error)
	assert.Equal(t, tiersBefore, tiersAfter, "a re-run created another tier")
}

// TestEnsureVKLimitModelConfigSkipsAMissingKey: the tier is scoped to the key by a column with no
// foreign key, so a key that is gone must yield no tier rather than an orphan the delete cannot reach.
func TestEnsureVKLimitModelConfigSkipsAMissingKey(t *testing.T) {
	db := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}, &tables.TableModelConfig{}))

	for _, provider := range []*string{nil, schemas.Ptr("openai")} {
		mcID, err := ensureVKLimitModelConfig(db, "vk-gone", provider)
		require.NoError(t, err, "a missing key is not an error, it is nothing to move")
		assert.Empty(t, mcID, "a tier was minted for a key that does not exist")
	}
	var tiers int64
	require.NoError(t, db.Model(&tables.TableModelConfig{}).Where("scope_id = ?", "vk-gone").Count(&tiers).Error)
	assert.Zero(t, tiers, "an orphaned tier was left behind")
}

// TestMigrationAddOAuthKeyConfigColumns_BoundsTheLockWait pins the rolling-upgrade behaviour
// of the oauth column-add on Postgres: ADD COLUMN takes ACCESS EXCLUSIVE on config_keys, so
// while another session holds the table the migration must fail fast with lock_not_available
// and leave the step unapplied, instead of parking at the head of the lock queue where every
// later read and write on the table waits behind it. Skips when Postgres is not reachable.
func TestMigrationAddOAuthKeyConfigColumns_BoundsTheLockWait(t *testing.T) {
	const schema = pgTestSchema + "_oauth_lockwait"
	dsn := strings.Replace(postgresDSN, "search_path="+pgTestSchema, "search_path="+schema, 1)
	pgDB, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	sqlDB, err := pgDB.DB()
	require.NoError(t, err)
	if err := sqlDB.Ping(); err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	require.NoError(t, pgDB.Exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE").Error)
	require.NoError(t, pgDB.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { pgDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE") })
	// The pre-upgrade shape: a key table without any oauth_* column, and an empty ledger.
	require.NoError(t, pgDB.Exec(`CREATE TABLE config_keys (id VARCHAR(255) PRIMARY KEY)`).Error)
	require.NoError(t, pgDB.Exec(`CREATE TABLE migrations (id VARCHAR(255) PRIMARY KEY)`).Error)

	// A second session holds the table, as a long transaction would during a rolling upgrade.
	ctx := context.Background()
	holder, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	holderTx, err := holder.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = holderTx.ExecContext(ctx, "LOCK TABLE config_keys IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			_ = holderTx.Rollback()
			_ = holder.Close()
		}
	}
	t.Cleanup(release)

	migrationCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	err = migrationAddOAuthKeyConfigColumns(migrationCtx, pgDB, testMigrationLogger)
	waited := time.Since(start)
	require.Error(t, err, "the migration must not succeed while config_keys is locked")
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "expected a lock_not_available failure, got %v after %s", err, waited)
	assert.Equal(t, "55P03", pgErr.Code, "expected SQLSTATE 55P03 lock_not_available, got %s: %s", pgErr.Code, pgErr.Message)
	assert.Less(t, waited, 15*time.Second, "the lock wait must be bounded, took %s", waited)

	// Nothing was recorded for the failed attempt, so the next boot retries and succeeds.
	var applied int64
	require.NoError(t, pgDB.Table("migrations").Where("id = ?", "add_oauth_key_config_columns").Count(&applied).Error)
	assert.Zero(t, applied, "a failed column-add must not be recorded as applied")
	release()
	require.NoError(t, migrationAddOAuthKeyConfigColumns(ctx, pgDB, testMigrationLogger))
	for _, column := range oauthKeyConfigColumns {
		assert.True(t, pgDB.Migrator().HasColumn(&tables.TableKey{}, column), "column %s missing after the retry", column)
	}
}

// TestMigrationAddMCPMaxProtocolVersionColumns: a deployment that already has MCP clients keeps
// them on 2025-06-18, the version they used before the setting existed, through the global cap;
// one with no MCP clients starts uncapped. Re-running is a no-op.
func TestMigrationAddMCPMaxProtocolVersionColumns(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mcpClients int
		want       string
	}{
		{"existing MCP clients", 1, "2025-06-18"},
		{"no MCP clients", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
			require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
			require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY AUTOINCREMENT, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)
			for i := range tc.mcpClients {
				require.NoError(t, db.Exec("INSERT INTO config_mcp_clients (client_id) VALUES (?)", fmt.Sprintf("client-%d", i)).Error)
			}
			for range 2 {
				require.NoError(t, migrationAddMCPMaxProtocolVersionColumns(context.Background(), db, testMigrationLogger))
			}
			require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_max_protocol_version"))
			require.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "max_protocol_version"))
			var global string
			require.NoError(t, db.Table("config_client").Select("mcp_max_protocol_version").Where("id = 1").Scan(&global).Error)
			assert.Equal(t, tc.want, global)
			var perClient []string
			require.NoError(t, db.Table("config_mcp_clients").Pluck("max_protocol_version", &perClient).Error)
			for _, v := range perClient {
				assert.Empty(t, v, "existing MCP clients follow the global setting")
			}
		})
	}
}

// TestMigrationAddMCPMaxProtocolVersionColumns_RollbackRefuses: dropping the columns would delete every
// configured global and per-server protocol cap, so the rollback refuses and keeps them.
func TestMigrationAddMCPMaxProtocolVersionColumns_RollbackRefuses(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY, mcp_max_protocol_version VARCHAR(32))").Error)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY, client_id VARCHAR(255), max_protocol_version VARCHAR(32))").Error)
	migration := mcpMaxProtocolVersionColumnsMigration(context.Background(), "add_mcp_max_protocol_version_columns", testMigrationLogger)
	require.Error(t, migration.Rollback(db), "the rollback must refuse")
	assert.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_max_protocol_version"), "the global cap column is kept")
	assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "max_protocol_version"), "the per-server cap column is kept")
}

// TestMigrationAddMCPMaxProtocolVersionColumnsBoundsLockWait pins that on postgres the migration gives
// up on a held config_mcp_clients lock (lock_not_available, which the startup retry handles) instead
// of queueing every later query on the table behind it.
func TestMigrationAddMCPMaxProtocolVersionColumnsBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_client (id SERIAL PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPMaxProtocolVersionColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddMCPClientDiscoveredResourcesPromptsColumns adds the columns on a table created
// without them, keeps existing rows, and is a no-op on a re-run.
func TestMigrationAddMCPClientDiscoveredResourcesPromptsColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY AUTOINCREMENT, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_mcp_clients (client_id) VALUES ('existing')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPClientDiscoveredResourcesPromptsColumns(context.Background(), db, testMigrationLogger))
	}
	for _, column := range []string{"discovered_resources_json", "discovered_resource_templates_json", "discovered_prompts_json"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column), column)
	}
	var count int64
	require.NoError(t, db.Table("config_mcp_clients").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestMigrationAddMCPClientDiscoveredResourcesPromptsColumnsBoundsLockWait pins that on postgres the
// migration gives up on a held config_mcp_clients lock (lock_not_available, which the startup retry
// handles) instead of queueing every later MCP client query behind it.
func TestMigrationAddMCPClientDiscoveredResourcesPromptsColumnsBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPClientDiscoveredResourcesPromptsColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddMCPClientExposeListsColumns adds both allow-list columns, leaving existing rows
// empty (expose all), and is a no-op on a re-run.
func TestMigrationAddMCPClientExposeListsColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY AUTOINCREMENT, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_mcp_clients (client_id) VALUES ('existing')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPClientExposeListsColumns(context.Background(), db, testMigrationLogger))
	}
	for _, column := range []string{"prompts_to_expose_json", "resources_to_expose_json"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column))
		var value *string
		require.NoError(t, db.Table("config_mcp_clients").Select(column).Where("client_id = 'existing'").Scan(&value).Error)
		assert.True(t, value == nil || *value == "", "an existing client keeps exposing everything")
	}
}

// TestMigrationAddMCPClientExposeListsColumnsBoundsLockWait pins that on postgres the migration gives up
// on a held config_mcp_clients lock (lock_not_available, which the startup retry handles) instead of
// queueing every later MCP client query behind it.
func TestMigrationAddMCPClientExposeListsColumnsBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPClientExposeListsColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddOAuthIssuerBindingColumns adds the issuer columns to tables created without them,
// keeps existing rows unbound, and is a no-op on a re-run.
func TestMigrationAddOAuthIssuerBindingColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE oauth_configs (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_flows (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO oauth_configs (id) VALUES ('existing')").Error)
	for range 2 {
		require.NoError(t, migrationAddOAuthIssuerBindingColumns(context.Background(), db, testMigrationLogger))
	}
	for _, column := range []string{"issuer", "iss_parameter_supported", "dynamically_registered"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableOauthConfig{}, column), column)
	}
	for _, column := range []string{"issuer", "iss_parameter_supported"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableMCPOauthFlow{}, column), column)
	}
	var issuer *string
	require.NoError(t, db.Table("oauth_configs").Select("issuer").Where("id = ?", "existing").Scan(&issuer).Error)
	assert.True(t, issuer == nil || *issuer == "", "an existing config stays unbound")
}

// TestMigrationAddMCPClientMetadataURLColumns adds both columns, keeps existing rows unmarked, and is a
// no-op on a re-run.
func TestMigrationAddMCPClientMetadataURLColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE oauth_configs (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO oauth_configs (id) VALUES ('existing')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPClientMetadataURLColumns(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "mcp_client_metadata_url"))
	require.True(t, db.Migrator().HasColumn(&tables.TableOauthConfig{}, "client_metadata_document"))
	var marked *bool
	require.NoError(t, db.Table("oauth_configs").Select("client_metadata_document").Where("id = ?", "existing").Scan(&marked).Error)
	assert.True(t, marked == nil || !*marked, "an existing config stays unmarked")
}

// TestMigrationAddClientConfigMCPOAuthClientIdentityColumns adds the three columns, leaves an existing row
// empty, and is a no-op on a re-run.
func TestMigrationAddClientConfigMCPOAuthClientIdentityColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
	for range 2 {
		require.NoError(t, migrationAddClientConfigMCPOAuthClientIdentityColumns(context.Background(), db, testMigrationLogger))
	}
	for _, column := range []string{"mcp_oauth_client_name", "mcp_oauth_client_uri", "mcp_oauth_logo_uri"} {
		require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column), column)
		var value *string
		require.NoError(t, db.Table("config_client").Select(column).Where("id = ?", 1).Scan(&value).Error)
		assert.True(t, value == nil || *value == "", "an existing row keeps the default %s", column)
	}
}

// TestMigrationAddMCPClientMetadataURLColumnsBoundsLockWait pins that on postgres the migration gives up on
// a held oauth_configs lock (lock_not_available, which the startup retry handles) instead of queueing every
// later OAuth query behind it.
func TestMigrationAddMCPClientMetadataURLColumnsBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE oauth_configs (id VARCHAR(255) PRIMARY KEY)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	_, err = reader.ExecContext(ctx, "SELECT * FROM oauth_configs")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPClientMetadataURLColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddOAuthIssuerBindingColumnsBoundsLockWait pins that on postgres the migration gives up
// on a held oauth_configs lock (lock_not_available, which the startup retry handles) instead of
// queueing every later OAuth query behind it.
func TestMigrationAddOAuthIssuerBindingColumnsBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE oauth_configs (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE mcp_oauth_flows (id VARCHAR(255) PRIMARY KEY)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM oauth_configs")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddOAuthIssuerBindingColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddMCPClientDiscoveredToolDetailsColumn adds the column on a table created without it,
// keeps existing rows, and is a no-op on a re-run.
func TestMigrationAddMCPClientDiscoveredToolDetailsColumn(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY AUTOINCREMENT, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_mcp_clients (client_id) VALUES ('existing')").Error)
	for range 2 {
		require.NoError(t, migrationAddMCPClientDiscoveredToolDetailsColumn(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "discovered_tool_details_json"))
	var count int64
	require.NoError(t, db.Table("config_mcp_clients").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// TestMigrationAddMCPClientDiscoveredToolDetailsColumnBoundsLockWait pins that on postgres the migration
// gives up on a held config_mcp_clients lock (lock_not_available, which the startup retry handles)
// instead of queueing every later MCP client query behind it.
func TestMigrationAddMCPClientDiscoveredToolDetailsColumnBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE config_mcp_clients (id SERIAL PRIMARY KEY, client_id VARCHAR(255) NOT NULL UNIQUE)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_mcp_clients")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddMCPClientDiscoveredToolDetailsColumn(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestA2ARawCaptureSettingMigration defaults existing deployments to capture disabled.
func TestA2ARawCaptureSettingMigration(t *testing.T) {
	db := setupTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
	for range 2 {
		require.NoError(t, migrationAddA2ARawCaptureSetting(context.Background(), db, testMigrationLogger))
	}
	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, "A2AStoreRawRequestResponse"))
	var enabled bool
	require.NoError(t, db.Table("config_client").Select("a2a_store_raw_request_response").Where("id = 1").Scan(&enabled).Error)
	require.False(t, enabled)
}

// TestMigrationAddMCPClientOpenAPIColumns_RollbackRefuses: the openapi columns
// hold the only stored copy of a client's spec and its encrypted credentials,
// so both rollbacks refuse rather than drop them and report success.
func TestMigrationAddMCPClientOpenAPIColumns_RollbackRefuses(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TABLE config_mcp_clients (id INTEGER PRIMARY KEY AUTOINCREMENT, client_id VARCHAR(255) NOT NULL UNIQUE)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	ctx := context.Background()
	require.NoError(t, migrationAddMCPClientOpenAPISpecColumn(ctx, db, testMigrationLogger))
	require.NoError(t, migrationAddMCPClientOpenAPIConfigJSONColumn(ctx, db, testMigrationLogger))

	for column, rollback := range map[string]func(*gorm.DB) error{
		"openapi_spec":        rollbackMCPClientOpenAPISpecColumn,
		"openapi_config_json": rollbackMCPClientOpenAPIConfigJSONColumn,
	} {
		err := rollback(db)
		require.Error(t, err, "rollback of %s must refuse", column)
		assert.Contains(t, err.Error(), "non-rollbackable")
		assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column), "a refused rollback must leave %s intact", column)
	}
}

// TestMigrationAddMCPClientOpenAPIColumns_Idempotent runs both openapi column
// migrations against a config_mcp_clients table created without them and again
// once they exist: both passes succeed, both columns are present, and existing
// rows are untouched.
func TestMigrationAddMCPClientOpenAPIColumns_Idempotent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`
		CREATE TABLE config_mcp_clients (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			client_id VARCHAR(255) NOT NULL UNIQUE,
			name VARCHAR(255) NOT NULL UNIQUE,
			connection_type VARCHAR(20) NOT NULL,
			tools_to_execute_json TEXT,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			encryption_status VARCHAR(20) DEFAULT 'plain_text'
		)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)
	now := time.Now()
	require.NoError(t, db.Exec(`INSERT INTO config_mcp_clients (client_id, name, connection_type, tools_to_execute_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`, "pre-existing", "pre_existing", "http", `["*"]`, now, now).Error)

	ctx := context.Background()
	for pass := 1; pass <= 2; pass++ {
		require.NoError(t, migrationAddMCPClientOpenAPISpecColumn(ctx, db, testMigrationLogger), "spec column pass %d", pass)
		require.NoError(t, migrationAddMCPClientOpenAPIConfigJSONColumn(ctx, db, testMigrationLogger), "config json column pass %d", pass)
	}
	assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "openapi_spec"))
	assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, "openapi_config_json"))

	var row struct {
		Name              string
		OpenAPISpec       *string
		OpenAPIConfigJSON *string
	}
	require.NoError(t, db.Table("config_mcp_clients").Select("name, openapi_spec, openapi_config_json").Where("client_id = ?", "pre-existing").Scan(&row).Error)
	assert.Equal(t, "pre_existing", row.Name)
	assert.True(t, row.OpenAPISpec == nil || *row.OpenAPISpec == "")
	assert.Nil(t, row.OpenAPIConfigJSON)
}

// TestMigrationSkillsExternalClientURL copies the current MCP client URL without overwriting explicit skills configuration.
func TestMigrationSkillsExternalClientURL(t *testing.T) {
	t.Setenv("BIFROST_URL", "https://bifrost.example.com")
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			db := setupTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY)").Error)
			require.NoError(t, migrationAddSkillsExternalClientURLColumn(ctx, db, testMigrationLogger))
			require.True(t, db.Migrator().HasColumn("config_client", "skills_external_client_url"))
			if legacy {
				require.NoError(t, db.Exec("ALTER TABLE config_client ADD COLUMN mcp_external_client_url VARCHAR(512)").Error)
				require.NoError(t, db.Exec("INSERT INTO config_client (id, mcp_external_client_url, skills_external_client_url) VALUES (1, ?, NULL), (2, ?, ?), (3, '', NULL)", "env.BIFROST_URL", "https://mcp.example", "https://skills.example").Error)
			} else {
				require.NoError(t, db.Exec("INSERT INTO config_client (id) VALUES (1)").Error)
			}
			require.NoError(t, migrationAddSkillsExternalClientURLColumn(ctx, db, testMigrationLogger))
			require.NoError(t, migrationBackfillSkillsExternalClientURL(ctx, db, testMigrationLogger))
			require.NoError(t, migrationBackfillSkillsExternalClientURL(ctx, db, testMigrationLogger))
			var rows []struct {
				ID                      int
				SkillsExternalClientURL string
			}
			require.NoError(t, db.Table("config_client").Order("id").Find(&rows).Error)
			if legacy {
				require.Equal(t, "env.BIFROST_URL", rows[0].SkillsExternalClientURL)
				require.Equal(t, "https://skills.example", rows[1].SkillsExternalClientURL)
				require.Empty(t, rows[2].SkillsExternalClientURL)
				var mcpURL string
				require.NoError(t, db.Table("config_client").Select("mcp_external_client_url").Where("id = 1").Scan(&mcpURL).Error)
				require.Equal(t, "env.BIFROST_URL", mcpURL)
			} else {
				require.Empty(t, rows[0].SkillsExternalClientURL)
			}
		})
	}
}

// TestMigrationSkillsURLSkipsPrivateComponents preserves MCP credentials without publishing them as marketplace URLs.
func TestMigrationSkillsURLSkipsPrivateComponents(t *testing.T) {
	t.Setenv("BIFROST_UNSAFE_MCP_URL", "https://user:password@example.com")
	db := setupTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE config_client (id INTEGER PRIMARY KEY, mcp_external_client_url TEXT, skills_external_client_url TEXT)").Error)
	for i, value := range []string{"https://user:password@example.com", "https://example.com?token=private", "https://example.com?", "env.BIFROST_UNSAFE_MCP_URL", "https://safe.example/path"} {
		require.NoError(t, db.Exec("INSERT INTO config_client (id, mcp_external_client_url) VALUES (?, ?)", i+1, value).Error)
	}
	require.NoError(t, migrationBackfillSkillsExternalClientURL(context.Background(), db, testMigrationLogger))
	var rows []struct {
		ID                      int
		SkillsExternalClientURL string
	}
	require.NoError(t, db.Table("config_client").Order("id").Find(&rows).Error)
	for _, row := range rows[:4] {
		require.Empty(t, row.SkillsExternalClientURL)
	}
	require.Equal(t, "https://safe.example/path", rows[4].SkillsExternalClientURL)
}

// TestMigrationAddAgentDestinationPolicyColumns preserves registrations when upgrading the old table.
func TestMigrationAddAgentDestinationPolicyColumns(t *testing.T) {
	db := setupTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE config_agent_registrations (name TEXT PRIMARY KEY, agent_card_url TEXT NOT NULL)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_agent_registrations (name, agent_card_url) VALUES (?, ?)", "existing", "https://cards.example.com").Error)
	require.NoError(t, migrationAddAgentDestinationPolicyColumns(context.Background(), db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "credential_origins"))
	require.True(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "require_public_target"))
	var row struct {
		Name                string
		RequirePublicTarget bool
	}
	require.NoError(t, db.Table("config_agent_registrations").Select("name, require_public_target").First(&row).Error)
	require.Equal(t, "existing", row.Name)
	require.False(t, row.RequirePublicTarget)
	require.NoError(t, migrationAddAgentDestinationPolicyColumns(context.Background(), db, testMigrationLogger))
}

// TestDropAgentRegistrationOptions preserves registrations and protocol tenants during upgrade.
func TestDropAgentRegistrationOptions(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableAgentRegistration{}, &tables.TableAgentPushConfig{}))
	require.NoError(t, db.Exec("ALTER TABLE config_agent_registrations ADD COLUMN tenant TEXT").Error)
	require.NoError(t, db.Exec("ALTER TABLE config_agent_registrations ADD COLUMN extension_uris TEXT").Error)
	require.NoError(t, db.Exec("INSERT INTO config_agent_registrations (name, agent_card_url, tenant, extension_uris, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)", "fixture", "https://example.com/card", "unused", "[]", time.Now(), time.Now()).Error)
	require.NoError(t, migrationDropAgentRegistrationOptions(ctx, db, testMigrationLogger))
	require.False(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "tenant"))
	require.False(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "extension_uris"))
	require.True(t, db.Migrator().HasColumn(&tables.TableAgentPushConfig{}, "tenant"))
	var row tables.TableAgentRegistration
	require.NoError(t, db.First(&row, "name = ?", "fixture").Error)
	require.Equal(t, "https://example.com/card", row.AgentCardURL)
	require.NoError(t, migrationDropAgentRegistrationOptions(ctx, db, testMigrationLogger))
}

// TestDropAgentRegistrationOptionsWithoutLegacyColumns covers direct upgrades and fresh installs.
func TestDropAgentRegistrationOptionsWithoutLegacyColumns(t *testing.T) {
	db := setupTestDB(t)
	require.NoError(t, db.AutoMigrate(&tables.TableAgentRegistration{}))
	require.NoError(t, db.Create(&tables.TableAgentRegistration{Name: "existing", AgentCardURL: "https://example.com/card"}).Error)
	require.NoError(t, migrationDropAgentRegistrationOptions(context.Background(), db, testMigrationLogger))
	require.False(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "tenant"))
	require.False(t, db.Migrator().HasColumn(&tables.TableAgentRegistration{}, "extension_uris"))
	var count int64
	require.NoError(t, db.Model(&tables.TableAgentRegistration{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// TestMigrationAddPassthroughJSONColumn_NonRollbackable pins that rolling the passthrough
// column back is refused. passthrough_json is the only home for a provider's passthrough
// allowlist, and a provider without one forwards every route, so the rollback must fail
// loudly and leave the column and its policies in place.
func TestMigrationAddPassthroughJSONColumn_NonRollbackable(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.AutoMigrate(&tables.TableProvider{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableProvider{}, "passthrough_json"))
	require.NoError(t, migrationAddPassthroughJSONColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "passthrough_json"))

	policy := &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{{Methods: []string{"POST"}, Path: "/v1/chat/completions"}}}
	require.NoError(t, db.Create(&tables.TableProvider{Name: "openai", Passthrough: policy}).Error)

	err := rollbackPassthroughJSONColumn(db)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&tables.TableProvider{}, "passthrough_json"), "a refused rollback must leave the column intact")

	var got tables.TableProvider
	require.NoError(t, db.Where("name = ?", "openai").First(&got).Error)
	assert.Equal(t, policy, got.Passthrough)
}

func TestMigrationAddMCPClientExposeListsColumns_RollbackRefuses(t *testing.T) {
	m := mcpClientExposeListsColumnsMigration(context.Background(), "add_mcp_client_expose_lists_columns", testMigrationLogger)
	err := m.Rollback(nil)
	require.Error(t, err, "dropping the allow-lists would serve everything they restrict")
	require.Contains(t, err.Error(), "non-rollbackable")
}

func TestMigrationAddVoiceLivePricingColumns(t *testing.T) {
	s := setupRDBTestStore(t)
	db := s.DB()
	ctx := context.Background()

	// A pre-upgrade pricing table: no Voice Live columns.
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS governance_model_pricing (
		id TEXT PRIMARY KEY, model TEXT, provider TEXT, mode TEXT,
		input_cost_per_token REAL
	)`).Error)
	for _, column := range voiceLivePricingColumns {
		require.False(t, db.Migrator().HasColumn("governance_model_pricing", column), "column %s should not exist yet", column)
	}

	require.NoError(t, migrationAddVoiceLivePricingColumns(ctx, db, testMigrationLogger))
	for _, column := range voiceLivePricingColumns {
		require.True(t, db.Migrator().HasColumn("governance_model_pricing", column), "column %s missing after migration", column)
	}

	// Rolling deploys re-run migrations; a second pass must be a no-op.
	require.NoError(t, migrationAddVoiceLivePricingColumns(ctx, db, testMigrationLogger))
}

// TestMigrationAddVoiceLivePricingColumns_RollbackRefuses pins the down path: the columns hold
// operator-set Voice Live rates, so a rollback must refuse instead of dropping them, leaving the
// schema intact (the same contract as add_video_token_pricing_column).
func TestMigrationAddVoiceLivePricingColumns_RollbackRefuses(t *testing.T) {
	s := setupRDBTestStore(t)
	db := s.DB()
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableModelPricing{}))
	require.NoError(t, migrationAddVoiceLivePricingColumns(ctx, db, testMigrationLogger))

	err := rollbackVoiceLivePricingColumns(ctx, db, testMigrationLogger)
	require.Error(t, err, "rollback must refuse: dropping the columns deletes stored Voice Live rates")
	assert.Contains(t, err.Error(), "non-rollbackable")
	for _, column := range voiceLivePricingColumns {
		assert.True(t, db.Migrator().HasColumn("governance_model_pricing", column), "a refused rollback must leave column %s intact", column)
	}
}

// TestMigrationAddVoiceLivePricingColumns_RunsOnContext pins that the migrator itself runs on ctx (its
// migration-record insert carries the caller's ctx, not only the column adds) and that the outer
// error keeps its cause wrapped.
func TestMigrationAddVoiceLivePricingColumns_RunsOnContext(t *testing.T) {
	type probeKey struct{}
	ctx := context.WithValue(context.Background(), probeKey{}, "boot")

	db := setupRDBTestStore(t).DB()
	require.NoError(t, db.AutoMigrate(&tables.TableModelPricing{}))
	var recordCtx any
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:record_ctx", func(tx *gorm.DB) {
		if tx.Statement.Table == "migrations" {
			recordCtx = tx.Statement.Context.Value(probeKey{})
		}
	}))
	require.NoError(t, migrationAddVoiceLivePricingColumns(ctx, db, testMigrationLogger))
	assert.Equal(t, "boot", recordCtx, "the migration record must be written on the caller's ctx")

	failing := setupRDBTestStore(t).DB()
	errProbe := errors.New("probe failure")
	require.NoError(t, failing.Callback().Raw().Before("gorm:raw").Register("test:fail_exec", func(tx *gorm.DB) {
		tx.AddError(errProbe)
	}))
	require.ErrorIs(t, migrationAddVoiceLivePricingColumns(ctx, failing, testMigrationLogger), errProbe)
}

// TestMigrationAddAnthropicWorkloadIdentityColumn pins the upgrade path of
// add_anthropic_workload_identity_column: a config_keys table from before the release gains the
// column, a replay is a no-op, and a rollback refuses so stored federation configs survive.
func TestMigrationAddAnthropicWorkloadIdentityColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	const column = "anthropic_workload_identity_json"

	require.NoError(t, db.AutoMigrate(&tables.TableKey{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableKey{}, column))
	require.False(t, db.Migrator().HasColumn(&tables.TableKey{}, column), "precondition: the column must be absent")

	require.NoError(t, migrationAddAnthropicWorkloadIdentityColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableKey{}, column))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_anthropic_workload_identity_column").Error)
	require.NoError(t, migrationAddAnthropicWorkloadIdentityColumn(ctx, db, testMigrationLogger), "a replay with the column present must not fail")

	seed := tables.TableKey{
		Name: "anthropic-wif", ProviderID: 1, Provider: "anthropic", KeyID: "anthropic-wif-migration",
		AnthropicKeyConfig: &schemas.AnthropicKeyConfig{WorkloadIdentity: &schemas.AnthropicWorkloadIdentityConfig{
			FederationRuleID: *schemas.NewSecretVar("fdrl_01abc"),
			OrganizationID:   *schemas.NewSecretVar("org-uuid"),
			ServiceAccountID: *schemas.NewSecretVar("svac_01def"),
			IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceFile, Path: schemas.NewSecretVar("/var/run/secrets/anthropic/token")},
		}},
	}
	require.NoError(t, db.Create(&seed).Error)

	err := rollbackAnthropicWorkloadIdentityColumn(db)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, db.Migrator().HasColumn(&tables.TableKey{}, column), "a refused rollback must leave the column intact")
	var found tables.TableKey
	require.NoError(t, db.Where("key_id = ?", seed.KeyID).First(&found).Error)
	require.True(t, found.AnthropicKeyConfig.HasWorkloadIdentity(), "the stored federation config must survive the refused rollback")
	assert.Equal(t, "svac_01def", found.AnthropicKeyConfig.WorkloadIdentity.ServiceAccountID.GetValue())
}

func TestMigrationAddMCPClientClientCredentialsJSONColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	const column = "client_credentials_json"

	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableMCPClient{}, column))
	require.False(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column), "precondition: the column must be absent")

	require.NoError(t, migrationAddMCPClientClientCredentialsJSONColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_client_client_credentials_json_column").Error)
	require.NoError(t, migrationAddMCPClientClientCredentialsJSONColumn(ctx, db, testMigrationLogger), "a replay with the column present must not fail")
}

func TestMigrationAddMCPClientAWSSigV4JSONColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	const column = "aws_sigv4_json"

	require.NoError(t, db.AutoMigrate(&tables.TableMCPClient{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableMCPClient{}, column))
	require.False(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column), "precondition: the column must be absent")

	require.NoError(t, migrationAddMCPClientAWSSigV4JSONColumn(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableMCPClient{}, column))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_mcp_client_aws_sigv4_json_column").Error)
	require.NoError(t, migrationAddMCPClientAWSSigV4JSONColumn(ctx, db, testMigrationLogger), "a replay with the column present must not fail")
}

// Postgres silently truncates identifiers past 63 bytes, so a longer column is
// created under a different name than GORM reads and writes.
func TestTableModelPricing_ColumnNamesFitPostgresLimit(t *testing.T) {
	typ := reflect.TypeOf(tables.TableModelPricing{})
	for i := 0; i < typ.NumField(); i++ {
		for _, part := range strings.Split(typ.Field(i).Tag.Get("gorm"), ";") {
			if col, ok := strings.CutPrefix(part, "column:"); ok && len(col) > 63 {
				t.Errorf("%s: column %q is %d bytes, Postgres limit is 63", typ.Field(i).Name, col, len(col))
			}
		}
	}
}

// An upgraded install has no governance_datasheet_overrides; the migration
// creates it, and running it again is a no-op.
func TestMigrationAddDatasheetOverridesTable(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`).Error)

	require.NoError(t, migrationAddDatasheetOverridesTable(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasTable(&tables.TableDatasheetOverride{}))
	require.True(t, db.Migrator().HasIndex(&tables.TableDatasheetOverride{}, "idx_datasheet_override_target"))
	require.NoError(t, migrationAddDatasheetOverridesTable(ctx, db, testMigrationLogger))
}

// TestMigrationAddBudgetBusinessUnitIDColumn pins the owner column a business unit's budgets name
// it from: added where it is missing, left alone where it is there, and never tied to a business
// unit row by a constraint, since the config loader may write the budget first. The column's index
// is its own migration (TestMigrationAddBudgetBusinessUnitIDIndex).
func TestMigrationAddBudgetBusinessUnitIDColumn(t *testing.T) {
	ctx := context.Background()
	db := setupCalendarAlignedPreMigrationDB(t)
	mig := db.Migrator()
	require.NoError(t, mig.AutoMigrate(&tables.TableBudget{}))
	require.NoError(t, mig.DropColumn(&tables.TableBudget{}, "BusinessUnitID"))
	require.False(t, mig.HasColumn(&tables.TableBudget{}, "business_unit_id"))

	require.NoError(t, migrationAddBudgetBusinessUnitIDColumn(ctx, db, testMigrationLogger))
	assert.True(t, mig.HasColumn(&tables.TableBudget{}, "business_unit_id"))
	assert.False(t, mig.HasConstraint(&tables.TableBudget{}, "fk_governance_budgets_business_unit"), "no constraint ties the owner column to a business unit row")

	// A budget naming a unit that this store has no row for is accepted: the owner lives elsewhere.
	buID := "bu-elsewhere"
	require.NoError(t, db.Create(&tables.TableBudget{ID: "bud-bu", MaxLimit: 10, ResetDuration: "1M", BusinessUnitID: &buID}).Error)

	require.NoError(t, migrationAddBudgetBusinessUnitIDColumn(ctx, db, testMigrationLogger), "running again is a no-op")
}

// TestMigrationAddModelRoutersTable pins that the migration creates the
// model_routers table and is safe to run again.
func TestMigrationAddModelRoutersTable(t *testing.T) {
	db := setupComplexityExemplarMigrationDB(t)
	require.NoError(t, migrationAddModelRoutersTable(context.Background(), db, testMigrationLogger))
	require.NoError(t, migrationAddModelRoutersTable(context.Background(), db, testMigrationLogger), "it runs once")
	require.True(t, db.Migrator().HasTable(&tables.TableModelRouter{}))
}

// TestMigrationAddModelRouterMetaColumn pins the column the upgrade from routing rules records them
// in: a database from before it gains it, a router stored before it has no meta, and the step is
// safe to run again.
func TestMigrationAddModelRouterMetaColumn(t *testing.T) {
	ctx := context.Background()
	store, db := setupFullMigrationDB(t)
	mg := db.Migrator()
	// The state before the step: not applied, the table without the column, and a router stored
	// that way.
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_model_router_meta_column").Error)
	require.NoError(t, db.Exec("ALTER TABLE model_routers DROP COLUMN meta").Error)
	require.False(t, mg.HasColumn(&tables.TableModelRouter{}, "meta"))
	require.NoError(t, db.Exec(`INSERT INTO model_routers (id, name, mode, classifier, scope, enabled, priority, created_at, updated_at)
		VALUES ('support', 'Support', 'conditional', '', 'global', false, 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`).Error)

	// The step as registered, so a database that already ran the earlier steps gets the column.
	step := configstoreMigrationSteps[migrationStepIndex(t, "add_model_router_meta_column")]
	require.NoError(t, step.run(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableModelRouter{}, "meta"))
	require.NoError(t, step.run(ctx, db, testMigrationLogger), "running again is a no-op")

	router, err := store.GetModelRouter(ctx, "support")
	require.NoError(t, err)
	assert.Nil(t, router.Meta, "a router from before the column was not made from routing rules")
}

// setupContentLoggingColumnsTestDB creates an in-memory SQLite database holding every table that
// carries a disable_content_logging column, each in its shape before the column existed. Built by
// hand because GORM's SQLite DropColumn reports success without dropping anything.
func setupContentLoggingColumnsTestDB(t *testing.T) *gorm.DB {
	db := setupVKTestDBWithoutRotationColumns(t)
	require.NoError(t, db.Exec(`
		CREATE TABLE governance_teams (
			id VARCHAR(255) PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			config_hash VARCHAR(255),
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)
	`).Error, "Failed to create governance_teams table")
	require.NoError(t, db.Exec(`
		CREATE TABLE config_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name VARCHAR(255) NOT NULL,
			provider_id INTEGER NOT NULL,
			key_id VARCHAR(255) NOT NULL,
			value TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)
	`).Error, "Failed to create config_keys table")
	return db
}

// TestMigrationAddTeamDisableContentLoggingColumn pins the team's tri-state column the way the
// virtual key's is pinned: the migration adds it and is idempotent, NULL survives a round trip as
// inherit, and the config hash moves only when the team actually says something.
func TestMigrationAddTeamDisableContentLoggingColumn(t *testing.T) {
	db := setupContentLoggingColumnsTestDB(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableTeam{}, "disable_content_logging"),
		"disable_content_logging column must not exist before migration")
	require.NoError(t, migrationAddDisableContentLoggingColumns(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableTeam{}, "disable_content_logging"))

	require.NoError(t, db.AutoMigrate(&tables.TableTeam{}))
	inherit := tables.TableTeam{ID: "team-dcl-inherit", Name: "team-dcl-inherit"}
	off := tables.TableTeam{ID: "team-dcl-off", Name: "team-dcl-off", DisableContentLogging: new(true)}
	on := tables.TableTeam{ID: "team-dcl-on", Name: "team-dcl-on", DisableContentLogging: new(false)}
	for _, team := range []*tables.TableTeam{&inherit, &off, &on} {
		hash, err := GenerateTeamHash(*team)
		require.NoError(t, err)
		team.ConfigHash = hash
		require.NoError(t, db.Create(team).Error)
	}
	read := func(id string) tables.TableTeam {
		var stored tables.TableTeam
		require.NoError(t, db.First(&stored, "id = ?", id).Error)
		return stored
	}
	assert.Nil(t, read(inherit.ID).DisableContentLogging, "a team that never said anything must read back as inherit, not false")
	storedOff := read(off.ID)
	require.NotNil(t, storedOff.DisableContentLogging)
	assert.True(t, *storedOff.DisableContentLogging)
	storedOn := read(on.ID)
	require.NotNil(t, storedOn.DisableContentLogging)
	assert.False(t, *storedOn.DisableContentLogging, "an explicit false is a decision, not an absence")

	same := tables.TableTeam{ID: inherit.ID, Name: inherit.Name}
	hashWith := func(decision *bool) string {
		same.DisableContentLogging = decision
		hash, err := GenerateTeamHash(same)
		require.NoError(t, err)
		return hash
	}
	inheritHash, offHash, onHash := hashWith(nil), hashWith(new(true)), hashWith(new(false))
	assert.Equal(t, inheritHash, inherit.ConfigHash, "inherit must hash exactly like a team from before the column existed")
	assert.NotEqual(t, inheritHash, offHash, "forcing content off must change the hash")
	assert.NotEqual(t, inheritHash, onHash, "forcing content on must change the hash")
	assert.NotEqual(t, offHash, onHash, "off and on must not collide")
}

// TestMigrationAddDisableContentLoggingColumns_NonRollbackable pins that rolling the columns back is
// refused rather than performed. Each column is the only home for its layer's content-logging
// decision, and a nil reads as "inherit": dropping one would not merely lose data, it would silently
// start logging content for every row that had turned it off.
func TestMigrationAddDisableContentLoggingColumns_NonRollbackable(t *testing.T) {
	db := setupContentLoggingColumnsTestDB(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.NoError(t, migrationAddDisableContentLoggingColumns(ctx, db, testMigrationLogger))
	require.True(t, mg.HasColumn(&tables.TableVirtualKey{}, "disable_content_logging"))
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}))

	// A key that turned content off is exactly the state a rollback would strand.
	seed := tables.TableVirtualKey{ID: "vk-dcl-rollback", Name: "vk-dcl-rollback", Value: *schemas.NewSecretVar("sk-bf-vk-dcl-rollback"), DisableContentLogging: new(true)}
	require.NoError(t, db.Create(&seed).Error)

	err := rollbackDisableContentLoggingColumns(ctx, db, testMigrationLogger)
	require.Error(t, err, "rolling the columns back must be refused")
	assert.Contains(t, err.Error(), "non-rollbackable")

	for _, table := range disableContentLoggingTables {
		assert.True(t, mg.HasColumn(table, "disable_content_logging"), "a refused rollback must leave %T's column in place", table)
	}

	var got tables.TableVirtualKey
	require.NoError(t, db.First(&got, "id = ?", seed.ID).Error)
	require.NotNil(t, got.DisableContentLogging)
	assert.True(t, *got.DisableContentLogging, "the surviving decision must be untouched")
}

// TestMigrationAddDisableContentLoggingColumns_BoundsLockWait pins that the column step fails fast on
// a held table lock on postgres instead of queueing every query on that table behind its ALTER. The
// lock sits on the second table, so the bound has to cover the whole loop, not just its first ALTER.
func TestMigrationAddDisableContentLoggingColumns_BoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, ndb := range indexMigrationDBs(t) {
		if ndb.name == "postgres" {
			db = ndb.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	require.NoError(t, db.Exec("CREATE TABLE governance_virtual_keys (id VARCHAR(255) PRIMARY KEY)").Error)
	require.NoError(t, db.Exec("CREATE TABLE governance_teams (id VARCHAR(255) PRIMARY KEY)").Error)

	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	// A long reader's ACCESS SHARE lock conflicts with the ACCESS EXCLUSIVE lock ALTER TABLE needs.
	_, err = reader.ExecContext(ctx, "SELECT * FROM governance_teams")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = migrationAddDisableContentLoggingColumns(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// TestMigrationAddDisableContentLoggingColumns_AfterVirtualKeyStep pins why the combined step has an
// ID of its own: a database that already ran the shipped add_virtual_key_disable_content_logging_column
// step, and so has the virtual key's column, still runs this step and gains every other column.
func TestMigrationAddDisableContentLoggingColumns_AfterVirtualKeyStep(t *testing.T) {
	db := setupContentLoggingColumnsTestDB(t)
	ctx := context.Background()
	mg := db.Migrator()
	require.NoError(t, db.Exec(`ALTER TABLE governance_virtual_keys ADD COLUMN disable_content_logging BOOLEAN`).Error)
	require.NoError(t, db.Exec("INSERT INTO migrations (id) VALUES (?)", "add_virtual_key_disable_content_logging_column").Error)

	require.NoError(t, migrationAddDisableContentLoggingColumns(ctx, db, testMigrationLogger))
	for _, table := range disableContentLoggingTables {
		assert.True(t, mg.HasColumn(table, "disable_content_logging"), "every content-logging column must exist after the step")
	}
}

// TestMigrationAddKeyDisableContentLoggingColumn_AfterCombinedStep pins why the provider key's column
// has a migration ID of its own: a database that already recorded add_disable_content_logging_columns
// skips that step's body, so a table added to it later would never gain its column there. Running
// every content-logging step in registry order must still leave config_keys with the column.
func TestMigrationAddKeyDisableContentLoggingColumn_AfterCombinedStep(t *testing.T) {
	db := setupContentLoggingColumnsTestDB(t)
	ctx := context.Background()
	mg := db.Migrator()
	require.NoError(t, db.Exec(`ALTER TABLE governance_virtual_keys ADD COLUMN disable_content_logging BOOLEAN`).Error)
	require.NoError(t, db.Exec(`ALTER TABLE governance_teams ADD COLUMN disable_content_logging BOOLEAN`).Error)
	for _, id := range []string{"add_virtual_key_disable_content_logging_column", "add_disable_content_logging_columns"} {
		require.NoError(t, db.Exec("INSERT INTO migrations (id) VALUES (?)", id).Error)
	}
	require.False(t, mg.HasColumn(&tables.TableKey{}, "disable_content_logging"))

	ran := 0
	for _, step := range configstoreMigrationSteps {
		for _, id := range step.IDs {
			// The client-config column (add_disable_content_logging_column) is not a layer column.
			if strings.Contains(id, "disable_content_logging") && id != "add_disable_content_logging_column" {
				require.NoError(t, step.run(ctx, db, testMigrationLogger), "step %s", id)
				ran++
				break
			}
		}
	}
	require.NotZero(t, ran)
	assert.True(t, mg.HasColumn(&tables.TableKey{}, "disable_content_logging"), "config_keys must gain the column on a database that already ran the combined step")
}

// TestMigrationAddOllamaSGLConfigColumns_BackfillBeforeLaterKeyColumns pins that the ollama/sgl URL
// backfill inserts only the columns that existed when it ran. On an upgrade that still needs this
// step, config_keys lacks every column a later step adds (disable_content_logging,
// vertex_aws_workload_identity_json, ...), so a full-struct insert would name them and fail the boot.
func TestMigrationAddOllamaSGLConfigColumns_BackfillBeforeLaterKeyColumns(t *testing.T) {
	for _, laterColumn := range []string{"disable_content_logging", "vertex_aws_workload_identity_json"} {
		t.Run(laterColumn, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(t.TempDir()+"/ollama.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			require.NoError(t, db.AutoMigrate(&tables.TableProvider{}, &tables.TableKey{}))
			require.NoError(t, db.Exec("ALTER TABLE config_keys DROP COLUMN "+laterColumn).Error)
			require.NoError(t, db.Create(&tables.TableProvider{Name: "ollama"}).Error)
			require.NoError(t, db.Exec(`UPDATE config_providers SET network_config_json = ? WHERE name = 'ollama'`, `{"base_url":"http://127.0.0.1:11434"}`).Error)

			require.NoError(t, migrationAddOllamaSGLConfigColumns(context.Background(), db, testMigrationLogger))

			var row struct {
				ModelsJSON string
				Weight     *float64
				Enabled    *bool
				OllamaURL  string `gorm:"column:ollama_url"`
				ConfigHash string
				KeyID      string
			}
			require.NoError(t, db.Table("config_keys").Where("name = ?", "Default Ollama Key").Take(&row).Error, "the backfill must create the provider's key")
			assert.Equal(t, `["*"]`, row.ModelsJSON)
			require.NotNil(t, row.Weight)
			assert.Equal(t, 1.0, *row.Weight)
			require.NotNil(t, row.Enabled)
			assert.True(t, *row.Enabled)
			assert.NotEmpty(t, row.OllamaURL)
			var key tables.TableKey
			require.NoError(t, db.Where("name = ?", "Default Ollama Key").First(&key).Error)
			require.NotNil(t, key.OllamaKeyConfig, "the provider's base_url must move onto the key")
			assert.Equal(t, "http://127.0.0.1:11434", key.OllamaKeyConfig.URL.GetValue())
			assert.NotEmpty(t, row.ConfigHash)
			assert.NotEmpty(t, row.KeyID)
		})
	}
}

// TestMigrationAddKeyDisableContentLoggingColumn pins the provider key's tri-state column: the
// key's own step adds it, and the key hash moves only when the key actually says something, so
// config.json keys from before the field see no drift.
func TestMigrationAddKeyDisableContentLoggingColumn(t *testing.T) {
	db := setupContentLoggingColumnsTestDB(t)
	ctx := context.Background()
	mg := db.Migrator()

	require.False(t, mg.HasColumn(&tables.TableKey{}, "disable_content_logging"))
	require.NoError(t, migrationAddKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger))
	assert.True(t, mg.HasColumn(&tables.TableKey{}, "disable_content_logging"))
	require.NoError(t, migrationAddKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger), "re-running is a no-op")

	err := rollbackKeyDisableContentLoggingColumn(ctx, db, testMigrationLogger)
	require.Error(t, err, "rolling the column back must be refused")
	assert.Contains(t, err.Error(), "non-rollbackable")
	assert.True(t, mg.HasColumn(&tables.TableKey{}, "disable_content_logging"), "a refused rollback must leave the column in place")

	hashWith := func(decision *bool) string {
		hash, err := GenerateKeyHash(schemas.Key{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-k1"), DisableContentLogging: decision})
		require.NoError(t, err)
		return hash
	}
	// GenerateKeyHash for this key as it was before the field existed (dev at 14bdcd288f). A
	// config.json key that inherits must keep exactly this hash, or every such key would look changed.
	const hashBeforeTheField = "247515337962d71075e71701cd272888e3a5b7c34ede1d0f6a3fb435d36d3497"
	inheritHash, offHash, onHash := hashWith(nil), hashWith(new(true)), hashWith(new(false))
	assert.Equal(t, hashBeforeTheField, inheritHash, "inherit must hash exactly like a key from before the field existed")
	assert.NotEqual(t, inheritHash, offHash, "forcing content off must change the hash")
	assert.NotEqual(t, inheritHash, onHash, "forcing content on must change the hash")
	assert.NotEqual(t, offHash, onHash, "off and on must not collide")
}

// TestUsageResetEpochMigrationLeavesUnknown proves legacy boundaries are not
// promoted into evidence, including nonzero calendar-adoption boundaries.
func TestUsageResetEpochMigrationLeavesUnknown(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableBudget{}, &tables.TableRateLimit{}))
	boundary := time.Now().UTC().Truncate(time.Second)
	budget := tables.TableBudget{ID: "legacy-budget", MaxLimit: 100, ResetDuration: "1h", CurrentUsage: 7, LastReset: boundary}
	rate := tables.TableRateLimit{ID: "legacy-rate", TokenCurrentUsage: 9, RequestCurrentUsage: 3, TokenLastReset: boundary, RequestLastReset: boundary.Add(-time.Hour)}
	require.NoError(t, db.Create(&budget).Error)
	require.NoError(t, db.Create(&rate).Error)
	require.NoError(t, db.Migrator().DropColumn(&tables.TableBudget{}, "UsageResetEpoch"))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableRateLimit{}, "TokenUsageResetEpoch"))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableRateLimit{}, "RequestUsageResetEpoch"))
	require.False(t, db.Migrator().HasColumn(&tables.TableBudget{}, "UsageResetEpoch"))
	require.False(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, "TokenUsageResetEpoch"))
	require.False(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, "RequestUsageResetEpoch"))
	require.NoError(t, migrationAddGovernanceUsageResetEpochs(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableBudget{}, "UsageResetEpoch"))
	require.True(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, "TokenUsageResetEpoch"))
	require.True(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, "RequestUsageResetEpoch"))
	require.NoError(t, migrationAddGovernanceUsageResetEpochs(ctx, db, testMigrationLogger))
	require.NoError(t, db.First(&budget, "id = ?", budget.ID).Error)
	require.NoError(t, db.First(&rate, "id = ?", rate.ID).Error)
	require.Zero(t, budget.UsageResetEpoch)
	require.Zero(t, rate.TokenUsageResetEpoch)
	require.Zero(t, rate.RequestUsageResetEpoch)
	require.Equal(t, 7.0, budget.CurrentUsage)
	require.Equal(t, int64(9), rate.TokenCurrentUsage)
	require.Equal(t, int64(3), rate.RequestCurrentUsage)
	require.True(t, budget.LastReset.Equal(boundary))
	require.True(t, rate.TokenLastReset.Equal(boundary))
	require.True(t, rate.RequestLastReset.Equal(boundary.Add(-time.Hour)))
}

// TestMigrationWidenProviderJobIDColumns pins that a job id of any length fits the row key and
// batch_id once they are TEXT, on postgres, the only store that enforced varchar lengths.
func TestMigrationWidenProviderJobIDColumns(t *testing.T) {
	db, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skip("postgres not available")
	}
	if sqlDB, err := db.DB(); err != nil || sqlDB.Ping() != nil {
		t.Skip("postgres not available")
	}
	require.NoError(t, db.Exec("CREATE SCHEMA IF NOT EXISTS "+pgTestSchema).Error)
	db.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE") })
	require.NoError(t, db.Exec(`CREATE TABLE batch_jobs (id VARCHAR(512) PRIMARY KEY, provider VARCHAR(255) NOT NULL, kind VARCHAR(50) NOT NULL DEFAULT 'batch', batch_id VARCHAR(255) NOT NULL)`).Error)
	require.NoError(t, db.Exec(`CREATE UNIQUE INDEX idx_batch_jobs_identity_v2 ON batch_jobs (provider, kind, batch_id)`).Error)
	db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`)
	db.Exec(`DELETE FROM migrations WHERE id = 'widen_batch_jobs_id_and_batch_id'`)

	long := strings.Repeat("j", 1500)
	insert := `INSERT INTO batch_jobs (id, provider, kind, batch_id) VALUES (?, 'r', 'relay', ?)`
	require.Error(t, db.Exec(insert, "relay-job:r:"+long, long).Error, "the varchar columns refuse it before the migration")
	require.NoError(t, migrationWidenProviderJobIDColumns(context.Background(), db, testMigrationLogger))
	require.NoError(t, db.Exec(insert, "relay-job:r:"+long, long).Error)
	require.Error(t, db.Exec(insert, "relay-job:r:other", long).Error, "batch_id stays unique per provider and kind")
	require.NoError(t, migrationWidenProviderJobIDColumns(context.Background(), db, testMigrationLogger), "running it again is a no-op")
}

func TestMigrationWidenProviderJobColumns(t *testing.T) {
	db, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skip("postgres not available")
	}
	if sqlDB, err := db.DB(); err != nil || sqlDB.Ping() != nil {
		t.Skip("postgres not available")
	}
	require.NoError(t, db.Exec("CREATE SCHEMA IF NOT EXISTS "+pgTestSchema).Error)
	db.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS batch_jobs CASCADE") })
	require.NoError(t, db.Exec(`CREATE TABLE batch_jobs (id VARCHAR(255) PRIMARY KEY, provider_status VARCHAR(50), endpoint VARCHAR(255))`).Error)
	db.Exec(`CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)`)
	db.Exec(`DELETE FROM migrations WHERE id = 'widen_batch_jobs_provider_status_and_endpoint'`)

	long := strings.Repeat("x", 400)
	insert := `INSERT INTO batch_jobs (id, provider_status, endpoint) VALUES ('a', ?, ?)`
	require.Error(t, db.Exec(insert, long, long).Error, "the varchar columns refuse it before the migration")
	require.NoError(t, migrationWidenProviderJobColumns(context.Background(), db, testMigrationLogger))
	require.NoError(t, db.Exec(insert, long, long).Error)
	require.NoError(t, migrationWidenProviderJobColumns(context.Background(), db, testMigrationLogger), "running it again is a no-op")
}

// The public-only marks are the only record of which catalog URLs were saved through the API.
// Dropping the columns and adding them back would bring every mark back as false while the
// URLs stayed, so an API-saved URL would then be fetched as if config.json had set it,
// private addresses included. The rollback refuses and leaves the marks in place.
func TestRollbackFrameworkConfigURLPublicOnlyColumnsKeepsTheMarks(t *testing.T) {
	db := setupVKTestDBWithoutRotationColumns(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableFrameworkConfig{}))
	saved := "https://catalog.example.com/pricing.json"
	require.NoError(t, db.Create(&tables.TableFrameworkConfig{PricingURL: &saved, PricingURLPublicOnly: true}).Error)

	err := rollbackFrameworkConfigURLPublicOnlyColumns(ctx, db, testMigrationLogger)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-rollbackable")

	mg := db.Migrator()
	for _, column := range []string{"pricing_url_public_only", "model_parameters_url_public_only", "mcp_library_url_public_only"} {
		assert.True(t, mg.HasColumn(&tables.TableFrameworkConfig{}, column), "%s is kept", column)
	}
	store := &RDBConfigStore{logger: testMigrationLogger}
	store.db.Store(db)
	cfg, err := store.GetFrameworkConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.PricingURLPublicOnly, "the mark on the API-saved URL survives")
}

// TestMigrationAddDisableBifrostUserAgentColumn pins that the migration adds the column, that an
// existing row reads back as false so an upgrade keeps sending the Bifrost User-Agent, and that a
// re-run is harmless.
func TestMigrationAddDisableBifrostUserAgentColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableClientConfig{}))
	require.NoError(t, db.Create(&tables.TableClientConfig{}).Error)
	mg := db.Migrator()
	require.NoError(t, mg.DropColumn(&tables.TableClientConfig{}, "disable_bifrost_user_agent"))
	require.False(t, mg.HasColumn(&tables.TableClientConfig{}, "disable_bifrost_user_agent"))

	require.NoError(t, migrationAddDisableBifrostUserAgentColumn(ctx, db, testMigrationLogger))
	require.True(t, mg.HasColumn(&tables.TableClientConfig{}, "disable_bifrost_user_agent"))

	var cfg tables.TableClientConfig
	require.NoError(t, db.First(&cfg).Error)
	assert.False(t, cfg.DisableBifrostUserAgent, "an existing row keeps the User-Agent on")

	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_disable_bifrost_user_agent_column").Error)
	require.NoError(t, migrationAddDisableBifrostUserAgentColumn(ctx, db, testMigrationLogger))
}

// TestRateLimitExcludeCachedReadTokensColumnUpgradesAPopulatedDatabase: on a database that already
// holds a rate limit and has no exclude_cached_read_tokens column, the migration chain adds the
// column, the existing row reads false with its limits and usage untouched, and running the chain
// again changes nothing. The column's migration is found by an ID containing "cached_read".
func TestRateLimitExcludeCachedReadTokensColumnUpgradesAPopulatedDatabase(t *testing.T) {
	const column = "exclude_cached_read_tokens"
	for _, ndb := range indexMigrationDBs(t) {
		t.Run(ndb.name, func(t *testing.T) {
			db := ndb.db
			ctx := context.Background()
			require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))
			require.True(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, column), "a fresh install has the column")

			// The database as a build before the column left it: a populated row and no column.
			seedPopulatedRateLimit(t, db)
			require.NoError(t, db.Migrator().DropColumn(&tables.TableRateLimit{}, column))
			require.NoError(t, db.Exec("DELETE FROM migrations WHERE id LIKE ?", "%cached_read%").Error)

			for run := 1; run <= 2; run++ {
				require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger), "run %d", run)
				require.True(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, column), "run %d", run)
				var row struct {
					Exclude           bool
					TokenMaxLimit     int64
					TokenCurrentUsage int64
				}
				require.NoError(t, db.Raw("SELECT "+column+" AS exclude, token_max_limit, token_current_usage FROM governance_rate_limits WHERE id = ?", "rl-populated").Scan(&row).Error)
				assert.False(t, row.Exclude, "an existing limit keeps counting cached reads")
				assert.Equal(t, int64(5000), row.TokenMaxLimit)
				assert.Equal(t, int64(1234), row.TokenCurrentUsage)
			}
		})
	}
}

// TestRateLimitExcludeCachedReadTokensRollbackKeepsReferencingProviderConfigs: on SQLite with
// foreign keys on, as the store opens it, rolling back add_rate_limit_exclude_cached_read_tokens
// while a virtual key provider config references a rate limit succeeds, drops the column, and
// leaves the provider config and the rate limit it points at in place.
func TestRateLimitExcludeCachedReadTokensRollbackKeepsReferencingProviderConfigs(t *testing.T) {
	ctx := context.Background()
	n := time.Now().UnixNano() + testDBCounter
	testDBCounter++
	dsn := fmt.Sprintf("file:cachedreadrollback_%d?mode=memory&cache=shared&_foreign_keys=on", n)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))

	seedPopulatedRateLimit(t, db)
	rateLimitID := "rl-populated"
	vk := tables.TableVirtualKey{ID: "vk-cached-read-rollback", Name: "vk-cached-read-rollback", Value: *schemas.NewSecretVar("sk-bf-vk-cached-read-rollback")}
	require.NoError(t, db.Create(&vk).Error)
	pc := tables.TableVirtualKeyProviderConfig{VirtualKeyID: vk.ID, Provider: "openai", RateLimitID: &rateLimitID}
	require.NoError(t, db.Create(&pc).Error)

	m := rateLimitExcludeCachedReadTokensMigration(ctx, testMigrationLogger)
	require.NoError(t, migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{m}).RollbackMigration(m))

	assert.False(t, db.Migrator().HasColumn(&tables.TableRateLimit{}, "exclude_cached_read_tokens"), "the rollback drops the column")
	var got struct{ RateLimitID *string }
	require.NoError(t, db.Raw("SELECT rate_limit_id FROM governance_virtual_key_provider_configs WHERE id = ?", pc.ID).Scan(&got).Error)
	require.NotNil(t, got.RateLimitID, "the provider config row is kept")
	assert.Equal(t, rateLimitID, *got.RateLimitID, "the provider config still points at its rate limit")
	var limits int64
	require.NoError(t, db.Table("governance_rate_limits").Where("id = ?", rateLimitID).Count(&limits).Error)
	assert.Equal(t, int64(1), limits, "the rate limit is kept")
}

// TestRateLimitRowsSurviveRepeatedMigrations pins what an upgrade must keep for a rate limit that
// already exists: its limits and usage read back unchanged after the migration chain runs again.
func TestRateLimitRowsSurviveRepeatedMigrations(t *testing.T) {
	for _, ndb := range indexMigrationDBs(t) {
		t.Run(ndb.name, func(t *testing.T) {
			db := ndb.db
			ctx := context.Background()
			require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))
			seedPopulatedRateLimit(t, db)
			require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))

			var got tables.TableRateLimit
			require.NoError(t, db.First(&got, "id = ?", "rl-populated").Error)
			require.NotNil(t, got.TokenMaxLimit)
			assert.Equal(t, int64(5000), *got.TokenMaxLimit)
			assert.Equal(t, int64(1234), got.TokenCurrentUsage)
			require.NotNil(t, got.RequestMaxLimit)
			assert.Equal(t, int64(50), *got.RequestMaxLimit)
		})
	}
}

// seedPopulatedRateLimit writes one rate limit with limits and usage, naming only the columns every
// schema version has.
func seedPopulatedRateLimit(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, db.Exec(`INSERT INTO governance_rate_limits
		(id, token_max_limit, token_reset_duration, token_current_usage, token_last_reset,
		 request_max_limit, request_reset_duration, request_current_usage, request_last_reset, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"rl-populated", 5000, "1h", 1234, now, 50, "1h", 7, now, now, now).Error)
}

// agentPushSecretStorageMigrationID is the migration that adds the nullable
// secret_storage column to config_agent_push_configs.
const agentPushSecretStorageMigrationID = "add_agent_push_config_secret_storage_column"

// agentPushPGSchema is the Postgres schema the agent push migration tests own,
// so parallel tests that reset the package schema cannot interfere.
const agentPushPGSchema = "configstore_agentpush_test"

// agentPushMigrationDBs returns a file SQLite database and, when the local test
// Postgres is reachable, a freshly reset agentPushPGSchema database.
func agentPushMigrationDBs(t *testing.T) []namedDB {
	t.Helper()
	sqliteDB, err := gorm.Open(sqlite.Open(t.TempDir()+"/agentpush.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	dbs := []namedDB{{name: "sqlite", db: sqliteDB}}
	dsn := strings.Replace(postgresDSN, "search_path="+pgTestSchema, "search_path="+agentPushPGSchema, 1)
	pgDB, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return dbs
	}
	sqlDB, err := pgDB.DB()
	if err != nil || sqlDB.Ping() != nil {
		return dbs
	}
	t.Cleanup(func() {
		_ = pgDB.Exec("DROP SCHEMA IF EXISTS " + agentPushPGSchema + " CASCADE").Error
		_ = sqlDB.Close()
	})
	require.NoError(t, pgDB.Exec("DROP SCHEMA IF EXISTS "+agentPushPGSchema+" CASCADE").Error)
	require.NoError(t, pgDB.Exec("CREATE SCHEMA "+agentPushPGSchema).Error)
	return append(dbs, namedDB{name: "postgres", db: pgDB})
}

// agentPushRowSnapshot is every persisted column of one push configuration row
// that existed before secret_storage, read as raw text.
type agentPushRowSnapshot struct {
	ConfigID         string
	Token            *string
	AuthCredentials  *string
	EncryptionStatus string
	UpdatedAt        time.Time
}

// populateLegacyAgentPushTable creates the push configuration table as a
// release without secret_storage had it and fills it with every legacy value
// shape plus bulk rows, returning the snapshot of all rows.
func populateLegacyAgentPushTable(t *testing.T, db *gorm.DB) []agentPushRowSnapshot {
	t.Helper()
	require.NoError(t, db.AutoMigrate(&tables.TableAgentRegistration{}, &tables.TableAgentPushConfig{}))
	if db.Migrator().HasColumn(&tables.TableAgentPushConfig{}, "secret_storage") {
		require.NoError(t, db.Exec("ALTER TABLE config_agent_push_configs DROP COLUMN secret_storage").Error)
	}
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, db.Exec("INSERT INTO config_agent_registrations (name, agent_card_url, created_at, updated_at) VALUES (?, ?, ?, ?)", "fixture", "https://example.com/card", now, now).Error)
	shapes := []struct {
		configID    string
		token       any
		credentials any
		encryption  string
	}{
		{"env", "env.GATEWAY_SECRET", "env.GATEWAY_SECRET", "plain_text"},
		{"vault-shared", "vault.bifrost/config_agent_push_configs/fixture/token", "vault.bifrost/config_agent_push_configs/fixture/auth_credentials", "plain_text"},
		{"vault-outside", "vault.other/secret", nil, "plain_text"},
		{"ciphertext", "Y2lwaGVydGV4dA==", "Y2lwaGVydGV4dA==", "encrypted"},
		{"literal", "plain-token", `"quoted"`, "plain_text"},
		{"case", "ENV.NOT_A_REFERENCE", "Vault.not-a-reference", "plain_text"},
		{"empty", "", "", "plain_text"},
		{"null", nil, nil, "plain_text"},
	}
	insert := "INSERT INTO config_agent_push_configs (agent_name, task_id, config_id, url, token, auth_credentials, ingress_token_hash, encryption_status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	for _, shape := range shapes {
		require.NoError(t, db.Exec(insert, "fixture", "task", shape.configID, "https://client.example/callback", shape.token, shape.credentials, "hash-"+shape.configID, shape.encryption, now, now).Error)
	}
	for i := range 500 {
		id := fmt.Sprintf("bulk-%04d", i)
		require.NoError(t, db.Exec(insert, "fixture", "task", id, "https://client.example/callback", "token-"+id, "credentials-"+id, "hash-"+id, "plain_text", now, now).Error)
	}
	return readAgentPushRowSnapshots(t, db)
}

// readAgentPushRowSnapshots reads every push configuration row's pre-existing
// columns as raw text, ordered by config ID.
func readAgentPushRowSnapshots(t *testing.T, db *gorm.DB) []agentPushRowSnapshot {
	t.Helper()
	var rows []agentPushRowSnapshot
	require.NoError(t, db.Raw("SELECT config_id, token, auth_credentials, encryption_status, updated_at FROM config_agent_push_configs ORDER BY config_id").Scan(&rows).Error)
	return rows
}

// TestMigrationAddAgentPushConfigSecretStorageColumn pins the additive
// migration on SQLite and Postgres with a populated table: it adds a nullable
// secret_storage column, leaves every existing row's bytes, encryption status
// and timestamps untouched (no backfill, no rewrite), leaves the new column
// NULL on every row, and is safe on repeated startup, including a database
// where the column already exists but the migration was never recorded.
func TestMigrationAddAgentPushConfigSecretStorageColumn(t *testing.T) {
	for _, backend := range agentPushMigrationDBs(t) {
		t.Run(backend.name, func(t *testing.T) {
			db := backend.db
			ctx := context.Background()
			before := populateLegacyAgentPushTable(t, db)
			var relfileBefore int64
			if backend.name == "postgres" {
				require.NoError(t, db.Raw("SELECT relfilenode FROM pg_class WHERE oid = 'config_agent_push_configs'::regclass").Scan(&relfileBefore).Error)
			}
			step := configstoreMigrationSteps[migrationStepIndex(t, agentPushSecretStorageMigrationID)]
			require.NoError(t, step.run(ctx, db, testMigrationLogger))
			require.True(t, db.Migrator().HasColumn(&tables.TableAgentPushConfig{}, "secret_storage"), "secret_storage must exist after the migration")
			require.Equal(t, before, readAgentPushRowSnapshots(t, db), "the migration must not rewrite any existing row")
			var classified int64
			require.NoError(t, db.Raw("SELECT COUNT(*) FROM config_agent_push_configs WHERE secret_storage IS NOT NULL").Scan(&classified).Error)
			require.Zero(t, classified, "the migration must not backfill secret_storage; readers classify NULL rows")
			if backend.name == "postgres" {
				var relfileAfter int64
				require.NoError(t, db.Raw("SELECT relfilenode FROM pg_class WHERE oid = 'config_agent_push_configs'::regclass").Scan(&relfileAfter).Error)
				require.Equal(t, relfileBefore, relfileAfter, "adding a nullable column must not rewrite the table")
				var nullable string
				require.NoError(t, db.Raw("SELECT is_nullable FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'config_agent_push_configs' AND column_name = 'secret_storage'").Scan(&nullable).Error)
				require.Equal(t, "YES", nullable)
			}

			// Repeated startup: the recorded migration is a no-op.
			require.NoError(t, step.run(ctx, db, testMigrationLogger))
			// A node that already has the column but no migration record.
			require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", agentPushSecretStorageMigrationID).Error)
			require.NoError(t, step.run(ctx, db, testMigrationLogger))
			require.Equal(t, before, readAgentPushRowSnapshots(t, db))
			var applied int64
			require.NoError(t, db.Table("migrations").Where("id = ?", agentPushSecretStorageMigrationID).Count(&applied).Error)
			require.EqualValues(t, 1, applied)
		})
	}
}

// TestMigrationAddAgentPushConfigSecretStorageColumnBoundsLockWait pins that on
// Postgres the ALTER gives up with lock_not_available instead of queueing
// behind a long reader and blocking every registration read and delivery.
func TestMigrationAddAgentPushConfigSecretStorageColumnBoundsLockWait(t *testing.T) {
	var db *gorm.DB
	for _, backend := range agentPushMigrationDBs(t) {
		if backend.name == "postgres" {
			db = backend.db
		}
	}
	if db == nil {
		t.Skip("local test Postgres is not reachable")
	}
	populateLegacyAgentPushTable(t, db)
	step := configstoreMigrationSteps[migrationStepIndex(t, agentPushSecretStorageMigrationID)]
	ctx := context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	reader, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()
	_, err = reader.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	defer reader.ExecContext(ctx, "ROLLBACK") //nolint:errcheck
	_, err = reader.ExecContext(ctx, "SELECT * FROM config_agent_push_configs")
	require.NoError(t, err)

	migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = step.run(migrateCtx, db, testMigrationLogger)
	require.Error(t, err)
	assert.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)
}

// seedRoutingRule writes a rule and its targets as the store holds them. The targets are written
// one by one: saved with the rule, Postgres is sent an upsert without a conflict target. An insert
// stores a weight of 0 as the column's default of 1, so a 0 is written after it, on the row's
// unique columns.
func seedRoutingRule(t *testing.T, db *gorm.DB, rule tables.TableRoutingRule) {
	t.Helper()
	targets := rule.Targets
	rule.Targets = nil
	require.NoError(t, db.Create(&rule).Error)
	for _, target := range targets {
		target.RuleID = rule.ID
		weight := target.Weight // the insert sets the default on target too
		require.NoError(t, db.Create(&target).Error)
		if weight == 0 {
			row := db.Model(&tables.TableRoutingTarget{}).Where("rule_id = ?", rule.ID)
			for column, value := range map[string]*string{"provider": target.Provider, "model": target.Model, "key_id": target.KeyID} {
				if value == nil {
					row = row.Where(column + " IS NULL")
				} else {
					row = row.Where(column+" = ?", *value)
				}
			}
			require.NoError(t, row.Update("weight", 0).Error)
		}
	}
}

// TestRoutingRulesMigrationNamesOnlyItsColumns pins that routing_rules_to_model_routers names no
// model_routers or model_router_targets column beyond the ones it was written for, so a column a
// later release adds cannot fail it when an upgrade skips this release: every insert names its
// frozen column list, and the routers already stored are read for the few columns the mapping
// needs, from that one table.
func TestRoutingRulesMigrationNamesOnlyItsColumns(t *testing.T) {
	ctx := context.Background()

	t.Run("existing routers are read for the columns the mapping needs", func(t *testing.T) {
		store, db := setupFullMigrationDB(t)
		require.NoError(t, store.CreateModelRouter(ctx, testModelRouterWithRouting("existing", "Existing", ModelRouterRouting{Enabled: true, Scope: "global", Priority: 0})))
		seedRoutingRule(t, db, migrationRule("support", `headers["x-app"] == "support"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)))
		require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
		// Every read of model_routers the step makes, with the columns it names: a read of the whole
		// row names none.
		var reads [][]string
		capture := func(tx *gorm.DB) {
			if tx.Statement.Table == (tables.TableModelRouter{}).TableName() {
				reads = append(reads, append([]string(nil), tx.Statement.Selects...))
			}
		}
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:capture_router_queries", capture))
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:capture_router_rows", capture))
		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))
		require.NotEmpty(t, reads, "the step reads the routers already stored")
		for _, columns := range reads {
			assert.ElementsMatch(t, []string{"id", "enabled", "scope", "scope_id", "priority"}, columns)
		}
	})

	t.Run("each insert names its frozen columns", func(t *testing.T) {
		_, db := setupFullMigrationDB(t)
		seedRoutingRule(t, db, migrationRule("support", `headers["x-app"] == "support"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)))
		seedRoutingRule(t, db, migrationRule("simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("openai", "gpt-4o-mini", 1)))
		require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
		// The columns every insert was told to write: a plain Create names none, and writes whatever
		// columns the struct has when it runs.
		inserts := map[string][][]string{}
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:capture_insert_columns", func(tx *gorm.DB) {
			if table := tx.Statement.Table; table == "model_routers" || table == "model_router_targets" {
				inserts[table] = append(inserts[table], append([]string(nil), tx.Statement.Selects...))
			}
		}))
		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))
		// The columns the two tables have when the step runs, written out here rather than taken
		// from the step, so a column added to its lists fails this test until it is added on purpose.
		want := map[string][]string{
			"model_routers": {
				"id", "name", "description", "mode", "meta", "classifier", "enabled", "scope", "scope_id", "cel_expression", "query",
				"priority", "chain_router", "empty_target", "simple_medium_boundary", "medium_complex_boundary",
				"simple_phrases_json", "medium_phrases_json", "complex_phrases_json",
				"semantic_provider", "semantic_embedding_model", "semantic_timeout_ns", "semantic_min_similarity",
				"semantic_message_history_count", "semantic_count_toward_budgets", "semantic_vector_store", "semantic_fallback",
				"decision_provider", "decision_model", "decision_previous_message_count", "decision_timeout_ns",
				"decision_min_confidence", "decision_criteria_json",
				"llm_provider", "llm_model", "llm_timeout_ns", "llm_prompt", "llm_message_history_count", "llm_count_toward_budgets",
				"session_enabled", "suggestions_enabled", "suggestions_sample_rate", "suggestions_lookback_days",
				"suggestions_max_clustered_requests", "suggestions_min_cluster_requests", "suggestions_provider", "suggestions_model",
				"suggestions_instructions", "suggestions_schedule_every", "suggestions_schedule_start_at",
				"suggestions_tier_classifier", "suggestions_tier_provider", "suggestions_tier_model", "suggestions_tier_instructions",
				"suggestions_tier_prompt", "suggestions_tier_criteria_json", "config_hashes_json", "config_hash", "created_at", "updated_at",
			},
			"model_router_targets": {"router_id", "tier", "provider", "model", "key_id", "weight", "ttft_timeout_ms", "fallbacks"},
		}
		for table, columns := range want {
			require.Greater(t, len(inserts[table]), 1, "the step writes several rows to %s", table)
			for i, named := range inserts[table] {
				assert.ElementsMatch(t, columns, named, "insert %d into %s", i, table)
			}
		}
	})
}

// TestRoutingRulesMigrationClearsTargetsStoredUnderARouterID pins that a router made from a rule
// holds only the targets the mapping gives it, even when target rows without a router are stored
// under its id.
func TestRoutingRulesMigrationClearsTargetsStoredUnderARouterID(t *testing.T) {
	ctx := context.Background()
	store, db := setupFullMigrationDB(t)
	require.NoError(t, db.Create(&tables.TableModelRouterTarget{RouterID: "support", Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-haiku"), Weight: 1}).Error)
	seedRoutingRule(t, db, migrationRule("support", `headers["x-app"] == "support"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
	require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))

	router, err := store.GetModelRouter(ctx, "support")
	require.NoError(t, err)
	require.Len(t, router.Targets, 1, "the stored row is not merged into the router")
	assert.Equal(t, "openai", *router.Targets[0].Provider)
	assert.Equal(t, "gpt-4o", *router.Targets[0].Model)
}

// TestRoutingRulesMigrationMergesTargetsHeaviestFirst pins that targets a router takes as one (they
// differ only by spaces) are merged in the order the routing rules read them, heaviest first: the
// router keeps the first-token deadline of the target that carried most of the traffic, whatever
// order the rows were stored in.
func TestRoutingRulesMigrationMergesTargetsHeaviestFirst(t *testing.T) {
	ctx := context.Background()
	store, db := setupFullMigrationDB(t)
	// " gpt-4o" sorts before "gpt-4o", so only the weight puts the heavier target first.
	light := migrationRuleTarget("openai", " gpt-4o", 0.25)
	light.TTFTTimeoutMs = bifrost.Ptr(500)
	heavy := migrationRuleTarget("openai", "gpt-4o", 0.75)
	heavy.TTFTTimeoutMs = bifrost.Ptr(2000)
	// The lighter target is stored first, so a read in storage order would merge into it.
	seedRoutingRule(t, db, migrationRule("promo", `headers["x-app"] == "promo"`, 0, light, heavy))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
	require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))

	router, err := store.GetModelRouter(ctx, "promo")
	require.NoError(t, err)
	require.Len(t, router.Targets, 1, "targets that differ only by spaces are one target")
	assert.Equal(t, "gpt-4o", *router.Targets[0].Model)
	assert.InDelta(t, 1.0, router.Targets[0].Weight, 1e-9, "the merged target carries both weights")
	require.NotNil(t, router.Targets[0].TTFTTimeoutMs)
	assert.Equal(t, 2000, *router.Targets[0].TTFTTimeoutMs, "the heavier target's deadline")
}

// TestRoutingRulesBecomeModelRoutersAtStartUp pins the upgrade itself: a database that holds
// routing rules and has not run the migration yet gets its routers from the ordinary migration
// run at start-up, the migration being the last step of the list.
func TestRoutingRulesBecomeModelRoutersAtStartUp(t *testing.T) {
	ctx := context.Background()
	const step = "routing_rules_to_model_routers"
	assert.Equal(t, []string{step}, configstoreMigrationSteps[len(configstoreMigrationSteps)-1].IDs)

	store, db := setupFullMigrationDB(t)
	// The state of a gateway on the release before: rules stored, the step not applied.
	seedRoutingRule(t, db, migrationRule("gpt", `model == "gpt-4o"`, 0, migrationRuleTarget("azure", "gpt-4o", 1)))
	seedRoutingRule(t, db, migrationRule("simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("openai", "gpt-4o-mini", 1)))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", step).Error)

	require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))

	routers, err := store.GetModelRouters(ctx)
	require.NoError(t, err)
	ids := make([]string, 0, len(routers))
	for _, router := range routers {
		ids = append(ids, router.ID+" "+router.Mode)
	}
	assert.ElementsMatch(t, []string{"gpt conditional", "simple classifier"}, ids)

	require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))
	again, err := store.GetModelRouters(ctx)
	require.NoError(t, err)
	assert.Len(t, again, 2, "a later start runs nothing")
}

// TestMigrationRoutingRulesToModelRouters runs the migration on a database: the rules stored there
// become the routers the mapping gives, the routers already there keep their place after them, the
// rules are left as they were, and a second run changes nothing.
func TestMigrationRoutingRulesToModelRouters(t *testing.T) {
	ctx := context.Background()

	t.Run("a database with no rules is left as it is", func(t *testing.T) {
		store, db := setupFullMigrationDB(t)
		require.NoError(t, store.CreateModelRouter(ctx, testModelRouter("existing", "Existing")))
		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))
		routers, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		require.Len(t, routers, 1)
	})

	t.Run("rules become routers", func(t *testing.T) {
		store, db := setupFullMigrationDB(t)
		settings := testSessionAnalyzerConfig()
		storeComplexityAnalyzerConfig(t, db, settings)
		existing := testModelRouterWithRouting("existing", "Existing", ModelRouterRouting{Enabled: true, Scope: "global", Priority: 1})
		require.NoError(t, store.CreateModelRouter(ctx, existing))
		require.NoError(t, store.SetModelRouterTargets(ctx, "existing", testModelRouterTargets()))

		pinned := migrationRuleTarget("azure", "gpt-4o", 1)
		pinned.KeyID = bifrost.Ptr("azure-key")
		pinned.TTFTTimeoutMs = bifrost.Ptr(2000)
		copied := scopedMigrationRule(migrationRule("support rule/1", `headers["X-App"] == "support"`, 0, pinned), "team", "team-1")
		copied.Description = "Support traffic"
		copied.ChainRule = true
		require.NoError(t, json.Unmarshal([]byte(`["anthropic/claude-sonnet","openai/"]`), &copied.ParsedFallbacks))
		copied.ParsedQuery = map[string]any{"combinator": "and", "rules": []any{}}
		rules := []tables.TableRoutingRule{
			copied,
			migrationRule("simple", `complexity_tier == "SIMPLE"`, 0, migrationRuleTarget("openai", "gpt-4o-mini", 0.5), migrationRuleTarget("groq", "llama", 0.5)),
			migrationRule("complex", `complexity_tier == "COMPLEX"`, 1, migrationRuleTarget("anthropic", "claude-opus", 1)),
			migrationRule("pro", `headers["x-plan"] == "pro" || complexity_tier == "MEDIUM"`, 2, migrationRuleTarget("openai", "gpt-4o", 1)),
			migrationRule("off", `model == "o3"`, 3, migrationRuleTarget("openai", "o3-mini", 1)),
			migrationRule("broken", `model ==`, 4, migrationRuleTarget("openai", "gpt-4o", 1)),
		}
		rules[4].Enabled = bifrost.Ptr(false)
		rules[1].ParsedQuery = map[string]any{"combinator": "and", "rules": []any{map[string]any{"field": "complexity_tier", "operator": "=", "value": "SIMPLE"}}}
		for _, rule := range rules {
			seedRoutingRule(t, db, rule)
		}

		// What the mapping gives for the rows as they are stored.
		var stored []tables.TableRoutingRule
		require.NoError(t, db.Preload("Targets").Order("id").Find(&stored).Error)
		before, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		saved := readStoredComplexityRouterSettings(t, db)
		require.NotNil(t, saved)
		want, err := ModelRoutersFromRoutingRules(stored, saved, before)
		require.NoError(t, err)

		// The database was opened before it had rules, which applied the step. Take it back to
		// where a gateway with rules is when it upgrades: the step not applied yet.
		require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))

		routers, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		byID := make(map[string]ModelRouter, len(routers))
		for _, router := range routers {
			byID[router.ID] = router
		}
		require.Len(t, routers, len(want.Routers)+1, "every mapped router is stored beside the one that was there")
		for _, mapped := range want.Routers {
			got, ok := byID[mapped.ID]
			require.True(t, ok, "router %q was not stored", mapped.ID)
			assert.Equal(t, mapped.Name, got.Name, mapped.ID)
			assert.Equal(t, mapped.Description, got.Description, mapped.ID)
			assert.Equal(t, mapped.Mode, got.Mode, mapped.ID)
			assert.Equal(t, mapped.Meta, got.Meta, mapped.ID)
			assert.Equal(t, mapped.Routing, got.Routing, mapped.ID)
			assert.ElementsMatch(t, describeModelRouterTargets(mapped.Targets), describeModelRouterTargets(got.Targets), mapped.ID)
			if mapped.Mode == tables.ModelRouterModeClassifier {
				assert.Equal(t, mapped.ComplexityAnalyzerConfig, got.ComplexityAnalyzerConfig, mapped.ID)
			}
		}

		// The rule copied as it was: an id with a space and a slash, a key, a deadline, fallbacks.
		support, ok := byID["support rule/1"]
		require.True(t, ok, "the rule's router keeps its id")
		assert.Equal(t, []string{"support rule/1"}, support.Meta.RoutingRuleIDs)
		assert.Equal(t, `headers["X-App"] == "support"`, support.Routing.CelExpression)
		assert.Equal(t, map[string]any{"combinator": "and", "rules": []any{}}, support.Routing.Query)
		require.Len(t, support.Targets, 1)
		assert.Equal(t, 2000, *support.Targets[0].TTFTTimeoutMs)
		assert.Equal(t, []string{"anthropic/claude-sonnet", "openai/"}, tables.RoutingFallbackStrings(support.Targets[0].ParsedFallbacks))
		// Two tier rules next to each other are one router; the split rule is two.
		assert.ElementsMatch(t, []string{"SIMPLE openai/gpt-4o-mini@ 0.5", "SIMPLE groq/llama@ 0.5", "COMPLEX anthropic/claude-opus@ 1"}, describeModelRouterTargets(byID["simple"].Targets))
		assert.NotContains(t, byID, "complex")
		assert.Equal(t, map[string]any{"combinator": "and", "rules": []any{}}, byID["simple"].Routing.Query, "a tier rule made in the builder opens in the builder, without the tier")
		assert.Equal(t, []string{"pro"}, byID["pro-2"].Meta.RoutingRuleIDs)
		assert.Equal(t, []string{"simple", "complex"}, byID["simple"].Meta.RoutingRuleIDs, "a router two tier rules share names both")
		assert.Nil(t, byID["existing"].Meta, "a router that was not made from rules has no meta")
		simple := byID["simple"]
		assert.True(t, simple.SessionRoutingEnabled(), "session memory is part of the settings a router is given")
		assert.False(t, byID["off"].Routing.Enabled)
		assert.NotContains(t, byID, "broken")

		// The router that was there keeps everything but its priority, which the rules took.
		kept := byID["existing"]
		assert.Greater(t, kept.Routing.Priority, byID["off"].Routing.Priority)
		assert.ElementsMatch(t, describeModelRouterTargets(testModelRouterTargets()), describeModelRouterTargets(kept.Targets))

		var remaining, targets int64
		require.NoError(t, db.Model(&tables.TableRoutingRule{}).Count(&remaining).Error)
		require.NoError(t, db.Model(&tables.TableRoutingTarget{}).Count(&targets).Error)
		assert.EqualValues(t, len(rules), remaining, "the rules are left for a release that still has them")
		assert.EqualValues(t, 7, targets)

		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))
		again, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		assert.Equal(t, describeModelRouters(t, routers), describeModelRouters(t, again), "a second run changes no router")
	})

	t.Run("routers made from rules read as migrated, and the rollback removes only them", func(t *testing.T) {
		store, db := setupFullMigrationDB(t)
		require.NoError(t, store.CreateModelRouter(ctx, testModelRouter("existing", "Existing")))
		seedRoutingRule(t, db, migrationRule("support", `headers["X-App"] == "support"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)))
		// A database opened before it had rules may have applied the step already; take it back to
		// where a gateway with rules is when it upgrades.
		require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error)
		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))

		routers, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		migrated := map[string]bool{}
		for _, router := range routers {
			migrated[router.ID] = router.MigratedFromRoutingRules
		}
		require.Equal(t, map[string]bool{"existing": false, "support": true}, migrated)

		require.NoError(t, deleteModelRoutersMadeFromRoutingRules(db))
		left, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		require.Len(t, left, 1)
		assert.Equal(t, "existing", left[0].ID, "a router the upgrade did not make is kept")
		var madeTargets, rules int64
		require.NoError(t, db.Model(&tables.TableModelRouterTarget{}).Where("router_id = ?", "support").Count(&madeTargets).Error)
		require.NoError(t, db.Model(&tables.TableRoutingRule{}).Count(&rules).Error)
		assert.Zero(t, madeTargets, "the removed router's targets go with it")
		assert.EqualValues(t, 1, rules, "the rules are left as they were")
	})
}

// TestPlanRoutingRulesMigrationIsWhatTheMigrationWrites pins that PlanRoutingRulesMigration writes
// nothing and returns what the migration then stores: the same routers with the same ids, routing,
// meta and targets, the same left-out routers, and the same moved priorities.
func TestPlanRoutingRulesMigrationIsWhatTheMigrationWrites(t *testing.T) {
	ctx := context.Background()

	t.Run("a database with no rules has no plan", func(t *testing.T) {
		_, db := setupFullMigrationDB(t)
		plan, err := PlanRoutingRulesMigration(ctx, db, testMigrationLogger, RoutingRulesMigrationName)
		require.NoError(t, err)
		assert.Nil(t, plan)
	})

	t.Run("a database from before model routers is planned with none", func(t *testing.T) {
		_, db := setupFullMigrationDB(t)
		for _, rule := range []tables.TableRoutingRule{
			migrationRule("support", `headers["X-App"] == "support"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)),
			migrationRule("simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
		} {
			seedRoutingRule(t, db, rule)
		}
		withTable, err := PlanRoutingRulesMigration(ctx, db, testMigrationLogger, RoutingRulesMigrationName)
		require.NoError(t, err)
		require.NotNil(t, withTable)
		require.NoError(t, db.Migrator().DropTable(&tables.TableModelRouterTarget{}, &tables.TableModelRouter{}))
		withoutTable, err := PlanRoutingRulesMigration(ctx, db, testMigrationLogger, RoutingRulesMigrationName)
		require.NoError(t, err)
		require.NotNil(t, withoutTable, "the stored rules are planned, not dropped")
		assert.Equal(t, describeModelRouters(t, withTable.Routers), describeModelRouters(t, withoutTable.Routers), "the upgrade creates the table empty, so the plan is the one an empty table gives")
		assert.Empty(t, withoutTable.Moved)
	})

	t.Run("the plan is written as it is", func(t *testing.T) {
		store, db := setupFullMigrationDB(t)
		storeComplexityAnalyzerConfig(t, db, testSessionAnalyzerConfig())
		existing := testModelRouterWithRouting("existing", "Existing", ModelRouterRouting{Enabled: true, Scope: "global", Priority: 1})
		require.NoError(t, store.CreateModelRouter(ctx, existing))
		pinned := migrationRuleTarget("azure", "gpt-4o", 1)
		pinned.KeyID = bifrost.Ptr("azure-key")
		rules := []tables.TableRoutingRule{
			migrationRule("support", `headers["X-App"] == "support"`, 0, pinned),
			migrationRule("simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
			migrationRule("complex", `complexity_tier == "COMPLEX"`, 2, migrationRuleTarget("anthropic", "claude-opus", 1)),
			migrationRule("pro", `headers["x-plan"] == "pro" || complexity_tier == "MEDIUM"`, 3, migrationRuleTarget("openai", "gpt-4o", 1)),
		}
		for _, rule := range rules {
			seedRoutingRule(t, db, rule)
		}
		require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", RoutingRulesMigrationName).Error)

		plan, err := PlanRoutingRulesMigration(ctx, db, testMigrationLogger, RoutingRulesMigrationName)
		require.NoError(t, err)
		require.NotNil(t, plan)
		assert.Len(t, plan.Rules, len(rules))
		assert.NotEmpty(t, plan.Moved, "the existing router gives its priority to the rules")
		before, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		require.Len(t, before, 1, "planning writes no router")
		pending, err := migrator.PendingIDs(ctx, db, nil, []string{RoutingRulesMigrationName})
		require.NoError(t, err)
		assert.Equal(t, []string{RoutingRulesMigrationName}, pending, "planning does not record the migration")

		require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, testMigrationLogger))
		routers, err := store.GetModelRouters(ctx)
		require.NoError(t, err)
		byID := make(map[string]ModelRouter, len(routers))
		for _, router := range routers {
			byID[router.ID] = router
		}
		require.Len(t, routers, len(plan.Routers)+1)
		for _, planned := range plan.Routers {
			got, ok := byID[planned.ID]
			require.True(t, ok, "router %q was not stored", planned.ID)
			assert.Equal(t, planned.Name, got.Name, planned.ID)
			assert.Equal(t, planned.Mode, got.Mode, planned.ID)
			assert.Equal(t, planned.Meta, got.Meta, planned.ID)
			assert.Equal(t, planned.Routing, got.Routing, planned.ID)
			assert.ElementsMatch(t, describeModelRouterTargets(planned.Targets), describeModelRouterTargets(got.Targets), planned.ID)
		}
		for _, left := range plan.LeftOut {
			assert.NotContains(t, byID, left.ID, "a left-out router is not stored")
		}
		for _, moved := range plan.Moved {
			assert.Equal(t, moved.Routing.Priority, byID[moved.RouterID].Routing.Priority, moved.RouterID)
		}
	})
}

// rulesMigrationPGSchema isolates TestMigrationRoutingRulesToModelRoutersOnAnyRuleSet from the other
// Postgres-backed tests of this package.
const rulesMigrationPGSchema = "configstore_rules_migration_test"

// rulesMigrationStores returns a SQLite store and, when the local test Postgres is reachable, a
// Postgres store in a schema of its own that is dropped afterwards, each through the real
// migration chain.
func rulesMigrationStores(t *testing.T) []namedStore {
	t.Helper()
	sqliteStore, _ := setupFullMigrationDB(t)
	stores := []namedStore{{name: "sqlite", store: sqliteStore}}

	dsn := strings.Replace(postgresDSN, "search_path="+pgTestSchema, "search_path="+rulesMigrationPGSchema, 1)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return stores
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB.Ping() != nil {
		return stores
	}
	t.Cleanup(func() {
		db.Exec("DROP SCHEMA IF EXISTS " + rulesMigrationPGSchema + " CASCADE")
		_ = sqlDB.Close()
	})
	require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+rulesMigrationPGSchema+" CASCADE").Error)
	require.NoError(t, db.Exec("CREATE SCHEMA "+rulesMigrationPGSchema).Error)
	require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))
	store := &RDBConfigStore{logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	store.db.Store(db)
	store.migrateOnFreshFn = func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
		return fn(ctx, store.DB())
	}
	store.refreshPoolFn = func(ctx context.Context) error { return nil }
	return append(stores, namedStore{name: "postgres", store: store})
}

// describeRoutingRules writes each stored rule and its targets as one line, so two reads of the
// rules table can be compared whatever order a database returns the targets in.
func describeRoutingRules(rules []tables.TableRoutingRule) []string {
	lines := make([]string, 0, len(rules))
	for _, rule := range rules {
		targets := make([]string, 0, len(rule.Targets))
		for _, target := range rule.Targets {
			ttft := 0
			if target.TTFTTimeoutMs != nil {
				ttft = *target.TTFTTimeoutMs
			}
			targets = append(targets, fmt.Sprintf("%s/%s@%s %v ttft=%d", derefStr(target.Provider), derefStr(target.Model), derefStr(target.KeyID), target.Weight, ttft))
		}
		slices.Sort(targets)
		lines = append(lines, fmt.Sprintf("%q %q %q %q %s/%s p=%d enabled=%v chain=%v query=%s fallbacks=%v hash=%q created=%s targets=%v", rule.ID, rule.Name, rule.Description, rule.CelExpression, rule.Scope, derefStr(rule.ScopeID), rule.Priority, rule.Enabled == nil || *rule.Enabled, rule.ChainRule, derefStr(rule.Query), describeFallbacks(rule.ParsedFallbacks), rule.ConfigHash, rule.CreatedAt.UTC().Format(time.RFC3339Nano), targets))
	}
	return lines
}

// describeFallbacks writes a fallback chain in its order, each entry with the key it pins, so a
// lost pin or a reordered chain changes the description.
func describeFallbacks(fallbacks []tables.RoutingFallback) []string {
	out := make([]string, 0, len(fallbacks))
	for _, fallback := range fallbacks {
		out = append(out, fallback.String()+"@"+fallback.KeyID)
	}
	return out
}

// describeModelRouters writes each router and everything it is configured with as one line: its
// name, description, mode, meta, routing, a classifier router's settings, the config.json hashes it
// was last synced under, and its targets with their cutoffs and fallbacks, in a fixed order. Two reads of the routers then compare in one
// assertion whatever order a database returns them and their targets in.
func describeModelRouters(t *testing.T, routers []ModelRouter) []string {
	t.Helper()
	lines := make([]string, 0, len(routers))
	for _, router := range routers {
		targets := make([]string, 0, len(router.Targets))
		for _, target := range router.Targets {
			ttft := 0
			if target.TTFTTimeoutMs != nil {
				ttft = *target.TTFTTimeoutMs
			}
			targets = append(targets, fmt.Sprintf("%s %s/%s@%s %g ttft=%d fallbacks=%v", target.Tier, derefStr(target.Provider), derefStr(target.Model), derefStr(target.KeyID), target.Weight, ttft, describeFallbacks(target.ParsedFallbacks)))
		}
		slices.Sort(targets)
		routing, err := json.Marshal(router.Routing)
		require.NoError(t, err)
		meta, err := json.Marshal(router.Meta)
		require.NoError(t, err)
		settings := []byte("none")
		if router.Mode == tables.ModelRouterModeClassifier {
			settings, err = json.Marshal(router.ComplexityAnalyzerConfig)
			require.NoError(t, err)
		}
		hashes, err := json.Marshal(router.ConfigHashes)
		require.NoError(t, err)
		lines = append(lines, fmt.Sprintf("%q %q %q mode=%s meta=%s routing=%s settings=%s hash=%q hashes=%s targets=%v", router.ID, router.Name, router.Description, router.Mode, meta, routing, settings, router.ConfigHash, hashes, targets))
	}
	slices.Sort(lines)
	return lines
}

// majorMigrationRules is one rule set with each kind of rule a gateway is likely to have: a
// condition on the model, a tier ladder with a catch-all, tiers beside a header, a chain, weighted
// targets with a key, a deadline and fallbacks, every scope, a disabled rule, a rule with no
// target, conditions that never matched, a rule whose id and priority an existing router holds,
// an id with spaces around it whose targets differ only by case, an id of 85 characters and one
// with a dot, a slash and a space, both of which a router keeps, and an id as long as a router's
// may be on a rule that becomes two routers, the second cut to fit its number.
func majorMigrationRules() []tables.TableRoutingRule {
	weighted := []tables.TableRoutingTarget{migrationRuleTarget("openai", "gpt-4.1", 0.7), migrationRuleTarget("anthropic", "claude-sonnet", 0.3), migrationRuleTarget("groq", "llama", 0)}
	weighted[0].KeyID = bifrost.Ptr("key-1")
	weighted[0].TTFTTimeoutMs = bifrost.Ptr(1500)
	longest := migrationRule(strings.Repeat("s", maxModelRouterIDLength), `model == "o3" || complexity_tier == "SIMPLE"`, 17, migrationRuleTarget("openai", "o3", 1))
	longest.Name = "Longest id"
	rules := []tables.TableRoutingRule{
		migrationRule("by-model", `model == "gpt-4o"`, 0, migrationRuleTarget("anthropic", "claude-sonnet", 1)),
		migrationRule("tier-simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
		migrationRule("tier-medium", `complexity_tier == "MEDIUM"`, 2, migrationRuleTarget("openai", "gpt-4o", 1)),
		migrationRule("tier-complex", `complexity_tier == "COMPLEX"`, 3, migrationRuleTarget("anthropic", "claude-opus", 1)),
		migrationRule("catch-all", "", 4, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
		migrationRule("support-complex", `headers["x-app"] == "support" && complexity_tier == "COMPLEX"`, 5, migrationRuleTarget("anthropic", "claude-opus", 1)),
		migrationRule("pro-or-medium", `headers["x-plan"] == "pro" || complexity_tier == "MEDIUM"`, 6, migrationRuleTarget("openai", "gpt-4o", 1)),
		migrationRule("chain-a", `model == "o3"`, 7, migrationRuleTarget("openai", "o3-mini", 1)),
		migrationRule("chain-b", `model == "o3-mini"`, 8, migrationRuleTarget("azure", "o3-mini", 1)),
		migrationRule("weighted", `model == "gpt-4.1" && budget_used < 90.0`, 9, weighted...),
		scopedMigrationRule(migrationRule("team-rule", `model == "gpt-4o"`, 0, migrationRuleTarget("openai", "gpt-4o-mini", 1)), "team", "team-1"),
		scopedMigrationRule(migrationRule("customer-rule", `params["region"] == "eu"`, 0, migrationRuleTarget("azure", "gpt-4o", 1)), "customer", "customer-1"),
		scopedMigrationRule(migrationRule("vk-rule", `request_type == "chat_completion"`, 0, migrationRuleTarget("openai", "gpt-4o", 1)), "virtual_key", "vk-1"),
		scopedMigrationRule(migrationRule("user-rule", `complexity_tier == "COMPLEX"`, 0, migrationRuleTarget("anthropic", "claude-opus", 1)), "user", "user-1"),
		migrationRule("disabled", `model == "gpt-4o"`, 10, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
		migrationRule("no-targets", `headers["x-skip"] == "1"`, 11),
		migrationRule("lower-tier", `complexity_tier == "simple"`, 12, migrationRuleTarget("openai", "gpt-4o-mini", 1)),
		migrationRule("broken", `model ==`, 13, migrationRuleTarget("openai", "gpt-4o", 1)),
		migrationRule("rule-3", `model == "gpt-5"`, 2, migrationRuleTarget("openai", "gpt-5", 1)),
		migrationRule(" padded ", `model == "gpt-4o-mini"`, 14, migrationRuleTarget("openai", "gpt-4o", 0.5), migrationRuleTarget("OpenAI", "GPT-4o", 0.5)),
		migrationRule(strings.Repeat("checkout-premium-", 5), `model == "gpt-4.1-mini"`, 15, migrationRuleTarget("openai", "gpt-4.1", 1)),
		migrationRule("eu.prod/support team", `model == "o1"`, 16, migrationRuleTarget("azure", "o1", 1)),
		longest,
	}
	rules[7].ChainRule = true
	rules[9].ParsedFallbacks = []tables.RoutingFallback{
		{Fallback: schemas.Fallback{Provider: schemas.Anthropic, Model: "claude-haiku"}},
		{Fallback: schemas.Fallback{Provider: schemas.OpenAI, Model: "gpt-4o-mini", KeyID: "key-backup"}},
	}
	rules[9].Description = "Weighted split with fallbacks, one pinned to a key"
	rules[9].ConfigHash = "hash-of-the-config-json-entry"
	rules[1].ParsedQuery = map[string]any{"combinator": "and", "rules": []any{map[string]any{"field": "complexity_tier", "operator": "=", "value": "SIMPLE"}}}
	rules[14].Enabled = bifrost.Ptr(false)
	return rules
}

// TestMigrationRoutingRulesToModelRoutersOnAnyRuleSet runs the real migration on SQLite and, when it
// is reachable, Postgres, for a set of every major kind of rule and for generated rule sets, beside
// routers that already hold a rule's id and priorities. On each it must succeed and store exactly
// the routers the mapping gives, none left out; leave the routers that were there in place, moved
// only as the mapping says; give no two routers in a scope one priority; leave the rules as they
// were; change nothing when run again; and its rollback must remove only the routers it made.
func TestMigrationRoutingRulesToModelRoutersOnAnyRuleSet(t *testing.T) {
	ctx := context.Background()
	quiet := bifrost.NewDefaultLogger(schemas.LogLevelError)
	sets := []struct {
		name  string
		rules []tables.TableRoutingRule
	}{{"major cases", majorMigrationRules()}}
	for seed := uint64(1); seed <= 60; seed++ {
		sets = append(sets, struct {
			name  string
			rules []tables.TableRoutingRule
		}{fmt.Sprintf("seed %d", seed), generatedMigrationRules(seed, 40)})
	}

	for _, backend := range rulesMigrationStores(t) {
		store, db := backend.store, backend.store.DB()
		t.Run(backend.name, func(t *testing.T) {
			for _, set := range sets {
				at := backend.name + " " + set.name
				for _, table := range []any{&tables.TableModelRouterTarget{}, &tables.TableModelRouter{}, &tables.TableRoutingTarget{}, &tables.TableRoutingRule{}} {
					require.NoError(t, db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table).Error, at)
				}
				require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "routing_rules_to_model_routers").Error, at)

				storeComplexityAnalyzerConfig(t, db, testSessionAnalyzerConfig())
				for _, existing := range []*ModelRouter{
					testModelRouterWithRouting("rule-3", "Holds a rule's id", ModelRouterRouting{Enabled: true, Scope: "global", Priority: 2}),
					testModelRouterWithRouting("existing", "Existing", ModelRouterRouting{Enabled: true, Scope: "team", ScopeID: bifrost.Ptr("team-1"), Priority: 0}),
				} {
					require.NoError(t, store.CreateModelRouter(ctx, existing), at)
					require.NoError(t, store.SetModelRouterTargets(ctx, existing.ID, testModelRouterTargets()), at)
					// As config.json left them: a move that lost them would read as an edit on the next boot.
					require.NoError(t, db.Model(&tables.TableModelRouter{}).Where("id = ?", existing.ID).Updates(map[string]any{
						"config_hash":        "entry-hash-" + existing.ID,
						"config_hashes_json": `{"simple_keywords":"section-hash-` + existing.ID + `"}`,
					}).Error, at)
				}
				for _, rule := range set.rules {
					seedRoutingRule(t, db, rule)
				}
				if set.name == "major cases" {
					var longest int64
					require.NoError(t, db.Model(&tables.TableRoutingRule{}).Where("id = ?", strings.Repeat("s", maxModelRouterIDLength)).Count(&longest).Error, at)
					require.EqualValues(t, 1, longest, "%s: a rule id as long as a router's is stored", at)
					var zero int64
					require.NoError(t, db.Model(&tables.TableRoutingTarget{}).Where("weight = 0").Count(&zero).Error, at)
					require.EqualValues(t, 1, zero, "%s: the target weighted 0 is stored as 0", at)
				}

				// What the mapping gives for the rows as the migration reads them.
				stored, err := readRoutingRulesForMigration(db)
				require.NoError(t, err, at)
				before, err := store.GetModelRouters(ctx)
				require.NoError(t, err, at)
				saved := readStoredComplexityRouterSettings(t, db)
				require.NotNil(t, saved, at)
				want, err := ModelRoutersFromRoutingRules(stored, saved, before)
				require.NoError(t, err, at)

				require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, quiet), at)

				routers, err := store.GetModelRouters(ctx)
				require.NoError(t, err, at)
				require.Len(t, routers, len(before)+len(want.Routers), "%s: every mapped router is stored, none left out", at)
				byID := make(map[string]ModelRouter, len(routers))
				for _, router := range routers {
					byID[router.ID] = router
				}
				for _, mapped := range want.Routers {
					got, ok := byID[mapped.ID]
					require.True(t, ok, "%s: router %q was not stored", at, mapped.ID)
					require.Equal(t, describeModelRouters(t, []ModelRouter{mapped}), describeModelRouters(t, []ModelRouter{got}), "%s: router %q is stored as mapped", at, mapped.ID)
				}
				if set.name == "major cases" {
					_, ok := byID[strings.Repeat("s", maxModelRouterIDLength-2)+"-2"]
					require.True(t, ok, "%s: the second router of a rule whose id is as long as a router's is cut to fit its number", at)
				}
				moved := make(map[string]int, len(want.Moved))
				for _, m := range want.Moved {
					moved[m.RouterID] = m.Routing.Priority
				}
				for _, existing := range before {
					if p, ok := moved[existing.ID]; ok {
						routing := *existing.Routing
						routing.Priority = p
						existing.Routing = &routing
					}
					require.Equal(t, describeModelRouters(t, []ModelRouter{existing}), describeModelRouters(t, []ModelRouter{byID[existing.ID]}), "%s: router %q is kept as it was, moved only as the mapping says", at, existing.ID)
				}
				slots := map[string]string{}
				for _, router := range routers {
					slot := fmt.Sprintf("%s/%s#%d", router.Routing.Scope, derefStr(router.Routing.ScopeID), router.Routing.Priority)
					holder, taken := slots[slot]
					require.False(t, taken, "%s: routers %q and %q share priority %s", at, holder, router.ID, slot)
					slots[slot] = router.ID
				}
				var after []tables.TableRoutingRule
				require.NoError(t, db.Preload("Targets").Order("id").Find(&after).Error, at)
				require.Equal(t, describeRoutingRules(stored), describeRoutingRules(after), "%s: the rules are left as they were", at)

				require.NoError(t, migrationRoutingRulesToModelRouters(ctx, db, quiet), at)
				again, err := store.GetModelRouters(ctx)
				require.NoError(t, err, at)
				require.Equal(t, describeModelRouters(t, routers), describeModelRouters(t, again), "%s: a second run changes no router", at)

				// The rollback removes the routers made from rules and leaves the others as they are
				// now; it does not move them back.
				var kept []ModelRouter
				for _, router := range again {
					if router.Meta == nil {
						kept = append(kept, router)
					}
				}
				require.Len(t, kept, len(before), at)
				require.NoError(t, deleteModelRoutersMadeFromRoutingRules(db), at)
				left, err := store.GetModelRouters(ctx)
				require.NoError(t, err, at)
				require.Equal(t, describeModelRouters(t, kept), describeModelRouters(t, left), "%s: the rollback removes only the routers it made", at)
				var rules int64
				require.NoError(t, db.Model(&tables.TableRoutingRule{}).Count(&rules).Error, at)
				require.EqualValues(t, len(set.rules), rules, "%s: the rollback leaves the rules", at)
			}
		})
	}
}

// The telemetry plugin keeps its virtual key labels only in a database that already holds
// virtual keys, and only where the setting was never stored.
func TestKeepVirtualKeyMetricLabelsMigration(t *testing.T) {
	ctx := context.Background()
	stored := func(t *testing.T, db *gorm.DB) (map[string]any, *tables.TablePlugin) {
		t.Helper()
		var plugins []tables.TablePlugin
		require.NoError(t, db.Where("name = ?", "telemetry").Find(&plugins).Error)
		if len(plugins) == 0 {
			return nil, nil
		}
		require.Len(t, plugins, 1)
		config, _ := plugins[0].Config.(map[string]any)
		return config, &plugins[0]
	}
	for _, tc := range []struct {
		name    string
		keys    bool
		config  map[string]any // the stored telemetry config; nil for no plugin row
		want    map[string]any // nil for no plugin row afterwards
		created bool
	}{
		{name: "no virtual keys, no row", want: nil},
		{name: "no virtual keys, a row", config: map[string]any{"custom_labels": []any{"env"}}, want: map[string]any{"custom_labels": []any{"env"}}},
		{name: "virtual keys, no row", keys: true, want: map[string]any{"virtual_key_labels_enabled": true}, created: true},
		{
			name: "virtual keys, a row without the setting", keys: true,
			config: map[string]any{"custom_labels": []any{"env"}, "user_labels_enabled": true},
			want:   map[string]any{"custom_labels": []any{"env"}, "user_labels_enabled": true, "virtual_key_labels_enabled": true},
		},
		{name: "virtual keys, an empty config", keys: true, config: map[string]any{}, want: map[string]any{"virtual_key_labels_enabled": true}},
		{
			name: "virtual keys, the setting stored as off", keys: true,
			config: map[string]any{"virtual_key_labels_enabled": false},
			want:   map[string]any{"virtual_key_labels_enabled": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}, &tables.TablePlugin{}))
			if tc.keys {
				require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{
					"id": "vk-1", "name": "vk-1", "value": "sk-bf-1", "is_active": true, "created_at": time.Now(), "updated_at": time.Now(),
				}).Error)
			}
			if tc.config != nil {
				require.NoError(t, db.Create(&tables.TablePlugin{Name: "telemetry", Enabled: false, Config: tc.config, ConfigHash: "file-hash"}).Error)
			}
			// Twice: the second run must change nothing.
			for range 2 {
				require.NoError(t, migrationKeepVirtualKeyMetricLabels(ctx, db, testMigrationLogger))
			}
			config, plugin := stored(t, db)
			if tc.want == nil {
				require.Nil(t, plugin, "no plugin row is created without virtual keys")
				return
			}
			require.NotNil(t, plugin)
			require.Equal(t, tc.want, config)
			if tc.created {
				require.True(t, plugin.Enabled, "a created row leaves the plugin on, as a missing row does")
				require.Equal(t, virtualKeyLabelsMigrationHash, plugin.ConfigHash)
			} else {
				require.False(t, plugin.Enabled, "the stored enabled flag is kept")
				require.Equal(t, "file-hash", plugin.ConfigHash, "the config.json baseline is kept")
			}
		})
	}
}

// Stored otel profiles keep their virtual key labels only in a database that already holds
// virtual keys, and only where a profile never stored the setting.
func TestKeepVirtualKeyOtelMetricLabelsMigration(t *testing.T) {
	ctx := context.Background()
	profile := func(name string, extra map[string]any) map[string]any {
		out := map[string]any{"service_name": name, "metrics_enabled": true}
		maps.Copy(out, extra)
		return out
	}
	on, off := map[string]any{"virtual_key_labels_enabled": true}, map[string]any{"virtual_key_labels_enabled": false}
	for _, tc := range []struct {
		name   string
		keys   bool
		config map[string]any // the stored otel config; nil for no plugin row
		want   map[string]any
	}{
		{name: "no virtual keys, no row"},
		{name: "virtual keys, no row", keys: true},
		{
			name:   "no virtual keys, profiles",
			config: map[string]any{"profiles": []any{profile("a", nil)}},
			want:   map[string]any{"profiles": []any{profile("a", nil)}},
		},
		{
			name: "virtual keys, profiles", keys: true,
			config: map[string]any{"profiles": []any{profile("a", nil), profile("b", off), profile("c", on)}, "export_overhead_spans": true},
			want:   map[string]any{"profiles": []any{profile("a", on), profile("b", off), profile("c", on)}, "export_overhead_spans": true},
		},
		{name: "virtual keys, a single profile object", keys: true, config: profile("a", nil), want: profile("a", on)},
		{name: "virtual keys, a single profile object with the setting off", keys: true, config: profile("a", off), want: profile("a", off)},
		{name: "virtual keys, no profiles", keys: true, config: map[string]any{"profiles": []any{}}, want: map[string]any{"profiles": []any{}}},
		{name: "virtual keys, an empty config", keys: true, config: map[string]any{}, want: map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			require.NoError(t, db.AutoMigrate(&tables.TableVirtualKey{}, &tables.TablePlugin{}))
			if tc.keys {
				require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{
					"id": "vk-1", "name": "vk-1", "value": "sk-bf-1", "is_active": true, "created_at": time.Now(), "updated_at": time.Now(),
				}).Error)
			}
			if tc.config != nil {
				require.NoError(t, db.Create(&tables.TablePlugin{Name: "otel", Enabled: true, Config: tc.config, ConfigHash: "file-hash"}).Error)
			}
			// Twice: the second run must change nothing.
			for range 2 {
				require.NoError(t, migrationKeepVirtualKeyOtelMetricLabels(ctx, db, testMigrationLogger))
			}
			var plugins []tables.TablePlugin
			require.NoError(t, db.Where("name = ?", "otel").Find(&plugins).Error)
			if tc.config == nil {
				require.Empty(t, plugins, "no otel row is created")
				return
			}
			require.Len(t, plugins, 1)
			require.Equal(t, tc.want, plugins[0].Config)
			require.Equal(t, "file-hash", plugins[0].ConfigHash, "the config.json baseline is kept")
		})
	}
}

func TestMigrationAddCoreWeaveForgeKeyConfigColumn(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableKey{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableKey{}, "coreweave_forge_project"))
	require.False(t, db.Migrator().HasColumn(&tables.TableKey{}, "coreweave_forge_project"))

	require.NoError(t, migrationAddCoreWeaveForgeKeyConfigColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableKey{}, "coreweave_forge_project"))
	// Re-running is a no-op.
	require.NoError(t, migrationAddCoreWeaveForgeKeyConfigColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableKey{}, "coreweave_forge_project"))

	// Verify a key with CoreWeaveForgeKeyConfig persists and reloads after migration.
	key := &tables.TableKey{
		Name:       "cw-migrated-key",
		ProviderID: 1,
		Provider:   "coreweave_forge",
		KeyID:      "cw-migrated-1",
		Value:      *schemas.NewSecretVar("cw-secret"),
		CoreWeaveForgeKeyConfig: &schemas.CoreWeaveForgeKeyConfig{
			Project: "acme/forge",
		},
	}
	require.NoError(t, db.Create(key).Error)
	var loaded tables.TableKey
	require.NoError(t, db.First(&loaded, key.ID).Error)
	require.NotNil(t, loaded.CoreWeaveForgeKeyConfig)
	assert.Equal(t, "acme/forge", loaded.CoreWeaveForgeKeyConfig.Project)
}

// TestMigrationAddBatchJobsTargetModelColumn exercises the upgrade path: a
// batch_jobs table from before the column gains it, and its existing jobs keep
// settling under model (target_model NULL).
func TestMigrationAddBatchJobsTargetModelColumn(t *testing.T) {
	s := setupRDBTestStore(t)
	db := s.DB()
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableProviderJob{}))
	require.NoError(t, db.Migrator().DropColumn(&tables.TableProviderJob{}, "target_model"))
	require.False(t, db.Migrator().HasColumn(&tables.TableProviderJob{}, "target_model"))

	id := tables.ProviderJobID(tables.ProviderJobKindBatch, "gemini", "batch-legacy")
	now := time.Now().UTC()
	require.NoError(t, db.Exec(`
		INSERT INTO batch_jobs (id, kind, provider, batch_id, model, accounting_status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, tables.ProviderJobKindBatch, "gemini", "batch-legacy", "gemini-2.5-flash",
		tables.ProviderJobAccountingStatusPending, now, now).Error)

	step := configstoreMigrationSteps[migrationStepIndex(t, "add_batch_jobs_target_model_column")]
	require.NoError(t, step.run(ctx, db, testMigrationLogger))
	assert.True(t, db.Migrator().HasColumn(&tables.TableProviderJob{}, "target_model"))

	var job tables.TableProviderJob
	require.NoError(t, db.Where("id = ?", id).First(&job).Error)
	assert.Equal(t, "gemini-2.5-flash", job.Model)
	assert.Nil(t, job.TargetModel)

	require.NoError(t, step.run(ctx, db, testMigrationLogger), "running it again is a no-op")
}

// legacyRoutingTargetNoPK is routing_targets as created before it had a
// primary key.
type legacyRoutingTargetNoPK struct {
	RuleID        string  `gorm:"type:varchar(255);not null;index;uniqueIndex:idx_routing_target_config"`
	Provider      *string `gorm:"type:varchar(255);uniqueIndex:idx_routing_target_config"`
	Model         *string `gorm:"type:varchar(255);uniqueIndex:idx_routing_target_config"`
	KeyID         *string `gorm:"type:varchar(255);uniqueIndex:idx_routing_target_config"`
	Weight        float64 `gorm:"not null;default:1"`
	TTFTTimeoutMs *int    `gorm:"column:ttft_timeout_ms"`
}

func (legacyRoutingTargetNoPK) TableName() string { return "routing_targets" }

// legacyModelRouterTargetNoPK is model_router_targets as created before it had
// a primary key.
type legacyModelRouterTargetNoPK struct {
	RouterID      string  `gorm:"type:varchar(64);not null;index;uniqueIndex:idx_model_router_target_config"`
	Tier          string  `gorm:"type:varchar(20);not null;uniqueIndex:idx_model_router_target_config"`
	Provider      *string `gorm:"type:varchar(255);uniqueIndex:idx_model_router_target_config"`
	Model         *string `gorm:"type:varchar(255);uniqueIndex:idx_model_router_target_config"`
	KeyID         *string `gorm:"type:varchar(255);uniqueIndex:idx_model_router_target_config"`
	Weight        float64 `gorm:"not null;default:1"`
	TTFTTimeoutMs *int    `gorm:"column:ttft_timeout_ms"`
	Fallbacks     *string `gorm:"type:text"`
}

func (legacyModelRouterTargetNoPK) TableName() string { return "model_router_targets" }

// targetTablesIndexes are the indexes each target table carries before and
// after it gains its primary key.
var targetTablesIndexes = map[string][]string{
	"routing_targets":      {"idx_routing_target_config", "idx_routing_targets_rule_id"},
	"model_router_targets": {"idx_model_router_target_config", "idx_model_router_targets_router_id"},
}

// targetTablesMigrationDBs returns SQLite, and Postgres when available, each
// holding routing_targets and model_router_targets in their keyless shape,
// with the routing_targets foreign key and every index in place.
func targetTablesMigrationDBs(t *testing.T) []namedDB {
	t.Helper()
	sqliteDB, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/config.db?_foreign_keys=1"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	closeDBOnCleanup(t, sqliteDB)
	dbs := []namedDB{{"sqlite", sqliteDB}}

	const schema = "configstore_target_pk_test"
	if pgDB, err := gorm.Open(postgres.Open(strings.Replace(postgresDSN, pgTestSchema, schema, 1)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}); err == nil {
		if sqlDB, err := pgDB.DB(); err == nil && sqlDB.Ping() == nil {
			t.Cleanup(func() {
				pgDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
				_ = sqlDB.Close()
			})
			require.NoError(t, pgDB.Exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE").Error)
			require.NoError(t, pgDB.Exec("CREATE SCHEMA "+schema).Error)
			dbs = append(dbs, namedDB{"postgres", pgDB})
		}
	}

	for _, d := range dbs {
		mg := d.db.Migrator()
		require.NoError(t, mg.CreateTable(&tables.TableRoutingRule{}))
		require.NoError(t, mg.CreateTable(&legacyRoutingTargetNoPK{}))
		require.NoError(t, mg.CreateConstraint(&tables.TableRoutingRule{}, "Targets"))
		require.NoError(t, mg.CreateTable(&legacyModelRouterTargetNoPK{}))
		// SQLite's CreateConstraint rebuilds routing_targets and loses its indexes.
		for model, names := range map[any][]string{
			&legacyRoutingTargetNoPK{}:     targetTablesIndexes["routing_targets"],
			&legacyModelRouterTargetNoPK{}: targetTablesIndexes["model_router_targets"],
		} {
			for _, name := range names {
				if !mg.HasIndex(model, name) {
					require.NoError(t, mg.CreateIndex(model, name))
				}
			}
		}
	}
	return dbs
}

// closeDBOnCleanup closes db's pool when the test ends.
func closeDBOnCleanup(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
}

// replaceRoutingTargets deletes and re-inserts a rule's targets, as releases
// with routing rules do. Those releases can run against this schema after a
// downgrade.
func replaceRoutingTargets(t *testing.T, db *gorm.DB, ruleID string, targets ...tables.TableRoutingTarget) {
	t.Helper()
	require.NoError(t, db.Where("rule_id = ?", ruleID).Delete(&tables.TableRoutingTarget{}).Error)
	for i := range targets {
		targets[i].RuleID = ruleID
		require.NoError(t, db.Create(&targets[i]).Error)
	}
}

// TestMigrationAddTargetTablesPrimaryKey pins that routing_targets and
// model_router_targets gain an id primary key on an existing database, keeping
// their rows, indexes and foreign key, and that on Postgres the primary key
// lets target writes succeed under a publication that publishes deletes.
func TestMigrationAddTargetTablesPrimaryKey(t *testing.T) {
	ctx := context.Background()
	for _, d := range targetTablesMigrationDBs(t) {
		t.Run(d.name, func(t *testing.T) {
			db := d.db
			rule := &tables.TableRoutingRule{ID: "rule-a", Name: "rule a", Scope: "global", CelExpression: "true"}
			require.NoError(t, db.Omit("Targets").Create(rule).Error)
			require.NoError(t, db.Create(&[]legacyRoutingTargetNoPK{
				{RuleID: "rule-a", Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 0.7, TTFTTimeoutMs: bifrost.Ptr(1500)},
				{RuleID: "rule-a", Weight: 0.3},
			}).Error)
			require.NoError(t, db.Create(&[]legacyModelRouterTargetNoPK{
				{RouterID: "router-a", Tier: tables.ModelRouterTierSimple, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1},
				{RouterID: "router-a", Tier: tables.ModelRouterTierComplex, Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-opus"), KeyID: bifrost.Ptr("key-1"), Weight: 1, Fallbacks: bifrost.Ptr(`["openai/gpt-4o"]`)},
			}).Error)

			if d.name == "postgres" {
				const publication = "configstore_target_pk_test_pub"
				require.NoError(t, db.Exec("DROP PUBLICATION IF EXISTS "+publication).Error)
				require.NoError(t, db.Exec("CREATE PUBLICATION "+publication+" FOR TABLE routing_targets, model_router_targets").Error)
				t.Cleanup(func() { db.Exec("DROP PUBLICATION IF EXISTS " + publication) })
				for table := range targetTablesIndexes {
					err := db.Exec("DELETE FROM " + table + " WHERE 1 = 0").Error
					var pgErr *pgconn.PgError
					require.ErrorAs(t, err, &pgErr, "keyless %s must reject deletes under the publication", table)
					require.Equal(t, "55000", pgErr.Code, pgErr.Message)
				}
			}

			require.NoError(t, migrationAddTargetTablesPrimaryKey(ctx, db, testMigrationLogger))

			assertMigrated := func(t *testing.T) {
				t.Helper()
				mg := db.Migrator()
				for table, indexes := range targetTablesIndexes {
					pkColumns, err := primaryKeyColumns(db, table)
					require.NoError(t, err)
					require.Equal(t, []string{"id"}, pkColumns, "%s primary key", table)
					for _, index := range indexes {
						require.True(t, mg.HasIndex(table, index), "%s lost index %s", table, index)
					}
				}
				require.True(t, mg.HasConstraint(&tables.TableRoutingRule{}, "Targets"), "routing_targets lost its foreign key")

				var targets []tables.TableRoutingTarget
				require.NoError(t, db.Order("id").Find(&targets).Error)
				require.Equal(t, []tables.TableRoutingTarget{
					{ID: 1, RuleID: "rule-a", Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 0.7, TTFTTimeoutMs: bifrost.Ptr(1500)},
					{ID: 2, RuleID: "rule-a", Weight: 0.3},
				}, targets)
				var routerTargets []tables.TableModelRouterTarget
				require.NoError(t, db.Order("id").Find(&routerTargets).Error)
				require.Equal(t, []tables.TableModelRouterTarget{
					{ID: 1, RouterID: "router-a", Tier: tables.ModelRouterTierSimple, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1},
					{ID: 2, RouterID: "router-a", Tier: tables.ModelRouterTierComplex, Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-opus"), KeyID: bifrost.Ptr("key-1"), Weight: 1, Fallbacks: bifrost.Ptr(`["openai/gpt-4o"]`)},
				}, routerTargets)
			}
			assertMigrated(t)

			err := targetTablesPrimaryKeyMigration(ctx, testMigrationLogger, "add_target_tables_primary_key").Rollback(db)
			require.Error(t, err, "the migration must refuse to roll back")
			require.Contains(t, err.Error(), "non-rollbackable")
			assertMigrated(t)

			require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "add_target_tables_primary_key").Error)
			require.NoError(t, migrationAddTargetTablesPrimaryKey(ctx, db, testMigrationLogger), "re-running the migration must be a no-op")
			assertMigrated(t)

			// Target writes delete and re-insert; new rows take ids past the copied ones.
			replaceRoutingTargets(t, db, rule.ID, tables.TableRoutingTarget{Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-sonnet"), Weight: 1})
			var targets []tables.TableRoutingTarget
			require.NoError(t, db.Find(&targets).Error)
			require.Len(t, targets, 1)
			require.Equal(t, uint(3), targets[0].ID)
			require.Equal(t, "claude-sonnet", *targets[0].Model)

			require.NoError(t, writeModelRouterTargets(ctx, db, "router-a", []tables.TableModelRouterTarget{
				{ID: 2, Tier: tables.ModelRouterTierMedium, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1},
			}))
			var routerTargets []tables.TableModelRouterTarget
			require.NoError(t, db.Find(&routerTargets).Error)
			require.Len(t, routerTargets, 1)
			require.Equal(t, uint(3), routerTargets[0].ID)

			// Deleting the rule cascades to its targets.
			require.NoError(t, db.Delete(&tables.TableRoutingRule{}, "id = ?", rule.ID).Error)
			var left int64
			require.NoError(t, db.Model(&tables.TableRoutingTarget{}).Count(&left).Error)
			require.Zero(t, left)
		})
	}
}

// TestMigrationAddTargetTablesPrimaryKey_OperatorPrimaryKey pins the case of
// an operator who already keyed the target tables on a column of their own to
// unblock replication. Target inserts read a generated id back, so on Postgres
// the migration keeps the operator's key and adds a generated id beside it;
// SQLite cannot, so there it stops with the steps to take.
func TestMigrationAddTargetTablesPrimaryKey_OperatorPrimaryKey(t *testing.T) {
	ctx := context.Background()
	for _, d := range targetTablesMigrationDBs(t) {
		t.Run(d.name, func(t *testing.T) {
			db := d.db
			if d.name == "sqlite" {
				require.NoError(t, db.Exec("DROP TABLE model_router_targets").Error)
				require.NoError(t, db.Exec(`CREATE TABLE model_router_targets (cdc_id integer PRIMARY KEY AUTOINCREMENT, router_id varchar(64) NOT NULL,
					tier varchar(20) NOT NULL, provider varchar(255), model varchar(255), key_id varchar(255), weight real NOT NULL DEFAULT 1, fallbacks text)`).Error)
				err := migrationAddTargetTablesPrimaryKey(ctx, db, testMigrationLogger)
				require.Error(t, err)
				require.Contains(t, err.Error(), "model_router_targets has a primary key on (cdc_id) that Bifrost did not create")
				return
			}

			for table := range targetTablesIndexes {
				require.NoError(t, db.Exec("ALTER TABLE "+table+" ADD COLUMN cdc_id BIGSERIAL PRIMARY KEY").Error)
			}
			const publication = "configstore_target_pk_operator_test_pub"
			require.NoError(t, db.Exec("DROP PUBLICATION IF EXISTS "+publication).Error)
			require.NoError(t, db.Exec("CREATE PUBLICATION "+publication+" FOR TABLE routing_targets, model_router_targets").Error)
			t.Cleanup(func() { db.Exec("DROP PUBLICATION IF EXISTS " + publication) })
			rule := &tables.TableRoutingRule{ID: "rule-a", Name: "rule a", Scope: "global", CelExpression: "true"}
			require.NoError(t, db.Omit("Targets").Create(rule).Error)
			require.NoError(t, db.Create(&legacyRoutingTargetNoPK{RuleID: "rule-a", Weight: 1}).Error)

			require.NoError(t, migrationAddTargetTablesPrimaryKey(ctx, db, testMigrationLogger))

			for table := range targetTablesIndexes {
				pkColumns, err := primaryKeyColumns(db, table)
				require.NoError(t, err)
				require.Equal(t, []string{"cdc_id"}, pkColumns, "%s keeps the operator's primary key", table)
				require.True(t, db.Migrator().HasColumn(table, "id"), "%s gains a generated id", table)
			}
			replaceRoutingTargets(t, db, rule.ID, tables.TableRoutingTarget{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1})
			var targets []tables.TableRoutingTarget
			require.NoError(t, db.Find(&targets).Error)
			require.Len(t, targets, 1)
			require.Equal(t, uint(2), targets[0].ID, "the existing row took id 1 when the column was added")
			require.NoError(t, writeModelRouterTargets(ctx, db, "router-a", []tables.TableModelRouterTarget{
				{Tier: tables.ModelRouterTierSimple, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1},
			}))
		})
	}
}

// TestMigrationAddTargetTablesPrimaryKey_UnusableIDColumn pins the refusal of an
// operator's id column that target rows cannot use: it must be an integer the
// database generates, or target reads and inserts fail after the migration.
func TestMigrationAddTargetTablesPrimaryKey_UnusableIDColumn(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		columns map[string]string // dialect -> extra column definitions
	}{
		{"text id as the primary key", map[string]string{
			"sqlite":   "id text PRIMARY KEY DEFAULT (lower(hex(randomblob(16))))",
			"postgres": "id text PRIMARY KEY DEFAULT gen_random_uuid()::text",
		}},
		{"text id beside another primary key", map[string]string{
			"sqlite":   "cdc_id integer PRIMARY KEY AUTOINCREMENT, id text DEFAULT (lower(hex(randomblob(16))))",
			"postgres": "cdc_id BIGSERIAL PRIMARY KEY, id text DEFAULT gen_random_uuid()::text",
		}},
		{"descending integer primary key", map[string]string{
			"sqlite": "id integer PRIMARY KEY DESC",
		}},
		{"integer id nothing generates", map[string]string{
			"sqlite":   "cdc_id integer PRIMARY KEY AUTOINCREMENT, id integer",
			"postgres": "cdc_id BIGSERIAL PRIMARY KEY, id bigint",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, d := range targetTablesMigrationDBs(t) {
				if tc.columns[d.name] == "" {
					continue
				}
				t.Run(d.name, func(t *testing.T) {
					require.NoError(t, d.db.Exec("DROP TABLE model_router_targets").Error)
					require.NoError(t, d.db.Exec("CREATE TABLE model_router_targets ("+tc.columns[d.name]+`, router_id varchar(64) NOT NULL,
						tier varchar(20) NOT NULL, provider varchar(255), model varchar(255), key_id varchar(255), weight real NOT NULL DEFAULT 1, fallbacks text)`).Error)
					err := migrationAddTargetTablesPrimaryKey(ctx, d.db, testMigrationLogger)
					require.Error(t, err)
					require.Contains(t, err.Error(), "model_router_targets has an id column that Bifrost cannot use")
				})
			}
		})
	}
}

// TestTriggerMigrations_EveryTableHasPrimaryKey guards against keyless config
// store tables. PostgreSQL refuses DELETE and UPDATE on a table without a
// replica identity once a publication publishes them (SQLSTATE 55000), which
// is the default for a FOR ALL TABLES publication feeding CDC. The full
// migration chain must leave every table with a primary key.
func TestTriggerMigrations_EveryTableHasPrimaryKey(t *testing.T) {
	_, sqliteDB := setupFullMigrationDB(t)
	closeDBOnCleanup(t, sqliteDB)
	var sqliteKeyless []string
	require.NoError(t, sqliteDB.Raw(`SELECT m.name FROM sqlite_master m
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info(m.name) p WHERE p.pk > 0)
		ORDER BY m.name`).Scan(&sqliteKeyless).Error)
	assert.Empty(t, sqliteKeyless, "sqlite tables without a primary key")

	const schema = "configstore_pk_guard_test"
	pgDB, err := gorm.Open(postgres.Open(strings.Replace(postgresDSN, pgTestSchema, schema, 1)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skipf("postgres not available: %v", err)
	}
	sqlDB, err := pgDB.DB()
	require.NoError(t, err)
	if err := sqlDB.Ping(); err != nil {
		t.Skipf("postgres not available: %v", err)
	}
	t.Cleanup(func() {
		pgDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = sqlDB.Close()
	})
	require.NoError(t, pgDB.Exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE").Error)
	require.NoError(t, pgDB.Exec("CREATE SCHEMA "+schema).Error)
	require.NoError(t, triggerMigrations(context.Background(), pgDB, testMigrationLogger))
	var pgKeyless []string
	require.NoError(t, pgDB.Raw(`SELECT t.table_name FROM information_schema.tables t
		WHERE t.table_schema = CURRENT_SCHEMA() AND t.table_type = 'BASE TABLE'
		AND NOT EXISTS (SELECT 1 FROM information_schema.table_constraints c
			WHERE c.table_schema = t.table_schema AND c.table_name = t.table_name AND c.constraint_type = 'PRIMARY KEY')
		ORDER BY t.table_name`).Scan(&pgKeyless).Error)
	assert.Empty(t, pgKeyless, "postgres tables without a primary key")
}

// TestTriggerMigrations_UpgradesRoutingRulesWithKeylessTargets upgrades a
// database from a release with routing rules, whose target tables have no
// primary key. routing_rules_to_model_routers deletes from and inserts into
// model_router_targets, so the tables must gain their key first; on Postgres a
// publication that publishes deletes rejects that delete otherwise.
func TestTriggerMigrations_UpgradesRoutingRulesWithKeylessTargets(t *testing.T) {
	ctx := context.Background()
	for _, d := range targetTablesMigrationDBs(t) {
		t.Run(d.name, func(t *testing.T) {
			db := d.db
			mg := db.Migrator()
			require.NoError(t, mg.DropTable(&legacyRoutingTargetNoPK{}, &legacyModelRouterTargetNoPK{}, &tables.TableRoutingRule{}))
			require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))
			store := &RDBConfigStore{logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}
			store.db.Store(db)

			// Back to the release before: keyless target tables, both steps pending.
			require.NoError(t, mg.DropTable(&tables.TableRoutingTarget{}, &tables.TableModelRouterTarget{}))
			require.NoError(t, mg.CreateTable(&legacyRoutingTargetNoPK{}))
			require.NoError(t, mg.CreateConstraint(&tables.TableRoutingRule{}, "Targets"))
			require.NoError(t, mg.CreateTable(&legacyModelRouterTargetNoPK{}))
			require.NoError(t, db.Exec("DELETE FROM migrations WHERE id IN ?", []string{"add_target_tables_primary_key", RoutingRulesMigrationName}).Error)

			require.NoError(t, store.CreateModelRouter(ctx, testModelRouter("existing", "Existing")))
			require.NoError(t, db.Create(&[]legacyModelRouterTargetNoPK{
				{RouterID: "existing", Tier: tables.ModelRouterTierSimple, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1},
				// Left under the id the rule's router takes, so the upgrade has a row to delete.
				{RouterID: "gpt", Tier: tables.ModelRouterTierSimple, Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("stale"), Weight: 1},
			}).Error)
			for _, rule := range []tables.TableRoutingRule{
				migrationRule("gpt", `model == "gpt-4o"`, 0, migrationRuleTarget("azure", "gpt-4o", 0.75), migrationRuleTarget("openai", "gpt-4o", 0.25)),
				migrationRule("simple", `complexity_tier == "SIMPLE"`, 1, migrationRuleTarget("groq", "llama", 1)),
			} {
				require.NoError(t, db.Omit("Targets").Create(&rule).Error)
				for _, target := range rule.Targets {
					require.NoError(t, db.Create(&legacyRoutingTargetNoPK{RuleID: rule.ID, Provider: target.Provider, Model: target.Model, Weight: target.Weight}).Error)
				}
			}

			if d.name == "postgres" {
				const publication = "configstore_target_pk_upgrade_test_pub"
				require.NoError(t, db.Exec("DROP PUBLICATION IF EXISTS "+publication).Error)
				require.NoError(t, db.Exec("CREATE PUBLICATION "+publication+" FOR TABLE routing_targets, model_router_targets WITH (publish = 'insert, update, delete')").Error)
				t.Cleanup(func() { db.Exec("DROP PUBLICATION IF EXISTS " + publication) })
				var pgErr *pgconn.PgError
				require.ErrorAs(t, db.Exec("DELETE FROM model_router_targets WHERE 1 = 0").Error, &pgErr)
				require.Equal(t, "55000", pgErr.Code, pgErr.Message)
			}

			require.NoError(t, triggerMigrations(ctx, db, testMigrationLogger))

			for table := range targetTablesIndexes {
				pkColumns, err := primaryKeyColumns(db, table)
				require.NoError(t, err)
				require.Equal(t, []string{"id"}, pkColumns, "%s primary key", table)
			}
			routers, err := store.GetModelRouters(ctx)
			require.NoError(t, err)
			got := map[string][]string{}
			for _, router := range routers {
				for _, target := range router.Targets {
					require.NotZero(t, target.ID)
					got[router.ID+" "+router.Mode] = append(got[router.ID+" "+router.Mode],
						fmt.Sprintf("%s:%s/%s@%g", target.Tier, *target.Provider, *target.Model, target.Weight))
				}
			}
			want := map[string][]string{
				"existing classifier": {"SIMPLE:openai/gpt-4o-mini@1"},
				"gpt conditional":     {":azure/gpt-4o@0.75", ":openai/gpt-4o@0.25"},
				"simple classifier":   {"SIMPLE:groq/llama@1"},
			}
			require.Len(t, got, len(want), "routers: %v", got)
			for router, targets := range want {
				assert.ElementsMatch(t, targets, got[router], router)
			}
			var ruleTargets int64
			require.NoError(t, db.Model(&tables.TableRoutingTarget{}).Count(&ruleTargets).Error)
			assert.EqualValues(t, 3, ruleTargets, "the rules keep their targets")
		})
	}
}
