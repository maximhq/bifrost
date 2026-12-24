// This suite covers PreRequestHook's MCP include-tools stamping: how a caller-provided
// x-bf-mcp-include-tools list is pruned against the virtual key's tool grant, and when
// the grant itself is stamped onto the context for downstream injection. The rules under
// test, for both the normal request path and the large-payload branch:
//
//   - A caller include-tools list is always pruned to the grant (it can only narrow,
//     never expand), regardless of the DisableAutoToolInject setting.
//   - When no caller list is present, the grant is stamped if auto-injection is enabled
//     OR an include-clients filter is present — the latter because any explicit MCP
//     filter opts the request into injection downstream even when auto-inject is off.
//   - With no filters and auto-injection disabled, nothing is stamped and no injection
//     occurs.
//   - Deny-all is always an explicit empty list; an unset key means "no filtering" and
//     would expose every available tool.
package governance

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mcpTestVKValue = "sk-bf-mcp-test"

// buildVKForMCPStamping returns an active VK with an openai provider config (so load
// balancing has a provider pool) and an explicit sentry MCP config granting the given
// tools. Passing nil yields a VK with no MCP configs at all, which is semantically
// different from passing an empty slice (an explicit deny-all config for the client).
func buildVKForMCPStamping(tools []string) *configstoreTables.TableVirtualKey {
	vk := buildVirtualKeyWithProviders(
		"vk-mcp-stamp",
		mcpTestVKValue,
		"mcp-stamp-vk",
		[]configstoreTables.TableVirtualKeyProviderConfig{
			buildProviderConfig("openai", []string{"*"}),
		},
	)
	if tools != nil {
		vk.MCPConfigs = []configstoreTables.TableVirtualKeyMCPConfig{
			{
				MCPClient:      configstoreTables.TableMCPClient{ClientID: "client-1", Name: "sentry"},
				ToolsToExecute: tools,
			},
		}
	}
	return vk
}

// newPluginForMCPStamping builds a governance plugin around a single VK with the
// given DisableAutoToolInject setting.
func newPluginForMCPStamping(t testing.TB, vk *configstoreTables.TableVirtualKey, disableAutoToolInject bool) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{
		IsVkMandatory:         boolPtr(false),
		DisableAutoToolInject: boolPtr(disableAutoToolInject),
	}, logger, store, nil, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

// newPreRequestCtx returns a ctx carrying the test VK plus optional caller MCP filters,
// mirroring what lib/ctx.go stamps from the x-bf-mcp-include-tools and
// x-bf-mcp-include-clients request headers.
func newPreRequestCtx(includeTools, includeClients []string) *schemas.BifrostContext {
	// Only the key, on a context carrying the grant every transport installs: these tests exercise
	// PreRequestHook, which is what resolves access.
	ctx := presentCtx(mcpTestVKValue)
	if includeTools != nil {
		ctx.SetValue(schemas.MCPContextKeyIncludeTools, includeTools)
	}
	if includeClients != nil {
		ctx.SetValue(schemas.MCPContextKeyIncludeClients, includeClients)
	}
	return ctx
}

// newChatRequest returns a chat request with the provider already resolved, so
// PreRequestHook's load-balancing step is a no-op and only MCP stamping is exercised.
func newChatRequest() *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o"},
	}
}

// stampedIncludeTools runs PreRequestHook and returns the resulting include-tools ctx
// value (nil when nothing was stamped).
func stampedIncludeTools(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext, req *schemas.BifrostRequest) []string {
	t.Helper()
	require.NoError(t, p.PreRequestHook(ctx, req))
	value := ctx.Value(schemas.MCPContextKeyIncludeTools)
	if value == nil {
		return nil
	}
	tools, ok := value.([]string)
	require.True(t, ok, "include-tools ctx value should be a []string")
	return tools
}

// ============================================================================
// Decision matrix: include-tools present/absent × include-clients present/absent
// × DisableAutoToolInject on/off
// ============================================================================

// Baseline auto-injection: no caller filters, auto-injection enabled. Governance stamps
// the key's full tool grant (every granted tool, client-prefixed) onto the context, and
// downstream injection attaches exactly these tools to the outgoing request.
func TestPreRequestHookMCP_AutoInjectOn_NoFilters_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx := newPreRequestCtx(nil, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools)
}

// The caller filters by client only and sends no include-tools list. Governance still
// stamps the full grant: the grant is the tool-level ceiling, and the client-level
// narrowing is applied downstream where the include-clients filter intersects with it.
func TestPreRequestHookMCP_AutoInjectOn_IncludeClientsOnly_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx := newPreRequestCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools)
}

// The caller sends an include-tools list with one granted and one ungranted tool.
// Governance prunes the list in place instead of replacing it: the granted entry
// survives, the ungranted entry is dropped, and the full grant is NOT stamped over
// the caller's narrower selection.
func TestPreRequestHookMCP_AutoInjectOn_IncludeToolsPresent_Prunes(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx := newPreRequestCtx([]string{"sentry-tool_a", "sentry-tool_c"}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a"}, tools,
		"granted entry survives, ungranted entry is pruned, grant is not re-expanded")
}

// With auto-injection disabled and no caller filters, the request has not opted into
// MCP tools in any way: governance must leave the include-tools key unset so downstream
// injection sees neither filter and skips entirely. This is the contract of the
// DisableAutoToolInject setting.
func TestPreRequestHookMCP_AutoInjectOff_NoFilters_StampsNothing(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx := newPreRequestCtx(nil, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Nil(t, tools, "no filters + auto-inject disabled must leave include-tools unset")
}

// With auto-injection disabled, an include-clients filter still opts the request into
// injection downstream (any explicit MCP filter counts as opt-in). The grant must
// therefore be stamped even though auto-inject is off — left unset, the request would
// be injected with every tool of the included client, bypassing the key's grant.
func TestPreRequestHookMCP_AutoInjectOff_IncludeClientsOnly_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx := newPreRequestCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools,
		"include-clients triggers injection downstream, so the VK ceiling must be stamped")
}

// Pruning is independent of the auto-inject setting: a caller include-tools list is
// narrowed against the grant even when auto-injection is disabled, because the list
// itself opts the request into injection downstream.
func TestPreRequestHookMCP_AutoInjectOff_IncludeToolsPresent_Prunes(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx := newPreRequestCtx([]string{"sentry-tool_b", "sentry-tool_c"}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_b"}, tools)
}

// When the caller sends both filters, the pruned include-tools list is the final value:
// the presence of include-clients must not cause the full grant to overwrite the
// caller's narrower selection. Verified under both DisableAutoToolInject values.
func TestPreRequestHookMCP_BothFilters_PrunedListWins(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableAutoToolInject=%v", disabled), func(t *testing.T) {
			p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), disabled)
			ctx := newPreRequestCtx([]string{"sentry-tool_a"}, []string{"sentry"})

			tools := stampedIncludeTools(t, p, ctx, newChatRequest())
			assert.Equal(t, []string{"sentry-tool_a"}, tools,
				"pruned caller list must not be overwritten by the grant")
		})
	}
}

// ============================================================================
// permit-shape edge cases
// ============================================================================

// A key with no MCP configs at all has an empty effective grant. When include-clients
// opts the request into injection, governance must stamp an explicit empty list
// (deny-all) rather than leave the key unset — an unset key reads downstream as
// "no filtering" and would inject every available tool of the included client.
func TestPreRequestHookMCP_NoGrants_IncludeClients_StampsDenyAll(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping(nil), true)
	ctx := newPreRequestCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	require.NotNil(t, tools, "deny-all must be an empty list, not an unset key")
	assert.Empty(t, tools)
}

// Same deny-all outcome as the no-configs case, but through a different path in
// the include-tools list: here the key has an explicit MCP config for the client whose
// tools list is empty, exercising the ToolsToExecute.IsEmpty guard that skips the
// client without emitting any grant entries.
func TestPreRequestHookMCP_ExplicitEmptyGrant_IncludeClients_StampsDenyAll(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{}), true)
	ctx := newPreRequestCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	require.NotNil(t, tools, "deny-all must be an empty list, not an unset key")
	assert.Empty(t, tools)
}

// An unrestricted ("*") grant is stamped as the client-scoped wildcard "sentry-*",
// which downstream filtering reads as "all tools of this client" — the grant never
// expands to other clients.
func TestPreRequestHookMCP_UnrestrictedGrant_StampsWildcard(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"*"}), false)
	ctx := newPreRequestCtx(nil, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-*"}, tools)
}

// The caller requests a tool of a client the key has no grants for. Pruning drops it
// and stamps an explicit empty list, so the request cannot reach another client's
// tools just by naming them in the header.
func TestPreRequestHookMCP_IncludeToolsForUngrantedClient_PrunesToDenyAll(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a"}), false)
	ctx := newPreRequestCtx([]string{"github-list_repos"}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	require.NotNil(t, tools)
	assert.Empty(t, tools)
}

// An empty x-bf-mcp-include-tools header value reaches ctx as [""] (see lib/ctx.go).
// Pruning drops the empty entry and stamps deny-all: a caller can suppress tool
// injection for a single request, but cannot gain access through the empty value.
func TestPreRequestHookMCP_EmptyIncludeToolsHeader_DenyAll(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx := newPreRequestCtx([]string{""}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	require.NotNil(t, tools)
	assert.Empty(t, tools)
}

// ============================================================================
// Paths that must NOT stamp
// ============================================================================

// Without a virtual key on ctx (and no routing rules configured), PreRequestHook
// returns before any MCP handling: there is no access to enforce, so caller filters
// pass through untouched for downstream layers to interpret.
func TestPreRequestHookMCP_NoVirtualKey_NoStamping(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a"}), false)
	ctx := emptyCtx()
	ctx.SetValue(schemas.MCPContextKeyIncludeClients, []string{"sentry"})

	require.NoError(t, p.PreRequestHook(ctx, newChatRequest()))
	assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
}

// An inactive key is treated as absent: PreRequestHook returns before MCP handling
// and stamps nothing.
func TestPreRequestHookMCP_InactiveVK_NoStamping(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"tool_a"})
	inactive := false
	vk.IsActive = &inactive
	p := newPluginForMCPStamping(t, vk, false)
	ctx := newPreRequestCtx(nil, []string{"sentry"})

	require.NoError(t, p.PreRequestHook(ctx, newChatRequest()))
	assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
}

// Passthrough request types skip governance entirely, including MCP stamping.
func TestPreRequestHookMCP_PassthroughRequest_NoStamping(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a"}), false)
	ctx := newPreRequestCtx(nil, []string{"sentry"})
	req := &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest}

	require.NoError(t, p.PreRequestHook(ctx, req))
	assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
}

// ============================================================================
// Large-payload branch (runPreRequestRouting) applies the same stamping rules
// ============================================================================

// newLargePayloadCtx returns a ctx that routes PreRequestHook through its large-payload
// branch: the body streams to the provider unparsed, so the model comes from
// LargePayloadMetadata instead of the request. The metadata pointer is returned so
// tests can assert the routed model is propagated (the streaming body rewriter
// consumes metadata.Model when rewriting the body prefix).
func newLargePayloadCtx(includeTools, includeClients []string) (*schemas.BifrostContext, *schemas.LargePayloadMetadata) {
	ctx := newPreRequestCtx(includeTools, includeClients)
	metadata := &schemas.LargePayloadMetadata{Model: "openai/gpt-4o"}
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, metadata)
	return ctx, metadata
}

// Large-payload counterpart of the include-clients opt-in case: with auto-injection
// disabled, the grant must still be stamped because include-clients triggers injection
// downstream. The provider-prefixed model must survive routing unchanged.
func TestPreRequestHookMCP_LargePayload_AutoInjectOff_IncludeClients_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx, metadata := newLargePayloadCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// Large-payload counterpart of the baseline auto-injection case: no caller filters,
// auto-injection enabled, full grant stamped.
func TestPreRequestHookMCP_LargePayload_AutoInjectOn_NoFilters_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx, metadata := newLargePayloadCtx(nil, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// Large-payload counterpart of the include-clients-only case with auto-injection
// enabled: the full grant is stamped as the tool-level ceiling.
func TestPreRequestHookMCP_LargePayload_AutoInjectOn_IncludeClientsOnly_StampsGrant(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx, metadata := newLargePayloadCtx(nil, []string{"sentry"})

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a", "sentry-tool_b"}, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// Large-payload pruning with auto-injection disabled: the caller's include-tools list
// is narrowed against the grant — the toggle never disables grant enforcement.
func TestPreRequestHookMCP_LargePayload_AutoInjectOff_IncludeToolsPresent_Prunes(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx, metadata := newLargePayloadCtx([]string{"sentry-tool_a", "sentry-tool_c"}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a"}, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// Large-payload pruning with auto-injection enabled: granted entries survive,
// ungranted entries are dropped, and the grant is not re-stamped over the caller's
// narrower selection.
func TestPreRequestHookMCP_LargePayload_IncludeToolsPresent_Prunes(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), false)
	ctx, metadata := newLargePayloadCtx([]string{"sentry-tool_a", "sentry-tool_c"}, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Equal(t, []string{"sentry-tool_a"}, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// Large-payload counterpart of the both-filters case: the pruned include-tools list is
// the final value and is not overwritten by the grant. Verified under both
// DisableAutoToolInject values.
func TestPreRequestHookMCP_LargePayload_BothFilters_PrunedListWins(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableAutoToolInject=%v", disabled), func(t *testing.T) {
			p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), disabled)
			ctx, metadata := newLargePayloadCtx([]string{"sentry-tool_a"}, []string{"sentry"})

			tools := stampedIncludeTools(t, p, ctx, newChatRequest())
			assert.Equal(t, []string{"sentry-tool_a"}, tools,
				"pruned caller list must not be overwritten by the grant")
			assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
		})
	}
}

// Large-payload counterpart of the disabled-toggle baseline: no filters and
// auto-injection disabled leaves the include-tools key unset, so downstream injection
// is skipped entirely.
func TestPreRequestHookMCP_LargePayload_AutoInjectOff_NoFilters_StampsNothing(t *testing.T) {
	p := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"tool_a", "tool_b"}), true)
	ctx, metadata := newLargePayloadCtx(nil, nil)

	tools := stampedIncludeTools(t, p, ctx, newChatRequest())
	assert.Nil(t, tools)
	assert.Equal(t, "openai/gpt-4o", metadata.Model, "provider-prefixed model must survive routing unchanged")
}

// mcpToolCall is a tool-execution request for toolName, the shape PreMCPHook gates on.
func mcpToolCall(toolName string) *schemas.BifrostMCPRequest {
	return &schemas.BifrostMCPRequest{
		RequestType: schemas.MCPRequestTypeChatToolCall,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName},
		},
	}
}

// Executing a tool is gated on the request's access, not on the credential it presented. Whether the
// caller may be here at all was settled by evaluation, which reads it off the grant; this step asks only
// about the tool being executed now, which is the one thing evaluation cannot have checked: the tools it
// sees are the ones already injected into the request.
func TestPreMCPHookGatesTheToolOnAccess(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})

	t.Run("a tool the access grants is executed", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)

		_, shortCircuit, err := plugin.PreMCPHook(newPreRequestCtx(nil, nil), mcpToolCall("sentry-read_file"))

		require.NoError(t, err)
		assert.Nil(t, shortCircuit)
	})

	t.Run("a tool it does not grant is refused, naming what refused", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)

		_, shortCircuit, err := plugin.PreMCPHook(newPreRequestCtx(nil, nil), mcpToolCall("sentry-delete_project"))

		require.NoError(t, err)
		require.NotNil(t, shortCircuit)
		require.NotNil(t, shortCircuit.Error.Type)
		assert.Equal(t, string(DecisionMCPToolBlocked), *shortCircuit.Error.Type)
		assert.Contains(t, shortCircuit.Error.Error.Message, "sentry-delete_project")
		assert.Contains(t, shortCircuit.Error.Error.Message, vk.Name,
			"a refusal has to name what refused, whatever kind of grant it was")
	})

	t.Run("a request that presented nothing may execute any tool", func(t *testing.T) {
		// It carries no access, which is unrestricted, so no tool check refuses it.
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := emptyCtx()

		_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall("any-client-any_tool"))

		require.NoError(t, err)
		assert.Nil(t, shortCircuit)
	})

	t.Run("a credential that resolves to nothing is refused by evaluation", func(t *testing.T) {
		// Not by a second read of the credential: that would answer a question the grant already settled,
		// from a source that could disagree with it.
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := presentCtx("sk-bf-revoked")

		_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall("sentry-read_file"))

		require.NoError(t, err)
		require.NotNil(t, shortCircuit)
		require.NotNil(t, shortCircuit.Error.Type)
		assert.Equal(t, string(DecisionAccessNotFound), *shortCircuit.Error.Type)
	})
}

// Codemode meta-tools are not in any grant's tool list, but their discovery side enumerates tools
// through the request context, so PreMCPHook has to scope that context to the grant before letting
// them run.
func TestPreMCPHookScopesCodemodeDiscoveryToAccess(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})

	for _, metaTool := range []string{"listToolFiles", "readToolFile", "getToolDocs"} {
		t.Run(metaTool+" stamps the grant when the caller sent no filter", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, vk, nil)
			ctx := newPreRequestCtx(nil, nil)

			_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall(metaTool))

			require.NoError(t, err)
			assert.Nil(t, shortCircuit, "codemode meta-tools are not refused")
			assert.Equal(t, []string{"sentry-read_file"}, ctx.Value(schemas.MCPContextKeyIncludeTools))
		})
	}

	t.Run("a caller filter is narrowed to the grant, never widened", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := newPreRequestCtx([]string{"sentry-read_file", "sentry-delete_project", "other-*"}, nil)

		_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall("listToolFiles"))

		require.NoError(t, err)
		assert.Nil(t, shortCircuit)
		assert.Equal(t, []string{"sentry-read_file"}, ctx.Value(schemas.MCPContextKeyIncludeTools))
	})

	t.Run("a request that presented nothing stays unrestricted", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, vk, nil)
		ctx := emptyCtx()

		_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall("listToolFiles"))

		require.NoError(t, err)
		assert.Nil(t, shortCircuit)
		assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
	})
}

// TestPreMCPHookEvaluatesCodemodeToolsLikeAnyTool pins that a caller who may not use tools at all is
// refused a codemode meta-tool too. They skipped evaluation, so an inactive or expired key, a credential
// that resolves to nothing, or no credential where one is required could still list and read the tool
// stubs on the execute endpoint, though every tool call the code made would then be refused.
func TestPreMCPHookEvaluatesCodemodeToolsLikeAnyTool(t *testing.T) {
	refusal := func(t *testing.T, plugin *GovernancePlugin, ctx *schemas.BifrostContext) *schemas.BifrostError {
		t.Helper()
		_, shortCircuit, err := plugin.PreMCPHook(ctx, mcpToolCall("listToolFiles"))
		require.NoError(t, err)
		require.NotNil(t, shortCircuit, "the meta-tool is refused")
		require.NotNil(t, shortCircuit.Error)
		require.NotNil(t, shortCircuit.Error.Type)
		return shortCircuit.Error
	}

	t.Run("an inactive key", func(t *testing.T) {
		vk := buildVKForMCPStamping([]string{"read_file"})
		inactive := false
		vk.IsActive = &inactive
		bifrostErr := refusal(t, newAccessTestPlugin(t, vk, nil), newPreRequestCtx(nil, nil))
		assert.Equal(t, string(DecisionAccessBlocked), *bifrostErr.Type)
		assert.Contains(t, bifrostErr.Error.Message, "virtual key is inactive")
	})

	t.Run("an expired key", func(t *testing.T) {
		vk := buildVKForMCPStamping([]string{"read_file"})
		past := time.Now().UTC().Add(-time.Second)
		vk.ExpiresAt = &past
		bifrostErr := refusal(t, newAccessTestPlugin(t, vk, nil), newPreRequestCtx(nil, nil))
		assert.Equal(t, string(DecisionAccessBlocked), *bifrostErr.Type)
	})

	t.Run("no credential where one is required", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
		plugin.cfgMutex.Lock()
		plugin.isVkMandatory = boolPtr(true)
		plugin.cfgMutex.Unlock()
		bifrostErr := refusal(t, plugin, emptyCtx())
		assert.Equal(t, "virtual_key_required", *bifrostErr.Type)
	})

	t.Run("a credential that resolves to nothing", func(t *testing.T) {
		plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
		bifrostErr := refusal(t, plugin, presentCtx("sk-bf-revoked"))
		assert.Equal(t, string(DecisionAccessNotFound), *bifrostErr.Type)
	})

	t.Run("a context carrying no grant at all", func(t *testing.T) {
		// The HTTP transport installs a grant on every request; a caller of the Go API may not.
		plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
		bifrostErr := refusal(t, plugin, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
		assert.Equal(t, string(DecisionAccessUnresolved), *bifrostErr.Type)
	})
}

// ============================================================================
// The four inputs together: a client allowed by default, an explicit VK config for another,
// and both caller headers.
// ============================================================================

// newPluginForMCPStampingWithDefaults is newPluginForMCPStamping with the given clients allowed
// by default, keyed by client id.
func newPluginForMCPStampingWithDefaults(t *testing.T, vk *configstoreTables.TableVirtualKey, allowedByDefault map[string]string) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &mockInMemoryStore{allowedByDefaultClients: allowedByDefault})
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{
		IsVkMandatory:         boolPtr(false),
		DisableAutoToolInject: boolPtr(false),
	}, logger, store, nil, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

// A client allowed by default joins the stamped grant after the key's own configs, as a whole-client
// wildcard. An include-clients header does not change what is stamped: the grant is the tool-level
// ceiling, and the client-level narrowing is applied downstream where the header intersects it.
func TestPreRequestHookMCP_AllowedByDefault_JoinsTheGrantAfterExplicitConfigs(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	defaults := map[string]string{"client-2": "youtube"}

	t.Run("no filters", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, []string{"sentry-read_file", "youtube-*"}, stampedIncludeTools(t, p, newPreRequestCtx(nil, nil), newChatRequest()))
	})

	t.Run("include-clients only", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, []string{"sentry-read_file", "youtube-*"}, stampedIncludeTools(t, p, newPreRequestCtx(nil, []string{"youtube"}), newChatRequest()))
	})
}

// A caller include-tools list is narrowed to the grant across both kinds of client at once: a
// specific tool of the default-allowed client survives, a wildcard for it survives as a wildcard, a
// wildcard for the explicitly configured client is replaced by that config's tools, and an entry
// the key does not grant is dropped. An include-clients header alongside changes none of this.
func TestPreRequestHookMCP_AllowedByDefault_IncludeToolsNarrowsAcrossBothKinds(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	defaults := map[string]string{"client-2": "youtube"}
	requested := []string{"youtube-search", "youtube-*", "sentry-*", "sentry-write_file", "github-*"}
	want := []string{"youtube-search", "youtube-*", "sentry-read_file"}

	t.Run("include-tools only", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, want, stampedIncludeTools(t, p, newPreRequestCtx(requested, nil), newChatRequest()))
	})

	t.Run("both headers", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, want, stampedIncludeTools(t, p, newPreRequestCtx(requested, []string{"youtube"}), newChatRequest()))
	})
}

// An explicit deny-all config for a client allowed by default is the key's decision and is never
// reopened by the default, whether the grant is stamped whole or a caller asks for the client.
func TestPreRequestHookMCP_ExplicitEmptyConfigBeatsAllowedByDefault(t *testing.T) {
	vk := buildVKForMCPStamping(nil)
	vk.MCPConfigs = []configstoreTables.TableVirtualKeyMCPConfig{{
		MCPClient:      configstoreTables.TableMCPClient{ClientID: "client-2", Name: "youtube"},
		ToolsToExecute: []string{},
	}}
	defaults := map[string]string{"client-2": "youtube"}

	t.Run("no filters stamps deny-all", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, []string{}, stampedIncludeTools(t, p, newPreRequestCtx(nil, nil), newChatRequest()))
	})

	t.Run("a caller wildcard for the client prunes to deny-all", func(t *testing.T) {
		p := newPluginForMCPStampingWithDefaults(t, vk, defaults)
		assert.Equal(t, []string{}, stampedIncludeTools(t, p, newPreRequestCtx([]string{"youtube-*"}, []string{"youtube"}), newChatRequest()))
	})
}

// A prompt or resource read is evaluated like a tool call (a credential that resolves to nothing is
// refused) but not checked against the tool allow-list: core only routes it to servers the access reaches.
func TestPreMCPHookEvaluatesPromptAndResourceReads(t *testing.T) {
	vk := buildVKForMCPStamping([]string{"read_file"})
	reads := map[string]*schemas.BifrostMCPRequest{
		"prompt":   {RequestType: schemas.MCPRequestTypeGetPrompt, ClientName: "sentry", BifrostMCPGetPromptRequest: &schemas.BifrostMCPGetPromptRequest{Name: "sentry-triage"}},
		"resource": {RequestType: schemas.MCPRequestTypeReadResource, ClientName: "sentry", BifrostMCPReadResourceRequest: &schemas.BifrostMCPReadResourceRequest{URI: "sentry://issues/1"}},
	}
	for name, req := range reads {
		t.Run(name, func(t *testing.T) {
			plugin := newAccessTestPlugin(t, vk, nil)
			ctx := newPreRequestCtx(nil, nil)
			_, shortCircuit, err := plugin.PreMCPHook(ctx, req)
			require.NoError(t, err)
			assert.Nil(t, shortCircuit, "a granted caller's read is not refused by the tool allow-list")
			// Core checks the server it picked against this list after the hooks, so a direct read
			// is held to the grant exactly as /mcp, which stamps it before core, is.
			assert.Equal(t, []string{"sentry-read_file"}, ctx.Value(schemas.MCPContextKeyIncludeTools), "the read stamps the grant's tool list")

			_, shortCircuit, err = plugin.PreMCPHook(presentCtx("sk-bf-revoked"), req)
			require.NoError(t, err)
			require.NotNil(t, shortCircuit, "an unresolvable credential is refused by evaluation")
			assert.Equal(t, string(DecisionAccessNotFound), *shortCircuit.Error.Type)
		})
	}
}

// newDirectKeyStampingPlugin is newPluginForMCPStamping with a credential required on every
// request when mandatory is true.
func newDirectKeyStampingPlugin(t testing.TB, mandatory bool) *GovernancePlugin {
	t.Helper()
	plugin := newPluginForMCPStamping(t, buildVKForMCPStamping([]string{"read_file"}), false)
	plugin.cfgMutex.Lock()
	plugin.isVkMandatory = new(mandatory)
	plugin.cfgMutex.Unlock()
	return plugin
}

// directKeyRequestCtx is a request context whose only credential is a direct provider key.
func directKeyRequestCtx() *schemas.BifrostContext {
	ctx := emptyCtx()
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct", Value: *schemas.NewSecretVar("sk-provider")})
	return ctx
}

// A model call admitted on a direct key alone, where a credential is required, would
// have every tool its loop attaches refused when it runs, because a tool call needs a
// virtual key or a signed-in caller. So no tool is attached to it: the hook stamps an
// empty include-tools list.
func TestPreRequestHook_DirectKeyOnlyModelCallGetsNoTools(t *testing.T) {
	p := newDirectKeyStampingPlugin(t, true)
	ctx := directKeyRequestCtx()
	require.NoError(t, p.PreRequestHook(ctx, newChatRequest()))
	tools, ok := ctx.Value(schemas.MCPContextKeyIncludeTools).([]string)
	require.True(t, ok, "an include-tools list must be stamped for a direct-key-only model call")
	assert.Empty(t, tools)
}

// Where no credential is required, a direct-key model call is stamped nothing, as any
// key-less request; and a virtual key still gets its own tool grant.
func TestPreRequestHook_DirectKeyStampingUnchangedElsewhere(t *testing.T) {
	t.Run("auth optional", func(t *testing.T) {
		p := newDirectKeyStampingPlugin(t, false)
		ctx := directKeyRequestCtx()
		require.NoError(t, p.PreRequestHook(ctx, newChatRequest()))
		assert.Nil(t, ctx.Value(schemas.MCPContextKeyIncludeTools))
	})
	t.Run("virtual key with auth required", func(t *testing.T) {
		p := newDirectKeyStampingPlugin(t, true)
		ctx := newPreRequestCtx(nil, nil)
		require.NoError(t, p.PreRequestHook(ctx, newChatRequest()))
		tools, ok := ctx.Value(schemas.MCPContextKeyIncludeTools).([]string)
		require.True(t, ok)
		assert.NotEmpty(t, tools)
	})
}

// An MCP tool call runs on the credentials stored for the MCP client, never on a direct
// key, so where a credential is required a direct key alone is refused with 401 before
// the tool runs. A virtual key is still served, and with auth optional the direct-key
// call is unrestricted as before.
func TestPreMCPHook_DirectKeyIsNotACallerCredential(t *testing.T) {
	t.Run("direct key alone with auth required", func(t *testing.T) {
		p := newDirectKeyStampingPlugin(t, true)
		_, short, err := p.PreMCPHook(directKeyRequestCtx(), mcpToolCallRequest("local", "local-read"))
		require.NoError(t, err)
		require.NotNil(t, short, "a direct key alone must not run a tool when a credential is required")
		require.NotNil(t, short.Error)
		require.NotNil(t, short.Error.StatusCode)
		assert.Equal(t, 401, *short.Error.StatusCode)
	})
	t.Run("direct key alone with auth optional", func(t *testing.T) {
		p := newDirectKeyStampingPlugin(t, false)
		_, short, err := p.PreMCPHook(directKeyRequestCtx(), mcpToolCallRequest("local", "local-read"))
		require.NoError(t, err)
		assert.Nil(t, short)
	})
}

// BenchmarkPreRequestHookCallerCredential measures PreRequestHook on the paths the caller
// credential rule touches: a direct key where a credential is required (stamps the empty
// include-tools list), a direct key where none is required, and a virtual key.
func BenchmarkPreRequestHookCallerCredential(b *testing.B) {
	cases := []struct {
		name      string
		mandatory bool
		ctx       func() *schemas.BifrostContext
	}{
		{"direct key, auth required", true, directKeyRequestCtx},
		{"direct key, auth optional", false, directKeyRequestCtx},
		{"virtual key, auth required", true, func() *schemas.BifrostContext { return newPreRequestCtx(nil, nil) }},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			p := newDirectKeyStampingPlugin(b, tc.mandatory)
			req := newChatRequest()
			b.ReportAllocs()
			// The context is built in the loop because the hook writes to it; that cost is the same
			// with and without the rule, so a difference between two runs is the hook's.
			for b.Loop() {
				ctx := tc.ctx()
				if err := p.PreRequestHook(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
