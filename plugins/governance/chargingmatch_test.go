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

// TestUsageSyncMatchesGovernanceChargingForStraddlingRequest compares live charging
// against logstore.UsageTotals rebuild for a request that starts before a window reset
// and finishes after it: budgets keep request-start exclusion while rate limits count
// the completed request in the open window on both paths.
func TestUsageSyncMatchesGovernanceChargingForStraddlingRequest(t *testing.T) {
	ctx := context.Background()
	logstore.AllowSQLiteUsageReads = true
	t.Cleanup(func() { logstore.AllowSQLiteUsageReads = false })
	logs, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true,
		Type:    logstore.LogStoreTypeSQLite,
		Config:  &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, NewMockLogger())
	require.NoError(t, err)

	f := newAccountingFixture(t)
	store := f.tracker.store.(*LocalGovernanceStore)

	cutoff := time.Now().UTC().Truncate(time.Millisecond)
	startedAt := cutoff.Add(-30 * time.Second)
	latencyMs := float64(90_000) // completes at cutoff + 60s
	cost := 2.5
	tokens := 500

	_, ok := store.ResetBudgetAt(ctx, "budget1", cutoff)
	require.True(t, ok)
	_, ok = store.ResetRateLimitAt(ctx, "rl1", &cutoff, &cutoff)
	require.True(t, ok)

	update := &UsageUpdate{
		RequestID:        "req-straddle-parity",
		RequestStartedAt: startedAt,
		Success:          true,
		HasUsageData:     true,
		Cost:             cost,
		TokensUsed:       int64(tokens),
	}
	f.tracker.UpdateUsage(ctx, settleLimits(f.store, "sk-bf-acct", schemas.OpenAI, "gpt-4", update))

	require.NoError(t, logs.Create(ctx, &logstore.Log{
		ID:                 "req-straddle-parity",
		Timestamp:          startedAt,
		Status:             "success",
		Latency:            &latencyMs,
		Cost:               &cost,
		TotalTokens:        tokens,
		BudgetIDsParsed:    []string{"budget1"},
		RateLimitIDsParsed: []string{"rl1"},
	}))

	reader, ok := logs.(logstore.UsageCutReader)
	require.True(t, ok)
	totals := logstore.NewUsageTotals(reader, []logstore.UsageCounter{
		{Kind: logstore.UsageBudget, ID: "budget1", Since: cutoff},
		{Kind: logstore.UsageRateLimitTokens, ID: "rl1", Since: cutoff},
		{Kind: logstore.UsageRateLimitRequests, ID: "rl1", Since: cutoff},
	})
	_, err = totals.CatchUp(ctx)
	require.NoError(t, err)

	rebuiltCost, _, ok := totals.Value(logstore.UsageBudget, "budget1")
	require.True(t, ok)
	rebuiltTokens, _, ok := totals.Value(logstore.UsageRateLimitTokens, "rl1")
	require.True(t, ok)
	rebuiltRequests, _, ok := totals.Value(logstore.UsageRateLimitRequests, "rl1")
	require.True(t, ok)

	require.Zero(t, f.cost(), "live budget excludes request started before reset")
	require.Equal(t, f.cost(), rebuiltCost, "rebuilt budget matches live budget")
	require.Equal(t, int64(tokens), f.tokens(), "live token rate limit counts straddling request")
	require.EqualValues(t, f.tokens(), rebuiltTokens, "rebuilt token rate limit matches live")
	require.Equal(t, int64(1), f.requests(), "live request rate limit counts straddling request")
	require.EqualValues(t, f.requests(), rebuiltRequests, "rebuilt request rate limit matches live")
}
