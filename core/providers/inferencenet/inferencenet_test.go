package inferencenet_test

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
	"github.com/maximhq/bifrost/core/providers/inferencenet"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestInferenceNet runs the shared live scenario suite against the Inference.net API. It is skipped when
// INFERENCE_API_KEY is not set.
func TestInferenceNet(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("INFERENCE_API_KEY")) == "" {
		t.Skip("Skipping Inference.net tests because INFERENCE_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.InferenceNet,
		ChatModel:      "deepseek-v4.1-flash-1017",
		ReasoningModel: "glm-5.3-flash",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false,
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
			Reasoning:             true,
		},
	}

	t.Run("InferenceNetTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method string
	path   string
	auth   string
}

func newMockInferenceNet(t *testing.T, handlers map[string]http.HandlerFunc) (*inferencenet.InferenceNetProvider, func() []capturedRequest) {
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

	provider, err := inferencenet.NewInferenceNetProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewInferenceNetProvider: %v", err)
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
		Provider: schemas.InferenceNet,
		Model:    "moonshotai/kimi-k3.1-pro",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"moonshotai/kimi-k3.1-pro","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning_content":"thinking"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"completion_tokens_details":{"reasoning_tokens":1}}}`

// TestInferenceNetDefaultBaseURL checks that the constructor fills in Inference.net's base URL
// when the config leaves it empty.
func TestInferenceNetDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	provider, err := inferencenet.NewInferenceNetProvider(config, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewInferenceNetProvider: %v", err)
	}
	if config.NetworkConfig.BaseURL != "https://api.inference.net" {
		t.Fatalf("BaseURL = %q, want https://api.inference.net", config.NetworkConfig.BaseURL)
	}
	if provider.GetProviderKey() != schemas.InferenceNet {
		t.Fatalf("GetProviderKey() = %q, want %q", provider.GetProviderKey(), schemas.InferenceNet)
	}
}

// TestInferenceNetRequestPaths verifies the upstream path and Bearer header for every supported operation.
func TestInferenceNetRequestPaths(t *testing.T) {
	tests := []struct {
		name     string
		wantCall string
		run      func(t *testing.T, provider *inferencenet.InferenceNetProvider)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *inferencenet.InferenceNetProvider) {
				if _, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "Responses",
			wantCall: "POST /v1/chat/completions",
			run: func(t *testing.T, provider *inferencenet.InferenceNetProvider) {
				resp, err := provider.Responses(testContext(t), testKey(), &schemas.BifrostResponsesRequest{
					Provider: schemas.InferenceNet,
					Model:    "moonshotai/kimi-k3.1-pro",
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
			run: func(t *testing.T, provider *inferencenet.InferenceNetProvider) {
				resp, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.InferenceNet})
				if err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Data) != 1 || resp.Data[0].ID != "inferencenet/moonshotai/kimi-k3.1-pro" {
					t.Fatalf("unexpected ListModels response: %#v", resp)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, captured := newMockInferenceNet(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": jsonResponse(chatBody),
				"GET /v1/models":            jsonResponse(`{"object":"list","data":[{"id":"moonshotai/kimi-k3.1-pro","object":"model","created":0,"owned_by":"inference-net"}]}`),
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

// TestInferenceNetChatMapsReasoningContent checks that reasoning_content in a non-streaming chat
// response is mapped to the message's Reasoning field.
func TestInferenceNetChatMapsReasoningContent(t *testing.T) {
	provider, _ := newMockInferenceNet(t, map[string]http.HandlerFunc{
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
}

// TestInferenceNetChatStreamMapsReasoning verifies SSE streaming parses content and reasoning_content.
func TestInferenceNetChatStreamMapsReasoning(t *testing.T) {
	provider, _ := newMockInferenceNet(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": sseResponse(
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"moonshotai/kimi-k3.1-pro","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"}}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"moonshotai/kimi-k3.1-pro","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"moonshotai/kimi-k3.1-pro","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n",
			"data: [DONE]\n\n",
		),
	})

	stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
	if bifrostErr != nil {
		t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
	}

	var reasoning, content strings.Builder
	for chunk := range stream {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
		}
		if chunk.BifrostChatResponse == nil {
			continue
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
}

// TestInferenceNetUnsupportedOperations checks that unsupported endpoints return unsupported_operation
// without making upstream requests.
func TestInferenceNetUnsupportedOperations(t *testing.T) {
	provider, captured := newMockInferenceNet(t, nil)
	prompt := "hi"
	textReq := &schemas.BifrostTextCompletionRequest{Provider: schemas.InferenceNet, Model: "moonshotai/kimi-k3.1-pro", Input: &schemas.TextCompletionInput{PromptStr: &prompt}}

	_, err := provider.TextCompletion(testContext(t), testKey(), textReq)
	if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Errorf("TextCompletion error = %+v, want unsupported_operation", err)
	}
	_, err = provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), textReq)
	if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Errorf("TextCompletionStream error = %+v, want unsupported_operation", err)
	}
	_, err = provider.Embedding(testContext(t), testKey(), &schemas.BifrostEmbeddingRequest{Provider: schemas.InferenceNet, Model: "moonshotai/kimi-k3.1-pro"})
	if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Errorf("Embedding error = %+v, want unsupported_operation", err)
	}
	if reqs := captured(); len(reqs) != 0 {
		t.Errorf("unsupported operations must not call upstream, got %d requests", len(reqs))
	}
}

// TestInferenceNetResponsesRejectsStatefulContinuations checks that stateful continuation requests
// fail fast with a 400 error instead of silently dropping previous_response_id or conversation on chat fallback.
func TestInferenceNetResponsesRejectsStatefulContinuations(t *testing.T) {
	tests := []struct {
		name      string
		params    *schemas.ResponsesParameters
		wantField string
	}{
		{
			name:      "previous_response_id",
			params:    &schemas.ResponsesParameters{PreviousResponseID: schemas.Ptr("resp_prev_123")},
			wantField: "previous_response_id",
		},
		{
			name: "conversation_string",
			params: &schemas.ResponsesParameters{
				Conversation: &schemas.ResponsesResponseConversation{
					ResponsesResponseConversationStr: schemas.Ptr("conv_123"),
				},
			},
			wantField: "conversation",
		},
		{
			name: "conversation_struct",
			params: &schemas.ResponsesParameters{
				Conversation: &schemas.ResponsesResponseConversation{
					ResponsesResponseConversationStruct: &schemas.ResponsesResponseConversationStruct{ID: "conv_456"},
				},
			},
			wantField: "conversation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, captured := newMockInferenceNet(t, nil)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.InferenceNet,
				Model:    "moonshotai/kimi-k3.1-pro",
				Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("follow up")},
				Params:   tt.params,
			}

			_, err := provider.Responses(testContext(t), testKey(), req)
			if err == nil || err.StatusCode == nil || *err.StatusCode != 400 || err.Error == nil || !strings.Contains(err.Error.Message, tt.wantField) {
				t.Errorf("Responses error = %+v, want 400 mentioning %s", err, tt.wantField)
			}
			if err != nil && err.ExtraFields.RequestType != schemas.ResponsesRequest {
				t.Errorf("Responses RequestType = %q, want %q", err.ExtraFields.RequestType, schemas.ResponsesRequest)
			}

			_, err = provider.ResponsesStream(testContext(t), passThroughPostHook, nil, testKey(), req)
			if err == nil || err.StatusCode == nil || *err.StatusCode != 400 || err.Error == nil || !strings.Contains(err.Error.Message, tt.wantField) {
				t.Errorf("ResponsesStream error = %+v, want 400 mentioning %s", err, tt.wantField)
			}
			if err != nil && err.ExtraFields.RequestType != schemas.ResponsesStreamRequest {
				t.Errorf("ResponsesStream RequestType = %q, want %q", err.ExtraFields.RequestType, schemas.ResponsesStreamRequest)
			}

			if reqs := captured(); len(reqs) != 0 {
				t.Errorf("rejected %s must not call upstream, got %d requests", tt.wantField, len(reqs))
			}
		})
	}
}

// TestInferenceNetResponsesStatelessAllowsFallback checks that a stateless Responses request
// without previous_response_id or conversation converts cleanly through chat completions.
func TestInferenceNetResponsesStatelessAllowsFallback(t *testing.T) {
	provider, captured := newMockInferenceNet(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": jsonResponse(chatBody),
	})

	resp, err := provider.Responses(testContext(t), testKey(), &schemas.BifrostResponsesRequest{
		Provider: schemas.InferenceNet,
		Model:    "moonshotai/kimi-k3.1-pro",
		Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hello")},
		Params:   &schemas.ResponsesParameters{},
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
	if reqs := captured(); len(reqs) != 1 || reqs[0].path != "/v1/chat/completions" {
		t.Errorf("expected 1 POST /v1/chat/completions request, got %+v", reqs)
	}
}
