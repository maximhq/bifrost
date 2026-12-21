package logstore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// entityTestContext is a request context carrying a full entity set and a team the set repeats, so
// the merge has to dedupe and fold.
func entityTestContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceEntities, []schemas.EntityRef{
		{Type: "team", ID: "t1", Name: "Team 1"},
		{Type: "region", ID: "emea", Name: "EMEA"},
	})
	ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamID, "t1")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, "c1")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamIDs, []string{"t1", "t2"})
	return ctx
}

// TestApplyEntityContextEveryLogKind pins that every log kind records the full entity set plus the
// team and customer keys an OSS build stamps alone, each record once.
func TestApplyEntityContextEveryLogKind(t *testing.T) {
	want := []string{"team:t1", "region:emea", "team:t2", "customer:c1"}
	ctx := entityTestContext()

	llm := &Log{TeamID: schemas.Ptr("t1"), CustomerID: schemas.Ptr("c1"), TeamIDsParsed: []string{"t1", "t2"}}
	llm.ApplyEntityContext(ctx)
	assert.ElementsMatch(t, want, llm.EntityIDsParsed)

	mcp := &MCPToolLog{}
	mcp.ApplyGovernanceContext(ctx)
	assert.ElementsMatch(t, want, mcp.EntityIDsParsed)

	agent := &AgentLog{}
	agent.ApplyGovernanceContext(ctx)
	assert.ElementsMatch(t, want, agent.EntityIDsParsed)

	relay := &RelayLog{}
	relay.ApplyGovernanceContext(ctx)
	assert.ElementsMatch(t, want, relay.EntityIDsParsed)

	// A later hook with less context keeps what an earlier one recorded.
	relay.ApplyEntityContext(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	assert.ElementsMatch(t, want, relay.EntityIDsParsed)
}

// TestApplyEntityContextOSSOnly pins that a build stamping only the team and customer keys still
// fills entity_ids.
func TestApplyEntityContextOSSOnly(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamID, "t9")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, "c9")
	entry := &MCPToolLog{}
	entry.ApplyGovernanceContext(ctx)
	assert.Equal(t, []string{"team:t9", "customer:c9"}, entry.EntityIDsParsed)

	empty := &AgentLog{}
	empty.ApplyGovernanceContext(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	assert.Nil(t, empty.EntityIDsParsed, "no attribution stores NULL, not []")
}

// TestEntityIDsMigrationAddsColumn pins logs_add_entity_ids_columns on every log table, and that a
// rerun over existing columns succeeds.
func TestEntityIDsMigrationAddsColumn(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	db := store.db
	models := []any{&Log{}, &MCPToolLog{}, &AgentLog{}, &RelayLog{}}
	for _, model := range models {
		require.True(t, db.Migrator().HasColumn(model, "entity_ids"))
		require.NoError(t, db.Migrator().DropColumn(model, "entity_ids"))
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_entity_ids_columns").Error)
	require.NoError(t, migrationAddEntityIDsColumns(ctx, db, testLogger{}))
	for _, model := range models {
		assert.True(t, db.Migrator().HasColumn(model, "entity_ids"), "%T gets entity_ids", model)
	}
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", "logs_add_entity_ids_columns").Error)
	require.NoError(t, migrationAddEntityIDsColumns(ctx, db, testLogger{}), "a rerun over existing columns succeeds")
}

// TestEntityIDsFilterEveryLogKind pins the entity filter on SQLite for all four log kinds: a row
// matches only when it carries every requested record, and a malformed column matches nothing.
func TestEntityIDsFilterEveryLogKind(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	both := []string{"team:t1", "region:emea"}
	teamOnly := []string{"team:t1"}
	teamID := "t1"

	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "llm-both", Timestamp: now, Provider: "openai", Model: "m", Status: "success", TeamID: &teamID, EntityIDsParsed: both},
		{ID: "llm-team", Timestamp: now, Provider: "openai", Model: "m", Status: "success", TeamID: &teamID, EntityIDsParsed: teamOnly},
		{ID: "llm-none", Timestamp: now, Provider: "openai", Model: "m", Status: "success"},
	}))
	require.NoError(t, store.db.Exec("UPDATE logs SET entity_ids = 'not json' WHERE id = ?", "llm-none").Error)
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{
		{ID: "mcp-both", Timestamp: now, ToolName: "tool", ServerLabel: "s", Status: "success", TeamID: &teamID, EntityIDsParsed: both},
		{ID: "mcp-team", Timestamp: now, ToolName: "tool", ServerLabel: "s", Status: "success", TeamID: &teamID, EntityIDsParsed: teamOnly},
	}))
	_, err := store.BatchCreateAgentLogsIfNotExists(ctx, []*AgentLog{
		{ID: "agent-both", RequestID: "r1", Timestamp: now, RecordKind: "request", Operation: "send", Status: "success", AgentName: "a", TeamID: &teamID, EntityIDsParsed: both},
		{ID: "agent-team", RequestID: "r2", Timestamp: now, RecordKind: "request", Operation: "send", Status: "success", AgentName: "a", TeamID: &teamID, EntityIDsParsed: teamOnly},
	})
	require.NoError(t, err)
	_, err = store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{
		{ID: "relay-both", RequestID: "r1", Timestamp: now, RelayName: "docs", Status: RelayLogStatusSuccess, TeamID: &teamID, EntityIDsParsed: both},
		{ID: "relay-team", RequestID: "r2", Timestamp: now, RelayName: "docs", Status: RelayLogStatusSuccess, TeamID: &teamID, EntityIDsParsed: teamOnly},
	})
	require.NoError(t, err)

	page := PaginationOptions{Limit: 10}
	for _, tc := range []struct {
		filter []string
		want   []string
	}{
		{[]string{"region:emea"}, []string{"both"}},
		{[]string{"team:t1"}, []string{"both", "team"}},
		{[]string{"team:t1", "region:emea"}, []string{"both"}},
		{[]string{"team:t1", "region:apac"}, nil},
	} {
		llm, err := store.SearchLogs(ctx, SearchFilters{EntityIDs: tc.filter}, page)
		require.NoError(t, err)
		assert.ElementsMatch(t, prefixed("llm-", tc.want), ids(llm.Logs, func(l Log) string { return l.ID }), "llm %v", tc.filter)

		mcp, err := store.SearchMCPToolLogs(ctx, MCPToolLogSearchFilters{EntityIDs: tc.filter}, page)
		require.NoError(t, err)
		assert.ElementsMatch(t, prefixed("mcp-", tc.want), ids(mcp.Logs, func(l MCPToolLog) string { return l.ID }), "mcp %v", tc.filter)

		agent, err := store.ListAgentLogHistory(ctx, AgentLogHistoryFilter{EntityIDs: tc.filter}, page)
		require.NoError(t, err)
		assert.ElementsMatch(t, prefixed("agent-", tc.want), ids(agent.Logs, func(l AgentLogSummary) string { return l.ID }), "agent %v", tc.filter)

		relay, err := store.SearchRelayLogs(ctx, RelayLogFilters{EntityIDs: tc.filter}, page)
		require.NoError(t, err)
		assert.ElementsMatch(t, prefixed("relay-", tc.want), ids(relay.Logs, func(l *RelayLog) string { return l.ID }), "relay %v", tc.filter)
	}

	// The column round-trips on reads, the agent list included.
	agent, err := store.ListAgentLogHistory(ctx, AgentLogHistoryFilter{EntityIDs: []string{"region:emea"}}, page)
	require.NoError(t, err)
	require.Len(t, agent.Logs, 1)
	assert.Equal(t, both, agent.Logs[0].EntityIDs)
	stats, err := store.GetStats(ctx, SearchFilters{EntityIDs: []string{"region:emea"}})
	require.NoError(t, err)
	assert.EqualValues(t, 1, stats.TotalRequests)
}

// TestEntityUsageGroupsAnyEntityType pins the org chart readers on SQLite: usage, model mix and
// tool counts per record of a type that has no column of its own.
func TestEntityUsageGroupsAnyEntityType(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cost := 0.5
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 10, EntityIDsParsed: []string{"region:emea", "team:t1"}},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 5, EntityIDsParsed: []string{"region:emea", "region:apac"}},
		{ID: "c", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 1, EntityIDsParsed: []string{"region_x:emea"}},
	}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{
		{ID: "m1", Timestamp: now, ToolName: "search", ServerLabel: "s", Status: "success", EntityIDsParsed: []string{"region:emea"}},
		{ID: "m2", Timestamp: now, ToolName: "fetch", ServerLabel: "s", Status: "success", EntityIDsParsed: []string{"region:emea"}},
	}))
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	filters := SearchFilters{StartTime: &start, EndTime: &end}

	usage, err := store.GetEntityUsage(ctx, filters, "region", nil, true)
	require.NoError(t, err)
	byID := map[string]DimensionUsageEntry{}
	for _, row := range usage {
		byID[row.ID] = row
	}
	require.Len(t, byID, 2, "a type is matched exactly, not by prefix: %v", usage)
	assert.EqualValues(t, 2, byID["emea"].TotalRequests)
	assert.EqualValues(t, 15, byID["emea"].TotalTokens)
	assert.InDelta(t, 1.0, byID["emea"].TotalCost, 1e-9)
	assert.EqualValues(t, 1, byID["apac"].TotalRequests)

	narrowed, err := store.GetEntityUsage(ctx, filters, "region", []string{"apac"}, false)
	require.NoError(t, err)
	require.Len(t, narrowed, 1)
	assert.Equal(t, "apac", narrowed[0].ID)

	models, err := store.GetEntityModelUsage(ctx, filters, "region", []string{"emea"})
	require.NoError(t, err)
	require.Len(t, models, 1)
	assert.Equal(t, "gpt", models[0].Model)
	assert.EqualValues(t, 2, models[0].TotalRequests)

	tools, err := store.GetMCPToolCountsByEntity(ctx, MCPToolLogSearchFilters{StartTime: &start, EndTime: &end}, "region", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"emea": 2}, tools)

	_, err = store.GetEntityUsage(ctx, filters, "region' OR 1=1 --", nil, false)
	assert.Error(t, err, "a type outside the slug pattern never reaches the SQL")
}

// TestEntityIDsFilterSQLDialects pins the Postgres and ClickHouse predicates, which the SQLite
// tests above do not execute.
func TestEntityIDsFilterSQLDialects(t *testing.T) {
	sql, args := entityIDsFilterSQL("postgres", []string{"squad:s1", "region:emea"})
	assert.Equal(t, "(entity_ids IS NOT NULL AND entity_ids IS JSON ARRAY AND entity_ids::jsonb @> ?::jsonb)", sql)
	assert.Equal(t, []interface{}{`["squad:s1","region:emea"]`}, args)

	sql, args = entityIDsFilterSQL("clickhouse", []string{"squad:s1", "region:emea"})
	assert.Equal(t, "hasAll(JSONExtract(ifNull(entity_ids, ''), 'Array(String)'), [?,?])", sql)
	assert.Equal(t, []interface{}{"squad:s1", "region:emea"}, args)

	// A type with columns of its own is matched on them, on every dialect, beside the entity_ids test.
	for _, dialect := range []string{"postgres", "clickhouse", "sqlite"} {
		teamSQL, teamArgs := dimensionMembershipFilterSQL(dialect, "team_id", "team_ids", []string{"t1"})
		sql, args = entityIDsFilterSQL(dialect, []string{"team:t1"})
		assert.Equal(t, teamSQL, sql, dialect)
		assert.Equal(t, teamArgs, args, dialect)
		assert.NotContains(t, sql, "entity_ids", dialect)

		regionSQL, regionArgs := entityIDsFilterSQL(dialect, []string{"region:emea"})
		sql, args = entityIDsFilterSQL(dialect, []string{"team:t1", "region:emea"})
		assert.Equal(t, "("+teamSQL+" AND "+regionSQL+")", sql, dialect)
		assert.Equal(t, append(append([]interface{}{}, teamArgs...), regionArgs...), args, dialect)

		for _, table := range []string{"logs", "mcp_tool_logs"} {
			from, err := entityFanoutFrom(dialect, table, "customer")
			require.NoError(t, err)
			assert.Contains(t, from, "customer_ids", dialect)
			assert.NotContains(t, from, "entity_ids", dialect)
			assert.Contains(t, from, "FROM "+table, dialect)
			assert.True(t, strings.HasSuffix(from, ") AS "+table), "%s: %s", dialect, from)
		}
	}

	from, err := entityFanoutFrom("postgres", "logs", "region")
	require.NoError(t, err)
	assert.Contains(t, from, "jsonb_array_elements_text")
	assert.Contains(t, from, "substr(fan.v, 1, 7) = 'region:'")
	from, err = entityFanoutFrom("clickhouse", "mcp_tool_logs", "region")
	require.NoError(t, err)
	assert.Contains(t, from, "ARRAY JOIN JSONExtract(ifNull(l.entity_ids, ''), 'Array(String)') AS fan")
	assert.Contains(t, from, ") AS mcp_tool_logs")
}

// ids maps rows to their ids.
func ids[T any](rows []T, id func(T) string) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, id(row))
	}
	return out
}

// prefixed names the expected rows of one log kind.
func prefixed(prefix string, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, prefix+name)
	}
	return slices.Clip(out)
}

// TestEntityIDsPostgres pins, on a live Postgres, the GIN index on every log table, the containment
// filter and the entity usage fan-out. Skipped when no Postgres is reachable.
func TestEntityIDsPostgres(t *testing.T) {
	store, db := setupPerfTestDB(t)
	ctx := context.Background()
	conn := acquirePerfTestSQLConn(t, ctx, db)
	require.NoError(t, ensureEntityIDsGINIndexes(ctx, conn))
	for _, target := range entityIDsTables {
		assert.True(t, hfPGIndexValid(t, db, target.table, target.index), "%s is built and valid", target.index)
	}

	now := time.Now().UTC().Truncate(time.Second)
	cost, teamID := 0.25, "t1"
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "pg-both", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TeamID: &teamID, EntityIDsParsed: []string{"team:t1", "region:emea"}},
		{ID: "pg-team", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TeamID: &teamID},
	}))
	result, err := store.SearchLogs(ctx, SearchFilters{EntityIDs: []string{"team:t1", "region:emea"}}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, []string{"pg-both"}, ids(result.Logs, func(l Log) string { return l.ID }))

	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	usage, err := store.GetEntityUsage(ctx, SearchFilters{StartTime: &start, EndTime: &end}, "region", []string{"emea"}, true)
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, "emea", usage[0].ID)
	assert.InDelta(t, 0.25, usage[0].TotalCost, 1e-9)

	usage, err = store.GetEntityUsage(ctx, SearchFilters{StartTime: &start, EndTime: &end}, "team", []string{"t1"}, true)
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.EqualValues(t, 2, usage[0].TotalRequests, "a row written without entity_ids counts through its team column")

	scoped := WithRawLogReads(queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
		sql, args := EntityIDsAnyFilterSQL(db, []string{"region:emea", "region:apac"})
		return db.Where(sql, args...)
	}))
	result, err = store.SearchLogs(scoped, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, []string{"pg-both"}, ids(result.Logs, func(l Log) string { return l.ID }))
}

// TestBuiltinEntityReadsUseTheirColumns finds and ranks rows that carry only a team column, the way
// rows written before entity_ids existed do, whichever of the entity filter, usage or tool counts
// asks.
func TestBuiltinEntityReadsUseTheirColumns(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cost, t1, t2 := 0.5, "t1", "t2"
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 10, TeamID: &t1},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 5, TeamID: &t1, EntityIDsParsed: []string{"team:t1", "region:emea"}},
		{ID: "c", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 1, TeamID: &t2},
		{ID: "d", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", Cost: &cost, TotalTokens: 1},
	}))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, []*MCPToolLog{
		{ID: "m1", Timestamp: now, ToolName: "search", ServerLabel: "s", Status: "success", TeamID: &t1},
	}))
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	filters := SearchFilters{StartTime: &start, EndTime: &end}

	byTeam := filters
	byTeam.EntityIDs = []string{"team:t1"}
	found, err := store.SearchLogs(ctx, byTeam, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a", "b"}, ids(found.Logs, func(l Log) string { return l.ID }))

	usage, err := store.GetEntityUsage(ctx, filters, "team", nil, false)
	require.NoError(t, err)
	requests := map[string]int64{}
	for _, row := range usage {
		requests[row.ID] = row.TotalRequests
	}
	assert.Equal(t, map[string]int64{"t1": 2, "t2": 1}, requests)

	rankings, err := store.GetDimensionRankings(ctx, filters, EntityRankingDimension("team"))
	require.NoError(t, err)
	require.NotEmpty(t, rankings.Rankings)
	assert.Equal(t, "t1", rankings.Rankings[0].ID)
	assert.EqualValues(t, 2, rankings.Rankings[0].TotalRequests)

	tools, err := store.GetMCPToolCountsByEntity(ctx, MCPToolLogSearchFilters{StartTime: &start, EndTime: &end}, "team", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"t1": 1}, tools)
}

// TestEntityIDsAnyFilterSQL pins the row test a scope over whole sets of records uses: any one of the
// records is enough, and no records match no row.
func TestEntityIDsAnyFilterSQL(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.BatchCreateIfNotExists(ctx, []*Log{
		{ID: "a", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:emea"}},
		{ID: "b", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:apac", "squad:s1"}},
		{ID: "c", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success", EntityIDsParsed: []string{"region:latam"}},
		{ID: "d", Timestamp: now, Provider: "openai", Model: "gpt", Status: "success"},
	}))
	for _, tc := range []struct{ keys, want []string }{
		{[]string{"region:emea", "squad:s1"}, []string{"a", "b"}},
		{[]string{"region:e"}, []string{}},
		{nil, []string{}},
	} {
		scoped := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
			sql, args := EntityIDsAnyFilterSQL(db, tc.keys)
			return db.Where(sql, args...)
		})
		found, err := store.SearchLogs(scoped, SearchFilters{}, PaginationOptions{Limit: 10})
		require.NoError(t, err)
		assert.ElementsMatch(t, tc.want, ids(found.Logs, func(l Log) string { return l.ID }), "%v", tc.keys)
	}
}
