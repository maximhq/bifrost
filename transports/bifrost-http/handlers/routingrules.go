// This file serves the routing rule API that v2.9 clients call. Routing rules became conditional
// model routers in v3.0.0, so each route reads and writes the conditional router with the rule's
// id and answers in the shape v2.9 answered. A rule created here is the router the upgrade makes
// from the same rule. The routes are deprecated and will be removed in v4: every answer carries a
// Deprecation header and a Link to the router API that replaces them.

package handlers

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// routingRuleSuccessorPath is the API that replaces the routing rule routes.
const routingRuleSuccessorPath = "/api/routing/model-routers"

// routingRuleDeprecatedSince is when routing rules became model routers, 2026-12-14T00:00:00Z, as
// the Deprecation header's date (RFC 9745).
const routingRuleDeprecatedSince = "@1797206400"

// maxRoutingTTFTTimeoutMs caps a target's TTFT deadline; it mirrors ttft_timeout_ms's maximum in
// config.schema.json.
const maxRoutingTTFTTimeoutMs = 300000

// routingRuleDeprecationLogged logs the deprecation once per process, on the first call to a
// routing rule route.
var routingRuleDeprecationLogged sync.Once

// RoutingTarget is one weighted target of a routing rule. All fields except Weight are optional;
// nil keeps the incoming request's value. The weights of a rule's targets sum to 1.
type RoutingTarget struct {
	Provider      *string `json:"provider,omitempty"`        // nil = use incoming provider
	Model         *string `json:"model,omitempty"`           // nil = use incoming model
	KeyID         *string `json:"key_id,omitempty"`          // nil = no key pin
	Weight        float64 `json:"weight"`                    // must be > 0; all weights must sum to 1
	TTFTTimeoutMs *int    `json:"ttft_timeout_ms,omitempty"` // nil or 0 = no TTFT deadline
}

// CreateRoutingRuleRequest is the body that creates a routing rule.
type CreateRoutingRuleRequest struct {
	Name          string                              `json:"name"`
	Description   string                              `json:"description,omitempty"`
	Enabled       *bool                               `json:"enabled,omitempty"`    // nil = on
	ChainRule     *bool                               `json:"chain_rule,omitempty"` // nil = off
	CelExpression string                              `json:"cel_expression"`
	Targets       []RoutingTarget                     `json:"targets"` // at least one; weights sum to 1
	Fallbacks     []configstoreTables.RoutingFallback `json:"fallbacks,omitempty"`
	Scope         string                              `json:"scope,omitempty"` // "global" when empty
	ScopeID       *string                             `json:"scope_id,omitempty"`
	Query         map[string]any                      `json:"query,omitempty"`
	Priority      int                                 `json:"priority,omitempty"` // 0 when omitted
}

// UpdateRoutingRuleRequest is the body that updates a routing rule. Each field it sets replaces
// the stored value; an omitted field keeps it.
type UpdateRoutingRuleRequest struct {
	Name          *string                             `json:"name,omitempty"`
	Description   *string                             `json:"description,omitempty"`
	Enabled       *bool                               `json:"enabled,omitempty"`
	ChainRule     *bool                               `json:"chain_rule,omitempty"`
	CelExpression *string                             `json:"cel_expression,omitempty"`
	Targets       []RoutingTarget                     `json:"targets,omitempty"` // replaces every target; weights sum to 1
	Fallbacks     []configstoreTables.RoutingFallback `json:"fallbacks,omitempty"`
	Query         map[string]any                      `json:"query,omitempty"`
	Priority      *int                                `json:"priority,omitempty"`
	Scope         *string                             `json:"scope,omitempty"`
	ScopeID       *string                             `json:"scope_id,omitempty"`
}

// registerRoutingRuleRoutes registers the routing rule routes on /api/routing/rules and on
// /api/governance/routing-rules, the path they had before /api/routing. Both paths share one
// wrapped handler, so they cannot drift apart.
func (h *RoutingHandler) registerRoutingRuleRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	register := func(method, canonical, legacy string, handler fasthttp.RequestHandler) {
		wrapped := lib.ChainMiddlewares(deprecatedRoutingRuleRoute(handler), middlewares...)
		r.Handle(method, canonical, wrapped)
		r.Handle(method, legacy, wrapped)
	}
	register(fasthttp.MethodGet, "/api/routing/rules", "/api/governance/routing-rules", h.listRoutingRules)
	register(fasthttp.MethodPost, "/api/routing/rules", "/api/governance/routing-rules", h.createRoutingRule)
	register(fasthttp.MethodGet, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.getRoutingRule)
	register(fasthttp.MethodPut, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.updateRoutingRule)
	register(fasthttp.MethodDelete, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.deleteRoutingRule)
}

// deprecatedRoutingRuleRoute wraps a routing rule handler so its answer says the route is
// deprecated and names the router API, and logs the deprecation on the first call.
func deprecatedRoutingRuleRoute(handler fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		routingRuleDeprecationLogged.Do(func() {
			logger.Warn("the routing rule API (/api/routing/rules, /api/governance/routing-rules) is deprecated and will be removed in v4: routing rules are model routers, managed at %s", routingRuleSuccessorPath)
		})
		ctx.Response.Header.Set("Deprecation", routingRuleDeprecatedSince)
		ctx.Response.Header.Set("Link", "<"+lib.WithBasePath(routingRuleSuccessorPath)+`>; rel="successor-version"`)
		handler(ctx)
	}
}

// listRoutingRules lists the conditional routers that can be shown as rules, in the order the
// router list uses. With scope or scope_id it returns the enabled rules of that scope; with limit,
// offset or search it returns one page, matching search on the name or condition, ignoring case;
// otherwise every rule. A router that cannot be shown as a rule is left out.
func (h *RoutingHandler) listRoutingRules(ctx *fasthttp.RequestCtx) {
	routers, err := h.configStore.GetModelRouters(ctx)
	if err != nil {
		logger.Error("failed to retrieve routing rules: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to retrieve routing rules")
		return
	}
	shown := make([]*configstoreTables.TableRoutingRule, 0, len(routers))
	for i := range routers {
		if rule, err := configstore.RoutingRuleFromModelRouter(&routers[i]); err == nil {
			shown = append(shown, rule)
		}
	}

	scope := string(ctx.QueryArgs().Peek("scope"))
	scopeID := string(ctx.QueryArgs().Peek("scope_id"))
	if scope != "" || scopeID != "" {
		matched := make([]*configstoreTables.TableRoutingRule, 0, len(shown))
		for _, rule := range shown {
			if rule.Scope == scope && rule.EnabledValue() && (scope == "global" || (rule.ScopeID != nil && *rule.ScopeID == scopeID)) {
				matched = append(matched, rule)
			}
		}
		sendRoutingRuleList(ctx, matched, len(matched), len(matched), 0)
		return
	}

	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := strings.ToLower(string(ctx.QueryArgs().Peek("search")))
	if limitStr == "" && offsetStr == "" && search == "" {
		sendRoutingRuleList(ctx, shown, len(shown), len(shown), 0)
		return
	}
	limit, ok := routingRuleListParam(ctx, "limit", limitStr)
	if !ok {
		return
	}
	offset, ok := routingRuleListParam(ctx, "offset", offsetStr)
	if !ok {
		return
	}
	limit, offset = ClampPaginationParams(limit, offset)
	matched := shown
	if search != "" {
		matched = make([]*configstoreTables.TableRoutingRule, 0, len(shown))
		for _, rule := range shown {
			if strings.Contains(strings.ToLower(rule.Name), search) || strings.Contains(strings.ToLower(rule.CelExpression), search) {
				matched = append(matched, rule)
			}
		}
	}
	sendRoutingRuleList(ctx, PageOf(matched, offset, limit), len(matched), limit, offset)
}

// routingRuleListParam reads a limit or offset query parameter, answering 400 for one that is not
// a number or is negative. An empty one is 0.
func routingRuleListParam(ctx *fasthttp.RequestCtx, name, raw string) (int, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid %s parameter: must be a number", name))
		return 0, false
	}
	if n < 0 {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid %s parameter: must be non-negative", name))
		return 0, false
	}
	return n, true
}

// sendRoutingRuleList answers a page of rules with the total that matched.
func sendRoutingRuleList(ctx *fasthttp.RequestCtx, page []*configstoreTables.TableRoutingRule, total, limit, offset int) {
	SendJSON(ctx, map[string]any{
		"rules":       page,
		"count":       len(page),
		"total_count": total,
		"limit":       limit,
		"offset":      offset,
	})
}

// getRoutingRule returns the router with the rule's id, shown as a rule.
func (h *RoutingHandler) getRoutingRule(ctx *fasthttp.RequestCtx) {
	rule, _, ok := h.loadRoutingRule(ctx, pathID(ctx, "rule_id"))
	if !ok {
		return
	}
	SendJSON(ctx, map[string]any{"rule": rule})
}

// loadRoutingRule reads the router with the rule's id and shows it as a rule. It answers 404 when
// there is none, and 409 when the router cannot be shown as a rule or this version cannot read it,
// naming the router route that manages it.
func (h *RoutingHandler) loadRoutingRule(ctx *fasthttp.RequestCtx, id string) (*configstoreTables.TableRoutingRule, *configstore.ModelRouter, bool) {
	stored, err := h.configStore.GetModelRouter(ctx, id)
	if err != nil {
		switch {
		case errors.Is(err, configstore.ErrNotFound):
			SendError(ctx, fasthttp.StatusNotFound, "Routing rule not found")
		case errors.Is(err, configstore.ErrConfigUnreadable):
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("model router %q is stored in a form this version cannot read; manage it at %s", id, routingRuleRouterPath(id)))
		default:
			logger.Error("failed to get routing rule %s: %v", id, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to retrieve routing rule")
		}
		return nil, nil, false
	}
	rule, err := configstore.RoutingRuleFromModelRouter(stored)
	if err != nil {
		SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; manage it at %s", err, routingRuleRouterPath(id)))
		return nil, nil, false
	}
	return rule, stored, true
}

// routingRuleRouterPath is the router route that manages the router with id.
func routingRuleRouterPath(id string) string {
	return lib.WithBasePath(routingRuleSuccessorPath + "/" + url.PathEscape(id))
}

// sendSavedRoutingRule answers a create or update with the router read back after the write,
// shown as a rule.
func sendSavedRoutingRule(ctx *fasthttp.RequestCtx, saved *configstore.ModelRouter, message string) {
	rule, err := configstore.RoutingRuleFromModelRouter(saved)
	if err != nil {
		// A router stored from a rule is always conditional with one fallback list.
		logger.Error("routing rule %s was saved as a router it cannot be shown as: %v", saved.ID, err)
		SendJSON(ctx, map[string]any{"message": message})
		return
	}
	SendJSON(ctx, map[string]any{"message": message, "rule": rule})
}

// createRoutingRule stores a rule as the conditional router the upgrade would make from it and
// serves it. The rule is on unless enabled is false, global unless it names a scope, and has
// priority 0 unless it names one; a priority or name another router in the scope has is refused
// with 409. A condition that reads complexity_tier is refused with 400.
func (h *RoutingHandler) createRoutingRule(ctx *fasthttp.RequestCtx) {
	var req CreateRoutingRuleRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}
	if req.Name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name field is required")
		return
	}
	if len(req.Targets) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "at least one target is required")
		return
	}
	if err := validateRoutingTargets(req.Targets); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := validateRoutingFallbacks(req.Fallbacks); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	scope := req.Scope
	if scope == "" {
		scope = "global"
	}
	if err := validateRoutingScope(scope); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if scope == "global" {
		req.ScopeID = nil
	} else if req.ScopeID == nil || *req.ScopeID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "scope_id field is required when scope is not global")
		return
	}
	rule := &configstoreTables.TableRoutingRule{
		ID:              uuid.NewString(),
		Name:            req.Name,
		Description:     req.Description,
		Enabled:         req.Enabled,
		CelExpression:   req.CelExpression,
		Targets:         routingRuleTargets(req.Targets),
		ParsedFallbacks: req.Fallbacks,
		ParsedQuery:     req.Query,
		Scope:           scope,
		ScopeID:         req.ScopeID,
		ChainRule:       req.ChainRule != nil && *req.ChainRule,
		Priority:        req.Priority,
	}
	modelRouter, err := configstore.ModelRouterFromRoutingRule(rule)
	if err != nil {
		sendRoutingRuleMappingError(ctx, err)
		return
	}
	saved, ok := h.saveNewModelRouter(ctx, modelRouter, "Routing rule created")
	if !ok {
		return
	}
	sendSavedRoutingRule(ctx, saved, "Routing rule created successfully")
}

// updateRoutingRule changes the router with the rule's id as v2.9 changed the rule: each field the
// body sets replaces the stored value, targets replace every target and keep the rule's
// fallbacks, and fallbacks go on every target. The merge is onto the router read from the
// database. The routing and the targets are each checked and written only when the body sends a
// part of them, so a stored value that no longer passes never refuses an update of something else;
// whatever is written is written in one transaction.
func (h *RoutingHandler) updateRoutingRule(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "rule_id")
	var req UpdateRoutingRuleRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}
	rule, before, ok := h.loadRoutingRule(ctx, id)
	if !ok {
		return
	}
	if req.Name != nil && *req.Name != "" {
		rule.Name = *req.Name
	}
	if req.Description != nil {
		rule.Description = *req.Description
	}
	if req.Enabled != nil {
		rule.Enabled = req.Enabled
	}
	if req.ChainRule != nil {
		rule.ChainRule = *req.ChainRule
	}
	if req.CelExpression != nil {
		rule.CelExpression = *req.CelExpression
	}
	if req.Targets != nil {
		if len(req.Targets) == 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "at least one routing target is required")
			return
		}
		if err := validateRoutingTargets(req.Targets); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		rule.Targets = routingRuleTargets(req.Targets)
	}
	if req.Priority != nil {
		rule.Priority = *req.Priority
	}
	if req.Query != nil {
		rule.ParsedQuery = req.Query
	}
	if req.Fallbacks != nil {
		if err := validateRoutingFallbacks(req.Fallbacks); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		rule.ParsedFallbacks = req.Fallbacks
	}
	if req.Scope != nil && *req.Scope != "" {
		if err := validateRoutingScope(*req.Scope); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		rule.Scope = *req.Scope
	}
	if req.ScopeID != nil {
		rule.ScopeID = req.ScopeID
	}
	if rule.Scope == "global" {
		rule.ScopeID = nil
	} else if rule.ScopeID == nil || *rule.ScopeID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "scope_id field is required when scope is not global")
		return
	}

	next, err := configstore.ModelRouterFromRoutingRule(rule)
	if err != nil {
		sendRoutingRuleMappingError(ctx, err)
		return
	}
	sendsRouting := req.Enabled != nil || req.ChainRule != nil || req.CelExpression != nil || req.Priority != nil || req.Query != nil || req.Scope != nil || req.ScopeID != nil
	sendsTargets := req.Targets != nil || req.Fallbacks != nil
	if err := configstore.ValidateModelRouterIdentity(next); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// The scope's entity is looked up only when this update names the scope, as a router's routing
	// update does.
	if sendsRouting && !h.prepareModelRouterRouting(ctx, next.Routing, req.Scope != nil || req.ScopeID != nil) {
		return
	}
	if (next.Name != before.Name || modelRouterScopeOf(before.Routing) != modelRouterScopeOf(next.Routing)) && !h.modelRouterNameFree(ctx, id, next.Name, next.Routing) {
		return
	}
	if sendsTargets {
		err := validateModelRouterTargetsBody(next.Targets)
		if err == nil {
			err = configstore.ValidateModelRouterTargets(configstoreTables.ModelRouterModeConditional, next.Targets)
		}
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}
	identity := *next
	identity.Targets, identity.Routing = nil, nil
	if err := h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := h.configStore.UpdateModelRouter(ctx, &identity, tx); err != nil {
			return err
		}
		if sendsRouting {
			if err := h.configStore.SetModelRouterRouting(ctx, id, *next.Routing, tx); err != nil {
				return err
			}
		}
		if sendsTargets {
			return h.configStore.SetModelRouterTargets(ctx, id, next.Targets, tx)
		}
		return nil
	}); err != nil {
		switch {
		case errors.Is(err, configstore.ErrModelRouterPriorityTaken):
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; use a different priority", err))
		case errors.Is(err, configstore.ErrAlreadyExists):
			SendError(ctx, fasthttp.StatusConflict, err.Error())
		case errors.Is(err, configstore.ErrInvalidModelRouterTargets):
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		case errors.Is(err, configstore.ErrNotFound):
			// A store may refuse a reference it cannot resolve for the caller with ErrNotFound,
			// which is a bad request; the router was read above, so it is missing only if it no
			// longer reads.
			if _, readErr := h.configStore.GetModelRouter(ctx, id); errors.Is(readErr, configstore.ErrNotFound) {
				SendError(ctx, fasthttp.StatusNotFound, "Routing rule not found")
			} else {
				SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			}
		default:
			logger.Error("failed to update routing rule %s: %v", id, err)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update routing rule: %v", err))
		}
		return
	}
	rec := lib.RecordAuditChange(ctx, "model_router.updated", "model_router", id, next.Name, before, next)
	if !h.reloadModelRouter(ctx, id, "Routing rule updated") {
		return
	}
	saved, ok := h.savedModelRouter(ctx, id, "Routing rule updated")
	if !ok {
		return
	}
	rec.SetAfter(saved)
	sendSavedRoutingRule(ctx, saved, "Routing rule updated successfully")
}

// deleteRoutingRule deletes the router with the rule's id. A router that cannot be shown as a rule
// is refused with 409, so this route deletes only what it can list.
func (h *RoutingHandler) deleteRoutingRule(ctx *fasthttp.RequestCtx) {
	id := pathID(ctx, "rule_id")
	_, before, ok := h.loadRoutingRule(ctx, id)
	if !ok {
		return
	}
	if err := h.configStore.DeleteModelRouter(ctx, id); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Routing rule not found")
			return
		}
		logger.Error("failed to delete routing rule %s: %v", id, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete routing rule from database")
		return
	}
	lib.RecordAuditChange(ctx, "model_router.deleted", "model_router", id, before.Name, before, nil)
	if err := h.manager.RemoveModelRouter(ctx, id); err != nil {
		logger.Error("failed to remove routing rule %s from memory after its delete: %v", id, err)
		SendReloadFailure(ctx, "Routing rule deleted")
		return
	}
	SendJSON(ctx, map[string]any{"message": "Routing rule deleted successfully"})
}

// sendRoutingRuleMappingError answers a rule that cannot become a conditional router.
func sendRoutingRuleMappingError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, configstore.ErrRoutingRuleReadsTier) {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	logger.Error("failed to map routing rule to a model router: %v", err)
	SendError(ctx, fasthttp.StatusInternalServerError, "Failed to save routing rule")
}

// routingRuleTargets returns a body's targets as a rule stores them, with a 0 TTFT deadline as none.
func routingRuleTargets(targets []RoutingTarget) []configstoreTables.TableRoutingTarget {
	out := make([]configstoreTables.TableRoutingTarget, 0, len(targets))
	for _, t := range targets {
		ttft := t.TTFTTimeoutMs
		if ttft != nil && *ttft == 0 {
			ttft = nil
		}
		out = append(out, configstoreTables.TableRoutingTarget{Provider: t.Provider, Model: t.Model, KeyID: t.KeyID, Weight: t.Weight, TTFTTimeoutMs: ttft})
	}
	return out
}

// validateRoutingScope checks a rule's scope; an empty one is global.
func validateRoutingScope(scope string) error {
	switch scope {
	case "", "global", "team", "customer", "virtual_key", "user":
		return nil
	}
	return fmt.Errorf("invalid scope %q: must be one of: global, team, customer, virtual_key, user", scope)
}

// validateRoutingTargets checks a rule's targets as v2.9 did: every weight is above 0, a key pin
// names its provider, a TTFT deadline is in range, no two targets are the same provider, model and
// key ignoring case, and the weights sum to 1.
func validateRoutingTargets(targets []RoutingTarget) error {
	seen := make(map[string]struct{}, len(targets))
	total := 0.0
	for _, t := range targets {
		if !(t.Weight > 0) {
			return fmt.Errorf("each target weight must be greater than 0, got %v", t.Weight)
		}
		if t.KeyID != nil && *t.KeyID != "" && (t.Provider == nil || *t.Provider == "") {
			return fmt.Errorf("key_id requires provider to be set")
		}
		if t.TTFTTimeoutMs != nil && (*t.TTFTTimeoutMs < 0 || *t.TTFTTimeoutMs > maxRoutingTTFTTimeoutMs) {
			return fmt.Errorf("ttft_timeout_ms must be between 1 and %d (0 disables it)", maxRoutingTTFTTimeoutMs)
		}
		provider, model, keyID := "", "", ""
		if t.Provider != nil {
			provider = strings.ToLower(*t.Provider)
		}
		if t.Model != nil {
			model = strings.ToLower(*t.Model)
		}
		if t.KeyID != nil {
			keyID = *t.KeyID
		}
		key := provider + "|" + model + "|" + keyID
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate target entry: provider=%q model=%q key_id=%q", provider, model, keyID)
		}
		seen[key] = struct{}{}
		total += t.Weight
	}
	if math.Abs(total-1.0) > 0.001 {
		return fmt.Errorf("target weights must sum to 1, got %.4f", total)
	}
	return nil
}
