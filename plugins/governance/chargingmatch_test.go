package governance

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/require"
)

// TestUsageSyncMatchesGovernanceChargingForToolsAndRelays drives tool calls and relay calls through the
// real post hooks, writes the log rows the logging plugin would write, and checks that the usage rules
// rebuild what the hooks charged. Inference rows are covered by the enterprise
// TestUsageSyncRebuildsEveryCounterFromTheLogs.
func TestUsageSyncMatchesGovernanceChargingForToolsAndRelays(t *testing.T) {
	ctx := context.Background()
	// The test runs on a SQLite log store, which the usage reads refuse outside tests.
	logstore.AllowSQLiteUsageReads = true
	t.Cleanup(func() { logstore.AllowSQLiteUsageReads = false })
	logs, err := logstore.NewLogStore(ctx, &logstore.Config{Enabled: true, Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, NewMockLogger())
	require.NoError(t, err)
	rowTime := time.Now()

	t.Run("tool calls", func(t *testing.T) {
		rateLimit := buildRateLimitWithUsage("tool-rl", 10000, 0, 1000, 0)
		vk := buildVirtualKeyWithRateLimit("vk-tools", "sk-bf-tools", "Tools", rateLimit)
		store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
		}, nil, nil)
		require.NoError(t, err)
		plugin, err := InitFromStore(ctx, &Config{}, NewMockLogger(), store, nil, nil, nil, store.live)
		require.NoError(t, err)

		for i, failed := range []bool{false, false, true} {
			reqCtx := resolverCtx(store, "sk-bf-tools")
			_, settleErr := resolveLimits(reqCtx, store, "", "")
			require.NoError(t, settleErr)
			var bifrostErr *schemas.BifrostError
			status := "success"
			if failed {
				bifrostErr, status = &schemas.BifrostError{Error: &schemas.ErrorField{Message: "tool failed"}}, "error"
			}
			_, _, err = plugin.PostMCPHook(reqCtx, &schemas.BifrostMCPResponse{
				ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeExecuteTool, ClientName: "client", ToolName: "tool"},
			}, bifrostErr)
			require.NoError(t, err)
			plugin.wg.Wait()

			budgetIDs, _ := reqCtx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs).([]string)
			rateLimitIDs, _ := reqCtx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string)
			require.NoError(t, logs.CreateMCPToolLog(ctx, &logstore.MCPToolLog{
				ID: fmt.Sprintf("tool-%d", i), Timestamp: rowTime, ToolName: "tool", Status: status,
				BudgetIDsParsed: budgetIDs, RateLimitIDsParsed: rateLimitIDs,
			}))
		}
		requireLogsMatchCounter(t, logs, store, "tool-rl", rowTime)
		require.NoError(t, plugin.Cleanup())
	})

	t.Run("gateway cache hits", func(t *testing.T) {
		rateLimit := buildRateLimitWithUsage("cache-rl", 1_000_000, 0, 1000, 0)
		vk := buildVirtualKeyWithRateLimit("vk-cache", "sk-bf-cache", "Cache", rateLimit)
		store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
		}, nil, nil)
		require.NoError(t, err)
		plugin, err := InitFromStore(ctx, &Config{}, NewMockLogger(), store, nil, nil, nil, store.live)
		require.NoError(t, err)

		embedding := schemas.BifrostCacheMetadata{ProviderUsed: schemas.Ptr("openai"), ModelUsed: schemas.Ptr("text-embedding-3-small"), InputTokens: schemas.Ptr(42)}
		miss, direct, semantic := embedding, embedding, embedding
		direct.CacheHit, direct.HitType = true, schemas.Ptr("direct")
		semantic.CacheHit, semantic.HitType = true, schemas.Ptr("semantic")
		for i, cache := range []*schemas.BifrostCacheMetadata{&miss, &direct, &semantic, nil} {
			result := chatUsageWithCache(0, 0)
			result.ChatResponse.ExtraFields.CacheDebug = cache
			settled := settleLimits(store, "sk-bf-cache", schemas.OpenAI, "gpt-4o", &UsageUpdate{})
			plugin.postHookWorker(result, nil, schemas.OpenAI, "gpt-4o", schemas.ChatCompletionRequest, fmt.Sprintf("req-cache-%d", i), "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)
			require.Eventually(t, func() bool {
				return store.LoadRateLimit(ctx, "cache-rl").RequestCurrentUsage == int64(i+1)
			}, time.Second, 10*time.Millisecond)
			require.NoError(t, logs.Create(ctx, &logstore.Log{
				ID: fmt.Sprintf("cache-%d", i), Timestamp: rowTime, Object: "chat.completion", Provider: "openai", Model: "gpt-4o", Status: "success",
				TotalTokens: 10200, CacheDebugParsed: cache, RateLimitIDsParsed: limitIDs(settled.RateLimits),
			}))
		}
		requireLogsMatchCounter(t, logs, store, "cache-rl", rowTime)
		require.Equal(t, int64(2*10200), store.LoadRateLimit(ctx, "cache-rl").TokenCurrentUsage, "only the miss and the row with no cache metadata are charged tokens")
		require.NoError(t, plugin.Cleanup())
	})

	t.Run("relay replies", func(t *testing.T) {
		plugin, store := newPluginForEndpoints(t, "tavily")
		for i, statusCode := range []int{200, 200, 500} {
			reqCtx := a2aVKCtx(pteTestVKValue)
			reqCtx.SetValue(schemas.BifrostContextKeyRequestID, fmt.Sprintf("req-relay-%d", i))
			_, short, err := plugin.PreRelayHook(reqCtx, endpointReq("tavily"))
			require.NoError(t, err)
			require.Nil(t, short)
			_, _, err = plugin.PostRelayHook(reqCtx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: statusCode}, nil)
			require.NoError(t, err)
			plugin.wg.Wait()

			budgetIDs, _ := reqCtx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs).([]string)
			rateLimitIDs, _ := reqCtx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string)
			status := "success"
			if statusCode >= 400 {
				status = "error"
			}
			inserted, err := logs.BatchCreateRelayLogsIfNotExists(ctx, []*logstore.RelayLog{{
				ID: fmt.Sprintf("relay-%d", i), Timestamp: rowTime, RelayName: "tavily", Kind: "call", Status: status, StatusCode: statusCode,
				BudgetIDsParsed: budgetIDs, RateLimitIDsParsed: rateLimitIDs,
			}})
			require.NoError(t, err)
			require.Len(t, inserted, 1)
		}
		requireLogsMatchCounter(t, logs, store, "pte-rl", rowTime)
	})
}

// requireLogsMatchCounter checks that what the usage rules total for a rate limit from the log rows equals
// what the hooks charged it. The logs hold only this subtest's rows for the counter, since each uses its own limit.
func requireLogsMatchCounter(t *testing.T, logs logstore.LogStore, store *LocalGovernanceStore, id string, rowTime time.Time) {
	t.Helper()
	tokens, requests := totalRateLimitFromLogs(t, logs, id, rowTime.Add(-time.Hour))
	charged := store.LoadRateLimit(context.Background(), id)
	require.NotNil(t, charged)
	require.Positive(t, charged.RequestCurrentUsage, "the hooks charged requests to compare")
	require.Equal(t, charged.RequestCurrentUsage, requests, "requests: the logs say what the hooks charged")
	require.Equal(t, charged.TokenCurrentUsage, tokens, "tokens: the logs say what the hooks charged")
}

// totalRateLimitFromLogs reads every row of the usage tables through the cursor reader and adds up the tokens
// and requests the usage rules give a rate limit, for rows not older than since.
func totalRateLimitFromLogs(t *testing.T, logs logstore.LogStore, id string, since time.Time) (tokens, requests int64) {
	t.Helper()
	ctx := context.Background()
	reader, ok := logs.(logstore.UsageCutReader)
	require.True(t, ok, "the log store follows the usage logs by insert order")
	cut, err := reader.GetUsageCut(ctx)
	require.NoError(t, err)
	require.NoError(t, reader.WaitUsageCut(ctx, cut))
	for _, table := range logstore.UsageTables() {
		for after := int64(0); after < cut.Seq[table]; {
			var rows []logstore.UsageRow
			rows, after, err = reader.ReadUsageRows(ctx, table, after, cut.Seq[table], since)
			require.NoError(t, err)
			for _, row := range rows {
				if row.Timestamp.Before(since) {
					continue
				}
				for _, rateLimitID := range row.RateLimitIDs {
					if rateLimitID == id {
						tokens += row.Tokens
						requests += row.Requests
					}
				}
			}
		}
	}
	return tokens, requests
}
