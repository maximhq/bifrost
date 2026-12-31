package sidehop_test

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
	"github.com/maximhq/bifrost/core/providers/sidehop"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestSidehop runs the shared live scenario suite against the Sidehop API.
// It is skipped when SIDEHOP_API_KEY is not set.
func TestSidehop(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("SIDEHOP_API_KEY")) == "" {
		t.Skip("Skipping Sidehop tests because SIDEHOP_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.Sidehop,
		ChatModel: "glm-5.3",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             false, // Sidehop does not serve /v1/completions
			TextCompletionStream:       false,
			StructuredOutputs:          true,
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   false,
			ImageBase64:                false,
			MultipleImages:             false,
			CompleteEnd2End:            true,
			Embedding:                  false,
			ListModels:                 true,
			Reasoning:                  false,
		},
	}

	t.Run("SidehopTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method string
	path   string
	auth   string
	body   []byte
}

func newMockSidehop(t testing.TB, handlers map[string]http.HandlerFunc) (*sidehop.SidehopProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			body:   body,
		})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := sidehop.NewSidehopProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewSidehopProvider: %v", err)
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
		Value:  *schemas.NewSecretVar("test-key"),
		Models: []string{"*"},
	}
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Sidehop,
		Model:    "glm-5.3",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	}
}

func textRequest() *schemas.BifrostTextCompletionRequest {
	prompt := "Once upon a time"
	return &schemas.BifrostTextCompletionRequest{
		Provider: schemas.Sidehop,
		Model:    "glm-5.3",
		Input:    &schemas.TextCompletionInput{PromptStr: &prompt},
	}
}

func responsesRequest() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Sidehop,
		Model:    "glm-5.3",
		Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const (
	chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"glm-5.3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	listBody = `{"object":"list","data":[{"id":"glm-5.3","object":"model","created":0,"owned_by":"Z.ai","context_length":1048576}]}`
)

func TestSidehopBaseURL(t *testing.T) {
	t.Run("DefaultBaseURL", func(t *testing.T) {
		config := &schemas.ProviderConfig{}
		if _, err := sidehop.NewSidehopProvider(config, bifrost.NewNoOpLogger()); err != nil {
			t.Fatalf("NewSidehopProvider: %v", err)
		}
		if config.NetworkConfig.BaseURL != "https://api.sidehop.com" {
			t.Fatalf("BaseURL = %q, want https://api.sidehop.com", config.NetworkConfig.BaseURL)
		}
	})

	t.Run("OverrideAndTrimTrailingSlashes", func(t *testing.T) {
		config := &schemas.ProviderConfig{
			NetworkConfig: schemas.NetworkConfig{
				BaseURL: "https://gateway.example.com///",
			},
		}
		if _, err := sidehop.NewSidehopProvider(config, bifrost.NewNoOpLogger()); err != nil {
			t.Fatalf("NewSidehopProvider: %v", err)
		}
		if config.NetworkConfig.BaseURL != "https://gateway.example.com" {
			t.Fatalf("BaseURL = %q, want https://gateway.example.com", config.NetworkConfig.BaseURL)
		}
	})
}

func TestSidehopRequestPathsAndHeaders(t *testing.T) {
	streamEvents := []string{
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5.3","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\n",
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5.3","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\n",
		"data: [DONE]\n\n",
	}
	ops := []struct {
		name     string
		wantCall string
		handler  http.HandlerFunc
		run      func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			handler:  jsonResponse(http.StatusOK, chatBody),
			run: func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key) {
				if _, err := provider.ChatCompletion(testContext(t), key, chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "ChatCompletionStream",
			wantCall: "POST /v1/chat/completions",
			handler:  sseResponse(streamEvents...),
			run: func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key) {
				stream, err := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, key, chatRequest())
				if err != nil {
					t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(err))
				}
				for chunk := range stream {
					if chunk.BifrostError != nil {
						t.Fatalf("stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
					}
				}
			},
		},
		{
			name:     "Responses",
			wantCall: "POST /v1/chat/completions",
			handler:  jsonResponse(http.StatusOK, chatBody),
			run: func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key) {
				resp, err := provider.Responses(testContext(t), key, responsesRequest())
				if err != nil {
					t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Output) == 0 {
					t.Fatalf("expected responses output, got %#v", resp)
				}
				if resp.ExtraFields.ConvertedRequestType != schemas.ChatCompletionRequest {
					t.Fatalf("ConvertedRequestType = %q, want %q", resp.ExtraFields.ConvertedRequestType, schemas.ChatCompletionRequest)
				}
			},
		},
		{
			name:     "ResponsesStream",
			wantCall: "POST /v1/chat/completions",
			handler:  sseResponse(streamEvents...),
			run: func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key) {
				stream, err := provider.ResponsesStream(testContext(t), passThroughPostHook, nil, key, responsesRequest())
				if err != nil {
					t.Fatalf("ResponsesStream: %v", llmtests.GetErrorMessage(err))
				}
				var text strings.Builder
				completed := false
				for chunk := range stream {
					if chunk.BifrostError != nil {
						t.Fatalf("stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
					}
					if chunk.BifrostChatResponse != nil {
						t.Fatalf("got a chat chunk on a Responses stream: %#v", chunk.BifrostChatResponse)
					}
					event := chunk.BifrostResponsesStreamResponse
					if event == nil {
						continue
					}
					switch event.Type {
					case schemas.ResponsesStreamResponseTypeOutputTextDelta:
						if event.Delta != nil {
							text.WriteString(*event.Delta)
						}
					case schemas.ResponsesStreamResponseTypeCompleted:
						completed = true
					}
				}
				if text.String() != "ok" {
					t.Fatalf("streamed text = %q, want %q", text.String(), "ok")
				}
				if !completed {
					t.Fatal("stream ended without a response.completed event")
				}
			},
		},
		{
			name:     "ListModels",
			wantCall: "GET /v1/models",
			handler:  jsonResponse(http.StatusOK, listBody),
			run: func(t *testing.T, provider *sidehop.SidehopProvider, key schemas.Key) {
				resp, err := provider.ListModels(testContext(t), []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.Sidehop})
				if err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Data) != 1 || resp.Data[0].ID != "sidehop/glm-5.3" {
					t.Fatalf("unexpected ListModels response: %#v", resp)
				}
			},
		},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			provider, captured := newMockSidehop(t, map[string]http.HandlerFunc{
				op.wantCall: op.handler,
			})

			op.run(t, provider, testKey())

			reqs := captured()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 upstream request, got %d", len(reqs))
			}
			if got := reqs[0].method + " " + reqs[0].path; got != op.wantCall {
				t.Errorf("upstream call = %q, want %q", got, op.wantCall)
			}
			if reqs[0].auth != "Bearer test-key" {
				t.Errorf("Authorization = %q, want Bearer test-key", reqs[0].auth)
			}
		})
	}
}

func TestSidehopStreamedToolCallSingleDelta(t *testing.T) {
	provider, _ := newMockSidehop(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": sseResponse(
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5.3","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5.3","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18}}`+"\n\n",
			"data: [DONE]\n\n",
		),
	})

	stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(), chatRequest())
	if bifrostErr != nil {
		t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
	}

	var gotName, gotArgs string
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
			for _, tc := range choice.ChatStreamResponseChoice.Delta.ToolCalls {
				if tc.Function.Name != nil {
					gotName = *tc.Function.Name
				}
				gotArgs += tc.Function.Arguments
			}
		}
	}

	if gotName != "get_weather" || gotArgs != `{"city":"NYC"}` {
		t.Fatalf("tool call = (%q, %q), want (get_weather, {\"city\":\"NYC\"})", gotName, gotArgs)
	}
}

func TestSidehopUnsupportedOperations(t *testing.T) {
	provider, captured := newMockSidehop(t, nil)
	ctx := testContext(t)
	key := testKey()
	keys := []schemas.Key{key}

	checks := []struct {
		name string
		call func() *schemas.BifrostError
	}{
		{"TextCompletion", func() *schemas.BifrostError {
			_, err := provider.TextCompletion(ctx, key, textRequest())
			return err
		}},
		{"TextCompletionStream", func() *schemas.BifrostError {
			_, err := provider.TextCompletionStream(ctx, passThroughPostHook, nil, key, textRequest())
			return err
		}},
		{"Embedding", func() *schemas.BifrostError {
			_, err := provider.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Speech", func() *schemas.BifrostError {
			_, err := provider.Speech(ctx, key, &schemas.BifrostSpeechRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"SpeechStream", func() *schemas.BifrostError {
			_, err := provider.SpeechStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostSpeechRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Transcription", func() *schemas.BifrostError {
			_, err := provider.Transcription(ctx, key, &schemas.BifrostTranscriptionRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"TranscriptionStream", func() *schemas.BifrostError {
			_, err := provider.TranscriptionStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostTranscriptionRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Rerank", func() *schemas.BifrostError {
			_, err := provider.Rerank(ctx, key, &schemas.BifrostRerankRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Decision", func() *schemas.BifrostError {
			_, err := provider.Decision(ctx, key, &schemas.BifrostDecisionRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"OCR", func() *schemas.BifrostError {
			_, err := provider.OCR(ctx, key, &schemas.BifrostOCRRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ImageGeneration", func() *schemas.BifrostError {
			_, err := provider.ImageGeneration(ctx, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ImageGenerationStream", func() *schemas.BifrostError {
			_, err := provider.ImageGenerationStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ImageEdit", func() *schemas.BifrostError {
			_, err := provider.ImageEdit(ctx, key, &schemas.BifrostImageEditRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ImageEditStream", func() *schemas.BifrostError {
			_, err := provider.ImageEditStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostImageEditRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ImageVariation", func() *schemas.BifrostError {
			_, err := provider.ImageVariation(ctx, key, &schemas.BifrostImageVariationRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"VideoGeneration", func() *schemas.BifrostError {
			_, err := provider.VideoGeneration(ctx, key, &schemas.BifrostVideoGenerationRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"FileUpload", func() *schemas.BifrostError {
			_, err := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"BatchCreate", func() *schemas.BifrostError {
			_, err := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"CountTokens", func() *schemas.BifrostError {
			_, err := provider.CountTokens(ctx, key, responsesRequest())
			return err
		}},
		{"ModelRetrieve", func() *schemas.BifrostError {
			_, err := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Compaction", func() *schemas.BifrostError {
			_, err := provider.Compaction(ctx, key, &schemas.BifrostCompactionRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ContainerCreate", func() *schemas.BifrostError {
			_, err := provider.ContainerCreate(ctx, key, &schemas.BifrostContainerCreateRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"ContainerList", func() *schemas.BifrostError {
			_, err := provider.ContainerList(ctx, keys, &schemas.BifrostContainerListRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"Passthrough", func() *schemas.BifrostError {
			_, err := provider.Passthrough(ctx, key, &schemas.BifrostPassthroughRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"PassthroughStream", func() *schemas.BifrostError {
			_, err := provider.PassthroughStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostPassthroughRequest{Provider: schemas.Sidehop})
			return err
		}},
		{"CachedContentCreate", func() *schemas.BifrostError {
			_, err := provider.CachedContentCreate(ctx, key, &schemas.BifrostCachedContentCreateRequest{Provider: schemas.Sidehop})
			return err
		}},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
				t.Errorf("%s error = %+v, want unsupported_operation", tc.name, err)
			}
		})
	}

	if reqs := captured(); len(reqs) != 0 {
		t.Errorf("unsupported operations must not call upstream, got %d requests", len(reqs))
	}
}
