package semanticcache

import (
	"strconv"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// attemptStateKey binds a request's cacheState to its BifrostContext so an
// overlapping request reusing a caller-supplied request ID cannot overwrite or
// clear another request's state, writeSkipped latch, or stream accumulator.
type attemptStateKey struct {
	plugin *Plugin
}

// cacheState holds per-request state for the semantic cache plugin. It's
// keyed by the request ID and lives between PreLLMHook (where it's populated)
// and PostLLMHook (where it's consumed and cleared).
//
// Centralizes what used to be a set of stringly-typed BifrostContext keys
// (directCacheID, paramsHash, embeddings, embedding input tokens) into one
// struct so the lifecycle is explicit and consumers don't have to chase
// ctx.Value/SetValue calls across files.
//
// No mutex is needed: per-request access is serialized — PreLLMHook runs once,
// PostLLMHook runs once per chunk in order, and the only async path
// (PostLLMHook's storage goroutine) snapshots the values it needs into locals
// before launching.
type cacheState struct {
	DirectCacheID         string
	ParamsHash            string
	Embeddings            []float32
	EmbeddingsInputTokens int
	PlaceholderEmbeddings bool // Embeddings is the placeholder vector, not an embedding of the prompt

	// FilteredInput caches getInputForCaching(req) so attachment extraction,
	// embedding text extraction, and history-threshold checks reuse the same
	// filtered slice instead of re-filtering on each call.
	FilteredInput interface{}

	// IdentityScope is who the request is made by, folded into the params hash
	// so an entry is only ever served to the identity that wrote it. Nil when
	// identity scoping is disabled; empty (not nil) for a request with no
	// identity. See resolveIdentityScope.
	IdentityScope map[string]interface{}

	// ShortCircuited is set when PreLLMHook served the response from cache
	// (returned a non-nil LLMPluginShortCircuit). PostLLMHook uses this to
	// skip the entire cache-write path: only the FINAL replay chunk carries
	// cache metadata's CacheHit=true, so shouldSkipCaching() can't catch the
	// non-final chunks on its own — without this flag they'd flow into
	// addStreamingResponse and trigger a duplicate write at the same
	// directCacheID (Weaviate 422 "id already exists").
	ShortCircuited bool
	writeSkipped   atomic.Bool             // sticky write-skip flag set by PostLLMHook for this attempt
	ownerRoot      *schemas.BifrostContext // root BifrostContext that owns this bound state (nil for unbound test states)
	requestID      string                  // request ID under which this state was published in cacheStates
	streamKey      string                  // per-attempt key in streamAccumulators, isolated from duplicate request IDs

	CreatedAt time.Time
}

// accumulatorKey returns the per-attempt stream accumulator key for a
// context-bound state (empty until the first stream accumulator is created),
// or requestID for unbound states seeded directly by unit tests.
func (s *cacheState) accumulatorKey(requestID string) string {
	if s == nil {
		return ""
	}
	if s.ownerRoot != nil {
		return s.streamKey
	}
	return requestID
}

// cacheStateMaxAge bounds how long an orphaned cacheState may live in memory
// before being reaped.
const cacheStateMaxAge = 60 * time.Minute

// cacheStateCleanupInterval bounds the worst-case staleness of an orphaned
// state to ~maxAge + interval.
const cacheStateCleanupInterval = 5 * time.Minute

// createCacheState writes a fresh state for requestID, overwriting any prior.
// PreLLMHook calls this at the top so retries / reused requestIDs don't
// inherit stale fields.
func (p *Plugin) createCacheState(requestID string) *cacheState {
	state := &cacheState{CreatedAt: time.Now()}
	p.cacheStates.Store(requestID, state)
	return state
}

// storeCacheState publishes a fully populated cacheState for requestID,
// replacing any prior entry. PreLLMHook populates state locally and stores it
// once ready so concurrent readers reusing a caller-supplied request ID never
// observe partially initialized fields.
func (p *Plugin) storeCacheState(requestID string, state *cacheState) {
	p.cacheStates.Store(requestID, state)
}

// nextStreamKey allocates an internal per-attempt key for streamAccumulators
// so concurrent streams sharing a caller-supplied request ID never mingle
// chunks or drop each other's buffers.
func (p *Plugin) nextStreamKey(requestID string) string {
	return requestID + "#" + strconv.FormatUint(p.nextAttemptID.Add(1), 36)
}

// ensureAccumulatorKey returns the streamAccumulators key for state, lazily
// allocating a unique per-attempt key on the first stream accumulator use so
// unary requests and cache hits avoid extra allocations.
func (p *Plugin) ensureAccumulatorKey(state *cacheState, requestID string) string {
	if state == nil || state.ownerRoot == nil {
		return requestID
	}
	if state.streamKey == "" {
		state.streamKey = p.nextStreamKey(requestID)
	}
	return state.streamKey
}

// cleanupAttemptStreamAccumulator drops state's stream accumulator if one
// could exist, avoiding map lookups on unary requests or streams that never
// buffered a chunk.
func (p *Plugin) cleanupAttemptStreamAccumulator(state *cacheState, requestID string) {
	if key := state.accumulatorKey(requestID); key != "" {
		p.cleanupStreamAccumulator(key)
	}
}

// bindCacheState binds a populated cacheState to ctx's root BifrostContext and
// publishes it in cacheStates for requestID. Any prior attempt state owned by
// the same root (from a retry or fallback) has its stream accumulator and
// matching cacheStates entry cleared first, while state inherited from a
// parent request's root context is left untouched.
func (p *Plugin) bindCacheState(ctx *schemas.BifrostContext, requestID string, state *cacheState) {
	if prior := p.getBoundCacheState(ctx); prior != nil {
		priorReqID := prior.requestID
		if priorReqID == "" {
			priorReqID = requestID
		}
		p.cleanupAttemptStreamAccumulator(prior, priorReqID)
		if priorReqID != "" {
			p.cacheStates.CompareAndDelete(priorReqID, prior)
		}
	}
	state.ownerRoot = ctx.Root()
	state.requestID = requestID
	ctx.SetValue(attemptStateKey{plugin: p}, state)
	p.storeCacheState(requestID, state)
}

// getBoundCacheState returns the cacheState bound to ctx's root BifrostContext
// for this plugin instance, ignoring any state inherited from a parent
// request's context. Plugin-scoped contexts delegating to the same root still
// match via ctx.Root().
func (p *Plugin) getBoundCacheState(ctx *schemas.BifrostContext) *cacheState {
	root := ctx.Root()
	if root == nil {
		return nil
	}
	if v := ctx.Value(attemptStateKey{plugin: p}); v != nil {
		if state, ok := v.(*cacheState); ok && state.ownerRoot == root {
			return state
		}
	}
	return nil
}

// resolveAttemptCacheState returns the cacheState for this attempt: the
// context-bound state created by PreLLMHook for ctx's root, or an unbound
// cacheStates entry seeded directly by a unit test. A context without its own
// bound state never adopts another request's bound entry, whether from a
// parent context or an overlapping request sharing the same request ID.
func (p *Plugin) resolveAttemptCacheState(ctx *schemas.BifrostContext, requestID string) *cacheState {
	if state := p.getBoundCacheState(ctx); state != nil {
		return state
	}
	if state := p.getCacheState(requestID); state != nil && state.ownerRoot == nil {
		return state
	}
	return nil
}

// clearBoundCacheState clears state from ctx and removes it from cacheStates
// only if cacheStates still points to that same instance, leaving any
// overlapping request's state untouched.
func (p *Plugin) clearBoundCacheState(ctx *schemas.BifrostContext, requestID string, state *cacheState) {
	if state == nil {
		return
	}
	if p.getBoundCacheState(ctx) == state {
		ctx.ClearValue(attemptStateKey{plugin: p})
	}
	key := state.requestID
	if key == "" {
		key = requestID
	}
	if key != "" {
		p.cacheStates.CompareAndDelete(key, state)
	}
}

// getCacheState returns the cacheState for requestID, or nil if none exists.
func (p *Plugin) getCacheState(requestID string) *cacheState {
	if v, ok := p.cacheStates.Load(requestID); ok {
		return v.(*cacheState)
	}
	return nil
}

// clearCacheState drops the cacheState entry for requestID. It's safe to call
// when no entry exists.
func (p *Plugin) clearCacheState(requestID string) {
	p.cacheStates.Delete(requestID)
}

// runCacheStateCleanupLoop reaps stale cacheStates on a ticker until stopCh
// is closed. Started by Init, stopped by Cleanup.
func (p *Plugin) runCacheStateCleanupLoop() {
	defer p.cleanupWg.Done()
	ticker := time.NewTicker(cacheStateCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.cleanupOldCacheStates()
		}
	}
}

// cleanupOldCacheStates deletes every cacheState whose CreatedAt is older
// than cacheStateMaxAge. Entries this old indicate a request that never
// reached PostLLMHook (client disconnect, framework bug); reaping them
// bounds memory under abnormal traffic.
func (p *Plugin) cleanupOldCacheStates() {
	cutoff := time.Now().Add(-cacheStateMaxAge)
	var toDelete []string
	p.cacheStates.Range(func(key, value interface{}) bool {
		state := value.(*cacheState)
		if state.CreatedAt.Before(cutoff) {
			toDelete = append(toDelete, key.(string))
		}
		return true
	})
	for _, k := range toDelete {
		p.cacheStates.Delete(k)
	}
	if len(toDelete) > 0 {
		p.logger.Debug("Reaped %d stale cache states", len(toDelete))
	}
}
