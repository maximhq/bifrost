package bedrock

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// anthropicToolMap builds an Anthropic-native tool map as it would arrive on the wire
// (i.e. the shape convertAnthropicTools reads out of the untyped r.Tools field).
func anthropicToolMap(name string, cacheControl map[string]interface{}) map[string]interface{} {
	m := map[string]interface{}{
		"name":        name,
		"description": "a test tool",
		"input_schema": map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}
	if cacheControl != nil {
		m["cache_control"] = cacheControl
	}
	return m
}

// TestConvertAnthropicTools_NoCacheControl_Unaffected locks in the pre-existing behavior
// when no tool carries cache_control: one BedrockTool per input tool, no CachePoint entries.
func TestConvertAnthropicTools_NoCacheControl_Unaffected(t *testing.T) {
	req := &BedrockInvokeRequest{
		Tools: []interface{}{
			anthropicToolMap("alpha", nil),
			anthropicToolMap("beta", nil),
		},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)
	require.Len(t, toolConfig.Tools, 2)
	for _, tool := range toolConfig.Tools {
		assert.NotNil(t, tool.ToolSpec)
		assert.Nil(t, tool.CachePoint)
	}
}

// TestConvertAnthropicTools_ToolSearchTypeNeverBecomesInvocable is a regression test:
// classic Bedrock's Converse API has no concept of Anthropic's tool_search_tool_*
// entries (tool search is InvokeModel/InvokeModelWithResponseStream only per AWS's
// docs), so an inbound tool_search_tool_regex entry must never be built into an
// ordinary invocable BedrockToolSpec — that would present a broken, schema-less
// "function" tool to the model instead of being dropped.
func TestConvertAnthropicTools_ToolSearchTypeNeverBecomesInvocable(t *testing.T) {
	req := &BedrockInvokeRequest{
		Tools: []interface{}{
			map[string]interface{}{
				"type": "tool_search_tool_regex_20251119",
				"name": "tool_search_tool_regex",
			},
			anthropicToolMap("keep_me", nil),
		},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)
	require.Len(t, toolConfig.Tools, 2, "the tool_search_tool_* entry is carried as a marker, not dropped (#7155)")
	// The invariant this test guards is unchanged: the entry must never become an
	// invocable ToolSpec. It is now carried on an ingress-only marker instead of
	// being discarded, so the egress predicate can route the request to InvokeModel.
	require.Nil(t, toolConfig.Tools[0].ToolSpec, "tool_search must never become an invocable tool")
	require.NotNil(t, toolConfig.Tools[0].AnthropicToolSearch)
	assert.Equal(t, "tool_search_tool_regex_20251119", toolConfig.Tools[0].AnthropicToolSearch.Type)
	assert.Equal(t, "tool_search_tool_regex", toolConfig.Tools[0].AnthropicToolSearch.Name)
	require.NotNil(t, toolConfig.Tools[1].ToolSpec)
	assert.Equal(t, "keep_me", toolConfig.Tools[1].ToolSpec.Name)
}

// TestConvertAnthropicTools_CarriesCacheControl is the regression test for #5629: a
// cache_control marker on an Anthropic-native tool must survive the invoke->Converse
// conversion as a positional cachePoint entry appended after the marked tool, the same
// way the Bifrost->Bedrock egress direction already does (utils.go convertChatTools).
func TestConvertAnthropicTools_CarriesCacheControl(t *testing.T) {
	req := &BedrockInvokeRequest{
		Tools: []interface{}{
			anthropicToolMap("alpha", nil),
			anthropicToolMap("beta", map[string]interface{}{"type": "ephemeral"}),
		},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)
	require.Len(t, toolConfig.Tools, 3, "expected an extra cachePoint entry after the marked tool")

	assert.NotNil(t, toolConfig.Tools[0].ToolSpec)
	assert.Equal(t, "alpha", toolConfig.Tools[0].ToolSpec.Name)
	assert.Nil(t, toolConfig.Tools[0].CachePoint)

	assert.NotNil(t, toolConfig.Tools[1].ToolSpec)
	assert.Equal(t, "beta", toolConfig.Tools[1].ToolSpec.Name)
	assert.Nil(t, toolConfig.Tools[1].CachePoint)

	require.NotNil(t, toolConfig.Tools[2].CachePoint)
	assert.Nil(t, toolConfig.Tools[2].ToolSpec)
	assert.Equal(t, BedrockCachePointTypeDefault, toolConfig.Tools[2].CachePoint.Type)
	assert.Nil(t, toolConfig.Tools[2].CachePoint.TTL)
}

// TestConvertAnthropicTools_CacheControlTTL confirms newBedrockCachePoint's existing
// TTL allow-list ("5m" | "1h") is honored via this new code path — an unsupported TTL
// (e.g. Anthropic's own "1m") is dropped to the Bedrock default rather than forwarded.
func TestConvertAnthropicTools_CacheControlTTL(t *testing.T) {
	t.Run("supported TTL is forwarded", func(t *testing.T) {
		req := &BedrockInvokeRequest{
			Tools: []interface{}{
				anthropicToolMap("alpha", map[string]interface{}{"type": "ephemeral", "ttl": "1h"}),
			},
		}
		toolConfig := req.convertAnthropicTools()
		require.NotNil(t, toolConfig)
		require.Len(t, toolConfig.Tools, 2)
		require.NotNil(t, toolConfig.Tools[1].CachePoint)
		require.NotNil(t, toolConfig.Tools[1].CachePoint.TTL)
		assert.Equal(t, "1h", *toolConfig.Tools[1].CachePoint.TTL)
	})

	t.Run("unsupported TTL falls back to default", func(t *testing.T) {
		req := &BedrockInvokeRequest{
			Tools: []interface{}{
				anthropicToolMap("alpha", map[string]interface{}{"type": "ephemeral", "ttl": "1m"}),
			},
		}
		toolConfig := req.convertAnthropicTools()
		require.NotNil(t, toolConfig)
		require.Len(t, toolConfig.Tools, 2)
		require.NotNil(t, toolConfig.Tools[1].CachePoint)
		assert.Nil(t, toolConfig.Tools[1].CachePoint.TTL)
	})
}

// TestParseSystemMessages_NoCacheControl_Unaffected locks in the pre-existing behavior
// for a plain Anthropic-native system block with no cache_control.
func TestParseSystemMessages_NoCacheControl_Unaffected(t *testing.T) {
	req := &BedrockInvokeRequest{
		System: []interface{}{
			map[string]interface{}{"type": "text", "text": "You are a helpful assistant."},
		},
	}

	result := req.parseSystemMessages()
	require.Len(t, result, 1)
	require.NotNil(t, result[0].Text)
	assert.Equal(t, "You are a helpful assistant.", *result[0].Text)
	assert.Nil(t, result[0].CachePoint)
}

// TestParseSystemMessages_CarriesCacheControl is the regression test for #5629's system-block
// half of the bug: an Anthropic-native system block with cache_control must produce a trailing
// standalone cachePoint entry, matching what Converse-native system arrays already carry (see
// TestStandaloneCachePointBlockHandling/SystemMessage_WithStandaloneCachePoint in bedrock_test.go).
func TestParseSystemMessages_CarriesCacheControl(t *testing.T) {
	req := &BedrockInvokeRequest{
		System: []interface{}{
			map[string]interface{}{
				"type":          "text",
				"text":          "You are a helpful assistant.",
				"cache_control": map[string]interface{}{"type": "ephemeral"},
			},
		},
	}

	result := req.parseSystemMessages()
	require.Len(t, result, 2)

	require.NotNil(t, result[0].Text)
	assert.Equal(t, "You are a helpful assistant.", *result[0].Text)
	assert.Nil(t, result[0].CachePoint)

	assert.Nil(t, result[1].Text)
	require.NotNil(t, result[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, result[1].CachePoint.Type)
}

// TestToBedrockConverseRequest_InvokeCacheControlEndToEnd is the full-pipeline regression
// test the issue reporter offered to write: an Anthropic-native invoke body with cache_control
// on both a tool and the system block must come out the other end of
// ToBedrockConverseRequest -> ToBifrostResponsesRequest (the same shared egress builder used
// by the native /converse route) with CacheControl set on both the tool and the system message.
func TestToBedrockConverseRequest_InvokeCacheControlEndToEnd(t *testing.T) {
	req := &BedrockInvokeRequest{
		ModelID: "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		Messages: []BedrockMessage{
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("Say OK.")}}},
		},
		System: []interface{}{
			map[string]interface{}{
				"type":          "text",
				"text":          "You are a helpful assistant.",
				"cache_control": map[string]interface{}{"type": "ephemeral"},
			},
		},
		Tools: []interface{}{
			anthropicToolMap("alpha", map[string]interface{}{"type": "ephemeral"}),
		},
	}

	converseReq := req.ToBedrockConverseRequest()
	require.NotNil(t, converseReq)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)

	// Tool cache breakpoint survived the full invoke -> Converse -> Bifrost pipeline.
	require.Len(t, bifrostReq.Params.Tools, 1)
	require.NotNil(t, bifrostReq.Params.Tools[0].CacheControl)
	assert.Equal(t, schemas.CacheControlTypeEphemeral, bifrostReq.Params.Tools[0].CacheControl.Type)

	// System cache breakpoint survived too — lands on the last content block of the
	// system message per convertBedrockSystemMessageToBifrostMessages.
	var systemMsg *schemas.ResponsesMessage
	for i := range bifrostReq.Input {
		if bifrostReq.Input[i].Role != nil && *bifrostReq.Input[i].Role == schemas.ResponsesInputMessageRoleSystem {
			systemMsg = &bifrostReq.Input[i]
			break
		}
	}
	require.NotNil(t, systemMsg, "expected a system message in the converted input")
	require.NotNil(t, systemMsg.Content)
	require.NotEmpty(t, systemMsg.Content.ContentBlocks)
	lastBlock := systemMsg.Content.ContentBlocks[len(systemMsg.Content.ContentBlocks)-1]
	require.NotNil(t, lastBlock.CacheControl)
	assert.Equal(t, schemas.CacheControlTypeEphemeral, lastBlock.CacheControl.Type)
}

// TestToBedrockConverseRequest_InvokeCacheControlNovaExcluded confirms Change 1 doesn't
// need its own Nova-family gate: convertAnthropicTools always emits the cachePoint entry,
// but the shared downstream builder (responses.go's tool.CachePoint handling) already
// excludes Nova models, so the exclusion applies uniformly regardless of ingress route.
func TestToBedrockConverseRequest_InvokeCacheControlNovaExcluded(t *testing.T) {
	req := &BedrockInvokeRequest{
		ModelID: "amazon.nova-pro-v1:0",
		Messages: []BedrockMessage{
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("Say OK.")}}},
		},
		Tools: []interface{}{
			anthropicToolMap("alpha", map[string]interface{}{"type": "ephemeral"}),
		},
	}

	converseReq := req.ToBedrockConverseRequest()
	require.NotNil(t, converseReq)
	require.NotNil(t, converseReq.ToolConfig)
	require.Len(t, converseReq.ToolConfig.Tools, 2, "convertAnthropicTools itself is family-agnostic")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	require.Len(t, bifrostReq.Params.Tools, 1)
	assert.Nil(t, bifrostReq.Params.Tools[0].CacheControl, "Nova models don't support tool-level cache points")
}

// TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesUsage is the regression test for the
// reporter's "Additional observation": /invoke-with-response-stream emitted no input_tokens
// at all. Bedrock Converse only reports usage on the terminal stream event (unlike native
// Anthropic, which also populates message_start.message.usage), so this asserts the fix
// lands on message_delta — the only event where Bifrost actually has the data. Figures match
// the issue's own reproduction: 8666 raw input tokens, 8336 of them a cache read, netting 330.
func TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesUsage(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  8666,
				OutputTokens: 5,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					CachedReadTokens: 8336,
				},
			},
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 2, "expected message_delta + message_stop")

	var messageDelta map[string]interface{}
	require.NoError(t, json.Unmarshal(frames[0], &messageDelta))

	usage, ok := messageDelta["usage"].(map[string]interface{})
	require.True(t, ok, "message_delta must carry a usage object")

	assert.EqualValues(t, 330, usage["input_tokens"], "input_tokens must be net of the cache read")
	assert.EqualValues(t, 5, usage["output_tokens"])
	assert.EqualValues(t, 8336, usage["cache_read_input_tokens"])
	_, hasCreation := usage["cache_creation_input_tokens"]
	assert.False(t, hasCreation, "no cache write occurred on this turn")
}

// TestToAnthropicInvokeStreamBytes_MessageStartCarriesUsage is the /invoke-with-response-stream
// half of #5885. The sibling test above pins the authoritative figures on message_delta, which
// is correct — but message_start was being built with no usage key at all, and Anthropic-dialect
// clients that validate the frame (e.g. @ai-sdk/anthropic, whose schema marks
// message.usage.input_tokens required) abort the stream before the first token. Bedrock Converse
// has no counts this early, so the placeholder is all-zero: neutral for clients that sum, and
// superseded by the real message_delta figures for clients that follow Anthropic's contract.
func TestToAnthropicInvokeStreamBytes_MessageStartCarriesUsage(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCreated,
		Response: &schemas.BifrostResponsesResponse{
			ID: schemas.Ptr("msg_bedrock_1"),
			// Usage intentionally nil — Converse reports nothing until its terminal event.
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 1, "expected a single message_start frame")

	var messageStart map[string]interface{}
	require.NoError(t, json.Unmarshal(frames[0], &messageStart))

	message, ok := messageStart["message"].(map[string]interface{})
	require.True(t, ok, "message_start must carry a message object")

	usage, ok := message["usage"].(map[string]interface{})
	require.True(t, ok, "message_start.message must carry a usage object, got %v", message)

	assert.EqualValues(t, 0, usage["input_tokens"])
	assert.EqualValues(t, 0, usage["output_tokens"])
}

// TestToAnthropicInvokeStreamBytes_MessageStartPrefersKnownUsage guards the other direction:
// when a provider does hand Bifrost usage at created time, message_start must report those
// figures rather than the zero placeholder.
func TestToAnthropicInvokeStreamBytes_MessageStartPrefersKnownUsage(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCreated,
		Response: &schemas.BifrostResponsesResponse{
			ID: schemas.Ptr("msg_bedrock_2"),
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  8666,
				OutputTokens: 1,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					CachedReadTokens: 8336,
				},
			},
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 1)

	var messageStart map[string]interface{}
	require.NoError(t, json.Unmarshal(frames[0], &messageStart))

	message := messageStart["message"].(map[string]interface{})
	usage, ok := message["usage"].(map[string]interface{})
	require.True(t, ok, "message_start.message must carry a usage object, got %v", message)

	assert.EqualValues(t, 330, usage["input_tokens"], "input_tokens must be net of the cache read")
	assert.EqualValues(t, 1, usage["output_tokens"])
	assert.EqualValues(t, 8336, usage["cache_read_input_tokens"])
}

// TestToBedrockInvokeAnthropicResponse_IncludesCacheFields covers the gap found during
// investigation: even the non-streaming /invoke response never surfaced cache_creation/
// cache_read fields at all, so a client couldn't observe caching working even after the
// ingress fix. Figures again match the issue's turn-1 reproduction numbers.
func TestToBedrockInvokeAnthropicResponse_IncludesCacheFields(t *testing.T) {
	model := "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:  8666,
			OutputTokens: 5,
			InputTokensDetails: &schemas.ResponsesResponseInputTokens{
				CachedWriteTokens: 8336,
			},
		},
	}

	result := toBedrockInvokeAnthropicResponse(resp, model)
	require.NotNil(t, result.Usage)
	assert.Equal(t, 330, result.Usage.InputTokens)
	assert.Equal(t, 5, result.Usage.OutputTokens)
	assert.Equal(t, 8336, result.Usage.CacheCreationInputTokens)
	assert.Equal(t, 0, result.Usage.CacheReadInputTokens)
}

// Regression for #9198: Invoke egress must preserve the cache-write TTL breakdown.
func TestInvokeCacheCreationTTLUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		details *schemas.ChatCachedWriteTokenDetails
	}{
		{"five minute", &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens5m: 6016}},
		{"one hour", &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens1h: 6016}},
		{"mixed", &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens5m: 2048, CachedWriteTokens1h: 3968}},
		{"explicit zero", &schemas.ChatCachedWriteTokenDetails{}},
		{"flat counts only", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 6016
			if tc.details != nil {
				writes = tc.details.CachedWriteTokens5m + tc.details.CachedWriteTokens1h
			}
			resp := &schemas.BifrostResponsesResponse{
				Model: "us.anthropic.claude-opus-5-5",
				Usage: &schemas.ResponsesResponseUsage{
					InputTokens: writes + 111, OutputTokens: 6,
					InputTokensDetails: &schemas.ResponsesResponseInputTokens{
						CachedReadTokens: 100, CachedWriteTokens: writes, CachedWriteTokenDetails: tc.details,
					},
				},
			}
			checkUsage := func(t *testing.T, data []byte, path string) {
				t.Helper()
				usage := gjson.GetBytes(data, path)
				assert.EqualValues(t, 11, usage.Get("input_tokens").Int())
				assert.EqualValues(t, 6, usage.Get("output_tokens").Int())
				assert.EqualValues(t, 100, usage.Get("cache_read_input_tokens").Int())
				assert.EqualValues(t, writes, usage.Get("cache_creation_input_tokens").Int())
				creation := usage.Get("cache_creation")
				if tc.details == nil {
					assert.False(t, creation.Exists(), "must not invent a TTL breakdown")
					return
				}
				require.True(t, creation.IsObject(), "missing cache_creation in %s", data)
				assert.True(t, creation.Get("ephemeral_5m_input_tokens").Exists())
				assert.True(t, creation.Get("ephemeral_1h_input_tokens").Exists())
				assert.EqualValues(t, tc.details.CachedWriteTokens5m, creation.Get("ephemeral_5m_input_tokens").Int())
				assert.EqualValues(t, tc.details.CachedWriteTokens1h, creation.Get("ephemeral_1h_input_tokens").Int())
			}
			t.Run("invoke", func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				result, err := ToBedrockInvokeMessagesResponse(ctx, resp)
				require.NoError(t, err)
				data, err := sonic.Marshal(result)
				require.NoError(t, err)
				checkUsage(t, data, "usage")
			})
			for _, eventType := range []schemas.ResponsesStreamResponseType{
				schemas.ResponsesStreamResponseTypeCreated,
				schemas.ResponsesStreamResponseTypeCompleted,
				schemas.ResponsesStreamResponseTypeIncomplete,
			} {
				t.Run(string(eventType), func(t *testing.T) {
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					_, result, err := ToBedrockInvokeMessagesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{Type: eventType, Response: resp})
					require.NoError(t, err)
					event, ok := result.(*BedrockStreamEvent)
					require.True(t, ok)
					frames := event.ToEncodedEvents()
					require.NotEmpty(t, frames)
					chunk, ok := frames[0].Payload.(BedrockInvokeStreamChunkEvent)
					require.True(t, ok)
					path := "usage"
					if eventType == schemas.ResponsesStreamResponseTypeCreated {
						path = "message.usage"
					}
					checkUsage(t, chunk.Bytes, path)
				})
			}
		})
	}
}

func TestInvokeCacheCreationTTLUsageAbsent(t *testing.T) {
	for _, usage := range []*schemas.ResponsesResponseUsage{nil, {InputTokens: 11, OutputTokens: 6}} {
		resp := &schemas.BifrostResponsesResponse{Usage: usage}
		result := toBedrockInvokeAnthropicResponse(resp, "anthropic.claude-opus-5-5")
		data, err := sonic.Marshal(result)
		require.NoError(t, err)
		assert.False(t, gjson.GetBytes(data, "usage.cache_creation").Exists())
		for _, eventType := range []schemas.ResponsesStreamResponseType{schemas.ResponsesStreamResponseTypeCreated, schemas.ResponsesStreamResponseTypeCompleted} {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			frames, err := toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{Type: eventType, Response: resp})
			require.NoError(t, err)
			require.NotEmpty(t, frames)
			assert.False(t, gjson.GetBytes(frames[0], "message.usage.cache_creation").Exists())
			assert.False(t, gjson.GetBytes(frames[0], "usage.cache_creation").Exists())
		}
	}
}

func BenchmarkInvokeCacheCreationTTLUsage(b *testing.B) {
	for _, withDetails := range []bool{false, true} {
		name := "without details"
		usage := &schemas.ResponsesResponseUsage{InputTokens: 6027, OutputTokens: 6}
		if withDetails {
			name = "with details"
			usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{
				CachedWriteTokens:       6016,
				CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens1h: 6016},
			}
		}
		resp := &schemas.BifrostResponsesResponse{Model: "us.anthropic.claude-opus-5-5", Usage: usage}
		b.Run(name+"/invoke", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := sonic.Marshal(toBedrockInvokeAnthropicResponse(resp, resp.Model)); err != nil {
					b.Fatal(err)
				}
			}
		})
		for _, eventType := range []schemas.ResponsesStreamResponseType{schemas.ResponsesStreamResponseTypeCreated, schemas.ResponsesStreamResponseTypeCompleted} {
			b.Run(name+"/"+string(eventType), func(b *testing.B) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				chunk := &schemas.BifrostResponsesStreamResponse{Type: eventType, Response: resp}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := toAnthropicInvokeStreamBytes(ctx, chunk); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// --- Regression tests for #5638: /invoke egress dropped the reasoning signature (and,
// for Bedrock-originated reasoning, the thinking text itself) because neither the
// non-streaming response builder nor the streaming signature event carried it. ---

// TestToBedrockInvokeAnthropicResponse_ThinkingSignature covers the non-streaming path:
// Bedrock-originated reasoning lives in item.Content.ContentBlocks (not
// item.ResponsesReasoning.Summary, which is always empty for Bedrock — see
// convertSingleBedrockMessageToBifrostMessages), so the response builder must read
// ContentBlocks first and carry the signature through to the Anthropic-shaped thinking
// block, or a client replaying it back to Bedrock will 400 on a missing signature.
func TestToBedrockInvokeAnthropicResponse_ThinkingSignature(t *testing.T) {
	model := "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	thinkingText := "Let me work through this."
	signature := "EqQBCgIYAhIM...fixture"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{},
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
							Text:      &thinkingText,
							Signature: &signature,
						},
					},
				},
			},
		},
	}

	result := toBedrockInvokeAnthropicResponse(resp, model)
	require.Len(t, result.Content, 1)
	assert.Equal(t, "thinking", result.Content[0].Type)
	assert.Equal(t, thinkingText, result.Content[0].Thinking)
	assert.Equal(t, signature, result.Content[0].Signature)
}

// TestToBedrockInvokeAnthropicResponse_SummaryFallbackWhenContentBlocksUnusable covers
// a CodeRabbit finding on PR #5821: the branch decision was "does Content.ContentBlocks
// have any entries" rather than "did we actually emit a thinking block from it." If
// ContentBlocks is non-empty but contains no usable reasoning block (e.g. a
// non-reasoning content type), the ResponsesReasoning.Summary fallback — which may hold
// real data — was never consulted, silently losing thinking content on /invoke egress.
func TestToBedrockInvokeAnthropicResponse_SummaryFallbackWhenContentBlocksUnusable(t *testing.T) {
	model := "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Text: "fallback summary text"},
					},
				},
				Content: &schemas.ResponsesMessageContent{
					// Non-empty, but no reasoning-type block within it.
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{Type: schemas.ResponsesOutputMessageContentTypeText},
					},
				},
			},
		},
	}

	result := toBedrockInvokeAnthropicResponse(resp, model)
	require.Len(t, result.Content, 1, "expected the Summary fallback to be used when ContentBlocks yields no reasoning block")
	assert.Equal(t, "thinking", result.Content[0].Type)
	assert.Equal(t, "fallback summary text", result.Content[0].Thinking)
}

// TestToBedrockInvokeAnthropicResponse_EmptyTextSignaturePreserved guards against a
// stricter-than-necessary empty-text filter dropping the signature along with it.
// The sibling egress function (convertBifrostReasoningToBedrockReasoning, responses.go)
// only requires block.Text != nil — not non-empty — before carrying a reasoning block
// through; this response builder must match that, or a Bedrock-returned reasoning block
// with empty text but a real signature gets silently discarded here, losing the
// signature a client needs to replay history on the next turn.
func TestToBedrockInvokeAnthropicResponse_EmptyTextSignaturePreserved(t *testing.T) {
	model := "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	emptyText := ""
	signature := "EqQBCgIYAhIM...fixture"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{},
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
							Text:      &emptyText,
							Signature: &signature,
						},
					},
				},
			},
		},
	}

	result := toBedrockInvokeAnthropicResponse(resp, model)
	require.Len(t, result.Content, 1, "the block must survive even with empty text, so its signature isn't lost")
	assert.Equal(t, "thinking", result.Content[0].Type)
	assert.Equal(t, "", result.Content[0].Thinking)
	assert.Equal(t, signature, result.Content[0].Signature)
}

// TestToAnthropicInvokeStreamBytes_ReasoningSignatureDelta covers the streaming path:
// Anthropic-compatible SDKs (including Claude Code) parse a thinking signature only off
// a dedicated signature_delta event, never nested inside thinking_delta — see
// https://platform.claude.com/docs/en/build-with-claude/thinking#streaming-thinking.
func TestToAnthropicInvokeStreamBytes_ReasoningSignatureDelta(t *testing.T) {
	signature := "EqQBCgIYAhIM...fixture"
	idx := 0
	resp := &schemas.BifrostResponsesStreamResponse{
		Type:         schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
		ContentIndex: &idx,
		Signature:    &signature,
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 1)

	var event map[string]interface{}
	require.NoError(t, json.Unmarshal(frames[0], &event))

	delta, ok := event["delta"].(map[string]interface{})
	require.True(t, ok, "expected a delta object")
	assert.Equal(t, "signature_delta", delta["type"], "signature must arrive as its own event type, not nested in thinking_delta")
	assert.Equal(t, signature, delta["signature"])
	_, hasThinking := delta["thinking"]
	assert.False(t, hasThinking, "signature_delta must not carry a thinking field")
}

// --- Regression tests for #5560: InvokeModel silently dropped image / tool_use /
// tool_result blocks because BedrockContentBlock only recognized Converse's
// field-name-discriminated shape, not Anthropic's type-discriminated one. ---

// pngBase64Fixture is a minimal 1x1 red PNG, reused across the tests below.
const pngBase64Fixture = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"

func TestBedrockContentBlock_AnthropicImageNormalized(t *testing.T) {
	raw := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngBase64Fixture + `"}}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.Image, "Anthropic-native image block must normalize into Converse-shaped Image")
	assert.Equal(t, "png", block.Image.Format)
	require.NotNil(t, block.Image.Source.Bytes)
	assert.Equal(t, pngBase64Fixture, *block.Image.Source.Bytes)
}

func TestBedrockContentBlock_AnthropicToolUseNormalized(t *testing.T) {
	raw := `{"type":"tool_use","id":"toolu_xyz789","name":"get_time","input":{}}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.ToolUse, "Anthropic-native tool_use block must normalize into Converse-shaped ToolUse")
	assert.Equal(t, "toolu_xyz789", block.ToolUse.ToolUseID)
	assert.Equal(t, "get_time", block.ToolUse.Name)
	assert.JSONEq(t, "{}", string(block.ToolUse.Input))
}

func TestBedrockContentBlock_AnthropicToolResultNormalized(t *testing.T) {
	t.Run("string content", func(t *testing.T) {
		raw := `{"type":"tool_result","tool_use_id":"toolu_xyz789","content":"3:45 PM"}`

		var block BedrockContentBlock
		require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

		require.NotNil(t, block.ToolResult, "Anthropic-native tool_result block must normalize into Converse-shaped ToolResult")
		assert.Equal(t, "toolu_xyz789", block.ToolResult.ToolUseID)
		require.Len(t, block.ToolResult.Content, 1)
		require.NotNil(t, block.ToolResult.Content[0].Text)
		assert.Equal(t, "3:45 PM", *block.ToolResult.Content[0].Text)
	})

	t.Run("array content with nested image", func(t *testing.T) {
		// Anthropic's tool_result.content can be an array of blocks, per platform.claude.com/docs/en/api/messages.
		// A nested image must be recursively normalized via BedrockContentBlock.UnmarshalJSON too.
		raw := `{"type":"tool_result","tool_use_id":"tooluse_screenshot_001","content":[
			{"type":"text","text":"Screenshot captured"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngBase64Fixture + `"}}
		]}`

		var block BedrockContentBlock
		require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

		require.NotNil(t, block.ToolResult)
		require.Len(t, block.ToolResult.Content, 2)

		require.NotNil(t, block.ToolResult.Content[0].Text)
		assert.Equal(t, "Screenshot captured", *block.ToolResult.Content[0].Text)

		require.NotNil(t, block.ToolResult.Content[1].Image, "nested image block inside tool_result must also normalize")
		assert.Equal(t, "png", block.ToolResult.Content[1].Image.Format)
	})
}

func TestBedrockContentBlock_AnthropicThinkingNormalized(t *testing.T) {
	raw := `{"type":"thinking","thinking":"Let me check the time.","signature":"sig_abc"}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.ReasoningContent)
	require.NotNil(t, block.ReasoningContent.ReasoningText)
	require.NotNil(t, block.ReasoningContent.ReasoningText.Text)
	assert.Equal(t, "Let me check the time.", *block.ReasoningContent.ReasoningText.Text)
	require.NotNil(t, block.ReasoningContent.ReasoningText.Signature)
	assert.Equal(t, "sig_abc", *block.ReasoningContent.ReasoningText.Signature)
}

// TestBedrockContentBlock_ConverseShapeUnaffected is the regression guard for the claim that
// the new UnmarshalJSON is a strict superset: genuine Converse-shaped blocks (used by the
// /bedrock/converse route) have no top-level "type" field, so they must be parsed identically
// to the pre-fix behavior.
func TestBedrockContentBlock_ConverseShapeUnaffected(t *testing.T) {
	raw := `{"toolUse":{"toolUseId":"tooluse_1","name":"get_time","input":{}}}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.ToolUse)
	assert.Equal(t, "tooluse_1", block.ToolUse.ToolUseID)
	assert.Equal(t, "get_time", block.ToolUse.Name)
	assert.Nil(t, block.Image)
	assert.Nil(t, block.ToolResult)
	assert.Nil(t, block.ReasoningContent)
}

// TestToBedrockConverseRequest_InvokeAnthropicNativeContentBlocks is the full-pipeline
// regression test for issue #5560, using the exact two reproduction payloads from the report:
// an image block and a tool_use/tool_result pair sent to the InvokeModel route in Anthropic's
// native (non-Converse) shape must survive invoke -> Converse -> Bifrost conversion intact.
func TestToBedrockConverseRequest_InvokeAnthropicNativeContentBlocks(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("image block survives (issue Test 1)", func(t *testing.T) {
		raw := `{
			"anthropic_version": "bedrock-2023-05-31",
			"max_tokens": 1024,
			"messages": [{"role":"user","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngBase64Fixture + `"}},
				{"type":"text","text":"What color is this image? One word."}
			]}]
		}`

		var req BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

		converseReq := req.ToBedrockConverseRequest()
		require.NotNil(t, converseReq)

		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		require.NotNil(t, bifrostReq)

		var foundImage bool
		for _, msg := range bifrostReq.Input {
			if msg.Content == nil {
				continue
			}
			for _, cb := range msg.Content.ContentBlocks {
				if cb.Type == schemas.ResponsesInputMessageContentBlockTypeImage {
					require.NotNil(t, cb.ResponsesInputMessageContentBlockImage)
					require.NotNil(t, cb.ResponsesInputMessageContentBlockImage.ImageURL)
					assert.Equal(t, "data:image/png;base64,"+pngBase64Fixture, *cb.ResponsesInputMessageContentBlockImage.ImageURL)
					foundImage = true
				}
			}
		}
		assert.True(t, foundImage, "expected an input_image content block to survive the invoke->Converse->Bifrost pipeline")
	})

	t.Run("tool_use/tool_result pair survives (issue Test 2)", func(t *testing.T) {
		raw := `{
			"anthropic_version": "bedrock-2023-05-31",
			"max_tokens": 1024,
			"tools": [{"name":"get_time","description":"get current time","input_schema":{"type":"object","properties":{}}}],
			"messages": [
				{"role":"user","content":[{"type":"text","text":"what time is it"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_xyz789","name":"get_time","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_xyz789","content":"3:45 PM"}]}
			]
		}`

		var req BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

		converseReq := req.ToBedrockConverseRequest()
		require.NotNil(t, converseReq)

		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		require.NotNil(t, bifrostReq)

		var foundToolCall, foundToolResult bool
		for _, msg := range bifrostReq.Input {
			if msg.Type == nil || msg.ResponsesToolMessage == nil {
				continue
			}
			switch *msg.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				if msg.ResponsesToolMessage.CallID != nil && *msg.ResponsesToolMessage.CallID == "toolu_xyz789" {
					require.NotNil(t, msg.ResponsesToolMessage.Name)
					assert.Equal(t, "get_time", *msg.ResponsesToolMessage.Name)
					foundToolCall = true
				}
			case schemas.ResponsesMessageTypeFunctionCallOutput:
				if msg.ResponsesToolMessage.CallID != nil && *msg.ResponsesToolMessage.CallID == "toolu_xyz789" {
					require.NotNil(t, msg.ResponsesToolMessage.Output)
					require.NotNil(t, msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr)
					assert.Equal(t, "3:45 PM", *msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr)
					foundToolResult = true
				}
			}
		}
		assert.True(t, foundToolCall, "expected the tool_use block to survive as a function_call message")
		assert.True(t, foundToolResult, "expected the tool_result block to survive as a function_call_output message")
	})
}

// TestConvertSingleBedrockMessageToBifrostMessages_ImageBlock unit-tests Change 2 in isolation,
// using a struct-literal (Converse-native, non-JSON) BedrockContentBlock so it's independent of
// the UnmarshalJSON normalization above. This proves the fix for the broader gap identified
// during investigation: convertSingleBedrockMessageToBifrostMessages had no Image branch at all,
// so genuine /bedrock/converse traffic dropped images too, not just InvokeModel's Anthropic-shaped input.
func TestConvertSingleBedrockMessageToBifrostMessages_ImageBlock(t *testing.T) {
	imgBytes := pngBase64Fixture
	msg := &BedrockMessage{
		Role: BedrockMessageRoleUser,
		Content: []BedrockContentBlock{
			{Image: &BedrockImageSource{
				Format: "png",
				Source: BedrockImageSourceData{Bytes: &imgBytes},
			}},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result := convertSingleBedrockMessageToBifrostMessages(ctx, "", msg, false)

	require.Len(t, result, 1)
	require.NotNil(t, result[0].Content)
	require.Len(t, result[0].Content.ContentBlocks, 1)

	cb := result[0].Content.ContentBlocks[0]
	assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeImage, cb.Type)
	require.NotNil(t, cb.ResponsesInputMessageContentBlockImage)
	require.NotNil(t, cb.ResponsesInputMessageContentBlockImage.ImageURL)
	assert.Equal(t, "data:image/png;base64,"+imgBytes, *cb.ResponsesInputMessageContentBlockImage.ImageURL)
}

// TestBedrockInvokeRequest_UnmarshalJSON_TextContentBlockCacheControlSurvives is the regression
// test for the reviewer comment on this file's system-message cache_control fix: cache_control
// is handled for system messages (parseSystemMessages) and tools (convertAnthropicTools), but not
// for ordinary message content blocks. A plain text content block's cache_control has no
// BedrockContentBlock field to land on (only "cachePoint" is a recognized JSON key), so it must be
// unmarshalled from real JSON — a struct literal can't reproduce the bug since there's no field to
// set. Bedrock Converse expects a standalone trailing cachePoint entry instead.
// TestBedrockInvokeRequest_UnmarshalJSON_TitanMultimodalFieldsNotExtraParams pins that typed Titan
// embedding fields stay out of ExtraParams, so the raw copy cannot override the converted request.
func TestBedrockInvokeRequest_UnmarshalJSON_TitanMultimodalFieldsNotExtraParams(t *testing.T) {
	raw := `{"inputText":"a cat","inputImage":"aGVsbG8=","embeddingConfig":{"outputEmbeddingLength":256}}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	assert.Equal(t, "aGVsbG8=", req.InputImage)
	require.NotNil(t, req.EmbeddingConfig)
	require.NotNil(t, req.EmbeddingConfig.OutputEmbeddingLength)
	assert.Equal(t, 256, *req.EmbeddingConfig.OutputEmbeddingLength)
	assert.NotContains(t, req.ExtraParams, "inputImage")
	assert.NotContains(t, req.ExtraParams, "embeddingConfig")
}

func TestBedrockInvokeRequest_UnmarshalJSON_TextContentBlockCacheControlSurvives(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [{"role":"user","content":[
			{"type":"text","text":"Long context to cache.","cache_control":{"type":"ephemeral"}}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 2, "expected the text block plus a trailing standalone cachePoint entry")

	require.NotNil(t, req.Messages[0].Content[0].Text)
	assert.Equal(t, "Long context to cache.", *req.Messages[0].Content[0].Text)
	assert.Nil(t, req.Messages[0].Content[0].CachePoint)

	assert.Nil(t, req.Messages[0].Content[1].Text)
	require.NotNil(t, req.Messages[0].Content[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, req.Messages[0].Content[1].CachePoint.Type)
}

// TestBedrockInvokeRequest_UnmarshalJSON_ImageContentBlockCacheControlSurvives extends the
// text-block case to an image block, confirming applyMessageContentCacheControl's cache_control
// detection is block-type-agnostic (it queries the raw "cache_control" path directly, independent
// of which BedrockContentBlock.UnmarshalJSON normalization branch produced the block).
func TestBedrockInvokeRequest_UnmarshalJSON_ImageContentBlockCacheControlSurvives(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngBase64Fixture + `"},"cache_control":{"type":"ephemeral"}}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 2)

	require.NotNil(t, req.Messages[0].Content[0].Image)
	assert.Equal(t, "png", req.Messages[0].Content[0].Image.Format)

	require.NotNil(t, req.Messages[0].Content[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, req.Messages[0].Content[1].CachePoint.Type)
}

// TestBedrockInvokeRequest_UnmarshalJSON_ToolUseContentBlockCacheControlSurvives extends the
// same case to a tool_use block.
func TestBedrockInvokeRequest_UnmarshalJSON_ToolUseContentBlockCacheControlSurvives(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [{"role":"assistant","content":[
			{"type":"tool_use","id":"toolu_xyz789","name":"get_time","input":{},"cache_control":{"type":"ephemeral"}}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 2)

	require.NotNil(t, req.Messages[0].Content[0].ToolUse)
	assert.Equal(t, "toolu_xyz789", req.Messages[0].Content[0].ToolUse.ToolUseID)

	require.NotNil(t, req.Messages[0].Content[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, req.Messages[0].Content[1].CachePoint.Type)
}

// TestBedrockInvokeRequest_UnmarshalJSON_ToolResultContentBlockCacheControlSurvives covers
// cache_control on the tool_result block itself (not nested inside its content) — string content.
func TestBedrockInvokeRequest_UnmarshalJSON_ToolResultContentBlockCacheControlSurvives(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"toolu_xyz789","content":"3:45 PM","cache_control":{"type":"ephemeral"}}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 2)

	require.NotNil(t, req.Messages[0].Content[0].ToolResult)
	assert.Equal(t, "toolu_xyz789", req.Messages[0].Content[0].ToolResult.ToolUseID)

	require.NotNil(t, req.Messages[0].Content[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, req.Messages[0].Content[1].CachePoint.Type)
}

// TestBedrockInvokeRequest_UnmarshalJSON_ToolResultNestedContentCacheControlSurvives is the
// recursion case: cache_control nested inside a tool_result block's own array-form content
// (Anthropic allows an independent cache breakpoint there, separate from one on the tool_result
// block itself). applyMessageContentCacheControl must recurse into ToolResult.Content.
func TestBedrockInvokeRequest_UnmarshalJSON_ToolResultNestedContentCacheControlSurvives(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"toolu_xyz789","content":[
				{"type":"text","text":"Screenshot captured","cache_control":{"type":"ephemeral"}}
			]}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 1, "no cache_control on the tool_result block itself, so no top-level sibling")

	toolResult := req.Messages[0].Content[0].ToolResult
	require.NotNil(t, toolResult)
	require.Len(t, toolResult.Content, 2, "expected the nested text block plus a trailing standalone cachePoint entry")

	require.NotNil(t, toolResult.Content[0].Text)
	assert.Equal(t, "Screenshot captured", *toolResult.Content[0].Text)
	assert.Nil(t, toolResult.Content[0].CachePoint)

	assert.Nil(t, toolResult.Content[1].Text)
	require.NotNil(t, toolResult.Content[1].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, toolResult.Content[1].CachePoint.Type)
}

// TestBedrockInvokeRequest_UnmarshalJSON_ContentBlockNoCacheControlUnaffected is the regression
// guard: with no cache_control anywhere in the message content, applyMessageContentCacheControl
// must be a no-op — no injected CachePoint siblings, content byte-identical to pre-fix behavior.
func TestBedrockInvokeRequest_UnmarshalJSON_ContentBlockNoCacheControlUnaffected(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"messages": [
			{"role":"user","content":[{"type":"text","text":"what time is it"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_xyz789","name":"get_time","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_xyz789","content":"3:45 PM"}]}
		]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 3)
	for _, msg := range req.Messages {
		require.Len(t, msg.Content, 1, "no cache_control anywhere, so no CachePoint siblings should be injected")
		assert.Nil(t, msg.Content[0].CachePoint)
	}
}

// TestBedrockInvokeRequest_UnmarshalJSON_ConverseShapeContentUnaffected confirms genuine
// Converse-shaped messages (no Anthropic "type" discriminator, no cache_control keys at all —
// used by Nova and the native /bedrock/converse route sharing this same untyped-JSON path) are
// left untouched: applyMessageContentCacheControl's gjson lookups simply never match, since
// Converse-shaped input never carries a raw "cache_control" key.
func TestBedrockInvokeRequest_UnmarshalJSON_ConverseShapeContentUnaffected(t *testing.T) {
	raw := `{
		"messages": [{"role":"user","content":[
			{"text":"Say OK."},
			{"toolUse":{"toolUseId":"tooluse_1","name":"get_time","input":{}}},
			{"cachePoint":{"type":"default"}}
		]}]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 3, "no extra CachePoint siblings injected beyond the genuine one already present")

	require.NotNil(t, req.Messages[0].Content[0].Text)
	assert.Equal(t, "Say OK.", *req.Messages[0].Content[0].Text)

	require.NotNil(t, req.Messages[0].Content[1].ToolUse)
	assert.Equal(t, "tooluse_1", req.Messages[0].Content[1].ToolUse.ToolUseID)

	require.NotNil(t, req.Messages[0].Content[2].CachePoint)
	assert.Equal(t, BedrockCachePointTypeDefault, req.Messages[0].Content[2].CachePoint.Type)
}

// TestToBedrockConverseRequest_InvokeContentBlockCacheControlEndToEnd is the full-pipeline
// regression test for the reviewer comment: cache_control on an ordinary message content block,
// and cache_control nested inside a tool_result's own content, must both survive
// invoke -> Converse -> Bifrost conversion, the same way system/tool cache_control already does
// (TestToBedrockConverseRequest_InvokeCacheControlEndToEnd).
func TestToBedrockConverseRequest_InvokeContentBlockCacheControlEndToEnd(t *testing.T) {
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 16,
		"tools": [{"name":"get_time","description":"get current time","input_schema":{"type":"object","properties":{}}}],
		"messages": [
			{"role":"user","content":[{"type":"text","text":"what time is it","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_xyz789","name":"get_time","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_xyz789","content":[
				{"type":"text","text":"3:45 PM","cache_control":{"type":"ephemeral"}}
			]}]}
		]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))

	converseReq := req.ToBedrockConverseRequest()
	require.NotNil(t, converseReq)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)

	// Plain content-block cache breakpoint survived, landing on the text content block itself.
	var userTextMsg *schemas.ResponsesMessage
	for i := range bifrostReq.Input {
		if bifrostReq.Input[i].Content != nil {
			for _, cb := range bifrostReq.Input[i].Content.ContentBlocks {
				if cb.Text != nil && *cb.Text == "what time is it" {
					userTextMsg = &bifrostReq.Input[i]
				}
			}
		}
	}
	require.NotNil(t, userTextMsg, "expected the plain user text message in the converted input")
	lastBlock := userTextMsg.Content.ContentBlocks[len(userTextMsg.Content.ContentBlocks)-1]
	require.NotNil(t, lastBlock.CacheControl, "cache_control on an ordinary content block must survive")
	assert.Equal(t, schemas.CacheControlTypeEphemeral, lastBlock.CacheControl.Type)

	// Nested tool_result cache breakpoint survived too.
	var foundToolResult bool
	for i := range bifrostReq.Input {
		msg := bifrostReq.Input[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeFunctionCallOutput || msg.ResponsesToolMessage == nil {
			continue
		}
		if msg.ResponsesToolMessage.CallID == nil || *msg.ResponsesToolMessage.CallID != "toolu_xyz789" {
			continue
		}
		require.NotNil(t, msg.CacheControl, "cache_control nested inside tool_result.content must survive")
		assert.Equal(t, schemas.CacheControlTypeEphemeral, msg.CacheControl.Type)
		foundToolResult = true
	}
	assert.True(t, foundToolResult, "expected the tool_result message to survive as a function_call_output message")
}

// usesAnthropicInvokePath decides which Claude requests leave Converse for
// InvokeModel (#6825). Only a compact_20260112 edit on an Anthropic-family
// model qualifies; everything else must keep the Converse path it has today.
func TestUsesAnthropicInvokePath(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	compact := json.RawMessage(`{"edits":[{"type":"compact_20260112","trigger":{"type":"input_tokens","value":50000}}]}`)
	clearOnly := json.RawMessage(`{"edits":[{"type":"clear_tool_uses_20250919"}]}`)
	mixed := json.RawMessage(`{"edits":[{"type":"clear_tool_uses_20250919"},{"type":"compact_20260112"}]}`)

	tests := []struct {
		name  string
		model string
		cm    json.RawMessage
		want  bool
	}{
		{"claude with compaction edit", "us.anthropic.claude-sonnet-4-6", compact, true},
		{"claude with region prefix and compaction edit", "us-west-2/anthropic.claude-opus-4-6-v1", compact, true},
		{"claude with compaction among other edits", "anthropic.claude-sonnet-4-6", mixed, true},
		{"claude with clear_tool_uses only stays on converse", "anthropic.claude-sonnet-4-6", clearOnly, false},
		{"claude without context_management stays on converse", "anthropic.claude-sonnet-4-6", nil, false},
		{"claude with empty edits stays on converse", "anthropic.claude-sonnet-4-6", json.RawMessage(`{"edits":[]}`), false},
		{"nova with compaction edit stays on converse", "amazon.nova-pro-v1:0", compact, false},
		{"llama with compaction edit stays on converse", "meta.llama3-70b-instruct-v1:0", compact, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, usesAnthropicInvokePath(ctx, tt.model, tt.cm, nil))
		})
	}
}

func TestUsesAnthropicInvokePath_NilParams(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	require.False(t, chatUsesAnthropicInvokePath(ctx, &schemas.BifrostChatRequest{Model: "anthropic.claude-sonnet-4-6"}))
	require.False(t, responsesUsesAnthropicInvokePath(ctx, &schemas.BifrostResponsesRequest{Model: "anthropic.claude-sonnet-4-6"}))
	require.False(t, chatUsesAnthropicInvokePath(ctx, nil))
	require.False(t, responsesUsesAnthropicInvokePath(ctx, nil))
}

func TestInvokeURL_UsesRuntimeHostAndAction(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	key := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: schemas.NewSecretVar("us-east-1")}}

	url, region := provider.invokeURL(ctx, key, "us.anthropic.claude-sonnet-4-6", bedrockInvokeStreamAction)
	require.Equal(t, "us-east-1", region)
	require.Equal(t, "https://bedrock-runtime.us-east-1.amazonaws.com/model/us.anthropic.claude-sonnet-4-6/invoke-with-response-stream", url)

	url, _ = provider.invokeURL(ctx, key, "eu-west-1/anthropic.claude-opus-4-6-v1", bedrockInvokeAction)
	require.Equal(t, "https://bedrock-runtime.eu-west-1.amazonaws.com/model/anthropic.claude-opus-4-6-v1/invoke", url)
}

// The /anthropic/v1/messages ingress (the path in #6825) does not populate the
// raw Params.ContextManagement field. AnthropicMessageRequest.ToBifrostResponsesRequest
// stores a typed *anthropic.ContextManagement under ExtraParams["context_management"],
// and older callers may store a plain map there. The routing predicate must see
// all three shapes, or the reporter's traffic never leaves Converse.
func TestUsesAnthropicInvokePath_ExtraParamsShapes(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	model := "us.anthropic.claude-opus-4-8"
	typed := &anthropic.ContextManagement{
		Edits: []anthropic.ContextManagementEdit{{Type: anthropic.ContextManagementEditTypeCompact}},
	}
	asMap := map[string]interface{}{
		"edits": []interface{}{map[string]interface{}{"type": "compact_20260112"}},
	}
	clearTyped := &anthropic.ContextManagement{
		Edits: []anthropic.ContextManagementEdit{{Type: anthropic.ContextManagementEditTypeClearToolUses}},
	}

	t.Run("responses typed pointer in extra params routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{"context_management": typed},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("responses map in extra params routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{"context_management": asMap},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("chat typed pointer in extra params routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{Model: model, Params: &schemas.ChatParameters{
			ExtraParams: map[string]interface{}{"context_management": typed},
		}}
		require.True(t, chatUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("clear-only typed pointer stays on converse", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{"context_management": clearTyped},
		}}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("raw field wins even when extra params is unrelated", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			ContextManagement: json.RawMessage(`{"edits":[{"type":"compact_20260112"}]}`),
			ExtraParams:       map[string]interface{}{"context_management": clearTyped},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
}

// Supported safeguards requests use InvokeModel so the native field and beta
// reach Claude together. Absent or unsupported safeguards preserve Converse.
func TestResponsesUsesAnthropicInvokePath_Safeguards(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	model := "us.anthropic.claude-sonnet-5"

	t.Run("nonempty safeguards diverts to invoke", func(t *testing.T) {
		for _, v := range []interface{}{
			json.RawMessage(`{"check":"auto_mode"}`),
			[]byte(`{"check":"auto_mode"}`),
			json.RawMessage(``),
			nil,
		} {
			req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
				ExtraParams: map[string]interface{}{"safeguards": v},
			}}
			want := extraParamsHasSafeguards(req.Params.ExtraParams)
			require.Equal(t, want, responsesUsesAnthropicInvokePath(ctx, req))
			require.Equal(t, want, chatUsesAnthropicInvokePath(ctx, &schemas.BifrostChatRequest{Model: model, Params: &schemas.ChatParameters{ExtraParams: req.Params.ExtraParams}}))
		}
	})
	t.Run("absent safeguards stays on converse", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{}}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("unsupported model stays on converse", func(t *testing.T) {
		extra := map[string]interface{}{"safeguards": json.RawMessage(`{"check":"auto_mode"}`)}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, &schemas.BifrostResponsesRequest{Model: "us.anthropic.claude-haiku-4-5", Params: &schemas.ResponsesParameters{ExtraParams: extra}}))
		require.False(t, chatUsesAnthropicInvokePath(ctx, &schemas.BifrostChatRequest{Model: "us.anthropic.claude-haiku-4-5", Params: &schemas.ChatParameters{ExtraParams: extra}}))
	})
	t.Run("catalog can disable invoke routing", func(t *testing.T) {
		schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
			return &schemas.ModelCapabilities{SupportsSafeguards: schemas.Ptr(false)}
		})
		defer schemas.SetCapabilityResolver(nil)
		extra := map[string]interface{}{"safeguards": json.RawMessage(`{"check":"auto_mode"}`)}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{ExtraParams: extra}}))
		require.False(t, chatUsesAnthropicInvokePath(ctx, &schemas.BifrostChatRequest{Model: model, Params: &schemas.ChatParameters{ExtraParams: extra}}))
	})
	t.Run("non-anthropic model stays on converse even with safeguards", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: "us.amazon.nova-lite-v1:0", Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{"safeguards": json.RawMessage(`{"check":"auto_mode"}`)},
		}}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	// Catalog overrides remain authoritative for model support.
	t.Run("datasheet-enabled pair diverts to invoke", func(t *testing.T) {
		yes := true
		schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if p == schemas.Bedrock {
				return &schemas.ModelCapabilities{SupportsSafeguards: &yes}
			}
			return nil
		})
		defer schemas.SetCapabilityResolver(nil)

		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			ExtraParams: map[string]interface{}{"safeguards": json.RawMessage(`{"check":"auto_mode"}`)},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
}

// The InvokeModel route (and Mantle) go through fasthttp, whose path
// normalisation decodes a percent-encoded inference-profile ARN in the model
// segment. The provider must build its fasthttp clients with that disabled;
// the streaming client is a clone, so the flag must survive cloning too.
func TestNewBedrockProvider_FasthttpClientsPreservePathEncoding(t *testing.T) {
	provider, err := NewBedrockProvider(&schemas.ProviderConfig{
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 1},
	}, noopLogger{})
	require.NoError(t, err)
	require.True(t, provider.mantleClient.DisablePathNormalizing, "unary fasthttp client must preserve percent-encoded model paths")
	require.True(t, provider.mantleStreamingClient.DisablePathNormalizing, "streaming fasthttp client (a clone) must preserve percent-encoded model paths")
}

// writeInvokeChunk frames one native Anthropic SSE event the way
// InvokeModelWithResponseStream does: a "chunk" event whose payload is
// {"bytes": base64(event JSON)}.
func writeInvokeChunk(t *testing.T, w io.Writer, eventJSON string) {
	t.Helper()
	payload := []byte(`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(eventJSON)) + `"}`)
	writeEventStreamEvent(t, w, "chunk", payload)
}

func TestInvokeEventStreamReader_YieldsAnthropicEvents(t *testing.T) {
	var buf bytes.Buffer
	writeInvokeChunk(t, &buf, `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}`)
	writeInvokeChunk(t, &buf, `{"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":""}}`)
	writeInvokeChunk(t, &buf, `{"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"summary"}}`)

	reader := newInvokeEventStreamReader(&buf)

	eventType, data, err := reader.ReadEvent()
	require.NoError(t, err)
	require.Equal(t, "message_start", eventType)
	require.Contains(t, string(data), `"id":"msg_1"`)

	eventType, data, err = reader.ReadEvent()
	require.NoError(t, err)
	require.Equal(t, "content_block_start", eventType)
	require.Contains(t, string(data), `"type":"compaction"`)

	eventType, data, err = reader.ReadEvent()
	require.NoError(t, err)
	require.Equal(t, "content_block_delta", eventType)
	require.Contains(t, string(data), `"compaction_delta"`)

	_, _, err = reader.ReadEvent()
	require.ErrorIs(t, err, io.EOF)
}

func TestInvokeEventStreamReader_ExceptionFrameIsAnError(t *testing.T) {
	var buf bytes.Buffer
	enc := eventstream.NewEncoder()
	headers := eventstream.Headers{
		{Name: ":message-type", Value: eventstream.StringValue("exception")},
		{Name: ":exception-type", Value: eventstream.StringValue("validationException")},
		{Name: ":content-type", Value: eventstream.StringValue("application/json")},
	}
	require.NoError(t, enc.Encode(&buf, eventstream.Message{
		Headers: headers,
		Payload: []byte(`{"message":"compaction trigger must be at least 50000 tokens"}`),
	}))

	reader := newInvokeEventStreamReader(&buf)
	_, _, err := reader.ReadEvent()
	require.Error(t, err)
	require.Contains(t, err.Error(), "compaction trigger must be at least 50000 tokens")

	// The error must carry the classified BifrostError so the shared stream
	// loop can forward it unchanged: validationException is terminal.
	var carrier providerUtils.BifrostErrorCarrier
	require.ErrorAs(t, err, &carrier)
	typed := carrier.BifrostError()
	require.NotNil(t, typed)
	assert.True(t, typed.IsBifrostError, "validationException is not retryable")
	require.NotNil(t, typed.Type)
	assert.Equal(t, "validationException", *typed.Type)
}

func TestInvokeEventStreamReader_RetryableExceptionKeepsClassification(t *testing.T) {
	var buf bytes.Buffer
	writeEventStreamException(t, &buf, "throttlingException", "slow down")

	_, _, err := newInvokeEventStreamReader(&buf).ReadEvent()
	var carrier providerUtils.BifrostErrorCarrier
	require.ErrorAs(t, err, &carrier)
	typed := carrier.BifrostError()
	require.NotNil(t, typed)
	assert.False(t, typed.IsBifrostError, "throttlingException must stay retryable")
	require.NotNil(t, typed.StatusCode)
	assert.Equal(t, 429, *typed.StatusCode)
}

func TestInvokeEventStreamReader_SkipsEmptyChunks(t *testing.T) {
	var buf bytes.Buffer
	writeEventStreamEvent(t, &buf, "chunk", []byte(`{"bytes":""}`))
	writeInvokeChunk(t, &buf, `{"type":"message_stop"}`)

	reader := newInvokeEventStreamReader(&buf)
	eventType, _, err := reader.ReadEvent()
	require.NoError(t, err)
	require.Equal(t, "message_stop", eventType)
}

// newTestInvokeStreamServer serves one AWS event-stream exception frame on any
// request, over TLS because the InvokeModel URL is always https, and points the
// provider's fasthttp streaming client at it.
func newTestInvokeStreamServer(t *testing.T, excType, msg string) (*BedrockProvider, func()) {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		writeEventStreamException(t, w, excType, msg)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	provider := newTestProviderWithServer(t, ts)
	addr := strings.TrimPrefix(ts.URL, "https://")
	provider.mantleStreamingClient = &fasthttp.Client{
		Dial:                   func(string) (net.Conn, error) { return net.Dial("tcp", addr) },
		TLSConfig:              &tls.Config{InsecureSkipVerify: true},
		DisablePathNormalizing: true,
		ReadTimeout:            5 * time.Second,
		WriteTimeout:           5 * time.Second,
	}
	return provider, ts.Close
}

// A retryable AWS exception delivered as the first InvokeModelWithResponseStream
// frame must reach the caller with the same classification the Converse path
// gives it (IsBifrostError:false plus the mapped status), so the retry gate in
// executeRequestWithRetries can act on it. Mirrors
// TestChatCompletionStream_RetryableException_ChunkIsRetryable for the invoke route.
func TestInvokeAnthropicResponsesStream_RetryableException_ChunkIsRetryable(t *testing.T) {
	tests := []struct {
		excType        string
		expectedStatus int
	}{
		{"throttlingException", 429},
		{"serviceUnavailableException", 503},
	}
	for _, tc := range tests {
		t.Run(tc.excType, func(t *testing.T) {
			provider, closeServer := newTestInvokeStreamServer(t, tc.excType, "please retry")
			defer closeServer()

			role := schemas.ResponsesInputMessageRoleUser
			text := "hello"
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "anthropic.claude-sonnet-4-5",
				Input:    []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}},
				Params: &schemas.ResponsesParameters{
					ContextManagement: json.RawMessage(`{"edits":[{"type":"compact_20260112"}]}`),
				},
			}
			streamChan, bifrostErr := provider.ResponsesStream(testBedrockCtx(), noopPostHookRunner, nil, testBedrockKey(), req)
			require.Nil(t, bifrostErr, "expected the exception to surface as a stream chunk")
			require.NotNil(t, streamChan)

			var errChunk *schemas.BifrostStreamChunk
			for chunk := range streamChan {
				if chunk != nil && chunk.BifrostError != nil {
					errChunk = chunk
					break
				}
			}
			for range streamChan {
			}

			require.NotNil(t, errChunk, "expected error chunk for %s", tc.excType)
			assert.False(t, errChunk.BifrostError.IsBifrostError,
				"%s must be IsBifrostError:false so the retry gate can retry it", tc.excType)
			require.NotNil(t, errChunk.BifrostError.StatusCode,
				"%s must carry a StatusCode for the retry gate", tc.excType)
			assert.Equal(t, tc.expectedStatus, *errChunk.BifrostError.StatusCode,
				"%s must map to HTTP %d", tc.excType, tc.expectedStatus)
		})
	}
}

// Tool search is the second InvokeModel-only feature on Bedrock: "On Amazon
// Bedrock, server-side tool search is available only through the InvokeModel
// API, not the Converse API."
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
// A request that carries a tool_search tool, or any tool with defer_loading
// (which only means something alongside tool search), must leave Converse.
func TestUsesAnthropicInvokePath_ToolSearch(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	model := "us.anthropic.claude-opus-4-6-v1"
	deferred := true

	t.Run("responses tool_search tool routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeToolSearch, Name: schemas.Ptr("tool_search_tool_regex")}},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("responses deferred function tool routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather"), DeferLoading: &deferred}},
		}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("responses plain function tool stays on converse", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather")}},
		}}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("chat dated tool_search type routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{Model: model, Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{Type: "tool_search_tool_regex_20251119"}},
		}}
		require.True(t, chatUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("chat deferred function tool routes to invoke", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{Model: model, Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_weather"}, DeferLoading: &deferred}},
		}}
		require.True(t, chatUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("nova with tool_search stays on converse", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: "amazon.nova-pro-v1:0", Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeToolSearch, Name: schemas.Ptr("tool_search_tool_regex")}},
		}}
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
}

// Converse drops Claude's client tools (computer, bash, text editor), so a Claude
// Responses request that carries one must take InvokeModel. Nova has none of them
// and stays on Converse.
func TestUsesAnthropicInvokePath_ComputerTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	for _, toolType := range []schemas.ResponsesToolType{
		schemas.ResponsesToolTypeComputer,
		schemas.ResponsesToolTypeComputerUsePreview,
		schemas.ResponsesToolTypeLocalShell,
		schemas.ResponsesToolType(anthropic.AnthropicToolTypeTextEditor20250124),
		schemas.ResponsesToolType(anthropic.AnthropicToolTypeTextEditor20250429),
		schemas.ResponsesToolType(anthropic.AnthropicToolTypeTextEditor20250728),
	} {
		t.Run(string(toolType)+" on claude routes to invoke", func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{Model: "us.anthropic.claude-opus-5-5", Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{{Type: toolType}},
			}}
			require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
		})
		t.Run(string(toolType)+" on nova stays on converse", func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{Model: "amazon.nova-pro-v1:0", Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{{Type: toolType}},
			}}
			require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
		})
	}
}

// Converse has no content block for tool_addition / tool_removal, so a request carrying
// them (or a replayed compaction with tool_changes) must reach InvokeModel to keep them.
func TestResponsesUsesAnthropicInvokePath_ToolChanges(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	model := "us.anthropic.claude-opus-5-5"
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)}}
	}
	system := func(blocks ...schemas.ResponsesMessageContentBlock) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks}}
	}
	developer := func(blocks ...schemas.ResponsesMessageContentBlock) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper), Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks}}
	}
	text := schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("reminder")}
	removal := schemas.ResponsesMessageContentBlock{
		Type:       schemas.ResponsesInputMessageContentBlockTypeToolRemoval,
		ToolChange: &schemas.ResponsesToolChangeTarget{Type: schemas.ResponsesToolChangeTargetTypeToolReference, Name: schemas.Ptr("get_weather")},
	}
	addition := schemas.ResponsesMessageContentBlock{
		Type:       schemas.ResponsesInputMessageContentBlockTypeToolAddition,
		ToolChange: &schemas.ResponsesToolChangeTarget{Type: schemas.ResponsesToolChangeTargetTypeToolReference, Name: schemas.Ptr("get_weather")},
	}
	compaction := schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant), Content: &schemas.ResponsesMessageContent{
		ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type:                                    schemas.ResponsesOutputMessageContentTypeCompaction,
			ResponsesOutputMessageContentCompaction: &schemas.ResponsesOutputMessageContentCompaction{Summary: "s", ToolChanges: []schemas.ResponsesMessageContentBlock{addition}},
		}},
	}}

	for _, tc := range []struct {
		name  string
		model string
		input []schemas.ResponsesMessage
		want  bool
	}{
		{"tool_removal on a system message routes to invoke", model, []schemas.ResponsesMessage{user("hi"), system(text, removal)}, true},
		{"tool_addition on a system message routes to invoke", model, []schemas.ResponsesMessage{user("hi"), system(addition)}, true},
		{"tool_addition on a developer message routes to invoke", model, []schemas.ResponsesMessage{user("hi"), developer(addition)}, true},
		{"compaction tool_changes route to invoke", model, []schemas.ResponsesMessage{user("hi"), compaction, user("go on")}, true},
		{"plain system message stays on converse", model, []schemas.ResponsesMessage{user("hi"), system(text)}, false},
		{"non-Claude model stays on converse", "amazon.nova-pro-v1:0", []schemas.ResponsesMessage{user("hi"), system(removal)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{Model: tc.model, Input: tc.input, Params: &schemas.ResponsesParameters{}}
			require.Equal(t, tc.want, responsesUsesAnthropicInvokePath(ctx, req))
		})
	}
	t.Run("nil params still routes on input", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Model: model, Input: []schemas.ResponsesMessage{user("hi"), system(removal)}}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
}

// BenchmarkResponsesUsesAnthropicInvokePath measures the Converse-vs-InvokeModel decision on a
// 400-turn Claude Code input: the common case (no tool-change blocks, full walk) and one with a
// tool_removal block near the end.
func BenchmarkResponsesUsesAnthropicInvokePath(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	build := func(withToolChange bool) *schemas.BifrostResponsesRequest {
		input := make([]schemas.ResponsesMessage, 0, 401)
		for i := range 400 {
			role := schemas.ResponsesInputMessageRoleUser
			if i%2 == 1 {
				role = schemas.ResponsesInputMessageRoleAssistant
			}
			input = append(input, schemas.ResponsesMessage{Role: schemas.Ptr(role), Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("x")}},
			}})
		}
		if withToolChange {
			input = append(input, schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type:       schemas.ResponsesInputMessageContentBlockTypeToolRemoval,
					ToolChange: &schemas.ResponsesToolChangeTarget{Type: schemas.ResponsesToolChangeTargetTypeToolReference, Name: schemas.Ptr("Old")},
				}},
			}})
		}
		return &schemas.BifrostResponsesRequest{
			Model: "us.anthropic.claude-opus-5-5", Input: input,
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather")}}},
		}
	}
	for _, bc := range []struct {
		name string
		req  *schemas.BifrostResponsesRequest
	}{
		{"no tool-change blocks", build(false)},
		{"one tool_removal block", build(true)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = responsesUsesAnthropicInvokePath(ctx, bc.req)
			}
		})
	}
}

// Bedrock rejects a toolset pair tagged on one half only. The InvokeModel body
// must carry the toolset bare and toolset_name on both the tool_use and its tool_result.
func TestInvokeAnthropicBody_ComputerToolsetReplayKeepsToolsetName(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Click the red square."},
		{"type":"function_call","id":"fc_1","call_id":"toolu_bdrk_01","name":"screenshot","arguments":"{}","toolset_name":"computer","status":"completed"},
		{"type":"function_call_output","call_id":"toolu_bdrk_01","output":"captured","toolset_name":"computer"}
	]`), &input))
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-opus-5-5",
		Input:    input,
		Params:   &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeComputer}}},
	}
	require.True(t, responsesUsesAnthropicInvokePath(ctx, req))

	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(req.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	tools := gjson.GetBytes(body, "tools").Array()
	require.Len(t, tools, 1, "body=%s", body)
	assert.Equal(t, "computer_toolset_20260801", tools[0].Get("type").String(), "body=%s", body)
	assert.False(t, tools[0].Get("name").Exists(), "a toolset entry rejects name: %s", body)
	assert.False(t, gjson.GetBytes(body, "anthropic_beta").Exists(), "the toolset needs no beta on InvokeModel: %s", body)
	call := gjson.GetBytes(body, "messages.1.content.0")
	assert.Equal(t, "tool_use", call.Get("type").String(), "body=%s", body)
	assert.Equal(t, "screenshot", call.Get("name").String())
	assert.Equal(t, "computer", call.Get("toolset_name").String(), "body=%s", body)
	result := gjson.GetBytes(body, "messages.2.content.0")
	assert.Equal(t, "tool_result", result.Get("type").String(), "body=%s", body)
	assert.Equal(t, "computer", result.Get("toolset_name").String(), "body=%s", body)
}

// A /v1/responses client replays Claude's tool search as the JSON tool_search_call
// Bifrost returned. The InvokeModel body must carry it back as the server_tool_use +
// tool_search_tool_result pair (references nested in content), not drop it.
func TestInvokeAnthropicBody_ToolSearchReplayKeepsServerBlocks(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Summarize source 1"},
		{"id":"srvtoolu_bdrk_01","arguments":{"query":"summarize_source_1"},"call_id":"srvtoolu_bdrk_01","status":"completed","type":"tool_search_call","name":"tool_search_tool_bm25","tool_references":["summarize_source_1"]},
		{"type":"function_call","id":"fc_1","call_id":"toolu_bdrk_01","name":"summarize_source_1","arguments":"{\"request\":\"summarize\"}","status":"completed"},
		{"type":"function_call_output","call_id":"toolu_bdrk_01","output":"Harry James Potter was born 31 July 1980."}
	]`), &input))
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-opus-4-6-v1",
		Input:    input,
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeToolSearch, Name: new("tool_search_tool_bm25")},
			{
				Type: schemas.ResponsesToolTypeFunction, Name: new("summarize_source_1"), DeferLoading: new(true),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
		}},
	}
	require.True(t, responsesUsesAnthropicInvokePath(ctx, req))

	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(req.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	assistant := gjson.GetBytes(body, "messages.1")
	require.Equal(t, "assistant", assistant.Get("role").String(), "body=%s", body)
	assert.Equal(t, "server_tool_use", assistant.Get("content.0.type").String(), "body=%s", body)
	assert.Equal(t, "srvtoolu_bdrk_01", assistant.Get("content.0.id").String())
	assert.Equal(t, "tool_search_tool_bm25", assistant.Get("content.0.name").String())
	assert.Equal(t, "summarize_source_1", assistant.Get("content.0.input.query").String())
	assert.Equal(t, "tool_search_tool_result", assistant.Get("content.1.type").String(), "body=%s", body)
	assert.Equal(t, "srvtoolu_bdrk_01", assistant.Get("content.1.tool_use_id").String())
	assert.Equal(t, "tool_search_tool_search_result", assistant.Get("content.1.content.type").String(), "body=%s", body)
	assert.Equal(t, "summarize_source_1", assistant.Get("content.1.content.tool_references.0.tool_name").String())
	assert.Equal(t, "tool_use", assistant.Get("content.2.type").String())
	assert.Equal(t, "toolu_bdrk_01", assistant.Get("content.2.id").String())
}

// CountTokens stays on the Converse count-tokens envelope for ordinary
// requests, but a request that is routed to InvokeModel must be counted with
// the same body it will be sent with. AWS's CountTokens input is a union of
// "converse" and "invokeModel" ({"body": <base64 of the InvokeModel body>}):
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokensInput.html
func TestBedrockCountTokensBody_UsesInvokeModelInputForRoutedRequests(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	provider := &BedrockProvider{}
	role := schemas.ResponsesInputMessageRoleUser
	text := "Hello!"
	input := []schemas.ResponsesMessage{{Role: &role, Content: &schemas.ResponsesMessageContent{ContentStr: &text}}}

	t.Run("compaction request counts via invokeModel", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", Input: input, Params: &schemas.ResponsesParameters{
			ContextManagement: json.RawMessage(`{"edits":[{"type":"compact_20260112"}]}`),
		}}
		body, err := provider.buildCountTokensBody(ctx, req)
		require.NoError(t, err)
		encoded := gjson.GetBytes(body, "input.invokeModel.body").String()
		require.NotEmpty(t, encoded, "expected input.invokeModel.body, got %s", string(body))
		require.False(t, gjson.GetBytes(body, "input.converse").Exists(), "union must carry one member: %s", string(body))
		decoded, decErr := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, decErr)
		require.Equal(t, "bedrock-2023-05-31", gjson.GetBytes(decoded, "anthropic_version").String(), "decoded body: %s", string(decoded))
		require.Equal(t, "compact_20260112", gjson.GetBytes(decoded, "context_management.edits.0.type").String())
	})
	t.Run("tool_search request counts via invokeModel", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", Input: input, Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeToolSearch, Name: schemas.Ptr("tool_search_tool_regex")}},
		}}
		body, err := provider.buildCountTokensBody(ctx, req)
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(body, "input.invokeModel.body").Exists(), "expected invokeModel input, got %s", string(body))
	})
	t.Run("plain request counts via converse", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", Input: input}
		body, err := provider.buildCountTokensBody(ctx, req)
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(body, "input.converse").Exists(), "expected converse input, got %s", string(body))
		require.False(t, gjson.GetBytes(body, "input.invokeModel").Exists())
	})
}

// TestToBedrockConverseRequest_InvokeToolSearchEndToEnd is the full-pipeline regression
// test for #7155: a tool-search request arriving on the Bedrock-native invoke ingress
// (POST /bedrock/model/{modelId}/invoke) must keep the tool_search_tool_* server tool and
// the per-tool defer_loading flag through the mandatory invoke -> Converse -> neutral
// conversion, so #6908's egress predicate (responsesUsesAnthropicInvokePath) can pick
// InvokeModel. AWS restricts server-side tool search to InvokeModel, never Converse:
// "On Amazon Bedrock, server-side tool search is available only through the InvokeModel
// API, not the Converse API."
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
func TestToBedrockConverseRequest_InvokeToolSearchEndToEnd(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})

	deferredTool := anthropicToolMap("get_weather", nil)
	deferredTool["defer_loading"] = true

	req := &BedrockInvokeRequest{
		ModelID: "us.anthropic.claude-sonnet-4-6-v1:0",
		Messages: []BedrockMessage{{
			Role:    BedrockMessageRoleUser,
			Content: []BedrockContentBlock{{Text: schemas.Ptr("What is the weather in Paris? Use your tools.")}},
		}},
		Tools: []interface{}{
			map[string]interface{}{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"},
			deferredTool,
		},
	}

	converseReq := req.ToBedrockConverseRequest()
	responsesReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, responsesReq.Params)

	var sawToolSearch, sawDeferred bool
	for _, tool := range responsesReq.Params.Tools {
		if tool.Type == schemas.ResponsesToolTypeToolSearch {
			sawToolSearch = true
			require.NotNil(t, tool.Name, "tool_search variant must survive on Name")
			assert.Equal(t, "tool_search_tool_regex", *tool.Name)
		}
		if tool.Name != nil && *tool.Name == "get_weather" && tool.DeferLoading != nil {
			sawDeferred = *tool.DeferLoading
		}
	}
	assert.True(t, sawToolSearch, "tool_search_tool_* dropped by the invoke ingress: %+v", responsesReq.Params.Tools)
	assert.True(t, sawDeferred, "defer_loading dropped by the invoke ingress: %+v", responsesReq.Params.Tools)

	assert.True(t, responsesUsesAnthropicInvokePath(ctx, responsesReq),
		"a tool-search request on the invoke ingress must route to InvokeModel, not Converse")
}

// The invoke ingress must carry Claude's client tools (computer, bash, text editor)
// as typed tools, not as same-named custom tools with no schema (#9522), so the
// request routes to InvokeModel and the body sent to AWS names the native tools.
func TestToBedrockConverseRequest_InvokeClientToolsEndToEnd(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	req := &BedrockInvokeRequest{
		ModelID: "us.anthropic.claude-sonnet-4-6",
		Messages: []BedrockMessage{{
			Role:    BedrockMessageRoleUser,
			Content: []BedrockContentBlock{{Text: schemas.Ptr("Take a screenshot.")}},
		}},
		Tools: []interface{}{
			map[string]interface{}{"type": "computer_20250124", "name": "computer", "display_width_px": float64(1024), "display_height_px": float64(768), "display_number": float64(2)},
			map[string]interface{}{"type": "bash_20250124", "name": "bash"},
			map[string]interface{}{"type": "text_editor_20250728", "name": "str_replace_based_edit_tool", "max_characters": float64(500), "cache_control": map[string]interface{}{"type": "ephemeral"}},
			anthropicToolMap("get_weather", nil),
		},
		ToolChoice: map[string]interface{}{"type": "tool", "name": "computer"},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)
	require.Len(t, toolConfig.Tools, 4)
	for i := 0; i < 3; i++ {
		assert.Nil(t, toolConfig.Tools[i].ToolSpec, "client tool %d must not become a schema-less custom tool", i)
		require.NotNil(t, toolConfig.Tools[i].AnthropicClientTool, "client tool %d", i)
	}
	require.NotNil(t, toolConfig.Tools[3].ToolSpec)

	converseReq := req.ToBedrockConverseRequest()
	responsesReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	require.NotNil(t, responsesReq.Params)
	tools := responsesReq.Params.Tools
	require.Len(t, tools, 4, "%+v", tools)
	assert.Equal(t, schemas.ResponsesToolTypeComputerUsePreview, tools[0].Type)
	require.NotNil(t, tools[0].ResponsesToolComputerUsePreview)
	assert.Equal(t, 1024, tools[0].ResponsesToolComputerUsePreview.DisplayWidth)
	assert.Equal(t, 768, tools[0].ResponsesToolComputerUsePreview.DisplayHeight)
	require.NotNil(t, tools[0].ResponsesToolComputerUsePreview.DisplayNumber, "display_number must survive the invoke ingress")
	assert.Equal(t, 2, *tools[0].ResponsesToolComputerUsePreview.DisplayNumber)
	assert.Equal(t, schemas.ResponsesToolTypeLocalShell, tools[1].Type)
	assert.Equal(t, schemas.ResponsesToolType(anthropic.AnthropicToolTypeTextEditor20250728), tools[2].Type)
	require.NotNil(t, tools[2].MaxCharacters, "max_characters must survive the invoke ingress, as on /anthropic")
	assert.Equal(t, 500, *tools[2].MaxCharacters)
	require.NotNil(t, tools[2].CacheControl, "cache_control must survive the invoke ingress")
	assert.Equal(t, schemas.ResponsesToolTypeFunction, tools[3].Type)

	require.True(t, responsesUsesAnthropicInvokePath(ctx, responsesReq),
		"a client-tool request on the invoke ingress must route to InvokeModel, not Converse")

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, responsesReq, provider.invokeBuildConfig(responsesReq.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	out := gjson.GetBytes(body, "tools").Array()
	require.Len(t, out, 4, "body=%s", body)
	// The shared egress picks the model's computer-use generation, as on /anthropic.
	assert.Equal(t, "computer_20251124", out[0].Get("type").String(), "body=%s", body)
	assert.Contains(t, gjson.GetBytes(body, "anthropic_beta").String(), "computer-use-2025-11-24", "body=%s", body)
	assert.Equal(t, int64(1024), out[0].Get("display_width_px").Int(), "body=%s", body)
	assert.Equal(t, int64(768), out[0].Get("display_height_px").Int(), "body=%s", body)
	assert.Equal(t, int64(2), out[0].Get("display_number").Int(), "a supplied display_number must reach Bedrock, not the default 1: %s", body)
	assert.Equal(t, "bash_20250124", out[1].Get("type").String(), "body=%s", body)
	assert.Equal(t, "text_editor_20250728", out[2].Get("type").String(), "body=%s", body)
	assert.Equal(t, "str_replace_based_edit_tool", out[2].Get("name").String(), "body=%s", body)
	assert.Equal(t, int64(500), out[2].Get("max_characters").Int(), "body=%s", body)
	assert.Equal(t, "ephemeral", out[2].Get("cache_control.type").String(), "body=%s", body)
	assert.False(t, out[0].Get("input_schema").Exists(), "a client tool carries no input_schema: %s", body)
	assert.Equal(t, "tool", gjson.GetBytes(body, "tool_choice.type").String(), "body=%s", body)
	assert.Equal(t, "computer", gjson.GetBytes(body, "tool_choice.name").String(), "body=%s", body)
}

// InvokeModel's computer tool_use decodes to a computer_call, which carries its
// input as a typed action, not Name/Arguments. The invoke egress must hand the
// client back a tool_use it can run: name "computer" and the action as input (#9522).
func TestToBedrockInvokeMessagesResponse_ComputerToolUseKeepsNameAndInput(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var anthropicResp anthropic.AnthropicMessageResponse
	require.NoError(t, sonic.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5","stop_reason":"tool_use",
		"content":[{"type":"tool_use","id":"toolu_1","name":"computer","input":{"action":"screenshot"}},
		{"type":"tool_use","id":"toolu_2","name":"bash","input":{"command":"ls -la /"}},
		{"type":"tool_use","id":"toolu_3","name":"computer","input":{"action":"wait","duration":5}}],
		"usage":{"input_tokens":10,"output_tokens":5}}`), &anthropicResp))

	out, err := ToBedrockInvokeMessagesResponse(ctx, anthropicResp.ToBifrostResponsesResponse(ctx))
	require.NoError(t, err)
	encoded, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)

	blocks := gjson.GetBytes(encoded, "content").Array()
	require.Len(t, blocks, 3, "body: %s", encoded)
	assert.Equal(t, "tool_use", blocks[0].Get("type").String(), "body: %s", encoded)
	assert.Equal(t, "toolu_1", blocks[0].Get("id").String(), "body: %s", encoded)
	assert.Equal(t, "computer", blocks[0].Get("name").String(), "body: %s", encoded)
	assert.Equal(t, "screenshot", blocks[0].Get("input.action").String(), "body: %s", encoded)
	assert.Equal(t, "bash", blocks[1].Get("name").String(), "body: %s", encoded)
	assert.Equal(t, "ls -la /", blocks[1].Get("input.command").String(), "body: %s", encoded)
	// A non-default wait duration must come back as the model sent it, not the default 2.
	assert.Equal(t, "computer", blocks[2].Get("name").String(), "body: %s", encoded)
	assert.Equal(t, "wait", blocks[2].Get("input.action").String(), "body: %s", encoded)
	assert.Equal(t, float64(5), blocks[2].Get("input.duration").Float(), "body: %s", encoded)
	assert.Equal(t, "tool_use", gjson.GetBytes(encoded, "stop_reason").String(), "body: %s", encoded)
}

// The streaming sibling: a computer call's action only arrives on output_item.done,
// so the invoke stream must emit the whole tool_use there, with the action as an
// input_json_delta, instead of a nameless block with no input (#9522).
func TestToAnthropicInvokeStreamBytes_ComputerToolUseStreamsAction(t *testing.T) {
	for _, tc := range []struct{ name, first, rest, want string }{
		{"screenshot", `{\"action\":`, `\"screenshot\"}`, `{"action":"screenshot"}`},
		// A non-default wait duration must stream as the model sent it, not the default 2.
		{"wait with duration", `{\"action\":\"wait\",`, `\"duration\":5}`, `{"action":"wait","duration":5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			state := anthropic.AcquireAnthropicResponsesStreamState()
			defer anthropic.ReleaseAnthropicResponsesStreamState(state)

			var events []map[string]interface{}
			for seq, raw := range []string{
				`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"computer","input":{}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + tc.first + `"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + tc.rest + `"}}`,
				`{"type":"content_block_stop","index":0}`,
			} {
				var chunk anthropic.AnthropicStreamEvent
				require.NoError(t, sonic.Unmarshal([]byte(raw), &chunk))
				responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, seq, state)
				require.Nil(t, bErr)
				for _, r := range responses {
					frames, err := toAnthropicInvokeStreamBytes(ctx, r)
					require.NoError(t, err)
					for _, frame := range frames {
						var ev map[string]interface{}
						require.NoError(t, json.Unmarshal(frame, &ev))
						if ev["type"] != "message_start" {
							events = append(events, ev)
						}
					}
				}
			}

			dump, _ := json.Marshal(events)
			require.Len(t, events, 3, "expected content_block_start, input_json_delta, content_block_stop: %s", dump)
			assert.Equal(t, "content_block_start", events[0]["type"], "%s", dump)
			block, _ := events[0]["content_block"].(map[string]interface{})
			assert.Equal(t, "tool_use", block["type"], "%s", dump)
			assert.Equal(t, "toolu_1", block["id"], "%s", dump)
			assert.Equal(t, "computer", block["name"], "%s", dump)
			assert.Equal(t, "content_block_delta", events[1]["type"], "%s", dump)
			delta, _ := events[1]["delta"].(map[string]interface{})
			assert.Equal(t, "input_json_delta", delta["type"], "%s", dump)
			assert.JSONEq(t, tc.want, fmt.Sprint(delta["partial_json"]), "%s", dump)
			assert.Equal(t, "content_block_stop", events[2]["type"], "%s", dump)
			for _, ev := range events {
				assert.EqualValues(t, 0, ev["index"], "%s", dump)
			}
			assert.True(t, lookupBedrockInvokeStreamState(ctx).hasToolUse(), "a streamed computer call must make the stop reason tool_use")
		})
	}
}

// TestConvertAnthropicTools_DeferredToolSkipsCachePoint pins the one tool-level
// combination Anthropic rejects outright: "A tool with defer_loading: true can't
// also carry cache_control: the API returns a 400."
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
// The invoke ingress converts cache_control into a positional cachePoint sibling
// (#5629), so it must not manufacture one for a deferred tool. A non-deferred
// neighbour in the same request still gets its breakpoint.
func TestConvertAnthropicTools_DeferredToolSkipsCachePoint(t *testing.T) {
	deferredCached := anthropicToolMap("deferred", map[string]interface{}{"type": "ephemeral"})
	deferredCached["defer_loading"] = true

	req := &BedrockInvokeRequest{
		Tools: []interface{}{
			deferredCached,
			anthropicToolMap("eager", map[string]interface{}{"type": "ephemeral"}),
		},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)

	// deferred tool, then eager tool, then the eager tool's cachePoint — three entries.
	require.Len(t, toolConfig.Tools, 3, "only the non-deferred tool may get a cachePoint: %+v", toolConfig.Tools)

	require.NotNil(t, toolConfig.Tools[0].ToolSpec)
	assert.Equal(t, "deferred", toolConfig.Tools[0].ToolSpec.Name)
	require.NotNil(t, toolConfig.Tools[0].ToolSpec.DeferLoading)
	assert.True(t, *toolConfig.Tools[0].ToolSpec.DeferLoading)
	assert.Nil(t, toolConfig.Tools[0].CachePoint)

	require.NotNil(t, toolConfig.Tools[1].ToolSpec)
	assert.Equal(t, "eager", toolConfig.Tools[1].ToolSpec.Name)
	assert.Nil(t, toolConfig.Tools[1].ToolSpec.DeferLoading)

	require.NotNil(t, toolConfig.Tools[2].CachePoint, "the non-deferred tool keeps its cache breakpoint")
	assert.Nil(t, toolConfig.Tools[2].ToolSpec)
}

// TestConvertAnthropicTools_UnknownToolSearchVariantNotRouted guards the boundary
// schemas.normalizeResponsesToolType already documents: an unrecognized tool_search
// sibling must reach unknown-tool handling rather than silently becoming a
// variant-less canonical tool_search. Without the variant gate the marker is created
// anyway, ToolSearchVariantName yields no name, and toolNeedsAnthropicInvokePath still
// matches the canonical "tool_search" prefix — so an unsupported tool would select the
// InvokeModel route and be forwarded to AWS as though Bifrost supported it.
func TestConvertAnthropicTools_UnknownToolSearchVariantNotRouted(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := &BedrockInvokeRequest{
		ModelID: "us.anthropic.claude-sonnet-4-6-v1:0",
		Messages: []BedrockMessage{{
			Role:    BedrockMessageRoleUser,
			Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}},
		}},
		Tools: []interface{}{
			map[string]interface{}{
				"type": "tool_search_tool_vector_20270101",
				"name": "tool_search_tool_vector",
			},
			anthropicToolMap("keep_me", nil),
		},
	}

	toolConfig := req.convertAnthropicTools()
	require.NotNil(t, toolConfig)
	for i, tool := range toolConfig.Tools {
		assert.Nil(t, tool.AnthropicToolSearch,
			"tool %d: an unrecognized tool_search variant must not become a tool-search marker", i)
	}
	require.Len(t, toolConfig.Tools, 1, "only the real tool survives: %+v", toolConfig.Tools)
	require.NotNil(t, toolConfig.Tools[0].ToolSpec)
	assert.Equal(t, "keep_me", toolConfig.Tools[0].ToolSpec.Name)

	// End to end: the unsupported variant must not select the InvokeModel route.
	responsesReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	for _, tool := range responsesReq.Params.Tools {
		assert.NotEqual(t, schemas.ResponsesToolTypeToolSearch, tool.Type,
			"unrecognized variant leaked through as a canonical tool_search: %+v", responsesReq.Params.Tools)
	}
	assert.False(t, responsesUsesAnthropicInvokePath(ctx, responsesReq),
		"an unsupported tool_search variant must not route to InvokeModel")

	// The recognized variants still do route, so the gate is not over-broad.
	for _, known := range []string{"tool_search_tool_regex_20251119", "tool_search_tool_bm25"} {
		known := known
		t.Run(known, func(t *testing.T) {
			ok := &BedrockInvokeRequest{
				ModelID:  "us.anthropic.claude-sonnet-4-6-v1:0",
				Messages: req.Messages,
				Tools: []interface{}{
					map[string]interface{}{"type": known},
					anthropicToolMap("keep_me", nil),
				},
			}
			r, err := ok.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			assert.True(t, responsesUsesAnthropicInvokePath(ctx, r), "%s must still route to InvokeModel", known)
		})
	}
}

// TestToBedrockInvokeMessagesResponse_ToolSearchCall covers the response direction
// of #7155: once tool search actually runs on the Bedrock-native invoke ingress, the
// server-side search must come back as the server_tool_use + tool_search_tool_result
// pair Anthropic documents, never as an invocable tool_use. "Never return a
// tool_result for its srvtoolu_... ID" — emitting tool_use makes the caller do
// exactly that, and the API rejects the next turn.
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
func TestToBedrockInvokeMessagesResponse_ToolSearchCall(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const (
		searchID  = "srvtoolu_01ABC"
		callID    = "toolu_01XYZ"
		found     = "get_weather"
		searchTag = "tool_search_tool_regex"
	)

	resp := &schemas.BifrostResponsesResponse{
		ID:    schemas.Ptr("msg_ts"),
		Model: "us.anthropic.claude-sonnet-4-6-v1:0",
		Output: []schemas.ResponsesMessage{
			{
				ID:     schemas.Ptr(searchID),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:                  schemas.Ptr(searchID),
					Name:                    schemas.Ptr(searchTag),
					Arguments:               schemas.Ptr(`{"pattern":"weather"}`),
					ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{ToolReferences: []string{found}},
				},
			},
			{
				ID:   schemas.Ptr(callID),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(callID),
					Name:      schemas.Ptr(found),
					Arguments: schemas.Ptr(`{"city":"Paris"}`),
				},
			},
		},
	}

	out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
	require.NoError(t, err)
	encoded, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)

	blocks := gjson.GetBytes(encoded, "content").Array()
	require.Len(t, blocks, 3, "expected server_tool_use + tool_search_tool_result + tool_use, got %s", string(encoded))

	assert.Equal(t, "server_tool_use", blocks[0].Get("type").String(), "body: %s", string(encoded))
	assert.Equal(t, searchID, blocks[0].Get("id").String())
	assert.Equal(t, searchTag, blocks[0].Get("name").String())
	// The query the model searched with must survive: Anthropic requires this block to
	// be echoed back unchanged, and an input rebuilt as {} silently rewrites it.
	assert.Equal(t, "weather", blocks[0].Get("input.pattern").String(),
		"server_tool_use.input lost the search query: %s", string(encoded))

	assert.Equal(t, "tool_search_tool_result", blocks[1].Get("type").String())
	assert.Equal(t, searchID, blocks[1].Get("tool_use_id").String())
	assert.Equal(t, "tool_search_tool_search_result", blocks[1].Get("content.type").String())
	refs := blocks[1].Get("content.tool_references").Array()
	require.Len(t, refs, 1)
	assert.Equal(t, "tool_reference", refs[0].Get("type").String())
	assert.Equal(t, found, refs[0].Get("tool_name").String())

	// The discovered tool's own call is a real client tool_use and still drives stop_reason.
	assert.Equal(t, "tool_use", blocks[2].Get("type").String())
	assert.Equal(t, callID, blocks[2].Get("id").String())
	assert.Equal(t, "tool_use", gjson.GetBytes(encoded, "stop_reason").String())

	// The server-side search must never be presented as an invocable tool.
	for _, b := range blocks {
		if b.Get("id").String() == searchID {
			assert.NotEqual(t, "tool_use", b.Get("type").String(),
				"the srvtoolu_ block must never be a client tool_use: %s", string(encoded))
		}
	}
}

// TestToBedrockInvokeMessagesStreamResponse_ToolSearchNotToolUse is the streaming
// twin of TestToBedrockInvokeMessagesResponse_ToolSearchCall. output_item.added for
// a tool_search_call must open a server_tool_use block, not a tool_use: a caller that
// sees tool_use executes the srvtoolu_ id and returns a tool_result for it, which
// Anthropic rejects on the next turn.
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
func TestToBedrockInvokeMessagesStreamResponse_ToolSearchNotToolUse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const searchID = "srvtoolu_01ABC"

	added := func(itemType schemas.ResponsesMessageType, id, name string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemAdded,
			ContentIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr(id),
				Type: schemas.Ptr(itemType),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(id),
					Name:   schemas.Ptr(name),
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{ResolvedModelUsed: "us.anthropic.claude-sonnet-4-6-v1:0"},
		}
	}

	t.Run("tool_search_call opens server_tool_use", func(t *testing.T) {
		_, event, err := ToBedrockInvokeMessagesStreamResponse(ctx, added(schemas.ResponsesMessageTypeToolSearchCall, searchID, "tool_search_tool_regex"))
		require.NoError(t, err)
		bedrockEvent, ok := event.(*BedrockStreamEvent)
		require.True(t, ok, "expected a BedrockStreamEvent, got %T", event)
		require.Len(t, bedrockEvent.InvokeModelRawChunks, 1)
		raw := bedrockEvent.InvokeModelRawChunks[0]

		assert.Equal(t, "server_tool_use", gjson.GetBytes(raw, "content_block.type").String(),
			"the srvtoolu_ block must never open as a client tool_use: %s", string(raw))
		assert.Equal(t, searchID, gjson.GetBytes(raw, "content_block.id").String())
	})

	t.Run("ordinary function_call still opens tool_use", func(t *testing.T) {
		_, event, err := ToBedrockInvokeMessagesStreamResponse(ctx, added(schemas.ResponsesMessageTypeFunctionCall, "toolu_01XYZ", "get_weather"))
		require.NoError(t, err)
		bedrockEvent, ok := event.(*BedrockStreamEvent)
		require.True(t, ok)
		require.Len(t, bedrockEvent.InvokeModelRawChunks, 1)
		assert.Equal(t, "tool_use", gjson.GetBytes(bedrockEvent.InvokeModelRawChunks[0], "content_block.type").String())
	})
	t.Run("tool_search_call stop closes the block its start opened", func(t *testing.T) {
		streamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		_, startEvent, err := ToBedrockInvokeMessagesStreamResponse(streamCtx, added(schemas.ResponsesMessageTypeToolSearchCall, searchID, "tool_search_tool_regex"))
		require.NoError(t, err)
		startBedrock, ok := startEvent.(*BedrockStreamEvent)
		require.True(t, ok, "expected a BedrockStreamEvent, got %T", startEvent)
		require.Len(t, startBedrock.InvokeModelRawChunks, 1)
		startRaw := startBedrock.InvokeModelRawChunks[0]
		require.Equal(t, "content_block_start", gjson.GetBytes(startRaw, "type").String())

		// The neutral stream collapses server_tool_use + tool_search_tool_result into one
		// item, so output_item.done arrives carrying the result block's content index.
		done := &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			ContentIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr(searchID),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(searchID),
					Name:   schemas.Ptr("tool_search_tool_regex"),
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{ResolvedModelUsed: "us.anthropic.claude-sonnet-4-6-v1:0"},
		}
		_, stopEvent, err := ToBedrockInvokeMessagesStreamResponse(streamCtx, done)
		require.NoError(t, err)
		stopBedrock, ok := stopEvent.(*BedrockStreamEvent)
		require.True(t, ok, "expected a BedrockStreamEvent, got %T", stopEvent)
		require.Len(t, stopBedrock.InvokeModelRawChunks, 1)
		stopRaw := stopBedrock.InvokeModelRawChunks[0]

		require.Equal(t, "content_block_stop", gjson.GetBytes(stopRaw, "type").String())
		assert.Equal(t, gjson.GetBytes(startRaw, "index").Int(), gjson.GetBytes(stopRaw, "index").Int(),
			"content_block_stop must close the block content_block_start opened: start=%s stop=%s", string(startRaw), string(stopRaw))
	})

	t.Run("an item with no recorded start keeps its own content index", func(t *testing.T) {
		streamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		done := &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			ContentIndex: schemas.Ptr(2),
			Item:         &schemas.ResponsesMessage{ID: schemas.Ptr("msg_text_block")},
		}
		_, event, err := ToBedrockInvokeMessagesStreamResponse(streamCtx, done)
		require.NoError(t, err)
		bedrockEvent, ok := event.(*BedrockStreamEvent)
		require.True(t, ok)
		require.Len(t, bedrockEvent.InvokeModelRawChunks, 1)
		assert.Equal(t, int64(2), gjson.GetBytes(bedrockEvent.InvokeModelRawChunks[0], "index").Int())
	})
}

// TestToBedrockConverseRequest_InvokeToolSearchReplay covers turn 2 of a tool-search
// conversation on the Bedrock-native invoke ingress. Anthropic requires the client to
// echo the assistant's server_tool_use and tool_search_tool_result back unchanged, but
// BedrockContentBlock.UnmarshalJSON decoded only image/tool_use/tool_result/thinking,
// so both blocks fell through to an empty struct and vanished — leaving the model a
// turn in which it called a tool it never discovered.
func TestToBedrockConverseRequest_InvokeToolSearchReplay(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const (
		searchID = "srvtoolu_01ABC"
		callID   = "toolu_01XYZ"
		found    = "get_weather"
	)

	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 512,
		"tools": [
			{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"},
			{"name": "` + found + `", "description": "weather", "input_schema": {"type":"object","properties":{}}, "defer_loading": true}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "weather in Paris?"}]},
			{"role": "assistant", "content": [
				{"type": "server_tool_use", "id": "` + searchID + `", "name": "tool_search_tool_regex", "input": {"pattern": "weather"}},
				{"type": "tool_search_tool_result", "tool_use_id": "` + searchID + `",
				 "content": {"type": "tool_search_tool_search_result",
				             "tool_references": [{"type": "tool_reference", "tool_name": "` + found + `"}]}},
				{"type": "tool_use", "id": "` + callID + `", "name": "` + found + `", "input": {"city": "Paris"}}
			]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "` + callID + `", "content": "18C"}]}
		]
	}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &req))
	req.ModelID = "us.anthropic.claude-sonnet-4-6-v1:0"

	converseReq := req.ToBedrockConverseRequest()
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	var search *schemas.ResponsesMessage
	var sawDiscoveredCall bool
	for i := range bifrostReq.Input {
		m := &bifrostReq.Input[i]
		if m.Type == nil {
			continue
		}
		switch *m.Type {
		case schemas.ResponsesMessageTypeToolSearchCall:
			search = m
		case schemas.ResponsesMessageTypeFunctionCall:
			if m.ResponsesToolMessage != nil && m.ResponsesToolMessage.CallID != nil {
				switch *m.ResponsesToolMessage.CallID {
				case callID:
					sawDiscoveredCall = true
				case searchID:
					t.Errorf("the srvtoolu_ block replayed as a client function_call")
				}
			}
		}
	}

	require.NotNil(t, search, "the replayed tool_search pair was dropped: %+v", bifrostReq.Input)
	require.NotNil(t, search.ResponsesToolMessage)
	require.NotNil(t, search.ResponsesToolMessage.ResponsesToolSearchCall)
	assert.Equal(t, []string{found}, search.ResponsesToolMessage.ResponsesToolSearchCall.ToolReferences,
		"the discovered tool references must survive replay")
	require.NotNil(t, search.ResponsesToolMessage.Name)
	assert.Equal(t, "tool_search_tool_regex", *search.ResponsesToolMessage.Name)
	// The query the model searched with must survive ingress too: Anthropic requires
	// this block to be echoed back unchanged, so a replay that forgets the pattern
	// rewrites it on the next turn.
	require.NotNil(t, search.ResponsesToolMessage.Arguments,
		"server_tool_use.input was dropped at the invoke ingress")
	assert.JSONEq(t, `{"pattern":"weather"}`, *search.ResponsesToolMessage.Arguments)
	assert.True(t, sawDiscoveredCall, "the tool_use calling the discovered tool must still replay")

	// The turn must still route to InvokeModel — tool search never runs on Converse.
	assert.True(t, responsesUsesAnthropicInvokePath(ctx, bifrostReq))

	// Close the loop: the block this ingress decoded must come back out of the
	// InvokeModel serializer with the same input, which is what "echo the assistant's
	// content back unchanged" actually requires end to end.
	out, err := ToBedrockInvokeMessagesResponse(ctx, &schemas.BifrostResponsesResponse{
		ID:     schemas.Ptr("msg_replay"),
		Model:  req.ModelID,
		Output: []schemas.ResponsesMessage{*search},
	})
	require.NoError(t, err)
	encoded, err := providerUtils.MarshalSorted(out)
	require.NoError(t, err)
	roundTripped := gjson.GetBytes(encoded, "content").Array()
	require.NotEmpty(t, roundTripped)
	assert.Equal(t, "server_tool_use", roundTripped[0].Get("type").String())
	assert.Equal(t, "weather", roundTripped[0].Get("input.pattern").String(),
		"the replayed block lost its search query on the way back out: %s", string(encoded))
}

const toolReferenceInvokeBody = `{
	"anthropic_version": "bedrock-2023-05-31",
	"anthropic_beta": ["tool-search-tool-2025-10-19"],
	"max_tokens": 400,
	"tools": [
		{"name": "tool_search", "description": "Load deferred tool definitions by name.",
		 "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}},
		{"name": "fetch_weather_report", "description": "Get weather.", "defer_loading": true,
		 "input_schema": {"type": "object", "properties": {"zq_city_code_v7": {"type": "string", "description": "IATA city code"}}, "required": ["zq_city_code_v7"]}}
	],
	"messages": [
		{"role": "user", "content": "Use fetch_weather_report for Tokyo. Load it first via tool_search. Then call it."},
		{"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_01", "name": "tool_search", "input": {"query": "select:fetch_weather_report"}}]},
		{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_01", "content": %s}]}
	]
}`

const (
	toolReferenceOnlyContent     = `[{"type": "tool_reference", "tool_name": "fetch_weather_report"}]`
	toolReferenceAndTextContent  = `[{"type": "text", "text": "Found 1 tool"}, {"type": "tool_reference", "tool_name": "fetch_weather_report"}]`
	toolReferenceAndImageContent = `[{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}, {"type": "tool_reference", "tool_name": "fetch_weather_report"}]`
)

func toolReferenceResponsesRequest(tb testing.TB, ctx *schemas.BifrostContext, toolResultContent string) *schemas.BifrostResponsesRequest {
	tb.Helper()
	var req BedrockInvokeRequest
	require.NoError(tb, sonic.Unmarshal([]byte(fmt.Sprintf(toolReferenceInvokeBody, toolResultContent)), &req))
	req.ModelID = "us.anthropic.claude-sonnet-5-5"
	bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(tb, err)
	return bifrostReq
}

func toolReferenceFunctionCallOutput(t *testing.T, req *schemas.BifrostResponsesRequest) *schemas.ResponsesToolMessageOutputStruct {
	t.Helper()
	for i := range req.Input {
		m := &req.Input[i]
		if m.Type != nil && *m.Type == schemas.ResponsesMessageTypeFunctionCallOutput &&
			m.ResponsesToolMessage != nil && m.ResponsesToolMessage.CallID != nil && *m.ResponsesToolMessage.CallID == "toolu_01" {
			require.NotNil(t, m.ResponsesToolMessage.Output)
			return m.ResponsesToolMessage.Output
		}
	}
	t.Fatalf("no function_call_output for toolu_01 in %+v", req.Input)
	return nil
}

func TestToBedrockConverseRequest_InvokeToolResultKeepsToolReference(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("reference only", func(t *testing.T) {
		req := toolReferenceResponsesRequest(t, ctx, toolReferenceOnlyContent)
		assert.True(t, responsesUsesAnthropicInvokePath(ctx, req), "a defer_loading request must route to InvokeModel")
		out := toolReferenceFunctionCallOutput(t, req)
		require.Len(t, out.ResponsesFunctionToolCallOutputBlocks, 1, "tool_reference dropped at the invoke ingress: %+v", out)
		block := out.ResponsesFunctionToolCallOutputBlocks[0]
		assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeToolReference, block.Type)
		require.NotNil(t, block.ToolName)
		assert.Equal(t, "fetch_weather_report", *block.ToolName)
	})

	t.Run("text and reference keep their order", func(t *testing.T) {
		out := toolReferenceFunctionCallOutput(t, toolReferenceResponsesRequest(t, ctx, toolReferenceAndTextContent))
		require.Len(t, out.ResponsesFunctionToolCallOutputBlocks, 2, "got %+v", out)
		text, ref := out.ResponsesFunctionToolCallOutputBlocks[0], out.ResponsesFunctionToolCallOutputBlocks[1]
		assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeText, text.Type)
		require.NotNil(t, text.Text)
		assert.Equal(t, "Found 1 tool", *text.Text)
		assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeToolReference, ref.Type)
		require.NotNil(t, ref.ToolName)
		assert.Equal(t, "fetch_weather_report", *ref.ToolName)
	})

	t.Run("image and reference keep their order", func(t *testing.T) {
		out := toolReferenceFunctionCallOutput(t, toolReferenceResponsesRequest(t, ctx, toolReferenceAndImageContent))
		require.Len(t, out.ResponsesFunctionToolCallOutputBlocks, 2, "got %+v", out)
		image, ref := out.ResponsesFunctionToolCallOutputBlocks[0], out.ResponsesFunctionToolCallOutputBlocks[1]
		assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeImage, image.Type)
		require.NotNil(t, image.ResponsesInputMessageContentBlockImage)
		require.NotNil(t, image.ResponsesInputMessageContentBlockImage.ImageURL)
		assert.Equal(t, "data:image/png;base64,iVBORw0KGgo=", *image.ResponsesInputMessageContentBlockImage.ImageURL)
		assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeToolReference, ref.Type)
	})

	t.Run("plain string result stays a string", func(t *testing.T) {
		out := toolReferenceFunctionCallOutput(t, toolReferenceResponsesRequest(t, ctx, `"no tools found"`))
		require.NotNil(t, out.ResponsesToolCallOutputStr)
		assert.Equal(t, "no tools found", *out.ResponsesToolCallOutputStr)
		assert.Nil(t, out.ResponsesFunctionToolCallOutputBlocks)
	})
}

func TestInvokeAnthropicBody_ToolResultKeepsToolReference(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	provider := &BedrockProvider{}
	req := toolReferenceResponsesRequest(t, ctx, toolReferenceOnlyContent)
	req.Provider = schemas.Bedrock

	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(req.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	result := gjson.GetBytes(body, "messages.2.content.0")
	require.Equal(t, "tool_result", result.Get("type").String(), "body=%s", body)
	assert.Equal(t, "toolu_01", result.Get("tool_use_id").String())
	require.Len(t, result.Get("content").Array(), 1, "body=%s", body)
	assert.Equal(t, "tool_reference", result.Get("content.0.type").String(), "body=%s", body)
	assert.Equal(t, "fetch_weather_report", result.Get("content.0.tool_name").String(), "body=%s", body)
}

func TestToBedrockResponsesRequest_ToolReferenceResultOnConverse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	toolResultContent := func(t *testing.T, content string) []BedrockContentBlock {
		converseReq, err := ToBedrockResponsesRequest(ctx, toolReferenceResponsesRequest(t, ctx, content))
		require.NoError(t, err)
		for _, msg := range converseReq.Messages {
			for _, block := range msg.Content {
				if block.ToolResult != nil && block.ToolResult.ToolUseID == "toolu_01" {
					return block.ToolResult.Content
				}
			}
		}
		t.Fatalf("no toolResult for toolu_01 in %+v", converseReq.Messages)
		return nil
	}

	t.Run("reference only", func(t *testing.T) {
		content := toolResultContent(t, toolReferenceOnlyContent)
		require.Len(t, content, 1)
		require.NotNil(t, content[0].Text)
		assert.Empty(t, *content[0].Text)
	})
	t.Run("text and reference", func(t *testing.T) {
		content := toolResultContent(t, toolReferenceAndTextContent)
		require.Len(t, content, 1)
		require.NotNil(t, content[0].Text)
		assert.Equal(t, "Found 1 tool", *content[0].Text)
	})
}

func TestResponsesUsesAnthropicInvokePath_ToolReferenceResult(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	withoutTools := func(t *testing.T, content string) *schemas.BifrostResponsesRequest {
		req := toolReferenceResponsesRequest(t, ctx, content)
		req.Params.Tools = nil
		return req
	}

	t.Run("reference in a tool result routes to invoke", func(t *testing.T) {
		require.True(t, responsesUsesAnthropicInvokePath(ctx, withoutTools(t, toolReferenceOnlyContent)))
		require.True(t, responsesUsesAnthropicInvokePath(ctx, withoutTools(t, toolReferenceAndTextContent)))
	})
	t.Run("plain tool result stays on converse", func(t *testing.T) {
		require.False(t, responsesUsesAnthropicInvokePath(ctx, withoutTools(t, `"no tools found"`)))
	})
	t.Run("non-anthropic model stays on converse", func(t *testing.T) {
		req := withoutTools(t, toolReferenceOnlyContent)
		req.Model = "amazon.nova-pro-v1:0"
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("reference with nil params routes to invoke", func(t *testing.T) {
		req := withoutTools(t, toolReferenceOnlyContent)
		req.Params = nil
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
	t.Run("plain tool result with nil params stays on converse", func(t *testing.T) {
		req := withoutTools(t, `"no tools found"`)
		req.Params = nil
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
	})
}

func TestResponsesIngress_ToolReferenceResultReachesInvokeModel(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[
		{"type": "message", "role": "user", "content": "Use fetch_weather_report for Tokyo."},
		{"type": "function_call", "call_id": "toolu_01", "name": "tool_search", "arguments": "{\"query\":\"select:fetch_weather_report\"}"},
		{"type": "function_call_output", "call_id": "toolu_01", "output": [{"type": "tool_reference", "tool_name": "fetch_weather_report"}]}
	]`), &input))
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-5-5",
		Input:    input,
		Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(400)},
	}
	require.True(t, responsesUsesAnthropicInvokePath(ctx, req))

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(req.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	result := gjson.GetBytes(body, `messages.#(role=="user")#.content.#(type=="tool_result")`).Array()
	require.NotEmpty(t, result, "body=%s", body)
	assert.Equal(t, "tool_reference", result[len(result)-1].Get("content.0.type").String(), "body=%s", body)
	assert.Equal(t, "fetch_weather_report", result[len(result)-1].Get("content.0.tool_name").String(), "body=%s", body)
}

func BenchmarkResponsesUsesAnthropicInvokePath_ToolResult(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, bc := range []struct{ name, content string }{
		{"string_content", `"no tools found"`},
		{"tool_reference", toolReferenceOnlyContent},
	} {
		var req BedrockInvokeRequest
		if err := sonic.Unmarshal([]byte(fmt.Sprintf(toolReferenceInvokeBody, bc.content)), &req); err != nil {
			b.Fatal(err)
		}
		req.ModelID = "us.anthropic.claude-sonnet-5-5"
		responsesReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
		if err != nil {
			b.Fatal(err)
		}
		responsesReq.Params.Tools = nil
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				responsesUsesAnthropicInvokePath(ctx, responsesReq)
			}
		})
	}
}

// BenchmarkResponsesUsesAnthropicInvokePath_LongConversation pins the per-request cost of
// the tool_reference input scan on a long agent conversation with no reference in it.
func BenchmarkResponsesUsesAnthropicInvokePath_LongConversation(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	input := make([]schemas.ResponsesMessage, 0, 200)
	for i := 0; i < 100; i++ {
		callID := fmt.Sprintf("call_%d", i)
		output := strings.Repeat("x", 64)
		input = append(input,
			schemas.ResponsesMessage{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: &callID, Name: schemas.Ptr("lookup")},
			},
			schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: &output},
				},
			},
		)
	}
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-5-5",
		Input:    input,
		Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(400)},
	}
	b.ReportAllocs()
	for b.Loop() {
		responsesUsesAnthropicInvokePath(ctx, req)
	}
}

func BenchmarkInvokeIngress_ToolResult(b *testing.B) {
	for _, bc := range []struct{ name, content string }{
		{"string_content", `"no tools found"`},
		{"tool_reference", toolReferenceOnlyContent},
	} {
		raw := []byte(fmt.Sprintf(toolReferenceInvokeBody, bc.content))
		b.Run(bc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				var req BedrockInvokeRequest
				if err := sonic.Unmarshal(raw, &req); err != nil {
					b.Fatal(err)
				}
				if _, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// --- Regression tests for #7649: the /invoke egress dropped the extended-thinking token
// breakdown. Anthropic's native InvokeModel response carries
// usage.output_tokens_details.thinking_tokens (a subset of output_tokens); Bifrost holds
// the same figure as ResponsesResponseUsage.OutputTokensDetails.ReasoningTokens, but the
// Anthropic-shaped response builders never wrote it out, so cost attribution that separates
// thinking from answer tokens read zero. Both tests assert on the marshaled bytes rather than
// a typed field so they pin the wire shape a client sees. ---

// TestToBedrockInvokeAnthropicResponse_ThinkingTokens covers the non-streaming /invoke
// response: output_tokens stays inclusive (thinking is already inside it upstream) and the
// breakdown appears under output_tokens_details.thinking_tokens.
func TestToBedrockInvokeAnthropicResponse_ThinkingTokens(t *testing.T) {
	model := "global.anthropic.claude-sonnet-5"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:  27,
			OutputTokens: 25,
			TotalTokens:  52,
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
				ReasoningTokens: 18,
			},
		},
	}

	result := toBedrockInvokeAnthropicResponse(resp, model)
	require.NotNil(t, result.Usage)

	raw, err := sonic.Marshal(result)
	require.NoError(t, err)
	usage := gjson.GetBytes(raw, "usage")
	require.True(t, usage.Exists(), "response must carry usage: %s", raw)

	assert.EqualValues(t, 27, usage.Get("input_tokens").Int())
	assert.EqualValues(t, 25, usage.Get("output_tokens").Int(), "output_tokens must stay inclusive of thinking")
	thinking := usage.Get("output_tokens_details.thinking_tokens")
	assert.True(t, thinking.Exists(), "usage.output_tokens_details.thinking_tokens must be present, got usage %s", usage.Raw)
	assert.EqualValues(t, 18, thinking.Int())
}

// TestToBedrockInvokeAnthropicResponse_NoThinkingOmitsDetails guards the other direction:
// a non-thinking response must not grow an output_tokens_details object, matching what
// Anthropic itself returns (the field is absent on non-thinking responses).
func TestToBedrockInvokeAnthropicResponse_NoThinkingOmitsDetails(t *testing.T) {
	model := "global.anthropic.claude-haiku-4-5-20251001-v1:0"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Usage: &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}

	raw, err := sonic.Marshal(toBedrockInvokeAnthropicResponse(resp, model))
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(raw, "usage.output_tokens_details").Exists(), "no thinking -> no output_tokens_details: %s", raw)
}

// TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesThinkingTokens covers the
// /invoke-with-response-stream half: native Anthropic reports the thinking breakdown on the
// terminal message_delta usage, which is also the only event where Bifrost has the full
// figures for a Bedrock-backed call (see the sibling cache tests above).
func TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesThinkingTokens(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  27,
				OutputTokens: 25,
				TotalTokens:  52,
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
					ReasoningTokens: 18,
				},
			},
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 2, "expected message_delta + message_stop")

	usage := gjson.GetBytes(frames[0], "usage")
	require.True(t, usage.Exists(), "message_delta must carry a usage object: %s", frames[0])
	assert.EqualValues(t, 25, usage.Get("output_tokens").Int(), "output_tokens must stay inclusive of thinking")
	thinking := usage.Get("output_tokens_details.thinking_tokens")
	assert.True(t, thinking.Exists(), "message_delta.usage.output_tokens_details.thinking_tokens must be present, got usage %s", usage.Raw)
	assert.EqualValues(t, 18, thinking.Int())
}

// TestResponsesUsesAnthropicInvokePath_InvokeIngressThinking is the routing half of #7649.
// AWS Converse's TokenUsage has no thinking-token breakdown (verified live: the same
// adaptive-thinking Sonnet 5 request returns {inputTokens, outputTokens, totalTokens, cache*}
// on Converse and usage.output_tokens_details.thinking_tokens on InvokeModel), so a request
// that arrived on the InvokeModel-shaped ingress (/bedrock/model/{id}/invoke and its stream
// sibling) with thinking requested must be served by InvokeModel upstream, where the shared
// anthropic handlers already map thinking_tokens -> OutputTokensDetails.ReasoningTokens.
// The ingress marks the context; the predicate keys on the marker so /v1 and /bedrock
// converse ingress keep their Converse routing.
func TestResponsesUsesAnthropicInvokePath_InvokeIngressThinking(t *testing.T) {
	marker := schemas.BifrostContextKey("bedrock-anthropic-invoke-ingress")
	model := "global.anthropic.claude-sonnet-5"
	adaptive := &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}

	newCtx := func(marked bool) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		if marked {
			ctx.SetValue(marker, true)
		}
		return ctx
	}
	newReq := func(m string, reasoning *schemas.ResponsesParametersReasoning) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Model: m, Params: &schemas.ResponsesParameters{Reasoning: reasoning}}
	}

	t.Run("invoke ingress with thinking diverts to invoke", func(t *testing.T) {
		require.True(t, responsesUsesAnthropicInvokePath(newCtx(true), newReq(model, adaptive)))
	})
	t.Run("invoke ingress with budget-style thinking diverts to invoke", func(t *testing.T) {
		require.True(t, responsesUsesAnthropicInvokePath(newCtx(true), newReq(model, &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("medium"), MaxTokens: schemas.Ptr(2048)})))
	})
	t.Run("invoke ingress with thinking disabled stays on converse", func(t *testing.T) {
		require.False(t, responsesUsesAnthropicInvokePath(newCtx(true), newReq(model, &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")})))
	})
	t.Run("invoke ingress without thinking stays on converse", func(t *testing.T) {
		require.False(t, responsesUsesAnthropicInvokePath(newCtx(true), newReq(model, nil)))
	})
	t.Run("unmarked ingress with thinking stays on converse", func(t *testing.T) {
		require.False(t, responsesUsesAnthropicInvokePath(newCtx(false), newReq(model, adaptive)))
	})
	t.Run("non-anthropic model stays on converse even when marked", func(t *testing.T) {
		require.False(t, responsesUsesAnthropicInvokePath(newCtx(true), newReq("us.amazon.nova-pro-v1:0", adaptive)))
	})
}

// Issue #7601: a truncated or filtered Responses stream ends with response.incomplete.
// The invoke-with-response-stream egress handled only response.completed, so the
// terminal message_delta/message_stop pair was dropped, and its incomplete_details
// fallback leaked the Responses vocabulary ("max_output_tokens") as an Anthropic
// stop_reason.
func TestToAnthropicInvokeStreamBytes_IncompleteEmitsTerminal(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{schemas.ResponsesResponseIncompleteReasonMaxOutputTokens, "max_tokens"},
		{schemas.ResponsesResponseIncompleteReasonContentFilter, "refusal"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			resp := &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeIncomplete,
				Response: &schemas.BifrostResponsesResponse{
					IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: tc.reason},
				},
			}
			frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
			require.NoError(t, err)
			require.Len(t, frames, 2, "expected message_delta + message_stop")

			var messageDelta map[string]interface{}
			require.NoError(t, json.Unmarshal(frames[0], &messageDelta))
			delta, ok := messageDelta["delta"].(map[string]interface{})
			require.True(t, ok, "message_delta must carry a delta object")
			assert.Equal(t, tc.want, delta["stop_reason"])
		})
	}
}

// A bare Claude id that governance routes to Bedrock can still land on InvokeModel (tool search,
// compaction and context management all trigger it), and that body is built by the Anthropic
// builder rather than the Converse one. The replayed turn must keep its signed thinking where
// the client sent it there too (issue #7768).
func TestInvokeBodyKeepsInterleavedThinkingOrderForBareClaudeID(t *testing.T) {
	body := []byte(`{
		"model": "claude-opus-5-5",
		"max_tokens": 4096,
		"thinking": {"type": "adaptive"},
		"tools": [{"name": "get_weather", "description": "w", "input_schema": {"type": "object"}}],
		"messages": [
			{"role": "user", "content": "run the tool twice"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "a", "signature": "sig-0"},
				{"type": "tool_use", "id": "toolu_0", "name": "get_weather", "input": {}},
				{"type": "redacted_thinking", "data": "red-1"},
				{"type": "thinking", "thinking": "b", "signature": "sig-1"},
				{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": {}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_0", "content": "sunny"},
				{"type": "tool_result", "tool_use_id": "toolu_1", "content": "windy"}
			]}
		]
	}`)
	var ingress anthropic.AnthropicMessageRequest
	require.NoError(t, json.Unmarshal(body, &ingress))
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	req := ingress.ToBifrostResponsesRequest(ctx)
	// governance picks the provider after conversion
	req.Provider = schemas.Bedrock
	req.Model = "global.anthropic.claude-opus-5-5"

	provider := &BedrockProvider{}
	out, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(req.Model, false, true, nil))
	require.Nil(t, bifrostErr)

	var got []string
	for _, block := range gjson.GetBytes(out, "messages.1.content").Array() {
		switch block.Get("type").String() {
		case "thinking":
			got = append(got, "thinking:"+block.Get("signature").String())
		case "redacted_thinking":
			got = append(got, "redacted:"+block.Get("data").String())
		case "tool_use":
			got = append(got, "tool:"+block.Get("id").String())
		}
	}
	require.Equal(t, []string{"thinking:sig-0", "tool:toolu_0", "redacted:red-1", "thinking:sig-1", "tool:toolu_1"}, got, "body: %s", out)
}

// TestInvokeGuardTagging_RendersMarkersAsInlineTags covers the InvokeModel egress bridge of
// #7696: guard markers become AWS input tags in a copy of the request, and the body carries
// amazon-bedrock-guardrailConfig with the caller's tagSuffix while the Converse-shaped
// guardrailConfig extra param is kept out of the Anthropic Messages body.
func TestInvokeGuardTagging_RendersMarkersAsInlineTags(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	systemRole := schemas.ResponsesInputMessageRoleSystem
	userRole := schemas.ResponsesInputMessageRoleUser
	msgType := schemas.ResponsesMessageTypeMessage
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{
			{Type: &msgType, Role: &systemRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("You are helpful."), GuardContent: &schemas.GuardContent{}},
			}}},
			{Type: &msgType, Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("Some context.")},
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("What is the capital of France?"), GuardContent: &schemas.GuardContent{Qualifiers: []string{"query"}}},
			}}},
		},
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: schemas.Ptr(64),
			ExtraParams: map[string]any{"guardrailConfig": map[string]any{
				"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT", "tagSuffix": "xyz", "streamProcessingMode": "sync",
			}},
		},
	}

	tagged, guardrailBody, err := invokeGuardTagging(request)
	require.NoError(t, err)
	require.NotSame(t, request, tagged, "marked requests are rewritten on a copy")
	require.Equal(t, map[string]any{"tagSuffix": "xyz", "streamProcessingMode": "sync"}, guardrailBody)

	// The shared request is untouched.
	assert.Equal(t, "What is the capital of France?", *request.Input[1].Content.ContentBlocks[1].Text)
	assert.NotNil(t, request.Input[1].Content.ContentBlocks[1].GuardContent)

	open, closing := bedrockGuardTags("xyz")
	queryOpen, queryClosing := bedrockTags(bedrockQueryTagPrefix, "xyz") // the block is marked query, so it keeps that role
	assert.Equal(t, open+"You are helpful."+closing, *tagged.Input[0].Content.ContentBlocks[0].Text)
	assert.Nil(t, tagged.Input[0].Content.ContentBlocks[0].GuardContent)
	assert.Equal(t, "Some context.", *tagged.Input[1].Content.ContentBlocks[0].Text)
	assert.Equal(t, queryOpen+"What is the capital of France?"+queryClosing, *tagged.Input[1].Content.ContentBlocks[1].Text)
	assert.Nil(t, tagged.Input[1].Content.ContentBlocks[1].GuardContent)

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, tagged, provider.invokeBuildConfig(tagged.Model, false, true, guardrailBody))
	require.Nil(t, bifrostErr)
	assert.Equal(t, "xyz", gjson.GetBytes(body, "amazon-bedrock-guardrailConfig.tagSuffix").String())
	assert.Equal(t, "sync", gjson.GetBytes(body, "amazon-bedrock-guardrailConfig.streamProcessingMode").String())
	assert.False(t, gjson.GetBytes(body, "guardrailConfig").Exists(), "Converse-shaped guardrailConfig must not reach the InvokeModel body: %s", body)
	assert.Contains(t, string(body), queryOpen+"What is the capital of France?"+queryClosing)
	assert.Contains(t, string(body), open+"You are helpful."+closing)
}

// TestInvokeGuardTagging_RandomSuffixWhenNoneSupplied: a marked block with no tagSuffix gets
// a fresh alphanumeric suffix of the maximum AWS length, so the tag pair is unpredictable.
func TestInvokeGuardTagging_RandomSuffixWhenNoneSupplied(t *testing.T) {
	userRole := schemas.ResponsesInputMessageRoleUser
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("guard me"), GuardContent: &schemas.GuardContent{}},
		}}}},
	}

	tagged, guardrailBody, err := invokeGuardTagging(request)
	require.NoError(t, err)
	require.NotNil(t, guardrailBody)
	suffix, _ := guardrailBody["tagSuffix"].(string)
	require.Len(t, suffix, bedrockGuardTagSuffixLength)
	for _, r := range suffix {
		require.True(t, (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'), "suffix must be alphanumeric: %q", suffix)
	}
	open, closing := bedrockGuardTags(suffix)
	assert.Equal(t, open+"guard me"+closing, *tagged.Input[0].Content.ContentBlocks[0].Text)

	_, second, err := invokeGuardTagging(request)
	require.NoError(t, err)
	require.NotNil(t, second)
	secondSuffix, _ := second["tagSuffix"].(string)
	require.Len(t, secondSuffix, bedrockGuardTagSuffixLength)
	assert.NotEqual(t, suffix, secondSuffix, "the suffix is drawn per request")
}

// TestInvokeGuardTagging_NoopWithoutMarkersOrSuffix: an ordinary request is returned as-is
// with no guardrail body field, so the common path pays nothing.
func TestInvokeGuardTagging_NoopWithoutMarkersOrSuffix(t *testing.T) {
	userRole := schemas.ResponsesInputMessageRoleUser
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")}}},
		Params: &schemas.ResponsesParameters{ExtraParams: map[string]any{"guardrailConfig": map[string]any{
			"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT",
		}}},
	}
	same, guardrailBody, err := invokeGuardTagging(request)
	require.NoError(t, err)
	assert.Same(t, request, same)
	assert.Nil(t, guardrailBody)

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(schemas.NewBifrostContext(context.Background(), time.Time{}), same, provider.invokeBuildConfig(same.Model, false, true, guardrailBody))
	require.Nil(t, bifrostErr)
	assert.False(t, gjson.GetBytes(body, "amazon-bedrock-guardrailConfig").Exists())
	assert.False(t, gjson.GetBytes(body, "guardrailConfig").Exists())
}

// TestInvokeChatEgress_ForwardsTagSuffix: the Chat path has no guard marker, but a client
// that pre-tags its own text still gets amazon-bedrock-guardrailConfig forwarded.
func TestInvokeChatEgress_ForwardsTagSuffix(t *testing.T) {
	extraParams := map[string]any{"guardrailConfig": map[string]any{
		"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT", "tagSuffix": "abc123",
	}}
	body, err := invokeGuardrailBodyConfig(extraParams)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"tagSuffix": "abc123"}, body)
	body, err = invokeGuardrailBodyConfig(map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "x", "guardrailVersion": "1"}})
	require.NoError(t, err)
	assert.Nil(t, body)
	body, err = invokeGuardrailBodyConfig(nil)
	require.NoError(t, err)
	assert.Nil(t, body)
}

// TestBedrockInvokeRequest_AmazonGuardrailConfigLifted pins the InvokeModel ingress half of
// #7696: the amazon-bedrock-guardrailConfig body field, captured as an unknown field, is
// folded into the canonical guardrailConfig extra param instead of leaking into a Converse
// body, and the inline tags it scopes become guardContent entries on the Converse egress.
func TestBedrockInvokeRequest_AmazonGuardrailConfigLifted(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	open, closing := bedrockGuardTags("xyz")
	raw := `{
		"anthropic_version": "bedrock-2023-05-31",
		"max_tokens": 64,
		"messages": [{"role": "user", "content": "Context. ` + open + `What is the capital of France?` + closing + `"}],
		"amazon-bedrock-guardrailConfig": {"tagSuffix": "xyz", "streamProcessingMode": "async"},
		"guardrailConfig": {"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT"}
	}`
	var invokeReq BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(raw), &invokeReq))
	invokeReq.ModelID = "anthropic.claude-3-5-sonnet-v2"
	// Both fields are unknown to the InvokeModel schema, so UnmarshalJSON captures them as
	// extra params; the Converse-shaped guardrailConfig is how an invoke client names the
	// guardrail through Bifrost today (the X-Amzn-Bedrock-Guardrail* headers are not read).
	require.Contains(t, invokeReq.ExtraParams, "amazon-bedrock-guardrailConfig")
	require.Contains(t, invokeReq.ExtraParams, "guardrailConfig")

	converseReq := invokeReq.ToBedrockConverseRequest()
	assert.Nil(t, converseReq.ExtraParams, "both guardrail fields must be lifted, not left as opaque extra params")
	require.NotNil(t, converseReq.GuardrailConfig)
	assert.Equal(t, "test-guardrail-id", converseReq.GuardrailConfig.GuardrailIdentifier)
	assert.Equal(t, "DRAFT", converseReq.GuardrailConfig.GuardrailVersion)
	assert.Equal(t, "xyz", converseReq.GuardrailConfig.TagSuffix)
	require.NotNil(t, converseReq.GuardrailConfig.StreamProcessingMode)
	assert.Equal(t, "async", *converseReq.GuardrailConfig.StreamProcessingMode)

	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	result, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result.GuardrailConfig)
	assert.Empty(t, result.GuardrailConfig.TagSuffix)
	require.NotNil(t, result.GuardrailConfig.StreamProcessingMode)
	assert.Equal(t, "async", *result.GuardrailConfig.StreamProcessingMode)
	var blocks []BedrockContentBlock
	for _, msg := range result.Messages {
		blocks = append(blocks, msg.Content...)
	}
	require.Len(t, blocks, 2)
	require.NotNil(t, blocks[0].Text)
	assert.Equal(t, "Context. ", *blocks[0].Text)
	require.NotNil(t, blocks[1].GuardContent)
	assert.Equal(t, "What is the capital of France?", blocks[1].GuardContent.Text.Text)
	assert.Nil(t, result.ExtraParams)
}

// TestLiftInvokeGuardrailConfig_WithoutIdentifierIsInert: with nothing naming a guardrail the
// lifted keys are still consumed, but no guardrailConfig is sent and the tags stay literal.
func TestLiftInvokeGuardrailConfig_WithoutIdentifierIsInert(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	open, closing := bedrockGuardTags("xyz")
	req := &BedrockConverseRequest{
		ModelID:     "anthropic.claude-3-5-sonnet-v2",
		Messages:    []BedrockMessage{{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr(open + "guarded" + closing)}}}},
		ExtraParams: map[string]interface{}{"amazon-bedrock-guardrailConfig": json.RawMessage(`{"tagSuffix":"xyz"}`)},
	}
	liftInvokeGuardrailConfig(req)
	assert.Nil(t, req.ExtraParams)
	require.NotNil(t, req.GuardrailConfig)
	assert.Equal(t, "xyz", req.GuardrailConfig.TagSuffix)

	bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	result, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	assert.Nil(t, result.GuardrailConfig, "a config naming no guardrail must not be sent")
	assert.Nil(t, result.ExtraParams)
	require.Len(t, result.Messages, 1)
	require.Len(t, result.Messages[0].Content, 1)
	require.NotNil(t, result.Messages[0].Content[0].Text)
	assert.Equal(t, open+"guarded"+closing, *result.Messages[0].Content[0].Text, "tags stay literal without a guardrail")

	liftInvokeGuardrailConfig(&BedrockConverseRequest{})
	liftInvokeGuardrailConfig(nil)
}

// TestBedrockInvokeRequest_ApplyGuardrailHeaders: the X-Amzn-Bedrock-Guardrail* request
// headers of an InvokeModel ingress call become the typed Converse guardrail config, win
// over a body guardrailConfig, and are ignored when identifier or version is missing.
func TestBedrockInvokeRequest_ApplyGuardrailHeaders(t *testing.T) {
	t.Run("headers set the config", func(t *testing.T) {
		req := &BedrockInvokeRequest{ModelID: "anthropic.claude-3-5-sonnet-v2"}
		req.ApplyGuardrailHeaders("gr-header", "2", "enabled")
		converse := req.ToBedrockConverseRequest()
		require.NotNil(t, converse.GuardrailConfig)
		assert.Equal(t, "gr-header", converse.GuardrailConfig.GuardrailIdentifier)
		assert.Equal(t, "2", converse.GuardrailConfig.GuardrailVersion)
		require.NotNil(t, converse.GuardrailConfig.Trace)
		assert.Equal(t, "enabled", *converse.GuardrailConfig.Trace)
		assert.Nil(t, converse.ExtraParams)
	})
	t.Run("headers win over the body field and keep its InvokeModel-only keys", func(t *testing.T) {
		var req BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{"messages":[],"guardrailConfig":{"guardrailIdentifier":"gr-body","guardrailVersion":"1","streamProcessingMode":"async"},"amazon-bedrock-guardrailConfig":{"tagSuffix":"xyz"}}`), &req))
		req.ApplyGuardrailHeaders("gr-header", "2", "")
		converse := req.ToBedrockConverseRequest()
		require.NotNil(t, converse.GuardrailConfig)
		assert.Equal(t, "gr-header", converse.GuardrailConfig.GuardrailIdentifier)
		assert.Equal(t, "2", converse.GuardrailConfig.GuardrailVersion)
		assert.Nil(t, converse.GuardrailConfig.Trace)
		require.NotNil(t, converse.GuardrailConfig.StreamProcessingMode)
		assert.Equal(t, "async", *converse.GuardrailConfig.StreamProcessingMode)
		assert.Equal(t, "xyz", converse.GuardrailConfig.TagSuffix)
	})
	t.Run("SDK uppercase trace values become Converse lowercase", func(t *testing.T) {
		for header, want := range map[string]string{"ENABLED": "enabled", "DISABLED": "disabled", "ENABLED_FULL": "enabled_full"} {
			req := &BedrockInvokeRequest{ModelID: "anthropic.claude-3-5-sonnet-v2"}
			req.ApplyGuardrailHeaders("gr-header", "2", header)
			converse := req.ToBedrockConverseRequest()
			require.NotNil(t, converse.GuardrailConfig)
			require.NotNil(t, converse.GuardrailConfig.Trace)
			assert.Equal(t, want, *converse.GuardrailConfig.Trace, "header %q", header)
		}
	})
	t.Run("a shared in-process guardrailConfig map is not mutated", func(t *testing.T) {
		shared := map[string]interface{}{"guardrailIdentifier": "gr-body", "guardrailVersion": "1", "streamProcessingMode": "async"}
		req := &BedrockInvokeRequest{ModelID: "anthropic.claude-3-5-sonnet-v2", ExtraParams: map[string]interface{}{"guardrailConfig": shared}}
		req.ApplyGuardrailHeaders("gr-header", "2", "ENABLED")
		assert.Equal(t, map[string]interface{}{"guardrailIdentifier": "gr-body", "guardrailVersion": "1", "streamProcessingMode": "async"}, shared)

		converse := req.ToBedrockConverseRequest()
		require.NotNil(t, converse.GuardrailConfig)
		assert.Equal(t, "gr-header", converse.GuardrailConfig.GuardrailIdentifier)
		assert.Equal(t, "2", converse.GuardrailConfig.GuardrailVersion)
		require.NotNil(t, converse.GuardrailConfig.StreamProcessingMode)
		assert.Equal(t, "async", *converse.GuardrailConfig.StreamProcessingMode, "the body's other keys still carry over")
	})
	t.Run("a shared in-process ExtraParams map does not carry one request's headers to the next", func(t *testing.T) {
		shared := map[string]interface{}{"top_k": 5}
		first := &BedrockInvokeRequest{ModelID: "anthropic.claude-3-5-sonnet-v2", ExtraParams: shared}
		first.ApplyGuardrailHeaders("gr-header", "2", "enabled")
		assert.Equal(t, map[string]interface{}{"top_k": 5}, shared, "the caller's map is left untouched")

		second := &BedrockInvokeRequest{ModelID: "anthropic.claude-3-5-sonnet-v2", ExtraParams: shared}
		assert.Nil(t, second.ToBedrockConverseRequest().GuardrailConfig, "no headers, so no guardrail")
		firstConverse := first.ToBedrockConverseRequest()
		require.NotNil(t, firstConverse.GuardrailConfig)
		assert.Equal(t, "gr-header", firstConverse.GuardrailConfig.GuardrailIdentifier)
	})
	t.Run("identifier without version is ignored", func(t *testing.T) {
		req := &BedrockInvokeRequest{}
		req.ApplyGuardrailHeaders("gr-header", "", "enabled")
		assert.Nil(t, req.ExtraParams)
		assert.Nil(t, req.ToBedrockConverseRequest().GuardrailConfig)
	})
}

// TestInvokeGuardrailHeaders: the Converse-shaped guardrailConfig extra param that
// invokeBuildConfig strips from the body is rendered as the InvokeModel guardrail request
// headers, with the trace level uppercased as the header requires. A config missing the
// identifier or version, or no config at all, adds nothing.
func TestInvokeGuardrailHeaders(t *testing.T) {
	extra := map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr-1", "guardrailVersion": "3", "trace": "enabled_full"}}
	static := schemas.NewSecretVarMap(map[string]string{"X-Custom": "kept"})

	got := invokeGuardrailHeaders(static, extra)
	assert.Equal(t, "gr-1", got[guardrailIdentifierHeader].Val)
	assert.Equal(t, "3", got[guardrailVersionHeader].Val)
	assert.Equal(t, "ENABLED_FULL", got[guardrailTraceHeader].Val)
	assert.Equal(t, "kept", got["X-Custom"].Val)
	assert.NotContains(t, static, guardrailIdentifierHeader, "the shared provider headers are not mutated")

	assert.Equal(t, static, invokeGuardrailHeaders(static, nil))
	assert.Equal(t, static, invokeGuardrailHeaders(static, map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr-1"}}))

	// Every handler reads the params through these, and a request may carry none.
	assert.Nil(t, chatExtraParams(&schemas.BifrostChatRequest{}))
	assert.Nil(t, responsesExtraParams(&schemas.BifrostResponsesRequest{}))
	assert.Equal(t, extra, responsesExtraParams(&schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{ExtraParams: extra}}))
	assert.Equal(t, extra, chatExtraParams(&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{ExtraParams: extra}}))

	// The stream headers carry the guardrail alongside identity encoding.
	provider := &BedrockProvider{}
	stream := provider.invokeStreamHeaders(extra)
	assert.Equal(t, "identity", stream["Accept-Encoding"].Val)
	assert.Equal(t, "gr-1", stream[guardrailIdentifierHeader].Val)
}

// TestInvokeGuardrailHeaders_DoesNotMutateSharedHeaders: with no per-request guardrail config
// the provider's static headers are returned as-is, and a configured trace header must not be
// rewritten in place (that map is shared by every concurrent request).
func TestInvokeGuardrailHeaders_DoesNotMutateSharedHeaders(t *testing.T) {
	static := schemas.NewSecretVarMap(map[string]string{guardrailTraceHeader: "enabled", "X-Custom": "kept"})
	_ = invokeGuardrailHeaders(static, nil)
	assert.Equal(t, "enabled", static[guardrailTraceHeader].Val)

	withConfig := map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr-1", "guardrailVersion": "3", "trace": "enabled"}}
	got := invokeGuardrailHeaders(static, withConfig)
	assert.Equal(t, "ENABLED", got[guardrailTraceHeader].Val)
	assert.Equal(t, "enabled", static[guardrailTraceHeader].Val)
	assert.NotContains(t, static, guardrailIdentifierHeader)
}

// TestInvokeGuardrailBodyConfig_StreamModeWithoutSuffix: streamProcessingMode reaches the body
// whether or not the caller supplied a tagSuffix, and a marked block without one still gets a
// generated suffix alongside the mode.
func TestInvokeGuardrailBodyConfig_StreamModeWithoutSuffix(t *testing.T) {
	extra := map[string]any{"guardrailConfig": map[string]any{"streamProcessingMode": "async"}}
	body, err := invokeGuardrailBodyConfig(extra)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"streamProcessingMode": "async"}, body)

	body, err = invokeGuardrailBodyConfig(map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr-1"}})
	require.NoError(t, err)
	assert.Nil(t, body, "nothing to inject")

	userRole := schemas.ResponsesInputMessageRoleUser
	responses := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Params:   &schemas.ResponsesParameters{ExtraParams: extra},
		Input: []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("guard me"), GuardContent: &schemas.GuardContent{}},
		}}}},
	}
	_, got, err := invokeGuardTagging(responses)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "async", got["streamProcessingMode"])
	assert.Len(t, got["tagSuffix"], bedrockGuardTagSuffixLength)

	unmarked := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.anthropic.claude-sonnet-4-6", Params: &schemas.ResponsesParameters{ExtraParams: extra}}
	_, got, err = invokeGuardTagging(unmarked)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"streamProcessingMode": "async"}, got)

	chat := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Params:   &schemas.ChatParameters{ExtraParams: extra},
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("guard me"), GuardContent: &schemas.GuardContent{}},
		}}}},
	}
	_, got, err = invokeChatGuardTagging(chat)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "async", got["streamProcessingMode"])
	assert.Len(t, got["tagSuffix"], bedrockGuardTagSuffixLength)
}

// TestInvokeNativeGuardrailOutcomeRoundTrip: a native InvokeModel upstream reports its guardrail
// outcome as top-level amazon-bedrock-* fields; the provider keeps them on the response and the
// Bedrock invoke egress renders them verbatim, in AWS's own trace shape.
func TestInvokeNativeGuardrailOutcomeRoundTrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	nativeTrace := `{"guardrail":{"input":{"gr-1":[{"topicPolicy":{"topics":[{"name":"x","action":"BLOCKED"}]}}]},"outputs":[]}}`
	resp := &schemas.BifrostResponsesResponse{
		ID:                  schemas.Ptr("msg_1"),
		Model:               "anthropic.claude-3-5-sonnet-v2",
		ProviderExtraFields: map[string]interface{}{anthropic.BedrockInvokeGuardrailActionKey: "INTERVENED", anthropic.BedrockInvokeGuardrailTraceKey: json.RawMessage(nativeTrace)},
	}
	out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
	require.NoError(t, err)
	body, err := sonic.Marshal(out)
	require.NoError(t, err)
	assert.Equal(t, "INTERVENED", gjson.GetBytes(body, "amazon-bedrock-guardrailAction").String(), "%s", body)
	assert.JSONEq(t, nativeTrace, gjson.GetBytes(body, "amazon-bedrock-trace").Raw, "%s", body)
}

// TestInvokeNativeStreamGuardrailOutcome: a native upstream's raw trace and action ride the
// last chunk of the terminal event verbatim, inside the chunk's own JSON.
func TestInvokeNativeStreamGuardrailOutcome(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	nativeTrace := `{"guardrail":{"input":{"gr-1":[{"topicPolicy":{"topics":[{"name":"x","action":"BLOCKED"}]}}]},"outputs":[]}}`
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Model:               "anthropic.claude-3-5-sonnet-v2",
			Usage:               &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 2},
			ProviderExtraFields: map[string]interface{}{anthropic.BedrockInvokeGuardrailActionKey: "INTERVENED", anthropic.BedrockInvokeGuardrailTraceKey: json.RawMessage(nativeTrace)},
		},
	}
	_, out, err := ToBedrockInvokeMessagesStreamResponse(ctx, resp)
	require.NoError(t, err)
	frames := out.(*BedrockStreamEvent).ToEncodedEvents()
	require.NotEmpty(t, frames)
	last := frames[len(frames)-1].Payload.(BedrockInvokeStreamChunkEvent)
	assert.Equal(t, "INTERVENED", gjson.GetBytes(last.Bytes, "amazon-bedrock-guardrailAction").String(), "%s", last.Bytes)
	assert.JSONEq(t, nativeTrace, gjson.GetBytes(last.Bytes, "amazon-bedrock-trace").Raw, "%s", last.Bytes)
	for _, f := range frames[:len(frames)-1] {
		assert.False(t, gjson.GetBytes(f.Payload.(BedrockInvokeStreamChunkEvent).Bytes, "amazon-bedrock-trace").Exists())
	}
}

// TestInvokeGuardTagging_PreservesGroundingQualifiers: a block marked grounding_source or query
// keeps its role through InvokeModel, as the groundingSource/query tag AWS reads for contextual
// grounding. Alone the tag is excluded from other policies (as on Converse); guard_content
// nests it inside a guardContent tag so the other policies evaluate it too.
func TestInvokeGuardTagging_PreservesGroundingQualifiers(t *testing.T) {
	const suffix = "xyz"
	guard := func(text string) string {
		return "<amazon-bedrock-guardrails-guardContent_xyz>" + text + "</amazon-bedrock-guardrails-guardContent_xyz>"
	}
	source := func(text string) string {
		return "<amazon-bedrock-guardrails-groundingSource_xyz>" + text + "</amazon-bedrock-guardrails-groundingSource_xyz>"
	}
	query := func(text string) string {
		return "<amazon-bedrock-guardrails-query_xyz>" + text + "</amazon-bedrock-guardrails-query_xyz>"
	}

	cases := []struct {
		name       string
		qualifiers []string
		want       string
	}{
		{"unqualified", nil, guard("t")},
		{"guard_content", []string{"guard_content"}, guard("t")},
		{"grounding_source", []string{"grounding_source"}, source("t")},
		{"query", []string{"query"}, query("t")},
		{"grounding_source and guard_content", []string{"grounding_source", "guard_content"}, guard(source("t"))},
		{"query and guard_content", []string{"guard_content", "query"}, guard(query("t"))},
	}
	userRole := schemas.ResponsesInputMessageRoleUser
	extra := map[string]any{"guardrailConfig": map[string]any{"tagSuffix": suffix}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			responses := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "us.anthropic.claude-sonnet-4-6",
				Params:   &schemas.ResponsesParameters{ExtraParams: extra},
				Input: []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("t"), GuardContent: &schemas.GuardContent{Qualifiers: tc.qualifiers}},
				}}}},
			}
			tagged, _, err := invokeGuardTagging(responses)
			require.NoError(t, err)
			assert.Equal(t, tc.want, *tagged.Input[0].Content.ContentBlocks[0].Text)

			chat := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "us.anthropic.claude-sonnet-4-6",
				Params:   &schemas.ChatParameters{ExtraParams: extra},
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
					{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("t"), GuardContent: &schemas.GuardContent{Qualifiers: tc.qualifiers}},
				}}}},
			}
			taggedChat, _, err := invokeChatGuardTagging(chat)
			require.NoError(t, err)
			assert.Equal(t, tc.want, *taggedChat.Input[0].Content.ContentBlocks[0].Text)
		})
	}
}

// TestInvokeChatGuardTagging_RendersMarkersAsInlineTags mirrors the Responses test for the
// Chat path: marked text blocks are tagged on a copy, marked images degrade to plain images.
func TestInvokeChatGuardTagging_RendersMarkersAsInlineTags(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	request := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Some context.")},
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("What is the capital of France?"), GuardContent: &schemas.GuardContent{Qualifiers: []string{"query"}}},
		}}}},
		Params: &schemas.ChatParameters{MaxCompletionTokens: schemas.Ptr(64), ExtraParams: map[string]any{"guardrailConfig": map[string]any{
			"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT", "tagSuffix": "xyz",
		}}},
	}

	tagged, guardrailBody, err := invokeChatGuardTagging(request)
	require.NoError(t, err)
	require.NotSame(t, request, tagged)
	require.Equal(t, map[string]any{"tagSuffix": "xyz"}, guardrailBody)
	assert.NotNil(t, request.Input[0].Content.ContentBlocks[1].GuardContent, "shared request must stay untouched")

	queryOpen, queryClosing := bedrockTags(bedrockQueryTagPrefix, "xyz") // the block is marked query, so it keeps that role
	assert.Equal(t, "Some context.", *tagged.Input[0].Content.ContentBlocks[0].Text)
	assert.Equal(t, queryOpen+"What is the capital of France?"+queryClosing, *tagged.Input[0].Content.ContentBlocks[1].Text)
	assert.Nil(t, tagged.Input[0].Content.ContentBlocks[1].GuardContent)

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicChatRequestBody(ctx, tagged, provider.invokeBuildConfig(tagged.Model, false, false, guardrailBody))
	require.Nil(t, bifrostErr)
	assert.Equal(t, "xyz", gjson.GetBytes(body, "amazon-bedrock-guardrailConfig.tagSuffix").String())
	assert.False(t, gjson.GetBytes(body, "guardrailConfig").Exists(), "%s", body)
	assert.Contains(t, string(body), queryOpen+"What is the capital of France?"+queryClosing)

	plain := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock, Model: "us.anthropic.claude-sonnet-4-6",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")}}},
	}
	same, none, err := invokeChatGuardTagging(plain)
	require.NoError(t, err)
	assert.Same(t, plain, same)
	assert.Nil(t, none)
}

// TestInvokeChatGuardTagging_PreservesCacheControlAndCitations tests that prompt caching and
// citation settings on document blocks survive request deep-copying during Bedrock guardrail tagging.
func TestInvokeChatGuardTagging_PreservesCacheControlAndCitations(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ttl := "1h"
	enabled := true
	request := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "us.anthropic.claude-sonnet-4-6",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{
				Type:         schemas.ChatContentBlockTypeFile,
				File:         &schemas.ChatInputFile{FileID: schemas.Ptr("file_test123"), Filename: schemas.Ptr("doc.txt")},
				CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl},
				Citations:    &schemas.Citations{Enabled: &enabled},
			},
			{
				Type:         schemas.ChatContentBlockTypeText,
				Text:         schemas.Ptr("Guarded question"),
				GuardContent: &schemas.GuardContent{Qualifiers: []string{"query"}},
			},
		}}}},
		Params: &schemas.ChatParameters{ExtraParams: map[string]any{"guardrailConfig": map[string]any{
			"guardrailIdentifier": "test-guardrail-id", "guardrailVersion": "DRAFT", "tagSuffix": "xyz",
		}}},
	}

	tagged, guardrailBody, err := invokeChatGuardTagging(request)
	require.NoError(t, err)
	require.NotSame(t, request, tagged)

	block0 := tagged.Input[0].Content.ContentBlocks[0]
	require.NotNil(t, block0.CacheControl, "CacheControl must survive deep copy during guard tagging")
	assert.Equal(t, "1h", *block0.CacheControl.TTL)
	require.NotNil(t, block0.Citations, "Citations must survive deep copy during guard tagging")
	assert.True(t, *block0.Citations.Enabled)

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicChatRequestBody(ctx, tagged, provider.invokeBuildConfig(tagged.Model, false, false, guardrailBody))
	require.Nil(t, bifrostErr)
	assert.Equal(t, "document", gjson.GetBytes(body, "messages.0.content.0.type").String())
	assert.Equal(t, "ephemeral", gjson.GetBytes(body, "messages.0.content.0.cache_control.type").String())
	assert.True(t, gjson.GetBytes(body, "messages.0.content.0.citations.enabled").Bool())
	assert.Contains(t, gjson.GetBytes(body, "messages.0.content.1.text").String(), "amazon-bedrock-guardrails-query_xyz")
}

// TestGuardTagSuffixValidation_InvokePath: a caller-supplied tagSuffix outside AWS's 1-20
// alphanumeric constraint is rejected before it is spliced into a tag name, on both the
// Responses and Chat InvokeModel paths; the boundary-valid values pass.
func TestGuardTagSuffixValidation_InvokePath(t *testing.T) {
	userRole := schemas.ResponsesInputMessageRoleUser
	build := func(suffix string) (*schemas.BifrostResponsesRequest, *schemas.BifrostChatRequest) {
		extra := map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr", "guardrailVersion": "1", "tagSuffix": suffix}}
		responses := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock, Model: "us.anthropic.claude-sonnet-4-6",
			Input:  []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
			Params: &schemas.ResponsesParameters{ExtraParams: extra},
		}
		chat := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock, Model: "us.anthropic.claude-sonnet-4-6",
			Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
			Params: &schemas.ChatParameters{ExtraParams: extra},
		}
		return responses, chat
	}
	for _, bad := range []string{"xy>z", "with space", "toolongtoolongtoolong", "ünïcode", "a-b"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			responses, chat := build(bad)
			_, _, err := invokeGuardTagging(responses)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "tagSuffix")
			_, _, err = invokeChatGuardTagging(chat)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "tagSuffix")
		})
	}
	for _, good := range []string{"a", "xyz", "ABC123", "abcdefghijklmnopqrst"} {
		t.Run("accepts "+good, func(t *testing.T) {
			responses, chat := build(good)
			_, body, err := invokeGuardTagging(responses)
			require.NoError(t, err)
			assert.Equal(t, good, body["tagSuffix"])
			_, body, err = invokeChatGuardTagging(chat)
			require.NoError(t, err)
			assert.Equal(t, good, body["tagSuffix"])
		})
	}
}

// TestInvokeResponseCarriesGuardrailTraceAndAction: an InvokeModel-shaped response reports
// the guardrail outcome the way AWS does, amazon-bedrock-guardrailAction plus the trace the
// Converse upstream returned, so an invoke client can see that its guardrail applied.
func TestInvokeResponseCarriesGuardrailTraceAndAction(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	trace := &BedrockConverseTrace{Guardrail: &BedrockGuardrailTrace{}}
	text := "Paris"
	role := schemas.ResponsesInputMessageRoleAssistant
	msgType := schemas.ResponsesMessageTypeMessage
	base := func() *schemas.BifrostResponsesResponse {
		return &schemas.BifrostResponsesResponse{
			Model: "anthropic.claude-3-5-sonnet-v2",
			Output: []schemas.ResponsesMessage{{Type: &msgType, Role: &role, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesOutputMessageContentTypeText, Text: &text},
			}}}},
		}
	}

	t.Run("trace enabled, no intervention", func(t *testing.T) {
		resp := base()
		resp.ProviderExtraFields = map[string]interface{}{"trace": trace}
		out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
		require.NoError(t, err)
		msg := out.(*BedrockInvokeMessagesResponse)
		assert.Equal(t, "NONE", msg.GuardrailAction)
		require.NotNil(t, msg.Trace)
		body, err := sonic.Marshal(msg)
		require.NoError(t, err)
		assert.True(t, gjson.GetBytes(body, "amazon-bedrock-trace.guardrail").Exists(), "%s", body)
		assert.Equal(t, "NONE", gjson.GetBytes(body, "amazon-bedrock-guardrailAction").String())
	})
	t.Run("intervened without trace", func(t *testing.T) {
		resp := base()
		resp.StopReason = schemas.Ptr("guardrail_intervened")
		out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
		require.NoError(t, err)
		msg := out.(*BedrockInvokeMessagesResponse)
		assert.Equal(t, "INTERVENED", msg.GuardrailAction)
		assert.Nil(t, msg.Trace)
	})
	t.Run("no guardrail leaves both fields out", func(t *testing.T) {
		out, err := ToBedrockInvokeMessagesResponse(ctx, base())
		require.NoError(t, err)
		body, err := sonic.Marshal(out)
		require.NoError(t, err)
		assert.False(t, gjson.GetBytes(body, "amazon-bedrock-guardrailAction").Exists(), "%s", body)
		assert.False(t, gjson.GetBytes(body, "amazon-bedrock-trace").Exists(), "%s", body)
	})
}

// TestInvokeConverseGuardrailBlockReportsEndTurn: AWS InvokeModel reports a guardrail block,
// on input or output, as stop_reason end_turn with the blocked messaging as content, flagged
// only by amazon-bedrock-guardrailAction. A Converse guardrail_intervened must render the same;
// content_filtered is the model refusing.
func TestInvokeConverseGuardrailBlockReportsEndTurn(t *testing.T) {
	blocked := "Sorry, the model cannot answer this question."
	for _, tt := range []struct{ converseStop, wantStop, wantAction string }{
		{"guardrail_intervened", "end_turn", "INTERVENED"},
		{"content_filtered", "refusal", ""},
	} {
		t.Run(tt.converseStop, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			converse := &BedrockConverseResponse{
				Output:     &BedrockConverseOutput{Message: &BedrockMessage{Role: BedrockMessageRoleAssistant, Content: []BedrockContentBlock{{Text: &blocked}}}},
				StopReason: tt.converseStop,
				Usage:      &BedrockTokenUsage{InputTokens: 1, OutputTokens: 1},
			}
			resp, err := converse.ToBifrostResponsesResponse(ctx, "")
			require.NoError(t, err)
			out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
			require.NoError(t, err)
			body, err := providerUtils.MarshalSorted(out)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStop, gjson.GetBytes(body, "stop_reason").String(), "%s", body)
			assert.Equal(t, blocked, gjson.GetBytes(body, "content.0.text").String(), "%s", body)
			assert.Equal(t, tt.wantAction, gjson.GetBytes(body, "amazon-bedrock-guardrailAction").String(), "%s", body)
		})
	}
}

// TestGuardTagSuffixValidation_IsCallerInput: the validator's error is the caller-input
// class, so every path reports a 400 rather than an internal marshal failure.
func TestGuardTagSuffixValidation_IsCallerInput(t *testing.T) {
	err := validateGuardTagSuffix("bad>suffix")
	require.Error(t, err)
	badRequest, ok := providerUtils.AsBifrostBadRequestError(err)
	require.True(t, ok, "tagSuffix validation must be an invalid-request error")
	require.NotNil(t, badRequest.StatusCode)
	assert.Equal(t, 400, *badRequest.StatusCode)

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(BedrockContextKeyAnthropicInvokeIngress, true)
	userRole := schemas.ResponsesInputMessageRoleUser
	provider := &BedrockProvider{}
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock, Model: "us.anthropic.claude-sonnet-4-6",
		Input:  []schemas.ResponsesMessage{{Role: &userRole, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}, ExtraParams: map[string]any{"guardrailConfig": map[string]any{"guardrailIdentifier": "gr", "guardrailVersion": "1", "tagSuffix": "bad>suffix"}}},
	}
	_, err = provider.buildCountTokensBody(ctx, req)
	require.Error(t, err)
	_, ok = providerUtils.AsBifrostBadRequestError(err)
	assert.True(t, ok, "count-tokens must keep the caller-input class through buildCountTokensBody")

	// CountTokens itself must surface it as a 400, not wrap it as a marshal failure.
	_, bifrostErr := provider.CountTokens(ctx, schemas.Key{}, req)
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.StatusCode)
	assert.Equal(t, 400, *bifrostErr.StatusCode)
	require.NotNil(t, bifrostErr.Error)
	assert.NotEqual(t, schemas.ErrProviderRequestMarshal, bifrostErr.Error.Message, "a bad tagSuffix is caller input, not a marshal fault")
}

// TestInvokeStreamLastChunkCarriesGuardrailTraceAndAction: on invoke-with-response-stream
// the guardrail outcome is merged into the JSON inside the last chunk's bytes of the
// terminal event, as AWS reports it, and nowhere else.
func TestInvokeStreamLastChunkCarriesGuardrailTraceAndAction(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	trace := &BedrockConverseTrace{Guardrail: &BedrockGuardrailTrace{}}
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Model:               "anthropic.claude-3-5-sonnet-v2",
			Usage:               &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 2},
			ProviderExtraFields: map[string]interface{}{"trace": trace},
		},
	}
	_, out, err := ToBedrockInvokeMessagesStreamResponse(ctx, resp)
	require.NoError(t, err)
	event := out.(*BedrockStreamEvent)
	frames := event.ToEncodedEvents()
	require.Len(t, frames, 2, "Completed renders message_delta + message_stop")
	first := frames[0].Payload.(BedrockInvokeStreamChunkEvent)
	last := frames[1].Payload.(BedrockInvokeStreamChunkEvent)
	// The SDK only decodes event["chunk"]["bytes"], so the outcome must live inside it.
	assert.False(t, gjson.GetBytes(first.Bytes, "amazon-bedrock-guardrailAction").Exists(), "%s", first.Bytes)
	assert.False(t, gjson.GetBytes(first.Bytes, "amazon-bedrock-trace").Exists(), "%s", first.Bytes)
	assert.Equal(t, "message_stop", gjson.GetBytes(last.Bytes, "type").String(), "the original event survives: %s", last.Bytes)
	assert.Equal(t, "NONE", gjson.GetBytes(last.Bytes, "amazon-bedrock-guardrailAction").String(), "%s", last.Bytes)
	assert.True(t, gjson.GetBytes(last.Bytes, "amazon-bedrock-trace.guardrail").Exists(), "%s", last.Bytes)
	envelope, err := sonic.Marshal(last)
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(envelope, "amazon-bedrock-guardrailAction").Exists(), "nothing rides beside bytes: %s", envelope)
	assert.False(t, gjson.GetBytes(envelope, "amazon-bedrock-trace").Exists(), "nothing rides beside bytes: %s", envelope)

	// A text delta mid-stream carries nothing.
	delta := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("Par"), OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0)}
	_, mid, err := ToBedrockInvokeMessagesStreamResponse(ctx, delta)
	require.NoError(t, err)
	if mid != nil {
		for _, f := range mid.(*BedrockStreamEvent).ToEncodedEvents() {
			p := f.Payload.(BedrockInvokeStreamChunkEvent)
			assert.False(t, gjson.GetBytes(p.Bytes, "amazon-bedrock-guardrailAction").Exists(), "%s", p.Bytes)
			assert.False(t, gjson.GetBytes(p.Bytes, "amazon-bedrock-trace").Exists(), "%s", p.Bytes)
		}
	}
}

// TestToBedrockInvokeAnthropicResponse_ZeroThinkingTokensForwarded: when adaptive
// thinking is requested but the model chooses not to think, InvokeModel upstream
// still returns usage.output_tokens_details.thinking_tokens: 0 (verified in the log
// store for global.anthropic.claude-sonnet-5). That explicit zero must reach the
// client; only an absent upstream breakdown (previous test) stays absent.
func TestToBedrockInvokeAnthropicResponse_ZeroThinkingTokensForwarded(t *testing.T) {
	model := "global.anthropic.claude-sonnet-5"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:         63,
			OutputTokens:        281,
			TotalTokens:         344,
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{ReasoningTokens: 0},
		},
	}

	raw, err := sonic.Marshal(toBedrockInvokeAnthropicResponse(resp, model))
	require.NoError(t, err)
	usage := gjson.GetBytes(raw, "usage")
	thinking := usage.Get("output_tokens_details.thinking_tokens")
	assert.True(t, thinking.Exists(), "explicit zero breakdown must be forwarded, got usage %s", usage.Raw)
	assert.EqualValues(t, 0, thinking.Int())
	assert.EqualValues(t, 281, usage.Get("output_tokens").Int())
}

// A breakdown that only carries web-search counts is not a thinking breakdown;
// Anthropic omits output_tokens_details on such responses and so must the egress.
func TestToBedrockInvokeAnthropicResponse_SearchOnlyDetailsOmitThinking(t *testing.T) {
	model := "global.anthropic.claude-sonnet-5"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:         10,
			OutputTokens:        5,
			TotalTokens:         15,
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{NumSearchQueries: schemas.Ptr(2)},
		},
	}
	raw, err := sonic.Marshal(toBedrockInvokeAnthropicResponse(resp, model))
	require.NoError(t, err)
	assert.False(t, gjson.GetBytes(raw, "usage.output_tokens_details").Exists(), "search-only details must not fabricate a thinking breakdown: %s", raw)
}

func TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesZeroThinkingTokens(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:         63,
				OutputTokens:        281,
				TotalTokens:         344,
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{ReasoningTokens: 0},
			},
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 2, "expected message_delta + message_stop")

	usage := gjson.GetBytes(frames[0], "usage")
	thinking := usage.Get("output_tokens_details.thinking_tokens")
	assert.True(t, thinking.Exists(), "message_delta must forward an explicit zero breakdown, got usage %s", usage.Raw)
	assert.EqualValues(t, 0, thinking.Int())
}

// TestInvokeIngressCarriesEagerInputStreaming covers Claude Code in Bedrock mode
// pointed at Bifrost's /bedrock invoke routes. It opts in per tool
// (eager_input_streaming) or, on older clients, with the
// fine-grained-tool-streaming beta in the body's anthropic_beta. Both used to be
// dropped by convertAnthropicTools, so the Converse egress never asked Claude to
// stream tool input and long arguments arrived in one late burst. The model is
// one Bifrost does not opt in by default, so only the client's own opt-in can
// produce the beta.
func TestInvokeIngressCarriesEagerInputStreaming(t *testing.T) {
	writeTool := func(extra map[string]interface{}) map[string]interface{} {
		tool := map[string]interface{}{
			"name":         "Write",
			"description":  "Write a file",
			"input_schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"content": map[string]interface{}{"type": "string"}}},
		}
		for k, v := range extra {
			tool[k] = v
		}
		return tool
	}
	cases := []struct {
		name      string
		tool      map[string]interface{}
		beta      interface{}
		wantEager *bool
	}{
		{name: "per-tool flag", tool: writeTool(map[string]interface{}{"eager_input_streaming": true}), wantEager: schemas.Ptr(true)},
		{name: "legacy beta array", tool: writeTool(nil), beta: []interface{}{"fine-grained-tool-streaming-2025-05-14"}, wantEager: schemas.Ptr(true)},
		{name: "explicit false beats the beta", tool: writeTool(map[string]interface{}{"eager_input_streaming": false}), beta: []interface{}{"fine-grained-tool-streaming-2025-05-14"}, wantEager: schemas.Ptr(false)},
		{name: "no opt-in", tool: writeTool(nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &BedrockInvokeRequest{
				ModelID:       "anthropic.claude-sonnet-4-5-20250929-v1:0",
				AnthropicBeta: tc.beta,
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("write the file")}}},
				},
				Tools: []interface{}{tc.tool},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			require.Len(t, bifrostReq.Params.Tools, 1)
			assert.Equal(t, tc.wantEager, bifrostReq.Params.Tools[0].EagerInputStreaming)

			egress, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			var betas []string
			if egress.AdditionalModelRequestFields != nil {
				if raw, ok := egress.AdditionalModelRequestFields.Get("anthropic_beta"); ok {
					encoded, err := sonic.Marshal(raw)
					require.NoError(t, err)
					require.NoError(t, sonic.Unmarshal(encoded, &betas))
				}
			}
			wantBeta := tc.wantEager != nil && *tc.wantEager
			assert.Equal(t, wantBeta, slices.Contains(betas, anthropic.AnthropicEagerInputStreamingBetaHeader), "anthropic_beta = %v", betas)
		})
	}
}

// An InvokeModel body is where AWS documents disable_parallel_tool_use for Claude; converting
// it to Converse must keep the instruction instead of dropping it with the rest of tool_choice.
func TestToBedrockConverseRequest_InvokeDisableParallelToolUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		choice map[string]interface{}
		want   *bool
	}{
		{"disable true", map[string]interface{}{"type": "auto", "disable_parallel_tool_use": true}, schemas.Ptr(false)},
		{"disable false", map[string]interface{}{"type": "any", "disable_parallel_tool_use": false}, schemas.Ptr(true)},
		{"absent", map[string]interface{}{"type": "auto"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &BedrockInvokeRequest{
				ModelID: "global.anthropic.claude-sonnet-4-6",
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("Weather in Tokyo, Paris and Lima?")}}},
				},
				Tools:      []interface{}{anthropicToolMap("get_weather", nil)},
				ToolChoice: tc.choice,
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.want, bifrostReq.Params.ParallelToolCalls)
		})
	}
}

// TestInvokeIngressTopLevelCacheControlBecomesCachePoint covers the /bedrock/model/{id}/invoke
// ingress for issue #8541: an Anthropic-dialect invoke body with a top-level cache_control is
// served over Converse, so the automatic breakpoint must survive invoke -> Converse -> Bifrost
// -> Converse and land as a trailing cachePoint on the last message.
func TestInvokeIngressTopLevelCacheControlBecomesCachePoint(t *testing.T) {
	body := []byte(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":64,` +
		`"cache_control":{"type":"ephemeral","ttl":"1h"},` +
		`"system":"You are a helpful assistant.",` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"Say OK."}]}]}`)
	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal(body, &req))
	req.ModelID = "eu.anthropic.claude-sonnet-5-5"

	converseReq := req.ToBedrockConverseRequest()
	require.NotNil(t, converseReq)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotEmpty(t, out.Messages)
	last := out.Messages[len(out.Messages)-1].Content
	require.GreaterOrEqual(t, len(last), 2, "last message content: %+v", last)
	cp := last[len(last)-1].CachePoint
	require.NotNil(t, cp, "top-level cache_control on the invoke body must become a trailing cachePoint: %+v", last)
	require.NotNil(t, cp.TTL)
	assert.Equal(t, "1h", *cp.TTL)
}

// invokeStreamMessageDeltaStopReason replays a ConverseStream turn through the production
// converters behind /invoke-with-response-stream and returns message_delta.delta.stop_reason.
func invokeStreamMessageDeltaStopReason(t *testing.T, events []*BedrockStreamEvent) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	state := NewBedrockResponsesStreamState()

	var stream []*schemas.BifrostResponsesStreamResponse
	for i, event := range events {
		out, bifrostErr, _ := event.ToBifrostResponsesStream(i, state)
		require.Nil(t, bifrostErr)
		stream = append(stream, out...)
	}
	stream = append(stream, FinalizeBedrockStream(state, len(events),
		&schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}, nil)...)

	stopReason := ""
	for _, resp := range stream {
		_, out, err := ToBedrockInvokeMessagesStreamResponse(ctx, resp)
		require.NoError(t, err)
		event, ok := out.(*BedrockStreamEvent)
		if !ok || event == nil {
			continue
		}
		for _, raw := range event.InvokeModelRawChunks {
			if gjson.GetBytes(raw, "type").String() == "message_delta" {
				stopReason = gjson.GetBytes(raw, "delta.stop_reason").String()
			}
		}
	}
	return stopReason
}

// TestToAnthropicInvokeStreamBytes_MessageDeltaStopReason is the regression test for #8550:
// a Converse turn that ends in a tool call closed the invoke stream with stop_reason
// "end_turn", so Anthropic-dialect clients treated it as finished and never ran the tool.
// The non-streaming invoke converter already reports tool_use for the same turn.
func TestToAnthropicInvokeStreamBytes_MessageDeltaStopReason(t *testing.T) {
	idx := 0
	textTurn := func(stopReason string) []*BedrockStreamEvent {
		return []*BedrockStreamEvent{
			{Role: schemas.Ptr("assistant")},
			{ContentBlockIndex: &idx, Delta: &BedrockContentBlockDelta{Text: schemas.Ptr("Hello")}},
			{ContentBlockIndex: &idx, ContentBlockStop: true},
			{StopReason: schemas.Ptr(stopReason)},
		}
	}

	tests := []struct {
		name     string
		events   []*BedrockStreamEvent
		expected string
	}{
		{
			name: "tool_use",
			events: []*BedrockStreamEvent{
				{Role: schemas.Ptr("assistant")},
				{ContentBlockIndex: &idx, Start: &BedrockContentBlockStart{
					ToolUse: &BedrockToolUseStart{ToolUseID: "tooluse_1", Name: "get_weather"},
				}},
				{ContentBlockIndex: &idx, Delta: &BedrockContentBlockDelta{
					ToolUse: &BedrockToolUseDelta{Input: `{"city":"Paris"}`},
				}},
				{ContentBlockIndex: &idx, ContentBlockStop: true},
				{StopReason: schemas.Ptr("tool_use")},
			},
			expected: "tool_use",
		},
		{name: "end_turn", events: textTurn("end_turn"), expected: "end_turn"},
		{name: "max_tokens", events: textTurn("max_tokens"), expected: "max_tokens"},
		{name: "guardrail_intervened", events: textTurn("guardrail_intervened"), expected: "end_turn"},
		{name: "content_filtered", events: textTurn("content_filtered"), expected: "refusal"},
		{name: "model_context_window_exceeded", events: textTurn("model_context_window_exceeded"), expected: "model_context_window_exceeded"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, invokeStreamMessageDeltaStopReason(t, tt.events))
		})
	}
}

// BenchmarkToAnthropicInvokeStreamBytes_TerminalEvent measures the terminal event of an
// invoke stream (message_delta + message_stop), which runs once per streamed turn.
func BenchmarkToAnthropicInvokeStreamBytes_TerminalEvent(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			StopReason: schemas.Ptr("tool_calls"),
			Usage:      &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := toAnthropicInvokeStreamBytes(ctx, resp); err != nil {
			b.Fatal(err)
		}
	}
}

// The invoke-with-response-stream route can be served by other providers, whose stop
// reasons reach the terminal event without IncompleteDetails. Only reasons Anthropic
// defines may reach message_delta.stop_reason.
func TestToAnthropicInvokeStreamBytes_StopReasonWithoutIncompleteDetails(t *testing.T) {
	tests := []struct {
		stopReason string
		expected   string
	}{
		{stopReason: "tool_calls", expected: "tool_use"},
		{stopReason: "stop", expected: "end_turn"},
		{stopReason: "compaction", expected: "compaction"},
		{stopReason: "pause_turn", expected: "pause_turn"},
		{stopReason: "guardrail_intervened", expected: "end_turn"},
		{stopReason: "content_filter", expected: "refusal"},
		{stopReason: "some_future_reason", expected: "end_turn"},
	}

	for _, tt := range tests {
		t.Run(tt.stopReason, func(t *testing.T) {
			resp := &schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeCompleted,
				Response: &schemas.BifrostResponsesResponse{StopReason: schemas.Ptr(tt.stopReason)},
			}
			frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
			require.NoError(t, err)
			require.NotEmpty(t, frames)
			assert.Equal(t, tt.expected, gjson.GetBytes(frames[0], "delta.stop_reason").String())
		})
	}
}

func TestInvokeBuildConfig_ExcludesInternalConverseFields(t *testing.T) {
	provider := &BedrockProvider{}
	config := provider.invokeBuildConfig("us.anthropic.claude-sonnet-4-6", false, false, nil)

	excluded := make(map[string]bool)
	for _, f := range config.ExcludeFields {
		excluded[f] = true
	}

	assert.True(t, excluded["guardrailConfig"], "guardrailConfig must be excluded")
	assert.True(t, excluded["additionalModelRequestFieldPaths"], "additionalModelRequestFieldPaths must be excluded")
	assert.True(t, excluded["additionalModelResponseFieldPaths"], "additionalModelResponseFieldPaths must be excluded")
}

// TestInvokeIngressCarriesToolStrict covers /bedrock/model/{modelId}/invoke with
// AWS's strict tool example: convertAnthropicTools must keep tools[].strict on
// its way through Converse, or the Converse egress sends the tool unenforced.
// strict:false survives ingress but, being the default, stays off the egress wire.
func TestInvokeIngressCarriesToolStrict(t *testing.T) {
	for _, strict := range []bool{true, false} {
		t.Run("strict="+strconv.FormatBool(strict), func(t *testing.T) {
			tool := anthropicToolMap("get_weather", nil)
			tool["strict"] = strict
			req := &BedrockInvokeRequest{
				ModelID: "us.anthropic.claude-sonnet-4-6-v1:0",
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("What's the weather like in San Francisco?")}}},
				},
				Tools: []interface{}{tool},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			require.Len(t, bifrostReq.Params.Tools, 1)
			require.NotNil(t, bifrostReq.Params.Tools[0].ResponsesToolFunction)
			assert.Equal(t, schemas.Ptr(strict), bifrostReq.Params.Tools[0].ResponsesToolFunction.Strict)

			bifrostReq.Provider = schemas.Bedrock
			egress, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			raw, err := sonic.Marshal(egress.ToolConfig)
			require.NoError(t, err)
			got := gjson.GetBytes(raw, "tools.0.toolSpec.strict")
			if !strict {
				assert.False(t, got.Exists(), "toolSpec.strict:false must stay off the Converse egress: %s", raw)
				return
			}
			assert.True(t, got.Exists(), "toolSpec.strict dropped on the Converse egress: %s", raw)
			assert.True(t, got.Bool())
		})
	}
}

// InvokeModel passes Anthropic's native `document` block through; it must be
// normalized into the Converse-shaped Document field instead of being dropped.

func TestBedrockContentBlock_AnthropicDocumentBase64Normalized(t *testing.T) {
	raw := `{"type":"document","title":"Q3 report","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.Document, "Anthropic-native document block must normalize into Converse-shaped Document")
	assert.Equal(t, "pdf", block.Document.Format)
	assert.Equal(t, "Q3 report", block.Document.Name)
	require.NotNil(t, block.Document.Source)
	require.NotNil(t, block.Document.Source.Bytes)
	assert.Equal(t, "JVBERi0xLjQK", *block.Document.Source.Bytes)
}

func TestBedrockContentBlock_AnthropicDocumentTextSourceNormalized(t *testing.T) {
	raw := `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"hello"}}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.Document)
	assert.Equal(t, "txt", block.Document.Format)
	assert.Empty(t, block.Document.Name, "the egress assigns the fallback name")
	require.NotNil(t, block.Document.Source)
	require.NotNil(t, block.Document.Source.Bytes)
	assert.Equal(t, "aGVsbG8=", *block.Document.Source.Bytes)
}

func TestBedrockContentBlock_AnthropicDocumentNestedInToolResultNormalized(t *testing.T) {
	raw := `{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}`

	var block BedrockContentBlock
	require.NoError(t, sonic.Unmarshal([]byte(raw), &block))

	require.NotNil(t, block.ToolResult)
	require.Len(t, block.ToolResult.Content, 1)
	require.NotNil(t, block.ToolResult.Content[0].Document)
	assert.Equal(t, "pdf", block.ToolResult.Content[0].Document.Format)
}

func TestBedrockInvokeRequest_AnthropicDocumentSurvivesDecoding(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"summarize"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))

	require.Len(t, req.Messages, 1)
	require.Len(t, req.Messages[0].Content, 2)
	require.NotNil(t, req.Messages[0].Content[1].Document)
}

// Replayed assistant text can carry Anthropic citation entries (an array); only
// document blocks carry the citations settings object.
func TestBedrockInvokeRequest_CitedAssistantTextSurvivesDecoding(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"summarize"}]},{"role":"assistant","content":[{"type":"text","text":"Revenue grew.","citations":[{"type":"char_location","cited_text":"Revenue grew","document_index":0,"document_title":"Q3","start_char_index":0,"end_char_index":12}]}]},{"role":"user","content":[{"type":"text","text":"thanks"}]}]}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))

	require.Len(t, req.Messages, 3)
	require.Len(t, req.Messages[1].Content, 1)
	require.NotNil(t, req.Messages[1].Content[0].Text)
	assert.Equal(t, "Revenue grew.", *req.Messages[1].Content[0].Text)
}

func TestBedrockDocumentToFileBlock_TextWithoutFormatIsPlainText(t *testing.T) {
	text := "data: quarterly numbers"
	block := bedrockDocumentToFileBlock(&BedrockDocumentSource{Name: "notes", Source: &BedrockDocumentSourceData{Text: &text}})

	require.NotNil(t, block.ResponsesInputMessageContentBlockFile)
	require.NotNil(t, block.ResponsesInputMessageContentBlockFile.FileData)
	assert.Equal(t, "data:text/plain;base64,"+base64.StdEncoding.EncodeToString([]byte(text)), *block.ResponsesInputMessageContentBlockFile.FileData)
}

func BenchmarkBedrockContentBlock_UnmarshalAnthropicDocument(b *testing.B) {
	raw := []byte(`{"type":"document","title":"Q3 report","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var block BedrockContentBlock
		if err := sonic.Unmarshal(raw, &block); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBedrockContentBlock_UnmarshalAnthropicImage(b *testing.B) {
	raw := []byte(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngBase64Fixture + `"}}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var block BedrockContentBlock
		if err := sonic.Unmarshal(raw, &block); err != nil {
			b.Fatal(err)
		}
	}
}

// TestToBedrockResponsesRequest_InvokeDocumentReachesEgress follows an Anthropic-native
// document block through the whole invoke route: decode -> Converse request -> Bifrost
// request -> outbound Bedrock request, and checks the document is still there.
func TestToBedrockResponsesRequest_InvokeDocumentReachesEgress(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"summarize"},{"type":"document","title":"Q3 report","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`

	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))
	req.ModelID = "us.anthropic.claude-haiku-4-5-20251001-v1:0"

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, out)

	var doc *BedrockDocumentSource
	for _, m := range out.Messages {
		for _, c := range m.Content {
			if c.Document != nil {
				doc = c.Document
			}
		}
	}
	require.NotNil(t, doc, "document block dropped before reaching the Bedrock request")
	assert.Equal(t, "pdf", doc.Format)
	require.NotNil(t, doc.Source)
	require.NotNil(t, doc.Source.Bytes)
	assert.Equal(t, "JVBERi0xLjQK", *doc.Source.Bytes)
}

// TestInvokeDocument_TextSourceStartingWithDataPrefix: a text-source document whose
// content begins with "data:" (any case) is literal text, not a data URL. It must reach
// the Converse egress as a document and the Anthropic egress as a text source (#9308).
func TestInvokeDocument_TextSourceStartingWithDataPrefix(t *testing.T) {
	for _, text := range []string{"Data: quarterly numbers", "data:text/plain,not a url", "DATA:x"} {
		t.Run(text, func(t *testing.T) {
			rawBlock, err := providerUtils.MarshalSorted(map[string]any{
				"type":   "document",
				"source": map[string]any{"type": "text", "media_type": "text/plain", "data": text},
			})
			require.NoError(t, err)
			body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"summarize"},` + string(rawBlock) + `]}]}`

			var req BedrockInvokeRequest
			require.NoError(t, sonic.Unmarshal([]byte(body), &req))
			req.ModelID = "us.anthropic.claude-haiku-4-5-20251001-v1:0"

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)

			// Converse egress.
			out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			var doc *BedrockDocumentSource
			for _, m := range out.Messages {
				for _, c := range m.Content {
					if c.Document != nil {
						doc = c.Document
					}
				}
			}
			require.NotNil(t, doc, "text document dropped on the Converse egress")
			assert.Equal(t, "txt", doc.Format)
			require.NotNil(t, doc.Source)
			require.NotNil(t, doc.Source.Bytes)
			decoded, err := base64.StdEncoding.DecodeString(*doc.Source.Bytes)
			require.NoError(t, err)
			assert.Equal(t, text, string(decoded))

			// Anthropic InvokeModel egress (thinking on): the original text source is rebuilt.
			anthropicReq, err := anthropic.ToAnthropicResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			wire, err := providerUtils.MarshalSorted(anthropicReq)
			require.NoError(t, err)
			var source gjson.Result
			for _, msg := range gjson.GetBytes(wire, "messages").Array() {
				for _, blk := range msg.Get("content").Array() {
					if blk.Get("type").String() == "document" {
						source = blk.Get("source")
					}
				}
			}
			require.True(t, source.Exists(), "document block missing from the Anthropic body: %s", wire)
			assert.Equal(t, "text", source.Get("type").String())
			assert.Equal(t, text, source.Get("data").String())
		})
	}
}

// TestInvokeDocument_ConverseNames checks that titles survive the full ingress
// path as valid, unique Converse names, including after truncation.
func TestInvokeDocument_ConverseNames(t *testing.T) {
	for _, title := range []string{"Q3_report.pdf!", strings.Repeat("a", 201)} {
		t.Run(title, func(t *testing.T) {
			block := map[string]any{"type": "document", "title": title, "source": map[string]any{"type": "base64", "media_type": "application/pdf", "data": "JVBERi0xLjQK"}}
			body, err := providerUtils.MarshalSorted(map[string]any{"max_tokens": 16, "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "summarize"}, block, block}}}})
			require.NoError(t, err)
			var req BedrockInvokeRequest
			require.NoError(t, sonic.Unmarshal(body, &req))
			req.ModelID = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			names := map[string]bool{}
			for _, msg := range out.Messages {
				for _, content := range msg.Content {
					if content.Document == nil {
						continue
					}
					doc := content.Document
					assert.Regexp(t, `^[a-zA-Z0-9 ()\[\]-]+$`, doc.Name)
					assert.LessOrEqual(t, len(doc.Name), 200)
					assert.NotEmpty(t, doc.Name)
					assert.False(t, names[doc.Name], "duplicate name %q", doc.Name)
					names[doc.Name] = true
					require.NotNil(t, doc.Source)
					assert.Equal(t, schemas.Ptr("JVBERi0xLjQK"), doc.Source.Bytes)
				}
			}
			require.Len(t, names, 2)
		})
	}
}

// The InvokeModel body must send a tail system reminder in the same form at turn N and at N+1,
// after Claude's tool_use reply is appended behind it, with the datasheet row held false as it
// is for released gateways. Before the placement pass, the role-less function_call item made
// the converter inline at N+1 a reminder it sent natively at N, which broke the cached prefix
// at that reminder on every turn (Opus 5.5 on InvokeModel, 2026-11-16).
func TestInvokeAnthropicBody_MidConvSystemReminderStableAcrossTurns(t *testing.T) {
	no := false
	providerUtils.SetCapabilityResolver(func(provider schemas.ModelProvider, _ string) *schemas.ModelCapabilities {
		if provider == schemas.Bedrock {
			return &schemas.ModelCapabilities{SupportsMidConversationSystem: &no}
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

	const reminder = "R1: the date is 2026-11-18."
	turn := func(raw string) []byte {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		var input []schemas.ResponsesMessage
		require.NoError(t, sonic.Unmarshal([]byte(raw), &input))
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "us.anthropic.claude-opus-5-5",
			Input:    input,
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("read"),
				DeferLoading:          schemas.Ptr(true),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			}}},
		}
		require.True(t, responsesUsesAnthropicInvokePath(ctx, req), "a deferred tool must take InvokeModel")
		body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, (&BedrockProvider{}).invokeBuildConfig(req.Model, false, true, nil))
		require.Nil(t, bifrostErr)
		return body
	}
	head := `{"type":"message","role":"user","content":"q1"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a1"}]},
		{"type":"message","role":"user","content":"q2"},
		{"type":"message","role":"system","content":[{"type":"input_text","text":"` + reminder + `","cache_control":{"type":"ephemeral"}}]}`
	reply := `,{"type":"function_call","call_id":"toolu_1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"toolu_1","output":"ok"}`

	for _, body := range [][]byte{turn("[" + head + "]"), turn("[" + head + reply + "]")} {
		msg := gjson.GetBytes(body, "messages.3")
		assert.Equal(t, "system", msg.Get("role").String(), "messages=%s", gjson.GetBytes(body, "messages").Raw)
		assert.Equal(t, reminder, msg.Get("content.0.text").String(), "messages=%s", gjson.GetBytes(body, "messages").Raw)
		assert.Equal(t, "ephemeral", msg.Get("content.0.cache_control.type").String())
	}
}

// InvokeModel non-streaming stop_reason follows the Anthropic enum and matches the streaming
// route: StopReason wins over IncompleteDetails, so a guardrail block (end_turn) is not
// reported as a model content filter (refusal). Issues #9379, #9495, #9497.
func TestToBedrockInvokeAnthropicResponse_StopReason(t *testing.T) {
	tests := []struct {
		name       string
		stopReason *string
		incomplete *schemas.ResponsesResponseIncompleteDetails
		expected   string
	}{
		{"max_tokens from length", schemas.Ptr("length"), nil, "max_tokens"},
		{"max_tokens from incomplete max_output_tokens", nil, &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens}, "max_tokens"},
		{"refusal from content_filter", schemas.Ptr("content_filter"), nil, "refusal"},
		{"refusal from incomplete content_filter", nil, &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter}, "refusal"},
		{"guardrail_intervened becomes end_turn", schemas.Ptr("guardrail_intervened"), &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter}, "end_turn"},
		{"model_context_window_exceeded is kept", schemas.Ptr("model_context_window_exceeded"), nil, "model_context_window_exceeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &schemas.BifrostResponsesResponse{StopReason: tt.stopReason, IncompleteDetails: tt.incomplete}
			result := toBedrockInvokeAnthropicResponse(resp, "claude-sonnet-4-6")
			assert.Equal(t, tt.expected, result.StopReason)
		})
	}
}

// A function_call output item upgrades end_turn to tool_use (Gemini reports a plain stop on
// a tool turn), but never overrides a truncation, a refusal or a guardrail block.
func TestToBedrockInvokeAnthropicResponse_StopReasonWithToolCall(t *testing.T) {
	tests := []struct {
		name       string
		stopReason *string
		expected   string
	}{
		{"stop with tool call is tool_use", schemas.Ptr("stop"), "tool_use"},
		{"no stop reason with tool call is tool_use", nil, "tool_use"},
		{"tool_calls is tool_use", schemas.Ptr("tool_calls"), "tool_use"},
		{"length with tool call stays max_tokens", schemas.Ptr("length"), "max_tokens"},
		{"content_filter with tool call stays refusal", schemas.Ptr("content_filter"), "refusal"},
		{"guardrail_intervened with tool call stays end_turn", schemas.Ptr("guardrail_intervened"), "end_turn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &schemas.BifrostResponsesResponse{
				StopReason: tt.stopReason,
				Output:     []schemas.ResponsesMessage{invokeStopReasonToolCallItem()},
			}
			result := toBedrockInvokeAnthropicResponse(resp, "claude-sonnet-4-6")
			assert.Equal(t, tt.expected, result.StopReason)
		})
	}
}

// The streaming route applies the same tool_use upgrade as the non-streaming one: a
// provider that reports a plain stop on a function-call turn (Gemini) still ends the
// stream with tool_use once a tool_use block was streamed. A server-side tool search is
// not a client tool call and does not upgrade.
func TestToAnthropicInvokeStreamBytes_StopReasonWithToolCall(t *testing.T) {
	toolItem := invokeStopReasonToolCallItem()
	searchItem := schemas.ResponsesMessage{
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("srvtoolu_1"), Name: schemas.Ptr("tool_search")},
	}
	tests := []struct {
		name       string
		item       *schemas.ResponsesMessage
		stopReason *string
		expected   string
	}{
		{"stop with streamed tool call is tool_use", &toolItem, schemas.Ptr("stop"), "tool_use"},
		{"no stop reason with streamed tool call is tool_use", &toolItem, nil, "tool_use"},
		{"tool_calls is tool_use", &toolItem, schemas.Ptr("tool_calls"), "tool_use"},
		{"length with streamed tool call stays max_tokens", &toolItem, schemas.Ptr("length"), "max_tokens"},
		{"content_filter with streamed tool call stays refusal", &toolItem, schemas.Ptr("content_filter"), "refusal"},
		{"guardrail_intervened with streamed tool call stays end_turn", &toolItem, schemas.Ptr("guardrail_intervened"), "end_turn"},
		{"stop with only a server tool search stays end_turn", &searchItem, schemas.Ptr("stop"), "end_turn"},
		{"stop without a tool call stays end_turn", nil, schemas.Ptr("stop"), "end_turn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.item != nil {
				_, err := toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
					Type:         schemas.ResponsesStreamResponseTypeOutputItemAdded,
					OutputIndex:  schemas.Ptr(0),
					ContentIndex: schemas.Ptr(0),
					Item:         tt.item,
				})
				require.NoError(t, err)
			}
			frames, err := toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeCompleted,
				Response: &schemas.BifrostResponsesResponse{StopReason: tt.stopReason},
			})
			require.NoError(t, err)
			require.NotEmpty(t, frames)
			assert.Equal(t, tt.expected, gjson.GetBytes(frames[0], "delta.stop_reason").String())
		})
	}
}

func invokeStopReasonToolCallItem() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:    schemas.Ptr("toolu_1"),
			Name:      schemas.Ptr("get_weather"),
			Arguments: schemas.Ptr(`{"city":"Paris"}`),
		},
	}
}

func BenchmarkToBedrockInvokeAnthropicResponse_StopReason(b *testing.B) {
	resp := &schemas.BifrostResponsesResponse{
		ID:                schemas.Ptr("msg_1"),
		StopReason:        schemas.Ptr("length"),
		IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		Output: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = toBedrockInvokeAnthropicResponse(resp, "claude-sonnet-4-6")
	}
}

// invokeSafeguardsBody is the request shape Claude Code sends in Bedrock mode
// (CLAUDE_CODE_USE_BEDROCK=1) to /bedrock/model/{id}/invoke[-with-response-stream].
const invokeSafeguardsBody = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":256,` +
	`"anthropic_beta":["dangerous-tool-use-2026-09-03"],` +
	`"safeguards":[{"type":"dangerous_tool_use","classifier_context":{}}],` +
	`"messages":[{"role":"user","content":"Say hi."}]}`

const invokeSafeguardResults = `[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"toolu_bdrk_01":{"type":"evaluated","outcome":"not_flagged"}}}}]`

// A top-level safeguards array on the invoke body survives the ingress and reaches
// the InvokeModel body for a model that supports it.
func TestInvokeIngress_SafeguardsReachInvokeModelBody(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var invokeReq BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(invokeSafeguardsBody), &invokeReq))
	invokeReq.ModelID = "global.anthropic.claude-sonnet-5-5"

	bifrostReq, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	bifrostReq.Provider = schemas.Bedrock

	require.NotNil(t, bifrostReq.Params)
	require.Contains(t, bifrostReq.Params.ExtraParams, "safeguards", "safeguards must survive the invoke ingress")
	require.True(t, responsesUsesAnthropicInvokePath(ctx, bifrostReq), "a supported safeguards request must use InvokeModel")

	provider := &BedrockProvider{}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, bifrostReq, provider.invokeBuildConfig(bifrostReq.Model, false, true, nil))
	require.Nil(t, bifrostErr)
	assert.JSONEq(t, `[{"type":"dangerous_tool_use","classifier_context":{}}]`, gjson.GetBytes(body, "safeguards").Raw, "body=%s", body)
}

// Non-streaming /invoke: Bedrock reports top-level safeguard_results, which the
// provider stores on BifrostResponsesResponse.SafeguardResults.
func TestToBedrockInvokeAnthropicResponse_CarriesSafeguardResults(t *testing.T) {
	model := "global.anthropic.claude-sonnet-5-5"
	resp := &schemas.BifrostResponsesResponse{
		Model:            model,
		SafeguardResults: json.RawMessage(invokeSafeguardResults),
	}

	out, err := ToBedrockInvokeMessagesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	body, err := sonic.Marshal(out)
	require.NoError(t, err)
	got := gjson.GetBytes(body, "safeguard_results")
	require.True(t, got.Exists(), "safeguard_results missing from /invoke response: %s", body)
	assert.JSONEq(t, invokeSafeguardResults, got.Raw)
}

// Streaming: verdicts nested in message_start.message must be re-emitted there.
func TestToAnthropicInvokeStreamBytes_MessageStartCarriesSafeguardResults(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCreated,
		Response: &schemas.BifrostResponsesResponse{
			ID:               schemas.Ptr("msg_bdrk_sg_start"),
			SafeguardResults: json.RawMessage(invokeSafeguardResults),
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 1)
	got := gjson.GetBytes(frames[0], "message.safeguard_results")
	require.True(t, got.Exists(), "message_start.message.safeguard_results missing: %s", frames[0])
	assert.JSONEq(t, invokeSafeguardResults, got.Raw)
}

// Streaming: Bedrock puts the final verdicts on message_delta.delta, the same
// slot the /anthropic egress restores them to.
func TestToAnthropicInvokeStreamBytes_MessageDeltaCarriesSafeguardResults(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			SafeguardResults: json.RawMessage(invokeSafeguardResults),
		},
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 2, "expected message_delta + message_stop")
	got := gjson.GetBytes(frames[0], "delta.safeguard_results")
	require.True(t, got.Exists(), "message_delta.delta.safeguard_results missing: %s", frames[0])
	assert.JSONEq(t, invokeSafeguardResults, got.Raw)
}

// Streaming: an intermediate safeguards_update event is forwarded as itself
// rather than swallowed by the default branch.
func TestToAnthropicInvokeStreamBytes_SafeguardsUpdateForwarded(t *testing.T) {
	resp := &schemas.BifrostResponsesStreamResponse{
		Type:             schemas.ResponsesStreamResponseTypeSafeguardsUpdate,
		SafeguardResults: json.RawMessage(invokeSafeguardResults),
	}

	frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp)
	require.NoError(t, err)
	require.Len(t, frames, 1, "safeguards_update must be emitted, not dropped")
	assert.Equal(t, "safeguards_update", gjson.GetBytes(frames[0], "type").String(), "frame=%s", frames[0])
	assert.JSONEq(t, invokeSafeguardResults, gjson.GetBytes(frames[0], "safeguard_results").Raw)
}

// A model outside the auto-mode set stays on Converse, which has no safeguards
// slot. The field must not reach the Converse body through passthrough extra
// params (Bedrock would 400), and the caller's map must keep it so a fallback to
// a supporting provider still sends it.
func TestInvokeIngress_UnsupportedModelDropsSafeguardsOnConverse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	var invokeReq BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(invokeSafeguardsBody), &invokeReq))
	invokeReq.ModelID = "global.anthropic.claude-haiku-4-5-20251001-v1:0"

	bifrostReq, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	bifrostReq.Provider = schemas.Bedrock
	require.Contains(t, bifrostReq.Params.ExtraParams, "safeguards")
	require.False(t, responsesUsesAnthropicInvokePath(ctx, bifrostReq), "haiku is outside the auto-mode set and stays on Converse")

	converseReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	assert.NotContains(t, converseReq.ExtraParams, "safeguards", "safeguards must not leak into the Converse body")
	assert.Contains(t, bifrostReq.Params.ExtraParams, "safeguards", "the caller's params must keep safeguards for fallbacks")
}

// The chat Converse builder drops safeguards the same way: a chat request for a model
// gated off InvokeModel must not send the field to Converse through passthrough extra
// params, and the caller's map keeps it for a fallback.
func TestChatConverse_UnsupportedModelDropsSafeguards(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	text := "Say hi."
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-haiku-4-5-20251001-v1:0",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: &text},
		}},
		Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{
			"safeguards":    json.RawMessage(`[{"type":"dangerous_tool_use","classifier_context":{}}]`),
			"cache_control": map[string]interface{}{"type": "ephemeral"},
		}},
	}
	require.False(t, chatUsesAnthropicInvokePath(ctx, req), "haiku is outside the auto-mode set and stays on Converse")

	converseReq, err := ToBedrockChatCompletionRequest(ctx, req)
	require.NoError(t, err)
	assert.NotContains(t, converseReq.ExtraParams, "safeguards", "safeguards must not leak into the chat Converse body")
	assert.NotContains(t, converseReq.ExtraParams, "cache_control")
	assert.Contains(t, req.Params.ExtraParams, "safeguards", "the caller's params must keep safeguards for fallbacks")
	assert.Contains(t, req.Params.ExtraParams, "cache_control", "the caller's params must keep cache_control for fallbacks")
}

// A JSON null safeguards is absent: it neither rides the ingress nor moves a request
// onto InvokeModel.
func TestInvokeIngress_NullSafeguardsIsAbsent(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var invokeReq BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"safeguards":null,"messages":[{"role":"user","content":"hi"}]}`), &invokeReq))
	invokeReq.ModelID = "global.anthropic.claude-sonnet-5-5"

	bifrostReq, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	bifrostReq.Provider = schemas.Bedrock
	if bifrostReq.Params != nil {
		assert.NotContains(t, bifrostReq.Params.ExtraParams, "safeguards")
	}
	assert.False(t, responsesUsesAnthropicInvokePath(ctx, bifrostReq), "a null safeguards must not route to InvokeModel")
	assert.False(t, extraParamsHasSafeguards(map[string]interface{}{"safeguards": json.RawMessage("null")}))
	assert.False(t, extraParamsHasSafeguards(map[string]interface{}{"safeguards": []byte(" null ")}))
}

func invokeDocumentConverseBody(t *testing.T, body string) []byte {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))
	req.ModelID = "us.anthropic.claude-sonnet-5-5"
	bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	converseReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	out, err := sonic.Marshal(converseReq)
	require.NoError(t, err)
	return out
}

const (
	invokeDocTextBlock   = `{"type":"document","title":"Notes","source":{"type":"text","media_type":"text/plain","data":"The secret word is PINEAPPLE."}}`
	invokeDocPDFBlock    = `{"type":"document","title":"Report","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`
	invokeDocQuestionTxt = `{"type":"text","text":"What is the secret word?"}`
)

func TestInvokeRequest_DocumentBlockReachesConverse(t *testing.T) {
	t.Run("text source is forwarded as txt bytes", func(t *testing.T) {
		out := invokeDocumentConverseBody(t, `{"messages":[{"role":"user","content":[`+invokeDocQuestionTxt+`,`+invokeDocTextBlock+`]}]}`)
		doc := gjson.GetBytes(out, "messages.0.content.1.document")
		require.True(t, doc.Exists(), "document dropped on the invoke ingress: %s", out)
		assert.Equal(t, "txt", doc.Get("format").String())
		assert.Equal(t, "Notes", doc.Get("name").String())
		decoded, err := base64.StdEncoding.DecodeString(doc.Get("source.bytes").String())
		require.NoError(t, err)
		assert.Equal(t, "The secret word is PINEAPPLE.", string(decoded))
	})

	t.Run("base64 pdf source is forwarded untouched", func(t *testing.T) {
		out := invokeDocumentConverseBody(t, `{"messages":[{"role":"user","content":[`+invokeDocQuestionTxt+`,`+invokeDocPDFBlock+`]}]}`)
		doc := gjson.GetBytes(out, "messages.0.content.1.document")
		require.True(t, doc.Exists(), "document dropped on the invoke ingress: %s", out)
		assert.Equal(t, "pdf", doc.Get("format").String())
		assert.Equal(t, "Report", doc.Get("name").String())
		assert.Equal(t, "JVBERi0xLjQK", doc.Get("source.bytes").String())
	})

	t.Run("untitled documents get distinct names", func(t *testing.T) {
		untitled := `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"a"}}`
		out := invokeDocumentConverseBody(t, `{"messages":[{"role":"user","content":[`+untitled+`,`+untitled+`]}]}`)
		names := gjson.GetBytes(out, "messages.0.content.#.document.name").Array()
		require.Len(t, names, 2, "body=%s", out)
		assert.NotEmpty(t, names[0].String())
		assert.NotEqual(t, names[0].String(), names[1].String(), "Converse rejects duplicate document names: %s", out)
	})

	t.Run("cache_control becomes a cache point after the document", func(t *testing.T) {
		cached := `{"type":"document","title":"Notes","cache_control":{"type":"ephemeral"},"source":{"type":"text","media_type":"text/plain","data":"x"}}`
		out := invokeDocumentConverseBody(t, `{"messages":[{"role":"user","content":[`+cached+`]}]}`)
		// Converse needs text beside a document, so a placeholder text block may precede it.
		content := gjson.GetBytes(out, "messages.0.content").Array()
		require.GreaterOrEqual(t, len(content), 2, "body=%s", out)
		assert.True(t, content[len(content)-2].Get("document").Exists(), "body=%s", out)
		assert.True(t, content[len(content)-1].Get("cachePoint").Exists(), "body=%s", out)
	})

	t.Run("document nested in tool_result survives", func(t *testing.T) {
		out := invokeDocumentConverseBody(t, `{"messages":[`+
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read","input":{}}]},`+
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"ok"},`+invokeDocTextBlock+`]}]}]}`)
		content := gjson.GetBytes(out, "messages.1.content.0.toolResult.content")
		require.Len(t, content.Array(), 2, "tool result flattened to text: %s", out)
		assert.Equal(t, "ok", content.Get("0.text").String())
		assert.Equal(t, "txt", content.Get("1.document.format").String())
		assert.Equal(t, "Notes", content.Get("1.document.name").String())
	})
}

func TestInvokeRequest_UnsupportedOrMalformedDocumentIsRejected(t *testing.T) {
	cases := map[string]struct {
		block   string
		message string
	}{
		"url without url":         {`{"type":"document","source":{"type":"url"}}`, "requires source.url"},
		"url with ftp scheme":     {`{"type":"document","source":{"type":"url","url":"ftp://example.com/a.pdf"}}`, `unsupported document url scheme "ftp"`},
		"url with file scheme":    {`{"type":"document","source":{"type":"url","url":"file:///etc/passwd"}}`, `unsupported document url scheme "file"`},
		"url without host":        {`{"type":"document","source":{"type":"url","url":"https:///report.pdf"}}`, "document url has no host"},
		"url with s3 scheme":      {`{"type":"document","source":{"type":"url","url":"s3://bucket/key.pdf"}}`, `unsupported document url scheme "s3"`},
		"url without scheme":      {`{"type":"document","source":{"type":"url","url":"example.com/a.pdf"}}`, `unsupported document url scheme ""`},
		"content source":          {`{"type":"document","source":{"type":"content","content":[{"type":"text","text":"x"}]}}`, `unsupported document source type "content"`},
		"file source":             {`{"type":"document","source":{"type":"file","file_id":"file_1"}}`, `unsupported document source type "file"`},
		"missing source":          {`{"type":"document"}`, `unsupported document source type ""`},
		"base64 without data":     {`{"type":"document","source":{"type":"base64","media_type":"application/pdf"}}`, "requires source.data"},
		"base64 unknown type":     {`{"type":"document","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}`, "unsupported document media_type"},
		"base64 without type":     {`{"type":"document","source":{"type":"base64","data":"AAAA"}}`, "unsupported document media_type"},
		"text without data":       {`{"type":"document","source":{"type":"text","media_type":"text/plain"}}`, "requires source.data"},
		"nested in tool_result":   {`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","source":{"type":"file","file_id":"file_1"}}]}`, `unsupported document source type "file"`},
		"tool_result bad content": {`{"type":"tool_result","tool_use_id":"t1","content":123}`, "invalid message content"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var req BedrockInvokeRequest
			err := sonic.Unmarshal([]byte(`{"messages":[{"role":"user","content":[`+invokeDocQuestionTxt+`,`+tc.block+`]}]}`), &req)
			require.Error(t, err, "a block that cannot be forwarded must fail the request, not be dropped: %+v", req.Messages)
			assert.Contains(t, err.Error(), tc.message)
		})
	}
}

func TestInvokeRequest_StringContentMessageStillDecodesBesideBlocks(t *testing.T) {
	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"messages":[`+
		`{"role":"user","content":"plain string"},`+
		`{"role":"user","content":[`+invokeDocQuestionTxt+`,`+invokeDocTextBlock+`]}]}`), &req))
	require.Len(t, req.Messages, 2)
	require.Len(t, req.Messages[0].Content, 1)
	assert.Equal(t, "plain string", *req.Messages[0].Content[0].Text)
	require.Len(t, req.Messages[1].Content, 2)
	assert.NotNil(t, req.Messages[1].Content[1].Document)
}

func TestToBifrostResponsesRequest_ToolResultKeepsDocumentAndJSON(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var req BedrockConverseRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"modelId":"us.anthropic.claude-sonnet-5-5","messages":[`+
		`{"role":"assistant","content":[{"toolUse":{"toolUseId":"toolu_01","name":"read","input":{}}}]},`+
		`{"role":"user","content":[{"toolResult":{"toolUseId":"toolu_01","content":[`+
		`{"json":{"rows":2}},{"document":{"format":"txt","name":"Notes","source":{"bytes":"UElORUFQUExF"}}}]}}]}]}`), &req))
	bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	out := toolReferenceFunctionCallOutput(t, bifrostReq)
	require.Len(t, out.ResponsesFunctionToolCallOutputBlocks, 2, "got %+v", out)
	jsonBlock, fileBlock := out.ResponsesFunctionToolCallOutputBlocks[0], out.ResponsesFunctionToolCallOutputBlocks[1]
	require.NotNil(t, jsonBlock.Text)
	assert.JSONEq(t, `{"rows":2}`, *jsonBlock.Text)
	assert.Equal(t, schemas.ResponsesInputMessageContentBlockTypeFile, fileBlock.Type)
	require.NotNil(t, fileBlock.ResponsesInputMessageContentBlockFile)
	assert.Equal(t, "Notes", *fileBlock.ResponsesInputMessageContentBlockFile.Filename)
}

// A Converse tool_result holding a document beside a searchResult must keep the envelope, the
// only form that carries the searchResult; building output blocks for the document drops it.
func TestToBifrostResponsesRequest_ToolResultKeepsDocumentAndSearchResult(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var req BedrockConverseRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"modelId":"us.anthropic.claude-sonnet-5-5","messages":[`+
		`{"role":"user","content":[{"text":"Search."}]},`+
		`{"role":"assistant","content":[{"toolUse":{"toolUseId":"toolu_01","name":"search","input":{}}}]},`+
		`{"role":"user","content":[{"toolResult":{"toolUseId":"toolu_01","content":[`+
		`{"document":{"format":"txt","name":"Notes","source":{"bytes":"UElORUFQUExF"}}},`+
		`{"searchResult":{"source":"https://example.com/kb","title":"KB","content":[{"text":"ORCHID-7731"}]}}]}}]}]}`), &req))
	bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	converseReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	raw, err := sonic.Marshal(converseReq)
	require.NoError(t, err)
	content := gjson.GetBytes(raw, `messages.#(content.0.toolResult).content.0.toolResult.content`)
	require.True(t, content.Exists(), "tool_result missing from the Converse egress: %s", raw)
	assert.Equal(t, "Notes", content.Get("0.document.name").String(), "document dropped: %s", content.Raw)
	assert.Equal(t, "ORCHID-7731", content.Get("1.searchResult.content.0.text").String(), "searchResult dropped: %s", content.Raw)
}

const invokeDocPresignedURL = "https://bucket.example.com/reports/q3.docx?X-Amz-Signature=SUPERSECRET"

func TestInvokeRequest_DocumentURLSourceIsCarriedForTheEgressFetch(t *testing.T) {
	decode := func(t *testing.T, sourceURL string) *BedrockDocumentSource {
		t.Helper()
		var req BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"document","title":"Q3","source":{"type":"url","url":"`+sourceURL+`"}}]}]}`), &req))
		require.Len(t, req.Messages, 1)
		require.Len(t, req.Messages[0].Content, 1)
		doc := req.Messages[0].Content[0].Document
		require.NotNil(t, doc, "url document dropped on the invoke ingress")
		require.NotNil(t, doc.Source)
		return doc
	}

	t.Run("http url is kept unfetched with the extension as format hint", func(t *testing.T) {
		doc := decode(t, "https://example.com/files/report.pdf")
		require.NotNil(t, doc.Source.URL)
		assert.Equal(t, "https://example.com/files/report.pdf", *doc.Source.URL)
		assert.Nil(t, doc.Source.Bytes, "the decoder must not fetch")
		assert.Equal(t, "pdf", doc.Format)
		assert.Equal(t, "Q3", doc.Name)
	})

	t.Run("extension is read before the query string", func(t *testing.T) {
		doc := decode(t, invokeDocPresignedURL)
		assert.Equal(t, "docx", doc.Format)
		assert.Equal(t, invokeDocPresignedURL, *doc.Source.URL)
	})

	t.Run("no extension leaves the format to the fetched content type", func(t *testing.T) {
		assert.Empty(t, decode(t, "https://example.com/download?id=7").Format)
	})

	t.Run("the url is never serialized as a Converse field", func(t *testing.T) {
		out, err := sonic.Marshal(decode(t, "https://example.com/files/report.pdf"))
		require.NoError(t, err)
		assert.NotContains(t, string(out), "example.com")
	})

	t.Run("rejection never echoes the url", func(t *testing.T) {
		var req BedrockInvokeRequest
		err := sonic.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"ftp://host/a.pdf?X-Amz-Signature=SUPERSECRET"}}]}]}`), &req)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "SUPERSECRET")
	})
}

func TestInvokeRequest_DocumentURLReachesTheNeutralRequest(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	convert := func(t *testing.T, body string) *schemas.BifrostResponsesRequest {
		t.Helper()
		var req BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(body), &req))
		req.ModelID = "us.anthropic.claude-sonnet-5-5"
		bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		return bifrostReq
	}
	urlBlock := `{"type":"document","title":"Q3","source":{"type":"url","url":"https://example.com/files/report.pdf"}}`

	t.Run("top level", func(t *testing.T) {
		bifrostReq := convert(t, `{"messages":[{"role":"user","content":[`+urlBlock+`]}]}`)
		var found *schemas.ResponsesInputMessageContentBlockFile
		for _, m := range bifrostReq.Input {
			if m.Content == nil {
				continue
			}
			for _, b := range m.Content.ContentBlocks {
				if b.ResponsesInputMessageContentBlockFile != nil {
					found = b.ResponsesInputMessageContentBlockFile
				}
			}
		}
		require.NotNil(t, found, "url document dropped before the Converse egress: %+v", bifrostReq.Input)
		require.NotNil(t, found.FileURL)
		assert.Equal(t, "https://example.com/files/report.pdf", *found.FileURL)
		assert.Nil(t, found.FileData)
	})

	t.Run("nested in tool_result", func(t *testing.T) {
		bifrostReq := convert(t, `{"messages":[`+
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read","input":{}}]},`+
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":[`+urlBlock+`]}]}]}`)
		out := toolReferenceFunctionCallOutput(t, bifrostReq)
		require.Len(t, out.ResponsesFunctionToolCallOutputBlocks, 1, "got %+v", out)
		file := out.ResponsesFunctionToolCallOutputBlocks[0].ResponsesInputMessageContentBlockFile
		require.NotNil(t, file)
		require.NotNil(t, file.FileURL)
		assert.Equal(t, "https://example.com/files/report.pdf", *file.FileURL)
	})
}

// A unit test cannot fetch a real URL: FetchAndEncodeURL dials through an SSRF-safe dialer
// that rejects loopback unconditionally and has no test seam (the constraint documented in
// openai/chatfileurl_test.go). That refusal is the deterministic, network-free proof that
// the egress reaches the shared fetcher instead of dropping the document, and that the
// fetcher's error redaction holds on this ingress.
func TestInvokeRequest_DocumentURLIsFetchedByTheEgress(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var req BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"http://127.0.0.1/report.pdf?X-Amz-Signature=SUPERSECRET"}}]}]}`), &req))
	req.ModelID = "us.anthropic.claude-sonnet-5-5"
	bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)

	_, err = ToBedrockResponsesRequest(ctx, bifrostReq)
	require.Error(t, err, "a url document that cannot be fetched must fail the request, not be dropped")
	assert.Contains(t, err.Error(), "blocked connection to non-public address 127.0.0.1", "the request must fail at the fetcher, not elsewhere")
	assert.NotContains(t, err.Error(), "SUPERSECRET", "the pre-signed query is a credential and must not reach the client")
}

// Thinking or a deferred tool on the InvokeModel ingress selects the native InvokeModel builder
// instead of Converse. A url document nested in a tool_result must be fetched there as well,
// because AWS-hosted Claude rejects a url source. The loopback refusal of the SSRF-safe fetcher
// is the network-free proof that the fetch was attempted (see the test above). The deferred-tool
// case is the request shape of the matching provider-harness case.
func TestInvokeRequest_NestedDocumentURLIsFetchedByTheNativeInvokeBuilder(t *testing.T) {
	const toolResult = `{"role":"user","content":"Read the report."},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read_notes","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":[` +
		`{"type":"document","source":{"type":"url","url":"http://127.0.0.1/report.pdf?X-Amz-Signature=SUPERSECRET"}}]}]}`
	cases := map[string]string{
		"thinking": `{"max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[` + toolResult + `]}`,
		"deferred tool": `{"max_tokens":64,"anthropic_beta":["tool-search-tool-2025-10-19"],"tools":[` +
			`{"name":"tool_search","description":"Load deferred tool definitions by name.","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},` +
			`{"name":"read_notes","description":"Read the attached document.","input_schema":{"type":"object","properties":{}}},` +
			`{"name":"fetch_weather_report","description":"Get weather.","defer_loading":true,"input_schema":{"type":"object","properties":{"zq_city_code_v7":{"type":"string"}},"required":["zq_city_code_v7"]}}` +
			`],"messages":[` + toolResult + `]}`,
	}
	for name, invokeBody := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(BedrockContextKeyAnthropicInvokeIngress, true)
			var req BedrockInvokeRequest
			require.NoError(t, sonic.Unmarshal([]byte(invokeBody), &req))
			req.ModelID = "us.anthropic.claude-sonnet-5-5"
			bifrostReq, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)
			bifrostReq.Model = req.ModelID
			require.True(t, responsesUsesAnthropicInvokePath(ctx, bifrostReq), "the request must select the native builder")

			provider := &BedrockProvider{}
			body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, bifrostReq, provider.invokeBuildConfig(bifrostReq.Model, false, true, nil))
			require.NotNil(t, bifrostErr, "the nested url document reached Bedrock unfetched: %s", body)
			require.NotNil(t, bifrostErr.Error.Error, "the builder error carries no cause")
			cause := bifrostErr.Error.Error.Error()
			assert.Contains(t, cause, "failed to inline URL content source", "the request must fail at url inlining, not elsewhere")
			assert.Contains(t, cause, "blocked connection to non-public address 127.0.0.1", "the request must fail at the fetcher, not elsewhere")
			assert.NotContains(t, bifrostErr.Error.Message, "SUPERSECRET", "the pre-signed query is a credential and must not reach the client")
			assert.NotContains(t, cause, "SUPERSECRET", "the pre-signed query is a credential and must not reach the client")
		})
	}
}

// BenchmarkInvokeIngressDocuments measures the InvokeModel ingress (decode, Converse
// shape, neutral Responses request) for requests with and without document blocks.
func BenchmarkInvokeIngressDocuments(b *testing.B) {
	bodies := []struct{ name, body string }{
		{"text only", `{"max_tokens":256,"messages":[{"role":"user","content":[{"type":"text","text":"What is the secret word?"}]}]}`},
		{"tool_result text only", `{"max_tokens":256,"messages":[` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read","input":{}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"ok"}]}]}]}`},
		{"document", `{"max_tokens":256,"messages":[{"role":"user","content":[{"type":"text","text":"What is the secret word?"},` +
			`{"type":"document","title":"Notes","source":{"type":"text","media_type":"text/plain","data":"The secret word is PINEAPPLE."}}]}]}`},
		{"tool_result with document", `{"max_tokens":256,"messages":[` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read","input":{}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"ok"},` +
			`{"type":"document","title":"Notes","source":{"type":"text","media_type":"text/plain","data":"The secret word is PINEAPPLE."}}]}]}]}`},
	}
	for _, bc := range bodies {
		body := []byte(bc.body)
		b.Run(bc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				var req BedrockInvokeRequest
				if err := sonic.Unmarshal(body, &req); err != nil {
					b.Fatal(err)
				}
				req.ModelID = "us.anthropic.claude-sonnet-5-5"
				if _, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestInvokeDocumentCitations checks the optional flag on both outbound wire shapes.
func TestInvokeDocumentCitations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		citations string
		want      string
	}{
		{name: "enabled", citations: `,"citations":{"enabled":true}`, want: "true"},
		{name: "disabled", citations: `,"citations":{"enabled":false}`, want: "false"},
		{name: "omitted"},
		{name: "null", citations: `,"citations":null`},
		{name: "empty object", citations: `,"citations":{}`},
		{name: "null enabled", citations: `,"citations":{"enabled":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"summarize"},{"type":"document","source":{"type":"text","media_type":"text/plain","data":"The report."}` + tc.citations + `}]}]}`
			var req BedrockInvokeRequest
			require.NoError(t, sonic.Unmarshal([]byte(body), &req))
			req.ModelID = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			input, err := req.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)

			converse, err := ToBedrockResponsesRequest(ctx, input)
			require.NoError(t, err)
			converseWire, err := providerUtils.MarshalSorted(converse)
			require.NoError(t, err)
			var converseDoc gjson.Result
			for _, msg := range gjson.GetBytes(converseWire, "messages").Array() {
				for _, block := range msg.Get("content").Array() {
					if doc := block.Get("document"); doc.Exists() {
						converseDoc = doc
					}
				}
			}
			require.True(t, converseDoc.Exists(), "Converse output: %s", converseWire)
			assert.Equal(t, "VGhlIHJlcG9ydC4=", converseDoc.Get("source.bytes").String())
			assert.Equal(t, tc.want, converseDoc.Get("citations.enabled").Raw, "Converse citations.enabled")

			invoke, err := anthropic.ToAnthropicResponsesRequest(ctx, input)
			require.NoError(t, err)
			invokeWire, err := providerUtils.MarshalSorted(invoke)
			require.NoError(t, err)
			var invokeDoc gjson.Result
			for _, msg := range gjson.GetBytes(invokeWire, "messages").Array() {
				if doc := msg.Get(`content.#(type=="document")`); doc.Exists() {
					invokeDoc = doc
				}
			}
			require.True(t, invokeDoc.Exists(), "InvokeModel output: %s", invokeWire)
			assert.Equal(t, "The report.", invokeDoc.Get("source.data").String())
			assert.Equal(t, tc.want, invokeDoc.Get("citations.enabled").Raw, "InvokeModel citations.enabled")
		})
	}
}

// Claude Code in Bedrock mode sends its auto-mode classifier request to
// /bedrock/model/{id}/invoke[-with-response-stream] as a top-level "safeguards"
// field. Anthropic only runs the free server-side check when the field, the
// dangerous-tool-use beta, safeguard_results and the tool_use ids all pass
// unchanged; otherwise Claude Code falls back to paid local classifier calls.
const (
	claudeCodeSafeguards           = `[{"type":"dangerous_tool_use","classifier_context":{"v":1,"permission_mode":"auto"}}]`
	claudeCodeSafeguardsInvokeBody = `{"anthropic_version":"bedrock-2023-05-31","anthropic_beta":["dangerous-tool-use-2026-09-03"],"max_tokens":1024,` +
		`"tools":[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],` +
		`"messages":[{"role":"user","content":"Use the Bash tool to run: ls -la"}],` +
		`"safeguards":` + claudeCodeSafeguards + `}`
	testSafeguardResults = `[{"type":"dangerous_tool_use","tool_use_id":"toolu_bdrk_01","decision":"allow"}]`
	testRefusalDetails   = `{"type":"refusal","category":"cyber","explanation":"Requested a destructive command."}`
)

// invokeIngressRequest converts a /bedrock/model/{id}/invoke body the way the
// integration route does.
func invokeIngressRequest(t *testing.T, modelID, body string) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest) {
	t.Helper()
	var inv BedrockInvokeRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &inv))
	inv.ModelID = "bedrock/" + modelID
	ctx := testBedrockCtx()
	req, err := inv.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	ctx.SetValue(BedrockContextKeyAnthropicInvokeIngress, true)
	return ctx, req
}

type invokeCall struct {
	path string
	body []byte
}

// newCapturingInvokeServer answers every InvokeModel call with respond and hands
// back the request Bedrock would have received.
func newCapturingInvokeServer(t *testing.T, respond func(w http.ResponseWriter)) (*BedrockProvider, <-chan invokeCall) {
	t.Helper()
	calls := make(chan invokeCall, 1)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls <- invokeCall{path: r.URL.Path, body: body}
		respond(w)
	}))
	t.Cleanup(ts.Close)
	provider := newTestProviderWithServer(t, ts)
	addr := strings.TrimPrefix(ts.URL, "https://")
	newClient := func() *fasthttp.Client {
		return &fasthttp.Client{
			Dial:                   func(string) (net.Conn, error) { return net.Dial("tcp", addr) },
			TLSConfig:              &tls.Config{InsecureSkipVerify: true},
			DisablePathNormalizing: true,
			ReadTimeout:            5 * time.Second,
			WriteTimeout:           5 * time.Second,
		}
	}
	provider.mantleClient = newClient()
	provider.mantleStreamingClient = newClient()
	return provider, calls
}

// assertSafeguardsSentUnchanged checks the InvokeModel body carries the caller's
// safeguards byte for byte, with the beta that makes Bedrock accept it.
func assertSafeguardsSentUnchanged(t *testing.T, call invokeCall, pathSuffix string) {
	t.Helper()
	assert.True(t, strings.HasSuffix(call.path, pathSuffix), "expected InvokeModel %s, got %s", pathSuffix, call.path)
	assert.Equal(t, claudeCodeSafeguards, gjson.GetBytes(call.body, "safeguards").Raw, "body=%s", call.body)
	var betas []string
	for _, beta := range gjson.GetBytes(call.body, "anthropic_beta").Array() {
		betas = append(betas, beta.String())
	}
	assert.Contains(t, betas, "dangerous-tool-use-2026-09-03", "body=%s", call.body)
}

func TestInvokeIngressSafeguards_RoutesToInvokeModel(t *testing.T) {
	t.Run("auto-mode model leaves Converse", func(t *testing.T) {
		ctx, req := invokeIngressRequest(t, "global.anthropic.claude-sonnet-5-5", claudeCodeSafeguardsInvokeBody)
		assert.Equal(t, json.RawMessage(claudeCodeSafeguards), req.Params.ExtraParams["safeguards"])
		assert.True(t, responsesUsesAnthropicInvokePath(ctx, req), "safeguards is InvokeModel-only on Bedrock")
	})
	t.Run("model outside the auto-mode set stays on Converse without the field", func(t *testing.T) {
		ctx, req := invokeIngressRequest(t, "global.anthropic.claude-haiku-4-5-20251001-v1:0", claudeCodeSafeguardsInvokeBody)
		require.False(t, responsesUsesAnthropicInvokePath(ctx, req))
		converseReq, err := ToBedrockResponsesRequest(ctx, req)
		require.NoError(t, err)
		body, err := providerUtils.MarshalProviderRequest(converseReq)
		require.NoError(t, err)
		assert.False(t, gjson.GetBytes(body, "safeguards").Exists(), "Converse refuses the field: %s", body)
	})
}

func TestInvokeIngressSafeguards_UnaryRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		upstream string
		check    func(t *testing.T, client gjson.Result)
	}{
		{
			name: "tool call keeps safeguard_results and the tool_use id",
			upstream: `{"id":"msg_bdrk_01","type":"message","role":"assistant","model":"claude-sonnet-5-5",` +
				`"content":[{"type":"tool_use","id":"toolu_bdrk_01","name":"Bash","input":{"command":"ls -la"}}],` +
				`"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":8},"safeguard_results":` + testSafeguardResults + `}`,
			check: func(t *testing.T, client gjson.Result) {
				assert.Equal(t, testSafeguardResults, client.Get("safeguard_results").Raw, "client=%s", client.Raw)
				assert.Equal(t, "toolu_bdrk_01", client.Get("content.0.id").String(), "client=%s", client.Raw)
				assert.Equal(t, "tool_use", client.Get("stop_reason").String(), "client=%s", client.Raw)
				assert.False(t, client.Get("stop_details").Exists(), "client=%s", client.Raw)
			},
		},
		{
			name: "refusal keeps stop_reason and stop_details",
			upstream: `{"id":"msg_bdrk_02","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],` +
				`"stop_reason":"refusal","stop_sequence":null,"stop_details":` + testRefusalDetails + `,"usage":{"input_tokens":12,"output_tokens":0}}`,
			check: func(t *testing.T, client gjson.Result) {
				assert.Equal(t, "refusal", client.Get("stop_reason").String(), "client=%s", client.Raw)
				assert.JSONEq(t, testRefusalDetails, client.Get("stop_details").Raw, "client=%s", client.Raw)
				assert.False(t, client.Get("safeguard_results").Exists(), "client=%s", client.Raw)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, calls := newCapturingInvokeServer(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tt.upstream))
			})
			ctx, req := invokeIngressRequest(t, "global.anthropic.claude-sonnet-5-5", claudeCodeSafeguardsInvokeBody)
			resp, bifrostErr := provider.Responses(ctx, testBedrockKey(), req)
			require.Nil(t, bifrostErr)
			assertSafeguardsSentUnchanged(t, <-calls, "/invoke")

			out, err := ToBedrockInvokeMessagesResponse(ctx, resp)
			require.NoError(t, err)
			data, err := providerUtils.MarshalSorted(out)
			require.NoError(t, err)
			tt.check(t, gjson.ParseBytes(data))
		})
	}
}

func TestInvokeIngressSafeguards_StreamRoundTrip(t *testing.T) {
	messageStart := `{"type":"message_start","message":{"id":"msg_bdrk_03","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}`
	tests := []struct {
		name   string
		events []string
		check  func(t *testing.T, events map[string]gjson.Result)
	}{
		{
			name: "tool call keeps safeguard_results and the tool_use id",
			events: []string{
				messageStart,
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_bdrk_03","name":"Bash","input":{}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls -la\"}"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"safeguards_update","safeguard_results":` + testSafeguardResults + `}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null,"safeguard_results":` + testSafeguardResults + `},"usage":{"output_tokens":8}}`,
				`{"type":"message_stop"}`,
			},
			check: func(t *testing.T, events map[string]gjson.Result) {
				assert.Equal(t, "toolu_bdrk_03", events["content_block_start"].Get("content_block.id").String())
				assert.Equal(t, testSafeguardResults, events["safeguards_update"].Get("safeguard_results").Raw, "safeguards_update must reach the client")
				delta := events["message_delta"]
				assert.Equal(t, "tool_use", delta.Get("delta.stop_reason").String(), "message_delta=%s", delta.Raw)
				assert.Equal(t, testSafeguardResults, delta.Get("delta.safeguard_results").Raw, "message_delta=%s", delta.Raw)
			},
		},
		{
			name: "refusal keeps stop_details on message_delta",
			events: []string{
				messageStart,
				`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null,"stop_details":` + testRefusalDetails + `},"usage":{"output_tokens":0}}`,
				`{"type":"message_stop"}`,
			},
			check: func(t *testing.T, events map[string]gjson.Result) {
				delta := events["message_delta"]
				assert.Equal(t, "refusal", delta.Get("delta.stop_reason").String(), "message_delta=%s", delta.Raw)
				assert.JSONEq(t, testRefusalDetails, delta.Get("delta.stop_details").Raw, "message_delta=%s", delta.Raw)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, calls := newCapturingInvokeServer(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
				w.WriteHeader(http.StatusOK)
				for _, event := range tt.events {
					writeInvokeChunk(t, w, event)
				}
			})
			ctx, req := invokeIngressRequest(t, "global.anthropic.claude-sonnet-5-5", claudeCodeSafeguardsInvokeBody)
			stream, bifrostErr := provider.ResponsesStream(ctx, noopPostHookRunner, nil, testBedrockKey(), req)
			require.Nil(t, bifrostErr)

			egressCtx := testBedrockCtx()
			events := map[string]gjson.Result{}
			for chunk := range stream {
				require.Nil(t, chunk.BifrostError)
				if chunk.BifrostResponsesStreamResponse == nil {
					continue
				}
				_, out, err := ToBedrockInvokeMessagesStreamResponse(egressCtx, chunk.BifrostResponsesStreamResponse)
				require.NoError(t, err)
				if event, ok := out.(*BedrockStreamEvent); ok && event != nil {
					for _, raw := range event.InvokeModelRawChunks {
						parsed := gjson.ParseBytes(raw)
						events[parsed.Get("type").String()] = parsed
					}
				}
			}
			assertSafeguardsSentUnchanged(t, <-calls, "/invoke-with-response-stream")
			tt.check(t, events)
		})
	}
}

// BenchmarkToBedrockInvokeAnthropicResponse measures the /invoke response builder on a
// tool-call turn, which runs once per non-streamed request.
func BenchmarkToBedrockInvokeAnthropicResponse(b *testing.B) {
	model := "global.anthropic.claude-sonnet-5-5"
	resp := &schemas.BifrostResponsesResponse{
		Model: model,
		Output: []schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("toolu_bdrk_01"), Name: schemas.Ptr("Bash"), Arguments: schemas.Ptr(`{"command":"ls -la"}`),
			},
		}},
		Usage: &schemas.ResponsesResponseUsage{InputTokens: 12, OutputTokens: 8, TotalTokens: 20},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = toBedrockInvokeAnthropicResponse(resp, model)
	}
}

// The invoke route answers in Anthropic shape, so a matched stop sequence must come back as
// stop_reason "stop_sequence" with the string, not end_turn with a null sequence.
func TestInvokeEgressCarriesStopSequence(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		resp := &schemas.BifrostResponsesResponse{
			Model:        "anthropic.claude-haiku-4-5",
			StopReason:   schemas.Ptr("stop"),
			StopSequence: schemas.Ptr("5"),
			Output: []schemas.ResponsesMessage{{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("1 2 3 4 ")},
				}},
			}},
		}
		result := toBedrockInvokeAnthropicResponse(resp, resp.Model)
		assert.Equal(t, "stop_sequence", result.StopReason)
		require.NotNil(t, result.StopSequence)
		assert.Equal(t, "5", *result.StopSequence)
	})

	t.Run("stream", func(t *testing.T) {
		idx := 0
		events := []*BedrockStreamEvent{
			{Role: schemas.Ptr("assistant")},
			{ContentBlockIndex: &idx, Delta: &BedrockContentBlockDelta{Text: schemas.Ptr("1 2 3 4 ")}},
			{ContentBlockIndex: &idx, ContentBlockStop: true},
			{StopReason: schemas.Ptr("stop_sequence"), AdditionalModelResponseFields: json.RawMessage(`{"stop_sequence":"5"}`)},
		}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		state := NewBedrockResponsesStreamState()
		var stream []*schemas.BifrostResponsesStreamResponse
		for i, event := range events {
			out, bifrostErr, _ := event.ToBifrostResponsesStream(i, state)
			require.Nil(t, bifrostErr)
			stream = append(stream, out...)
		}
		stream = append(stream, FinalizeBedrockStream(state, len(events),
			&schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}, nil)...)

		var delta []byte
		for _, resp := range stream {
			_, out, err := ToBedrockInvokeMessagesStreamResponse(ctx, resp)
			require.NoError(t, err)
			if event, ok := out.(*BedrockStreamEvent); ok && event != nil {
				for _, raw := range event.InvokeModelRawChunks {
					if gjson.GetBytes(raw, "type").String() == "message_delta" {
						delta = raw
					}
				}
			}
		}
		require.NotNil(t, delta, "expected a message_delta")
		assert.Equal(t, "stop_sequence", gjson.GetBytes(delta, "delta.stop_reason").String(), string(delta))
		assert.Equal(t, "5", gjson.GetBytes(delta, "delta.stop_sequence").String(), string(delta))
	})
}

// The /bedrock/model/{id}/invoke routes are how Claude Code talks to Bedrock. A
// redacted_thinking block used to be lost both ways there: the response (and the
// stream) left it out, and one a client sent back was decoded into nothing, so the
// model silently lost that reasoning. Each step below is checked byte for byte
// against the data InvokeModel itself returned.
func TestInvokeRouteRedactedThinking(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	provider := &BedrockProvider{}

	t.Run("decoder keeps the block as Converse redactedContent", func(t *testing.T) {
		var block BedrockContentBlock
		require.NoError(t, sonic.Unmarshal([]byte(`{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"}`), &block))
		require.NotNil(t, block.ReasoningContent)
		require.Equal(t, claudeRedactedBlob1, *block.ReasoningContent.RedactedContent)

		var empty BedrockContentBlock
		require.NoError(t, sonic.Unmarshal([]byte(`{"type":"redacted_thinking","data":""}`), &empty))
		require.Nil(t, empty.ReasoningContent)

		// Labelled data (a client that echoed a Responses token into a block) is read as the
		// redacted data it carries.
		var labelled BedrockContentBlock
		require.NoError(t, sonic.Unmarshal([]byte(`{"type":"redacted_thinking","data":"`+claudeRedactedLabel(claudeRedactedData1)+`"}`), &labelled))
		require.Equal(t, claudeRedactedBlob1, *labelled.ReasoningContent.RedactedContent)
	})

	t.Run("a block the client sends back reaches InvokeModel unchanged", func(t *testing.T) {
		body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":2048,"thinking":{"type":"adaptive"},"messages":[` +
			`{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":[{"type":"redacted_thinking","data":"` + claudeRedactedData1 + `"},` +
			`{"type":"thinking","thinking":"","signature":"` + claudeThinkingSig + `"},` +
			`{"type":"redacted_thinking","data":"` + claudeRedactedData2 + `"},{"type":"text","text":"Hi"}]},` +
			`{"role":"user","content":"again"}]}`
		var invokeReq BedrockInvokeRequest
		require.NoError(t, sonic.Unmarshal([]byte(body), &invokeReq))
		invokeReq.ModelID = claudeConverseModel
		breq, err := invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
		require.NoError(t, err)
		out, bErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, breq, provider.invokeBuildConfig(claudeConverseModel, false, true, nil))
		require.Nil(t, bErr)
		assistant := gjson.GetBytes(out, "messages.1.content")
		require.Equal(t, `[{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"},`+
			`{"type":"thinking","thinking":"","signature":"`+claudeThinkingSig+`"},`+
			`{"type":"redacted_thinking","data":"`+claudeRedactedData2+`"},`+
			`{"type":"text","text":"Hi"}]`, assistant.Raw)
	})

	reasoning := func(encrypted string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: &encrypted}}
	}
	text := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("Hi")},
		}}}

	t.Run("response carries the block", func(t *testing.T) {
		for name, encrypted := range map[string]string{
			"InvokeModel's own data, unlabelled": claudeRedactedData1,
			"labelled redacted data":             claudeRedactedLabel(claudeRedactedData1),
		} {
			result := toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{reasoning(encrypted), text},
			}, claudeConverseModel)
			raw, err := sonic.Marshal(result.Content)
			require.NoError(t, err)
			require.Equal(t, `[{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"},{"type":"text","text":"Hi"}]`, string(raw), name)
		}

		// A thinking block with a summary keeps its signature on that block, and is not
		// repeated as redacted_thinking.
		summarised := reasoning(claudeThinkingSig)
		summarised.ResponsesReasoning.Summary = []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}}
		result := toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{summarised}}, claudeConverseModel)
		raw, err := sonic.Marshal(result.Content)
		require.NoError(t, err)
		require.Equal(t, `[{"type":"thinking","thinking":"plan","signature":"`+claudeThinkingSig+`"}]`, string(raw))

		// A labelled signature (a Bedrock stream's) signs the summary, or an empty thinking
		// block when display "omitted" left no text; it is never redacted_thinking.
		summarised = reasoning(claudeSignatureLabel(claudeThinkingSig))
		summarised.ResponsesReasoning.Summary = []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}}
		result = toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{summarised}}, claudeConverseModel)
		raw, err = sonic.Marshal(result.Content)
		require.NoError(t, err)
		require.Equal(t, `[{"type":"thinking","thinking":"plan","signature":"`+claudeThinkingSig+`"}]`, string(raw))

		result = toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{reasoning(claudeSignatureLabel(claudeThinkingSig))}}, claudeConverseModel)
		raw, err = sonic.Marshal(result.Content)
		require.NoError(t, err)
		require.JSONEq(t, `[{"type":"thinking","thinking":"","signature":"`+claudeThinkingSig+`"}]`, string(raw))
	})

	t.Run("stream opens and closes the block", func(t *testing.T) {
		item := reasoning(claudeRedactedLabel(claudeRedactedData1))
		frames, err := toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: new(0), ContentIndex: new(3), Item: &item,
		})
		require.NoError(t, err)
		require.Len(t, frames, 1)
		require.JSONEq(t, `{"type":"content_block_start","index":3,"content_block":{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"}}`, string(frames[0]))

		frames, err = toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: new(0), ContentIndex: new(3), Item: &item,
		})
		require.NoError(t, err)
		require.Len(t, frames, 1)
		require.JSONEq(t, `{"type":"content_block_stop","index":3}`, string(frames[0]))

		// InvokeModel's own redacted block (untagged, no content part) opens with its data when it closes.
		invokeItem := reasoning(claudeRedactedData1)
		frames, err = toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: new(1), ContentIndex: new(5), Item: &invokeItem,
		})
		require.NoError(t, err)
		require.Empty(t, frames)
		frames, err = toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: new(1), ContentIndex: new(5), Item: &invokeItem,
		})
		require.NoError(t, err)
		require.Len(t, frames, 2)
		require.JSONEq(t, `{"type":"content_block_start","index":5,"content_block":{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"}}`, string(frames[0]))
		require.JSONEq(t, `{"type":"content_block_stop","index":5}`, string(frames[1]))

		// A thinking item opens its block on content_part.added, as before.
		thinking := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}}
		frames, err = toAnthropicInvokeStreamBytes(ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: new(0), ContentIndex: new(0), Item: &thinking,
		})
		require.NoError(t, err)
		require.Empty(t, frames)
	})

	t.Run("an OpenAI token gets no redacted_thinking block", func(t *testing.T) {
		// The invoke routes answer in Anthropic format for every model but Nova and AI21.
		// GPT-6's encrypted reasoning is not Anthropic data, so it stays out, as before.
		const gpt6 = "global.openai.gpt-6-luna"
		result := toBedrockInvokeAnthropicResponse(&schemas.BifrostResponsesResponse{
			Output: []schemas.ResponsesMessage{reasoning(claudeRedactedBlob1), text},
		}, gpt6)
		raw, err := sonic.Marshal(result.Content)
		require.NoError(t, err)
		require.Equal(t, `[{"type":"text","text":"Hi"}]`, string(raw))

		item := reasoning(claudeRedactedBlob1)
		added := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: new(0), ContentIndex: new(0), Item: &item}
		added.ExtraFields.ResolvedModelUsed = gpt6
		frames, err := toAnthropicInvokeStreamBytes(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), added)
		require.NoError(t, err)
		require.Empty(t, frames)
	})

	t.Run("a Converse-served stream opens each block once", func(t *testing.T) {
		for _, tc := range []struct {
			model string
			want  string
		}{
			{claudeConverseModel, "redacted_thinking,thinking,redacted_thinking,text"},
			{"global.openai.gpt-6-luna", "thinking,thinking,thinking,text"},
		} {
			state := NewBedrockResponsesStreamState()
			state.Model = new(tc.model)
			sctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			starts, stops := map[int]int{}, map[int]int{}
			var types []string
			render := func(rs []*schemas.BifrostResponsesStreamResponse) {
				for _, r := range rs {
					r.ExtraFields.ResolvedModelUsed = tc.model
					frames, err := toAnthropicInvokeStreamBytes(sctx, r)
					require.NoError(t, err)
					for _, f := range frames {
						idx := int(gjson.GetBytes(f, "index").Int())
						switch gjson.GetBytes(f, "type").String() {
						case "content_block_start":
							starts[idx]++
							types = append(types, gjson.GetBytes(f, "content_block.type").String())
						case "content_block_stop":
							stops[idx]++
						}
					}
				}
			}
			seq := 0
			emit := func(ev *BedrockStreamEvent) {
				rs, bErr, _ := ev.ToBifrostResponsesStream(seq, state)
				require.Nil(t, bErr)
				seq += len(rs)
				render(rs)
			}
			for i, block := range claudeRedactedTurn() {
				delta := &BedrockContentBlockDelta{Text: block.Text}
				if rc := block.ReasoningContent; rc != nil {
					delta = &BedrockContentBlockDelta{ReasoningContent: &BedrockReasoningContentText{RedactedContent: rc.RedactedContent}}
					if rc.ReasoningText != nil {
						delta.ReasoningContent = &BedrockReasoningContentText{Signature: rc.ReasoningText.Signature}
					}
				}
				emit(&BedrockStreamEvent{ContentBlockIndex: new(i), Delta: delta})
				emit(&BedrockStreamEvent{ContentBlockIndex: new(i), ContentBlockStop: true})
			}
			emit(&BedrockStreamEvent{StopReason: new("end_turn")})
			render(FinalizeBedrockStream(state, seq, &schemas.ResponsesResponseUsage{}, nil))
			require.Equal(t, tc.want, strings.Join(types, ","), tc.model)
			for idx, n := range starts {
				require.Equal(t, 1, n, "%s: index %d opened %d times", tc.model, idx, n)
			}
			// Converse closes its reasoning items with content_index 0 (the part within the item),
			// so their stops do not land on their own blocks here; that predates this test.
			require.NotEmpty(t, stops, tc.model)
		}
	})

	t.Run("a Converse turn continued on InvokeModel", func(t *testing.T) {
		// A conversation moves from Converse to InvokeModel when it picks up a feature
		// only InvokeModel serves; its earlier redacted blocks must arrive decoded.
		resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
			Role: BedrockMessageRoleAssistant, Content: claudeRedactedTurn(),
		}}}
		converse, err := resp.ToBifrostResponsesResponse(ctx, claudeConverseModel)
		require.NoError(t, err)
		input := append([]schemas.ResponsesMessage{{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}}, converse.Output...)
		input = append(input, schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new("again")}})
		out, bErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock, Model: claudeConverseModel, Input: input,
		}, provider.invokeBuildConfig(claudeConverseModel, false, true, nil))
		require.Nil(t, bErr)
		assistant := gjson.GetBytes(out, "messages.1.content")
		require.Equal(t, `[{"type":"redacted_thinking","data":"`+claudeRedactedData1+`"},`+
			`{"type":"thinking","thinking":"","signature":"`+claudeThinkingSig+`"},`+
			`{"type":"redacted_thinking","data":"`+claudeRedactedData2+`"},`+
			`{"type":"text","text":"Hi"}]`, assistant.Raw)
	})
}

// An InvokeModel-stream client served by Converse must close each block at the index it
// opened at, once, before message_stop. Bifrost closed every reasoning block at 0.
func TestInvokeStreamReasoningBlocksCloseAtTheirOwnIndex(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var frames [][]byte
	for _, event := range converseRedactedTurnEvents(t) {
		out, err := toAnthropicInvokeStreamBytes(ctx, event)
		require.NoError(t, err)
		frames = append(frames, out...)
	}
	open, started, stopped := map[int]bool{}, map[int]int{}, map[int]int{}
	messageStopped := false
	for _, frame := range frames {
		index := int(gjson.GetBytes(frame, "index").Int())
		switch gjson.GetBytes(frame, "type").String() {
		case "content_block_start":
			require.False(t, open[index], "block %d opened while still open: %s", index, frame)
			open[index] = true
			started[index]++
		case "content_block_stop":
			require.True(t, open[index], "stop for block %d, which is not open: %s", index, frame)
			require.False(t, messageStopped, "stop after message_stop: %s", frame)
			open[index] = false
			stopped[index]++
		case "message_stop":
			messageStopped = true
		}
	}
	require.Equal(t, map[int]int{0: 1, 1: 1, 2: 1, 3: 1}, started)
	require.Equal(t, started, stopped, "each block closes once, at the index it opened at")

	// The per-stream state keeps only blocks still open, so nothing outlives the stream's blocks.
	state := lookupBedrockInvokeStreamState(ctx)
	require.NotNil(t, state)
	require.Empty(t, state.redacted, "closed redacted blocks are forgotten")
	require.Empty(t, state.pending)
	require.Empty(t, state.openedBlocks)
}

// BenchmarkInvokeStreamRedactedTurn is the InvokeModel stream egress over that turn, with a
// fresh per-stream state each iteration.
func BenchmarkInvokeStreamRedactedTurn(b *testing.B) {
	events := converseRedactedTurnEvents(b)
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		for _, event := range events {
			if _, err := toAnthropicInvokeStreamBytes(ctx, event); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkToBedrockInvokeAnthropicResponseReasoning measures the /invoke response builder on Claude
// turns converted from a Converse reply, which runs once per non-streamed request: one signed
// thinking block, and the same turn with two redacted thinking blocks (the builder looks up
// redacted data on every reasoning item).
func BenchmarkToBedrockInvokeAnthropicResponseReasoning(b *testing.B) {
	const model = "global.anthropic.claude-sonnet-5-5"
	thinking := `{"reasoningContent":{"reasoningText":{"text":"plan","signature":"CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMsignature"}}}`
	redacted := func(data string) string {
		return `{"reasoningContent":{"redactedContent":"` + base64.StdEncoding.EncodeToString([]byte(data)) + `"}}`
	}
	for _, turn := range []struct{ name, blocks string }{
		{"thinking", thinking + `,{"text":"Hi"}`},
		{"with redacted", redacted("EqQBCkYIBxgCKkCfirstRedactedThinkingPayload+/=") + "," + thinking + "," +
			redacted("Eu4CCnwIBRgCKkDsecondRedactedThinkingPayload==") + `,{"text":"Hi"}`},
	} {
		var reply BedrockConverseResponse
		if err := sonic.Unmarshal([]byte(`{"output":{"message":{"role":"assistant","content":[`+turn.blocks+`]}},`+
			`"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":20,"totalTokens":30}}`), &reply); err != nil {
			b.Fatal(err)
		}
		resp, err := reply.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), model)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(turn.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = toBedrockInvokeAnthropicResponse(resp, model)
			}
		})
	}
}

// invokeStreamFrames renders a Bifrost Responses stream for an InvokeModel stream client and
// checks it the way an Anthropic SDK assembles one: every delta and stop lands on a block a
// content_block_start opened, and no index opens twice. It returns the opened blocks' types
// and every delta type, in order.
func invokeStreamFrames(t *testing.T, responses []*schemas.BifrostResponsesStreamResponse) (starts, deltas []string) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	open := map[int64]bool{}
	for _, response := range responses {
		frames, err := toAnthropicInvokeStreamBytes(ctx, response)
		require.NoError(t, err)
		for _, frame := range frames {
			event := gjson.ParseBytes(frame)
			index := event.Get("index").Int()
			switch event.Get("type").String() {
			case "content_block_start":
				require.False(t, open[index], "index %d opened twice: %s", index, frame)
				open[index] = true
				starts = append(starts, event.Get("content_block.type").String())
			case "content_block_delta":
				require.True(t, open[index], "delta on a block never opened: %s", frame)
				deltas = append(deltas, event.Get("delta.type").String())
			case "content_block_stop":
				require.True(t, open[index], "stop on a block never opened: %s", frame)
				open[index] = false
			}
		}
	}
	return starts, deltas
}

// An InvokeModel stream client gets Claude's thinking as a thinking block with its text and
// signature deltas, whichever upstream served the turn: InvokeModel itself (the Anthropic
// stream converter) or Converse.
func TestToAnthropicInvokeStreamBytes_ClaudeThinkingFraming(t *testing.T) {
	t.Run("InvokeModel upstream", func(t *testing.T) {
		state := anthropic.AcquireAnthropicResponsesStreamState()
		defer anthropic.ReleaseAnthropicResponsesStreamState(state)
		var responses []*schemas.BifrostResponsesStreamResponse
		for _, raw := range []string{
			`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-5-5"}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-a"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"redacted-data"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Hi"}}`,
			`{"type":"content_block_stop","index":2}`,
		} {
			var event anthropic.AnthropicStreamEvent
			require.NoError(t, sonic.Unmarshal([]byte(raw), &event))
			converted, bErr, _ := event.ToBifrostResponsesStream(context.Background(), len(responses), state)
			require.Nil(t, bErr)
			responses = append(responses, converted...)
		}
		starts, deltas := invokeStreamFrames(t, responses)
		require.Equal(t, []string{"thinking", "redacted_thinking", "text"}, starts)
		require.Equal(t, []string{"thinking_delta", "signature_delta", "text_delta"}, deltas)
	})
	t.Run("Converse upstream", func(t *testing.T) {
		for name, first := range map[string]*BedrockReasoningContentText{
			"text first":       {Text: new("plan")},
			"signature only":   {Signature: new(claudeThinkingSig)}, // display omitted
			"text, signed too": {Text: new("plan"), Signature: new(claudeThinkingSig)},
		} {
			t.Run(name, func(t *testing.T) {
				state := NewBedrockResponsesStreamState()
				state.Model = new(claudeConverseModel)
				var responses []*schemas.BifrostResponsesStreamResponse
				chunks := []*BedrockStreamEvent{
					{Role: new("assistant")},
					{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{ReasoningContent: first}},
				}
				if first.Signature == nil {
					chunks = append(chunks, &BedrockStreamEvent{ContentBlockIndex: new(0), Delta: &BedrockContentBlockDelta{ReasoningContent: &BedrockReasoningContentText{Signature: new(claudeThinkingSig)}}})
				}
				chunks = append(chunks,
					&BedrockStreamEvent{ContentBlockIndex: new(0), ContentBlockStop: true},
					&BedrockStreamEvent{ContentBlockIndex: new(1), Delta: &BedrockContentBlockDelta{Text: new("Hi")}},
					&BedrockStreamEvent{ContentBlockIndex: new(1), ContentBlockStop: true},
				)
				for _, chunk := range chunks {
					converted, bErr, _ := chunk.ToBifrostResponsesStream(len(responses), state)
					require.Nil(t, bErr)
					responses = append(responses, converted...)
				}
				starts, deltas := invokeStreamFrames(t, responses)
				require.Equal(t, []string{"thinking", "text"}, starts)
				require.Contains(t, deltas, "signature_delta", "the signature reaches the client: %v", deltas)
			})
		}
	})
}

// TestToBedrockInvokeAnthropicResponseSignsClaudeThinkingFromItsLabel pins the InvokeModel
// reply (/bedrock/model/{id}/invoke, Claude Code in Bedrock mode) on the Claude item every
// host returns: the text in content, the signature only in the labelled encrypted_content.
// Each thinking block must come back signed, or the client's next turn is refused.
func TestToBedrockInvokeAnthropicResponseSignsClaudeThinkingFromItsLabel(t *testing.T) {
	var reply anthropic.AnthropicMessageResponse
	require.NoError(t, sonic.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[`+
		`{"type":"thinking","thinking":"plan it","signature":"sig-a"},{"type":"thinking","thinking":"","signature":"sig-b"},`+
		`{"type":"redacted_thinking","data":"redacted-data"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`), &reply))
	resp := reply.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	out := toBedrockInvokeAnthropicResponse(resp, claudeConverseModel)
	var got []string
	for _, block := range out.Content {
		switch block.Type {
		case "thinking":
			got = append(got, "thinking("+block.Thinking+","+block.Signature+")")
		case "redacted_thinking":
			got = append(got, "redacted("+block.Data+")")
		default:
			got = append(got, block.Type)
		}
	}
	require.Equal(t, []string{"thinking(plan it,sig-a)", "thinking(,sig-b)", "redacted(redacted-data)", "text"}, got)
}
