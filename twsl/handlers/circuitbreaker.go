// This file contains the circuit breaker policy endpoints. Policies are one
// small config document, so every write replaces the whole document: the
// handler does the database work and calls the manager once to make the
// plugin's live-store tables follow.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	ossHandlers "github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/twsl/bifrost/twsl/plugins/circuitbreaker"
	editionstore "github.com/twsl/bifrost/twsl/store"
	"github.com/twsl/bifrost/twsl/types"
	"github.com/valyala/fasthttp"
)

// CircuitBreakerManager is the admin handle on the plugin's live state.
type CircuitBreakerManager interface {
	ReloadPolicies(config *types.CircuitBreakerConfig) error
	State() map[string]circuitbreaker.CircuitState
}

// CircuitBreakerHandler serves /api/circuit-breaker.
type CircuitBreakerHandler struct {
	configStore configstore.ConfigStore
	manager     CircuitBreakerManager
}

// NewCircuitBreakerHandler refuses a missing store or manager: every route
// needs both.
func NewCircuitBreakerHandler(manager CircuitBreakerManager, store configstore.ConfigStore) (*CircuitBreakerHandler, error) {
	if manager == nil {
		return nil, ossHandlers.MissingDependency("circuit breaker", "manager")
	}
	if store == nil {
		return nil, ossHandlers.MissingDependency("circuit breaker", "configStore")
	}
	return &CircuitBreakerHandler{configStore: store, manager: manager}, nil
}

// RegisterRoutes adds the policy CRUD and runtime state routes.
func (h *CircuitBreakerHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handle := func(method, path string, fn fasthttp.RequestHandler) {
		r.Handle(method, path, lib.ChainMiddlewares(fn, middlewares...))
	}
	handle(fasthttp.MethodGet, "/api/circuit-breaker/policies", h.listPolicies)
	handle(fasthttp.MethodPost, "/api/circuit-breaker/policies", h.createPolicy)
	handle(fasthttp.MethodPut, "/api/circuit-breaker/policies/{name}", h.updatePolicy)
	handle(fasthttp.MethodDelete, "/api/circuit-breaker/policies/{name}", h.deletePolicy)
	handle(fasthttp.MethodGet, "/api/circuit-breaker/state", h.getState)
}

func (h *CircuitBreakerHandler) listPolicies(ctx *fasthttp.RequestCtx) {
	config, err := editionstore.Get(ctx, h.configStore)
	if err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to list circuit breaker policies: %v", err))
		return
	}
	policies := config.Policies
	if policies == nil {
		policies = []types.CircuitBreakerPolicy{}
	}
	ossHandlers.SendJSON(ctx, map[string]any{"policies": policies, "count": len(policies)})
}

func (h *CircuitBreakerHandler) getState(ctx *fasthttp.RequestCtx) {
	ossHandlers.SendJSON(ctx, map[string]any{"circuits": h.manager.State()})
}

// savedConfig reads the document back after a write, with the same retries a
// reload uses. A failure is answered as saved-but-not-applied.
func (h *CircuitBreakerHandler) savedConfig(ctx *fasthttp.RequestCtx, saved string) (*types.CircuitBreakerConfig, bool) {
	config, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*types.CircuitBreakerConfig, error) {
		return editionstore.Get(readCtx, h.configStore)
	})
	if err != nil {
		logger.Error("failed to read back circuit breaker policies after a write: %v", err)
		sendReadBackFailure(ctx, err, saved, func(err error) {
			ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get circuit breaker policies: %v", err))
		})
		return nil, false
	}
	return config, true
}

// reload publishes the written document to the plugin. It is the only call
// this handler makes to the manager.
func (h *CircuitBreakerHandler) reload(ctx *fasthttp.RequestCtx, config *types.CircuitBreakerConfig, saved string) bool {
	if err := h.manager.ReloadPolicies(config); err != nil {
		logger.Error("failed to reload circuit breaker policies: %v", err)
		ossHandlers.SendReloadFailure(ctx, saved)
		return false
	}
	return true
}

func (h *CircuitBreakerHandler) createPolicy(ctx *fasthttp.RequestCtx) {
	var policy types.CircuitBreakerPolicy
	if !decodeStrictJSON(ctx, &policy) {
		return
	}
	if err := types.ValidateCircuitBreakerPolicy(&policy); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	config, err := editionstore.Get(ctx, h.configStore)
	if err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read circuit breaker policies: %v", err))
		return
	}
	if index, _ := findPolicy(config, policy.Name); index >= 0 {
		ossHandlers.SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("circuit breaker policy %q already exists", policy.Name))
		return
	}
	config.Policies = append(config.Policies, policy)
	if err := editionstore.Set(ctx, h.configStore, config); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to create circuit breaker policy: %v", err))
		return
	}
	rec := lib.RecordAuditChange(ctx, "circuit_breaker_policy.created", "circuit_breaker_policy", policy.Name, policy.Name, nil, &policy)
	if !h.reload(ctx, config, "Circuit breaker policy created") {
		return
	}
	saved, ok := h.savedConfig(ctx, "Circuit breaker policy created")
	if !ok {
		return
	}
	rec.SetAfter(&saved.Policies[len(saved.Policies)-1])
	ossHandlers.SendJSON(ctx, &saved.Policies[len(saved.Policies)-1])
}

func (h *CircuitBreakerHandler) updatePolicy(ctx *fasthttp.RequestCtx) {
	name := pathID(ctx, "name")
	var policy types.CircuitBreakerPolicy
	if !decodeStrictJSON(ctx, &policy) {
		return
	}
	config, err := editionstore.Get(ctx, h.configStore)
	if err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read circuit breaker policies: %v", err))
		return
	}
	index, before := findPolicy(config, name)
	if index < 0 {
		ossHandlers.SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("circuit breaker policy %q not found", name))
		return
	}
	// The name is the identifier: a body may repeat it but may not rename it.
	if strings.TrimSpace(policy.Name) != "" && !strings.EqualFold(strings.TrimSpace(policy.Name), name) {
		ossHandlers.SendError(ctx, fasthttp.StatusBadRequest, "policy name in the body must match the URL")
		return
	}
	policy.Name = before.Name
	if err := types.ValidateCircuitBreakerPolicy(&policy); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	config.Policies[index] = policy
	if err := editionstore.Set(ctx, h.configStore, config); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update circuit breaker policy: %v", err))
		return
	}
	rec := lib.RecordAuditChange(ctx, "circuit_breaker_policy.updated", "circuit_breaker_policy", name, name, before, &policy)
	if !h.reload(ctx, config, "Circuit breaker policy updated") {
		return
	}
	saved, ok := h.savedConfig(ctx, "Circuit breaker policy updated")
	if !ok {
		return
	}
	updated, _ := findPolicy(saved, name)
	if updated < 0 {
		ossHandlers.SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("circuit breaker policy %q not found", name))
		return
	}
	rec.SetAfter(&saved.Policies[updated])
	ossHandlers.SendJSON(ctx, &saved.Policies[updated])
}

func (h *CircuitBreakerHandler) deletePolicy(ctx *fasthttp.RequestCtx) {
	name := pathID(ctx, "name")
	config, err := editionstore.Get(ctx, h.configStore)
	if err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read circuit breaker policies: %v", err))
		return
	}
	index, before := findPolicy(config, name)
	if index < 0 {
		ossHandlers.SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("circuit breaker policy %q not found", name))
		return
	}
	config.Policies = append(config.Policies[:index], config.Policies[index+1:]...)
	if err := editionstore.Set(ctx, h.configStore, config); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to delete circuit breaker policy: %v", err))
		return
	}
	lib.RecordAuditChange(ctx, "circuit_breaker_policy.deleted", "circuit_breaker_policy", name, name, before, nil)
	if !h.reload(ctx, config, "Circuit breaker policy deleted") {
		return
	}
	ossHandlers.SendJSON(ctx, map[string]string{"status": "deleted"})
}

// findPolicy finds a policy by name, case-insensitively, as names are unique
// case-insensitively in the stored policy document.
func pathID(ctx *fasthttp.RequestCtx, name string) string {
	id, _ := ctx.UserValue(name).(string)
	return strings.TrimSpace(id)
}

// sendReadBackFailure answers a failed read-back: a row this version cannot
// read gets the route's own error, any other failure is saved-but-not-applied.
func sendReadBackFailure(ctx *fasthttp.RequestCtx, err error, saved string, sendLoadError func(error)) {
	if errors.Is(err, types.ErrConfigUnreadable) {
		sendLoadError(err)
		return
	}
	ossHandlers.SendReloadFailure(ctx, saved)
}

// decodeStrictJSON decodes the body into payload, refusing unknown fields and
// trailing values so a misspelled setting is an error rather than dropped.
func decodeStrictJSON(ctx *fasthttp.RequestCtx, payload any) bool {
	decoder := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		ossHandlers.SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid request payload: %v", err))
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		ossHandlers.SendError(ctx, fasthttp.StatusBadRequest, "invalid request format: multiple JSON values")
		return false
	}
	return true
}

func findPolicy(config *types.CircuitBreakerConfig, name string) (int, *types.CircuitBreakerPolicy) {
	for i := range config.Policies {
		if strings.EqualFold(config.Policies[i].Name, name) {
			return i, &config.Policies[i]
		}
	}
	return -1, nil
}
