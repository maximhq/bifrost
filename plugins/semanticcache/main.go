// Package semanticcache provides semantic caching integration for Bifrost plugin.
// This plugin caches responses using both direct hash matching (xxhash) and semantic similarity search (embeddings).
// It supports configurable caching behavior via the VectorStore abstraction, with TTL management and streaming response handling.
package semanticcache

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/vectorstore"
)

// Config contains configuration for the semantic cache plugin.
// The VectorStore abstraction handles the underlying storage implementation and its defaults.
// Only specify values you want to override from the semantic cache defaults.
//
// Modes:
//   - Semantic mode: set Provider + EmbeddingModel + Dimension > 0. Both direct
//     hash matching and embedding-based similarity search are enabled.
//   - Direct-only mode: set Provider="" and Dimension=1. The plugin disables
//     semantic search entirely; cache lookups go through the deterministic
//     direct hash path. Dimension=1 keeps stores that require a vector happy.
type Config struct {
	// Embedding Model settings - REQUIRED for semantic caching
	Provider       schemas.ModelProvider `json:"provider"`
	EmbeddingModel string                `json:"embedding_model,omitempty"` // Model to use for generating embeddings (optional)

	// Plugin behavior settings
	TTL                  time.Duration `json:"ttl,omitempty"`                    // Time-to-live for cached responses (default: 5min)
	Threshold            float64       `json:"threshold,omitempty"`              // Cosine similarity threshold for semantic matching (0 = unset → default 0.8)
	VectorStoreNamespace string        `json:"vector_store_namespace,omitempty"` // Namespace for vector store (optional)
	Dimension            int           `json:"dimension"`                        // Dimension for vector store (must be > 0 when Provider is set; use 1 for direct-only mode)

	// Advanced caching behavior
	DefaultCacheKey              string `json:"default_cache_key,omitempty"`              // Default cache key used when no per-request key is provided (optional, caching is disabled when empty and no per-request key is set)
	ConversationHistoryThreshold int    `json:"conversation_history_threshold,omitempty"` // Skip caching for requests with more than this number of messages in the conversation history (default: 3)
	CacheByModel                 *bool  `json:"cache_by_model,omitempty"`                 // Include model in cache key (default: true)
	CacheByProvider              *bool  `json:"cache_by_provider,omitempty"`              // Include provider in cache key (default: true)
	ExcludeSystemPrompt          *bool  `json:"exclude_system_prompt,omitempty"`          // Exclude system prompt in cache key (default: false)
	CacheToolCallResponses       bool   `json:"cache_tool_call_responses,omitempty"`      // Persist responses that carry tool calls (default: false)
	DisableIdentityScoping       bool   `json:"disable_identity_scoping,omitempty"`       // Share entries across virtual keys and users (default: false, entries stay with the identity that wrote them)
}

// UnmarshalJSON implements custom JSON unmarshaling for Config so TTL accepts
// either a duration string ("1m", "1h") or a JSON number (seconds). All other
// fields decode through the default path via a type alias, so adding a new
// field on Config does not require touching this method.
func (c *Config) UnmarshalJSON(data []byte) error {
	// alias suppresses Config's UnmarshalJSON to avoid infinite recursion.
	// The outer TTL (json.RawMessage) shadows alias.TTL because the json
	// package picks the shallower field on a name conflict.
	type alias Config
	aux := &struct {
		TTL json.RawMessage `json:"ttl,omitempty"`
		*alias
	}{alias: (*alias)(c)}
	if err := json.Unmarshal(data, aux); err != nil {
		return fmt.Errorf("failed to unmarshal config: %w", err)
	}

	if len(aux.TTL) == 0 || string(aux.TTL) == "null" {
		return nil
	}

	// Try string first ("1m"); fall back to a JSON number (seconds).
	var s string
	if err := json.Unmarshal(aux.TTL, &s); err == nil {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("failed to parse TTL duration string '%s': %w", s, err)
		}
		c.TTL = d
	} else {
		var seconds float64
		if err := json.Unmarshal(aux.TTL, &seconds); err != nil {
			return fmt.Errorf("unsupported TTL value: %s", string(aux.TTL))
		}
		c.TTL = time.Duration(seconds * float64(time.Second))
	}
	if c.TTL < 0 {
		return fmt.Errorf("TTL must be non-negative, got %v", c.TTL)
	}
	return nil
}

// StreamChunk is one chunk from a streaming response, retained until the
// stream completes so it can be persisted as part of the cache entry.
//
// The chunk is stored pre-serialized: PostLLMHook marshals the response
// synchronously, while it still owns a safe view of it. Core mutates the
// delivered response right after the post-hook chain returns (raw-field
// strip, PopulateExtraFields — see core/bifrost.go onResult), so retaining
// the caller's *BifrostResponse here races with that cleanup (issue #7233).
type StreamChunk struct {
	// Timestamp records when this chunk arrived at PostLLMHook.
	Timestamp time.Time
	// Serialized is the chunk payload as JSON, captured at hook time.
	Serialized string
	// Index and ChunkIndex are the flush sort keys, captured at hook time
	// (image-generation responses use both; other shapes use ChunkIndex
	// with Index=0).
	Index      int
	ChunkIndex int
}

// StreamAccumulator collects the chunks of a single streaming response so
// they can be flushed as one cache entry on the final chunk.
type StreamAccumulator struct {
	// mu serializes Chunks/IsComplete/Failed updates across the per-chunk
	// PostLLMHook invocations and the periodic reaper.
	mu sync.Mutex
	// RequestID is the BifrostContext request ID this accumulator is keyed by.
	RequestID string
	// StorageID is the cache entry ID the accumulated stream will be written under.
	StorageID string
	// Chunks holds every chunk seen so far, in arrival order.
	Chunks []*StreamChunk
	// LastSeenAt records the arrival time of the most recent chunk. The reaper
	// uses this so a long-running stream isn't evicted mid-flight; first-chunk
	// time alone would falsely flag still-active streams as abandoned.
	LastSeenAt time.Time
	// IsComplete is set when the final chunk has been observed; further final
	// chunks are no-ops to keep flush idempotent.
	IsComplete bool
	// Failed is set when any chunk of the stream could not be serialized. A
	// failed stream is never flushed — a cached replay missing a chunk is
	// worse than no entry — and its accumulator is dropped on the final chunk
	// (see failStreamAccumulator and addStreamingResponse).
	Failed bool
	// Embedding is the request embedding to attach to the cache entry, or nil
	// for direct-only writes.
	Embedding []float32
	// Metadata is the unified metadata captured at first-chunk time and reused
	// at flush. expires_at is locked in here, so TTL is fixed at first chunk.
	Metadata map[string]any
	// TTL is retained for symmetry with Metadata; the effective expiry is the
	// expires_at value already baked into Metadata.
	TTL time.Duration
}

// EmbeddingRequestExecutor invokes the embedding endpoint on the bifrost
// client. The plugin calls it on cache misses to compute the request
// embedding for semantic similarity search and storage. It mirrors the
// signature of bifrost.Client.EmbeddingRequest.
type EmbeddingRequestExecutor func(ctx *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError)

// Plugin implements schemas.LLMPlugin for semantic caching. It serves cached
// responses via two complementary lookup paths: a direct O(1) hash match on
// (provider, model, cache_key, request_hash, params_hash) for exact replays,
// and an embedding-based similarity search for semantically related content.
// Streaming responses are accumulated chunk-by-chunk and stored as a single
// entry on the final chunk; TTL bookkeeping is per-entry via expires_at.
type Plugin struct {
	store                    vectorstore.VectorStore
	config                   *Config
	logger                   schemas.Logger
	embeddingRequestExecutor EmbeddingRequestExecutor
	// streamAccumulators maps per-attempt stream key (or request ID for direct
	// unit tests) → its in-progress *StreamAccumulator.
	streamAccumulators sync.Map
	// cacheStates maps request ID → its *cacheState (see state.go) for the
	// span between PreLLMHook and PostLLMHook.
	cacheStates sync.Map
	// nextAttemptID generates per-attempt suffixes for streamAccumulators so
	// overlapping streams sharing a caller-supplied request ID stay isolated.
	nextAttemptID atomic.Uint64
	// writersWg tracks short-lived per-request goroutines (the async cache
	// writes spawned in PostLLMHook). WaitForPendingOperations blocks on this
	// — tests use it to flush writes before asserting on the store.
	writersWg sync.WaitGroup
	// cleanupWg tracks the long-running background loops (stream + cacheState
	// reapers). Only Cleanup blocks on this, after closing stopCh.
	cleanupWg sync.WaitGroup
	// stopCh is closed by Cleanup to signal the background reaper loops to exit.
	stopCh chan struct{}
	// cleanupOnce guards Cleanup so close(stopCh) doesn't panic if the harness
	// invokes Cleanup more than once (e.g. plugin registered against multiple
	// interface caches).
	cleanupOnce sync.Once
}

// Plugin constants
const (
	PluginName                          string        = "semantic_cache"
	DefaultVectorStoreNamespace         string        = "BifrostSemanticCachePlugin"
	CacheConnectionTimeout              time.Duration = 5 * time.Second
	CreateNamespaceTimeout              time.Duration = 30 * time.Second
	CacheSetTimeout                     time.Duration = 30 * time.Second
	DefaultCacheTTL                     time.Duration = 5 * time.Minute
	DefaultCacheThreshold               float64       = 0.8
	DefaultConversationHistoryThreshold int           = 3
)

// SelectFields enumerates the properties projected back from the vector store
// on a cache hit. params_hash and from_bifrost_semantic_cache_plugin are
// filter-only (used in WHERE-style queries to narrow matches) and intentionally
// omitted from this projection. Stores that index selectively (Qdrant,
// Weaviate, Redis/Valkey) index only the Filterable properties below.
var SelectFields = []string{"response", "stream_chunks", "expires_at", "cache_key", "provider", "model"}

var VectorStoreProperties = map[string]vectorstore.VectorStoreProperties{
	"response": {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "The response from the provider",
	},
	"stream_chunks": {
		DataType:    vectorstore.VectorStorePropertyTypeStringArray,
		Description: "The stream chunks from the provider",
	},
	"expires_at": {
		DataType:    vectorstore.VectorStorePropertyTypeInteger,
		Description: "The expiration time of the cache entry",
	},
	"cache_key": {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "The cache key from the request",
		Filterable:  true,
	},
	"provider": {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "The provider used for the request",
		Filterable:  true,
	},
	"model": {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "The model used for the request",
		Filterable:  true,
	},
	"params_hash": {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "The hash of the parameters used for the request",
		Filterable:  true,
	},
	"from_bifrost_semantic_cache_plugin": {
		DataType:    vectorstore.VectorStorePropertyTypeBoolean,
		Description: "Whether the cache entry was created by the BifrostSemanticCachePlugin",
		Filterable:  true,
	},
}

// Per-request context keys. Callers set these on BifrostContext before the
// request enters Bifrost; the plugin reads them in Pre/PostLLMHook. CacheKey
// (or Config.DefaultCacheKey) is the only one required for caching to engage.
const (
	CacheKey          schemas.BifrostContextKey = "semantic_cache-key"        // String. Required (or DefaultCacheKey) — bucket entries under a tenant/feature scope.
	CacheTTLKey       schemas.BifrostContextKey = "semantic_cache-ttl"        // time.Duration. Per-request override of Config.TTL.
	CacheThresholdKey schemas.BifrostContextKey = "semantic_cache-threshold"  // float64. Per-request override of the semantic similarity threshold.
	CacheTypeKey      schemas.BifrostContextKey = "semantic_cache-cache_type" // CacheType. Narrow lookup to a single path (direct or semantic).
	CacheNoStoreKey   schemas.BifrostContextKey = "semantic_cache-no_store"   // bool. Skip writing the response to cache (still served from cache on hit).
	CacheSkipKey      schemas.BifrostContextKey = "semantic_cache-skip"       // bool. Skip cache lookup, embedding, and write for this request (Go SDK / plugins only).
)

type CacheType string

const (
	CacheTypeDirect   CacheType = "direct"
	CacheTypeSemantic CacheType = "semantic"
)

// Init validates the configuration, creates the namespace in the underlying
// VectorStore, starts the background reaper goroutines, and returns a plugin
// ready to be wired into the Bifrost plugin pipeline.
//
// Note: Init mutates *config in place to fill in defaults — TTL, Threshold,
// CacheBy* — so the caller sees the resolved values after this returns.
func Init(ctx context.Context, config *Config, logger schemas.Logger, store vectorstore.VectorStore) (schemas.LLMPlugin, error) {
	if config == nil {
		return nil, fmt.Errorf("config is required")
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if config.Dimension < 0 {
		return nil, fmt.Errorf("dimension must be non-negative, got %d", config.Dimension)
	}
	if config.Provider != "" && config.Dimension <= 0 {
		return nil, fmt.Errorf("dimension must be > 0 when provider is set (got dimension=%d, provider=%q)", config.Dimension, config.Provider)
	}
	// Set plugin-specific defaults
	if config.VectorStoreNamespace == "" {
		logger.Debug("Vector store namespace is not set, using default of %s", DefaultVectorStoreNamespace)
		config.VectorStoreNamespace = DefaultVectorStoreNamespace
	}
	if config.TTL == 0 {
		logger.Debug("TTL is not set, using default of %v", DefaultCacheTTL)
		config.TTL = DefaultCacheTTL
	}
	if config.Threshold == 0 {
		logger.Debug("Threshold is not set, using default of %v", DefaultCacheThreshold)
		config.Threshold = DefaultCacheThreshold
	}
	if config.ConversationHistoryThreshold == 0 {
		logger.Debug("Conversation history threshold is not set, using default of %d", DefaultConversationHistoryThreshold)
		config.ConversationHistoryThreshold = DefaultConversationHistoryThreshold
	}

	// Set cache behavior defaults
	if config.CacheByModel == nil {
		logger.Debug("CacheByModel is not set, defaulting to true")
		config.CacheByModel = new(true)
	}
	if config.CacheByProvider == nil {
		logger.Debug("CacheByProvider is not set, defaulting to true")
		config.CacheByProvider = new(true)
	}

	plugin := &Plugin{
		store:  store,
		config: config,
		logger: logger,
		stopCh: make(chan struct{}),
	}

	if config.Provider == "" && config.Dimension == 1 {
		logger.Info("Starting in direct-only mode (dimension=1, no embedding provider)")
	} else if config.Provider == "" {
		logger.Warn("Incomplete semantic mode config: missing provider, falling back to direct search only")
	}

	createCtx, cancel := context.WithTimeout(ctx, CreateNamespaceTimeout)
	defer cancel()
	if err := store.CreateNamespace(createCtx, config.VectorStoreNamespace, config.Dimension, VectorStoreProperties); err != nil {
		return nil, fmt.Errorf("failed to create namespace for semantic cache: %w", err)
	}

	plugin.cleanupWg.Add(1)
	go plugin.runStreamCleanupLoop()

	plugin.cleanupWg.Add(1)
	go plugin.runCacheStateCleanupLoop()

	return plugin, nil
}

// GetName returns the canonical name used for plugin identification and logging.
func (plugin *Plugin) GetName() string {
	return PluginName
}

// HTTPTransportPreAuthHook is a no-op: this plugin does no credential work, so it has
// nothing to do before the transport authenticates the request (HTTPTransportPlugin interface).
func (*Plugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook is not used by the semantic cache plugin.
func (plugin *Plugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPostHook is not used by the semantic cache plugin.
func (plugin *Plugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return nil
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (plugin *Plugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes streaming chunks through unchanged.
func (plugin *Plugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// PreRequestHook implements schemas.LLMPlugin (no-op — required for plugin indexing).
func (plugin *Plugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}

// clearAttemptCacheContext clears stale per-request state, stream accumulators,
// and lookup/embedding metadata left by an earlier fallback attempt. Guarding
// ClearValue with a read avoids allocating BifrostContext's userValues map on
// fresh contexts when caching is skipped on the first attempt.
func (plugin *Plugin) clearAttemptCacheContext(ctx *schemas.BifrostContext, requestID string) {
	if state := plugin.getBoundCacheState(ctx); state != nil {
		plugin.cleanupAttemptStreamAccumulator(state, requestID)
		plugin.clearBoundCacheState(ctx, requestID, state)
	} else if requestID != "" {
		if stale := plugin.getCacheState(requestID); stale != nil && stale.ownerRoot == nil {
			plugin.clearCacheState(requestID)
			plugin.cleanupStreamAccumulator(requestID)
		}
	}
	if ctx.Value(schemas.BifrostContextKeyCacheLookup) != nil {
		ctx.ClearValue(schemas.BifrostContextKeyCacheLookup)
	}
	if ctx.Value(schemas.BifrostContextKeyCacheMetadata) != nil {
		ctx.ClearValue(schemas.BifrostContextKeyCacheMetadata)
	}
}

// PreLLMHook performs the cache lookup before the request reaches the
// provider. It runs the direct hash path first (cheapest), falls back to
// semantic similarity search when configured, and short-circuits the
// pipeline with a cached response on hit. On miss, it leaves per-request
// state on the plugin keyed by request ID for PostLLMHook to consume when
// the upstream response arrives.
func (plugin *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	requestID, hasRequestID := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if bifrost.GetBoolFromContext(ctx, CacheSkipKey) {
		plugin.clearAttemptCacheContext(ctx, requestID)
		return req, nil, nil
	}

	cacheKey, ok := plugin.resolveCacheKey(ctx)
	if !ok {
		plugin.clearAttemptCacheContext(ctx, requestID)
		return req, nil, nil
	}

	// Without a request ID we have nowhere to anchor per-request state. The
	// framework always stamps this before plugin hooks run; direct callers
	// (tests, custom integrations) must set it too.
	if !hasRequestID || requestID == "" {
		return req, nil, nil
	}

	if !isSemanticCacheSupportedRequestType(req.RequestType) {
		plugin.clearAttemptCacheContext(ctx, requestID)
		return req, nil, nil
	}

	// Build state locally and publish it once populated so retries or concurrent
	// requests reusing a request ID never observe stale or half-built fields.
	state := &cacheState{CreatedAt: time.Now()}

	// A safeguard classifier verdict belongs to one tool call; a cached one would be replayed for another.
	if plugin.isConversationHistoryThresholdExceeded(state, req) || isPrewarmRequest(req) || req.SafeguardStage() > 0 {
		plugin.clearAttemptCacheContext(ctx, requestID)
		return req, nil, nil
	}

	performDirectSearch, performSemanticSearch := plugin.resolveCacheTypes(ctx)

	// An agent turn's answer depends on the tools it may call and the results they returned, which an
	// embedding of its text does not capture, so such a request is served only an exact repeat.
	if performSemanticSearch && isAgentTurn(req) {
		performSemanticSearch = false
		if !performDirectSearch {
			plugin.clearAttemptCacheContext(ctx, requestID)
			plugin.logger.Debug("skipping cache: semantic-only lookup requested for a request that uses tools")
			return req, nil, nil
		}
	}

	// If neither search path can produce a lookup in the current plugin
	// configuration, skip caching entirely (no read, no write). Concretely:
	//   - x-bf-cache-type=semantic against a direct-only plugin (Provider="",
	//     Dimension=1) — generateEmbedding would fail with "provider is
	//     required", PostLLMHook would still write an orphan entry under a
	//     random request UUID that no future read can find.
	//   - x-bf-cache-type=direct against a misconfigured semantic-only plugin
	//     where direct search is disabled.
	//   - An unknown cache-type header value (resolveCacheTypes returns false
	//     for both paths).
	// The embedding executor alone isn't a sufficient gate — the framework
	// wires it on every plugin, but the plugin's config decides whether
	// semantic search is actually viable.
	canDoSemanticSearch := plugin.embeddingRequestExecutor != nil &&
		plugin.config.Provider != "" &&
		plugin.config.EmbeddingModel != "" &&
		plugin.config.Dimension > 1 &&
		req.EmbeddingRequest == nil &&
		req.TranscriptionRequest == nil
	if !performDirectSearch && (!performSemanticSearch || !canDoSemanticSearch) {
		plugin.clearAttemptCacheContext(ctx, requestID)
		msg := "skipping cache: no search path available for this request (cache_type narrowed to a path that the current plugin configuration cannot serve)"
		plugin.logger.Warn(msg)
		ctx.Log(schemas.LogLevelWarn, msg)
		return req, nil, nil
	}

	// Compute metadata + paramsHash once and reuse across both search paths.
	// The identity scope rides inside the metadata, so it reaches the params
	// hash, the request hash and the direct cache ID together.
	state.IdentityScope = plugin.resolveIdentityScope(ctx)
	metadata, err := plugin.buildRequestMetadataForCaching(state, req)
	if err != nil {
		plugin.clearAttemptCacheContext(ctx, requestID)
		plugin.logger.Debug("metadata build failed, caching disabled for this request: %v", err)
		return req, nil, nil
	}
	paramsHash, err := hashMap(metadata)
	if err != nil {
		plugin.clearAttemptCacheContext(ctx, requestID)
		plugin.logger.Debug("params hash failed, caching disabled for this request: %v", err)
		return req, nil, nil
	}
	state.ParamsHash = paramsHash

	if performDirectSearch {
		shortCircuit, err := plugin.performDirectSearch(ctx, state, req, cacheKey, metadata, paramsHash)
		if err != nil {
			msg := fmt.Sprintf("direct search failed (vector store unreachable?): %v", err)
			plugin.logger.Warn(msg)
			ctx.Log(schemas.LogLevelWarn, msg)
		} else if shortCircuit != nil {
			plugin.bindCacheState(ctx, requestID, state)
			return req, shortCircuit, nil
		}
	}

	if performSemanticSearch {
		// Reuse canDoSemanticSearch so the default cache-type path (both flags
		// true) applies the same provider/model/dimension gate as the explicit
		// semantic-only path — otherwise a misconfigured plugin wastes one
		// generateEmbedding round-trip per request before failing downstream.
		if !canDoSemanticSearch {
			plugin.setPlaceholderVectorIfRequired(state)
		} else {
			shortCircuit, err := plugin.performSemanticSearch(ctx, state, req, cacheKey, paramsHash)
			if err != nil {
				// Embedding failures (rate-limit, auth, timeout) are
				// operationally important — surface at Warn and on the response.
				// The embedding error is already bounded (category, status
				// code, error type), so the same text goes to both logs.
				msg := fmt.Sprintf("semantic search skipped: %v", err)
				plugin.logger.Warn("%s", msg)
				ctx.Log(schemas.LogLevelWarn, msg)
			} else if shortCircuit != nil {
				plugin.bindCacheState(ctx, requestID, state)
				return req, shortCircuit, nil
			}
		}
	} else if !performSemanticSearch {
		// Direct-only mode. If the vector store requires vectors for every entry
		// (Qdrant, Pinecone) we write a zero vector. Note: this collapses all
		// direct-only entries onto the same point in vector space, so a
		// semantic search across cache types under the same cache_key/params
		// could surface them. params_hash filtering is the actual isolation.
		plugin.setPlaceholderVectorIfRequired(state)
	}

	plugin.bindCacheState(ctx, requestID, state)
	plugin.recordCacheLookupMiss(ctx, state, requestID)
	return req, nil, nil
}

// recordCacheLookupMiss records a missed lookup on the request context for the
// x-bifrost-cache-* response headers: the id the entry will be written under
// and, when a semantic search ran, its embedding usage. A stream's headers are
// sent before any chunk carries cache_debug, so they are written from this.
// It holds exactly what PostLLMHook will stamp as cache_debug.
func (plugin *Plugin) recordCacheLookupMiss(ctx *schemas.BifrostContext, state *cacheState, requestID string) {
	storageID := requestID
	if state.DirectCacheID != "" {
		storageID = state.DirectCacheID
	}
	extraFields := &schemas.BifrostResponseExtraFields{}
	plugin.stampCacheMetadataForMiss(state, extraFields, storageID, false, true)
	schemas.SetCacheLookupOnContext(ctx, extraFields.CacheDebug)
}

// recordCacheLookupHit records a cache hit on the request context for the
// x-bifrost-cache-* response headers, with the same fields cache_debug carries
// on the served response. On a stream replay cache_debug is stamped on the last
// chunk, after the headers are sent; this is recorded before the first.
func (plugin *Plugin) recordCacheLookupHit(ctx *schemas.BifrostContext, state *cacheState, cacheID string, requestedProvider schemas.ModelProvider, requestedModel string, cacheType CacheType, threshold *float64, similarity *float64, inputTokens *int) {
	extraFields := &schemas.BifrostResponseExtraFields{}
	plugin.stampCacheMetadataForHit(state, extraFields, cacheID, requestedProvider, requestedModel, cacheType, threshold, similarity, inputTokens)
	schemas.SetCacheLookupOnContext(ctx, extraFields.CacheDebug)
}

// resolveCacheKey returns the per-request cache key (or the configured default)
// and a bool indicating whether the caller should proceed with caching.
//
// The key is returned exactly as the caller sent it. Who the request is made by
// is not part of the key: it is folded into the params hash (see
// resolveIdentityScope), so the stored cache_key stays the caller's own value
// and DELETE /api/cache/clear-by-key/{key} reaches every identity's entries
// under it.
func (plugin *Plugin) resolveCacheKey(ctx *schemas.BifrostContext) (string, bool) {
	rawKey, ok := ctx.Value(CacheKey).(string)
	if !ok || rawKey == "" {
		rawKey, ok = plugin.config.DefaultCacheKey, plugin.config.DefaultCacheKey != ""
	}
	if !ok {
		return "", false
	}
	return rawKey, true
}

// resolveIdentityScope returns who the request is made by, for folding into the
// params hash so a cached response is only ever served to the identity that
// wrote it. A shared cache_key or default_cache_key is a common, intentional
// config to make caching work across a deployment; without this, one virtual
// key's or user's cached response (including any PII or tool-call payload it
// carries) could be served to another's request. Because the scope is part of
// the params hash, it reaches the direct cache ID and the semantic search filter
// alike, and it is never written to the store as a field of its own.
//
// The identity is read from the request's grant alone, the one source of truth
// for who a request is made by; the deprecated per-field context keys are not
// consulted. A request with no identity on its grant (no grant, or one that
// names no virtual key or user) gets an empty scope rather than none, so it
// never shares entries with those written while scoping was disabled. Returns
// nil when Config.DisableIdentityScoping is set: every identity then shares
// entries by cache key, as before scoping existed.
func (plugin *Plugin) resolveIdentityScope(ctx *schemas.BifrostContext) map[string]interface{} {
	if plugin.config.DisableIdentityScoping {
		return nil
	}
	var virtualKeyID, userID string
	if g := ctx.Grant(); g != nil {
		if identity := g.Identity(); identity != nil {
			if vk := identity.VirtualKey(); vk != nil {
				virtualKeyID = vk.ID
			}
			if user := identity.User(); user != nil {
				userID = user.ID
			}
		}
	}
	scope := make(map[string]interface{}, 2)
	if virtualKeyID != "" {
		scope["vk"] = virtualKeyID
	}
	if userID != "" {
		scope["user"] = userID
	}
	return scope
}

// resolveCacheThreshold returns the similarity threshold to use for a semantic search: the
// operator-configured value, optionally raised (never lowered) by a per-request override. A
// caller may only make the match stricter, never looser - an unfloored override would defeat
// the similarity gate entirely, letting any probe, however unrelated, return the nearest entry
// in the caller's bucket.
func (plugin *Plugin) resolveCacheThreshold(ctx *schemas.BifrostContext) float64 {
	cacheThreshold := plugin.config.Threshold
	v := ctx.Value(CacheThresholdKey)
	if v == nil {
		return cacheThreshold
	}
	threshold, ok := v.(float64)
	if !ok {
		plugin.logger.Warn("Threshold is not a float64, using default threshold")
		return cacheThreshold
	}
	// Cosine similarity cannot exceed 1, so an override above it would never
	// match anything; cap it before applying the floor.
	if threshold > 1 {
		threshold = 1
	}
	if threshold > cacheThreshold {
		return threshold
	}
	return cacheThreshold
}

// resolveCacheTypes returns whether direct and semantic search paths should
// run for this request. Defaults both to true; an explicit CacheTypeKey on
// the context narrows to just one.
func (plugin *Plugin) resolveCacheTypes(ctx *schemas.BifrostContext) (direct bool, semantic bool) {
	direct, semantic = true, true
	ctxVal := ctx.Value(CacheTypeKey)
	if ctxVal == nil {
		return
	}
	cacheTypeVal, ok := ctxVal.(CacheType)
	if !ok {
		msg := fmt.Sprintf("CacheTypeKey is not a CacheType (got %T), using all available cache types", ctxVal)
		plugin.logger.Warn(msg)
		ctx.Log(schemas.LogLevelWarn, msg)
		return
	}
	direct = cacheTypeVal == CacheTypeDirect
	semantic = cacheTypeVal == CacheTypeSemantic
	return
}

// setPlaceholderVectorIfRequired writes a fixed unit-vector placeholder when
// the store mandates a non-zero vector per entry (e.g. Pinecone rejects
// all-zero vectors). The first element is set to 1 so the vector satisfies
// that constraint. Entries stored under it are written without a params_hash,
// so no semantic search ever selects them (see PostLLMHook).
func (plugin *Plugin) setPlaceholderVectorIfRequired(state *cacheState) {
	if !plugin.store.RequiresVectors() {
		return
	}
	if vec := plugin.placeholderVector(); vec != nil {
		state.Embeddings = vec
		state.PlaceholderEmbeddings = true
	}
}

// placeholderVector is the fixed unit vector stored for entries that have no
// embedding of their own on a store that requires one. Nil when the configured
// dimension cannot hold one.
func (plugin *Plugin) placeholderVector() []float32 {
	if plugin.config.Dimension <= 0 {
		return nil
	}
	vec := make([]float32, plugin.config.Dimension)
	vec[0] = 1.0
	return vec
}

// PostLLMHook caches the upstream response keyed by the storageID resolved
// in PreLLMHook (deterministic directCacheID for direct hits, request UUID
// otherwise). The store write runs in a goroutine tracked by writersWg with
// its own background context + CacheSetTimeout, so client cancellation
// after the response is delivered doesn't drop the cache write (see
// spawnCacheWriter, which also recovers store panics). Returns the response
// unmodified — caching never alters the request flow.
func (plugin *Plugin) PostLLMHook(ctx *schemas.BifrostContext, res *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if bifrostErr != nil {
		if requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); ok && requestID != "" {
			state := plugin.resolveAttemptCacheState(ctx, requestID)
			isSkipStream := bifrostErr.StreamControl != nil &&
				bifrostErr.StreamControl.SkipStream != nil &&
				*bifrostErr.StreamControl.SkipStream
			if isSkipStream {
				// Dropped stream chunk: keep cacheState alive for non-final
				// chunks while honoring any write-skip signal, and release
				// attempt state plus buffered chunks if this skipped chunk is
				// the final chunk of the stream.
				if state != nil {
					skipWrite := plugin.shouldSkipCacheWrite(ctx)
					isFinal := bifrost.IsFinalChunk(ctx)
					if skipWrite {
						state.writeSkipped.Store(true)
					}
					if isFinal {
						plugin.clearBoundCacheState(ctx, requestID, state)
					}
					if skipWrite || isFinal {
						plugin.cleanupAttemptStreamAccumulator(state, requestID)
					}
				}
			} else if state != nil {
				// Terminal error: drop per-attempt state and any buffered chunks
				// immediately, while leaving BifrostContextKeyCacheMetadata
				// intact for downstream logging hooks on this attempt.
				plugin.clearBoundCacheState(ctx, requestID, state)
				plugin.cleanupAttemptStreamAccumulator(state, requestID)
			}
		}
		return res, bifrostErr, nil
	}

	requestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok {
		return res, nil, nil
	}

	extraFields := res.GetExtraFields()
	requestType := extraFields.RequestType
	cacheMetadata := extraFields.CacheDebug

	// Final-chunk signaling for cache replays: stampCacheMetadataForHit only
	// stamps CacheHit=true on the LAST replay chunk (see search.go).
	// When we see that stamp, we set the stream-end indicator on the root ctx
	// synchronously — same goroutine as the rest of the post-hook chain.
	//
	// Why not set the indicator from the cache replay goroutine instead? It
	// races: the producer can advance to its next iteration (and SetValue)
	// while the receiver is still running PostLLMHooks for the previous
	// chunk, poisoning that chunk's IsFinalChunk read.
	if bifrost.IsStreamRequestType(requestType) && cacheMetadata != nil && cacheMetadata.CacheHit {
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	}
	// Cache hit replay: cache_debug was already stamped in PreLLMHook by
	// stampCacheMetadataForHit. There's nothing further to do here — no new
	// telemetry to stamp, no write to perform.
	if cacheMetadata != nil && cacheMetadata.CacheHit {
		plugin.clearBoundCacheState(ctx, requestID, plugin.resolveAttemptCacheState(ctx, requestID))
		return res, nil, nil
	}

	state := plugin.resolveAttemptCacheState(ctx, requestID)
	if state == nil || state.ParamsHash == "" {
		// PreLLMHook skipped or bailed before computing the params hash
		// (CacheSkipKey, missing CacheKey, unsupported request type,
		// conversation-history threshold, metadata error, no-search-path
		// narrow, etc.). Without state we have no telemetry to stamp and no
		// entry to write.
		return res, nil, nil
	}

	provider := extraFields.Provider
	model := extraFields.OriginalModelRequested
	isStream := bifrost.IsStreamRequestType(requestType)
	isFinalChunk := bifrost.IsFinalChunk(ctx)

	// Free state once the request is fully observed. For non-streams that's
	// after this PostLLMHook returns; for streams, only on the final chunk.
	defer func() {
		if !isStream || isFinalChunk {
			plugin.clearBoundCacheState(ctx, requestID, state)
		}
	}()

	// PreLLMHook short-circuited from cache (non-final stream chunks of a
	// replay land here). Telemetry is already stamped on the final chunk by
	// stampCacheMetadataForHit; non-final chunks have no metadata to add.
	// Without this guard non-final chunks would slip into addStreamingResponse
	// and trigger a duplicate write at the same directCacheID
	// (Weaviate 422 "id already exists").
	if state.ShortCircuited {
		return res, nil, nil
	}

	storageID, embedding, shouldStoreEmbeddings := plugin.resolveStorageIDAndEmbedding(ctx, state, requestID, requestType)

	// Stamp cache_debug telemetry FIRST so callers can observe that the
	// plugin ran a lookup, regardless of whether we then choose to skip
	// writing the entry (no-store header, CacheSkipKey set after PreLLMHook,
	// large-payload modes, etc.). Observability shouldn't depend on the write
	// decision — that was previously the case and made the cache layer
	// invisible to callers using no-store.
	plugin.stampCacheMetadataForMiss(state, extraFields, storageID, isStream, isFinalChunk)

	// Decide whether to skip writing. On a stream, once any chunk skips
	// writing (via no-store, CacheSkipKey, or large-payload mode), drop any
	// buffered chunks immediately and latch writeSkipped so later chunks
	// cannot flush an incomplete stream if the context value is cleared.
	if state.writeSkipped.Load() || plugin.shouldSkipCacheWrite(ctx) {
		state.writeSkipped.Store(true)
		if isStream {
			plugin.cleanupAttemptStreamAccumulator(state, requestID)
		}
		return res, nil, nil
	}

	// A cached tool call is replayed into a later caller's agent loop and
	// executed under that caller's authority, with arguments the model chose
	// for someone else's prompt. Unless the operator opted in, such responses
	// are never persisted. For a stream the accumulator is marked failed so
	// the chunks already buffered are dropped with it and nothing is flushed.
	if !plugin.config.CacheToolCallResponses && responseHasToolCalls(res) {
		if !isStream {
			plugin.logger.Debug("Skipping cache write (namespace=%s, id=%s): response carries tool calls and cache_tool_call_responses is disabled", plugin.config.VectorStoreNamespace, storageID)
		} else if plugin.failStreamAccumulator(plugin.ensureAccumulatorKey(state, requestID), storageID, isFinalChunk) {
			plugin.logger.Debug("Skipping cache write (namespace=%s, id=%s): stream carries tool calls and cache_tool_call_responses is disabled", plugin.config.VectorStoreNamespace, storageID)
		}
		return res, nil, nil
	}

	cacheKey, ok := plugin.resolveCacheKey(ctx)
	if !ok {
		state.writeSkipped.Store(true)
		if isStream {
			plugin.cleanupAttemptStreamAccumulator(state, requestID)
		}
		return res, nil, nil
	}

	cacheTTL := plugin.resolveTTL(ctx)
	paramsHash := state.ParamsHash

	embeddingToStore := embedding
	placeholder := state.PlaceholderEmbeddings
	if !shouldStoreEmbeddings {
		embeddingToStore = nil
	}

	// Without a direct cache ID (a semantic-only request skips the direct lookup) the entry is
	// stored under the request's own ID, which no lookup reads, so only a semantic search can
	// find it, and only through a real embedding. Without one the entry could never be served.
	if state.DirectCacheID == "" && (placeholder || len(embeddingToStore) == 0) {
		if !isStream || isFinalChunk {
			plugin.logger.Debug("Skipping semantic cache write (namespace=%s, id=%s): no direct cache ID and no embedding, so no lookup could find the entry", plugin.config.VectorStoreNamespace, storageID)
		}
		return res, nil, nil
	}

	// A store that requires vectors (Weaviate, Qdrant, Pinecone, chromem)
	// rejects an empty-vector upsert ("Expected some vectors"). When embedding
	// generation failed upstream (transient provider error, key resolution
	// failure), the entry is still written, under the placeholder vector, so the
	// direct path serves it exactly as on a store that needs no vector. Only
	// semantic hits are lost for this entry. The embedding failure itself was
	// already reported as a warning by PreLLMHook, once per request.
	if plugin.store.RequiresVectors() && len(embeddingToStore) == 0 {
		placeholder = true
		embeddingToStore = plugin.placeholderVector()
		if len(embeddingToStore) == 0 {
			if !isStream || isFinalChunk {
				plugin.logger.Warn("Skipping semantic cache write (namespace=%s, id=%s): store requires vectors, no embedding is available and dimension %d cannot hold a placeholder", plugin.config.VectorStoreNamespace, storageID, plugin.config.Dimension)
			}
			return res, nil, nil
		}
		if !isStream || isFinalChunk {
			plugin.logger.Debug("No embedding for cache entry (namespace=%s, id=%s); storing it under the placeholder vector for direct lookups only", plugin.config.VectorStoreNamespace, storageID)
		}
	}

	// Serialize the response NOW, while this goroutine still owns a safe view
	// of it. Core mutates the delivered response right after the post-hook
	// chain returns (nils ExtraFields.RawRequest/RawResponse, restamps
	// PopulateExtraFields — see core/bifrost.go onResult), so the async writer
	// below must never dereference res: it gets only these owned bytes.
	// Serialization failure is nonfatal — skip the write, keep the response
	// flowing (issue #7233).
	responseData, err := marshalCachedResponse(res)
	if err != nil {
		switch {
		case !isStream:
			plugin.logger.Warn("Skipping cache write (namespace=%s, id=%s): failed to marshal response: %v", plugin.config.VectorStoreNamespace, storageID, err)
		case plugin.failStreamAccumulator(plugin.ensureAccumulatorKey(state, requestID), storageID, isFinalChunk):
			// First failure for this stream: report it once, with the error of
			// the chunk that actually failed. Later chunks stay quiet, and the
			// stream is never flushed — a replay missing one chunk would hand
			// the client a gap.
			plugin.logger.Warn("Skipping cache write (namespace=%s, id=%s): failed to marshal response chunk, dropping the whole stream: %v", plugin.config.VectorStoreNamespace, storageID, err)
		}
		return res, nil, nil
	}

	// The placeholder says nothing about the prompt, yet a different prompt's embedding can sit
	// close to it. Semantic searches filter on params_hash, so leaving it off keeps the entry out
	// of every one; the direct path reads the entry by its ID and never looks at params_hash.
	if placeholder {
		paramsHash = ""
	}
	unifiedMetadata := plugin.buildUnifiedMetadata(provider, model, paramsHash, cacheKey, cacheTTL)

	if isStream {
		// Append the owned serialized chunk synchronously — the accumulator
		// must never hold the caller's response pointer. Sort keys are
		// captured here too, for the same reason. Only the final flush's
		// store write runs async.
		accKey := plugin.ensureAccumulatorKey(state, requestID)
		index, chunkIndex := responseSortKey(res)
		chunk := &StreamChunk{
			Timestamp:  time.Now(),
			Serialized: string(responseData),
			Index:      index,
			ChunkIndex: chunkIndex,
		}
		shouldFlush, err := plugin.addStreamingResponse(accKey, storageID, chunk, embeddingToStore, unifiedMetadata, cacheTTL, isFinalChunk)
		if err != nil {
			plugin.logger.Warn("Failed to cache streaming response (namespace=%s, id=%s): %v. The cache_id stamped on the response will not resolve on subsequent lookups.", plugin.config.VectorStoreNamespace, storageID, err)
			return res, nil, nil
		}
		if !shouldFlush {
			return res, nil, nil
		}
		plugin.cacheWriter(storageID, func(cacheCtx context.Context) {
			if err := plugin.processAccumulatedStream(cacheCtx, accKey); err != nil {
				plugin.logger.Warn("Failed to cache streaming response (namespace=%s, id=%s): %v. The cache_id stamped on the response will not resolve on subsequent lookups.", plugin.config.VectorStoreNamespace, storageID, err)
			}
		})
		return res, nil, nil
	}

	plugin.cacheWriter(storageID, func(cacheCtx context.Context) {
		if err := plugin.addNonStreamingResponse(cacheCtx, storageID, responseData, embeddingToStore, unifiedMetadata, cacheTTL); err != nil {
			plugin.logger.Warn("Failed to cache single response (namespace=%s, id=%s): %v. The cache_id stamped on the response will not resolve on subsequent lookups.", plugin.config.VectorStoreNamespace, storageID, err)
		}
	})

	return res, nil, nil
}

// cacheWriter runs write on a goroutine tracked by writersWg, with its
// own background context bounded by CacheSetTimeout so client cancellation
// after the response is delivered doesn't drop the cache write. A panic
// inside the store client is recovered and logged rather than propagated:
// the response has already been delivered, so the only consequence of a
// broken cache backend is that the cache_id stamped on it will not resolve
// on subsequent lookups. A crashed process for a failed cache write is never
// acceptable (issue #7450).
func (plugin *Plugin) cacheWriter(storageID string, write func(ctx context.Context)) {
	plugin.writersWg.Add(1)
	go func() {
		defer plugin.writersWg.Done()
		defer func() {
			if r := recover(); r != nil {
				plugin.logger.Error("Semantic cache write panicked (namespace=%s, id=%s): %v. The cache_id stamped on the response will not resolve on subsequent lookups.\n%s", plugin.config.VectorStoreNamespace, storageID, r, debug.Stack())
			}
		}()
		cacheCtx, cancel := context.WithTimeout(context.Background(), CacheSetTimeout)
		defer cancel()
		write(cacheCtx)
	}()
}

// shouldSkipCacheWrite returns true if the upstream response should NOT be
// written to the cache store. Telemetry (cache_debug) is stamped before this
// is consulted, so callers retain observability on misses even when no_store
// or large-payload modes are in effect. The cache-hit-replay case is handled
// separately as an early return in PostLLMHook because it must short-circuit
// before stamping (cache_debug for hits is already populated by
// stampCacheMetadataForHit during PreLLMHook).
func (plugin *Plugin) shouldSkipCacheWrite(ctx *schemas.BifrostContext) bool {
	if bifrost.GetBoolFromContext(ctx, CacheSkipKey) {
		return true
	}
	if isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
		return true
	}
	if isLargeResponse, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool); ok && isLargeResponse {
		return true
	}
	if noStore, ok := ctx.Value(CacheNoStoreKey).(bool); ok && noStore {
		return true
	}
	return false
}

// resolveStorageIDAndEmbedding picks the storage ID (deterministic directCacheID
// when direct search ran, else the request UUID) and resolves the embedding
// from per-request state. shouldStoreEmbeddings is false for explicit
// direct-only requests on stores that don't require vectors — those entries
// skip the embedding column entirely.
func (plugin *Plugin) resolveStorageIDAndEmbedding(ctx *schemas.BifrostContext, state *cacheState, requestID string, requestType schemas.RequestType) (storageID string, embedding []float32, shouldStoreEmbeddings bool) {
	storageID = requestID
	if state.DirectCacheID != "" {
		storageID = state.DirectCacheID
	}

	shouldStoreEmbeddings = true
	if cacheTypeVal, isCacheType := ctx.Value(CacheTypeKey).(CacheType); isCacheType && cacheTypeVal == CacheTypeDirect && !plugin.store.RequiresVectors() {
		shouldStoreEmbeddings = false
	}

	isEmbeddingOrTranscription := requestType == schemas.EmbeddingRequest || requestType == schemas.TranscriptionRequest
	needsEmbedding := shouldStoreEmbeddings && !isEmbeddingOrTranscription
	needsZeroVector := isEmbeddingOrTranscription && plugin.store.RequiresVectors()

	if needsEmbedding || needsZeroVector {
		// embedding may still be nil — fine for direct hash matching unless the
		// store requires vectors (in which case Add will reject downstream).
		embedding = state.Embeddings
	}
	return storageID, embedding, shouldStoreEmbeddings
}

// stampCacheMetadataForMiss attaches cache miss metadata to the response. It
// always sets CacheHit=false and CacheID to the storage ID where the entry
// will be written, so the caller can later invalidate via ClearCacheForCacheID.
// Embedding-cost fields (ProviderUsed/ModelUsed/InputTokens) are only stamped
// when semantic search actually ran. For streams, only the final chunk is
// stamped to avoid duplicating telemetry.
func (plugin *Plugin) stampCacheMetadataForMiss(state *cacheState, extraFields *schemas.BifrostResponseExtraFields, storageID string, isStream, isFinalChunk bool) {
	if isStream && !isFinalChunk {
		return
	}
	if extraFields.CacheDebug == nil {
		extraFields.CacheDebug = &schemas.BifrostCacheMetadata{}
	}
	cacheMetadata := extraFields.CacheDebug
	cacheMetadata.CacheHit = false
	cacheMetadata.CacheID = bifrost.Ptr(storageID)
	if state.EmbeddingsInputTokens > 0 {
		inputTokens := state.EmbeddingsInputTokens
		cacheMetadata.ProviderUsed = bifrost.Ptr(string(plugin.config.Provider))
		cacheMetadata.ModelUsed = bifrost.Ptr(plugin.config.EmbeddingModel)
		cacheMetadata.InputTokens = &inputTokens
	}
}

// resolveTTL returns the per-request TTL override if present, else the plugin
// default. A non-positive override (0 or negative) is treated as "use default"
// to mirror how Config.UnmarshalJSON + Init treat TTL=0 at construction time —
// otherwise a header of "0s" would yield expires_at=now and silently kill the
// cache write for the affected request, which is rarely what the caller wants.
func (plugin *Plugin) resolveTTL(ctx *schemas.BifrostContext) time.Duration {
	if v := ctx.Value(CacheTTLKey); v != nil {
		if ttl, ok := v.(time.Duration); ok {
			if ttl > 0 {
				return ttl
			}
			plugin.logger.Debug("ignoring non-positive per-request TTL override %v, falling back to plugin default", ttl)
		} else {
			plugin.logger.Warn("TTL is not a time.Duration, using default TTL")
		}
	}
	return plugin.config.TTL
}

// WaitForPendingOperations blocks until all pending cache operations (goroutines) complete.
// This is useful in tests to ensure cache entries are stored before checking for cache hits.
// It does NOT wait on background loops — those only exit on Cleanup.
func (plugin *Plugin) WaitForPendingOperations() {
	plugin.writersWg.Wait()
}

// Cleanup stops the background loops and drains in-flight cache writes. It
// leaves persisted entries in place so unexpired entries survive restarts.
func (plugin *Plugin) Cleanup() error {
	plugin.cleanupOnce.Do(func() {
		close(plugin.stopCh)
		plugin.writersWg.Wait()
		plugin.cleanupWg.Wait()

		// Final sweep: the periodic reaper only fires once per streamCleanupInterval,
		// so any abandoned accumulator added in the window between the last tick
		// and stopCh is still in memory. This call evicts those before we return.
		plugin.cleanupOldStreamAccumulators()
	})
	return nil
}

// SetEmbeddingRequestExecutor wires up the function the plugin uses to call
// out to the embedding provider. Must be set before the plugin starts
// serving traffic; semantic search is silently skipped while it's nil.
func (plugin *Plugin) SetEmbeddingRequestExecutor(executor EmbeddingRequestExecutor) {
	plugin.embeddingRequestExecutor = executor
}

// PartialClearError reports a clear that could not delete every entry it found.
type PartialClearError struct {
	Deleted int
	Failed  int
}

func (e *PartialClearError) Error() string {
	return fmt.Sprintf("failed to delete %d of %d cache entries", e.Failed, e.Deleted+e.Failed)
}

// DeletedEntries returns how many entries were deleted despite the failure.
func (e *PartialClearError) DeletedEntries() int { return e.Deleted }

// ClearCacheForKey deletes every entry written under the given cache_key.
// Use this to invalidate a tenant or feature scope in bulk. Per-entry
// deletion is available via ClearCacheForCacheID. It returns a
// *PartialClearError when some entries could not be deleted.
func (plugin *Plugin) ClearCacheForKey(cacheKey string) error {
	queries := []vectorstore.Query{
		{
			Field:    "cache_key",
			Operator: vectorstore.QueryOperatorEqual,
			Value:    cacheKey,
		},
		{
			Field:    "from_bifrost_semantic_cache_plugin",
			Operator: vectorstore.QueryOperatorEqual,
			Value:    true,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), CacheSetTimeout)
	defer cancel()
	results, err := plugin.store.DeleteAll(ctx, plugin.config.VectorStoreNamespace, queries)
	if err != nil {
		plugin.logger.Warn("Failed to delete cache entries for key '%s': %v", cacheKey, err)
		return err
	}

	failed := 0
	for _, result := range results {
		if result.Status == vectorstore.DeleteStatusError {
			plugin.logger.Warn("Failed to delete cache entry for key %s: %s", result.ID, result.Error)
			failed++
		}
	}
	if failed > 0 {
		return &PartialClearError{Deleted: len(results) - failed, Failed: failed}
	}

	plugin.logger.Debug("Deleted all cache entries for key %s", cacheKey)

	return nil
}

// ClearCacheForCacheID deletes a single cache entry by its storage ID. The
// caller obtains the ID from the response's cache metadata compatibility field,
// which is stamped on both cache hits and cache misses — so the same handle
// works whether the request wrote the entry or read it.
func (plugin *Plugin) ClearCacheForCacheID(cacheID string) error {
	if cacheID == "" {
		return fmt.Errorf("cache ID is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), CacheSetTimeout)
	defer cancel()
	if err := plugin.store.Delete(ctx, plugin.config.VectorStoreNamespace, cacheID); err != nil {
		plugin.logger.Warn("Failed to delete cache entry %s: %v", cacheID, err)
		return err
	}
	plugin.logger.Debug("Deleted cache entry %s", cacheID)
	return nil
}
