package thegrid_test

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
	"github.com/maximhq/bifrost/core/providers/thegrid"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestTheGrid runs the shared live scenario suite against The Grid AI's API. It is skipped
// when THEGRID_API_KEY is not set.
func TestTheGrid(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("THEGRID_API_KEY")) == "" {
		t.Skip("Skipping The Grid AI tests because THEGRID_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.TheGrid,
		ChatModel: "text-prime",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // The Grid AI does not serve /v1/completions
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			// Image input depends on the instrument (the max tier and most lab-pinned
			// instruments accept it), not on the provider, and text-prime does not.
			ImageURL:        false,
			ImageBase64:     false,
			MultipleImages:  false,
			CompleteEnd2End: true,
			Embedding:       false, // The Grid AI does not serve /v1/embeddings
			ListModels:      true,
		},
	}

	t.Run("TheGridTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method string
	path   string
	auth   string
}

// newMockTheGrid starts a server that records each request and replies with the handler registered for "METHOD /path".
func newMockTheGrid(t *testing.T, handlers map[string]http.HandlerFunc) (*thegrid.TheGridProvider, func() []capturedRequest) {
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

	provider, err := thegrid.NewTheGridProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewTheGridProvider: %v", err)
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

// sseResponse writes each event as-is and flushes, the way a live stream sends them.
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
		Provider: schemas.TheGrid,
		Model:    "text-prime",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

func responsesRequest() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.TheGrid,
		Model:    "text-prime",
		Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

func drain(t *testing.T, stream chan *schemas.BifrostStreamChunk) {
	t.Helper()
	for chunk := range stream {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
		}
	}
}

// The instrument asked for (text-prime) is filled by a supplier model, which the response names.
const chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`

const chatStreamBody = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" +
	`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}` + "\n\n" +
	"data: [DONE]\n\n"

const responsesBody = `{"id":"r1","object":"response","created_at":1,"status":"completed","model":"openai/gpt-oss-120b","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`

const responsesStreamBody = `data: {"type":"response.output_text.delta","sequence_number":0,"delta":"ok"}` + "\n\n" +
	`data: {"type":"response.completed","sequence_number":1,"response":` + responsesBody + `}` + "\n\n"

// TestTheGridDefaultBaseURL checks that the constructor fills in The Grid AI's base URL when the
// config leaves it empty.
func TestTheGridDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	if _, err := thegrid.NewTheGridProvider(config, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewTheGridProvider: %v", err)
	}
	if config.NetworkConfig.BaseURL != "https://api.thegrid.ai" {
		t.Fatalf("BaseURL = %q, want https://api.thegrid.ai", config.NetworkConfig.BaseURL)
	}
}

// TestTheGridRequestPaths pins the upstream path of every supported operation. Responses,
// streamed or not, goes to the native /v1/responses endpoint rather than chat completions.
func TestTheGridRequestPaths(t *testing.T) {
	tests := []struct {
		name     string
		wantCall string
		run      func(t *testing.T, provider *thegrid.TheGridProvider)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *thegrid.TheGridProvider) {
				if _, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "ChatCompletionStream",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *thegrid.TheGridProvider) {
				stream, err := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
				if err != nil {
					t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(err))
				}
				drain(t, stream)
			},
		},
		{
			name:     "Responses",
			wantCall: "POST /v1/responses",
			run: func(t *testing.T, provider *thegrid.TheGridProvider) {
				resp, err := provider.Responses(testContext(t), testKey(), responsesRequest())
				if err != nil {
					t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Output) == 0 {
					t.Fatalf("expected responses output, got %#v", resp)
				}
			},
		},
		{
			name:     "ResponsesStream",
			wantCall: "POST /v1/responses",
			run: func(t *testing.T, provider *thegrid.TheGridProvider) {
				stream, err := provider.ResponsesStream(testContext(t), passThroughPostHook, nil, testKey(), responsesRequest())
				if err != nil {
					t.Fatalf("ResponsesStream: %v", llmtests.GetErrorMessage(err))
				}
				drain(t, stream)
			},
		},
		{
			name:     "ListModels",
			wantCall: "GET /v1/models",
			run: func(t *testing.T, provider *thegrid.TheGridProvider) {
				if _, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.TheGrid}); err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, captured := newMockTheGrid(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
						sseResponse(chatStreamBody)(w, r)
						return
					}
					jsonResponse(chatBody)(w, r)
				},
				"POST /v1/responses": func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
						sseResponse(responsesStreamBody)(w, r)
						return
					}
					jsonResponse(responsesBody)(w, r)
				},
				"GET /v1/models": jsonResponse(`{"object":"list","data":[{"id":"text-prime","object":"model","created":0,"owned_by":"thegrid"}]}`),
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

// TestTheGridKeepsServedModel checks that a response keeps the model that served the request.
// Model ids are market instruments, so asking for text-prime is answered by a supplier model
// that can change between calls; the provider must pass that name through, not overwrite it.
func TestTheGridKeepsServedModel(t *testing.T) {
	provider, _ := newMockTheGrid(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": jsonResponse(chatBody),
		"POST /v1/responses":        jsonResponse(responsesBody),
	})

	chatResp, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
	}
	if chatResp.Model != "openai/gpt-oss-120b" {
		t.Errorf("chat model = %q, want the served model openai/gpt-oss-120b", chatResp.Model)
	}

	responsesResp, err := provider.Responses(testContext(t), testKey(), responsesRequest())
	if err != nil {
		t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
	}
	if responsesResp.Model != "openai/gpt-oss-120b" {
		t.Errorf("responses model = %q, want the served model openai/gpt-oss-120b", responsesResp.Model)
	}
}

// TestTheGridUnsupportedOperations checks that text completions and embeddings return
// unsupported_operation without calling the upstream API, because The Grid AI does not serve
// /v1/completions or /v1/embeddings.
func TestTheGridUnsupportedOperations(t *testing.T) {
	provider, captured := newMockTheGrid(t, nil)
	prompt := "hi"
	textRequest := &schemas.BifrostTextCompletionRequest{Provider: schemas.TheGrid, Model: "text-prime", Input: &schemas.TextCompletionInput{PromptStr: &prompt}}

	isUnsupported := func(err *schemas.BifrostError) bool {
		return err != nil && err.Error != nil && err.Error.Code != nil && *err.Error.Code == "unsupported_operation"
	}

	if _, err := provider.TextCompletion(testContext(t), testKey(), textRequest); !isUnsupported(err) {
		t.Errorf("TextCompletion error = %+v, want unsupported_operation", err)
	}
	if _, err := provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), textRequest); !isUnsupported(err) {
		t.Errorf("TextCompletionStream error = %+v, want unsupported_operation", err)
	}
	embeddingRequest := &schemas.BifrostEmbeddingRequest{
		Provider: schemas.TheGrid,
		Model:    "text-prime",
		Input: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("hi")}}},
		},
	}
	if _, err := provider.Embedding(testContext(t), testKey(), embeddingRequest); !isUnsupported(err) {
		t.Errorf("Embedding error = %+v, want unsupported_operation", err)
	}
	if reqs := captured(); len(reqs) != 0 {
		t.Errorf("unsupported operations must not call upstream, got %d requests", len(reqs))
	}
}
