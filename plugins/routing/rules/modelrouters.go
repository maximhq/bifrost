package rules

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/cel-go/cel"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/routing"
)

// ModelRouterMatcher holds the routing of every enabled model router and picks
// the router that takes a request.
//
// It keeps each router's last routing that compiled, grouped by scope,
// priority ascending, in a live-store table read without a lock, where a write
// swaps in a new slice rather than changing one requests may be reading. A
// router's compiled condition is kept beside its routing, so the two always
// change together. A disabled router is not kept at all, so a gateway whose
// routers are all off skips the step on one counter read (HasRoutes).
type ModelRouterMatcher struct {
	live    *livestore.Store
	routes  *livestore.Table[string, []modelRouterRoute] // scopeKey(scope, scopeID) -> routes, priority ASC
	groups  atomic.Int64                                 // scopes holding routes
	writeMu sync.Mutex                                   // serializes writes, so two saves cannot drop each other's route

	celEnv *cel.Env
}

// modelRouterRoutesTable names the matcher's table. A process runs one routing plugin, since the
// plugins API does not create, change or delete it, so the name is fixed.
const modelRouterRoutesTable = "routing_model_router_routes"

// modelRouterRoute is one enabled router's routing and its compiled
// condition, nil when it has none. The condition's text is kept for the
// request's routing trail.
type modelRouterRoute struct {
	routerID string
	name     string
	priority int
	program  cel.Program
	expr     string
	mapKeys  celMapKeys // the headers and params keys expr reads, for its "no match" line
	// chain and nextRouter are the rest of the routing the condition was saved
	// with, so a walk reads all of a router's routing from one save.
	chain      bool
	nextRouter bool
	selection  []string // target_selection; never written once stored, so a walk shares it
}

// MatchedRouter is a router whose condition held on a request, with the
// routing it was matched under.
type MatchedRouter struct {
	ID string
	// Chain is whether the routers are walked again on what the router chooses.
	Chain bool
	// NextRouter is whether the router passes on a request it cannot place
	// (ModelRouterRouting.EmptyTarget "next_router") instead of keeping it.
	NextRouter bool
	// TargetSelection is the router's target_selection: the preferences that
	// narrow its targets before it picks one by weight. Read-only.
	TargetSelection []string
}

// modelRouterTrailLimit is how many "no match" lines one walk writes to a
// request's routing trail. A gateway can hold thousands of routers, and the
// trail is stored with the request's log.
const modelRouterTrailLimit = 25

// NewModelRouterMatcher builds an empty matcher over a table in live; the plugin fills it as it
// serves each router. Close drops the table.
func NewModelRouterMatcher(live *livestore.Store) (*ModelRouterMatcher, error) {
	if live == nil {
		return nil, fmt.Errorf("model router matcher: %w", livestore.ErrNoLiveStore)
	}
	env, err := createCELEnvironment()
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}
	routes, err := live.NewTable[string, []modelRouterRoute](context.Background(), modelRouterRoutesTable, livestore.HoldsHandles())
	if err != nil {
		return nil, err
	}
	return &ModelRouterMatcher{live: live, routes: routes, celEnv: env}, nil
}

// Close drops the matcher's table.
func (m *ModelRouterMatcher) Close() {
	if m == nil {
		return
	}
	_ = m.live.DropTable(context.Background(), m.routes.Name())
}

// storeGroupLocked stores a scope's routes, or drops the scope when it has none, keeping the
// count of scopes with routes. writeMu must be held.
func (m *ModelRouterMatcher) storeGroupLocked(key string, group []modelRouterRoute) {
	_, had := m.routes.Get(key)
	if len(group) == 0 {
		if had {
			m.routes.Delete(key)
			m.groups.Add(-1)
		}
		return
	}
	m.routes.Put(key, group)
	if !had {
		m.groups.Add(1)
	}
}

// ValidateModelRouterCEL checks a router's routing condition: it must compile,
// and it must not use complexity_tier, which the
// router decides only once it has taken the request. Empty is valid and takes
// every request in the router's scope.
func ValidateModelRouterCEL(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	if err := ValidateCELExpression(expr); err != nil {
		return err
	}
	if celExpressionReferencesIdentifier(expr, "complexity_tier") {
		return fmt.Errorf("a model router's condition cannot use complexity_tier: the router decides the tier once it takes the request")
	}
	return nil
}

// compile builds a condition program, or nil for no condition.
func (m *ModelRouterMatcher) compile(expr string) (cel.Program, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, nil
	}
	if err := ValidateModelRouterCEL(expr); err != nil {
		return nil, err
	}
	ast, issues := m.celEnv.Compile(routing.NormalizeMapKeysInCEL(expr))
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("CEL compile error: %s", issues.Err().Error())
	}
	program, err := m.celEnv.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("CEL program creation error: %w", err)
	}
	return program, nil
}

// Set records a router's routing, replacing what was recorded for it and
// moving it between scopes if its scope changed. A disabled router is
// removed. A condition that does not compile is an error and leaves the
// matcher as it was.
func (m *ModelRouterMatcher) Set(routerID, name string, routing configstore.ModelRouterRouting) error {
	if !routing.Enabled {
		m.Delete(routerID)
		return nil
	}
	program, err := m.compile(routing.CelExpression)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	key := scopeKey(routing.Scope, valueOrEmpty(routing.ScopeID))
	updated := append(m.groupWithout(key, routerID), modelRouterRoute{
		routerID:   routerID,
		name:       name,
		priority:   routing.Priority,
		program:    program,
		expr:       routing.CelExpression,
		mapKeys:    celMapKeysOf(routing.CelExpression),
		chain:      routing.Chain,
		nextRouter: routing.EmptyTarget == configstoreTables.ModelRouterEmptyTargetNextRouter,
		selection:  slices.Clone(routing.TargetSelection),
	})
	sort.SliceStable(updated, func(i, j int) bool { return updated[i].priority < updated[j].priority })
	m.storeGroupLocked(key, updated)
	m.removeFromScopes(routerID, key)
	return nil
}

// Delete forgets a router; forgetting one not recorded is a no-op.
func (m *ModelRouterMatcher) Delete(routerID string) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.removeFromScopes(routerID, "")
}

// groupWithout returns a new copy of a scope's group without the router, so
// the slice requests may be reading is never written to.
func (m *ModelRouterMatcher) groupWithout(key, routerID string) []modelRouterRoute {
	group, _ := m.routes.Get(key)
	kept := make([]modelRouterRoute, 0, len(group)+1)
	for _, route := range group {
		if route.routerID != routerID {
			kept = append(kept, route)
		}
	}
	return kept
}

// removeFromScopes drops a router from every scope but keep, deleting a group
// once it is empty so HasRoutes stays accurate. writeMu must be held.
func (m *ModelRouterMatcher) removeFromScopes(routerID, keep string) {
	var touched []string
	m.routes.Range(func(key string, group []modelRouterRoute) bool {
		if key != keep && slices.ContainsFunc(group, func(route modelRouterRoute) bool { return route.routerID == routerID }) {
			touched = append(touched, key)
		}
		return true
	})
	for _, key := range touched {
		m.storeGroupLocked(key, m.groupWithout(key, routerID))
	}
}

// HasRoutes reports whether any router is enabled: the per-request gate that
// lets a gateway with none skip the step.
func (m *ModelRouterMatcher) HasRoutes() bool {
	if m == nil {
		return false
	}
	return m.groups.Load() > 0
}

// scopeKey is a scope level's key in the routes table: the scope and the entity it names, empty
// for the global scope.
func scopeKey(scope, scopeID string) string {
	if scope == "global" {
		return "global:"
	}
	return scope + ":" + scopeID
}

// Walk visits each enabled router whose condition holds on evaluation, by
// scope (virtual key, user, team, customer, global),
// then by priority within a scope. visit is given the router, with the routing
// it matched under, and reports whether the walk ends there; a router that
// passes the request on returns
// false, and the walk goes on to the next one that matches. skip, when not
// nil, names routers the walk passes over without evaluating their
// condition, which is how a chained router that already fired stays out of a
// later pass. A condition that fails to evaluate is logged on the request and
// its router skipped. The variables a condition
// reads are built only once a scope in the request's chain holds a router, so
// a request no router's scope holds is not evaluated at all.
//
// The walk writes the request's routing trail: what
// is being routed and the scopes in their order, how many routers each scope
// holds, and each router passed over with the values its condition read. It
// writes at most modelRouterTrailLimit of those "no match" lines and counts
// the rest in one.
//
// Conditions are evaluated only as far as the walk gets, so a request the
// first router takes costs one evaluation, as it did when only the first
// match counted.
func (m *ModelRouterMatcher) Walk(ctx *schemas.BifrostContext, evaluation *EvaluationContext, skip func(routerID string) bool, visit func(router MatchedRouter) (stop bool)) error {
	if m == nil || evaluation == nil || visit == nil {
		return nil
	}
	chain := buildScopeChain(evaluation.Scope)
	var variables map[string]interface{} // built at the first scope that holds a router
	opened := false                      // the lines that open the trail are written
	unmatched := 0                       // routers whose condition did not hold
	trailValues := ""                    // the request's part of a "no match" line, built for the first
walk:
	for _, level := range chain {
		group, _ := m.routes.Get(scopeKey(level.ScopeName, level.ScopeID))
		if len(group) == 0 {
			continue
		}
		if variables == nil {
			var err error
			if variables, err = extractRoutingVariables(evaluation); err != nil {
				return fmt.Errorf("failed to extract routing variables: %w", err)
			}
		}
		if ctx != nil {
			if !opened {
				opened = true
				ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
					fmt.Sprintf("Evaluating model routers for model=%s, provider=%s, requestType=%s", evaluation.Model, evaluation.Provider, evaluation.RequestType))
				ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo, fmt.Sprintf("Scope chain: %v", scopeChainToStrings(chain)))
			}
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
				fmt.Sprintf("Evaluating scope %s: %d routers", level.ScopeName, len(group)))
		}
		for _, route := range group {
			if skip != nil && skip(route.routerID) {
				if ctx != nil {
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
						fmt.Sprintf("Model router '%s' skipped: already fired in this chain", route.name))
				}
				continue
			}
			if route.program != nil {
				matched, err := evaluateCELExpression(route.program, variables)
				if err != nil {
					if ctx != nil {
						ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelWarn,
							fmt.Sprintf("Model router '%s' skipped: its condition failed to evaluate: %v", route.name, err))
					}
					continue
				}
				if !matched {
					unmatched++
					if ctx != nil && unmatched <= modelRouterTrailLimit {
						if trailValues == "" {
							trailValues = noMatchValues(variables)
						}
						ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
							fmt.Sprintf("Model router '%s' [%s] → no match (%s%s)", route.name, route.expr, trailValues, noMatchKeys(route.mapKeys, variables)))
					}
					continue
				}
			}
			if visit(MatchedRouter{ID: route.routerID, Chain: route.chain, NextRouter: route.nextRouter, TargetSelection: route.selection}) {
				break walk
			}
		}
	}
	if ctx != nil && unmatched > modelRouterTrailLimit {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineModelRouter, schemas.LogLevelInfo,
			fmt.Sprintf("%d more model routers did not match", unmatched-modelRouterTrailLimit))
	}
	return nil
}

// TargetPreferences narrow the targets a router may choose from before it
// picks one by weight.
type TargetPreferences struct {
	// Selection is the router's target_selection, applied in order. A value
	// this version does not know is skipped.
	Selection []string
	// KeepsInboundModel reports whether a target leaves the request on the
	// model it arrived with; nil skips inbound_model.
	KeepsInboundModel func(configstoreTables.TableModelRouterTarget) bool
}

// SelectModelRouterTarget picks a router's target for tier, splitting by
// weight when the tier has several. ok is false when the router has no target
// for the tier. A conditional router's targets carry no tier, so its pick is
// the one for the empty tier.
//
// Before the weighted pick, each of prefs.Selection keeps only the targets
// that meet it, and is skipped when none does, so a preference never leaves
// the router without a target. applied lists the preferences that narrowed
// the targets, in order, and is nil when none did.
func SelectModelRouterTarget(targets []configstoreTables.TableModelRouterTarget, tier string, prefs TargetPreferences) (target configstoreTables.TableModelRouterTarget, applied []string, ok bool) {
	// Filter by tier and weight together. A negative weight can only come
	// from malformed stored data. Zero weights participate in the uniform
	// pick when the whole tier has weight zero.
	valid := make([]configstoreTables.TableModelRouterTarget, 0, len(targets))
	for i := range targets {
		if targets[i].Tier == tier && targets[i].Weight >= 0 {
			valid = append(valid, targets[i])
		}
	}
	for _, preference := range prefs.Selection {
		var keep func(configstoreTables.TableModelRouterTarget) bool
		switch preference {
		case configstoreTables.ModelRouterTargetSelectionInboundModel:
			keep = prefs.KeepsInboundModel
		}
		if keep == nil {
			continue
		}
		if narrowed := keepTargets(valid, keep); len(narrowed) > 0 {
			valid = narrowed
			applied = append(applied, preference)
		}
	}
	i := pickTargetByWeight(valid)
	if i < 0 {
		return configstoreTables.TableModelRouterTarget{}, applied, false
	}
	return valid[i], applied, true
}

// keepTargets moves the targets keep accepts to the front of targets, in
// their order, and returns them. When it accepts none, targets is left as it
// was.
func keepTargets(targets []configstoreTables.TableModelRouterTarget, keep func(configstoreTables.TableModelRouterTarget) bool) []configstoreTables.TableModelRouterTarget {
	n := 0
	for i := range targets {
		if keep(targets[i]) {
			targets[n] = targets[i]
			n++
		}
	}
	return targets[:n]
}

// pickTargetByWeight returns the index of one of valid, each picked in
// proportion to its weight, or uniformly when every weight is zero; -1 when
// valid is empty. It returns an index so the target is copied once, by the
// caller.
func pickTargetByWeight(valid []configstoreTables.TableModelRouterTarget) int {
	if len(valid) == 0 {
		return -1
	}

	total := 0.0
	for i := range valid {
		total += valid[i].Weight
	}

	// All weights are 0 — select uniformly at random among valid targets.
	if total == 0 {
		return rand.IntN(len(valid))
	}

	if len(valid) == 1 {
		return 0
	}

	r := rand.Float64() * total
	cumulative := 0.0
	for i := range valid {
		cumulative += valid[i].Weight
		if r < cumulative {
			return i
		}
	}
	return len(valid) - 1
}

// valueOrEmpty dereferences an optional scope ID.
func valueOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// noMatchValues is the part of a "no match" trail line that is the same for every router a
// request is checked against: its model, provider and request type, and how much of its budget,
// tokens and requests it has used. The router walk builds it once per request.
func noMatchValues(variables map[string]any) string {
	return fmt.Sprintf("model=%q, provider=%q, request_type=%q, budget_used=%.1f%%, tokens_used=%.1f%%, request=%.1f%%",
		variables["model"], variables["provider"], variables["request_type"], variables["budget_used"], variables["tokens_used"], variables["request"])
}

// celMapKeys are the headers and params keys a CEL expression reads. They are found when the
// expression is loaded, not on every request it is checked against.
type celMapKeys struct{ headers, params []string }

// celMapKeysOf finds the headers and params keys expr reads.
func celMapKeysOf(expr string) celMapKeys {
	return celMapKeys{headers: extractMapKeysFromCEL(expr, "headers"), params: extractMapKeysFromCEL(expr, "params")}
}

// noMatchKeys is the part of a "no match" trail line that depends on the condition: for each
// headers or params key it reads, whether the request has it. Values are never written, only
// presence, since a header can carry a secret.
func noMatchKeys(keys celMapKeys, variables map[string]any) string {
	var b strings.Builder
	for _, m := range [...]struct {
		name string
		keys []string
	}{{"headers", keys.headers}, {"params", keys.params}} {
		values, ok := variables[m.name].(map[string]string)
		if len(m.keys) == 0 || !ok {
			continue
		}
		b.WriteString(", " + m.name + "(")
		for i, k := range m.keys {
			if i > 0 {
				b.WriteString(", ")
			}
			if _, exists := values[k]; exists {
				b.WriteString(k + "=<present>")
			} else {
				b.WriteString(k + "=<missing>")
			}
		}
		b.WriteByte(')')
	}
	return b.String()
}
