package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// recordWriteManager records what a write asks memory to follow and fails it when told to.
type recordWriteManager struct {
	GovernanceManager
	reloaded, removed []string
	resets            []BudgetUsageResetOwner
	fail              error
}

// ReloadEntity records the record a write reloads.
func (m *recordWriteManager) ReloadEntity(_ context.Context, entityType, id string, _ ...livestore.RefreshOption) error {
	m.reloaded = append(m.reloaded, entityType+":"+id)
	return m.fail
}

// RemoveEntity records the record a delete drops.
func (m *recordWriteManager) RemoveEntity(_ context.Context, entityType, id string) error {
	m.removed = append(m.removed, entityType+":"+id)
	return m.fail
}

// ResetBudgetUsageInMemory records the owner whose usage a write cleared.
func (m *recordWriteManager) ResetBudgetUsageInMemory(_ context.Context, owner BudgetUsageResetOwner, _ []string) error {
	m.resets = append(m.resets, owner)
	return m.fail
}

// OverlayLiveUsage leaves the stored usage as it is.
func (m *recordWriteManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return true
}

// retiredRoutes serves the governance routes over a fresh store.
type retiredRoutes struct {
	t       *testing.T
	store   configstore.ConfigStore
	manager *recordWriteManager
	router  *router.Router
}

// newRetiredRoutes registers every governance route over a store with the built-in types.
func newRetiredRoutes(t *testing.T) *retiredRoutes {
	t.Helper()
	SetLogger(&mockLogger{})
	s := &retiredRoutes{t: t, store: setupPricingOverrideHandlerStore(t), manager: &recordWriteManager{}, router: router.New()}
	(&GovernanceHandler{configStore: s.store, manager: s.manager}).RegisterRoutes(s.router)
	return s
}

// call sends a request and returns its status, decoded body and recorded audit changes.
func (s *retiredRoutes) call(method, uri, body string) (int, map[string]any, []configstore.AuditChange) {
	s.t.Helper()
	ctx := newTestRequestCtx(body)
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	s.router.Handler(ctx)
	var out map[string]any
	require.NoError(s.t, json.Unmarshal(ctx.Response.Body(), &out), string(ctx.Response.Body()))
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	return ctx.Response.StatusCode(), out, changes
}

// ok is call for a request that must answer 200.
func (s *retiredRoutes) ok(method, uri, body string) map[string]any {
	s.t.Helper()
	status, out, _ := s.call(method, uri, body)
	require.Equal(s.t, fasthttp.StatusOK, status, "%s %s: %v", method, uri, out)
	return out
}

// entity stores a record directly.
func (s *retiredRoutes) entity(entityType, id, name string) {
	s.t.Helper()
	require.NoError(s.t, s.store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: entityType, ID: id, Name: name}))
}

// links returns the customers a team is linked into, mapped to whether the link is primary.
func (s *retiredRoutes) links(teamID string) map[string]bool {
	s.t.Helper()
	links, err := s.store.GetEntityLinks(context.Background(), configstore.EntityLinksQueryParams{ChildType: "team", ChildID: teamID})
	require.NoError(s.t, err)
	out := map[string]bool{}
	for _, l := range links {
		out[l.ParentID] = l.IsPrimary
	}
	return out
}

// messageOf returns the message of an error body.
func messageOf(out map[string]any) string {
	inner, _ := out["error"].(map[string]any)
	text, _ := inner["message"].(string)
	return text
}

// fieldNames returns a JSON object's field names, sorted.
func fieldNames(row any) []string {
	m, _ := row.(map[string]any)
	return slices.Sorted(maps.Keys(m))
}

const fundedTeamBody = `{"name":"Platform","customer_id":"acme","calendar_aligned":true,"disable_content_logging":false,
	"budgets":[{"max_limit":100,"reset_duration":"1M"}],"rate_limit":{"token_max_limit":10,"token_reset_duration":"1h"}}`

// A team created through the team route answers in its original shape, is stored as a team record with
// its customer, and is brought into memory.
func TestRetiredTeamCreate(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("customer", "acme", "Acme")
	status, out, changes := s.call("POST", "/api/governance/teams", fundedTeamBody)
	require.Equal(t, fasthttp.StatusOK, status, "%v", out)
	assert.Equal(t, "Team created successfully", out["message"])
	team := out["team"].(map[string]any)
	assert.Equal(t, []string{"budgets", "calendar_aligned", "claims", "config", "config_hash", "created_at", "customer", "customer_id",
		"disable_content_logging", "id", "name", "profile", "rate_limit", "rate_limit_id", "updated_at", "virtual_key_count"}, fieldNames(team))
	assert.Equal(t, "acme", team["customer_id"])
	assert.Equal(t, "Acme", team["customer"].(map[string]any)["name"])
	id := team["id"].(string)
	budget := team["budgets"].([]any)[0].(map[string]any)
	assert.Equal(t, id, budget["team_id"])
	assert.Equal(t, "team", budget["owner_type"])
	assert.Equal(t, map[string]bool{"acme": true}, s.links(id))
	assert.Equal(t, []string{"team:" + id}, s.manager.reloaded)
	require.Len(t, changes, 1)
	assert.Equal(t, "team.created", changes[0].EventName)
	assert.Contains(t, string(changes[0].After), `"customer_id":"acme"`)
}

// A customer created through the customer route accepts the single budget and answers in its original shape.
func TestRetiredCustomerCreate(t *testing.T) {
	s := newRetiredRoutes(t)
	status, out, changes := s.call("POST", "/api/governance/customers", `{"name":"Acme","budget":{"max_limit":5,"reset_duration":"1d"},"disable_content_logging":true}`)
	require.Equal(t, fasthttp.StatusOK, status, "%v", out)
	assert.Equal(t, "Customer created successfully", out["message"])
	customer := out["customer"].(map[string]any)
	assert.Equal(t, []string{"budgets", "calendar_aligned", "config_hash", "created_at", "id", "name", "team_count", "teams", "updated_at",
		"virtual_key_count", "virtual_keys"}, fieldNames(customer))
	assert.Equal(t, customer["id"], customer["budgets"].([]any)[0].(map[string]any)["customer_id"])
	require.Len(t, changes, 1)
	assert.Equal(t, "customer.created", changes[0].EventName)
}

// Bad input, a missing record and a taken name answer with the older routes' statuses and words.
func TestRetiredRecordRefusals(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("team", "t1", "Platform")
	s.entity("team", "t2", "Data")
	s.entity("customer", "c1", "Acme")
	badLimit := `"rate_limit":{"token_max_limit":0,"token_reset_duration":"1h"}`
	for _, tc := range []struct {
		method, uri, body string
		status            int
		text              string
	}{
		{"POST", "/api/governance/teams", `{`, 400, "Invalid JSON"},
		{"POST", "/api/governance/teams", `{}`, 400, "Team name is required"},
		{"POST", "/api/governance/teams", `{"name":"X",` + badLimit + `}`, 400, "Invalid rate limit: rate limit token max limit cannot be negative or zero: 0"},
		{"POST", "/api/governance/teams", `{"name":"X","budgets":[{"max_limit":1,"reset_duration":"nope"}]}`, 400, "nope"},
		{"POST", "/api/governance/teams", `{"name":"X","customer_id":"missing"}`, 400, "customer missing not found"},
		{"POST", "/api/governance/teams", `{"name":"X","customer_id":"t1"}`, 400, "customer t1 not found"},
		{"POST", "/api/governance/teams", `{"name":"Platform"}`, 409, "A team with this name already exists"},
		{"PUT", "/api/governance/teams/t2", `{"name":"Platform"}`, 409, "A team with this name already exists"},
		{"PUT", "/api/governance/teams/t1", `{`, 400, "Invalid JSON"},
		{"GET", "/api/governance/teams/missing", ``, 404, "Team not found"},
		{"PUT", "/api/governance/teams/missing", `{"name":"X"}`, 404, "Team not found"},
		{"DELETE", "/api/governance/teams/missing", ``, 404, "Team not found"},
		{"GET", "/api/governance/teams/c1", ``, 404, "Team not found"},
		{"PUT", "/api/governance/teams/c1", `{"name":"X"}`, 404, "Team not found"},
		{"DELETE", "/api/governance/teams/c1", ``, 404, "Team not found"},
		{"GET", "/api/governance/teams?sort_by=team_count", ``, 400, "sort_by"},
		{"POST", "/api/governance/customers", `{`, 400, "Invalid JSON"},
		{"POST", "/api/governance/customers", `{}`, 400, "Customer name is required"},
		{"POST", "/api/governance/customers", `{"name":"X","budget":{"max_limit":1,"reset_duration":"1d"},"budgets":[{"max_limit":1,"reset_duration":"1d"}]}`, 400, "only one of 'budget' or 'budgets' may be set"},
		{"POST", "/api/governance/customers", `{"name":"Acme"}`, 409, "A customer with this name already exists"},
		{"PUT", "/api/governance/customers/c1", `{"budget":{"max_limit":1},"budgets":[]}`, 400, "only one of 'budget' or 'budgets' may be set"},
		{"GET", "/api/governance/customers/t1", ``, 404, "Customer not found"},
		{"PUT", "/api/governance/customers/t1", `{"name":"X"}`, 404, "Customer not found"},
		{"DELETE", "/api/governance/customers/t1", ``, 404, "Customer not found"},
	} {
		t.Run(tc.method+" "+tc.uri+" "+tc.body, func(t *testing.T) {
			status, out, changes := s.call(tc.method, tc.uri, tc.body)
			assert.Equal(t, tc.status, status)
			assert.Contains(t, messageOf(out), tc.text)
			assert.Empty(t, changes)
		})
	}
	assert.Empty(t, s.manager.reloaded)
	assert.Empty(t, s.manager.removed)
	for _, id := range []string{"t1", "t2"} {
		_, err := s.store.GetEntity(context.Background(), "team", id)
		assert.NoError(t, err)
	}
}

// Moving a team to another customer deletes the link it leaves, an empty customer_id takes it off its
// primary customer only, and an update that names none leaves the links alone.
func TestRetiredTeamUpdateMovesItsCustomer(t *testing.T) {
	s := newRetiredRoutes(t)
	for _, id := range []string{"a", "b", "side"} {
		s.entity("customer", id, id)
	}
	s.entity("team", "t", "Platform")
	require.NoError(t, s.store.UpsertEntityLink(context.Background(), &configstoreTables.TableEntityLink{ChildType: "team", ChildID: "t", ParentType: "customer", ParentID: "a", IsPrimary: true}))
	require.NoError(t, s.store.UpsertEntityLink(context.Background(), &configstoreTables.TableEntityLink{ChildType: "team", ChildID: "t", ParentType: "customer", ParentID: "side"}))

	status, out, changes := s.call("PUT", "/api/governance/teams/t", `{"customer_id":"b"}`)
	require.Equal(t, fasthttp.StatusOK, status, "%v", out)
	assert.Equal(t, "Team updated successfully", out["message"])
	assert.Equal(t, "b", out["team"].(map[string]any)["customer_id"])
	assert.Equal(t, map[string]bool{"b": true, "side": false}, s.links("t"))
	require.Len(t, changes, 1, "a move is one change")
	assert.Equal(t, "team.updated", changes[0].EventName)
	assert.Contains(t, string(changes[0].Before), `"customer_id":"a"`)
	assert.Contains(t, string(changes[0].After), `"customer_id":"b"`)

	out = s.ok("PUT", "/api/governance/teams/t", `{"name":"Renamed"}`)
	assert.Equal(t, "b", out["team"].(map[string]any)["customer_id"])
	assert.Equal(t, "Renamed", out["team"].(map[string]any)["name"])

	out = s.ok("PUT", "/api/governance/teams/t", `{"customer_id":""}`)
	assert.NotContains(t, out["team"], "customer_id")
	assert.Equal(t, map[string]bool{"side": false}, s.links("t"))
}

// A failed write leaves the team, its customer and its limits as they were.
func TestRetiredTeamUpdateIsOneWrite(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("customer", "a", "a")
	s.entity("customer", "b", "b")
	created := s.ok("POST", "/api/governance/teams", `{"name":"Platform","customer_id":"a"}`)
	id := created["team"].(map[string]any)["id"].(string)
	status, _, changes := s.call("PUT", "/api/governance/teams/"+id, `{"name":"New","customer_id":"b","budgets":[{"max_limit":-1,"reset_duration":"1d"}]}`)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Empty(t, changes)
	assert.Equal(t, map[string]bool{"a": true}, s.links(id))
	stored, err := s.store.GetEntity(context.Background(), "team", id)
	require.NoError(t, err)
	assert.Equal(t, "Platform", stored.Name)
}

// Updates change limits, and removing them leaves the record.
func TestRetiredRecordUpdateLimits(t *testing.T) {
	for _, kind := range []string{"team", "customer"} {
		t.Run(kind, func(t *testing.T) {
			s := newRetiredRoutes(t)
			s.entity(kind, "r", "R")
			uri := "/api/governance/" + kind + "s/r"
			out := s.ok("PUT", uri, `{"budgets":[{"max_limit":5,"reset_duration":"1d"}],"rate_limit":{"request_max_limit":3,"request_reset_duration":"1h"}}`)
			row := out[kind].(map[string]any)
			assert.Len(t, row["budgets"], 1)
			assert.NotEmpty(t, row["rate_limit_id"])
			s.ok("PUT", uri, `{"budgets":[{"max_limit":5,"reset_duration":"1d"}],"reset_budget_usage":true}`)
			assert.Equal(t, []BudgetUsageResetOwner{{Kind: kind, ID: "r"}}, s.manager.resets)
			out = s.ok("PUT", uri, `{"budgets":[],"rate_limit":{}}`)
			assert.NotContains(t, out[kind], "budgets")
			assert.NotContains(t, out[kind], "rate_limit")
		})
	}
}

// A delete removes the record, its links and its hold on keys, and drops it from memory.
func TestRetiredRecordDelete(t *testing.T) {
	for _, kind := range []string{"team", "customer"} {
		t.Run(kind, func(t *testing.T) {
			s := newRetiredRoutes(t)
			s.entity(kind, "r", "R")
			s.entity(otherKind(kind), "r", "Same ID")
			require.NoError(t, s.store.CreateVirtualKey(context.Background(), &configstoreTables.TableVirtualKey{ID: "vk", Name: "vk", Value: *schemas.NewSecretVar("sk-bf-vk"), OwnerType: new(kind), OwnerID: new("r")}))
			status, out, changes := s.call("DELETE", "/api/governance/"+kind+"s/r", "")
			require.Equal(t, fasthttp.StatusOK, status, "%v", out)
			title := map[string]string{"team": "Team", "customer": "Customer"}[kind]
			assert.Equal(t, title+" deleted successfully", out["message"])
			assert.Equal(t, []string{kind + ":r"}, s.manager.removed)
			require.Len(t, changes, 1)
			assert.Equal(t, kind+".deleted", changes[0].EventName)
			_, err := s.store.GetEntity(context.Background(), kind, "r")
			assert.ErrorIs(t, err, configstore.ErrNotFound)
			_, err = s.store.GetEntity(context.Background(), otherKind(kind), "r")
			assert.NoError(t, err, "a record of another type with the same ID stays")
			vk, err := s.store.GetVirtualKey(context.Background(), "vk")
			require.NoError(t, err)
			assert.Nil(t, vk.OwnerID)
		})
	}
}

// otherKind is the other of team and customer.
func otherKind(kind string) string {
	if kind == "team" {
		return "customer"
	}
	return "team"
}

// A write memory could not follow is recorded and answers that it was saved but not applied.
func TestRetiredRecordWritesReportAFailedReload(t *testing.T) {
	for _, tc := range []struct{ method, uri, body, event, label string }{
		{"POST", "/api/governance/teams", `{"name":"X"}`, "team.created", "Team created"},
		{"PUT", "/api/governance/teams/r", `{"name":"X"}`, "team.updated", "Team updated"},
		{"DELETE", "/api/governance/teams/r", ``, "team.deleted", "Team deleted"},
		{"POST", "/api/governance/customers", `{"name":"X"}`, "customer.created", "Customer created"},
		{"PUT", "/api/governance/customers/r", `{"name":"X"}`, "customer.updated", "Customer updated"},
		{"DELETE", "/api/governance/customers/r", ``, "customer.deleted", "Customer deleted"},
	} {
		t.Run(tc.method+" "+tc.uri, func(t *testing.T) {
			s := newRetiredRoutes(t)
			s.entity("team", "r", "R")
			s.entity("customer", "r", "R")
			s.manager.fail = errors.New("database unavailable")
			status, out, changes := s.call(tc.method, tc.uri, tc.body)
			assert.Equal(t, fasthttp.StatusInternalServerError, status)
			assert.Contains(t, messageOf(out), tc.label)
			require.Len(t, changes, 1)
			assert.Equal(t, tc.event, changes[0].EventName)
		})
	}
}

// Lists hold every record until a page, search or sort is asked for, then page with the older defaults.
func TestRetiredLists(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("customer", "acme", "Acme")
	s.entity("customer", "zeta", "Zeta")
	for i := range 30 {
		id := fmt.Sprintf("t%02d", i)
		s.entity("team", id, "Team "+id)
	}
	for _, id := range []string{"t00", "t01"} {
		require.NoError(t, s.store.UpsertEntityLink(context.Background(), &configstoreTables.TableEntityLink{ChildType: "team", ChildID: id, ParentType: "customer", ParentID: "zeta", IsPrimary: true}))
	}
	require.NoError(t, s.store.CreateVirtualKey(context.Background(), &configstoreTables.TableVirtualKey{ID: "vk", Name: "vk", Value: *schemas.NewSecretVar("sk-bf-vk"), OwnerType: new("customer"), OwnerID: new("acme")}))

	out := s.ok("GET", "/api/governance/teams", "")
	assert.Equal(t, []string{"count", "limit", "offset", "teams", "total_count"}, fieldNames(out))
	assert.Len(t, out["teams"], 30)
	assert.EqualValues(t, 30, out["limit"])
	out = s.ok("GET", "/api/governance/teams?offset=10", "")
	assert.Len(t, out["teams"], 20)
	assert.EqualValues(t, 25, out["limit"])
	assert.EqualValues(t, 30, out["total_count"])
	out = s.ok("GET", "/api/governance/teams?limit=500", "")
	assert.EqualValues(t, 100, out["limit"])
	out = s.ok("GET", "/api/governance/teams?search=T07", "")
	assert.EqualValues(t, 1, out["count"])
	out = s.ok("GET", "/api/governance/teams?sort_by=name&order=desc&limit=1", "")
	assert.Equal(t, "t29", out["teams"].([]any)[0].(map[string]any)["id"])
	out = s.ok("GET", "/api/governance/teams?customer_id=zeta", "")
	require.Len(t, out["teams"], 2)
	assert.Equal(t, "zeta", out["teams"].([]any)[0].(map[string]any)["customer_id"])
	assert.Empty(t, s.ok("GET", "/api/governance/teams?customer_id=acme", "")["teams"])

	out = s.ok("GET", "/api/governance/customers", "")
	require.Len(t, out["customers"], 2, "a customer list never holds teams")
	acme, zeta := out["customers"].([]any)[0].(map[string]any), out["customers"].([]any)[1].(map[string]any)
	assert.Equal(t, []any{}, acme["teams"])
	assert.Len(t, acme["virtual_keys"], 1)
	assert.Len(t, zeta["teams"], 2)
	out = s.ok("GET", "/api/governance/customers?sort_by=team_count&order=desc", "")
	first := out["customers"].([]any)[0].(map[string]any)
	assert.Equal(t, "zeta", first["id"])
	assert.EqualValues(t, 2, first["team_count"])
	assert.Nil(t, first["teams"], "a page counts teams and keys instead of nesting them")
	assert.Nil(t, first["virtual_keys"])
	assert.Len(t, s.ok("GET", "/api/governance/customers/zeta", "")["customer"].(map[string]any)["teams"], 2)
}

// An empty store lists as empty arrays.
func TestRetiredListsWithoutRecords(t *testing.T) {
	s := newRetiredRoutes(t)
	assert.Equal(t, []any{}, s.ok("GET", "/api/governance/teams", "")["teams"])
	assert.Equal(t, []any{}, s.ok("GET", "/api/governance/customers", "")["customers"])
}

// IDs reach the routes still escaped and are decoded, and broken escaping is refused.
func TestRetiredRoutesDecodeIDs(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("team", "Data Team", "Data Team")
	s.entity("customer", "Big Co", "Big Co")
	assert.Equal(t, "Data Team", s.ok("GET", "/api/governance/teams/Data%20Team", "")["team"].(map[string]any)["id"])
	assert.Equal(t, "Big Co", s.ok("GET", "/api/governance/customers/Big%20Co", "")["customer"].(map[string]any)["id"])
	h := &GovernanceHandler{configStore: s.store, manager: s.manager}
	ctx := newTestRequestCtx("")
	ctx.SetUserValue("team_id", "%zz")
	h.getTeam(ctx)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	assert.Contains(t, string(ctx.Response.Body()), "Invalid team ID encoding")
}

// hiddenCustomerStore hides customers from scoped reads.
type hiddenCustomerStore struct {
	scopedEntityStore
}

// GetEntities leaves hidden records out.
func (s hiddenCustomerStore) GetEntities(ctx context.Context, params configstore.EntitiesQueryParams, tx ...*gorm.DB) ([]configstoreTables.TableEntity, int64, error) {
	rows, _, err := s.ConfigStore.GetEntities(ctx, params, tx...)
	rows = slices.DeleteFunc(rows, func(r configstoreTables.TableEntity) bool { return s.hidden[r.ID] })
	return rows, int64(len(rows)), err
}

// A customer outside the caller's scope is not shown on a team and cannot be named as its customer.
func TestRetiredTeamHidesACustomerOutOfScope(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("customer", "secret", "Secret")
	s.entity("team", "t", "T")
	h := &GovernanceHandler{manager: s.manager, configStore: hiddenCustomerStore{scopedEntityStore{ConfigStore: s.store, hidden: map[string]bool{"secret": true}}}}
	put := newTestRequestCtx(`{"customer_id":"secret"}`)
	put.SetUserValue("team_id", "t")
	h.updateTeam(put)
	assert.Equal(t, fasthttp.StatusBadRequest, put.Response.StatusCode())
	assert.Empty(t, s.links("t"))
	require.NoError(t, s.store.UpsertEntityLink(context.Background(), &configstoreTables.TableEntityLink{ChildType: "team", ChildID: "t", ParentType: "customer", ParentID: "secret", IsPrimary: true}))
	get := newTestRequestCtx("")
	get.SetUserValue("team_id", "t")
	h.getTeam(get)
	assert.Equal(t, fasthttp.StatusOK, get.Response.StatusCode())
	assert.NotContains(t, string(get.Response.Body()), "secret")
}

// A team linked under a customer through the record routes records the customer events, whichever
// record IDs it names, and other pairs the link events.
func TestLinkAuditNames(t *testing.T) {
	s := newRetiredRoutes(t)
	s.entity("customer", "acme", "Acme")
	s.entity("team", "t", "T")
	_, _, changes := s.call("PUT", "/api/governance/entities/team/t/links", `{"parent_type":"customer","parent_id":"acme"}`)
	require.Len(t, changes, 1)
	assert.Equal(t, "team.customer_attached", changes[0].EventName)
	assert.JSONEq(t, `{"customer_id":"acme","customer_name":"Acme"}`, string(changes[0].After))
	for _, tc := range []struct {
		child, parent string
		linked        bool
		event         string
	}{
		{"team", "customer", false, "team.customer_detached"},
		{"business_unit", "customer", true, "business_unit.customer_attached"},
		{"business_unit", "customer", false, "business_unit.customer_detached"},
		{"region", "customer", true, "region.linked"},
		{"team", "area", true, "team.linked"},
		{"team", "area", false, "team.unlinked"},
	} {
		event, _ := LinkAuditEvent(tc.child, &configstoreTables.TableEntity{EntityType: tc.parent, ID: "p"}, tc.linked)
		assert.Equal(t, tc.event, event)
	}
}
