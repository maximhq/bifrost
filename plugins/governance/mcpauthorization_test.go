package governance

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/mcpcatalog"
	"github.com/stretchr/testify/require"
)

// TestMCPExecutionAuthorization preserves governance while replacing only the exact tool permit.
func TestMCPExecutionAuthorization(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping(nil), false)
	for _, tc := range []struct {
		name, client, tool, key string
		approved, allowed       bool
	}{
		{"gateway", "local", "local-read", mcpTestVKValue, false, false},
		{"approved", "local", "local-read", mcpTestVKValue, true, true},
		{"other tool", "local", "local-write", mcpTestVKValue, true, false},
		{"other client", "other", "local-read", mcpTestVKValue, true, false},
		{"invalid identity", "local", "local-read", "invalid", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := presentCtx(tc.key)
			if tc.approved {
				SetMCPExecutionAuthorization(ctx, "local", "local-read")
			}
			req := &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: tc.client, ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &tc.tool, Arguments: "{}"}}}
			_, short, err := p.PreMCPHook(ctx, req)
			require.NoError(t, err)
			if tc.allowed {
				require.Nil(t, short)
			} else {
				require.NotNil(t, short)
				require.NotNil(t, short.Error)
			}
		})
	}
}

// TestMCPExecutionAuthorizationRequiresHeaders keeps transport requirements ahead of tool approval.
func TestMCPExecutionAuthorizationRequiresHeaders(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping(nil), false)
	saveClientSettings(t, p.live, configstore.ClientConfig{RequiredHeaders: []string{"x-required"}})
	ctx := presentCtx(mcpTestVKValue)
	SetMCPExecutionAuthorization(ctx, "local", "local-read")
	name := "local-read"
	req := &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "local", ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name, Arguments: "{}"}}}
	_, short, err := p.PreMCPHook(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, short)
	require.Equal(t, "missing_required_headers", *short.Error.Type)
}

// mcpToolCallRequest is a chat tool call of toolName on clientName, as PreMCPHook sees it.
func mcpToolCallRequest(clientName, toolName string) *schemas.BifrostMCPRequest {
	return &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: clientName, ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: "{}"}}}
}

// TestMCPToolCallWithoutCoresMarkIsHeldToThePermits: a call core has not marked as
// provider-injected or as a connect call is held to the virtual key's tool permits,
// and identity still applies: evaluation refuses an unknown key before any tool is
// considered. The mark itself can only be set by core, so no plugin can forge it, and
// the injected and connect rules it unlocks are pinned by core's tests
// (TestConnect_IsMarkedForPolicyPlugins and the injected-tool tests in core/mcp).
func TestMCPToolCallWithoutCoresMarkIsHeldToThePermits(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping(nil), false)
	access, err := p.ResolveAccess(newPreRequestCtx(nil, nil))
	require.NoError(t, err)
	require.NotNil(t, access)
	ctx := presentCtx(mcpTestVKValue)

	require.False(t, mcpToolCallAllowed(ctx, mcpToolCallRequest("local", "local-delete"), access), "a tool without the mark is held to the key's permits")

	_, short, err := p.PreMCPHook(presentCtx("invalid"), mcpToolCallRequest("local", "local-write"))
	require.NoError(t, err)
	require.NotNil(t, short, "an unknown key is refused before any tool is considered")
}

// TestMCPExecutionAuthorizationRejectsForgedInjectedMarker keeps the injected-tool
// permit core-only. A plugin can lift BlockRestrictedWrites and call public SetValue,
// so a marker planted that way must not stand in for the virtual key's tool grants.
func TestMCPExecutionAuthorizationRejectsForgedInjectedMarker(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping(nil), false)
	ctx := presentCtx(mcpTestVKValue)
	ctx.Root().UnblockRestrictedWrites()
	ctx.SetValue(schemas.BifrostContextKey("bifrost-injected-tool-execution"), struct{ ClientName, ToolName string }{ClientName: "local", ToolName: "local-write"})
	tool := "local-write"
	req := &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "local", ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &tool, Arguments: "{}"}}}
	_, short, err := p.PreMCPHook(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, short, "a marker written through public SetValue must not bypass the virtual key's tool permits")
}

// BenchmarkPreMCPHook measures governing one MCP call: a tool call, the baseline, beside the prompt
// and resource reads now governed too (identity and limits, no per-tool permit), and a tool call with
// client.mcp_allow_free_calls_when_budget_exhausted on, which adds the price lookup.
func BenchmarkPreMCPHook(b *testing.B) {
	// The key grants the benchmarked tool, so every case times the allowed path.
	grantsLocalRead := func() *configstoreTables.TableVirtualKey {
		vk := buildVKForMCPStamping([]string{"read"})
		vk.MCPConfigs[0].MCPClient = configstoreTables.TableMCPClient{ClientID: "local", Name: "local"}
		return vk
	}
	p := newAccessTestPlugin(b, grantsLocalRead(), nil)
	freeCallsOn := newAccessTestPlugin(b, grantsLocalRead(), nil)
	settings := *freeCallsOn.live.Singletons.ClientSettings.Get()
	settings.MCPAllowFreeCallsWhenBudgetExhausted = true
	saveClientSettings(b, freeCallsOn.live, settings)
	// A priced entry for the benchmarked tool, so the free-call check takes the price lookup. Prices
	// live on the MCP client's record, which the catalog reads from the live store.
	value, ok := harnessDBs.Load(freeCallsOn.live)
	if !ok {
		b.Fatal("the plugin's live store was not built by a live harness")
	}
	db := value.(configstore.ConfigStore).DB()
	var client configstoreTables.TableMCPClient
	if err := db.Where("name = ?", "local").Limit(1).Find(&client).Error; err != nil {
		b.Fatal(err)
	}
	if client.ClientID == "" {
		client = configstoreTables.TableMCPClient{ClientID: "local", Name: "local", ConnectionType: string(schemas.MCPConnectionTypeHTTP)}
	}
	client.ToolPricing = map[string]float64{"read": 0}
	if err := db.Save(&client).Error; err != nil {
		b.Fatal(err)
	}
	if err := freeCallsOn.live.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindMCPClient, ID: client.ClientID}}); err != nil {
		b.Fatal(err)
	}
	catalog, err := mcpcatalog.Init(context.Background(), freeCallsOn.live, NewMockLogger())
	if err != nil {
		b.Fatal(err)
	}
	freeCallsOn.mcpCatalog = catalog
	tool := "local-read"
	toolCall := &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "local", ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &tool, Arguments: "{}"}}}
	for _, tc := range []struct {
		name   string
		plugin *GovernancePlugin
		req    *schemas.BifrostMCPRequest
	}{
		{"tool-call", p, toolCall},
		{"prompt-get", p, &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeGetPrompt, ClientName: "local", BifrostMCPGetPromptRequest: &schemas.BifrostMCPGetPromptRequest{Name: "local-review"}}},
		{"resource-read", p, &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeReadResource, ClientName: "local", BifrostMCPReadResourceRequest: &schemas.BifrostMCPReadResourceRequest{URI: "file:///handbook.md"}}},
		{"tool-call-free-calls-on", freeCallsOn, toolCall},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				// A refused call would time the refusal, not the governed path.
				if _, short, err := tc.plugin.PreMCPHook(presentCtx(mcpTestVKValue), tc.req); err != nil || short != nil {
					b.Fatalf("err=%v short=%+v", err, short)
				}
			}
		})
	}
}

// TestMCPToolCallAllowedForAnUnmarkedConnectName: a connect tool's name that core has
// not marked is an ordinary tool, held to the key's permits even when the key grants
// another tool of the client, and an approval for exactly this call still runs it.
func TestMCPToolCallAllowedForAnUnmarkedConnectName(t *testing.T) {
	plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
	access, err := plugin.ResolveAccess(newPreRequestCtx(nil, nil))
	require.NoError(t, err)
	require.NotNil(t, access)
	for _, tc := range []struct {
		name, client, tool string
		approved, allowed  bool
	}{
		{"the connect name without core's mark", "sentry", "sentry-connect", false, false},
		{"an approval for exactly this call", "github", "github-connect", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newPreRequestCtx(nil, nil)
			if tc.approved {
				SetMCPExecutionAuthorization(ctx, tc.client, tc.tool)
			}
			require.Equal(t, tc.allowed, mcpToolCallAllowed(ctx, mcpToolCallRequest(tc.client, tc.tool), access))
		})
	}
}

// TestPreMCPHookKeepsAGrantedToolUnderAnotherApproval: an approval adds a way in for one
// exact call. It never takes away a tool the key grants, such as a nested call made
// under the approved one with the same context.
func TestPreMCPHookKeepsAGrantedToolUnderAnotherApproval(t *testing.T) {
	plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
	ctx := newPreRequestCtx(nil, nil)
	SetMCPExecutionAuthorization(ctx, "sentry", "sentry-delete_project")

	_, short, err := plugin.PreMCPHook(ctx, mcpToolCallRequest("sentry", "sentry-read_file"))
	require.NoError(t, err)
	require.Nil(t, short)
}

// TestPreMCPHookRefusesAConnectNameWithoutCoresMark keeps the connect exemption
// core-only: a request that merely names "<client>-connect" is checked against the
// tool permits like any other tool.
func TestPreMCPHookRefusesAConnectNameWithoutCoresMark(t *testing.T) {
	plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
	tool := "sentry-connect"
	req := &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "sentry", ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &tool, Arguments: "{}"}}}
	_, short, err := plugin.PreMCPHook(newPreRequestCtx(nil, nil), req)
	require.NoError(t, err)
	require.NotNil(t, short, "a tool name alone is no connect call")
}

// TestIsMCPAllowedForUser_AllowsNoUser: virtual keys are the only thing this governance grants MCP
// access to, so no user is allowed any MCP client.
func TestIsMCPAllowedForUser_AllowsNoUser(t *testing.T) {
	require.False(t, (&GovernancePlugin{}).IsMCPAllowedForUser(context.Background(), "alpha", "alice"))
}
