package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// policyTestPlugin returns a logging plugin over client settings with disableContentLogging and
// retainContent; a nil one is left unset.
func policyTestPlugin(t testing.TB, disableContentLogging, retainContent *bool, objectStorageEnabled bool) *LoggerPlugin {
	t.Helper()
	return &LoggerPlugin{
		live: livestoretest.WithClientSettings(t, configstore.ClientConfig{
			DisableContentLogging:        disableContentLogging != nil && *disableContentLogging,
			RetainContentInObjectStorage: retainContent != nil && *retainContent,
		}),
		objectStorageEnabled: objectStorageEnabled,
		logger:               testLogger{},
	}
}

func policyCtx(overridesAllowed bool, values map[schemas.BifrostContextKey]bool) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	if overridesAllowed {
		ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestStorageOverride, true)
	}
	for k, v := range values {
		ctx.SetValue(k, v)
	}
	return ctx
}

func boolPtr(b bool) *bool { return &b }

func TestResolveContentPolicyDefaults(t *testing.T) {
	p := policyTestPlugin(t, nil, nil, true)

	policy := p.resolveContentPolicy(policyCtx(false, nil))
	assert.True(t, policy.storeContent)
	assert.False(t, policy.hidden)
	assert.True(t, policy.visible())

	// Nil context falls back to static config.
	policy = p.resolveContentPolicy(nil)
	assert.True(t, policy.storeContent)
	assert.False(t, policy.hidden)
}

func TestResolveContentPolicyStaticDisable(t *testing.T) {
	p := policyTestPlugin(t, boolPtr(true), nil, true)

	// Retention off: content is dropped entirely.
	policy := p.resolveContentPolicy(policyCtx(false, nil))
	assert.False(t, policy.storeContent)
	assert.False(t, policy.hidden)
	assert.False(t, policy.visible())

	// Per-request header re-enables content when overrides are allowed.
	policy = p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
		schemas.BifrostContextKeyDisableContentLogging: false,
	}))
	assert.True(t, policy.storeContent)
	assert.False(t, policy.hidden)
}

// The virtual key's decision (stamped by governance) sits between the client flag and the
// per-request header: it overrides the client flag in both directions, and the header, when the
// deployment allows per-request overrides at all, still has the final word.
func TestResolveContentPolicyVirtualKeyOverridesClientFlag(t *testing.T) {
	t.Run("key forces content off while the client flag is on", func(t *testing.T) {
		p := policyTestPlugin(t, nil, nil, true)
		policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: true,
		}))
		assert.False(t, policy.storeContent)
		assert.False(t, policy.visible())
	})

	t.Run("key forces content on while the client flag is off", func(t *testing.T) {
		p := policyTestPlugin(t, boolPtr(true), nil, true)
		policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: false,
		}))
		assert.True(t, policy.storeContent)
		assert.True(t, policy.visible())
	})

	t.Run("key decision does not need the per-request override gate", func(t *testing.T) {
		// The header is caller input and is gated; the key's decision is admin configuration
		// and applies whether or not callers may override anything.
		p := policyTestPlugin(t, nil, nil, true)
		policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: true,
		}))
		assert.False(t, policy.storeContent)
	})

	t.Run("header still wins over the key when overrides are allowed", func(t *testing.T) {
		p := policyTestPlugin(t, nil, nil, true)
		policy := p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: true,
			schemas.BifrostContextKeyDisableContentLogging:           false,
		}))
		assert.True(t, policy.storeContent, "an allowed header re-enables content the key turned off")

		policy = p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: false,
			schemas.BifrostContextKeyDisableContentLogging:           true,
		}))
		assert.False(t, policy.storeContent, "an allowed header disables content the key turned on")
	})

	t.Run("header is ignored over the key when overrides are not allowed", func(t *testing.T) {
		p := policyTestPlugin(t, nil, nil, true)
		policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: true,
			schemas.BifrostContextKeyDisableContentLogging:           false,
		}))
		assert.False(t, policy.storeContent, "without the gate the header cannot undo the key")
	})

	t.Run("key forcing content off with retention on stores hidden", func(t *testing.T) {
		p := policyTestPlugin(t, nil, boolPtr(true), true)
		policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
			schemas.BifrostContextKeyGovernanceDisableContentLogging: true,
		}))
		assert.True(t, policy.storeContent)
		assert.True(t, policy.hidden)
		assert.False(t, policy.visible())
	})
}

// The log store resolves every content-logging layer through the shared tiers, not the virtual key
// alone: a higher org layer outranks the key in both directions, and peers in the credential tier
// resolve with any "off" winning.
func TestResolveContentPolicyFollowsLayerTiers(t *testing.T) {
	type stamp struct {
		layer    schemas.BifrostContextKey
		disabled bool
	}
	for _, tc := range []struct {
		name       string
		clientOff  bool
		stamps     []stamp
		wantStored bool
	}{
		{
			name:      "team off outranks a key that turns content on",
			clientOff: false,
			stamps: []stamp{
				{schemas.BifrostContextKeyTeamDisableContentLogging, true},
				{schemas.BifrostContextKeyGovernanceDisableContentLogging, false},
			},
			wantStored: false,
		},
		{
			name:      "business unit on outranks a key that turns content off",
			clientOff: false,
			stamps: []stamp{
				{schemas.BifrostContextKeyBusinessUnitDisableContentLogging, false},
				{schemas.BifrostContextKeyGovernanceDisableContentLogging, true},
			},
			wantStored: true,
		},
		{
			name:      "a provider key off beats a virtual key on in the same tier",
			clientOff: false,
			stamps: []stamp{
				{schemas.BifrostContextKeyGovernanceDisableContentLogging, false},
				{schemas.BifrostContextKeyProviderKeyDisableContentLogging, true},
			},
			wantStored: false,
		},
		{
			name:      "a user on overrides a client flag that is off",
			clientOff: true,
			stamps: []stamp{
				{schemas.BifrostContextKeyUserDisableContentLogging, false},
			},
			wantStored: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := policyTestPlugin(t, boolPtr(tc.clientOff), nil, true)
			ctx := policyCtx(false, nil)
			for _, s := range tc.stamps {
				schemas.StampContentLoggingDecision(ctx, s.layer, s.disabled)
			}
			assert.Equal(t, tc.wantStored, p.resolveContentPolicy(ctx).storeContent)
		})
	}
}

// A pre-hook's content decision is pending while a layer that is stamped after it could still change
// the result: the caller's layers until governance marks them resolved, and on the LLM path the
// provider key, which core picks after every PreLLMHook. An allowed header ends it, since it outranks
// every layer.
func TestContentDecisionPending(t *testing.T) {
	withIdentity := func(kind grant.CredentialKind) func(*schemas.BifrostContext) {
		return func(ctx *schemas.BifrostContext) {
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(kind, "presented"), nil, nil, nil, nil, nil, nil))
		}
	}
	resolved := func(ctx *schemas.BifrostContext) { schemas.MarkCallerContentLoggingResolved(ctx) }
	stamp := func(layer schemas.BifrostContextKey, disabled bool) func(*schemas.BifrostContext) {
		return func(ctx *schemas.BifrostContext) { schemas.StampContentLoggingDecision(ctx, layer, disabled) }
	}
	for _, tc := range []struct {
		name    string
		setup   []func(*schemas.BifrostContext)
		wantMCP bool
		wantLLM bool
	}{
		{
			name:    "no caller: only the provider key is still to come",
			wantMCP: false, wantLLM: true,
		},
		{
			name:    "an unresolved virtual key",
			setup:   []func(*schemas.BifrostContext){withIdentity(grant.CredentialVirtualKey)},
			wantMCP: true, wantLLM: true,
		},
		{
			name:    "an unresolved user token with no virtual key",
			setup:   []func(*schemas.BifrostContext){withIdentity(grant.CredentialMCPToken)},
			wantMCP: true, wantLLM: true,
		},
		{
			name:    "a resolved caller whose layers all inherit",
			setup:   []func(*schemas.BifrostContext){withIdentity(grant.CredentialIdentityToken), resolved},
			wantMCP: false, wantLLM: true,
		},
		{
			name: "a resolved caller whose team decided leaves the provider key nothing to change",
			setup: []func(*schemas.BifrostContext){
				withIdentity(grant.CredentialVirtualKey),
				stamp(schemas.BifrostContextKeyTeamDisableContentLogging, false),
				resolved,
			},
			wantMCP: false, wantLLM: false,
		},
		{
			name: "a resolved key that turned content off leaves the provider key nothing to change",
			setup: []func(*schemas.BifrostContext){
				withIdentity(grant.CredentialVirtualKey),
				stamp(schemas.BifrostContextKeyGovernanceDisableContentLogging, true),
				resolved,
			},
			wantMCP: false, wantLLM: false,
		},
		{
			name: "an allowed header outranks every layer still to come",
			setup: []func(*schemas.BifrostContext){
				withIdentity(grant.CredentialVirtualKey),
				func(ctx *schemas.BifrostContext) {
					ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestStorageOverride, true)
					ctx.SetValue(schemas.BifrostContextKeyDisableContentLogging, true)
				},
			},
			wantMCP: false, wantLLM: false,
		},
		{
			name: "a header the deployment does not allow ends nothing",
			setup: []func(*schemas.BifrostContext){
				withIdentity(grant.CredentialVirtualKey),
				func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyDisableContentLogging, true) },
			},
			wantMCP: true, wantLLM: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			ctx.SetGrant(grant.New())
			for _, s := range tc.setup {
				s(ctx)
			}
			assert.Equal(t, tc.wantMCP, contentDecisionPending(ctx, contentScopeMCP), "MCP scope")
			assert.Equal(t, tc.wantLLM, contentDecisionPending(ctx, contentScopeLLM), "LLM scope")
		})
	}
	assert.False(t, contentDecisionPending(nil, contentScopeLLM), "nil context")
}

func TestResolveContentPolicyHeaderDisableWithoutGateIgnored(t *testing.T) {
	p := policyTestPlugin(t, nil, nil, true)

	// Without the override gate the header key is ignored.
	policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{
		schemas.BifrostContextKeyDisableContentLogging: true,
	}))
	assert.True(t, policy.storeContent)
	assert.False(t, policy.hidden)
}

func TestResolveContentPolicyRetainMakesDisabledHidden(t *testing.T) {
	p := policyTestPlugin(t, nil, boolPtr(true), true)

	// Header-disabled + retention on → content stored hidden.
	policy := p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
		schemas.BifrostContextKeyDisableContentLogging: true,
	}))
	assert.True(t, policy.storeContent)
	assert.True(t, policy.hidden)
	assert.False(t, policy.visible())
}

func TestResolveContentPolicyRetainAppliesToStaticDisable(t *testing.T) {
	p := policyTestPlugin(t, boolPtr(true), boolPtr(true), true)

	// Static disable + retention on → every request stored hidden, no headers needed.
	policy := p.resolveContentPolicy(policyCtx(false, nil))
	assert.True(t, policy.storeContent)
	assert.True(t, policy.hidden)
}

// An admin layer that turns content off is still "disabled" for retention: with
// retain_content_in_object_storage on, the payload is kept hidden in object storage, which the
// API docs for every layer's disable_content_logging warn about.
func TestResolveContentPolicyRetainAppliesToAdminLayers(t *testing.T) {
	for _, layer := range []schemas.BifrostContextKey{
		schemas.BifrostContextKeyBusinessUnitDisableContentLogging,
		schemas.BifrostContextKeyTeamDisableContentLogging,
		schemas.BifrostContextKeyUserDisableContentLogging,
		schemas.BifrostContextKeyProviderKeyDisableContentLogging,
		schemas.BifrostContextKeyGovernanceDisableContentLogging,
		schemas.BifrostContextKeyAccessProfileDisableContentLogging,
	} {
		t.Run(string(layer), func(t *testing.T) {
			p := policyTestPlugin(t, new(false), new(true), true)
			policy := p.resolveContentPolicy(policyCtx(false, map[schemas.BifrostContextKey]bool{layer: true}))
			assert.True(t, policy.storeContent, "the payload is kept for object storage")
			assert.True(t, policy.hidden, "the payload is never served back")
			assert.False(t, policy.visible())
		})
	}
}

func TestResolveContentPolicyRetainWithoutObjectStorageDrops(t *testing.T) {
	p := policyTestPlugin(t, nil, boolPtr(true), false)

	// Retention configured but no object storage → degrade to dropped.
	policy := p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
		schemas.BifrostContextKeyDisableContentLogging: true,
	}))
	assert.False(t, policy.storeContent)
	assert.False(t, policy.hidden)
}

func TestResolveContentPolicyRetainDoesNotAffectNormalRequests(t *testing.T) {
	p := policyTestPlugin(t, nil, boolPtr(true), true)

	// Retention on but content logging not disabled → normal visible logging.
	policy := p.resolveContentPolicy(policyCtx(true, nil))
	assert.True(t, policy.storeContent)
	assert.False(t, policy.hidden)
	assert.True(t, policy.visible())
}

func TestResolveContentPolicyRetainOffKeepsCurrentBehaviour(t *testing.T) {
	p := policyTestPlugin(t, nil, boolPtr(false), true)

	// Explicitly-off retention behaves exactly like nil: disabled means dropped.
	policy := p.resolveContentPolicy(policyCtx(true, map[schemas.BifrostContextKey]bool{
		schemas.BifrostContextKeyDisableContentLogging: true,
	}))
	assert.False(t, policy.storeContent)
	assert.False(t, policy.hidden)
}

// contentRoundTripText returns size bytes of distinct words, so a stored copy
// that loses or reorders any part of it does not compare equal.
func contentRoundTripText(label string, size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "%s-%d ", label, i)
	}
	return b.String()
}

// logChatRoundTrip runs one chat completion through PreLLMHook and PostLLMHook
// with the given input, tool description and output.
func logChatRoundTrip(t *testing.T, plugin *LoggerPlugin, id, input, toolDescription, output string) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
	temperature, maxTokens := 0.25, 512
	if _, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &input}}},
			Params: &schemas.ChatParameters{
				Temperature:         &temperature,
				MaxCompletionTokens: &maxTokens,
				Tools:               []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "lookup", Description: &toolDescription}}},
			},
		},
	}); err != nil {
		t.Fatalf("PreLLMHook() error = %v", err)
	}
	if _, _, err := plugin.PostLLMHook(ctx, evictionChatResult(output), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
}

// TestContentLoggingStoresANormalRowUnchanged guards an ordinary chat row with
// content logging on and the default writer settings: its input, tool
// definition, output, parameters and token usage are stored in full and read
// back exactly as sent, and nothing is counted as dropped.
func TestContentLoggingStoresANormalRowUnchanged(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	require.NoError(t, err)

	input := contentRoundTripText("input", 48<<10)
	toolDescription := contentRoundTripText("tool", 8<<10)
	output := contentRoundTripText("output", 48<<10)
	logChatRoundTrip(t, plugin, "req-normal-row", input, toolDescription, output)
	require.NoError(t, plugin.Cleanup())

	row, err := store.FindByID(context.Background(), "req-normal-row")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
	require.Len(t, row.InputHistoryParsed, 1)
	require.NotNil(t, row.InputHistoryParsed[0].Content)
	require.NotNil(t, row.InputHistoryParsed[0].Content.ContentStr)
	assert.True(t, *row.InputHistoryParsed[0].Content.ContentStr == input, "stored input differs from the request")
	require.NotNil(t, row.OutputMessageParsed)
	require.NotNil(t, row.OutputMessageParsed.Content)
	require.NotNil(t, row.OutputMessageParsed.Content.ContentStr)
	assert.True(t, *row.OutputMessageParsed.Content.ContentStr == output, "stored output differs from the response")
	require.Len(t, row.ToolsParsed, 1)
	require.NotNil(t, row.ToolsParsed[0].Function)
	require.NotNil(t, row.ToolsParsed[0].Function.Description)
	assert.True(t, *row.ToolsParsed[0].Function.Description == toolDescription, "stored tool description differs from the request")
	params, err := json.Marshal(row.ParamsParsed)
	require.NoError(t, err)
	assert.Contains(t, string(params), `"temperature":0.25`)
	assert.Contains(t, string(params), `"max_completion_tokens":512`)
	require.NotNil(t, row.TokenUsageParsed)
	assert.Equal(t, 10, row.TokenUsageParsed.PromptTokens)
	assert.Equal(t, 5, row.TokenUsageParsed.CompletionTokens)
	assert.True(t, strings.Contains(row.ContentSummary, "input-0 "), "summary %q is not built from the input", row.ContentSummary)
	assert.Zero(t, plugin.droppedRequests.Load())
}

// TestContentLoggingStoresAnMCPRowUnchanged guards an ordinary MCP tool call
// with content logging on and the default writer settings: its arguments and
// its result are stored in full and read back as sent.
func TestContentLoggingStoresAnMCPRowUnchanged(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	require.NoError(t, err)

	query := contentRoundTripText("query", 16<<10)
	arguments, err := json.Marshal(map[string]string{"query": query})
	require.NoError(t, err)
	result := contentRoundTripText("result", 48<<10)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-mcp-normal-row")
	ctx.SetValue(schemas.BifrostContextKeyMCPLogID, "mcp-normal-row")
	toolName := "search-lookup"
	_, _, err = plugin.PreMCPHook(ctx, &schemas.BifrostMCPRequest{
		RequestType: schemas.MCPRequestTypeChatToolCall,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: string(arguments)},
		},
	})
	require.NoError(t, err)
	message := &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: &result}, ChatToolMessage: &schemas.ChatToolMessage{}}
	message.ChatToolMessage.SetMCPResult(mcpgo.NewToolResultText(result), message.Content)
	_, _, err = plugin.PostMCPHook(ctx, &schemas.BifrostMCPResponse{
		ChatMessage: message,
		ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "search", ToolName: "lookup"},
	}, nil)
	require.NoError(t, err)
	require.NoError(t, plugin.Cleanup())

	row := findMCPToolLog(t, store, "mcp-normal-row")
	assert.Equal(t, "success", row.Status)
	storedArguments, ok := row.ArgumentsParsed.(string)
	if !ok {
		encoded, err := json.Marshal(row.ArgumentsParsed)
		require.NoError(t, err)
		storedArguments = string(encoded)
	}
	assert.JSONEq(t, string(arguments), storedArguments)
	storedResult, err := json.Marshal(row.ResultParsed)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(storedResult), result), "stored result does not hold the full tool output")
	assert.Zero(t, plugin.droppedRequests.Load())
}

// TestOrdinaryRowsBelowTheDefaultLimitAreAllStored guards a burst of ordinary
// rows that together stay far below the writer's default limits: every row is
// stored with its full content and none is counted as dropped.
func TestOrdinaryRowsBelowTheDefaultLimitAreAllStored(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	require.NoError(t, err)

	const rows = 200
	for i := 0; i < rows; i++ {
		id := fmt.Sprintf("req-burst-%d", i)
		logChatRoundTrip(t, plugin, id, contentRoundTripText(id+"-in", 8<<10), "lookup a record", contentRoundTripText(id+"-out", 8<<10))
	}
	require.NoError(t, plugin.Cleanup())

	for i := 0; i < rows; i++ {
		id := fmt.Sprintf("req-burst-%d", i)
		row, err := store.FindByID(context.Background(), id)
		require.NoError(t, err, id)
		require.Len(t, row.InputHistoryParsed, 1, id)
		require.NotNil(t, row.OutputMessageParsed, id)
		assert.True(t, *row.InputHistoryParsed[0].Content.ContentStr == contentRoundTripText(id+"-in", 8<<10), "%s input differs", id)
		assert.True(t, *row.OutputMessageParsed.Content.ContentStr == contentRoundTripText(id+"-out", 8<<10), "%s output differs", id)
	}
	assert.Zero(t, plugin.droppedRequests.Load())
}

// TestRowLargerThanTheLimitIsStoredWithoutItsContent: through the real hooks
// and Cleanup with a 1 MiB limit, a chat row charged more than the whole limit
// is stored as its scalar row (identity, usage, cost, status) without its
// content or any unredacted text, counted once in stripped_for_capacity and
// not dropped, and the charge returns to zero.
func TestRowLargerThanTheLimitIsStoredWithoutItsContent(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{WriteQueueMaxBytes: 1 << 20}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	require.NoError(t, err)
	plugin.pricingManager = newTestPricingManager(t)
	const secret = "alex@example.com"
	input := secret + " " + contentRoundTripText("input", 2<<20)
	logChatRoundTrip(t, plugin, "req-oversize-row", input, "tool by "+secret, "output to "+secret)
	require.NoError(t, plugin.Cleanup())

	row, err := store.FindByID(context.Background(), "req-oversize-row")
	require.NoError(t, err)
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, "openai", row.Provider)
	assert.Equal(t, "gpt-4o", row.Model)
	require.NotNil(t, row.TokenUsageParsed)
	assert.Equal(t, 10, row.TokenUsageParsed.PromptTokens)
	require.NotNil(t, row.Cost)
	assert.Greater(t, *row.Cost, 0.0)
	assert.Empty(t, row.InputHistoryParsed)
	assert.Nil(t, row.OutputMessageParsed)
	stored, err := json.Marshal(row)
	require.NoError(t, err)
	for name, value := range map[string]string{"row": string(stored), "InputHistory": row.InputHistory, "OutputMessage": row.OutputMessage, "Params": row.Params, "ContentSummary": row.ContentSummary, "RawRequest": row.RawRequest} {
		assert.NotContains(t, value, secret, "the stored %s holds content of a row larger than the limit", name)
	}
	c := plugin.writerCounters()
	assert.Equal(t, int64(1), c.StrippedForCapacity)
	assert.Zero(t, c.RefusedOversize)
	assert.Zero(t, plugin.droppedRequests.Load())
	assert.Zero(t, c.ChargedBytes)
}

// TestRelayAndAgentCallsLargerThanTheLimitAreStoredWithoutBodies: through the
// real hooks and Cleanup with a 1 MiB limit, a relay call and an agent call
// whose bodies are padded past the whole limit are stored with their
// identity, cost and status and without their bodies, counted in
// stripped_for_capacity and not dropped, and the charge returns to zero.
func TestRelayAndAgentCallsLargerThanTheLimitAreStoredWithoutBodies(t *testing.T) {
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{WriteQueueMaxBytes: 1 << 20}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	require.NoError(t, err)
	padded := `{"query":"x"` + strings.Repeat(" ", 2<<20) + `}`

	relayCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	relayCtx.SetValue(schemas.BifrostContextKeyRequestID, "req-oversize-relay")
	_, _, err = plugin.PreRelayHook(relayCtx, &schemas.BifrostRelayRequest{RelayName: "tavily", Method: "POST", Path: "/search", RoutePath: "/search", Billable: true, Body: []byte(padded)})
	require.NoError(t, err)
	_, _, err = plugin.PostRelayHook(relayCtx, &schemas.BifrostRelayResponse{RelayName: "tavily", StatusCode: 200, Body: []byte(padded),
		Usage: &schemas.RelayUsage{Cost: 0.033}}, nil)
	require.NoError(t, err)

	agentCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	agentCtx.SetValue(schemas.BifrostContextKeyRequestID, "req-oversize-agent")
	_, _, err = plugin.PreA2AHook(agentCtx, &schemas.BifrostA2ARequest{RequestType: schemas.A2ARequestTypeSendMessage, AgentName: "fixture", RequestBody: &padded})
	require.NoError(t, err)
	_, _, err = plugin.PostA2AHook(agentCtx, &schemas.BifrostA2AResponse{ResponseBody: &padded, ExtraFields: schemas.BifrostA2AResponseExtraFields{A2ARequestType: schemas.A2ARequestTypeSendMessage, AgentName: "fixture"}}, nil)
	require.NoError(t, err)
	require.NoError(t, plugin.Cleanup())

	relays, err := store.SearchRelayLogs(context.Background(), logstore.RelayLogFilters{}, logstore.PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, relays.Logs, 1, "the relay call must be stored")
	relay := relays.Logs[0]
	assert.Equal(t, "req-oversize-relay", relay.RequestID)
	assert.Equal(t, logstore.RelayLogStatusSuccess, relay.Status)
	require.NotNil(t, relay.Cost)
	assert.InDelta(t, 0.033, *relay.Cost, 1e-12)
	assert.Nil(t, relay.RequestBody)
	assert.Nil(t, relay.ResponseBody)

	agents, err := store.ListAgentLogHistory(context.Background(), logstore.AgentLogHistoryFilter{}, logstore.PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, agents.Logs, 1, "the agent call must be stored")
	agent, err := store.FindAgentLog(context.Background(), agents.Logs[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "req-oversize-agent", agent.RequestID)
	assert.Equal(t, "success", agent.Status)
	assert.Nil(t, agent.RequestBody)
	assert.Nil(t, agent.ResponseBody)

	c := plugin.writerCounters()
	assert.GreaterOrEqual(t, c.StrippedForCapacity, int64(2))
	assert.Zero(t, c.RefusedOversize)
	assert.Zero(t, plugin.droppedRequests.Load())
	assert.Zero(t, c.ChargedBytes)
}

// TestUnknownRequestFieldsDoNotHideTheRequest: a request whose body carries a
// large or deeply nested unknown top-level field (ExtraParams, never stored)
// is logged through the real hooks with its instructions and parameters, and
// its charge does not count the field.
func TestUnknownRequestFieldsDoNotHideTheRequest(t *testing.T) {
	var deep any = "leaf"
	for i := 0; i < 520; i++ {
		deep = []any{deep}
	}
	for name, extra := range map[string]any{"large string": strings.Repeat("p", 8<<20), "deep nesting": deep} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			t.Cleanup(func() { _ = store.Close(context.Background()) })
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			require.NoError(t, err)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-extra-params")
			instructions, temperature, input := "answer briefly", 0.25, "hello"
			req := &schemas.BifrostRequest{
				RequestType: schemas.ResponsesRequest,
				ResponsesRequest: &schemas.BifrostResponsesRequest{
					Provider: schemas.OpenAI, Model: "gpt-4o",
					Input:  []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: &input}}},
					Params: &schemas.ResponsesParameters{Instructions: &instructions, Temperature: &temperature, ExtraParams: map[string]any{"pad": extra}},
				},
			}
			// The row's copy of the parameters keeps no unknown field; the request keeps its own.
			copied, _ := textRequestParamsAndTools(req)
			require.Nil(t, copied.(*schemas.ResponsesParameters).ExtraParams)
			require.Len(t, req.ResponsesRequest.Params.ExtraParams, 1)
			_, _, err = plugin.PreLLMHook(ctx, req)
			require.NoError(t, err)
			_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
				Object: "response", Model: "gpt-4o",
				ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ResponsesRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o"},
			}}, nil)
			require.NoError(t, err)
			highWater := plugin.writerCounters().ChargedBytesHighWater
			require.NoError(t, plugin.Cleanup())

			row, err := store.FindByID(context.Background(), "req-extra-params")
			require.NoError(t, err)
			params, err := json.Marshal(row.ParamsParsed)
			require.NoError(t, err)
			assert.Contains(t, string(params), `"instructions":"answer briefly"`)
			assert.Contains(t, string(params), `"temperature":0.25`)
			assert.Less(t, highWater, int64(1<<20), "the charge counted the unknown field")
			assert.Zero(t, plugin.droppedRequests.Load())
			assert.Zero(t, plugin.writerCounters().RefusedUnsizable)
		})
	}
}
