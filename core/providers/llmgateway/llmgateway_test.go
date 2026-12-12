package llmgateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/llmgateway"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestLLMGateway(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("LLMGATEWAY_API_KEY")) == "" {
		t.Skip("Skipping LLM Gateway tests because LLMGATEWAY_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.LLMGateway,
		ChatModel: "deepseek-v4-flash",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.LLMGateway, Model: "deepseek-v4-flash"},
		},
		TextModel:      "deepseek-v4-flash",
		EmbeddingModel: "", // LLM Gateway doesn't support embedding
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // LLM Gateway only exposes /v1/chat/completions
			TextCompletionStream:  false,
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			ImageURL:              false,
			ImageBase64:           false,
			MultipleImages:        false,
			CompleteEnd2End:       true,
			Embedding:             false,
			ListModels:            true,
			Reasoning:             false,
		},
	}

	t.Run("LLMGatewayTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method string
	path   string
	auth   string
}

// newMockLLMGateway starts a server that records each request and replies with the handler registered for "METHOD /path".
func newMockLLMGateway(t *testing.T, handlers map[string]http.HandlerFunc) (*llmgateway.LLMGatewayProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = append(captured, capturedRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := llmgateway.NewLLMGatewayProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewLLMGatewayProvider: %v", err)
	}
	return provider, func() []capturedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedRequest(nil), captured...)
	}
}

func jsonResponse(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func sseResponse(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, event := range events {
			_, _ = w.Write([]byte(event))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func testContext(t *testing.T) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func testKey() schemas.Key {
	return schemas.Key{Value: *schemas.NewSecretVar("test-key"), Models: []string{"*"}}
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.LLMGateway,
		Model:    "deepseek-v4-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"deepseek-v4-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

const modelsBody = `{"object":"list","data":[{"id":"deepseek-v4-flash","object":"model","created":0,"owned_by":"llmgateway"}]}`

func streamChatRequest(t *testing.T, provider *llmgateway.LLMGatewayProvider, ctx *schemas.BifrostContext) string {
	t.Helper()
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passThroughPostHook, nil, testKey(), chatRequest())
	if bifrostErr != nil {
		t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
	}
	var content strings.Builder
	for chunk := range stream {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		for _, choice := range chunk.BifrostChatResponse.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil && choice.ChatStreamResponseChoice.Delta.Content != nil {
				content.WriteString(*choice.ChatStreamResponseChoice.Delta.Content)
			}
		}
	}
	return content.String()
}

// TestLLMGatewayDefaultBaseURL checks that the constructor fills in the base URL when the config leaves it empty.
func TestLLMGatewayDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	if _, err := llmgateway.NewLLMGatewayProvider(config, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewLLMGatewayProvider: %v", err)
	}
	if config.NetworkConfig.BaseURL != "https://api.llmgateway.io" {
		t.Fatalf("BaseURL = %q, want https://api.llmgateway.io", config.NetworkConfig.BaseURL)
	}
}

// TestLLMGatewayRequestPaths pins the upstream path and bearer header of every supported operation,
// including Responses, which is served through chat completions.
func TestLLMGatewayRequestPaths(t *testing.T) {
	tests := []struct {
		name     string
		wantCall string
		run      func(t *testing.T, provider *llmgateway.LLMGatewayProvider)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *llmgateway.LLMGatewayProvider) {
				if _, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "ChatCompletionStream",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *llmgateway.LLMGatewayProvider) {
				if got := streamChatRequest(t, provider, testContext(t)); got != "ok" {
					t.Fatalf("stream content = %q, want ok", got)
				}
			},
		},
		{
			name:     "Responses",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *llmgateway.LLMGatewayProvider) {
				resp, err := provider.Responses(testContext(t), testKey(), &schemas.BifrostResponsesRequest{
					Provider: schemas.LLMGateway,
					Model:    "deepseek-v4-flash",
					Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
				})
				if err != nil {
					t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Output) == 0 {
					t.Fatalf("expected responses output, got %#v", resp)
				}
			},
		},
		{
			name:     "ListModels",
			wantCall: "GET /v1/models",
			run: func(t *testing.T, provider *llmgateway.LLMGatewayProvider) {
				if _, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.LLMGateway}); err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, captured := newMockLLMGateway(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
					if tt.name == "ChatCompletionStream" {
						sseResponse(
							`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
							"data: [DONE]\n\n",
						)(w, r)
						return
					}
					jsonResponse(chatBody)(w, r)
				},
				"GET /v1/models": jsonResponse(modelsBody),
			})

			tt.run(t, provider)

			reqs := captured()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 upstream request, got %d", len(reqs))
			}
			if got := reqs[0].method + " " + reqs[0].path; got != tt.wantCall {
				t.Errorf("upstream call = %q, want %q", got, tt.wantCall)
			}
			if reqs[0].auth != "Bearer test-key" {
				t.Errorf("Authorization = %q, want Bearer test-key", reqs[0].auth)
			}
		})
	}
}

// TestLLMGatewayContextPathOverride checks that a URL path set on the context replaces the default
// path for chat, chat stream and list models alike.
func TestLLMGatewayContextPathOverride(t *testing.T) {
	provider, captured := newMockLLMGateway(t, map[string]http.HandlerFunc{
		"POST /custom/chat":  jsonResponse(chatBody),
		"GET /custom/models": jsonResponse(modelsBody),
	})

	ctx := testContext(t)
	ctx.SetValue(schemas.BifrostContextKeyURLPath, "/custom/chat")
	if _, err := provider.ChatCompletion(ctx, testKey(), chatRequest()); err != nil {
		t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
	}

	streamProvider, streamCaptured := newMockLLMGateway(t, map[string]http.HandlerFunc{
		"POST /custom/chat": sseResponse(
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
			"data: [DONE]\n\n",
		),
	})
	streamCtx := testContext(t)
	streamCtx.SetValue(schemas.BifrostContextKeyURLPath, "/custom/chat")
	if got := streamChatRequest(t, streamProvider, streamCtx); got != "ok" {
		t.Fatalf("stream content = %q, want ok", got)
	}

	modelsCtx := testContext(t)
	modelsCtx.SetValue(schemas.BifrostContextKeyURLPath, "/custom/models")
	if _, err := provider.ListModels(modelsCtx, []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.LLMGateway}); err != nil {
		t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
	}

	if got := []string{captured()[0].path, captured()[1].path, streamCaptured()[0].path}; got[0] != "/custom/chat" || got[1] != "/custom/models" || got[2] != "/custom/chat" {
		t.Errorf("paths = %v, want overrides for chat, list models and stream", got)
	}
}

// TestLLMGatewayTextCompletionUnsupported checks that text completions return unsupported_operation
// without calling the upstream API.
func TestLLMGatewayTextCompletionUnsupported(t *testing.T) {
	provider, captured := newMockLLMGateway(t, nil)
	prompt := "hi"
	request := &schemas.BifrostTextCompletionRequest{Provider: schemas.LLMGateway, Model: "deepseek-v4-flash", Input: &schemas.TextCompletionInput{PromptStr: &prompt}}

	_, err := provider.TextCompletion(testContext(t), testKey(), request)
	if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Errorf("TextCompletion error = %+v, want unsupported_operation", err)
	}
	_, err = provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), request)
	if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Errorf("TextCompletionStream error = %+v, want unsupported_operation", err)
	}
	if reqs := captured(); len(reqs) != 0 {
		t.Errorf("unsupported operations must not call upstream, got %d requests", len(reqs))
	}
}
