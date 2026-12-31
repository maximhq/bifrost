package coreweaveforge_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/coreweaveforge"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestCoreWeaveForge runs the shared live scenario suite against the CoreWeave Forge API.
// It is skipped when COREWEAVE_FORGE_API_KEY is not set.
func TestCoreWeaveForge(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("COREWEAVE_FORGE_API_KEY")) == "" {
		t.Skip("Skipping CoreWeave Forge tests because COREWEAVE_FORGE_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:           schemas.CoreWeaveForge,
		ChatModel:          "deepseek-ai/DeepSeek-V4.1-Flash",
		TextModel:          "meta-llama/Llama-3.3-70B-Instruct",
		VisionModel:        "google/gemma-4-31B-it",
		PromptCachingModel: "deepseek-ai/DeepSeek-V4.1-Flash",
		ReasoningModel:     "openai/gpt-oss-120b",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:       true,
			TextCompletionStream: true,
			StructuredOutputs:    true,
			PromptCaching:        true,
			// PassThroughExtraParams caps output at 16 tokens, which the reasoning chat model spends
			// entirely on reasoning; extra-param forwarding is covered by the gateway harness instead.
			PassThroughExtraParams:     false,
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			ImageURL:                   true,
			ImageBase64:                true,
			MultipleImages:             true,
			CompleteEnd2End:            true,
			Embedding:                  false,
			ListModels:                 true,
			Reasoning:                  true,
		},
	}

	t.Run("CoreWeaveForgeTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

type capturedRequest struct {
	method        string
	path          string
	auth          string
	hasProjectHdr bool
	projectHdr    string
	body          []byte
}

func newMockCoreWeaveForge(t testing.TB, handlers map[string]http.HandlerFunc) (*coreweaveforge.CoreWeaveForgeProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, hasProject := r.Header["Openai-Project"]
		mu.Lock()
		captured = append(captured, capturedRequest{
			method:        r.Method,
			path:          r.URL.Path,
			auth:          r.Header.Get("Authorization"),
			hasProjectHdr: hasProject,
			projectHdr:    r.Header.Get("OpenAI-Project"),
			body:          body,
		})
		mu.Unlock()
		if handler, ok := handlers[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	provider, err := coreweaveforge.NewCoreWeaveForgeProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewCoreWeaveForgeProvider: %v", err)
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

func testKey(project string) schemas.Key {
	key := schemas.Key{
		Value:  *schemas.NewSecretVar("test-key"),
		Models: []string{"*"},
	}
	if project != "" {
		key.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{Project: project}
	}
	return key
}

func chatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.CoreWeaveForge,
		Model:    "openai/gpt-oss-120b",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	}
}

func textRequest() *schemas.BifrostTextCompletionRequest {
	prompt := "Once upon a time"
	return &schemas.BifrostTextCompletionRequest{
		Provider: schemas.CoreWeaveForge,
		Model:    "openai/gpt-oss-120b",
		Input:    &schemas.TextCompletionInput{PromptStr: &prompt},
	}
}

func responsesRequest() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.CoreWeaveForge,
		Model:    "openai/gpt-oss-120b",
		Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hi")},
	}
}

func passThroughPostHook(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return result, err
}

const (
	chatBody = `{"id":"c1","object":"chat.completion","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning":"thinking"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	textBody = `{"id":"t1","object":"text_completion","created":1,"model":"openai/gpt-oss-120b","choices":[{"text":" there","index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`
	listBody = `{"object":"list","data":[{"id":"openai/gpt-oss-120b","object":"model","created":0,"owned_by":"openai"}]}`
)

func TestCoreWeaveForgeBaseURL(t *testing.T) {
	t.Run("DefaultBaseURL", func(t *testing.T) {
		config := &schemas.ProviderConfig{}
		if _, err := coreweaveforge.NewCoreWeaveForgeProvider(config, bifrost.NewNoOpLogger()); err != nil {
			t.Fatalf("NewCoreWeaveForgeProvider: %v", err)
		}
		if config.NetworkConfig.BaseURL != "https://api.inference.wandb.ai" {
			t.Fatalf("BaseURL = %q, want https://api.inference.wandb.ai", config.NetworkConfig.BaseURL)
		}
	})

	t.Run("OverrideAndTrimTrailingSlashes", func(t *testing.T) {
		config := &schemas.ProviderConfig{
			NetworkConfig: schemas.NetworkConfig{
				BaseURL: "https://my-gw.my-org.gw.cwinference.com///",
			},
		}
		if _, err := coreweaveforge.NewCoreWeaveForgeProvider(config, bifrost.NewNoOpLogger()); err != nil {
			t.Fatalf("NewCoreWeaveForgeProvider: %v", err)
		}
		if config.NetworkConfig.BaseURL != "https://my-gw.my-org.gw.cwinference.com" {
			t.Fatalf("BaseURL = %q, want https://my-gw.my-org.gw.cwinference.com", config.NetworkConfig.BaseURL)
		}
	})
}

func TestCoreWeaveForgeUnaryRejectionIdleTimeout(t *testing.T) {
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
	provider, err := coreweaveforge.NewCoreWeaveForgeProvider(&schemas.ProviderConfig{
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
	_, got := provider.ChatCompletion(ctx, testKey(""), chatRequest())
	if got == nil || got.Error == nil || !errors.Is(got.Error.Error, providerUtils.ErrStreamIdleTimeout) || got.EffectiveHTTPStatus() != http.StatusGatewayTimeout {
		t.Fatalf("error = %v, want HTTP 504 with a stream idle timeout", got)
	}
}

func TestCoreWeaveForgeRequestPathsAndHeaders(t *testing.T) {
	ops := []struct {
		name     string
		wantCall string
		handler  http.HandlerFunc
		run      func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key)
	}{
		{
			name:     "ChatCompletion",
			wantCall: "POST /v1/chat/completions",
			handler:  jsonResponse(http.StatusOK, chatBody),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				if _, err := provider.ChatCompletion(testContext(t), key, chatRequest()); err != nil {
					t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
				}
			},
		},
		{
			name:     "ChatCompletionStream",
			wantCall: "POST /v1/chat/completions",
			handler: sseResponse(
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n",
				"data: [DONE]\n\n",
			),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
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
			name:     "TextCompletion",
			wantCall: "POST /v1/completions",
			handler:  jsonResponse(http.StatusOK, textBody),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				resp, err := provider.TextCompletion(testContext(t), key, textRequest())
				if err != nil {
					t.Fatalf("TextCompletion: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Choices) != 1 {
					t.Fatalf("unexpected text completion response: %#v", resp)
				}
			},
		},
		{
			name:     "TextCompletionStream",
			wantCall: "POST /v1/completions",
			handler: sseResponse(
				`data: {"id":"t1","object":"text_completion","created":1,"model":"openai/gpt-oss-120b","choices":[{"text":" there","index":0,"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"t1","object":"text_completion","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`+"\n\n",
				"data: [DONE]\n\n",
			),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				stream, err := provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, key, textRequest())
				if err != nil {
					t.Fatalf("TextCompletionStream: %v", llmtests.GetErrorMessage(err))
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
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				resp, err := provider.Responses(testContext(t), key, responsesRequest())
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
			wantCall: "POST /v1/chat/completions",
			handler: sseResponse(
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n",
				"data: [DONE]\n\n",
			),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				stream, err := provider.ResponsesStream(testContext(t), passThroughPostHook, nil, key, responsesRequest())
				if err != nil {
					t.Fatalf("ResponsesStream: %v", llmtests.GetErrorMessage(err))
				}
				for chunk := range stream {
					if chunk.BifrostError != nil {
						t.Fatalf("stream error: %v", llmtests.GetErrorMessage(chunk.BifrostError))
					}
				}
			},
		},
		{
			name:     "ListModels",
			wantCall: "GET /v1/models",
			handler:  jsonResponse(http.StatusOK, listBody),
			run: func(t *testing.T, provider *coreweaveforge.CoreWeaveForgeProvider, key schemas.Key) {
				resp, err := provider.ListModels(testContext(t), []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.CoreWeaveForge})
				if err != nil {
					t.Fatalf("ListModels: %v", llmtests.GetErrorMessage(err))
				}
				if resp == nil || len(resp.Data) != 1 || resp.Data[0].ID != "coreweave_forge/openai/gpt-oss-120b" {
					t.Fatalf("unexpected ListModels response: %#v", resp)
				}
			},
		},
	}

	keyCases := []struct {
		name        string
		key         schemas.Key
		wantProject string
		wantHasHdr  bool
	}{
		{
			name:        "WithProject",
			key:         testKey("my-team/my-project"),
			wantProject: "my-team/my-project",
			wantHasHdr:  true,
		},
		{
			name:       "WithoutKeyConfig",
			key:        testKey(""),
			wantHasHdr: false,
		},
		{
			name: "WithEmptyProject",
			key: schemas.Key{
				Value:                   *schemas.NewSecretVar("test-key"),
				Models:                  []string{"*"},
				CoreWeaveForgeKeyConfig: &schemas.CoreWeaveForgeKeyConfig{Project: ""},
			},
			wantHasHdr: false,
		},
	}

	for _, op := range ops {
		for _, kc := range keyCases {
			t.Run(op.name+"/"+kc.name, func(t *testing.T) {
				provider, captured := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
					op.wantCall: op.handler,
				})

				op.run(t, provider, kc.key)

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
				if reqs[0].hasProjectHdr != kc.wantHasHdr {
					t.Errorf("OpenAI-Project header present = %v, want %v (value=%q)", reqs[0].hasProjectHdr, kc.wantHasHdr, reqs[0].projectHdr)
				}
				if kc.wantHasHdr && reqs[0].projectHdr != kc.wantProject {
					t.Errorf("OpenAI-Project = %q, want %q", reqs[0].projectHdr, kc.wantProject)
				}
			})
		}
	}
}

func TestCoreWeaveForgeReasoningFieldMapping(t *testing.T) {
	t.Run("NonStreaming", func(t *testing.T) {
		provider, captured := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": jsonResponse(http.StatusOK, chatBody),
		})

		req := chatRequest()
		req.Params = &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{
				Effort: schemas.Ptr("high"),
			},
		}

		resp, err := provider.ChatCompletion(testContext(t), testKey(""), req)
		if err != nil {
			t.Fatalf("ChatCompletion: %v", llmtests.GetErrorMessage(err))
		}

		// Verify reasoning_effort was sent on the wire.
		reqs := captured()
		var wireReq map[string]any
		if unmarshalErr := sonic.Unmarshal(reqs[0].body, &wireReq); unmarshalErr != nil {
			t.Fatalf("unmarshal wire request: %v", unmarshalErr)
		}
		if got, _ := wireReq["reasoning_effort"].(string); got != "high" {
			t.Errorf("wire reasoning_effort = %q, want high", got)
		}

		// Verify message.reasoning was mapped to Reasoning.
		msg := resp.Choices[0].ChatNonStreamResponseChoice.Message
		if msg.ChatAssistantMessage == nil || msg.ChatAssistantMessage.Reasoning == nil || *msg.ChatAssistantMessage.Reasoning != "thinking" {
			t.Fatalf("message.reasoning not mapped to Reasoning: %+v", msg.ChatAssistantMessage)
		}
	})

	t.Run("Responses", func(t *testing.T) {
		provider, captured := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": jsonResponse(http.StatusOK, chatBody),
		})

		req := responsesRequest()
		req.Params = &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("low")},
		}

		resp, err := provider.Responses(testContext(t), testKey(""), req)
		if err != nil {
			t.Fatalf("Responses: %v", llmtests.GetErrorMessage(err))
		}

		// Responses ingress reaches Forge as a chat request carrying reasoning_effort.
		reqs := captured()
		var wireReq map[string]any
		if unmarshalErr := sonic.Unmarshal(reqs[0].body, &wireReq); unmarshalErr != nil {
			t.Fatalf("unmarshal wire request: %v", unmarshalErr)
		}
		if got, _ := wireReq["reasoning_effort"].(string); got != "low" {
			t.Errorf("wire reasoning_effort = %q, want low", got)
		}

		// message.reasoning comes back as a reasoning output item.
		var reasoningItem *schemas.ResponsesMessage
		for i := range resp.Output {
			if resp.Output[i].Type != nil && *resp.Output[i].Type == schemas.ResponsesMessageTypeReasoning {
				reasoningItem = &resp.Output[i]
				break
			}
		}
		if reasoningItem == nil {
			t.Fatalf("no reasoning output item: %+v", resp.Output)
		}
		raw, marshalErr := sonic.Marshal(reasoningItem)
		if marshalErr != nil {
			t.Fatalf("marshal reasoning item: %v", marshalErr)
		}
		if !strings.Contains(string(raw), "thinking") {
			t.Errorf("reasoning item does not carry the upstream reasoning text: %s", raw)
		}
	})

	t.Run("Streaming", func(t *testing.T) {
		provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"POST /v1/chat/completions": sseResponse(
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","reasoning":"step 1 "}}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"reasoning":"step 2"}}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\n",
				"data: [DONE]\n\n",
			),
		})

		stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(""), chatRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %v", llmtests.GetErrorMessage(bifrostErr))
		}

		var reasoning, content strings.Builder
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

		if reasoning.String() != "step 1 step 2" || content.String() != "answer" {
			t.Fatalf("reasoning = %q, content = %q; want %q, %q", reasoning.String(), content.String(), "step 1 step 2", "answer")
		}
		if totalTokens != 15 {
			t.Errorf("usage total_tokens = %d, want 15", totalTokens)
		}
	})
}

func TestCoreWeaveForgeStreamedToolCallSingleDelta(t *testing.T) {
	provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
		"POST /v1/chat/completions": sseResponse(
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"openai/gpt-oss-120b","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18}}`+"\n\n",
			"data: [DONE]\n\n",
		),
	})

	stream, bifrostErr := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(""), chatRequest())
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

func TestCoreWeaveForgeErrorParsing(t *testing.T) {
	errorCases := []struct {
		name        string
		status      int
		body        string
		wantMessage string
		wantType    string
		wantCode    string
	}{
		{
			name:        "Wrapped401InvalidAPIKey",
			status:      http.StatusUnauthorized,
			body:        `{"error":{"code":"invalid_api_key","message":"Invalid Authentication","type":"invalid_request_error"}}`,
			wantMessage: "Invalid Authentication",
			wantType:    "invalid_request_error",
			wantCode:    "invalid_api_key",
		},
		{
			name:        "Wrapped403GatewayNotEnabled",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"forbidden","message":"the inference gateway is not enabled for your organization","type":"invalid_request_error"}}`,
			wantMessage: "the inference gateway is not enabled for your organization",
			wantType:    "invalid_request_error",
			wantCode:    "forbidden",
		},
		{
			name:        "Flat400IntCode",
			status:      http.StatusBadRequest,
			body:        `{"message":"Failed to deserialize the JSON body into the target type","type":"Bad Request","code":400}`,
			wantMessage: "Failed to deserialize the JSON body into the target type",
			wantType:    "Bad Request",
			wantCode:    "400",
		},
		{
			name:        "Flat404EmptyStringCode",
			status:      http.StatusNotFound,
			body:        `{"code":"","type":"invalid_request_error","message":"The requested resource was not found"}`,
			wantMessage: "The requested resource was not found",
			wantType:    "invalid_request_error",
			wantCode:    "",
		},
		{
			name:        "Flat403IntCode",
			status:      http.StatusForbidden,
			body:        `{"message":"Forbidden","type":"Forbidden","code":403}`,
			wantMessage: "Forbidden",
			wantType:    "Forbidden",
			wantCode:    "403",
		},
		{
			name:        "Flat429ConcurrencyLimit",
			status:      http.StatusTooManyRequests,
			body:        `{"message":"Concurrency limit reached for requests","type":"Too Many Requests","code":429}`,
			wantMessage: "Concurrency limit reached for requests",
			wantType:    "Too Many Requests",
			wantCode:    "429",
		},
		{
			name:        "Wrapped503Overloaded",
			status:      http.StatusServiceUnavailable,
			body:        `{"error":{"code":"engine_overloaded","message":"Engine overloaded","type":"server_error"}}`,
			wantMessage: "Engine overloaded",
			wantType:    "server_error",
			wantCode:    "engine_overloaded",
		},
	}

	assertErr := func(t *testing.T, err *schemas.BifrostError, status int, wantMsg, wantType, wantCode string) {
		t.Helper()
		if err == nil || err.Error == nil {
			t.Fatalf("expected error, got %+v", err)
		}
		if err.StatusCode == nil || *err.StatusCode != status {
			t.Errorf("StatusCode = %v, want %d", err.StatusCode, status)
		}
		if err.Error.Message != wantMsg {
			t.Errorf("Message = %q, want %q", err.Error.Message, wantMsg)
		}
		if wantType != "" {
			if err.Error.Type == nil || *err.Error.Type != wantType {
				t.Errorf("Type = %v, want %q", err.Error.Type, wantType)
			}
		}
		if wantCode == "" {
			if err.Error.Code != nil && *err.Error.Code != "" {
				t.Errorf("Code = %q, want empty/nil", *err.Error.Code)
			}
		} else if err.Error.Code == nil || *err.Error.Code != wantCode {
			t.Errorf("Code = %v, want %q", err.Error.Code, wantCode)
		}
	}

	for _, tc := range errorCases {
		t.Run("Chat/"+tc.name, func(t *testing.T) {
			provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": jsonResponse(tc.status, tc.body),
			})
			_, err := provider.ChatCompletion(testContext(t), testKey(""), chatRequest())
			assertErr(t, err, tc.status, tc.wantMessage, tc.wantType, tc.wantCode)
		})

		t.Run("ChatStream/"+tc.name, func(t *testing.T) {
			provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
				"POST /v1/chat/completions": jsonResponse(tc.status, tc.body),
			})
			_, err := provider.ChatCompletionStream(testContext(t), passThroughPostHook, nil, testKey(""), chatRequest())
			assertErr(t, err, tc.status, tc.wantMessage, tc.wantType, tc.wantCode)
		})
	}

	// Also verify TextCompletion, TextCompletionStream, and ListModels use the custom parser for flat int-code errors.
	flatBody := `{"message":"Failed to deserialize the JSON body","type":"Bad Request","code":400}`

	t.Run("TextCompletion/Flat400IntCode", func(t *testing.T) {
		provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"POST /v1/completions": jsonResponse(http.StatusBadRequest, flatBody),
		})
		_, err := provider.TextCompletion(testContext(t), testKey(""), textRequest())
		assertErr(t, err, http.StatusBadRequest, "Failed to deserialize the JSON body", "Bad Request", "400")
	})

	t.Run("TextCompletionStream/Flat400IntCode", func(t *testing.T) {
		provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"POST /v1/completions": jsonResponse(http.StatusBadRequest, flatBody),
		})
		_, err := provider.TextCompletionStream(testContext(t), passThroughPostHook, nil, testKey(""), textRequest())
		assertErr(t, err, http.StatusBadRequest, "Failed to deserialize the JSON body", "Bad Request", "400")
	})

	t.Run("ListModels/Flat403IntCode", func(t *testing.T) {
		provider, _ := newMockCoreWeaveForge(t, map[string]http.HandlerFunc{
			"GET /v1/models": jsonResponse(http.StatusForbidden, `{"message":"Forbidden","type":"Forbidden","code":403}`),
		})
		_, err := provider.ListModels(testContext(t), []schemas.Key{testKey("")}, &schemas.BifrostListModelsRequest{Provider: schemas.CoreWeaveForge})
		assertErr(t, err, http.StatusForbidden, "Forbidden", "Forbidden", "403")
	})
}

func TestCoreWeaveForgeUnsupportedOperations(t *testing.T) {
	provider, captured := newMockCoreWeaveForge(t, nil)
	ctx := testContext(t)
	key := testKey("")
	keys := []schemas.Key{key}

	checks := []struct {
		name string
		call func() *schemas.BifrostError
	}{
		{"Embedding", func() *schemas.BifrostError {
			_, err := provider.Embedding(ctx, key, &schemas.BifrostEmbeddingRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Speech", func() *schemas.BifrostError {
			_, err := provider.Speech(ctx, key, &schemas.BifrostSpeechRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"SpeechStream", func() *schemas.BifrostError {
			_, err := provider.SpeechStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostSpeechRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Transcription", func() *schemas.BifrostError {
			_, err := provider.Transcription(ctx, key, &schemas.BifrostTranscriptionRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"TranscriptionStream", func() *schemas.BifrostError {
			_, err := provider.TranscriptionStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostTranscriptionRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Rerank", func() *schemas.BifrostError {
			_, err := provider.Rerank(ctx, key, &schemas.BifrostRerankRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Decision", func() *schemas.BifrostError {
			_, err := provider.Decision(ctx, key, &schemas.BifrostDecisionRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"OCR", func() *schemas.BifrostError {
			_, err := provider.OCR(ctx, key, &schemas.BifrostOCRRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ImageGeneration", func() *schemas.BifrostError {
			_, err := provider.ImageGeneration(ctx, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ImageGenerationStream", func() *schemas.BifrostError {
			_, err := provider.ImageGenerationStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostImageGenerationRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ImageEdit", func() *schemas.BifrostError {
			_, err := provider.ImageEdit(ctx, key, &schemas.BifrostImageEditRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ImageEditStream", func() *schemas.BifrostError {
			_, err := provider.ImageEditStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostImageEditRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ImageVariation", func() *schemas.BifrostError {
			_, err := provider.ImageVariation(ctx, key, &schemas.BifrostImageVariationRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"VideoGeneration", func() *schemas.BifrostError {
			_, err := provider.VideoGeneration(ctx, key, &schemas.BifrostVideoGenerationRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"FileUpload", func() *schemas.BifrostError {
			_, err := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"BatchCreate", func() *schemas.BifrostError {
			_, err := provider.BatchCreate(ctx, key, &schemas.BifrostBatchCreateRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"CountTokens", func() *schemas.BifrostError {
			_, err := provider.CountTokens(ctx, key, responsesRequest())
			return err
		}},
		{"ModelRetrieve", func() *schemas.BifrostError {
			_, err := provider.ModelRetrieve(ctx, key, &schemas.BifrostModelRetrieveRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Compaction", func() *schemas.BifrostError {
			_, err := provider.Compaction(ctx, key, &schemas.BifrostCompactionRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ContainerCreate", func() *schemas.BifrostError {
			_, err := provider.ContainerCreate(ctx, key, &schemas.BifrostContainerCreateRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"ContainerList", func() *schemas.BifrostError {
			_, err := provider.ContainerList(ctx, keys, &schemas.BifrostContainerListRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"Passthrough", func() *schemas.BifrostError {
			_, err := provider.Passthrough(ctx, key, &schemas.BifrostPassthroughRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"PassthroughStream", func() *schemas.BifrostError {
			_, err := provider.PassthroughStream(ctx, passThroughPostHook, nil, key, &schemas.BifrostPassthroughRequest{Provider: schemas.CoreWeaveForge})
			return err
		}},
		{"CachedContentCreate", func() *schemas.BifrostError {
			_, err := provider.CachedContentCreate(ctx, key, &schemas.BifrostCachedContentCreateRequest{Provider: schemas.CoreWeaveForge})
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

// BenchmarkCoreWeaveForgeChatCompletion measures the unary request path with and without the
// per-key OpenAI-Project header, and the flat-shape error path, against a local server.
func BenchmarkCoreWeaveForgeChatCompletion(b *testing.B) {
	cases := []struct {
		name    string
		project string
		handler http.HandlerFunc
		wantErr bool
	}{
		{name: "WithoutProject", handler: jsonResponse(http.StatusOK, chatBody)},
		{name: "WithProject", project: "team/project", handler: jsonResponse(http.StatusOK, chatBody)},
		{name: "FlatError", handler: jsonResponse(http.StatusBadRequest, `{"message":"Failed to deserialize the JSON body","type":"Bad Request","code":400}`), wantErr: true},
		{name: "WrappedError", handler: jsonResponse(http.StatusUnauthorized, `{"error":{"code":"invalid_api_key","message":"Invalid Authentication","type":"invalid_request_error"}}`), wantErr: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			provider, _ := newMockCoreWeaveForge(b, map[string]http.HandlerFunc{"POST /v1/chat/completions": tc.handler})
			key := testKey(tc.project)
			req := chatRequest()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
				_, err := provider.ChatCompletion(ctx, key, req)
				cancel()
				if (err != nil) != tc.wantErr {
					b.Fatalf("unexpected result: err=%v", llmtests.GetErrorMessage(err))
				}
			}
		})
	}
}
