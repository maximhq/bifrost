// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file holds the routing handler: the model router routes (see modelrouters.go), the
// exemplar generation routes, and the answer the paths of routing rules and the Complexity Router
// give.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// ErrRoutingPluginUnavailable marks a RoutingManager call that failed because the routing
// plugin could not be reached at all, rather than because the caller's payload was bad.
// Implementations must wrap it so handlers can tell the two apart: the payload-rejection
// case is the client's to fix and answers 400, while an unreachable plugin is a server
// misconfiguration that would otherwise be reported as an invalid configuration.
var ErrRoutingPluginUnavailable = errors.New("routing plugin unavailable")

// RoutingManager applies model router edits to the running plugin. Writes land in the config
// store first; these calls refresh the in-memory state that request routing reads, so an edit
// takes effect without a restart.
type RoutingManager interface {
	// ValidateComplexityAnalyzerConfig checks runtime dependencies that static
	// JSON validation cannot prove, such as an external VectorStore being
	// configured for semantic.vector_store "vector_store" mode.
	ValidateComplexityAnalyzerConfig(ctx context.Context, config *complexity.AnalyzerConfig) error
	// ListComplexityGenerations reports the exemplar generations the model
	// routers' classifiers and the configured vector store hold, flagging the
	// ones some router on this node serves. A generation only another node
	// serves reads as inactive here, so inactive does not mean it is safe to
	// delete: DeleteComplexityGeneration still refuses one another node has
	// claimed.
	ListComplexityGenerations(ctx context.Context) ([]complexity.GenerationInfo, error)
	// DeleteComplexityGeneration removes one retired generation.
	DeleteComplexityGeneration(ctx context.Context, namespace string) error
	// ReloadModelRouter serves a saved model router.
	ReloadModelRouter(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	// ReloadModelRouterTargets serves a saved router's targets, leaving its
	// classifiers as they are.
	ReloadModelRouterTargets(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	// ReloadModelRouterRouting serves a saved router's routing, leaving its
	// classifiers and targets as they are.
	ReloadModelRouterRouting(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	// RemoveModelRouter stops serving a deleted router.
	RemoveModelRouter(ctx context.Context, id string) error
	// GetModelRouterStatus reports one router's classifier readiness;
	// configstore.ErrNotFound for a router not served.
	GetModelRouterStatus(ctx context.Context, id string) (complexity.SemanticStatusInfo, complexity.LLMStatusInfo, error)
	// RetryModelRouterWarmup restarts one router's failed semantic warmup;
	// configstore.ErrNotFound for a router not served.
	RetryModelRouterWarmup(ctx context.Context, id string) (complexity.SemanticStatusInfo, bool, error)
}

// complexityStatusResponse is a model router's classifier status payload. SemanticStatusInfo is
// embedded rather than nested so every field clients already read stays at the
// top level; session_store and llm are additive and omitted when absent.
type complexityStatusResponse struct {
	complexity.SemanticStatusInfo
	LLM *complexity.LLMStatusInfo `json:"llm,omitempty"`
	// LLMDefaultPrompt is the shipped classification guidance, served so the
	// UI can seed its prompt editor and offer a reset without holding a copy
	// that drifts from the gateway's. It is the editable half only; the fixed
	// tier-name reinforcement is appended server-side and never exposed.
	LLMDefaultPrompt string `json:"llm_default_prompt,omitempty"`
	// DecisionDefaults is the shipped decision-model per-tier criteria, served for the same
	// reason as LLMDefaultPrompt. The fixed question, decision rule, and
	// context rule are never exposed because they are not editable.
	DecisionDefaults configstore.ComplexityDecisionGuidanceDefaults `json:"decision_defaults"`
	// SuggestionDefaultInstructions is the shipped phrase-suggestion
	// instructions, served for the same reason: the editable half only.
	SuggestionDefaultInstructions        string                                                `json:"suggestion_default_instructions"`
	SuggestionDefaultTierInstructions    string                                                `json:"suggestion_default_tier_instructions"`              // shipped tier-step question
	SuggestionDefaultExampleInstructions string                                                `json:"suggestion_default_example_instructions,omitempty"` // a decision-model router's example step; model routers only
	SuggestionDefaultTierPrompt          string                                                `json:"suggestion_default_tier_prompt,omitempty"`          // see getModelRouterStatus
	SuggestionDefaultTierCriteria        map[string]configstore.ComplexityDecisionTierDefaults `json:"suggestion_default_tier_criteria,omitempty"`        // see getModelRouterStatus
}

// RoutingHandler manages HTTP requests for model routers and their classifiers.
type RoutingHandler struct {
	configStore configstore.ConfigStore
	manager     RoutingManager
}

// NewRoutingHandler creates a routing handler. The manager is required: routers are persisted in
// the config store and applied through the manager. configStore is nil when the config store is
// disabled; the routes then answer 503 from RequireConfigStoreMiddleware.
func NewRoutingHandler(manager RoutingManager, configStore configstore.ConfigStore) (*RoutingHandler, error) {
	if manager == nil {
		return nil, MissingDependency("routing", "manager")
	}
	return &RoutingHandler{
		manager:     manager,
		configStore: configStore,
	}, nil
}

// RegisterRoutes registers the routing routes: the model routers, their complexity suggestions,
// and the exemplar generation routes, which list and delete what the model routers' classifiers
// keep in the vector store.
func (h *RoutingHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.Handle(fasthttp.MethodGet, "/api/routing/complexity-analyzer-generations", lib.ChainMiddlewares(h.listComplexityGenerations, middlewares...))
	r.Handle(fasthttp.MethodDelete, "/api/routing/complexity-analyzer-generations/{namespace}", lib.ChainMiddlewares(h.deleteComplexityGeneration, middlewares...))
	h.registerComplexitySuggestionRoutes(r, middlewares...)
	h.registerModelRouterRoutes(r, middlewares...)
}

// errRoutingScopeIDNotFound marks a validateRoutingScopeID failure as a genuine
// "entity doesn't exist" rejection, as opposed to a store error (DB down, timeout,
// context cancellation). Callers use errors.Is to tell the two apart: the former
// is a 400 (bad request data), the latter a 500 (server couldn't verify).
var errRoutingScopeIDNotFound = errors.New("scope_id not found")

// validateRoutingScopeID checks that scopeID resolves to an existing entity of the
// given scope type. A router whose scope_id doesn't resolve silently takes no
// request (routers are kept by the real entity ID), so this must be rejected at
// write time rather than left to fail invisibly when requests are routed.
func (h *RoutingHandler) validateRoutingScopeID(ctx context.Context, scope string, scopeID string) error {
	switch scope {
	case "virtual_key":
		if _, err := h.configStore.GetVirtualKey(ctx, scopeID); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("virtual key '%s' not found: %w", scopeID, errRoutingScopeIDNotFound)
			}
			return fmt.Errorf("failed to verify virtual key: %w", err)
		}
	case "team":
		if _, err := h.configStore.GetTeam(ctx, scopeID); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("team '%s' not found: %w", scopeID, errRoutingScopeIDNotFound)
			}
			return fmt.Errorf("failed to verify team: %w", err)
		}
	case "customer":
		if _, err := h.configStore.GetCustomer(ctx, scopeID); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("customer '%s' not found: %w", scopeID, errRoutingScopeIDNotFound)
			}
			return fmt.Errorf("failed to verify customer: %w", err)
		}
	case "user":
		// User ids are not config store rows (they arrive on requests via the
		// resolved identity context), so the id is not looked up here and is
		// matched at eval time against the calling user. A store that does hold
		// users may refuse one the caller cannot see when the router is saved.
	}
	return nil
}

// sendRoutingScopeIDValidationError maps a validateRoutingScopeID error to the
// right HTTP status: 400 when scope_id genuinely doesn't resolve, 500 when the
// store itself failed and existence couldn't be determined.
func sendRoutingScopeIDValidationError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, errRoutingScopeIDNotFound) {
		SendError(ctx, 400, err.Error())
		return
	}
	logger.Error("failed to validate scope_id: %v", err)
	SendError(ctx, 500, "Failed to verify scope_id")
}

// validateRoutingFallbacks ensures each fallback names a known provider. The legacy string form only
// splits on a known prefix, so an unknown one surfaces as an empty provider; the object form carries
// the provider verbatim, so it is checked against the registry explicitly to match.
func validateRoutingFallbacks(fallbacks []configstoreTables.RoutingFallback) error {
	for i, fb := range fallbacks {
		provider := strings.TrimSpace(string(fb.Provider))
		if provider == "" || !schemas.IsKnownProvider(provider) {
			return fmt.Errorf("fallbacks[%d] %q is invalid: must use a known provider prefix (e.g. \"openai/gpt-4o\" or \"azure/\" for the incoming model)", i, fb.String())
		}
		if fb.ProviderKeyName != nil && strings.TrimSpace(*fb.ProviderKeyName) != "" {
			return fmt.Errorf("fallbacks[%d] provider_key_name is a config.json-only field; send key_id over the API", i)
		}
	}
	return nil
}

// complexityGenerationsResponse lists what the vector store is holding for
// semantic complexity routing.
type complexityGenerationsResponse struct {
	Generations []complexity.GenerationInfo `json:"generations"`
}

// listComplexityGenerations reports every exemplar generation the model routers'
// classifiers and the configured vector store hold, flagging the ones a router serves.
//
// Each configuration change mints a new fingerprinted generation, and retired
// ones are only reclaimed automatically on a node-local store: on a shared
// backend another replica may still be serving one, so they accumulate. The
// backend holds no phrase text, so without this listing a retired generation is
// an opaque hash an operator has no safe way to identify.
func (h *RoutingHandler) listComplexityGenerations(ctx *fasthttp.RequestCtx) {
	generations, err := h.manager.ListComplexityGenerations(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to list complexity generations: %v", err))
		return
	}
	if generations == nil {
		generations = []complexity.GenerationInfo{}
	}
	SendJSON(ctx, complexityGenerationsResponse{Generations: generations})
}

// deleteComplexityGeneration removes one retired generation and its vectors.
//
// The serving generation is refused rather than deleted: routing would keep
// querying a namespace that no longer exists until the next warmup replaced it.
func (h *RoutingHandler) deleteComplexityGeneration(ctx *fasthttp.RequestCtx) {
	namespace, ok := ctx.UserValue("namespace").(string)
	if !ok || strings.TrimSpace(namespace) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "namespace is required")
		return
	}

	if err := h.manager.DeleteComplexityGeneration(ctx, namespace); err != nil {
		switch {
		case errors.Is(err, complexity.ErrGenerationActive):
			SendError(ctx, fasthttp.StatusConflict, err.Error())
		case errors.Is(err, complexity.ErrNotAGeneration):
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		default:
			SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to delete complexity generation: %v", err))
		}
		return
	}
	lib.RecordAuditChange(ctx, "complexity_generation.deleted", "complexity_generation", namespace, namespace, map[string]any{"namespace": namespace}, nil)
	SendJSON(ctx, map[string]string{"status": "deleted", "namespace": namespace})
}
