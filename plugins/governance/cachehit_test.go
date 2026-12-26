package governance

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
)

// cacheHitResultCase is one shape of result the gateway cache can answer with: 10200 gross tokens of
// replayed usage, and the cache metadata that says whether the answer came from the cache.
type cacheHitResultCase struct {
	requestType schemas.RequestType
	result      func(cache *schemas.BifrostCacheMetadata) *schemas.BifrostResponse
}

// cacheHitResultCases lists every result shape the cache replays usage on.
func cacheHitResultCases() map[string]cacheHitResultCase {
	return map[string]cacheHitResultCase{
		"chat": {requestType: schemas.ChatCompletionRequest, result: func(cache *schemas.BifrostCacheMetadata) *schemas.BifrostResponse {
			result := chatUsageWithCache(0, 0)
			result.ChatResponse.ExtraFields.CacheDebug = cache
			return result
		}},
		"responses": {requestType: schemas.ResponsesRequest, result: func(cache *schemas.BifrostCacheMetadata) *schemas.BifrostResponse {
			return &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
				Usage:       responsesUsageWithCache(0),
				ExtraFields: schemas.BifrostResponseExtraFields{CacheDebug: cache},
			}}
		}},
		"responses stream terminal chunk": {requestType: schemas.ResponsesStreamRequest, result: func(cache *schemas.BifrostCacheMetadata) *schemas.BifrostResponse {
			return &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeCompleted,
				Response:    &schemas.BifrostResponsesResponse{Usage: responsesUsageWithCache(0)},
				ExtraFields: schemas.BifrostResponseExtraFields{CacheDebug: cache},
			}}
		}},
	}
}

// cacheHits lists the cache metadata a hit carries: direct, semantic with the embedding call's usage, and a
// hit that names no type.
func cacheHits() map[string]*schemas.BifrostCacheMetadata {
	return map[string]*schemas.BifrostCacheMetadata{
		"direct hit": {CacheHit: true, HitType: schemas.Ptr("direct")},
		"semantic hit": {
			CacheHit: true, HitType: schemas.Ptr("semantic"),
			ProviderUsed: schemas.Ptr("openai"), ModelUsed: schemas.Ptr("text-embedding-3-small"), InputTokens: schemas.Ptr(42),
		},
		"hit with no type": {CacheHit: true},
	}
}

// settleCacheResult runs the post hook's accounting for one result and waits until both limits have
// counted the request, which a cache hit does without moving their tokens.
func (f *cachedReadFixture) settleCacheResult(t *testing.T, requestType schemas.RequestType, requestID string, result *schemas.BifrostResponse) {
	t.Helper()
	settled := settleLimits(f.store, "sk-bf-cache", schemas.OpenAI, "gpt-4o", &UsageUpdate{})
	before := f.limit("rl-gross").RequestCurrentUsage
	f.plugin.postHookWorker(result, nil, schemas.OpenAI, "gpt-4o", requestType, requestID, "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, before+1, f.limit("rl-gross").RequestCurrentUsage)
		assert.Equal(c, before+1, f.limit("rl-net").RequestCurrentUsage)
	}, time.Second, 10*time.Millisecond)
}

// TestGatewayCacheHitChargesNoTokensToRateLimits: an answer the gateway cache served never reached a
// provider, so it counts as a request but charges no tokens, to a limit that leaves cached reads out and
// to one that does not, on every result shape the cache replays usage on.
func TestGatewayCacheHitChargesNoTokensToRateLimits(t *testing.T) {
	for shape, tc := range cacheHitResultCases() {
		for hit, cache := range cacheHits() {
			t.Run(shape+"/"+hit, func(t *testing.T) {
				f := newCachedReadFixture(t, excludeCachedReads(t))
				f.settleCacheResult(t, tc.requestType, "hit", tc.result(cache))
				assert.Equal(t, int64(0), f.limit("rl-gross").TokenCurrentUsage)
				assert.Equal(t, int64(0), f.limit("rl-net").TokenCurrentUsage)
				assert.Equal(t, int64(1), f.limit("rl-gross").RequestCurrentUsage)
				assert.Equal(t, int64(1), f.limit("rl-net").RequestCurrentUsage)
			})
		}
	}
}

// TestGatewayCacheMissStillChargesItsTokens: a lookup that found nothing went to the provider, so the
// response's tokens are charged whether or not the metadata names the embedding call, and a miss that
// follows a hit is the only one that moves the tokens.
func TestGatewayCacheMissStillChargesItsTokens(t *testing.T) {
	embedding := &schemas.BifrostCacheMetadata{
		ProviderUsed: schemas.Ptr("openai"), ModelUsed: schemas.Ptr("text-embedding-3-small"), InputTokens: schemas.Ptr(42),
	}
	for shape, tc := range cacheHitResultCases() {
		for name, cache := range map[string]*schemas.BifrostCacheMetadata{
			"miss":                 {CacheHit: false},
			"semantic miss":        embedding,
			"no cache metadata":    nil,
			"hit type without hit": {HitType: schemas.Ptr("direct")},
		} {
			t.Run(shape+"/"+name, func(t *testing.T) {
				f := newCachedReadFixture(t, nil)
				f.settle(t, tc.requestType, "miss", tc.result(cache), nil)
				assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage)
				assert.Equal(t, int64(10200), f.limit("rl-net").TokenCurrentUsage)
			})
		}
	}

	f := newCachedReadFixture(t, nil)
	hit, miss := cacheHitResultCases()["chat"], cacheHitResultCases()["chat"]
	f.settleCacheResult(t, schemas.ChatCompletionRequest, "first", hit.result(cacheHits()["direct hit"]))
	f.settle(t, schemas.ChatCompletionRequest, "second", miss.result(nil), nil)
	assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage, "only the miss is charged")
	assert.Equal(t, int64(2), f.limit("rl-gross").RequestCurrentUsage, "both count as requests")
}
