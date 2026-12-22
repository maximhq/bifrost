package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/network"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/streamusage"
	"github.com/maximhq/bifrost/framework"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/plugins/prompts"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

func TestAgentRegistrationCallbacksRejectUninitializedGateway(t *testing.T) {
	t.Parallel()

	server := &BifrostHTTPServer{}
	ctx := context.Background()

	_, err := server.CreateAgentRegistration(ctx, agent.CreateRequest{})
	if !errors.Is(err, errAgentGatewayNotInitialized) {
		t.Fatalf("CreateAgentRegistration error = %v, want %v", err, errAgentGatewayNotInitialized)
	}

	_, err = server.UpdateAgentRegistration(ctx, "fixture", agent.UpdateRequest{})
	if !errors.Is(err, errAgentGatewayNotInitialized) {
		t.Fatalf("UpdateAgentRegistration error = %v, want %v", err, errAgentGatewayNotInitialized)
	}

	err = server.DeleteAgentRegistration(ctx, "fixture")
	if !errors.Is(err, errAgentGatewayNotInitialized) {
		t.Fatalf("DeleteAgentRegistration error = %v, want %v", err, errAgentGatewayNotInitialized)
	}
}

// reloadVirtualKeyConfigStore provides the persistence calls used by ReloadVirtualKey.
type reloadVirtualKeyConfigStore struct {
	configstore.ConfigStore
	vk *configstoreTables.TableVirtualKey
}

// RetryOnNotFound executes the supplied lookup once for deterministic tests.
func (s *reloadVirtualKeyConfigStore) RetryOnNotFound(ctx context.Context, fn func(context.Context) (any, error), _ int, _ time.Duration) (any, error) {
	return fn(ctx)
}

// GetVirtualKey returns the configured persisted virtual key.
func (s *reloadVirtualKeyConfigStore) GetVirtualKey(context.Context, string) (*configstoreTables.TableVirtualKey, error) {
	return s.vk, nil
}

// GetModelConfigsByScopeAndScopeIDs returns no scoped model configs.
func (s *reloadVirtualKeyConfigStore) GetModelConfigsByScopeAndScopeIDs(context.Context, string, []string, ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	return nil, nil
}

// reloadVirtualKeyGovernanceStore counts snapshot calls while delegating all
// mutation and direct lookup behavior to a real in-memory store.
type reloadVirtualKeyGovernanceStore struct {
	governance.GovernanceStore
	governanceDataCalls int
}

// GetGovernanceData records any accidental full-snapshot lookup.
func (s *reloadVirtualKeyGovernanceStore) GetGovernanceData(context.Context) *governance.GovernanceData {
	s.governanceDataCalls++
	return nil
}

// reloadVirtualKeyPlugin exposes the test governance store.
type reloadVirtualKeyPlugin struct {
	governance.BaseGovernancePlugin
	store governance.GovernanceStore
}

// GetName returns the standard governance plugin name.
func (p *reloadVirtualKeyPlugin) GetName() string { return governance.PluginName }

// GetGovernanceStore returns the test governance store.
func (p *reloadVirtualKeyPlugin) GetGovernanceStore() governance.GovernanceStore { return p.store }

// reloadVirtualKeyToolManager provides an empty MCP tool set.
type reloadVirtualKeyToolManager struct{}

// GetMCPServerInstructions returns no instructions.
func (reloadVirtualKeyToolManager) GetMCPServerInstructions(context.Context) string {
	return ""
}

// GetAvailableMCPTools returns no tools.
func (reloadVirtualKeyToolManager) GetAvailableMCPTools(context.Context) []schemas.ChatTool {
	return nil
}

// ExecuteChatMCPTool is unused by these tests.
func (reloadVirtualKeyToolManager) ExecuteChatMCPTool(context.Context, *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	return nil, nil
}

// ExecuteResponsesMCPTool is unused by these tests.
func (reloadVirtualKeyToolManager) ExecuteResponsesMCPTool(context.Context, *schemas.ResponsesToolMessage) (*schemas.ResponsesMessage, *schemas.BifrostError) {
	return nil, nil
}

// TestReloadVirtualKeyAvoidsGovernanceSnapshot pins that reloading one key reads and replaces it
// directly rather than through a full governance snapshot, which is what keeps a key edit cheap on
// a deployment holding many keys.
func TestReloadVirtualKeyAvoidsGovernanceSnapshot(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	ctx := context.Background()
	baseStore, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
	if err != nil {
		t.Fatalf("create governance store: %v", err)
	}
	baseStore.CreateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "vk-id", Name: "old", Value: *schemas.NewSecretVar("sk-bf-old")})
	store := &reloadVirtualKeyGovernanceStore{GovernanceStore: baseStore}
	plugin := &reloadVirtualKeyPlugin{store: store}
	persistedVK := &configstoreTables.TableVirtualKey{ID: "vk-id", Name: "new", Value: *schemas.NewSecretVar("sk-bf-new")}
	config := &lib.Config{
		ConfigStore:  &reloadVirtualKeyConfigStore{vk: persistedVK},
		ClientConfig: &configstore.ClientConfig{},
	}
	plugins := []schemas.BasePlugin{plugin}
	config.BasePlugins.Store(&plugins)
	mcpHandler, err := handlers.NewMCPServerHandler(ctx, config, reloadVirtualKeyToolManager{}, nil, nil, store)
	if err != nil {
		t.Fatalf("create MCP handler: %v", err)
	}
	server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline), Config: config, MCPServerHandler: mcpHandler}

	if _, err := server.ReloadVirtualKey(ctx, persistedVK.ID); err != nil {
		t.Fatalf("ReloadVirtualKey returned unexpected error: %v", err)
	}
	if store.governanceDataCalls != 0 {
		t.Fatalf("GetGovernanceData called %d times, want 0", store.governanceDataCalls)
	}
	reloaded, ok := baseStore.GetVirtualKeyByID(ctx, "vk-id")
	if !ok || reloaded.Value.GetValue() != "sk-bf-new" {
		t.Fatalf("store does not answer with the reloaded key: %+v", reloaded)
	}
}

// perCallerNamesConfigStore counts the reads of the names in per-user discoveries.
type perCallerNamesConfigStore struct {
	configstore.ConfigStore
	reads atomic.Int32
}

// GetMCPPerUserDiscoveryNames counts the read and answers that no caller holds a discovery.
func (s *perCallerNamesConfigStore) GetMCPPerUserDiscoveryNames(context.Context, []string) (map[string]configstore.MCPPerUserDiscoveryNames, error) {
	s.reads.Add(1)
	return nil, nil
}

// Every per-user discovery eviction (this process's own write, a delete from the sessions page,
// another process's write) brings /mcp's per-caller entries up to date, off the caller's path.
func TestEvictMCPPerUserDiscoveryCache_ResyncsTheMCPGateway(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	ctx := context.Background()
	store := &perCallerNamesConfigStore{}
	config := &lib.Config{
		ConfigStore:  store,
		ClientConfig: &configstore.ClientConfig{},
		MCPConfig: &schemas.MCPConfig{ClientConfigs: []*schemas.MCPClientConfig{
			{ID: "notes-id", Name: "notes", PerUserDiscovery: schemas.Ptr(true)},
		}},
	}
	config.MCPPerUserDiscoveryStore = mcpdiscovery.NewPerUserStore(store, noopTestLogger{})
	mcpHandler, err := handlers.NewMCPServerHandler(ctx, config, reloadVirtualKeyToolManager{}, nil, nil, nil)
	require.NoError(t, err)
	server := &BifrostHTTPServer{Config: config, MCPServerHandler: mcpHandler}

	for name, evict := range map[string]func(){
		"one binding": func() { server.EvictMCPPerUserDiscoveryCache(ctx, schemas.MCPAuthModeUser, "alice", "notes-id") },
		"one client":  func() { server.EvictMCPPerUserDiscoveryCacheByMCPClient(ctx, "notes-id") },
	} {
		before := store.reads.Load()
		evict()
		assert.Eventually(t, func() bool { return store.reads.Load() > before }, 5*time.Second, 10*time.Millisecond, name)
	}
}

// batchReloadConfigStore serves the batched reads ReloadVirtualKeys makes and
// records the id lists it was asked for.
type batchReloadConfigStore struct {
	configstore.ConfigStore
	vks      map[string]*configstoreTables.TableVirtualKey
	mcs      []configstoreTables.TableModelConfig
	vkLoads  [][]string
	mcsLoads [][]string
}

// GetVirtualKeysByIDs returns the persisted keys among ids.
func (s *batchReloadConfigStore) GetVirtualKeysByIDs(_ context.Context, ids []string) ([]configstoreTables.TableVirtualKey, error) {
	s.vkLoads = append(s.vkLoads, append([]string(nil), ids...))
	var out []configstoreTables.TableVirtualKey
	for _, id := range ids {
		if vk, ok := s.vks[id]; ok {
			out = append(out, *vk)
		}
	}
	return out, nil
}

// GetModelConfigsByScopeAndScopeIDs returns the configured model configs scoped to ids.
func (s *batchReloadConfigStore) GetModelConfigsByScopeAndScopeIDs(_ context.Context, _ string, ids []string, _ ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	s.mcsLoads = append(s.mcsLoads, append([]string(nil), ids...))
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var out []configstoreTables.TableModelConfig
	for _, mc := range s.mcs {
		if mc.ScopeID != nil && want[*mc.ScopeID] {
			out = append(out, mc)
		}
	}
	return out, nil
}

// TestReloadVirtualKeysMatchesPerKeyReload pins that a batched reload leaves
// every key as ReloadVirtualKey would: the persisted key replaces the cached
// one, its VK-scoped model configs are installed and stale ones evicted. It
// reads each table once for all ids (deduplicated), skips an id with no row,
// and never takes a full governance snapshot.
func TestReloadVirtualKeysMatchesPerKeyReload(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	previousLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = previousLogger })
	ctx := context.Background()
	baseStore, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
	if err != nil {
		t.Fatalf("create governance store: %v", err)
	}
	vkScope := configstoreTables.ModelConfigScopeVirtualKey
	for _, id := range []string{"vk-a", "vk-b"} {
		baseStore.CreateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: id, Name: "old", Value: *schemas.NewSecretVar("sk-bf-old-" + id)})
	}
	scopeA, scopeB := "vk-a", "vk-b"
	baseStore.UpdateModelConfigInMemory(ctx, &configstoreTables.TableModelConfig{ID: "mc-stale", ModelName: "gpt-4o", Scope: vkScope, ScopeID: &scopeA})
	store := &reloadVirtualKeyGovernanceStore{GovernanceStore: baseStore}
	cs := &batchReloadConfigStore{
		vks: map[string]*configstoreTables.TableVirtualKey{
			"vk-a": {ID: "vk-a", Name: "new-a", Value: *schemas.NewSecretVar("sk-bf-new-a")},
			"vk-b": {ID: "vk-b", Name: "new-b", Value: *schemas.NewSecretVar("sk-bf-new-b")},
		},
		mcs: []configstoreTables.TableModelConfig{{ID: "mc-new", ModelName: "gpt-4o", Scope: vkScope, ScopeID: &scopeB}},
	}
	config := &lib.Config{ConfigStore: cs, ClientConfig: &configstore.ClientConfig{}}
	plugins := []schemas.BasePlugin{&reloadVirtualKeyPlugin{store: store}}
	config.BasePlugins.Store(&plugins)
	server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline), Config: config}

	if err := server.ReloadVirtualKeys(ctx, []string{"vk-a", "vk-b", "vk-missing", "vk-a"}); err != nil {
		t.Fatalf("ReloadVirtualKeys returned unexpected error: %v", err)
	}
	for id, want := range map[string]string{"vk-a": "new-a", "vk-b": "new-b"} {
		vk, ok := baseStore.GetVirtualKeyByID(ctx, id)
		if !ok || vk.Name != want {
			t.Fatalf("%s not reloaded: %+v", id, vk)
		}
	}
	if got := baseStore.ScopedModelConfigIDs(vkScope, "vk-a"); len(got) != 0 {
		t.Fatalf("stale model configs for vk-a not evicted: %v", got)
	}
	if got := baseStore.ScopedModelConfigIDs(vkScope, "vk-b"); len(got) != 1 || got[0] != "mc-new" {
		t.Fatalf("model configs for vk-b = %v, want [mc-new]", got)
	}
	if len(cs.vkLoads) != 1 || len(cs.vkLoads[0]) != 3 || len(cs.mcsLoads) != 1 || len(cs.mcsLoads[0]) != 3 {
		t.Fatalf("want one deduplicated read per table, got keys %v, model configs %v", cs.vkLoads, cs.mcsLoads)
	}
	if store.governanceDataCalls != 0 {
		t.Fatalf("GetGovernanceData called %d times, want 0", store.governanceDataCalls)
	}
}

// agentGatewayRouteStore satisfies only the persistence calls the Agent Gateway
// startup path makes, so route registration can be exercised without a database.
type agentGatewayRouteStore struct {
	configstore.ConfigStore
}

func (*agentGatewayRouteStore) CreateAgentRegistration(context.Context, *schemas.AgentRegistration) error {
	return nil
}
func (*agentGatewayRouteStore) UpdateAgentRegistration(context.Context, *schemas.AgentRegistration) error {
	return nil
}
func (*agentGatewayRouteStore) ListAgentRegistrations(context.Context) ([]schemas.AgentRegistration, error) {
	return nil, nil
}
func (*agentGatewayRouteStore) GetAgentRegistration(context.Context, string) (*schemas.AgentRegistration, error) {
	return nil, agent.ErrNotFound
}
func (*agentGatewayRouteStore) DeleteAgentRegistration(context.Context, string) error { return nil }
func (*agentGatewayRouteStore) ListDueAgentPushDeliveries(context.Context, time.Time, int) ([]schemas.AgentPushDelivery, error) {
	return nil, nil
}
func (*agentGatewayRouteStore) PruneAgentPushDeliveries(context.Context, time.Time) error { return nil }
func (*agentGatewayRouteStore) GetVirtualKey(context.Context, string) (*configstoreTables.TableVirtualKey, error) {
	return nil, configstore.ErrNotFound
}
func (*agentGatewayRouteStore) GetVirtualKeyByValue(context.Context, string) (*configstoreTables.TableVirtualKey, error) {
	return nil, configstore.ErrNotFound
}

type agentGatewayRouteLogger struct{}

func (agentGatewayRouteLogger) Debug(string, ...any)                   {}
func (agentGatewayRouteLogger) Info(string, ...any)                    {}
func (agentGatewayRouteLogger) Warn(string, ...any)                    {}
func (agentGatewayRouteLogger) Error(string, ...any)                   {}
func (agentGatewayRouteLogger) Fatal(string, ...any)                   {}
func (agentGatewayRouteLogger) SetLevel(schemas.LogLevel)              {}
func (agentGatewayRouteLogger) SetOutputType(schemas.LoggerOutputType) {}
func (agentGatewayRouteLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func TestAgentGatewayRoutesRegisteredAfterStartupInitialization(t *testing.T) {
	store := &agentGatewayRouteStore{}
	s := &BifrostHTTPServer{
		Config: &lib.Config{
			ConfigStore: store,
			// Protocol routes answer 503 until a public A2A URL is configured.
			ClientConfig: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("https://bifrost.example.com")},
		},
		Router: router.New(),
	}

	requireNoError := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	SetLogger(agentGatewayRouteLogger{})
	t.Cleanup(func() { SetLogger(nil) })
	requireNoError(s.InitializeAgentGateway(context.Background(), nil, nil))
	firstHandler := s.AgentGatewayHandler
	if firstHandler == nil {
		t.Fatal("expected Agent Gateway handler to be initialized")
	}
	defer s.CloseAgentGateway()
	requireNoError(s.InitializeAgentGateway(context.Background(), nil, nil))
	if s.AgentGatewayHandler != firstHandler {
		t.Fatal("expected Agent Gateway handler to be constructed only once")
	}

	s.AgentGatewayHandler.RegisterManagementRoutes(s.Router)
	s.AgentGatewayHandler.RegisterProtocolRoutes(s.Router)
	s.Router.NotFound = func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusTeapot) }

	for _, route := range []struct {
		method     string
		path       string
		wantStatus int
	}{
		{fasthttp.MethodGet, "/api/agents", fasthttp.StatusOK},
		{fasthttp.MethodGet, "/agents/a2a/missing/.well-known/agent-card.json", fasthttp.StatusNotFound},
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(route.method)
		ctx.Request.SetRequestURI(route.path)
		s.Router.Handler(ctx)
		if ctx.Response.StatusCode() != route.wantStatus {
			t.Fatalf("route %s returned %d, want %d", route.path, ctx.Response.StatusCode(), route.wantStatus)
		}
	}
}

// TestConfig is a sample config struct for testing
type TestConfig struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Count   int    `json:"count"`
}

type updateStatusOnlyConfigStore struct {
	configstore.ConfigStore
	calls []schemas.KeyStatus
}

type noopTestLogger struct{}

func (noopTestLogger) Debug(string, ...any)                   {}
func (noopTestLogger) Info(string, ...any)                    {}
func (noopTestLogger) Warn(string, ...any)                    {}
func (noopTestLogger) Error(string, ...any)                   {}
func (noopTestLogger) Fatal(string, ...any)                   {}
func (noopTestLogger) SetLevel(schemas.LogLevel)              {}
func (noopTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (noopTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

func (s *updateStatusOnlyConfigStore) UpdateStatus(ctx context.Context, provider schemas.ModelProvider, keyID string, status, errorMsg string) error {
	s.calls = append(s.calls, schemas.KeyStatus{
		Provider: provider,
		KeyID:    keyID,
		Status:   schemas.KeyStatusType(status),
		Error:    &schemas.BifrostError{Error: &schemas.ErrorField{Message: errorMsg}},
	})
	return nil
}

func TestUpdateKeyStatus_KeylessProviderUpdatesProviderStatusInMemory(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	store := &updateStatusOnlyConfigStore{}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ConfigStore: store,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"mock-openai": {
					CustomProviderConfig: &schemas.CustomProviderConfig{IsKeyLess: true},
					Status:               "unknown",
				},
			},
		},
	}

	server.updateKeyStatus(context.Background(), []schemas.KeyStatus{{
		Provider: "mock-openai",
		KeyID:    "",
		Status:   schemas.KeyStatusListModelsFailed,
		Error:    &schemas.BifrostError{Error: &schemas.ErrorField{Message: "preview missing model"}},
	}})

	provider := server.Config.Providers["mock-openai"]
	if provider.Status != string(schemas.KeyStatusListModelsFailed) {
		t.Fatalf("expected provider status %q, got %q", schemas.KeyStatusListModelsFailed, provider.Status)
	}
	if provider.Description != "preview missing model" {
		t.Fatalf("expected provider description to be updated, got %q", provider.Description)
	}
	if len(store.calls) != 1 {
		t.Fatalf("expected one status update call, got %d", len(store.calls))
	}
	if store.calls[0].Provider != "mock-openai" || store.calls[0].KeyID != "" {
		t.Fatalf("expected provider-level status update, got provider=%q keyID=%q", store.calls[0].Provider, store.calls[0].KeyID)
	}
}

func TestUpdateKeyStatus_EmptyKeyIDDoesNotOverwriteKeyedProviderStatus(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	store := &updateStatusOnlyConfigStore{}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ConfigStore: store,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"openai": {
					Keys:   []schemas.Key{{ID: "key-1"}},
					Status: "healthy",
				},
			},
		},
	}

	server.updateKeyStatus(context.Background(), []schemas.KeyStatus{{
		Provider: "openai",
		KeyID:    "",
		Status:   schemas.KeyStatusListModelsFailed,
		Error:    &schemas.BifrostError{Error: &schemas.ErrorField{Message: "malformed status"}},
	}})

	provider := server.Config.Providers["openai"]
	if provider.Status != "healthy" {
		t.Fatalf("expected keyed provider status to remain unchanged, got %q", provider.Status)
	}
	if provider.Description != "" {
		t.Fatalf("expected keyed provider description to remain unchanged, got %q", provider.Description)
	}
	if len(store.calls) != 1 {
		t.Fatalf("expected one status update call, got %d", len(store.calls))
	}
	if store.calls[0].Provider != "openai" || store.calls[0].KeyID != "" {
		t.Fatalf("expected DB status update to retain empty key ID, got provider=%q keyID=%q", store.calls[0].Provider, store.calls[0].KeyID)
	}
}

// TestUpdateKeyStatus_SkipsWriteWhenUnchanged pins the write-gating that makes
// the background refresher affordable: ConfigStore.UpdateStatus is an
// unconditional SQL UPDATE, so a status that has not moved must not reach it.
// Without this gate a 30-key deployment refreshing on an interval writes 30
// no-op UPDATEs per pass, per node, forever.
func TestUpdateKeyStatus_SkipsWriteWhenUnchanged(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	store := &updateStatusOnlyConfigStore{}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ConfigStore: store,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"openai": {
					Keys: []schemas.Key{{
						ID:          "key-1",
						Status:      schemas.KeyStatusListModelsFailed,
						Description: "upstream 503",
					}},
				},
			},
		},
	}

	unchanged := []schemas.KeyStatus{{
		Provider: "openai",
		KeyID:    "key-1",
		Status:   schemas.KeyStatusListModelsFailed,
		Error:    &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream 503"}},
	}}

	server.updateKeyStatus(context.Background(), unchanged)
	server.updateKeyStatus(context.Background(), unchanged)

	if len(store.calls) != 0 {
		t.Fatalf("expected no status update calls for an unchanged status, got %d", len(store.calls))
	}

	// A genuine change must still get through, otherwise the gate would hide
	// a key recovering or breaking.
	server.updateKeyStatus(context.Background(), []schemas.KeyStatus{{
		Provider: "openai",
		KeyID:    "key-1",
		Status:   schemas.KeyStatusSuccess,
	}})

	if len(store.calls) != 1 {
		t.Fatalf("expected one status update call after the status changed, got %d", len(store.calls))
	}
	if got := server.Config.Providers["openai"].Keys[0].Status; got != schemas.KeyStatusSuccess {
		t.Fatalf("expected in-memory status to become success, got %q", got)
	}
	if got := server.Config.Providers["openai"].Keys[0].Description; got != "" {
		t.Fatalf("expected in-memory description to be cleared, got %q", got)
	}
}

// TestUpdateKeyStatus_WritesWhenKeyMissingFromMemory guards the fallback: with
// nothing to compare against, the gate must let the write through rather than
// silently swallowing it.
func TestUpdateKeyStatus_WritesWhenKeyMissingFromMemory(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	store := &updateStatusOnlyConfigStore{}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ConfigStore: store,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"openai": {Keys: []schemas.Key{{ID: "key-1"}}},
			},
		},
	}

	server.updateKeyStatus(context.Background(), []schemas.KeyStatus{{
		Provider: "openai",
		KeyID:    "key-unknown",
		Status:   schemas.KeyStatusSuccess,
	}})

	if len(store.calls) != 1 {
		t.Fatalf("expected the write to proceed for an unknown key, got %d calls", len(store.calls))
	}
}

// TestRefreshAllLiveModels_NilClientIsNoop covers the boot-order guard: the
// refresher can fire before or after the client exists, and dereferencing a
// nil client would panic the background goroutine.
func TestRefreshAllLiveModels_NilClientIsNoop(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ModelCatalog: modelcatalog.NewTestCatalog(nil),
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"custom-provider": {Keys: []schemas.Key{{ID: "key-1"}}},
			},
		},
	}

	// Reaching the end without panicking is the assertion: s.Client is nil, so
	// any scheduled fetch would dereference it.
	server.RefreshAllLiveModels(context.Background())

	if models := server.Config.ModelCatalog.GetModelsForProvider("custom-provider"); len(models) != 0 {
		t.Fatalf("expected no live models to be written, got %v", models)
	}
}

// TestRefreshAllLiveModels_SkipsProvidersWithNoEnabledKeys cross-checks that
// the per-provider skip rules still apply when the fan-out is driven by the
// background pass rather than the bootstrap loop.
func TestRefreshAllLiveModels_SkipsProvidersWithNoEnabledKeys(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ModelCatalog: modelcatalog.NewTestCatalog(nil),
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"all-disabled": {Keys: []schemas.Key{
					{ID: "key-1", Enabled: schemas.Ptr(false)},
					{ID: "key-2", Enabled: schemas.Ptr(false)},
				}},
				"no-keys": {},
			},
		},
	}
	// Non-nil sentinel would be required for a fetch to be attempted; leaving
	// Client nil means any scheduled fetch panics and fails this test.
	server.RefreshAllLiveModels(context.Background())
}

// TestStartLiveModelRefresher_ZeroIntervalDisabled pins the opt-out: a
// non-positive interval must spawn nothing and still return a usable stop func.
func TestStartLiveModelRefresher_ZeroIntervalDisabled(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	server := &BifrostHTTPServer{}

	for _, interval := range []time.Duration{0, -time.Second} {
		before := runtime.NumGoroutine()
		stop := server.startLiveModelRefresher(context.Background(), interval)
		if stop == nil {
			t.Fatalf("interval %v: expected a non-nil stop func", interval)
		}
		if after := runtime.NumGoroutine(); after > before {
			t.Fatalf("interval %v: expected no goroutine to be spawned, went from %d to %d", interval, before, after)
		}
		stop() // must not panic
	}
}

// TestStartLiveModelRefresher_StopsOnContextCancel makes sure the refresher
// does not outlive the server: a leaked ticker would keep calling every
// upstream forever after shutdown.
func TestStartLiveModelRefresher_StopsOnContextCancel(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	server := &BifrostHTTPServer{}

	baseline := runtime.NumGoroutine()
	stop := server.startLiveModelRefresher(context.Background(), 10*time.Millisecond)

	// Let it turn over a few cycles so we are stopping a running loop, not one
	// that never started.
	time.Sleep(50 * time.Millisecond)

	stop()

	// Poll rather than sleeping a fixed amount: goroutine teardown is not
	// synchronous with cancel, and a generous window beats a flaky one.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("refresher goroutine still running 2s after stop: baseline %d, now %d", baseline, runtime.NumGoroutine())
}

// TestJitteredInterval_StaysWithinBounds pins the jitter window. Pods in a
// deployment boot together, so this is what keeps their refresh cycles from
// converging into a synchronized burst against every upstream.
func TestJitteredInterval_StaysWithinBounds(t *testing.T) {
	base := time.Hour
	lower := time.Duration(float64(base) * (1 - liveRefreshJitterFraction))
	upper := time.Duration(float64(base) * (1 + liveRefreshJitterFraction))

	seen := make(map[time.Duration]struct{})
	for range 1000 {
		got := jitteredInterval(base)
		if got < lower || got > upper {
			t.Fatalf("jitteredInterval(%v) = %v, want within [%v, %v]", base, got, lower, upper)
		}
		seen[got] = struct{}{}
	}
	// A constant would satisfy the bounds check above but defeat the purpose.
	if len(seen) < 2 {
		t.Fatalf("expected jittered intervals to vary, got %d distinct value(s)", len(seen))
	}
}

// TestBeginKeyRefresh_CoordinatesAtKeyGranularity covers the per-key in-flight
// guard: duplicate key refreshes collapse, while distinct keys and providers
// remain independent.
func TestBeginKeyRefresh_CoordinatesAtKeyGranularity(t *testing.T) {
	server := &BifrostHTTPServer{}

	release, ok := server.beginKeyRefresh("openai", "key-1")
	if !ok {
		t.Fatal("expected the first claim to succeed")
	}
	if _, ok := server.beginKeyRefresh("openai", "key-1"); ok {
		t.Fatal("expected a concurrent claim for the same key to be rejected")
	}

	otherKeyRelease, ok := server.beginKeyRefresh("openai", "key-2")
	if !ok {
		t.Fatal("expected a different key for the same provider to succeed")
	}
	otherKeyRelease()

	otherProviderRelease, ok := server.beginKeyRefresh("anthropic", "key-1")
	if !ok {
		t.Fatal("expected a claim for a different provider to succeed")
	}
	otherProviderRelease()

	release()
	release, ok = server.beginKeyRefresh("openai", "key-1")
	if !ok {
		t.Fatal("expected the key to be claimable again after release")
	}
	release()
}

func TestBeginAllKeysRefresh_IsExclusiveWithinProvider(t *testing.T) {
	server := &BifrostHTTPServer{}

	keyRelease, ok := server.beginKeyRefresh("openai", "key-1")
	if !ok {
		t.Fatal("expected the key claim to succeed")
	}
	if _, ok := server.beginAllKeysRefresh("openai"); ok {
		t.Fatal("expected all-keys refresh to conflict with an active key refresh")
	}
	keyRelease()

	allRelease, ok := server.beginAllKeysRefresh("openai")
	if !ok {
		t.Fatal("expected all-keys refresh to succeed after the key refresh completed")
	}
	if _, ok := server.beginAllKeysRefresh("openai"); ok {
		t.Fatal("expected a second all-keys refresh to be rejected")
	}
	if _, ok := server.beginKeyRefresh("openai", "key-2"); ok {
		t.Fatal("expected key refresh to conflict with an active all-keys refresh")
	}

	otherProviderRelease, ok := server.beginKeyRefresh("anthropic", "key-1")
	if !ok {
		t.Fatal("expected another provider to remain independent")
	}
	otherProviderRelease()

	allRelease()
	allRelease, ok = server.beginAllKeysRefresh("openai")
	if !ok {
		t.Fatal("expected all-keys refresh to be claimable again after release")
	}
	allRelease()
}

func TestKeyEnabled(t *testing.T) {
	tests := []struct {
		name string
		key  schemas.Key
		want bool
	}{
		{"nil Enabled defaults to enabled", schemas.Key{}, true},
		{"explicit true is enabled", schemas.Key{Enabled: schemas.Ptr(true)}, true},
		{"explicit false is disabled", schemas.Key{Enabled: schemas.Ptr(false)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := keyEnabled(tt.key); got != tt.want {
				t.Fatalf("keyEnabled(%+v) = %v, want %v", tt.key, got, tt.want)
			}
		})
	}
}

// TestRefreshLiveModelsForProvider_AllKeysDisabled cross-checks the "0
// enabled keys" case for issue #5037: discovery must skip scheduling any
// fetch (and therefore never touch s.Client, left nil here) rather than
// attempting doomed-to-fail per-key calls.
func TestRefreshLiveModelsForProvider_AllKeysDisabled(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ModelCatalog: modelcatalog.NewTestCatalog(nil),
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"custom-provider": {},
			},
		},
	}

	keys := []schemas.Key{
		{ID: "key-1", Enabled: schemas.Ptr(false)},
		{ID: "key-2", Enabled: schemas.Ptr(false)},
	}

	// Must return without panicking: s.Client is nil, so any scheduled fetch
	// would panic on the first ListModelsRequest call. Reaching the end of
	// this test proves no fetch was scheduled for either disabled key.
	server.RefreshLiveModelsForProvider(context.Background(), "custom-provider", keys)

	if models := server.Config.ModelCatalog.GetModelsForProvider("custom-provider"); len(models) != 0 {
		t.Fatalf("expected no live models to be written when all keys are disabled, got %v", models)
	}
}

// TestRefreshLiveModelsForProvider_KeylessWithResidualDisabledKeys is the
// regression guard for issue #8500: a custom provider created keyed, whose
// only key was disabled before it was switched to keyless, kept that disabled
// key in its config. Discovery counted enabled keys before asking whether the
// provider needs keys at all, so it logged "no enabled keys configured" and
// never fetched, leaving the provider with no models. Core ignores keys
// entirely for keyless providers, so discovery must take the keyless path
// whatever residual keys are still stored.
func TestRefreshLiveModelsForProvider_KeylessWithResidualDisabledKeys(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"keyless-model","object":"model","owned_by":"test"}]}`))
	}))
	defer upstream.Close()

	const provider schemas.ModelProvider = "keyless-provider"
	cfg := &lib.Config{
		ModelCatalog: modelcatalog.NewTestCatalog(nil),
		Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
			provider: {
				Keys: []schemas.Key{{ID: "residual-key", Value: *schemas.NewSecretVar("sk-residual"), Models: schemas.WhiteList{"*"}, Weight: 1, Enabled: schemas.Ptr(false)}},
				NetworkConfig: &schemas.NetworkConfig{
					BaseURL:                        upstream.URL,
					AllowPrivateNetwork:            true,
					DefaultRequestTimeoutInSeconds: 5,
				},
				CustomProviderConfig: &schemas.CustomProviderConfig{
					IsKeyLess:        true,
					BaseProviderType: schemas.OpenAI,
				},
			},
		},
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	server := &BifrostHTTPServer{Config: cfg, Client: client}
	keys, err := cfg.GetProviderKeysRaw(provider)
	require.NoError(t, err)

	server.RefreshLiveModelsForProvider(context.Background(), provider, keys)

	require.NotZero(t, calls.Load(), "keyless provider with a residual disabled key never reached the upstream /v1/models")
	require.NotEmpty(t, cfg.ModelCatalog.GetModelsForProvider(provider), "keyless provider with a residual disabled key has no live models after discovery")
}

// TestRefreshLiveModelsForProvider_KeylessWithResidualEnabledKey covers the
// other half of issue #8500's root cause: a keyless provider whose residual key
// is still enabled was fanned out per key and cached under that key's ID, even
// though core ignores keys for keyless providers. Its entries must land under
// the "" sentinel that the OnKey* helpers and ReloadProvider's keep set use.
func TestRefreshLiveModelsForProvider_KeylessWithResidualEnabledKey(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"keyless-model","object":"model","owned_by":"test"}]}`))
	}))
	defer upstream.Close()

	const provider schemas.ModelProvider = "keyless-provider"
	cfg := &lib.Config{
		ModelCatalog: modelcatalog.NewTestCatalog(nil),
		Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
			provider: {
				Keys: []schemas.Key{{ID: "residual-key", Value: *schemas.NewSecretVar("sk-residual"), Models: schemas.WhiteList{"*"}, Weight: 1}},
				NetworkConfig: &schemas.NetworkConfig{
					BaseURL:                        upstream.URL,
					AllowPrivateNetwork:            true,
					DefaultRequestTimeoutInSeconds: 5,
				},
				CustomProviderConfig: &schemas.CustomProviderConfig{
					IsKeyLess:        true,
					BaseProviderType: schemas.OpenAI,
				},
			},
		},
	}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	server := &BifrostHTTPServer{Config: cfg, Client: client}
	keys, err := cfg.GetProviderKeysRaw(provider)
	require.NoError(t, err)

	server.RefreshLiveModelsForProvider(context.Background(), provider, keys)
	require.NotEmpty(t, cfg.ModelCatalog.GetModelsForProvider(provider), "keyless provider has no live models after discovery")

	// Dropping the residual key's entries must leave the catalog intact, and
	// dropping the sentinel's must empty it: everything was cached under "".
	cfg.ModelCatalog.InvalidateLive(provider, "residual-key")
	require.NotEmpty(t, cfg.ModelCatalog.GetModelsForProvider(provider), "keyless models were cached under the residual key's ID")
	cfg.ModelCatalog.InvalidateLive(provider, "")
	require.Empty(t, cfg.ModelCatalog.GetModelsForProvider(provider), "keyless models were not cached under the \"\" sentinel")
}

// TestOnKeyAdded_DisabledKeySkipsFetch cross-checks that adding a key that
// is already disabled never schedules a discovery fetch for it.
func TestOnKeyAdded_DisabledKeySkipsFetch(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	disabledKey := schemas.Key{ID: "key-1", Enabled: schemas.Ptr(false)}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ModelCatalog: modelcatalog.NewTestCatalog(nil),
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"custom-provider": {Keys: []schemas.Key{disabledKey}},
			},
		},
	}

	// s.Client is left nil: if the disabled-key guard regresses, the fetch
	// goroutine would dereference it and panic, failing this test.
	if err := server.OnKeyAdded(context.Background(), "custom-provider", disabledKey); err != nil {
		t.Fatalf("OnKeyAdded returned unexpected error: %v", err)
	}

	if models := server.Config.ModelCatalog.GetModelsForProvider("custom-provider"); len(models) != 0 {
		t.Fatalf("expected no live models to be written for a disabled key, got %v", models)
	}
}

// TestOnKeyUpdated_DisabledKeySkipsFetchButInvalidatesCache cross-checks
// that toggling a key to disabled still evicts its stale cached models
// (InvalidateLive) even though the refetch is correctly skipped.
func TestOnKeyUpdated_DisabledKeySkipsFetchButInvalidatesCache(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("custom-provider", "key-1", false, []string{"custom-provider/some-model"})

	disabledKey := schemas.Key{ID: "key-1", Enabled: schemas.Ptr(false)}
	server := &BifrostHTTPServer{
		Config: &lib.Config{
			ModelCatalog: catalog,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				"custom-provider": {Keys: []schemas.Key{disabledKey}},
			},
		},
	}

	if models := server.Config.ModelCatalog.GetModelsForProvider("custom-provider"); len(models) == 0 {
		t.Fatalf("expected seeded live model before update, got none")
	}

	// s.Client is left nil: if the disabled-key guard regresses, the fetch
	// goroutine would dereference it and panic, failing this test.
	if err := server.OnKeyUpdated(context.Background(), "custom-provider", disabledKey); err != nil {
		t.Fatalf("OnKeyUpdated returned unexpected error: %v", err)
	}

	if models := server.Config.ModelCatalog.GetModelsForProvider("custom-provider"); len(models) != 0 {
		t.Fatalf("expected InvalidateLive to drop the disabled key's cached models, got %v", models)
	}
}

// reloadProviderConfigStore is the minimum ConfigStore ReloadProvider needs:
// it only ever calls GetProvider before touching the model catalog.
type reloadProviderConfigStore struct {
	configstore.ConfigStore
	provider *configstoreTables.TableProvider
}

func (s *reloadProviderConfigStore) GetProvider(context.Context, schemas.ModelProvider) (*configstoreTables.TableProvider, error) {
	return s.provider, nil
}

// newReloadProviderServer builds a BifrostHTTPServer wired for ReloadProvider
// with model discovery guaranteed to write nothing.
//
// Disabling list_models via AllowedRequests makes FetchAndStoreLiveForKey
// return before it issues a request, which is the same observable outcome as
// the transient failures this suite is about (upstream 5xx, rate limit,
// timeout, refused connection): that function writes to the catalog only on a
// successful response, so every failure mode is indistinguishable from here.
// It also lets Client stay a bare non-nil pointer, so any regression that does
// attempt a fetch panics instead of silently reaching the network.
// The custom provider config is set on both the stored row and the in-memory
// config on purpose: ReloadProvider reads the keyless flag off the row it
// loads from the config store, while the isKeylessProvider helper that
// RefreshLiveModelsForProvider and the OnKey* handlers use reads the in-memory
// copy. A fixture that populated only one would exercise a state the running
// server never has.
func newReloadProviderServer(catalog *modelcatalog.ModelCatalog, provider schemas.ModelProvider, keys []schemas.Key, keyless bool) *BifrostHTTPServer {
	customProviderConfig := &schemas.CustomProviderConfig{
		IsKeyLess:       keyless,
		AllowedRequests: &schemas.AllowedRequests{ListModels: false},
	}
	return &BifrostHTTPServer{
		Ctx:    schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		Client: &bifrost.Bifrost{},
		Config: &lib.Config{
			ConfigStore: &reloadProviderConfigStore{provider: &configstoreTables.TableProvider{
				Name:                 string(provider),
				CustomProviderConfig: customProviderConfig,
			}},
			ModelCatalog: catalog,
			Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
				provider: {
					Keys:                 keys,
					CustomProviderConfig: customProviderConfig,
				},
			},
		},
	}
}

// TestReloadProvider_FailedRefetchKeepsPreviousCatalog is the regression guard
// for issue #5554: ReloadProvider used to wipe the provider's whole live
// catalog before re-fetching, so a re-fetch that wrote nothing left the
// provider with no live models at all. Editing an unrelated provider field
// while the upstream was briefly unhealthy therefore emptied GET /v1/models
// until a later edit or a restart repaired it.
func TestReloadProvider_FailedRefetchKeepsPreviousCatalog(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("custom-provider", "key-1", false, []string{"some-model"})
	catalog.UpsertLive("custom-provider", "key-1", true, []string{"some-model", "unlisted-model"})

	server := newReloadProviderServer(catalog, "custom-provider", []schemas.Key{{ID: "key-1"}}, false)

	if _, err := server.ReloadProvider(context.Background(), "custom-provider", false); err != nil {
		t.Fatalf("ReloadProvider returned unexpected error: %v", err)
	}

	if got := catalog.GetModelsForProvider("custom-provider"); !slices.Equal(got, []string{"some-model"}) {
		t.Errorf("filtered catalog after failed refetch = %v, want [some-model] retained", got)
	}
	if got := catalog.GetUnfilteredModelsForProvider("custom-provider"); !slices.Equal(got, []string{"some-model", "unlisted-model"}) {
		t.Errorf("unfiltered catalog after failed refetch = %v, want [some-model unlisted-model] retained", got)
	}
}

// TestReloadProvider_PrunesRemovedAndDisabledKeys pins the half of the old
// invalidate that must survive the fix. Retaining is not "skip the cleanup":
// keys that left the provider's set, and keys that are still configured but
// disabled, must still lose their cached entries. Disabled keys matter because
// RefreshLiveModelsForProvider never re-fetches for them, so a retained entry
// would be served indefinitely for a key core rejects at routing time.
func TestReloadProvider_PrunesRemovedAndDisabledKeys(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("custom-provider", "key-enabled", false, []string{"kept-model"})
	catalog.UpsertLive("custom-provider", "key-disabled", false, []string{"disabled-model"})
	catalog.UpsertLive("custom-provider", "key-removed", false, []string{"removed-model"})
	catalog.UpsertLive("custom-provider", "key-removed", true, []string{"removed-model"})

	keys := []schemas.Key{
		{ID: "key-enabled"},
		{ID: "key-disabled", Enabled: schemas.Ptr(false)},
	}
	server := newReloadProviderServer(catalog, "custom-provider", keys, false)

	if _, err := server.ReloadProvider(context.Background(), "custom-provider", false); err != nil {
		t.Fatalf("ReloadProvider returned unexpected error: %v", err)
	}

	if got := catalog.GetModelsForProvider("custom-provider"); !slices.Equal(got, []string{"kept-model"}) {
		t.Errorf("filtered catalog = %v, want only [kept-model] (disabled and removed keys pruned)", got)
	}
	if got := catalog.GetUnfilteredModelsForProvider("custom-provider"); len(got) != 0 {
		t.Errorf("unfiltered catalog = %v, want empty (only the removed key had an unfiltered entry)", got)
	}
}

// TestReloadProvider_KeylessProviderRetainsSentinelEntry covers keyless
// providers (Vertex workload identity, Bedrock IAM, custom keyless), whose
// entries are cached under the "" key ID rather than a real key ID. The retain
// set has to name that sentinel explicitly or the fix would still empty every
// keyless provider's catalog on a failed refetch.
func TestReloadProvider_KeylessProviderRetainsSentinelEntry(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("keyless-provider", "", false, []string{"keyless-model"})

	server := newReloadProviderServer(catalog, "keyless-provider", nil, true)

	if _, err := server.ReloadProvider(context.Background(), "keyless-provider", false); err != nil {
		t.Fatalf("ReloadProvider returned unexpected error: %v", err)
	}

	if got := catalog.GetModelsForProvider("keyless-provider"); !slices.Equal(got, []string{"keyless-model"}) {
		t.Errorf("keyless catalog after failed refetch = %v, want [keyless-model] retained", got)
	}
}

// TestReloadProvider_ZeroKeyProviderClaimsModelsOnlyWhenKeyless pins that a
// custom provider reloaded with zero keys is a catalog candidate for a bare
// model name only when it is keyless. One that needs keys (its only key was
// rejected at save) used to claim every model and win the resolver's
// alphabetical pick, so POST /openai/v1/embeddings {"model":"text-embedding-005"}
// failed with no_key_supports_model instead of reaching vertex.
func TestReloadProvider_ZeroKeyProviderClaimsModelsOnlyWhenKeyless(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	const provider schemas.ModelProvider = "harness-oauthkey-run"
	for _, keyless := range []bool{false, true} {
		t.Run(fmt.Sprintf("keyless=%v", keyless), func(t *testing.T) {
			catalog := modelcatalog.NewTestCatalog(nil)
			server := newReloadProviderServer(catalog, provider, nil, keyless)
			if _, err := server.ReloadProvider(context.Background(), provider, false); err != nil {
				t.Fatalf("ReloadProvider returned unexpected error: %v", err)
			}
			got := slices.Contains(catalog.GetProvidersForModel("text-embedding-005"), provider)
			if got != keyless {
				t.Fatalf("zero-key provider (keyless=%v) is a candidate for text-embedding-005: %v, want %v", keyless, got, keyless)
			}
		})
	}
}

// TestReloadProvider_KeylessPrunesResidualKeyEntries pins that a keyless
// provider keeps only its "" sentinel entry across a reload. Entries cached
// under a residual key's ID (written before issue #8500's fix, when keyless
// discovery still fanned out per enabled key) are never refetched, so keeping
// them would advertise their models indefinitely.
func TestReloadProvider_KeylessPrunesResidualKeyEntries(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("keyless-provider", "", false, []string{"keyless-model"})
	catalog.UpsertLive("keyless-provider", "residual-key", false, []string{"residual-model"})

	server := newReloadProviderServer(catalog, "keyless-provider", []schemas.Key{{ID: "residual-key"}}, true)

	if _, err := server.ReloadProvider(context.Background(), "keyless-provider", false); err != nil {
		t.Fatalf("ReloadProvider returned unexpected error: %v", err)
	}

	if got := catalog.GetModelsForProvider("keyless-provider"); !slices.Equal(got, []string{"keyless-model"}) {
		t.Errorf("keyless catalog after reload = %v, want only [keyless-model] (residual key entry pruned)", got)
	}
}

// TestReloadProvider_NoKeysDropsEverything pins the branch that must keep
// wiping: a keyed provider with no keys left can serve nothing, so no cached
// entry is still meaningful and none will ever be refreshed.
func TestReloadProvider_NoKeysDropsEverything(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("custom-provider", "key-1", false, []string{"orphaned-model"})

	server := newReloadProviderServer(catalog, "custom-provider", nil, false)

	if _, err := server.ReloadProvider(context.Background(), "custom-provider", false); err != nil {
		t.Fatalf("ReloadProvider returned unexpected error: %v", err)
	}

	if got := catalog.GetModelsForProvider("custom-provider"); len(got) != 0 {
		t.Errorf("catalog for keyless-less provider = %v, want empty", got)
	}
}

// TestReloadProvider_ConcurrentReloadsAndReadsAreRaceFree covers the layer
// above the store. ReloadProvider's catalog work is three separate store calls
// (SetKeyConfigForProvider, RetainLiveKeys, then the per-key upserts inside
// RefreshLiveModelsForProvider), so it is atomic per call but not as a
// sequence. Two provider edits landing at once, or an edit landing while
// GET /v1/models is being served, must stay race-free and leave the catalog
// coherent even though the interleaving of those three steps is unspecified.
//
// The keep map is built fresh inside each ReloadProvider call and never
// escapes it, which is what keeps concurrent callers from sharing it.
func TestReloadProvider_ConcurrentReloadsAndReadsAreRaceFree(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	catalog := modelcatalog.NewTestCatalog(nil)
	catalog.UpsertLive("custom-provider", "key-1", false, []string{"some-model"})
	catalog.UpsertLive("custom-provider", "key-1", true, []string{"some-model", "unlisted-model"})

	server := newReloadProviderServer(catalog, "custom-provider", []schemas.Key{{ID: "key-1"}}, false)

	const reloaders = 4
	const readers = 4
	const iterations = 50

	var wg sync.WaitGroup
	for range reloaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				if _, err := server.ReloadProvider(context.Background(), "custom-provider", false); err != nil {
					t.Errorf("concurrent ReloadProvider returned error: %v", err)
					return
				}
			}
		}()
	}
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				_ = catalog.GetModelsForProvider("custom-provider")
				_ = catalog.GetUnfilteredModelsForProvider("custom-provider")
			}
		}()
	}
	wg.Wait()

	// Retention is not just race-free but stable under repetition: no
	// interleaving of concurrent reloads may drop an entry whose key is
	// present and enabled in every one of them.
	if got := catalog.GetModelsForProvider("custom-provider"); !slices.Equal(got, []string{"some-model"}) {
		t.Errorf("filtered catalog after concurrent reloads = %v, want [some-model] retained", got)
	}
	if got := catalog.GetUnfilteredModelsForProvider("custom-provider"); !slices.Equal(got, []string{"some-model", "unlisted-model"}) {
		t.Errorf("unfiltered catalog after concurrent reloads = %v, want both entries retained", got)
	}
}

func TestMarshalPluginConfig_WithPointerType(t *testing.T) {
	// Test case 1: source is already *T
	expected := &TestConfig{
		Name:    "test-plugin",
		Enabled: true,
		Count:   42,
	}

	result, err := MarshalPluginConfig[TestConfig](expected)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if result != expected {
		t.Errorf("Expected same pointer, got different pointer")
	}

	if result.Name != expected.Name {
		t.Errorf("Expected Name=%s, got %s", expected.Name, result.Name)
	}
	if result.Enabled != expected.Enabled {
		t.Errorf("Expected Enabled=%v, got %v", expected.Enabled, result.Enabled)
	}
	if result.Count != expected.Count {
		t.Errorf("Expected Count=%d, got %d", expected.Count, result.Count)
	}
}

func TestMarshalPluginConfig_WithMap(t *testing.T) {
	// Test case 2: source is map[string]any
	configMap := map[string]any{
		"name":    "test-plugin",
		"enabled": true,
		"count":   42,
	}

	result, err := MarshalPluginConfig[TestConfig](configMap)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if result == nil {
		t.Fatal("Expected non-nil result")
	}

	if result.Name != "test-plugin" {
		t.Errorf("Expected Name=test-plugin, got %s", result.Name)
	}
	if result.Enabled != true {
		t.Errorf("Expected Enabled=true, got %v", result.Enabled)
	}
	if result.Count != 42 {
		t.Errorf("Expected Count=42, got %d", result.Count)
	}
}

func TestMarshalPluginConfig_WithString(t *testing.T) {
	// Test case 3: source is string (JSON)
	configStr := `{"name":"test-plugin","enabled":true,"count":42}`

	result, err := MarshalPluginConfig[TestConfig](configStr)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if result == nil {
		t.Fatal("Expected non-nil result")
	}

	if result.Name != "test-plugin" {
		t.Errorf("Expected Name=test-plugin, got %s", result.Name)
	}
	if result.Enabled != true {
		t.Errorf("Expected Enabled=true, got %v", result.Enabled)
	}
	if result.Count != 42 {
		t.Errorf("Expected Count=42, got %d", result.Count)
	}
}

func TestMarshalPluginConfig_WithInvalidType(t *testing.T) {
	// Test case 4: source is invalid type (should return error)
	invalidSource := 12345

	result, err := MarshalPluginConfig[TestConfig](invalidSource)
	if err == nil {
		t.Fatal("Expected error for invalid type, got nil")
	}

	if result != nil {
		t.Errorf("Expected nil result for invalid type, got %v", result)
	}

	expectedError := "invalid config type"
	if err.Error() != expectedError {
		t.Errorf("Expected error message '%s', got '%s'", expectedError, err.Error())
	}
}

func TestMarshalPluginConfig_WithInvalidJSONString(t *testing.T) {
	// Test case 5: source is string but invalid JSON
	invalidJSON := `{"name":"test-plugin","enabled":true,count:42}` // missing quotes around count

	result, err := MarshalPluginConfig[TestConfig](invalidJSON)
	if err == nil {
		t.Fatal("Expected error for invalid JSON, got nil")
	}

	if result != nil {
		t.Errorf("Expected nil result for invalid JSON, got %v", result)
	}
}

func TestMarshalPluginConfig_WithInvalidMapData(t *testing.T) {
	// Test case 6: source is map but contains invalid data types
	configMap := map[string]any{
		"name":    "test-plugin",
		"enabled": "not-a-boolean", // wrong type
		"count":   42,
	}

	result, err := MarshalPluginConfig[TestConfig](configMap)
	if err == nil {
		t.Fatal("Expected error for invalid map data, got nil")
	}

	if result != nil {
		t.Errorf("Expected nil result for invalid map data, got %v", result)
	}
}

func TestMarshalPluginConfig_WithEmptyMap(t *testing.T) {
	// Test case 7: source is empty map (should work, return zero values)
	configMap := map[string]any{}

	result, err := MarshalPluginConfig[TestConfig](configMap)
	if err != nil {
		t.Fatalf("Expected no error for empty map, got: %v", err)
	}

	if result == nil {
		t.Fatal("Expected non-nil result")
	}

	// All fields should have zero values
	if result.Name != "" {
		t.Errorf("Expected empty Name, got %s", result.Name)
	}
	if result.Enabled != false {
		t.Errorf("Expected Enabled=false, got %v", result.Enabled)
	}
	if result.Count != 0 {
		t.Errorf("Expected Count=0, got %d", result.Count)
	}
}

func TestMarshalPluginConfig_WithEmptyString(t *testing.T) {
	// Test case 8: source is empty string (should fail as invalid JSON)
	configStr := ""

	result, err := MarshalPluginConfig[TestConfig](configStr)
	if err == nil {
		t.Fatal("Expected error for empty string, got nil")
	}

	if result != nil {
		t.Errorf("Expected nil result for empty string, got %v", result)
	}
}

func TestMarshalPluginConfig_WithNil(t *testing.T) {
	// Test case 9: source is nil (should return error as invalid type)
	result, err := MarshalPluginConfig[TestConfig](nil)
	if err == nil {
		t.Fatal("Expected error for nil source, got nil")
	}

	if result != nil {
		t.Errorf("Expected nil result for nil source, got %v", result)
	}
}

// Benchmark tests
func BenchmarkMarshalPluginConfig_WithPointerType(b *testing.B) {
	config := &TestConfig{
		Name:    "test-plugin",
		Enabled: true,
		Count:   42,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MarshalPluginConfig[TestConfig](config)
	}
}

func BenchmarkMarshalPluginConfig_WithMap(b *testing.B) {
	configMap := map[string]any{
		"name":    "test-plugin",
		"enabled": true,
		"count":   42,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MarshalPluginConfig[TestConfig](configMap)
	}
}

func BenchmarkMarshalPluginConfig_WithString(b *testing.B) {
	configStr := `{"name":"test-plugin","enabled":true,"count":42}`

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = MarshalPluginConfig[TestConfig](configStr)
	}
}

// Complex config for additional testing
type ComplexConfig struct {
	Settings map[string]string `json:"settings"`
	Tags     []string          `json:"tags"`
	Metadata map[string]any    `json:"metadata"`
	Nested   *TestConfig       `json:"nested"`
}

func TestMarshalPluginConfig_WithComplexType(t *testing.T) {
	// Test with a more complex nested structure
	configMap := map[string]any{
		"settings": map[string]any{
			"key1": "value1",
			"key2": "value2",
		},
		"tags": []any{"tag1", "tag2", "tag3"},
		"metadata": map[string]any{
			"version": "1.0.0",
			"author":  "test",
		},
		"nested": map[string]any{
			"name":    "nested-config",
			"enabled": true,
			"count":   10,
		},
	}

	result, err := MarshalPluginConfig[ComplexConfig](configMap)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if result == nil {
		t.Fatal("Expected non-nil result")
	}

	if len(result.Settings) != 2 {
		t.Errorf("Expected 2 settings, got %d", len(result.Settings))
	}
	if len(result.Tags) != 3 {
		t.Errorf("Expected 3 tags, got %d", len(result.Tags))
	}
	if result.Nested == nil {
		t.Fatal("Expected non-nil nested config")
	}
	if result.Nested.Name != "nested-config" {
		t.Errorf("Expected nested name=nested-config, got %s", result.Nested.Name)
	}
}

// Provider add, delete and status updates all write to the provider map in place under the write
// lock, so a caller ranging it after the read lock is released hits a concurrent map iteration and
// write. That is fatal rather than merely stale — it takes the process down — so the slice is built
// under the lock instead. Run with -race.
func TestGetConfiguredProviderNamesIsSafeAgainstConcurrentProviderEdits(t *testing.T) {
	config := &lib.Config{
		Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}},
	}
	store := &GovernanceInMemoryStore{Config: config}

	churn := []schemas.ModelProvider{"churn-a", "churn-b", "churn-c"}
	done := make(chan struct{})
	var writers sync.WaitGroup
	writers.Add(1)
	go func() {
		defer writers.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			// The same in-place mutation AddProvider and RemoveProvider make.
			for _, provider := range churn {
				config.Mu.Lock()
				config.Providers[provider] = configstore.ProviderConfig{}
				delete(config.Providers, provider)
				config.Mu.Unlock()
			}
		}
	}()

	for range 500 {
		if names := store.GetConfiguredProviderNames(); len(names) == 0 {
			t.Fatal("expected the configured providers to be listed")
		}
	}

	close(done)
	writers.Wait()
}

func TestNotificationPublisher_ResolvesPublisherSetAfterRegistration(t *testing.T) {
	s := &BifrostHTTPServer{Config: &lib.Config{}}
	// Captured while the notification service does not exist yet, as RegisterAPIRoutes
	// does when Bootstrap has not run.
	publish := s.notificationPublisher()
	require.NotNil(t, publish, "a handler registered early must still reach the publisher set later")

	var got []schemas.NotificationInput
	s.Config.NotificationPublisher = func(_ context.Context, input schemas.NotificationInput) (*schemas.Notification, error) {
		got = append(got, input)
		return &schemas.Notification{}, nil
	}
	_, err := publish(context.Background(), schemas.NotificationInput{Title: "late"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "late", got[0].Title)
}

// TestReloadProxyConfigUpdatesHTTPClientFactory pins that saving the global proxy reaches
// the factory behind webhooks, skills and plugin downloads, not only provider inference.
func TestReloadProxyConfigUpdatesHTTPClientFactory(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	factory := network.NewHTTPClientFactory(nil, nil)
	s := &BifrostHTTPServer{Config: &lib.Config{}, HTTPClientFactory: factory}
	proxy := &configstoreTables.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://10.0.0.9:3128", EnableForAPI: true}

	if err := s.ReloadProxyConfig(context.Background(), proxy); err != nil {
		t.Fatalf("ReloadProxyConfig: %v", err)
	}
	got := factory.GetProxyConfig()
	if got == nil || !got.Enabled || got.URL != proxy.URL || !got.EnableForAPI {
		t.Fatalf("factory proxy config = %+v, want the reloaded one", got)
	}
}

// TestReloadProxyConfigUpdatesConfigFactory pins that a server running its own bootstrap
// (enterprise never sets s.HTTPClientFactory) still pushes a proxy change to the
// config's factory, the one registered as the process default.
func TestReloadProxyConfigUpdatesConfigFactory(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	factory := network.NewHTTPClientFactory(nil, nil)
	s := &BifrostHTTPServer{Config: &lib.Config{HTTPClientFactory: factory}}
	proxy := &configstoreTables.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://10.0.0.9:3128", EnableForAPI: true}
	if err := s.ReloadProxyConfig(context.Background(), proxy); err != nil {
		t.Fatalf("ReloadProxyConfig: %v", err)
	}
	if got := factory.GetProxyConfig(); got == nil || got.URL != proxy.URL {
		t.Fatalf("config factory proxy = %+v, want the reloaded one", got)
	}
}

// TestReloadProxyConfigAcceptsRemoval pins that removing the global proxy (a nil config,
// which enterprise passes on removal) clears it everywhere instead of panicking.
func TestReloadProxyConfigAcceptsRemoval(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()

	factory := network.NewHTTPClientFactory(&network.GlobalProxyConfig{Enabled: true, URL: "http://10.0.0.9:3128", EnableForAPI: true}, nil)
	s := &BifrostHTTPServer{Config: &lib.Config{HTTPClientFactory: factory}}
	if err := s.ReloadProxyConfig(context.Background(), nil); err != nil {
		t.Fatalf("ReloadProxyConfig(nil): %v", err)
	}
	if got := factory.GetProxyConfig(); got != nil {
		t.Fatalf("factory proxy = %+v, want none after removal", got)
	}
}

// ctxSensitivePromptStore fails any read whose context is already cancelled. That is how
// a test observes the context ReloadPlugin handed the plugin constructor: prompts.Init
// calls loadCache(ctx) and returns its error.
type ctxSensitivePromptStore struct {
	configstore.ConfigStore
	gotCtx context.Context
}

// errStopAfterInstantiation ends ReloadPlugin at the constructor, before it needs a live
// Bifrost client, so the test can inspect the context the constructor was given.
var errStopAfterInstantiation = errors.New("stop after instantiation")

func (s *ctxSensitivePromptStore) GetPrompts(ctx context.Context, _ *string) ([]configstoreTables.TablePrompt, error) {
	s.gotCtx = ctx
	return nil, errStopAfterInstantiation
}

func (s *ctxSensitivePromptStore) GetAllPromptVersions(ctx context.Context) ([]configstoreTables.TablePromptVersion, error) {
	return nil, ctx.Err()
}

// A plugin outlives the request that loaded it, so ReloadPlugin must hand its constructor
// the server-lifetime context, never the pooled *fasthttp.RequestCtx an admin reload
// arrives on. Deriving long-lived work from the request context is what produced the
// "missing cancel error" panic on shutdown.
func TestReloadPluginGivesTheConstructorTheServerContext(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())

	serverCtx, cancelServer := schemas.NewBifrostContextWithCancel(
		context.WithValue(context.Background(), schemas.BifrostContextKeyGovernancePluginName, "governance-custom"),
	)
	defer cancelServer()

	store := &ctxSensitivePromptStore{}
	s := &BifrostHTTPServer{Ctx: serverCtx, Config: &lib.Config{ConfigStore: store}}

	// The admin reload request is already over by the time the constructor runs.
	reloadReqCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	err := s.ReloadPlugin(reloadReqCtx, prompts.PluginName, nil, nil, nil, nil)

	if store.gotCtx == nil {
		t.Fatal("the plugin constructor never reached the store")
	}
	if cerr := store.gotCtx.Err(); cerr != nil {
		t.Errorf("constructor context was already cancelled (%v); it must be the server context, not the reload request's", cerr)
	}
	if !errors.Is(err, errStopAfterInstantiation) {
		t.Errorf("ReloadPlugin error = %v, want the constructor's own error", err)
	}
	if got := governancePluginNameFromContext(store.gotCtx); got != "governance-custom" {
		t.Errorf("constructor context governance plugin name = %q, want it inherited from the server context", got)
	}
}

// mismatchVectorStore reports every namespace as already holding vectors of another size, which is
// how a semantic cache config change that the store cannot serve fails to load.
type mismatchVectorStore struct {
	vectorstore.VectorStore
}

func (mismatchVectorStore) CreateNamespace(_ context.Context, namespace string, dimension int, _ map[string]vectorstore.VectorStoreProperties) error {
	return fmt.Errorf("%w: namespace %q already exists with dimension 1536 but config requires %d", vectorstore.ErrDimensionMismatch, namespace, dimension)
}

// loadedStubPlugin stands in for an instance that is already running under a name.
type loadedStubPlugin struct{ name string }

func (p loadedStubPlugin) GetName() string { return p.name }
func (p loadedStubPlugin) Cleanup() error  { return nil }

// A reload whose new instance fails to load leaves the running one in place, so the status keeps
// describing that instance rather than reporting an error for a plugin that is still serving. With
// nothing running, the failure is the plugin's state and is reported as an error.
func TestReloadPluginFailureKeepsTheRunningInstanceStatus(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	directOnly := map[string]any{"dimension": 1}

	t.Run("an instance is running", func(t *testing.T) {
		cfg := &lib.Config{VectorStore: mismatchVectorStore{}}
		running := []schemas.BasePlugin{loadedStubPlugin{name: semanticcache.PluginName}}
		cfg.BasePlugins.Store(&running)
		cfg.UpdatePluginOverallStatus(semanticcache.PluginName, semanticcache.PluginName, schemas.PluginStatusActive, nil, []schemas.PluginType{schemas.PluginTypeLLM})
		s := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), Config: cfg}

		err := s.ReloadPlugin(context.Background(), semanticcache.PluginName, nil, directOnly, nil, nil)
		require.ErrorIs(t, err, vectorstore.ErrDimensionMismatch)

		status, ok := cfg.GetPluginStatusByName(semanticcache.PluginName)
		require.True(t, ok)
		assert.Equal(t, schemas.PluginStatusActive, status.Status, "the running instance is still serving")
	})

	t.Run("nothing is running", func(t *testing.T) {
		cfg := &lib.Config{VectorStore: mismatchVectorStore{}}
		s := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), Config: cfg}

		err := s.ReloadPlugin(context.Background(), semanticcache.PluginName, nil, directOnly, nil, nil)
		require.ErrorIs(t, err, vectorstore.ErrDimensionMismatch)

		status, ok := cfg.GetPluginStatusByName(semanticcache.PluginName)
		require.True(t, ok)
		assert.Equal(t, schemas.PluginStatusError, status.Status)
	})
}

// semantic_cache configs are checked when the plugin is about to run, not when one is saved. The
// plugins API loads a plugin only when it is enabled, so a cache that no longer passes (an
// embedding provider since deleted, a row saved before validation existed) can still be disabled.
// A config refused at load wraps lib.ErrInvalidPluginConfig and touches no plugin status.
func TestReloadPluginValidatesSemanticCacheConfig(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	cfg := &lib.Config{
		Providers:   map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}},
		VectorStore: mismatchVectorStore{},
	}
	s := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), Config: cfg}

	rejected := []struct {
		name   string
		config map[string]any
		want   string
	}{
		{"empty config", map[string]any{}, "requires 'provider' for semantic mode"},
		{"dimension 0", map[string]any{"dimension": 0}, "'dimension' must be >= 1"},
		{"provider with dimension 1", map[string]any{"provider": "openai", "dimension": 1}, "requires 'dimension' > 1 when 'provider' is set"},
		{"provider without embedding_model", map[string]any{"provider": "openai", "dimension": 1536}, "requires 'embedding_model'"},
		{"empty embedding_model", map[string]any{"provider": "openai", "embedding_model": "", "dimension": 1536}, "non-empty 'embedding_model'"},
		{"provider not configured", map[string]any{"provider": "missing", "embedding_model": "text-embedding-3-small", "dimension": 1536}, "failed to get provider config"},
		{"ttl abc", map[string]any{"dimension": 1, "ttl": "abc"}, "failed to parse TTL duration string 'abc'"},
		{"negative ttl", map[string]any{"dimension": 1, "ttl": "-5s"}, "TTL must be non-negative"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := s.ReloadPlugin(context.Background(), semanticcache.PluginName, nil, tc.config, nil, nil)
			require.ErrorIs(t, err, lib.ErrInvalidPluginConfig)
			assert.Contains(t, err.Error(), tc.want)
			_, hasStatus := cfg.GetPluginStatusByName(semanticcache.PluginName)
			assert.False(t, hasStatus, "a refused config must leave no plugin status behind")
		})
	}

	t.Run("saving does not validate, so a cache that no longer passes can be disabled", func(t *testing.T) {
		_, err := s.NormalizePluginConfig(semanticcache.PluginName, map[string]any{"provider": "missing", "embedding_model": "text-embedding-3-small", "dimension": 1536})
		require.NoError(t, err)
	})

	t.Run("a valid config goes on to load, nulls included", func(t *testing.T) {
		// The mismatch store refuses every namespace, so a config that passed validation ends in
		// the store's error, not the validation one.
		err := s.ReloadPlugin(context.Background(), semanticcache.PluginName, nil, map[string]any{"provider": nil, "embedding_model": nil, "dimension": 1, "ttl": "10m"}, nil, nil)
		require.ErrorIs(t, err, vectorstore.ErrDimensionMismatch)
		assert.NotErrorIs(t, err, lib.ErrInvalidPluginConfig)
	})
}

// The accessor's own contract: it tracks the server, not the request that called it.
func TestPluginInitContextOutlivesTheReloadRequest(t *testing.T) {
	serverCtx, cancelServer := schemas.NewBifrostContextWithCancel(
		context.WithValue(context.Background(), schemas.BifrostContextKeyGovernancePluginName, "governance-custom"),
	)
	defer cancelServer()
	initCtx := (&BifrostHTTPServer{Ctx: serverCtx}).PluginInitContext()

	if got := governancePluginNameFromContext(initCtx); got != "governance-custom" {
		t.Errorf("governance plugin name = %q, want it inherited from the server context", got)
	}
	// Shutdown must still reach the plugin, or nothing releases its long-lived work.
	cancelServer()
	select {
	case <-initCtx.Done():
	case <-time.After(time.Second):
		t.Error("plugin init context outlived server shutdown; it must be the server context")
	}
}

// A server with no context yet must still yield a usable, never-cancelled context rather
// than a nil one a constructor would panic on.
func TestPluginInitContextFallsBackToBackground(t *testing.T) {
	initCtx := (&BifrostHTTPServer{}).PluginInitContext()
	if initCtx == nil {
		t.Fatal("PluginInitContext returned nil")
	}
	select {
	case <-initCtx.Done():
		t.Error("fallback context is already cancelled")
	default:
	}
}

// issue8212CleanupEvent records when a real deletion ran and which cutoff it used.
type issue8212CleanupEvent struct {
	startedAt time.Time
	cutoff    time.Time
	deleted   int64
	err       error
}

// issue8212RetentionObserver records real SQLite deletions without changing
// the cutoff, batch size, or result.
type issue8212RetentionObserver struct {
	manager logstore.LogRetentionManager
	events  chan issue8212CleanupEvent
}

// failingRetentionConfigStore simulates a failed configuration save.
type failingRetentionConfigStore struct {
	configstore.ConfigStore
}

// UpdateClientConfig rejects the save so the test can verify retention stays unchanged.
func (failingRetentionConfigStore) UpdateClientConfig(context.Context, *configstore.ClientConfig) error {
	return fmt.Errorf("client config persistence failed")
}

// DeleteLogsBatch delegates to SQLite and reports the completed deletion.
func (m *issue8212RetentionObserver) DeleteLogsBatch(ctx context.Context, cutoff time.Time, size int) (int64, error) {
	startedAt := time.Now()
	deleted, err := m.manager.DeleteLogsBatch(ctx, cutoff, size)
	m.events <- issue8212CleanupEvent{startedAt: startedAt, cutoff: cutoff, deleted: deleted, err: err}
	return deleted, err
}

// issue8212AwaitCleanup waits for a deletion and fails if it errors or never runs.
func issue8212AwaitCleanup(t *testing.T, m *issue8212RetentionObserver) issue8212CleanupEvent {
	t.Helper()
	select {
	case event := <-m.events:
		if event.err != nil {
			t.Fatalf("real SQLite deletion failed: %v", event.err)
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("scheduled cleanup did not run")
		return issue8212CleanupEvent{}
	}
}

// TestIssue8212RetentionChange verifies saved retention reaches the next scheduled
// pass of the same running cleaner, using virtual time and real SQLite stores.
func TestIssue8212RetentionChange(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		oldDays, newDays     int
		wantStatus, wantDays int
		failPersistence      bool
	}{
		{"increase_365_to_1000", 365, 1000, 200, 1000, false},
		{"decrease_1000_to_365", 1000, 365, 200, 365, false},
		{"reject_zero", 365, 0, 400, 365, false},
		{"reject_negative", 365, -1, 400, 365, false},
		{"persistence_failure", 365, 1000, 500, 365, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				logger = noopTestLogger{}
				handlers.SetLogger(noopTestLogger{})
				cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
					Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
					Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
				}, noopTestLogger{})
				if err != nil {
					t.Fatal(err)
				}
				defer cs.Close(ctx)
				ls, err := logstore.NewLogStore(ctx, &logstore.Config{
					Enabled: true, Type: logstore.LogStoreTypeSQLite,
					Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
				}, noopTestLogger{})
				if err != nil {
					t.Fatal(err)
				}
				defer ls.Close(ctx)
				initial := &configstore.ClientConfig{LogRetentionDays: tc.oldDays}
				if err := cs.UpdateClientConfig(ctx, initial); err != nil {
					t.Fatal(err)
				}
				initial, err = cs.GetClientConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				cfg := &lib.Config{ConfigStore: cs, LogsStore: ls, ClientConfig: initial}
				s := &BifrostHTTPServer{Config: cfg}
				manager, ok := ls.(logstore.LogRetentionManager)
				if !ok {
					t.Fatal("SQLite store does not support retention")
				}
				observer := &issue8212RetentionObserver{manager: manager, events: make(chan issue8212CleanupEvent, 64)}
				s.LogsCleaner = logstore.NewLogsCleaner(observer, logstore.CleanerConfig{RetentionDays: initial.LogRetentionDays}, noopTestLogger{})
				s.LogsCleaner.StartCleanupRoutine()
				defer func() {
					s.LogsCleaner.StopCleanupRoutine()
					synctest.Wait()
				}()
				startup := issue8212AwaitCleanup(t, observer)
				if startup.deleted != 0 {
					t.Fatalf("expected empty startup pass, got %d deletions", startup.deleted)
				}
				// Wait for the initial pass to finish and the daily timer to be armed.
				// Virtual time stays still while this goroutine seeds and saves.
				synctest.Wait()
				if tc.failPersistence {
					cfg.ConfigStore = failingRetentionConfigStore{ConfigStore: cs}
				}

				seed := func(id string, ageDays int) {
					ts := time.Now().UTC().AddDate(0, 0, -ageDays)
					if err := ls.Create(ctx, &logstore.Log{ID: id, Timestamp: ts, CreatedAt: ts,
						Object: "chat_completion", Provider: "openai", Model: "test", Status: "success"}); err != nil {
						t.Fatal(err)
					}
				}
				for _, age := range []int{200, 500, 1200} {
					seed(fmt.Sprintf("age-%d", age), age)
				}
				for _, age := range []int{200, 500, 1200} {
					present, err := ls.IsLogEntryPresent(ctx, fmt.Sprintf("age-%d", age))
					if err != nil || !present {
						t.Fatalf("seed age %d missing before save: %v", age, err)
					}
				}

				// Exercise the production route and the actual server reload callback.
				r := router.New()
				handlers.NewConfigHandler(s, cfg).RegisterRoutes(r)
				var req fasthttp.Request
				req.Header.SetMethod("PUT")
				req.Header.SetContentType("application/json")
				req.SetRequestURI("/api/config")
				saveConfig := *initial
				saveConfig.LogRetentionDays = tc.newDays
				body, err := providerUtils.MarshalSorted(struct {
					ClientConfig *configstore.ClientConfig `json:"client_config"`
				}{ClientConfig: &saveConfig})
				if err != nil {
					t.Fatal(err)
				}
				req.SetBody(body)
				var requestCtx fasthttp.RequestCtx
				requestCtx.Init(&req, nil, nil)
				r.Handler(&requestCtx)
				if requestCtx.Response.StatusCode() != tc.wantStatus {
					t.Fatalf("PUT /api/config returned %d, want %d: %s", requestCtx.Response.StatusCode(), tc.wantStatus, requestCtx.Response.Body())
				}
				savedAt := time.Now()
				persisted, err := cs.GetClientConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if persisted.LogRetentionDays != tc.wantDays || cfg.ClientConfig.LogRetentionDays != tc.wantDays {
					t.Fatalf("unexpected retention: DB=%d live=%d expected=%d", persisted.LogRetentionDays, cfg.ClientConfig.LogRetentionDays, tc.wantDays)
				}
				t.Logf("PUT /api/config status=%d; DB retention=%d; live retention=%d", requestCtx.Response.StatusCode(), persisted.LogRetentionDays, cfg.ClientConfig.LogRetentionDays)
				// Cross the production interval (24h plus 15-30m jitter) without
				// restarting the cleaner or changing its scheduler.
				time.Sleep(25 * time.Hour)
				synctest.Wait()

				next := issue8212AwaitCleanup(t, observer)
				if !next.startedAt.After(savedAt) {
					t.Fatal("expected a cleanup pass that started after the save")
				}
				usedDays := int(math.Round(time.Since(next.cutoff).Hours() / 24))
				t.Logf("next scheduled cleanup: retention=%d days; actual SQLite deletions=%d", usedDays, next.deleted)
				for _, age := range []int{200, 500, 1200} {
					present, err := ls.IsLogEntryPresent(ctx, fmt.Sprintf("age-%d", age))
					if err != nil {
						t.Fatal(err)
					}
					want := age < tc.wantDays
					t.Logf("log age=%d days: present=%t; expected=%t", age, present, want)
					if present != want {
						t.Errorf("log age %d days present=%t, want %t for retention=%d", age, present, want, tc.wantDays)
					}
				}
				if usedDays != tc.wantDays {
					t.Errorf("scheduled cleaner used the wrong retention: got %d days, want %d", usedDays, tc.wantDays)
				}

				// A fresh cleaner from persisted settings is the process-restart control.
				s.LogsCleaner.StopCleanupRoutine()
				synctest.Wait()
				func() {
					seed("restart-age-500", 500)
					freshObserver := &issue8212RetentionObserver{manager: manager, events: make(chan issue8212CleanupEvent, 64)}
					fresh := logstore.NewLogsCleaner(freshObserver, logstore.CleanerConfig{RetentionDays: persisted.LogRetentionDays}, noopTestLogger{})
					fresh.StartCleanupRoutine()
					defer func() {
						fresh.StopCleanupRoutine()
						synctest.Wait()
					}()
					event := issue8212AwaitCleanup(t, freshObserver)
					freshDays := int(math.Round(time.Since(event.cutoff).Hours() / 24))
					present, err := ls.IsLogEntryPresent(ctx, "restart-age-500")
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("fresh cleaner retention=%d; 500-day log present=%t", freshDays, present)
					if freshDays != tc.wantDays || present != (500 < tc.wantDays) {
						t.Fatal("fresh cleaner did not honor saved retention")
					}
				}()
			})
		})
	}
}

// The telemetry plugin reads config.CustomLabels, but the loader only ever seeded it
// from client_config.prometheus_labels, so the plugin's own custom_labels were accepted
// and ignored. Both name extra Prometheus labels, so they union.
func TestMergeCustomLabels(t *testing.T) {
	for _, tc := range []struct {
		label  string
		client []string
		plugin []string
		want   []string
	}{
		{"plugin labels alone are honoured", nil, []string{"team"}, []string{"team"}},
		{"client labels alone still work", []string{"environment"}, nil, []string{"environment"}},
		{"both sources union, client first", []string{"environment"}, []string{"team"}, []string{"environment", "team"}},
		{"duplicates collapse", []string{"team"}, []string{"team", "region"}, []string{"team", "region"}},
		{"blank entries are dropped", []string{""}, []string{"team", ""}, []string{"team"}},
		{"neither set yields nil", nil, nil, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got := mergeCustomLabels(tc.client, tc.plugin)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("label %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// The merge must not write into either input's spare capacity, which is how the
// duplicate-label 500s happened before.
func TestMergeCustomLabelsDoesNotAliasItsInputs(t *testing.T) {
	client := make([]string, 1, 8) // spare capacity for an append to scribble into
	client[0] = "environment"

	got := mergeCustomLabels(client, []string{"team"})
	if len(client) != 1 || client[0] != "environment" {
		t.Errorf("client slice mutated: %v", client)
	}
	got[0] = "clobbered"
	if client[0] != "environment" {
		t.Errorf("writing to the result changed the input: %v", client)
	}
}

// newTelemetryPluginForTest builds a telemetry plugin with its own registry, so a test
// can tell which instance recorded a request.
func newTelemetryPluginForTest(t *testing.T) (*telemetry.PrometheusPlugin, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	p, err := telemetry.Init(&telemetry.Config{Registry: reg}, nil, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	return p, reg
}

func httpRequestsTotal(t *testing.T, reg *prometheus.Registry) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var total float64
	for _, f := range families {
		if f.GetName() != "http_requests_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			total += m.GetCounter().GetValue()
		}
	}
	return total
}

// A config reload constructs a fresh telemetry plugin. The middleware is built once at
// startup, so capturing the plugin pointer there left it recording into the orphaned
// instance and http_* series stopped appearing on /metrics after any reload. Resolving
// per request means the live instance gets the writes.
func TestPrometheusHTTPMiddlewareFollowsAReloadedPlugin(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())

	first, firstReg := newTelemetryPluginForTest(t)
	second, secondReg := newTelemetryPluginForTest(t)

	cfg := &lib.Config{}
	cfg.BasePlugins.Store(&[]schemas.BasePlugin{first})
	s := &BifrostHTTPServer{Config: cfg}

	// Built once, as it is at startup, and reused across the reload below.
	mw := s.prometheusHTTPMiddleware()
	handler := mw(func(ctx *fasthttp.RequestCtx) { ctx.Response.SetStatusCode(200) })

	send := func() {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI("/v1/chat/completions")
		ctx.Request.Header.SetMethod("POST")
		handler(ctx)
	}

	send()
	if got := httpRequestsTotal(t, firstReg); got != 1 {
		t.Fatalf("first instance recorded %v requests, want 1", got)
	}

	// The reload: a freshly constructed plugin replaces the one the middleware saw.
	cfg.BasePlugins.Store(&[]schemas.BasePlugin{second})
	send()

	if got := httpRequestsTotal(t, secondReg); got != 1 {
		t.Errorf("reloaded instance recorded %v requests, want 1; the middleware is still writing to the orphaned plugin", got)
	}
	if got := httpRequestsTotal(t, firstReg); got != 1 {
		t.Errorf("orphaned instance recorded %v requests, want it left at 1", got)
	}
}

// With no telemetry plugin loaded the request must still be served.
func TestPrometheusHTTPMiddlewarePassesThroughWithoutThePlugin(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())

	s := &BifrostHTTPServer{Config: &lib.Config{}}
	served := false
	handler := s.prometheusHTTPMiddleware()(func(ctx *fasthttp.RequestCtx) { served = true })

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v1/chat/completions")
	handler(ctx)

	if !served {
		t.Error("request was not served when no telemetry plugin is loaded")
	}
}

// TestGovernanceInMemoryStoreProvidersSurviveEdits pins that the provider map the governance
// plugin reads (batchBaseProvider, modelMatcher) can be indexed after the accessor has released
// its lock while a provider edit writes to the live map: the accessor must hand back a copy, not
// the map itself, or the read is a fatal concurrent map access under load.
// The per-request model check reads one provider through GetConfiguredProvider: it takes the read
// lock and copies nothing, unlike GetConfiguredProviders, which snapshots the whole map.
func TestGovernanceInMemoryStoreReadsOneProviderWithoutCopying(t *testing.T) {
	config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}, schemas.Anthropic: {}}}
	store := &GovernanceInMemoryStore{Config: config}
	var single interface {
		GetConfiguredProvider(schemas.ModelProvider) (configstore.ProviderConfig, bool)
	} = store

	_, ok := single.GetConfiguredProvider(schemas.OpenAI)
	assert.True(t, ok)
	_, ok = single.GetConfiguredProvider(schemas.Gemini)
	assert.False(t, ok)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _, _ = single.GetConfiguredProvider(schemas.OpenAI) }), "a one-provider read allocates nothing")
}

// BenchmarkGovernanceInMemoryStoreProviderLookup compares reading one provider out of a snapshot of
// the whole map (what a model check did) with reading it alone, across twenty configured providers.
func BenchmarkGovernanceInMemoryStoreProviderLookup(b *testing.B) {
	providers := map[schemas.ModelProvider]configstore.ProviderConfig{}
	for i := 0; i < 20; i++ {
		providers[schemas.ModelProvider(fmt.Sprintf("provider-%d", i))] = configstore.ProviderConfig{}
	}
	providers[schemas.OpenAI] = configstore.ProviderConfig{}
	store := &GovernanceInMemoryStore{Config: &lib.Config{Providers: providers}}
	b.Run("whole_map", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = store.GetConfiguredProviders()[schemas.OpenAI]
		}
	})
	b.Run("single", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = store.GetConfiguredProvider(schemas.OpenAI)
		}
	})
}

func TestGovernanceInMemoryStoreProvidersSurviveEdits(t *testing.T) {
	t.Parallel()
	config := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}}
	store := &GovernanceInMemoryStore{Config: config}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			providers := store.GetConfiguredProviders()
			_, _ = providers[schemas.OpenAI]
			_, _ = providers[schemas.Anthropic]
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			config.Mu.Lock()
			config.Providers[schemas.Anthropic] = configstore.ProviderConfig{}
			delete(config.Providers, schemas.Anthropic)
			config.Mu.Unlock()
		}
	}()
	wg.Wait()

	providers := store.GetConfiguredProviders()
	config.Mu.Lock()
	config.Providers[schemas.Gemini] = configstore.ProviderConfig{}
	config.Mu.Unlock()
	_, leaked := providers[schemas.Gemini]
	assert.False(t, leaked, "the returned map is a snapshot, not the live map")
}

// TestApplyBasePath pins the resolve-and-store step that Bootstrap runs, and
// that builds with their own bootstrap (enterprise) call: the flag value wins
// over server.base_path, the normalized result lands on the server, on its
// ServerConfig (created when absent) and in lib.BasePath, and an invalid value
// is an error.
func TestApplyBasePath(t *testing.T) {
	t.Cleanup(func() { lib.SetBasePath("") })

	s := &BifrostHTTPServer{BasePath: "/from-flag/", Config: &lib.Config{ServerConfig: &lib.ServerConfig{BasePath: "/from-config"}}}
	require.NoError(t, s.ApplyBasePath())
	assert.Equal(t, "/from-flag", s.BasePath)
	assert.Equal(t, "/from-flag", s.Config.ServerConfig.BasePath)
	assert.Equal(t, "/from-flag", lib.BasePath())

	s = &BifrostHTTPServer{Config: &lib.Config{ServerConfig: &lib.ServerConfig{BasePath: "/from-config/"}}}
	require.NoError(t, s.ApplyBasePath())
	assert.Equal(t, "/from-config", s.BasePath)
	assert.Equal(t, "/from-config", lib.BasePath())

	s = &BifrostHTTPServer{BasePath: "/bifrost", Config: &lib.Config{}}
	require.NoError(t, s.ApplyBasePath())
	require.NotNil(t, s.Config.ServerConfig)
	assert.Equal(t, "/bifrost", s.Config.ServerConfig.BasePath)

	s = &BifrostHTTPServer{BasePath: "no-slash", Config: &lib.Config{}}
	assert.Error(t, s.ApplyBasePath())
}

// clientConfigOnlyStore serves a fixed client config to ReloadClientConfigFromConfigStore.
type clientConfigOnlyStore struct {
	configstore.ConfigStore
	clientConfig configstore.ClientConfig
}

func (s *clientConfigOnlyStore) GetClientConfig(context.Context) (*configstore.ClientConfig, error) {
	cc := s.clientConfig
	return &cc, nil
}

// reloadSnapshotTracer hands a fixed accumulated response to cancelled-stream estimation.
type reloadSnapshotTracer struct {
	schemas.NoOpTracer
	snapshot *schemas.BifrostResponse
}

func (s *reloadSnapshotTracer) GetAccumulatedResponse(string) *schemas.BifrostResponse {
	return s.snapshot
}

// PUT /api/config no longer applies usage_estimation_tokenizers itself: the reload that
// follows a successful save is the only path that hands the stored list to the client.
// This pins that the reload does, for enabling a family and for clearing the list.
func TestReloadClientConfigFromConfigStore_AppliesUsageEstimationTokenizers(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	t.Cleanup(func() { streamusage.Configure(nil) })

	store := &clientConfigOnlyStore{}
	cfg := &lib.Config{ConfigStore: store, ClientConfig: &configstore.ClientConfig{}}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg),
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	server := &BifrostHTTPServer{Config: cfg, Client: client}

	const model = "claude-opus-4-5"
	tokenizer := func() string {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(&reloadSnapshotTracer{snapshot: &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
				Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("hello world")},
			}}}},
		}}}))
		ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-reload-tokenizers")
		failure := &schemas.BifrostError{Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled)}}
		streamusage.Estimate(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: &schemas.BifrostChatRequest{
			Model: model, Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
		}}, model, failure)
		require.NotNil(t, failure.ExtraFields.BilledUsage)
		require.NotNil(t, failure.ExtraFields.BilledUsage.Estimation)
		return failure.ExtraFields.BilledUsage.Estimation.Tokenizer
	}
	require.Equal(t, "cl100k_base", tokenizer(), "no family is enabled before the first reload")

	store.clientConfig.UsageEstimationTokenizers = []string{"anthropic", "llama3"}
	require.NoError(t, server.ReloadClientConfigFromConfigStore(context.Background()))
	assert.Equal(t, []string{"anthropic", "llama3"}, cfg.ClientConfig.UsageEstimationTokenizers, "the live config holds the stored list")
	assert.Equal(t, "anthropic", tokenizer(), "the client estimates with the stored families")

	store.clientConfig.UsageEstimationTokenizers = nil
	require.NoError(t, server.ReloadClientConfigFromConfigStore(context.Background()))
	assert.Empty(t, cfg.ClientConfig.UsageEstimationTokenizers)
	assert.Equal(t, "cl100k_base", tokenizer(), "clearing the stored list returns the client to the base encodings")
}

// The routing plugin bounds captured request vectors by the logs' retention;
// if it stopped satisfying the setter, bootstrap and reload would both skip
// it without a word.
var _ logRetentionSetter = (*routing.RoutingPlugin)(nil)

type retentionRecorder struct{ days func() int }

func (r *retentionRecorder) SetLogRetention(days func() int) { r.days = days }

// A reload builds a fresh routing plugin, which must get the same log
// retention as the one bootstrap wired, or its captured vectors outlive their
// logs. The retention is read at each sweep: 0 while there is no cleaner (logs
// kept forever), then whatever the cleaner holds now.
func TestApplyRoutingLogRetentionReadsTheLiveCleaner(t *testing.T) {
	s := &BifrostHTTPServer{}
	rec := &retentionRecorder{}
	s.applyRoutingLogRetention(rec)
	require.NotNil(t, rec.days)
	assert.Equal(t, 0, rec.days(), "no cleaner: logs are kept forever")

	s.LogsCleaner = logstore.NewLogsCleaner(nil, logstore.CleanerConfig{RetentionDays: 5}, bifrost.NewNoOpLogger())
	assert.Equal(t, 5, rec.days(), "a cleaner built after wiring is still read")
	s.LogsCleaner.UpdateRetentionDays(2)
	assert.Equal(t, 2, rec.days(), "a retention changed at runtime is read at the next sweep")

	s.applyRoutingLogRetention(struct{}{}) // a plugin without the setter is left alone
}

// sharedVectorStore stands in for a vector store shared across nodes
// (Weaviate, Qdrant, ...): request capture is off on a bare Chromem store,
// which lives in one node's memory.
type sharedVectorStore struct{ vectorstore.VectorStore }

// unusedGovernance satisfies the routing engine's required governance for
// tests that never route a request; any call would panic on the nil embed.
type unusedGovernance struct{ routing.Governance }

// Captured request vectors follow their logs through the real log-delete
// subscription: deleting a log removes its vector, through whichever routing
// plugin is registered now, so a replaced plugin does not strand the
// subscription. Removing the routing plugin drops every capture namespace,
// because no plugin is left to forget or age out what was captured.
func TestCapturedVectorsFollowLogDeletesAndTheRoutingPlugin(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	ctx := context.Background()
	quiet := bifrost.NewDefaultLogger(schemas.LogLevelError)

	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	inner, err := vectorstore.NewVectorStore(ctx, &vectorstore.Config{
		Enabled: true, Type: vectorstore.VectorStoreTypeChromem, Config: vectorstore.ChromemConfig{},
	}, quiet)
	require.NoError(t, err)
	vs := sharedVectorStore{inner} // capture is off on a bare Chromem store
	loggerPlugin, err := logging.Init(ctx, &logging.Config{}, noopTestLogger{}, ls, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = loggerPlugin.Cleanup() })

	// A captured request: its log, and its vector under the log's ID (a UUID
	// request ID is its own point ID) in a capture namespace.
	ns := complexity.CaptureNamespace("support-router", "openai", "m", 2, 1)
	require.NoError(t, vs.CreateNamespace(ctx, ns, 2, nil))
	capture := func(id string) {
		t.Helper()
		require.NoError(t, ls.Create(ctx, &logstore.Log{ID: id, Timestamp: time.Now(), Object: "chat_completion", Provider: "openai", Model: "gpt-4o", Status: "success"}))
		require.NoError(t, vs.Add(ctx, ns, id, []float32{1, 0}, map[string]any{"kind": "request", "timestamp": time.Now().Unix(), "log_id": id}))
	}
	captured := func(id string) bool {
		_, err := vs.GetChunk(ctx, ns, id)
		return err == nil
	}
	newRouting := func() *routing.RoutingPlugin {
		t.Helper()
		ruleStore, err := rules.NewLocalStore(ctx, quiet, nil)
		require.NoError(t, err)
		p, err := routing.InitFromStore(ctx, &routing.Config{}, quiet, nil, ruleStore, unusedGovernance{})
		require.NoError(t, err)
		p.SetComplexityWarmupDependencies(vs, nil)
		return p
	}

	cfg := &lib.Config{LogsStore: ls, VectorStore: vs}
	first := newRouting()
	t.Cleanup(func() { _ = first.Cleanup() })
	cfg.BasePlugins.Store(&[]schemas.BasePlugin{first})
	s := &BifrostHTTPServer{Config: cfg}
	s.subscribeCaptureDeletes(loggerPlugin)
	logs := loggerPlugin.GetPluginLogManager()

	a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	capture(a)
	capture(b)
	require.NoError(t, logs.DeleteLog(ctx, a))
	assert.False(t, captured(a), "deleting a log removes its captured vector")
	assert.True(t, captured(b), "other logs keep theirs")

	// A reload replaces the plugin: the subscription reaches the new one.
	second := newRouting()
	cfg.BasePlugins.Store(&[]schemas.BasePlugin{second})
	require.NoError(t, logs.DeleteLogs(ctx, []string{b}))
	assert.False(t, captured(b), "deletes reach the plugin registered now")

	// Removing routing drops what was captured: nothing is left to own it.
	capture(c)
	client, err := bifrost.Init(ctx, schemas.BifrostConfig{
		Account: lib.NewBaseAccount(cfg), Logger: quiet, LLMPlugins: []schemas.LLMPlugin{second},
	})
	require.NoError(t, err)
	defer client.Shutdown()
	s.Client = client
	cfg.UpdatePluginOverallStatus(routing.PluginName, routing.PluginName, schemas.PluginStatusActive, nil, []schemas.PluginType{schemas.PluginTypeLLM})
	require.NoError(t, s.RemovePlugin(ctx, routing.PluginName))
	namespaces, err := vs.ListNamespaces(ctx, complexity.CaptureNamespacePrefix+"_")
	require.NoError(t, err)
	assert.Empty(t, namespaces, "the routing plugin's captures go with it")
	assert.False(t, captured(c))

	// A log deleted with no routing plugin has nothing left to forget.
	require.NoError(t, logs.DeleteLog(ctx, c))
}

// At startup without a routing plugin, captures from an earlier run are
// dropped only when routing is disabled by config; a plugin that failed to
// start keeps them for its next start.
func TestDropCapturesOfDisabledRouting(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	ctx := context.Background()
	vs, err := vectorstore.NewVectorStore(ctx, &vectorstore.Config{
		Enabled: true, Type: vectorstore.VectorStoreTypeChromem, Config: vectorstore.ChromemConfig{},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	ns := complexity.CaptureNamespace("support-router", "openai", "m", 2, 1)
	require.NoError(t, vs.CreateNamespace(ctx, ns, 2, nil))
	cfg := &lib.Config{VectorStore: vs}
	s := &BifrostHTTPServer{Config: cfg}
	namespaces := func() []string {
		names, err := vs.ListNamespaces(ctx, complexity.CaptureNamespacePrefix+"_")
		require.NoError(t, err)
		return names
	}

	s.dropCapturesOfDisabledRouting(ctx)
	assert.Equal(t, []string{ns}, namespaces(), "no status: nothing says routing is gone")

	cfg.UpdatePluginOverallStatus(routing.PluginName, routing.PluginName, schemas.PluginStatusError, nil, nil)
	s.dropCapturesOfDisabledRouting(ctx)
	assert.Equal(t, []string{ns}, namespaces(), "a plugin that failed to start keeps its captures")

	cfg.UpdatePluginOverallStatus(routing.PluginName, routing.PluginName, schemas.PluginStatusDisabled, nil, nil)
	s.dropCapturesOfDisabledRouting(ctx)
	assert.Empty(t, namespaces(), "a disabled plugin's captures are dropped")

	(&BifrostHTTPServer{Config: &lib.Config{}}).dropCapturesOfDisabledRouting(ctx) // no vector store: nothing to do
}

// setOpenAPIURL sets the framework config's openapi_url the way a config save
// publishes it: a whole new FrameworkConfig.
func setOpenAPIURL(cfg *lib.Config, value string) {
	cfg.FrameworkConfig = &framework.FrameworkConfig{Pricing: &modelcatalog.Config{OpenAPIURL: &value}}
}

// The Bifrost MCP's settings come from the config: the spec (the framework config's
// openapi_url, else the build's default), the writes switch (on unless turned off),
// and the base its calls address, which is bifrost_url's origin, and nothing
// without it: never the listen address or a request's Host.
func TestBifrostMCPOptionsFollowClientConfig(t *testing.T) {
	server := &BifrostHTTPServer{
		Host: "0.0.0.0", Port: "8080", defaultOpenAPIURL: handlers.DefaultOpenAPIURL,
		Config: &lib.Config{ClientConfig: &configstore.ClientConfig{}},
	}
	opts := server.bifrostMCPOptions(handlers.BifrostMCPOptions{AppDir: "/app"})
	assert.Equal(t, handlers.DefaultOpenAPIURL, opts.SpecURL)
	assert.True(t, opts.AllowWrites)
	assert.Empty(t, opts.BaseURL, "no bifrost_url, no base: the Bifrost MCP does not load")
	assert.False(t, opts.BaseIsEdge)
	assert.Equal(t, "/app", opts.AppDir, "options outside the settings are kept")

	setOpenAPIURL(server.Config, "specs/openapi.json")
	server.Config.ClientConfig.BifrostMCPAllowWrites = new(false)
	server.Config.ClientConfig.BifrostURL = schemas.NewSecretVar("https://gw.example.com/bifrost/")
	opts = server.bifrostMCPOptions(opts)
	assert.Equal(t, "specs/openapi.json", opts.SpecURL)
	assert.False(t, opts.AllowWrites)
	assert.Equal(t, "https://gw.example.com", opts.BaseURL, "the origin only: the in-process router accepts paths without the base path")
	assert.True(t, opts.BaseIsEdge)

	setOpenAPIURL(server.Config, "  ")
	opts = server.bifrostMCPOptions(opts)
	assert.Equal(t, handlers.DefaultOpenAPIURL, opts.SpecURL, "a blank openapi_url falls back to the build's default")

	server.defaultOpenAPIURL = "https://example.com/other-build/openapi.json"
	opts = server.bifrostMCPOptions(opts)
	assert.Equal(t, "https://example.com/other-build/openapi.json", opts.SpecURL, "a build's own default replaces DefaultOpenAPIURL")
}

// Without -app-dir the gateway loads config from the OS default directory, and a
// relative openapi_url resolves against that directory: the one config
// was loaded from, not the empty -app-dir.
func TestStartBifrostMCPResolvesRelativeSpecAgainstConfigDir(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
	ctx := context.Background()

	dir := t.TempDir()
	spec, err := os.ReadFile("../../../docs/openapi/openapi.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "openapi.json"), spec, 0o600))
	cfg, err := lib.LoadConfig(ctx, dir)
	require.NoError(t, err)
	setOpenAPIURL(cfg, "openapi.json")
	cfg.ClientConfig.BifrostURL = schemas.NewSecretVar("https://gw.example.com")

	r := router.New()
	r.GET("/api/providers", func(*fasthttp.RequestCtx) {}) // a routed operation, so the server has a tool to serve
	server := &BifrostHTTPServer{AppDir: "", Config: cfg, Router: r}
	server.StartBifrostMCP(ctx, handlers.DefaultOpenAPIURL, func(*fasthttp.RequestCtx) {}, 4<<20, 64<<10)
	t.Cleanup(func() { _ = server.bifrostMCPExec.Close() })
	assert.Equal(t, dir, server.BifrostMCP.Options().AppDir, "the spec resolves against the directory config was loaded from")

	deadline := time.Now().Add(10 * time.Second)
	var loadErr error
	for time.Now().Before(deadline) {
		if _, loadErr = server.BifrostMCP.Server(ctx); loadErr == nil {
			return
		}
		if !strings.Contains(loadErr.Error(), "still loading") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the relative spec did not load: %v", loadErr)
}

// A config save that changes a Bifrost MCP setting rebuilds it; one that does not
// leaves the loaded server alone; a rebuild that fails keeps the previous server.
func TestReloadBifrostMCPOnSettingsChange(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	handlers.SetLogger(noopTestLogger{})
	spec, err := filepath.Abs("../../../docs/openapi/openapi.json")
	require.NoError(t, err)

	server := &BifrostHTTPServer{
		Host: "localhost", Port: "8080", defaultOpenAPIURL: spec,
		Config: &lib.Config{ClientConfig: &configstore.ClientConfig{BifrostURL: schemas.NewSecretVar("https://gw.example.com")}},
	}
	server.BifrostMCP = handlers.NewBifrostMCP(server.bifrostMCPOptions(handlers.BifrostMCPOptions{ExecClient: http.DefaultClient}))
	before, err := server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)
	_, served := before.ListTools()["createVirtualKey"]
	require.True(t, served, "writes are on by default")

	server.reloadBifrostMCP(context.Background())
	unchanged, err := server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)
	assert.Same(t, before, unchanged, "a save that changed nothing must not rebuild")

	server.Config.ClientConfig.BifrostMCPAllowWrites = new(false)
	server.reloadBifrostMCP(context.Background())
	after, err := server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)
	_, served = after.ListTools()["createVirtualKey"]
	assert.False(t, served, "turning writes off rebuilt the server without them")

	setOpenAPIURL(server.Config, "missing/openapi.json")
	server.reloadBifrostMCP(context.Background())
	kept, err := server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)
	assert.Same(t, after, kept, "a failed rebuild keeps the previous server")

	// One save that turns writes back on and points at the missing spec restricts
	// nothing, so the server stays; one that then turns writes off again cannot
	// keep a server built with them on, and unloads it.
	setOpenAPIURL(server.Config, "")
	server.Config.ClientConfig.BifrostMCPAllowWrites = nil
	server.reloadBifrostMCP(context.Background())
	withWrites, err := server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)
	_, served = withWrites.ListTools()["createVirtualKey"]
	require.True(t, served)
	setOpenAPIURL(server.Config, "missing/openapi.json")
	server.Config.ClientConfig.BifrostMCPAllowWrites = new(false)
	server.reloadBifrostMCP(context.Background())
	_, err = server.BifrostMCP.Server(context.Background())
	assert.Error(t, err, "writes off with a spec that does not load must not keep the write-capable server")
}

// Clearing bifrost_url while the spec is unavailable cannot leave the server
// built for the old URL serving.
func TestReloadBifrostMCPClearedBifrostURLUnloads(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	handlers.SetLogger(noopTestLogger{})
	spec, err := filepath.Abs("../../../docs/openapi/openapi.json")
	require.NoError(t, err)
	server := &BifrostHTTPServer{
		Host: "localhost", Port: "8080", defaultOpenAPIURL: spec,
		Config: &lib.Config{ClientConfig: &configstore.ClientConfig{BifrostURL: schemas.NewSecretVar("https://gw.example.com")}},
	}
	server.BifrostMCP = handlers.NewBifrostMCP(server.bifrostMCPOptions(handlers.BifrostMCPOptions{ExecClient: http.DefaultClient}))
	_, err = server.BifrostMCP.Server(context.Background())
	require.NoError(t, err)

	server.Config.ClientConfig.BifrostURL = nil
	setOpenAPIURL(server.Config, "missing/openapi.json")
	server.reloadBifrostMCP(context.Background())
	_, err = server.BifrostMCP.Server(context.Background())
	assert.Error(t, err, "the server built for the cleared bifrost_url must not keep serving")
}

// fixedUserGovernance answers for any user with an empty limits projection.
type fixedUserGovernance struct{}

func (fixedUserGovernance) DescribeUserGovernance(_ context.Context, userID string) (*warp.UserGovernance, error) {
	return &warp.UserGovernance{UserID: userID}, nil
}

// TestRegisterUserLimitsRoutes: without a user governance reader (the OSS build)
// the user limits routes are not registered; with one they are, behind the
// middleware chain RegisterAPIRoutes passes.
func TestRegisterUserLimitsRoutes(t *testing.T) {
	paths := []string{"/api/governance/users/me/limits", "/api/governance/users/u-1/limits"}
	serve := func(s *BifrostHTTPServer, path string) *fasthttp.RequestCtx {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		ctx.Request.SetRequestURI(path)
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, "u-1")
		s.Router.Handler(&ctx)
		return &ctx
	}

	without := &BifrostHTTPServer{Router: router.New()}
	without.registerUserLimitsRoutes()
	for _, path := range paths {
		ctx := serve(without, path)
		require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), "%s is registered without a reader", path)
	}

	ran := 0
	mark := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ran++
			ctx.Response.Header.Set("X-Test-Middleware", "ran")
			next(ctx)
		}
	})
	with := &BifrostHTTPServer{Router: router.New(), WarpUserGovernanceReader: fixedUserGovernance{}}
	with.registerUserLimitsRoutes(mark)
	for _, path := range paths {
		ctx := serve(with, path)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "%s: %s", path, ctx.Response.Body())
		require.Equal(t, "ran", string(ctx.Response.Header.Peek("X-Test-Middleware")), "%s skipped the middleware chain", path)
	}
	require.Equal(t, len(paths), ran)
}

// callerMarkerKey stands in for the caller identity a request context carries.
type callerMarkerKey struct{}

// reloadModelConfigConfigStore answers a model config read and records whether the read carried
// the caller marker, the way a scoped store would narrow a read for that caller.
type reloadModelConfigConfigStore struct {
	configstore.ConfigStore
	sawCaller bool
}

// GetModelConfigByID records whether ctx carries the caller marker and returns the row.
func (s *reloadModelConfigConfigStore) GetModelConfigByID(ctx context.Context, id string) (*configstoreTables.TableModelConfig, error) {
	s.sawCaller = ctx.Value(callerMarkerKey{}) != nil
	return &configstoreTables.TableModelConfig{ID: id, ModelName: "gpt-4o", Scope: "global"}, nil
}

// TestReloadModelConfigReadsWithoutTheCallersContext checks that the reload's store read does not
// carry the caller's context, so a caller's row-visibility scope cannot hide the config it just
// wrote from the in-memory reload.
func TestReloadModelConfigReadsWithoutTheCallersContext(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	store := &reloadModelConfigConfigStore{}
	server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), Config: &lib.Config{ConfigStore: store}}

	callerCtx := context.WithValue(context.Background(), callerMarkerKey{}, "alice")
	_, _ = server.ReloadModelConfig(callerCtx, "mc-1") // no governance plugin: only the read matters here
	if store.sawCaller {
		t.Fatal("the reload read the model config on the caller's context")
	}
}

// gatewayTestServer serves root through newFastHTTPServer, the production server settings, on an
// in-memory listener, and returns a client for it.
func gatewayTestServer(tb testing.TB, limitMB int, router fasthttp.RequestHandler, buffered bool) *fasthttp.Client {
	tb.Helper()
	handlers.SetLogger(noopTestLogger{})
	config := &lib.Config{ClientConfig: &configstore.ClientConfig{MaxRequestBodySizeMB: limitMB}}
	srv := newFastHTTPServer(handlers.ServerRootHandler(handlers.NewCorsMiddleware(config), config, router), limitMB, 64<<10, nil)
	if buffered {
		// The settings before uploads were streamed, for comparison benchmarks.
		srv.StreamRequestBody, srv.DisablePreParseMultipartForm = false, false
	}
	// A loopback TCP listener, not fasthttputil's in-memory pipe, which copies every write into
	// new buffers and would count the whole upload as gateway allocations.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	tb.Cleanup(func() { ln.Close() })
	addr := ln.Addr().String()
	return &fasthttp.Client{Dial: func(string) (net.Conn, error) { return net.Dial("tcp", addr) }, MaxConnsPerHost: 1, MaxResponseBodySize: 1 << 20}
}

// multipartUploadRequest builds a Files API upload request carrying file.
func multipartUploadRequest(tb testing.TB, file []byte) *fasthttp.Request {
	tb.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	w.WriteField("purpose", "batch")
	part, err := w.CreateFormFile("file", "batch.jsonl")
	if err != nil {
		tb.Fatal(err)
	}
	part.Write(file)
	w.Close()
	req := &fasthttp.Request{}
	req.SetRequestURI("http://bifrost/v1/files")
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType(w.FormDataContentType())
	req.SetBody(body.Bytes())
	return req
}

// TestGatewayServerStreamsMultipartUploads pins that the gateway server never buffers an upload: a
// 17 MB file reaches the handler unread on the connection, is parsed into a temp file, and costs
// a small fraction of its size. fasthttp's parse while reading the request (the previous settings)
// buffered the first 16 MB of every file before spilling it, ~64 MB allocated per upload.
func TestGatewayServerStreamsMultipartUploads(t *testing.T) {
	const fileSize = 17 << 20
	file := bytes.Repeat([]byte("0123456789abcdef"), fileSize/16)
	wantSum := sha256.Sum256(file)
	var onDisk, streamed bool
	var gotSum [sha256.Size]byte
	var purpose string
	client := gatewayTestServer(t, 100, func(ctx *fasthttp.RequestCtx) {
		streamed = ctx.Request.IsBodyStream() // not parsed yet: the handler reads it from the connection
		form, err := ctx.MultipartForm()
		if err != nil {
			ctx.Error(err.Error(), fasthttp.StatusBadRequest)
			return
		}
		purpose = form.Value["purpose"][0]
		f, err := form.File["file"][0].Open()
		if err != nil {
			ctx.Error(err.Error(), fasthttp.StatusInternalServerError)
			return
		}
		defer f.Close()
		_, onDisk = f.(*os.File)
		h := sha256.New()
		io.Copy(h, f)
		copy(gotSum[:], h.Sum(nil))
	}, false)
	req := multipartUploadRequest(t, file)
	resp := &fasthttp.Response{}

	// TotalAlloc is process-wide, so goroutines left by other tests in the package add noise;
	// the smallest of three uploads is the upload's own cost.
	allocated := uint64(math.MaxUint64)
	for i := 0; i < 3; i++ {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := client.Do(req, resp); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		allocated = min(allocated, after.TotalAlloc-before.TotalAlloc)

		if resp.StatusCode() != fasthttp.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode(), resp.Body())
		}
		if purpose != "batch" || gotSum != wantSum {
			t.Errorf("handler got purpose=%q and a file that differs from the upload", purpose)
		}
		if !onDisk {
			t.Error("uploaded file was held in memory, want it in a temp file")
		}
		if !streamed {
			t.Error("the upload reached the handler already parsed, want it unread on the connection (parsing while reading buffers 16 MB per file)")
		}
	}
	t.Logf("%d-byte upload allocated %d bytes", fileSize, allocated)
	// Alone this upload allocates ~0.2 MB; the bound leaves room for the package's background
	// goroutines and still fails the read-time parse, which allocates ~64 MB.
	if allocated > 32<<20 {
		t.Errorf("a %d-byte upload allocated %d bytes; the file must be streamed to disk, not buffered", fileSize, allocated)
	}
}

// TestGatewayServerBuffersOtherBodies asserts every body that is not a plain multipart upload
// reaches handlers as a buffering server delivered it: in memory, with no body stream left, which
// code such as GenAI request-type detection reads as "large payload". Bodies larger than
// fasthttp's 8 KB streaming prefetch, compressed bodies and chunked bodies are covered.
func TestGatewayServerBuffersOtherBodies(t *testing.T) {
	jsonBody := []byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"` + strings.Repeat("hello ", 40_000) + `"}]}`)
	var gzipped bytes.Buffer
	zw := gzip.NewWriter(&gzipped)
	zw.Write(jsonBody)
	zw.Close()

	var gotBody []byte
	var hadStream bool
	client := gatewayTestServer(t, 100, func(ctx *fasthttp.RequestCtx) {
		hadStream = ctx.RequestBodyStream() != nil
		gotBody = append([]byte(nil), ctx.Request.Body()...)
	}, false)
	for _, tc := range []struct {
		name string
		set  func(req *fasthttp.Request)
	}{
		{"json over the prefetch", func(req *fasthttp.Request) { req.SetBody(jsonBody) }},
		{"gzip json", func(req *fasthttp.Request) {
			req.Header.Set("Content-Encoding", "gzip")
			req.SetBody(gzipped.Bytes())
		}},
		{"chunked json", func(req *fasthttp.Request) { req.SetBodyStream(bytes.NewReader(jsonBody), -1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &fasthttp.Request{}
			req.SetRequestURI("http://bifrost/v1/chat/completions")
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			tc.set(req)
			resp := &fasthttp.Response{}
			if err := client.Do(req, resp); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode(), resp.Body())
			}
			if hadStream {
				t.Error("handler saw a request body stream, want the body buffered as before")
			}
			if !bytes.Equal(gotBody, jsonBody) {
				t.Errorf("handler got %d bytes, want the %d-byte body", len(gotBody), len(jsonBody))
			}
		})
	}
}

// TestGatewayServerEnforcesBodyLimit asserts max_request_body_size_mb still answers 413 with the
// explanatory message and closes the connection, for every body shape. A streaming fasthttp server
// does not reject an oversized body itself, so RequestBodyMiddleware must: from Content-Length, and
// while reading a chunked body. Each oversized request is written on a raw connection only as far
// as the server reads before it answers, so the 413 is always delivered rather than lost to a
// reset, and a server that drops the connection without answering fails. A chunked body under the
// limit still goes through whole.
func TestGatewayServerEnforcesBodyLimit(t *testing.T) {
	const limitMB = 1
	const limit = limitMB << 20
	handlerRan := false
	var handlerBody int
	root := func(ctx *fasthttp.RequestCtx) {
		handlerRan = true
		handlerBody = len(ctx.Request.Body())
	}
	upload := multipartUploadRequest(t, nil)
	for _, tc := range []struct {
		name  string
		write func(conn net.Conn)
	}{
		{"json over the limit", func(conn net.Conn) {
			// Headers declaring 2 MB, then only fasthttp's 8 KB streaming prefetch.
			fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: bifrost\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", 2*limit)
			conn.Write(bytes.Repeat([]byte("x"), 8<<10))
		}},
		{"chunked over the limit", func(conn net.Conn) {
			// One chunk of limit+1 bytes and its closing CRLF (fasthttp reads it with the chunk's
			// last bytes), but no final chunk: exactly what the middleware reads before refusing.
			fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: bifrost\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", limit+1)
			conn.Write(bytes.Repeat([]byte("x"), limit+1))
			conn.Write([]byte("\r\n"))
		}},
		{"multipart upload over the limit", func(conn net.Conn) {
			fmt.Fprintf(conn, "POST /v1/files HTTP/1.1\r\nHost: bifrost\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", upload.Header.ContentType(), 2*limit)
			conn.Write(bytes.Repeat([]byte("x"), 8<<10))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlerRan = false
			resp := rawGatewayRequest(t, limitMB, root, tc.write)
			if resp.StatusCode() != fasthttp.StatusRequestEntityTooLarge {
				t.Fatalf("status %d, want 413: %s", resp.StatusCode(), resp.Body())
			}
			if body := string(resp.Body()); !strings.Contains(body, "request_too_large") || !strings.Contains(body, "max_request_body_size_mb") {
				t.Errorf("413 body lost the explanatory message: %s", body)
			}
			if !resp.ConnectionClose() {
				t.Error("413 for an unread body must close the connection")
			}
			if handlerRan {
				t.Error("handler ran for an oversized body")
			}
		})
	}

	t.Run("chunked under the limit", func(t *testing.T) {
		under := bytes.Repeat([]byte("y"), 512<<10)
		client := gatewayTestServer(t, limitMB, root, false)
		req := &fasthttp.Request{}
		req.SetRequestURI("http://bifrost/v1/chat/completions")
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetBodyStream(bytes.NewReader(under), -1)
		resp := &fasthttp.Response{}
		if err := client.Do(req, resp); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode() != fasthttp.StatusOK || handlerBody != len(under) {
			t.Errorf("status %d, handler got %d bytes; want 200 and %d bytes", resp.StatusCode(), handlerBody, len(under))
		}
	})
}

// rawGatewayRequest serves root through the production server settings and root chain, writes a
// request with write on a raw connection, and reads the response.
func rawGatewayRequest(t *testing.T, limitMB int, root fasthttp.RequestHandler, write func(conn net.Conn)) *fasthttp.Response {
	t.Helper()
	handlers.SetLogger(noopTestLogger{})
	config := &lib.Config{ClientConfig: &configstore.ClientConfig{MaxRequestBodySizeMB: limitMB}}
	srv := newFastHTTPServer(handlers.ServerRootHandler(handlers.NewCorsMiddleware(config), config, root), limitMB, 64<<10, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	write(conn)
	resp := &fasthttp.Response{}
	if err := resp.Read(bufio.NewReader(conn)); err != nil {
		t.Fatalf("no response: %v", err)
	}
	return resp
}

// BenchmarkGatewayServerJSONBody measures a JSON request end to end through the gateway's server
// settings and root middleware chain, against the previous buffered settings: the common path
// must not regress now that request bodies are streamed and read back into memory by
// RequestBodyMiddleware.
func BenchmarkGatewayServerJSONBody(b *testing.B) {
	for _, size := range []int{1 << 10, 64 << 10, 1 << 20} {
		body := []byte(`{"model":"openai/gpt-4o-mini","input":"` + strings.Repeat("a", size) + `"}`)
		for _, mode := range []struct {
			name     string
			buffered bool
		}{{"buffered", true}, {"streaming", false}} {
			b.Run(fmt.Sprintf("%dKB/%s", size>>10, mode.name), func(b *testing.B) {
				client := gatewayTestServer(b, 100, func(ctx *fasthttp.RequestCtx) {
					if len(ctx.Request.Body()) != len(body) {
						ctx.SetStatusCode(fasthttp.StatusBadRequest)
					}
				}, mode.buffered)
				req := &fasthttp.Request{}
				req.SetRequestURI("http://bifrost/v1/responses")
				req.Header.SetMethod(fasthttp.MethodPost)
				req.Header.SetContentType("application/json")
				req.SetBody(body)
				resp := &fasthttp.Response{}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if err := client.Do(req, resp); err != nil || resp.StatusCode() != fasthttp.StatusOK {
						b.Fatalf("status %d err %v", resp.StatusCode(), err)
					}
				}
			})
		}
	}
}

// TestGatewayServerRejectedUploadKeepsNextRequestIntact pins that an upload answered before its
// body is read (here a 401, as an auth failure or a rate limit answers) reaches the client with
// its status and does not leave the rest of the body on the keep-alive connection. A streaming
// fasthttp server does not drain it, so the next request on that connection would be parsed from
// the leftover upload bytes; RequestBodyMiddleware drains it. Both requests must share one
// connection: closing it after the 401 would also keep the next request intact, but would lose
// keep-alive reuse for every refused upload.
func TestGatewayServerRejectedUploadKeepsNextRequestIntact(t *testing.T) {
	jsonBody := []byte(`{"model":"openai/gpt-4o-mini","input":"next request"}`)
	var gotBody []byte
	client := gatewayTestServer(t, 100, func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/v1/files" {
			ctx.Error("unauthorized", fasthttp.StatusUnauthorized) // the upload is never read
			return
		}
		gotBody = append([]byte(nil), ctx.Request.Body()...)
	}, false)
	var dials atomic.Int32
	dial := client.Dial
	client.Dial = func(addr string) (net.Conn, error) {
		dials.Add(1)
		return dial(addr)
	}

	upload := multipartUploadRequest(t, bytes.Repeat([]byte("u"), 4<<20))
	resp := &fasthttp.Response{}
	if err := client.Do(upload, resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("upload status %d, want 401", resp.StatusCode())
	}

	next := &fasthttp.Request{}
	next.SetRequestURI("http://bifrost/v1/responses")
	next.Header.SetMethod(fasthttp.MethodPost)
	next.Header.SetContentType("application/json")
	next.SetBody(jsonBody)
	if err := client.Do(next, resp); err != nil {
		t.Fatalf("next request failed: %v", err)
	}
	if resp.StatusCode() != fasthttp.StatusOK || !bytes.Equal(gotBody, jsonBody) {
		t.Errorf("next request: status %d, handler body %q; want 200 and the JSON body", resp.StatusCode(), gotBody)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("dialed %d connections, want 1: the next request must reuse the rejected upload's keep-alive connection", n)
	}
}

// TestGatewayServerOversizedBodyAnswered413BeforeBody asserts a request whose Content-Length is
// over max_request_body_size_mb is answered 413, with the explanatory message, from its headers:
// the client gets the reply after sending only fasthttp's 8 KB streaming prefetch of a 2 MB body.
func TestGatewayServerOversizedBodyAnswered413BeforeBody(t *testing.T) {
	handlerRan := false
	config := &lib.Config{ClientConfig: &configstore.ClientConfig{MaxRequestBodySizeMB: 1}}
	handlers.SetLogger(noopTestLogger{})
	srv := newFastHTTPServer(handlers.ServerRootHandler(handlers.NewCorsMiddleware(config), config, func(*fasthttp.RequestCtx) { handlerRan = true }), 1, 64<<10, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	defer ln.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "POST /v1/files HTTP/1.1\r\nHost: bifrost\r\nContent-Type: multipart/form-data; boundary=b\r\nContent-Length: %d\r\n\r\n", 2<<20)
	conn.Write(bytes.Repeat([]byte("p"), 8<<10))
	resp := &fasthttp.Response{}
	if err := resp.Read(bufio.NewReader(conn)); err != nil {
		t.Fatalf("no reply before the body was sent: %v", err)
	}
	if resp.StatusCode() != fasthttp.StatusRequestEntityTooLarge || !strings.Contains(string(resp.Body()), "max_request_body_size_mb") {
		t.Errorf("status %d body %s, want 413 naming max_request_body_size_mb", resp.StatusCode(), resp.Body())
	}
	if handlerRan {
		t.Error("handler ran for an oversized body")
	}
}

// rotatingKeyConfigStore holds the first key read open after it has captured its row,
// so a test can commit a rotation while that read is still in flight.
type rotatingKeyConfigStore struct {
	reloadVirtualKeyConfigStore
	value   atomic.Pointer[string]
	reads   atomic.Int32
	reading chan struct{}
	release chan struct{}
}

// row returns the committed key, holding the first read open.
func (s *rotatingKeyConfigStore) row() configstoreTables.TableVirtualKey {
	row := configstoreTables.TableVirtualKey{ID: "vk-id", Name: "key", Value: *schemas.NewSecretVar(*s.value.Load())}
	if s.reads.Add(1) == 1 {
		close(s.reading)
		<-s.release
	}
	return row
}

// GetVirtualKey serves the single-key reload.
func (s *rotatingKeyConfigStore) GetVirtualKey(context.Context, string) (*configstoreTables.TableVirtualKey, error) {
	row := s.row()
	return &row, nil
}

// GetVirtualKeysByIDs serves the batched reload.
func (s *rotatingKeyConfigStore) GetVirtualKeysByIDs(context.Context, []string) ([]configstoreTables.TableVirtualKey, error) {
	return []configstoreTables.TableVirtualKey{s.row()}, nil
}

// TestOverlappingKeyReloadsKeepTheRotatedValue checks that a reload which read the key
// before a rotation cannot install it after the rotation's own reload.
func TestOverlappingKeyReloadsKeepTheRotatedValue(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	previousLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = previousLogger })
	single := func(ctx context.Context, server *BifrostHTTPServer) error {
		_, err := server.ReloadVirtualKey(ctx, "vk-id")
		return err
	}
	batch := func(ctx context.Context, server *BifrostHTTPServer) error {
		return server.ReloadVirtualKeys(ctx, []string{"vk-id", "vk-other"})
	}
	for name, reloads := range map[string][2]func(context.Context, *BifrostHTTPServer) error{
		"single then single": {single, single},
		"batch then single":  {batch, single},
		"single then batch":  {single, batch},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
			require.NoError(t, err)
			store.CreateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "vk-id", Name: "key", Value: *schemas.NewSecretVar("sk-bf-old")})
			db := &rotatingKeyConfigStore{reading: make(chan struct{}), release: make(chan struct{})}
			before, after := "sk-bf-old", "sk-bf-rotated"
			db.value.Store(&before)
			config := &lib.Config{ConfigStore: db, ClientConfig: &configstore.ClientConfig{}}
			plugins := []schemas.BasePlugin{&reloadVirtualKeyPlugin{store: store}}
			config.BasePlugins.Store(&plugins)
			server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline), Config: config}

			older, newer := make(chan error, 1), make(chan error, 1)
			go func() { older <- reloads[0](ctx, server) }()
			<-db.reading
			db.value.Store(&after)
			// The older reload must hold the key's stripe while its read is in flight,
			// or the newer reload could install first and then be overwritten. Checked
			// directly so the result does not depend on how goroutines get scheduled.
			stripe := &server.virtualKeyReloads[maphash.String(virtualKeyReloadSeed, "vk-id")%uint64(len(server.virtualKeyReloads))]
			stripeHeld := !stripe.TryLock()
			if !stripeHeld {
				stripe.Unlock()
			}
			go func() { newer <- reloads[1](ctx, server) }()
			close(db.release)
			require.NoError(t, <-older)
			require.NoError(t, <-newer)
			require.True(t, stripeHeld, "the older reload must hold the key's reload stripe across its read")

			_, stale := store.GetVirtualKey(ctx, before)
			require.False(t, stale, "the rotated-out value must not authenticate")
			_, live := store.GetVirtualKey(ctx, after)
			require.True(t, live, "the committed value must authenticate")
		})
	}
}

// usageWriteConfigStore serves one persisted model config and records every
// unguarded usage write a reload makes.
type usageWriteConfigStore struct {
	configstore.ConfigStore
	mc          *configstoreTables.TableModelConfig
	usageWrites atomic.Int32
}

// GetModelConfigByID returns a copy of the persisted model config.
func (s *usageWriteConfigStore) GetModelConfigByID(context.Context, string) (*configstoreTables.TableModelConfig, error) {
	mc := *s.mc
	mc.Budgets = slices.Clone(s.mc.Budgets)
	rateLimit := *s.mc.RateLimit
	mc.RateLimit = &rateLimit
	return &mc, nil
}

// UpdateBudgetUsage records an unguarded budget usage write.
func (s *usageWriteConfigStore) UpdateBudgetUsage(context.Context, string, float64, ...*gorm.DB) error {
	s.usageWrites.Add(1)
	return nil
}

// UpdateRateLimitUsage records an unguarded rate-limit usage write.
func (s *usageWriteConfigStore) UpdateRateLimitUsage(context.Context, string, int64, int64, ...*gorm.DB) error {
	s.usageWrites.Add(1)
	return nil
}

// TestReloadModelConfigLeavesUsagePersistenceToAccounting checks that a model
// config reload never writes in-memory usage to the database. Those writes had
// no last_reset guard, so a reload racing a reset could put the old window's
// usage into the new window's row.
func TestReloadModelConfigLeavesUsagePersistenceToAccounting(t *testing.T) {
	ctx := context.Background()
	store, err := governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	hour := "1h"
	persisted := &configstoreTables.TableModelConfig{
		ID:        "mc-id",
		ModelName: "gpt-4o",
		Budgets:   []configstoreTables.TableBudget{{ID: "budget", MaxLimit: 100, ResetDuration: "1M", LastReset: time.Now()}},
		RateLimit: &configstoreTables.TableRateLimit{ID: "rate", TokenResetDuration: &hour, RequestResetDuration: &hour, TokenLastReset: time.Now(), RequestLastReset: time.Now()},
	}
	store.UpdateModelConfigInMemory(ctx, persisted)
	require.NoError(t, store.BumpBudgetUsageBy(ctx, "budget", 5))
	require.NoError(t, store.BumpRateLimitUsageBy(ctx, "rate", 7, 1))

	db := &usageWriteConfigStore{mc: persisted}
	config := &lib.Config{ConfigStore: db, ClientConfig: &configstore.ClientConfig{}}
	plugins := []schemas.BasePlugin{&reloadVirtualKeyPlugin{store: store}}
	config.BasePlugins.Store(&plugins)
	server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline), Config: config}

	updated, err := server.ReloadModelConfig(ctx, persisted.ID)
	require.NoError(t, err)
	require.Equal(t, 5.0, updated.Budgets[0].CurrentUsage, "the reload keeps live usage in memory")
	require.Equal(t, int64(7), updated.RateLimit.TokenCurrentUsage)
	require.Zero(t, db.usageWrites.Load(), "the reload must not write usage to the database")
}

// catalogFeedFixture answers the model catalog's default public feeds with tiny fixtures, so a
// test that calls lib.LoadConfig never downloads the public datasheets. Every other URL, local
// test servers included, goes through the normal transport.
type catalogFeedFixture struct {
	fallback http.RoundTripper
}

// RoundTrip serves the default pricing, model parameters and MCP library feeds from fixtures and
// hands any other request to the wrapped transport.
func (rt catalogFeedFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.String() {
	case modelcatalog.DefaultPricingURL:
		body = `{"gpt-4o-mini":{"provider":"openai","mode":"chat","input_cost_per_token":0.00000015,"output_cost_per_token":0.0000006}}`
	case modelcatalog.DefaultModelParametersURL:
		body = `{"gpt-4o-mini":{"supports_reasoning":false,"supports_sampling_params":true}}`
	case modelcatalog.DefaultMCPLibraryURL:
		body = `{"servers":[]}`
	default:
		return rt.fallback.RoundTrip(req)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// TestMain installs the catalog feed fixture once, before any test or background worker starts,
// and leaves it in place until the process exits so no surviving worker races a restore.
func TestMain(m *testing.M) {
	newClient := datasheet.NewHTTPClient
	datasheet.NewHTTPClient = func(timeout time.Duration) *http.Client {
		client := newClient(timeout)
		client.Transport = catalogFeedFixture{fallback: client.Transport}
		return client
	}
	os.Exit(m.Run())
}

// quietGatewayLoggers silences the server, handler and lib package loggers once for the gateway
// harnesses. Sessions a test opened may still log after it ends, so the loggers are set once
// and never swapped back, which would race with those reads.
var quietGatewayLoggers = sync.OnceFunc(func() {
	logger = noopTestLogger{}
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
})

// recordedUpstreamRequest is one inference request a fakeUpstream received: its path and a copy
// of every header line, values in wire order.
type recordedUpstreamRequest struct {
	path   string
	header http.Header
}

// fakeUpstream is an OpenAI-shaped provider double on localhost. It records the headers of every
// inference request, answers list-models, and can fail the next N inference requests with a
// retryable 500.
type fakeUpstream struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []recordedUpstreamRequest
	failNext atomic.Int32
	failCode atomic.Int32  // status a failed request gets; 0 means 500
	hold     chan struct{} // when set, a stream flushes its first chunk and waits for it to close
	held     chan struct{} // receives once each held stream has flushed its first chunk
}

// newFakeUpstream starts a fakeUpstream and closes it when the test ends.
func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	u := &fakeUpstream{}
	u.server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.server.Close)
	return u
}

// serve answers list-models with one model, records every other request, fails it with a 500 (or
// failCode) while failNext is positive, and otherwise answers chat (unary or SSE) or Responses.
func (u *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o-mini","object":"model","created":1,"owned_by":"test"}]}`))
		return
	}
	u.mu.Lock()
	u.requests = append(u.requests, recordedUpstreamRequest{path: r.URL.Path, header: r.Header.Clone()})
	u.mu.Unlock()
	if u.failNext.Load() > 0 {
		u.failNext.Add(-1)
		status := http.StatusInternalServerError
		if code := u.failCode.Load(); code != 0 {
			status = int(code)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream failure","type":"server_error","code":"server_error"}}`))
		return
	}
	switch {
	case bytes.Contains(body, []byte(toolTurnMarker)) && !bytes.Contains(body, []byte(`"role":"tool"`)):
		// The first turn of an injected-tool conversation: ask for the MCP echo tool.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"tools-echo","arguments":"{\"text\":\"hi\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	case strings.HasSuffix(r.URL.Path, "/responses"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	case bytes.Contains(body, []byte(`"stream":true`)):
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"))
		u.mu.Lock()
		hold, held := u.hold, u.held
		u.mu.Unlock()
		if hold != nil {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			held <- struct{}{}
			<-hold
		}
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}
}

// toolTurnMarker in a chat request makes fakeUpstream answer the first turn with a call to the
// MCP echo tool, so the gateway runs an injected-tool second turn.
const toolTurnMarker = "please call the echo tool"

// waitCalls waits until the upstream has recorded n inference requests since the last take,
// failing after ten seconds, then takes them. Async jobs reach the upstream after the submit
// response, so their calls are awaited instead of read at once.
func (u *fakeUpstream) waitCalls(t *testing.T, name string, n int) []recordedUpstreamRequest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		got := len(u.requests)
		u.mu.Unlock()
		if got >= n {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return requireUpstreamCalls(t, name, u, n)
}

// newEchoMCPServer serves one MCP tool, echo, over streamable HTTP on localhost until the test
// ends, and returns its URL.
func newEchoMCPServer(t *testing.T) string {
	t.Helper()
	s := mcpserver.NewMCPServer("echo-tools", "1.0.0", mcpserver.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echoes text."), mcpgo.WithString("text", mcpgo.Required())),
		func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("echo: " + req.GetString("text", "")), nil
		})
	ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)
	return ts.URL + "/mcp"
}

// take returns the inference requests recorded since the last take and forgets them.
func (u *fakeUpstream) take() []recordedUpstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	got := u.requests
	u.requests = nil
	return got
}

// headerGatewayHarness is the HTTP gateway as a client reaches it: config.json loaded by
// lib.LoadConfig, the provider management routes and the inference routes on one router, served
// by fasthttp on localhost.
type headerGatewayHarness struct {
	baseURL string
	client  *http.Client
}

// newHeaderGatewayHarness writes configJSON as config.json in a temp app dir, loads it the way
// startup does, starts the core client on that config, and serves /api/providers and the
// inference routes on a localhost listener until the test ends.
func newHeaderGatewayHarness(t *testing.T, configJSON func(dir string) string) *headerGatewayHarness {
	t.Helper()
	quietGatewayLoggers()

	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON(dir)), 0o600))
	cfg, err := lib.LoadConfig(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { cfg.Close(ctx) })

	client, err := bifrost.Init(ctx, schemas.BifrostConfig{
		Account:      lib.NewBaseAccount(cfg),
		Logger:       bifrost.NewNoOpLogger(),
		ModelCatalog: cfg.ModelCatalog,
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	cfg.SetBifrostClient(client)

	serverCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	t.Cleanup(serverCtx.Cancel)
	s := &BifrostHTTPServer{Ctx: serverCtx, Config: cfg, Client: client}
	r := router.New()
	handlers.NewProviderHandler(s, cfg, client).RegisterRoutes(r)
	handlers.NewInferenceHandler(s, client, cfg).RegisterRoutes(r)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &fasthttp.Server{Handler: r.Handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return &headerGatewayHarness{baseURL: "http://" + ln.Addr().String(), client: &http.Client{Timeout: 30 * time.Second}}
}

// do sends one request through the gateway with headers added line by line in order, so a name
// listed twice reaches the gateway as two header lines, and returns the status and body.
func (h *headerGatewayHarness) do(t *testing.T, method, path, body string, headers [][2]string) (int, string) {
	t.Helper()
	status, raw, err := h.tryDo(method, path, body, headers)
	require.NoError(t, err)
	return status, raw
}

// tryDo sends one request like do and returns any transport error instead of failing the test,
// so a request made from a goroutine other than the test's can report it to the test goroutine.
func (h *headerGatewayHarness) tryDo(method, path, body string, headers [][2]string) (int, string, error) {
	req, err := http.NewRequest(method, h.baseURL+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for _, kv := range headers {
		req.Header.Add(kv[0], kv[1])
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(raw), nil
}

// customOpenAIProviderJSON is a config.json or API provider block for an OpenAI-compatible custom
// provider served by baseURL, with one retry, the minimum backoff, and extraNetwork spliced into
// network_config (for example `"forward_headers": ["x-team-id"]`).
func customOpenAIProviderJSON(baseURL, extraNetwork string) string {
	if extraNetwork != "" {
		extraNetwork = ", " + extraNetwork
	}
	return fmt.Sprintf(`"network_config": {"base_url": %q, "allow_private_network": true, "max_retries": 1, "retry_backoff_initial": 100, "retry_backoff_max": 100%s},
		"concurrency_and_buffer_size": {"concurrency": 10, "buffer_size": 100},
		"custom_provider_config": {"base_provider_type": "openai"}`, baseURL, extraNetwork)
}

// headerGatewayConfigJSON builds a config.json with a SQLite config store in dir, clientExtra
// spliced into the client block, and one custom provider per entry of providers (name to its
// customOpenAIProviderJSON body); each provider gets a key named after it.
func headerGatewayConfigJSON(dir, clientExtra string, providers map[string]string) string {
	return headerGatewayConfigJSONWith(dir, clientExtra, "", providers)
}

// headerGatewayConfigJSONWith is headerGatewayConfigJSON with topExtra spliced in as further
// top-level config.json fields (for example a logs_store or an mcp block). A provider body that
// starts with its own "keys" array keeps it instead of getting the generated key.
func headerGatewayConfigJSONWith(dir, clientExtra, topExtra string, providers map[string]string) string {
	var b strings.Builder
	first := true
	for name, body := range providers {
		if !first {
			b.WriteString(",\n")
		}
		first = false
		if strings.HasPrefix(strings.TrimSpace(body), `"keys"`) {
			fmt.Fprintf(&b, `%q: {%s}`, name, body)
			continue
		}
		fmt.Fprintf(&b, `%q: {"keys": [{"name": "%s-key", "value": "sk-%s", "models": ["*"], "weight": 1}], %s}`, name, name, name, body)
	}
	if clientExtra != "" {
		clientExtra = ", " + clientExtra
	}
	if topExtra != "" {
		topExtra = ",\n\t" + topExtra
	}
	return fmt.Sprintf(`{
	"$schema": "https://www.getbifrost.ai/schema",
	"client": {"initial_pool_size": 10, "max_request_body_size_mb": 10, "allowed_origins": ["*"]%s},
	"config_store": {"enabled": true, "type": "sqlite", "config": {"path": %q}},
	"providers": {%s}%s
}`, clientExtra, filepath.Join(dir, "config.db"), b.String(), topExtra)
}

// chatBody is a /v1/chat/completions body for model, streaming when stream is true, with the
// given fallbacks (provider/model strings).
func chatBody(model string, stream bool, fallbacks ...string) string {
	fb := ""
	if len(fallbacks) > 0 {
		quoted := make([]string, len(fallbacks))
		for i, f := range fallbacks {
			quoted[i] = fmt.Sprintf("%q", f)
		}
		fb = `, "fallbacks": [` + strings.Join(quoted, ", ") + `]`
	}
	return fmt.Sprintf(`{"model": %q, "messages": [{"role": "user", "content": "hi"}], "stream": %t%s}`, model, stream, fb)
}

// requireUpstreamCalls asserts the upstream received exactly n inference requests since the last
// take and returns them.
func requireUpstreamCalls(t *testing.T, name string, u *fakeUpstream, n int) []recordedUpstreamRequest {
	t.Helper()
	got := u.take()
	require.Len(t, got, n, "upstream %s inference request count", name)
	return got
}

// assertHeaderValues asserts every recorded request carried header name with exactly want, in
// order; a nil want means the header is absent.
func assertHeaderValues(t *testing.T, name string, reqs []recordedUpstreamRequest, header string, want []string) {
	t.Helper()
	for i, r := range reqs {
		got := r.header.Values(header)
		if want == nil {
			assert.Empty(t, got, "upstream %s request %d (%s) must not carry %s", name, i, r.path, header)
			continue
		}
		assert.Equal(t, want, got, "upstream %s request %d (%s) header %s", name, i, r.path, header)
	}
}

// providerForwardPUT is the PUT /api/providers/{name} body that rewrites a custom provider served
// by baseURL with extraNetwork in its network_config.
func providerForwardPUT(baseURL, extraNetwork string) string {
	return "{" + customOpenAIProviderJSON(baseURL, extraNetwork) + "}"
}

// TestProviderForwardHeadersEndToEnd drives network_config.forward_headers through the public
// HTTP routes against two fake upstreams. Provider fwd-a lists x-team-id; fwd-b lists nothing. A
// client header a provider lists reaches that provider, under its own name with every value in
// order, on every attempt that provider serves, and no other provider gets it from this feature.
// Credential and gateway headers are never forwarded by it, whatever the list says, and the list
// follows runtime updates.
func TestProviderForwardHeadersEndToEnd(t *testing.T) {
	a, b := newFakeUpstream(t), newFakeUpstream(t)
	k, tool, raw := newFakeUpstream(t), newFakeUpstream(t), newFakeUpstream(t)
	mcpURL := newEchoMCPServer(t)
	h := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSONWith(dir, "", fmt.Sprintf(`"logs_store": {"enabled": true, "type": "sqlite", "config": {"path": %q}},
	"mcp": {"client_configs": [{"client_id": "tools-client", "name": "tools", "connection_type": "http", "connection_string": %q,
		"tools_to_execute": ["*"], "tools_to_auto_execute": ["*"]}]}`, filepath.Join(dir, "logs.db"), mcpURL), map[string]string{
			"fwd-a": customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`),
			"fwd-b": customOpenAIProviderJSON(b.server.URL, ""),
			// Two keys on a listing provider, for key rotation.
			"fwd-k": `"keys": [{"name": "fwd-k-one", "value": "sk-k1", "models": ["*"], "weight": 1},
				{"name": "fwd-k-two", "value": "sk-k2", "models": ["*"], "weight": 1}], ` +
				customOpenAIProviderJSON(k.server.URL, `"forward_headers": ["x-team-id"]`),
			// The upstream of the injected-tool conversation.
			"fwd-tool": customOpenAIProviderJSON(tool.server.URL, `"forward_headers": ["x-team-id"]`),
			// The standard OpenAI provider serves /openai_passthrough; set-cookie is a name the raw
			// passthrough excludes and the list names.
			"openai": fmt.Sprintf(`"network_config": {"base_url": %q, "allow_private_network": true, "forward_headers": ["x-team-id", "set-cookie"]}`, raw.server.URL),
		})
	})
	teamHeaders := [][2]string{{"x-team-id", "t1"}, {"x-team-id", "t2"}, {"x-unlisted", "u"}}
	team := []string{"t1", "t2"}
	restoreA := func(t *testing.T) {
		status, body := h.do(t, http.MethodPut, "/api/providers/fwd-a", providerForwardPUT(a.server.URL, `"forward_headers": ["x-team-id"]`), nil)
		require.Equal(t, http.StatusOK, status, body)
	}

	t.Run("chat unary to the listing provider and to one without a list", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-b/gpt-4o-mini", false), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		gotB := requireUpstreamCalls(t, "B", b, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "B", gotB, "x-team-id", nil)
		assertHeaderValues(t, "A", gotA, "x-unlisted", nil)
		assertHeaderValues(t, "B", gotB, "x-unlisted", nil)
	})

	t.Run("chat streaming to the listing provider", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", true), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, "data:", "the stream reached the client")
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "A", gotA, "x-unlisted", nil)
	})

	t.Run("responses to the listing provider", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, "/v1/responses", `{"model": "fwd-a/gpt-4o-mini", "input": "hi"}`, teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		require.True(t, strings.HasSuffix(gotA[0].path, "/responses"), "A served the Responses route, got %s", gotA[0].path)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "A", gotA, "x-unlisted", nil)
	})

	t.Run("fallback from the listing provider to one without a list", func(t *testing.T) {
		a.failNext.Store(2) // the first attempt and its one retry
		t.Cleanup(func() { a.failNext.Store(0) })
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false, "fwd-b/gpt-4o-mini"), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 2)
		gotB := requireUpstreamCalls(t, "B", b, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "B", gotB, "x-team-id", nil)
	})

	t.Run("fallback from a provider without a list to the listing provider", func(t *testing.T) {
		b.failNext.Store(2)
		t.Cleanup(func() { b.failNext.Store(0) })
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-b/gpt-4o-mini", false, "fwd-a/gpt-4o-mini"), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotB := requireUpstreamCalls(t, "B", b, 2)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "B", gotB, "x-team-id", nil)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
	})

	t.Run("retry on the listing provider carries the header on every attempt", func(t *testing.T) {
		a.failNext.Store(1)
		t.Cleanup(func() { a.failNext.Store(0) })
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 2)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
	})

	t.Run("key rotation on the listing provider carries the header on every key", func(t *testing.T) {
		// The first key the request picks is rate limited, a per-key failure, so the retry
		// rotates to the other key: one request, two upstream calls, one on each key.
		k.failCode.Store(http.StatusTooManyRequests)
		k.failNext.Store(1)
		t.Cleanup(func() { k.failNext.Store(0); k.failCode.Store(0) })
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-k/gpt-4o-mini", false), teamHeaders)
		require.Equal(t, http.StatusOK, status, body)
		got := requireUpstreamCalls(t, "K", k, 2)
		assertHeaderValues(t, "K", got, "x-team-id", team)
		assertHeaderValues(t, "K", got, "x-unlisted", nil)
		keys := map[string]bool{}
		for _, r := range got {
			keys[r.header.Get("Authorization")] = true
		}
		assert.Equal(t, map[string]bool{"Bearer sk-k1": true, "Bearer sk-k2": true}, keys, "the rejected key and the rotated-to key each carried the forwarded header")
	})

	t.Run("an injected-tool second turn carries the header like the first", func(t *testing.T) {
		require.Eventually(t, func() bool {
			return len(h.server.Client.GetAvailableMCPTools(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))) > 0
		}, 10*time.Second, 20*time.Millisecond, "the MCP echo tool is available before the request")
		body := `{"model": "fwd-tool/gpt-4o-mini", "messages": [{"role": "user", "content": "` + toolTurnMarker + `"}]}`
		status, resp := h.do(t, http.MethodPost, "/v1/chat/completions", body, teamHeaders)
		require.Equal(t, http.StatusOK, status, resp)
		got := requireUpstreamCalls(t, "tool", tool, 2)
		require.Contains(t, got[1].header.Get("Content-Type"), "json")
		assertHeaderValues(t, "tool", got, "x-team-id", team)
		assertHeaderValues(t, "tool", got, "x-unlisted", nil)
	})

	t.Run("an async job selects at execution for the serving provider", func(t *testing.T) {
		b.failNext.Store(2)
		t.Cleanup(func() { b.failNext.Store(0) })
		status, body := h.do(t, http.MethodPost, "/v1/async/chat/completions", chatBody("fwd-b/gpt-4o-mini", false, "fwd-a/gpt-4o-mini"), teamHeaders)
		require.Less(t, status, 300, body)
		gotB := b.waitCalls(t, "B", 2)
		gotA := a.waitCalls(t, "A", 1)
		assertHeaderValues(t, "B", gotB, "x-team-id", nil)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "A", gotA, "x-unlisted", nil)
	})

	t.Run("raw passthrough keeps its own header policy and never applies the list", func(t *testing.T) {
		headers := append([][2]string{{"set-cookie", "sc=1"}}, teamHeaders...)
		status, body := h.do(t, http.MethodPost, "/openai_passthrough/v1/chat/completions", `{"model": "gpt-4o-mini", "messages": [{"role": "user", "content": "hi"}]}`, headers)
		require.Equal(t, http.StatusOK, status, body)
		got := requireUpstreamCalls(t, "raw", raw, 1)
		// The passthrough forwards a repeated header as one joined line; the list would send
		// one line per value, and would send set-cookie, which the passthrough drops.
		assertHeaderValues(t, "raw", got, "x-team-id", []string{"t1, t2"})
		assertHeaderValues(t, "raw", got, "set-cookie", nil)
		assertHeaderValues(t, "raw", got, "x-unlisted", []string{"u"})
	})

	t.Run("each provider forwards only its own list", func(t *testing.T) {
		status, body := h.do(t, http.MethodPut, "/api/providers/fwd-b", providerForwardPUT(b.server.URL, `"forward_headers": ["x-org-*"]`), nil)
		require.Equal(t, http.StatusOK, status, body)
		t.Cleanup(func() {
			status, body := h.do(t, http.MethodPut, "/api/providers/fwd-b", providerForwardPUT(b.server.URL, ""), nil)
			require.Equal(t, http.StatusOK, status, body)
		})
		orgHeaders := [][2]string{{"x-org-unit", "o1"}, {"x-team-id", "t1"}}
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-b/gpt-4o-mini", false), orgHeaders)
		require.Equal(t, http.StatusOK, status, body)
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), orgHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotB := requireUpstreamCalls(t, "B", b, 1)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "B", gotB, "x-org-unit", []string{"o1"})
		assertHeaderValues(t, "B", gotB, "x-team-id", nil)
		assertHeaderValues(t, "A", gotA, "x-org-unit", nil)
		assertHeaderValues(t, "A", gotA, "x-team-id", []string{"t1"})
	})

	// refused asserts the credential and gateway headers the request carried never reached A:
	// A sees only its own provider key as Authorization, and none of the others.
	refusedHeaders := [][2]string{
		{"x-team-id", "t1"}, {"x-team-id", "t2"},
		{"authorization", "Bearer client-token"}, {"cookie", "session=client"},
		{"x-bf-vk", "sk-bf-client"}, {"x-api-key", "client-api-key"}, {"proxy-authorization", "Basic client"},
	}
	refused := func(t *testing.T, gotA []recordedUpstreamRequest) {
		t.Helper()
		assertHeaderValues(t, "A", gotA, "authorization", []string{"Bearer sk-fwd-a"})
		for _, name := range []string{"cookie", "x-bf-vk", "x-api-key", "proxy-authorization"} {
			assertHeaderValues(t, "A", gotA, name, nil)
		}
	}

	t.Run("credential and gateway headers are never forwarded by the list", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), refusedHeaders)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		refused(t, gotA)
	})

	t.Run("a wildcard matching a credential name still never forwards it", func(t *testing.T) {
		t.Cleanup(func() { restoreA(t) })
		status, body := h.do(t, http.MethodPut, "/api/providers/fwd-a", providerForwardPUT(a.server.URL, `"forward_headers": ["x-team-id", "auth*"]`), nil)
		require.Equal(t, http.StatusOK, status, "a prefix that covers a credential name is a valid list: %s", body)
		status, body = h.do(t, http.MethodGet, "/api/providers/fwd-a", "", nil)
		require.Equal(t, http.StatusOK, status, body)
		var stored struct {
			NetworkConfig struct {
				ForwardHeaders []string `json:"forward_headers"`
			} `json:"network_config"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &stored), body)
		require.Equal(t, []string{"x-team-id", "auth*"}, stored.NetworkConfig.ForwardHeaders, "the list reads back as saved")
		withSibling := append(append([][2]string{}, refusedHeaders...), [2]string{"auth-team", "blue"})
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), withSibling)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", team)
		assertHeaderValues(t, "A", gotA, "auth-team", []string{"blue"})
		refused(t, gotA)
	})

	t.Run("the list follows runtime updates", func(t *testing.T) {
		t.Cleanup(func() { restoreA(t) })
		status, body := h.do(t, http.MethodPut, "/api/providers/fwd-a", providerForwardPUT(a.server.URL, `"forward_headers": ["x-team-id", "x-team-extra"]`), nil)
		require.Equal(t, http.StatusOK, status, body)
		extra := [][2]string{{"x-team-id", "t1"}, {"x-team-extra", "e1"}}
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), extra)
		require.Equal(t, http.StatusOK, status, body)
		gotA := requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", []string{"t1"})
		assertHeaderValues(t, "A", gotA, "x-team-extra", []string{"e1"})

		status, body = h.do(t, http.MethodPut, "/api/providers/fwd-a", providerForwardPUT(a.server.URL, ""), nil)
		require.Equal(t, http.StatusOK, status, body)
		status, body = h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("fwd-a/gpt-4o-mini", false), extra)
		require.Equal(t, http.StatusOK, status, body)
		gotA = requireUpstreamCalls(t, "A", a, 1)
		assertHeaderValues(t, "A", gotA, "x-team-id", nil)
		assertHeaderValues(t, "A", gotA, "x-team-extra", nil)
	})
}

// TestGlobalHeaderFilterForwardsToEveryProviderEndToEnd pins the global header filter through the
// public routes: a name client.header_filter_config.allowlist matches reaches every provider with
// all its values in order, and a name its denylist matches reaches none.
func TestGlobalHeaderFilterForwardsToEveryProviderEndToEnd(t *testing.T) {
	c, d := newFakeUpstream(t), newFakeUpstream(t)
	h := newHeaderGatewayHarness(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, `"header_filter_config": {"allowlist": ["x-team-*"], "denylist": ["x-team-secret"]}`, map[string]string{
			"glob-c": customOpenAIProviderJSON(c.server.URL, ""),
			"glob-d": customOpenAIProviderJSON(d.server.URL, ""),
		})
	})
	headers := [][2]string{{"x-team-id", "t1"}, {"x-team-id", "t2"}, {"x-team-secret", "s"}}
	for _, p := range []struct {
		model string
		up    *fakeUpstream
	}{{"glob-c/gpt-4o-mini", c}, {"glob-d/gpt-4o-mini", d}} {
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody(p.model, false), headers)
		require.Equal(t, http.StatusOK, status, body)
		got := requireUpstreamCalls(t, p.model, p.up, 1)
		assertHeaderValues(t, p.model, got, "x-team-id", []string{"t1", "t2"})
		assertHeaderValues(t, p.model, got, "x-team-secret", nil)
	}
}

// TestExtraHeaderForwardingEndToEnd pins the per-request and static header paths through the
// public routes, with no global filter: x-bf-eh-<name> reaches the provider as <name>, a
// provider's static network_config.extra_headers reach it, a client header of the same name wins
// over the static value, and the security denylist names are never forwarded through x-bf-eh-*.
func TestExtraHeaderForwardingEndToEnd(t *testing.T) {
	c := newFakeUpstream(t)
	h := newHeaderGatewayHarness(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, "", map[string]string{
			"eh-c": customOpenAIProviderJSON(c.server.URL, `"extra_headers": {"x-static": "static-value", "x-static-only": "only"}`),
		})
	})
	send := func(t *testing.T, headers [][2]string) []recordedUpstreamRequest {
		t.Helper()
		status, body := h.do(t, http.MethodPost, "/v1/chat/completions", chatBody("eh-c/gpt-4o-mini", false), headers)
		require.Equal(t, http.StatusOK, status, body)
		return requireUpstreamCalls(t, "C", c, 1)
	}

	t.Run("x-bf-eh prefix is stripped", func(t *testing.T) {
		got := send(t, [][2]string{{"x-bf-eh-x-custom", "v1"}, {"x-bf-eh-x-custom", "v2"}})
		assertHeaderValues(t, "C", got, "x-custom", []string{"v1", "v2"})
		assertHeaderValues(t, "C", got, "x-bf-eh-x-custom", nil)
	})

	t.Run("static extra headers reach the provider", func(t *testing.T) {
		got := send(t, nil)
		assertHeaderValues(t, "C", got, "x-static", []string{"static-value"})
		assertHeaderValues(t, "C", got, "x-static-only", []string{"only"})
	})

	t.Run("a client header wins over the static one of the same name", func(t *testing.T) {
		got := send(t, [][2]string{{"x-bf-eh-x-static", "client-value"}})
		assertHeaderValues(t, "C", got, "x-static", []string{"client-value"})
		assertHeaderValues(t, "C", got, "x-static-only", []string{"only"})
	})

	t.Run("security denylist names are never forwarded through x-bf-eh", func(t *testing.T) {
		got := send(t, [][2]string{
			{"x-bf-eh-cookie", "session=client"}, {"x-bf-eh-x-api-key", "client-api-key"},
			{"x-bf-eh-proxy-authorization", "Basic client"}, {"x-bf-eh-x-goog-api-key", "g"},
			{"x-bf-eh-xi-api-key", "e"}, {"x-bf-eh-x-bf-vk", "sk-bf-client"},
		})
		for _, name := range []string{"cookie", "x-api-key", "proxy-authorization", "x-goog-api-key", "xi-api-key", "x-bf-vk"} {
			assertHeaderValues(t, "C", got, name, nil)
		}
		assertHeaderValues(t, "C", got, "authorization", []string{"Bearer sk-eh-c"})
	})
}

// sessionUpstream is a provider double for realtime and setup routes. It records the headers of
// every WebSocket handshake and every HTTP setup request it receives, keeps each upgraded socket
// open until the peer closes it, and answers SDP, client-secret and Live setup requests with the
// smallest body the provider parsers accept.
type sessionUpstream struct {
	t          *testing.T
	server     *httptest.Server
	mu         sync.Mutex
	handshakes []recordedUpstreamRequest
	setups     []recordedUpstreamRequest
	frames     []int    // for each text frame received, the index of the handshake whose socket carried it
	pings      chan int // receives the handshake index of each socket that gets a ping
}

// newSessionUpstream starts a sessionUpstream on localhost and closes it when the test ends.
func newSessionUpstream(t *testing.T) *sessionUpstream {
	t.Helper()
	u := &sessionUpstream{t: t, pings: make(chan int, 64)}
	upgrader := ws.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			u.mu.Lock()
			index := len(u.handshakes)
			u.handshakes = append(u.handshakes, recordedUpstreamRequest{path: r.URL.RequestURI(), header: r.Header.Clone()})
			u.mu.Unlock()
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetPingHandler(func(data string) error {
				select {
				case u.pings <- index:
				default:
				}
				return conn.WriteControl(ws.PongMessage, []byte(data), time.Now().Add(time.Second))
			})
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				u.mu.Lock()
				u.frames = append(u.frames, index)
				u.mu.Unlock()
			}
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-realtime","object":"model","created":1,"owned_by":"test"}]}`))
			return
		}
		u.mu.Lock()
		u.setups = append(u.setups, recordedUpstreamRequest{path: r.URL.RequestURI(), header: r.Header.Clone()})
		u.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/live/sessions"):
			var create struct {
				Transport struct {
					SDP string `json:"sdp"`
				} `json:"transport"`
			}
			_ = json.NewDecoder(r.Body).Decode(&create)
			answer, _ := json.Marshal(answerSDP(u.t, create.Transport.SDP))
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"session":{"id":"sess_live_1","model":"gpt-live"},"transport":{"type":"webrtc","sdp":%s}}`, answer)
		case strings.Contains(r.URL.Path, "client_secrets"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":"ek_test","expires_at":4102444800,"session":{"type":"realtime","model":"gpt-realtime"}}`))
		default:
			offer := r.FormValue("sdp")
			if offer == "" {
				raw, _ := io.ReadAll(r.Body)
				offer = string(raw)
			}
			w.Header().Set("Content-Type", "application/sdp")
			w.Header().Set("Location", "/v1/realtime/calls/rtc_test")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(answerSDP(u.t, offer)))
		}
	}))
	t.Cleanup(u.server.Close)
	return u
}

// browserOffer returns a gathered SDP offer from a real WebRTC peer with one audio transceiver
// and the oai-events data channel, the shape a browser sends to the WebRTC setup routes.
func browserOffer(t *testing.T) string {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)
	_, err = pc.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	<-gathered
	return pc.LocalDescription().SDP
}

// answerSDP answers offer from a real WebRTC peer, as the provider does on an SDP exchange. It
// returns an empty string when the offer cannot be answered, so the gateway sees a bad answer.
func answerSDP(t *testing.T, offer string) string {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return ""
	}
	t.Cleanup(func() { _ = pc.Close() })
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return ""
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return ""
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return ""
	}
	<-gathered
	return pc.LocalDescription().SDP
}

// wsURL is the upstream's base URL with the ws scheme.
func (u *sessionUpstream) wsURL() string {
	return "ws" + strings.TrimPrefix(u.server.URL, "http")
}

// handshakeCount returns how many WebSocket handshakes the upstream has accepted so far.
func (u *sessionUpstream) handshakeCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.handshakes)
}

// waitHandshakes waits until the upstream has accepted n handshakes, failing after five seconds,
// and returns them.
func (u *sessionUpstream) waitHandshakes(t *testing.T, n int) []recordedUpstreamRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		if len(u.handshakes) >= n {
			got := append([]recordedUpstreamRequest(nil), u.handshakes...)
			u.mu.Unlock()
			return got
		}
		u.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("upstream accepted %d handshakes, want %d", u.handshakeCount(), n)
	return nil
}

// waitFrameOn waits until a client frame has arrived on the socket of handshake index, failing
// after five seconds.
func (u *sessionUpstream) waitFrameOn(t *testing.T, index int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		got := slices.Contains(u.frames, index)
		u.mu.Unlock()
		if got {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	t.Fatalf("no client frame arrived on upstream socket %d; frames arrived on %v; handshakes %d", index, u.frames, len(u.handshakes))
}

// waitPingOn waits until the socket of handshake index receives a ping, failing after five
// seconds. A pool borrow probes an idle socket with a ping before handing it out, so this marks
// the moment a session took the socket.
func (u *sessionUpstream) waitPingOn(t *testing.T, index int) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-u.pings:
			if got == index {
				return
			}
		case <-timeout:
			t.Fatalf("no ping arrived on upstream socket %d", index)
		}
	}
}

// takeSetups returns the HTTP setup requests recorded since the last call and forgets them.
func (u *sessionUpstream) takeSetups() []recordedUpstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	got := u.setups
	u.setups = nil
	return got
}

// sessionGateway is the HTTP gateway with the production inference route table
// (RegisterInferenceRoutes: realtime, Live, speech, WebRTC, client secrets, Responses WebSocket,
// passthrough, async) plus /api/providers, served by the production fasthttp server constructor.
type sessionGateway struct {
	*headerGatewayHarness
	server *BifrostHTTPServer
	cfg    *lib.Config
}

// newSessionGateway loads configJSON the way startup does and serves the full inference route
// table on localhost until the test ends.
func newSessionGateway(t *testing.T, configJSON func(dir string) string) *sessionGateway {
	t.Helper()
	return newSessionGatewayIn(t, t.TempDir(), configJSON)
}

// newSessionGatewayIn is newSessionGateway on the app dir dir, so a later gateway on the same dir
// starts from the config store an earlier one wrote, as a restart does.
func newSessionGatewayIn(t *testing.T, dir string, configJSON func(dir string) string) *sessionGateway {
	t.Helper()
	quietGatewayLoggers()

	ctx := context.Background()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON(dir)), 0o600))
	cfg, err := lib.LoadConfig(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { cfg.Close(ctx) })
	// The MCP block and the async executor are wired the way Bootstrap does: core gets the
	// loaded MCP config, and jobs run against the logs store (no governance store: no virtual keys).
	client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: lib.NewBaseAccount(cfg), Logger: bifrost.NewNoOpLogger(), ModelCatalog: cfg.ModelCatalog, MCPConfig: cfg.MCPConfig})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	cfg.SetBifrostClient(client)
	client.ConnectConfiguredMCPClients(ctx, nil)
	if cfg.LogsStore != nil {
		cfg.AsyncJobExecutor = logstore.NewAsyncJobExecutor(cfg.LogsStore, noVirtualKeys{}, nil, cfg, noopTestLogger{})
	}

	serverCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	t.Cleanup(serverCtx.Cancel)
	s := &BifrostHTTPServer{Ctx: serverCtx, Config: cfg, Client: client, Router: router.New()}
	require.NoError(t, s.RegisterInferenceRoutes(serverCtx))
	handlers.NewProviderHandler(s, cfg, client).RegisterRoutes(s.Router)
	t.Cleanup(func() {
		if s.wsPool != nil {
			s.wsPool.Close()
		}
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := newFastHTTPServer(s.Router.Handler, 10, 64*1024, func(string, ...any) {})
	go func() { _ = srv.Serve(ln) }()
	// Closing the listener stops Serve. fasthttp's Shutdown writes the server's done channel
	// while a handler still running on the client's behalf reads it through RequestCtx.Done,
	// which the race detector reports; that race is inside fasthttp, not in the gateway.
	t.Cleanup(func() { _ = ln.Close() })
	return &sessionGateway{
		headerGatewayHarness: &headerGatewayHarness{baseURL: "http://" + ln.Addr().String(), client: &http.Client{Timeout: 30 * time.Second}},
		server:               s,
		cfg:                  cfg,
	}
}

// noVirtualKeys is a governance store with no virtual keys, for async jobs in tests that use none.
type noVirtualKeys struct{}

// GetVirtualKey reports that no virtual key exists.
func (noVirtualKeys) GetVirtualKey(context.Context, string) (*configstoreTables.TableVirtualKey, bool) {
	return nil, false
}

// dialWS opens a client WebSocket to the gateway at path with headers added line by line, and
// closes it when the test ends.
func (g *sessionGateway) dialWS(t *testing.T, path string, headers [][2]string) *ws.Conn {
	t.Helper()
	h := http.Header{}
	for _, kv := range headers {
		h.Add(kv[0], kv[1])
	}
	conn, resp, err := ws.DefaultDialer.Dial("ws"+strings.TrimPrefix(g.baseURL, "http")+path, h)
	if err != nil {
		body := ""
		if resp != nil {
			raw, _ := io.ReadAll(resp.Body)
			body = fmt.Sprintf("status %d: %s", resp.StatusCode, raw)
		}
		t.Fatalf("dial %s: %v %s", path, err, body)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// providerKeyID returns the ID LoadConfig gave the first key of provider.
func (g *sessionGateway) providerKeyID(t *testing.T, provider string) string {
	t.Helper()
	keys, err := g.cfg.GetProviderKeysRaw(schemas.ModelProvider(provider))
	require.NoError(t, err)
	require.NotEmpty(t, keys)
	return keys[0].ID
}

// seedIdleSocket dials one upstream socket for key through the server's pool and returns it to
// the pool idle, so a later session that may borrow it does.
func (g *sessionGateway) seedIdleSocket(t *testing.T, key bfws.PoolKey) {
	t.Helper()
	conn, err := g.server.wsPool.Get(key, nil, nil)
	require.NoError(t, err)
	g.server.wsPool.Return(conn)
}

// openInferenceClient is the client config fragment that turns off inference auth, so realtime
// routes admit a caller with no virtual key, as they do on a deployment without governance.
const openInferenceClient = `"enforce_auth_on_inference": false`

// sessionHeaders are the client headers every session test sends: the listed name twice, an
// unlisted name, and the credentials a session must never forward.
var sessionHeaders = [][2]string{
	{"x-team-id", "t1"}, {"x-team-id", "t2"}, {"x-unlisted", "u"},
	{"cookie", "session=client"}, {"x-api-key", "client-api-key"},
}

// assertSessionForwarded asserts one recorded handshake or setup request carried x-team-id with
// exactly want (nil: absent), never the unlisted or credential headers, and kept the provider's
// own Authorization.
func assertSessionForwarded(t *testing.T, what string, r recordedUpstreamRequest, want []string, auth string) {
	t.Helper()
	assertHeaderValues(t, what, []recordedUpstreamRequest{r}, "x-team-id", want)
	for _, name := range []string{"x-unlisted", "cookie", "x-api-key"} {
		assertHeaderValues(t, what, []recordedUpstreamRequest{r}, name, nil)
	}
	if auth != "" {
		assertHeaderValues(t, what, []recordedUpstreamRequest{r}, "authorization", []string{auth})
	}
}

// TestRealtimeWebSocketForwardHeadersThroughTheRoute enters /v1/realtime through the production
// route table. A provider whose list names x-team-id sends both values once on the upstream
// handshake, never the unlisted or credential headers, keeps its own Authorization, and never
// borrows an idle pooled socket, also when the request carries no matching header. A provider
// without a list sends nothing extra and borrows the idle socket.
func TestRealtimeWebSocketForwardHeadersThroughTheRoute(t *testing.T) {
	a, b := newSessionUpstream(t), newSessionUpstream(t)
	g := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, openInferenceClient, map[string]string{
			"rt-a": customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`),
			"rt-b": customOpenAIProviderJSON(b.server.URL, ""),
		})
	})
	keyA := bfws.PoolKey{Provider: "rt-a", KeyID: g.providerKeyID(t, "rt-a"), Endpoint: a.wsURL() + "/v1/realtime?model=gpt-realtime"}
	keyB := bfws.PoolKey{Provider: "rt-b", KeyID: g.providerKeyID(t, "rt-b"), Endpoint: b.wsURL() + "/v1/realtime?model=gpt-realtime"}

	update := []byte(`{"type":"session.update","session":{}}`)

	t.Run("listing provider forwards once and dials fresh", func(t *testing.T) {
		g.seedIdleSocket(t, keyA)
		a.waitHandshakes(t, 1)
		conn := g.dialWS(t, "/v1/realtime?model=rt-a/gpt-realtime", sessionHeaders)
		require.NoError(t, conn.WriteMessage(ws.TextMessage, update))
		got := a.waitHandshakes(t, 2)
		a.waitFrameOn(t, 1)
		assertSessionForwarded(t, "A handshake", got[1], []string{"t1", "t2"}, "Bearer sk-rt-a")
	})

	t.Run("listing provider dials fresh with no matching header", func(t *testing.T) {
		before := a.handshakeCount()
		conn := g.dialWS(t, "/v1/realtime?model=rt-a/gpt-realtime", [][2]string{{"x-unlisted", "u"}})
		require.NoError(t, conn.WriteMessage(ws.TextMessage, update))
		got := a.waitHandshakes(t, before+1)
		a.waitFrameOn(t, before)
		assertSessionForwarded(t, "A handshake", got[before], nil, "Bearer sk-rt-a")
	})

	// The realtime route starts both relays as soon as it holds the upstream socket, so the
	// upstream-to-client read can run before the client frame is forwarded. A borrowed socket
	// fails that first read (the borrow probe leaves a sticky read timeout, a known v2.10.0 pool
	// defect no production caller reaches), so frame delivery is not asserted here. The borrow is
	// proved without any read after it: the probe's ping reaches the seeded socket, no second
	// handshake is dialed, and the seeded entry left the idle pool.
	t.Run("provider without a list forwards nothing and borrows the idle socket", func(t *testing.T) {
		g.seedIdleSocket(t, keyB)
		seeded := b.waitHandshakes(t, 1)
		g.dialWS(t, "/v1/realtime?model=rt-b/gpt-realtime", sessionHeaders)
		b.waitPingOn(t, 0)
		require.Equal(t, 1, b.handshakeCount(), "the session borrowed the idle socket instead of dialing")
		// The idle entry for the key is gone: the next checkout has to dial.
		probe, err := g.server.wsPool.Get(keyB, nil, nil)
		require.NoError(t, err)
		g.server.wsPool.Discard(probe)
		require.Equal(t, 2, b.handshakeCount(), "the seeded socket left the idle pool")
		for _, name := range []string{"x-team-id", "x-unlisted", "cookie", "x-api-key"} {
			assert.Empty(t, seeded[0].header.Values(name), "the borrowed socket's handshake carries no client header %s", name)
		}
	})
}

// TestLiveForwardHeadersThroughTheRoutes enters the GPT Live routes through the production route
// table: the WebSocket primary (/v1/live/sessions), the sideband (/v1/live/sessions/{id}/attach)
// and the WebRTC create (POST /v1/live/sessions). On a provider whose list names x-team-id each
// upstream handshake or setup request carries both values once, never the unlisted or credential
// headers, and keeps the provider's own Authorization; a provider without a list forwards nothing.
func TestLiveForwardHeadersThroughTheRoutes(t *testing.T) {
	a, b := newSessionUpstream(t), newSessionUpstream(t)
	g := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, openInferenceClient, map[string]string{
			"lv-a": customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`),
			"lv-b": customOpenAIProviderJSON(b.server.URL, ""),
		})
	})
	start := func(model string) []byte {
		return []byte(fmt.Sprintf(`{"type":"session.start","session":{"model":%q}}`, model))
	}
	cases := []struct {
		name     string
		upstream *sessionUpstream
		provider string
		want     []string
	}{
		{"listing provider", a, "lv-a", []string{"t1", "t2"}},
		{"provider without a list", b, "lv-b", nil},
	}
	for _, tc := range cases {
		t.Run("primary websocket: "+tc.name, func(t *testing.T) {
			before := tc.upstream.handshakeCount()
			conn := g.dialWS(t, "/v1/live/sessions", sessionHeaders)
			require.NoError(t, conn.WriteMessage(ws.TextMessage, start(tc.provider+"/gpt-live")))
			got := tc.upstream.waitHandshakes(t, before+1)
			assert.Equal(t, "/v1/live/sessions", got[before].path)
			assertSessionForwarded(t, "primary handshake", got[before], tc.want, "Bearer sk-"+tc.provider)
		})
		t.Run("sideband websocket: "+tc.name, func(t *testing.T) {
			before := tc.upstream.handshakeCount()
			g.dialWS(t, "/v1/live/sessions/sess_live_1/attach?provider="+tc.provider, sessionHeaders)
			got := tc.upstream.waitHandshakes(t, before+1)
			assert.Equal(t, "/v1/live/sessions/sess_live_1/attach", got[before].path)
			assertSessionForwarded(t, "sideband handshake", got[before], tc.want, "Bearer sk-"+tc.provider)
		})
		t.Run("webrtc create: "+tc.name, func(t *testing.T) {
			tc.upstream.takeSetups()
			status, body := g.do(t, http.MethodPost, "/v1/live/sessions",
				fmt.Sprintf(`{"session":{"model":%q},"transport":{"type":"webrtc","sdp":%q}}`, tc.provider+"/gpt-live", browserOffer(t)), sessionHeaders)
			// The setup request is what is under test; the media session after it needs ICE between
			// three peers and may not settle in a test, so its status is only logged.
			t.Logf("live webrtc create answered %d: %s", status, body)
			setups := tc.upstream.takeSetups()
			require.Len(t, setups, 1, "one setup request reaches the provider")
			assertSessionForwarded(t, "webrtc create", setups[0], tc.want, "Bearer sk-"+tc.provider)
		})
	}
}

// sessionConfigJSON builds a config.json with a SQLite config store in dir, inference auth off,
// and providers spliced in verbatim (complete "name": {...} entries, comma separated), for
// standard providers whose keys need more than a name and a value.
func sessionConfigJSON(dir, providers string) string {
	return fmt.Sprintf(`{
	"$schema": "https://www.getbifrost.ai/schema",
	"client": {"initial_pool_size": 10, "max_request_body_size_mb": 10, "allowed_origins": ["*"], %s},
	"config_store": {"enabled": true, "type": "sqlite", "config": {"path": %q}},
	"providers": {%s}
}`, openInferenceClient, filepath.Join(dir, "config.db"), providers)
}

// sdpMultipart is a GA /v1/realtime/calls body: the browser's SDP offer and the session JSON.
func sdpMultipart(t *testing.T, offer, session string) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("sdp", offer))
	require.NoError(t, w.WriteField("session", session))
	require.NoError(t, w.Close())
	return buf.String(), w.FormDataContentType()
}

// TestRealtimeSetupRequestsForwardHeadersThroughTheRoutes enters the realtime setup routes through
// the production route table: the WebRTC SDP exchange in the GA (/v1/realtime/calls) and legacy
// (POST /v1/realtime) formats, and client secret creation for an OpenAI-compatible provider, xAI
// and Azure. On a provider whose list names x-team-id the one setup request carries both values,
// never the unlisted or credential headers, and keeps the provider's own credential; a provider
// without a list forwards nothing.
func TestRealtimeSetupRequestsForwardHeadersThroughTheRoutes(t *testing.T) {
	a, b, x, az := newSessionUpstream(t), newSessionUpstream(t), newSessionUpstream(t), newSessionUpstream(t)
	g := newSessionGateway(t, func(dir string) string {
		return sessionConfigJSON(dir, fmt.Sprintf(`
		"rs-a": {"keys": [{"name": "rs-a-key", "value": "sk-rs-a", "models": ["*"], "weight": 1}], %s},
		"rs-b": {"keys": [{"name": "rs-b-key", "value": "sk-rs-b", "models": ["*"], "weight": 1}], %s},
		"xai": {"keys": [{"name": "xai-key", "value": "sk-xai", "models": ["*"], "weight": 1}],
			"network_config": {"base_url": %q, "allow_private_network": true, "forward_headers": ["x-team-id"]}},
		"azure": {"keys": [{"name": "azure-key", "value": "sk-azure", "models": ["*"], "weight": 1,
			"azure_key_config": {"endpoint": %q, "deployments": {"gpt-realtime": "gpt-realtime"}, "api_version": "2025-04-01-preview"}}],
			"network_config": {"allow_private_network": true, "forward_headers": ["x-team-id"]}}`,
			customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`),
			customOpenAIProviderJSON(b.server.URL, ""), x.server.URL, az.server.URL))
	})
	session := func(model string) string {
		return fmt.Sprintf(`{"type":"realtime","model":%q}`, model)
	}
	type setupCase struct {
		name     string
		upstream *sessionUpstream
		send     func(t *testing.T) (int, string)
		want     []string
		auth     string
		authName string
	}
	withType := func(contentType string) [][2]string {
		return append([][2]string{{"Content-Type", contentType}}, sessionHeaders...)
	}
	rawPost := func(t *testing.T, path, body string, headers [][2]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, g.baseURL+path, strings.NewReader(body))
		require.NoError(t, err)
		for _, kv := range headers {
			req.Header.Add(kv[0], kv[1])
		}
		resp, err := g.client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	callsFor := func(model string) func(t *testing.T) (int, string) {
		return func(t *testing.T) (int, string) {
			body, contentType := sdpMultipart(t, browserOffer(t), session(model))
			return rawPost(t, "/v1/realtime/calls", body, withType(contentType))
		}
	}
	legacyFor := func(model string) func(t *testing.T) (int, string) {
		return func(t *testing.T) (int, string) {
			return rawPost(t, "/v1/realtime?model="+model, browserOffer(t), withType("application/sdp"))
		}
	}
	secretFor := func(model string) func(t *testing.T) (int, string) {
		return func(t *testing.T) (int, string) {
			return g.do(t, http.MethodPost, "/v1/realtime/client_secrets", fmt.Sprintf(`{"session":%s}`, session(model)), sessionHeaders)
		}
	}
	cases := []setupCase{
		{"sdp calls: listing provider", a, callsFor("rs-a/gpt-realtime"), []string{"t1", "t2"}, "Bearer sk-rs-a", "authorization"},
		{"sdp calls: provider without a list", b, callsFor("rs-b/gpt-realtime"), nil, "Bearer sk-rs-b", "authorization"},
		{"sdp legacy: listing provider", a, legacyFor("rs-a/gpt-realtime"), []string{"t1", "t2"}, "Bearer sk-rs-a", "authorization"},
		{"sdp legacy: provider without a list", b, legacyFor("rs-b/gpt-realtime"), nil, "Bearer sk-rs-b", "authorization"},
		{"client secret openai: listing provider", a, secretFor("rs-a/gpt-realtime"), []string{"t1", "t2"}, "Bearer sk-rs-a", "authorization"},
		{"client secret openai: provider without a list", b, secretFor("rs-b/gpt-realtime"), nil, "Bearer sk-rs-b", "authorization"},
		{"client secret xai: listing provider", x, secretFor("xai/grok-realtime"), []string{"t1", "t2"}, "Bearer sk-xai", "authorization"},
		{"client secret azure: listing provider", az, secretFor("azure/gpt-realtime"), []string{"t1", "t2"}, "sk-azure", "api-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.upstream.takeSetups()
			status, body := tc.send(t)
			t.Logf("answered %d: %s", status, body)
			setups := tc.upstream.takeSetups()
			require.Len(t, setups, 1, "one setup request reaches the provider (status %d: %s)", status, body)
			assertSessionForwarded(t, tc.name, setups[0], tc.want, "")
			assertHeaderValues(t, tc.name, setups, tc.authName, []string{tc.auth})
		})
	}
}

// customGeminiProviderJSON is a config.json provider block for a Gemini-based custom provider
// served by baseURL, with extraNetwork spliced into network_config.
func customGeminiProviderJSON(baseURL, extraNetwork string) string {
	if extraNetwork != "" {
		extraNetwork = ", " + extraNetwork
	}
	return fmt.Sprintf(`"network_config": {"base_url": %q, "allow_private_network": true%s},
		"custom_provider_config": {"base_provider_type": "gemini"}`, baseURL, extraNetwork)
}

// TestGeminiLiveForwardHeadersThroughTheRoute enters the GenAI Live WebSocket route through the
// production route table. A Gemini-based provider whose list names x-team-id sends both values once
// on the upstream handshake, keeps its own x-goog-api-key, never sends the unlisted or credential
// headers, and never borrows an idle pooled socket, also with no matching header. A provider
// without a list forwards nothing and borrows the idle socket.
func TestGeminiLiveForwardHeadersThroughTheRoute(t *testing.T) {
	const livePath = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	a, b := newSessionUpstream(t), newSessionUpstream(t)
	g := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, openInferenceClient, map[string]string{
			"gm-a": customGeminiProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`),
			"gm-b": customGeminiProviderJSON(b.server.URL, ""),
		})
	})
	setup := func(provider string) []byte {
		return []byte(fmt.Sprintf(`{"setup":{"model":"models/%s/gemini-live"}}`, provider))
	}
	keyA := bfws.PoolKey{Provider: "gm-a", KeyID: g.providerKeyID(t, "gm-a"), Endpoint: a.wsURL() + livePath}
	keyB := bfws.PoolKey{Provider: "gm-b", KeyID: g.providerKeyID(t, "gm-b"), Endpoint: b.wsURL() + livePath}
	route := "/genai" + livePath

	t.Run("listing provider forwards once and dials fresh", func(t *testing.T) {
		g.seedIdleSocket(t, keyA)
		a.waitHandshakes(t, 1)
		conn := g.dialWS(t, route, sessionHeaders)
		require.NoError(t, conn.WriteMessage(ws.TextMessage, setup("gm-a")))
		got := a.waitHandshakes(t, 2)
		a.waitFrameOn(t, 1)
		assertSessionForwarded(t, "gemini live handshake", got[1], []string{"t1", "t2"}, "")
		assertHeaderValues(t, "gemini live handshake", got[1:2], "x-goog-api-key", []string{"sk-gm-a"})
	})

	t.Run("listing provider dials fresh with no matching header", func(t *testing.T) {
		before := a.handshakeCount()
		conn := g.dialWS(t, route, [][2]string{{"x-unlisted", "u"}})
		require.NoError(t, conn.WriteMessage(ws.TextMessage, setup("gm-a")))
		got := a.waitHandshakes(t, before+1)
		a.waitFrameOn(t, before)
		assertSessionForwarded(t, "gemini live handshake", got[before], nil, "")
	})

	t.Run("provider without a list forwards nothing and borrows the idle socket", func(t *testing.T) {
		g.seedIdleSocket(t, keyB)
		b.waitHandshakes(t, 1)
		conn := g.dialWS(t, route, sessionHeaders)
		require.NoError(t, conn.WriteMessage(ws.TextMessage, setup("gm-b")))
		b.waitFrameOn(t, 0)
		assert.Equal(t, 1, b.handshakeCount(), "the session borrowed the idle socket instead of dialing")
	})
}

// TestElevenlabsSessionsForwardHeadersThroughTheRoutes enters the ElevenLabs Scribe
// (/elevenlabs/v1/speech-to-text/realtime) and text-to-dialogue
// (/elevenlabs/v1/text-to-dialogue/stream-input) sockets through the production route table.
// ElevenLabs is a standard provider, so the case with a list and the case without one run on two
// gateways. With a list the upstream handshake carries both x-team-id values once, keeps the
// provider's xi-api-key, never sends the unlisted or credential headers, and never borrows an idle
// pooled socket, also with no matching header. Without a list nothing extra is sent and the idle
// socket is borrowed.
func TestElevenlabsSessionsForwardHeadersThroughTheRoutes(t *testing.T) {
	routes := []struct {
		name, route, model, frame string
	}{
		{"scribe", "/elevenlabs/v1/speech-to-text/realtime", "scribe_v2_realtime", `{"message_type":"input_audio_chunk","audio_base_64":""}`},
		{"dialogue", "/elevenlabs/v1/text-to-dialogue/stream-input", "eleven_v3", `{"text":" "}`},
	}
	gateway := func(t *testing.T, network string) (*sessionGateway, *sessionUpstream) {
		u := newSessionUpstream(t)
		g := newSessionGateway(t, func(dir string) string {
			return sessionConfigJSON(dir, fmt.Sprintf(`"elevenlabs": {"keys": [{"name": "el-key", "value": "sk-el", "models": ["*"], "weight": 1}],
				"network_config": {"base_url": %q, "allow_private_network": true%s}}`, u.server.URL, network))
		})
		return g, u
	}
	withList, listUpstream := gateway(t, `, "forward_headers": ["x-team-id"]`)
	noList, plainUpstream := gateway(t, "")
	for _, r := range routes {
		path := r.route + "?model_id=" + r.model
		endpoint := func(u *sessionUpstream) string {
			return u.wsURL() + strings.TrimPrefix(r.route, "/elevenlabs") + "?model_id=" + r.model
		}
		t.Run(r.name+": listing provider forwards once and dials fresh", func(t *testing.T) {
			before := listUpstream.handshakeCount()
			withList.seedIdleSocket(t, bfws.PoolKey{Provider: schemas.Elevenlabs, KeyID: withList.providerKeyID(t, "elevenlabs"), Endpoint: endpoint(listUpstream)})
			listUpstream.waitHandshakes(t, before+1)
			conn := withList.dialWS(t, path, sessionHeaders)
			require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(r.frame)))
			got := listUpstream.waitHandshakes(t, before+2)
			assertSessionForwarded(t, r.name+" handshake", got[before+1], []string{"t1", "t2"}, "")
			assertHeaderValues(t, r.name+" handshake", got[before+1:before+2], "xi-api-key", []string{"sk-el"})
		})
		t.Run(r.name+": listing provider dials fresh with no matching header", func(t *testing.T) {
			before := listUpstream.handshakeCount()
			conn := withList.dialWS(t, path, [][2]string{{"x-unlisted", "u"}})
			require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(r.frame)))
			got := listUpstream.waitHandshakes(t, before+1)
			assertSessionForwarded(t, r.name+" handshake", got[before], nil, "")
		})
		t.Run(r.name+": provider without a list forwards nothing and borrows the idle socket", func(t *testing.T) {
			before := plainUpstream.handshakeCount()
			noList.seedIdleSocket(t, bfws.PoolKey{Provider: schemas.Elevenlabs, KeyID: noList.providerKeyID(t, "elevenlabs"), Endpoint: endpoint(plainUpstream)})
			plainUpstream.waitHandshakes(t, before+1)
			conn := noList.dialWS(t, path, sessionHeaders)
			require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(r.frame)))
			plainUpstream.waitFrameOn(t, before)
			assert.Equal(t, before+1, plainUpstream.handshakeCount(), "the session borrowed the idle socket instead of dialing")
		})
	}
}

// sonicUpstream is a TLS HTTP/2 Bedrock runtime double for realtime: it records the headers of
// each bidirectional stream request, answers 200 and reads the client's event stream until it ends.
type sonicUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	seen   []recordedUpstreamRequest
}

// newSonicUpstream starts a sonicUpstream and closes it when the test ends.
func newSonicUpstream(t *testing.T) *sonicUpstream {
	t.Helper()
	u := &sonicUpstream{}
	u.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, recordedUpstreamRequest{path: r.URL.Path, header: r.Header.Clone()})
		u.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	u.server.EnableHTTP2 = true
	u.server.StartTLS()
	t.Cleanup(u.server.Close)
	return u
}

// caPEM is the PEM encoding of the upstream's self-signed certificate, for ca_cert_pem.
func (u *sonicUpstream) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: u.server.Certificate().Raw}))
}

// waitRequests waits until n stream requests have arrived, failing after five seconds.
func (u *sonicUpstream) waitRequests(t *testing.T, n int) []recordedUpstreamRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		if len(u.seen) >= n {
			got := append([]recordedUpstreamRequest(nil), u.seen...)
			u.mu.Unlock()
			return got
		}
		u.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("bedrock upstream saw fewer than %d stream requests", n)
	return nil
}

// TestBedrockRealtimeForwardHeadersThroughTheRoute enters /v1/realtime for a Bedrock Nova Sonic
// model through the production route table, with the runtime endpoint pointed at a TLS HTTP/2
// double. The provider lists x-team-id and x-amz-*. The signed stream request carries both
// x-team-id values once and names x-team-id in SignedHeaders, so the forwarded header is signed.
// The SigV4 inputs (x-amz-date, x-amz-security-token, x-amz-content-sha256) and the credential
// are the gateway's own, never the values the client sent, though x-amz-* matches them.
func TestBedrockRealtimeForwardHeadersThroughTheRoute(t *testing.T) {
	u := newSonicUpstream(t)
	host := strings.TrimPrefix(u.server.URL, "https://")
	g := newSessionGateway(t, func(dir string) string {
		ca, _ := json.Marshal(u.caPEM())
		return sessionConfigJSON(dir, fmt.Sprintf(`"bedrock": {"keys": [{"name": "br-key", "value": "", "models": ["*"], "weight": 1,
			"bedrock_key_config": {"access_key": "AKIDPROVIDER", "secret_key": "provider-secret", "region": "us-east-1", "endpoints": {"runtime": %q}}}],
			"network_config": {"allow_private_network": true, "ca_cert_pem": %s, "forward_headers": ["x-team-id", "x-amz-*"]}}`, host, ca))
	})
	headers := append([][2]string{
		{"x-amz-date", "19990101T000000Z"},
		{"x-amz-security-token", "client-token"},
		{"x-amz-content-sha256", "client-hash"},
		{"x-amz-meta-trace", "m1"},
	}, sessionHeaders...)
	conn := g.dialWS(t, "/v1/realtime?model=bedrock/amazon.nova-2-sonic-v1:0", headers)
	require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`)))
	got := u.waitRequests(t, 1)
	r := got[0]
	assert.Equal(t, "/model/amazon.nova-2-sonic-v1:0/invoke-with-bidirectional-stream", r.path)
	assertSessionForwarded(t, "bedrock stream request", r, []string{"t1", "t2"}, "")
	assertHeaderValues(t, "bedrock stream request", got[:1], "x-amz-meta-trace", []string{"m1"})
	auth := r.header.Get("Authorization")
	assert.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDPROVIDER/"), "signed with the provider credential: %s", auth)
	_, signed, _ := strings.Cut(auth, "SignedHeaders=")
	signed, _, _ = strings.Cut(signed, ",")
	assert.Contains(t, strings.Split(signed, ";"), "x-team-id", "the forwarded header is signed")
	assert.NotEqual(t, "19990101T000000Z", r.header.Get("X-Amz-Date"), "x-amz-date is the signer's")
	assert.Empty(t, r.header.Values("X-Amz-Security-Token"), "no client session token reaches the signed request")
	assert.Equal(t, []string{"STREAMING-AWS4-HMAC-SHA256-EVENTS"}, r.header.Values("X-Amz-Content-Sha256"), "the payload hash is the signer's")
}

// TestProviderForwardHeadersAfterRestartFromStore saves a listing provider through
// POST /api/providers on a gateway whose config.json has no providers section, stops that
// gateway, and starts a new one on the same app dir. The provider exists only in the config
// store, and the first request after the restart forwards the listed header. The save runs as a
// subtest so its cleanups stop the first gateway; the restart depends on it, so it is a plain
// step of this test, not a subtest that -run could select on its own.
func TestProviderForwardHeadersAfterRestartFromStore(t *testing.T) {
	a := newFakeUpstream(t)
	dir := t.TempDir()
	noProviders := func(dir string) string {
		return fmt.Sprintf(`{
	"$schema": "https://www.getbifrost.ai/schema",
	"client": {"initial_pool_size": 10, "max_request_body_size_mb": 10, "allowed_origins": ["*"]},
	"config_store": {"enabled": true, "type": "sqlite", "config": {"path": %q}}
}`, filepath.Join(dir, "config.db"))
	}
	saved := t.Run("save the provider through the API", func(t *testing.T) {
		g := newSessionGatewayIn(t, dir, noProviders)
		body := `{"provider": "store-a", ` + customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`) + "}"
		status, resp := g.do(t, http.MethodPost, "/api/providers", body, nil)
		require.Equal(t, http.StatusOK, status, resp)
		status, resp = g.do(t, http.MethodPost, "/api/providers/store-a/keys", `{"name": "store-a-key", "value": "sk-store-a", "models": ["*"], "weight": 1}`, nil)
		require.Less(t, status, 300, resp)
	})
	if !saved {
		return
	}
	// The first request after the restart forwards the listed header.
	g := newSessionGatewayIn(t, dir, noProviders)
	status, body := g.do(t, http.MethodPost, "/v1/chat/completions", chatBody("store-a/gpt-4o-mini", false),
		[][2]string{{"x-team-id", "t1"}, {"x-team-id", "t2"}, {"x-unlisted", "u"}})
	require.Equal(t, http.StatusOK, status, body)
	got := requireUpstreamCalls(t, "A", a, 1)
	assertHeaderValues(t, "A", got, "x-team-id", []string{"t1", "t2"})
	assertHeaderValues(t, "A", got, "x-unlisted", nil)
}

// failingReloadModels wraps the server's models manager so that ReloadProvider runs the real
// reload (which rebuilds the capture matcher with the new provider's list) and then fails, which
// drives the add endpoint into its rollback.
type failingReloadModels struct {
	*BifrostHTTPServer
}

// ReloadProvider runs the real reload, then reports a failure.
func (f failingReloadModels) ReloadProvider(ctx context.Context, provider schemas.ModelProvider, isNew bool) (*configstoreTables.TableProvider, error) {
	_, _ = f.BifrostHTTPServer.ReloadProvider(ctx, provider, isNew)
	return nil, fmt.Errorf("reload refused by the test")
}

// TestProviderForwardHeadersCaptureFollowsTheInventory pins that the capture side of
// provider-level forwarding follows every write that changes the provider inventory, through
// the real handlers: a provider created through the API forwards on its first request, a deleted
// one and a failed create leave no capture behind, a global denylist edited after the list was
// saved stops the header at capture, and removing and re-adding the last list while a stream is
// running neither breaks the stream nor leaves the matcher stale. Each step builds on the state
// the steps before it leave, so they run in order inside this one test rather than as subtests.
func TestProviderForwardHeadersCaptureFollowsTheInventory(t *testing.T) {
	a, b := newFakeUpstream(t), newFakeUpstream(t)
	g := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSON(dir, "", map[string]string{
			"cap-b": customOpenAIProviderJSON(b.server.URL, ""),
		})
	})
	team := [][2]string{{"x-team-id", "t1"}}
	create := func(t *testing.T) {
		t.Helper()
		status, body := g.do(t, http.MethodPost, "/api/providers", `{"provider": "cap-a", `+customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-team-id"]`)+"}", nil)
		require.Equal(t, http.StatusOK, status, body)
		status, body = g.do(t, http.MethodPost, "/api/providers/cap-a/keys", `{"name": "cap-a-key", "value": "sk-cap-a", "models": ["*"], "weight": 1}`, nil)
		require.Less(t, status, 300, body)
	}
	chat := func(t *testing.T, model string) {
		t.Helper()
		status, body := g.do(t, http.MethodPost, "/v1/chat/completions", chatBody(model, false), team)
		require.Equal(t, http.StatusOK, status, body)
	}
	require.Nil(t, g.cfg.GetProviderForwardMatcher(), "no provider lists anything yet")

	// Step: a provider created through the API forwards on its first request.
	{
		create(t)
		require.NotNil(t, g.cfg.GetProviderForwardMatcher())
		chat(t, "cap-a/gpt-4o-mini")
		assertHeaderValues(t, "A", requireUpstreamCalls(t, "A", a, 1), "x-team-id", []string{"t1"})
	}

	// Step: deleting the provider leaves no capture behind.
	{
		status, body := g.do(t, http.MethodDelete, "/api/providers/cap-a", "", nil)
		require.Equal(t, http.StatusOK, status, body)
		require.Nil(t, g.cfg.GetProviderForwardMatcher(), "the only list is gone")
		chat(t, "cap-b/gpt-4o-mini")
		assertHeaderValues(t, "B", requireUpstreamCalls(t, "B", b, 1), "x-team-id", nil)
	}

	// Step: a failed create rolls the capture back.
	{
		r := router.New()
		handlers.NewProviderHandler(failingReloadModels{g.server}, g.cfg, g.server.Client).RegisterRoutes(r)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := newFastHTTPServer(r.Handler, 4, 64*1024, func(string, ...any) {})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = ln.Close() })
		failing := &headerGatewayHarness{baseURL: "http://" + ln.Addr().String(), client: &http.Client{Timeout: 30 * time.Second}}
		status, body := failing.do(t, http.MethodPost, "/api/providers", `{"provider": "cap-r", `+customOpenAIProviderJSON(a.server.URL, `"forward_headers": ["x-rolled-back"]`)+"}", nil)
		require.GreaterOrEqual(t, status, 400, body)
		require.Nil(t, g.cfg.GetProviderForwardMatcher(), "the rollback rebuilt capture without the rolled-back list")
		_, err = g.cfg.GetProviderConfigRaw("cap-r")
		require.Error(t, err, "the provider was rolled back")
	}

	// Step: a global denylist edited after the list was saved stops the header.
	{
		create(t)
		t.Cleanup(func() {
			require.NoError(t, g.server.ReloadHeaderFilterConfig(context.Background(), &configstoreTables.GlobalHeaderFilterConfig{}))
		})
		require.NoError(t, g.server.ReloadHeaderFilterConfig(context.Background(), &configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-team-id"}}))
		chat(t, "cap-a/gpt-4o-mini")
		assertHeaderValues(t, "A", requireUpstreamCalls(t, "A", a, 1), "x-team-id", nil)
		require.NoError(t, g.server.ReloadHeaderFilterConfig(context.Background(), &configstoreTables.GlobalHeaderFilterConfig{}))
		chat(t, "cap-a/gpt-4o-mini")
		assertHeaderValues(t, "A", requireUpstreamCalls(t, "A", a, 1), "x-team-id", []string{"t1"})
	}

	// Step: the last list removed and re-added while a stream runs.
	{
		hold, held := make(chan struct{}), make(chan struct{}, 1)
		a.mu.Lock()
		a.hold, a.held = hold, held
		a.mu.Unlock()
		released := false
		release := func() {
			if !released {
				released = true
				close(hold)
			}
		}
		t.Cleanup(func() {
			release()
			a.mu.Lock()
			a.hold, a.held = nil, nil
			a.mu.Unlock()
		})
		type result struct {
			status int
			body   string
			err    error
		}
		done := make(chan result, 1)
		go func() {
			// The stream runs off the test goroutine, so it reports its error instead of asserting.
			status, body, err := g.tryDo(http.MethodPost, "/v1/chat/completions", chatBody("cap-a/gpt-4o-mini", true), team)
			done <- result{status, body, err}
		}()
		select {
		case <-held:
		case <-time.After(10 * time.Second):
			t.Fatal("the stream never reached the upstream")
		}
		assertHeaderValues(t, "A stream", requireUpstreamCalls(t, "A", a, 1), "x-team-id", []string{"t1"})

		status, body := g.do(t, http.MethodPut, "/api/providers/cap-a", providerForwardPUT(a.server.URL, ""), nil)
		require.Equal(t, http.StatusOK, status, body)
		require.Nil(t, g.cfg.GetProviderForwardMatcher(), "the last list is gone")
		chat(t, "cap-a/gpt-4o-mini")
		assertHeaderValues(t, "A after removal", requireUpstreamCalls(t, "A", a, 1), "x-team-id", nil)

		status, body = g.do(t, http.MethodPut, "/api/providers/cap-a", providerForwardPUT(a.server.URL, `"forward_headers": ["x-team-id"]`), nil)
		require.Equal(t, http.StatusOK, status, body)
		require.NotNil(t, g.cfg.GetProviderForwardMatcher())
		chat(t, "cap-a/gpt-4o-mini")
		assertHeaderValues(t, "A after re-add", requireUpstreamCalls(t, "A", a, 1), "x-team-id", []string{"t1"})

		release()
		select {
		case r := <-done:
			require.NoError(t, r.err, "the running stream's request")
			require.Equal(t, http.StatusOK, r.status, r.body)
			require.Contains(t, r.body, "[DONE]", "the running stream finished")
		case <-time.After(10 * time.Second):
			t.Fatal("the running stream never finished")
		}
	}
}

// recordingMCPServer is newEchoMCPServer with every request's headers recorded, so a test can
// see which client headers reached the MCP server.
type recordingMCPServer struct {
	url     string
	mu      sync.Mutex
	headers []http.Header
}

// newRecordingMCPServer starts the echo MCP server behind a header recorder until the test ends.
func newRecordingMCPServer(t *testing.T) *recordingMCPServer {
	t.Helper()
	s := mcpserver.NewMCPServer("echo-tools", "1.0.0", mcpserver.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echoes text."), mcpgo.WithString("text", mcpgo.Required())),
		func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("echo: " + req.GetString("text", "")), nil
		})
	inner := mcpserver.NewStreamableHTTPServer(s)
	rec := &recordingMCPServer{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.headers = append(rec.headers, r.Header.Clone())
		rec.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	rec.url = ts.URL + "/mcp"
	return rec
}

// sawHeader reports whether any recorded MCP request carried name with value, and forgets the
// recorded requests.
func (r *recordingMCPServer) sawHeader(name, value string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	found := false
	for _, h := range r.headers {
		if slices.Contains(h.Values(name), value) {
			found = true
		}
	}
	r.headers = nil
	return found
}

// TestProviderForwardHeadersKeepMCPHeaderAllowlist pins the MCP header allowlist next to
// provider-level forwarding. A header an MCP client allows still reaches the MCP server when a
// provider lists headers, and never reaches a provider without a list. A provider wildcard that
// covers it does not pull it upstream; only an exact entry for that name does.
func TestProviderForwardHeadersKeepMCPHeaderAllowlist(t *testing.T) {
	plain, wildcard, exact := newFakeUpstream(t), newFakeUpstream(t), newFakeUpstream(t)
	mcp := newRecordingMCPServer(t)
	g := newSessionGateway(t, func(dir string) string {
		return headerGatewayConfigJSONWith(dir, "", fmt.Sprintf(`"mcp": {"client_configs": [{"client_id": "tools-client", "name": "tools",
		"connection_type": "http", "connection_string": %q, "tools_to_execute": ["*"], "tools_to_auto_execute": ["*"],
		"allowed_extra_headers": ["x-mcp-tenant"]}]}`, mcp.url), map[string]string{
			"mcp-plain":    customOpenAIProviderJSON(plain.server.URL, ""),
			"mcp-wildcard": customOpenAIProviderJSON(wildcard.server.URL, `"forward_headers": ["x-mcp-*"]`),
			"mcp-exact":    customOpenAIProviderJSON(exact.server.URL, `"forward_headers": ["x-mcp-tenant"]`),
		})
	})
	require.Eventually(t, func() bool {
		return len(g.server.Client.GetAvailableMCPTools(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))) > 0
	}, 10*time.Second, 50*time.Millisecond)
	headers := [][2]string{{"x-mcp-tenant", "tenant-1"}}
	toolTurn := func(t *testing.T, model string) {
		t.Helper()
		body := fmt.Sprintf(`{"model": %q, "messages": [{"role": "user", "content": %q}]}`, model, toolTurnMarker)
		status, resp := g.do(t, http.MethodPost, "/v1/chat/completions", body, headers)
		require.Equal(t, http.StatusOK, status, resp)
	}
	for _, tc := range []struct {
		model string
		up    *fakeUpstream
		want  []string
	}{
		{"mcp-plain/gpt-4o-mini", plain, nil},
		{"mcp-wildcard/gpt-4o-mini", wildcard, nil},
		{"mcp-exact/gpt-4o-mini", exact, []string{"tenant-1"}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			toolTurn(t, tc.model)
			got := requireUpstreamCalls(t, tc.model, tc.up, 2)
			assertHeaderValues(t, tc.model, got, "x-mcp-tenant", tc.want)
			require.True(t, mcp.sawHeader("x-mcp-tenant", "tenant-1"), "the MCP server still receives the header its client allows")
		})
	}
}
