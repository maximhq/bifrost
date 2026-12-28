package alchemy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/alchemy"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestAlchemy runs the shared live scenario suite against the Alchemy Inference API.
// It is skipped when ALCHEMY_API_KEY is not set.
func TestAlchemy(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("ALCHEMY_API_KEY")) == "" {
		t.Skip("Skipping Alchemy tests because ALCHEMY_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:           schemas.Alchemy,
		TextModel:          "zai-org/GLM-5.3",
		ChatModel:          "zai-org/GLM-5.3",
		VisionModel:        "moonshotai/Kimi-K3.1-Pro",
		ReasoningModel:     "zai-org/GLM-5.3",
		TranscriptionModel: "openai/whisper-large-v3-turbo",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        true,
			TextCompletionStream:  true,
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			ImageURL:              true,
			ImageBase64:           true,
			MultipleImages:        true,
			CompleteEnd2End:       true,
			StructuredOutputs:     true,
			Reasoning:             true,
			Transcription:         true,
			TranscriptionStream:   false,
			Embedding:             false,
			SpeechSynthesis:       false,
			SpeechSynthesisStream: false,
			ImageGeneration:       false,
			ImageGenerationStream: false,
			ImageEdit:             false,
			ImageEditStream:       false,
			ImageVariation:        false,
			VideoGeneration:       false,
			BatchCreate:           false,
			FileUpload:            false,
			CountTokens:           false,
			Rerank:                false,
			ListModels:            true,
			ResponsesLifecycle:    false,
		},
	}

	t.Run("AlchemyTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method      string
	path        string
	rawPath     string
	auth        string
	contentType string
	bodyBytes   []byte
	bodyJSON    map[string]any
}

// newMockAlchemy starts a server recording each request and replying with the handler registered
// for "METHOD /path" (or a fallback handler when set under "*").
func newMockAlchemy(t *testing.T, handlers map[string]http.HandlerFunc) (*alchemy.AlchemyProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		if len(raw) > 0 && strings.Contains(r.Header.Get("Content-Type"), "application/json") {
			_ = json.Unmarshal(raw, &decoded)
		}
		mu.Lock()
		captured = append(captured, capturedRequest{
			method:      r.Method,
			path:        r.URL.Path,
			rawPath:     r.URL.EscapedPath(),
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			bodyBytes:   raw,
			bodyJSON:    decoded,
		})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		if handler, ok := handlers["*"]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := alchemy.NewAlchemyProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewAlchemyProvider: %v", err)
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
	return schemas.Key{Value: *schemas.NewSecretVar("alch_test_key"), Models: []string{"*"}}
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const (
	alchemyChatBody       = `{"id":"chatcmpl-3f2a9c1e7b4d4e0a9c8b6d5e4f3a2b1c","object":"chat.completion","created":1793393094,"model":"zai-org/GLM-5.3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning_content":"step 1","reasoning":"step 1"}}],"usage":{"prompt_tokens":9,"completion_tokens":10,"total_tokens":19,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":5}}}`
	alchemyCompletionBody = `{"id":"cmpl-4a5b6c7d8e9f40a1b2c3d4e5f6a7b8c9","object":"text_completion","created":1793393094,"model":"zai-org/GLM-5.3","choices":[{"index":0,"text":" there was a GPU.","finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":5,"total_tokens":9}}`
	alchemyResponseBody   = `{"id":"resp_9b1c2d3e4f5a46b7a8c9d0e1f2a3b4c5","object":"response","status":"completed","model":"zai-org/GLM-5.3","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello!"}]}],"usage":{"input_tokens":9,"output_tokens":10,"total_tokens":19,"input_tokens_details":{"cached_tokens":0}}}`
	alchemyDecisionBody   = `{"model":"alchemy/systemone-v1","answers":{"large":{"type":"noul","noul":0.92},"tier":{"type":"choice","choice":"enterprise","confidence":0.88,"probabilities":{"starter":0.12,"enterprise":0.88}},"quality":{"type":"score","score":2.4,"probabilities":{"0":0.1,"1":0.2,"2":0.4,"3":0.3}}},"usage":{"input_tokens":42,"output_tokens":0,"input_tokens_details":{"cached_tokens":18}}}`
)

func TestAlchemyDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	if _, err := alchemy.NewAlchemyProvider(config, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewAlchemyProvider: %v", err)
	}
	if config.NetworkConfig.BaseURL != "https://api.inference.alchemy.com" {
		t.Fatalf("BaseURL = %q, want https://api.inference.alchemy.com", config.NetworkConfig.BaseURL)
	}

	custom := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "https://custom.inference.alchemy.com/"},
	}
	if _, err := alchemy.NewAlchemyProvider(custom, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewAlchemyProvider custom: %v", err)
	}
	if custom.NetworkConfig.BaseURL != "https://custom.inference.alchemy.com" {
		t.Fatalf("custom BaseURL = %q, want trailing slash trimmed", custom.NetworkConfig.BaseURL)
	}
}

// The limits are read from Alchemy's own model fields, so an aliased entry (named after the
// alias) still gets them, context_window from the OpenAI shape keeps precedence, and a model
// without the fields gets none.
func TestAlchemyListModelsLimitsFollowAliasesAndPrecedence(t *testing.T) {
	provider, _ := newMockAlchemy(t, map[string]http.HandlerFunc{
		"GET /v1/models": jsonResponse(`{"object":"list","data":[` +
			`{"id":"zai-org/GLM-5.3","object":"model","owned_by":"alchemy","max_context":262144,"max_output":32768},` +
			`{"id":"moonshotai/Kimi-K3.1-Pro","object":"model","owned_by":"alchemy","context_window":131072,"max_context":262144,"max_output":65536},` +
			`{"id":"deepseek-ai/DeepSeek-V4.1-Flash-1017","object":"model","owned_by":"alchemy"}]}`),
	})
	key := testKey()
	key.Aliases = schemas.KeyAliases{"glm": {ModelID: "zai-org/GLM-5.3"}}

	resp, err := provider.ListModels(testContext(t), []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.Alchemy})
	if err != nil {
		t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
	}
	byID := map[string]schemas.Model{}
	for _, model := range resp.Data {
		byID[model.ID] = model
	}
	intOf := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	for id, want := range map[string][2]any{
		"alchemy/glm":                                  {262144, 32768},
		"alchemy/moonshotai/Kimi-K3.1-Pro":             {131072, 65536},
		"alchemy/deepseek-ai/DeepSeek-V4.1-Flash-1017": {nil, nil},
	} {
		model, ok := byID[id]
		if !ok {
			t.Errorf("%s missing from %+v", id, resp.Data)
			continue
		}
		if got := intOf(model.ContextLength); got != want[0] {
			t.Errorf("%s ContextLength = %v, want %v", id, got, want[0])
		}
		if got := intOf(model.MaxOutputTokens); got != want[1] {
			t.Errorf("%s MaxOutputTokens = %v, want %v", id, got, want[1])
		}
	}
}

func TestAlchemyListModelsUpstreamError(t *testing.T) {
	provider, _ := newMockAlchemy(t, map[string]http.HandlerFunc{
		"GET /v1/models": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
		},
	})
	_, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.Alchemy})
	if err == nil {
		t.Fatal("expected an error for a 401 from /v1/models")
	}
	if err.StatusCode == nil || *err.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %v, want 401", err.StatusCode)
	}
	if msg := llmtests.GetErrorMessage(err); !strings.Contains(msg, "invalid api key") {
		t.Errorf("error message = %q, want the upstream message", msg)
	}
}

func TestAlchemyListModelsAndRetrieveWithSlash(t *testing.T) {
	provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
		"GET /v1/models":                 jsonResponse(`{"object":"list","data":[{"id":"zai-org/GLM-5.3","object":"model","created":0,"owned_by":"alchemy","max_context":262144,"max_output":32768,"availability":"available"}]}`),
		"GET /v1/models/zai-org/GLM-5.3": jsonResponse(`{"id":"zai-org/GLM-5.3","object":"model","created":0,"owned_by":"alchemy","max_context":262144,"max_output":32768,"availability":"available"}`),
	})

	listResp, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.Alchemy})
	if err != nil {
		t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
	}
	if len(listResp.Data) != 1 || listResp.Data[0].ID != "alchemy/zai-org/GLM-5.3" {
		t.Fatalf("unexpected ListModels data: %+v", listResp.Data)
	}
	if listResp.Data[0].ContextLength == nil || *listResp.Data[0].ContextLength != 262144 {
		t.Errorf("ContextLength = %v, want 262144", listResp.Data[0].ContextLength)
	}
	if listResp.Data[0].MaxOutputTokens == nil || *listResp.Data[0].MaxOutputTokens != 32768 {
		t.Errorf("MaxOutputTokens = %v, want 32768", listResp.Data[0].MaxOutputTokens)
	}

	retrieveResp, err := provider.ModelRetrieve(testContext(t), testKey(), &schemas.BifrostModelRetrieveRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
	})
	if err != nil {
		t.Fatalf("ModelRetrieve: %v", llmtests.GetErrorMessage(err))
	}
	if retrieveResp.ID != "alchemy/zai-org/GLM-5.3" {
		t.Errorf("ModelRetrieve ID = %q, want alchemy/zai-org/GLM-5.3", retrieveResp.ID)
	}
	if retrieveResp.ContextLength == nil || *retrieveResp.ContextLength != 262144 {
		t.Errorf("ModelRetrieve ContextLength = %v, want 262144", retrieveResp.ContextLength)
	}
	if retrieveResp.MaxOutputTokens == nil || *retrieveResp.MaxOutputTokens != 32768 {
		t.Errorf("ModelRetrieve MaxOutputTokens = %v, want 32768", retrieveResp.MaxOutputTokens)
	}

	reqs := captured()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	if reqs[0].method != http.MethodGet || reqs[0].path != "/v1/models" || reqs[0].auth != "Bearer alch_test_key" {
		t.Errorf("unexpected ListModels request: %+v", reqs[0])
	}
	if reqs[1].method != http.MethodGet || reqs[1].path != "/v1/models/zai-org/GLM-5.3" || reqs[1].auth != "Bearer alch_test_key" {
		t.Errorf("unexpected ModelRetrieve request: %+v", reqs[1])
	}

	// Reject path traversal segments in model retrieve.
	if _, badErr := provider.ModelRetrieve(testContext(t), testKey(), &schemas.BifrostModelRetrieveRequest{
		Provider: schemas.Alchemy,
		Model:    "../secret",
	}); badErr == nil || badErr.StatusCode == nil || *badErr.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for path traversal model ID, got %+v", badErr)
	}
}

func TestAlchemyChatSyncAndStream(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": jsonResponse(alchemyChatBody),
		})
		req := chatRequest()
		req.Params = &schemas.ChatParameters{
			MaxCompletionTokens: schemas.Ptr(256),
			PromptCacheKey:      schemas.Ptr("conv_8f14e45f"),
			Reasoning:           &schemas.ChatReasoning{Effort: schemas.Ptr(schemas.ReasoningEffortMax)},
			ExtraParams: map[string]any{
				"chat_template_kwargs": map[string]any{"thinking": true},
				"max_tokens":           128, // must not be sent alongside max_completion_tokens
			},
		}

		resp, err := provider.ChatCompletion(testContext(t), testKey(), req)
		if err != nil {
			t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
		}
		msg := resp.Choices[0].ChatNonStreamResponseChoice.Message
		if msg.ChatAssistantMessage == nil || msg.ChatAssistantMessage.Reasoning == nil || *msg.ChatAssistantMessage.Reasoning != "step 1" {
			t.Fatalf("expected reasoning 'step 1', got %+v", msg.ChatAssistantMessage)
		}

		reqs := captured()
		if len(reqs) != 1 || reqs[0].path != "/v1/chat/completions" || reqs[0].auth != "Bearer alch_test_key" {
			t.Fatalf("unexpected request: %+v", reqs)
		}
		body := reqs[0].bodyJSON
		if body["max_completion_tokens"] != float64(256) {
			t.Errorf("max_completion_tokens = %v, want 256", body["max_completion_tokens"])
		}
		if _, hasMaxTokens := body["max_tokens"]; hasMaxTokens {
			t.Errorf("max_tokens must not be sent when max_completion_tokens is set: %v", body)
		}
		if body["prompt_cache_key"] != "conv_8f14e45f" {
			t.Errorf("prompt_cache_key = %v, want conv_8f14e45f", body["prompt_cache_key"])
		}
		if body["reasoning_effort"] != "max" {
			t.Errorf("reasoning_effort = %v, want max", body["reasoning_effort"])
		}
		if _, ok := body["chat_template_kwargs"]; !ok {
			t.Errorf("chat_template_kwargs missing from request body: %v", body)
		}
	})

	t.Run("stream with usage chunk", func(t *testing.T) {
		provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": sseResponse(
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"zai-org/GLM-5.3","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think ","reasoning":"think "}}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"zai-org/GLM-5.3","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"zai-org/GLM-5.3","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":3}}}`+"\n\n",
				"data: [DONE]\n\n",
			),
		})

		stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
		}

		var reasoning, content strings.Builder
		var finalUsage *schemas.BifrostLLMUsage
		for chunk := range stream {
			if chunk.BifrostError != nil {
				t.Fatalf("stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
			}
			if chunk.BifrostChatResponse == nil {
				continue
			}
			if chunk.BifrostChatResponse.Usage != nil {
				finalUsage = chunk.BifrostChatResponse.Usage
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
		if reasoning.String() != "think " || content.String() != "done" {
			t.Fatalf("reasoning=%q content=%q, want 'think ' and 'done'", reasoning.String(), content.String())
		}
		if finalUsage == nil || finalUsage.PromptTokens != 9 || finalUsage.CompletionTokens != 4 || finalUsage.TotalTokens != 13 {
			t.Fatalf("unexpected final usage: %+v", finalUsage)
		}

		reqs := captured()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 request, got %d", len(reqs))
		}
		streamOpts, _ := reqs[0].bodyJSON["stream_options"].(map[string]any)
		if streamOpts["include_usage"] != true {
			t.Errorf("stream_options.include_usage = %v, want true", streamOpts["include_usage"])
		}
	})
}

func TestAlchemyTextCompletion(t *testing.T) {
	provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
		"POST /v1/completions": jsonResponse(alchemyCompletionBody),
	})

	// Reject prompt array before calling upstream (sync + stream).
	arrayReq := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
		Input:    &schemas.TextCompletionInput{PromptArray: []string{"first", "second"}},
	}
	for _, run := range []struct {
		name string
		fn   func() *schemas.BifrostError
	}{
		{"sync", func() *schemas.BifrostError {
			_, err := provider.TextCompletion(testContext(t), testKey(), arrayReq)
			return err
		}},
		{"stream", func() *schemas.BifrostError {
			_, err := provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), arrayReq)
			return err
		}},
	} {
		err := run.fn()
		if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusBadRequest {
			t.Fatalf("TextCompletion(%s) prompt array: want 400, got %+v", run.name, err)
		}
		if err.Error == nil || err.Error.Type == nil || *err.Error.Type != "invalid_request_error" {
			t.Errorf("TextCompletion(%s) prompt array: want invalid_request_error, got %+v", run.name, err.Error)
		}
	}
	if len(captured()) != 0 {
		t.Fatalf("rejected prompt array requests must not hit upstream, got %d calls", len(captured()))
	}

	// Single string prompt succeeds and forwards prompt_cache_key.
	prompt := "Once upon a time"
	resp, err := provider.TextCompletion(testContext(t), testKey(), &schemas.BifrostTextCompletionRequest{
		Provider: schemas.Alchemy,
		Model:    "zai-org/GLM-5.3",
		Input:    &schemas.TextCompletionInput{PromptStr: &prompt},
		Params: &schemas.TextCompletionParameters{
			MaxTokens:   schemas.Ptr(32),
			ExtraParams: map[string]any{"prompt_cache_key": "pc_123"},
		},
	})
	if err != nil {
		t.Fatalf("TextCompletion: %v", llmtests.GetErrorMessage(err))
	}
	if resp == nil || len(resp.Choices) != 1 || resp.Choices[0].TextCompletionResponseChoice == nil || *resp.Choices[0].TextCompletionResponseChoice.Text != " there was a GPU." {
		t.Fatalf("unexpected text completion response: %+v", resp)
	}
	reqs := captured()
	if len(reqs) != 1 || reqs[0].path != "/v1/completions" || reqs[0].bodyJSON["prompt_cache_key"] != "pc_123" {
		t.Fatalf("unexpected upstream completion request: %+v", reqs)
	}
}

func TestAlchemyResponsesStatelessAndValidations(t *testing.T) {
	t.Run("forces store false on sync and stream", func(t *testing.T) {
		provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
			"POST /v1/responses": func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
					sseResponse(
						`event: response.output_text.delta`+"\n"+`data: {"type":"response.output_text.delta","delta":"Hello!"}`+"\n\n",
						`event: response.completed`+"\n"+`data: {"type":"response.completed","response":`+alchemyResponseBody+`}`+"\n\n",
					)(w, r)
					return
				}
				jsonResponse(alchemyResponseBody)(w, r)
			},
		})

		// Even when caller asks for store:true or omits store, Alchemy always sends store:false.
		syncReq := &schemas.BifrostResponsesRequest{
			Provider: schemas.Alchemy,
			Model:    "zai-org/GLM-5.3",
			Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
			Params: &schemas.ResponsesParameters{
				Store: schemas.Ptr(true),
				Tools: []schemas.ResponsesTool{{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{},
				}},
			},
		}
		resp, err := provider.Responses(testContext(t), testKey(), syncReq)
		if err != nil {
			t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
		}
		if resp == nil || len(resp.Output) == 0 {
			t.Fatalf("expected responses output, got %+v", resp)
		}

		// Function tools passed in extra params pass validation and reach Alchemy.
		streamReq := &schemas.BifrostResponsesRequest{
			Provider: schemas.Alchemy,
			Model:    "zai-org/GLM-5.3",
			Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
			Params: &schemas.ResponsesParameters{ExtraParams: map[string]any{
				"tools": []any{map[string]any{"type": "function", "name": "get_time", "parameters": map[string]any{"type": "object"}}},
			}},
		}
		stream, sErr := provider.ResponsesStream(testContext(t), passThroughPostHook, nil, testKey(), streamReq)
		if sErr != nil {
			t.Fatalf("ResponsesStream: %v", llmtests.GetErrorMessage(sErr))
		}
		for chunk := range stream {
			if chunk.BifrostError != nil {
				t.Fatalf("stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
			}
		}

		reqs := captured()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 requests, got %d", len(reqs))
		}
		for i, req := range reqs {
			if req.path != "/v1/responses" || req.auth != "Bearer alch_test_key" {
				t.Errorf("req[%d] unexpected path/auth: %s %s", i, req.path, req.auth)
			}
			storeVal, exists := req.bodyJSON["store"]
			if !exists || storeVal != false {
				t.Errorf("req[%d] store = %v (exists=%v), want false", i, storeVal, exists)
			}
		}
		if tools, ok := reqs[1].bodyJSON["tools"].([]any); !ok || len(tools) != 1 {
			t.Errorf("stream request tools = %v, want the extra-params function tool", reqs[1].bodyJSON["tools"])
		}
	})

	t.Run("rejects previous_response_id, conversation, and hosted tools", func(t *testing.T) {
		provider, captured := newMockAlchemy(t, nil)

		cases := []struct {
			name    string
			params  *schemas.ResponsesParameters
			wantErr string
		}{
			{
				name:    "previous_response_id",
				params:  &schemas.ResponsesParameters{PreviousResponseID: schemas.Ptr("resp_abc")},
				wantErr: "previous_response_id",
			},
			{
				name:    "conversation string",
				params:  &schemas.ResponsesParameters{Conversation: &schemas.ResponsesResponseConversation{ResponsesResponseConversationStr: schemas.Ptr("conv_1")}},
				wantErr: "conversation",
			},
			{
				name:    "conversation object",
				params:  &schemas.ResponsesParameters{Conversation: &schemas.ResponsesResponseConversation{ResponsesResponseConversationStruct: &schemas.ResponsesResponseConversationStruct{ID: "conv_2"}}},
				wantErr: "conversation",
			},
			{
				name: "hosted web_search tool",
				params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
				},
				wantErr: "only function tools",
			},
			{
				name: "hosted tool in extra params",
				params: &schemas.ResponsesParameters{ExtraParams: map[string]any{
					"tools": []any{
						map[string]any{"type": "function", "name": "get_weather"},
						map[string]any{"type": "web_search"},
					},
				}},
				wantErr: "only function tools",
			},
			{
				name: "typed hosted tool in extra params",
				params: &schemas.ResponsesParameters{ExtraParams: map[string]any{
					"tools": []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
				}},
				wantErr: "only function tools",
			},
			{
				name:    "extra params tools that are not an array",
				params:  &schemas.ResponsesParameters{ExtraParams: map[string]any{"tools": "web_search"}},
				wantErr: "must be an array of function tools",
			},
		}

		for _, tc := range cases {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Alchemy,
				Model:    "zai-org/GLM-5.3",
				Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
				Params:   tc.params,
			}
			for _, stream := range []bool{false, true} {
				var bifrostErr *schemas.BifrostError
				if stream {
					_, bifrostErr = provider.ResponsesStream(testContext(t), passThroughPostHook, nil, testKey(), req)
				} else {
					_, bifrostErr = provider.Responses(testContext(t), testKey(), req)
				}
				if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
					t.Errorf("%s (stream=%v): want 400, got %+v", tc.name, stream, bifrostErr)
					continue
				}
				if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, tc.wantErr) {
					t.Errorf("%s (stream=%v): error %+v does not mention %q", tc.name, stream, bifrostErr.Error, tc.wantErr)
				}
			}
		}

		if len(captured()) != 0 {
			t.Fatalf("rejected Responses requests must not reach upstream, got %d", len(captured()))
		}
		// Alchemy does not support Responses lifecycle ops (retrieve/delete/cancel/input_items).
		if _, ok := any(provider).(schemas.ResponsesLifecycleProvider); ok {
			t.Fatal("AlchemyProvider must not implement ResponsesLifecycleProvider")
		}
	})
}

func TestAlchemyTranscription(t *testing.T) {
	provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
		"POST /v1/audio/transcriptions": jsonResponse(`{"text":"Hello Alchemy","usage":{"type":"duration","seconds":4}}`),
	})

	resp, err := provider.Transcription(testContext(t), testKey(), &schemas.BifrostTranscriptionRequest{
		Provider: schemas.Alchemy,
		Model:    "openai/whisper-large-v3-turbo",
		Input: &schemas.TranscriptionInput{
			File:     []byte("RIFF....WAVEfmt "),
			Filename: "sample.wav",
		},
	})
	if err != nil {
		t.Fatalf("Transcription: %v", llmtests.GetErrorMessage(err))
	}
	if resp == nil || resp.Text != "Hello Alchemy" {
		t.Fatalf("unexpected transcription response: %+v", resp)
	}
	reqs := captured()
	if len(reqs) != 1 || reqs[0].method != http.MethodPost || reqs[0].path != "/v1/audio/transcriptions" || reqs[0].auth != "Bearer alch_test_key" {
		t.Fatalf("unexpected transcription request: %+v", reqs)
	}
	if !strings.HasPrefix(reqs[0].contentType, "multipart/form-data;") {
		t.Errorf("Content-Type = %q, want multipart/form-data", reqs[0].contentType)
	}
	if !strings.Contains(string(reqs[0].bodyBytes), "openai/whisper-large-v3-turbo") {
		t.Errorf("multipart body missing model field")
	}

	// TranscriptionStream must return unsupported_operation without calling upstream.
	_, sErr := provider.TranscriptionStream(testContext(t), passThroughPostHook, nil, testKey(), &schemas.BifrostTranscriptionRequest{
		Provider: schemas.Alchemy,
		Model:    "openai/whisper-large-v3-turbo",
		Input:    &schemas.TranscriptionInput{File: []byte("wav")},
	})
	if sErr == nil || sErr.Error == nil || sErr.Error.Code == nil || *sErr.Error.Code != "unsupported_operation" {
		t.Errorf("TranscriptionStream error = %+v, want unsupported_operation", sErr)
	}
	if len(captured()) != 1 {
		t.Errorf("TranscriptionStream must not call upstream, total calls = %d", len(captured()))
	}
}

func alchemyDecisionQuestions() []schemas.DecisionQuestion {
	return []schemas.DecisionQuestion{
		{
			Type:         schemas.DecisionTypePredicate,
			Name:         schemas.Ptr("large"),
			Instructions: schemas.NewDecisionText("Is the invoice total above 1000?"),
		},
		{
			Type:         schemas.DecisionTypeChoice,
			Name:         schemas.Ptr("tier"),
			Instructions: schemas.NewDecisionText("Customer tier"),
			Choices: []schemas.DecisionChoice{
				{Value: schemas.DecisionScalar{Str: schemas.Ptr("starter")}, Description: schemas.NewDecisionText("Small plan")},
				{Value: schemas.DecisionScalar{Str: schemas.Ptr("enterprise")}, Description: schemas.NewDecisionText("Enterprise plan")},
			},
		},
		{
			Type:         schemas.DecisionTypeScore,
			Name:         schemas.Ptr("quality"),
			Instructions: schemas.NewDecisionText("Rate clarity"),
			Levels: []schemas.DecisionLevel{
				{Label: "0", Description: schemas.NewDecisionText("Poor")},
				{Label: "1", Description: schemas.NewDecisionText("Fair")},
				{Label: "2", Description: schemas.NewDecisionText("Good")},
				{Label: "3", Description: schemas.NewDecisionText("Excellent")},
			},
		},
	}
}

func TestAlchemyDecisionRequestAndResponse(t *testing.T) {
	provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
		"POST /v1/systemone": jsonResponse(alchemyDecisionBody),
	})

	req := &schemas.BifrostDecisionRequest{
		Provider: schemas.Alchemy,
		Model:    "alchemy/systemone-v1",
		Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
			{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
				{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Invoice total is 1250.")},
				{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("https://example.com/invoice.png")},
				{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgo=")},
			}}},
		}},
		Questions: alchemyDecisionQuestions(),
	}

	resp, err := provider.Decision(testContext(t), testKey(), req)
	if err != nil {
		t.Fatalf("Decision: %v", llmtests.GetErrorMessage(err))
	}

	reqs := captured()
	if len(reqs) != 1 || reqs[0].method != http.MethodPost || reqs[0].path != "/v1/systemone" || reqs[0].auth != "Bearer alch_test_key" {
		t.Fatalf("unexpected decision request: %+v", reqs)
	}
	body := reqs[0].bodyJSON
	if body["model"] != "alchemy/systemone-v1" {
		t.Errorf("model = %v, want alchemy/systemone-v1", body["model"])
	}
	if streamVal, exists := body["stream"]; !exists || streamVal != false {
		t.Errorf("stream = %v (exists=%v), want false", streamVal, exists)
	}
	wantImages := []any{"https://example.com/invoice.png", "data:image/png;base64,iVBORw0KGgo="}
	if !reflect.DeepEqual(body["images"], wantImages) {
		t.Errorf("images = %#v, want %#v", body["images"], wantImages)
	}
	if _, ok := body["state"].([]any); !ok {
		t.Errorf("expected array state for message input, got %T (%#v)", body["state"], body["state"])
	}
	questions, ok := body["questions"].(map[string]any)
	if !ok || len(questions) != 3 {
		t.Fatalf("expected 3 named questions, got %#v", body["questions"])
	}
	if qLarge, _ := questions["large"].(map[string]any); qLarge["type"] != "noul" {
		t.Errorf("large question = %#v, want type noul", qLarge)
	}

	// Verify response mapping for noul, choice, score, and cached token usage.
	if len(resp.Answers) != 3 {
		t.Fatalf("expected 3 answers, got %d", len(resp.Answers))
	}
	if resp.Answers[0].Type != schemas.DecisionTypePredicate || resp.Answers[0].Probability == nil || *resp.Answers[0].Probability != 0.92 {
		t.Errorf("noul answer = %+v", resp.Answers[0])
	}
	if resp.Answers[1].Type != schemas.DecisionTypeChoice || resp.Answers[1].Choice == nil || resp.Answers[1].Choice.Str == nil || *resp.Answers[1].Choice.Str != "enterprise" {
		t.Errorf("choice answer = %+v", resp.Answers[1])
	}
	if resp.Answers[1].Confidence == nil || *resp.Answers[1].Confidence != 0.88 || len(resp.Answers[1].Probabilities) != 2 {
		t.Errorf("choice confidence/probabilities = %+v", resp.Answers[1])
	}
	if resp.Answers[2].Type != schemas.DecisionTypeScore || resp.Answers[2].Score == nil || *resp.Answers[2].Score != 2.4 || len(resp.Answers[2].Probabilities) != 4 {
		t.Errorf("score answer = %+v", resp.Answers[2])
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 42 || resp.Usage.CompletionTokens != 0 || resp.Usage.TotalTokens != 42 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if resp.Usage.PromptTokensDetails == nil || resp.Usage.PromptTokensDetails.CachedReadTokens != 18 {
		t.Errorf("cached tokens = %+v, want 18", resp.Usage.PromptTokensDetails)
	}
}

func TestAlchemyDecisionRejectsUnsupportedInputs(t *testing.T) {
	provider, captured := newMockAlchemy(t, nil)

	tooManyImages := slices.Repeat([]schemas.DecisionInputPart{
		{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("https://example.com/x.png")},
	}, 121)

	cases := []struct {
		name    string
		req     *schemas.BifrostDecisionRequest
		wantErr string
	}{
		{
			name: "empty input",
			req: &schemas.BifrostDecisionRequest{
				Provider:  schemas.Alchemy,
				Model:     "m",
				Questions: alchemyDecisionQuestions()[:1],
			},
			wantErr: "decision input is required",
		},
		{
			name: "image by reference",
			req: &schemas.BifrostDecisionRequest{
				Provider: schemas.Alchemy,
				Model:    "m",
				Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
					Role: "user",
					Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
						{Type: schemas.DecisionInputPartTypeImage, ID: schemas.Ptr("img1"), Data: schemas.DecisionData{File: []byte{0x89, 'P', 'N', 'G'}}},
					}},
				}}},
				Questions: alchemyDecisionQuestions()[:1],
			},
			wantErr: "image sent by reference",
		},
		{
			name: "121 images",
			req: &schemas.BifrostDecisionRequest{
				Provider: schemas.Alchemy,
				Model:    "m",
				Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
					Role:    "user",
					Content: schemas.DecisionInputContent{Parts: tooManyImages},
				}}},
				Questions: alchemyDecisionQuestions()[:1],
			},
			wantErr: "at most 120 per request",
		},
		{
			name: "box question",
			req: &schemas.BifrostDecisionRequest{
				Provider:  schemas.Alchemy,
				Model:     "m",
				Input:     schemas.DecisionInput{Text: schemas.Ptr("state")},
				Questions: []schemas.DecisionQuestion{{Type: schemas.DecisionTypeBox, Name: schemas.Ptr("b")}},
			},
			wantErr: "does not support",
		},
		{
			name: "score with 11 levels",
			req: &schemas.BifrostDecisionRequest{
				Provider: schemas.Alchemy,
				Model:    "m",
				Input:    schemas.DecisionInput{Text: schemas.Ptr("state")},
				Questions: []schemas.DecisionQuestion{{
					Type:   schemas.DecisionTypeScore,
					Name:   schemas.Ptr("s"),
					Levels: make([]schemas.DecisionLevel, 11),
				}},
			},
			wantErr: "accepts 1 to 10",
		},
		{
			name: "stream true in extra_params",
			req: &schemas.BifrostDecisionRequest{
				Provider:    schemas.Alchemy,
				Model:       "m",
				Input:       schemas.DecisionInput{Text: schemas.Ptr("state")},
				Questions:   alchemyDecisionQuestions()[:1],
				ExtraParams: map[string]any{"stream": true},
			},
			wantErr: "does not support streaming",
		},
		{
			name: "audio input part",
			req: &schemas.BifrostDecisionRequest{
				Provider: schemas.Alchemy,
				Model:    "m",
				Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
					Role:    "user",
					Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{{Type: "input_audio"}}},
				}}},
				Questions: alchemyDecisionQuestions()[:1],
			},
			wantErr: `"input_audio"`,
		},
	}

	for _, tc := range cases {
		// Passthrough on, so the stream extra param reaches the converter.
		ctx := testContext(t)
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
		_, err := provider.Decision(ctx, testKey(), tc.req)
		if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %+v", tc.name, err)
			continue
		}
		if err.Error == nil || err.Error.Type == nil || *err.Error.Type != "invalid_request_error" || err.ExtraFields.ErrorType != schemas.ErrorTypeCallerInvalidRequest {
			t.Errorf("%s: want caller invalid_request_error, got %+v / %q", tc.name, err.Error, err.ExtraFields.ErrorType)
		}
		if !strings.Contains(err.Error.Message, tc.wantErr) {
			t.Errorf("%s: error %q does not contain %q", tc.name, err.Error.Message, tc.wantErr)
		}
	}
	if len(captured()) != 0 {
		t.Fatalf("rejected decision requests must not hit upstream, got %d", len(captured()))
	}
}

func TestAlchemyDecisionNativeImagesFollowPassthrough(t *testing.T) {
	newRequest := func() *schemas.BifrostDecisionRequest {
		return &schemas.BifrostDecisionRequest{
			Provider: schemas.Alchemy,
			Model:    "alchemy/systemone-v1",
			Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
				{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
					{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Invoice total is 1250.")},
					{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("https://example.com/inline.png")},
				}}},
			}},
			Questions:   alchemyDecisionQuestions()[:1],
			ExtraParams: map[string]any{"images": []any{"https://example.com/native.png"}},
		}
	}

	cases := []struct {
		name        string
		passthrough bool
		wantImages  []any
	}{
		{name: "passthrough off keeps only inline images", wantImages: []any{"https://example.com/inline.png"}},
		{name: "passthrough on appends native images", passthrough: true, wantImages: []any{"https://example.com/inline.png", "https://example.com/native.png"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider, captured := newMockAlchemy(t, map[string]http.HandlerFunc{
				"POST /v1/systemone": jsonResponse(alchemyDecisionBody),
			})
			ctx := testContext(t)
			if tc.passthrough {
				ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			}
			if _, err := provider.Decision(ctx, testKey(), newRequest()); err != nil {
				t.Fatalf("Decision: %v", llmtests.GetErrorMessage(err))
			}
			reqs := captured()
			if len(reqs) != 1 {
				t.Fatalf("want 1 upstream request, got %d", len(reqs))
			}
			if got := reqs[0].bodyJSON["images"]; !reflect.DeepEqual(got, tc.wantImages) {
				t.Errorf("images = %#v, want %#v", got, tc.wantImages)
			}
		})
	}
}

func TestAlchemyErrorMapping402And429RetryAfter(t *testing.T) {
	t.Run("402 payment_required", func(t *testing.T) {
		provider, _ := newMockAlchemy(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("x-request-id", "req_0123456789abcdef0123456789abcdef")
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = fmt.Fprint(w, `{"error":{"message":"No credit is available.","type":"insufficient_quota","code":"payment_required"}}`)
			},
		})
		_, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
		if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("want 402 error, got %+v", err)
		}
		if err.Error == nil || err.Error.Type == nil || *err.Error.Type != "insufficient_quota" {
			t.Errorf("error type = %+v, want insufficient_quota", err.Error)
		}
		if err.Error.Code == nil || *err.Error.Code != "payment_required" {
			t.Errorf("error code = %+v, want payment_required", err.Error.Code)
		}
	})

	t.Run("429 rate_limit_error with Retry-After", func(t *testing.T) {
		provider, _ := newMockAlchemy(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"error":{"message":"Model capacity exhausted.","type":"rate_limit_error","code":"model_capacity_exhausted"}}`)
			},
		})
		_, err := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
		if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("want 429 error, got %+v", err)
		}
		if err.Error == nil || err.Error.Type == nil || *err.Error.Type != "rate_limit_error" {
			t.Errorf("error type = %+v, want rate_limit_error", err.Error)
		}
		if err.Error.Code == nil || *err.Error.Code != "model_capacity_exhausted" {
			t.Errorf("error code = %+v, want model_capacity_exhausted", err.Error.Code)
		}
		if err.ExtraFields.RetryAfter != 17000 {
			t.Errorf("RetryAfter = %d ms, want 17000", err.ExtraFields.RetryAfter)
		}
	})
}

// TestAlchemyUnaryRejectionIdleTimeout checks that a stalled unary error body ends at the stream idle timeout, before the request deadline.
func TestAlchemyUnaryRejectionIdleTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusBadRequest)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	provider, err := alchemy.NewAlchemyProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                    server.URL,
			AllowPrivateNetwork:        true,
			StreamIdleTimeoutInSeconds: 1,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatal(err)
	}

	// Stream the unary body without a context override. The provider's idle timeout
	// must interrupt the stalled read before the request deadline.
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(16))
	_, got := provider.ChatCompletion(ctx, testKey(), chatRequest())
	if got == nil || got.Error == nil || !errors.Is(got.Error.Error, providerUtils.ErrStreamIdleTimeout) || got.EffectiveHTTPStatus() != http.StatusGatewayTimeout {
		t.Fatalf("error = %v, want HTTP 504 with a stream idle timeout", got)
	}
}

func TestAlchemyUnsupportedOperations(t *testing.T) {
	provider, captured := newMockAlchemy(t, nil)
	ctx := testContext(t)
	key := testKey()
	keys := []schemas.Key{key}

	ops := []struct {
		name string
		call func() *schemas.BifrostError
	}{
		{"Embedding", func() *schemas.BifrostError { _, e := provider.Embedding(ctx, key, nil); return e }},
		{"Speech", func() *schemas.BifrostError { _, e := provider.Speech(ctx, key, nil); return e }},
		{"SpeechStream", func() *schemas.BifrostError {
			_, e := provider.SpeechStream(ctx, passThroughPostHook, nil, key, nil)
			return e
		}},
		{"TranscriptionStream", func() *schemas.BifrostError {
			_, e := provider.TranscriptionStream(ctx, passThroughPostHook, nil, key, nil)
			return e
		}},
		{"Rerank", func() *schemas.BifrostError { _, e := provider.Rerank(ctx, key, nil); return e }},
		{"OCR", func() *schemas.BifrostError { _, e := provider.OCR(ctx, key, nil); return e }},
		{"ImageGeneration", func() *schemas.BifrostError { _, e := provider.ImageGeneration(ctx, key, nil); return e }},
		{"ImageGenerationStream", func() *schemas.BifrostError {
			_, e := provider.ImageGenerationStream(ctx, passThroughPostHook, nil, key, nil)
			return e
		}},
		{"ImageEdit", func() *schemas.BifrostError { _, e := provider.ImageEdit(ctx, key, nil); return e }},
		{"ImageEditStream", func() *schemas.BifrostError {
			_, e := provider.ImageEditStream(ctx, passThroughPostHook, nil, key, nil)
			return e
		}},
		{"ImageVariation", func() *schemas.BifrostError { _, e := provider.ImageVariation(ctx, key, nil); return e }},
		{"VideoGeneration", func() *schemas.BifrostError { _, e := provider.VideoGeneration(ctx, key, nil); return e }},
		{"VideoRetrieve", func() *schemas.BifrostError { _, e := provider.VideoRetrieve(ctx, key, nil); return e }},
		{"VideoDownload", func() *schemas.BifrostError { _, e := provider.VideoDownload(ctx, key, nil); return e }},
		{"VideoDelete", func() *schemas.BifrostError { _, e := provider.VideoDelete(ctx, key, nil); return e }},
		{"VideoList", func() *schemas.BifrostError { _, e := provider.VideoList(ctx, key, nil); return e }},
		{"VideoEdit", func() *schemas.BifrostError { _, e := provider.VideoEdit(ctx, key, nil); return e }},
		{"VideoRemix", func() *schemas.BifrostError { _, e := provider.VideoRemix(ctx, key, nil); return e }},
		{"FileUpload", func() *schemas.BifrostError { _, e := provider.FileUpload(ctx, key, nil); return e }},
		{"FileList", func() *schemas.BifrostError { _, e := provider.FileList(ctx, keys, nil); return e }},
		{"FileRetrieve", func() *schemas.BifrostError { _, e := provider.FileRetrieve(ctx, keys, nil); return e }},
		{"FileDelete", func() *schemas.BifrostError { _, e := provider.FileDelete(ctx, keys, nil); return e }},
		{"FileContent", func() *schemas.BifrostError { _, e := provider.FileContent(ctx, keys, nil); return e }},
		{"BatchCreate", func() *schemas.BifrostError { _, e := provider.BatchCreate(ctx, key, nil); return e }},
		{"BatchList", func() *schemas.BifrostError { _, e := provider.BatchList(ctx, keys, nil); return e }},
		{"BatchRetrieve", func() *schemas.BifrostError { _, e := provider.BatchRetrieve(ctx, keys, nil); return e }},
		{"BatchCancel", func() *schemas.BifrostError { _, e := provider.BatchCancel(ctx, keys, nil); return e }},
		{"BatchDelete", func() *schemas.BifrostError { _, e := provider.BatchDelete(ctx, keys, nil); return e }},
		{"BatchResults", func() *schemas.BifrostError { _, e := provider.BatchResults(ctx, keys, nil); return e }},
		{"CountTokens", func() *schemas.BifrostError { _, e := provider.CountTokens(ctx, key, nil); return e }},
		{"Compaction", func() *schemas.BifrostError { _, e := provider.Compaction(ctx, key, nil); return e }},
		{"ContainerCreate", func() *schemas.BifrostError { _, e := provider.ContainerCreate(ctx, key, nil); return e }},
		{"ContainerList", func() *schemas.BifrostError { _, e := provider.ContainerList(ctx, keys, nil); return e }},
		{"ContainerRetrieve", func() *schemas.BifrostError { _, e := provider.ContainerRetrieve(ctx, keys, nil); return e }},
		{"ContainerDelete", func() *schemas.BifrostError { _, e := provider.ContainerDelete(ctx, keys, nil); return e }},
		{"ContainerFileCreate", func() *schemas.BifrostError { _, e := provider.ContainerFileCreate(ctx, key, nil); return e }},
		{"ContainerFileList", func() *schemas.BifrostError { _, e := provider.ContainerFileList(ctx, keys, nil); return e }},
		{"ContainerFileRetrieve", func() *schemas.BifrostError { _, e := provider.ContainerFileRetrieve(ctx, keys, nil); return e }},
		{"ContainerFileContent", func() *schemas.BifrostError { _, e := provider.ContainerFileContent(ctx, keys, nil); return e }},
		{"ContainerFileDelete", func() *schemas.BifrostError { _, e := provider.ContainerFileDelete(ctx, keys, nil); return e }},
		{"CachedContentCreate", func() *schemas.BifrostError { _, e := provider.CachedContentCreate(ctx, key, nil); return e }},
		{"CachedContentList", func() *schemas.BifrostError { _, e := provider.CachedContentList(ctx, keys, nil); return e }},
		{"CachedContentRetrieve", func() *schemas.BifrostError { _, e := provider.CachedContentRetrieve(ctx, keys, nil); return e }},
		{"CachedContentUpdate", func() *schemas.BifrostError { _, e := provider.CachedContentUpdate(ctx, keys, nil); return e }},
		{"CachedContentDelete", func() *schemas.BifrostError { _, e := provider.CachedContentDelete(ctx, keys, nil); return e }},
		{"Passthrough", func() *schemas.BifrostError { _, e := provider.Passthrough(ctx, key, nil); return e }},
		{"PassthroughStream", func() *schemas.BifrostError {
			_, e := provider.PassthroughStream(ctx, passThroughPostHook, nil, key, nil)
			return e
		}},
	}

	for _, op := range ops {
		err := op.call()
		if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
			t.Errorf("%s: error = %+v, want unsupported_operation", op.name, err)
		}
	}
	if len(captured()) != 0 {
		t.Errorf("unsupported operations must not call upstream, got %d requests", len(captured()))
	}
}

func BenchmarkToAlchemyDecisionRequest(b *testing.B) {
	req := &schemas.BifrostDecisionRequest{
		Provider: schemas.Alchemy,
		Model:    "alchemy/systemone-v1",
		Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
			{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
				{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Invoice total is 1250.")},
				{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("https://example.com/invoice.png")},
			}}},
		}},
		Questions: alchemyDecisionQuestions(),
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := alchemy.ToAlchemyDecisionRequest(req, false); err != nil {
			b.Fatal(err)
		}
	}
}
