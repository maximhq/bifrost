package oauth2

import (
	"context"
	"fmt"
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
// mcp client) binding. Only the fields the request path needs are kept:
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
// every expiry and refresh decision, and provides the scoped bulk evictions
// the credential lifecycle needs (by MCP client, virtual key, and user).
//
// Locking: the cache owns its consistency and must never be guarded by the
// provider's own lock. The provider's lock is held across token-endpoint
// network I/O during refresh and revocation, so sharing it would stall
// every cached read behind unrelated upstream traffic.
type userTokenCache struct {
	cache *livestore.Cache[userTokenRequest, cachedUserToken]
}

// userTokenSource is where the user token cache gets a token on a miss.
type userTokenSource int

const (
	// storedUserToken reads the binding's stored OAuth token from the config store, refreshing it
	// first when it has expired and has a refresh token.
	storedUserToken userTokenSource = iota
	// exchangedBearer exchanges the identity-provider token the request carried.
	exchangedBearer
	// exchangedStoredSignIn exchanges the token stored from the user's own sign-in.
	exchangedStoredSignIn
	// exchangedIDJAG runs the Cross App Access (ID-JAG) exchange for the user.
	exchangedIDJAG
)

// userTokenRequest is a read of the user token cache: the (mode, identity, mcp client) binding it
// names and where a miss gets the token. Its key holds the binding and, for an exchange, which
// subject is exchanged; the subject token itself rides only in the request.
type userTokenRequest struct {
	source      userTokenSource
	mode        schemas.MCPAuthMode
	identity    string
	mcpClientID string
	// config is the MCP client an exchange runs for; nil for a stored token.
	config *schemas.MCPClientConfig
	// subjectToken is the identity-provider token an exchangedBearer request exchanges.
	subjectToken string
}

// key is the cache key of the request's binding and subject (see userTokenCacheKey).
func (r userTokenRequest) key() string {
	return userTokenCacheKey(r.mode, r.identity, r.mcpClientID, r.subjectDiscriminator())
}

// subjectDiscriminator tells apart the tokens one binding holds for different subjects: the
// fingerprint of the token a request carried, the stored sign-in, or the ID-JAG profile. A stored
// OAuth token has none.
func (r userTokenRequest) subjectDiscriminator() string {
	switch r.source {
	case exchangedBearer:
		return subjectTokenFingerprint(r.subjectToken)
	case exchangedStoredSignIn:
		return storedSubjectDiscriminator
	case exchangedIDJAG:
		return schemas.TokenExchangeProfileIDJAG
	}
	return ""
}

// userTokenCacheKey builds the cache key for a (mode, identity, mcp client)
// binding, plus an optional subject discriminator. identity is a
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
// exchange pass "" here; every existing (mode, identity, mcpClientID)
// binding keeps its exact same key, and the scoped eviction predicates
// below ignore this component so VK-/user-level bulk eviction still matches
// every subject sharing that identity.
func userTokenCacheKey(mode schemas.MCPAuthMode, identity, mcpClientID, subjectDiscriminator string) string {
	return livestore.EncodeKey(string(mode), identity, mcpClientID, subjectDiscriminator)
}

// splitUserTokenCacheKey is userTokenCacheKey's inverse, for the scoped
// eviction predicates.
func splitUserTokenCacheKey(key string) (mode, identity, clientID, subjectDiscriminator string, ok bool) {
	parts, ok := livestore.DecodeKey(key, 4)
	if !ok {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

// newUserTokenCache creates the token cache in live, whose misses load answers. An expired token is
// a miss, so it is loaded again, and the database path owns every expiry and refresh decision. A
// token is dropped when it expires; one with no expiry stays until evicted. Each token is registered
// under its row ID, for EvictByTokenID. Session-mode identities are caller-asserted strings, but
// only tokens that exist are cached: a lookup that finds none, and an exchange the identity provider
// refuses, is an error, and errors are not cached. So the cache holds at most the live tokens,
// whatever identities callers present.
func newUserTokenCache(live *livestore.Store, load func(ctx context.Context, req userTokenRequest) (cachedUserToken, error)) (*userTokenCache, error) {
	// caller-keyed: OAuth tokens
	cache, err := live.NewCache[userTokenRequest, cachedUserToken](context.Background(), userTokensCache, userTokenRequest.key,
		func(ctx context.Context, req userTokenRequest) (cachedUserToken, string, error) {
			value, err := load(ctx, req)
			return value, value.tokenID, err
		},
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

// userTokenLabels files a cached token under its MCP client and, when the key names one, its caller,
// read from its key, so the caller's removal (Store.DeleteByLabel with registry.CallerLabel) and a
// client-level change (EvictByMCPClient) drop it without a sweep.
func userTokenLabels(key string, _ cachedUserToken) []string {
	mode, identity, clientID, _, ok := splitUserTokenCacheKey(key)
	if !ok {
		return nil
	}
	labels := []string{mcpClientLabel(clientID)}
	if identity != "" {
		labels = append(labels, registry.CallerLabel(schemas.MCPAuthMode(mode), identity))
	}
	return labels
}

// mcpClientLabel is the label of the tokens and Cross App Access grants held for one MCP client,
// which a client-level change drops together.
func mcpClientLabel(mcpClientID string) string {
	return livestore.EncodeKey("oauth_mcp_client", mcpClientID)
}

// Get returns the token for req's binding: a held one that has not expired, or else the one the
// cache's loader gets for req. Concurrent misses for one binding share one load and its result and
// error, so a refresh burst for one identity performs a single database read (and at most one
// upstream refresh or exchange) instead of a stampede. A loaded token is held under the binding's
// key and its token row ID; errors are returned but never cached.
func (c *userTokenCache) Get(ctx context.Context, req userTokenRequest) (cachedUserToken, error) {
	return c.cache.Get(ctx, req)
}

// loadUserToken is the user token cache's loader: it gets the token for req's binding from the
// source req names.
func (p *OAuth2Provider) loadUserToken(ctx context.Context, req userTokenRequest) (cachedUserToken, error) {
	var response *schemas.OAuth2TokenExchangeResponse
	var err error
	switch req.source {
	case storedUserToken:
		return p.loadUserAccessTokenByMode(ctx, req.mode, req.identity, req.mcpClientID)
	case exchangedBearer:
		return p.performExchange(ctx, req.config, subjectExchangeForm(req.config, req.subjectToken))
	case exchangedStoredSignIn:
		response, err = p.exchangeStoredSubject(ctx, req.config, req.identity)
	case exchangedIDJAG:
		response, _, err = p.exchangeIDJAG(ctx, req.config, idjagGrantKey{userID: req.identity, clientID: req.mcpClientID}, func() (*schemas.IDJAGSubjectToken, error) {
			return p.idjagSubject(ctx, req.identity)
		})
	default:
		return cachedUserToken{}, fmt.Errorf("unknown user token source %d", req.source)
	}
	if err != nil {
		return cachedUserToken{}, err
	}
	return cachedExchangedToken(response), nil
}

// Evict removes the entry for an exact binding key, if present.
func (c *userTokenCache) Evict(key string) {
	c.cache.Evict(key)
}

// EvictByTokenID removes the entry holding the given token row ID, if any.
func (c *userTokenCache) EvictByTokenID(tokenID string) {
	c.cache.EvictByIndex(tokenID)
}

// EvictByMCPClient removes every cached entry bound to the given MCP client,
// across all auth modes and identities. Used when a client-level change
// invalidates its tokens as a set, such as credential rotation or client
// deletion.
func (c *userTokenCache) EvictByMCPClient(mcpClientID string) {
	if mcpClientID == "" {
		return
	}
	c.cache.EvictByLabel(mcpClientLabel(mcpClientID))
}

// EvictByBinding removes every cached entry for a (mode, identity,
// mcpClientID) binding, across every subjectDiscriminator. Used for
// token_exchange's force-refresh, which knows the binding but not the
// specific bearer token's fingerprint (and, for auth_type token_exchange,
// several distinct subject tokens can be cached under the same binding —
// see userTokenCacheKey's doc comment).
func (c *userTokenCache) EvictByBinding(mode schemas.MCPAuthMode, identity, mcpClientID string) {
	if identity == "" || mcpClientID == "" {
		return
	}
	c.cache.EvictWhere(func(key string) bool {
		keyMode, keyIdentity, keyClientID, _, ok := splitUserTokenCacheKey(key)
		return ok && keyMode == string(mode) && keyIdentity == identity && keyClientID == mcpClientID
	})
}

// Len reports the number of cached entries.
func (c *userTokenCache) Len() int {
	return c.cache.Len()
}
