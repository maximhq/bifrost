package oauth2

import (
	"context"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// Names of the token and grant caches in the live store.
const (
	userTokensCache  = "oauth2_user_tokens"
	idjagGrantsCache = "oauth2_idjag_grants"
)

// cachedUserToken is the trimmed value cached per (auth mode, identity,
// target) binding. Only the fields the request path needs are kept:
// the row ID (for targeted eviction), the sanitized access token, and the
// expiry used to treat a stale hit as a miss. Refresh tokens are never
// cached; anything needing one goes back to the database row.
type cachedUserToken struct {
	tokenID     string
	accessToken string
	expiresAt   *time.Time
}

// userTokenCache adapts a live-store cache to per-user MCP OAuth access-token
// lookups: it owns the binding-key scheme, registers each entry under its
// token row ID for targeted eviction (refresh, revoke, needs_reauth), treats
// expired entries as misses via the validator so the database path keeps
// every expiry and refresh decision, and provides the scoped bulk eviction
// the credential lifecycle needs (by target); a caller's removal drops its entries by label.
//
// Locking: the cache owns its consistency and must never be guarded by the
// provider's own lock. The provider's lock is held across token-endpoint
// network I/O during refresh and revocation, so sharing it would stall
// every cached read behind unrelated upstream traffic.
type userTokenCache struct {
	cache *livestore.Cache[cachedUserToken]
}

// userTokenCacheKey builds the cache key for a (mode, identity, target)
// binding, plus an optional subject discriminator. The target is named by
// kind and ID, so an MCP client and an agent sharing an ID never share an
// entry; per-user OAuth tokens are always bound to an MCP client. identity is a
// caller-asserted string (see the doc comment above) with no charset
// restriction, so this goes through livestore.EncodeKey rather than a plain
// separator join — see its doc comment for why a naive join lets an
// identity value forge a component boundary and alias two distinct
// bindings onto one cache entry.
//
// subjectDiscriminator exists for token_exchange: MCPAuthModeVK's identity
// is the shared, stable virtual-key row ID, not the actual bearer credential
// validated on this request — without a discriminator, two callers
// presenting the same virtual key but different (e.g. different end users')
// bearer tokens would collide on one cache entry and one caller's exchanged
// upstream token would be served to the other. Callers outside token
// exchange pass "" here, and the labels in userTokenLabels ignore this
// component so caller- and binding-level eviction still matches every subject
// sharing that identity.
func userTokenCacheKey(mode schemas.MCPAuthMode, identity string, kind schemas.TokenExchangeTargetKind, targetID, subjectDiscriminator string) string {
	return livestore.EncodeKey(string(mode), identity, string(kind), targetID, subjectDiscriminator)
}

// userTokenBinding is a decoded cache key without its subject discriminator,
// for the labels in userTokenLabels.
type userTokenBinding struct {
	mode, identity, kind, targetID string
}

// splitUserTokenCacheKey is userTokenCacheKey's inverse, for the labels in
// userTokenLabels.
func splitUserTokenCacheKey(key string) (userTokenBinding, bool) {
	parts, ok := livestore.DecodeKey(key, 5)
	if !ok {
		return userTokenBinding{}, false
	}
	return userTokenBinding{mode: parts[0], identity: parts[1], kind: parts[2], targetID: parts[3]}, true
}

// newUserTokenCache creates the token cache in live. An expired token is a miss: the caller falls
// through to the full database path, which owns every expiry and refresh decision. A token is
// dropped when it expires; one with no expiry stays until evicted. Session-mode identities are
// caller-asserted strings, but only tokens that exist are cached: a lookup that finds none, and an
// exchange the identity provider refuses, is an error, and errors are not cached. So the cache
// holds at most the live tokens, whatever identities callers present.
func newUserTokenCache(live *livestore.Store) (*userTokenCache, error) {
	// caller-keyed: OAuth tokens
	cache, err := live.NewCache[cachedUserToken](context.Background(), userTokensCache,
		// Concurrent requests for one identity cause one exchange and share its result or error.
		livestore.WithSharedFills[cachedUserToken](),
		livestore.WithValidator(func(v cachedUserToken) bool {
			return v.expiresAt == nil || time.Now().Before(*v.expiresAt)
		}),
		livestore.WithCacheTTL(func(v cachedUserToken) time.Duration {
			if v.expiresAt == nil {
				return 0
			}
			if ttl := time.Until(*v.expiresAt); ttl > 0 {
				return ttl
			}
			return -1
		}),
		livestore.WithCacheLabels(userTokenLabels))
	if err != nil {
		return nil, err
	}
	return &userTokenCache{cache: cache}, nil
}

// userTokenLabels files a cached token under its target and, when the key names one, its caller
// and its binding, read from its key, so the caller's removal (Store.DeleteByLabel with
// registry.CallerLabel), a target-level change (EvictByTarget) and an upstream rejection
// (EvictByBinding) drop it without a sweep.
func userTokenLabels(key string, _ cachedUserToken) []string {
	b, ok := splitUserTokenCacheKey(key)
	if !ok {
		return nil
	}
	labels := []string{exchangeTargetLabel(schemas.TokenExchangeTargetKind(b.kind), b.targetID)}
	if b.identity != "" {
		labels = append(labels, registry.CallerLabel(schemas.MCPAuthMode(b.mode), b.identity),
			userTokenBindingLabel(schemas.MCPAuthMode(b.mode), b.identity, schemas.TokenExchangeTargetKind(b.kind), b.targetID))
	}
	return labels
}

// userTokenBindingLabel is the label of the tokens cached for one (mode, identity, target)
// binding, across every subject discriminator.
func userTokenBindingLabel(mode schemas.MCPAuthMode, identity string, kind schemas.TokenExchangeTargetKind, targetID string) string {
	return livestore.EncodeKey("oauth_token_binding", string(mode), identity, string(kind), targetID)
}

// exchangeTargetLabel is the label of the tokens and Cross App Access grants held for one token
// exchange target, which a change to the target drops together.
func exchangeTargetLabel(kind schemas.TokenExchangeTargetKind, id string) string {
	return livestore.EncodeKey("oauth_exchange_target", string(kind), id)
}

// Get returns the cached value for key. A hit whose expiry has passed is
// removed and reported as a miss.
func (c *userTokenCache) Get(key string) (cachedUserToken, bool) {
	return c.cache.Get(key)
}

// Fill runs fill for key with single-flight deduplication: concurrent
// callers for the same key wait for one leader and share its result and
// error, so a refresh burst for one identity performs a single database
// read (and at most one upstream refresh) instead of a stampede. A
// successful result is cached under both the binding key and its token row
// ID; errors are propagated but never cached.
func (c *userTokenCache) Fill(ctx context.Context, key string, fill func() (cachedUserToken, error)) (cachedUserToken, error) {
	return c.cache.Fill(ctx, key, func() (cachedUserToken, string, error) {
		value, err := fill()
		return value, value.tokenID, err
	})
}

// Evict removes the entry for an exact binding key, if present.
func (c *userTokenCache) Evict(key string) {
	c.cache.Evict(key)
}

// EvictByTokenID removes the entry holding the given token row ID, if any.
func (c *userTokenCache) EvictByTokenID(tokenID string) {
	c.cache.EvictByIndex(tokenID)
}

// EvictByTarget removes every cached entry bound to the given target, across
// all auth modes and identities. Used when a target-level change invalidates
// its tokens as a set, such as credential rotation or deletion.
func (c *userTokenCache) EvictByTarget(kind schemas.TokenExchangeTargetKind, targetID string) {
	if targetID == "" {
		return
	}
	c.cache.EvictByLabel(exchangeTargetLabel(kind, targetID))
}

// EvictByBinding removes every cached entry for a (mode, identity, target)
// binding, across every subjectDiscriminator. Used for token_exchange's
// eviction after an upstream rejection, which knows the binding but not the
// specific bearer token's fingerprint (several distinct subject tokens can be
// cached under the same binding — see userTokenCacheKey's doc comment).
func (c *userTokenCache) EvictByBinding(mode schemas.MCPAuthMode, identity string, kind schemas.TokenExchangeTargetKind, targetID string) {
	if identity == "" || targetID == "" {
		return
	}
	c.cache.EvictByLabel(userTokenBindingLabel(mode, identity, kind, targetID))
}

// Len reports the number of cached entries.
func (c *userTokenCache) Len() int {
	return c.cache.Len()
}
