package routing

import (
	"fmt"
	"slices"
	"strings"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
)

// modelRouterTiersKey keys the per-request record of each classifier's answer,
// keyed by router id. A request
// can be classified by several routers on its way through the walk; the record
// keeps each answer, so each router has its own continuation tier persisted
// (persistComplexityTurnTier), and a classifier asked again within the request
// answers the same.
type modelRouterTiersKey struct{}

// routerTier is one classifier's answer for a request, as it was published.
type routerTier struct {
	result    *complexity.ComplexityResult
	mechanism string
	score     *float64
}

// cachedRouterTier returns the classifier's earlier answer for this request.
func cachedRouterTier(ctx *schemas.BifrostContext, routerID string) (routerTier, bool) {
	tiers, _ := ctx.Value(modelRouterTiersKey{}).(map[string]routerTier)
	entry, ok := tiers[routerID]
	return entry, ok
}

// cacheRouterTier records the classifier's answer, reading the mechanism and
// score it published alongside the result.
func cacheRouterTier(ctx *schemas.BifrostContext, routerID string, result *complexity.ComplexityResult) {
	entry := routerTier{result: result}
	entry.mechanism, _ = ctx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism).(string)
	if score, ok := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64); ok {
		entry.score = &score
	}
	tiers, _ := ctx.Value(modelRouterTiersKey{}).(map[string]routerTier)
	if tiers == nil {
		tiers = make(map[string]routerTier, 1)
		ctx.SetValue(modelRouterTiersKey{}, tiers)
	}
	tiers[routerID] = entry
}

// routerStep is what one router did with a request during the walk.
type routerStep int

const (
	routerPassed  routerStep = iota // decided nothing: the walk goes on to the next router
	routerKept                      // keeps the request as it is, and ends the walk
	routerApplied                   // chose a target
	routerMissing                   // matched but is not served: the walk ends and nothing is recorded
)

// routerChoice is the target a router chose for a request, with the provider
// and model the request has once it is applied. A target field left unset
// keeps what the request had when the router took it.
type routerChoice struct {
	routerID       string
	routerName     string
	ruleKey        string // the routing rule a chained router made from one is remembered by once it has fired: see routerRuleFireKey
	chain          bool   // the routers are walked again on the provider and model chosen
	provider       schemas.ModelProvider
	model          string
	target         configstoreTables.TableModelRouterTarget
	selection      []string // the router's target_selection, for the routing trail
	applied        []string // the preferences in selection that narrowed the router's targets
	classifiedTier string   // the tier the classifier gave, when inbound_model held the request below it
}

// applyModelRouters is the routing step. The
// enabled routers whose routing matches are walked in order (see
// rules.ModelRouterMatcher.Walk), and each decides on the request:
//
//   - a conditional router picks one of its targets, and passes the request
//     to the next router when it has none;
//   - a classifier router classifies the request and picks its target for
//     that tier. When it produces no tier, or has no target for it, it keeps
//     the request as it is and ends the walk, or passes the request on when
//     its routing says so (ModelRouterRouting.EmptyTarget is "next_router").
//
// A router that picks a target ends the walk, unless it is chained. A chained
// router's choice becomes the provider and model the routers are walked on
// again, from the top. It fires once per request (routers made from one
// routing rule count as one), the walk is repeated at most the configured chain
// depth, and only the key, fallbacks and first-token deadline of the last router
// that chose a target are applied. A router that keeps the request after a
// chained one changes nothing: the request goes on with the chained router's
// choice and is recorded under that router.
//
// A router whose routing lists target preferences (target_selection) narrows
// its targets with them before it picks one by weight. inbound_model keeps the
// targets that leave the request on the model it arrived with, before any
// chained router changed it, so a request keeps the model its caller chose
// whenever the router's pool for the tier holds it.
//
// largePayload is the path that routes a request whose body is not parsed.
// There is nothing to classify on it, so a classifier router decides only
// from a tier the session already remembers, and otherwise always passes the
// request on: a router that kept it would end the walk on a request it never
// saw.
//
// A gateway with no enabled router pays one counter read. chainFrom is the
// name of the router whose target replaced the request's fallback chain, and
// "" when the chain is still the caller's, so a fallback governance will
// refuse is reported against whoever wrote it.
func (p *RoutingPlugin) applyModelRouters(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, scope rules.GovernanceScope, largePayload bool) (chainFrom string) {
	if !p.routerMatcher.HasRoutes() {
		return ""
	}
	arrivedProvider, arrivedModel, _ := req.GetRequestFields()
	if arrivedModel == "" {
		return ""
	}

	provider, model := arrivedProvider, arrivedModel
	var (
		last  *routerChoice       // the last router's choice, the one applied
		fired map[string]struct{} // chained routers that have chosen already, by their own fire key and their rule's
		took  bool                // a router chose a target or kept the request
	)
	maxDepth := p.routerChainMaxDepth()
	for step := 0; ; step++ {
		if step >= maxDepth {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelWarn,
				fmt.Sprintf("Chain exceeded max depth (%d) at step %d, stopping. Final resolved: provider=%s, model=%s", maxDepth, step, provider, model))
			break
		}
		if step > 0 {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
				fmt.Sprintf("Chain step %d: re-evaluating with provider=%s, model=%s", step, provider, model))
		}
		choice, tookThisPass, err := p.walkModelRouters(ctx, req, scope, provider, model, arrivedModel, largePayload, fired)
		took = took || tookThisPass
		if err != nil {
			p.logger.Error("failed to match model routers: %v", err)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelError, fmt.Sprintf("Model router matching error: %v", err))
			break
		}
		if choice == nil {
			break
		}
		last, provider, model = choice, choice.provider, choice.model
		if !choice.chain {
			break
		}
		fired = rememberFired(fired, choice)
	}
	if took {
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineModelRouter)
	}
	if last == nil {
		return ""
	}
	// Routers walked after the last choice may have classified the request, or
	// recorded themselves keeping it, without changing what applies: the request
	// is recorded under the router whose choice applies, with the tier that
	// router chose on.
	recordModelRouter(ctx, last.routerID, last.routerName)
	if chosen, ok := cachedRouterTier(ctx, last.routerID); ok {
		publishComplexityDecision(ctx, chosen.result, chosen.mechanism, chosen.score)
	}
	if p.applyModelRouterChoice(ctx, req, last, arrivedProvider, arrivedModel) {
		return last.routerName
	}
	return ""
}

// walkModelRouters is one pass of the walk, on the provider and model the
// request has at this point of the chain: the routers whose routing matches are
// visited in order until one decides (visitModelRouter). It returns the choice
// of the router that picked a target, nil when none did, and whether a router
// took the request, by choosing a target or by keeping it.
func (p *RoutingPlugin) walkModelRouters(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostRequest,
	scope rules.GovernanceScope,
	provider schemas.ModelProvider,
	model string,
	arrivedModel string,
	largePayload bool,
	fired map[string]struct{},
) (choice *routerChoice, took bool, err error) {
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	queryParams, _ := ctx.Value(schemas.BifrostContextKeyRequestQuery).(map[string]string)
	evaluation := &rules.EvaluationContext{
		Scope:       scope,
		Provider:    provider,
		Model:       model,
		RequestType: string(req.RequestType),
		Headers:     headers,
		QueryParams: queryParams,
		// Read for the provider and model of this pass, so a chained
		// router's choice is tested against its own budget and limits.
		BudgetAndRateLimitStatus: p.governance.GetBudgetAndRateLimitStatus(ctx, provider, model, nil, nil, nil),
	}
	// A router that fired is passed over by its own id, which needs no record, so one
	// whose record is deleted during the walk is passed over too. A router whose
	// routing rule fired is passed over when it is visited, on the record it decides with.
	var skip func(routerID string) bool
	if len(fired) > 0 {
		skip = func(routerID string) bool {
			_, done := fired[routerOwnFireKey(routerID)]
			return done
		}
	}
	err = p.routerMatcher.Walk(ctx, evaluation, skip, func(matched rules.MatchedRouter) bool {
		var outcome routerStep
		choice, outcome = p.visitModelRouter(ctx, req, matched, provider, model, arrivedModel, largePayload, fired)
		if outcome == routerPassed {
			return false
		}
		took = took || outcome != routerMissing
		return true
	})
	return choice, took, err
}

// rememberFired adds a chained router's choice to what the next passes skip:
// the router by its own id, and the routing rule it was made from, if any.
func rememberFired(fired map[string]struct{}, choice *routerChoice) map[string]struct{} {
	if fired == nil {
		fired = make(map[string]struct{}, 2)
	}
	fired[routerOwnFireKey(choice.routerID)] = struct{}{}
	if choice.ruleKey != "" {
		fired[choice.ruleKey] = struct{}{}
	}
	return fired
}

// visitModelRouter lets one router whose routing matched decide on the
// request, which has provider and model at this point of the walk and arrived
// on arrivedModel. matched carries the chain, empty_target and target_selection
// of the routing it matched under. It
// returns the router's choice when it picked a target, and what the walk does
// next. A router decides in three steps:
//
//  1. which router it is (visitedRouter): one that cannot decide passes the
//     request on, or keeps it when its classifier is not loaded;
//  2. its tier and the target for it: a classifier router classifies the
//     request, a conditional router has no tier, and a router with no tier or
//     no target passes the request on or keeps it (passOrKeep);
//  3. its choice of that target (newRouterChoice).
//
// A router that takes the request, by choosing a target or by keeping it, is
// recorded on the request; one that passes it on is not.
func (p *RoutingPlugin) visitModelRouter(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostRequest,
	matched rules.MatchedRouter,
	provider schemas.ModelProvider,
	model string,
	arrivedModel string,
	largePayload bool,
	fired map[string]struct{},
) (*routerChoice, routerStep) {
	router, rt, step := p.visitedRouter(ctx, matched.ID, provider, model, fired)
	if router == nil {
		return nil, step
	}
	name := router.Name
	if name == "" {
		name = router.ID
	}
	conditional := isConditionalRouter(router)

	tier := ""
	if !conditional {
		result := p.computeRouterComplexity(ctx, req, rt)
		if result == nil {
			// A large payload has nothing to classify, so a router with no tier the session
			// remembers passes it on.
			return passOrKeep(ctx, router.ID, name, "produced no tier", largePayload || matched.NextRouter, provider, model)
		}
		tier = result.Tier
	}
	// Target preferences narrow a classifier router's chosen tier; a conditional router has
	// no tier and picks by weight alone.
	var prefs rules.TargetPreferences
	var selection []string
	classified := tier
	if !conditional {
		selection = matched.TargetSelection
		prefs = p.targetPreferences(selection, model, arrivedModel)
		if prefs.KeepsInboundModel != nil {
			tier = inboundModelTier(router.Targets, tier, prefs.KeepsInboundModel)
		}
	}
	target, applied, ok := rules.SelectModelRouterTarget(router.Targets, tier, prefs)
	if !ok {
		if conditional {
			return passOrKeep(ctx, router.ID, name, "has no target", true, provider, model)
		}
		// A tier the session remembers on a large payload is followed as on any request.
		return passOrKeep(ctx, router.ID, name, "has no model for tier="+tier, matched.NextRouter, provider, model)
	}

	choice := newRouterChoice(router, name, matched.Chain, target, provider, model)
	choice.selection, choice.applied = selection, applied
	if tier != classified {
		choice.classifiedTier = classified
	}
	recordModelRouter(ctx, router.ID, name)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo, matchedRouterLine(router, name, tier, choice))
	return choice, routerApplied
}

// visitedRouter is the router a match names, read from its saved record, with
// the classifier runtime that serves it. A router that cannot decide on the
// request is nil, with the step its visit ends with:
//
//   - a router made from a routing rule that already fired in this request
//     passes it on, as the rule fired once;
//   - a router with neither a record nor a runtime has been deleted, and its
//     route is left only until the deletion reaches the matcher: it passes the
//     request on, as once the route is gone;
//   - a classifier router whose classifier is not loaded keeps the request
//     (routerMissing).
//
// A classifier router whose record the live store does not hold still
// classifies, as a router with no targets; a conditional router is served
// from its record alone.
func (p *RoutingPlugin) visitedRouter(
	ctx *schemas.BifrostContext,
	routerID string,
	provider schemas.ModelProvider,
	model string,
	fired map[string]struct{},
) (*configstore.ModelRouter, *modelRouterRuntime, routerStep) {
	record, saved := p.routerRecord(routerID)
	var router *configstore.ModelRouter
	if saved {
		router = &record.Router
	} else {
		router = &configstore.ModelRouter{ID: routerID}
	}
	if len(fired) > 0 {
		if ruleKey := routerRuleFireKey(router); ruleKey != "" {
			if _, done := fired[ruleKey]; done {
				return nil, nil, routerPassed
			}
		}
	}
	rt, served := p.modelRouter(routerID)
	if !saved && !served {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
			fmt.Sprintf("Model router %q matched but has been deleted; trying the next router", routerID))
		return nil, nil, routerPassed
	}
	if !isConditionalRouter(router) && !served {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelWarn,
			fmt.Sprintf("Model router %q matched but is not loaded; keeping provider=%s, model=%s", routerID, provider, model))
		return nil, nil, routerMissing
	}
	return router, rt, routerApplied
}

// passOrKeep ends the visit of a router that decided nothing: why says what it
// could not do, as the routing trail words it. When passesOn, the walk goes on
// to the next router; otherwise the router keeps the request as it is, is
// recorded on it, and the walk ends.
func passOrKeep(ctx *schemas.BifrostContext, routerID, name, why string, passesOn bool, provider schemas.ModelProvider, model string) (*routerChoice, routerStep) {
	if passesOn {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
			fmt.Sprintf("Model router '%s' %s; trying the next router", name, why))
		return nil, routerPassed
	}
	recordModelRouter(ctx, routerID, name)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
		fmt.Sprintf("Model router '%s' %s; keeping provider=%s, model=%s", name, why, provider, model))
	return nil, routerKept
}

// newRouterChoice is a router's choice of target, on the request as the walk has
// it: a target field left unset keeps the request's provider or model. Its
// fallbacks are the target's own for a classifier router and the router's for a
// conditional router.
func newRouterChoice(
	router *configstore.ModelRouter,
	name string,
	chain bool,
	target configstoreTables.TableModelRouterTarget,
	provider schemas.ModelProvider,
	model string,
) *routerChoice {
	choice := &routerChoice{
		routerID:   router.ID,
		routerName: name,
		ruleKey:    routerRuleFireKey(router),
		chain:      chain,
		provider:   provider,
		model:      model,
		target:     target,
	}
	if target.Provider != nil && strings.TrimSpace(*target.Provider) != "" {
		choice.provider = schemas.ModelProvider(strings.TrimSpace(*target.Provider))
	}
	if target.Model != nil && strings.TrimSpace(*target.Model) != "" {
		choice.model = strings.TrimSpace(*target.Model)
	}
	return choice
}

// matchedRouterLine is the routing trail's line for a router that chose a
// target: the router and its condition, the tier a classifier router gave the request, then the target's
// weight, the provider and model the request has once it is applied, and the
// fallbacks and first-token deadline the choice brings.
func matchedRouterLine(router *configstore.ModelRouter, name, tier string, choice *routerChoice) string {
	condition := ""
	if router.Routing != nil && strings.TrimSpace(router.Routing.CelExpression) != "" {
		condition = " [" + router.Routing.CelExpression + "]"
	}
	if tier != "" {
		tier = "tier=" + tier + ", "
	}
	deadline := ""
	if ms := choice.target.TTFTTimeoutMs; ms != nil && *ms > 0 {
		deadline = fmt.Sprintf(", ttft_timeout=%s", time.Duration(*ms)*time.Millisecond)
	}
	chained := ""
	if choice.chain {
		chained = " [chain, continuing]"
	}
	return fmt.Sprintf("Model router '%s'%s → matched, %sselected target (weight=%.2f%s): provider=%s, model=%s, fallbacks=%v%s%s",
		name, condition, tier, choice.target.Weight, targetSelectionNote(choice), choice.provider, choice.model, configstoreTables.RoutingFallbackStrings(choice.target.ParsedFallbacks), deadline, chained)
}

// targetSelectionNote is the routing trail's account of a router's target
// preferences: for each, whether it narrowed the targets the router picked
// from by weight. It is empty for a router that lists none.
func targetSelectionNote(choice *routerChoice) string {
	if len(choice.selection) == 0 {
		return ""
	}
	var b strings.Builder
	for _, preference := range choice.selection {
		b.WriteString(", ")
		b.WriteString(preference)
		if slices.Contains(choice.applied, preference) {
			b.WriteString("=applied")
			if preference == configstoreTables.ModelRouterTargetSelectionInboundModel && choice.classifiedTier != "" {
				b.WriteString(" (classified ")
				b.WriteString(choice.classifiedTier)
				b.WriteString(")")
			}
		} else {
			b.WriteString("=no matching target")
		}
	}
	return b.String()
}

// classifierTierRank orders a classifier router's tiers from cheapest to
// most capable; a tier it does not know ranks -1.
func classifierTierRank(tier string) int {
	switch tier {
	case complexity.TierSimple:
		return 0
	case complexity.TierMedium:
		return 1
	case complexity.TierComplex:
		return 2
	}
	return -1
}

// inboundModelTier is the tier a classifier router that keeps the requested
// model serves the request from. The requested model is a ceiling, not a
// floor: a request classified below every tier that lists it goes down to the
// tier it was classified as, and one classified at or above such a tier stays
// on the requested model, served from the highest tier at or below the
// classified one that lists it. A tier outside the known order, or a router
// that lists the requested model nowhere, keeps the classified tier.
func inboundModelTier(targets []configstoreTables.TableModelRouterTarget, tier string, keeps func(configstoreTables.TableModelRouterTarget) bool) string {
	limit := classifierTierRank(tier)
	if limit < 0 {
		return tier
	}
	best, bestRank := tier, -1
	for i := range targets {
		rank := classifierTierRank(targets[i].Tier)
		if rank < 0 || rank > limit || rank <= bestRank || targets[i].Weight < 0 || !keeps(targets[i]) {
			continue
		}
		best, bestRank = targets[i].Tier, rank
		if rank == limit {
			break
		}
	}
	return best
}

// targetPreferences builds the preferences a router narrows its targets with:
// none when its routing lists none, so a router without them pays nothing.
// model is the request's model at this point of the walk, which a target that
// names no model keeps, and arrivedModel the one it arrived with.
func (p *RoutingPlugin) targetPreferences(selection []string, model, arrivedModel string) rules.TargetPreferences {
	if len(selection) == 0 {
		return rules.TargetPreferences{}
	}
	prefs := rules.TargetPreferences{Selection: selection}
	if slices.Contains(selection, configstoreTables.ModelRouterTargetSelectionInboundModel) {
		prefs.KeepsInboundModel = func(target configstoreTables.TableModelRouterTarget) bool {
			resolved := model
			if target.Model != nil && strings.TrimSpace(*target.Model) != "" {
				resolved = strings.TrimSpace(*target.Model)
			}
			return p.sameModel(resolved, arrivedModel)
		}
	}
	return prefs
}

// sameModel reports whether two model names name the same model: the same
// name, or the same base model once a provider prefix and a version or date
// suffix are dropped. With a model catalog it also reads a cloud host's model
// IDs (Bedrock, Vertex) as the base model they serve.
func (p *RoutingPlugin) sameModel(a, b string) bool {
	if a == b {
		return true
	}
	if p.modelNames != nil {
		return p.modelNames.IsSameModel(a, b)
	}
	_, baseA := schemas.ParseModelString(a, "")
	_, baseB := schemas.ParseModelString(b, "")
	return schemas.BaseModelName(baseA) == schemas.BaseModelName(baseB)
}

// applyModelRouterChoice writes the walk's last choice onto the request and
// reports whether its fallbacks replaced the request's chain. provider and
// model are what the request had when the walk began.
//
// A provider change clears a key the request was pinned to, since it names a
// key of the old provider, unless the target pins its own. A first-token
// deadline set for the request as it arrived is dropped once it moves to
// another provider or model, and the target's own deadline, when it has one,
// is set for a streaming request. The target's fallbacks replace the chain
// only when it has some, so none keeps the request's own; one that omits its
// model keeps the model the walk began with.
func (p *RoutingPlugin) applyModelRouterChoice(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostRequest,
	choice *routerChoice,
	provider schemas.ModelProvider,
	model string,
) (replacedChain bool) {
	if choice.provider != provider {
		// A key pinned before the walk belongs to the provider the request had.
		ctx.ClearValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID)
		ctx.ClearValue(schemas.BifrostContextKeyStreamFirstTokenTimeout)
		req.SetProvider(choice.provider)
	}
	if choice.model != model {
		ctx.ClearValue(schemas.BifrostContextKeyStreamFirstTokenTimeout)
		req.SetModel(choice.model)
	}
	target := choice.target
	if target.KeyID != nil && strings.TrimSpace(*target.KeyID) != "" {
		ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, strings.TrimSpace(*target.KeyID))
	}
	// Core applies the deadline to every attempt but the last, so it only
	// takes effect when the request has fallbacks.
	if ms := target.TTFTTimeoutMs; ms != nil && *ms > 0 && bifrost.IsStreamRequestType(req.RequestType) {
		ctx.SetValue(schemas.BifrostContextKeyStreamFirstTokenTimeout, time.Duration(*ms)*time.Millisecond)
	}
	if len(target.ParsedFallbacks) > 0 {
		req.SetFallbacks(resolveRouterFallbacks(ctx, schemas.RoutingEngineModelRouter, "Model router '"+choice.routerName+"'", target.ParsedFallbacks, model))
		return true
	}
	return false
}

// recordModelRouter records on the request the router that took it. In a
// chain the last router to take it is the one recorded, as the last routing
// rule is.
func recordModelRouter(ctx *schemas.BifrostContext, routerID, name string) {
	ctx.SetValue(schemas.BifrostContextKeyModelRouterID, routerID)
	ctx.SetValue(schemas.BifrostContextKeyModelRouterName, name)
}

// isConditionalRouter reports whether a router routes on its condition alone,
// without classifying.
func isConditionalRouter(router *configstore.ModelRouter) bool {
	return router.Mode == configstoreTables.ModelRouterModeConditional
}

// routerRuleFireKey is what a chained router made from a routing rule is
// remembered by once it has fired in a request, beside its own id: the rule it
// was made from. Routers made from one rule share the key, since the rule
// fired once however many routers it became. It is "" for a router made
// without a rule.
func routerRuleFireKey(router *configstore.ModelRouter) string {
	if router.Meta == nil {
		return ""
	}
	if len(router.Meta.RoutingRuleIDs) > 0 {
		return "rule:" + router.Meta.RoutingRuleIDs[0]
	}
	return router.Meta.ChainGroup
}

// routerOwnFireKey is what a chained router is remembered by once it has fired
// in a request, so it does not fire again: its own id.
func routerOwnFireKey(routerID string) string {
	return "router:" + routerID
}

// routerRecord returns the saved router with the given id as the live store
// holds it. The record is shared: callers must not change it.
func (p *RoutingPlugin) routerRecord(id string) (*registry.ModelRouter, bool) {
	if p.routerRecords == nil {
		return nil, false
	}
	return p.routerRecords.Get(id)
}

// routerChainMaxDepth is how many times a chain of routers may be walked: the client settings'
// routing chain max depth, read from the live store on each walk, or the default when none is set.
func (p *RoutingPlugin) routerChainMaxDepth() int {
	if p.live != nil {
		if settings := p.live.Singletons.ClientSettings.Get(); settings != nil && settings.RoutingChainMaxDepth > 0 {
			return settings.RoutingChainMaxDepth
		}
	}
	return rules.DefaultChainMaxDepth
}

// resolveRouterFallbacks turns a router's fallback chain into the request's. A
// fallback that omits its model keeps model, the one the step received, as
// "provider/" documents; one that names no provider is skipped and logged
// under engine with the router's label.
func resolveRouterFallbacks(ctx *schemas.BifrostContext, engine, label string, fallbacks []configstoreTables.RoutingFallback, model string) []schemas.Fallback {
	resolved := make([]schemas.Fallback, 0, len(fallbacks))
	for _, fb := range fallbacks {
		fallback := fb.Resolved()
		fallback.Provider = schemas.ModelProvider(strings.TrimSpace(string(fallback.Provider)))
		fallback.Model = strings.TrimSpace(fallback.Model)
		fallback.KeyID = strings.TrimSpace(fallback.KeyID)
		if fallback.Provider == "" {
			ctx.AppendRoutingEngineLog(engine, schemas.LogLevelWarn, fmt.Sprintf("%s: fallback %q skipped: it does not name a known provider", label, fb.String()))
			continue
		}
		if fallback.Model == "" {
			fallback.Model = model
		}
		resolved = append(resolved, fallback)
	}
	return resolved
}
