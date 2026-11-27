// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains the routing rule CRUD endpoints and the complexity analyzer
// configuration endpoints that back the complexity_tier routing variable.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/complexity/suggest"
	"github.com/maximhq/bifrost/plugins/routing/rules"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// ErrRoutingPluginUnavailable marks a RoutingManager call that failed because the routing
// plugin could not be reached at all, rather than because the caller's payload was bad.
// Implementations must wrap it so handlers can tell the two apart: the payload-rejection
// case is the client's to fix and answers 400, while an unreachable plugin is a server
// misconfiguration that would otherwise be reported as an invalid configuration.
var ErrRoutingPluginUnavailable = errors.New("routing plugin unavailable")

// RoutingManager applies routing-rule and complexity-analyzer edits to the running plugin.
// Writes land in the config store first; these calls refresh the in-memory state that
// request evaluation reads, so an edit takes effect without a restart.
type RoutingManager interface {
	ReloadRoutingRule(ctx context.Context, id string, opts ...livestore.RefreshOption) error
	RemoveRoutingRule(ctx context.Context, id string) error
	// ReloadComplexityAnalyzerConfig re-reads the complexity settings record through
	// lib.RefreshLiveStore (RefreshRetry unless opts are given) and hands it to the routing plugin;
	// a read that still fails keeps the previous record and returns a *lib.SavedNotAppliedError.
	ReloadComplexityAnalyzerConfig(ctx context.Context, opts ...livestore.RefreshOption) error
	// ValidateComplexityAnalyzerConfig checks runtime dependencies that static
	// JSON validation cannot prove, such as an external VectorStore being
	// configured for semantic.vector_store "vector_store" mode.
	ValidateComplexityAnalyzerConfig(ctx context.Context, config *complexity.AnalyzerConfig) error
	// GetComplexitySemanticStatus returns the non-persisted readiness of
	// semantic complexity routing so configuration clients can distinguish
	// saved from ready.
	GetComplexitySemanticStatus(ctx context.Context) (complexity.SemanticStatusInfo, error)
	// RetryComplexitySemanticWarmup restarts a failed semantic warmup using the
	// saved analyzer configuration. It returns false when no retry was started.
	RetryComplexitySemanticWarmup(ctx context.Context) (complexity.SemanticStatusInfo, bool, error)
	// GetComplexityLLMStatus returns the llm fallback classifier's readiness.
	GetComplexityLLMStatus(ctx context.Context) (complexity.LLMStatusInfo, error)
	// ListComplexityGenerations reports the exemplar generations the vector
	// store holds. Retired ones are not reclaimed on a shared external store, so
	// this is the only way to see what has accumulated.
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

// complexityStatusResponse is the analyzer status payload. SemanticStatusInfo is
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
	SuggestionDefaultInstructions     string                                                `json:"suggestion_default_instructions"`
	SuggestionDefaultTierInstructions string                                                `json:"suggestion_default_tier_instructions"`       // shipped tier-step question
	SuggestionDefaultTierPrompt       string                                                `json:"suggestion_default_tier_prompt,omitempty"`   // see getModelRouterStatus
	SuggestionDefaultTierCriteria     map[string]configstore.ComplexityDecisionTierDefaults `json:"suggestion_default_tier_criteria,omitempty"` // see getModelRouterStatus
}

// RoutingHandler manages HTTP requests for routing rules and complexity analyzer config.
type RoutingHandler struct {
	configStore configstore.ConfigStore
	manager     RoutingManager
}

// NewRoutingHandler creates a routing handler. The manager is required: rules are persisted in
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

// RegisterRoutes registers the routing rule and complexity analyzer routes.
//
// Every endpoint is served on two paths: the canonical /api/routing/* path, and the
// /api/governance/* path it shipped under while routing rules lived inside the governance
// plugin. The second registration exists purely for backwards compatibility with clients
// and scripts written against the original paths, so those keep working unchanged; new
// callers should use /api/routing.
func (h *RoutingHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// Both paths are registered with the same wrapped handler value, so the backwards
	// compatible path can never drift from the canonical one in behavior or middleware.
	register := func(method string, canonical string, legacy string, handler fasthttp.RequestHandler) {
		wrapped := lib.ChainMiddlewares(handler, middlewares...)
		r.Handle(method, canonical, wrapped)
		r.Handle(method, legacy, wrapped)
	}

	register(fasthttp.MethodGet, "/api/routing/rules", "/api/governance/routing-rules", h.getRoutingRules)
	// Routing rules and the Complexity Router settings no longer route a request: both became
	// model routers. What is stored can still be read; a write is refused, so nothing accepts a
	// change that would do nothing.
	register(fasthttp.MethodPost, "/api/routing/rules", "/api/governance/routing-rules", h.refuseRoutingRuleWrite)
	register(fasthttp.MethodGet, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.getRoutingRule)
	register(fasthttp.MethodPut, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.refuseRoutingRuleWrite)
	register(fasthttp.MethodDelete, "/api/routing/rules/{rule_id}", "/api/governance/routing-rules/{rule_id}", h.refuseRoutingRuleWrite)

	register(fasthttp.MethodGet, "/api/routing/complexity-analyzer-config", "/api/governance/complexity-analyzer-config", h.getComplexityAnalyzerConfig)
	register(fasthttp.MethodPut, "/api/routing/complexity-analyzer-config", "/api/governance/complexity-analyzer-config", h.refuseComplexityRouterWrite)
	register(fasthttp.MethodPost, "/api/routing/complexity-analyzer-config/reset", "/api/governance/complexity-analyzer-config/reset", h.refuseComplexityRouterWrite)
	// Status never shipped under /api/governance, so it has no legacy alias.
	r.Handle(fasthttp.MethodGet, "/api/routing/complexity-analyzer-status", lib.ChainMiddlewares(h.getComplexitySemanticStatus, middlewares...))
	r.Handle(fasthttp.MethodPost, "/api/routing/complexity-analyzer-status/retry", lib.ChainMiddlewares(h.retryComplexitySemanticWarmup, middlewares...))
	r.Handle(fasthttp.MethodGet, "/api/routing/complexity-analyzer-generations", lib.ChainMiddlewares(h.listComplexityGenerations, middlewares...))
	r.Handle(fasthttp.MethodDelete, "/api/routing/complexity-analyzer-generations/{namespace}", lib.ChainMiddlewares(h.deleteComplexityGeneration, middlewares...))
	h.registerComplexitySuggestionRoutes(r, middlewares...)
	h.registerModelRouterRoutes(r, middlewares...)
}

// RoutingTarget represents a single weighted routing target within a rule.
// All fields except Weight are optional; nil means "use the incoming request's value".
// Weights across all targets in a rule must sum to 1 (e.g. 0.7 + 0.3 = 1.0).
type RoutingTarget struct {
	Provider *string `json:"provider,omitempty"` // nil = use incoming provider
	Model    *string `json:"model,omitempty"`    // nil = use incoming model
	KeyID    *string `json:"key_id,omitempty"`   // nil = no key pin
	Weight   float64 `json:"weight"`             // must be > 0; all weights must sum to 1

	TTFTTimeoutMs *int `json:"ttft_timeout_ms,omitempty"` // nil or 0 = no TTFT deadline
}

// CreateRoutingRuleRequest represents the request body for creating a routing rule
type CreateRoutingRuleRequest struct {
	Name          string                              `json:"name" validate:"required"`
	Description   string                              `json:"description,omitempty"`
	Enabled       *bool                               `json:"enabled,omitempty"`    // nil = use DB default (true)
	ChainRule     *bool                               `json:"chain_rule,omitempty"` // nil = use DB default (false)
	CelExpression string                              `json:"cel_expression"`
	Targets       []RoutingTarget                     `json:"targets"` // Required; weights must sum to 1
	Fallbacks     []configstoreTables.RoutingFallback `json:"fallbacks,omitempty"`
	Scope         string                              `json:"scope,omitempty"` // Defaults to "global" if not provided
	ScopeID       *string                             `json:"scope_id,omitempty"`
	Query         map[string]any                      `json:"query,omitempty"`
	Priority      int                                 `json:"priority,omitempty"` // Defaults to 0 if not provided
}

// UpdateRoutingRuleRequest represents the request body for updating a routing rule
type UpdateRoutingRuleRequest struct {
	Name          *string                             `json:"name,omitempty"`
	Description   *string                             `json:"description,omitempty"`
	Enabled       *bool                               `json:"enabled,omitempty"`
	ChainRule     *bool                               `json:"chain_rule,omitempty"`
	CelExpression *string                             `json:"cel_expression,omitempty"`
	Targets       []RoutingTarget                     `json:"targets,omitempty"` // If provided, replaces all existing targets; weights must sum to 1
	Fallbacks     []configstoreTables.RoutingFallback `json:"fallbacks,omitempty"`
	Query         map[string]any                      `json:"query,omitempty"`
	Priority      *int                                `json:"priority,omitempty"`
	Scope         *string                             `json:"scope,omitempty"`
	ScopeID       *string                             `json:"scope_id,omitempty"`
}

// maxRoutingTTFTTimeoutMs caps a target's TTFT deadline; it mirrors
// ttft_timeout_ms's maximum in config.schema.json.
const maxRoutingTTFTTimeoutMs = 300000

// validateRoutingTTFTTimeout checks a target's ttft_timeout_ms; nil and 0 mean "no deadline".
func validateRoutingTTFTTimeout(ms *int) error {
	if ms != nil && (*ms < 0 || *ms > maxRoutingTTFTTimeoutMs) {
		return fmt.Errorf("ttft_timeout_ms must be between 1 and %d (0 disables it)", maxRoutingTTFTTimeoutMs)
	}
	return nil
}

// nilIfZero normalizes a 0 ("no deadline") ttft_timeout_ms to nil so it is stored as NULL.
func nilIfZero(ms *int) *int {
	if ms == nil || *ms == 0 {
		return nil
	}
	return ms
}

// validRoutingScopes contains the allowed scope values for routing rules
var validRoutingScopes = map[string]bool{
	"global":      true,
	"team":        true,
	"customer":    true,
	"virtual_key": true,
	"user":        true,
}

// errRoutingScopeIDNotFound marks a validateRoutingScopeID failure as a genuine
// "entity doesn't exist" rejection, as opposed to a store error (DB down, timeout,
// context cancellation). Callers use errors.Is to tell the two apart: the former
// is a 400 (bad request data), the latter a 500 (server couldn't verify).
var errRoutingScopeIDNotFound = errors.New("routing rule scope_id not found")

// validateRoutingScopeID checks that scopeID resolves to an existing entity of the
// given scope type. A rule whose scope_id doesn't resolve silently matches zero
// requests (the routing engine caches rules keyed by the real entity ID), so this
// must be rejected at write time rather than left to fail invisibly at eval time.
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
		// users may refuse one the caller cannot see when the rule is saved.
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
	logger.Error("failed to validate routing rule scope_id: %v", err)
	SendError(ctx, 500, "Failed to verify scope_id")
}

// validateRoutingScope validates that the scope value is one of the allowed values
func validateRoutingScope(scope string) error {
	if scope == "" {
		return nil // Empty scope will default to "global" later
	}
	if !validRoutingScopes[scope] {
		return fmt.Errorf("invalid scope %q: must be one of: global, team, customer, virtual_key, user", scope)
	}
	return nil
}

// validateRoutingTargets checks that every weight is greater than 0 (as
// config.schema.json and the dashboard form require), that no two targets share
// the same (provider, model, key_id) identity, and that all weights sum to 1.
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
		if err := validateRoutingTTFTTimeout(t.TTFTTimeoutMs); err != nil {
			return err
		}

		// Canonicalise identity: lowercase provider/model, treat nil == "".
		provider := ""
		if t.Provider != nil {
			provider = strings.ToLower(*t.Provider)
		}
		model := ""
		if t.Model != nil {
			model = strings.ToLower(*t.Model)
		}
		keyID := ""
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

func (h *RoutingHandler) getComplexityAnalyzerConfig(ctx *fasthttp.RequestCtx) {
	cfg, err := h.configStore.GetComplexityAnalyzerConfig(ctx)
	if err != nil {
		if !errors.Is(err, configstore.ErrConfigUnreadable) {
			// The store itself is unreachable. Serving defaults here would
			// report a broken installation as a working one.
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get complexity analyzer config: %v", err))
			return
		}
		// A stored config this version cannot read is already being ignored by
		// the analyzer, which fell back to defaults at boot for the same reason
		// and only logged a warning. Failing the page instead of showing that
		// hides it: routing has already changed behaviour, and the operator
		// cannot see or fix the config through a screen that will not load.
		logger.Warn("serving default complexity analyzer config: %v", err)
		cfg = nil
	}
	if cfg == nil {
		defaults := complexity.DefaultAnalyzerConfig()
		SendJSON(ctx, defaults)
		return
	}
	// A suggestions block saved before they moved to model routers is not
	// served: it does nothing, and a client that saves back what it read
	// would be refused for it.
	served := *cfg
	served.Suggestions = nil
	SendJSON(ctx, served)
}

// complexityConfigSuggestionsError refuses a suggestions block on the
// complexity analyzer config: phrase suggestions are made for model routers.
const complexityConfigSuggestionsError = "phrase suggestions are set per model router (suggestions on /api/routing/model-routers/{id}), not on the complexity analyzer config"

func (h *RoutingHandler) updateComplexityAnalyzerConfig(ctx *fasthttp.RequestCtx) {
	var payload complexity.AnalyzerConfig
	decoder := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request format: multiple JSON values")
		return
	}
	if payload.Suggestions != nil {
		SendError(ctx, fasthttp.StatusBadRequest, complexityConfigSuggestionsError)
		return
	}

	normalized, err := complexity.ValidateAndNormalize(&payload)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if err := h.manager.ValidateComplexityAnalyzerConfig(ctx, normalized); err != nil {
		// An unreachable routing plugin says nothing about the submitted config, so it
		// must not be reported as a rejected payload the operator could fix by editing.
		if errors.Is(err, ErrRoutingPluginUnavailable) {
			SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	before, _ := h.configStore.GetComplexityAnalyzerConfig(ctx)
	if err := h.configStore.UpdateComplexityAnalyzerConfig(ctx, normalized); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update complexity analyzer config: %v", err))
		return
	}
	rec := lib.RecordAuditChange(ctx, "complexity_analyzer_config.updated", "complexity_analyzer_config", "complexity_analyzer_config", "Complexity analyzer config", auditComplexityConfig(before), normalized)
	if err := h.manager.ReloadComplexityAnalyzerConfig(ctx); err != nil {
		logger.Warn("failed to reload complexity analyzer config: %v", err)
		SendReloadFailure(ctx, "Complexity analyzer config updated")
		return
	}
	rec.SetAfter(normalized)
	SendJSON(ctx, normalized)
}

func (h *RoutingHandler) resetComplexityAnalyzerConfig(ctx *fasthttp.RequestCtx) {
	// Reset owns the two sections it is named for — the tier boundaries and the
	// phrase lists — and nothing else. The rest of the record is deployment
	// state configured elsewhere: the embedding provider, model, and storage
	// selection, without which classification stops entirely. Replacing the
	// whole record would turn "restore the default phrases" into "turn the
	// classifier off", which is neither what the endpoint says nor what the
	// operator confirmed.
	//
	// The section hashes ride along for the same reason they are carried over on
	// an ordinary update: they record which config.json sections have already
	// been applied. Clearing them would let config.json reapply its phrases on
	// the next boot and silently undo this reset.
	//
	// The store performs the swap: reading the record here and writing it back
	// would leave a window in which a concurrent save of the preserved sections
	// is read before the save and overwritten after it.
	before, _ := h.configStore.GetComplexityAnalyzerConfig(ctx)
	defaults := complexity.DefaultAnalyzerConfig()
	restored, err := h.configStore.ResetComplexityAnalyzerConfig(ctx, &defaults)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to reset complexity analyzer config: %v", err))
		return
	}
	rec := lib.RecordAuditChange(ctx, "complexity_analyzer_config.reset", "complexity_analyzer_config", "complexity_analyzer_config", "Complexity analyzer config", auditComplexityConfig(before), restored)
	if err := h.manager.ReloadComplexityAnalyzerConfig(ctx); err != nil {
		logger.Warn("failed to reload complexity analyzer config: %v", err)
		SendReloadFailure(ctx, "Complexity analyzer config reset")
		return
	}
	rec.SetAfter(restored)
	SendJSON(ctx, restored)
}

// auditComplexityConfig returns cfg for the audit diff, or nil when nothing was stored.
func auditComplexityConfig(cfg *complexity.AnalyzerConfig) any {
	if cfg == nil {
		return nil
	}
	return cfg
}

// getComplexitySemanticStatus returns the non-persisted readiness of semantic
// complexity routing so configuration clients can distinguish saved from ready.
func (h *RoutingHandler) getComplexitySemanticStatus(ctx *fasthttp.RequestCtx) {
	status, err := h.manager.GetComplexitySemanticStatus(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to get semantic complexity status: %v", err))
		return
	}
	response := complexityStatusResponse{
		SemanticStatusInfo:                status,
		DecisionDefaults:                  configstore.DefaultComplexityDecisionGuidance(),
		SuggestionDefaultInstructions:     suggest.DefaultInstructions(),
		SuggestionDefaultTierInstructions: suggest.DefaultTierInstructions(),
	}
	// The llm classifier state rides the same endpoint and must not be able to
	// fail the whole response.
	if llmStatus, llmErr := h.manager.GetComplexityLLMStatus(ctx); llmErr != nil {
		logger.Warn("failed to get llm complexity status: %v", llmErr)
	} else {
		response.LLM = &llmStatus
		response.LLMDefaultPrompt = complexity.DefaultLLMClassifierGuidance()
	}
	SendJSON(ctx, response)
}

// retryComplexitySemanticWarmup restarts a failed semantic warmup without
// changing the saved analyzer configuration.
func (h *RoutingHandler) retryComplexitySemanticWarmup(ctx *fasthttp.RequestCtx) {
	status, retried, err := h.manager.RetryComplexitySemanticWarmup(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to retry semantic complexity warmup: %v", err))
		return
	}
	if !retried {
		SendError(ctx, fasthttp.StatusConflict, "semantic complexity warmup can only be retried after a failure")
		return
	}
	lib.RecordAuditChange(ctx, "complexity_analyzer.warmup_retried", "complexity_analyzer", "complexity_analyzer", "Complexity analyzer", nil, map[string]any{"retried": true})
	SendJSONWithStatus(ctx, complexityStatusResponse{SemanticStatusInfo: status}, fasthttp.StatusAccepted)
}

// getRoutingRules retrieves all routing rules with optional filtering from database
func (h *RoutingHandler) getRoutingRules(ctx *fasthttp.RequestCtx) {
	// Get query parameters for filtering
	scope := string(ctx.QueryArgs().Peek("scope"))
	scopeID := string(ctx.QueryArgs().Peek("scope_id"))

	// If scope/scopeID filters are specified, use the existing non-paginated path
	if scope != "" || scopeID != "" {
		rules, err := h.configStore.GetRoutingRulesByScope(ctx, scope, scopeID)
		if err != nil {
			SendError(ctx, 500, "Failed to get routing rules")
			return
		}
		response := make([]configstoreTables.TableRoutingRule, 0, len(rules))
		for _, rule := range rules {
			response = append(response, rule)
		}
		SendJSON(ctx, map[string]interface{}{
			"rules":       response,
			"count":       len(response),
			"total_count": len(response),
			"limit":       len(response),
			"offset":      0,
		})
		return
	}

	// Check for pagination parameters
	limitStr := string(ctx.QueryArgs().Peek("limit"))
	offsetStr := string(ctx.QueryArgs().Peek("offset"))
	search := string(ctx.QueryArgs().Peek("search"))

	if limitStr != "" || offsetStr != "" || search != "" {
		// Paginated path
		params := configstore.RoutingRulesQueryParams{
			Search: search,
		}
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil {
				SendError(ctx, 400, "Invalid limit parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid limit parameter: must be non-negative")
				return
			}
			params.Limit = n
		}
		if offsetStr != "" {
			n, err := strconv.Atoi(offsetStr)
			if err != nil {
				SendError(ctx, 400, "Invalid offset parameter: must be a number")
				return
			}
			if n < 0 {
				SendError(ctx, 400, "Invalid offset parameter: must be non-negative")
				return
			}
			params.Offset = n
		}

		params.Limit, params.Offset = ClampPaginationParams(params.Limit, params.Offset)
		rules, totalCount, err := h.configStore.GetRoutingRulesPaginated(ctx, params)
		if err != nil {
			logger.Error("failed to retrieve routing rules: %v", err)
			SendError(ctx, 500, "Failed to retrieve routing rules")
			return
		}
		SendJSON(ctx, map[string]interface{}{
			"rules":       rules,
			"count":       len(rules),
			"total_count": totalCount,
			"limit":       params.Limit,
			"offset":      params.Offset,
		})
		return
	}

	// Non-paginated path: return all routing rules
	rules, err := h.configStore.GetRoutingRules(ctx)
	if err != nil {
		logger.Error("failed to retrieve routing rules: %v", err)
		SendError(ctx, 500, "Failed to retrieve routing rules")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"rules":       rules,
		"count":       len(rules),
		"total_count": len(rules),
		"limit":       len(rules),
		"offset":      0,
	})
}

// getRoutingRule retrieves a single routing rule by ID from database
func (h *RoutingHandler) getRoutingRule(ctx *fasthttp.RequestCtx) {
	ruleID := ctx.UserValue("rule_id").(string)

	rule, err := h.configStore.GetRoutingRule(ctx, ruleID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Routing rule not found")
			return
		}
		logger.Error("failed to get routing rule: %v", err)
		SendError(ctx, 500, "Failed to retrieve routing rule")
		return
	}

	SendJSON(ctx, map[string]interface{}{
		"rule": rule,
	})
}

// createRoutingRule creates a new routing rule
func (h *RoutingHandler) createRoutingRule(ctx *fasthttp.RequestCtx) {
	// Parse request body
	var req CreateRoutingRuleRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}

	// Validate required fields
	if req.Name == "" {
		SendError(ctx, 400, "name field is required")
		return
	}

	// Validate targets
	if len(req.Targets) == 0 {
		SendError(ctx, 400, "at least one target is required")
		return
	}
	if err := validateRoutingTargets(req.Targets); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	if err := validateRoutingFallbacks(req.Fallbacks); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}
	// Reject malformed CEL at write time instead of it silently failing at first evaluation.
	if err := rules.ValidateCELExpression(req.CelExpression); err != nil {
		SendError(ctx, 400, fmt.Sprintf("invalid CEL expression: %s", err.Error()))
		return
	}

	// Set defaults and normalize scope/scope_id
	scope := req.Scope
	if scope == "" {
		scope = "global"
	}

	// Validate scope value before normalization
	if err := validateRoutingScope(scope); err != nil {
		SendError(ctx, 400, err.Error())
		return
	}

	// Validate: scope_id required for non-global scopes; must be nil/empty for global
	if scope == "global" {
		req.ScopeID = nil // normalize: global rules must not have scope_id
	} else if req.ScopeID == nil || *req.ScopeID == "" {
		SendError(ctx, 400, "scope_id field is required when scope is not global")
		return
	} else if err := h.validateRoutingScopeID(ctx, scope, *req.ScopeID); err != nil {
		sendRoutingScopeIDValidationError(ctx, err)
		return
	}

	// Build targets
	ruleID := uuid.NewString()
	targets := make([]configstoreTables.TableRoutingTarget, 0, len(req.Targets))
	for _, t := range req.Targets {
		targets = append(targets, configstoreTables.TableRoutingTarget{
			Provider:      t.Provider,
			Model:         t.Model,
			KeyID:         t.KeyID,
			Weight:        t.Weight,
			TTFTTimeoutMs: nilIfZero(t.TTFTTimeoutMs),
		})
	}

	// Create routing rule
	// Handle Enabled/ChainRule: nil means use DB default (true/false), otherwise use provided value
	enabled := req.Enabled
	if enabled == nil {
		enabled = bifrost.Ptr(true)
	}
	chainRule := false // DB default
	if req.ChainRule != nil {
		chainRule = *req.ChainRule
	}
	rule := &configstoreTables.TableRoutingRule{
		ID:              ruleID,
		Name:            req.Name,
		Description:     req.Description,
		Enabled:         enabled,
		ChainRule:       chainRule,
		CelExpression:   req.CelExpression,
		Targets:         targets,
		Scope:           scope,
		ScopeID:         req.ScopeID,
		Priority:        req.Priority,
		ParsedFallbacks: req.Fallbacks,
		ParsedQuery:     req.Query,
	}

	// Create in database
	if err := h.configStore.CreateRoutingRule(ctx, rule); err != nil {
		if errors.Is(err, configstore.ErrRoutingRulePriorityTaken) {
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; use a different priority", err))
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		// A store may refuse a reference it cannot resolve for the caller with
		// ErrNotFound, and that is a bad request, not a server failure.
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		SendError(ctx, 500, fmt.Sprintf("Failed to create routing rule: %v", err))
		return
	}

	lib.RecordAuditChange(ctx, "routing_rule.created", "routing_rule", rule.ID, rule.Name, nil, rule)
	// Update in-memory store via manager callback
	if err := h.manager.ReloadRoutingRule(ctx, rule.ID); err != nil {
		logger.Error("failed to reload routing rule %s after create: %v", rule.ID, err)
		SendReloadFailure(ctx, "Routing rule created")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Routing rule created successfully",
		"rule":    rule,
	})
}

// updateRoutingRule updates an existing routing rule
func (h *RoutingHandler) updateRoutingRule(ctx *fasthttp.RequestCtx) {
	ruleID := ctx.UserValue("rule_id").(string)

	// Parse request body
	var req UpdateRoutingRuleRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, 400, "Invalid JSON")
		return
	}

	rule, err := h.configStore.GetRoutingRule(ctx, ruleID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Routing rule not found")
			return
		}
		logger.Error("failed to get routing rule: %v", err)
		SendError(ctx, 500, "Failed to retrieve routing rule")
		return
	}
	before := lib.AuditSnapshot(rule)

	// Update fields if provided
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
		// Validate only when the field is supplied, so unrelated updates (e.g. toggling
		// enabled) never start failing on a pre-existing malformed expression.
		if err := rules.ValidateCELExpression(*req.CelExpression); err != nil {
			SendError(ctx, 400, fmt.Sprintf("invalid CEL expression: %s", err.Error()))
			return
		}
		rule.CelExpression = *req.CelExpression
	}
	if req.Targets != nil {
		if len(req.Targets) == 0 {
			SendError(ctx, 400, "at least one routing target is required")
			return
		}
		if err := validateRoutingTargets(req.Targets); err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
		newTargets := make([]configstoreTables.TableRoutingTarget, 0, len(req.Targets))
		for _, t := range req.Targets {
			newTargets = append(newTargets, configstoreTables.TableRoutingTarget{
				Provider:      t.Provider,
				Model:         t.Model,
				KeyID:         t.KeyID,
				Weight:        t.Weight,
				TTFTTimeoutMs: nilIfZero(t.TTFTTimeoutMs),
			})
		}
		rule.Targets = newTargets
	}
	if req.Priority != nil {
		rule.Priority = *req.Priority
	}
	if req.Query != nil {
		rule.ParsedQuery = req.Query
	}
	if req.Fallbacks != nil {
		if err := validateRoutingFallbacks(req.Fallbacks); err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
		rule.ParsedFallbacks = req.Fallbacks
	}
	if req.Scope != nil && *req.Scope != "" {
		// Validate scope value before updating
		if err := validateRoutingScope(*req.Scope); err != nil {
			SendError(ctx, 400, err.Error())
			return
		}
		rule.Scope = *req.Scope
	}
	if req.ScopeID != nil {
		rule.ScopeID = req.ScopeID
	}

	// If scope is global, ensure scope_id is nil
	if rule.Scope == "global" {
		rule.ScopeID = nil
	} else if rule.ScopeID == nil || *rule.ScopeID == "" {
		SendError(ctx, 400, "scope_id field is required when scope is not global")
		return
	} else if req.Scope != nil || req.ScopeID != nil {
		// Only re-validate when scope or scope_id actually changed in this request;
		// avoids re-checking on every unrelated update (e.g. toggling enabled).
		if err := h.validateRoutingScopeID(ctx, rule.Scope, *rule.ScopeID); err != nil {
			sendRoutingScopeIDValidationError(ctx, err)
			return
		}
	}

	// Update in database
	if err := h.configStore.UpdateRoutingRule(ctx, rule); err != nil {
		if errors.Is(err, configstore.ErrRoutingRulePriorityTaken) {
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("%v; use a different priority", err))
			return
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		// A store may refuse a reference it cannot resolve for the caller with
		// ErrNotFound, and that is a bad request, not a server failure.
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		SendError(ctx, 500, fmt.Sprintf("Failed to update routing rule in database: %v", err))
		return
	}

	lib.RecordAuditChange(ctx, "routing_rule.updated", "routing_rule", rule.ID, rule.Name, before, rule)
	// Update in-memory store via manager callback
	if err := h.manager.ReloadRoutingRule(ctx, rule.ID); err != nil {
		logger.Error("failed to reload routing rule %s after update: %v", rule.ID, err)
		SendReloadFailure(ctx, "Routing rule updated")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Routing rule updated successfully",
		"rule":    rule,
	})
}

// refuseRoutingRuleWrite answers a create, update or delete of a routing rule. Rules no longer
// route a request, and the ones that were saved became model routers.
func (h *RoutingHandler) refuseRoutingRuleWrite(ctx *fasthttp.RequestCtx) {
	SendError(ctx, fasthttp.StatusGone, "routing rules became model routers and can no longer be changed: use /api/routing/model-routers")
}

// refuseComplexityRouterWrite answers a change to the Complexity Router settings. Nothing reads
// them any more: each model router made from a rule carries its own copy.
func (h *RoutingHandler) refuseComplexityRouterWrite(ctx *fasthttp.RequestCtx) {
	SendError(ctx, fasthttp.StatusGone, "the Complexity Router settings became part of each model router and can no longer be changed: use /api/routing/model-routers")
}

// deleteRoutingRule deletes a routing rule
func (h *RoutingHandler) deleteRoutingRule(ctx *fasthttp.RequestCtx) {
	ruleID := ctx.UserValue("rule_id").(string)

	existing, _ := h.configStore.GetRoutingRule(ctx, ruleID)
	// Delete from database
	if err := h.configStore.DeleteRoutingRule(ctx, ruleID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, 404, "Routing rule not found")
			return
		}
		logger.Error("failed to delete routing rule %s: %v", ruleID, err)
		SendError(ctx, 500, "Failed to delete routing rule from database")
		return
	}

	targetName := ruleID
	var before any
	if existing != nil {
		targetName = existing.Name
		before = existing
	}
	lib.RecordAuditChange(ctx, "routing_rule.deleted", "routing_rule", ruleID, targetName, before, nil)
	if err := h.manager.RemoveRoutingRule(ctx, ruleID); err != nil {
		logger.Error("failed to remove routing rule %s from memory after its delete: %v", ruleID, err)
		SendReloadFailure(ctx, "Routing rule deleted")
		return
	}
	SendJSON(ctx, map[string]interface{}{
		"message": "Routing rule deleted successfully",
	})
}

// complexityGenerationsResponse lists what the vector store is holding for
// semantic complexity routing.
type complexityGenerationsResponse struct {
	Generations []complexity.GenerationInfo `json:"generations"`
}

// listComplexityGenerations reports every exemplar generation in the configured
// vector store, flagging the serving one.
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
		case errors.Is(err, complexity.ErrClassifierUnavailable):
			SendError(ctx, fasthttp.StatusServiceUnavailable, err.Error())
		default:
			SendError(ctx, fasthttp.StatusServiceUnavailable, fmt.Sprintf("failed to delete complexity generation: %v", err))
		}
		return
	}
	lib.RecordAuditChange(ctx, "complexity_generation.deleted", "complexity_generation", namespace, namespace, map[string]any{"namespace": namespace}, nil)
	SendJSON(ctx, map[string]string{"status": "deleted", "namespace": namespace})
}
