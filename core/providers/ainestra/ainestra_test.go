package ainestra_test

import (
	"context"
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
	"github.com/maximhq/bifrost/core/providers/ainestra"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestAinestra runs the shared live scenario suite against the Ainestra Cloud API.
// It is skipped when AINESTRA_API_KEY is not set.
func TestAinestra(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("AINESTRA_API_KEY")) == "" {
		t.Skip("Skipping Ainestra Cloud tests because AINESTRA_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.Ainestra,
		ChatModel: "deepseek-v4-pro",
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
			Embedding:             false,
			ListModels:            true,
		},
	}

	t.Run("AinestraTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method      string
	path        string
	auth        string
	contentType string
	extraHeader string
	body        []byte
}

func newMockAinestra(t testing.TB, baseURLSuffix string, handlers map[string]http.HandlerFunc) (*ainestra.AinestraProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedRequest{
			method:      r.Method,
			path:        r.URL.Path,
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			extraHeader: r.Header.Get("X-Custom-Header"),
			body:        body,
		})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := ainestra.NewAinestraProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + baseURLSuffix,
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
			ExtraHeaders: map[string]schemas.SecretVar{
				"X-Custom-Header": *schemas.NewSecretVar("ainestra-test"),
			},
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewAinestraProvider: %v", err)
	}
	return provider, func() []capturedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedRequest(nil), captured...)
	}
}

func jsonResponse(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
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
	return schemas.Key{
		Value:  *schemas.NewSecretVar("test-ainestra-key"),
		Models: []string{"*"},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Ainestra,
		Model:    "deepseek-v4-pro",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: bifrost.Ptr("Reply with PONG."),
				},
			},
		},
	}
}

func TestAinestraProviderKeyAndDefaultBaseURL(t *testing.T) {
	cfg := &schemas.ProviderConfig{}
	provider, err := ainestra.NewAinestraProvider(cfg, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewAinestraProvider: %v", err)
	}
	if provider.GetProviderKey() != schemas.Ainestra {
		t.Fatalf("GetProviderKey() = %q, want %q", provider.GetProviderKey(), schemas.Ainestra)
	}
	if cfg.NetworkConfig.BaseURL != "https://api.ainestracloud.com" {
		t.Fatalf("default BaseURL = %q, want %q", cfg.NetworkConfig.BaseURL, "https://api.ainestracloud.com")
	}
}

func TestAinestraBaseURLNormalization(t *testing.T) {
	for _, suffix := range []string{"", "/", "/v1", "/v1/"} {
		t.Run("suffix="+suffix, func(t *testing.T) {
			provider, captured := newMockAinestra(t, suffix, map[string]http.HandlerFunc{
				"GET /v1/models": jsonResponse(http.StatusOK, `{"object":"list","data":[{"id":"deepseek-v4-pro","object":"model"}]}`),
			})
			resp, bifrostErr := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{
				Provider: schemas.Ainestra,
			})
			if bifrostErr != nil {
				t.Fatalf("ListModels(suffix=%q): %v", suffix, llmtests.GetErrorMessage(bifrostErr))
			}
			if len(resp.Data) != 1 || resp.Data[0].ID != "ainestra/deepseek-v4-pro" {
				t.Fatalf("unexpected models: %+v", resp.Data)
			}
			reqs := captured()
			if len(reqs) != 1 || reqs[0].path != "/v1/models" {
				t.Fatalf("captured paths = %+v, want [/v1/models]", reqs)
			}
		})
	}
}

func TestAinestraListModelsAuthAndErrors(t *testing.T) {
	t.Run("Success", func(t *testing.T) {
		provider, captured := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"GET /v1/models": jsonResponse(http.StatusOK, `{"object":"list","data":[{"id":"deepseek-v4-pro","object":"model"},{"id":"claude-fable-5","object":"model"}]}`),
		})
		resp, bifrostErr := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{
			Provider: schemas.Ainestra,
		})
		if bifrostErr != nil {
			t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		if len(resp.Data) != 2 {
			t.Fatalf("len(resp.Data) = %d, want 2", len(resp.Data))
		}
		reqs := captured()
		if len(reqs) != 1 || reqs[0].auth != "Bearer test-ainestra-key" || reqs[0].extraHeader != "ainestra-test" {
			t.Fatalf("unexpected request headers: %+v", reqs)
		}
	})

	t.Run("Unauthorized", func(t *testing.T) {
		provider, _ := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"GET /v1/models": jsonResponse(http.StatusUnauthorized, `{"error":{"message":"Invalid API key","type":"authentication_error","code":"invalid_api_key"}}`),
		})
		_, bifrostErr := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{
			Provider: schemas.Ainestra,
		})
		if bifrostErr == nil {
			t.Fatal("expected error for 401 response, got nil")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("StatusCode = %v, want 401", bifrostErr.StatusCode)
		}
	})
}

func TestAinestraChatCompletionAndStreaming(t *testing.T) {
	t.Run("Unary", func(t *testing.T) {
		provider, captured := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/chat/completions": jsonResponse(http.StatusOK, `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"deepseek-v4-pro","choices":[{"index":0,"message":{"role":"assistant","content":"PONG"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9}}`),
		})

		resp, bifrostErr := provider.ChatCompletion(testContext(t), testKey(), chatRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		if len(resp.Choices) != 1 || resp.Choices[0].Message == nil || resp.Choices[0].Message.Content == nil || resp.Choices[0].Message.Content.ContentStr == nil {
			t.Fatalf("missing assistant message in response: %+v", resp)
		}
		if *resp.Choices[0].Message.Content.ContentStr != "PONG" {
			t.Fatalf("content = %q, want PONG", *resp.Choices[0].Message.Content.ContentStr)
		}
		if resp.Usage == nil || resp.Usage.TotalTokens != 9 {
			t.Fatalf("usage = %+v, want total_tokens=9", resp.Usage)
		}
		reqs := captured()
		if len(reqs) != 1 || reqs[0].path != "/v1/chat/completions" || reqs[0].auth != "Bearer test-ainestra-key" {
			t.Fatalf("unexpected captured request: %+v", reqs)
		}
	})

	t.Run("Streaming", func(t *testing.T) {
		provider, _ := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/chat/completions": sseResponse(
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant","content":"PO"}}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"NG"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`+"\n\n",
				"data: [DONE]\n\n",
			),
		})

		stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
		}

		var content strings.Builder
		var totalTokens int
		for chunk := range stream {
			if chunk.BifrostError != nil {
				t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
			}
			if chunk.BifrostChatResponse == nil {
				continue
			}
			if chunk.BifrostChatResponse.Usage != nil {
				totalTokens = chunk.BifrostChatResponse.Usage.TotalTokens
			}
			for _, choice := range chunk.BifrostChatResponse.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil && choice.ChatStreamResponseChoice.Delta.Content != nil {
					content.WriteString(*choice.ChatStreamResponseChoice.Delta.Content)
				}
			}
		}

		if content.String() != "PONG" {
			t.Fatalf("streamed content = %q, want PONG", content.String())
		}
		if totalTokens != 10 {
			t.Fatalf("streamed usage total_tokens = %d, want 10", totalTokens)
		}
	})
}

func TestAinestraResponsesAndStreaming(t *testing.T) {
	responsesReq := &schemas.BifrostResponsesRequest{
		Provider: schemas.Ainestra,
		Model:    "gpt-5.6-sol",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: bifrost.Ptr("Reply with PONG."),
				},
			},
		},
	}

	t.Run("Unary", func(t *testing.T) {
		provider, captured := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/responses": jsonResponse(http.StatusOK, `{"id":"resp_1","object":"response","created_at":1700000000,"status":"completed","model":"gpt-5.6-sol","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"PONG"}]}],"usage":{"input_tokens":6,"output_tokens":1,"total_tokens":7}}`),
		})
		resp, bifrostErr := provider.Responses(testContext(t), testKey(), responsesReq)
		if bifrostErr != nil {
			t.Fatalf("Responses: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		if resp.ID == nil || *resp.ID != "resp_1" {
			t.Fatalf("unexpected Responses ID: %+v", resp.ID)
		}
		reqs := captured()
		if len(reqs) != 1 || reqs[0].path != "/v1/responses" || reqs[0].auth != "Bearer test-ainestra-key" {
			t.Fatalf("unexpected captured request: %+v", reqs)
		}
	})

	t.Run("Streaming", func(t *testing.T) {
		provider, _ := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/responses": sseResponse(
				"event: response.created\n"+`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_s1","object":"response","created_at":1700000000,"status":"in_progress","model":"gpt-5.6-sol","output":[]}}`+"\n\n",
				"event: response.output_text.delta\n"+`data: {"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"PONG"}`+"\n\n",
				"event: response.completed\n"+`data: {"type":"response.completed","sequence_number":2,"response":{"id":"resp_s1","object":"response","created_at":1700000000,"status":"completed","model":"gpt-5.6-sol","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"PONG"}]}],"usage":{"input_tokens":6,"output_tokens":1,"total_tokens":7}}}`+"\n\n",
			),
		})
		stream, bifrostErr := provider.ResponsesStream(testContext(t), passThroughPostHook, nil, testKey(), responsesReq)
		if bifrostErr != nil {
			t.Fatalf("ResponsesStream: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		var deltas strings.Builder
		sawCompleted := false
		for chunk := range stream {
			if chunk.BifrostError != nil {
				t.Fatalf("unexpected stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
			}
			if chunk.BifrostResponsesStreamResponse == nil {
				continue
			}
			if chunk.BifrostResponsesStreamResponse.Delta != nil {
				deltas.WriteString(*chunk.BifrostResponsesStreamResponse.Delta)
			}
			if chunk.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeCompleted {
				sawCompleted = true
			}
		}
		if deltas.String() != "PONG" {
			t.Fatalf("streamed delta = %q, want PONG", deltas.String())
		}
		if !sawCompleted {
			t.Fatal("did not observe response.completed stream event")
		}
	})
}

func TestAinestraImages(t *testing.T) {
	t.Run("Generation", func(t *testing.T) {
		provider, captured := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/images/generations": jsonResponse(http.StatusOK, `{"created":1700000000,"data":[{"url":"https://cdn.ainestracloud.com/example.png"}]}`),
		})
		resp, bifrostErr := provider.ImageGeneration(testContext(t), testKey(), &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Ainestra,
			Model:    "gpt-image-1",
			Input: &schemas.ImageGenerationInput{
				Prompt: "minimalist star emblem",
			},
		})
		if bifrostErr != nil {
			t.Fatalf("ImageGeneration: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		if len(resp.Data) != 1 || resp.Data[0].URL != "https://cdn.ainestracloud.com/example.png" {
			t.Fatalf("unexpected image response: %+v", resp.Data)
		}
		reqs := captured()
		if len(reqs) != 1 || reqs[0].path != "/v1/images/generations" || reqs[0].auth != "Bearer test-ainestra-key" {
			t.Fatalf("unexpected captured request: %+v", reqs)
		}
	})

	t.Run("Edit", func(t *testing.T) {
		provider, captured := newMockAinestra(t, "", map[string]http.HandlerFunc{
			"POST /v1/images/edits": jsonResponse(http.StatusOK, `{"created":1700000000,"data":[{"b64_json":"iVBORw0KGgo="}]}`),
		})
		resp, bifrostErr := provider.ImageEdit(testContext(t), testKey(), &schemas.BifrostImageEditRequest{
			Provider: schemas.Ainestra,
			Model:    "gpt-image-1",
			Input: &schemas.ImageEditInput{
				Prompt: "add a subtle glow",
				Images: []schemas.ImageInput{{Image: []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}}},
			},
		})
		if bifrostErr != nil {
			t.Fatalf("ImageEdit: %v", llmtests.GetErrorMessage(bifrostErr))
		}
		if len(resp.Data) != 1 || resp.Data[0].B64JSON != "iVBORw0KGgo=" {
			t.Fatalf("unexpected image edit response: %+v", resp.Data)
		}
		reqs := captured()
		if len(reqs) != 1 || reqs[0].path != "/v1/images/edits" || reqs[0].auth != "Bearer test-ainestra-key" {
			t.Fatalf("unexpected captured request: %+v", reqs)
		}
	})
}

func TestAinestraUnsupportedOperations(t *testing.T) {
	provider, _ := newMockAinestra(t, "", nil)
	ctx := testContext(t)
	key := testKey()

	cases := []struct {
		name string
		call func() *schemas.BifrostError
	}{
		{"TextCompletion", func() *schemas.BifrostError { _, err := provider.TextCompletion(ctx, key, nil); return err }},
		{"TextCompletionStream", func() *schemas.BifrostError {
			_, err := provider.TextCompletionStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"Embedding", func() *schemas.BifrostError { _, err := provider.Embedding(ctx, key, nil); return err }},
		{"Speech", func() *schemas.BifrostError { _, err := provider.Speech(ctx, key, nil); return err }},
		{"SpeechStream", func() *schemas.BifrostError {
			_, err := provider.SpeechStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"Transcription", func() *schemas.BifrostError { _, err := provider.Transcription(ctx, key, nil); return err }},
		{"TranscriptionStream", func() *schemas.BifrostError {
			_, err := provider.TranscriptionStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"Rerank", func() *schemas.BifrostError { _, err := provider.Rerank(ctx, key, nil); return err }},
		{"Decision", func() *schemas.BifrostError { _, err := provider.Decision(ctx, key, nil); return err }},
		{"OCR", func() *schemas.BifrostError { _, err := provider.OCR(ctx, key, nil); return err }},
		{"ImageGenerationStream", func() *schemas.BifrostError {
			_, err := provider.ImageGenerationStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"ImageEditStream", func() *schemas.BifrostError {
			_, err := provider.ImageEditStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"ImageVariation", func() *schemas.BifrostError { _, err := provider.ImageVariation(ctx, key, nil); return err }},
		{"VideoGeneration", func() *schemas.BifrostError { _, err := provider.VideoGeneration(ctx, key, nil); return err }},
		{"FileUpload", func() *schemas.BifrostError { _, err := provider.FileUpload(ctx, key, nil); return err }},
		{"BatchCreate", func() *schemas.BifrostError { _, err := provider.BatchCreate(ctx, key, nil); return err }},
		{"CountTokens", func() *schemas.BifrostError { _, err := provider.CountTokens(ctx, key, nil); return err }},
		{"ModelRetrieve", func() *schemas.BifrostError { _, err := provider.ModelRetrieve(ctx, key, nil); return err }},
		{"Compaction", func() *schemas.BifrostError { _, err := provider.Compaction(ctx, key, nil); return err }},
		{"ContainerCreate", func() *schemas.BifrostError { _, err := provider.ContainerCreate(ctx, key, nil); return err }},
		{"Passthrough", func() *schemas.BifrostError { _, err := provider.Passthrough(ctx, key, nil); return err }},
		{"PassthroughStream", func() *schemas.BifrostError {
			_, err := provider.PassthroughStream(ctx, passThroughPostHook, nil, key, nil)
			return err
		}},
		{"CachedContentCreate", func() *schemas.BifrostError { _, err := provider.CachedContentCreate(ctx, key, nil); return err }},
		{"CachedContentList", func() *schemas.BifrostError {
			_, err := provider.CachedContentList(ctx, []schemas.Key{key}, nil)
			return err
		}},
		{"CachedContentRetrieve", func() *schemas.BifrostError {
			_, err := provider.CachedContentRetrieve(ctx, []schemas.Key{key}, nil)
			return err
		}},
		{"CachedContentUpdate", func() *schemas.BifrostError {
			_, err := provider.CachedContentUpdate(ctx, []schemas.Key{key}, nil)
			return err
		}},
		{"CachedContentDelete", func() *schemas.BifrostError {
			_, err := provider.CachedContentDelete(ctx, []schemas.Key{key}, nil)
			return err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil {
				t.Fatalf("%s: expected unsupported operation error, got nil", tc.name)
			}
			if err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
				t.Fatalf("%s: error = %+v, want code %q", tc.name, err, "unsupported_operation")
			}
			if err.ExtraFields.Provider != schemas.Ainestra {
				t.Fatalf("%s: provider = %q, want %q", tc.name, err.ExtraFields.Provider, schemas.Ainestra)
			}
		})
	}
}
