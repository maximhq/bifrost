package mcp_headers

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// credentialCache is the credential cache's name in the live store.
const credentialCache = "mcp_header_credentials"

// cachedHeaderCredential is the value cached per (auth mode, identity,
// mcp client) binding: the row ID (for targeted eviction) and the parsed
// credential. Header credentials carry no expiry and have no refresh
// machinery, so there is no expiry-as-miss logic; explicit eviction is the
// only way a cached entry stops being served. The credential pointer is
// private to the cache: the provider hands callers a deep copy so a caller
// mutating the returned Headers map can never corrupt the cached value.
type cachedHeaderCredential struct {
	credentialID string
	credential   *schemas.MCPHeadersUserCredential
}

// headerCredentialCache adapts a live-store cache to per-user MCP header
// credential lookups: it owns the binding-key scheme, registers each entry
// under its credential row ID for targeted eviction (upsert, delete,
// revoke), and provides the scoped bulk evictions the credential lifecycle
// needs (by MCP client, virtual key, and user). No validator is installed:
// header credentials never expire, so explicit eviction is the only
// invalidation.
type headerCredentialCache struct {
	cache *livestore.Cache[headerCredentialRequest, cachedHeaderCredential]
}

// headerCredentialRequest names the (mode, identity, mcp client) binding a credential lookup reads.
type headerCredentialRequest struct {
	mode        schemas.MCPAuthMode
	identity    string
	mcpClientID string
}

// key is the cache key of the request's binding.
func (r headerCredentialRequest) key() string {
	return headerCredentialCacheKey(r.mode, r.identity, r.mcpClientID)
}

// headerCredentialCacheKey builds the cache key for a (mode, identity,
// mcp client) binding. identity is a caller-asserted string with no
// charset restriction, so this goes through livestore.EncodeKey rather than
// a plain separator join — see its doc comment for why a naive join lets
// an identity value forge a component boundary and alias two distinct
// bindings onto one cache entry. Admin-mode bindings carry an empty
// identity component by design.
func headerCredentialCacheKey(mode schemas.MCPAuthMode, identity, mcpClientID string) string {
	return livestore.EncodeKey(string(mode), identity, mcpClientID)
}

// splitHeaderCredentialCacheKey is headerCredentialCacheKey's inverse, for
// the scoped eviction predicates.
func splitHeaderCredentialCacheKey(key string) (mode, identity, clientID string, ok bool) {
	parts, ok := livestore.DecodeKey(key, 3)
	if !ok {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// newHeaderCredentialCache creates the credential cache in live, whose misses load answers. Each
// credential is registered under its row ID, for EvictByCredentialID. Session-mode identities are
// caller-asserted strings, but only credentials that exist are cached: a lookup that finds none is an
// error, and errors are not cached. So the cache holds at most one entry per stored credential,
// whatever identities callers present.
func newHeaderCredentialCache(live *livestore.Store, load func(ctx context.Context, req headerCredentialRequest) (cachedHeaderCredential, error)) (*headerCredentialCache, error) {
	// caller-keyed: header credentials
	cache, err := live.NewCache[headerCredentialRequest, cachedHeaderCredential](context.Background(), credentialCache, headerCredentialRequest.key,
		func(ctx context.Context, req headerCredentialRequest) (cachedHeaderCredential, string, error) {
			value, err := load(ctx, req)
			return value, value.credentialID, err
		},
		// Concurrent lookups of one credential share one load and its result or error.
		livestore.WithSharedFills[cachedHeaderCredential](),
		livestore.WithCacheLabels(headerCredentialLabels))
	if err != nil {
		return nil, err
	}
	return &headerCredentialCache{cache: cache}, nil
}

// headerCredentialLabels files a cached credential under its MCP client and, when the key names one,
// its caller, read from its key, so the caller's removal (Store.DeleteByLabel with
// registry.CallerLabel) and a client-level change (EvictByMCPClient) drop it without a sweep.
func headerCredentialLabels(key string, _ cachedHeaderCredential) []string {
	mode, identity, clientID, ok := splitHeaderCredentialCacheKey(key)
	if !ok {
		return nil
	}
	labels := []string{livestore.EncodeKey("mcp_header_client", clientID)}
	if identity != "" {
		labels = append(labels, registry.CallerLabel(schemas.MCPAuthMode(mode), identity))
	}
	return labels
}

// Get returns the credential for req's binding: a held one, or else the one the cache's loader reads
// for req. Header credentials have no expiry, so a held one is served as-is until an eviction removes
// it. Concurrent misses for one binding share one load and its result and error, so a tool-call
// burst for one identity performs a single database read instead of a stampede. A loaded credential
// is held under the binding's key and its credential row ID; errors are returned but never cached.
func (c *headerCredentialCache) Get(ctx context.Context, req headerCredentialRequest) (cachedHeaderCredential, error) {
	return c.cache.Get(ctx, req)
}

// Evict removes the entry for an exact binding key, if present.
func (c *headerCredentialCache) Evict(key string) {
	c.cache.Evict(key)
}

// EvictByCredentialID removes the entry holding the given credential row ID,
// if any.
func (c *headerCredentialCache) EvictByCredentialID(credentialID string) {
	c.cache.EvictByIndex(credentialID)
}

// EvictByMCPClient removes every cached entry bound to the given MCP client,
// across all auth modes and identities, including the admin-mode binding
// (whose identity component is empty). Used when a client-level change
// invalidates its credential rows as a set, such as a header schema change
// or client deletion.
func (c *headerCredentialCache) EvictByMCPClient(mcpClientID string) {
	if mcpClientID == "" {
		return
	}
	c.cache.EvictByLabel(livestore.EncodeKey("mcp_header_client", mcpClientID))
}

// Len reports the number of cached entries.
func (c *headerCredentialCache) Len() int {
	return c.cache.Len()
}
