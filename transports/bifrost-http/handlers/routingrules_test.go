package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// supportRuleBody is a v2.9 routing rule create body with two weighted targets and fallbacks.
const supportRuleBody = `{"name":"Support","description":"Support traffic","cel_expression":"headers[\"x-app\"] == \"support\"",` +
	`"targets":[{"provider":"openai","model":"gpt-4o","weight":0.7,"ttft_timeout_ms":1500},{"provider":"azure","model":"gpt-4o","weight":0.3}],` +
	`"fallbacks":["anthropic/claude-sonnet"],"priority":3}`

// routingRuleOf returns the rule an answer carries.
func routingRuleOf(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	rule, ok := body["rule"].(map[string]any)
	require.True(t, ok, "the answer carries a rule: %v", body)
	return rule
}

// createRoutingRuleOK creates a rule that must be stored and returns it as answered.
func createRoutingRuleOK(t *testing.T, h *RoutingHandler, body string) map[string]any {
	t.Helper()
	answer := modelRouterOK(t, h.createRoutingRule, body, nil)
	assert.Equal(t, "Routing rule created successfully", answer["message"])
	return routingRuleOf(t, answer)
}

// routingRulePath is the path parameter that names a rule.
func routingRulePath(id string) map[string]string {
	return map[string]string{"rule_id": id}
}

// listRoutingRules runs the list route with a query string and returns its status and body.
func listRoutingRules(t *testing.T, h *RoutingHandler, query string) (int, map[string]any) {
	t.Helper()
	ctx := newTestRequestCtx("")
	ctx.Request.SetRequestURI("/api/routing/rules?" + query)
	h.listRoutingRules(ctx)
	var decoded map[string]any
	_ = json.Unmarshal(ctx.Response.Body(), &decoded)
	return ctx.Response.StatusCode(), decoded
}

// listedRuleNames returns the names of the rules a list answer carries, in order.
func listedRuleNames(body map[string]any) []string {
	listed, _ := body["rules"].([]any)
	names := make([]string, 0, len(listed))
	for _, entry := range listed {
		rule, _ := entry.(map[string]any)
		name, _ := rule["name"].(string)
		names = append(names, name)
	}
	return names
}

// TestRoutingRuleRoutesAreServedAsDeprecated pins that every routing rule route is served on
// /api/routing/rules and on /api/governance/routing-rules, and that each answer says the route is
// deprecated and links the router API under the base path.
func TestRoutingRuleRoutesAreServedAsDeprecated(t *testing.T) {
	h, _, _ := modelRouterHandler(t)
	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	r := router.New()
	h.RegisterRoutes(r)

	routes := []struct {
		method, path string
		status       int
	}{
		{fasthttp.MethodGet, "/rules", fasthttp.StatusOK},
		{fasthttp.MethodPost, "/rules", fasthttp.StatusBadRequest},
		{fasthttp.MethodGet, "/rules/missing", fasthttp.StatusNotFound},
		{fasthttp.MethodPut, "/rules/missing", fasthttp.StatusNotFound},
		{fasthttp.MethodDelete, "/rules/missing", fasthttp.StatusNotFound},
	}
	for _, route := range routes {
		for _, path := range []string{"/api/routing" + route.path, "/api/governance/routing-" + route.path[1:]} {
			t.Run(route.method+" "+path, func(t *testing.T) {
				ctx := newTestRequestCtx(`{}`)
				ctx.Request.Header.SetMethod(route.method)
				ctx.Request.SetRequestURI(path)
				r.Handler(ctx)
				assert.Equal(t, route.status, ctx.Response.StatusCode(), "body: %s", ctx.Response.Body())
				assert.Equal(t, routingRuleDeprecatedSince, string(ctx.Response.Header.Peek("Deprecation")))
				assert.Equal(t, `</bifrost/api/routing/model-routers>; rel="successor-version"`, string(ctx.Response.Header.Peek("Link")))
			})
		}
	}
}

// TestRoutingRuleLifecycle walks a rule through the v2.9 routes: the create stores a conditional
// router with the rule's id, on, at the rule's priority, with the rule's fallbacks on every target,
// and every route answers it in the rule's shape. An update changes only what it sends, new
// targets keep the rule's fallbacks and new fallbacks go on every target, and the delete removes
// the router.
func TestRoutingRuleLifecycle(t *testing.T) {
	h, manager, store := modelRouterHandler(t)
	ctx := context.Background()

	rule := createRoutingRuleOK(t, h, supportRuleBody)
	id, _ := rule["id"].(string)
	require.NotEmpty(t, id, "the create gives the rule an id")
	assert.Equal(t, "Support", rule["name"])
	assert.Equal(t, "Support traffic", rule["description"])
	assert.Equal(t, true, rule["enabled"])
	assert.Equal(t, "global", rule["scope"])
	assert.Equal(t, float64(3), rule["priority"])
	assert.Equal(t, false, rule["chain_rule"])
	assert.Equal(t, []any{"anthropic/claude-sonnet"}, rule["fallbacks"])
	assert.NotEqual(t, "0001-01-01T00:00:00Z", rule["created_at"], "the times come from the router's row")
	targets, _ := rule["targets"].([]any)
	require.Len(t, targets, 2)
	assert.Equal(t, map[string]any{"provider": "openai", "model": "gpt-4o", "weight": 0.7, "ttft_timeout_ms": float64(1500)}, targets[0])
	assert.Equal(t, []string{id}, manager.reloadedRouters, "the router is served")

	stored, err := store.GetModelRouter(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, tables.ModelRouterModeConditional, stored.Mode)
	assert.Equal(t, &configstore.ModelRouterRouting{Enabled: true, Scope: "global", CelExpression: `headers["x-app"] == "support"`, Priority: 3}, stored.Routing)
	require.Len(t, stored.Targets, 2)
	for _, target := range stored.Targets {
		require.Len(t, target.ParsedFallbacks, 1, "the rule's fallbacks go on every target")
		assert.Equal(t, "anthropic/claude-sonnet", target.ParsedFallbacks[0].String())
	}
	assert.False(t, stored.MigratedFromRoutingRules, "a rule made through the API was not migrated")

	got := routingRuleOf(t, modelRouterOK(t, h.getRoutingRule, "", routingRulePath(id)))
	assert.Equal(t, rule, got, "a read answers what the create answered")
	_, list := listRoutingRules(t, h, "")
	assert.Equal(t, []string{"Support"}, listedRuleNames(list))
	assert.Equal(t, float64(1), list["total_count"])

	answer := modelRouterOK(t, h.updateRoutingRule, `{"targets":[{"provider":"openai","model":"gpt-4o-mini","weight":1}]}`, routingRulePath(id))
	assert.Equal(t, "Routing rule updated successfully", answer["message"])
	updated := routingRuleOf(t, answer)
	assert.Equal(t, []any{"anthropic/claude-sonnet"}, updated["fallbacks"], "new targets keep the rule's fallbacks")
	assert.Equal(t, "Support", updated["name"], "an update that sends no name keeps it")
	assert.Equal(t, float64(3), updated["priority"])

	updated = routingRuleOf(t, modelRouterOK(t, h.updateRoutingRule, `{"name":"Support desk","enabled":false,"chain_rule":true,"fallbacks":["openai/gpt-4o"]}`, routingRulePath(id)))
	assert.Equal(t, "Support desk", updated["name"])
	assert.Equal(t, false, updated["enabled"])
	assert.Equal(t, true, updated["chain_rule"])
	stored, err = store.GetModelRouter(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "Support desk", stored.Name)
	assert.False(t, stored.Routing.Enabled)
	assert.True(t, stored.Routing.Chain)
	require.Len(t, stored.Targets, 1)
	assert.Equal(t, "openai/gpt-4o", stored.Targets[0].ParsedFallbacks[0].String(), "new fallbacks go on every target")

	status, _ := call(t, h.updateRoutingRule, `{"targets":[]}`, routingRulePath(id))
	assert.Equal(t, fasthttp.StatusBadRequest, status, "a rule keeps at least one target")

	answer = modelRouterOK(t, h.deleteRoutingRule, "", routingRulePath(id))
	assert.Equal(t, "Routing rule deleted successfully", answer["message"])
	assert.Equal(t, []string{id}, manager.removedRouters)
	_, err = store.GetModelRouter(ctx, id)
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	status, body := call(t, h.getRoutingRule, "", routingRulePath(id))
	assert.Equal(t, fasthttp.StatusNotFound, status)
	assert.Equal(t, "Routing rule not found", modelRouterErrorMessage(body))
}

// TestRoutingRuleCreateRefusals pins the 400s and 409s of a create, each storing nothing: what
// v2.9 refused, a condition that reads complexity_tier, and a priority or name another router in
// the scope has.
func TestRoutingRuleCreateRefusals(t *testing.T) {
	h, _, store := modelRouterHandler(t)
	require.NoError(t, store.CreateTeam(context.Background(), &tables.TableTeam{ID: "team-1", Name: "Team 1"}))
	createRoutingRuleOK(t, h, `{"name":"Taken","targets":[{"provider":"openai","weight":1}],"priority":3}`)

	refusals := []struct {
		name, body, message string
		status              int
	}{
		{"no name", `{"targets":[{"weight":1}]}`, "name field is required", fasthttp.StatusBadRequest},
		{"no target", `{"name":"R","targets":[]}`, "at least one target is required", fasthttp.StatusBadRequest},
		{"weights", `{"name":"R","targets":[{"provider":"openai","weight":0.5}]}`, "target weights must sum to 1, got 0.5000", fasthttp.StatusBadRequest},
		{"duplicate target", `{"name":"R","targets":[{"provider":"openai","model":"gpt-4o","weight":0.5},{"provider":"OpenAI","model":"GPT-4o","weight":0.5}]}`, `duplicate target entry: provider="openai" model="gpt-4o" key_id=""`, fasthttp.StatusBadRequest},
		{"fallback", `{"name":"R","targets":[{"weight":1}],"fallbacks":["nowhere/model"]}`, "", fasthttp.StatusBadRequest},
		{"scope", `{"name":"R","targets":[{"weight":1}],"scope":"org"}`, `invalid scope "org": must be one of: global, team, customer, virtual_key, user`, fasthttp.StatusBadRequest},
		{"scope id", `{"name":"R","targets":[{"weight":1}],"scope":"team"}`, "scope_id field is required when scope is not global", fasthttp.StatusBadRequest},
		{"unknown team", `{"name":"R","targets":[{"weight":1}],"scope":"team","scope_id":"team-9"}`, "team 'team-9' not found: scope_id not found", fasthttp.StatusBadRequest},
		{"condition", `{"name":"R","targets":[{"weight":1}],"cel_expression":"model =="}`, "", fasthttp.StatusBadRequest},
		{"tier", `{"name":"R","targets":[{"weight":1}],"cel_expression":"complexity_tier == \"SIMPLE\""}`, configstore.ErrRoutingRuleReadsTier.Error(), fasthttp.StatusBadRequest},
		{"priority", `{"name":"R","targets":[{"weight":1}],"priority":3}`, "", fasthttp.StatusConflict},
		{"name", `{"name":"Taken","targets":[{"weight":1}],"priority":4}`, `a model router named "Taken" already exists in this scope`, fasthttp.StatusConflict},
	}
	for _, refusal := range refusals {
		t.Run(refusal.name, func(t *testing.T) {
			status, body := call(t, h.createRoutingRule, refusal.body, nil)
			assert.Equal(t, refusal.status, status, "%v", body)
			if refusal.message != "" {
				assert.Equal(t, refusal.message, modelRouterErrorMessage(body))
			}
		})
	}
	routers, err := store.GetModelRouters(context.Background())
	require.NoError(t, err)
	assert.Len(t, routers, 1, "no refused create stored a router")

	createRoutingRuleOK(t, h, `{"name":"Taken","targets":[{"weight":1}],"scope":"team","scope_id":"team-1"}`)
}

// TestRoutingRuleRoutesLeaveOutRoutersARuleCannotHold pins that a router a rule cannot stand for
// (a classifier router, or a conditional router whose targets have different fallbacks) is left
// out of the list, and that reading, updating or deleting it as a rule is refused with 409 naming
// the router route that manages it, changing nothing.
func TestRoutingRuleRoutesLeaveOutRoutersARuleCannotHold(t *testing.T) {
	h, _, store := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("tiers", "Tiers"), nil)
	modelRouterOK(t, h.createModelRouter, `{"id":"mixed","name":"Mixed","mode":"conditional","targets":[`+
		`{"provider":"openai","model":"gpt-4o","weight":0.5,"fallbacks":["anthropic/claude-sonnet"]},{"provider":"azure","model":"gpt-4o","weight":0.5}]}`, nil)
	// The two routers hold global priorities 0 and 1, which a rule shares with them.
	createRoutingRuleOK(t, h, `{"name":"Plain","targets":[{"provider":"openai","weight":1}],"priority":5}`)

	_, list := listRoutingRules(t, h, "")
	assert.Equal(t, []string{"Plain"}, listedRuleNames(list))

	for id, why := range map[string]string{"tiers": "it is a classifier router", "mixed": "its targets have different fallbacks"} {
		for name, handler := range map[string]fasthttp.RequestHandler{"get": h.getRoutingRule, "update": h.updateRoutingRule, "delete": h.deleteRoutingRule} {
			status, body := call(t, handler, `{"name":"Renamed"}`, routingRulePath(id))
			assert.Equal(t, fasthttp.StatusConflict, status, "%s %s", name, id)
			assert.Equal(t, `model router "`+id+`" cannot be shown as a routing rule: `+why+`; manage it at /api/routing/model-routers/`+id, modelRouterErrorMessage(body))
		}
		stored, err := store.GetModelRouter(context.Background(), id)
		require.NoError(t, err, "the router is still stored")
		assert.NotEqual(t, "Renamed", stored.Name)
	}
}

// TestRoutingRuleListFilters pins the list's v2.9 query parameters: scope and scope_id return the
// enabled rules of that scope, search matches the name or the condition ignoring case, limit and
// offset return one page with the total that matched, and a bad limit is refused.
func TestRoutingRuleListFilters(t *testing.T) {
	h, _, store := modelRouterHandler(t)
	require.NoError(t, store.CreateTeam(context.Background(), &tables.TableTeam{ID: "team-1", Name: "Team 1"}))
	createRoutingRuleOK(t, h, `{"name":"Billing","cel_expression":"model == \"gpt-4o\"","targets":[{"weight":1}],"priority":0}`)
	createRoutingRuleOK(t, h, `{"name":"Support","targets":[{"weight":1}],"priority":1}`)
	createRoutingRuleOK(t, h, `{"name":"Team on","targets":[{"weight":1}],"scope":"team","scope_id":"team-1"}`)
	createRoutingRuleOK(t, h, `{"name":"Team off","enabled":false,"targets":[{"weight":1}],"scope":"team","scope_id":"team-1","priority":1}`)

	_, body := listRoutingRules(t, h, "scope=team&scope_id=team-1")
	assert.Equal(t, []string{"Team on"}, listedRuleNames(body), "a scope list holds its enabled rules")
	_, body = listRoutingRules(t, h, "scope=global")
	assert.Equal(t, []string{"Billing", "Support"}, listedRuleNames(body))

	_, body = listRoutingRules(t, h, "search=GPT-4O")
	assert.Equal(t, []string{"Billing"}, listedRuleNames(body), "search matches the condition")
	_, body = listRoutingRules(t, h, "search=team")
	assert.ElementsMatch(t, []string{"Team on", "Team off"}, listedRuleNames(body), "search matches the name")

	_, body = listRoutingRules(t, h, "limit=1&offset=1")
	assert.Len(t, listedRuleNames(body), 1)
	assert.Equal(t, float64(4), body["total_count"])
	assert.Equal(t, float64(1), body["limit"])
	assert.Equal(t, float64(1), body["offset"])
	_, body = listRoutingRules(t, h, "offset=9")
	assert.Empty(t, listedRuleNames(body), "an offset past the end is an empty page")
	status, body := listRoutingRules(t, h, "offset=9223372036854775807")
	assert.Equal(t, fasthttp.StatusOK, status)
	assert.Empty(t, listedRuleNames(body), "the largest offset is an empty page too")

	status, body = listRoutingRules(t, h, "limit=-1")
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Equal(t, "Invalid limit parameter: must be non-negative", modelRouterErrorMessage(body))
}

// TestRoutingRuleUpdateRefusals pins that an update another router's priority or name already
// holds, or one that turns the condition into a tier condition, is refused and changes nothing.
func TestRoutingRuleUpdateRefusals(t *testing.T) {
	h, _, store := modelRouterHandler(t)
	createRoutingRuleOK(t, h, `{"name":"First","targets":[{"weight":1}],"priority":0}`)
	second := createRoutingRuleOK(t, h, `{"name":"Second","targets":[{"weight":1}],"priority":1}`)
	id, _ := second["id"].(string)

	for body, status := range map[string]int{
		`{"priority":0}`:             fasthttp.StatusConflict,
		`{"name":"First"}`:           fasthttp.StatusConflict,
		`{"scope":"team"}`:           fasthttp.StatusBadRequest,
		`{"targets":[{"weight":2}]}`: fasthttp.StatusBadRequest,
		`{"cel_expression":"complexity_tier == \"SIMPLE\""}`: fasthttp.StatusBadRequest,
	} {
		got, answer := call(t, h.updateRoutingRule, body, routingRulePath(id))
		assert.Equal(t, status, got, "%s: %v", body, answer)
	}
	stored, err := store.GetModelRouter(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "Second", stored.Name)
	assert.Equal(t, 1, stored.Routing.Priority)
	assert.Empty(t, stored.Routing.CelExpression)
}

// TestRoutingRuleUpdateLeavesWhatItDoesNotSend pins that an update checks and writes only the parts
// it sends: a rule whose stored fallback names a provider that no longer exists can still be turned
// off and renamed, keeping its targets, and is refused only when it sends targets or fallbacks.
func TestRoutingRuleUpdateLeavesWhatItDoesNotSend(t *testing.T) {
	h, _, _ := modelRouterHandler(t)
	const provider = schemas.ModelProvider("removed-provider")
	schemas.RegisterKnownProvider(provider)
	t.Cleanup(func() { schemas.UnregisterKnownProvider(provider) })
	id, _ := createRoutingRuleOK(t, h, `{"name":"Support","targets":[{"provider":"openai","weight":1}],"fallbacks":["removed-provider/m1"]}`)["id"].(string)
	schemas.UnregisterKnownProvider(provider)

	updated := routingRuleOf(t, modelRouterOK(t, h.updateRoutingRule, `{"enabled":false}`, routingRulePath(id)))
	assert.Equal(t, false, updated["enabled"])
	updated = routingRuleOf(t, modelRouterOK(t, h.updateRoutingRule, `{"name":"Renamed"}`, routingRulePath(id)))
	assert.Equal(t, "Renamed", updated["name"])
	assert.Equal(t, false, updated["enabled"], "a rename keeps the routing")
	assert.Equal(t, []any{"removed-provider/m1"}, updated["fallbacks"], "neither changes the targets")

	status, _ := call(t, h.updateRoutingRule, `{"targets":[{"provider":"openai","weight":1}]}`, routingRulePath(id))
	assert.Equal(t, fasthttp.StatusBadRequest, status, "new targets carry the fallback, so it is checked")
	modelRouterOK(t, h.updateRoutingRule, `{"fallbacks":["openai/gpt-4o"]}`, routingRulePath(id))
}

// TestRoutingRuleReloadFailures pins that a create, update or delete whose memory step fails keeps
// the write and answers the saved-but-not-loaded 500 naming the rule.
func TestRoutingRuleReloadFailures(t *testing.T) {
	h, manager, store := modelRouterHandler(t)
	rule := createRoutingRuleOK(t, h, `{"name":"Support","targets":[{"weight":1}]}`)
	id, _ := rule["id"].(string)
	manager.serveErr = errors.New("plugin is restarting")

	status, body := call(t, h.createRoutingRule, `{"name":"Late","targets":[{"weight":1}],"priority":5}`, nil)
	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Equal(t, "Routing rule created in database but failed to reload in-memory state", modelRouterErrorMessage(body))
	routers, err := store.GetModelRouters(context.Background())
	require.NoError(t, err)
	assert.Len(t, routers, 2, "the create is stored")

	status, body = call(t, h.updateRoutingRule, `{"name":"Renamed"}`, routingRulePath(id))
	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Equal(t, "Routing rule updated in database but failed to reload in-memory state", modelRouterErrorMessage(body))
	stored, err := store.GetModelRouter(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", stored.Name, "the update is stored")

	status, body = call(t, h.deleteRoutingRule, "", routingRulePath(id))
	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Equal(t, "Routing rule deleted in database but failed to reload in-memory state", modelRouterErrorMessage(body))
	_, err = store.GetModelRouter(context.Background(), id)
	assert.ErrorIs(t, err, configstore.ErrNotFound, "the delete stands")
}
