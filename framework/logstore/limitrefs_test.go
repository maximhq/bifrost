package logstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// testLimitRefs is one limit counted for its owner and for a consumer.
var testLimitRefs = schemas.LimitRefs{{ID: "l"}, {ID: "l", ConsumerType: "consumer", ConsumerID: "a"}}

// checkLimitRefsRoundTrip writes a row with refs and one without to every log table of store, and
// finishes a relay row through its column update, then reads them all back.
func checkLimitRefsRoundTrip(t *testing.T, store LogStore, db *gorm.DB) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC().Truncate(time.Second)
	for id, refs := range map[string]schemas.LimitRefs{"refs-some": testLimitRefs, "refs-none": nil} {
		require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{{ID: id, Timestamp: now, CreatedAt: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success", LimitRefs: refs}}))
		require.NoError(t, store.CreateMCPToolLog(ctx, &MCPToolLog{ID: id, RequestID: id, Timestamp: now, CreatedAt: now, ToolName: "t", Status: "success", LimitRefs: refs}))
		require.NoError(t, db.Create(&AgentLog{ID: id, RequestID: id, Timestamp: now, CreatedAt: now, AgentName: "a", LimitRefs: refs}).Error)
		_, err := store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{{ID: id, RequestID: id, Timestamp: now, CreatedAt: now, RelayName: "r", Status: RelayLogStatusProcessing}})
		require.NoError(t, err)
		require.NoError(t, store.UpdateRelayLog(ctx, id, map[string]any{"status": RelayLogStatusSuccess, "limit_refs": refs}))

		var llm Log
		require.NoError(t, db.Where("id = ?", id).Take(&llm).Error)
		require.Equal(t, refs, llm.LimitRefs, "logs")
		var tool MCPToolLog
		require.NoError(t, db.Where("id = ?", id).Take(&tool).Error)
		require.Equal(t, refs, tool.LimitRefs, "mcp_tool_logs")
		var agent AgentLog
		require.NoError(t, db.Where("id = ?", id).Take(&agent).Error)
		require.Equal(t, refs, agent.LimitRefs, "agent_logs")
		var relay RelayLog
		require.NoError(t, db.Where("id = ?", id).Order("status DESC").Take(&relay).Error)
		require.Equal(t, refs, relay.LimitRefs, "relay_logs")
	}
}

// limitRefsModels is the model of each table limitRefsStep covers.
var limitRefsModels = map[string]any{"logs": &Log{}, "mcp_tool_logs": &MCPToolLog{}, "agent_logs": &AgentLog{}, "relay_logs": &RelayLog{}}

// checkLimitRefsMigration drops the column from every log table, runs each step twice and checks that a
// row written before it reads with no refs.
func checkLimitRefsMigration(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	for table, model := range limitRefsModels {
		require.True(t, db.Migrator().HasColumn(model, "limit_refs"), "a fresh %s has the column", table)
		require.NoError(t, db.Migrator().DropColumn(model, "limit_refs"))
	}
	require.NoError(t, db.Omit("limit_refs").Create(&Log{ID: "before", Timestamp: now, CreatedAt: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: "success"}).Error)
	for table, model := range limitRefsModels {
		for range 2 {
			require.NoError(t, db.Table("migrations").Where("id = ?", table+"_add_limit_refs_column").Delete(map[string]any{}).Error)
			require.NoError(t, limitRefsStep(table, model).run(ctx, db, testLogger{}))
		}
		require.True(t, db.Migrator().HasColumn(model, "limit_refs"), "%s gains the column", table)
	}
	var before Log
	require.NoError(t, db.Where("id = ?", "before").Take(&before).Error)
	require.Nil(t, before.LimitRefs)
}

// Every log table keeps the counters a row was charged to on every database, and an upgraded table gains
// the column.
func TestLogTablesKeepLimitRefs(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		store, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(t.TempDir(), "refs.db")}, testLogger{})
		require.NoError(t, err)
		db := store.db
		checkLimitRefsMigration(t, db)
		checkLimitRefsRoundTrip(t, store, db)
	})
	t.Run("postgres", func(t *testing.T) {
		db := trySetupPostgresDB(t)
		if db == nil {
			t.Skip("postgres not available")
		}
		dropAllManagedMatViews(db)
		for table := range limitRefsModels {
			require.NoError(t, db.Migrator().DropTable(table))
		}
		require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS migrations (id VARCHAR(255) PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("DELETE FROM migrations").Error)
		require.NoError(t, triggerMigrations(context.Background(), db, testLogger{}))
		checkLimitRefsMigration(t, db)
		checkLimitRefsRoundTrip(t, &RDBLogStore{db: db, logger: testLogger{}}, db)
	})
	t.Run("clickhouse", func(t *testing.T) {
		store := trySetupClickHouseStore(t)
		checkLimitRefsRoundTrip(t, store, store.db)
	})
}
