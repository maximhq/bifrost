package iteracompute_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/iteracompute"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func TestIteraComputeUnit(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenAuth string
	var seenPath string
	getSeen := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return seenAuth, seenPath
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "Auto", "object": "model", "owned_by": "iteracompute"},
					{"id": "anthropic/claude-sonnet-5-5", "object": "model", "owned_by": "iteracompute"},
				},
			})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-test",
				"object":  "chat.completion",
				"created": 1733097600,
				"model":   "Auto",
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": "hello from iteracompute",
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
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	defaultProvider, err := iteracompute.NewIteraComputeProvider(&schemas.ProviderConfig{}, nil)
	if err != nil {
		t.Fatalf("NewIteraComputeProvider default failed: %v", err)
	}
	if defaultProvider.GetProviderKey() != schemas.IteraCompute {
		t.Fatalf("expected provider key %q, got %q", schemas.IteraCompute, defaultProvider.GetProviderKey())
	}

	provider, err := iteracompute.NewIteraComputeProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:             srv.URL,
			AllowPrivateNetwork: true,
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewIteraComputeProvider custom baseURL failed: %v", err)
	}

	key := schemas.Key{Value: *schemas.NewSecretVar("ic-test-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	modelsResp, berr := provider.ListModels(bctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{
		Provider: schemas.IteraCompute,
	})
	if berr != nil {
		t.Fatalf("ListModels failed: %+v", berr)
	}
	gotAuth, gotPath := getSeen()
	if gotPath != "/v1/models" {
		t.Fatalf("expected /v1/models, got %q", gotPath)
	}
	if gotAuth != "Bearer ic-test-key" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
	if len(modelsResp.Data) != 2 {
		t.Fatalf("expected 2 models, got %d", len(modelsResp.Data))
	}

	msgContent := "hi"
	chatResp, berr := provider.ChatCompletion(bctx, key, &schemas.BifrostChatRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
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
	_, gotPath = getSeen()
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("expected /v1/chat/completions, got %q", gotPath)
	}
	if len(chatResp.Choices) != 1 || chatResp.Choices[0].ChatNonStreamResponseChoice == nil {
		t.Fatalf("unexpected chat response choices: %+v", chatResp.Choices)
	}

	_, embErr := provider.Embedding(bctx, key, &schemas.BifrostEmbeddingRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
	})
	if embErr == nil {
		t.Fatalf("expected unsupported error for Embedding")
	}
}

func newIteraComputeBenchServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"Auto","object":"model","owned_by":"iteracompute"}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"chatcmpl-bench","object":"chat.completion","created":1733097600,"model":"Auto","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"id":"resp-bench","object":"response","status":"completed","model":"Auto","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func BenchmarkIteraComputeListModels(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	provider, err := iteracompute.NewIteraComputeProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
	}, nil)
	if err != nil {
		b.Fatalf("NewIteraComputeProvider failed: %v", err)
	}
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostListModelsRequest{Provider: schemas.IteraCompute}

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := provider.ListModels(bctx, keys, req); berr != nil {
			b.Fatalf("ListModels failed: %+v", berr)
		}
	}
}

func BenchmarkIteraComputeListModelsSharedHandler(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	client := &fasthttp.Client{}
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostListModelsRequest{Provider: schemas.IteraCompute}
	url := srv.URL + "/v1/models"

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := openai.HandleOpenAIListModelsRequest(bctx, client, req, url, keys, nil, schemas.IteraCompute, false, false); berr != nil {
			b.Fatalf("HandleOpenAIListModelsRequest failed: %+v", berr)
		}
	}
}

func BenchmarkIteraComputeChatCompletion(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	provider, err := iteracompute.NewIteraComputeProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
	}, nil)
	if err != nil {
		b.Fatalf("NewIteraComputeProvider failed: %v", err)
	}
	key := schemas.Key{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	msg := "hi"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: &msg},
		}},
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := provider.ChatCompletion(bctx, key, req); berr != nil {
			b.Fatalf("ChatCompletion failed: %+v", berr)
		}
	}
}

func BenchmarkIteraComputeChatCompletionSharedHandler(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	client := &fasthttp.Client{}
	key := schemas.Key{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	msg := "hi"
	req := &schemas.BifrostChatRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: &msg},
		}},
	}
	url := srv.URL + "/v1/chat/completions"
	authHeader := openai.BearerAuthHeader(key)

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := openai.HandleOpenAIChatCompletionRequest(bctx, client, url, req, authHeader, nil, false, false, schemas.IteraCompute, nil, nil, nil, nil); berr != nil {
			b.Fatalf("HandleOpenAIChatCompletionRequest failed: %+v", berr)
		}
	}
}

func BenchmarkIteraComputeResponses(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	provider, err := iteracompute.NewIteraComputeProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: srv.URL, AllowPrivateNetwork: true},
	}, nil)
	if err != nil {
		b.Fatalf("NewIteraComputeProvider failed: %v", err)
	}
	key := schemas.Key{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	msg := "hi"
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &msg},
		}},
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := provider.Responses(bctx, key, req); berr != nil {
			b.Fatalf("Responses failed: %+v", berr)
		}
	}
}

func BenchmarkIteraComputeResponsesSharedHandler(b *testing.B) {
	srv := newIteraComputeBenchServer()
	defer srv.Close()

	client := &fasthttp.Client{}
	key := schemas.Key{Value: *schemas.NewSecretVar("ic-bench-key"), Models: []string{"*"}}
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	msg := "hi"
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.IteraCompute,
		Model:    "Auto",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &msg},
		}},
	}
	url := srv.URL + "/v1/responses"
	authHeader := openai.BearerAuthHeader(key)

	b.ReportAllocs()
	for b.Loop() {
		if _, berr := openai.HandleOpenAIResponsesRequest(bctx, client, url, req, authHeader, nil, false, false, schemas.IteraCompute, nil, nil, nil, nil); berr != nil {
			b.Fatalf("HandleOpenAIResponsesRequest failed: %+v", berr)
		}
	}
}

func TestIteraCompute(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("ITERACOMPUTE_API_KEY")) == "" {
		t.Skip("Skipping IteraCompute live tests because ITERACOMPUTE_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.IteraCompute,
		ChatModel: "Auto",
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

	t.Run("IteraComputeTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}
