package uncensoredlabs_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/uncensoredlabs"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestUncensoredLabsUnit(t *testing.T) {
	t.Parallel()

	var seenAuth string
	var seenPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "deepseek-v4.1-flash-fast", "object": "model", "owned_by": "DeepSeek"},
					{"id": "deepseek-v4.1-flash-1017-abliterated", "object": "model", "owned_by": "DeepSeek"},
				},
			})
		case "/v1/chat/completions":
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
	defer srv.Close()

	defaultProvider, err := uncensoredlabs.NewUncensoredLabsProvider(&schemas.ProviderConfig{}, nil)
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
	}, nil)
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
	if seenPath != "/v1/models" {
		t.Fatalf("expected /v1/models, got %q", seenPath)
	}
	if seenAuth != "Bearer ul-test-key" {
		t.Fatalf("expected Bearer auth header, got %q", seenAuth)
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
	if seenPath != "/v1/chat/completions" {
		t.Fatalf("expected /v1/chat/completions, got %q", seenPath)
	}
	if len(chatResp.Choices) != 1 || chatResp.Choices[0].ChatNonStreamResponseChoice == nil {
		t.Fatalf("unexpected chat response choices: %+v", chatResp.Choices)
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
	if seenPath != "/v1/responses" {
		t.Fatalf("expected /v1/responses, got %q", seenPath)
	}
	if len(respOut.Output) == 0 {
		t.Fatalf("expected non-empty Responses output")
	}

	_, embErr := provider.Embedding(bctx, key, &schemas.BifrostEmbeddingRequest{
		Provider: schemas.UncensoredLabs,
		Model:    "deepseek-v4.1-flash-fast",
	})
	if embErr == nil {
		t.Fatalf("expected unsupported error for Embedding")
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
