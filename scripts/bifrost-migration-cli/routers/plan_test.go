package routers

import (
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedRouter is a router the upgrade made from ruleIDs.
func storedRouter(id string, priority int, targets []tables.TableModelRouterTarget, ruleIDs ...string) configstore.ModelRouter {
	return configstore.ModelRouter{
		ID: id, Name: id, Mode: tables.ModelRouterModeConditional,
		Meta:    &tables.ModelRouterMeta{RoutingRuleIDs: ruleIDs},
		Targets: targets,
		Routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: priority},
	}
}

func hasLine(lines []string, prefix string) bool {
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// TestPlanFromStoreNamesKeysAsTheFileDoes pins that a key a file rule names by provider_key_name
// is named that way in its router, on targets and fallbacks alike, while a key the rule gives by id
// keeps its id.
func TestPlanFromStoreNamesKeysAsTheFileDoes(t *testing.T) {
	named := tables.TableRoutingTarget{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("prod"), Weight: 0.5}
	byID := tables.TableRoutingTarget{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("azure-key"), Weight: 0.5}
	fileRule := tables.TableRoutingRule{ID: "rr-1", Name: "pinned", CelExpression: "true", Targets: []tables.TableRoutingTarget{named, byID},
		ParsedFallbacks: []tables.RoutingFallback{{Fallback: schemas.Fallback{Provider: "anthropic", Model: "claude-sonnet"}, ProviderKeyName: bifrost.Ptr("backup")}}}
	stored := &stored{
		rules: []tables.TableRoutingRule{{ID: "rr-1", Name: "pinned", Scope: "global", CelExpression: "true"}},
		// The upgrade put the rule's fallbacks on each of the router's targets, with the key's id.
		routers: []configstore.ModelRouter{func() configstore.ModelRouter {
			chain := func() []tables.RoutingFallback {
				return []tables.RoutingFallback{{Fallback: schemas.Fallback{Provider: "anthropic", Model: "claude-sonnet", KeyID: "key-backup"}}}
			}
			return storedRouter("rr-1", 0, []tables.TableModelRouterTarget{
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("key-prod"), Weight: 0.5, ParsedFallbacks: chain()},
				{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("azure-key"), Weight: 0.5, ParsedFallbacks: chain()},
			}, "rr-1")
		}()},
		keys: []storedKey{{Provider: "openai", Name: "prod", KeyID: "key-prod"}, {Provider: "anthropic", Name: "backup", KeyID: "key-backup"}},
	}
	p, err := planFromStore(&declared{rules: []tables.TableRoutingRule{fileRule}, hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath}, stored)
	require.NoError(t, err)
	require.Len(t, p.routers, 1)
	router := p.routers[0]
	require.Len(t, router.Targets, 2)
	for _, target := range router.Targets {
		switch *target.Provider {
		case "openai":
			assert.Nil(t, target.KeyID)
			assert.Equal(t, "prod", *target.ProviderKeyName)
		case "azure":
			assert.Equal(t, "azure-key", *target.KeyID, "a key given by id keeps its id")
			assert.Nil(t, target.ProviderKeyName)
		}
		require.Len(t, target.ParsedFallbacks, 1, *target.Provider)
		assert.Empty(t, target.ParsedFallbacks[0].KeyID, *target.Provider)
		assert.Equal(t, "backup", *target.ParsedFallbacks[0].ProviderKeyName, "each target's fallback names its key as the file does")
	}
	assert.Nil(t, router.Meta, "what the store keeps for itself is not written")
}

// TestPlanFromStoreMatchesRulesAsTheGatewayDid pins how a file rule is found among the stored
// ones: by id, or for a rule without one by scope and name, never by a name two stored rules share,
// and that a rule the store does not have, or a rule edited in the file since the gateway last read
// it, is reported.
func TestPlanFromStoreMatchesRulesAsTheGatewayDid(t *testing.T) {
	teamID := "team-1"
	fileEdited := tables.TableRoutingRule{ID: "rr-edited", Name: "edited", CelExpression: `model == "new"`}
	storedEdited := tables.TableRoutingRule{ID: "rr-edited", Name: "edited", Scope: "global", CelExpression: `model == "old"`}
	asLoaded := normalizeRule(tables.TableRoutingRule{ID: "rr-edited", Name: "edited", CelExpression: `model == "old"`})
	hash, err := configstore.GenerateRoutingRuleHash(asLoaded)
	require.NoError(t, err)
	storedEdited.ConfigHash = hash

	st := &stored{
		rules: []tables.TableRoutingRule{
			{ID: "uuid-team", Name: "by-name", Scope: "team", ScopeID: &teamID},
			{ID: "uuid-a", Name: "twice", Scope: "global"},
			{ID: "uuid-b", Name: "twice", Scope: "global"},
			storedEdited,
		},
		routers: []configstore.ModelRouter{
			storedRouter("uuid-team", 0, nil, "uuid-team"),
			storedRouter("uuid-a", 1, nil, "uuid-a"),
			storedRouter("rr-edited", 2, nil, "rr-edited"),
		},
	}
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: []tables.TableRoutingRule{
		{Name: "by-name", Scope: "team", ScopeID: &teamID},
		{Name: "twice"},
		{ID: "rr-missing", Name: "missing"},
		fileEdited,
	}}
	p, err := planFromStore(decl, st)
	require.NoError(t, err)
	ids := []string{}
	for _, router := range p.routers {
		ids = append(ids, router.ID)
	}
	assert.Equal(t, []string{"uuid-team", "rr-edited"}, ids)
	assert.True(t, hasLine(p.lines, `SKIP rule "twice" (no id): 2 stored rules have its name`), p.lines)
	assert.True(t, hasLine(p.lines, `SKIP rule "missing" (rr-missing) is not in the config store`), p.lines)
	assert.True(t, hasLine(p.lines, `WARN rule "edited" (rr-edited) in the file differs from the one in the config store`), p.lines)
	assert.True(t, hasLine(p.lines, "NOTE 2 rule(s) saved in the config store are not in this file"), p.lines)
}

// TestPlanFromStoreMovesDeclaredRoutersAsTheUpgradeDoes pins that a router the file declares with
// routing takes the priority the upgrade gives it, even when its old priority is not taken: before
// the upgrade from the plan's moves, after it from the stored priority in a scope that has routers
// made from rules. A router in another scope, or already at that priority, is left alone.
func TestPlanFromStoreMovesDeclaredRoutersAsTheUpgradeDoes(t *testing.T) {
	teamID := "team-1"
	declaredRouters := []declaredRouter{
		{id: "existing", routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 0}},
		{id: "team-router", routing: &configstore.ModelRouterRouting{Scope: "team", ScopeID: &teamID, Priority: 0}},
		{id: "already", routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 12}},
		{id: "unrouted"},
	}
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath,
		rules: []tables.TableRoutingRule{{ID: "rr-1", Name: "rule", Priority: 10}}, routers: declaredRouters}
	rules := []tables.TableRoutingRule{{ID: "rr-1", Name: "rule", Scope: "global", Priority: 10}}

	t.Run("before the upgrade", func(t *testing.T) {
		st := &stored{
			rules:   rules,
			routers: []configstore.ModelRouter{storedRouter("rr-1", 10, nil, "rr-1")},
			all: []configstore.ModelRouter{
				{ID: "existing", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 0}},
				{ID: "team-router", Routing: &configstore.ModelRouterRouting{Scope: "team", ScopeID: &teamID, Priority: 0}},
				{ID: "already", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 12}},
			},
			moved: map[string]int{"existing": 11, "already": 12},
		}
		p, err := planFromStore(decl, st)
		require.NoError(t, err)
		assert.Equal(t, map[int]int{0: 11}, p.moved, "priority 0 is free after the upgrade, and the router still moves after the rule's")
	})

	t.Run("after the upgrade", func(t *testing.T) {
		st := &stored{
			migrated: true,
			rules:    rules,
			routers:  []configstore.ModelRouter{storedRouter("rr-1", 10, nil, "rr-1")},
			all: []configstore.ModelRouter{
				storedRouter("rr-1", 10, nil, "rr-1"),
				{ID: "existing", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 11}},
				{ID: "team-router", Routing: &configstore.ModelRouterRouting{Scope: "team", ScopeID: &teamID, Priority: 4}},
				{ID: "already", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 12}},
			},
		}
		p, err := planFromStore(decl, st)
		require.NoError(t, err)
		assert.Equal(t, map[int]int{0: 11}, p.moved, "only a router in a scope with routers made from rules takes its stored priority")
	})
}

// TestPlanFromStoreReadsAScopeAsTheGatewayDoes pins that a declared router is moved when its routing
// names no scope, which the gateway reads as global, or gives a global one a scope id, which the
// gateway drops.
func TestPlanFromStoreReadsAScopeAsTheGatewayDoes(t *testing.T) {
	strayID := "stray"
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath,
		rules: []tables.TableRoutingRule{{ID: "rr-1", Name: "rule"}},
		routers: []declaredRouter{
			{id: "unscoped", routing: &configstore.ModelRouterRouting{Priority: 0}},
			{id: "stray-id", routing: &configstore.ModelRouterRouting{Scope: "global", ScopeID: &strayID, Priority: 1}},
		}}
	rules := []tables.TableRoutingRule{{ID: "rr-1", Name: "rule", Scope: "global"}}

	t.Run("before the upgrade", func(t *testing.T) {
		st := &stored{
			rules:   rules,
			routers: []configstore.ModelRouter{storedRouter("rr-1", 0, nil, "rr-1")},
			all: []configstore.ModelRouter{
				{ID: "unscoped", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 0}},
				{ID: "stray-id", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 1}},
			},
			moved: map[string]int{"unscoped": 1, "stray-id": 2},
		}
		p, err := planFromStore(decl, st)
		require.NoError(t, err)
		assert.Equal(t, map[int]int{0: 1, 1: 2}, p.moved)
	})

	t.Run("after the upgrade", func(t *testing.T) {
		st := &stored{
			migrated: true,
			rules:    rules,
			routers:  []configstore.ModelRouter{storedRouter("rr-1", 0, nil, "rr-1")},
			all: []configstore.ModelRouter{
				storedRouter("rr-1", 0, nil, "rr-1"),
				{ID: "unscoped", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 1}},
				{ID: "stray-id", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 2}},
			},
		}
		p, err := planFromStore(decl, st)
		require.NoError(t, err)
		assert.Equal(t, map[int]int{0: 1, 1: 2}, p.moved)
	})
}

// TestPlanFromFile pins the conversion from the file alone: a rule without an id gives its router
// its name, a key named by provider_key_name stays named, the Complexity Router settings go to the
// classifier routers, and a declared router whose priority the rules take moves after them.
func TestPlanFromFile(t *testing.T) {
	settings := &configstore.ComplexityAnalyzerConfig{Keywords: configstore.ComplexityEditableKeywordConfig{
		SimpleKeywords: []string{"hi"}, MediumKeywords: []string{"build"}, ComplexKeywords: []string{"design a system"},
	}}
	decl := &declared{hasRoutingRules: true, hasComplexity: true, rulesKey: jsonRulesPath, complexityKey: jsonComplexityPath, routersKey: jsonRoutersPath,
		complexity: settings,
		rules: []tables.TableRoutingRule{
			{Name: "support", CelExpression: `headers["x-app"] == "support"`, Targets: []tables.TableRoutingTarget{
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("prod"), Weight: 0.5},
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("eu"), Weight: 0.5},
			}},
			{ID: "rr-simple", Name: "simple", CelExpression: `complexity_tier == "SIMPLE"`, Priority: 1, Targets: []tables.TableRoutingTarget{target("openai", "gpt-4o-mini", 1)}},
		},
		routers: []declaredRouter{{id: "existing", routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: 0}}},
	}
	p, err := planFromFile(decl)
	require.NoError(t, err)
	byID := map[string]configstore.ModelRouter{}
	for _, router := range p.routers {
		byID[router.ID] = router
	}
	support, ok := byID["support"]
	require.True(t, ok, "a rule without an id gives its router its name: %v", p.lines)
	names := []string{}
	for _, target := range support.Targets {
		assert.Nil(t, target.KeyID)
		require.NotNil(t, target.ProviderKeyName)
		names = append(names, *target.ProviderKeyName)
	}
	assert.ElementsMatch(t, []string{"prod", "eu"}, names, "two keys of one model stay two targets")
	simple, ok := byID["rr-simple"]
	require.True(t, ok)
	assert.Equal(t, tables.ModelRouterModeClassifier, tables.NormalizeModelRouterMode(simple.Mode))
	assert.Equal(t, []string{"hi"}, simple.Keywords.SimpleKeywords, "the classifier router gets the file's settings")
	assert.Equal(t, map[int]int{0: 2}, p.moved)
	assert.True(t, hasLine(p.lines, `NOTE rule "support" has no id: its router takes the id "support"`), p.lines)
}

// TestUniqueRuleID pins the ids a rule without one can take.
func TestUniqueRuleID(t *testing.T) {
	teamID := "team-1"
	taken := map[string]bool{"defaults": true}
	assert.Equal(t, "support", uniqueRuleID(tables.TableRoutingRule{Name: " support "}, taken))
	taken["support"] = true
	assert.Equal(t, "support-team-team-1", uniqueRuleID(tables.TableRoutingRule{Name: "support", Scope: "team", ScopeID: &teamID}, taken))
	taken["support-team-team-1"] = true
	assert.Equal(t, "support-team-team-1-2", uniqueRuleID(tables.TableRoutingRule{Name: "support", Scope: "team", ScopeID: &teamID}, taken))
	assert.Equal(t, "defaults-global", uniqueRuleID(tables.TableRoutingRule{Name: "defaults", Scope: "global"}, taken), "the reserved id is never taken")
}

// TestPlanFromFileKeepsTheIDsOfDeclaredRouters pins that a router the file declares without routing
// still holds its id, so a rule with the same id gives its router another one instead of a second
// entry the gateway would skip.
func TestPlanFromFileKeepsTheIDsOfDeclaredRouters(t *testing.T) {
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath,
		rules:   []tables.TableRoutingRule{{ID: "support", Name: "support", CelExpression: `headers["x-app"] == "support"`, Targets: []tables.TableRoutingTarget{target("openai", "gpt-4o", 1)}}},
		routers: []declaredRouter{{id: "support"}},
	}
	p, err := planFromFile(decl)
	require.NoError(t, err)
	require.Len(t, p.routers, 1)
	assert.NotEqual(t, "support", p.routers[0].ID, "the declared router keeps its id")
}

// TestPlanFromFileReadsDeclaredRoutersAsTheGatewayDoes pins that the routers a file declares are
// read as the gateway reads them: the first valid declaration of an id is the one moved, a later
// one only keeps the id, and a scope id is trimmed.
func TestPlanFromFileReadsDeclaredRoutersAsTheGatewayDoes(t *testing.T) {
	rule := func(scope string, scopeID *string) []tables.TableRoutingRule {
		return []tables.TableRoutingRule{{ID: "rr-1", Name: "rule", Scope: scope, ScopeID: scopeID,
			CelExpression: `headers["x-app"] == "support"`, Targets: []tables.TableRoutingTarget{target("openai", "gpt-4o", 1)}}}
	}
	global := func(priority int) *configstore.ModelRouterRouting {
		return &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: priority}
	}
	plan := func(t *testing.T, decl *declared) *plan {
		t.Helper()
		var p *plan
		var err error
		require.NotPanics(t, func() { p, err = planFromFile(decl) })
		require.NoError(t, err)
		return p
	}

	t.Run("the first declaration of an id is moved", func(t *testing.T) {
		decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: rule("global", nil),
			routers: []declaredRouter{{id: "support", routing: global(0)}, {id: "support"}}}
		assert.Equal(t, map[int]int{0: 1}, plan(t, decl).moved)
	})

	t.Run("a later declaration of an id is not", func(t *testing.T) {
		decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: rule("global", nil),
			routers: []declaredRouter{{id: "support"}, {id: "support", routing: global(0)}}}
		assert.Empty(t, plan(t, decl).moved)
	})

	t.Run("a declaration the gateway refuses does not hold the id", func(t *testing.T) {
		decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: rule("global", nil),
			routers: []declaredRouter{{id: "support", routing: &configstore.ModelRouterRouting{Scope: "team", Priority: 0}}, {id: "support", routing: global(0)}}}
		assert.Equal(t, map[int]int{1: 1}, plan(t, decl).moved)
	})

	t.Run("a scope id is trimmed", func(t *testing.T) {
		padded := " team-1 "
		decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: rule("team", bifrost.Ptr("team-1")),
			routers: []declaredRouter{{id: "team-router", routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "team", ScopeID: &padded, Priority: 0}}}}
		assert.Equal(t, map[int]int{0: 1}, plan(t, decl).moved)
	})
}
