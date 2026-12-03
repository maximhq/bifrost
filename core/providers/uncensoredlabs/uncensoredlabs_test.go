package uncensoredlabs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/uncensoredlabs"
	"github.com/maximhq/bifrost/core/schemas"
)

func newMockUncensoredLabsServer(seenAuth, seenPath *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seenAuth != nil {
			seenAuth.Store(r.Header.Get("Authorization"))
		}
		if seenPath != nil {
			seenPath.Store(r.URL.Path)
		}
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		isStream, _ := reqBody["stream"].(bool)

		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "deepseek-v4.1-flash-fast", "object": "model", "owned_by": "DeepSeek"},
					{"id": "deepseek-v4.1-flash-1017-abliterated", "object": "model", "owned_by": "DeepSeek"},
				},
			})
		case "/v1/chat/completions":
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1733097600,\"model\":\"deepseek-v4.1-flash-fast\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-stream\",\"object\":\"chat.completion.chunk\",\"created\":1733097600,\"model\":\"deepseek-v4.1-flash-fast\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-test",
				"object":  "chat.completion",
				"created": 1733097600,
				"model":   "deepseek-v4.1-flash-fast",
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "hello from uncensoredlabs",
						},
						"finish_reason": "stop",
					},
				},
				"usage": map[string]any{
					"prompt_tokens":     5,
					"completion_tokens": 4,
					"total_tokens":      9,
				},
			})
		case "/v1/responses":
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"ok\"}\n\n")
				_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp-stream\",\"object\":\"response\",\"created_at\":1733097600,\"status\":\"completed\",\"model\":\"deepseek-v4.1-flash-fast\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"total_tokens\":6}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "resp-test",
				"object": "response",
				"status": "completed",
				"model":  "deepseek-v4.1-flash-fast",
				"output": []map[string]any{
					{
						"type": "message",
						"role": "assistant",
						"content": []map[string]any{
							{"type": "output_text", "text": "ok"},
						},
					},
				},
				"usage": map[string]any{
					"input_tokens":  5,
					"output_tokens": 1,
					"total_tokens":  6,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestUncensoredLabsUnit(t *testing.T) {
	t.Parallel()

	var seenAuth atomic.Value
	var seenPath atomic.Value
	srv := newMockUncensoredLabsServer(&seenAuth, &seenPath)
	defer srv.Close()

	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	defaultProvider, err := uncensoredlabs.NewUncensoredLabsProvider(&schemas.ProviderConfig{}, logger)
	if err != nil {
		t.Fatalf("NewUncensoredLabsProvider default failed: %v", err)
	}
	if defaultProvider.GetProviderKey() != schemas.UncensoredLabs {
		t.Fatalf("expected provider key %q, got %q", schemas.UncensoredLabs, defaultProvider.GetProviderKey())
	}

	provider, err := uncensoredlabs.NewUncensoredLabsProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:             srv.URL,
			AllowPrivateNetwork: true,
		},
	}, logger)
	if err != nil {
		t.Fatalf("NewUncensoredLabsProvider custom baseURL failed: %v", err)
	}

	key := schemas.Key{Value: *schemas.NewSecretVar("ul-test-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	modelsResp, berr := provider.ListModels(bctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{
		Provider: schemas.UncensoredLabs,
	})
	if berr != nil {
		t.Fatalf("ListModels failed: %+v", berr)
	}
	if got, _ := seenPath.Load().(string); got != "/v1/models" {
		t.Fatalf("expected /v1/models, got %q", got)
	}
	if got, _ := seenAuth.Load().(string); got != "Bearer ul-test-key" {
		t.Fatalf("expected Bearer auth header, got %q", got)
	}
	if len(modelsResp.Data) != 2 {
		t.Fatalf("expected 2 models, got %d", len(modelsResp.Data))
	}

	msgContent := "hi"
	chatResp, berr := provider.ChatCompletion(bctx, key, &schemas.BifrostChatRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &msgContent},
			},
		},
	})
	if berr != nil {
		t.Fatalf("ChatCompletion failed: %+v", berr)
	}
	if got, _ := seenPath.Load().(string); got != "/v1/chat/completions" {
		t.Fatalf("expected /v1/chat/completions, got %q", got)
	}
	if len(chatResp.Choices) != 1 || chatResp.Choices[0].ChatNonStreamResponseChoice == nil {
		t.Fatalf("unexpected chat response choices: %+v", chatResp.Choices)
	}

	passThroughPostHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	chatStreamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	chatStream, berr := provider.ChatCompletionStream(chatStreamCtx, passThroughPostHook, nil, key, &schemas.BifrostChatRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &msgContent},
			},
		},
	})
	if berr != nil {
		t.Fatalf("ChatCompletionStream failed: %+v", berr)
	}
	chatChunks := 0
	for chunk := range chatStream {
		if chunk.BifrostError != nil {
			t.Fatalf("ChatCompletionStream error chunk: %+v", chunk.BifrostError)
		}
		chatChunks++
	}
	if chatChunks == 0 {
		t.Fatalf("expected at least one ChatCompletionStream chunk")
	}

	respOut, berr := provider.Responses(bctx, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &msgContent},
		}},
	})
	if berr != nil {
		t.Fatalf("Responses failed: %+v", berr)
	}
	if got, _ := seenPath.Load().(string); got != "/v1/responses" {
		t.Fatalf("expected /v1/responses, got %q", got)
	}
	if len(respOut.Output) == 0 {
		t.Fatalf("expected non-empty Responses output")
	}

	respStreamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	respStream, berr := provider.ResponsesStream(respStreamCtx, passThroughPostHook, nil, key, &schemas.BifrostResponsesRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &msgContent},
		}},
	})
	if berr != nil {
		t.Fatalf("ResponsesStream failed: %+v", berr)
	}
	respChunks := 0
	for chunk := range respStream {
		if chunk.BifrostError != nil {
			t.Fatalf("ResponsesStream error chunk: %+v", chunk.BifrostError)
		}
		respChunks++
	}
	if respChunks == 0 {
		t.Fatalf("expected at least one ResponsesStream chunk")
	}

	_, embErr := provider.Embedding(bctx, key, &schemas.BifrostEmbeddingRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
	})
	if embErr == nil {
		t.Fatalf("expected unsupported error for Embedding")
	}
}

func BenchmarkUncensoredLabsChatCompletion(b *testing.B) {
	srv := newMockUncensoredLabsServer(nil, nil)
	defer srv.Close()

	provider, err := uncensoredlabs.NewUncensoredLabsProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:             srv.URL,
			AllowPrivateNetwork: true,
		},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		b.Fatalf("NewUncensoredLabsProvider failed: %v", err)
	}

	key := schemas.Key{Value: *schemas.NewSecretVar("ul-bench-key"), Models: []string{"*"}}
	msgContent := "hi"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &msgContent},
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, berr := provider.ChatCompletion(bctx, key, req)
		if berr != nil {
			b.Fatalf("ChatCompletion failed: %+v", berr)
		}
		if resp == nil || len(resp.Choices) == 0 {
			b.Fatalf("unexpected empty response")
		}
	}
}

func TestUncensoredLabs(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("UNCENSOREDLABS_API_KEY")) == "" {
		t.Skip("Skipping UncensoredLabs live tests because UNCENSOREDLABS_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.UncensoredLabs,
		ChatModel: "deepseek-v4.1-flash-fast",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false,
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			CompleteEnd2End:       true,
			ListModels:            true,
		},
	}

	t.Run("UncensoredLabsTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}
