package handlers

import (
	"net/url"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// CacheClearer is the minimal contract the handler needs from the semantic
// cache plugin. Exported so the server wiring can supply a resolver without
// pulling in the plugin's concrete type and so tests can substitute a fake.
type CacheClearer interface {
	ClearCacheForCacheID(cacheID string) error
	ClearCacheForKey(cacheKey string) error
	ClearCacheForAgent(agent string) error
}

// CacheClearerResolver returns the currently-loaded cache plugin or nil if
// none is loaded. Called on every cache-clear request so plugin lifecycle
// (POST/PUT/DELETE /api/plugins) is honored — without this, the handler
// would hold a stale pointer after a plugin reload and the routes would
// silently misbehave (or never exist at all if the plugin was loaded
// post-boot rather than at startup).
type CacheClearerResolver func() CacheClearer

type CacheHandler struct {
	resolve CacheClearerResolver
}

// NewCacheHandler returns a CacheHandler that resolves the current plugin
// at request time. The handler is safe to wire unconditionally — when no
// plugin is loaded, each cache-clear request returns HTTP 400 with a clear
// message rather than the route being absent (HTTP 405). resolve itself is required; it is what
// returns nil while no plugin is loaded.
func NewCacheHandler(resolve CacheClearerResolver) (*CacheHandler, error) {
	if resolve == nil {
		return nil, MissingDependency("cache", "resolve")
	}
	return &CacheHandler{resolve: resolve}, nil
}

func (h *CacheHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.DELETE("/api/cache/clear/{cacheId}", lib.ChainMiddlewares(h.clearCache, middlewares...))
	r.DELETE("/api/cache/clear-by-key/{cacheKey}", lib.ChainMiddlewares(h.clearCacheByKey, middlewares...))
	r.DELETE("/api/cache/clear-by-agent/{agent}", lib.ChainMiddlewares(h.clearCacheByAgent, middlewares...))
}

func (h *CacheHandler) clearCache(ctx *fasthttp.RequestCtx) {
	plugin := h.resolve()
	if plugin == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "semantic_cache plugin is not loaded")
		return
	}
	cacheID, ok := ctx.UserValue("cacheId").(string)
	if !ok || cacheID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid cache ID")
		return
	}
	if err := plugin.ClearCacheForCacheID(cacheID); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to clear cache")
		return
	}
	lib.RecordAuditChange(ctx, "cache.cleared", "cache", cacheID, cacheID, nil, map[string]any{"cache_id": cacheID})

	SendJSON(ctx, map[string]any{
		"message": "Cache cleared successfully",
	})
}

func (h *CacheHandler) clearCacheByKey(ctx *fasthttp.RequestCtx) {
	plugin := h.resolve()
	if plugin == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "semantic_cache plugin is not loaded")
		return
	}
	rawKey, ok := ctx.UserValue("cacheKey").(string)
	if !ok {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid cache key")
		return
	}
	// The router matches on the raw (percent-encoded) path, so a key containing spaces, colons
	// or slashes arrives still encoded and would match no stored entry.
	cacheKey, err := url.PathUnescape(rawKey)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid cache key encoding")
		return
	}
	if err := plugin.ClearCacheForKey(cacheKey); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to clear cache")
		return
	}
	lib.RecordAuditChange(ctx, "cache.cleared", "cache", cacheKey, cacheKey, nil, map[string]any{"cache_key": cacheKey})

	SendJSON(ctx, map[string]any{
		"message": "Cache cleared successfully",
	})
}

// clearCacheByAgent deletes every entry written by requests scoped to a client
// app (cache_by_agent), under every cache key. The app is decoded like a cache
// key and named by its key ("claude-code") or its name ("Claude Code").
func (h *CacheHandler) clearCacheByAgent(ctx *fasthttp.RequestCtx) {
	plugin := h.resolve()
	if plugin == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "semantic_cache plugin is not loaded")
		return
	}
	rawAgent, ok := ctx.UserValue("agent").(string)
	if !ok {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid agent")
		return
	}
	agent, err := url.PathUnescape(rawAgent)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid agent encoding")
		return
	}
	// "Other", the name an unknown app is detected as, names no scope, like a blank agent.
	agent = schemas.AppKeyFromName(agent)
	if agent == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid agent")
		return
	}
	if err := plugin.ClearCacheForAgent(agent); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to clear cache")
		return
	}
	lib.RecordAuditChange(ctx, "cache.cleared", "cache", agent, agent, nil, map[string]any{"agent": agent})

	SendJSON(ctx, map[string]any{
		"message": "Cache cleared successfully",
	})
}
