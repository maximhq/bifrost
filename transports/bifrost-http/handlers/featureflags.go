package handlers

import (
	"errors"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// FeatureFlagsHandler serves the toggle UI/API. It mediates between the
// HTTP layer, the in-memory featureflags.Store, and the configstore where
// overrides are persisted. The store is the source of truth for the
// effective value; the configstore exists only so toggles survive restarts.
type FeatureFlagsHandler struct {
	store       *featureflags.Store
	configStore configstore.ConfigStore
}

// NewFeatureFlagsHandler wires the handler to its dependencies. store is required; the handler
// intentionally does not lazily resolve it because feature flag state is needed during request
// dispatch and a missing store would cause silent off-by-default behavior. configStore is nil when
// the config store is disabled; the routes then answer 503 from RequireConfigStoreMiddleware.
func NewFeatureFlagsHandler(store *featureflags.Store, configStore configstore.ConfigStore) (*FeatureFlagsHandler, error) {
	if store == nil {
		return nil, MissingDependency("feature flags", "store")
	}
	return &FeatureFlagsHandler{store: store, configStore: configStore}, nil
}

// RegisterRoutes mounts the feature flag endpoints. Only GET and PUT are
// exposed: flags are code-declared via featureflags.Register, so there is
// nothing to "create" or "delete" via the API. Stale DB rows for
// unregistered flags surface in the list with registered=false so
// operators can see them, but they cannot be toggled or removed.
func (h *FeatureFlagsHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/feature-flags", lib.ChainMiddlewares(h.listFlags, middlewares...))
	r.PUT("/api/feature-flags/{id}", lib.ChainMiddlewares(h.updateFlag, middlewares...))
}

// featureFlagsListResponse keeps the wire format flexible: wrapping the
// array in an object lets us add pagination / counts later without breaking
// existing UI clients.
type featureFlagsListResponse struct {
	Flags []featureflags.FlagStatus `json:"flags"`
}

func (h *FeatureFlagsHandler) listFlags(ctx *fasthttp.RequestCtx) {
	SendJSON(ctx, featureFlagsListResponse{Flags: h.store.List()})
}

type updateFlagRequest struct {
	// Pointer so that a missing field decodes as nil rather than false;
	// otherwise a PUT with an empty body silently disables the flag.
	Enabled *bool `json:"enabled"`
}

// updateFlag handles PUT /api/feature-flags/{id}: it toggles a flag in the database first, then in
// memory, which announces the toggle to peers through the store's sync delegate.
func (h *FeatureFlagsHandler) updateFlag(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || id == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid flag id")
		return
	}

	var req updateFlagRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	if req.Enabled == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing required field: enabled")
		return
	}
	enabled := *req.Enabled

	// The toggle is checked, written to the database, and only then put in memory and announced
	// to peers: a refused or failed write leaves memory as it was and tells no peer anything.
	switch err := h.store.Validate(id); {
	case errors.Is(err, featureflags.ErrFlagLocked):
		SendError(ctx, fasthttp.StatusConflict, "Feature flag is locked by config.json / Helm")
		return
	case errors.Is(err, featureflags.ErrFlagEnterpriseOnly):
		SendError(ctx, fasthttp.StatusForbidden, "Feature flag is enterprise-only")
		return
	case errors.Is(err, featureflags.ErrFlagUnregistered):
		SendError(ctx, fasthttp.StatusNotFound, "Feature flag is not registered")
		return
	case err != nil:
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to update feature flag: "+err.Error())
		return
	}
	priorEnabled := h.store.IsEnabled(id)
	writtenAt := time.Now().UnixNano()
	if h.configStore != nil {
		if err := h.configStore.UpsertFeatureFlag(ctx, id, enabled, writtenAt); err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to persist feature flag: "+err.Error())
			return
		}
	}
	targetName := id
	if def, ok := featureflags.LookupDef(id); ok && def.DisplayName != "" {
		targetName = def.DisplayName
	}
	lib.RecordAuditChange(ctx, "feature_flag.updated", "feature_flag", id, targetName, map[string]any{"enabled": priorEnabled}, map[string]any{"enabled": enabled})
	// Validate passed, and registrations and config.json pins change only at boot, so Set refuses
	// nothing here; should it, the toggle is saved and memory did not take it.
	status, err := h.store.Set(ctx, id, enabled, writtenAt)
	if err != nil {
		logger.Error("feature flag %s was saved but not applied in memory: %v", id, err)
		SendReloadFailure(ctx, "Feature flag updated")
		return
	}
	SendJSON(ctx, status)
}
