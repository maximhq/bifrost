package oauth2

import (
	"context"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/lrucache"
)

// defaultUserTokenCacheCapacity bounds the per-user token cache. Session-mode
// identities are caller-asserted strings, so the cache must stay bounded no
// matter what identities callers present; least-recently-used entries are
// dropped once the capacity is reached.
const defaultUserTokenCacheCapacity = 4096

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

// userTokenCache adapts lrucache.Cache to per-caller OAuth access-token
// lookups: it owns the binding-key scheme, registers each entry under its
// token row ID for targeted eviction (refresh, revoke, needs_reauth), treats
// expired entries as misses via the validator so the database path keeps
// every expiry and refresh decision, and provides the scoped bulk evictions
// the credential lifecycle needs (by target, virtual key, and user).
//
// Locking: the cache owns its consistency and must never be guarded by the
// provider's own lock. The provider's lock is held across token-endpoint
// network I/O during refresh and revocation, so sharing it would stall
// every cached read behind unrelated upstream traffic.
type userTokenCache struct {
	cache *lrucache.Cache[cachedUserToken]
}

// userTokenCacheKey builds the cache key for a (mode, identity, target)
// binding, plus an optional subject discriminator. The target's kind is part
// of the key, so an MCP client and a relay with the same ID never share an
// entry. identity is a
// caller-asserted string (see the doc comment above) with no charset
// restriction, so this goes through lrucache.EncodeKey rather than a plain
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
// exchange pass "" here, and the scoped eviction predicates
// below ignore this component so VK-/user-level bulk eviction still matches
// every subject sharing that identity.
func userTokenCacheKey(mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget, subjectDiscriminator string) string {
	return lrucache.EncodeKey(string(mode), identity, string(target.Kind), target.ID, subjectDiscriminator)
}

// splitUserTokenCacheKey is userTokenCacheKey's inverse, for the scoped
// eviction predicates.
func splitUserTokenCacheKey(key string) (mode, identity string, target schemas.CredentialTarget, subjectDiscriminator string, ok bool) {
	parts, ok := lrucache.DecodeKey(key, 5)
	if !ok {
		return "", "", schemas.CredentialTarget{}, "", false
	}
	return parts[0], parts[1], schemas.CredentialTarget{Kind: schemas.CredentialTargetKind(parts[2]), ID: parts[3]}, parts[4], true
}

// sameTarget reports whether a and b name the same target: kind and ID alike.
func sameTarget(a, b schemas.CredentialTarget) bool {
	return a.Kind == b.Kind && a.ID == b.ID
}

func newUserTokenCache(capacity int) *userTokenCache {
	if capacity <= 0 {
		capacity = defaultUserTokenCacheCapacity
	}
	return &userTokenCache{
		cache: lrucache.New(capacity, lrucache.WithValidator(func(v cachedUserToken) bool {
			// An expired entry is a miss: the caller falls through to the
			// full database path, which owns all expiry and refresh
			// decisions. nil means non-expiring.
			return v.expiresAt == nil || time.Now().Before(*v.expiresAt)
		})),
	}
}

// Get returns the cached value for key. A hit whose expiry has passed is
// removed and reported as a miss.
func (c *userTokenCache) Get(key string) (cachedUserToken, bool) {
	if c == nil {
		return cachedUserToken{}, false
	}
	return c.cache.Get(key)
}

// Fill runs fill for key with single-flight deduplication: concurrent
// callers for the same key wait for one leader and share its result and
// error, so a refresh burst for one identity performs a single database
// read (and at most one upstream refresh) instead of a stampede. A
// successful result is cached under both the binding key and its token row
// ID; errors are propagated but never cached.
func (c *userTokenCache) Fill(ctx context.Context, key string, fill func() (cachedUserToken, error)) (cachedUserToken, error) {
	if c == nil {
		return fill()
	}
	return c.cache.Fill(ctx, key, func() (cachedUserToken, string, error) {
		value, err := fill()
		return value, value.tokenID, err
	})
}

// Evict removes the entry for an exact binding key, if present.
func (c *userTokenCache) Evict(key string) {
	if c == nil {
		return
	}
	c.cache.Evict(key)
}

// EvictByTokenID removes the entry holding the given token row ID, if any.
func (c *userTokenCache) EvictByTokenID(tokenID string) {
	if c == nil {
		return
	}
	c.cache.EvictByIndex(tokenID)
}

// EvictByTarget removes every cached entry bound to target, across all auth
// modes and identities. Used when a target-level change invalidates its
// tokens as a set, such as credential rotation or the target's deletion. A
// linear sweep is fine here: these are rare admin operations and the cache is
// bounded.
func (c *userTokenCache) EvictByTarget(target schemas.CredentialTarget) {
	if c == nil || !target.IsSet() {
		return
	}
	c.cache.EvictWhere(func(key string) bool {
		_, _, keyTarget, _, ok := splitUserTokenCacheKey(key)
		return ok && sameTarget(keyTarget, target)
	})
}

// EvictByBinding removes every cached entry for a (mode, identity, target)
// binding, across every subjectDiscriminator. Used for
// token_exchange's force-refresh, which knows the binding but not the
// specific bearer token's fingerprint (and, for auth_type token_exchange,
// several distinct subject tokens can be cached under the same binding —
// see userTokenCacheKey's doc comment).
func (c *userTokenCache) EvictByBinding(mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) {
	if c == nil || identity == "" || !target.IsSet() {
		return
	}
	c.cache.EvictWhere(func(key string) bool {
		keyMode, keyIdentity, keyTarget, _, ok := splitUserTokenCacheKey(key)
		return ok && keyMode == string(mode) && keyIdentity == identity && sameTarget(keyTarget, target)
	})
}

// EvictByVirtualKey removes every cached vk-mode entry bound to the given
// virtual key, across all targets. Used when a virtual key change
// orphans or deletes its token rows as a set.
func (c *userTokenCache) EvictByVirtualKey(virtualKeyID string) {
	if c == nil || virtualKeyID == "" {
		return
	}
	c.cache.EvictWhere(func(key string) bool {
		mode, identity, _, _, ok := splitUserTokenCacheKey(key)
		return ok && mode == string(schemas.MCPAuthModeVK) && identity == virtualKeyID
	})
}

// EvictByUser removes every cached user-mode entry bound to the given user,
// across all targets. Used when a user-level change orphans or deletes
// the user's token rows as a set.
func (c *userTokenCache) EvictByUser(userID string) {
	if c == nil || userID == "" {
		return
	}
	c.cache.EvictWhere(func(key string) bool {
		mode, identity, _, _, ok := splitUserTokenCacheKey(key)
		return ok && mode == string(schemas.MCPAuthModeUser) && identity == userID
	})
}

// Flush drops every cached entry.
func (c *userTokenCache) Flush() {
	if c == nil {
		return
	}
	c.cache.Flush()
}

// Len reports the number of cached entries.
func (c *userTokenCache) Len() int {
	if c == nil {
		return 0
	}
	return c.cache.Len()
}
