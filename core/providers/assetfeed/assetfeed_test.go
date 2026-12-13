package assetfeed_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/assetfeed"
	"github.com/maximhq/bifrost/core/providers/kimchi"
	"github.com/maximhq/bifrost/core/schemas"
)

type capturedRequest struct {
	method string
	path   string
	auth   string
	body   map[string]any
}

// newMockAssetFeed starts a server that records each request and replies with the handler registered for "METHOD /path".
func newMockAssetFeed(t *testing.T, handlers map[string]http.HandlerFunc) (*assetfeed.AssetFeedProvider, func() []capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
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

	provider, err := assetfeed.NewAssetFeedProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        server.URL + "/api/v1/models/",
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("NewAssetFeedProvider: %v", err)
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

func testContext(t *testing.T) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func testKey() schemas.Key {
	return schemas.Key{Value: *schemas.NewSecretVar("test-key"), Models: []string{"*"}}
}

// TestAssetFeedDefaultBaseURL checks that the constructor fills in AssetFeed's base URL when the config leaves it empty.
func TestAssetFeedDefaultBaseURL(t *testing.T) {
	config := &schemas.ProviderConfig{}
	if _, err := assetfeed.NewAssetFeedProvider(config, bifrost.NewNoOpLogger()); err != nil {
		t.Fatalf("NewAssetFeedProvider: %v", err)
	}
	want := "https://api.assetfeed.com/api/v1/models"
	if config.NetworkConfig.BaseURL != want {
		t.Fatalf("BaseURL = %q, want %q", config.NetworkConfig.BaseURL, want)
	}
}

// TestAssetFeedEmbedding pins the path, the bearer key, the full model id and the input_type extra param.
func TestAssetFeedEmbedding(t *testing.T) {
	provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
		"POST /api/v1/models/embeddings": jsonResponse(`{"object":"list","model":"assetfeed/assetfeed-embed-v1","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`),
	})
	ctx := testContext(t)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	resp, err := provider.Embedding(ctx, testKey(), &schemas.BifrostEmbeddingRequest{
		Provider: schemas.AssetFeed,
		Model:    "assetfeed-embed-v1",
		Input: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("hi")}}},
		},
		Params: &schemas.EmbeddingParameters{
			Dimensions:  schemas.Ptr(512),
			ExtraParams: map[string]interface{}{"input_type": "query"},
		},
	})
	if err != nil {
		t.Fatalf("Embedding: %v", err.Error.Message)
	}
	if resp == nil || len(resp.Data) != 1 {
		t.Fatalf("unexpected embedding response: %#v", resp)
	}
	if resp.Model != "assetfeed-embed-v1" {
		t.Errorf("response model = %q, want the unprefixed request model", resp.Model)
	}

	reqs := captured()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	got := reqs[0]
	if got.auth != "Bearer test-key" {
		t.Errorf("Authorization = %q, want Bearer test-key", got.auth)
	}
	if got.body["model"] != "assetfeed/assetfeed-embed-v1" {
		t.Errorf("model = %v, want assetfeed/assetfeed-embed-v1", got.body["model"])
	}
	if got.body["input_type"] != "query" {
		t.Errorf("input_type = %v, want query", got.body["input_type"])
	}
	if got.body["dimensions"] != float64(512) {
		t.Errorf("dimensions = %v, want 512", got.body["dimensions"])
	}
}

// TestAssetFeedRerank checks the Cohere-style body and that results come back sorted by score.
func TestAssetFeedRerank(t *testing.T) {
	provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
		"POST /api/v1/models/rerank": jsonResponse(`{"results":[{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.9}]}`),
	})

	resp, err := provider.Rerank(testContext(t), testKey(), &schemas.BifrostRerankRequest{
		Provider:  schemas.AssetFeed,
		Model:     "assetfeed/assetfeed-rerank-v1",
		Query:     "rate decision",
		Documents: []schemas.RerankDocument{{Text: "weather"}, {Text: "central bank raises rates"}},
		Params:    &schemas.RerankParameters{TopN: schemas.Ptr(2)},
	})
	if err != nil {
		t.Fatalf("Rerank: %v", err.Error.Message)
	}
	if len(resp.Results) != 2 || resp.Results[0].Index != 1 || resp.Results[0].RelevanceScore != 0.9 {
		t.Fatalf("unexpected rerank results: %#v", resp.Results)
	}
	if resp.Model != "assetfeed/assetfeed-rerank-v1" {
		t.Errorf("response model = %q", resp.Model)
	}

	reqs := captured()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	body := reqs[0].body
	if body["model"] != "assetfeed/assetfeed-rerank-v1" {
		t.Errorf("model = %v, want assetfeed/assetfeed-rerank-v1 (no doubled prefix)", body["model"])
	}
	if body["query"] != "rate decision" || body["top_n"] != float64(2) {
		t.Errorf("unexpected body: %#v", body)
	}
	if docs, _ := body["documents"].([]any); len(docs) != 2 {
		t.Errorf("documents = %#v", body["documents"])
	}
}

// TestAssetFeedOCRChat checks that an image_url part reaches the chat completions path unchanged.
func TestAssetFeedOCRChat(t *testing.T) {
	provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
		"POST /api/v1/models/chat/completions": jsonResponse(`{"id":"c1","object":"chat.completion","created":1,"model":"assetfeed/assetfeed-ocr-v1","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"TOTAL 42.00"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`),
	})

	resp, err := provider.ChatCompletion(testContext(t), testKey(), &schemas.BifrostChatRequest{
		Provider: schemas.AssetFeed,
		Model:    "assetfeed-ocr-v1",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type:           schemas.ChatContentBlockTypeImage,
				ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,AAAA"},
			}}},
		}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err.Error.Message)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message == nil || resp.Choices[0].Message.Content == nil || *resp.Choices[0].Message.Content.ContentStr != "TOTAL 42.00" {
		t.Fatalf("unexpected chat response: %#v", resp)
	}
	if resp.Model != "assetfeed-ocr-v1" {
		t.Errorf("response model = %q, want the unprefixed request model", resp.Model)
	}

	reqs := captured()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	body := reqs[0].body
	if body["model"] != "assetfeed/assetfeed-ocr-v1" {
		t.Errorf("model = %v, want assetfeed/assetfeed-ocr-v1", body["model"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %#v", body["messages"])
	}
	parts, _ := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 1 || parts[0].(map[string]any)["type"] != "image_url" {
		t.Errorf("content = %#v, want one image_url part", msgs[0])
	}
}

// TestAssetFeedListModels checks that listing models calls the public models path.
func TestAssetFeedListModels(t *testing.T) {
	provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
		"GET /api/v1/models/models": jsonResponse(`{"object":"list","data":[{"id":"assetfeed/assetfeed-rerank-v1","object":"model","owned_by":"assetfeed"}]}`),
	})
	if _, err := provider.ListModels(testContext(t), []schemas.Key{testKey()}, &schemas.BifrostListModelsRequest{Provider: schemas.AssetFeed}); err != nil {
		t.Fatalf("ListModels: %v", err.Error.Message)
	}
	if reqs := captured(); len(reqs) != 1 || reqs[0].method != "GET" {
		t.Fatalf("unexpected upstream requests: %#v", reqs)
	}
}

// TestAssetFeedUnsupportedOperations checks that operations AssetFeed does not serve fail without a network call.
func TestAssetFeedUnsupportedOperations(t *testing.T) {
	provider, captured := newMockAssetFeed(t, nil)
	ctx := testContext(t)

	if _, err := provider.TextCompletion(ctx, testKey(), &schemas.BifrostTextCompletionRequest{Provider: schemas.AssetFeed, Model: "assetfeed-ocr-v1"}); err == nil {
		t.Error("TextCompletion: expected an unsupported-operation error")
	}
	if _, err := provider.ChatCompletionStream(ctx, nil, nil, testKey(), &schemas.BifrostChatRequest{Provider: schemas.AssetFeed, Model: "assetfeed-ocr-v1"}); err == nil {
		t.Error("ChatCompletionStream: expected an unsupported-operation error")
	}
	if _, err := provider.Responses(ctx, testKey(), &schemas.BifrostResponsesRequest{Provider: schemas.AssetFeed, Model: "assetfeed-ocr-v1"}); err == nil {
		t.Error("Responses: expected an unsupported-operation error")
	}
	if reqs := captured(); len(reqs) != 0 {
		t.Errorf("expected no upstream requests, got %d", len(reqs))
	}
}

// TestAssetFeedLargePayloadKeepsModelPrefix checks that large-payload passthrough sends the full model id upstream,
// like the parsed path. The shared handler would otherwise strip the "assetfeed/" prefix from the streamed body.
func TestAssetFeedLargePayloadKeepsModelPrefix(t *testing.T) {
	cases := []struct {
		name, path, model string
		call              func(p *assetfeed.AssetFeedProvider, ctx *schemas.BifrostContext) *schemas.BifrostError
	}{
		{"chat", "/api/v1/models/chat/completions", "assetfeed/assetfeed-ocr-v1", func(p *assetfeed.AssetFeedProvider, ctx *schemas.BifrostContext) *schemas.BifrostError {
			_, err := p.ChatCompletion(ctx, testKey(), &schemas.BifrostChatRequest{Provider: schemas.AssetFeed, Model: "assetfeed-ocr-v1"})
			return err
		}},
		{"rerank", "/api/v1/models/rerank", "assetfeed/assetfeed-rerank-v1", func(p *assetfeed.AssetFeedProvider, ctx *schemas.BifrostContext) *schemas.BifrostError {
			_, err := p.Rerank(ctx, testKey(), &schemas.BifrostRerankRequest{Provider: schemas.AssetFeed, Model: "assetfeed-rerank-v1"})
			return err
		}},
		{"embedding", "/api/v1/models/embeddings", "assetfeed/assetfeed-embed-v1", func(p *assetfeed.AssetFeedProvider, ctx *schemas.BifrostContext) *schemas.BifrostError {
			_, err := p.Embedding(ctx, testKey(), &schemas.BifrostEmbeddingRequest{Provider: schemas.AssetFeed, Model: "assetfeed-embed-v1"})
			return err
		}},
	}
	for _, tc := range cases {
		bare := tc.model[len("assetfeed/"):]
		for _, sent := range []string{tc.model, "assetfeed/" + tc.model, bare} {
			t.Run(tc.name+"/"+sent, func(t *testing.T) {
				provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
					"POST " + tc.path: jsonResponse(`{"results":[],"data":[],"choices":[],"usage":{}}`),
				})
				body := []byte(`{"model":"` + sent + `","input":"x"}`)
				ctx := testContext(t)
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, bytes.NewReader(body))
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, len(body))
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, "application/json")
				meta := &schemas.LargePayloadMetadata{Model: sent}
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, meta)

				tc.call(provider, ctx)

				reqs := captured()
				if len(reqs) != 1 {
					t.Fatalf("expected 1 upstream request, got %d", len(reqs))
				}
				if got := reqs[0].body["model"]; got != tc.model {
					t.Errorf("upstream model = %v, want %s", got, tc.model)
				}
				if meta.Model != sent {
					t.Errorf("context metadata model was changed to %q", meta.Model)
				}
				if ctx.Value(schemas.BifrostContextKeyLargePayloadMetadata) != meta {
					t.Error("context metadata was not restored")
				}
			})
		}
	}
}

// TestAssetFeedLargePayloadUsesAliasedModel checks that the streamed body carries the model after key alias mapping,
// not the alias the client sent.
func TestAssetFeedLargePayloadUsesAliasedModel(t *testing.T) {
	provider, captured := newMockAssetFeed(t, map[string]http.HandlerFunc{
		"POST /api/v1/models/embeddings": jsonResponse(`{"data":[],"usage":{}}`),
	})
	body := []byte(`{"model":"assetfeed/my-embed","input":"x"}`)
	ctx := testContext(t)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, bytes.NewReader(body))
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, len(body))
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, "application/json")
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, &schemas.LargePayloadMetadata{Model: "assetfeed/my-embed"})

	// The request model is what the alias resolved to.
	_, _ = provider.Embedding(ctx, testKey(), &schemas.BifrostEmbeddingRequest{Provider: schemas.AssetFeed, Model: "assetfeed-embed-v1"})

	reqs := captured()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(reqs))
	}
	if got := reqs[0].body["model"]; got != "assetfeed/assetfeed-embed-v1" {
		t.Errorf("upstream model = %v, want assetfeed/assetfeed-embed-v1", got)
	}
}

// benchServer replies to every request with a fixed body, so the benchmarks measure provider code and not the mock.
func benchServer(b *testing.B, body string) *httptest.Server {
	b.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	b.Cleanup(server.Close)
	return server
}

func benchConfig(url string) *schemas.ProviderConfig {
	return &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: url, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true}}
}

const (
	benchEmbeddingBody = `{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`
	benchChatBody      = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
)

func benchEmbeddingRequest(provider schemas.ModelProvider, model string) *schemas.BifrostEmbeddingRequest {
	return &schemas.BifrostEmbeddingRequest{
		Provider: provider,
		Model:    model,
		Input:    []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("hi")}}}},
	}
}

func benchChatRequest(provider schemas.ModelProvider, model string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: provider,
		Model:    model,
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

// The AssetFeed benchmarks add the request copy, the model-id rewrite and the large-payload check on top of the shared
// OpenAI handler. The Kimchi benchmarks run the same handler with none of them, against the same mock, as the baseline.
func BenchmarkAssetFeedEmbedding(b *testing.B) {
	server := benchServer(b, benchEmbeddingBody)
	provider, _ := assetfeed.NewAssetFeedProvider(benchConfig(server.URL), bifrost.NewNoOpLogger())
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), time.Minute)
	defer cancel()
	req := benchEmbeddingRequest(schemas.AssetFeed, "assetfeed-embed-v1")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := provider.Embedding(ctx, testKey(), req); err != nil {
			b.Fatal(err.Error.Message)
		}
	}
}

func BenchmarkKimchiEmbeddingBaseline(b *testing.B) {
	server := benchServer(b, benchEmbeddingBody)
	provider, _ := kimchi.NewKimchiProvider(benchConfig(server.URL), bifrost.NewNoOpLogger())
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), time.Minute)
	defer cancel()
	req := benchEmbeddingRequest(schemas.Kimchi, "embed")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := provider.Embedding(ctx, testKey(), req); err != nil {
			b.Fatal(err.Error.Message)
		}
	}
}

func BenchmarkAssetFeedChatCompletion(b *testing.B) {
	server := benchServer(b, benchChatBody)
	provider, _ := assetfeed.NewAssetFeedProvider(benchConfig(server.URL), bifrost.NewNoOpLogger())
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), time.Minute)
	defer cancel()
	req := benchChatRequest(schemas.AssetFeed, "assetfeed-ocr-v1")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := provider.ChatCompletion(ctx, testKey(), req); err != nil {
			b.Fatal(err.Error.Message)
		}
	}
}

func BenchmarkKimchiChatCompletionBaseline(b *testing.B) {
	server := benchServer(b, benchChatBody)
	provider, _ := kimchi.NewKimchiProvider(benchConfig(server.URL), bifrost.NewNoOpLogger())
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), time.Minute)
	defer cancel()
	req := benchChatRequest(schemas.Kimchi, "chat")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := provider.ChatCompletion(ctx, testKey(), req); err != nil {
			b.Fatal(err.Error.Message)
		}
	}
}
