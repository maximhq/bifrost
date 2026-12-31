package anthropic_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/anthropic"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

func TestAnthropic(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) == "" {
		t.Skip("Skipping Anthropic tests because ANTHROPIC_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.Anthropic,
		ChatModel: "claude-sonnet-4-5",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Anthropic, Model: "claude-3-7-sonnet-20250219"},
			{Provider: schemas.Anthropic, Model: "claude-sonnet-4-6"},
		},
		VisionModel:        "claude-sonnet-4-5", // Same model supports vision
		ReasoningModel:     "claude-opus-4-5",
		PromptCachingModel: "claude-sonnet-4-6",
		PassthroughModel:   "claude-sonnet-4-5",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:               false, // Not supported
			SimpleChat:                   true,
			CompletionStream:             true,
			MultiTurnConversation:        true,
			ToolCalls:                    true,
			ToolCallsStreaming:           true,
			MultipleToolCalls:            true,
			MultipleToolCallsStreaming:   true,
			End2EndToolCalling:           true,
			AutomaticFunctionCall:        true,
			WebSearchTool:                true,
			ImageURL:                     true,
			ImageBase64:                  true,
			MultipleImages:               true,
			FileBase64:                   true,
			FileURL:                      true,
			CompleteEnd2End:              true,
			Embedding:                    false,
			Reasoning:                    true,
			PromptCaching:                true,
			ListModels:                   true,
			BatchCreate:                  true,
			BatchList:                    true,
			BatchRetrieve:                true,
			BatchCancel:                  true,
			BatchResults:                 true,
			FileUpload:                   true,
			FileList:                     true,
			FileRetrieve:                 true,
			FileDelete:                   true,
			FileContent:                  false,
			FileBatchInput:               false, // Anthropic batch API only supports inline requests, not file-based input
			CountTokens:                  true,
			StructuredOutputs:            true, // Structured outputs with nullable enum support
			PassthroughAPI:               true,
			Compaction:                   true,
			ToolSearch:                   true,
			InterleavedThinking:          true,
			FastMode:                     false, // Enable when test API key has Opus 4.6 access
			EagerInputStreaming:          true,  // fine-grained-tool-streaming-2025-05-14 (GA on Anthropic)
			ServerToolsViaOpenAIEndpoint: true,  // web_search / web_fetch / code_execution via /v1/chat/completions
		},
	}

	t.Run("AnthropicTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

func batchResultsProvider(t testing.TB, results string) *anthropic.AnthropicProvider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(results))
	}))
	t.Cleanup(server.Close)
	return anthropic.NewAnthropicProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())
}

func BenchmarkAnthropicBatchResults(b *testing.B) {
	const row = `{"custom_id":"one","result":{"type":"succeeded","message":{"content":[{"type":"tool_use","input":{"record_id":9007199254740993,"count":7}}]}}}`
	provider := batchResultsProvider(b, strings.Repeat(row+"\n", 64))
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("sk-ant-test")}}
	ctx := schemas.NewBifrostContext(b.Context(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	req := &schemas.BifrostBatchResultsRequest{BatchID: "msgbatch_1"}
	b.ReportAllocs()
	for b.Loop() {
		if resp, err := provider.BatchResults(ctx, keys, req); err != nil || resp == nil || len(resp.Results) != 64 {
			b.Fatalf("failed to retrieve 64 rows: %v", err)
		}
	}
}

func TestAnthropicBatchResultsNativeFields(t *testing.T) {
	const envelope = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid input"},"request_id":"req_123"}`
	provider := batchResultsProvider(t, `{"custom_id":"one","result":{"type":"errored","error":`+envelope+`}}
{"custom_id":"two","result":{"type":"succeeded","message":{"usage":{"output_tokens":7}}}}`)
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("sk-ant-test")}}
	for _, integration := range []string{"anthropic", "openai"} {
		t.Run(integration, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, integration)
			resp, err := provider.BatchResults(ctx, keys, &schemas.BifrostBatchResultsRequest{BatchID: "msgbatch_1"})
			require.Nil(t, err)
			require.Len(t, resp.Results, 2)
			item := resp.Results[0]
			require.True(t, item.Failed())
			require.NotNil(t, item.Error)
			require.NotNil(t, resp.Results[1].Result)
			usage := resp.Results[1].Result.Message["usage"]
			if integration == "anthropic" {
				require.JSONEq(t, envelope, item.Error.NativeErrorResponse)
				require.Equal(t, map[string]any{"output_tokens": json.Number("7")}, usage)
			} else {
				require.Empty(t, item.Error.NativeErrorResponse)
				require.Equal(t, map[string]any{"output_tokens": float64(7)}, usage)
			}
			wire, marshalErr := json.Marshal(item)
			require.NoError(t, marshalErr)
			require.NotContains(t, string(wire), "req_123")
		})
	}
}

// A retrieve must send Anthropic's own auth headers, return the dated model an alias
// resolves to, carry created_at as a Unix timestamp, surface an upstream 404, and refuse
// a path-shaping id before anything is dispatched.
func TestAnthropicModelRetrieve(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var gotPath, gotAPIKey, gotVersion, gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotAPIKey = r.URL.Path, r.Header.Get("x-api-key")
		gotVersion, gotAuthorization = r.Header.Get("anthropic-version"), r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path == "/v1/models/nope" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"not_found_error","message":"model: nope"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"model","id":"claude-sonnet-4-5-20250929","display_name":"Claude Sonnet 4.5","created_at":"2025-09-29T00:00:00Z","max_input_tokens":200000,"max_tokens":64000,"capabilities":{"batch":{"supported":true}}}`))
	}))
	defer server.Close()

	provider := anthropic.NewAnthropicProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
	}, bifrost.NewNoOpLogger())

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("sk-ant-test")}

	response, bifrostErr := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "claude-sonnet-4-5"})
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, apiKey, version, authorization := gotPath, gotAPIKey, gotVersion, gotAuthorization
	mu.Unlock()
	require.Equal(t, "/v1/models/claude-sonnet-4-5", path)
	require.Equal(t, "sk-ant-test", apiKey)
	require.Equal(t, "2023-06-01", version)
	require.Empty(t, authorization, "Anthropic authenticates with x-api-key, not a bearer token")

	require.Equal(t, "anthropic/claude-sonnet-4-5-20250929", response.ID)
	require.Equal(t, schemas.Ptr("Claude Sonnet 4.5"), response.Name)
	require.Equal(t, schemas.Ptr(time.Date(2025, 9, 29, 0, 0, 0, 0, time.UTC).Unix()), response.Created)
	require.Equal(t, schemas.Ptr(200000), response.MaxInputTokens)
	require.Equal(t, schemas.Ptr(64000), response.MaxOutputTokens)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "nope"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusNotFound), bifrostErr.StatusCode)

	_, bifrostErr = provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Model: "../models"})
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusBadRequest), bifrostErr.StatusCode)
}

// An Anthropic-compatible upstream may add a machine-readable error.code to the envelope.
// A string code must survive the provider's HTTP error path on both neutral routes and appear
// in the serialized Bifrost error a client receives; a code of any other JSON type must not
// reach the wire at all.
func TestAnthropicHTTPErrorPreservesUpstreamErrorCode(t *testing.T) {
	t.Parallel()

	routes := []struct {
		name string
		call func(*anthropic.AnthropicProvider, *schemas.BifrostContext, schemas.Key) *schemas.BifrostError
	}{
		{"chat completions", func(p *anthropic.AnthropicProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
			_, bifrostErr := p.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-sonnet-4-5",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
				}},
			})
			return bifrostErr
		}},
		{"responses", func(p *anthropic.AnthropicProvider, ctx *schemas.BifrostContext, key schemas.Key) *schemas.BifrostError {
			_, bifrostErr := p.Responses(ctx, key, &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-sonnet-4-5",
				Input: []schemas.ResponsesMessage{{
					Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				}},
			})
			return bifrostErr
		}},
	}
	codes := []struct {
		name, code, wantWire string
	}{
		{"string code", `"quota_exceeded"`, `"code":"quota_exceeded"`},
		{"numeric code", `429`, ""},
	}

	for _, route := range routes {
		for _, code := range codes {
			t.Run(route.name+"/"+code.name, func(t *testing.T) {
				t.Parallel()

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down","code":` + code.code + `}}`))
				}))
				defer server.Close()

				provider := anthropic.NewAnthropicProvider(&schemas.ProviderConfig{
					NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 30},
				}, bifrost.NewNoOpLogger())

				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				key := schemas.Key{Value: *schemas.NewSecretVar("sk-ant-test")}
				bifrostErr := route.call(provider, ctx, key)
				require.NotNil(t, bifrostErr)
				require.Equal(t, schemas.Ptr(http.StatusTooManyRequests), bifrostErr.StatusCode)
				require.NotNil(t, bifrostErr.Error)
				require.Equal(t, "slow down", bifrostErr.Error.Message)
				require.Equal(t, schemas.Ptr("rate_limit_error"), bifrostErr.Error.Type)

				wire, err := json.Marshal(bifrostErr)
				require.NoError(t, err)
				if code.wantWire == "" {
					require.Nil(t, bifrostErr.Error.Code)
					require.NotContains(t, string(wire), `"code"`)
				} else {
					require.Contains(t, string(wire), code.wantWire)
				}
			})
		}
	}
}
