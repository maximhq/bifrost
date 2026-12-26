package gmi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/gmi"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestGMI runs the shared live scenario suite against the GMI Cloud API. It is skipped when
// GMI_API_KEY is not set.
func TestGMI(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("GMI_API_KEY")) == "" {
		t.Skip("Skipping GMI Cloud tests because GMI_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.GMI,
		ChatModel:      "deepseek-ai/DeepSeek-V4-Flash",
		ReasoningModel: "zai-org/GLM-5.2-FP8",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // GMI Cloud documents only /v1/chat/completions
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
			Embedding:             false, // GMI Cloud does not document an embeddings endpoint
			ListModels:            true,
			Reasoning:             true,
		},
	}

	t.Run("GMITests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method string
	path   string
	auth   string
	body   []byte
}

// newMockGMI starts a server that records each request and replies with the handler registered for "METHOD /path".
func newMockGMI(t *testing.T, handlers map[string]http.HandlerFunc) (*gmi.GMIProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), body: body})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := gmi.NewGMIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewGMIProvider: %v", err)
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

const testModel = "deepseek-ai/DeepSeek-V4-Flash"

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.GMI,
		Model:    testModel,
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"deepseek-ai/DeepSeek-V4-Flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning_content":"thinking"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// TestGMIDefaultBaseURL checks that the constructor fills in GMI Cloud's base URL when the
// config leaves it empty.
func TestGMIDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	if _, err := gmi.NewGMIProvider(config, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewGMIProvider: %v", err)
	}
	if config.NetworkConfig.BaseURL != "https://api.gmi-serving.com" {
		t.Fatalf("BaseURL = %q, want https://api.gmi-serving.com", config.NetworkConfig.BaseURL)
	}
}

// TestGMIModelStringRoutesToGMI checks that a gmi/ prefix selects the provider and keeps the
// publisher namespace in the model ID.
func TestGMIModelStringRoutesToGMI(t *testing.T) {
	provider, model := schemas.ParseModelString("gmi/deepseek-ai/DeepSeek-V4-Flash", "")
	if provider != schemas.GMI || model != testModel {
		t.Fatalf("ParseModelString = (%q, %q), want (%q, %q)", provider, model, schemas.GMI, testModel)
	}
}

// TestGMIRequestPaths pins the upstream path of every supported operation, including
// Responses, which is served through chat completions.
func TestGMIRequestPaths(t *testing.T) {
	tests := []struct {
		name     string
		wantCall string
		run      func(t *testing.T, provider *gmi.GMIProvider)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *gmi.GMIProvider) {
				if _, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "Responses",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *gmi.GMIProvider) {
				resp, err := provider.Responses(testContext(t), testKey(), &schemas.BifrostResponsesRequest{
					Provider: schemas.GMI,
					Model:    testModel,
					Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
				})
				if err != nil {
					t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Output) == 0 {
					t.Fatalf("expected responses output, got %#v", resp)
				}
				if resp.ExtraFields.ConvertedRequestType != schemas.ChatCompletionRequest {
					t.Errorf("ConvertedRequestType = %q, want %q", resp.ExtraFields.ConvertedRequestType, schemas.ChatCompletionRequest)
				}
			},
		},
		{
			name:     "ListModels",
			wantCall: "GET /v1/models",
			run: func(t *testing.T, provider *gmi.GMIProvider) {
				if _, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.GMI}); err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, captured := newMockGMI(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": jsonResponse(chatBody),
				"GET /v1/models":            jsonResponse(`{"object":"list","data":[{"id":"deepseek-ai/DeepSeek-V4-Flash","object":"model","created":0,"owned_by":"public"}]}`),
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

// GMI Cloud model IDs carry an organization namespace (deepseek-ai/..., zai-org/...). The
// namespace must reach the upstream body intact, and the provider prefix must not.
func TestGMIChatSendsNamespacedModelID(t *testing.T) {
	provider, captured := newMockGMI(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": jsonResponse(chatBody),
	})

	if _, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest()); err != nil {
		t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
	}
	reqs := captured()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	var sent struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(reqs[0].body, &sent); err != nil {
		t.Fatalf("upstream body is not JSON: %v (%s)", err, reqs[0].body)
	}
	if sent.Model != testModel {
		t.Errorf("upstream model = %q, want %q", sent.Model, testModel)
	}
}

// TestGMIChatMapsReasoningContent checks that reasoning_content in a non-streaming chat
// response is mapped to the message's Reasoning field.
func TestGMIChatMapsReasoningContent(t *testing.T) {
	provider, _ := newMockGMI(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": jsonResponse(chatBody),
	})

	resp, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
	}
	msg := resp.Choices[0].ChatNonStreamResponseChoice.Message
	if msg.ChatAssistantMessage == nil || msg.ChatAssistantMessage.Reasoning == nil || *msg.ChatAssistantMessage.Reasoning != "thinking" {
		t.Fatalf("reasoning_content not mapped to Reasoning: %+v", msg.ChatAssistantMessage)
	}
	if resp.Usage == nil || resp.Usage.TotalTokens != 5 {
		t.Errorf("usage = %+v, want total_tokens 5", resp.Usage)
	}
}

// GMI Cloud streams reasoning under delta.reasoning_content and reports usage in the final
// chunk. Both must reach the caller.
func TestGMIChatStreamMapsReasoningAndUsage(t *testing.T) {
	provider, _ := newMockGMI(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": sseResponse(
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-ai/DeepSeek-V4-Flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"}}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-ai/DeepSeek-V4-Flash","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-ai/DeepSeek-V4-Flash","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n",
			"data: [DONE]\n\n",
		),
	})

	stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
	if bifrostErr != nil {
		t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
	}

	var reasoning, content strings.Builder
	var usage *schemas.BifrostLLMUsage
	for chunk := range stream {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		if chunk.BifrostChatResponse.Usage != nil {
			usage = chunk.BifrostChatResponse.Usage
		}
		for _, choice := range chunk.BifrostChatResponse.Choices {
			if choice.ChatStreamResponseChoice == nil || choice.ChatStreamResponseChoice.Delta == nil {
				continue
			}
			delta := choice.ChatStreamResponseChoice.Delta
			if delta.Reasoning != nil {
				reasoning.WriteString(*delta.Reasoning)
			}
			if delta.Content != nil {
				content.WriteString(*delta.Content)
			}
		}
	}
	if reasoning.String() != "thinking" || content.String() != "ok" {
		t.Fatalf("reasoning = %q, content = %q; want thinking, ok", reasoning.String(), content.String())
	}
	if usage == nil || usage.TotalTokens != 5 {
		t.Errorf("usage = %+v, want total_tokens 5", usage)
	}
}

// GMI Cloud lists namespaced model IDs. They are listed under the gmi provider prefix, which
// matches the gmi/... rows in the Bifrost pricing datasheet.
func TestGMIListModelsKeepsNamespace(t *testing.T) {
	provider, _ := newMockGMI(t, map[string]http.HandlerFunc{
		"GET /v1/models": jsonResponse(`{"object":"list","data":[{"id":"deepseek-ai/DeepSeek-V4-Flash","object":"model","created":0,"owned_by":"public"},{"id":"zai-org/GLM-5.2-FP8","object":"model","created":0,"owned_by":"public"}]}`),
	})

	resp, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.GMI})
	if err != nil {
		t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
	}
	ids := map[string]bool{}
	for _, model := range resp.Data {
		ids[model.ID] = true
	}
	for _, want := range []string{"gmi/deepseek-ai/DeepSeek-V4-Flash", "gmi/zai-org/GLM-5.2-FP8"} {
		if !ids[want] {
			t.Errorf("model %q missing from list: %v", want, ids)
		}
	}
}

// An upstream 401 must come back as a Bifrost error carrying the status code and message.
func TestGMIChatSurfacesAuthError(t *testing.T) {
	provider, _ := newMockGMI(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid API key","type":"invalid_request_error"}}`))
		},
	})

	_, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
	if err == nil {
		t.Fatal("expected an error for a 401 response")
	}
	if err.StatusCode == nil || *err.StatusCode != http.StatusUnauthorized {
		t.Errorf("status code = %v, want 401", err.StatusCode)
	}
	if err.Error == nil || err.Error.Message != "Invalid API key" {
		t.Errorf("error = %+v, want message Invalid API key", err.Error)
	}
}

// TestGMIUnsupportedOperations checks that text completions and embeddings return
// unsupported_operation without calling the upstream API.
func TestGMIUnsupportedOperations(t *testing.T) {
	provider, captured := newMockGMI(t, nil)
	prompt := "hi"
	textRequest := &schemas.BifrostTextCompletionRequest{Provider: schemas.GMI, Model: testModel, Input: &schemas.TextCompletionInput{PromptStr: &prompt}}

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
		Provider: schemas.GMI,
		Model:    testModel,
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
