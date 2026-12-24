// Package governance provides the budget evaluation and decision engine
package governance

import (
	"context"
	"fmt"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// Decision represents the result of governance evaluation
type Decision string

const (
	DecisionAllow           Decision = "allow"
	DecisionAccessNotFound  Decision = "access_not_found"
	DecisionAccessBlocked   Decision = "access_blocked"
	DecisionRateLimited     Decision = "rate_limited"
	DecisionBudgetExceeded  Decision = "budget_exceeded"
	DecisionTokenLimited    Decision = "token_limited"
	DecisionRequestLimited  Decision = "request_limited"
	DecisionModelBlocked    Decision = "model_blocked"
	DecisionProviderBlocked Decision = "provider_blocked"
	DecisionMCPToolBlocked  Decision = "mcp_tool_blocked"
	// DecisionModelLimitsUnattributable refuses a passthrough body naming models whose own limits
	// one request cannot be charged against (a mixed task array).
	DecisionModelLimitsUnattributable Decision = "model_limits_unattributable"
	// DecisionAccessUnresolved means nothing was resolved about what the request may reach, so
	// there was nothing to evaluate it against. It is a wiring fault rather than a policy
	// decision: evaluation is reached only after access has been resolved for the request.
	DecisionAccessUnresolved Decision = "access_unresolved"
	// DecisionAgentBlocked reports that the settled grant has no Agent Gateway permit
	// for the requested agent. It is the A2A analogue of DecisionMCPToolBlocked.
	DecisionAgentBlocked Decision = "agent_blocked"
	// DecisionRelayBlocked refuses a relay the caller holds no grant for.
	DecisionRelayBlocked Decision = "relay_blocked"
)

// EvaluationRequest contains the context for evaluating a request
type EvaluationRequest struct {
	RequestType schemas.RequestType   `json:"request_type"`
	Provider    schemas.ModelProvider `json:"provider"`
	Model       string                `json:"model"`
	// OpaqueBatchInput marks a batch create whose work is an uploaded file or blob rather than
	// inline requests, so the models it will run are not visible to governance.
	OpaqueBatchInput bool `json:"opaque_batch_input,omitempty"`
	// ModelUnseen marks a passthrough request that names no model anywhere governance can read:
	// not on the request and not in its body.
	ModelUnseen bool `json:"model_unseen,omitempty"`
	// LiteralModel marks a model checked as written, never widened by a key alias.
	LiteralModel bool `json:"literal_model,omitempty"`
}

// EvaluationResult is a governance verdict: whether the request may proceed, and why not when it
// may not.
//
// The reason is the whole of the answer. Earlier versions also carried the rate limit, the budgets
// and the usage that produced the verdict, which nothing ever read: a caller that is refused needs
// to be told what refused it, and one that is allowed needs nothing at all.
type EvaluationResult struct {
	Decision Decision `json:"decision"`
	Reason   string   `json:"reason"`
}

// BudgetResolver provides decision logic for the new hierarchical governance system
type BudgetResolver struct {
	store        GovernanceStore
	logger       schemas.Logger
	modelCatalog *modelcatalog.ModelCatalog
	live         *livestore.Store
}

// NewBudgetResolver creates a new budget-based governance resolver
func NewBudgetResolver(store GovernanceStore, modelCatalog *modelcatalog.ModelCatalog, live *livestore.Store, logger schemas.Logger) (*BudgetResolver, error) {
	if live == nil {
		return nil, fmt.Errorf("budget resolver: %w", livestore.ErrNoLiveStore)
	}
	return &BudgetResolver{
		store:        store,
		logger:       logger,
		modelCatalog: modelCatalog,
		live:         live,
	}, nil
}

// evaluateAccess applies what a request may reach: the provider gate, the model gate, and the
// provider-key restriction its grants imply. Every request goes through it, whatever granted the
// access (a virtual key, or whatever else the store answers for), so nothing can be reached
// through one kind of authentication that another would refuse.
//
// It reads nothing about the credential the request presented. Which of them granted the access, and
// whether one that resolved to nothing should be refused, are settled before this; see the funnel's
// identity step, which asks what was presented.
func (r *BudgetResolver) evaluateAccess(ctx *schemas.BifrostContext, evaluationRequest *EvaluationRequest, access schemas.Access) *EvaluationResult {
	// No access at all is a request nothing granted anything: it presented nothing, or what it
	// presented resolved to nothing, and the funnel has refused the second before this. What is left
	// is unrestricted, and an allowlist there is none of cannot deny anything.
	if access == nil {
		return &EvaluationResult{
			Decision: DecisionAllow,
			Reason:   "No permits resolved for this request, skipping access checks",
		}
	}

	// Requests that are evaluated but never routed set this flag. Their provider is
	// whatever upstream the caller was already talking to, not a provider an operator
	// picked, so the provider allowlist carries no meaning for them.
	skipProviderCheck := bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipProviderCheck)

	requestType, provider, model := evaluationRequest.RequestType, evaluationRequest.Provider, evaluationRequest.Model

	// A caller with no provider config for this provider also has no model allowlist for it,
	// since allowed models hang off a provider config. When the provider gate is skipped the
	// model gate has nothing left to check against, so it is skipped with it. A provider the
	// caller does configure keeps its model allowlist.
	providerUnconfigured := skipProviderCheck && !access.IsProviderAllowed(string(provider))
	if !skipProviderCheck && evaluationRequest.RequestType != schemas.MCPToolExecutionRequest && requestType != schemas.RelayRequest && requestType != schemas.ListModelsRequest && !access.IsProviderAllowed(string(provider)) {
		return &EvaluationResult{
			Decision: DecisionProviderBlocked,
			Reason:   denialReason(fmt.Sprintf("Provider '%s' is not allowed", provider), access.DeniedPermitsForModel(string(provider), "")),
		}
	}
	// Most request types always carry a model and are always checked. Passthrough forwards raw
	// provider routes where a model may or may not be resolvable for some request types. Video
	// edit's model is itself optional (e.g. OpenAI infers it from the source video ID), so it is
	// checked only when the caller actually supplied one, same as passthrough.
	// Requests that are evaluated but never routed set the skip-model-check flag on the
	// context. Their model is whatever upstream model the caller was already talking to,
	// not a model an operator granted this key, so the allowlist carries no meaning for
	// them. This is separate from skipProviderCheck: a provider the key does configure
	// still carries a model allowlist that would deny the request one step later.
	skipModelCheck := bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipModelCheck)
	checkModelIfPresent := IsModelCheckedWhenPresent(requestType)
	// A batch defined by an uploaded file or blob names its models only inside that input, which
	// governance never reads. An access permitting every model of the provider loses nothing by
	// that. One that restricts models would have the restriction silently skipped, so it is held
	// to what the provider actually binds: where the batch job runs the model named on the request
	// (Gemini, Vertex, Bedrock), that model has to be present, and the allowlist below checks it;
	// where the batch API ignores the request's model and runs whatever the rows name (OpenAI,
	// Azure), no hint can stand in for the rows, so the access has to permit every model of the
	// provider. A custom provider is held to what its base provider binds. Inline batches are not
	// opaque: PreLLMHook evaluates each item's model first.
	if requestType == schemas.BatchCreateRequest && evaluationRequest.OpaqueBatchInput && !skipModelCheck && !providerUnconfigured && !access.AllowsEveryModel(string(provider)) {
		if !batchModelBoundByProvider(provider, r.live) {
			return &EvaluationResult{
				Decision: DecisionModelBlocked,
				Reason:   denialReason(fmt.Sprintf("File-based batch creation on provider '%s' requires an access that allows every model of the provider: its batch API runs the models named inside the uploaded input, not the model on the request", provider), access.DeniedPermitsForModel(string(provider), "")),
			}
		}
		if model == "" {
			return &EvaluationResult{
				Decision: DecisionModelBlocked,
				Reason:   denialReason(fmt.Sprintf("Batch creation on provider '%s' requires a model: this access restricts models, and a file-based batch names none on the request", provider), access.DeniedPermitsForModel(string(provider), "")),
			}
		}
	}
	// A passthrough body is forwarded as the provider reads it. The models it names are evaluated
	// one by one before this pass (PreLLMHook reads them from the body), so a request that names
	// none anywhere leaves a model restriction with nothing to check. It is refused rather than
	// skipped, since the provider will still run some model: its default, or one named in a shape
	// governance does not read.
	if (requestType == schemas.PassthroughRequest || requestType == schemas.PassthroughStreamRequest) && evaluationRequest.ModelUnseen && !skipModelCheck && !providerUnconfigured && !access.AllowsEveryModel(string(provider)) {
		return &EvaluationResult{
			Decision: DecisionModelBlocked,
			Reason:   denialReason(fmt.Sprintf("Passthrough on provider '%s' requires a model: this access restricts models, and the request names none that can be checked", provider), access.DeniedPermitsForModel(string(provider), "")),
		}
	}
	if !skipModelCheck && !providerUnconfigured && (IsModelRequiredForRequest(requestType) || (checkModelIfPresent && model != "")) {
		// A batch item's model, and any request whose credential bypasses key selection (a direct
		// key, or a bearer that is the credential itself), reaches the provider as written: no key
		// alias is resolved for it, so it is held to its literal name.
		modelAccess := access
		if evaluationRequest.LiteralModel || hasDirectKeyAuth(ctx) || bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipKeySelection) {
			modelAccess = r.literalAccess(access)
		}
		if !modelAccess.IsModelAllowed(string(provider), model) {
			return &EvaluationResult{
				Decision: DecisionModelBlocked,
				Reason:   denialReason(fmt.Sprintf("Model '%s' is not allowed", model), modelAccess.DeniedPermitsForModel(string(provider), model)),
			}
		}
	}

	// Publish the provider keys the request may use, when its access restricts them at all.
	// Downstream key selection consumes plain key ids, so it never has to know what a permit is.
	if keyIDs, restricted := access.KeysForModel(string(provider), model); restricted {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys, keyIDs)
	}

	return &EvaluationResult{
		Decision: DecisionAllow,
		Reason:   "Request allowed by the permits it carries",
	}
}

// evaluateLimits decides whether a request can be afforded: one check over every limit that covers
// this attempt, whoever owns it.
//
// The limits were settled on the request's grant once this attempt's provider and model were known,
// whoever owns them, and are treated identically here. Neither the gathering nor the check asks
// what kind of owner is paying, which is what lets a deployment add one by answering with a
// different permit.
func (r *BudgetResolver) evaluateLimits(ctx *schemas.BifrostContext, evaluationRequest *EvaluationRequest, limits schemas.Limits) *EvaluationResult {
	if spendingChecksSkipped(ctx) {
		return &EvaluationResult{
			Decision: DecisionAllow,
			Reason:   "Request allowed by governance policy (spending checks skipped)",
		}
	}

	// Everything the request answers to, with nothing filtered out. The limits were settled on the
	// grant once the attempt's provider and model were known, and this reads that one list. A caller
	// that reaches the check without having settled them is still subject to the deployment's own,
	// so those are gathered here for it.
	//
	// No filtering by owner kind, which is what makes an owner this package has never heard of
	// enforced by construction rather than by being registered somewhere. Which credential a request
	// is governed as is settled before governance sees it, by whoever resolves its access.
	var held GatheredLimits
	if limits != nil {
		held = GatheredLimits{Budgets: limits.Budgets(), RateLimits: limits.RateLimits(), Limits: limits.Limits()}
	} else {
		held.Add(r.store.GlobalProviderLimits(ctx, evaluationRequest.Provider))
		held.Add(r.store.GlobalModelLimits(ctx, evaluationRequest.Provider, evaluationRequest.Model))
	}

	decision, err := CheckGatheredLimits(ctx, r.store, held)
	if err != nil || decision != DecisionAllow {
		spent := "Rate limit"
		if isBudgetViolation(decision) {
			spent = "Budget"
		}
		return &EvaluationResult{
			Decision: decision,
			Reason:   fmt.Sprintf("%s exceeded: %s", spent, reasonFromErr(err, decision)),
		}
	}

	return &EvaluationResult{
		Decision: DecisionAllow,
		Reason:   "Request allowed by governance policy (spending checks passed)",
	}
}

// GatheredLimits is what an attempt, or one of its payers, answers to: its budgets, its rate limits and its
// limits with windows, each list in the order refusals report in. Gather with Add, which also keeps the
// order between the lists.
type GatheredLimits struct {
	Budgets, RateLimits, Limits []schemas.Limit

	places int // how many places of the order the lists fill
}

// Add appends limits gathered after the ones already held: it numbers their places on from there, keeping
// the order they have among themselves. It writes to the slices it is given, so they must be the caller's own.
func (g *GatheredLimits) Add(budgets, rateLimits, limits []schemas.Limit) {
	next := g.places
	for _, list := range [...][]schemas.Limit{budgets, rateLimits, limits} {
		for i := range list {
			list[i].Place += next
			g.places = max(g.places, list[i].Place+1)
		}
	}
	g.Budgets = append(g.Budgets, budgets...)
	g.RateLimits = append(g.RateLimits, rateLimits...)
	g.Limits = append(g.Limits, limits...)
}

// at returns the limits held at one place of the order.
func (g GatheredLimits) at(place int) GatheredLimits {
	only := func(list []schemas.Limit) []schemas.Limit {
		var out []schemas.Limit
		for _, limit := range list {
			if limit.Place == place {
				out = append(out, limit)
			}
		}
		return out
	}
	return GatheredLimits{Budgets: only(g.Budgets), RateLimits: only(g.RateLimits), Limits: only(g.Limits)}
}

// lastPlace returns the highest place any limit is held at.
func (g GatheredLimits) lastPlace() int {
	last := 0
	for _, list := range [...][]schemas.Limit{g.Budgets, g.RateLimits, g.Limits} {
		for _, limit := range list {
			last = max(last, limit.Place)
		}
	}
	return last
}

// CheckGatheredLimits reports whether every one of these limits admits a request now, by store's checks. A
// refusal names the first spent limit in the order of their places, whichever list it is in; only a refused
// request pays for finding it.
func CheckGatheredLimits(ctx context.Context, store GovernanceStore, held GatheredLimits) (Decision, error) {
	decision, err := checkLists(ctx, store, held)
	if err == nil && decision == DecisionAllow {
		return decision, nil
	}
	if len(held.Limits) == 0 || len(held.Budgets)+len(held.RateLimits) == 0 {
		return decision, err // each cap was looked for in one list, which is in order
	}
	// One list was read after the other, so a limit of another list that comes earlier may be spent too. Each
	// place is checked again for a cap of the same kind: tokens and requests, or cost.
	for place := range held.lastPlace() + 1 {
		first, firstErr := checkLists(ctx, store, held.at(place))
		if first != DecisionAllow && isBudgetViolation(first) == isBudgetViolation(decision) {
			return first, firstErr
		}
	}
	return decision, err // none is found any more when a reset freed the limit in between
}

// checkLists checks one list of limits after the other and returns the first refusal.
//
// Rate limits come before budgets: a rate limit refuses a request that would otherwise have been
// affordable, and reporting the cheaper refusal first keeps the message stable for a caller that is both
// throttled and out of money. The limits with windows follow the same order, their token and request caps
// with the rate limits and their cost caps with the budgets. One check reads both, so a spent cost cap it
// reports waits for the budgets.
func checkLists(ctx context.Context, store GovernanceStore, held GatheredLimits) (Decision, error) {
	if decision, err := store.CheckRateLimits(ctx, held.RateLimits, nil, nil); err != nil || isRateLimitViolation(decision) {
		return decision, err
	}
	windowDecision, windowErr := store.CheckLimits(ctx, held.Limits, nil)
	if !isBudgetViolation(windowDecision) && (windowErr != nil || windowDecision != DecisionAllow) {
		return windowDecision, windowErr
	}
	if decision, err := store.CheckBudgets(ctx, held.Budgets, nil); err != nil || isBudgetViolation(decision) {
		return decision, err
	}
	return windowDecision, windowErr
}

// untrackedOwnerKinds are the kinds still billed when a caller has asked for its owners' usage not
// to be counted: what the deployment imposes, and what the user who made the request answers to
// directly. Access-profile-derived limits are deliberately NOT here: a user can hold several access
// profiles at once, each granting different restrictions, so no access-profile-derived limit is
// unconditionally "the user's own money" the way a limit assigned straight to the user is — those
// are scoped limits like a virtual key's or a project's, and respect the caller's request not to be
// counted the same way those do. LimitOwnerUserModelConfig has no such ambiguity: it is always the
// user's own money, so it stays billed regardless of what the caller asked to skip.
//
// This names what to keep rather than what to drop, because the set it names is closed and belongs
// to this package, while what an owner funds is open: a kind nobody here has heard of is an owner's,
// and leaving it out is exactly what the caller asked for. Note this filters only who gets billed,
// never who gets checked: everything on the grant is enforced, so asking for usage not to be counted
// cannot buy a request past a limit it could not otherwise afford.
var untrackedOwnerKinds = []grant.LimitOwnerKind{
	grant.LimitOwnerProvider,
	grant.LimitOwnerModelConfig,
	grant.LimitOwnerUserModelConfig,
}

// spendingChecksSkipped reports whether this request was told not to be checked against anything it
// answers to. Read-only metadata calls set it: they spend nothing, so there is nothing to afford.
func spendingChecksSkipped(ctx *schemas.BifrostContext) bool {
	return bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipBudgetAndRateLimits)
}

// denialReason is what the caller is told when a request is refused: what was refused, and, when
// there are named permits in the way, which of their permits refused it. A caller holding several
// permits that all refused is told so, since fixing any one of them would not have helped.
func denialReason(refusal string, denying []schemas.Permit) string {
	var named []string
	kind := ""
	for _, permit := range denying {
		if permit == nil || permit.Name() == "" {
			continue
		}
		named = append(named, fmt.Sprintf("'%s'", permit.Name()))
		if kind == "" {
			kind = grant.PermitType(permit.Type()).PrettyString()
		}
	}
	if len(named) == 0 {
		return refusal
	}
	if len(named) > 1 {
		return fmt.Sprintf("%s for %ss %s", refusal, kind, strings.Join(named, ", "))
	}
	return fmt.Sprintf("%s for %s %s", refusal, kind, named[0])
}

// isRateLimitViolation returns true if the decision indicates a rate limit violation
func isRateLimitViolation(decision Decision) bool {
	return decision == DecisionRateLimited || decision == DecisionTokenLimited || decision == DecisionRequestLimited
}

// isBudgetViolation returns true if the decision indicates a budget violation.
func isBudgetViolation(decision Decision) bool {
	return decision == DecisionBudgetExceeded
}

// reasonFromErr yields a non-nil-safe reason string. When the store returns a
// non-allow decision without an accompanying error, err.Error() would panic —
// fall back to a generic phrase that still names the decision.
func reasonFromErr(err error, decision Decision) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("policy violation (%s)", decision)
}

// literalAccess is access matched without key aliases, for a model that reaches the provider as
// written. See literalAccessFor.
func (r *BudgetResolver) literalAccess(access schemas.Access) schemas.Access {
	return literalAccessFor(access, r.modelCatalog, r.live)
}

// literalAccessFor rebuilds access without the alias-target source, so a blacklist on a model the name
// would become through a key alias does not refuse a name that is never resolved. The matcher resolves
// the provider's configuration as GovernancePlugin.modelMatcher does, so the custom-provider exemption
// still applies, but passes no keys: key aliases are the only thing IsModelAllowedForProvider reads
// them for. Without a catalog names match as written. Admission and limit settlement both use it, so
// a literal request answers to the permits that admitted it.
func literalAccessFor(access schemas.Access, catalog *modelcatalog.ModelCatalog, live *livestore.Store) schemas.Access {
	if access == nil {
		return nil
	}
	var matcher grant.ModelMatcher
	if catalog != nil {
		matcher = func(provider, model string, allowed []string) bool {
			var providerConfig *configstore.ProviderConfig
			if stored, ok := live.Collections.Providers.Get(provider); ok {
				config := stored.Config
				providerConfig = &config
			}
			// No keys: with none, no alias can widen the match.
			return catalog.IsModelAllowedForProvider(schemas.ModelProvider(provider), model, providerConfig, nil, schemas.WhiteList(allowed))
		}
	}
	// A copy of the access itself keeps every permit and level; Bases is only the granting level, so
	// rebuilding from it would drop the levels that cap the access.
	if full, ok := access.(*grant.Access); ok {
		return full.WithModelMatcher(matcher)
	}
	return grant.NewAccess(access.Bases(), grant.CompositionMode(access.LevelMode()), access.Scoping(), grant.CompositionMode(access.Mode()), matcher)
}
