package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/framework/warp"
	loggingplugin "github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// TestShouldUseFilterDataCacheAllowsUnscopedEmptyQuery verifies unscoped
// requests can still share the no-query filterdata cache.
func TestShouldUseFilterDataCacheAllowsUnscopedEmptyQuery(t *testing.T) {
	if !shouldUseFilterDataCache(context.Background(), "") {
		t.Fatal("expected unscoped empty-query request to use filterdata cache")
	}
	if !shouldUseFilterDataCache(context.Background(), "   ") {
		t.Fatal("expected whitespace-only query to use filterdata cache")
	}
}

// TestParseComplexityFilters verifies complexity-specific query filters are
// parsed independently from generic log filters.
// mcpScopeOptionsLogManager serves one fixed option per MCP scope dimension and none for the others.
type mcpScopeOptionsLogManager struct {
	loggingplugin.LogManager
}

func (mcpScopeOptionsLogManager) GetAvailableToolNames(context.Context, int, string) ([]string, error) {
	return nil, nil
}
func (mcpScopeOptionsLogManager) GetAvailableServerLabels(context.Context, int, string) ([]string, error) {
	return nil, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPApps(context.Context, int, string) ([]string, error) {
	return nil, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPUserAgents(context.Context, int, string) ([]string, error) {
	return nil, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPVirtualKeys(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPUsers(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return []loggingplugin.KeyPair{{ID: "user-1", Name: "Ada"}}, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPTeams(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return []loggingplugin.KeyPair{{ID: "team-1", Name: "Platform"}}, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPCustomers(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return []loggingplugin.KeyPair{{ID: "customer-1", Name: "Acme"}}, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPBusinessUnits(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return []loggingplugin.KeyPair{{ID: "bu-1", Name: "Advisory"}}, nil
}
func (mcpScopeOptionsLogManager) GetAvailableMCPProjects(context.Context, int, string) ([]loggingplugin.KeyPair, error) {
	return []loggingplugin.KeyPair{{ID: "project-1", Name: "Apollo"}}, nil
}

// TestGetMCPLogsFilterDataServesScopeDimensions pins the user, team, customer, business unit and project
// options on /api/mcp-logs/filterdata, each as {id, name} pairs like /api/logs/filterdata, and that
// a narrowed request carries only the dimensions it named.
func TestGetMCPLogsFilterDataServesScopeDimensions(t *testing.T) {
	SetLogger(&mockLogger{})
	fetch := func(t *testing.T, dimensions string) map[string][]loggingplugin.KeyPair {
		t.Helper()
		h := &LoggingHandler{logManager: mcpScopeOptionsLogManager{}, config: loggingTestConfig(t)}
		var req fasthttp.Request
		// A search query bypasses the filter-data cache, which a bare handler lacks.
		req.SetRequestURI("/api/mcp-logs/filterdata?dimensions=" + dimensions + "&q=a")
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
		h.getMCPLogsFilterData(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var body map[string][]loggingplugin.KeyPair
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body), string(ctx.Response.Body()))
		return body
	}

	require.Equal(t, map[string][]loggingplugin.KeyPair{
		"users":          {{ID: "user-1", Name: "Ada"}},
		"teams":          {{ID: "team-1", Name: "Platform"}},
		"customers":      {{ID: "customer-1", Name: "Acme"}},
		"business_units": {{ID: "bu-1", Name: "Advisory"}},
		"projects":       {{ID: "project-1", Name: "Apollo"}},
	}, fetch(t, "users,teams,customers,business_units,projects"))
	require.Equal(t, map[string][]loggingplugin.KeyPair{"teams": {{ID: "team-1", Name: "Platform"}}}, fetch(t, "teams"))
}

// TestGetMCPLatencyHistogramServesPercentiles pins GET /api/mcp-logs/histogram/latency: it reads the MCP
// filters and the window's bucket size, as /api/mcp-logs/histogram does, and returns the store's buckets
// in the /api/logs/histogram/latency shape.
func TestGetMCPLatencyHistogramServesPercentiles(t *testing.T) {
	SetLogger(&mockLogger{})
	mgr := &dashboardLogManager{}
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	var req fasthttp.Request
	req.SetRequestURI("/api/mcp-logs/histogram/latency?tool_names=calculator&period=24h")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.getMCPLatencyHistogram(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, []string{"calculator"}, mgr.lastMCPFilters.ToolNames)
	require.NotNil(t, mgr.lastMCPFilters.StartTime)
	require.Equal(t, calculateBucketSize(mgr.lastMCPFilters.StartTime, mgr.lastMCPFilters.EndTime), mgr.mcpLatencyBucketSize)
	var body logstore.LatencyHistogramResult
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	require.Len(t, body.Buckets, 1)
	require.EqualValues(t, 3, body.Buckets[0].TotalRequests)
	require.InDelta(t, 29, body.Buckets[0].P95Latency, 1e-9)
}

// routersMadeFromRules returns a config whose live store holds model routers as the upgrade from
// routing rules leaves them: eu-azure kept its rule's id, tier-simple took three tier rules, the
// promo rule was split into promo and promo-2, billing-rule was made from the rule billing whose id
// a router already had, and support and billing were never rules.
func routersMadeFromRules(t *testing.T) *lib.Config {
	t.Helper()
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	made := func(rules ...string) *tables.ModelRouterMeta { return &tables.ModelRouterMeta{RoutingRuleIDs: rules} }
	for _, router := range []configstore.ModelRouter{
		{ID: "eu-azure", Name: "EU to Azure", Meta: made("eu-azure")},
		{ID: "tier-simple", Name: "Simple tier", Meta: made("tier-simple", "tier-medium", "tier-complex")},
		{ID: "promo", Name: "Promo", Meta: made("promo")},
		{ID: "promo-2", Name: "Promo (2)", Meta: made("promo")},
		{ID: "billing-rule", Name: "Billing rule", Meta: made("billing")},
		{ID: "support", Name: "Support desk"},
		{ID: "billing", Name: "Billing"},
	} {
		router.Mode = tables.ModelRouterModeConditional
		require.NoError(t, config.ConfigStore.CreateModelRouter(ctx, &router))
		_, ok, err := config.LiveStore.Collections.ModelRouters.Load(ctx, router.ID)
		require.NoError(t, err)
		require.True(t, ok)
	}
	return config
}

// serveLogs runs one logging handler route and returns the response, which must be a 200.
func serveLogs(t *testing.T, uri string, serve func(*fasthttp.RequestCtx), userValues ...string) *fasthttp.RequestCtx {
	t.Helper()
	var req fasthttp.Request
	req.SetRequestURI(uri)
	rc := &fasthttp.RequestCtx{}
	rc.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	for i := 0; i+1 < len(userValues); i += 2 {
		rc.SetUserValue(userValues[i], userValues[i+1])
	}
	serve(rc)
	require.Equal(t, fasthttp.StatusOK, rc.Response.StatusCode(), string(rc.Response.Body()))
	return rc
}

// routerRankingStore uses the real ranking reader for both the API and Warp.
// Rules carry no router ID, just as they did before migration.
func routerRankingStore(t *testing.T) (logstore.LogStore, *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	store, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: t.TempDir() + "/logs.db"},
	}, &mockLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	return store, store.(interface {
		ScopedDB(context.Context) *gorm.DB
	}).ScopedDB(ctx)
}

func mixedRouterRankings(t *testing.T) logstore.LogStore {
	t.Helper()
	store, db := routerRankingStore(t)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	seed := func(id, name string, legacy bool, count int, cost float64, at time.Time) {
		var rule, router any
		if legacy {
			rule = id
		} else {
			router = id
		}
		for i := range count {
			require.NoError(t, db.Exec(`INSERT INTO logs (id,timestamp,created_at,object_type,provider,model,status,routing_rule_id,routing_rule_name,model_router_id,model_router_name,total_tokens,cost)
   VALUES (?, ?, ?, 'chat_completion', 'openai', 'm', 'success', ?, ?, ?, ?, 10, ?)`,
				fmt.Sprintf("%s-%d-%d", id, at.Unix(), i), at, at, rule, name, router, name, cost).Error)
		}
	}
	before, now := start.Add(-time.Minute), start.Add(time.Minute)
	seed("tier-medium", "Medium tier", true, 50, 0, before)
	seed("tier-simple", "Simple tier", true, 5, 0.2, before)
	seed("support", "Support (old name)", false, 40, 0, before)
	seed("tier-medium", "Medium tier", true, 30, 0.1, now)
	seed("tier-simple", "Simple tier", false, 25, 0.08, now)
	seed("support", "Support (old name)", false, 50, 0.1, now)
	seed("old-promo", "Old promo", true, 4, 0, now)
	return store
}

// TestRouterFiltersReadLogsFromBeforeRouters pins how a router filter and the router ranking read
// logs written before model routers replaced routing rules, which name a rule and no router. A
// rule's rows go with the router that has the rule's id, else the first router made from it. A
// router asks for those rules too, its own id among them, so the filter finds a rule's rows the
// logs show under the router; a rule asked for by an old link asks for its router; an id no router takes is matched as a rule too;
// and a rule's ranking row adds to its router, under the router's current name, with a trend over
// the router's summed totals.
func TestRouterFiltersReadLogsFromBeforeRouters(t *testing.T) {
	SetLogger(&mockLogger{})
	mgr := &dashboardLogManager{rankingStore: mixedRouterRankings(t)}
	h := &LoggingHandler{logManager: mgr, config: routersMadeFromRules(t)}

	for _, tc := range []struct {
		query          string
		routers, rules []string
	}{
		{"model_router_ids=eu-azure", []string{"eu-azure"}, []string{"eu-azure"}},
		{"model_router_ids=tier-simple", []string{"tier-simple"}, []string{"tier-simple", "tier-medium", "tier-complex"}},
		// An old link's rule id is read as a router id.
		{"routing_rule_ids=tier-medium", []string{"tier-medium", "tier-simple"}, []string{"tier-simple", "tier-medium", "tier-complex"}},
		// A link naming a merged rule as a router.
		{"model_router_ids=tier-medium", []string{"tier-medium", "tier-simple"}, []string{"tier-simple", "tier-medium", "tier-complex"}},
		{"model_router_ids=promo", []string{"promo"}, []string{"promo"}},
		{"model_router_ids=promo-2", []string{"promo-2"}, []string{"promo-2"}},
		{"model_router_ids=billing", []string{"billing"}, []string{"billing"}},
		{"model_router_ids=billing-rule", []string{"billing-rule"}, []string{"billing-rule"}},
		// A router no rule became still finds a rule's rows logged under its id, which the logs
		// and the ranking show under it.
		{"model_router_ids=support", []string{"support"}, []string{"support"}},
		// A rule deleted before the upgrade, or a router deleted since.
		{"model_router_ids=old-promo", []string{"old-promo"}, []string{"old-promo"}},
		{"routing_rule_ids=old-promo", []string{"old-promo"}, []string{"old-promo"}},
	} {
		serveLogs(t, "/api/logs?"+tc.query, h.getLogs)
		require.ElementsMatch(t, tc.routers, mgr.lastLLMFilters.ModelRouterIDs, tc.query)
		require.ElementsMatch(t, tc.rules, mgr.lastLLMFilters.RoutingRuleIDs, tc.query)
	}

	const rankingURL = "/api/logs/rankings?dimension=model_router&start_time=2026-12-01T00:00:00Z&end_time=2026-12-01T01:00:00Z"
	rc := serveLogs(t, rankingURL, h.getDimensionRankings)
	var ranked logstore.DimensionRankingResult
	require.NoError(t, json.Unmarshal(rc.Response.Body(), &ranked))
	counts, names := map[string]int64{}, map[string]string{}
	for _, row := range ranked.Rankings {
		counts[row.ID], names[row.ID] = row.TotalRequests, row.Name
	}
	require.Equal(t, map[string]int64{"tier-simple": 55, "support": 50, "old-promo": 4}, counts, "the merged rule's rows add to its router")
	require.Equal(t, "tier-simple", ranked.Rankings[0].ID, "ranked by requests after merging")
	merged := ranked.Rankings[0].Trend
	require.True(t, merged.HasPreviousPeriod)
	require.Zero(t, merged.RequestsTrend, "the merged row's trend is over its summed totals: 55 before, 55 now")
	require.NotNil(t, merged.TokensTrend)
	require.Zero(t, *merged.TokensTrend, "550 tokens before, 550 now")
	require.NotNil(t, merged.CostTrend)
	require.InDelta(t, 400.0, *merged.CostTrend, 1e-9, "the rule was free before: 1 before, 5 now")
	require.Equal(t, 25.0, ranked.Rankings[1].Trend.RequestsTrend, "a standalone router compares its own totals")
	require.Equal(t, map[string]string{"tier-simple": "Simple tier", "support": "Support desk", "old-promo": "Old promo"}, names,
		"routers under their current names; one no router takes keeps its logged name")

	rc = serveLogs(t, rankingURL+"&limit=1", h.getDimensionRankings)
	ranked = logstore.DimensionRankingResult{}
	require.NoError(t, json.Unmarshal(rc.Response.Body(), &ranked))
	require.Len(t, ranked.Rankings, 1)
	require.Equal(t, "tier-simple", ranked.Rankings[0].ID, "a limit applies once a rule's rows are added to its router")
	require.EqualValues(t, 55, ranked.Rankings[0].TotalRequests)
	require.NotNil(t, mgr.lastRankingFilters.RankingLimit)
	require.Zero(t, *mgr.lastRankingFilters.RankingLimit, "the store ranks every router and rule")
}

// TestRouterFilterOfBlankIDsMatchesNoRow pins that a router filter of blank ids only, as a request
// body can send it, is kept as sent, so it matches no row instead of reading every log, and that a
// blank id beside a router's id is dropped.
func TestRouterFilterOfBlankIDsMatchesNoRow(t *testing.T) {
	SetLogger(&mockLogger{})
	live := routersMadeFromRules(t).LiveStore
	blank := WithRouterRules(live, &logstore.SearchFilters{ModelRouterIDs: []string{""}, RoutingRuleIDs: []string{" "}})
	require.Equal(t, []string{""}, blank.ModelRouterIDs)
	require.Equal(t, []string{" "}, blank.RoutingRuleIDs)

	mixed := WithRouterRules(live, &logstore.SearchFilters{RoutingRuleIDs: []string{" ", "eu-azure"}})
	require.Equal(t, []string{"eu-azure"}, mixed.ModelRouterIDs)
	require.Equal(t, []string{"eu-azure"}, mixed.RoutingRuleIDs)
}

// TestWarpReadsModelRoutersAsTheLogsAPIDoes pins that Warp's log reader resolves a router filter,
// shows a row from before model routers under its router, and lists and ranks routers the way the
// logs API does, without changing the filters Warp holds and links from.
func TestWarpReadsModelRoutersAsTheLogsAPIDoes(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	rule, name := "tier-medium", "Medium tier"
	old := logstore.Log{ID: "req-1002", RoutingRuleID: &rule, RoutingRuleName: &name}
	mgr := &dashboardLogManager{
		searchLogs:   []logstore.Log{old},
		modelRouters: []loggingplugin.KeyPair{{ID: "tier-medium", Name: "Medium tier"}, {ID: "old-promo", Name: "Old promo"}},
		rankingStore: mixedRouterRankings(t),
	}
	reader := NewWarpLogReader(mgr, routersMadeFromRules(t).LiveStore)
	filters := &logstore.SearchFilters{ModelRouterIDs: []string{"tier-simple"}}

	_, err := reader.GetStats(ctx, filters)
	require.NoError(t, err)
	require.Equal(t, []string{"tier-simple"}, mgr.lastLLMFilters.ModelRouterIDs)
	require.ElementsMatch(t, []string{"tier-simple", "tier-medium", "tier-complex"}, mgr.lastLLMFilters.RoutingRuleIDs, "a router asks for its rules' rows")
	require.Nil(t, filters.RoutingRuleIDs, "the filters Warp holds are left as they were")

	page, err := reader.Search(ctx, filters, &logstore.PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Logs, 1)
	require.Equal(t, [2]string{"tier-simple", "Medium tier"}, [2]string{*page.Logs[0].ModelRouterID, *page.Logs[0].ModelRouterName}, "an old row under its router, with its logged name")

	routers, err := reader.GetAvailableModelRouters(ctx, 10, "")
	require.NoError(t, err)
	require.Equal(t, []warp.KeyPair{{ID: "tier-simple", Name: "Simple tier"}, {ID: "old-promo", Name: "Old promo (deleted)"}}, routers)

	one := 1
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	ranked, err := reader.GetDimensionRankings(ctx, &logstore.SearchFilters{RankingLimit: &one, StartTime: &start, EndTime: &end}, logstore.RankingDimensionModelRouter)
	require.NoError(t, err)
	require.Len(t, ranked.Rankings, 1)
	require.Equal(t, "tier-simple", ranked.Rankings[0].ID)
	require.EqualValues(t, 55, ranked.Rankings[0].TotalRequests, "a rule's rows are added to its router before the limit")
}

// TestLogRowsFromBeforeRoutersReadAsTheirRouter pins how the log list, a session and one log show a
// row written before model routers replaced routing rules: under the router its rule's rows belong
// to, and a rule no router takes under its own id, each with the name logged with the request, as
// every name a log row shows is. Rows a router took keep the router and name they were logged with.
func TestLogRowsFromBeforeRoutersReadAsTheirRouter(t *testing.T) {
	SetLogger(&mockLogger{})
	// A row from before model routers, as stored: its rule and no router.
	ruleRow := func(id, rule, name string) logstore.Log {
		return logstore.Log{ID: id, RoutingRuleID: &rule, RoutingRuleName: &name}
	}
	routerRow := func(id, router, name string) logstore.Log {
		return logstore.Log{ID: id, ModelRouterID: &router, ModelRouterName: &name}
	}
	both, bothRule := routerRow("req-1003", "support", "Support (old name)"), "eu-azure"
	both.RoutingRuleID = &bothRule
	rows := []logstore.Log{
		ruleRow("req-1001", "eu-azure", "EU (old name)"),
		ruleRow("req-1002", "tier-medium", "Medium tier"),
		ruleRow("req-1004", "old-promo", "Old promo"),
		both,
		routerRow("req-2001", "tier-simple", "Simple (old name)"),
	}
	want := map[string][2]string{
		"req-1001": {"eu-azure", "EU (old name)"},
		"req-1002": {"tier-simple", "Medium tier"},
		"req-1004": {"old-promo", "Old promo"},
		"req-1003": {"support", "Support (old name)"},
		"req-2001": {"tier-simple", "Simple (old name)"},
	}
	config := routersMadeFromRules(t)
	type row struct {
		ID              string `json:"id"`
		ModelRouterID   string `json:"model_router_id"`
		ModelRouterName string `json:"model_router_name"`
	}
	read := func(body []byte) map[string][2]string {
		var page struct{ Logs []row }
		require.NoError(t, json.Unmarshal(body, &page))
		got := map[string][2]string{}
		for _, r := range page.Logs {
			got[r.ID] = [2]string{r.ModelRouterID, r.ModelRouterName}
		}
		return got
	}

	for _, route := range []struct {
		uri   string
		serve func(*LoggingHandler) func(*fasthttp.RequestCtx)
		vals  []string
	}{
		{"/api/logs", func(h *LoggingHandler) func(*fasthttp.RequestCtx) { return h.getLogs }, nil},
		{"/api/logs/sessions/s-1", func(h *LoggingHandler) func(*fasthttp.RequestCtx) { return h.getLogSessionByID }, []string{"session_id", "s-1"}},
	} {
		mgr := &dashboardLogManager{searchLogs: slices.Clone(rows)}
		h := &LoggingHandler{logManager: mgr, redactedKeysResolver: noRedactedKeys{}, config: config}
		rc := serveLogs(t, route.uri, route.serve(h), route.vals...)
		require.Equal(t, want, read(rc.Response.Body()), route.uri)
		require.Equal(t, "Medium tier", *mgr.searchLogs[1].RoutingRuleName, "the rule as logged is left as it was")
	}

	merged := ruleRow("req-1002", "tier-medium", "Medium tier")
	h := &LoggingHandler{logManager: &dashboardLogManager{logs: map[string]*logstore.Log{"req-1002": &merged}}, redactedKeysResolver: noRedactedKeys{}, config: config}
	var one row
	require.NoError(t, json.Unmarshal(serveLogs(t, "/api/logs/req-1002", h.getLogByID, "id", "req-1002").Response.Body(), &one))
	require.Equal(t, [2]string{"tier-simple", "Medium tier"}, [2]string{one.ModelRouterID, one.ModelRouterName}, "one log reads the same")
}

// storedLogManager reads logs and MCP logs from a log store, as the logging plugin's manager does.
type storedLogManager struct {
	dashboardLogManager
	store logstore.LogStore
}

// GetLog implements LogManager.
func (m *storedLogManager) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	return m.store.FindByID(ctx, id)
}

// GetMCPToolLog implements LogManager.
func (m *storedLogManager) GetMCPToolLog(ctx context.Context, id string) (*logstore.MCPToolLog, error) {
	return m.store.FindMCPToolLog(ctx, id)
}

// SearchMCPToolLogs implements LogManager.
func (m *storedLogManager) SearchMCPToolLogs(ctx context.Context, filters *logstore.MCPToolLogSearchFilters, pagination *logstore.PaginationOptions) (*logstore.MCPToolLogSearchResult, error) {
	return m.store.SearchMCPToolLogs(ctx, *filters, *pagination)
}

// TestLogAnswersNameTheLimitsARowWasChargedTo checks every answer of the four kinds of logs: a row names the windows of
// its limits that cap cost as budget_ids and the limits that cap tokens or requests as rate_limit_ids, once each however
// many consumers it counted for, keeps the IDs it stored from before limits had windows, and leaves out a limit that is
// gone. The stored row stays as it was, since usage is rebuilt from it.
func TestLogAnswersNameTheLimitsARowWasChargedTo(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	store, err := logstore.NewLogStore(ctx, &logstore.Config{Enabled: true, Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")}}, &mockLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	config.LogsStore = store

	now := time.Now().UTC()
	db := config.ConfigStore.DB()
	for _, id := range []string{"both", "cost", "rate"} {
		require.NoError(t, db.Create(&tables.TableLimit{ID: id, Scope: tables.LimitScopeTeam, ScopeID: new(id), CreatedAt: now, UpdatedAt: now}).Error)
	}
	require.NoError(t, db.Create([]tables.TableLimitWindow{
		{ID: "w-month", LimitID: "both", ResetPeriod: "1M", MaxCost: new(5.0), MaxTokens: new(int64(7)), CreatedAt: now},
		{ID: "w-day", LimitID: "both", ResetPeriod: "1d", MaxCost: new(1.0), CreatedAt: now},
		{ID: "w-cost", LimitID: "cost", ResetPeriod: "1M", MaxCost: new(5.0), CreatedAt: now},
		{ID: "w-rate", LimitID: "rate", ResetPeriod: "1h", MaxRequests: new(int64(7)), CreatedAt: now},
	}).Error)
	err = config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimit, ID: "both"}, {Kind: livestore.KindLimit, ID: "cost"}, {Kind: livestore.KindLimit, ID: "rate"}})
	require.NoError(t, err)

	refs := schemas.LimitRefs{{ID: "both"}, {ID: "both", ConsumerType: "seat", ConsumerID: "alice"}, {ID: "cost"}, {ID: "gone"}, {ID: "rate"}}
	old := schemas.LimitRefs{{ID: "cost"}}
	type named struct {
		ID           string   `json:"id"`
		BudgetIDs    []string `json:"budget_ids"`
		RateLimitIDs []string `json:"rate_limit_ids"`
		Events       []named  `json:"events"`
	}
	want := map[string]named{
		"new":    {BudgetIDs: []string{"w-day", "w-month", "w-cost"}, RateLimitIDs: []string{"both", "rate"}},
		"old":    {BudgetIDs: []string{"b-1"}, RateLimitIDs: []string{"r-1"}},
		"mixed":  {BudgetIDs: []string{"b-1", "w-cost"}, RateLimitIDs: []string{"r-1"}},
		"nobody": {},
	}
	rows := map[string]struct {
		refs              schemas.LimitRefs
		budgets, rateLims []string
	}{"new": {refs: refs}, "old": {nil, []string{"b-1"}, []string{"r-1"}}, "mixed": {old, []string{"b-1"}, []string{"r-1"}}, "nobody": {}}
	var mcp []*logstore.MCPToolLog
	var relays []*logstore.RelayLog
	var llm []*logstore.Log
	for id, row := range rows {
		llm = append(llm, &logstore.Log{ID: id, Timestamp: now, CreatedAt: now, Status: "success", Object: "chat.completion", LimitRefs: row.refs, BudgetIDsParsed: row.budgets, RateLimitIDsParsed: row.rateLims})
		mcp = append(mcp, &logstore.MCPToolLog{ID: id, Timestamp: now, CreatedAt: now, Status: "success", ToolName: "search", LimitRefs: row.refs, BudgetIDsParsed: row.budgets, RateLimitIDsParsed: row.rateLims})
		relays = append(relays, &logstore.RelayLog{ID: id, RequestID: id, Timestamp: now, RelayName: "docs", Status: logstore.RelayLogStatusSuccess, LimitRefs: row.refs, BudgetIDsParsed: row.budgets, RateLimitIDsParsed: row.rateLims})
		for _, kind := range []string{"request", "event"} {
			entry := &logstore.AgentLog{ID: id, Timestamp: now, CreatedAt: now, RecordKind: kind, Operation: "message/send", Status: "success", AgentName: "helper", RequestID: id, LimitRefs: row.refs, BudgetIDsParsed: row.budgets, RateLimitIDsParsed: row.rateLims}
			if kind == "event" {
				entry.ID += "-event"
			}
			_, err := store.BatchCreateAgentLogsIfNotExists(ctx, []*logstore.AgentLog{entry})
			require.NoError(t, err)
		}
	}
	require.NoError(t, store.BatchCreateIfNotExists(ctx, llm))
	require.NoError(t, store.BatchCreateMCPToolLogsIfNotExists(ctx, mcp))
	_, err = store.BatchCreateRelayLogsIfNotExists(ctx, relays)
	require.NoError(t, err)

	logs := &LoggingHandler{logManager: &storedLogManager{store: store}, redactedKeysResolver: noRedactedKeys{}, config: config}
	relay := &RelaysHandler{config: config}
	agents := &AgentGatewayHandler{config: config}
	check := func(route string, got named) {
		t.Helper()
		w := want[strings.TrimSuffix(got.ID, "-event")]
		require.Equal(t, w.BudgetIDs, got.BudgetIDs, "%s %s", route, got.ID)
		require.Equal(t, w.RateLimitIDs, got.RateLimitIDs, "%s %s", route, got.ID)
	}
	for route, serve := range map[string]fasthttp.RequestHandler{
		"/api/mcp-logs": logs.getMCPLogs, "/api/relay-logs": relay.searchLogs, "/api/agents/history?record_kinds=request": agents.listHistory,
		"/api/agents/history?hydrate=true&record_kinds=request": agents.listHistory,
	} {
		var page struct{ Logs []named }
		require.NoError(t, json.Unmarshal(serveLogs(t, route, serve).Response.Body(), &page))
		require.GreaterOrEqual(t, len(page.Logs), len(want), route)
		for _, got := range page.Logs {
			check(route, got)
			require.Equal(t, strings.Contains(route, "hydrate"), len(got.Events) == 1, route)
			for _, event := range got.Events {
				check(route, event)
			}
		}
	}
	for id := range want {
		for route, serve := range map[string]fasthttp.RequestHandler{
			"/api/logs/": logs.getLogByID, "/api/mcp-logs/": logs.getMCPLogByID, "/api/relay-logs/": relay.getLog, "/api/agents/history/": agents.getHistoryEntry, "/api/agents/history/x?hydrate=true": agents.getHistoryEntry,
		} {
			var got named
			require.NoError(t, json.Unmarshal(serveLogs(t, route, serve, "id", id).Response.Body(), &got))
			require.Equal(t, id, got.ID, route)
			check(route, got)
		}
		stored, err := store.FindByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, rows[id].budgets, stored.BudgetIDsParsed, "the row is not written back")
		require.Equal(t, rows[id].refs, stored.LimitRefs)
	}
}

func TestParseComplexityFilters(t *testing.T) {
	t.Run("parses tier and mechanism", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("complexity_tiers", "SIMPLE,COMPLEX")
		ctx.QueryArgs().Set("complexity_mechanisms", "semantic,lexical")
		ctx.QueryArgs().Set("model_router_ids", "billing,support")
		filters := &logstore.SearchFilters{}

		parseComplexityFilters(ctx, filters)

		if got, want := filters.ModelRouterIDs, []string{"billing", "support"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("model router ids = %#v, want %#v", got, want)
		}

		if got, want := filters.ComplexityTiers, []string{"SIMPLE", "COMPLEX"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("complexity tiers = %#v, want %#v", got, want)
		}
		if got, want := filters.ComplexityMechanisms, []string{"semantic", "lexical"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("complexity mechanisms = %#v, want %#v", got, want)
		}
	})

	t.Run("leaves filters unchanged when parameters are absent", func(t *testing.T) {
		filters := &logstore.SearchFilters{
			ComplexityTiers:      []string{"MEDIUM"},
			ComplexityMechanisms: []string{"skipped"},
		}

		parseComplexityFilters(&fasthttp.RequestCtx{}, filters)

		if got, want := filters.ComplexityTiers, []string{"MEDIUM"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("complexity tiers = %#v, want %#v", got, want)
		}
		if got, want := filters.ComplexityMechanisms, []string{"skipped"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("complexity mechanisms = %#v, want %#v", got, want)
		}
	})
}

// TestParseToolCallNamesFilter verifies the tool_call_names query param is
// parsed as a comma-separated list and left alone when absent.
func TestParseToolCallNamesFilter(t *testing.T) {
	t.Run("parses comma-separated names", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("tool_call_names", "get_weather,search")
		filters := &logstore.SearchFilters{}

		parseToolCallNamesFilter(ctx, filters)

		if got, want := filters.ToolCallNames, []string{"get_weather", "search"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("tool call names = %#v, want %#v", got, want)
		}
	})

	t.Run("leaves filters unchanged when parameter is absent", func(t *testing.T) {
		filters := &logstore.SearchFilters{ToolCallNames: []string{"search"}}

		parseToolCallNamesFilter(&fasthttp.RequestCtx{}, filters)

		if got, want := filters.ToolCallNames, []string{"search"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("tool call names = %#v, want %#v", got, want)
		}
	})

	t.Run("histogram filters honour it", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("tool_call_names", "search")
		filters := parseHistogramFilters(ctx)
		if got, want := filters.ToolCallNames, []string{"search"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("histogram tool call names = %#v, want %#v", got, want)
		}
	})
}

// TestParseMetadataFilters verifies metadata_<key> params carry one or several values per key.
func TestParseMetadataFilters(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  map[string][]string
	}{
		{"plain value is one literal", `metadata_env=prod&metadata_note=a,b`, map[string][]string{"env": {"prod"}, "note": {"a,b"}}},
		{"json array is several values", `metadata_env=%5B%22prod%22%2C%22staging%22%5D`, map[string][]string{"env": {"prod", "staging"}}},
		{"repeated params accumulate without duplicates", `metadata_env=prod&metadata_env=staging&metadata_env=prod`, map[string][]string{"env": {"prod", "staging"}}},
		{"bracketed text that is not a json array stays literal", `metadata_env=%5Bbeta`, map[string][]string{"env": {"[beta"}}},
		{"empty values are dropped", `metadata_env=&metadata_tier=%5B%5D`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/api/logs?" + tc.query)
			filters := &logstore.SearchFilters{}
			parseMetadataFilters(ctx, filters)
			if !reflect.DeepEqual(map[string][]string(filters.MetadataFilters), tc.want) {
				t.Fatalf("metadata filters = %#v, want %#v", filters.MetadataFilters, tc.want)
			}
		})
	}
	t.Run("values beyond the per-key cap are dropped", func(t *testing.T) {
		values := make([]string, 0, logstore.MaxMetadataFilterValuesPerKey+50)
		for i := 0; i < logstore.MaxMetadataFilterValuesPerKey+50; i++ {
			values = append(values, fmt.Sprintf("v%d", i))
		}
		raw, _ := json.Marshal(values)
		encoded := string(raw)
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("metadata_env", encoded)
		ctx.QueryArgs().Add("metadata_env", "extra")
		filters := &logstore.SearchFilters{}
		parseMetadataFilters(ctx, filters)
		if got := filters.MetadataFilters["env"]; !reflect.DeepEqual(got, values[:logstore.MaxMetadataFilterValuesPerKey]) {
			t.Fatalf("env values = %d (first %v), want the first %d", len(got), got[:1], logstore.MaxMetadataFilterValuesPerKey)
		}
	})
	t.Run("histogram filters honour it", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(`/api/logs/histogram?metadata_env=%5B%22prod%22%2C%22staging%22%5D`)
		filters := parseHistogramFilters(ctx)
		if got, want := map[string][]string(filters.MetadataFilters), map[string][]string{"env": {"prod", "staging"}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("histogram metadata filters = %#v, want %#v", got, want)
		}
	})
}

// TestParseGuardrailFilters verifies the guardrail params reach the list and histogram filters.
func TestParseGuardrailFilters(t *testing.T) {
	t.Run("parses comma-separated outcomes", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("guardrail_outcomes", "blocked,detected")
		filters := &logstore.SearchFilters{}

		parseGuardrailFilters(ctx, filters)

		if got, want := filters.GuardrailOutcomes, []string{"blocked", "detected"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("guardrail outcomes = %#v, want %#v", got, want)
		}
	})

	t.Run("parses comma-separated guardrail match filters", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("guardrail_actions", "blocked,redacted")
		ctx.QueryArgs().Set("guardrail_rule_ids", "3,7")
		ctx.QueryArgs().Set("guardrail_profile_ids", "12")
		ctx.QueryArgs().Set("guardrail_phases", "input")
		filters := &logstore.SearchFilters{}

		parseGuardrailFilters(ctx, filters)

		want := logstore.SearchFilters{
			GuardrailActions:    []string{"blocked", "redacted"},
			GuardrailRuleIDs:    []string{"3", "7"},
			GuardrailProfileIDs: []string{"12"},
			GuardrailPhases:     []string{"input"},
		}
		if !reflect.DeepEqual(*filters, want) {
			t.Fatalf("guardrail match filters = %#v, want %#v", *filters, want)
		}
	})

	t.Run("leaves filters unchanged when parameter is absent", func(t *testing.T) {
		filters := &logstore.SearchFilters{}

		parseGuardrailFilters(&fasthttp.RequestCtx{}, filters)

		if filters.GuardrailOutcomes != nil {
			t.Fatalf("guardrail outcomes = %#v, want nil", filters.GuardrailOutcomes)
		}
	})

	t.Run("histogram filters honour it", func(t *testing.T) {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("guardrail_outcomes", "blocked")
		filters := parseHistogramFilters(ctx)
		if got, want := filters.GuardrailOutcomes, []string{"blocked"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("histogram guardrail outcomes = %#v, want %#v", got, want)
		}
	})
}

// TestParseTopicIDsFilter verifies the Warp topic filter reaches every logs
// query that takes filters: the rows, the stats, and everything parsed as a
// histogram (histograms, rankings, the dashboard).
func TestParseTopicIDsFilter(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("topic_ids", "topic-a,topic-b")
	want := []string{"topic-a", "topic-b"}

	filters := &logstore.SearchFilters{}
	parseTopicIDsFilter(ctx, filters)
	if !reflect.DeepEqual(filters.TopicIDs, want) {
		t.Fatalf("topic ids = %#v, want %#v", filters.TopicIDs, want)
	}
	if got := parseHistogramFilters(ctx).TopicIDs; !reflect.DeepEqual(got, want) {
		t.Fatalf("histogram topic ids = %#v, want %#v", got, want)
	}

	kept := &logstore.SearchFilters{TopicIDs: []string{"topic-a"}}
	parseTopicIDsFilter(&fasthttp.RequestCtx{}, kept)
	if !reflect.DeepEqual(kept.TopicIDs, []string{"topic-a"}) {
		t.Fatalf("an absent parameter must leave the filter alone, got %#v", kept.TopicIDs)
	}
}

// topicFilterLogManager records the filters the rows and stats routes query
// with, so the inline parse blocks of both can be checked end to end.
type topicFilterLogManager struct {
	loggingplugin.LogManager
	searched     *logstore.SearchFilters
	counted      *logstore.SearchFilters
	histogrammed *logstore.SearchFilters
}

func (m *topicFilterLogManager) GetHistogram(_ context.Context, filters *logstore.SearchFilters, _ int64) (*logstore.HistogramResult, error) {
	m.histogrammed = filters
	return &logstore.HistogramResult{}, nil
}

func (m *topicFilterLogManager) Search(_ context.Context, filters *logstore.SearchFilters, _ *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	m.searched = filters
	return &logstore.SearchResult{}, nil
}

func (m *topicFilterLogManager) GetStats(_ context.Context, filters *logstore.SearchFilters) (*logstore.SearchStats, error) {
	if m.counted == nil {
		m.counted = filters
	}
	return &logstore.SearchStats{}, nil
}

// TestLogsRoutesCarryTheTopicFilter drives the rows and stats routes, which
// parse their filters inline rather than through parseHistogramFilters, and
// checks the topic filter reaches the store from both.
func TestLogsRoutesCarryTheTopicFilter(t *testing.T) {
	mgr := &topicFilterLogManager{}
	h := &LoggingHandler{logManager: mgr, redactedKeysResolver: noRedactedKeys{}, config: libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})}

	ctx := &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("topic_ids", "topic-a,topic-b")
	h.getLogs(ctx)
	if mgr.searched == nil || !reflect.DeepEqual(mgr.searched.TopicIDs, []string{"topic-a", "topic-b"}) {
		t.Fatalf("GET /api/logs searched with %#v", mgr.searched)
	}

	ctx = &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("topic_ids", "topic-a")
	h.getLogsStats(ctx)
	if mgr.counted == nil || !reflect.DeepEqual(mgr.counted.TopicIDs, []string{"topic-a"}) {
		t.Fatalf("GET /api/logs/stats counted with %#v", mgr.counted)
	}
}

// TestLogsRoutesRejectTopicIDsNamingNoTopic checks a topic_ids that parses to
// no id is refused before the store is queried. Read as absent, it widened the
// rows, stats and histograms to every topic.
func TestLogsRoutesRejectTopicIDsNamingNoTopic(t *testing.T) {
	mgr := &topicFilterLogManager{}
	h := &LoggingHandler{logManager: mgr, redactedKeysResolver: noRedactedKeys{}, config: libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})}
	routes := map[string]fasthttp.RequestHandler{
		"GET /api/logs":           h.getLogs,
		"GET /api/logs/stats":     h.getLogsStats,
		"GET /api/logs/histogram": h.getLogsHistogram,
	}
	for name, route := range routes {
		ctx := &fasthttp.RequestCtx{}
		ctx.QueryArgs().Set("topic_ids", " , ")
		route(ctx)
		if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("%s answered %d: %s", name, ctx.Response.StatusCode(), ctx.Response.Body())
		}
	}
	if mgr.searched != nil || mgr.counted != nil || mgr.histogrammed != nil {
		t.Fatalf("the store was queried: searched %#v, counted %#v, histogrammed %#v", mgr.searched, mgr.counted, mgr.histogrammed)
	}
	if !parseTopicIDsFilter(&fasthttp.RequestCtx{}, &logstore.SearchFilters{}) {
		t.Fatal("an absent topic_ids must be accepted")
	}
}

// fakeTopicLister answers list_topics queries for the filter-data tests and
// records the query it was asked.
type fakeTopicLister struct {
	list  *warp.TopicList
	err   error
	query warp.TopicQuery
}

// It applies NameContains the way the reader does, so a test sees what a
// name search returns.
func (f *fakeTopicLister) ListTopics(_ context.Context, query warp.TopicQuery) (*warp.TopicList, error) {
	f.query = query
	if f.list == nil || query.NameContains == "" {
		return f.list, f.err
	}
	matched := &warp.TopicList{}
	for _, topic := range f.list.Topics {
		if strings.Contains(strings.ToLower(topic.Label), query.NameContains) {
			matched.Topics = append(matched.Topics, topic)
		}
	}
	return matched, f.err
}

// TestTopicFilterDataListsWhatTheReaderShows verifies the topics dimension is
// the reader's own answer over the last month - the same scoped list Warp
// gives the caller - narrowed by name, and empty rather than failing where
// Warp has no topics to offer.
func TestTopicFilterDataListsWhatTheReaderShows(t *testing.T) {
	lister := &fakeTopicLister{list: &warp.TopicList{Topics: []warp.Topic{
		{ID: "t-1", Label: "Refund requests", Requests: 40},
		{ID: "t-2", Label: "Password resets", Requests: 12},
		{ID: "t-3", Label: "Refund fraud", Requests: 3},
	}}}
	pairs, err := topicFilterData(context.Background(), lister, 25, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []loggingplugin.KeyPair{{ID: "t-1", Name: "Refund requests"}, {ID: "t-2", Name: "Password resets"}, {ID: "t-3", Name: "Refund fraud"}}
	if !reflect.DeepEqual(pairs, want) {
		t.Fatalf("pairs = %#v, want %#v", pairs, want)
	}
	if lister.query.Limit != 25 {
		t.Fatalf("limit = %d, want 25", lister.query.Limit)
	}
	if lister.query.Filter.StartTime == nil || lister.query.Filter.EndTime == nil {
		t.Fatal("the reader needs both ends of a window")
	}
	// Upkeep retires a topic silent for 30 days, so a month back is exactly
	// the topics still in use; a shorter window would hide live ones.
	if span := lister.query.Filter.EndTime.Sub(*lister.query.Filter.StartTime); span != 30*24*time.Hour {
		t.Fatalf("window = %s, want 30 days", span)
	}
	if lister.query.BucketSeconds != 0 {
		t.Fatal("a filter dropdown has no use for a series")
	}

	pairs, err = topicFilterData(context.Background(), lister, 25, "  REFUND ")
	if err != nil {
		t.Fatal(err)
	}
	if got := []loggingplugin.KeyPair{{ID: "t-1", Name: "Refund requests"}, {ID: "t-3", Name: "Refund fraud"}}; !reflect.DeepEqual(pairs, got) {
		t.Fatalf("name search = %#v, want %#v", pairs, got)
	}
	// The search goes to the reader, which applies it before its limit: a
	// matching topic outside the largest 25 is still offered.
	if lister.query.NameContains != "refund" {
		t.Fatalf("NameContains = %q, want the normalized search %q", lister.query.NameContains, "refund")
	}

	for name, lister := range map[string]warp.TopicLister{
		"no lister":        nil,
		"warp unavailable": &fakeTopicLister{err: warp.ErrUnavailable},
	} {
		pairs, err := topicFilterData(context.Background(), lister, 25, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pairs == nil || len(pairs) != 0 {
			t.Fatalf("%s: want an empty list on the wire, got %#v", name, pairs)
		}
	}
	if _, err := topicFilterData(context.Background(), &fakeTopicLister{err: errors.New("boom")}, 25, ""); err == nil {
		t.Fatal("a store error is the caller's to see")
	}
}

// TestParseParentRequestIDFilter verifies the explicit parent-request filter
// does not consume the distinct generic session_id query parameter.
func TestParseParentRequestIDFilter(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("parent_request_id", "parent-abc")
	ctx.QueryArgs().Set("session_id", "session-abc")

	if got, want := parseParentRequestIDFilter(ctx), "parent-abc"; got != want {
		t.Fatalf("parent request ID = %q, want %q", got, want)
	}

	ctx = &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("session_id", "session-abc")
	if got := parseParentRequestIDFilter(ctx); got != "" {
		t.Fatalf("parent request ID = %q, want empty", got)
	}
}

// TestShouldUseFilterDataCacheRejectsSearchQuery verifies search requests are
// request-specific and must not share the empty-query cache.
func TestShouldUseFilterDataCacheRejectsSearchQuery(t *testing.T) {
	if shouldUseFilterDataCache(context.Background(), "vk") {
		t.Fatal("expected non-empty query to bypass filterdata cache")
	}
}

// TestShouldUseFilterDataCacheRejectsScopedContext verifies DAC-scoped
// requests never consume or populate the shared all-data cache.
func TestShouldUseFilterDataCacheRejectsScopedContext(t *testing.T) {
	ctx := queryscope.WithQueryScope(context.Background(), func(db *gorm.DB) *gorm.DB {
		return db.Where("1 = 0")
	})
	if shouldUseFilterDataCache(ctx, "") {
		t.Fatal("expected scoped request to bypass filterdata cache")
	}
}

// TestGetMCPLogByIDRedactionMapping verifies raw mappings stay hidden and only resolver-approved mappings are returned.
func TestGetMCPLogByIDRedactionMapping(t *testing.T) {
	SetLogger(&mockLogger{})
	revealed := &schemas.RedactionMapsByPhase{
		Input: map[string]string{"EMAIL-1": "revealed@example.com"},
	}
	tests := []struct {
		name        string
		resolver    *staticMCPLogRedactionResolver
		wantMapping bool
		wantCalls   int
	}{
		{name: "no resolver"},
		{name: "authorized mapping", resolver: &staticMCPLogRedactionResolver{mapping: revealed}, wantMapping: true, wantCalls: 1},
		{name: "resolver error", resolver: &staticMCPLogRedactionResolver{err: errors.New("decode failed")}, wantCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &dashboardLogManager{mcpLog: &logstore.MCPToolLog{
				ID:               "mcp-1",
				RedactionMapping: `plain:{"input":{"EMAIL-1":"private@example.com"}}`,
			}}
			handler := &LoggingHandler{logManager: manager, config: loggingTestConfig(t)}
			if tt.resolver != nil {
				handler.SetMCPLogRedactionMappingResolver(tt.resolver)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", "mcp-1")

			handler.getMCPLogByID(ctx)

			if ctx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("status = %d, want %d", ctx.Response.StatusCode(), fasthttp.StatusOK)
			}
			var response struct {
				RedactionMapping *schemas.RedactionMapsByPhase `json:"redaction_mapping"`
			}
			if err := json.Unmarshal(ctx.Response.Body(), &response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if bytes.Contains(ctx.Response.Body(), []byte("private@example.com")) {
				t.Fatalf("raw persisted mapping leaked in response: %s", ctx.Response.Body())
			}
			if tt.wantMapping != (response.RedactionMapping != nil) {
				t.Fatalf("redaction mapping present = %t, want %t", response.RedactionMapping != nil, tt.wantMapping)
			}
			if tt.wantMapping && response.RedactionMapping.Input["EMAIL-1"] != "revealed@example.com" {
				t.Fatalf("revealed mapping = %#v", response.RedactionMapping)
			}
			if tt.resolver != nil && tt.resolver.calls != tt.wantCalls {
				t.Fatalf("resolver calls = %d, want %d", tt.resolver.calls, tt.wantCalls)
			}
		})
	}
}

// timestampHintLogManager records the timestamp hint GET /api/logs/{id} hands the store.
type timestampHintLogManager struct {
	loggingplugin.LogManager
	calls int
	hint  any
}

func (m *timestampHintLogManager) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	m.calls++
	m.hint = ctx.Value(logstore.LogTimestampContextKey)
	return &logstore.Log{ID: id}, nil
}

// TestGetLogByIDTimestampHint covers #9316: the detail route forwards the row's
// timestamp so a ClickHouse store can prune the lookup, and rejects a malformed one.
func TestGetLogByIDTimestampHint(t *testing.T) {
	SetLogger(&mockLogger{})
	tests := []struct {
		name       string
		query      string
		wantStatus int
		wantHint   any
		wantCalls  int
	}{
		{name: "no hint", wantStatus: fasthttp.StatusOK, wantCalls: 1},
		{name: "rfc3339 millis", query: "timestamp=2026-09-30T17:34:19.870Z", wantStatus: fasthttp.StatusOK, wantHint: time.Date(2026, 9, 30, 17, 34, 19, 870_000_000, time.UTC), wantCalls: 1},
		{name: "offset", query: "timestamp=2026-09-30T11:34:19-06:00", wantStatus: fasthttp.StatusOK, wantHint: time.Date(2026, 9, 30, 17, 34, 19, 0, time.UTC), wantCalls: 1},
		{name: "malformed", query: "timestamp=yesterday", wantStatus: fasthttp.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &timestampHintLogManager{}
			h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/api/logs/log-1?" + tt.query)
			ctx.SetUserValue("id", "log-1")

			h.getLogByID(ctx)

			require.Equal(t, tt.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, tt.wantCalls, mgr.calls)
			if want, ok := tt.wantHint.(time.Time); ok {
				got, isTime := mgr.hint.(time.Time)
				require.True(t, isTime, "hint = %#v, want a time.Time", mgr.hint)
				require.True(t, want.Equal(got), "hint = %s, want %s", got, want)
			} else {
				require.Nil(t, mgr.hint)
			}
		})
	}
}

// TestShouldCacheFilterDimensions_NarrowsToRawScans verifies the cache is spent
// only where it saves real work. Matview-backed dimensions are indexed lookups
// and a cache entry serves exactly one caller, so they are not worth caching;
// metadata_keys still hits the raw logs table and is.
func TestShouldCacheFilterDimensions_NarrowsToRawScans(t *testing.T) {
	pg := &LoggingHandler{config: &lib.Config{
		LogsStoreConfig: &logstore.Config{Type: logstore.LogStoreTypePostgres},
	}}

	cases := []struct {
		name string
		dims []string
		want bool
	}{
		{"single matview dimension", []string{filterDimUsers}, false},
		{"several matview dimensions", []string{filterDimUsers, filterDimTeams, filterDimModels}, false},
		{"metadata keys alone", []string{filterDimMetadataKeys}, true},
		{"metadata keys mixed in", []string{filterDimUsers, filterDimMetadataKeys}, true},
		{"default all dimensions", allFilterDimensions, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pg.shouldCacheFilterDimensions(tc.dims); got != tc.want {
				t.Fatalf("shouldCacheFilterDimensions(%v) = %v, want %v", tc.dims, got, tc.want)
			}
		})
	}
}

// TestShouldCacheFilterDimensions_NonPostgresCachesEverything verifies stores
// without matviews keep the original behaviour: there every dimension is a raw
// 30-day DISTINCT, so none of them should lose the cache.
func TestShouldCacheFilterDimensions_NonPostgresCachesEverything(t *testing.T) {
	for _, h := range []*LoggingHandler{
		{config: &lib.Config{LogsStoreConfig: &logstore.Config{Type: logstore.LogStoreTypeSQLite}}},
		{config: &lib.Config{}}, // no logs-store config: fail safe, keep caching
	} {
		if !h.shouldCacheFilterDimensions([]string{filterDimUsers}) {
			t.Fatal("stores without matviews must keep caching every dimension")
		}
	}
}

// TestFilterDataCacheIdentity_PartitionsPerCaller is the regression for
// cross-user leakage through the filterdata cache. Filter dropdowns are
// row-visibility-scoped, but the scope is resolved below the handler, so the
// cache cannot detect it — two callers must therefore never share a key.
func TestFilterDataCacheIdentity_PartitionsPerCaller(t *testing.T) {
	withUser := func(userID string, roleID uint) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		if userID != "" {
			ctx.SetUserValue(schemas.BifrostContextKeyUserID, userID)
			ctx.SetUserValue(schemas.BifrostContextKeyUserRoleID, roleID)
		}
		return ctx
	}

	alice := filterDataCacheIdentity(withUser("alice", 2))
	bob := filterDataCacheIdentity(withUser("bob", 2))
	if alice == bob {
		t.Fatalf("distinct users must not share a cache partition, both got %q", alice)
	}

	// A role change flips visibility, so it must miss the cache immediately
	// rather than serve the old scope for the remainder of the TTL.
	if promoted := filterDataCacheIdentity(withUser("alice", 1)); promoted == alice {
		t.Fatalf("role change must repartition the cache, both got %q", alice)
	}

	// Unauthenticated / local-admin requests keep the single shared partition.
	if anon := filterDataCacheIdentity(withUser("", 0)); anon != "anon" {
		t.Fatalf("identity-less request should use the shared partition, got %q", anon)
	}
}

// TestGetDashboard verifies get dashboard.
func TestGetDashboard(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		failStats  bool
		wantStatus int
		assert     func(t *testing.T, mgr *dashboardLogManager, body []byte)
	}{
		{
			name:       "success includes all sections",
			query:      "providers=openai&models=gpt-4&tool_names=calculator&server_labels=primary",
			wantStatus: fasthttp.StatusOK,
			assert: func(t *testing.T, mgr *dashboardLogManager, body []byte) {
				t.Helper()
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("decode dashboard response: %v", err)
				}
				for _, key := range []string{"meta", "overview", "provider_usage", "model_rankings", "dimension_rankings", "mcp"} {
					if _, ok := payload[key]; !ok {
						t.Fatalf("expected top-level key %q in response", key)
					}
				}
				var response logstore.DashboardResult
				if err := json.Unmarshal(body, &response); err != nil {
					t.Fatalf("decode dashboard result: %v", err)
				}
				if response.Overview.Models == nil || response.ModelRankings.Histogram == nil {
					t.Fatal("expected shared model histogram to populate both sections")
				}
				if len(response.DimensionRankings) != len(dashboardRankingDimensions) {
					t.Fatalf("expected %d dimension rankings, got %d", len(dashboardRankingDimensions), len(response.DimensionRankings))
				}
				if got := mgr.lastLLMFilters.Providers; len(got) != 1 || got[0] != "openai" {
					t.Fatalf("expected LLM providers filter, got %#v", got)
				}
				if got := mgr.lastMCPFilters.ToolNames; len(got) != 1 || got[0] != "calculator" {
					t.Fatalf("expected MCP tool_names filter, got %#v", got)
				}
			},
		},
		{
			name:       "sub-query error returns no partial dashboard",
			failStats:  true,
			wantStatus: fasthttp.StatusInternalServerError,
			assert: func(t *testing.T, mgr *dashboardLogManager, body []byte) {
				t.Helper()
				if json.Valid(body) {
					var payload map[string]json.RawMessage
					if err := json.Unmarshal(body, &payload); err == nil {
						if _, ok := payload["overview"]; ok {
							t.Fatalf("expected error payload, got partial dashboard: %s", string(body))
						}
					}
				}
			},
		},
		{
			name:       "MCP filters are isolated from LLM filters",
			query:      "providers=openai&models=gpt-4&tool_names=calculator,clock&server_labels=primary&virtual_key_ids=vk-llm",
			wantStatus: fasthttp.StatusOK,
			assert: func(t *testing.T, mgr *dashboardLogManager, body []byte) {
				t.Helper()
				if len(mgr.lastLLMFilters.Providers) != 1 || mgr.lastLLMFilters.Providers[0] != "openai" {
					t.Fatalf("expected LLM providers filter, got %#v", mgr.lastLLMFilters.Providers)
				}
				if len(mgr.lastMCPFilters.ToolNames) != 2 {
					t.Fatalf("expected MCP tool filters, got %#v", mgr.lastMCPFilters.ToolNames)
				}
				if mgr.lastLLMFilters.ContentSearch == "calculator" {
					t.Fatal("MCP tool_names leaked into LLM filters")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			SetLogger(&mockLogger{})

			mgr := &dashboardLogManager{failStats: tt.failStats}
			h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
			var req fasthttp.Request
			uri := "/api/logs/dashboard"
			if tt.query != "" {
				uri += "?" + tt.query
			}
			req.SetRequestURI(uri)

			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

			h.getDashboard(ctx)

			if got := ctx.Response.StatusCode(); got != tt.wantStatus {
				t.Fatalf("expected status %d, got %d: %s", tt.wantStatus, got, string(ctx.Response.Body()))
			}
			if tt.assert != nil {
				tt.assert(t, mgr, ctx.Response.Body())
			}
		})
	}
}

// TestRecalculateLogCostsResolvesPeriodFilter verifies recalculate log costs resolves period filter.
func TestRecalculateLogCostsResolvesPeriodFilter(t *testing.T) {
	SetLogger(&mockLogger{})

	mgr := &dashboardLogManager{}
	store := newFakeSidekiqStore()
	runner := sidekiq.New(store, &mockLogger{}, 1, "")
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	h.SetSidekiqBackend(runner, store)

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("/api/logs/recalculate-cost")
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"filters":{"period":"1h"}}`)

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.recalculateLogCosts(ctx)

	// The job is enqueued for background processing, so the endpoint returns 202.
	if got := ctx.Response.StatusCode(); got != fasthttp.StatusAccepted {
		t.Fatalf("expected status 202, got %d: %s", got, string(ctx.Response.Body()))
	}
	// The period must be resolved into an explicit window before the job is built.
	filters := mgr.lastRecalculateFilters
	if filters.StartTime == nil || filters.EndTime == nil {
		t.Fatalf("expected period to resolve start/end, got start=%v end=%v", filters.StartTime, filters.EndTime)
	}
	if !filters.EndTime.After(*filters.StartTime) {
		t.Fatalf("expected end_time after start_time, got start=%s end=%s", filters.StartTime, filters.EndTime)
	}
	if store.createdCount() != 1 {
		t.Fatalf("expected exactly one job to be enqueued, got %d", store.createdCount())
	}
}

// TestRecalculateLogCostsRejectsContentSearchWithoutAccess checks a body content_search cannot
// be used to count matching logs by callers who may not read log content.
func TestRecalculateLogCostsRejectsContentSearchWithoutAccess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		canView    bool
		wantStatus int
		wantJobs   int
	}{
		{name: "denied", canView: false, wantStatus: fasthttp.StatusForbidden, wantJobs: 0},
		{name: "allowed", canView: true, wantStatus: fasthttp.StatusAccepted, wantJobs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			mgr := &dashboardLogManager{}
			store := newFakeSidekiqStore()
			h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
			h.SetSidekiqBackend(sidekiq.New(store, &mockLogger{}, 1, ""), store)
			h.SetLogContentAccessChecker(staticContentAccess{llm: tc.canView})

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.SetRequestURI("/api/logs/recalculate-cost")
			req.Header.SetContentType("application/json")
			req.SetBodyString(`{"filters":{"period":"1h","content_search":"secret"}}`)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

			h.recalculateLogCosts(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, tc.wantJobs, store.createdCount())
		})
	}
}

// TestRecalculateLogCostsResolvesCalendarPeriodInTimezone verifies a calendar
// period in the body starts at midnight in the body's timezone.
func TestRecalculateLogCostsResolvesCalendarPeriodInTimezone(t *testing.T) {
	SetLogger(&mockLogger{})

	mgr := &dashboardLogManager{}
	store := newFakeSidekiqStore()
	runner := sidekiq.New(store, &mockLogger{}, 1, "")
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	h.SetSidekiqBackend(runner, store)

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("/api/logs/recalculate-cost")
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"filters":{"period":"today","timezone":"Asia/Kolkata"}}`)

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.recalculateLogCosts(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusAccepted {
		t.Fatalf("expected status 202, got %d: %s", got, string(ctx.Response.Body()))
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	filters := mgr.lastRecalculateFilters
	require.NotNil(t, filters.StartTime)
	require.NotNil(t, filters.EndTime)
	local := filters.StartTime.In(loc)
	if local.Hour() != 0 || local.Minute() != 0 || local.Second() != 0 {
		t.Fatalf("expected start at Kolkata midnight, got %s", local)
	}
	if elapsed := filters.EndTime.Sub(*filters.StartTime); elapsed < 0 || elapsed >= 24*time.Hour {
		t.Fatalf("expected start within the last day, got start=%s end=%s", filters.StartTime, filters.EndTime)
	}
}

// TestRecalculateLogCostsRejectsUnknownPeriod verifies an unknown period is a
// 400 and enqueues nothing, rather than recalculating every log.
func TestRecalculateLogCostsRejectsUnknownPeriod(t *testing.T) {
	SetLogger(&mockLogger{})

	mgr := &dashboardLogManager{}
	store := newFakeSidekiqStore()
	runner := sidekiq.New(store, &mockLogger{}, 1, "")
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	h.SetSidekiqBackend(runner, store)

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("/api/logs/recalculate-cost")
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"filters":{"period":"yesterday"}}`)

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.recalculateLogCosts(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusBadRequest {
		t.Fatalf("expected status 400, got %d: %s", got, string(ctx.Response.Body()))
	}
	if store.createdCount() != 0 {
		t.Fatalf("expected no job to be enqueued, got %d", store.createdCount())
	}
}

// TestRecalculateCostRoutesRefuseWithoutConfigStore registers the logging routes with the config
// store disabled and sends each request through the router. The recalculate-cost routes keep
// their job in the config store, so they answer 503 from RequireConfigStoreMiddleware even with
// a job runner wired, and enqueue nothing; a log store route stays open.
func TestRecalculateCostRoutesRefuseWithoutConfigStore(t *testing.T) {
	SetLogger(&mockLogger{})

	store := newFakeSidekiqStore()
	h := &LoggingHandler{logManager: &dashboardLogManager{}, config: libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})}
	h.SetSidekiqBackend(sidekiq.New(store, &mockLogger{}, 1, ""), store)
	r := router.New()
	h.RegisterRoutes(r)

	tests := []struct {
		method  string
		path    string
		refused bool
	}{
		{fasthttp.MethodPost, "/api/logs/recalculate-cost", true},
		{fasthttp.MethodGet, "/api/logs/recalculate-cost/status", true},
		{fasthttp.MethodPost, "/api/logs/recalculate-cost/cancel", true},
		{fasthttp.MethodGet, "/api/logs/search", false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			var req fasthttp.Request
			req.Header.SetMethod(tt.method)
			req.SetRequestURI(tt.path)
			req.Header.SetContentType("application/json")
			req.SetBodyString(`{"filters":{"period":"1h"}}`)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

			r.Handler(ctx)

			status, body := ctx.Response.StatusCode(), string(ctx.Response.Body())
			refused := status == fasthttp.StatusServiceUnavailable && strings.Contains(body, "config store not available")
			if refused != tt.refused {
				t.Fatalf("refused = %v, want %v: status %d, body %s", refused, tt.refused, status, body)
			}
		})
	}
	if store.createdCount() != 0 {
		t.Fatalf("expected no job to be enqueued, got %d", store.createdCount())
	}
}

// TestParseHistogramFiltersResolvesCalendarPeriodInTimezone verifies the
// timezone query param reaches calendar period resolution on query-string
// endpoints.
func TestParseHistogramFiltersResolvesCalendarPeriodInTimezone(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.QueryArgs().Set("period", "this_month")
	ctx.QueryArgs().Set("timezone", "America/New_York")
	filters := parseHistogramFilters(ctx)

	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	require.NotNil(t, filters.StartTime)
	local := filters.StartTime.In(loc)
	if local.Day() != 1 || local.Hour() != 0 || local.Minute() != 0 {
		t.Fatalf("expected start at New York midnight on the 1st, got %s", local)
	}
}

// TestRecalculateLogCostsRejectsDuplicateJob verifies recalculate log costs rejects duplicate job.
func TestRecalculateLogCostsRejectsDuplicateJob(t *testing.T) {
	SetLogger(&mockLogger{})

	mgr := &dashboardLogManager{}
	store := newFakeSidekiqStore()
	// Seed an in-flight job so the endpoint should refuse to start a second one.
	store.inFlight = &tables.TableSidekiqJob{
		ID:       "logs_recalculate_cost_existing",
		Kind:     loggingplugin.CostRecalcJobKind,
		Status:   tables.SidekiqStatusRunning,
		Metadata: "{}",
	}
	runner := sidekiq.New(store, &mockLogger{}, 1, "")
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	h.SetSidekiqBackend(runner, store)

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("/api/logs/recalculate-cost")
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"filters":{"period":"1h"}}`)

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.recalculateLogCosts(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusConflict {
		t.Fatalf("expected status 409, got %d: %s", got, string(ctx.Response.Body()))
	}
	if store.createdCount() != 0 {
		t.Fatalf("expected no new job to be enqueued, got %d", store.createdCount())
	}
}

// TestCancelRecalculateCost verifies cancel recalculate cost.
func TestCancelRecalculateCost(t *testing.T) {
	SetLogger(&mockLogger{})

	// newHandler wires a handler over a store seeded with one recalculation job.
	newHandler := func(job *tables.TableSidekiqJob) (*LoggingHandler, *fakeSidekiqStore) {
		store := newFakeSidekiqStore()
		if job != nil {
			store.jobs[job.ID] = job
			if !tables.IsSidekiqTerminalStatus(job.Status) {
				store.inFlight = job
			}
		}
		h := &LoggingHandler{logManager: &dashboardLogManager{}, config: loggingTestConfig(t)}
		h.SetSidekiqBackend(sidekiq.New(store, &mockLogger{}, 1, ""), store)
		return h, store
	}

	call := func(h *LoggingHandler, uri string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI(uri)
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
		h.cancelRecalculateCost(ctx)
		return ctx
	}

	runningJob := func() *tables.TableSidekiqJob {
		return &tables.TableSidekiqJob{
			ID:       "job-1",
			Kind:     loggingplugin.CostRecalcJobKind,
			Status:   tables.SidekiqStatusRunning,
			Metadata: `{"total":10,"processed":4,"updated":3,"skipped":1}`,
		}
	}

	t.Run("cancels the in-flight job when no id is given", func(t *testing.T) {
		h, store := newHandler(runningJob())
		ctx := call(h, "/api/logs/recalculate-cost/cancel")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
			t.Fatalf("expected 200, got %d: %s", got, ctx.Response.Body())
		}
		if got := store.jobs["job-1"].Status; got != tables.SidekiqStatusCancelled {
			t.Fatalf("job status = %q, want cancelled", got)
		}
		var body recalcJobStatus
		if err := json.Unmarshal(ctx.Response.Body(), &body); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if body.Status != tables.SidekiqStatusCancelled {
			t.Fatalf("response status = %q, want cancelled", body.Status)
		}
		// The counters committed before the stop must survive for the UI to report.
		if body.Updated != 3 || body.Skipped != 1 || body.Processed != 4 {
			t.Fatalf("partial progress lost: %+v", body)
		}
	})

	t.Run("cancels the job named by id", func(t *testing.T) {
		h, store := newHandler(runningJob())
		ctx := call(h, "/api/logs/recalculate-cost/cancel?id=job-1")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
			t.Fatalf("expected 200, got %d: %s", got, ctx.Response.Body())
		}
		if got := store.jobs["job-1"].Status; got != tables.SidekiqStatusCancelled {
			t.Fatalf("job status = %q, want cancelled", got)
		}
	})

	t.Run("an already-terminal job is returned unchanged", func(t *testing.T) {
		done := runningJob()
		done.Status = tables.SidekiqStatusCompleted
		h, store := newHandler(done)
		ctx := call(h, "/api/logs/recalculate-cost/cancel?id=job-1")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
			t.Fatalf("expected 200, got %d: %s", got, ctx.Response.Body())
		}
		if got := store.jobs["job-1"].Status; got != tables.SidekiqStatusCompleted {
			t.Fatalf("a completed job must not be rewritten, got %q", got)
		}
	})

	t.Run("refuses to cancel a job of another kind", func(t *testing.T) {
		other := runningJob()
		other.Kind = "some_other_job"
		h, store := newHandler(other)
		ctx := call(h, "/api/logs/recalculate-cost/cancel?id=job-1")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", got, ctx.Response.Body())
		}
		if got := store.jobs["job-1"].Status; got != tables.SidekiqStatusRunning {
			t.Fatalf("unrelated job must be untouched, got %q", got)
		}
	})

	t.Run("404 when there is nothing to cancel", func(t *testing.T) {
		h, _ := newHandler(nil)
		ctx := call(h, "/api/logs/recalculate-cost/cancel")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusNotFound {
			t.Fatalf("expected 404, got %d: %s", got, ctx.Response.Body())
		}
	})

	t.Run("503 when the background runner is not wired", func(t *testing.T) {
		h := &LoggingHandler{logManager: &dashboardLogManager{}, config: loggingTestConfig(t)}
		ctx := call(h, "/api/logs/recalculate-cost/cancel")

		if got := ctx.Response.StatusCode(); got != fasthttp.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d: %s", got, ctx.Response.Body())
		}
	})
}

// fakeSidekiqStore implements both sidekiq.Store (for the runner) and
// handlers.SidekiqJobStore (for the endpoints), backed by an in-memory map.
type fakeSidekiqStore struct {
	mu       sync.Mutex
	jobs     map[string]*tables.TableSidekiqJob
	created  int
	inFlight *tables.TableSidekiqJob
	latest   *tables.TableSidekiqJob
	// failGetAfterCancel makes the post-cancel re-read fail, which is the case
	// where a handler could report the pre-cancel status back to the caller.
	failGetAfterCancel bool
	cancelled          bool
	// cancelAttempted records that CancelSidekiqJob was called, whatever it
	// returned. failGetAfterCancel keys off this rather than off `cancelled`, so
	// the post-cancel fallback can be exercised for an already-terminal job too -
	// there nothing is cancelled, and keying off success left that path untested.
	cancelAttempted bool
}

// newFakeSidekiqStore verifies new fake sidekiq store.
func newFakeSidekiqStore() *fakeSidekiqStore {
	return &fakeSidekiqStore{jobs: make(map[string]*tables.TableSidekiqJob)}
}

// createdCount implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) createdCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.created
}

// CreateSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) CreateSidekiqJob(ctx context.Context, job *tables.TableSidekiqJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created++
	copy := *job
	s.jobs[job.ID] = &copy
	return nil
}

// GetSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) GetSidekiqJob(ctx context.Context, id string) (*tables.TableSidekiqJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failGetAfterCancel && s.cancelAttempted {
		return nil, fmt.Errorf("read failed after cancel")
	}
	if job, ok := s.jobs[id]; ok {
		copy := *job
		return &copy, nil
	}
	return nil, nil
}

// GetInFlightSidekiqJobByKind implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) GetInFlightSidekiqJobByKind(ctx context.Context, kind string) (*tables.TableSidekiqJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight != nil && s.inFlight.Kind == kind {
		copy := *s.inFlight
		return &copy, nil
	}
	return nil, nil
}

// ClaimSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) GetLatestSidekiqJobByKind(ctx context.Context, kind string) (*tables.TableSidekiqJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Newest by created_at, regardless of status - the same ordering the real
	// store uses. Preferring inFlight over latest meant an older running job beat
	// a newer terminal one, so a test could pass against a job production would
	// never have returned.
	var newest *tables.TableSidekiqJob
	for _, candidate := range []*tables.TableSidekiqJob{s.inFlight, s.latest} {
		if candidate == nil || candidate.Kind != kind {
			continue
		}
		if newest == nil || candidate.CreatedAt.After(newest.CreatedAt) {
			newest = candidate
		}
	}
	if newest == nil {
		return nil, nil
	}
	copied := *newest
	return &copied, nil
}

func (s *fakeSidekiqStore) ClaimSidekiqJob(ctx context.Context, id, runnerID string, staleBefore time.Time) (bool, error) {
	return true, nil
}

// ClaimPartitionedSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) ClaimPartitionedSidekiqJob(ctx context.Context, id, runnerID string, staleBefore time.Time, partitioningKey string, createdAt time.Time) (bool, error) {
	return true, nil
}

// HeartbeatSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) HeartbeatSidekiqJob(ctx context.Context, id, runnerID string) (bool, error) {
	return true, nil
}

// UpdateSidekiqJobProgress implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) UpdateSidekiqJobProgress(ctx context.Context, id, runnerID, metadata string) error {
	return nil
}

// CompleteSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) CompleteSidekiqJob(ctx context.Context, id, runnerID, metadata string) error {
	return nil
}

// FailSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) FailSidekiqJob(ctx context.Context, id, runnerID, metadata, lastErr string) error {
	return nil
}

// DeleteTerminalSidekiqJobs implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) DeleteTerminalSidekiqJobs(ctx context.Context, kind string, before time.Time, limit int) (int64, error) {
	return 0, nil
}

// ListClaimableSidekiqJobs implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) ListClaimableSidekiqJobs(ctx context.Context, staleBefore time.Time) ([]tables.TableSidekiqJob, error) {
	return nil, nil
}

// CancelSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) CancelSidekiqJob(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelAttempted = true
	job, ok := s.jobs[id]
	if !ok || tables.IsSidekiqTerminalStatus(job.Status) {
		return false, nil
	}
	job.Status = tables.SidekiqStatusCancelled
	s.cancelled = true
	if s.inFlight != nil && s.inFlight.ID == id {
		s.inFlight = nil
	}
	return true, nil
}

// FinalizeCancelledSidekiqJob implements the test double used by logging handler tests.
func (s *fakeSidekiqStore) FinalizeCancelledSidekiqJob(ctx context.Context, id, runnerID, metadata string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job, ok := s.jobs[id]; ok && job.Status == tables.SidekiqStatusCancelled && metadata != "" {
		job.Metadata = metadata
	}
	return nil
}

type dashboardLogManager struct {
	rankingStore logstore.LogStore
	failStats    bool
	// statsCalls records every GetStats filter in call order, so tests that
	// trigger more than one stats query (compare_to_previous) can assert on both
	// windows rather than just the last one.
	statsCalls []logstore.SearchFilters
	// statsFunc, when set, supplies the SearchStats for each GetStats call so a
	// test can tell the current and previous periods apart.
	statsFunc              func(filters *logstore.SearchFilters) (*logstore.SearchStats, error)
	mcpStatsCalls          []logstore.MCPToolLogSearchFilters // every GetMCPToolLogStats filter, in call order
	mcpStatsFunc           func(filters *logstore.MCPToolLogSearchFilters) (*logstore.MCPToolLogStats, error)
	mcpLatencyBucketSize   int64
	projects               []loggingplugin.KeyPair
	modelRouters           []loggingplugin.KeyPair
	mcpLog                 *logstore.MCPToolLog
	lastLLMFilters         logstore.SearchFilters
	lastMCPFilters         logstore.MCPToolLogSearchFilters
	lastRecalculateFilters logstore.SearchFilters
	lastRecalculateContext chan context.Context
	deleteMCPCalls         int
	deleteMCPIDs           []string
	deleteMCPError         error
	// rankings, when set, supplies the rows GetDimensionRankings returns per dimension;
	// lastRankingFilters is what the last GetDimensionRankings was asked with, under
	// rankingMu, since the dashboard asks for every dimension at once.
	rankings           map[logstore.RankingDimension][]logstore.DimensionRankingWithTrend
	rankingMu          sync.Mutex
	lastRankingFilters logstore.SearchFilters
	// logs, when set, are the rows GetLog serves by id; searchLogs are what
	// Search and GetSessionLogs return.
	logs       map[string]*logstore.Log
	searchLogs []logstore.Log
}

// GetLog implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	if m.logs != nil {
		if row, ok := m.logs[id]; ok {
			return row, nil
		}
		return nil, logstore.ErrNotFound
	}
	return nil, nil
}

// Search implements the test double used by logging handler tests.
func (m *dashboardLogManager) Search(ctx context.Context, filters *logstore.SearchFilters, pagination *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	m.lastLLMFilters = *filters
	return &logstore.SearchResult{Logs: m.searchLogs, Pagination: logstore.PaginationOptions{TotalCount: int64(len(m.searchLogs))}}, nil
}

// GetSessionLogs implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetSessionLogs(ctx context.Context, sessionID string, pagination *logstore.PaginationOptions) (*logstore.SessionDetailResult, error) {
	return &logstore.SessionDetailResult{SessionID: sessionID, Logs: m.searchLogs}, nil
}

// GetSessionSummary implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetSessionSummary(ctx context.Context, sessionID string) (*logstore.SessionSummaryResult, error) {
	return nil, nil
}

// GetStats implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetStats(ctx context.Context, filters *logstore.SearchFilters) (*logstore.SearchStats, error) {
	m.lastLLMFilters = *filters
	m.statsCalls = append(m.statsCalls, *filters)
	if m.failStats {
		return nil, errors.New("stats failed")
	}
	if m.statsFunc != nil {
		return m.statsFunc(filters)
	}
	return &logstore.SearchStats{}, nil
}

// GetHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.HistogramResult, error) {
	return &logstore.HistogramResult{}, nil
}

// GetTokenHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.TokenHistogramResult, error) {
	return &logstore.TokenHistogramResult{}, nil
}

// GetCostHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.CostHistogramResult, error) {
	return &logstore.CostHistogramResult{}, nil
}

// GetModelHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetModelHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ModelHistogramResult, error) {
	return &logstore.ModelHistogramResult{}, nil
}

// GetLatencyHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	return &logstore.LatencyHistogramResult{}, nil
}

// GetProviderCostHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetProviderCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderCostHistogramResult, error) {
	return &logstore.ProviderCostHistogramResult{}, nil
}

// GetProviderTokenHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetProviderTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderTokenHistogramResult, error) {
	return &logstore.ProviderTokenHistogramResult{}, nil
}

// GetProviderLatencyHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetProviderLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderLatencyHistogramResult, error) {
	return &logstore.ProviderLatencyHistogramResult{}, nil
}

// GetThroughputHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ThroughputHistogramResult, error) {
	return &logstore.ThroughputHistogramResult{}, nil
}

// GetProviderThroughputHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetProviderThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderThroughputHistogramResult, error) {
	return &logstore.ProviderThroughputHistogramResult{}, nil
}

// GetModelRankings implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetModelRankings(ctx context.Context, filters *logstore.SearchFilters) (*logstore.ModelRankingResult, error) {
	return &logstore.ModelRankingResult{}, nil
}

// GetDimensionRankings implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetDimensionRankings(ctx context.Context, filters *logstore.SearchFilters, dimension logstore.RankingDimension) (*logstore.DimensionRankingResult, error) {
	m.rankingMu.Lock()
	m.lastRankingFilters = *filters
	m.rankingMu.Unlock()
	if m.rankingStore != nil {
		return m.rankingStore.GetDimensionRankings(ctx, *filters, dimension)
	}
	rows := append([]logstore.DimensionRankingWithTrend(nil), m.rankings[dimension]...)
	return &logstore.DimensionRankingResult{Dimension: dimension, Rankings: rows}, nil
}

// GetDroppedRequests implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetDroppedRequests(ctx context.Context) int64 { return 0 }

// GetAvailableModels implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableModels(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableAliases implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableAliases(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableSelectedKeys implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableSelectedKeys(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableVirtualKeys implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableVirtualKeys(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableModelRouters implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableModelRouters(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return m.modelRouters, nil
}

// GetAvailableRoutingEngines implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableRoutingEngines(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableStopReasons implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableStopReasons(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableToolCallNames implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableToolCallNames(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableTeams implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableTeams(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableCustomers implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableCustomers(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableUsers implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableUsers(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableBusinessUnits implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableBusinessUnits(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableProjects implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableProjects(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return m.projects, nil
}

// GetAvailableMetadataKeys implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error) {
	return nil, nil
}

// GetDimensionCostHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetDimensionCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionCostHistogramResult, error) {
	return nil, nil
}

// GetDimensionTokenHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetDimensionTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionTokenHistogramResult, error) {
	return nil, nil
}

// GetDimensionLatencyHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetDimensionLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionLatencyHistogramResult, error) {
	return nil, nil
}

// DeleteLog implements the test double used by logging handler tests.
func (m *dashboardLogManager) DeleteLog(ctx context.Context, id string) error { return nil }

// DeleteLogs implements the test double used by logging handler tests.
func (m *dashboardLogManager) DeleteLogs(ctx context.Context, ids []string) error { return nil }

// RecalculateCosts implements the test double used by logging handler tests.
func (m *dashboardLogManager) RecalculateCosts(ctx context.Context, filters *logstore.SearchFilters, limit int) (*loggingplugin.RecalculateCostResult, error) {
	m.lastRecalculateFilters = *filters
	return &loggingplugin.RecalculateCostResult{}, nil
}

// RecalculateCostsWithProgress implements the test double used by logging handler tests.
func (m *dashboardLogManager) RecalculateCostsWithProgress(ctx context.Context, filters *logstore.SearchFilters, limit int, progress func(loggingplugin.RecalculateCostProgress)) (*loggingplugin.RecalculateCostResult, error) {
	m.lastRecalculateFilters = *filters
	if m.lastRecalculateContext != nil {
		m.lastRecalculateContext <- ctx
	}
	return nil, nil
}

// BuildCostRecalcJobMeta implements the test double used by logging handler tests.
func (m *dashboardLogManager) BuildCostRecalcJobMeta(ctx context.Context, filters logstore.SearchFilters, missingCostOnly bool) (string, error) {
	m.lastRecalculateFilters = filters
	return "{}", nil
}

// RunCostRecalcJob implements the test double used by logging handler tests.
func (m *dashboardLogManager) RunCostRecalcJob(ctx context.Context, metaJSON string, checkpoint func(string) error) (string, error) {
	return metaJSON, nil
}

// GetMCPToolLog implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPToolLog(ctx context.Context, id string) (*logstore.MCPToolLog, error) {
	if m.mcpLog == nil {
		return nil, nil
	}
	entry := *m.mcpLog
	return &entry, nil
}

// SearchMCPToolLogs implements the test double used by logging handler tests.
func (m *dashboardLogManager) SearchMCPToolLogs(ctx context.Context, filters *logstore.MCPToolLogSearchFilters, pagination *logstore.PaginationOptions) (*logstore.MCPToolLogSearchResult, error) {
	return nil, nil
}

// GetMCPToolLogStats implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPToolLogStats(ctx context.Context, filters *logstore.MCPToolLogSearchFilters) (*logstore.MCPToolLogStats, error) {
	m.mcpStatsCalls = append(m.mcpStatsCalls, *filters)
	if m.mcpStatsFunc != nil {
		return m.mcpStatsFunc(filters)
	}
	return &logstore.MCPToolLogStats{}, nil
}

// GetAvailableToolNames implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableServerLabels implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error) {
	return nil, nil
}

// GetAvailableMCPVirtualKeys implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableMCPUsers implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPUsers(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableMCPTeams implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPTeams(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableMCPCustomers implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPCustomers(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableMCPBusinessUnits implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPBusinessUnits(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetAvailableMCPProjects implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPProjects(ctx context.Context, limit int, query string) ([]loggingplugin.KeyPair, error) {
	return nil, nil
}

// GetMCPHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPHistogramResult, error) {
	m.lastMCPFilters = filters
	return &logstore.MCPHistogramResult{}, nil
}

// GetMCPLatencyHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPLatencyHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	m.lastMCPFilters = filters
	m.mcpLatencyBucketSize = bucketSizeSeconds
	return &logstore.LatencyHistogramResult{
		Buckets:           []logstore.LatencyHistogramBucket{{AvgLatency: 20, P95Latency: 29, TotalRequests: 3}},
		BucketSizeSeconds: bucketSizeSeconds,
	}, nil
}

// GetMCPCostHistogram implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPCostHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPCostHistogramResult, error) {
	return &logstore.MCPCostHistogramResult{}, nil
}

// GetMCPTopTools implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetMCPTopTools(ctx context.Context, filters logstore.MCPToolLogSearchFilters, limit int) (*logstore.MCPTopToolsResult, error) {
	return &logstore.MCPTopToolsResult{}, nil
}

// DeleteMCPToolLogs implements the test double used by logging handler tests.
func (m *dashboardLogManager) DeleteMCPToolLogs(ctx context.Context, ids []string) error {
	m.deleteMCPCalls++
	m.deleteMCPIDs = append([]string(nil), ids...)
	return m.deleteMCPError
}

type mcpLogAuthStore struct {
	configstore.ConfigStore
}

func (*mcpLogAuthStore) GetSession(_ context.Context, token string) (*tables.SessionsTable, error) {
	if token == "admin-session" {
		return &tables.SessionsTable{ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return nil, nil
}

func TestDeleteMCPLogsRequiresAuthenticatedAdmin(t *testing.T) {
	SetLogger(&mockLogger{})
	passwordHash, err := encrypt.Hash("password")
	require.NoError(t, err)
	enabled := &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar(passwordHash),
		IsEnabled:     true,
	}
	disabled := &configstore.AuthConfig{IsEnabled: false}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:password"))
	validBody := `{"ids":["mcp-1","mcp-2"]}`

	for _, tc := range []struct {
		name          string
		authConfig    *configstore.AuthConfig
		noConfigStore bool
		whitelist     []string
		authorization string
		cookie        string
		body          string
		storeError    error
		wantStatus    int
		wantCallCount int
		wantError     string
	}{
		{name: "auth unconfigured", body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "auth unconfigured malformed body", body: `{`, wantStatus: fasthttp.StatusForbidden},
		{name: "auth disabled", authConfig: disabled, body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "auth disabled with credentials", authConfig: disabled, authorization: basic, body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "no config store", noConfigStore: true, body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "exact whitelist", authConfig: enabled, whitelist: []string{"/api/mcp-logs"}, body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "wildcard whitelist with credentials", authConfig: enabled, whitelist: []string{"/api/*"}, authorization: basic, body: validBody, wantStatus: fasthttp.StatusForbidden},
		{name: "no credentials", authConfig: enabled, body: validBody, wantStatus: fasthttp.StatusUnauthorized},
		{name: "invalid credentials", authConfig: enabled, authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:wrong")), body: validBody, wantStatus: fasthttp.StatusUnauthorized},
		{name: "invalid session", authConfig: enabled, cookie: "invalid-session", body: validBody, wantStatus: fasthttp.StatusUnauthorized},
		{name: "basic admin", authConfig: enabled, authorization: basic, body: validBody, wantStatus: fasthttp.StatusOK, wantCallCount: 1},
		{name: "bearer session admin", authConfig: enabled, authorization: "Bearer admin-session", body: validBody, wantStatus: fasthttp.StatusOK, wantCallCount: 1},
		{name: "cookie session admin", authConfig: enabled, cookie: "admin-session", body: validBody, wantStatus: fasthttp.StatusOK, wantCallCount: 1},
		{name: "authenticated malformed body", authConfig: enabled, authorization: basic, body: `{`, wantStatus: fasthttp.StatusBadRequest, wantError: "Invalid JSON"},
		{name: "authenticated empty IDs", authConfig: enabled, authorization: basic, body: `{"ids":[]}`, wantStatus: fasthttp.StatusBadRequest, wantError: "No log IDs provided"},
		{name: "authenticated storage failure", authConfig: enabled, authorization: basic, body: validBody, storeError: errors.New("storage unavailable"), wantStatus: fasthttp.StatusInternalServerError, wantCallCount: 1, wantError: "Failed to delete MCP tool logs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := &dashboardLogManager{deleteMCPError: tc.storeError}
			h := &LoggingHandler{logManager: manager, config: loggingTestConfig(t)}
			am := &AuthMiddleware{store: &mcpLogAuthStore{}}
			am.UpdateAuthConfig(tc.authConfig)
			am.UpdateWhitelistedRoutes(tc.whitelist)
			middleware := am.APIMiddleware()
			if tc.noConfigStore {
				middleware = AuthBypassedMiddleware(nil, tc.whitelist)
			}
			r := router.New()
			h.RegisterRoutes(r, middleware)
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodDelete)
			req.SetRequestURI("/api/mcp-logs")
			req.SetBodyString(tc.body)
			req.Header.Set("Authorization", tc.authorization)
			if tc.cookie != "" {
				req.Header.SetCookie("token", tc.cookie)
			}
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

			r.Handler(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, tc.wantCallCount, manager.deleteMCPCalls)
			if tc.wantStatus == fasthttp.StatusForbidden {
				require.Contains(t, string(ctx.Response.Body()), "requires an authenticated admin session")
			}
			if tc.wantError != "" {
				require.Contains(t, string(ctx.Response.Body()), tc.wantError)
			}
			if tc.wantCallCount != 0 {
				require.Equal(t, []string{"mcp-1", "mcp-2"}, manager.deleteMCPIDs)
			} else {
				require.Empty(t, manager.deleteMCPIDs)
			}
		})
	}
}

// staticMCPLogRedactionResolver records calls and returns a configured reveal result.
type staticMCPLogRedactionResolver struct {
	mapping *schemas.RedactionMapsByPhase
	err     error
	calls   int
}

// ResolveMCPLogRedactionMapping returns the configured test result.
func (r *staticMCPLogRedactionResolver) ResolveMCPLogRedactionMapping(_ *fasthttp.RequestCtx, _ *logstore.MCPToolLog) (*schemas.RedactionMapsByPhase, error) {
	r.calls++
	return r.mapping, r.err
}

// CreateUserAgentMapping implements the test double used by logging handler tests.
func (m *dashboardLogManager) CreateUserAgentMapping(ctx context.Context, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	return nil, nil
}

// DeleteUserAgentMapping implements the test double used by logging handler tests.
func (m *dashboardLogManager) DeleteUserAgentMapping(ctx context.Context, id string) error {
	return nil
}

// UpdateUserAgentMapping implements the test double used by logging handler tests.
func (m *dashboardLogManager) UpdateUserAgentMapping(ctx context.Context, id string, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	return nil, nil
}

// ListUserAgentMappings implements the test double used by logging handler tests.
func (m *dashboardLogManager) ListUserAgentMappings(ctx context.Context) ([]logstore.UserAgentMapping, error) {
	return nil, nil
}

// GetAvailableUserAgents implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableUserAgents(ctx context.Context, _ int, _ string) ([]string, error) {
	return nil, nil
}

// GetAvailableApps implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableApps(ctx context.Context, _ int, _ string) ([]string, error) {
	return nil, nil
}

// GetAvailableMCPApps implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPApps(ctx context.Context, _ int, _ string) ([]string, error) {
	return nil, nil
}

// GetAvailableMCPUserAgents implements the test double used by logging handler tests.
func (m *dashboardLogManager) GetAvailableMCPUserAgents(ctx context.Context, _ int, _ string) ([]string, error) {
	return nil, nil
}

// loggingTestConfig is the configuration a logging handler built in a test reads: a client config
// with every setting off, held by the live store, and no database stores.
func loggingTestConfig(t testing.TB) *lib.Config {
	return libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})
}

// noRedactedKeys is the redaction lookup for a listing that names no keys, which is what an empty
// search result produces.
type noRedactedKeys struct{}

// GetAllRedactedKeys implements the test double used by logging handler tests.
func (noRedactedKeys) GetAllRedactedKeys(ctx context.Context, ids []string) []schemas.Key { return nil }

// GetAllRedactedVirtualKeys implements the test double used by logging handler tests.
func (noRedactedKeys) GetAllRedactedVirtualKeys(ctx context.Context, ids []string) []tables.TableVirtualKey {
	return nil
}

// TestProjectFilterReachesEveryLogQuery pins that project_ids narrows each route that reads logs:
// the listing, the stats and every histogram, not just one of them. A filter that one route
// drops returns another project's traffic in a report that claims to be this one's.
func TestProjectFilterReachesEveryLogQuery(t *testing.T) {
	SetLogger(&mockLogger{})
	routes := []struct {
		name string
		uri  string
		call func(h *LoggingHandler, ctx *fasthttp.RequestCtx)
	}{
		{"list", "/api/logs?project_ids=proj-a,proj-b", (*LoggingHandler).getLogs},
		{"stats", "/api/logs/stats?project_ids=proj-a,proj-b", (*LoggingHandler).getLogsStats},
		{"histograms", "/api/logs/dashboard?project_ids=proj-a,proj-b", (*LoggingHandler).getDashboard},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			mgr := &dashboardLogManager{}
			h := &LoggingHandler{logManager: mgr, redactedKeysResolver: noRedactedKeys{}, config: loggingTestConfig(t)}
			var req fasthttp.Request
			req.SetRequestURI(route.uri)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

			route.call(h, ctx)

			if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
				t.Fatalf("expected 200, got %d: %s", got, ctx.Response.Body())
			}
			if got := mgr.lastLLMFilters.ProjectIDs; len(got) != 2 || got[0] != "proj-a" || got[1] != "proj-b" {
				t.Fatalf("expected the project filter to reach the store, got %#v", got)
			}
		})
	}
}

// TestFilterDataListsProjects pins that the filter dropdowns can offer projects: the dimension is
// known, served from the log manager, and answered under its own key.
func TestFilterDataListsProjects(t *testing.T) {
	SetLogger(&mockLogger{})
	mgr := &dashboardLogManager{projects: []loggingplugin.KeyPair{{ID: "proj-a", Name: "Atlas"}}}
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	var req fasthttp.Request
	// A search query bypasses the response cache, which a bare handler does not carry.
	req.SetRequestURI("/api/logs/filterdata?dimensions=projects&q=at")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)

	h.getAvailableFilterData(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", got, ctx.Response.Body())
	}
	var payload struct {
		Projects []loggingplugin.KeyPair `json:"projects"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &payload); err != nil {
		t.Fatalf("decode filterdata: %v", err)
	}
	if len(payload.Projects) != 1 || payload.Projects[0].ID != "proj-a" || payload.Projects[0].Name != "Atlas" {
		t.Fatalf("expected the project pair under \"projects\", got %s", ctx.Response.Body())
	}
}

// TestFilterDataListsModelRouters pins the logs filter's list of model routers: every router the
// logs name is offered once, under the name it has now, with a routing rule's earlier rows listed
// under the router they belong to, and one no router takes keeps the name it was logged under,
// marked as deleted, so its logs can still be filtered.
func TestFilterDataListsModelRouters(t *testing.T) {
	SetLogger(&mockLogger{})
	mgr := &dashboardLogManager{modelRouters: []loggingplugin.KeyPair{
		{ID: "tier-medium", Name: "Medium tier"},
		{ID: "tier-simple", Name: "Simple tier (old name)"},
		{ID: "support", Name: "Support (old name)"},
		{ID: "support", Name: "Support desk"},
		{ID: "old-promo", Name: "Old promo"},
		{ID: "promo", Name: "Promo"},
	}}
	h := &LoggingHandler{logManager: mgr, redactedKeysResolver: noRedactedKeys{}, config: routersMadeFromRules(t)}
	list := func(h *LoggingHandler) []loggingplugin.KeyPair {
		// A search query bypasses the response cache, which a bare handler does not carry.
		rc := serveLogs(t, "/api/logs/filterdata?dimensions=model_routers&q=e", h.getAvailableFilterData)
		var payload map[string][]loggingplugin.KeyPair
		require.NoError(t, json.Unmarshal(rc.Response.Body(), &payload))
		require.Contains(t, payload, "model_routers")
		require.NotContains(t, payload, "routing_rules", "routing rules are no longer a filter")
		return payload["model_routers"]
	}
	require.Equal(t, []loggingplugin.KeyPair{
		{ID: "tier-simple", Name: "Simple tier"},
		{ID: "support", Name: "Support desk"},
		{ID: "old-promo", Name: "Old promo (deleted)"},
		{ID: "promo", Name: "Promo"},
	}, list(h))

}

// TestCorrelationFilterParsing keeps scalar correlation filters identical across
// LLM list/stats/histogram and MCP list/stats/analytics endpoints.
func TestCorrelationFilterParsing(t *testing.T) {
	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/api/logs?agent_names=library-research,code-reviewer&session_id=session-1&agent_correlation_id=agent-1")

	llm := &logstore.SearchFilters{}
	parseAgentNamesFilter(&ctx, llm)
	llm.SessionID = strings.TrimSpace(string(ctx.QueryArgs().Peek("session_id")))
	parseAgentCorrelationIDFilter(&ctx, llm)
	if llm.SessionID != "session-1" || llm.AgentCorrelationID != "agent-1" || !reflect.DeepEqual(llm.AgentNames, []string{"library-research", "code-reviewer"}) {
		t.Fatalf("lost LLM correlation filters: %+v", llm)
	}
	if got := parseHistogramFilters(&ctx); got.SessionID != "session-1" || got.AgentCorrelationID != "agent-1" || !reflect.DeepEqual(got.AgentNames, llm.AgentNames) {
		t.Fatalf("lost LLM histogram correlation filters: %+v", got)
	}

	list, _, err := parseMCPFiltersAndPagination(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := parseMCPFilters(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	analytics, err := parseMCPHistogramFilters(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, filters := range []*logstore.MCPToolLogSearchFilters{list, stats, analytics} {
		if filters.SessionID != "session-1" || filters.AgentCorrelationID != "agent-1" || !reflect.DeepEqual(filters.AgentNames, llm.AgentNames) {
			t.Fatalf("lost MCP correlation filters: %+v", filters)
		}
	}
}

// TestMCPAttributionFilterParsing keeps detail-link filters identical across list and analytics endpoints.
func TestMCPAttributionFilterParsing(t *testing.T) {
	var ctx fasthttp.RequestCtx
	ctx.Request.SetRequestURI("/api/mcp-logs?user_ids=u1,u2&team_ids=t1&customer_ids=c1&business_unit_ids=b1&project_ids=p1&device_ids=d1")
	list, _, err := parseMCPFiltersAndPagination(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := parseMCPFilters(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	histogram, err := parseMCPHistogramFilters(&ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, filters := range []*logstore.MCPToolLogSearchFilters{list, stats, histogram} {
		if !reflect.DeepEqual(filters.UserIDs, []string{"u1", "u2"}) || !reflect.DeepEqual(filters.TeamIDs, []string{"t1"}) || !reflect.DeepEqual(filters.CustomerIDs, []string{"c1"}) || !reflect.DeepEqual(filters.BusinessUnitIDs, []string{"b1"}) || !reflect.DeepEqual(filters.ProjectIDs, []string{"p1"}) || !reflect.DeepEqual(filters.DeviceIDs, []string{"d1"}) {
			t.Fatalf("lost attribution filters: %+v", filters)
		}
	}
}

// namedRedactedKeys is a redaction lookup holding a fixed name per id, which
// records every id list it was asked for.
type namedRedactedKeys struct {
	keys, vks map[string]string
	calls     *[][]string
}

// record notes the id list of one lookup.
func (n namedRedactedKeys) record(ids []string) {
	if n.calls != nil {
		*n.calls = append(*n.calls, append([]string(nil), ids...))
	}
}

// GetAllRedactedKeys returns the known provider keys among ids.
func (n namedRedactedKeys) GetAllRedactedKeys(ctx context.Context, ids []string) []schemas.Key {
	n.record(ids)
	var out []schemas.Key
	for _, id := range ids {
		if name, ok := n.keys[id]; ok {
			out = append(out, schemas.Key{ID: id, Name: name})
		}
	}
	return out
}

// GetAllRedactedVirtualKeys returns the known virtual keys among ids.
func (n namedRedactedKeys) GetAllRedactedVirtualKeys(ctx context.Context, ids []string) []tables.TableVirtualKey {
	n.record(ids)
	var out []tables.TableVirtualKey
	for _, id := range ids {
		if name, ok := n.vks[id]; ok {
			out = append(out, tables.TableVirtualKey{ID: id, Name: name})
		}
	}
	return out
}

// rankingNameStore serves team and customer names by id, the way RDBConfigStore does.
type rankingNameStore struct {
	configstore.ConfigStore
	teams, customers map[string]string
}

// GetRedactedTeams returns the known teams among ids.
func (s rankingNameStore) GetRedactedTeams(ctx context.Context, ids []string) ([]tables.TableTeam, error) {
	var out []tables.TableTeam
	for _, id := range ids {
		if name, ok := s.teams[id]; ok {
			out = append(out, tables.TableTeam{ID: id, Name: name})
		}
	}
	return out, nil
}

// GetRedactedCustomers returns the known customers among ids.
func (s rankingNameStore) GetRedactedCustomers(ctx context.Context, ids []string) ([]tables.TableCustomer, error) {
	var out []tables.TableCustomer
	for _, id := range ids {
		if name, ok := s.customers[id]; ok {
			out = append(out, tables.TableCustomer{ID: id, Name: name})
		}
	}
	return out, nil
}

// rankingRows builds ranking rows from alternating id, name pairs.
func rankingRows(pairs ...string) []logstore.DimensionRankingWithTrend {
	var rows []logstore.DimensionRankingWithTrend
	for i := 0; i+1 < len(pairs); i += 2 {
		rows = append(rows, logstore.DimensionRankingWithTrend{DimensionRankingEntry: logstore.DimensionRankingEntry{ID: pairs[i], Name: pairs[i+1]}})
	}
	return rows
}

// rankingNames maps each row's id to its name.
func rankingNames(res *logstore.DimensionRankingResult) map[string]string {
	out := map[string]string{}
	for _, r := range res.Rankings {
		out[r.ID] = r.Name
	}
	return out
}

// TestApplyCurrentRankingNames pins that ranked entities show their current
// config name (a rename shows at once), that a deleted entity keeps the name
// the log store found, that the Unassigned bucket and id-is-name dimensions are
// untouched, that an enterprise-registered resolver is used for its dimension,
// and that no lookup is ever made with an empty list or the Unassigned id.
func TestApplyCurrentRankingNames(t *testing.T) {
	SetLogger(&mockLogger{})
	var calls [][]string
	h := &LoggingHandler{
		redactedKeysResolver: namedRedactedKeys{
			keys:  map[string]string{"key-1": "Key Now"},
			vks:   map[string]string{"vk-1": "VK Now"},
			calls: &calls,
		},
		config: &lib.Config{ConfigStore: rankingNameStore{
			teams:     map[string]string{"team-1": "Team Now"},
			customers: map[string]string{"cust-1": "Customer Now"},
		}},
	}
	RegisterRankingNameResolver(logstore.RankingDimensionUser, func(ctx context.Context, ids []string) (map[string]string, error) {
		return map[string]string{"user-1": "Alice"}, nil
	})
	t.Cleanup(func() { RegisterRankingNameResolver(logstore.RankingDimensionUser, nil) })

	cases := []struct {
		dim  logstore.RankingDimension
		rows []logstore.DimensionRankingWithTrend
		want map[string]string
	}{
		{logstore.RankingDimensionVirtualKey, rankingRows("vk-1", "VK Old", "vk-gone", "VK Deleted", "unassigned", "Unassigned"),
			map[string]string{"vk-1": "VK Now", "vk-gone": "VK Deleted", "unassigned": "Unassigned"}},
		{logstore.RankingDimensionTeam, rankingRows("team-1", "Team Old", "team-gone", "Team Deleted"),
			map[string]string{"team-1": "Team Now", "team-gone": "Team Deleted"}},
		{logstore.RankingDimensionCustomer, rankingRows("cust-1", "Customer Old"), map[string]string{"cust-1": "Customer Now"}},
		{logstore.RankingDimensionSelectedKey, rankingRows("key-1", "Key Old"), map[string]string{"key-1": "Key Now"}},
		{logstore.RankingDimensionUser, rankingRows("user-1", "alice-old"), map[string]string{"user-1": "Alice"}},
		{logstore.RankingDimensionProject, rankingRows("proj-1", "Project From Logs"), map[string]string{"proj-1": "Project From Logs"}},
		{logstore.RankingDimensionApp, rankingRows("claude-code", "claude-code"), map[string]string{"claude-code": "claude-code"}},
	}
	for _, tc := range cases {
		t.Run(string(tc.dim), func(t *testing.T) {
			res := &logstore.DimensionRankingResult{Dimension: tc.dim, Rankings: tc.rows}
			h.applyCurrentRankingNames(context.Background(), res)
			require.Equal(t, tc.want, rankingNames(res))
		})
	}
	for _, ids := range calls {
		require.NotEmpty(t, ids, "a lookup with an empty id list returns every row")
		require.NotContains(t, ids, "unassigned", "the Unassigned bucket is not an entity")
	}
}

// TestRankingEndpointsShowCurrentNames pins the wiring: both the rankings
// endpoint and the dashboard return the current config name for a renamed key.
func TestRankingEndpointsShowCurrentNames(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, route := range []struct {
		uri  string
		call func(h *LoggingHandler, ctx *fasthttp.RequestCtx)
	}{
		{"/api/logs/rankings/by-dimension?dimension=virtual_key", (*LoggingHandler).getDimensionRankings},
		{"/api/logs/dashboard", (*LoggingHandler).getDashboard},
	} {
		t.Run(route.uri, func(t *testing.T) {
			mgr := &dashboardLogManager{rankings: map[logstore.RankingDimension][]logstore.DimensionRankingWithTrend{
				logstore.RankingDimensionVirtualKey: rankingRows("vk-1", "VK Old"),
			}}
			h := &LoggingHandler{logManager: mgr, redactedKeysResolver: namedRedactedKeys{vks: map[string]string{"vk-1": "VK Now"}}, config: loggingTestConfig(t)}
			var req fasthttp.Request
			req.SetRequestURI(route.uri)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
			route.call(h, ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Contains(t, string(ctx.Response.Body()), `"VK Now"`)
			require.NotContains(t, string(ctx.Response.Body()), `"VK Old"`)
		})
	}
}

// TestApplyCurrentRankingNamesBatchesLookups pins that an uncapped ranking
// (all=true) resolves names in bounded batches: the provider-key and
// virtual key lookups bind one parameter per id, so one call over every
// ranked id could exceed the database's bind-parameter limit and silently
// leave every row on its logged name.
func TestApplyCurrentRankingNamesBatchesLookups(t *testing.T) {
	SetLogger(&mockLogger{})
	var batches []int
	RegisterRankingNameResolver(logstore.RankingDimensionVirtualKey, func(ctx context.Context, ids []string) (map[string]string, error) {
		batches = append(batches, len(ids))
		names := make(map[string]string, len(ids))
		for _, id := range ids {
			names[id] = "now-" + id
		}
		return names, nil
	})
	t.Cleanup(func() { RegisterRankingNameResolver(logstore.RankingDimensionVirtualKey, nil) })

	const n = 2500
	pairs := make([]string, 0, 2*n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("vk-%04d", i)
		pairs = append(pairs, id, "old-"+id)
	}
	res := &logstore.DimensionRankingResult{Dimension: logstore.RankingDimensionVirtualKey, Rankings: rankingRows(pairs...)}
	(&LoggingHandler{config: loggingTestConfig(t)}).applyCurrentRankingNames(context.Background(), res)

	require.Len(t, batches, 3, "2,500 ids must be resolved in three batches")
	for _, size := range batches {
		require.LessOrEqual(t, size, 1000)
	}
	for _, row := range res.Rankings {
		require.Equal(t, "now-"+row.ID, row.Name)
	}
}

// racingDropManager simulates a maintenance-window drop landing between the
// handler's two counter reads: every read bumps both counters after answering.
type racingDropManager struct {
	dashboardLogManager
	total, maintenance int64
}

func (m *racingDropManager) GetDroppedRequests(context.Context) int64 {
	v := m.total
	m.total++
	m.maintenance++
	return v
}

func (m *racingDropManager) GetDroppedDuringMaintenance(context.Context) int64 {
	v := m.maintenance
	m.total++
	m.maintenance++
	return v
}

// TestGetDroppedRequestsMaintenanceSubsetNeverExceedsTotal pins the response
// invariant dropped_during_maintenance <= dropped_requests even when a drop is
// counted between the two reads.
func TestGetDroppedRequestsMaintenanceSubsetNeverExceedsTotal(t *testing.T) {
	h := &LoggingHandler{logManager: &racingDropManager{}, config: loggingTestConfig(t)}
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodGet)
	req.SetRequestURI("/api/logs/dropped")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	h.getDroppedRequests(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	var body map[string]int64
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	total, maintenance := body["dropped_requests"], body["dropped_during_maintenance"]
	if maintenance > total {
		t.Fatalf("dropped_during_maintenance (%d) exceeds dropped_requests (%d): the subset must be read first", maintenance, total)
	}
}

func TestFindRedactedKeyDeletedSuffix(t *testing.T) {
	existing := []schemas.Key{{ID: "k1", Name: "current-name"}}
	tests := []struct {
		name        string
		keys        []schemas.Key
		id          string
		object      string
		passthrough bool
		stream      bool
		want        string
	}{
		{name: "existing key uses current name", keys: existing, id: "k1", object: "chat.completion", want: "current-name"},
		{name: "existing key on passthrough uses current name", keys: existing, id: "k1", object: string(schemas.PassthroughRequest), want: "current-name"},
		{name: "existing key on inferred passthrough uses current name", keys: existing, id: "k1", object: "chat.completion", passthrough: true, want: "current-name"},
		{name: "missing key is marked deleted", keys: existing, id: "k2", object: "chat.completion", want: "logged-name (deleted)"},
		{name: "missing key with empty lookup is marked deleted", keys: nil, id: "k2", object: "chat.completion", want: "logged-name (deleted)"},
		{name: "missing key on passthrough is not marked deleted", keys: existing, id: "k2", object: string(schemas.PassthroughRequest), want: "logged-name"},
		{name: "missing key on passthrough stream is not marked deleted", keys: nil, id: "k2", object: string(schemas.PassthroughStreamRequest), want: "logged-name"},
		{name: "missing key on inferred passthrough is not marked deleted", keys: existing, id: "k2", object: "chat.completion", passthrough: true, want: "logged-name"},
		{name: "missing key on inferred passthrough stream is not marked deleted", keys: nil, id: "k2", object: "chat.completion.chunk", passthrough: true, stream: true, want: "logged-name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := &logstore.Log{SelectedKeyID: tt.id, SelectedKeyName: "logged-name", Object: tt.object, IsPassthrough: tt.passthrough, Stream: tt.stream}
			got := findRedactedKey(tt.keys, log)
			if got.ID != tt.id || got.Name != tt.want {
				t.Fatalf("findRedactedKey() = {%q, %q}, want {%q, %q}", got.ID, got.Name, tt.id, tt.want)
			}
		})
	}
}

func TestParseBucketSizeOverride(t *testing.T) {
	end := time.Date(2026, 10, 19, 14, 5, 0, 0, time.UTC)
	week := end.Add(-7 * 24 * time.Hour)
	after := end.Add(time.Hour)
	// An aligned start and 5000 ten-minute buckets, with the end halfway into the last one.
	capStart := end.Add(-(4999*600 + 300) * time.Second)
	overCapStart := capStart.Add(-600 * time.Second)
	cases := []struct {
		name    string
		raw     string
		start   *time.Time
		want    int64
		wantErr bool
	}{
		{name: "empty value", raw: "", start: &week, wantErr: true},
		{name: "reversed window", raw: "600", start: &after, wantErr: true},
		{name: "exactly the bucket cap", raw: "600", start: &capStart, want: 600},
		{name: "one bucket over the cap", raw: "600", start: &overCapStart, wantErr: true},
		{name: "ten minutes", raw: "600", start: &week, want: 600},
		{name: "three hours", raw: "10800", start: &week, want: 10800},
		{name: "not a number", raw: "abc", start: &week, wantErr: true},
		{name: "below a minute", raw: "30", start: &week, wantErr: true},
		{name: "does not divide an hour", raw: "420", start: &week, wantErr: true},
		{name: "not whole hours", raw: "5400", start: &week, wantErr: true},
		{name: "too many buckets", raw: "60", start: &week, wantErr: true},
		{name: "no window", raw: "3600", start: nil, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var endPtr *time.Time
			if tc.start != nil {
				endPtr = &end
			}
			got, err := parseBucketSizeOverride(tc.raw, tc.start, endPtr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %d", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

// GET /api/logs/{id}/trace returns the chain behind any hop of a request, and
// 404 for a row the caller cannot load.
func TestGetLogTrace(t *testing.T) {
	SetLogger(&mockLogger{})
	ts := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	hop := logstore.Log{ID: "hop", Timestamp: ts, Provider: "anthropic", Status: "success", FallbackIndex: 1, ParentRequestID: new("root")}
	mgr := &dashboardLogManager{
		logs: map[string]*logstore.Log{
			"root": {ID: "root", Timestamp: ts, Provider: "openai", Status: "error"},
			"hop":  &hop,
		},
		searchLogs: []logstore.Log{hop},
	}
	h := &LoggingHandler{logManager: mgr, config: loggingTestConfig(t)}
	r := router.New()
	h.RegisterRoutes(r)

	get := func(path string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.SetRequestURI(path)
		ctx := initCtx(&req)
		r.Handler(ctx)
		return ctx
	}

	ctx := get("/api/logs/hop/trace")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var trace logstore.RequestTrace
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &trace))
	require.Equal(t, "root", trace.RootID)
	require.Equal(t, 2, trace.ChainLength)
	require.Equal(t, "success", trace.FinalStatus)
	require.Equal(t, "root", mgr.lastLLMFilters.ParentRequestID)

	ctx = get("/api/logs/missing/trace")
	require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	// The plain log route is still the log, not its trace.
	ctx = get("/api/logs/root")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.NotContains(t, string(ctx.Response.Body()), "chain_length")
}

// recordingLogSearch is a LogSearcher that records what the route asked for
// and answers with a fixed result or error.
type recordingLogSearch struct {
	queries []string
	filters *logstore.SearchFilters
	limit   int
	hidden  any
	result  warp.SemanticSearchResult
	err     error
}

func (s *recordingLogSearch) SearchLogs(ctx context.Context, queries []string, filters *logstore.SearchFilters, limit int) (warp.SemanticSearchResult, error) {
	s.queries, s.filters, s.limit = queries, filters, limit
	s.hidden = ctx.Value(logstore.HiddenRequestTypesContextKey)
	return s.result, s.err
}

// GET /api/logs/search passes every phrasing, the standard log filters, the
// limit and the hidden request types to the search, and maps its refusals.
func TestSearchLogs(t *testing.T) {
	SetLogger(&mockLogger{})
	search := &recordingLogSearch{result: warp.SemanticSearchResult{Rows: []warp.SemanticSearchRow{{Score: 0.71}}, Returned: 1, Threshold: 0.3}}
	h := &LoggingHandler{
		logManager: &dashboardLogManager{},
		config:     libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{HiddenRequestTypes: []string{"embedding"}}}),
	}
	r := router.New()
	h.RegisterRoutes(r)
	get := func(path string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.SetRequestURI(path)
		ctx := initCtx(&req)
		r.Handler(ctx)
		return ctx
	}

	ctx := get("/api/logs/search?query=refunds")
	require.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode(), "no search wired")

	h.SetLogSearch(search)
	ctx = get("/api/logs/search?query=refund+requests&query=money+back&providers=openai,anthropic&team_ids=team-1&limit=7")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, []string{"refund requests", "money back"}, search.queries)
	require.Equal(t, []string{"openai", "anthropic"}, search.filters.Providers)
	require.Equal(t, []string{"team-1"}, search.filters.TeamIDs)
	require.Equal(t, 7, search.limit)
	require.Equal(t, []string{"embedding"}, search.hidden, "hidden request types apply as on every log read")
	var result warp.SemanticSearchResult
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &result))
	require.Equal(t, 1, result.Returned)
	require.InDelta(t, 0.3, result.Threshold, 1e-9)

	// routing_rule_ids is no longer a filter, and the search does not filter on a model router:
	// a filter that would be dropped is refused instead.
	for _, bad := range []string{"limit=0", "limit=26", "limit=many", "routing_rule_ids=premium", "model_router_ids=premium"} {
		ctx = get("/api/logs/search?query=refunds&" + bad)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), bad)
	}

	search.err = fmt.Errorf("checked: %w", warp.ErrInvalidSearchQuery)
	ctx = get("/api/logs/search")
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())

	search.err = warp.ErrUnavailable
	ctx = get("/api/logs/search?query=refunds")
	require.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode())
	require.Contains(t, string(ctx.Response.Body()), "Warp enabled")

	// Any other failure is a 500 that names no internals: the cause is logged, not sent.
	search.err = errors.New("dial tcp 10.0.0.7:8080: weaviate refused")
	ctx = get("/api/logs/search?query=refunds")
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), "10.0.0.7")
	require.Contains(t, string(ctx.Response.Body()), "semantic log search failed")
}

// GET /api/logs/search refuses a malformed or unsupported request with 400
// before any search runs, and before checking whether search is available, so
// a bad request reads the same whether or not Warp is on.
func TestSearchLogsRefusesBadRequestsBeforeSearching(t *testing.T) {
	SetLogger(&mockLogger{})
	h := &LoggingHandler{logManager: &dashboardLogManager{}, config: libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})}
	r := router.New()
	h.RegisterRoutes(r)
	get := func(path string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.SetRequestURI(path)
		ctx := initCtx(&req)
		r.Handler(ctx)
		return ctx
	}
	bad := []string{
		"",
		"query=a&query=b&query=c&query=d&query=e&query=f",
		"query=a&query=a&query=a&query=a&query=a&query=a",
		"query=refunds&roots_only=true",
		"query=refunds&group_sessions=true",
		"query=refunds&roots_only=maybe",
		"query=refunds&fallback_hops_only=true",
		"query=refunds&fallback_hops_only=maybe",
		"query=refunds&topic_ids=,,",
		"query=refunds&providers=,",
		"query=refunds&virtual_key_ids=%20,%20",
		"query=refunds&cache_hit_types=,,",
		"query=refunds&user_agents=%5B%5D",
		"query=refunds&apps=,",
		"query=refunds&metadata_=prod",
		"query=refunds&metadata_env=",
		"query=refunds&metadata_env=%5B%5D",
		"query=refunds&metadata_env=%5B%22%22%5D",
		"query=refunds&max_cost=100&max_cost=1",
		"query=refunds&providers=openai&providers=anthropic",
		"query=refunds&start_time=2026-10-01T00:00:00Z&start_time=2026-11-01T00:00:00Z",
		"query=refunds&max_cost=abc",
		"query=refunds&min_cost=abc",
		"query=refunds&min_latency=fast",
		"query=refunds&max_latency=slow",
		"query=refunds&start_time=yesterday",
		"query=refunds&end_time=2026-13-01",
		"query=refunds&min_tokens=many",
		"query=refunds&max_tokens=1.5",
		"query=refunds&missing_cost_only=maybe",
		"query=refunds&safeguard_classifier_only=maybe",
		"query=refunds&period=last_quarter",
		"query=refunds&min_latency=NaN",
		"query=refunds&max_latency=nan",
		"query=refunds&min_cost=NaN",
		"query=refunds&max_cost=NaN",
		"query=refunds&error_types=timeout",
		"query=refunds&error_codes=429",
		"query=refunds&status_codes=500",
		"query=refunds&realtime_input_item_id=item-1",
	}
	for _, query := range bad {
		ctx := get("/api/logs/search?" + query)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "no search wired, %q: %s", query, ctx.Response.Body())
	}
	search := &recordingLogSearch{}
	h.SetLogSearch(search)
	for _, query := range bad {
		search.queries = nil
		ctx := get("/api/logs/search?" + query)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%q: %s", query, ctx.Response.Body())
		require.Nil(t, search.queries, "%q reached the search", query)
	}
	// Infinity is a bound, not a malformed value: an open-ended range stays accepted.
	for _, query := range []string{"query=refunds&max_latency=Inf", "query=refunds&min_cost=-Inf", "query=refunds&max_cost=%2BInf", "query=refunds&min_latency=-inf"} {
		ctx := get("/api/logs/search?" + query)
		require.NotEqual(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%q: %s", query, ctx.Response.Body())
	}
	// A metadata_<key> filter is one the route reads, so it reaches the search
	// validator and its specific refusal, not the unknown-parameter one.
	ctx := get("/api/logs/search?query=refunds&metadata_env=prod")
	require.Contains(t, string(ctx.Response.Body()), "cannot filter on metadata_filters")
	// query is repeatable by design, one phrasing each.
	ctx = get("/api/logs/search?query=refunds&query=money+back")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	ctx = get("/api/logs/search?query=refunds&error_types=timeout")
	require.Contains(t, string(ctx.Response.Body()), "error_types is not a filter semantic log search can apply")
	ctx = get("/api/logs/search?query=refunds&max_cost=0.5&start_time=2026-10-01T00:00:00Z&roots_only=false")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	// A recognised period still searches; the strict checks only refuse what would be dropped.
	ctx = get("/api/logs/search?query=refunds&period=7d&timezone=Not/AZone")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.NotNil(t, search.filters.StartTime)
	ctx = get("/api/logs/search?query=refunds&max_cost=0.5&start_time=2026-10-01T00:00:00Z&roots_only=false")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.InDelta(t, 0.5, *search.filters.MaxCost, 1e-9)
	require.NotNil(t, search.filters.StartTime)
	ctx = get("/api/logs/search?query=refunds&safeguard_classifier_only=true")
	require.Contains(t, string(ctx.Response.Body()), "cannot filter on safeguard_classifier_only")
}

// BenchmarkSearchLogs measures the route's own cost around a search: parsing
// and checking the request, the call, and writing the result. The search is a
// fake, so embedding and vector latency are left out.
func BenchmarkSearchLogs(b *testing.B) {
	SetLogger(&mockLogger{})
	h := &LoggingHandler{logManager: &dashboardLogManager{}, config: libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})}
	h.SetLogSearch(&recordingLogSearch{result: warp.SemanticSearchResult{Rows: []warp.SemanticSearchRow{{Score: 0.71}}, Returned: 1, Threshold: 0.3}})
	var req fasthttp.Request
	req.SetRequestURI("/api/logs/search?query=refund+requests&query=money+back&providers=openai&max_cost=0.5&start_time=2026-10-01T00:00:00Z&limit=7")
	b.ReportAllocs()
	for b.Loop() {
		ctx := initCtx(&req)
		h.searchLogs(ctx)
	}
}

// withFilterDataCaches gives a hand-built logging handler the filter-data caches NewLoggingHandler
// builds, over a new live store.
func withFilterDataCaches(t testing.TB, h *LoggingHandler) *LoggingHandler {
	t.Helper()
	live := liveStoreForTest(t)
	var err error
	h.filterDataCache, err = newFilterDataCache(live, logsFilterDataTable)
	require.NoError(t, err)
	h.mcpFilterDataCache, err = newFilterDataCache(live, mcpLogsFilterDataTable)
	require.NoError(t, err)
	return h
}

// TestFilterDataCacheSingleFlightKeepsNothingIdle pins the cache's behaviour: a request that misses
// holds the key until it stores or releases, a request waiting on it is then served the stored
// response, and once nobody holds a key its lock is gone (it used to stay for the life of the
// process).
func TestFilterDataCacheSingleFlightKeepsNothingIdle(t *testing.T) {
	cache, err := newFilterDataCache(liveStoreForTest(t), logsFilterDataTable)
	require.NoError(t, err)

	leader, _, hit := cache.load("k")
	require.False(t, hit)
	served := make(chan map[string]interface{})
	go func() {
		_, payload, ok := cache.load("k")
		if !ok {
			served <- nil
			return
		}
		served <- payload
	}()
	// Store only once the second caller holds the key too, so it is waiting on
	// the leader's lock rather than arriving after the store.
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		build := cache.builds["k"]
		return build != nil && build.refs == 2
	}, 5*time.Second, time.Millisecond, "the second caller never waited on the key")
	cache.store(leader, map[string]interface{}{"models": []string{"m"}})
	got := <-served
	require.Equal(t, map[string]interface{}{"models": []string{"m"}}, got, "the waiter must be served the leader's response")

	failed, _, hit := cache.load("other")
	require.False(t, hit)
	cache.release(failed)
	_, _, hit = cache.load("other")
	require.False(t, hit, "a released miss stores nothing")

	cache.mu.Lock()
	defer cache.mu.Unlock()
	require.Len(t, cache.builds, 1, "only the key still held keeps a lock")
}

// A merged rule can have traffic only before the upgrade. It still contributes
// to the comparison even when the current window contains just the router.
func TestRouterRankingIncludesPreviousOnlyRules(t *testing.T) {
	ctx := context.Background()
	live := routersMadeFromRules(t).LiveStore
	store, db := routerRankingStore(t)
	mgr := &dashboardLogManager{rankingStore: store}
	start := time.Now().UTC().Truncate(time.Hour)
	end := start.Add(time.Hour)
	for _, r := range []struct {
		id      string
		cost    float64
		tokens  int
		current bool
	}{
		{"tier-simple", 10, 10, false}, {"tier-medium", 90, 90, false}, {"tier-simple", 100, 50, true},
	} {
		at := start.Add(-time.Minute)
		var rule, router any = r.id, nil
		if r.current {
			at = start.Add(time.Minute)
			rule, router = nil, r.id
		}
		require.NoError(t, db.Exec(`INSERT INTO logs (id, timestamp, created_at, object_type, provider, model, status, routing_rule_id, model_router_id, total_tokens, cost)
     VALUES (?, ?, ?, 'chat_completion', 'openai', 'm', 'success', ?, ?, ?, ?)`, fmt.Sprintf("%s-%t", r.id, r.current), at, at, rule, router, r.tokens, r.cost).Error)
	}
	filters := WithRouterRules(live, &logstore.SearchFilters{StartTime: &start, EndTime: &end, ModelRouterIDs: []string{"tier-simple"}})
	rank := func(ctx context.Context) *logstore.DimensionRankingResult {
		ranked, err := rankModelRouters(ctx, mgr, live, filters)
		require.NoError(t, err)
		return ranked
	}
	ranked := rank(ctx)
	require.Len(t, ranked.Rankings, 1)
	row := ranked.Rankings[0]
	require.Equal(t, "tier-simple", row.ID)
	require.Equal(t, 100.0, row.TotalCost)
	require.Equal(t, -50.0, row.Trend.RequestsTrend)
	require.Equal(t, schemas.Ptr(-50.0), row.Trend.TokensTrend)
	require.Equal(t, schemas.Ptr(0.0), row.Trend.CostTrend)

	scoped := queryscope.WithDimensionScope(ctx, func(col string) ([]string, bool) {
		return []string{"tier-simple"}, col == logstore.ModelRouterOrRuleID
	})
	visible := rank(scoped)
	require.Len(t, visible.Rankings, 1)
	require.Zero(t, visible.Rankings[0].Trend.RequestsTrend, "the previous period respects the same dimension scope")
}

func TestRouterRankingKeepsStoreLimitWithoutMergedIDs(t *testing.T) {
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	router := &registry.ModelRouter{Router: configstore.ModelRouter{
		ID: "support", Meta: &tables.ModelRouterMeta{RoutingRuleIDs: []string{"support"}},
	}}
	require.NoError(t, live.LoadRecords(t.Context(), []livestore.Record{livestore.Rec(live.Collections.ModelRouters, router)}))
	mgr := &dashboardLogManager{}
	filters := &logstore.SearchFilters{RankingLimit: schemas.Ptr(3)}
	_, err = rankModelRouters(t.Context(), mgr, live, filters)
	require.NoError(t, err)
	require.Equal(t, filters.RankingLimit, mgr.lastRankingFilters.RankingLimit)
}

// BenchmarkRankModelRouters isolates the work around the log manager. The
// manager returns no rows so the benchmark excludes SQL and result handling.
func BenchmarkRankModelRouters(b *testing.B) {
	for _, merged := range []bool{false, true} {
		b.Run(fmt.Sprintf("merged=%t", merged), func(b *testing.B) {
			live, err := livestore.New()
			require.NoError(b, err)
			defer live.Close()
			var records []livestore.Record
			for i := range 1000 {
				r := configstore.ModelRouter{ID: fmt.Sprintf("router-%d", i)}
				if merged && i == 0 {
					r.Meta = &tables.ModelRouterMeta{RoutingRuleIDs: []string{r.ID, "old-rule"}}
				}
				records = append(records, livestore.Rec(live.Collections.ModelRouters, &registry.ModelRouter{Router: r}))
			}
			ctx := b.Context()
			require.NoError(b, live.LoadRecords(ctx, records))
			mgr, filters := &dashboardLogManager{}, &logstore.SearchFilters{}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := rankModelRouters(ctx, mgr, live, filters); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
