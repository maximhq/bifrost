package rules

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/routing"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
)

// DefaultChainMaxDepth is the default maximum depth for routing rule chain evaluation.
const DefaultChainMaxDepth = 10

// ScopeLevel represents a level in the scope precedence hierarchy
type ScopeLevel struct {
	ScopeName string // "virtual_key", "team", "customer", or "global"
	ScopeID   string // empty string for global scope
}

// Decision is the output of routing rule evaluation
// Represents which provider/model to route to and fallback chain
type Decision struct {
	Provider        string                              // Primary provider (e.g., "openai", "azure")
	Model           string                              // Model to use (or empty to use original)
	KeyID           string                              // Optional: pin a specific API key by UUID ("" = no pin)
	Fallbacks       []configstoreTables.RoutingFallback // Fallback chain, each optionally pinning a provider key
	TTFTTimeout     time.Duration                       // TTFT deadline for streaming attempts (0 = none); comes from the selected target
	MatchedRuleID   string                              // ID of the rule that matched
	MatchedRuleName string                              // Name of the rule that matched
}

// targetTTFTTimeout converts a target's ttft_timeout_ms into a duration; unset or
// non-positive means no deadline.
func targetTTFTTimeout(target configstoreTables.TableRoutingTarget) time.Duration {
	if target.TTFTTimeoutMs == nil || *target.TTFTTimeoutMs <= 0 {
		return 0
	}
	return time.Duration(*target.TTFTTimeoutMs) * time.Millisecond
}

// GovernanceScope is who a request is governed as: the identifiers the access it carries was resolved
// under, stamped on the context at that moment. Rules match on them as scopes and read them as variables.
//
// Identifiers rather than the credential row they came from. A rule asks which key, team or customer a
// request belongs to, never anything else about them, and a request granted access by something other
// than a key has those answers too, which a credential row could not have supplied.
//
// An empty field means the request has no such scope, which is what a rule scoped to one must not match.
type GovernanceScope struct {
	VirtualKeyID   string
	VirtualKeyName string
	UserID         string
	TeamID         string
	TeamName       string
	TeamIDs        []string // every team the request is attributed to; TeamID is the primary one
	CustomerID     string
	CustomerName   string
	CustomerIDs    []string // every customer the request is attributed to; CustomerID is the primary one
}

// EvaluationContext holds all data needed for routing rule evaluation
type EvaluationContext struct {
	Scope                    GovernanceScope                      // who the request is governed as
	Provider                 schemas.ModelProvider                // Current provider
	Model                    string                               // Current model
	RequestType              string                               // Request type (e.g., "chat_completion", "embedding"); streaming requests carry a distinct "_stream" suffix (e.g., "chat_completion_stream")
	Fallbacks                []configstoreTables.RoutingFallback  // Fallback chain, each optionally pinning a provider key
	Headers                  map[string]string                    // Request headers for dynamic routing
	QueryParams              map[string]string                    // Query parameters for dynamic routing
	BudgetAndRateLimitStatus *governance.BudgetAndRateLimitStatus // Budget and rate limit status by provider/model
	ComputeComplexity        func() *complexity.ComplexityResult  // Lazy complexity computation; called at most once when a rule references "complexity_tier"
}

// GovernanceStore is the slice of governance state routing rules read: the virtual key
// behind the request (for the scope chain and the vk/team/customer CEL variables) and the
// live budget/rate-limit usage that budget_used, tokens_used and request expose.
//
// It is required. Rules can address budgets, rate limits and the virtual key hierarchy, so
// evaluating them against a missing governance store would silently answer those variables
// with zero values instead of real usage.
type GovernanceStore interface {
	GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *governance.BudgetAndRateLimitStatus
}

type Engine struct {
	rules      *Store
	governance GovernanceStore
	logger     schemas.Logger
}

// NewEngine creates a new Engine.
func NewEngine(rules *Store, governanceStore GovernanceStore, logger schemas.Logger) (*Engine, error) {
	if rules == nil {
		return nil, fmt.Errorf("rule store cannot be nil")
	}
	if governanceStore == nil {
		return nil, fmt.Errorf("governance store cannot be nil")
	}
	if logger == nil {
		return nil, fmt.Errorf("logger cannot be nil")
	}
	settings := rules.LiveStore().Singletons.ClientSettings.Get()
	if settings == nil {
		return nil, fmt.Errorf("routing engine: %w", livestore.ErrNoClientSettings)
	}
	if settings.RoutingChainMaxDepth <= 0 {
		return nil, fmt.Errorf("the routing chain max depth must be greater than 0")
	}

	return &Engine{
		rules:      rules,
		governance: governanceStore,
		logger:     logger,
	}, nil
}

// EvaluateRoutingRules evaluates routing rules for a given context and returns a routing decision.
// Implements scope precedence: VirtualKey > Team > Customer > Global (first-match-wins within each iteration).
// When a matched rule has chain_rule=true, the resolved provider/model is fed back into the evaluator
// and the full scope chain is re-evaluated with the updated context. This repeats until:
//  1. No rule matches the current context
//  2. A terminal rule matches (chain_rule=false, the default)
//  3. Every chain-rule that could match has already fired once (all candidates exhausted)
//  4. The chain exceeds the max depth in the client settings (RoutingChainMaxDepth)
func (re *Engine) EvaluateRoutingRules(ctx *schemas.BifrostContext, routingCtx *EvaluationContext) (*Decision, error) {
	if routingCtx == nil {
		return nil, fmt.Errorf("routing context cannot be nil")
	}

	re.logger.Debug("[Engine] Starting rule evaluation for provider=%s, model=%s", routingCtx.Provider, routingCtx.Model)

	// Mutable provider/model that advances through the chain; all other context fields are immutable.
	currentProvider := routingCtx.Provider
	currentModel := routingCtx.Model

	// Track which rule IDs have already fired to prevent a rule from matching more than once per chain.
	// This allows a self-looping rule (target == current state) to fire once and then let subsequent
	// rules in the chain run, rather than halting with a cycle error.
	visitedRuleIDs := map[string]struct{}{}

	// Build scope chain once — it's based on the immutable VirtualKey and user
	// identity and won't change across chain steps.
	scopeChain := buildScopeChain(routingCtx.Scope)

	// Cache rules per scope upfront to avoid redundant store lookups when rules chain
	// and we re-evaluate the scope hierarchy on subsequent steps.
	rulesPerScope := make(map[ScopeLevel][]*configstoreTables.TableRoutingRule, len(scopeChain))
	for _, scope := range scopeChain {
		rules := re.rules.GetScopedRules(ctx, scope.ScopeName, scope.ScopeID)
		if len(rules) == 0 {
			continue
		}
		re.logger.Debug("[Engine] Loaded %d rules for scope=%s, scopeID=%s", len(rules), scope.ScopeName, scope.ScopeID)
		rulesPerScope[scope] = rules
	}

	if len(rulesPerScope) == 0 {
		re.logger.Debug("[Engine] No routing rules found for any scope, skipping evaluation")
		return nil, nil
	}

	ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo,
		fmt.Sprintf("Evaluating routing rules for model=%s, provider=%s, requestType=%s", routingCtx.Model, routingCtx.Provider, routingCtx.RequestType))
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Scope chain: %v", scopeChainToStrings(scopeChain)))

	var finalDecision *Decision
	var complexityResult *complexity.ComplexityResult
	ComputeComplexity := routingCtx.ComputeComplexity

	for chainStep := 0; ; chainStep++ {
		// TERMINATION 4: Chain exceeded configured max depth.
		maxDepth := re.rules.LiveStore().Singletons.ClientSettings.Get().RoutingChainMaxDepth
		if chainStep >= maxDepth {
			re.logger.Warn("[Engine] Routing rule chain exceeded max depth (%d), stopping", maxDepth)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelWarn, fmt.Sprintf("Chain exceeded max depth (%d) at step %d, stopping. Final resolved: provider=%s, model=%s", maxDepth, chainStep, currentProvider, currentModel))
			break
		}

		if chainStep > 0 {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Chain step %d: re-evaluating with provider=%s, model=%s", chainStep, currentProvider, currentModel))
		}

		// Build CEL variables for the current chain step's provider/model.
		iterCtx := *routingCtx
		iterCtx.Provider = currentProvider
		iterCtx.Model = currentModel
		// Refresh budget/rate-limit status for the current provider/model so chained
		// rules that test budget_used, tokens_used, or request see fresh data.
		iterCtx.BudgetAndRateLimitStatus = re.governance.GetBudgetAndRateLimitStatus(ctx, currentProvider, currentModel, nil, nil, nil)

		variables, err := extractRoutingVariables(&iterCtx)
		if err != nil {
			re.logger.Error("[Engine] Failed to extract routing variables: %v", err)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelError, fmt.Sprintf("Failed to extract routing variables: %v", err))
			return nil, fmt.Errorf("failed to extract routing variables: %w", err)
		}
		if complexityResult != nil {
			variables["complexity_tier"] = complexityResult.Tier
		}

		re.logger.Debug("[Engine] Chain Step: %d", chainStep)

		var stepDecision *Decision
		var matchedRule *configstoreTables.TableRoutingRule
		var matchedTargetWeight float64

	outerLoop:
		for _, scope := range scopeChain {
			rules, ok := rulesPerScope[scope]
			if !ok {
				continue
			}
			re.logger.Debug("[Engine] Evaluating scope=%s, scopeID=%s, ruleCount=%d", scope.ScopeName, scope.ScopeID, len(rules))

			ruleNames := make([]string, 0, len(rules))
			for _, r := range rules {
				ruleNames = append(ruleNames, r.Name)
			}

			ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Evaluating scope %s: %d rules [%s]", scope.ScopeName, len(rules), strings.Join(ruleNames, ", ")))

			for _, rule := range rules {
				if _, fired := visitedRuleIDs[rule.ID]; fired {
					re.logger.Debug("[Engine] Skipping rule %s (already fired this chain)", rule.Name)
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Rule '%s' skipped: already fired in this chain", rule.Name))
					continue
				}
				re.logger.Debug("[Engine] Evaluating rule: name=%s, expression=%s", rule.Name, rule.CelExpression)

				compiled, err := re.rules.compile(rule)
				if err != nil {
					re.logger.Warn("[Engine] Failed to compile rule %s: %v", rule.Name, err)
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelError, fmt.Sprintf("Rule '%s' skipped: compile error: %v", rule.Name, err))
					continue
				}

				// Lazy complexity: compute only when the rule's outcome depends on complexity and it hasn't been computed yet
				program, referencesComplexity := compiled.program, compiled.referencesComplexity
				if complexityResult == nil && ComputeComplexity != nil && referencesComplexity && celOutcomeDependsOn(program, variables, "complexity_tier") {
					complexityResult = ComputeComplexity()
					ComputeComplexity = nil // compute at most once
					if complexityResult != nil {
						variables["complexity_tier"] = complexityResult.Tier
					}
				}

				var unknowns []*cel.AttributePatternType
				if referencesComplexity && complexityResult == nil {
					unknowns = append(unknowns, cel.AttributePattern("complexity_tier"))
				}

				matched, err := evaluateCELExpression(program, variables, unknowns...)
				if err != nil {
					re.logger.Warn("[Engine] Failed to evaluate rule %s: %v", rule.Name, err)
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelError, fmt.Sprintf("Rule '%s' skipped: eval error: %v", rule.Name, err))
					continue
				}

				re.logger.Debug("[Engine] Rule %s evaluation result: matched=%v", rule.Name, matched)

				if !matched {
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo,
						fmt.Sprintf("Rule '%s' [%s] → no match (%s)", rule.Name, rule.CelExpression, buildNoMatchContext(rule.CelExpression, variables)))
					continue
				}

				target, ok := selectRuleTarget(ctx, rule)
				if !ok {
					re.logger.Debug("[Engine] Rule %s matched but has no valid targets (empty list or all-negative weights), skipping — note: all-zero weights use uniform selection and would not reach here", rule.Name)
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelError, fmt.Sprintf("Rule '%s' [%s] → matched but no valid targets (empty or all-negative weights), skipping", rule.Name, rule.CelExpression))
					continue
				}

				provider := string(currentProvider)
				if target.Provider != nil && *target.Provider != "" {
					provider = *target.Provider
				}

				model := currentModel
				if target.Model != nil && *target.Model != "" {
					model = *target.Model
				}

				keyID := ""
				if target.KeyID != nil {
					keyID = *target.KeyID
				}

				stepDecision = &Decision{
					Provider:        provider,
					Model:           model,
					KeyID:           keyID,
					Fallbacks:       rule.ParsedFallbacks,
					TTFTTimeout:     targetTTFTTimeout(target),
					MatchedRuleID:   rule.ID,
					MatchedRuleName: rule.Name,
				}
				matchedRule = rule
				matchedTargetWeight = target.Weight
				break outerLoop
			}
		}

		// TERMINATION 1: No rule matched this iteration.
		if stepDecision == nil {
			break
		}

		// Accumulate: last match wins for all fields.
		finalDecision = stepDecision
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRoutingRuleID, stepDecision.MatchedRuleID)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRoutingRuleName, stepDecision.MatchedRuleName)

		ttftSuffix := ""
		if stepDecision.TTFTTimeout > 0 {
			ttftSuffix = fmt.Sprintf(", ttft_timeout=%s", stepDecision.TTFTTimeout)
		}
		chainSuffix := ""
		if matchedRule.ChainRule {
			chainSuffix = " [chain_rule=true, continuing]"
		}
		re.logger.Debug("[Engine] Rule matched! Selected target (weight=%.2f): provider=%s, model=%s, fallbacks=%v%s", matchedTargetWeight, stepDecision.Provider, stepDecision.Model, configstoreTables.RoutingFallbackStrings(stepDecision.Fallbacks), chainSuffix)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Rule '%s' [%s] → matched, selected target (weight=%.2f): provider=%s, model=%s, fallbacks=%v%s%s", matchedRule.Name, matchedRule.CelExpression, matchedTargetWeight, stepDecision.Provider, stepDecision.Model, configstoreTables.RoutingFallbackStrings(stepDecision.Fallbacks), ttftSuffix, chainSuffix))

		// TERMINATION 2: Rule is terminal (chain_rule=false, the default).
		if !matchedRule.ChainRule {
			break
		}

		// Mark this chain-rule as fired; it will be skipped in all subsequent chain steps.
		visitedRuleIDs[matchedRule.ID] = struct{}{}

		// Advance context for next chain iteration.
		currentProvider = schemas.ModelProvider(stepDecision.Provider)
		currentModel = stepDecision.Model
	}

	if finalDecision == nil {
		re.logger.Debug("[Engine] No routing rule matched, using default routing")
	}
	return finalDecision, nil
}

// stickyRouteStateKind names sticky target selection among the kinds of per-session state, so its
// key is scoped the way every other piece of session state is (bifrost.SessionStateKey).
const stickyRouteStateKind = "sticky-route"

// selectRuleTarget picks the target a matched rule routes to. A rule with sticky_sessions set
// gives every request of one session the same target; any other request, and one that carries
// no session or has switched session affinity off, keeps the per-request weighted random draw.
//
// The session is keyed with bifrost.SessionStateKey: by session id, virtual key and user, so the
// same session id from two callers is two sessions, plus the rule id, so a chain of sticky rules
// picks independently. Stickiness here is what lets core's session affinity hold: affinity keeps
// a session on the route that last served it only while the routing chain still offers that
// route, and a fresh random draw on every turn keeps handing it a chain without it.
func selectRuleTarget(ctx *schemas.BifrostContext, rule *configstoreTables.TableRoutingRule) (configstoreTables.TableRoutingTarget, bool) {
	if rule.StickySessions && schemas.IsSessionAffinityActive(ctx) {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineRoutingRule, schemas.LogLevelInfo, fmt.Sprintf("Rule '%s' has sticky_sessions, so the target is chosen from the session", rule.Name))
		return selectStickyWeightedTarget(rule.Targets, bifrost.SessionStateKey(ctx, stickyRouteStateKind, rule.ID))
	}
	return selectWeightedTarget(rule.Targets)
}

// selectStickyWeightedTarget picks one target for stickyKey with weighted rendezvous hashing:
// every target scores weight / -ln(u), where u is a uniform value hashed from the key and the
// target's identity, and the highest score wins. The same key always gets the same target,
// across many keys each target's share follows its weight, the order of targets does not
// matter, and removing a target moves only the keys that were on it.
//
// Weight handling matches selectWeightedTarget: negative weights are filtered out, a zero
// weight is never chosen while another target has weight, and all-zero weights are uniform.
func selectStickyWeightedTarget(targets []configstoreTables.TableRoutingTarget, stickyKey string) (configstoreTables.TableRoutingTarget, bool) {
	total := 0.0
	valid := 0
	for _, t := range targets {
		if t.Weight >= 0 {
			total += t.Weight
			valid++
		}
	}
	if valid == 0 {
		return configstoreTables.TableRoutingTarget{}, false
	}

	var best configstoreTables.TableRoutingTarget
	bestScore, bestIdentity, found := 0.0, "", false
	for _, t := range targets {
		if !(t.Weight >= 0) {
			continue // negative or NaN: invalid, as in the first pass
		}
		weight := t.Weight
		if total == 0 && weight == 0 {
			weight = 1 // all-zero weights: every valid target counts the same
		}
		if weight == 0 {
			continue
		}
		identity := routingTargetIdentity(t)
		score := weight / -math.Log(stickyHashUnit(stickyKey, identity))
		// Ties are broken by identity so the result never depends on target order.
		if !found || score > bestScore || (score == bestScore && identity < bestIdentity) {
			best, bestScore, bestIdentity, found = t, score, identity, true
		}
	}
	return best, found
}

// routingTargetIdentity names a target by the fields its unique index covers.
func routingTargetIdentity(t configstoreTables.TableRoutingTarget) string {
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return deref(t.Provider) + "\x00" + deref(t.Model) + "\x00" + deref(t.KeyID)
}

// stickyHashUnit maps a key and a target identity to a value uniform in the open interval (0, 1).
func stickyHashUnit(stickyKey, identity string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(stickyKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(identity))
	// FNV-1a mixes short, near-identical keys weakly, so a splitmix64 finaliser spreads the
	// bits before the top 53 become the mantissa.
	x := h.Sum64()
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return (float64(x>>11) + 0.5) / (1 << 53)
}

// selectWeightedTarget picks one routing rule target by weight; see pickWeighted.
func selectWeightedTarget(targets []configstoreTables.TableRoutingTarget) (configstoreTables.TableRoutingTarget, bool) {
	return pickWeighted(targets, func(t configstoreTables.TableRoutingTarget) float64 { return t.Weight })
}

// pickWeighted picks one target from the slice using weighted random selection.
// Each target's weight contributes proportionally to its probability of being chosen.
// Weights do not need to be normalised to 100; the function normalises internally.
// Returns ok=false only when len(targets)==0 or all targets have negative weights (filtered out).
// When all valid targets have weight==0 the function falls back to uniform random selection
// and still returns ok=true, so zero-weight targets are valid and handled.
func pickWeighted[T any](targets []T, weight func(T) float64) (T, bool) {
	var zero T
	if len(targets) == 0 {
		return zero, false
	}

	// Filter out negative weights as a precaution against malformed DB data.
	// Negative weights are blocked at write time by validateRoutingTargets, but
	// we guard here defensively so a bad row cannot corrupt the cumulative range.
	valid := make([]T, 0, len(targets))
	for _, t := range targets {
		if weight(t) >= 0 {
			valid = append(valid, t)
		}
	}
	if len(valid) == 0 {
		return zero, false
	}

	total := 0.0
	for _, t := range valid {
		total += weight(t)
	}

	// All weights are 0 — select uniformly at random among valid targets.
	if total == 0 {
		return valid[rand.IntN(len(valid))], true
	}

	if len(valid) == 1 {
		return valid[0], true
	}

	r := rand.Float64() * total
	cumulative := 0.0
	for _, t := range valid {
		cumulative += weight(t)
		if r < cumulative {
			return t, true
		}
	}
	return valid[len(valid)-1], true
}

// buildScopeChain orders the scopes a request matches rules at, most specific first:
// VirtualKey > User > Team > Customer > Global. First match within an iteration wins.
//
// A request attributed to several teams matches at each of them: the primary team (TeamID) first, then
// the rest of TeamIDs in order, so a rule for any of the request's teams is eligible and the winner
// is deterministic. Customers are walked the same way: CustomerID first, then the rest of CustomerIDs.
//
// A scope is present when the request has an identifier for it, and every identifier arrives the same
// way: the user level is independent of the others, so a session-authenticated request carrying no
// credential still matches user-scoped rules.
func buildScopeChain(scope GovernanceScope) []ScopeLevel {
	var chain []ScopeLevel
	appendScope := func(name, id string) {
		if id == "" {
			return
		}
		chain = append(chain, ScopeLevel{ScopeName: name, ScopeID: id})
	}

	appendScope("virtual_key", scope.VirtualKeyID)
	appendScope("user", scope.UserID)
	appendScope("team", scope.TeamID)
	for _, id := range scope.TeamIDs {
		if id == scope.TeamID {
			continue
		}
		appendScope("team", id)
	}
	appendScope("customer", scope.CustomerID)
	for _, id := range scope.CustomerIDs {
		if id == scope.CustomerID {
			continue
		}
		appendScope("customer", id)
	}

	// Global level (lowest precedence), and the only one every request matches at.
	return append(chain, ScopeLevel{ScopeName: "global", ScopeID: ""})
}

// celOutcomeDependsOn reports whether the program's result is undecided with identifier
// marked unknown, so an expensive variable is only computed when the rule needs it
// (e.g. model == "x" && complexity_tier == "SIMPLE" is already false for other models).
// Evaluation errors report true, keeping the compute-then-evaluate path unchanged.
func celOutcomeDependsOn(program cel.Program, variables map[string]any, identifier string) bool {
	partial, err := cel.PartialVars(variables, cel.AttributePattern(identifier))
	if err != nil {
		return true
	}
	out, _, err := program.Eval(partial)
	return err != nil || types.IsUnknown(out)
}

// evaluateCELExpression evaluates a compiled CEL program with given variables
func evaluateCELExpression(program cel.Program, variables map[string]any, unknowns ...*cel.AttributePatternType) (bool, error) {
	if program == nil {
		return false, fmt.Errorf("CEL program is nil")
	}

	activation := any(variables)
	if len(unknowns) > 0 {
		partial, err := cel.PartialVars(variables, unknowns...)
		if err != nil {
			return false, fmt.Errorf("CEL partial activation error: %w", err)
		}
		activation = partial
	}

	// Evaluate the program
	out, _, err := program.Eval(activation)
	if err != nil {
		// Gracefully handle "no such key" errors - when a header/param is missing, treat as non-match
		if strings.Contains(err.Error(), "no such key") {
			return false, nil
		}
		return false, fmt.Errorf("CEL evaluation error: %w", err)
	}

	// Unknown means the expression depends on a value that is unavailable for
	// this request. For routing safety, treat it as a no-match rather than
	// allowing sentinels like complexity_tier == "" to leak into product logic.
	if types.IsUnknown(out) {
		return false, nil
	}

	// Convert result to boolean
	matched, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("CEL expression did not return boolean, got: %T", out.Value())
	}

	return matched, nil
}

// extractRoutingVariables builds a map of CEL variables from routing context
// This map is used to evaluate CEL expressions in routing rules
func extractRoutingVariables(ctx *EvaluationContext) (map[string]interface{}, error) {
	if ctx == nil {
		return nil, fmt.Errorf("routing context cannot be nil")
	}

	variables := make(map[string]interface{})

	// Basic request context
	variables["model"] = ctx.Model
	variables["provider"] = string(ctx.Provider)
	variables["request_type"] = ctx.RequestType // Request type as-is; streaming variants keep their "_stream" suffix (e.g., "chat_completion_stream")

	// Headers and params - normalize headers to lowercase keys for case-insensitive CEL matching
	// This allows CEL expressions like headers["content-type"] to work regardless of how the header was sent
	normalizedHeaders := make(map[string]string)
	if ctx.Headers != nil {
		for k, v := range ctx.Headers {
			// Store with lowercase key for case-insensitive matching in CEL
			normalizedHeaders[strings.ToLower(k)] = v
		}
	}
	variables["headers"] = normalizedHeaders

	// Normalize query params to lowercase keys for case-insensitive CEL matching
	normalizedParams := make(map[string]string)
	if ctx.QueryParams != nil {
		for k, v := range ctx.QueryParams {
			normalizedParams[strings.ToLower(k)] = v
		}
	}
	variables["params"] = normalizedParams

	// Who the request is governed as. Absent scopes are the empty string, which is what a rule comparing
	// against one has always seen: the branching this replaced existed only to reach through a
	// credential row for the same six values.
	variables["virtual_key_id"] = ctx.Scope.VirtualKeyID
	variables["virtual_key_name"] = ctx.Scope.VirtualKeyName
	variables["user_id"] = ctx.Scope.UserID
	variables["team_id"] = ctx.Scope.TeamID
	variables["team_name"] = ctx.Scope.TeamName
	variables["customer_id"] = ctx.Scope.CustomerID
	variables["customer_name"] = ctx.Scope.CustomerName

	// Populate budget and rate limit variables for current provider/model combination
	if ctx.BudgetAndRateLimitStatus != nil {
		variables["budget_used"] = ctx.BudgetAndRateLimitStatus.BudgetPercentUsed
		variables["tokens_used"] = ctx.BudgetAndRateLimitStatus.RateLimitTokenPercentUsed
		variables["request"] = ctx.BudgetAndRateLimitStatus.RateLimitRequestPercentUsed
	} else {
		// No budget/rate limit configured, provide 0 values
		variables["budget_used"] = 0.0
		variables["tokens_used"] = 0.0
		variables["request"] = 0.0
	}

	// Placeholder only: EvaluateRoutingRules fills this lazily when a rule
	// actually references complexity_tier. If complexity is unavailable, it is
	// evaluated as a CEL unknown so negative predicates do not accidentally match.
	variables["complexity_tier"] = ""

	return variables, nil
}

// scopeChainToStrings converts a scope chain to a string representation for logging
func scopeChainToStrings(chain []ScopeLevel) []string {
	scopes := make([]string, 0, len(chain))
	for _, scope := range chain {
		if scope.ScopeID == "" {
			scopes = append(scopes, scope.ScopeName)
		} else {
			scopes = append(scopes, fmt.Sprintf("%s(%s)", scope.ScopeName, scope.ScopeID))
		}
	}
	return scopes
}

// buildNoMatchContext builds a compact debug string of scalar variables plus
// only the headers/params keys actually referenced in the CEL expression.
func buildNoMatchContext(expr string, variables map[string]any) string {
	parts := []string{
		fmt.Sprintf("model=%q", variables["model"]),
		fmt.Sprintf("provider=%q", variables["provider"]),
		fmt.Sprintf("request_type=%q", variables["request_type"]),
		fmt.Sprintf("budget_used=%.1f%%", variables["budget_used"]),
		fmt.Sprintf("tokens_used=%.1f%%", variables["tokens_used"]),
		fmt.Sprintf("request=%.1f%%", variables["request"]),
	}
	for _, mapName := range []string{"headers", "params"} {
		keys := extractMapKeysFromCEL(expr, mapName)
		if len(keys) == 0 {
			continue
		}
		if m, ok := variables[mapName].(map[string]string); ok {
			kvs := make([]string, 0, len(keys))
			for _, k := range keys {
				if _, exists := m[k]; exists {
					kvs = append(kvs, k+"=<present>")
				} else {
					kvs = append(kvs, k+"=<missing>")
				}
			}
			parts = append(parts, mapName+"("+strings.Join(kvs, ", ")+")")
		}
	}
	return strings.Join(parts, ", ")
}

// celMapKeyRegexCache caches one *regexp.Regexp per mapName to avoid
// recompiling on every call. Lazy and concurrent-safe via sync.Map's
// LoadOrStore atomicity; benign duplicate compiles on first concurrent miss.
var celMapKeyRegexCache sync.Map // map[string]*regexp.Regexp

// extractMapKeysFromCEL extracts unique map access keys for mapName from a CEL expression.
// Handles mapName["key"], mapName['key'], and mapName.key patterns.
func extractMapKeysFromCEL(expr, mapName string) []string {
	v, ok := celMapKeyRegexCache.Load(mapName)
	if !ok {
		quoted := regexp.QuoteMeta(mapName)
		compiled := regexp.MustCompile(quoted + `\["([^"]+)"\]|` + quoted + `\['([^']+)'\]|` + quoted + `\.([a-zA-Z_][a-zA-Z0-9_]*)`)
		v, _ = celMapKeyRegexCache.LoadOrStore(mapName, compiled)
	}
	re := v.(*regexp.Regexp)
	seen := map[string]struct{}{}
	var keys []string
	for _, m := range re.FindAllStringSubmatch(expr, -1) {
		for _, cap := range m[1:] {
			if cap != "" {
				if _, dup := seen[cap]; !dup {
					seen[cap] = struct{}{}
					keys = append(keys, cap)
				}
				break
			}
		}
	}
	return keys
}

var (
	routingValidationEnv     *cel.Env
	routingValidationEnvErr  error
	routingValidationEnvOnce sync.Once
)

// ValidateCELExpression compiles a routing CEL expression against the routing
// environment and returns an error describing any syntax or type problem. An empty (or
// whitespace-only) expression is treated as match-all ("true") and is considered valid.
//
// This mirrors the compilation performed lazily in GetRoutingProgram so that HTTP handlers
// can reject a malformed expression at write time instead of it silently failing at first
// evaluation. The environment is built once and reused across calls.
func ValidateCELExpression(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}

	routingValidationEnvOnce.Do(func() {
		routingValidationEnv, routingValidationEnvErr = createCELEnvironment()
	})
	if routingValidationEnvErr != nil {
		return fmt.Errorf("failed to initialize CEL environment: %w", routingValidationEnvErr)
	}

	// Match the normalization and format check applied at evaluation time.
	normalized := routing.NormalizeMapKeysInCEL(expr)
	if err := routing.ValidateCELExpression(normalized); err != nil {
		return err
	}

	if _, issues := routingValidationEnv.Compile(normalized); issues != nil && issues.Err() != nil {
		return fmt.Errorf("CEL compile error: %s", issues.Err().Error())
	}
	return nil
}

// createCELEnvironment creates a new CEL environment for routing rules
func createCELEnvironment() (*cel.Env, error) {
	return cel.NewEnv(
		// Basic request context
		cel.Variable("model", cel.StringType),
		cel.Variable("provider", cel.StringType),
		cel.Variable("request_type", cel.StringType), // Request type (e.g., "chat_completion", "embedding"); streaming variants are distinct values with a "_stream" suffix

		// Headers and params (dynamic from request)
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("params", cel.MapType(cel.StringType, cel.StringType)),

		// VirtualKey/Team/Customer context
		cel.Variable("virtual_key_id", cel.StringType),
		cel.Variable("virtual_key_name", cel.StringType),
		cel.Variable("user_id", cel.StringType),
		cel.Variable("team_id", cel.StringType),
		cel.Variable("team_name", cel.StringType),
		cel.Variable("customer_id", cel.StringType),
		cel.Variable("customer_name", cel.StringType),

		// Rate limit & budget status (real-time capacity metrics as percentages)
		cel.Variable("tokens_used", cel.DoubleType),
		cel.Variable("request", cel.DoubleType),
		cel.Variable("budget_used", cel.DoubleType),

		// Complexity tier. When analysis is unavailable, evaluation marks this
		// variable as CEL unknown so complexity-dependent predicates do not match.
		cel.Variable("complexity_tier", cel.StringType),
	)
}
