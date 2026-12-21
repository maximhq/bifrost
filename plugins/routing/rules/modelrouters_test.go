package rules

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routerRouting builds enabled routing in a scope.
func routerRouting(scope, scopeID string, priority int, cel string) configstore.ModelRouterRouting {
	routing := configstore.ModelRouterRouting{Enabled: true, Scope: scope, Priority: priority, CelExpression: cel}
	if scopeID != "" {
		routing.ScopeID = bifrost.Ptr(scopeID)
	}
	return routing
}

// newTestModelRouterMatcher builds an empty matcher over a live store of its own.
func newTestModelRouterMatcher(t testing.TB) *ModelRouterMatcher {
	t.Helper()
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	matcher, err := NewModelRouterMatcher(live)
	require.NoError(t, err)
	return matcher
}

// matchID returns the id of the router that takes the request, or "".
func matchID(t *testing.T, matcher *ModelRouterMatcher, evaluation *EvaluationContext) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	id, err := matcher.Match(ctx, evaluation)
	require.NoError(t, err)
	return id
}

// TestModelRouterMatcherOrder pins that routers are walked in the routing
// rules' order: narrowest scope first, then priority, the first match only.
func TestModelRouterMatcherOrder(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("global-late", "Global late", routerRouting("global", "", 5, "")))
	require.NoError(t, matcher.Set("global-early", "Global early", routerRouting("global", "", 1, "")))
	require.NoError(t, matcher.Set("team", "Team", routerRouting("team", "team-1", 9, "")))
	require.NoError(t, matcher.Set("vk", "VK", routerRouting("virtual_key", "vk-1", 9, `model == "never"`)))

	assert.Equal(t, "global-early", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o"}), "priority orders a scope")
	assert.Equal(t, "team", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{TeamID: "team-1"}}),
		"a narrower scope wins whatever its priority")
	assert.Equal(t, "team", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-1"}}),
		"a narrower router whose condition fails passes to the next scope")
	assert.Equal(t, "global-early", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{TeamID: "team-2"}}),
		"another team's router never matches")
}

// TestModelRouterMatcherConditions pins how conditions are read: an empty one
// takes everything in scope, a condition sees the model the routing rules
// settled on, and a disabled router never matches.
func TestModelRouterMatcherConditions(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("mini-only", "Mini only", routerRouting("global", "", 0, `model == "gpt-4o-mini"`)))
	disabled := routerRouting("global", "", 1, "")
	disabled.Enabled = false
	require.NoError(t, matcher.Set("disabled", "Disabled", disabled))
	require.NoError(t, matcher.Set("header", "Header", routerRouting("global", "", 2, `headers["x-app"] == "helpdesk"`)))

	assert.Equal(t, "mini-only", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o-mini"}))
	assert.Equal(t, "", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o"}), "a missing header is a non-match, not an error")
	assert.Equal(t, "header", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Headers: map[string]string{"x-app": "helpdesk"}}))
}

// TestModelRouterMatcherWalk pins the walk the model router step runs: every
// router whose condition holds is visited in order until one ends the walk, a
// router that passes the request on hands it to the next that matches, a
// router the caller skips is passed over, and a walk nothing ends visits
// every match.
func TestModelRouterMatcherWalk(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("vk", "VK", routerRouting("virtual_key", "vk-1", 0, "")))
	require.NoError(t, matcher.Set("team-miss", "Team miss", routerRouting("team", "team-1", 0, `model == "never"`)))
	require.NoError(t, matcher.Set("team", "Team", routerRouting("team", "team-1", 1, "")))
	require.NoError(t, matcher.Set("global-first", "Global first", routerRouting("global", "", 0, "")))
	require.NoError(t, matcher.Set("global-second", "Global second", routerRouting("global", "", 1, "")))
	evaluation := &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-1"}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// walk returns the routers visited by a walk that ends at stopAt.
	walk := func(skip func(string) bool, stopAt string) []string {
		t.Helper()
		var visited []string
		require.NoError(t, matcher.Walk(ctx, evaluation, skip, func(router MatchedRouter) bool {
			visited = append(visited, router.ID)
			return router.ID == stopAt
		}))
		return visited
	}
	assert.Equal(t, []string{"vk"}, walk(nil, "vk"), "the router that ends the walk is the last one asked")
	assert.Equal(t, []string{"vk", "team", "global-first"}, walk(nil, "global-first"),
		"a router that passes the request on hands it to the next that matches")
	assert.Equal(t, []string{"vk", "team", "global-first", "global-second"}, walk(nil, ""), "a walk nothing ends visits every match, in order")
	assert.Equal(t, []string{"team", "global-second"}, walk(func(id string) bool { return id == "vk" || id == "global-first" }, ""),
		"a skipped router is passed over")

	require.NoError(t, matcher.Walk(ctx, evaluation, nil, nil), "a walk with no visitor does nothing")
	var nilMatcher *ModelRouterMatcher
	require.NoError(t, nilMatcher.Walk(ctx, evaluation, nil, func(MatchedRouter) bool { return true }))
}

// TestModelRouterMatcherWalkCarriesEachRoutersRouting pins that the walk hands
// each router over with the chain, empty_target and target_selection of the
// routing it was set with, and that setting the routing again replaces them.
func TestModelRouterMatcherWalkCarriesEachRoutersRouting(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	chained := routerRouting("global", "", 0, "")
	chained.Chain = true
	passing := routerRouting("global", "", 1, "")
	passing.EmptyTarget = configstoreTables.ModelRouterEmptyTargetNextRouter
	require.NoError(t, matcher.Set("chained", "Chained", chained))
	require.NoError(t, matcher.Set("passing", "Passing", passing))
	require.NoError(t, matcher.Set("plain", "Plain", routerRouting("global", "", 2, "")))
	keeping := routerRouting("global", "", 3, "")
	keeping.TargetSelection = []string{configstoreTables.ModelRouterTargetSelectionInboundModel}
	require.NoError(t, matcher.Set("keeping", "Keeping", keeping))
	keeping.TargetSelection[0] = "changed after Set"
	evaluation := &EvaluationContext{Model: "gpt-4o"}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	walk := func() []MatchedRouter {
		t.Helper()
		var visited []MatchedRouter
		require.NoError(t, matcher.Walk(ctx, evaluation, nil, func(router MatchedRouter) bool {
			visited = append(visited, router)
			return false
		}))
		return visited
	}
	assert.Equal(t, []MatchedRouter{
		{ID: "chained", Chain: true},
		{ID: "passing", NextRouter: true},
		{ID: "plain"},
		{ID: "keeping", TargetSelection: []string{configstoreTables.ModelRouterTargetSelectionInboundModel}},
	}, walk(), "the matcher keeps its own copy of the preferences")

	require.NoError(t, matcher.Set("chained", "Chained", routerRouting("global", "", 0, "")))
	assert.Equal(t, MatchedRouter{ID: "chained"}, walk()[0], "the routing set last is the one carried")
}

// TestModelRouterMatcherSetAndDelete pins that a router moves with its scope,
// turning it off forgets it, a bad condition leaves the recorded routing as
// it was, and HasRoutes follows what is recorded.
func TestModelRouterMatcherSetAndDelete(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	assert.False(t, matcher.HasRoutes())
	var nilMatcher *ModelRouterMatcher
	assert.False(t, nilMatcher.HasRoutes(), "a plugin built without the matcher skips the step")

	require.NoError(t, matcher.Set("support", "Support", routerRouting("team", "team-1", 0, "")))
	assert.True(t, matcher.HasRoutes())
	require.NoError(t, matcher.Set("support", "Support", routerRouting("global", "", 0, "")))
	assert.Equal(t, "support", matchID(t, matcher, &EvaluationContext{Model: "m"}), "the router moved to global")
	_, inTeam := matcher.routes.Get(scopeKey("team", "team-1"))
	assert.False(t, inTeam, "and left the team's scope")

	require.Error(t, matcher.Set("support", "Support", routerRouting("global", "", 0, `model ==`)))
	assert.Equal(t, "support", matchID(t, matcher, &EvaluationContext{Model: "m"}), "a failed update keeps the recorded routing")

	off := routerRouting("global", "", 0, "")
	off.Enabled = false
	require.NoError(t, matcher.Set("support", "Support", off))
	assert.False(t, matcher.HasRoutes(), "a router turned off is forgotten")

	require.NoError(t, matcher.Set("support", "Support", routerRouting("global", "", 0, "")))
	matcher.Delete("support")
	assert.False(t, matcher.HasRoutes())
	assert.Equal(t, "", matchID(t, matcher, &EvaluationContext{Model: "m"}))
	matcher.Delete("support")
}

// TestValidateModelRouterCEL pins that a router's condition compiles like a
// routing rule's but cannot use complexity_tier.
func TestValidateModelRouterCEL(t *testing.T) {
	assert.NoError(t, ValidateModelRouterCEL(""))
	assert.NoError(t, ValidateModelRouterCEL(`model == "gpt-4o" && headers["x-app"] == "helpdesk"`))
	assert.Error(t, ValidateModelRouterCEL(`model ==`))
	assert.ErrorContains(t, ValidateModelRouterCEL(`complexity_tier == "COMPLEX"`), "complexity_tier")

	matcher := newTestModelRouterMatcher(t)
	require.Error(t, matcher.Set("tier", "Tier", routerRouting("global", "", 0, `complexity_tier == "SIMPLE"`)))
	assert.False(t, matcher.HasRoutes())
}

// TestSelectModelRouterTarget pins target selection: only the tier's targets
// are candidates, a single one always wins, and weights split the rest.
func TestSelectModelRouterTarget(t *testing.T) {
	targets := []configstoreTables.TableModelRouterTarget{
		{Tier: configstoreTables.ModelRouterTierSimple, Model: bifrost.Ptr("mini"), Weight: 1},
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("opus"), Weight: 0.5},
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("sonnet"), Weight: 0.5},
	}
	got, _, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierSimple, TargetPreferences{})
	require.True(t, ok)
	assert.Equal(t, "mini", *got.Model)

	_, _, ok = SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierMedium, TargetPreferences{})
	assert.False(t, ok, "a tier without targets keeps the request's model")

	seen := map[string]bool{}
	for range 200 {
		got, _, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, TargetPreferences{})
		require.True(t, ok)
		seen[*got.Model] = true
	}
	assert.Equal(t, map[string]bool{"opus": true, "sonnet": true}, seen, "both weighted targets are used and no other tier's")
}

// TestSelectModelRouterTargetPreferences pins how target preferences narrow
// a tier's targets before the weighted pick: inbound_model keeps the targets
// that leave the request on the model it arrived with, a preference no target
// meets is skipped so the router still has its whole pool, and a preference
// this version does not know, or one without its check, changes nothing.
func TestSelectModelRouterTargetPreferences(t *testing.T) {
	targets := []configstoreTables.TableModelRouterTarget{
		{Tier: configstoreTables.ModelRouterTierMedium, Model: bifrost.Ptr("haiku"), Weight: 1},
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("opus"), Weight: 0.9},
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("sonnet"), Weight: 0.1},
	}
	stored := slices.Clone(targets)
	inbound := func(model string) TargetPreferences {
		return TargetPreferences{
			Selection:         []string{configstoreTables.ModelRouterTargetSelectionInboundModel},
			KeepsInboundModel: func(t configstoreTables.TableModelRouterTarget) bool { return *t.Model == model },
		}
	}

	for range 200 {
		got, applied, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, inbound("sonnet"))
		require.True(t, ok)
		require.Equal(t, "sonnet", *got.Model, "the inbound model wins over a heavier target in the same tier")
		require.Equal(t, []string{configstoreTables.ModelRouterTargetSelectionInboundModel}, applied)
	}

	got, applied, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierMedium, inbound("sonnet"))
	require.True(t, ok)
	assert.Equal(t, "haiku", *got.Model, "a tier whose pool lacks the inbound model still takes the request")
	assert.Nil(t, applied, "a preference no target meets is skipped")

	seen := map[string]bool{}
	for range 400 {
		got, applied, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, inbound("gpt-4o"))
		require.True(t, ok)
		require.Nil(t, applied)
		seen[*got.Model] = true
	}
	assert.Equal(t, map[string]bool{"opus": true, "sonnet": true}, seen, "with no match the tier's targets split by weight as before")

	_, _, ok = SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierSimple, inbound("haiku"))
	assert.False(t, ok, "a preference never gives a tier a target it does not have")

	for _, prefs := range []TargetPreferences{
		{Selection: []string{"from a later version"}, KeepsInboundModel: inbound("sonnet").KeepsInboundModel},
		{Selection: []string{configstoreTables.ModelRouterTargetSelectionInboundModel}},
	} {
		_, applied, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, prefs)
		require.True(t, ok)
		assert.Nil(t, applied, "%v", prefs.Selection)
	}
	assert.Equal(t, stored, targets, "selection never reorders the router's stored targets")

	allocs := testing.AllocsPerRun(100, func() {
		SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, TargetPreferences{})
	})
	assert.LessOrEqual(t, allocs, 1.0, "a router without preferences pays nothing for them")
}

// BenchmarkModelRouterMatcher measures the per-request model router step's
// gate and match: a gateway with no enabled router pays only HasRoutes; one
// with routers pays the scope walk and, when a router has a condition, one
// CEL evaluation per router tried.
func BenchmarkModelRouterMatcher(b *testing.B) {
	// Each request has its own context, and the walk writes its routing trail there.
	requestCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	evaluation := &EvaluationContext{
		Scope:    GovernanceScope{TeamID: "team-1", VirtualKeyID: "vk-1"},
		Provider: schemas.OpenAI, Model: "support-assistant", RequestType: "chat_completion",
		Headers: map[string]string{"x-app": "helpdesk"},
	}
	b.Run("no enabled router", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		b.ReportAllocs()
		for b.Loop() {
			if matcher.HasRoutes() {
				b.Fatal("an empty matcher reports routes")
			}
		}
	})
	b.Run("global router with a condition matches", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		require.NoError(b, matcher.Set("support", "Support", routerRouting("global", "", 0, `model == "support-assistant"`)))
		b.ReportAllocs()
		for b.Loop() {
			if !matcher.HasRoutes() {
				b.Fatal("no routes")
			}
			if id, _ := matcher.Match(requestCtx(), evaluation); id != "support" {
				b.Fatalf("matched %q", id)
			}
		}
	})
	// A gateway whose routers all belong to other virtual keys: the request's
	// scope chain holds none, so its condition variables are never built.
	b.Run("routers only in other scopes", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		for i := range 100 {
			require.NoError(b, matcher.Set(fmt.Sprintf("vk-router-%03d", i), "VK router", routerRouting("virtual_key", fmt.Sprintf("other-vk-%03d", i), 0, `model == "support-assistant"`)))
		}
		b.ReportAllocs()
		for b.Loop() {
			if id, _ := matcher.Match(requestCtx(), evaluation); id != "" {
				b.Fatalf("matched %q", id)
			}
		}
	})
	b.Run("three scopes, none matches", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		require.NoError(b, matcher.Set("vk", "VK", routerRouting("virtual_key", "vk-1", 0, `model == "never"`)))
		require.NoError(b, matcher.Set("team", "Team", routerRouting("team", "team-1", 0, `headers["x-app"] == "other"`)))
		require.NoError(b, matcher.Set("global", "Global", routerRouting("global", "", 0, `model == "gpt-4o-mini"`)))
		b.ReportAllocs()
		for b.Loop() {
			if id, _ := matcher.Match(requestCtx(), evaluation); id != "" {
				b.Fatalf("matched %q", id)
			}
		}
	})
	// The worst case for a gateway holding many routers in one scope: every
	// condition before the one that takes the request is evaluated.
	b.Run("a thousand global routers, the last matches", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		for i := range 999 {
			require.NoError(b, matcher.Set(fmt.Sprintf("router-%04d", i), "Router", routerRouting("global", "", i, fmt.Sprintf(`model == "model-%d"`, i))))
		}
		require.NoError(b, matcher.Set("last", "Last", routerRouting("global", "", 999, `model == "support-assistant"`)))
		b.ReportAllocs()
		for b.Loop() {
			if id, _ := matcher.Match(requestCtx(), evaluation); id != "last" {
				b.Fatalf("matched %q", id)
			}
		}
	})
	b.Run("a thousand global routers, the first matches", func(b *testing.B) {
		matcher := newTestModelRouterMatcher(b)
		require.NoError(b, matcher.Set("first", "First", routerRouting("global", "", 0, `model == "support-assistant"`)))
		for i := 1; i < 1000; i++ {
			require.NoError(b, matcher.Set(fmt.Sprintf("router-%04d", i), "Router", routerRouting("global", "", i, fmt.Sprintf(`model == "model-%d"`, i))))
		}
		b.ReportAllocs()
		for b.Loop() {
			if id, _ := matcher.Match(requestCtx(), evaluation); id != "first" {
				b.Fatalf("matched %q", id)
			}
		}
	})
}

// TestModelRouterMatcherWalksEveryScope pins the whole scope chain, including
// the user and customer levels: virtual key, user, team, customer, global.
// Priorities are compared only within a scope, so the same priority in two
// scopes never ties.
func TestModelRouterMatcherWalksEveryScope(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("global", "Global", routerRouting("global", "", 0, "")))
	require.NoError(t, matcher.Set("customer", "Customer", routerRouting("customer", "customer-1", 0, "")))
	require.NoError(t, matcher.Set("team", "Team", routerRouting("team", "team-1", 0, "")))
	require.NoError(t, matcher.Set("user", "User", routerRouting("user", "user-1", 0, "")))
	require.NoError(t, matcher.Set("vk", "VK", routerRouting("virtual_key", "vk-1", 0, "")))

	everyone := GovernanceScope{VirtualKeyID: "vk-1", UserID: "user-1", TeamID: "team-1", CustomerID: "customer-1"}
	steps := []struct {
		drop func(scope *GovernanceScope)
		want string
	}{
		{drop: func(*GovernanceScope) {}, want: "vk"},
		{drop: func(scope *GovernanceScope) { scope.VirtualKeyID = "" }, want: "user"},
		{drop: func(scope *GovernanceScope) { scope.UserID = "" }, want: "team"},
		{drop: func(scope *GovernanceScope) { scope.TeamID = "" }, want: "customer"},
		{drop: func(scope *GovernanceScope) { scope.CustomerID = "" }, want: "global"},
	}
	scope := everyone
	for _, step := range steps {
		step.drop(&scope)
		assert.Equal(t, step.want, matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: scope}))
	}

	// A scope id is only read at its own level: a team's id never selects a
	// customer's router, even when the two ids are the same string.
	require.NoError(t, matcher.Set("customer", "Customer", routerRouting("customer", "shared-id", 0, "")))
	assert.Equal(t, "global", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{TeamID: "shared-id"}}))
	assert.Equal(t, "customer", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{CustomerID: "shared-id"}}))

	// A customer the request is attributed to beside the primary one reaches its router too.
	assert.Equal(t, "customer", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{CustomerID: "cust-other", CustomerIDs: []string{"cust-other", "shared-id"}}}))
}

// TestModelRouterMatcherSkipsConditionsThatFail pins what a condition that
// fails to evaluate costs: only its own router. The request is told which
// router was skipped, by the name it has now, and the next router is tried.
func TestModelRouterMatcherSkipsConditionsThatFail(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	failing := routerRouting("global", "", 0, `int(headers["x-n"]) > 3`)
	require.NoError(t, matcher.Set("fragile", "Fragile", failing))
	require.NoError(t, matcher.Set("catch-all", "Catch all", routerRouting("global", "", 1, "")))
	evaluation := &EvaluationContext{Model: "gpt-4o", Headers: map[string]string{"x-n": "not-a-number"}}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	id, err := matcher.Match(ctx, evaluation)
	require.NoError(t, err, "a failing condition is not a failed match")
	assert.Equal(t, "catch-all", id)
	// warnings returns what the walk warned about, among the lines it wrote.
	warnings := func(ctx *schemas.BifrostContext) []schemas.RoutingEngineLogEntry {
		var warned []schemas.RoutingEngineLogEntry
		for _, entry := range ctx.GetRoutingEngineLogs() {
			if entry.Level == schemas.LogLevelWarn {
				warned = append(warned, entry)
			}
		}
		return warned
	}
	logs := warnings(ctx)
	require.Len(t, logs, 1)
	assert.Equal(t, schemas.RoutingEngineModelRouter, logs[0].Engine)
	assert.Contains(t, logs[0].Message, "Model router 'Fragile' skipped: its condition failed to evaluate")

	// A rename reaches the log with the routing it is saved beside.
	require.NoError(t, matcher.Set("fragile", "Renamed", failing))
	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err = matcher.Match(ctx, evaluation)
	require.NoError(t, err)
	require.Len(t, warnings(ctx), 1)
	assert.Contains(t, warnings(ctx)[0].Message, "Model router 'Renamed' skipped")

	// With a value the condition can read, the same router takes the request.
	assert.Equal(t, "fragile", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o", Headers: map[string]string{"x-n": "7"}}))

	// A nil request context is tolerated: the skip is just not logged.
	id, err = matcher.Match(nil, evaluation)
	require.NoError(t, err)
	assert.Equal(t, "catch-all", id)
}

// trailOf returns the messages a walk wrote to the request's routing trail.
func trailOf(ctx *schemas.BifrostContext) []string {
	var lines []string
	for _, entry := range ctx.GetRoutingEngineLogs() {
		lines = append(lines, entry.Message)
	}
	return lines
}

// TestModelRouterWalkTrail pins what a walk writes to a request's routing
// trail, which reads as the routing rules' did: what is being routed and the
// scopes in their order, how many routers each scope with some holds, and each
// router passed over, with the values its condition read. A scope with no
// router, and a walk given no request context, write nothing.
func TestModelRouterWalkTrail(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("team", "Team", routerRouting("team", "team-1", 0, `headers["x-app"] == "helpdesk" && params["tier"] == "pro"`)))
	require.NoError(t, matcher.Set("mini", "Mini only", routerRouting("global", "", 0, `model == "gpt-4o-mini"`)))
	require.NoError(t, matcher.Set("chained", "Chained", routerRouting("global", "", 1, "")))
	require.NoError(t, matcher.Set("last", "Last", routerRouting("global", "", 2, "")))
	evaluation := &EvaluationContext{
		Model: "gpt-4o", Provider: "openai", RequestType: "chat_completion",
		Scope:   GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-1"},
		Headers: map[string]string{"x-app": "helpdesk"},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	stopAt := func(id string) func(MatchedRouter) bool {
		return func(visited MatchedRouter) bool { return visited.ID == id }
	}

	require.NoError(t, matcher.Walk(ctx, evaluation, nil, stopAt("chained")))
	first := []string{
		"Evaluating model routers for model=gpt-4o, provider=openai, requestType=chat_completion",
		"Scope chain: [virtual_key(vk-1) team(team-1) global]",
		"Evaluating scope team: 1 routers",
		`Model router 'Team' [headers["x-app"] == "helpdesk" && params["tier"] == "pro"] → no match (model="gpt-4o", provider="openai", request_type="chat_completion", budget_used=0.0%, tokens_used=0.0%, request=0.0%, headers(x-app=<present>), params(tier=<missing>))`,
		"Evaluating scope global: 3 routers",
		`Model router 'Mini only' [model == "gpt-4o-mini"] → no match (model="gpt-4o", provider="openai", request_type="chat_completion", budget_used=0.0%, tokens_used=0.0%, request=0.0%)`,
	}
	assert.Equal(t, first, trailOf(ctx), "the virtual key has no router, so its scope writes nothing")

	// A later pass of a chain: the router that already fired is passed over by name.
	evaluation.Model = "gpt-4o-large"
	require.NoError(t, matcher.Walk(ctx, evaluation, func(id string) bool { return id == "chained" }, stopAt("last")))
	second := trailOf(ctx)[len(first):]
	assert.Contains(t, second, "Model router 'Chained' skipped: already fired in this chain")
	assert.Contains(t, second, `Model router 'Mini only' [model == "gpt-4o-mini"] → no match (model="gpt-4o-large", provider="openai", request_type="chat_completion", budget_used=0.0%, tokens_used=0.0%, request=0.0%)`)

	// A walk given no request context writes nothing, and still finds the router.
	id, err := matcher.Match(nil, evaluation)
	require.NoError(t, err)
	assert.Equal(t, "chained", id)

	// A request whose scopes hold no router has no trail at all.
	empty := newTestModelRouterMatcher(t)
	require.NoError(t, empty.Set("elsewhere", "Elsewhere", routerRouting("team", "team-9", 0, "")))
	quiet := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err = empty.Match(quiet, &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{TeamID: "team-1"}})
	require.NoError(t, err)
	assert.Empty(t, quiet.GetRoutingEngineLogs())
}

// TestModelRouterWalkTrailIsBounded pins the size of the trail on a gateway
// with many routers: a walk that passes over every router writes
// modelRouterTrailLimit "no match" lines and one line counting the others, and
// the router that takes a request is still found past the limit.
func TestModelRouterWalkTrailIsBounded(t *testing.T) {
	const routers = 1000
	matcher := newTestModelRouterMatcher(t)
	for i := range routers {
		id := fmt.Sprintf("r%04d", i)
		require.NoError(t, matcher.Set(id, id, routerRouting("global", "", i, fmt.Sprintf(`model == "model-%d"`, i))))
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := matcher.Match(ctx, &EvaluationContext{Model: "gpt-4o"})
	require.NoError(t, err)
	trail := trailOf(ctx)
	require.Len(t, trail, 3+modelRouterTrailLimit+1, "three opening lines, the limit of no match lines, and the count")
	assert.Equal(t, "Evaluating scope global: 1000 routers", trail[2])
	for _, line := range trail[3 : 3+modelRouterTrailLimit] {
		assert.Contains(t, line, "→ no match")
	}
	assert.Equal(t, fmt.Sprintf("%d more model routers did not match", routers-modelRouterTrailLimit), trail[len(trail)-1])

	taken := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	id, err := matcher.Match(taken, &EvaluationContext{Model: "model-900"})
	require.NoError(t, err)
	assert.Equal(t, "r0900", id)
	assert.Equal(t, fmt.Sprintf("%d more model routers did not match", 900-modelRouterTrailLimit), trailOf(taken)[len(trailOf(taken))-1])
}

// TestModelRouterMatcherReplacesARoutersRoute pins that a router only ever
// has one route: saving its routing again, with another priority or another
// condition, replaces the old route instead of adding a second one.
func TestModelRouterMatcherReplacesARoutersRoute(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("first", "First", routerRouting("global", "", 0, "")))
	require.NoError(t, matcher.Set("second", "Second", routerRouting("global", "", 1, "")))
	assert.Equal(t, "first", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o"}))

	require.NoError(t, matcher.Set("first", "First", routerRouting("global", "", 9, "")))
	assert.Equal(t, "second", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o"}), "the router moved behind the other")
	group, _ := matcher.routes.Get(scopeKey("global", ""))
	assert.Len(t, group, 2, "a router is listed once, whatever was saved for it")

	require.NoError(t, matcher.Set("second", "Second", routerRouting("global", "", 1, `model == "gpt-4o-mini"`)))
	assert.Equal(t, "first", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o"}), "the old condition no longer applies")
	assert.Equal(t, "second", matchID(t, matcher, &EvaluationContext{Model: "gpt-4o-mini"}))

	matcher.Delete("first")
	matcher.Delete("second")
	assert.False(t, matcher.HasRoutes(), "an emptied scope is forgotten, so the step is skipped again")
}

// TestSelectModelRouterTargetFollowsWeights pins that a tier's targets split
// its requests by weight, not evenly: nine in ten for a 0.9 target. The
// bounds are seven standard deviations wide, so the test does not flake.
func TestSelectModelRouterTargetFollowsWeights(t *testing.T) {
	targets := []configstoreTables.TableModelRouterTarget{
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("mostly"), Weight: 0.9},
		{Tier: configstoreTables.ModelRouterTierComplex, Model: bifrost.Ptr("rarely"), Weight: 0.1},
		{Tier: configstoreTables.ModelRouterTierSimple, Model: bifrost.Ptr("other-tier"), Weight: 1},
	}
	const requests = 4000
	picked := map[string]int{}
	for range requests {
		got, _, ok := SelectModelRouterTarget(targets, configstoreTables.ModelRouterTierComplex, TargetPreferences{})
		require.True(t, ok)
		picked[*got.Model]++
	}
	assert.Zero(t, picked["other-tier"])
	assert.InDelta(t, 0.9*requests, picked["mostly"], 0.035*requests)
	assert.Equal(t, requests, picked["mostly"]+picked["rarely"])

	_, _, ok := SelectModelRouterTarget(nil, configstoreTables.ModelRouterTierComplex, TargetPreferences{})
	assert.False(t, ok, "a router without targets keeps every request's model")
}

// TestModelRouterMatcherConcurrentWrites saves and removes routes while
// requests are matched. Under -race it pins that a match never reads a slice
// a save is writing, and that every match returns a router that exists.
func TestModelRouterMatcherConcurrentWrites(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	require.NoError(t, matcher.Set("steady", "Steady", routerRouting("global", "", 100, "")))
	known := map[string]bool{"steady": true, "a": true, "b": true, "c": true}

	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	for index, id := range []string{"a", "b", "c"} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				switch i % 3 {
				case 0:
					_ = matcher.Set(id, id, routerRouting("global", "", index, `model == "gpt-4o"`))
				case 1:
					_ = matcher.Set(id, id, routerRouting("team", "team-1", index, ""))
				default:
					matcher.Delete(id)
				}
			}
		}()
	}
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			evaluation := &EvaluationContext{Model: "gpt-4o", Scope: GovernanceScope{TeamID: "team-1"}}
			for range 500 {
				id, err := matcher.Match(nil, evaluation)
				if err != nil || !known[id] {
					t.Errorf("matched %q, err %v", id, err)
					return
				}
			}
		}()
	}
	readers.Wait()
	close(stop)
	writers.Wait()
}

// TestNoMatchTrailLine pins a router's "no match" trail line: the request's model, provider,
// request type and usage, then, for each headers or params key its condition reads, whether the
// request has it, never its value.
func TestNoMatchTrailLine(t *testing.T) {
	variables := map[string]any{
		"model": "gpt-4o", "provider": "openai", "request_type": "chat_completion",
		"budget_used": 12.5, "tokens_used": 0.0, "request": 3.0,
		"headers": map[string]string{"x-env": "prod"}, "params": map[string]string{},
	}
	keys := celMapKeysOf(`headers["x-env"] == "prod" && params.tier == "gold" && headers['x-team'] != ""`)
	assert.Equal(t,
		`model="gpt-4o", provider="openai", request_type="chat_completion", budget_used=12.5%, tokens_used=0.0%, request=3.0%, headers(x-env=<present>, x-team=<missing>), params(tier=<missing>)`,
		noMatchValues(variables)+noMatchKeys(keys, variables))
	assert.Empty(t, noMatchKeys(celMapKeysOf(`model == "gpt-4o"`), variables), "a condition that reads no headers or params adds nothing")
}

// Match returns the id of the first enabled router whose condition holds, in the order Walk visits
// them; "" when none does. The router walk itself goes through Walk; tests read a first match here.
func (m *ModelRouterMatcher) Match(ctx *schemas.BifrostContext, evaluation *EvaluationContext) (string, error) {
	matched := ""
	err := m.Walk(ctx, evaluation, nil, func(router MatchedRouter) bool {
		matched = router.ID
		return true
	})
	return matched, err
}

func TestConditionalTargetSelection(t *testing.T) {
	targets := []configstoreTables.TableModelRouterTarget{
		{Tier: configstoreTables.ModelRouterTierSimple, Weight: 1},
		{Weight: -1},
		{Model: bifrost.Ptr("only"), Weight: 0},
	}
	got, _, ok := SelectModelRouterTarget(targets, "", TargetPreferences{})
	require.True(t, ok)
	require.Equal(t, targets[2], got)
	_, _, ok = SelectModelRouterTarget(targets[:2], "", TargetPreferences{})
	require.False(t, ok)
	allocs := testing.AllocsPerRun(100, func() { SelectModelRouterTarget(targets, "", TargetPreferences{}) })
	require.LessOrEqual(t, allocs, 1.0, "filter tier and weight in a single pass")
}

func BenchmarkSelectModelRouterTarget(b *testing.B) {
	for _, n := range []int{1, 20} {
		targets := make([]configstoreTables.TableModelRouterTarget, n)
		for i := range targets {
			targets[i].Weight = float64(i + 1)
		}
		b.Run(fmt.Sprintf("targets=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				SelectModelRouterTarget(targets, "", TargetPreferences{})
			}
		})
	}
}
