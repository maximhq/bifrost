package semanticcache

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/vectorstore"
)

// TestCacheTypeDirectOnly tests that CacheTypeKey set to "direct" only performs direct hash matching
func TestCacheTypeDirectOnly(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	// First, cache a response using CacheTypeDirect so it is stored under the deterministic ID
	ctx1 := CreateContextWithCacheKeyAndType(t, "test-cache-type-direct", CacheTypeDirect)
	testRequest := CreateBasicChatRequest("What is Bifrost?", 0.7, 50)

	t.Log("Making first request to populate cache...")
	response1, err1 := setup.Client.ChatCompletionRequest(ctx1, testRequest)
	if err1 != nil {
		t.Skipf("upstream request error, skipping test: %v", err1)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})

	WaitForCache(setup.Plugin)

	// Now test with CacheTypeKey set to direct only
	ctx2 := CreateContextWithCacheKeyAndType(t, "test-cache-type-direct", CacheTypeDirect)

	t.Log("Making second request with CacheTypeKey=direct...")
	response2, err2 := setup.Client.ChatCompletionRequest(ctx2, testRequest)
	if err2 != nil {
		t.Fatalf("Second request failed: %v", err2.Error.Message)
	}

	// Should be a cache hit from direct search
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, "direct")

	t.Log("✅ CacheTypeKey=direct correctly performs only direct hash matching")
}

// TestCacheTypeSemanticOnly tests that CacheTypeKey set to "semantic" only performs semantic search
func TestCacheTypeSemanticOnly(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	// First, cache a response using normal behavior
	ctx1 := CreateContextWithCacheKey(t, "test-cache-type-semantic")
	testRequest := CreateBasicChatRequest("Explain machine learning concepts", 0.7, 50)

	t.Log("Making first request to populate cache...")
	response1, err1 := setup.Client.ChatCompletionRequest(ctx1, testRequest)
	if err1 != nil {
		t.Skipf("upstream request error, skipping test: %v", err1)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})

	WaitForCache(setup.Plugin)

	// Test with slightly different wording that should match semantically but not directly
	similarRequest := CreateBasicChatRequest("Can you explain concepts in machine learning", 0.7, 50)

	// Try with semantic-only search
	ctx2 := CreateContextWithCacheKeyAndType(t, "test-cache-type-semantic", CacheTypeSemantic)

	t.Log("Making second request with similar content and CacheTypeKey=semantic...")
	response2, err2 := setup.Client.ChatCompletionRequest(ctx2, similarRequest)
	if err2 != nil {
		if err2.Error != nil {
			t.Fatalf("Second request failed: %v", err2.Error.Message)
		} else {
			t.Fatalf("Second request failed: %v", err2)
		}
	}

	// This might be a cache hit if semantic similarity is high enough.
	// Hit/miss is similarity-dependent, but cache metadata must be stamped either
	// way — semantic search ran. This catches a regression where the stamping
	// stops without making the test flake on similarity scores.
	if response2.ExtraFields.CacheDebug == nil {
		t.Fatal("expected CacheDebug to be stamped on the response (semantic search should have run)")
	}
	if response2.ExtraFields.CacheDebug.CacheHit {
		AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, "semantic")
		t.Log("✅ CacheTypeKey=semantic correctly found semantic match")
	} else {
		t.Log("ℹ️  No semantic match found (threshold may be too high for these similar phrases)")
		AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2})
	}

	t.Log("✅ CacheTypeKey=semantic correctly performs only semantic search")
}

// TestCacheTypeDirectWithSemanticFallback tests the default behavior (both direct and semantic)
func TestCacheTypeDirectWithSemanticFallback(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	// Cache a response first
	ctx1 := CreateContextWithCacheKey(t, "test-cache-type-fallback")
	testRequest := CreateBasicChatRequest("Define artificial intelligence", 0.7, 50)

	t.Log("Making first request to populate cache...")
	response1, err1 := setup.Client.ChatCompletionRequest(ctx1, testRequest)
	if err1 != nil {
		t.Skipf("upstream request error, skipping test: %v", err1)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})

	WaitForCache(setup.Plugin)

	// Test exact match (should hit direct cache)
	ctx2 := CreateContextWithCacheKey(t, "test-cache-type-fallback")

	t.Log("Making second identical request (should hit direct cache)...")
	response2, err2 := setup.Client.ChatCompletionRequest(ctx2, testRequest)
	if err2 != nil {
		if err2.Error != nil {
			t.Fatalf("Second request failed: %v", err2.Error.Message)
		} else {
			t.Fatalf("Second request failed: %v", err2)
		}
	}
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, "direct")

	// Test similar request (should potentially hit semantic cache)
	similarRequest := CreateBasicChatRequest("What is artificial intelligence", 0.7, 50)

	t.Log("Making third similar request (should attempt semantic match)...")
	response3, err3 := setup.Client.ChatCompletionRequest(ctx2, similarRequest)
	if err3 != nil {
		t.Fatalf("Third request failed: %v", err3)
	}

	// May or may not be a cache hit depending on semantic similarity, but
	// Cache metadata must be stamped (regression guard).
	if response3.ExtraFields.CacheDebug == nil {
		t.Fatal("expected CacheDebug to be stamped on the response")
	}
	if response3.ExtraFields.CacheDebug.CacheHit {
		AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response3}, "semantic")
		t.Log("✅ Default behavior correctly found semantic match")
	} else {
		t.Log("ℹ️  No semantic match found (normal for different wording)")
		AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response3})
	}

	t.Log("✅ Default behavior correctly attempts both direct and semantic search")
}

// TestCacheTypeInvalidValue tests behavior with invalid CacheTypeKey values:
// the plugin must fall back to default behavior (try both direct + semantic)
// rather than disable caching entirely.
func TestCacheTypeInvalidValue(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	testRequest := CreateBasicChatRequest("Test invalid cache type", 0.7, 50)

	// First request with invalid CacheTypeKey — must be a miss but ALSO must
	// have caused the response to be cached (fallback to default behavior).
	ctx1 := CreateContextWithCacheKey(t, "test-invalid-cache-type")
	ctx1 = ctx1.WithValue(CacheTypeKey, "invalid_type")

	t.Log("Making first request with invalid CacheTypeKey value...")
	response1, err := setup.Client.ChatCompletionRequest(ctx1, testRequest)
	if err != nil {
		t.Skipf("upstream request error, skipping test: %v", err)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})

	WaitForCache(setup.Plugin)

	// Second identical request — fallback should mean the entry was written
	// the first time, so this must hit (proves the invalid value didn't
	// disable caching as a side effect).
	ctx2 := CreateContextWithCacheKey(t, "test-invalid-cache-type")
	ctx2 = ctx2.WithValue(CacheTypeKey, "invalid_type")
	t.Log("Making second identical request — must hit cache, proving fallback to default cached the first call...")
	response2, err := setup.Client.ChatCompletionRequest(ctx2, testRequest)
	if err != nil {
		t.Fatalf("Second request failed: %v", err)
	}
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, string(CacheTypeDirect))

	t.Log("✅ Invalid CacheTypeKey value falls back to default behavior (caching works)")
}

// TestCacheTypeWithEmbeddingRequests tests CacheTypeKey behavior with embedding requests
func TestCacheTypeWithEmbeddingRequests(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	embeddingRequest := CreateEmbeddingRequest([]string{"Test embedding with cache type"})

	// Cache first request
	ctx1 := CreateContextWithCacheKey(t, "test-embedding-cache-type")
	t.Log("Making first embedding request...")
	response1, err1 := setup.Client.EmbeddingRequest(ctx1, embeddingRequest)
	if err1 != nil {
		t.Skipf("upstream request error, skipping test: %v", err1)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{EmbeddingResponse: response1})

	WaitForCache(setup.Plugin)

	// Test with direct-only cache type
	ctx2 := CreateContextWithCacheKeyAndType(t, "test-embedding-cache-type", CacheTypeDirect)
	t.Log("Making second embedding request with CacheTypeKey=direct...")
	response2, err2 := setup.Client.EmbeddingRequest(ctx2, embeddingRequest)
	if err2 != nil {
		if err2.Error != nil {
			t.Fatalf("Second request failed: %v", err2.Error.Message)
		} else {
			t.Fatalf("Second request failed: %v", err2)
		}
	}
	AssertCacheHit(t, &schemas.BifrostResponse{EmbeddingResponse: response2}, "direct")

	// Test with semantic-only cache type (should not find semantic match for embeddings)
	ctx3 := CreateContextWithCacheKeyAndType(t, "test-embedding-cache-type", CacheTypeSemantic)
	t.Log("Making third embedding request with CacheTypeKey=semantic...")
	response3, err3 := setup.Client.EmbeddingRequest(ctx3, embeddingRequest)
	if err3 != nil {
		t.Fatalf("Third request failed: %v", err3)
	}
	// Semantic search should be skipped for embedding requests
	AssertNoCacheHit(t, &schemas.BifrostResponse{EmbeddingResponse: response3})

	t.Log("✅ CacheTypeKey works correctly with embedding requests")
}

// TestCacheTypePerformanceCharacteristics tests that different cache types have expected performance
func TestCacheTypePerformanceCharacteristics(t *testing.T) {
	t.Parallel()
	setup := NewTestSetup(t)
	defer setup.Cleanup()

	testRequest := CreateBasicChatRequest("Performance test for cache types", 0.7, 50)

	// Cache first request using CacheTypeDirect so it is stored under the deterministic ID
	ctx1 := CreateContextWithCacheKeyAndType(t, "test-cache-performance", CacheTypeDirect)
	t.Log("Making first request to populate cache...")
	response1, err1 := setup.Client.ChatCompletionRequest(ctx1, testRequest)
	if err1 != nil {
		t.Skipf("upstream request error, skipping test: %v", err1)
	}
	AssertNoCacheHit(t, &schemas.BifrostResponse{ChatResponse: response1})

	WaitForCache(setup.Plugin)

	// Test direct-only performance
	ctx2 := CreateContextWithCacheKeyAndType(t, "test-cache-performance", CacheTypeDirect)
	start2 := time.Now()
	response2, err2 := setup.Client.ChatCompletionRequest(ctx2, testRequest)
	duration2 := time.Since(start2)
	if err2 != nil {
		t.Fatalf("Direct cache request failed: %v", err2)
	}
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response2}, "direct")

	t.Logf("Direct cache lookup took: %v", duration2)

	// Test default behavior (both direct and semantic) performance
	ctx3 := CreateContextWithCacheKey(t, "test-cache-performance")
	start3 := time.Now()
	response3, err3 := setup.Client.ChatCompletionRequest(ctx3, testRequest)
	duration3 := time.Since(start3)
	if err3 != nil {
		t.Fatalf("Default cache request failed: %v", err3)
	}
	AssertCacheHit(t, &schemas.BifrostResponse{ChatResponse: response3}, "direct")

	t.Logf("Default cache lookup took: %v", duration3)

	// Both lookups hit direct cache so both must be substantially faster than
	// a real upstream call. Compare against an upper bound rather than each
	// other (relative comparisons flake under CI load); 1s is generous and
	// still proves a cached lookup didn't silently hit the network.
	const upperBoundForCacheLookup = 1 * time.Second
	if duration2 > upperBoundForCacheLookup {
		t.Errorf("direct-only cache lookup took %v, expected < %v (provider likely called)", duration2, upperBoundForCacheLookup)
	}
	if duration3 > upperBoundForCacheLookup {
		t.Errorf("default-mode cache lookup took %v, expected < %v (provider likely called)", duration3, upperBoundForCacheLookup)
	}
	t.Log("✅ Cache type performance characteristics validated")
}

type directFastPathStore struct {
	chunks         map[string]vectorstore.SearchResult
	addIDs         []string
	getChunkCalls  int
	getAllCalls    int
	lastGetChunkID string
	lastGetAllCtx  context.Context
	getAllErr      error
}

func newDirectFastPathStore() *directFastPathStore {
	return &directFastPathStore{
		chunks: make(map[string]vectorstore.SearchResult),
	}
}

func (s *directFastPathStore) Ping(ctx context.Context) error { return nil }

func (s *directFastPathStore) CreateNamespace(ctx context.Context, namespace string, dimension int, properties map[string]vectorstore.VectorStoreProperties) error {
	return nil
}

func (s *directFastPathStore) ListNamespaces(ctx context.Context, prefix string) ([]string, error) {
	return nil, nil
}

func (s *directFastPathStore) DeleteNamespace(ctx context.Context, namespace string) error {
	return nil
}

func (s *directFastPathStore) GetChunk(ctx context.Context, namespace string, id string) (vectorstore.SearchResult, error) {
	s.getChunkCalls++
	s.lastGetChunkID = id
	result, ok := s.chunks[id]
	if !ok {
		return vectorstore.SearchResult{}, vectorstore.ErrNotFound
	}
	return result, nil
}

func (s *directFastPathStore) GetChunks(ctx context.Context, namespace string, ids []string) ([]vectorstore.SearchResult, error) {
	return nil, vectorstore.ErrNotSupported
}

func (s *directFastPathStore) GetAll(ctx context.Context, namespace string, queries []vectorstore.Query, selectFields []string, cursor *string, limit int64) ([]vectorstore.SearchResult, *string, error) {
	s.getAllCalls++
	s.lastGetAllCtx = ctx
	if s.getAllErr != nil {
		return nil, nil, s.getAllErr
	}
	return nil, nil, vectorstore.ErrNotSupported
}

func (s *directFastPathStore) GetNearest(ctx context.Context, namespace string, vector []float32, queries []vectorstore.Query, selectFields []string, threshold float64, limit int64) ([]vectorstore.SearchResult, error) {
	return nil, vectorstore.ErrNotSupported
}

func (s *directFastPathStore) RequiresVectors() bool { return false }

func (s *directFastPathStore) Add(ctx context.Context, namespace string, id string, embedding []float32, metadata map[string]interface{}) error {
	s.addIDs = append(s.addIDs, id)
	s.chunks[id] = vectorstore.SearchResult{
		ID:         id,
		Properties: metadata,
	}
	return nil
}

func (s *directFastPathStore) Delete(ctx context.Context, namespace string, id string) error {
	return nil
}

func (s *directFastPathStore) DeleteAll(ctx context.Context, namespace string, queries []vectorstore.Query) ([]vectorstore.DeleteResult, error) {
	return nil, vectorstore.ErrNotSupported
}

func (s *directFastPathStore) Close(ctx context.Context, namespace string) error { return nil }

func newCrossProviderChatRequest(provider schemas.ModelProvider, model string, requestType schemas.RequestType, prompt string) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: requestType,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: provider,
			Model:    model,
			Input: []schemas.ChatMessage{
				{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: bifrost.Ptr(prompt),
					},
				},
			},
		},
	}
}

func TestDirectCacheHitPreservesCachedProviderMetadataAcrossProviders(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	config := getDefaultTestConfig()
	config.CacheByProvider = bifrost.Ptr(false)
	config.CacheByModel = bifrost.Ptr(false)
	config.ConversationHistoryThreshold = DefaultConversationHistoryThreshold
	plugin := &Plugin{
		store:  store,
		config: config,
		logger: logger,
	}

	const cacheKey = "cross-provider-direct-single"
	const prompt = "Explain green threading in Go in one short sentence."

	seedCtx := CreateContextWithCacheKeyAndType(t, cacheKey, CacheTypeDirect)
	seedReq := newCrossProviderChatRequest(schemas.OpenAI, "gpt-5.2", schemas.ChatCompletionRequest, prompt)

	_, shortCircuit, err := plugin.PreLLMHook(seedCtx, seedReq)
	if err != nil {
		t.Fatalf("seed PreLLMHook failed: %v", err)
	}
	if shortCircuit != nil {
		t.Fatal("expected seed request to miss cache")
	}

	seedResponse := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ID: "cross-provider-direct-single",
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role: schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{
								ContentStr: bifrost.Ptr("Go schedules lightweight goroutines in user space onto a smaller pool of OS threads."),
							},
						},
					},
				},
			},
			ExtraFields: schemas.BifrostResponseExtraFields{
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-5.2",
				ResolvedModelUsed:      "gpt-5.2",
				RequestType:            schemas.ChatCompletionRequest,
			},
		},
	}

	if _, _, err = plugin.PostLLMHook(seedCtx, seedResponse, nil); err != nil {
		t.Fatalf("seed PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()

	hitCtx := CreateContextWithCacheKeyAndType(t, cacheKey, CacheTypeDirect)
	hitReq := newCrossProviderChatRequest(schemas.Anthropic, "claude-sonnet-4-6", schemas.ChatCompletionRequest, prompt)

	_, shortCircuit, err = plugin.PreLLMHook(hitCtx, hitReq)
	if err != nil {
		t.Fatalf("hit PreLLMHook failed: %v", err)
	}
	if shortCircuit == nil || shortCircuit.Response == nil || shortCircuit.Response.ChatResponse == nil {
		t.Fatal("expected cross-provider direct cache hit to return a response")
	}

	extraFields := shortCircuit.Response.ChatResponse.ExtraFields
	if extraFields.Provider != schemas.OpenAI {
		t.Fatalf("expected cached provider %q, got %q", schemas.OpenAI, extraFields.Provider)
	}
	if extraFields.OriginalModelRequested != "gpt-5.2" {
		t.Fatalf("expected OriginalModelRequested %q, got %q", "gpt-5.2", extraFields.OriginalModelRequested)
	}
	if extraFields.ResolvedModelUsed != "gpt-5.2" {
		t.Fatalf("expected ResolvedModelUsed %q, got %q", "gpt-5.2", extraFields.ResolvedModelUsed)
	}
	if extraFields.CacheDebug == nil {
		t.Fatal("expected cache_debug on cache hit")
	}
	if !extraFields.CacheDebug.CacheHit {
		t.Fatal("expected cache hit to be marked in cache_debug")
	}
	if extraFields.CacheDebug.HitType == nil || *extraFields.CacheDebug.HitType != string(CacheTypeDirect) {
		t.Fatalf("expected hit_type %q, got %v", CacheTypeDirect, extraFields.CacheDebug.HitType)
	}
	if extraFields.CacheDebug.RequestedProvider == nil || *extraFields.CacheDebug.RequestedProvider != string(schemas.Anthropic) {
		t.Fatalf("expected requested_provider %q, got %v", schemas.Anthropic, extraFields.CacheDebug.RequestedProvider)
	}
	if extraFields.CacheDebug.RequestedModel == nil || *extraFields.CacheDebug.RequestedModel != "claude-sonnet-4-6" {
		t.Fatalf("expected requested_model %q, got %v", "claude-sonnet-4-6", extraFields.CacheDebug.RequestedModel)
	}
}

func TestStreamingDirectCacheHitPreservesCachedProviderMetadataAcrossProviders(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	config := getDefaultTestConfig()
	config.CacheByProvider = bifrost.Ptr(false)
	config.CacheByModel = bifrost.Ptr(false)
	config.ConversationHistoryThreshold = DefaultConversationHistoryThreshold
	plugin := &Plugin{
		store:  store,
		config: config,
		logger: logger,
	}

	const cacheKey = "cross-provider-direct-stream"
	const prompt = "Explain green threading in Go in one short sentence."

	seedCtx := CreateContextWithCacheKeyAndType(t, cacheKey, CacheTypeDirect)
	seedReq := newCrossProviderChatRequest(schemas.OpenAI, "gpt-5.2", schemas.ChatCompletionStreamRequest, prompt)

	_, shortCircuit, err := plugin.PreLLMHook(seedCtx, seedReq)
	if err != nil {
		t.Fatalf("seed PreLLMHook failed: %v", err)
	}
	if shortCircuit != nil {
		t.Fatal("expected seed request to miss cache")
	}

	chunks := []struct {
		content      string
		chunkIndex   int
		finishReason *string
		streamEnd    bool
	}{
		{content: "Go schedules lightweight goroutines", chunkIndex: 0, finishReason: nil, streamEnd: false},
		{content: " onto a smaller pool of OS threads.", chunkIndex: 1, finishReason: bifrost.Ptr("stop"), streamEnd: true},
	}

	for _, chunk := range chunks {
		seedCtx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, chunk.streamEnd)
		chunkResponse := &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				ID: "cross-provider-direct-stream",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index:        chunk.chunkIndex,
						FinishReason: chunk.finishReason,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{
								Content: bifrost.Ptr(chunk.content),
							},
						},
					},
				},
				ExtraFields: schemas.BifrostResponseExtraFields{
					Provider:               schemas.OpenAI,
					OriginalModelRequested: "gpt-5.2",
					ResolvedModelUsed:      "gpt-5.2",
					RequestType:            schemas.ChatCompletionStreamRequest,
					ChunkIndex:             chunk.chunkIndex,
				},
			},
		}

		if _, _, err = plugin.PostLLMHook(seedCtx, chunkResponse, nil); err != nil {
			t.Fatalf("seed PostLLMHook failed for chunk %d: %v", chunk.chunkIndex, err)
		}
		plugin.WaitForPendingOperations()
	}

	hitCtx := CreateContextWithCacheKeyAndType(t, cacheKey, CacheTypeDirect)
	hitReq := newCrossProviderChatRequest(schemas.Anthropic, "claude-sonnet-4-6", schemas.ChatCompletionStreamRequest, prompt)

	_, shortCircuit, err = plugin.PreLLMHook(hitCtx, hitReq)
	if err != nil {
		t.Fatalf("hit PreLLMHook failed: %v", err)
	}
	if shortCircuit == nil || shortCircuit.Stream == nil {
		t.Fatal("expected cross-provider streaming direct cache hit to return a stream")
	}

	chunkCount := 0
	for chunk := range shortCircuit.Stream {
		if chunk.BifrostChatResponse == nil {
			t.Fatal("expected cached chat stream chunk")
		}

		extraFields := chunk.BifrostChatResponse.ExtraFields
		if extraFields.Provider != schemas.OpenAI {
			t.Fatalf("expected cached provider %q on chunk %d, got %q", schemas.OpenAI, chunkCount, extraFields.Provider)
		}
		if extraFields.OriginalModelRequested != "gpt-5.2" {
			t.Fatalf("expected OriginalModelRequested %q on chunk %d, got %q", "gpt-5.2", chunkCount, extraFields.OriginalModelRequested)
		}
		if extraFields.ResolvedModelUsed != "gpt-5.2" {
			t.Fatalf("expected ResolvedModelUsed %q on chunk %d, got %q", "gpt-5.2", chunkCount, extraFields.ResolvedModelUsed)
		}
		if chunkCount == len(chunks)-1 {
			if extraFields.CacheDebug == nil || !extraFields.CacheDebug.CacheHit {
				t.Fatal("expected final cached stream chunk to include cache_debug cache_hit=true")
			}
			if extraFields.CacheDebug.HitType == nil || *extraFields.CacheDebug.HitType != string(CacheTypeDirect) {
				t.Fatalf("expected final stream hit_type %q, got %v", CacheTypeDirect, extraFields.CacheDebug.HitType)
			}
			if extraFields.CacheDebug.RequestedProvider == nil || *extraFields.CacheDebug.RequestedProvider != string(schemas.Anthropic) {
				t.Fatalf("expected final stream requested_provider %q, got %v", schemas.Anthropic, extraFields.CacheDebug.RequestedProvider)
			}
			if extraFields.CacheDebug.RequestedModel == nil || *extraFields.CacheDebug.RequestedModel != "claude-sonnet-4-6" {
				t.Fatalf("expected final stream requested_model %q, got %v", "claude-sonnet-4-6", extraFields.CacheDebug.RequestedModel)
			}
		}

		chunkCount++
	}

	if chunkCount != len(chunks) {
		t.Fatalf("expected %d cached stream chunks, got %d", len(chunks), chunkCount)
	}
}

// A prewarm request returns no output, so it must not share a cache entry with the
// real request that follows it on the same input.
func TestPrewarmChangesParamsHash(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	hashOf := func(reqType schemas.RequestType, options string) string {
		req := &schemas.BifrostRequest{RequestType: reqType}
		body := []byte(`{"prompt_cache_options":` + options + `}`)
		switch reqType {
		case schemas.ResponsesRequest:
			params := &schemas.ResponsesParameters{}
			if err := schemas.Unmarshal(body, params); err != nil {
				t.Fatal(err)
			}
			req.ResponsesRequest = &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-6.2-sol", Params: params}
		default:
			params := &schemas.ChatParameters{}
			if err := schemas.Unmarshal(body, params); err != nil {
				t.Fatal(err)
			}
			req.ChatRequest = &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-6.2-sol", Params: params}
		}
		metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), req)
		if err != nil {
			t.Fatal(err)
		}
		hash, err := hashMap(metadata)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	for _, reqType := range []schemas.RequestType{schemas.ResponsesRequest, schemas.ChatCompletionRequest} {
		if hashOf(reqType, `{"ttl":"30m","prewarm":true}`) == hashOf(reqType, `{"ttl":"30m"}`) {
			t.Errorf("%s: prewarm and real request share a params hash", reqType)
		}
		if hashOf(reqType, `{"ttl":"30m","prewarm":false}`) != hashOf(reqType, `{"ttl":"30m"}`) {
			t.Errorf("%s: prewarm=false must hash like an omitted prewarm", reqType)
		}
		if hashOf(reqType, `{"comparison_response_id":"resp_a"}`) == hashOf(reqType, `{"comparison_response_id":"resp_b"}`) {
			t.Errorf("%s: different comparison_response_id values share a params hash", reqType)
		}
		if hashOf(reqType, `{"comparison_response_id":"resp_a"}`) == hashOf(reqType, `{}`) {
			t.Errorf("%s: comparison_response_id must change the params hash", reqType)
		}
	}
}

// A prewarm exists to warm the provider's cache, so it must never be answered
// from (or written to) the semantic cache.
func TestPreLLMHookSkipsCacheForPrewarm(t *testing.T) {
	plugin := &Plugin{
		config: getDefaultTestConfig(),
		logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		store:  newDirectFastPathStore(),
	}
	responsesReq := CreateBasicResponsesRequest("Explain cache invalidation", 0.2, 200)
	responsesReq.Params.PromptCacheOptions = &schemas.PromptCacheOptions{Prewarm: schemas.Ptr(true)}
	chatReq := CreateBasicChatRequest("Explain cache invalidation", 0.2, 200)
	chatReq.Params.PromptCacheOptions = &schemas.PromptCacheOptions{Prewarm: schemas.Ptr(true)}
	for _, req := range []*schemas.BifrostRequest{
		{RequestType: schemas.ResponsesRequest, ResponsesRequest: responsesReq},
		{RequestType: schemas.ChatCompletionRequest, ChatRequest: chatReq},
	} {
		ctx := CreateContextWithCacheKeyAndType(t, "prewarm-"+string(req.RequestType), CacheTypeDirect)
		if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit != nil {
			t.Fatalf("%s: PreLLMHook shortCircuit=%v err=%v", req.RequestType, shortCircuit, err)
		}
		requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		if state := plugin.getCacheState(requestID); state != nil {
			t.Errorf("%s: prewarm must skip caching, got state with ParamsHash=%q", req.RequestType, state.ParamsHash)
		}
	}
}

// A safeguard classifier call judges one tool call, and its prompts differ only
// in a short transcript, so a cached verdict would be replayed for a different call.
func TestPreLLMHookSkipsCacheForSafeguardClassifier(t *testing.T) {
	plugin := &Plugin{
		config: getDefaultTestConfig(),
		logger: bifrost.NewDefaultLogger(schemas.LogLevelError),
		store:  newDirectFastPathStore(),
	}
	for _, stage := range []int{1, 2} {
		chatReq := CreateBasicChatRequest("Review this tool call", 0, 64)
		chatReq.SafeguardStage = stage
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: chatReq}
		ctx := CreateContextWithCacheKeyAndType(t, fmt.Sprintf("safeguard-stage-%d", stage), CacheTypeDirect)
		if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit != nil {
			t.Fatalf("stage %d: PreLLMHook shortCircuit=%v err=%v", stage, shortCircuit, err)
		}
		requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		if state := plugin.getCacheState(requestID); state != nil {
			t.Errorf("stage %d: classifier call must skip caching, got state with ParamsHash=%q", stage, state.ParamsHash)
		}
	}
}

// runDirectSearchForTest is a small helper for the unit tests that directly
// exercise performDirectSearch. It builds the metadata + paramsHash + state
// the way PreLLMHook would and then calls the search.
func runDirectSearchForTest(t *testing.T, plugin *Plugin, ctx *schemas.BifrostContext, req *schemas.BifrostRequest, cacheKey string) (*cacheState, *schemas.LLMPluginShortCircuit, error) {
	t.Helper()
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if requestID == "" {
		t.Fatal("test context is missing request ID")
	}
	state := plugin.createCacheState(requestID)
	metadata, err := plugin.buildRequestMetadataForCaching(state, req)
	if err != nil {
		t.Fatalf("buildRequestMetadataForCaching failed: %v", err)
	}
	paramsHash, err := hashMap(metadata)
	if err != nil {
		t.Fatalf("hashMap failed: %v", err)
	}
	state.ParamsHash = paramsHash
	sc, err := plugin.performDirectSearch(ctx, state, req, cacheKey, metadata, paramsHash)
	return state, sc, err
}

func TestCacheTypeDirectUsesChunkLookup(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	plugin := &Plugin{
		store:  store,
		config: getDefaultTestConfig(),
		logger: logger,
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("What is Bifrost?", 0.7, 50),
	}

	// First pass: warm the deterministic cache ID and learn what it is.
	ctx := CreateContextWithCacheKeyAndType(t, "chunk-fast-path", CacheTypeDirect)
	state, _, err := runDirectSearchForTest(t, plugin, ctx, req, "chunk-fast-path")
	if err != nil {
		t.Fatalf("performDirectSearch failed: %v", err)
	}
	directID := state.DirectCacheID
	if directID == "" {
		t.Fatal("expected DirectCacheID to be populated")
	}

	cachedContent := "cached response"
	cachedResponse := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role: schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{
								ContentStr: &cachedContent,
							},
						},
					},
				},
			},
		},
	}
	responseJSON, err := schemas.MarshalDeeplySorted(cachedResponse)
	if err != nil {
		t.Fatalf("failed to marshal cached response: %v", err)
	}

	store.chunks[directID] = vectorstore.SearchResult{
		ID: directID,
		Properties: map[string]interface{}{
			"response":   string(responseJSON),
			"expires_at": time.Now().Add(time.Minute).Unix(),
		},
	}

	// Second pass: should hit the chunk we just stored, via point-fetch only.
	priorChunkCalls := store.getChunkCalls
	ctx2 := CreateContextWithCacheKeyAndType(t, "chunk-fast-path", CacheTypeDirect)
	_, shortCircuit, err := runDirectSearchForTest(t, plugin, ctx2, req, "chunk-fast-path")
	if err != nil {
		t.Fatalf("second performDirectSearch failed: %v", err)
	}
	if shortCircuit == nil || shortCircuit.Response == nil || shortCircuit.Response.ChatResponse == nil {
		t.Fatal("expected direct chunk lookup to return cached response")
	}
	if store.getChunkCalls != priorChunkCalls+1 {
		t.Fatalf("expected one additional GetChunk call, got %d total", store.getChunkCalls)
	}
	if store.getAllCalls != 0 {
		t.Fatalf("expected no GetAll calls, got %d", store.getAllCalls)
	}
	if store.lastGetChunkID != directID {
		t.Fatalf("expected GetChunk to use %q, got %q", directID, store.lastGetChunkID)
	}
}

func TestDefaultDirectSearchSetsStorageIDForDeterministicWrites(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	plugin := &Plugin{
		store:  store,
		config: getDefaultTestConfig(),
		logger: logger,
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("What is Bifrost?", 0.7, 50),
	}

	ctx := CreateContextWithCacheKey(t, "default-mode")
	state, _, err := runDirectSearchForTest(t, plugin, ctx, req, "default-mode")
	if err != nil {
		t.Fatalf("performDirectSearch failed: %v", err)
	}
	if state.DirectCacheID == "" {
		t.Fatal("expected default direct search to populate state.DirectCacheID")
	}
	if store.getChunkCalls != 1 {
		t.Fatalf("expected one GetChunk call, got %d", store.getChunkCalls)
	}
}

// TestPreLLMHookResetsStateOnReusedRequestID verifies that a second PreLLMHook
// call for the same request ID overwrites any prior state instead of inheriting it.
func TestPreLLMHookResetsStateOnReusedRequestID(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	config := getDefaultTestConfig()
	config.ConversationHistoryThreshold = 3
	plugin := &Plugin{
		store:  store,
		config: config,
		logger: logger,
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("What is Bifrost?", 0.7, 50),
	}

	ctx := CreateContextWithCacheKey(t, "reused-context")
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	// Seed stale state under the same request ID.
	stale := plugin.createCacheState(requestID)
	stale.DirectCacheID = "stale-storage-id"
	stale.ParamsHash = "stale-params-hash"

	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}

	state := plugin.getCacheState(requestID)
	if state == nil {
		t.Fatal("expected cache state to be present after PreLLMHook")
	}
	if state == stale {
		t.Fatal("expected PreLLMHook to replace the stale state object")
	}
	if state.DirectCacheID == "" {
		t.Fatal("expected PreLLMHook to populate a deterministic DirectCacheID")
	}
	if state.DirectCacheID == "stale-storage-id" {
		t.Fatal("expected PreLLMHook to clear stale DirectCacheID before populating a new one")
	}
}

func TestCacheTypeDirectStoresDeterministicID(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	config := getDefaultTestConfig()
	plugin := &Plugin{
		store:  store,
		config: config,
		logger: logger,
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("What is Bifrost?", 0.7, 50),
	}
	ctx := CreateContextWithCacheKeyAndType(t, "deterministic-store", CacheTypeDirect)

	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	state := plugin.getCacheState(requestID)
	if state == nil || state.DirectCacheID == "" {
		t.Fatal("expected PreLLMHook to populate state.DirectCacheID")
	}
	directID := state.DirectCacheID

	content := "stored response"
	response := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role: schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{
								ContentStr: &content,
							},
						},
					},
				},
			},
		},
	}
	response.ChatResponse.ExtraFields.RequestType = schemas.ChatCompletionRequest

	if _, _, err := plugin.PostLLMHook(ctx, response, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}

	plugin.WaitForPendingOperations()

	if len(store.addIDs) != 1 {
		t.Fatalf("expected one store.Add call, got %d", len(store.addIDs))
	}
	if store.addIDs[0] != directID {
		t.Fatalf("expected deterministic storage id %q, got %q", directID, store.addIDs[0])
	}
	if store.addIDs[0] == requestID {
		t.Fatal("expected storage id to differ from request ID")
	}
}

func TestPostLLMHookUsesDeterministicStorageIDOutsideDirectMode(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	store := newDirectFastPathStore()
	plugin := &Plugin{
		store:  store,
		config: getDefaultTestConfig(),
		logger: logger,
	}

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: CreateBasicChatRequest("What is Bifrost?", 0.7, 50),
	}

	// Default mode (no CacheTypeKey) should still produce a deterministic
	// storage ID via the direct-search path that PreLLMHook always runs.
	ctx := CreateContextWithCacheKey(t, "default-mode-store")
	if _, _, err := plugin.PreLLMHook(ctx, req); err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	state := plugin.getCacheState(requestID)
	if state == nil || state.DirectCacheID == "" {
		t.Fatal("expected default-mode PreLLMHook to populate state.DirectCacheID")
	}
	directID := state.DirectCacheID

	content := "stored response"
	response := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{
				{
					ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
						Message: &schemas.ChatMessage{
							Role: schemas.ChatMessageRoleAssistant,
							Content: &schemas.ChatMessageContent{
								ContentStr: &content,
							},
						},
					},
				},
			},
		},
	}
	response.ChatResponse.ExtraFields.RequestType = schemas.ChatCompletionRequest

	if _, _, err := plugin.PostLLMHook(ctx, response, nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}

	plugin.WaitForPendingOperations()

	if len(store.addIDs) != 1 {
		t.Fatalf("expected one store.Add call, got %d", len(store.addIDs))
	}
	if store.addIDs[0] != directID {
		t.Fatalf("expected PostLLMHook to use deterministic storage id outside direct mode, got %q", store.addIDs[0])
	}
}

// TestCacheSeparatesRequestFamilies covers issue #7560: Chat Completions and
// Responses requests with the same cache key, input, and params must not share
// a params_hash (the semantic search filter) or a direct cache ID.
func TestCacheSeparatesRequestFamilies(t *testing.T) {
	plugin := &Plugin{
		store:  newDirectFastPathStore(),
		config: getDefaultTestConfig(),
		logger: bifrost.NewDefaultLogger(schemas.LogLevelDebug),
	}

	// Same prompt, model, and temperature, so only the endpoint differs.
	chat := func(requestType schemas.RequestType) *schemas.BifrostRequest {
		req := CreateBasicChatRequest("What is Bifrost?", 0.5, 0)
		req.Params.MaxCompletionTokens = nil
		return &schemas.BifrostRequest{RequestType: requestType, ChatRequest: req}
	}
	responses := func(requestType schemas.RequestType) *schemas.BifrostRequest {
		req := CreateBasicResponsesRequest("What is Bifrost?", 0.5, 0)
		req.Model = "gpt-4o-mini"
		req.Params.MaxOutputTokens = nil
		return &schemas.BifrostRequest{RequestType: requestType, ResponsesRequest: req}
	}

	tests := []struct {
		name       string
		a, b       *schemas.BifrostRequest
		wantShared bool
	}{
		{"chat vs responses", chat(schemas.ChatCompletionRequest), responses(schemas.ResponsesRequest), false},
		{"chat stream vs responses stream", chat(schemas.ChatCompletionStreamRequest), responses(schemas.ResponsesStreamRequest), false},
		{"websocket vs http responses stream", responses(schemas.WebSocketResponsesRequest), responses(schemas.ResponsesStreamRequest), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateA, _, err := runDirectSearchForTest(t, plugin, newBaseTestContext(), tt.a, "family")
			if err != nil {
				t.Fatalf("performDirectSearch failed: %v", err)
			}
			stateB, _, err := runDirectSearchForTest(t, plugin, newBaseTestContext(), tt.b, "family")
			if err != nil {
				t.Fatalf("performDirectSearch failed: %v", err)
			}
			if shared := stateA.ParamsHash == stateB.ParamsHash; shared != tt.wantShared {
				t.Errorf("params_hash shared = %v, want %v", shared, tt.wantShared)
			}
			if shared := stateA.DirectCacheID == stateB.DirectCacheID; shared != tt.wantShared {
				t.Errorf("direct cache ID shared = %v, want %v", shared, tt.wantShared)
			}
		})
	}

	t.Run("cached chat response is not replayed to responses", func(t *testing.T) {
		ctx := CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect)
		if _, _, err := plugin.PreLLMHook(ctx, chat(schemas.ChatCompletionRequest)); err != nil {
			t.Fatalf("PreLLMHook failed: %v", err)
		}
		response := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
		response.ChatResponse.ExtraFields.RequestType = schemas.ChatCompletionRequest
		if _, _, err := plugin.PostLLMHook(ctx, response, nil); err != nil {
			t.Fatalf("PostLLMHook failed: %v", err)
		}
		plugin.WaitForPendingOperations()

		_, shortCircuit, err := plugin.PreLLMHook(CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect), responses(schemas.ResponsesRequest))
		if err != nil {
			t.Fatalf("PreLLMHook failed: %v", err)
		}
		if shortCircuit != nil {
			t.Fatal("expected a cache miss for the responses request, got the cached chat response")
		}

		_, shortCircuit, err = plugin.PreLLMHook(CreateContextWithCacheKeyAndType(t, "", CacheTypeDirect), chat(schemas.ChatCompletionRequest))
		if err != nil {
			t.Fatalf("PreLLMHook failed: %v", err)
		}
		if shortCircuit == nil || shortCircuit.Response == nil || shortCircuit.Response.ChatResponse == nil {
			t.Fatal("expected the chat request to hit its own cached entry")
		}
	})
}

type cacheIdentity struct {
	params  string
	request string
}

func cacheIdentityForTest(tb testing.TB, plugin *Plugin, req *schemas.BifrostRequest) cacheIdentity {
	tb.Helper()
	metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), req)
	if err != nil {
		tb.Fatalf("buildRequestMetadataForCaching failed: %v", err)
	}
	paramsHash, err := hashMap(metadata)
	if err != nil {
		tb.Fatalf("hashMap failed: %v", err)
	}
	requestHash, err := plugin.generateRequestHash(req, metadata)
	if err != nil {
		tb.Fatalf("generateRequestHash failed: %v", err)
	}
	return cacheIdentity{params: paramsHash, request: requestHash}
}

func chatIdentityRequest(params *schemas.ChatParameters) *schemas.BifrostRequest {
	prompt := "Write a one-line tagline for a coffee shop"
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &prompt},
			}},
			Params: params,
		},
	}
}

func responsesIdentityRequest(params *schemas.ResponsesParameters) *schemas.BifrostRequest {
	prompt := "Extract the fields from this invoice: ACME Corp, #4411, $120.00, due 2026-12-01"
	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: &prompt},
			}},
			Params: params,
		},
	}
}

// assertCacheIdentityDiffers checks that identical params share a cache identity and that
// the changed params get their own params hash and request hash.
func assertCacheIdentityDiffers(t *testing.T, plugin *Plugin, name string, a, b *schemas.BifrostRequest) {
	t.Helper()
	first := cacheIdentityForTest(t, plugin, a)
	if first != cacheIdentityForTest(t, plugin, a) {
		t.Fatalf("%s: identical params must hash the same", name)
	}
	second := cacheIdentityForTest(t, plugin, b)
	if first.params == second.params {
		t.Errorf("%s change must change the params hash used by the semantic lookup", name)
	}
	if first.request == second.request {
		t.Errorf("%s change must change the request hash used by the exact lookup", name)
	}
}

func TestChatParamsHashIncludesOutputShapingParams(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	audio := func(voice, format string) *schemas.ChatParameters {
		return &schemas.ChatParameters{
			Modalities: []string{"text", "audio"},
			Audio:      &schemas.ChatAudioParameters{Voice: voice, Format: format},
		}
	}
	reasoning := func(r schemas.ChatReasoning) *schemas.ChatParameters {
		return &schemas.ChatParameters{Reasoning: &r}
	}
	mcpServer := func(name, url string, token *string) schemas.ChatMCPServer {
		return schemas.ChatMCPServer{Type: "url", Name: name, URL: url, AuthorizationToken: token}
	}
	mcpServers := func(servers ...schemas.ChatMCPServer) *schemas.ChatParameters {
		return &schemas.ChatParameters{MCPServers: servers}
	}
	container := func(c schemas.ChatContainer) *schemas.ChatParameters {
		return &schemas.ChatParameters{Container: &c}
	}
	skills := func(ids ...string) schemas.ChatContainer {
		object := &schemas.ChatContainerObject{}
		for _, id := range ids {
			object.Skills = append(object.Skills, schemas.ChatContainerSkill{SkillID: id, Type: "anthropic"})
		}
		return schemas.ChatContainer{ContainerObject: object}
	}
	webSearch := func(size string) *schemas.ChatParameters {
		return &schemas.ChatParameters{WebSearchOptions: &schemas.ChatWebSearchOptions{SearchContextSize: schemas.Ptr(size)}}
	}
	docs := mcpServer("docs", "https://docs.example.com/mcp", nil)
	tickets := mcpServer("tickets", "https://tickets.example.com/mcp", nil)
	tests := []struct {
		name string
		a, b *schemas.ChatParameters
	}{
		{"n", &schemas.ChatParameters{N: schemas.Ptr(1)}, &schemas.ChatParameters{N: schemas.Ptr(3)}},
		{"audio.voice", audio("alloy", "wav"), audio("verse", "wav")},
		{"audio.format", audio("alloy", "wav"), audio("alloy", "mp3")},
		{"top_k", &schemas.ChatParameters{TopK: schemas.Ptr(1)}, &schemas.ChatParameters{TopK: schemas.Ptr(200)}},
		{"reasoning.max_tokens", reasoning(schemas.ChatReasoning{MaxTokens: schemas.Ptr(1024)}), reasoning(schemas.ChatReasoning{MaxTokens: schemas.Ptr(16000)})},
		{"reasoning.summary", reasoning(schemas.ChatReasoning{Summary: schemas.Ptr("concise")}), reasoning(schemas.ChatReasoning{Summary: schemas.Ptr("detailed")})},
		{"reasoning.display", reasoning(schemas.ChatReasoning{Display: schemas.Ptr("summarized")}), reasoning(schemas.ChatReasoning{Display: schemas.Ptr("omitted")})},
		{"reasoning.mode", reasoning(schemas.ChatReasoning{Mode: schemas.Ptr("standard")}), reasoning(schemas.ChatReasoning{Mode: schemas.Ptr("pro")})},
		{"reasoning.type", reasoning(schemas.ChatReasoning{Effort: schemas.Ptr("high")}), reasoning(schemas.ChatReasoning{Effort: schemas.Ptr("high"), Type: schemas.Ptr("between_tools")})},
		{"web_search_options", webSearch("low"), webSearch("high")},
		{"mcp_servers url", mcpServers(docs), mcpServers(mcpServer("docs", "https://docs-staging.example.com/mcp", nil))},
		{"mcp_servers authorization_token", mcpServers(mcpServer("docs", docs.URL, schemas.Ptr("tenant-a"))), mcpServers(mcpServer("docs", docs.URL, schemas.Ptr("tenant-b")))},
		{"mcp_servers added server", mcpServers(docs), mcpServers(docs, tickets)},
		{"container id", container(schemas.ChatContainer{ContainerStr: schemas.Ptr("container_a")}), container(schemas.ChatContainer{ContainerStr: schemas.Ptr("container_b")})},
		{"container skills", container(skills("pptx")), container(skills("xlsx"))},
	}
	for _, tt := range tests {
		assertCacheIdentityDiffers(t, plugin, tt.name, chatIdentityRequest(tt.a), chatIdentityRequest(tt.b))
	}

	// MCP servers are a set, so the order a client lists them in must not split the cache.
	inOrder := cacheIdentityForTest(t, plugin, chatIdentityRequest(mcpServers(docs, tickets)))
	if reordered := cacheIdentityForTest(t, plugin, chatIdentityRequest(mcpServers(tickets, docs))); inOrder != reordered {
		t.Error("reordering mcp_servers must keep the same cache identity")
	}
}

func TestResponsesParamsHashIncludesOutputShapingParams(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	jsonSchema := func(name string, strict bool, required ...string) *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       schemas.Ptr(name),
			Strict:     schemas.Ptr(strict),
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Required: required},
		}}}
	}
	schemaWith := func(jsonSchema *schemas.ResponsesTextConfigFormatJSONSchema) *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       schemas.Ptr("invoice"),
			JSONSchema: jsonSchema,
		}}}
	}
	// Integers above 2^53 must keep their exact value, so they cannot pass through float64.
	enumSchema := func(value int64) *schemas.ResponsesParameters {
		properties := schemas.NewOrderedMap()
		properties.Set("invoice_id", map[string]any{"type": "integer", "enum": []any{value}})
		return schemaWith(&schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Properties: properties})
	}
	minItemsSchema := func(value int64) *schemas.ResponsesParameters {
		return schemaWith(&schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("array"), MinItems: schemas.Ptr(value)})
	}
	reasoning := func(r schemas.ResponsesParametersReasoning) *schemas.ResponsesParameters {
		return &schemas.ResponsesParameters{Reasoning: &r}
	}
	tests := []struct {
		name string
		a, b *schemas.ResponsesParameters
	}{
		{"text.format schema", jsonSchema("invoice", true, "vendor", "total"), jsonSchema("invoice", true, "invoice_number", "due_date")},
		{"text.format name", jsonSchema("invoice", true, "vendor", "total"), jsonSchema("due_date", true, "vendor", "total")},
		{"text.format strict", jsonSchema("invoice", true, "vendor", "total"), jsonSchema("invoice", false, "vendor", "total")},
		{"text.format integer enum above 2^53", enumSchema(9007199254740992), enumSchema(9007199254740993)},
		{"text.format integer field above 2^53", minItemsSchema(9007199254740992), minItemsSchema(9007199254740993)},
		{"reasoning.mode", reasoning(schemas.ResponsesParametersReasoning{Mode: schemas.Ptr("standard")}), reasoning(schemas.ResponsesParametersReasoning{Mode: schemas.Ptr("pro")})},
		{"reasoning.context", reasoning(schemas.ResponsesParametersReasoning{Context: schemas.Ptr("current_turn")}), reasoning(schemas.ResponsesParametersReasoning{Context: schemas.Ptr("all_turns")})},
		{"reasoning.type", reasoning(schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high")}), reasoning(schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high"), Type: schemas.Ptr("between_tools")})},
	}
	for _, tt := range tests {
		assertCacheIdentityDiffers(t, plugin, tt.name, responsesIdentityRequest(tt.a), responsesIdentityRequest(tt.b))
	}

	// Schema property order is not part of the cache identity.
	ordered := func(keys ...string) *schemas.ResponsesParameters {
		properties := schemas.NewOrderedMap()
		for _, key := range keys {
			properties.Set(key, map[string]any{"type": "string"})
		}
		return schemaWith(&schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Properties: properties})
	}
	inOrder := cacheIdentityForTest(t, plugin, responsesIdentityRequest(ordered("vendor", "total")))
	if reordered := cacheIdentityForTest(t, plugin, responsesIdentityRequest(ordered("total", "vendor"))); inOrder != reordered {
		t.Error("reordering text.format schema properties must keep the same cache identity")
	}
}

func TestCacheIdentityKeepsExtraParamsApartFromDerivedKeys(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	derivedValue := func(req *schemas.BifrostRequest, key string) any {
		t.Helper()
		metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), req)
		if err != nil {
			t.Fatalf("buildRequestMetadataForCaching failed: %v", err)
		}
		value, ok := metadata[key]
		if !ok {
			t.Fatalf("%s missing from metadata", key)
		}
		return value
	}
	schemaFormat := &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
		Type:       "json_schema",
		Name:       schemas.Ptr("invoice"),
		JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Required: []string{"vendor", "total"}},
	}}}
	withTools := &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "lookup_invoice"}}}}
	withMCP := &schemas.ChatParameters{MCPServers: []schemas.ChatMCPServer{{Type: "url", Name: "docs", URL: "https://docs.example.com/mcp"}}}
	streamed := chatIdentityRequest(&schemas.ChatParameters{})
	streamed.RequestType = schemas.ChatCompletionStreamRequest
	speech := func(params *schemas.SpeechParameters) *schemas.BifrostRequest {
		params.VoiceConfig = &schemas.SpeechVoiceInput{Voice: schemas.Ptr("rachel")}
		return &schemas.BifrostRequest{
			RequestType:   schemas.SpeechRequest,
			SpeechRequest: &schemas.BifrostSpeechRequest{Provider: schemas.Elevenlabs, Model: "eleven_multilingual_v2", Input: &schemas.SpeechInput{Input: "Your order has shipped."}, Params: params},
		}
	}
	withDictionary := &schemas.SpeechParameters{PronunciationDictionaryLocators: []schemas.SpeechPronunciationDictionaryLocator{{PronunciationDictionaryID: "brand_names"}}}

	tests := []struct {
		name    string
		key     string
		genuine *schemas.BifrostRequest
		spoof   func(value any) *schemas.BifrostRequest
	}{
		{"text_format_hash", "text_format_hash", responsesIdentityRequest(schemaFormat), func(value any) *schemas.BifrostRequest {
			return responsesIdentityRequest(&schemas.ResponsesParameters{ExtraParams: map[string]any{"text_format_hash": value}})
		}},
		{"tools_hash", "tools_hash", chatIdentityRequest(withTools), func(value any) *schemas.BifrostRequest {
			return chatIdentityRequest(&schemas.ChatParameters{ExtraParams: map[string]any{"tools_hash": value}})
		}},
		{"mcp_servers_hash", "mcp_servers_hash", chatIdentityRequest(withMCP), func(value any) *schemas.BifrostRequest {
			return chatIdentityRequest(&schemas.ChatParameters{ExtraParams: map[string]any{"mcp_servers_hash": value}})
		}},
		{"stream", "stream", streamed, func(value any) *schemas.BifrostRequest {
			return chatIdentityRequest(&schemas.ChatParameters{ExtraParams: map[string]any{"stream": value}})
		}},
		{"pronunciation_dictionary_locators_hash", "pronunciation_dictionary_locators_hash", speech(withDictionary), func(value any) *schemas.BifrostRequest {
			return speech(&schemas.SpeechParameters{ExtraParams: map[string]any{"pronunciation_dictionary_locators_hash": value}})
		}},
	}
	for _, tt := range tests {
		genuine := cacheIdentityForTest(t, plugin, tt.genuine)
		spoofed := cacheIdentityForTest(t, plugin, tt.spoof(derivedValue(tt.genuine, tt.key)))
		if genuine.params == spoofed.params || genuine.request == spoofed.request {
			t.Errorf("a request field named %s must not stand in for the value the plugin derives", tt.key)
		}
	}

	// Other extra params still reach the cache identity.
	plain := cacheIdentityForTest(t, plugin, chatIdentityRequest(&schemas.ChatParameters{}))
	withExtra := cacheIdentityForTest(t, plugin, chatIdentityRequest(&schemas.ChatParameters{ExtraParams: map[string]any{"min_p": 0.1}}))
	if plain.params == withExtra.params {
		t.Error("an ordinary extra param must still change the params hash")
	}
}

func TestCacheIdentitySeparatesExtraParamEqualToDerivedValue(t *testing.T) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	derivedValue := func(req *schemas.BifrostRequest, key string) any {
		t.Helper()
		metadata, err := plugin.buildRequestMetadataForCaching(plugin.createCacheState("req"), req)
		if err != nil {
			t.Fatalf("buildRequestMetadataForCaching failed: %v", err)
		}
		return metadata[key]
	}
	tools := []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "lookup_invoice"}}}
	servers := []schemas.ChatMCPServer{{Type: "url", Name: "docs", URL: "https://docs.example.com/mcp"}}
	format := &schemas.ResponsesTextConfigFormat{
		Type:       "json_schema",
		Name:       schemas.Ptr("invoice"),
		JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Required: []string{"vendor", "total"}},
	}

	tests := []struct {
		name  string
		key   string
		build func(extra map[string]any) *schemas.BifrostRequest
	}{
		{"tools_hash", "tools_hash", func(extra map[string]any) *schemas.BifrostRequest {
			return chatIdentityRequest(&schemas.ChatParameters{Tools: tools, ExtraParams: extra})
		}},
		{"mcp_servers_hash", "mcp_servers_hash", func(extra map[string]any) *schemas.BifrostRequest {
			return chatIdentityRequest(&schemas.ChatParameters{MCPServers: servers, ExtraParams: extra})
		}},
		{"text_format_hash", "text_format_hash", func(extra map[string]any) *schemas.BifrostRequest {
			return responsesIdentityRequest(&schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: format}, ExtraParams: extra})
		}},
	}
	for _, tt := range tests {
		derived := derivedValue(tt.build(nil), tt.key)
		if derived == nil {
			t.Fatalf("%s is not derived for the baseline request", tt.name)
		}
		baseline := cacheIdentityForTest(t, plugin, tt.build(nil))
		withEqualExtra := cacheIdentityForTest(t, plugin, tt.build(map[string]any{tt.key: derived}))
		if baseline.params == withEqualExtra.params || baseline.request == withEqualExtra.request {
			t.Errorf("an extra param named %s equal to the derived value must still change the cache identity", tt.key)
		}
	}
}

// BenchmarkCacheIdentity measures the params hash and request hash a cached request pays for,
// including Responses requests that carry a large text.format JSON schema.
func BenchmarkCacheIdentity(b *testing.B) {
	plugin := &Plugin{config: getDefaultTestConfig(), logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	jsonSchema := func(approxBytes int) *schemas.ResponsesParameters {
		properties := schemas.NewOrderedMap()
		for i := range approxBytes / 80 {
			properties.Set("field_"+strconv.Itoa(i), map[string]any{"type": "string", "description": "A field of the extracted invoice record."})
		}
		return &schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       schemas.Ptr("invoice"),
			Strict:     schemas.Ptr(true),
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Type: schemas.Ptr("object"), Properties: properties},
		}}}
	}
	allChatParams := &schemas.ChatParameters{
		N:                schemas.Ptr(2),
		TopK:             schemas.Ptr(40),
		Modalities:       []string{"text", "audio"},
		Audio:            &schemas.ChatAudioParameters{Voice: "alloy", Format: "wav"},
		Reasoning:        &schemas.ChatReasoning{MaxTokens: schemas.Ptr(2048), Summary: schemas.Ptr("auto"), Display: schemas.Ptr("summarized"), Mode: schemas.Ptr("pro"), Type: schemas.Ptr("between_tools")},
		WebSearchOptions: &schemas.ChatWebSearchOptions{SearchContextSize: schemas.Ptr("high")},
		MCPServers:       []schemas.ChatMCPServer{{Type: "url", Name: "docs", URL: "https://docs.example.com/mcp"}},
		Container:        &schemas.ChatContainer{ContainerStr: schemas.Ptr("container_a")},
	}
	cases := []struct {
		name string
		req  *schemas.BifrostRequest
	}{
		{"responses/text_format_unset", responsesIdentityRequest(&schemas.ResponsesParameters{})},
		{"responses/text_format_text", responsesIdentityRequest(&schemas.ResponsesParameters{Text: &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{Type: "text"}}})},
		{"responses/json_schema_1KB", responsesIdentityRequest(jsonSchema(1 << 10))},
		{"responses/json_schema_64KB", responsesIdentityRequest(jsonSchema(64 << 10))},
		{"responses/json_schema_1MB", responsesIdentityRequest(jsonSchema(1 << 20))},
		{"chat/new_params_unset", chatIdentityRequest(&schemas.ChatParameters{Temperature: schemas.Ptr(0.5)})},
		{"chat/new_params_set", chatIdentityRequest(allChatParams)},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				cacheIdentityForTest(b, plugin, c.req)
			}
		})
	}
}

func TestGetOrCreateStreamAccumulatorUsesSingleAccumulatorPerRequest(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelDebug)
	plugin := &Plugin{
		logger: logger,
	}

	requestID := "stream-request"
	storageID := "stream-storage"
	embedding := []float32{1, 2, 3}
	metadata := map[string]interface{}{"cache_key": "stream-cache"}
	ttl := time.Minute

	const workers = 8
	results := make(chan *StreamAccumulator, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			results <- plugin.getOrCreateStreamAccumulator(requestID, storageID, embedding, metadata, ttl)
		}()
	}

	wg.Wait()
	close(results)

	var first *StreamAccumulator
	for accumulator := range results {
		if accumulator == nil {
			t.Fatal("expected accumulator")
		}
		if first == nil {
			first = accumulator
			continue
		}
		if accumulator != first {
			t.Fatal("expected all callers to receive the same accumulator instance")
		}
	}

	stored, ok := plugin.streamAccumulators.Load(requestID)
	if !ok {
		t.Fatal("expected accumulator to be stored")
	}
	if stored.(*StreamAccumulator) != first {
		t.Fatal("expected stored accumulator to match returned accumulator")
	}
	if first.StorageID != storageID {
		t.Fatalf("expected storage id %q, got %q", storageID, first.StorageID)
	}
	if first.TTL != ttl {
		t.Fatalf("expected ttl %v, got %v", ttl, first.TTL)
	}
}
