package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/valyala/fasthttp"
)

// fakeMCPManagerVerifyOnly is a minimal MCPManager test double for this path.
// It records VerifyMCPClient and ReloadMCPClient calls so the test can assert
// the check before the write ran and memory was not asked to follow on failure.
// The embedded MCPManager is nil, so a cache eviction this path never makes panics.
type fakeMCPManagerVerifyOnly struct {
	MCPManager
	verifyCalls int
	reloadCalls int
	// verified is the config the last VerifyMCPClient checked.
	verified *schemas.MCPClientConfig
}

func (m *fakeMCPManagerVerifyOnly) RemoveMCPClient(_ context.Context, _ string) error { return nil }
func (m *fakeMCPManagerVerifyOnly) UpdateMCPClientCredentials(_ context.Context, _ string, _ ...livestore.RefreshOption) error {
	return nil
}

// VerifyMCPClient counts the check, keeps the config it checked and answers as an upstream that
// refuses the client.
func (m *fakeMCPManagerVerifyOnly) VerifyMCPClient(_ context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	m.verifyCalls++
	m.verified = config
	return nil, errors.New("rejected by upstream")
}
func (m *fakeMCPManagerVerifyOnly) ReconnectMCPClient(_ context.Context, _ string) error { return nil }
func (m *fakeMCPManagerVerifyOnly) RefreshMCPClientTools(_ context.Context, _ string) (int, error) {
	return 0, nil
}
func (m *fakeMCPManagerVerifyOnly) CloseAndMarkNeedsReauth(_ context.Context, _ string) error {
	return nil
}

// ReloadMCPClient counts the call and leaves memory as it is.
func (m *fakeMCPManagerVerifyOnly) ReloadMCPClient(_ context.Context, _ string, _ ...livestore.RefreshOption) error {
	m.reloadCalls++
	return nil
}
func (m *fakeMCPManagerVerifyOnly) VerifyPerUserOAuthConnection(_ context.Context, _ *schemas.MCPClientConfig, _ string) (*schemas.MCPDiscovery, error) {
	return &schemas.MCPDiscovery{}, nil
}
func (m *fakeMCPManagerVerifyOnly) VerifyHeadersConnection(_ context.Context, _ *schemas.MCPClientConfig, _ map[string]string) (*schemas.MCPDiscovery, error) {
	return nil, errors.New("must not be reached: a shared client is checked with VerifyMCPClient")
}
func (m *fakeMCPManagerVerifyOnly) SetClientDiscovery(_ string, _ *schemas.MCPDiscovery) {
}
func (m *fakeMCPManagerVerifyOnly) RequiresPerCallConnection(_ *schemas.MCPClientConfig) bool {
	return false
}

func (*fakeMCPManagerVerifyOnly) IsMCPAllowedForUser(context.Context, string, string) bool {
	return false
}

func (*fakeMCPManagerVerifyOnly) IsMCPCredentialActionAllowedOnOthers(*fasthttp.RequestCtx, MCPCredentialAction) bool {
	return false
}

// mockUpdateConfigStore embeds the interface so unimplemented methods panic if called.
// The test asserts UpdateMCPClientConfig is NOT called when verification fails.
type mockUpdateConfigStore struct {
	configstore.ConfigStore
	updates int
	// stored is the client row a read returns, the one memory was seeded with.
	stored *configstoreTables.TableMCPClient
}

// GetMCPClientByID returns a copy of the stored row, or a row holding only its ID when none was
// seeded.
func (m *mockUpdateConfigStore) GetMCPClientByID(_ context.Context, id string) (*configstoreTables.TableMCPClient, error) {
	if m.stored == nil {
		return &configstoreTables.TableMCPClient{ClientID: id}, nil
	}
	row := *m.stored
	return &row, nil
}

// mcpClientRow is the stored row of config, the fields configstore.MCPClientConfigFromTable reads
// back, for a fake store that holds the client memory was seeded with.
func mcpClientRow(config *schemas.MCPClientConfig) *configstoreTables.TableMCPClient {
	return &configstoreTables.TableMCPClient{
		ClientID:               config.ID,
		Name:                   config.Name,
		EndpointSlug:           config.EndpointSlug,
		IsCodeModeClient:       config.IsCodeModeClient,
		ServerTypeOnSlug:       config.ServerTypeOnSlug,
		ConnectionType:         string(config.ConnectionType),
		ConnectionString:       config.ConnectionString,
		StdioConfig:            config.StdioConfig,
		TLSConfig:              config.TLSConfig,
		AuthType:               string(config.AuthType),
		OauthConfigID:          config.OauthConfigID,
		ToolsToExecute:         config.ToolsToExecute,
		ToolsToAutoExecute:     config.ToolsToAutoExecute,
		PromptsToExpose:        config.PromptsToExpose,
		ResourcesToExpose:      config.ResourcesToExpose,
		Headers:                config.Headers,
		AllowedExtraHeaders:    config.AllowedExtraHeaders,
		IsPingAvailable:        config.IsPingAvailable,
		NeedsSessionStickiness: config.NeedsSessionStickiness,
		RequirePublicTarget:    config.RequirePublicTarget,
		PerUserDiscovery:       config.PerUserDiscovery,
		ToolSyncInterval:       int(config.ToolSyncInterval / time.Second),
		MaxProtocolVersion:     config.MaxProtocolVersion,
		ToolExecutionTimeout:   int(config.ToolExecutionTimeout / time.Second),
		MaxInstructionsLength:  config.MaxInstructionsLength,
		AllowByDefault:         config.AllowByDefault,
		Disabled:               config.Disabled,
		ToolPricing:            config.ToolPricing,
		PerUserHeaderKeys:      config.PerUserHeaderKeys,
		TokenExchange:          config.TokenExchange,
		OpenAPIConfig:          config.OpenAPIConfig,
	}
}

func (m *mockUpdateConfigStore) GetClientConfig(_ context.Context) (*configstore.ClientConfig, error) {
	return nil, nil
}

func (m *mockUpdateConfigStore) UpdateMCPClientConfig(_ context.Context, _ string, _ *configstoreTables.TableMCPClient) error {
	m.updates++
	return nil
}

// GetVirtualKeyMCPConfigsByMCPClientID reports that no virtual key holds a grant of the client.
func (m *mockUpdateConfigStore) GetVirtualKeyMCPConfigsByMCPClientID(context.Context, uint) ([]configstoreTables.TableVirtualKeyMCPConfig, error) {
	return nil, nil
}

// TestUpdateMCPClient_DisabledToEnabled_WithInvalidReplacementHeaders_PreflightRejects: enabling a
// disabled client with replacement headers the upstream rejects answers 422 and writes nothing,
// so the live-store record stays disabled.
func TestUpdateMCPClient_DisabledToEnabled_WithInvalidReplacementHeaders_PreflightRejects(t *testing.T) {
	SetLogger(&mockLogger{})
	plain := func(v string) schemas.SecretVar { return *schemas.NewSecretVar(v) }

	// Existing client is disabled with some stored headers.
	existing := &schemas.MCPClientConfig{
		ID:                "client-1",
		Name:              "Test",
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("https://upstream.example/mcp"),
		AuthType:          schemas.MCPAuthTypeHeaders,
		Disabled:          true,
		Headers:           map[string]schemas.SecretVar{"Authorization": plain("Bearer old")},
		PerUserHeaderKeys: nil,
	}
	store := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
	libtest.MCPClients(t, store, existing)
	cfgStore := &mockUpdateConfigStore{stored: mcpClientRow(existing)}
	store.ConfigStore = cfgStore
	mgr := &fakeMCPManagerVerifyOnly{}
	h := &MCPHandler{store: store, manager: mgr, governanceManager: pricingOverrideTestGovernanceManager{}}

	// Build request body: enable the client and set replacement headers.
	disabled := false
	body, err := json.Marshal(MCPClientUpdateRequest{
		Disabled: &disabled,
		Headers:  map[string]schemas.SecretVar{"Authorization": plain("Bearer new-invalid")},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", existing.ID)
	ctx.Request.SetBody(body)

	// Exercise handler.
	h.updateMCPClient(ctx)

	if code := ctx.Response.StatusCode(); code != fasthttp.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", code, string(ctx.Response.Body()))
	}
	if mgr.verifyCalls != 1 {
		t.Fatalf("expected VerifyMCPClient to run once, got %d", mgr.verifyCalls)
	}
	if auth, ok := mgr.verified.Headers["Authorization"]; !ok || auth.GetValue() != "Bearer new-invalid" || mgr.verified.Disabled {
		t.Fatalf("the check ran on %+v, want the enabled client with the replacement headers", mgr.verified)
	}
	if mgr.reloadCalls != 0 {
		t.Fatalf("expected no ReloadMCPClient when the check fails, got %d", mgr.reloadCalls)
	}
	if cfgStore.updates != 0 {
		t.Fatalf("expected no DB UpdateMCPClientConfig on pre-flight failure, got %d", cfgStore.updates)
	}
	// The handler reads the live-store record, not the fixture it was loaded from.
	live := findMCPClientConfig(store, existing.ID)
	if live == nil {
		t.Fatalf("expected client %s to stay in the live store after rejection", existing.ID)
	}
	if !live.Disabled {
		t.Fatalf("expected the live-store record to remain disabled after rejection, got Disabled=false")
	}
}
