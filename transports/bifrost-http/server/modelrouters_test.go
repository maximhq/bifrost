package server

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestModelRouterReloadsReadTheStoredRouter pins that serving a router after a
// change reads it as stored, not as the editor can see it. An editor who moves
// a router's routing out of their own scope can no longer see it, and a read on
// their context would fail and leave the gateway serving the old routing. The
// caller's context here carries a query scope that hides every row, as a
// data access policy hides a router outside the caller's scope. The
// zero-value plugin serves no router, so it answers ErrNotFound itself; what
// matters is that the read got past the store to it.
func TestModelRouterReloadsReadTheStoredRouter(t *testing.T) {
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	router := &configstore.ModelRouter{ID: "support", Name: "Support", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"api"}, ComplexKeywords: []string{"tradeoffs"},
		},
	}}
	require.NoError(t, config.ConfigStore.CreateModelRouter(ctx, router))
	scopeID := "team-b"
	require.NoError(t, config.ConfigStore.SetModelRouterRouting(ctx, "support", configstore.ModelRouterRouting{Enabled: true, Scope: "team", ScopeID: &scopeID}))
	plugins := []schemas.BasePlugin{&routing.RoutingPlugin{}}
	config.BasePlugins.Store(&plugins)
	server := &BifrostHTTPServer{Config: config}
	require.NoError(t, config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindModelRouter, ID: "support"}}), "memory holds the router before its reload")
	callerCtx := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB { return db.Where("1 = 0") })
	_, err := config.ConfigStore.GetModelRouter(callerCtx, "support")
	require.ErrorIs(t, err, configstore.ErrNotFound, "the caller cannot see the router")

	for name, reload := range map[string]func(context.Context, string, ...livestore.RefreshOption) error{
		"targets": server.ReloadModelRouterTargets,
		"routing": server.ReloadModelRouterRouting,
	} {
		t.Run(name, func(t *testing.T) {
			err := reload(callerCtx, "support")
			require.ErrorIs(t, err, configstore.ErrNotFound, "the zero-value plugin serves no router")
			assert.NotContains(t, err.Error(), "config store", "the stored router was read")
			record, ok := config.LiveStore.Collections.ModelRouters.Get("support")
			require.True(t, ok)
			require.NotNil(t, record.Router.Routing)
			assert.Equal(t, "team", record.Router.Routing.Scope)
		})
	}
}

// TestConditionalRouterTargetsReloadThroughTheServer pins that saving a
// conditional router's targets reloads them through the real server and plugin.
// A conditional router has no classifier, so it is served from its record alone;
// the reload succeeds and memory holds the targets as saved. A router the store
// does not hold is still not found.
func TestConditionalRouterTargetsReloadThroughTheServer(t *testing.T) {
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	router := &configstore.ModelRouter{ID: "eu-azure", Name: "EU to Azure", Mode: tables.ModelRouterModeConditional}
	require.NoError(t, config.ConfigStore.CreateModelRouter(ctx, router))
	plugin, err := routing.Init(ctx, &routing.Config{}, noopTestLogger{}, config.ConfigStore, config.LiveStore, unusedGovernance{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Cleanup() })
	plugins := []schemas.BasePlugin{plugin}
	config.BasePlugins.Store(&plugins)
	server := &BifrostHTTPServer{Config: config}
	require.NoError(t, server.ReloadModelRouter(ctx, "eu-azure"))

	targets := []tables.TableModelRouterTarget{{Provider: schemas.Ptr("openai"), Model: schemas.Ptr("gpt-4o"), Weight: 1}}
	require.NoError(t, config.ConfigStore.SetModelRouterTargets(ctx, "eu-azure", targets))
	require.NoError(t, server.ReloadModelRouterTargets(ctx, "eu-azure"), "a conditional router is served without a classifier")
	record, ok := config.LiveStore.Collections.ModelRouters.Get("eu-azure")
	require.True(t, ok)
	require.Len(t, record.Router.Targets, 1)
	require.NotNil(t, record.Router.Targets[0].Model)
	assert.Equal(t, "gpt-4o", *record.Router.Targets[0].Model, "memory holds the targets as saved")

	assert.ErrorIs(t, server.ReloadModelRouterTargets(ctx, "missing"), configstore.ErrNotFound)
}

// modelRouterServer returns a server with no routers and a routing plugin over a governance plugin
// that holds no grant, so a request is routed by the global routers alone.
func modelRouterServer(t *testing.T) (*BifrostHTTPServer, *routing.RoutingPlugin) {
	t.Helper()
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	gov, err := governance.Init(ctx, nil, noopTestLogger{}, nil, config.LiveStore, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gov.Cleanup() })
	plugin, err := routing.Init(ctx, &routing.Config{}, noopTestLogger{}, config.ConfigStore, config.LiveStore, gov)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Cleanup() })
	plugins := []schemas.BasePlugin{plugin}
	config.BasePlugins.Store(&plugins)
	return &BifrostHTTPServer{Config: config}, plugin
}

// TestAModelRouterReloadServesAnEditItsNodeMissed checks that a reload meant for one part of a
// router also serves an edit of another part this node never followed. The reload reads the whole
// row, so the record shows that edit as followed and nothing later would serve it. It covers a
// targets reload after a missed routing edit, a routing reload after a missed classifier edit, and
// either reload of a router this node never heard of.
func TestAModelRouterReloadServesAnEditItsNodeMissed(t *testing.T) {
	ctx := context.Background()
	serve := func(t *testing.T) (*BifrostHTTPServer, *routing.RoutingPlugin) {
		t.Helper()
		server, plugin := modelRouterServer(t)
		require.NoError(t, server.Config.ConfigStore.CreateModelRouter(ctx, &configstore.ModelRouter{ID: "eu-azure", Name: "EU to Azure", Mode: tables.ModelRouterModeConditional}))
		return server, plugin
	}
	route := func(t *testing.T, plugin *routing.RoutingPlugin) string {
		t.Helper()
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}}
		reqCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		reqCtx.SetGrant(grant.New())
		require.NoError(t, plugin.PreRequestHook(reqCtx, req))
		provider, model, _ := req.GetRequestFields()
		return string(provider) + "/" + model
	}
	enabled := configstore.ModelRouterRouting{Enabled: true, Scope: "global"}
	targets := []tables.TableModelRouterTarget{{Provider: schemas.Ptr("azure"), Model: schemas.Ptr("gpt-4o-eu"), Weight: 1}}

	t.Run("a targets reload serves the missed routing", func(t *testing.T) {
		server, plugin := serve(t)
		require.NoError(t, server.Config.ConfigStore.SetModelRouterRouting(ctx, "eu-azure", configstore.ModelRouterRouting{Scope: "global"}), "the router starts out disabled")
		require.NoError(t, server.ReloadModelRouter(ctx, "eu-azure"))
		require.NoError(t, server.Config.ConfigStore.SetModelRouterRouting(ctx, "eu-azure", enabled))
		require.NoError(t, server.Config.ConfigStore.SetModelRouterTargets(ctx, "eu-azure", targets))
		require.Equal(t, "openai/gpt-4o", route(t, plugin))
		require.NoError(t, server.ReloadModelRouterTargets(ctx, "eu-azure"))
		require.Equal(t, "azure/gpt-4o-eu", route(t, plugin))
	})
	for name, reload := range map[string]func(*BifrostHTTPServer) error{
		"targets": func(s *BifrostHTTPServer) error { return s.ReloadModelRouterTargets(ctx, "eu-azure") },
		"routing": func(s *BifrostHTTPServer) error { return s.ReloadModelRouterRouting(ctx, "eu-azure") },
	} {
		t.Run("a "+name+" reload serves a router this node never heard of", func(t *testing.T) {
			server, plugin := serve(t)
			require.NoError(t, server.Config.ConfigStore.SetModelRouterRouting(ctx, "eu-azure", enabled))
			require.NoError(t, server.Config.ConfigStore.SetModelRouterTargets(ctx, "eu-azure", targets))
			require.NoError(t, reload(server))
			require.Equal(t, "azure/gpt-4o-eu", route(t, plugin))
		})
	}
	t.Run("a routing reload serves the missed classifier settings", func(t *testing.T) {
		server, plugin := modelRouterServer(t)
		store := server.Config.ConfigStore
		router := &configstore.ModelRouter{ID: "tiers", Name: "Tiers", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
			Keywords: configstore.ComplexityEditableKeywordConfig{SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"api"}, ComplexKeywords: []string{"tradeoffs"}},
		}}
		require.NoError(t, store.CreateModelRouter(ctx, router))
		require.NoError(t, server.ReloadModelRouter(ctx, "tiers"))
		status, served := plugin.ModelRouterLLMStatus("tiers")
		require.True(t, served)
		require.Equal(t, complexity.LLMStatusDisabled, status.State)
		router.Classifier, router.LLM = complexity.ClassifierLLM, &complexity.LLMConfig{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}
		require.NoError(t, store.UpdateModelRouter(ctx, router))
		require.NoError(t, store.SetModelRouterRouting(ctx, "tiers", enabled))
		require.NoError(t, server.ReloadModelRouterRouting(ctx, "tiers"))
		status, _ = plugin.ModelRouterLLMStatus("tiers")
		require.NotEqual(t, complexity.LLMStatusDisabled, status.State)
	})
}
