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

// checkNodeUsageChargesLimits scans a node's rows: the callback receives each row once per counter the row names,
// with what the row used, and a row that names none is still read.
func checkNodeUsageChargesLimits(t *testing.T, store LogStore) {
	t.Helper()
	oldWindow, oldSkew := ClickHouseLateWindow, ClickHouseMaxClockSkew
	ClickHouseLateWindow, ClickHouseMaxClockSkew = 0, 0
	t.Cleanup(func() { ClickHouseLateWindow, ClickHouseMaxClockSkew = oldWindow, oldSkew })
	ctx, now := context.Background(), time.Now().UTC().Truncate(time.Second)
	node, other := "charging-node", "other-node"
	row := func(id, status string, node *string, refs schemas.LimitRefs) *Log {
		return &Log{ID: id, Timestamp: now, CreatedAt: now, Object: "chat.completion", Provider: "openai", Model: "m", Status: status, ClusterNodeID: node,
			LimitRefs: refs, Cost: schemas.Ptr(0.5), TotalTokens: 100, CachedReadTokens: 30}
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		row("charge-1", "success", &node, append(testLimitRefs, testLimitRefs...)), row("charge-2", "success", &node, testLimitRefs[:1]),
		row("charge-3", "success", &node, nil), row("charge-4", "error", &node, testLimitRefs), row("charge-5", "success", &other, testLimitRefs),
	}))
	from := NodeUsageCursor{Timestamp: now.Add(-time.Minute)}
	charged := make(map[schemas.LimitRef][]LoggedUsage)
	_, rows, err := store.GetNodeUsageAfter(ctx, node, from, func(ref schemas.LimitRef, usage LoggedUsage) {
		require.True(t, usage.Timestamp.Equal(now), "%s", usage.Timestamp)
		usage.Timestamp = time.Time{}
		charged[ref] = append(charged[ref], usage)
	})
	require.NoError(t, err)
	used := LoggedUsage{Cost: 0.5, Tokens: 100, CachedReadTokens: 30}
	require.Equal(t, map[schemas.LimitRef][]LoggedUsage{testLimitRefs[0]: {used, used}, testLimitRefs[1]: {used}}, charged)
	require.Equal(t, 3, rows)
}

// nodeUsage is what one scan of a node's rows returned: the rows it charged to each limit, added up, the cursor for the
// next scan and how many rows it read.
type nodeUsage struct {
	used   map[schemas.LimitRef]LoggedUsage // Timestamp is that of the latest row
	next   NodeUsageCursor
	rows   int
	limits int // how many times the callback ran
}

// scanNodeUsage scans a node's rows from the cursor and adds up what each limit was charged.
func scanNodeUsage(t *testing.T, store LogStore, nodeID string, from NodeUsageCursor) nodeUsage {
	t.Helper()
	got := nodeUsage{used: make(map[schemas.LimitRef]LoggedUsage)}
	var err error
	got.next, got.rows, err = store.GetNodeUsageAfter(context.Background(), nodeID, from, func(ref schemas.LimitRef, usage LoggedUsage) {
		sum := got.used[ref]
		sum.Timestamp = usage.Timestamp
		sum.Cost += usage.Cost
		sum.Tokens += usage.Tokens
		sum.CachedReadTokens += usage.CachedReadTokens
		got.used[ref] = sum
		got.limits++
	})
	require.NoError(t, err)
	return got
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
		checkNodeUsageChargesLimits(t, store)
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
		checkNodeUsageChargesLimits(t, &RDBLogStore{db: db, logger: testLogger{}})
	})
	t.Run("clickhouse", func(t *testing.T) {
		store := trySetupClickHouseStore(t)
		checkLimitRefsRoundTrip(t, store, store.db)
		checkNodeUsageChargesLimits(t, store)
	})
}
