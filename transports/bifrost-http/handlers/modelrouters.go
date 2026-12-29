// This file contains the model router endpoints. A model router takes the
// requests its routing matches; classifies each into
// a complexity tier; and sends it to the model it names for that tier. A
// router's classifier, targets and routing are saved on separate endpoints,
// so saving one never changes the others.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggest"
	"github.com/maximhq/bifrost/plugins/routing/rules"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// ModelRouterTargetsRequest is the body that replaces a router's targets, each
// with its own fallback chain.
type ModelRouterTargetsRequest struct {
	Targets []configstoreTables.TableModelRouterTarget `json:"targets"`
}

// ModelRouterDefaultsResponse is what a new router starts from: the built-in
// config, and the guidance the decision model and llm classifier send while
// nothing is edited.
type ModelRouterDefaultsResponse struct {
	Config           configstore.ComplexityAnalyzerConfig           `json:"config"`
	DecisionDefaults configstore.ComplexityDecisionGuidanceDefaults `json:"decision_defaults"`
	LLMDefaultPrompt string                                         `json:"llm_default_prompt"`
}

// registerModelRouterRoutes registers the model router routes. They never
// shipped under /api/governance, so they have no legacy alias.
func (h *RoutingHandler) registerModelRouterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handle := func(method, path string, handler fasthttp.RequestHandler) {
		r.Handle(method, path, lib.ChainMiddlewares(h.visibleModelRouter(path, handler), middlewares...))
	}
	handle(fasthttp.MethodGet, "/api/routing/model-routers", h.listModelRouters)
	handle(fasthttp.MethodPost, "/api/routing/model-routers", h.createModelRouter)
	handle(fasthttp.MethodGet, "/api/routing/model-routers/defaults", h.getModelRouterDefaults)
	handle(fasthttp.MethodGet, "/api/routing/model-routers/{router_id}", h.getModelRouter)
	handle(fasthttp.MethodPut, "/api/routing/model-routers/{router_id}", h.updateModelRouter)
	handle(fasthttp.MethodDelete, "/api/routing/model-routers/{router_id}", h.deleteModelRouter)
	handle(fasthttp.MethodPost, "/api/routing/model-routers/{router_id}/reset", h.resetModelRouter)
	handle(fasthttp.MethodPut, "/api/routing/model-routers/{router_id}/targets", h.setModelRouterTargets)
	handle(fasthttp.MethodPut, "/api/routing/model-routers/{router_id}/routing", h.setModelRouterRouting)
	handle(fasthttp.MethodGet, "/api/routing/model-routers/{router_id}/status", h.getModelRouterStatus)
	handle(fasthttp.MethodPost, "/api/routing/model-routers/{router_id}/status/retry", h.retryModelRouterWarmup)
	handle(fasthttp.MethodPost, "/api/routing/model-routers/{router_id}/classify", h.classifyWithModelRouter)

}

// visibleModelRouter wraps the handler of a route that names a router
// ({router_id}) so it answers 404 when the config store does not return that
// router to the caller. In OSS the store returns every saved router. Behind
// the enterprise data access control it does not return one whose routing is
// outside the caller's scope, and several routes would otherwise act on such a
// router anyway: status, warmup retry, classify and the suggestion routes act
// on the in-memory router, and delete, reset and add phrases write without
// reading it first. Any other failed read is answered 500 without running the
// handler, since it cannot say whether the caller
// may see the router. A router found but stored in a form this version cannot
// read still reaches the handler, which reports it (an unreadable router can
// still be deleted). Routes that name no router are returned unchanged.
func (h *RoutingHandler) visibleModelRouter(path string, handler fasthttp.RequestHandler) fasthttp.RequestHandler {
	if !strings.Contains(path, "{router_id}") {
		return handler
	}
	return func(ctx *fasthttp.RequestCtx) {
		if h.configStore != nil {
			id := pathID(ctx, "router_id")
			if _, err := h.configStore.GetModelRouter(ctx, id); err != nil && !errors.Is(err, configstore.ErrConfigUnreadable) {
				sendModelRouterLoadError(ctx, id, err)
				return
			}
		}
		handler(ctx)
	}
}

// pathID reads a route parameter, decoded. The router matches the path as it
// was sent and hands the parameter back still percent-encoded, and a router's
// id may hold a space, a slash or any other character a client has to encode,
// so the id is decoded here before anything looks it up. A parameter that does
// not decode is used as it was sent.
func pathID(ctx *fasthttp.RequestCtx, name string) string {
	id, _ := ctx.UserValue(name).(string)
	if decoded, err := url.PathUnescape(id); err == nil {
		id = decoded
	}
	return strings.TrimSpace(id)
}

// savedModelRouter reads a router back after its write committed and memory followed, retrying a
// failed read within the request's deadline or the write budget, as a reload retries its re-read.
// A read that keeps failing is logged and answered through sendReadBackFailure: a router no longer
// found or one this version cannot read as reading the router answers it, any other failure with
// the saved-but-not-loaded 500 for saved.
func (h *RoutingHandler) savedModelRouter(ctx *fasthttp.RequestCtx, id, saved string) (*configstore.ModelRouter, bool) {
	router, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*configstore.ModelRouter, error) {
		return h.configStore.GetModelRouter(readCtx, id)
	})
	if err != nil {
		logger.Error("failed to read back model router %s after its write: %v", id, err)
		sendReadBackFailure(ctx, err, saved, func(err error) { sendModelRouterLoadError(ctx, id, err) })
		return nil, false
	}
	return router, true
}

// sendModelRouterLoadError maps a failed router read to its status.
func sendModelRouterLoadError(ctx *fasthttp.RequestCtx, id string, err error) {
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
	case errors.Is(err, configstore.ErrConfigUnreadable):
		SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("model router %q is stored in a form this version cannot read; save or reset it: %v", id, err))
	default:
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get model router: %v", err))
	}
}

// decodeModelRouter reads a router body strictly, so a misspelled setting is reported instead of dropped. Targets
// and routing are kept for the caller: create saves them with the router, and update ignores them,
// so saving a router's config never changes where its requests go.
func decodeModelRouter(ctx *fasthttp.RequestCtx) (*configstore.ModelRouter, bool) {
	var payload configstore.ModelRouter
	if !decodeStrictJSON(ctx, &payload) {
		return nil, false
	}
	return &payload, true
}

// routingSaysEnabled reports whether a router body's routing names enabled.
// A conditional router is on unless its routing says otherwise, as a routing
// rule was, and a decoded routing cannot tell false from left out.
func routingSaysEnabled(body []byte) bool {
	var sent struct {
		Routing struct {
			Enabled *bool `json:"enabled"`
		} `json:"routing"`
	}
	_ = json.Unmarshal(body, &sent)
	return sent.Routing.Enabled != nil
}

// validateModelRouterTargetsBody checks what the API takes of a router's
// targets, whatever the router's mode: a key is named by its id, and every
// fallback names a known provider.
func validateModelRouterTargetsBody(targets []configstoreTables.TableModelRouterTarget) error {
	for i, t := range targets {
		if t.ProviderKeyName != nil && strings.TrimSpace(*t.ProviderKeyName) != "" {
			return fmt.Errorf("targets[%d]: provider_key_name is a config.json-only field; send key_id over the API", i)
		}
		if err := validateRoutingFallbacks(t.ParsedFallbacks); err != nil {
			return fmt.Errorf("targets[%d]: %s", i, err.Error())
		}
	}
	return nil
}

// decodeStrictJSON decodes the body into payload, refusing unknown fields and
// trailing values so a misspelled setting is an error rather than dropped. It
// answers 400 and returns false on failure.
func decodeStrictJSON(ctx *fasthttp.RequestCtx, payload any) bool {
	decoder := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid request payload: %v", err))
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request format: multiple JSON values")
		return false
	}
	return true
}

// prepareModelRouter validates a router body for saving: its identity and its
// config, which it normalizes. A conditional router classifies nothing, so it
// has no config to check: any the body sends is dropped, as the store drops it.
// The runtime dependencies the config needs are checked by
// checkModelRouterClassifiers once the router's name is known to be free.
func (h *RoutingHandler) prepareModelRouter(ctx *fasthttp.RequestCtx, router *configstore.ModelRouter) bool {
	if err := configstore.ValidateModelRouterIdentity(router); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return false
	}
	if router.Mode == configstoreTables.ModelRouterModeConditional {
		router.ComplexityAnalyzerConfig = configstore.ComplexityAnalyzerConfig{}
		return true
	}
	normalized, err := complexity.ValidateAndNormalize(&router.ComplexityAnalyzerConfig)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return false
	}
	router.ComplexityAnalyzerConfig = *normalized
	return true
}

// checkModelRouterClassifiers checks the runtime dependencies a prepared
// router's config needs (the executors its classifiers call), answering 400
// when one is missing and 500 when the routing plugin is not loaded. A
// conditional router classifies nothing, so it is not checked.
func (h *RoutingHandler) checkModelRouterClassifiers(ctx *fasthttp.RequestCtx, router *configstore.ModelRouter) bool {
	if router.Mode == configstoreTables.ModelRouterModeConditional {
		return true
	}
	if err := h.manager.ValidateComplexityAnalyzerConfig(ctx, &router.ComplexityAnalyzerConfig); err != nil {
		if errors.Is(err, ErrRoutingPluginUnavailable) {
			SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
			return false
		}
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// modelRouterScopeOf is the scope a router's routing names, with its entity: "global" for a
// router with no routing or the global scope, whatever scope id it was stored with.
func modelRouterScopeOf(routing *configstore.ModelRouterRouting) string {
	if routing == nil || routing.Scope == "" || routing.Scope == "global" {
		return "global"
	}
	if routing.ScopeID == nil {
		return routing.Scope + ":"
	}
	return routing.Scope + ":" + *routing.ScopeID
}

// modelRouterNameFree answers 409 and returns false when another router in the
// scope already has the name. Names are compared only here, when a person
// creates or renames a router or moves it to another scope: the store keeps no
// constraint on them, so routers a config file or a migration brings in keep
// the names they have.
func (h *RoutingHandler) modelRouterNameFree(ctx *fasthttp.RequestCtx, routerID, name string, routing *configstore.ModelRouterRouting) bool {
	scope, scopeID := "global", (*string)(nil)
	if routing != nil {
		scope, scopeID = routing.Scope, routing.ScopeID
	}
	taken, err := h.configStore.ModelRouterNameTaken(ctx, routerID, name, scope, scopeID)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to check the model router's name: %v", err))
		return false
	}
	if taken {
		SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("a model router named %q already exists in this scope", name))
		return false
	}
	return true
}

// reloadModelRouter serves a saved router, answering a failed reload with SendReloadFailure; saved
// names the change ("Model router created").
func (h *RoutingHandler) reloadModelRouter(ctx *fasthttp.RequestCtx, id, saved string) bool {
	if err := h.manager.ReloadModelRouter(ctx, id); err != nil {
		logger.Error("failed to reload model router %s: %v", id, err)
		SendReloadFailure(ctx, saved)
		return false
	}
	return true
}

// listModelRouters lists the routers the caller may see, oldest first. With limit, offset, search
// or enabled it returns one page: up to limit routers (25 unless 1 to 100) from offset, matching
// search on the name, description or id and, with enabled, only the routers on (true) or off
// (false), with total_count. Without them it returns every router. include_keywords=false leaves each router's classifier keywords out,
// for a list that does not show them; GET /api/routing/model-routers/{id} returns them.
func (h *RoutingHandler) listModelRouters(ctx *fasthttp.RequestCtx) {
	includeKeywords := true
	if raw := string(ctx.QueryArgs().Peek("include_keywords")); raw != "" {
		include, err := strconv.ParseBool(raw)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid include_keywords parameter: must be true or false")
			return
		}
		includeKeywords = include
	}
	listed := func(routers []configstore.ModelRouter) []configstore.ModelRouter {
		if routers == nil {
			return []configstore.ModelRouter{}
		}
		if !includeKeywords {
			for i := range routers {
				routers[i].Keywords = configstore.ComplexityEditableKeywordConfig{}
			}
		}
		return routers
	}

	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))
	enabledStr := string(ctx.QueryArgs().Peek("enabled"))
	if limitStr != "" || offsetStr != "" || search != "" || enabledStr != "" {
		params := configstore.ModelRoutersQueryParams{Search: search}
		if enabledStr != "" {
			enabled, err := strconv.ParseBool(enabledStr)
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid enabled parameter: must be true or false")
				return
			}
			params.Enabled = &enabled
		}
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid limit parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid limit parameter: must be non-negative")
				return
			}
			params.Limit = n
		}
		if offsetStr != "" {
			n, err := strconv.Atoi(offsetStr)
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid offset parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, fasthttp.StatusBadRequest, "Invalid offset parameter: must be non-negative")
				return
			}
			params.Offset = n
		}
		params.Limit, params.Offset = ClampPaginationParams(params.Limit, params.Offset)
		routers, totalCount, err := h.configStore.GetModelRoutersPaginated(ctx, params)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to list model routers: %v", err))
			return
		}
		SendJSON(ctx, map[string]any{
			"routers":     listed(routers),
			"count":       len(routers),
			"total_count": totalCount,
			"limit":       params.Limit,
			"offset":      params.Offset,
		})
		return
	}

	routers, err := h.configStore.GetModelRouters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to list model routers: %v", err))
		return
	}
	SendJSON(ctx, map[string]any{"routers": listed(routers), "count": len(routers)})
}

// getModelRouterDefaults returns what a new router starts from, so the
// dashboard can show the built-in phrases and guidance before saving anything.
func (h *RoutingHandler) getModelRouterDefaults(ctx *fasthttp.RequestCtx) {
	SendJSON(ctx, ModelRouterDefaultsResponse{
		Config:           complexity.DefaultAnalyzerConfig(),
		DecisionDefaults: configstore.DefaultComplexityDecisionGuidance(),
		LLMDefaultPrompt: complexity.DefaultLLMClassifierGuidance(),
	})
}

// getModelRouter returns one router.
func (h *RoutingHandler) getModelRouter(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	router, err := h.configStore.GetModelRouter(ctx, id)
	if err != nil {
		sendModelRouterLoadError(ctx, id, err)
		return
	}
	SendJSON(ctx, router)
}

// createModelRouter stores and serves a new router, with the targets its body
// carries, each with its own fallbacks, as creating a routing rule took them.
// An omitted id is generated, and an omitted mode makes a
// classifier router. A body without routing creates the router global and
// after every other global router, and routing without a priority puts it
// after every router in its scope. A conditional router is on unless its
// routing says enabled is false; a classifier router is
// off unless its routing turns it on. A name another router in the same scope
// has is refused.
func (h *RoutingHandler) createModelRouter(ctx *fasthttp.RequestCtx) {
	router, ok := decodeModelRouter(ctx)
	if !ok {
		return
	}
	if strings.TrimSpace(router.ID) == "" {
		router.ID = uuid.NewString()
	}
	if router.Routing != nil {
		router.Routing.PriorityUnset = !routingSendsPriority(ctx.PostBody())
		if router.Mode == configstoreTables.ModelRouterModeConditional && !routingSaysEnabled(ctx.PostBody()) {
			router.Routing.Enabled = true
		}
	}
	saved, ok := h.saveNewModelRouter(ctx, router, "Model router created")
	if !ok {
		return
	}
	SendJSON(ctx, saved)
}

// saveNewModelRouter checks, stores and serves a new router with its targets and routing, and
// returns it as read back; saved names the change in a saved-but-not-loaded answer ("Model router
// created"). It answers every failure itself and then returns false. The router create and the
// deprecated routing rule create both store through it, so a router made either way passes the
// same checks.
func (h *RoutingHandler) saveNewModelRouter(ctx *fasthttp.RequestCtx, router *configstore.ModelRouter, saved string) (*configstore.ModelRouter, bool) {
	if !h.prepareModelRouter(ctx, router) {
		return nil, false
	}
	if router.Routing != nil && !h.prepareModelRouterRouting(ctx, router.Routing, true) {
		return nil, false
	}
	// The name is checked before the classifiers, so a taken name answers 409 whatever their check
	// would say.
	if !h.modelRouterNameFree(ctx, router.ID, router.Name, router.Routing) {
		return nil, false
	}
	if !h.checkModelRouterClassifiers(ctx, router) {
		return nil, false
	}
	targets := router.Targets
	err := validateModelRouterTargetsBody(targets)
	if err == nil {
		err = configstore.ValidateModelRouterTargets(router.Mode, targets)
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return nil, false
	}
	// The router and its targets are saved together or not at all.
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := h.configStore.CreateModelRouter(ctx, router, tx); err != nil {
			return err
		}
		if targets == nil {
			return nil
		}
		return h.configStore.SetModelRouterTargets(ctx, router.ID, targets, tx)
	}); err != nil {
		switch {
		case errors.Is(err, configstore.ErrInvalidModelRouterTargets):
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		case errors.Is(err, configstore.ErrModelRouterPriorityTaken):
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; use a different priority", err))
		case errors.Is(err, configstore.ErrAlreadyExists):
			SendError(ctx, fasthttp.StatusConflict, err.Error())
		case errors.Is(err, configstore.ErrNotFound):
			// A store may refuse a reference it cannot resolve for the caller
			// with ErrNotFound, and that is a bad request, not a server failure.
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		default:
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to create model router: %v", err))
		}
		return nil, false
	}
	rec := lib.RecordAuditChange(ctx, "model_router.created", "model_router", router.ID, router.Name, nil, router)
	if !h.reloadModelRouter(ctx, router.ID, saved) {
		return nil, false
	}
	stored, ok := h.savedModelRouter(ctx, router.ID, saved)
	if !ok {
		return nil, false
	}
	rec.SetAfter(stored)
	return stored, true
}

// updateModelRouter changes a router's name, description and config. Only
// what the body sends changes, as in a routing update: an omitted name or
// description keeps the stored one, and a body without any classifier
// setting keeps the stored config, so a rename never writes back a config it
// read earlier. A body with classifier settings replaces the whole config,
// whose sections are validated together. Targets and routing are saved on
// their own endpoints and are left as they are, whatever the body holds, and
// so is the mode the router was created with. A new name another
// router in the same scope has is refused.
func (h *RoutingHandler) updateModelRouter(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	router, ok := decodeModelRouter(ctx)
	if !ok {
		return
	}
	sent, sentConfig := sentModelRouterFields(ctx.PostBody())
	before, err := h.configStore.GetModelRouter(ctx, id)
	// A stored config this version cannot read can still be replaced by one
	// the body sends; anything else needs the stored router.
	if err != nil && !(errors.Is(err, configstore.ErrConfigUnreadable) && sentConfig) {
		sendModelRouterLoadError(ctx, id, err)
		return
	}
	if before != nil {
		if !sent["name"] {
			router.Name = before.Name
		}
		if !sent["description"] {
			router.Description = before.Description
		}
		if !sentConfig {
			router.ComplexityAnalyzerConfig = before.ComplexityAnalyzerConfig
		}
		router.Mode = before.Mode
	}
	router.ID = id
	router.Targets, router.Routing = nil, nil
	if sentConfig {
		if !h.prepareModelRouter(ctx, router) {
			return
		}
	} else if err := configstore.ValidateModelRouterIdentity(router); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if before != nil && router.Name != before.Name && !h.modelRouterNameFree(ctx, id, router.Name, before.Routing) {
		return
	}
	if sentConfig && !h.checkModelRouterClassifiers(ctx, router) {
		return
	}
	if err := h.configStore.UpdateModelRouter(ctx, router); err != nil {
		switch {
		case errors.Is(err, configstore.ErrNotFound):
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
		case errors.Is(err, configstore.ErrAlreadyExists):
			SendError(ctx, fasthttp.StatusConflict, err.Error())
		default:
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update model router: %v", err))
		}
		return
	}
	// The update keeps the stored targets and routing, so the fallback snapshot carries them too.
	written := *router
	if before != nil {
		written.Targets = before.Targets
		written.Routing = before.Routing
	}
	rec := lib.RecordAuditChange(ctx, "model_router.updated", "model_router", id, router.Name, before, &written)
	if !h.reloadModelRouter(ctx, id, "Model router updated") {
		return
	}
	saved, ok := h.savedModelRouter(ctx, id, "Model router updated")
	if !ok {
		return
	}
	rec.SetAfter(saved)
	SendJSON(ctx, saved)
}

// routingSendsPriority reports whether a router body's routing names a priority. The body has
// already been decoded strictly, so its field names are read the way the decoder reads them.
func routingSendsPriority(body []byte) bool {
	var sent struct {
		Routing *struct {
			Priority *int `json:"priority"`
		} `json:"routing"`
	}
	return json.Unmarshal(body, &sent) == nil && sent.Routing != nil && sent.Routing.Priority != nil
}

// sentModelRouterFields reports which top-level fields a router body sends,
// by their JSON names, and whether it sends any classifier setting: every
// field besides the id, name, description, mode, targets, routing and the
// read-only migrated_from_routing_rules flag and times. The body has already been
// decoded strictly, so every field is a known one. The decoder matches a
// field name in any letter case, so this does too.
func sentModelRouterFields(body []byte) (sent map[string]bool, sentConfig bool) {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	sent = make(map[string]bool, len(fields))
	for name := range fields {
		known := false
		for _, field := range []string{"id", "name", "description", "mode", "targets", "routing", "migrated_from_routing_rules", "created_at", "updated_at"} {
			if strings.EqualFold(name, field) {
				name, known = field, true
				break
			}
		}
		sent[name] = true
		if !known {
			sentConfig = true
		}
	}
	return sent, sentConfig
}

// deleteModelRouter removes a router with its targets and routing. Routing
// rules never name a router, so nothing refuses the delete.
func (h *RoutingHandler) deleteModelRouter(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	before, _ := h.configStore.GetModelRouter(ctx, id)
	if err := h.configStore.DeleteModelRouter(ctx, id); err != nil {
		switch {
		case errors.Is(err, configstore.ErrNotFound):
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
		default:
			logger.Error("failed to delete model router %s: %v", id, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "failed to delete model router")
		}
		return
	}
	name := id
	if before != nil {
		name = before.Name
	}
	lib.RecordAuditChange(ctx, "model_router.deleted", "model_router", id, name, before, nil)
	if err := h.manager.RemoveModelRouter(ctx, id); err != nil {
		logger.Error("failed to remove model router %s from memory after its delete: %v", id, err)
		SendReloadFailure(ctx, "Model router deleted")
		return
	}
	SendJSON(ctx, map[string]any{"message": "Model router deleted successfully"})
}

// resetModelRouter restores a router's phrases to the built-in defaults and
// keeps its other settings. A conditional router has no phrases, so the
// request is refused.
func (h *RoutingHandler) resetModelRouter(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	before, _ := h.configStore.GetModelRouter(ctx, id)
	if before != nil && before.Mode == configstoreTables.ModelRouterModeConditional {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("model router %q is a conditional router and has no classifier to reset", id))
		return
	}
	defaults := complexity.DefaultAnalyzerConfig()
	restored, err := h.configStore.ResetModelRouter(ctx, id, &defaults)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to reset model router: %v", err))
		return
	}
	// The reset keeps the stored targets, so the fallback snapshot carries them; the store returned the routing.
	written := *restored
	if before != nil {
		written.Targets = before.Targets
	}
	rec := lib.RecordAuditChange(ctx, "model_router.reset", "model_router", restored.ID, restored.Name, before, &written)
	if !h.reloadModelRouter(ctx, id, "Model router reset") {
		return
	}
	// Read back with its targets and routing, which the reset keeps.
	saved, ok := h.savedModelRouter(ctx, id, "Model router reset")
	if !ok {
		return
	}
	rec.SetAfter(saved)
	SendJSON(ctx, saved)
}

// getModelRouterStatus reports one router's classifier readiness, in the
// shape of the complexity analyzer status. Only this per-router status serves
// the suggestion tier step's generated prompt and criteria: what the step sends
// when nothing is edited, rendered from the router's config with its own
// phrases as examples. The settings editors show them, and an edit replaces
// them.
func (h *RoutingHandler) getModelRouterStatus(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	semantic, llm, err := h.manager.GetModelRouterStatus(ctx, id)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			h.sendModelRouterNotServed(ctx, id)
			return
		}
		SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to get model router status: %v", err))
		return
	}
	// The tier step's generated text comes from the saved router, so the
	// editor shows exactly what an unedited run of it sends. A router that
	// cannot be read gets none, rather than text rendered from the built-in
	// defaults as if it were its own.
	var tierPrompt string
	var tierCriteria map[string]configstore.ComplexityDecisionTierDefaults
	if router, loadErr := h.configStore.GetModelRouter(ctx, id); loadErr == nil {
		normalized := router.ComplexityAnalyzerConfig.Normalized()
		tierPrompt, tierCriteria = routing.SuggestionTierDefaults(&normalized)
	} else {
		logger.Warn("model router %s status: could not read the router for its suggestion tier defaults: %v", id, loadErr)
	}
	SendJSON(ctx, complexityStatusResponse{
		SemanticStatusInfo:                semantic,
		LLM:                               &llm,
		DecisionDefaults:                  configstore.DefaultComplexityDecisionGuidance(),
		SuggestionDefaultInstructions:     suggest.DefaultInstructions(),
		SuggestionDefaultTierInstructions: suggest.DefaultTierInstructions(),
		SuggestionDefaultTierPrompt:       tierPrompt,
		SuggestionDefaultTierCriteria:     tierCriteria,
		LLMDefaultPrompt:                  complexity.DefaultLLMClassifierGuidance(),
	})
}

// sendModelRouterNotServed answers for a router the routing plugin has no
// classifier for. A saved router can be left out at startup, as session
// routing without a session store is, so the store decides: a saved router is
// reported as not loaded (503), and only one that is not saved as not found
// (404). A conditional router never has a classifier, so a route that asks
// for one is a bad request (400).
func (h *RoutingHandler) sendModelRouterNotServed(ctx *fasthttp.RequestCtx, id string) {
	router, err := h.configStore.GetModelRouter(ctx, id)
	if errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
		return
	}
	if router != nil && router.Mode == configstoreTables.ModelRouterModeConditional {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("model router %q is a conditional router and has no classifier", id))
		return
	}
	SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("model router %q is saved but not loaded; the gateway log says why (session routing needs a KV store)", id))
}

// retryModelRouterWarmup restarts one router's failed semantic warmup.
func (h *RoutingHandler) retryModelRouterWarmup(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	status, retried, err := h.manager.RetryModelRouterWarmup(ctx, id)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			h.sendModelRouterNotServed(ctx, id)
			return
		}
		SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to retry model router warmup: %v", err))
		return
	}
	if !retried {
		SendError(ctx, fasthttp.StatusConflict, "semantic complexity warmup can only be retried after a failure")
		return
	}
	lib.RecordAuditChange(ctx, "model_router.warmup_retried", "model_router", id, id, nil, map[string]any{"retried": true})
	SendJSONWithStatus(ctx, complexityStatusResponse{SemanticStatusInfo: status}, fasthttp.StatusAccepted)
}

// setModelRouterTargets replaces the model each tier of a router gets, or a
// conditional router's targets, each with its own fallbacks.
func (h *RoutingHandler) setModelRouterTargets(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	// Decoded strictly, as the router's other writes are, and targets must be
	// there: a body that does not say what the targets are would otherwise
	// read as none and clear them. An explicit [] still clears them.
	var req ModelRouterTargetsRequest
	if !decodeStrictJSON(ctx, &req) {
		return
	}
	if req.Targets == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "targets is required; send [] to clear them")
		return
	}
	targets := req.Targets
	if err := validateModelRouterTargetsBody(targets); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// Targets this version cannot read make the router unreadable; replacing
	// them repairs it, as saving or resetting its config does, so that read
	// error does not stop the save.
	before, err := h.configStore.GetModelRouter(ctx, id)
	if err != nil && !errors.Is(err, configstore.ErrConfigUnreadable) {
		sendModelRouterLoadError(ctx, id, err)
		return
	}
	// The targets are checked against the router's mode. An unreadable router
	// gives none here, so the store's own check, against the stored mode, is
	// the one that refuses them.
	var beforeTargets any
	if before != nil {
		if err := configstore.ValidateModelRouterTargets(before.Mode, targets); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		beforeTargets = before.Targets
	}
	if err := h.configStore.SetModelRouterTargets(ctx, id, targets); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("model router %q not found", id))
			return
		}
		if errors.Is(err, configstore.ErrInvalidModelRouterTargets) {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save model router targets: %v", err))
		return
	}
	targetsName := id
	if before != nil {
		targetsName = before.Name
	}
	rec := lib.RecordAuditChange(ctx, "model_router.targets_updated", "model_router", id, targetsName, beforeTargets, targets)
	if err := h.manager.ReloadModelRouterTargets(ctx, id); err != nil {
		logger.Error("failed to reload model router %s targets: %v", id, err)
		SendReloadFailure(ctx, "Model router targets updated")
		return
	}
	saved, ok := h.savedModelRouter(ctx, id, "Model router targets updated")
	if !ok {
		return
	}
	rec.SetAfter(saved.Targets)
	SendJSON(ctx, saved)
}

// prepareModelRouterRouting validates a router's routing for saving: its
// structure, its condition and, when checkScopeEntity is set, that its scope's
// entity exists. An update that leaves the scope as stored does not look the
// entity up again: a router scoped to a
// team, customer or virtual key that was deleted since can still be turned
// off, reordered or given another condition.
func (h *RoutingHandler) prepareModelRouterRouting(ctx *fasthttp.RequestCtx, routing *configstore.ModelRouterRouting, checkScopeEntity bool) bool {
	if err := configstore.ValidateModelRouterRouting(routing); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return false
	}
	if err := rules.ValidateModelRouterCEL(routing.CelExpression); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid CEL expression: %s", err.Error()))
		return false
	}
	if checkScopeEntity && routing.ScopeID != nil {
		if err := h.validateRoutingScopeID(ctx, routing.Scope, *routing.ScopeID); err != nil {
			sendRoutingScopeIDValidationError(ctx, err)
			return false
		}
	}
	return true
}

// modelRouterRoutingUpdate is a routing update body. Each field it sets
// replaces the stored value; an omitted field keeps it.
type modelRouterRoutingUpdate struct {
	Enabled       *bool          `json:"enabled"`
	Scope         *string        `json:"scope"`
	ScopeID       *string        `json:"scope_id"`
	CelExpression *string        `json:"cel_expression"`
	Query         map[string]any `json:"query"`
	Priority      *int           `json:"priority"`
	Chain         *bool          `json:"chain"`
	EmptyTarget   *string        `json:"empty_target"`
}

// setModelRouterRouting changes which requests a router takes, and what the
// walk does once it has: whether it is on, its scope, its condition, its
// priority within the scope, whether it is chained, and what a classifier
// router does with a request it has no target for (empty_target). Only the fields the body
// sends change, so a switch that sends {"enabled": ...} never writes back a
// scope, condition or priority it read earlier. The builder state describes
// the condition, so a condition sent without one clears the stored state.
func (h *RoutingHandler) setModelRouterRouting(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "router_id")
	var update modelRouterRoutingUpdate
	if !decodeStrictJSON(ctx, &update) {
		return
	}
	before, err := h.configStore.GetModelRouter(ctx, id)
	if err != nil {
		sendModelRouterLoadError(ctx, id, err)
		return
	}
	var routing configstore.ModelRouterRouting
	if before.Routing != nil {
		routing = *before.Routing
	}
	if update.Enabled != nil {
		routing.Enabled = *update.Enabled
	}
	if update.Scope != nil {
		routing.Scope = *update.Scope
	}
	if update.ScopeID != nil {
		routing.ScopeID = update.ScopeID
	}
	if update.CelExpression != nil {
		routing.CelExpression = *update.CelExpression
		routing.Query = update.Query
	} else if update.Query != nil {
		routing.Query = update.Query
	}
	if update.Priority != nil {
		routing.Priority = *update.Priority
	}
	if update.Chain != nil {
		routing.Chain = *update.Chain
	}
	if update.EmptyTarget != nil {
		routing.EmptyTarget = *update.EmptyTarget
	}
	// The scope's entity is looked up only when this update names the scope.
	if !h.prepareModelRouterRouting(ctx, &routing, update.Scope != nil || update.ScopeID != nil) {
		return
	}
	// A router moved to another scope may not take a name a router there has, as a router
	// created or renamed there may not. One that stays in its scope keeps its name as it is.
	if modelRouterScopeOf(before.Routing) != modelRouterScopeOf(&routing) && !h.modelRouterNameFree(ctx, id, before.Name, &routing) {
		return
	}
	if err := h.configStore.SetModelRouterRouting(ctx, id, routing); err != nil {
		switch {
		case errors.Is(err, configstore.ErrModelRouterPriorityTaken):
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; use a different priority", err))
		case errors.Is(err, configstore.ErrNotFound):
			// A store may refuse a reference it cannot resolve for the caller
			// with ErrNotFound, and that is a bad request. The router was read
			// above, so it is missing only if it no longer reads; a read that
			// fails is answered as the first read's failure is.
			if _, readErr := h.configStore.GetModelRouter(ctx, id); readErr != nil {
				sendModelRouterLoadError(ctx, id, readErr)
			} else {
				SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			}
		default:
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save model router routing: %v", err))
		}
		return
	}
	rec := lib.RecordAuditChange(ctx, "model_router.routing_updated", "model_router", id, before.Name, before.Routing, routing)
	if err := h.manager.ReloadModelRouterRouting(ctx, id); err != nil {
		logger.Error("failed to reload model router %s routing: %v", id, err)
		SendReloadFailure(ctx, "Model router routing updated")
		return
	}
	saved, ok := h.savedModelRouter(ctx, id, "Model router routing updated")
	if !ok {
		return
	}
	rec.SetAfter(saved.Routing)
	SendJSON(ctx, saved)
}
