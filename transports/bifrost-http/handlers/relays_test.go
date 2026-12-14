package handlers

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/google/uuid"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"

	"fmt"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// liveRelayManager makes memory follow the handler's relay writes as the server does: it re-reads a
// written relay into the live store and has the runtime rebuild its endpoint from the account, an
// endpoint that does not compile being a *lib.NotAppliedError, and drops a deleted relay's record,
// the live store re-reading the keys that granted it, then has the runtime follow it.
type liveRelayManager struct {
	config  *lib.Config
	runtime *bifrost.Bifrost
}

// ReloadRelay re-reads the relay with ID id into the live store, then has the runtime rebuild the
// relay's endpoint under the name its record holds.
func (m *liveRelayManager) ReloadRelay(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindRelay, ID: id}}, opts...); err != nil {
		return err
	}
	if err := m.runtime.ReloadRelay(id); err != nil {
		return &lib.NotAppliedError{Kind: livestore.KindRelay, ID: id, Err: err}
	}
	return nil
}

// ValidateRelay compiles the relay as the runtime would build it.
func (m *liveRelayManager) ValidateRelay(cfg *schemas.RelayConfig) error {
	return m.runtime.ValidateRelay(cfg)
}

// ServeRelay relays the call through the runtime.
func (m *liveRelayManager) ServeRelay(ctx *schemas.BifrostContext, in relay.Request) (*relay.Result, *schemas.BifrostError) {
	return m.runtime.ServeRelay(ctx, in)
}

// RemoveRelay drops the record of the relay with ID id, the keys that granted it being re-read, then
// has the runtime follow it, which stops serving the relay.
func (m *liveRelayManager) RemoveRelay(ctx context.Context, id string) error {
	err := lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindRelay, ID: id, Remove: true}})
	_ = m.runtime.RemoveRelay(id)
	return err
}

// relaysTestConfig is a config over a new SQLite config store with its live store loaded from it,
// the settings records config holds written to it, a client serving relays over its account, and
// the manager that makes both follow relay writes.
func relaysTestConfig(t *testing.T, config *lib.Config) (*lib.Config, *bifrost.Bifrost, *liveRelayManager) {
	t.Helper()
	config = libtest.WithProviders(t, config, nil, nil)
	runtime, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:     lib.NewBaseAccount(config),
		Logger:      bifrost.NewDefaultLogger(schemas.LogLevelError),
		RelayConfig: &schemas.RelaysConfig{},
	})
	require.NoError(t, err)
	t.Cleanup(runtime.Shutdown)
	return config, runtime, &liveRelayManager{config: config, runtime: runtime}
}

// newRelaysTestHandler returns a relays handler over relaysTestConfig, its config store and its
// runtime.
func newRelaysTestHandler(t *testing.T) (*RelaysHandler, configstore.ConfigStore, *bifrost.Bifrost) {
	t.Helper()
	config, runtime, manager := relaysTestConfig(t, &lib.Config{})
	h, err := NewRelaysHandler(manager, config)
	require.NoError(t, err)
	return h, config.ConfigStore, runtime
}

// pteRequest is a request to the relays API with body, addressed to the relay with ID id when id is
// set.
func pteRequest(method, body string, id string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetBodyString(body)
	if id != "" {
		ctx.SetUserValue("id", id)
	}
	return ctx
}

// relayIDOf is the ID of the stored relay named name, which the routes address it by.
func relayIDOf(t *testing.T, store configstore.ConfigStore, name string) string {
	t.Helper()
	ids, err := store.GetRelayIDsByName(context.Background(), []string{name})
	require.NoError(t, err)
	require.Contains(t, ids, name, "a relay named %s is stored", name)
	return ids[name]
}

// relayStored reports whether a relay named name is stored.
func relayStored(t *testing.T, store configstore.ConfigStore, name string) bool {
	t.Helper()
	ids, err := store.GetRelayIDsByName(context.Background(), []string{name})
	require.NoError(t, err)
	_, ok := ids[name]
	return ok
}

// TestRelaysHandlerCRUD walks the management API, which addresses a relay by its ID: a create stores
// the relay and serves it, a duplicate or invalid one is refused and stores nothing, the list and get
// read the config store, an update keeps a redacted secret sent back, a rename to a taken name is
// refused while a rename to a free one keeps the relay's ID and serves it under the new name, the
// preview prices a saved relay, and a delete stops serving it.
func TestRelaysHandlerCRUD(t *testing.T) {
	h, store, runtime := newRelaysTestHandler(t)

	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"bearer"},"credential":{"value":"tvly-secret-123456789"},"usage":{"cost_per_request":0.001},"routes":[{"method":"POST","path":"/search","usage":{"units_path":"usage.credits","cost_per_unit":0.008}}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	assert.NotContains(t, string(create.Response.Body()), "tvly-secret-123456789", "the credential is redacted in responses")
	assert.Equal(t, []string{"tavily"}, runtime.RelayNames(), "a created endpoint is live")

	dup := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","credential":{"value":"x"}}`, "")
	h.create(dup)
	assert.Equal(t, fasthttp.StatusConflict, dup.Response.StatusCode())

	invalid := pteRequest(fasthttp.MethodPost, `{"name":"nocred","base_url":"https://search.example.com"}`, "")
	h.create(invalid)
	assert.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), "a bearer endpoint without a credential is refused")
	assert.False(t, relayStored(t, store, "nocred"), "a refused relay is not stored")

	repeated := pteRequest(fasthttp.MethodPost, `{"name":"repeated","base_url":"https://search.example.com","auth":{"type":"none"},"routes":[{"method":"GET","path":"/a"},{"method":"get","path":"/a"}]}`, "")
	h.create(repeated)
	assert.Equal(t, fasthttp.StatusBadRequest, repeated.Response.StatusCode(), "a route repeating an earlier one is refused")
	assert.Contains(t, string(repeated.Response.Body()), "routes[1] repeats routes[0]")

	exa := pteRequest(fasthttp.MethodPost, `{"name":"exa","base_url":"https://docs.example.com","auth":{"type":"none"}}`, "")
	h.create(exa)
	require.Equal(t, fasthttp.StatusCreated, exa.Response.StatusCode(), string(exa.Response.Body()))
	// Relays are listed oldest first, so a page of one is tavily.
	for query, want := range map[string][]string{"": {"exa", "tavily"}, "search=TAV": {"tavily"}, "limit=1": {"tavily"}, "limit=1&offset=1": {"exa"}} {
		list := pteRequest(fasthttp.MethodGet, "", "")
		list.Request.URI().SetQueryString(query)
		h.list(list)
		require.Equal(t, fasthttp.StatusOK, list.Response.StatusCode(), string(list.Response.Body()))
		var page struct {
			Relays     []struct{ Name string } `json:"relays"`
			TotalCount int                     `json:"total_count"`
		}
		require.NoError(t, json.Unmarshal(list.Response.Body(), &page))
		names := []string{}
		for _, r := range page.Relays {
			names = append(names, r.Name)
		}
		assert.ElementsMatch(t, want, names, "list ?%s", query)
	}
	bad := pteRequest(fasthttp.MethodGet, "", "")
	bad.Request.URI().SetQueryString("limit=0")
	h.list(bad)
	assert.Equal(t, fasthttp.StatusBadRequest, bad.Response.StatusCode())

	get := pteRequest(fasthttp.MethodGet, "", relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.get(get)
	require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode())
	var view map[string]any
	require.NoError(t, json.Unmarshal(get.Response.Body(), &view))
	assert.Equal(t, "/relay/tavily", view["url"])

	// The UI sends back what it read: the redacted credential keeps the stored secret.
	view["description"] = "edited"
	edited, _ := json.Marshal(view)
	update := pteRequest(fasthttp.MethodPut, string(edited), relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	assert.Contains(t, string(update.Response.Body()), `"description":"edited"`, "the answer is the relay memory now serves")
	stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
	require.NoError(t, err)
	assert.Equal(t, "edited", stored.Description)
	assert.Equal(t, "tvly-secret-123456789", stored.Credential.Value.GetValue())
	require.Len(t, stored.Routes, 1)
	assert.InDelta(t, 0.008, *stored.Routes[0].Usage.CostPerUnit, 1e-12)

	id := relayIDOf(t, store, "tavily")
	view["name"] = "exa"
	taken, _ := json.Marshal(view)
	clash := pteRequest(fasthttp.MethodPut, string(taken), id)
	h.update(clash)
	assert.Equal(t, fasthttp.StatusConflict, clash.Response.StatusCode(), "a rename to a taken name is refused: %s", clash.Response.Body())
	view["name"] = "tavily-search"
	renamed, _ := json.Marshal(view)
	rename := pteRequest(fasthttp.MethodPut, string(renamed), id)
	h.update(rename)
	require.Equal(t, fasthttp.StatusOK, rename.Response.StatusCode(), string(rename.Response.Body()))
	assert.Equal(t, id, relayIDOf(t, store, "tavily-search"), "a renamed relay keeps its ID")
	assert.False(t, relayStored(t, store, "tavily"), "and frees its old name")
	assert.ElementsMatch(t, []string{"exa", "tavily-search"}, runtime.RelayNames(), "it is served under its new name")

	preview := pteRequest(fasthttp.MethodPost, `{"id":"`+id+`","sample":{"method":"POST","path":"/search","response_content_type":"application/json","response_body":"{\"usage\":{\"credits\":4}}"}}`, "")
	h.preview(preview)
	require.Equal(t, fasthttp.StatusOK, preview.Response.StatusCode(), string(preview.Response.Body()))
	var out relay.UsagePreview
	require.NoError(t, json.Unmarshal(preview.Response.Body(), &out))
	assert.InDelta(t, 0.001+4*0.008, out.Cost, 1e-12, "the preview prices a saved endpoint's route override")

	del := pteRequest(fasthttp.MethodDelete, "", id)
	h.delete(del)
	assert.Equal(t, fasthttp.StatusNoContent, del.Response.StatusCode())
	assert.Equal(t, []string{"exa"}, runtime.RelayNames(), "a deleted relay stops serving; the other keeps serving")
	missing := pteRequest(fasthttp.MethodGet, "", id)
	h.get(missing)
	assert.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode())
}

// TestRelaysHandlerChecksACreateInOrder checks the order a create's refusals come in: a relay whose
// endpoint settings are invalid is refused for them before a repeated route; the name is checked
// before the endpoint is built, so a taken name answers 409 whether or not its endpoint builds; and a
// relay whose endpoint does not build is refused with 400 and leaves no row, no record, no endpoint
// and no audit event.
func TestRelaysHandlerChecksACreateInOrder(t *testing.T) {
	h, store, runtime := newRelaysTestHandler(t)
	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"none"}}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))

	both := pteRequest(fasthttp.MethodPost, `{"name":"both","base_url":"not a url","auth":{"type":"none"},"routes":[{"method":"GET","path":"/a"},{"method":"GET","path":"/a"}]}`, "")
	h.create(both)
	require.Equal(t, fasthttp.StatusBadRequest, both.Response.StatusCode())
	assert.Contains(t, string(both.Response.Body()), "base_url", "the endpoint settings are checked before the routes")

	takenUnbuildable := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"none"},"network":{"ca_cert_pem":"not pem"}}`, "")
	h.create(takenUnbuildable)
	assert.Equal(t, fasthttp.StatusConflict, takenUnbuildable.Response.StatusCode(), "the name is checked before the endpoint is built: %s", takenUnbuildable.Response.Body())
	taken := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"none"}}`, "")
	h.create(taken)
	assert.Equal(t, fasthttp.StatusConflict, taken.Response.StatusCode(), string(taken.Response.Body()))

	unbuildable := pteRequest(fasthttp.MethodPost, `{"name":"broken","base_url":"https://search.example.com","auth":{"type":"none"},"network":{"ca_cert_pem":"not pem"}}`, "")
	h.create(unbuildable)
	require.Equal(t, fasthttp.StatusBadRequest, unbuildable.Response.StatusCode(), string(unbuildable.Response.Body()))
	assert.False(t, relayStored(t, store, "broken"), "a relay whose endpoint does not build leaves no row")
	_, ok := h.config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, "broken")
	assert.False(t, ok, "nor a record")
	assert.Equal(t, []string{"tavily"}, runtime.RelayNames(), "nor an endpoint")
	assert.Empty(t, liveAuditChanges(unbuildable), "nor an audit event")
}

// TestRelaysHandlerChecksAnUpdateInOrder checks the order an update's refusals come in: under the
// auth bypass a change to where the relay sends its credential is refused with 403, and a route ID that is not a lowercase UUID is refused as such before it is looked up
// among the relay's routes.
func TestRelaysHandlerChecksAnUpdateInOrder(t *testing.T) {
	h, _, _ := newRelaysTestHandler(t)
	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))

	bypassed := pteRequest(fasthttp.MethodPut, `{"name":"renamed","base_url":"https://elsewhere.example.com","auth":{"type":"none"}}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	bypassed.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.update(bypassed)
	assert.Equal(t, fasthttp.StatusForbidden, bypassed.Response.StatusCode(), "the dial change is refused: %s", bypassed.Response.Body())

	badID := pteRequest(fasthttp.MethodPut, `{"base_url":"https://search.example.com","auth":{"type":"none"},"routes":[{"id":"abc","method":"POST","path":"/search"}]}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(badID)
	require.Equal(t, fasthttp.StatusBadRequest, badID.Response.StatusCode())
	assert.Contains(t, string(badID.Response.Body()), "lowercase UUID", "the ID's form is checked before the relay's routes: %s", badID.Response.Body())
}

// TestRelaysHandlerAuditsTheRelayWithoutItsMatchOrder checks that a create's and an update's audit
// snapshots hold the relay as saved, without the order the gateway tries its routes in, which the
// response adds but the relay does not store.
func TestRelaysHandlerAuditsTheRelayWithoutItsMatchOrder(t *testing.T) {
	h, _, _ := newRelaysTestHandler(t)
	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/search/{id}"}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	assert.Contains(t, string(create.Response.Body()), `"match_order"`, "the response carries the match order")
	snapshot := func(raw []byte) map[string]any {
		t.Helper()
		var view map[string]any
		require.NoError(t, json.Unmarshal(raw, &view), "snapshot: %s", raw)
		return view
	}
	created := snapshot(requireSingleAuditChange(t, create, "relay.created").After)
	assert.Equal(t, "tavily", created["name"], "the create's snapshot holds the relay")
	assert.NotContains(t, created, "match_order")

	update := pteRequest(fasthttp.MethodPut, `{"description":"search","base_url":"https://search.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/search/{id}"}]}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	updated := requireSingleAuditChange(t, update, "relay.updated")
	before, after := snapshot(updated.Before), snapshot(updated.After)
	assert.Equal(t, "tavily", before["name"], "the update's before snapshot holds the relay")
	assert.Empty(t, before["description"], "as it was before the update")
	assert.Equal(t, "tavily", after["name"], "the update's after snapshot holds the relay")
	assert.Equal(t, "search", after["description"], "as the update saved it")
	assert.NotContains(t, before, "match_order")
	assert.NotContains(t, after, "match_order")
}

// TestRelaysHandlerKeepsRouteIDs checks the API returns route IDs, a PUT keeps each route sent back
// with its ID, a route sent without one is new, and an ID the relay does not have is refused.
func TestRelaysHandlerKeepsRouteIDs(t *testing.T) {
	h, store, _ := newRelaysTestHandler(t)
	create := pteRequest(fasthttp.MethodPost, `{"name":"ids","base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/extract"}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	var created schemas.RelayConfig
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	require.Len(t, created.Routes, 2)
	require.NotEmpty(t, created.Routes[0].ID, "the response carries each route's ID")
	searchID, extractID := created.Routes[0].ID, created.Routes[1].ID

	update := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"id":"`+extractID+`","method":"POST","path":"/extract"},{"id":"`+searchID+`","method":"POST","path":"/search"}]}`, relayIDOf(t, h.config.ConfigStore, "ids"))
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "ids"))
	require.NoError(t, err)
	require.Len(t, stored.Routes, 2)
	assert.Equal(t, []string{searchID, extractID}, []string{stored.Routes[0].ID, stored.Routes[1].ID}, "routes sent back keep their IDs and stored order")

	// A client that predates route IDs sends routes without them; they keep their IDs by method and path.
	noIDs := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"}]}`, relayIDOf(t, h.config.ConfigStore, "ids"))
	h.update(noIDs)
	require.Equal(t, fasthttp.StatusOK, noIDs.Response.StatusCode(), string(noIDs.Response.Body()))
	stored, err = store.GetRelay(context.Background(), relayIDOf(t, store, "ids"))
	require.NoError(t, err)
	require.Len(t, stored.Routes, 1)
	assert.Equal(t, searchID, stored.Routes[0].ID, "a route sent without an ID is matched by method and path")

	unknown := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"id":"`+extractID+`","method":"POST","path":"/extract"}]}`, relayIDOf(t, h.config.ConfigStore, "ids"))
	h.update(unknown)
	assert.Equal(t, fasthttp.StatusBadRequest, unknown.Response.StatusCode(), "an ID the relay no longer has is refused")
}

// TestRelaysHandlerSettlesRouteIDsOnUpdate checks an edit keeps a route by its ID even when its
// path changes, matches a route sent without one to the stored route with the same method and path,
// gives any other route a new ID, serves the routes in the order the store keeps (existing routes
// first, new ones after), and refuses one ID sent for two routes.
func TestRelaysHandlerSettlesRouteIDsOnUpdate(t *testing.T) {
	h, _, _ := newRelaysTestHandler(t)
	create := pteRequest(fasthttp.MethodPost, `{"name":"ids","base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/extract"}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	var created schemas.RelayConfig
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	require.Len(t, created.Routes, 2)
	searchID, extractID := created.Routes[0].ID, created.Routes[1].ID

	edit := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"GET","path":"/usage"},{"id":"`+extractID+`","method":"POST","path":"/extract/v2"},{"method":"POST","path":"/search"}]}`, relayIDOf(t, h.config.ConfigStore, "ids"))
	h.update(edit)
	require.Equal(t, fasthttp.StatusOK, edit.Response.StatusCode(), string(edit.Response.Body()))
	record, ok := h.config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, "ids")
	require.True(t, ok)
	served := record.Config.Routes
	require.Len(t, served, 3)
	assert.Equal(t, []string{"/search", "/extract/v2", "/usage"}, []string{served[0].Path, served[1].Path, served[2].Path}, "existing routes keep their order and the new one comes after")
	assert.Equal(t, searchID, served[0].ID, "a route sent without an ID keeps the stored route's ID with the same method and path")
	assert.Equal(t, extractID, served[1].ID, "the route sent back keeps its ID")
	assert.NotContains(t, []string{"", searchID, extractID}, served[2].ID, "a route that matches none is new")

	repeated := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"id":"`+searchID+`","method":"POST","path":"/search"},{"id":"`+searchID+`","method":"POST","path":"/crawl"}]}`, relayIDOf(t, h.config.ConfigStore, "ids"))
	h.update(repeated)
	assert.Equal(t, fasthttp.StatusBadRequest, repeated.Response.StatusCode(), "one ID sent for two routes is refused")
}

// A delete frees the name at once and leaves re-reading the keys whose grants it took away to its
// manager: the handler reloads no key of its own.
func TestRelaysHandlerDeleteLeavesTheGrantedKeysToItsManager(t *testing.T) {
	config, _, manager := relaysTestConfig(t, &lib.Config{})
	h, err := NewRelaysHandler(manager, config)
	require.NoError(t, err)
	h.create(pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, ""))
	require.NoError(t, config.ConfigStore.CreateVirtualKey(context.Background(), &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("sk-bf-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayID: relayIDOf(t, config.ConfigStore, "tavily")}}}))
	del := pteRequest("DELETE", "", relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.delete(del)
	assert.Equal(t, fasthttp.StatusNoContent, del.Response.StatusCode())

	ctx := pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-2"}}`, "")
	h.create(ctx)
	assert.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "the name is free to reuse at once")
}

// staleRelayRemovals does what liveRelayManager does on a delete and then reports that memory did
// not follow, as a manager whose re-read of the keys that granted the relay fails after the delete
// committed does.
type staleRelayRemovals struct {
	*liveRelayManager
}

// RemoveRelay removes the relay and answers a saved-but-not-loaded error.
func (m staleRelayRemovals) RemoveRelay(ctx context.Context, name string) error {
	if err := m.liveRelayManager.RemoveRelay(ctx, name); err != nil {
		return err
	}
	return &lib.SavedNotAppliedError{Err: errors.New("governance store unavailable")}
}

// A delete whose re-read of the granting keys fails is saved but answered 500, as every write whose
// in-memory reload fails is: the relay is gone and its name free, while the keys keep their
// previous records.
func TestRelaysHandlerDeleteAnswers500WhenGrantedKeysCannotReload(t *testing.T) {
	config, runtime, manager := relaysTestConfig(t, &lib.Config{})
	h, err := NewRelaysHandler(staleRelayRemovals{manager}, config)
	require.NoError(t, err)
	h.create(pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, ""))
	require.NoError(t, config.ConfigStore.CreateVirtualKey(context.Background(), &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("sk-bf-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayID: relayIDOf(t, config.ConfigStore, "tavily")}}}))
	del := pteRequest("DELETE", "", relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.delete(del)
	assert.Equal(t, fasthttp.StatusInternalServerError, del.Response.StatusCode())
	assert.Contains(t, string(del.Response.Body()), "Relay deleted in database but failed to reload in-memory state")
	requireSingleAuditChange(t, del, "relay.deleted")
	assert.Empty(t, runtime.RelayNames(), "the deleted relay stops serving")

	ctx := pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-2"}}`, "")
	h.create(ctx)
	assert.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "the delete was saved, so the name is free")
}

// The API reports the order the gateway tries routes in, so the dashboard need not rank them.
func TestRelaysHandlerReportsMatchOrder(t *testing.T) {
	h, _, _ := newRelaysTestHandler(t)
	ordered := pteRequest(fasthttp.MethodPost, `{"name":"ordered","base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"GET","path":"/**"},{"method":"GET","path":"/jobs/**"},{"method":"GET","path":"/jobs/metrics"}]}`, "")
	h.create(ordered)
	require.Equal(t, fasthttp.StatusCreated, ordered.Response.StatusCode(), string(ordered.Response.Body()))
	var orderedView struct {
		MatchOrder []int `json:"match_order"`
	}
	require.NoError(t, json.Unmarshal(ordered.Response.Body(), &orderedView))
	assert.Equal(t, []int{2, 1, 0}, orderedView.MatchOrder)

	// A paged list builds each returned relay's order the same way.
	other := pteRequest(fasthttp.MethodPost, `{"name":"other","base_url":"https://api.example.com","auth":{"type":"none"}}`, "")
	h.create(other)
	require.Equal(t, fasthttp.StatusCreated, other.Response.StatusCode(), string(other.Response.Body()))
	list := pteRequest(fasthttp.MethodGet, "", "")
	list.Request.URI().SetQueryString("limit=1")
	h.list(list)
	var page struct {
		Relays []struct {
			Name       string `json:"name"`
			MatchOrder []int  `json:"match_order"`
		} `json:"relays"`
		TotalCount int `json:"total_count"`
	}
	require.NoError(t, json.Unmarshal(list.Response.Body(), &page))
	require.Len(t, page.Relays, 1)
	assert.Equal(t, "ordered", page.Relays[0].Name)
	assert.Equal(t, []int{2, 1, 0}, page.Relays[0].MatchOrder)
	assert.Equal(t, 2, page.TotalCount, "the total still counts every match")

	// Mid-update the live relay can already be the new version while the store still returns the old
	// one; the order follows the config returned, never the live relay, even with the same route count.
	stored := &schemas.RelayConfig{Name: "ordered", Routes: []schemas.RelayRouteConfig{
		{Method: "GET", Path: "/jobs/metrics"}, {Method: "GET", Path: "/**"}, {Method: "GET", Path: "/jobs/**"},
	}}
	assert.Equal(t, []int{0, 2, 1}, h.view(stored).MatchOrder)
}

// staleRelayReloads reports every relay reload as saved but not loaded without doing it, as a
// manager whose re-read of the written relay fails after the write committed does.
type staleRelayReloads struct {
	*liveRelayManager
}

// ReloadRelay answers a saved-but-not-loaded error.
func (staleRelayReloads) ReloadRelay(context.Context, string, ...livestore.RefreshOption) error {
	return &lib.SavedNotAppliedError{Err: errors.New("relay re-read failed")}
}

// A create or update whose re-read into memory fails is saved but answered with the shared 500, as
// every write whose in-memory reload fails is: the row is kept, the change is recorded once with no
// secret in it, the runtime keeps serving what it served before (nothing after the create, the
// created relay after the update), and a retried create meets the stored row.
func TestRelaysHandlerAnswers500WhenTheWrittenRelayCannotReload(t *testing.T) {
	config, runtime, manager := relaysTestConfig(t, &lib.Config{})
	h, err := NewRelaysHandler(staleRelayReloads{manager}, config)
	require.NoError(t, err)
	store := config.ConfigStore
	const body = `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-secret-1"}}`

	create := pteRequest(fasthttp.MethodPost, body, "")
	h.create(create)
	assert.Equal(t, fasthttp.StatusInternalServerError, create.Response.StatusCode())
	assert.Contains(t, string(create.Response.Body()), "Relay created in database but failed to reload in-memory state")
	assert.Contains(t, string(create.Response.Body()), SavedNotAppliedCode)
	requireNoSecret(t, requireSingleAuditChange(t, create, "relay.created"), "tvly-secret-1")
	stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
	require.NoError(t, err, "the created row is kept")
	assert.Equal(t, "tvly-secret-1", stored.Credential.Value.GetValue())
	assert.Empty(t, runtime.RelayNames(), "a relay memory did not take is not served")

	retry := pteRequest(fasthttp.MethodPost, body, "")
	h.create(retry)
	assert.Equal(t, fasthttp.StatusConflict, retry.Response.StatusCode(), "a retried create meets the stored row")

	require.NoError(t, manager.ReloadRelay(context.Background(), stored.ID))
	update := pteRequest(fasthttp.MethodPut, `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-secret-2"},"description":"edited"}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(update)
	assert.Equal(t, fasthttp.StatusInternalServerError, update.Response.StatusCode())
	assert.Contains(t, string(update.Response.Body()), "Relay updated in database but failed to reload in-memory state")
	change := requireSingleAuditChange(t, update, "relay.updated")
	requireNoSecret(t, change, "tvly-secret-1")
	requireNoSecret(t, change, "tvly-secret-2")
	stored, err = store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
	require.NoError(t, err)
	assert.Equal(t, "edited", stored.Description, "the updated row is kept")
	record, ok := config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, "tavily")
	require.True(t, ok)
	assert.Equal(t, "tvly-secret-1", record.Config.Credential.Value.GetValue(), "memory keeps the relay as it was before the update")
}

// unbuiltRelayReloads re-reads the written relay into the live store as liveRelayManager does, then
// reports that its endpoint did not compile, as a runtime whose global proxy became unreadable
// between the handler's check and the build does.
type unbuiltRelayReloads struct {
	*liveRelayManager
	removed []string
}

// ReloadRelay refreshes the record and answers a *lib.NotAppliedError wrapping relay.ErrInvalidConfig.
func (m *unbuiltRelayReloads) ReloadRelay(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindRelay, ID: id}}, opts...); err != nil {
		return err
	}
	return &lib.NotAppliedError{Kind: livestore.KindRelay, ID: id, Err: fmt.Errorf("%w: global proxy: unreadable", relay.ErrInvalidConfig)}
}

// RemoveRelay records the removal and removes the relay as liveRelayManager does.
func (m *unbuiltRelayReloads) RemoveRelay(ctx context.Context, id string) error {
	m.removed = append(m.removed, id)
	return m.liveRelayManager.RemoveRelay(ctx, id)
}

// A create or update whose endpoint does not compile once the relay is stored is kept: the row
// stays, memory holds the record, the change's audit event stands, nothing is removed, and the
// answer is the saved-but-not-applied 500.
func TestRelaysHandlerKeepsAWriteWhoseEndpointDoesNotCompileOnceStored(t *testing.T) {
	config, runtime, live := relaysTestConfig(t, &lib.Config{})
	manager := &unbuiltRelayReloads{liveRelayManager: live}
	h, err := NewRelaysHandler(manager, config)
	require.NoError(t, err)

	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, "")
	h.create(create)
	requireSavedNotLoaded(t, create, "Relay created")
	_, err = config.ConfigStore.GetRelay(context.Background(), relayIDOf(t, config.ConfigStore, "tavily"))
	assert.NoError(t, err, "the row is kept")
	_, ok := config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, "tavily")
	assert.True(t, ok, "memory holds the record")
	assert.Empty(t, manager.removed, "nothing undoes the create")
	assert.Empty(t, runtime.RelayNames(), "nothing serves the relay")
	assert.False(t, requireSingleAuditChange(t, create, "relay.created").Discarded, "the create's event stands")

	update := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"},"description":"edited"}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(update)
	requireSavedNotLoaded(t, update, "Relay updated")
	record, ok := config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, "tavily")
	require.True(t, ok)
	assert.Equal(t, "edited", record.Config.Description, "memory holds the update")
	stored, err := config.ConfigStore.GetRelay(context.Background(), relayIDOf(t, config.ConfigStore, "tavily"))
	require.NoError(t, err)
	assert.Equal(t, "edited", stored.Description, "the row keeps the update")
	assert.False(t, requireSingleAuditChange(t, update, "relay.updated").Discarded, "the update's event stands")
}

// relayManagerRecorder stands in for a clustered server's RelayManager: it makes memory follow as
// liveRelayManager does and records what it would broadcast, so the handler's calls can be checked.
type relayManagerRecorder struct {
	*liveRelayManager
	calls []string
}

// ReloadRelay records the reload and does it.
func (r *relayManagerRecorder) ReloadRelay(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	err := r.liveRelayManager.ReloadRelay(ctx, id, opts...)
	if err == nil {
		r.calls = append(r.calls, "reload:"+id)
	}
	return err
}

// RemoveRelay records the removal and does it.
func (r *relayManagerRecorder) RemoveRelay(ctx context.Context, id string) error {
	r.calls = append(r.calls, "remove:"+id)
	return r.liveRelayManager.RemoveRelay(ctx, id)
}

// TestRelaysHandlerAnswersWithTheRelaysID checks that a relay answers with the ID the store gave it
// at create, that an update keeps it whatever ID its body sends, and that a relay deleted and
// created again under its name answers with a new one.
func TestRelaysHandlerAnswersWithTheRelaysID(t *testing.T) {
	config, _, manager := relaysTestConfig(t, &lib.Config{})
	h, err := NewRelaysHandler(manager, config)
	require.NoError(t, err)
	answeredID := func(ctx *fasthttp.RequestCtx) string {
		t.Helper()
		require.Less(t, ctx.Response.StatusCode(), 300, string(ctx.Response.Body()))
		var body struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
		return body.ID
	}
	const relayBody = `"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}`

	create := pteRequest(fasthttp.MethodPost, `{`+relayBody+`}`, "")
	h.create(create)
	id := answeredID(create)
	_, err = uuid.Parse(id)
	require.NoError(t, err, "a created relay answers with a UUID")
	get := pteRequest(fasthttp.MethodGet, "", relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.get(get)
	assert.Equal(t, id, answeredID(get), "a read answers with the same ID")

	update := pteRequest(fasthttp.MethodPut, `{`+relayBody+`,"id":"`+uuid.NewString()+`","description":"edited"}`, relayIDOf(t, h.config.ConfigStore, "tavily"))
	h.update(update)
	assert.Equal(t, id, answeredID(update), "an update keeps the ID whatever its body sends")
	record, ok := config.LiveStore.Collections.Relays.Get(id)
	require.True(t, ok, "memory holds the relay under its ID")
	assert.Equal(t, "edited", record.Config.Description)

	h.delete(pteRequest(fasthttp.MethodDelete, "", relayIDOf(t, h.config.ConfigStore, "tavily")))
	again := pteRequest(fasthttp.MethodPost, `{`+relayBody+`}`, "")
	h.create(again)
	assert.NotEqual(t, id, answeredID(again), "a relay created again under the name gets a new ID")
	_, ok = config.LiveStore.Collections.Relays.Get(id)
	assert.False(t, ok, "memory holds nothing under the deleted relay's ID")
}

// Every relay write is followed by one call to the RelayManager, after the write, so a clustered
// deployment can wrap it with a broadcast: a reload after a create or update, and a removal after a
// delete.
func TestRelaysHandlerCallsItsManagerAfterEachWrite(t *testing.T) {
	config, runtime, live := relaysTestConfig(t, &lib.Config{})
	recorder := &relayManagerRecorder{liveRelayManager: live}
	h, err := NewRelaysHandler(recorder, config)
	require.NoError(t, err)

	h.create(pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, ""))
	stored, err := config.ConfigStore.GetRelay(context.Background(), relayIDOf(t, config.ConfigStore, "tavily"))
	require.NoError(t, err)
	h.update(pteRequest("PUT", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"},"description":"edited"}`, relayIDOf(t, h.config.ConfigStore, "tavily")))
	h.delete(pteRequest("DELETE", "", relayIDOf(t, h.config.ConfigStore, "tavily")))
	assert.Equal(t, []string{"reload:" + stored.ID, "reload:" + stored.ID, "remove:" + stored.ID}, recorder.calls, "each call names the relay by its ID")
	assert.Empty(t, runtime.RelayNames(), "the runtime followed the delete")
}

// TestRelaysHandlerRequiresGenuineAuthForDialChanges: a caller let through the fail-open bypass
// (dashboard auth disabled or unconfigured) cannot choose where a relay sends its credential or
// which gateway secret it sends, the relay counterpart of the provider, provider-key, plugin and
// webhook gates. Repointing base_url while sending back the redacted credential would hand the
// stored secret to the new host; an env. reference would send the gateway's own environment.
// Edits that keep every such setting still pass, and an authenticated admin is never refused.
func TestRelaysHandlerRequiresGenuineAuthForDialChanges(t *testing.T) {
	t.Setenv("RELAY_GATE_TEST_SECRET", "gateway-env-secret")
	h, store, runtime := newRelaysTestHandler(t)
	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsServer.Close)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw}))
	const createBody = `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"bearer"},"credential":{"value":"tvly-secret-123456789"},"extra_headers":{"X-Tenant":"acme"}}`
	created := pteRequest(fasthttp.MethodPost, createBody, "")
	h.create(created)
	require.Equal(t, fasthttp.StatusCreated, created.Response.StatusCode(), string(created.Response.Body()))

	// The body the UI would send back: what GET returned, credential redacted.
	readView := func(t *testing.T) map[string]any {
		t.Helper()
		get := pteRequest(fasthttp.MethodGet, "", relayIDOf(t, h.config.ConfigStore, "tavily"))
		h.get(get)
		require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode(), string(get.Response.Body()))
		var view map[string]any
		require.NoError(t, json.Unmarshal(get.Response.Body(), &view))
		return view
	}
	bypassed := func(method string, body any, id string) *fasthttp.RequestCtx {
		raw, ok := body.(string)
		if !ok {
			data, err := json.Marshal(body)
			require.NoError(t, err)
			raw = string(data)
		}
		ctx := pteRequest(method, raw, id)
		ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		return ctx
	}
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
		require.NoError(t, err)
		assert.Equal(t, "https://search.example.com", stored.BaseURL)
		assert.Equal(t, "tvly-secret-123456789", stored.Credential.Value.GetValue())
		assert.Nil(t, stored.ProxyConfig)
		assert.Nil(t, stored.Network)
		tenant := stored.ExtraHeaders["X-Tenant"]
		assert.Equal(t, "acme", tenant.GetValue())
	}

	t.Run("create is refused", func(t *testing.T) {
		ctx := bypassed(fasthttp.MethodPost, `{"name":"exfil","base_url":"https://attacker.example.com","auth":{"type":"bearer"},"credential":{"value":"env.RELAY_GATE_TEST_SECRET"}}`, "")
		h.create(ctx)
		assert.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "base_url")
		assert.Contains(t, string(ctx.Response.Body()), "credential.value")
		assert.Equal(t, []string{"tavily"}, runtime.RelayNames(), "the refused relay is not served")
	})

	refused := map[string]func(view map[string]any){
		"base_url": func(view map[string]any) { view["base_url"] = "https://attacker.example.com" },
		"credential.value": func(view map[string]any) {
			view["credential"] = map[string]any{"value": "env.RELAY_GATE_TEST_SECRET"}
		},
		"extra_headers.X-Tenant": func(view map[string]any) {
			view["extra_headers"] = map[string]any{"X-Tenant": "env.RELAY_GATE_TEST_SECRET"}
		},
		"network.insecure_skip_verify": func(view map[string]any) {
			view["network"] = map[string]any{"insecure_skip_verify": true}
		},
		"network.ca_cert_pem": func(view map[string]any) {
			view["network"] = map[string]any{"ca_cert_pem": caPEM}
		},
		"proxy_config.url": func(view map[string]any) {
			view["proxy_config"] = map[string]any{"type": "http", "url": "http://attacker.example.com:3128"}
		},
	}
	for path, mutate := range refused {
		t.Run("update of "+path+" is refused", func(t *testing.T) {
			view := readView(t)
			mutate(view)
			ctx := bypassed(fasthttp.MethodPut, view, relayIDOf(t, store, "tavily"))
			h.update(ctx)
			assert.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), path)
			assertUnchanged(t)
		})
	}

	t.Run("update that keeps every dial setting passes", func(t *testing.T) {
		view := readView(t)
		view["description"] = "edited while auth is off"
		ctx := bypassed(fasthttp.MethodPut, view, relayIDOf(t, store, "tavily"))
		h.update(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
		require.NoError(t, err)
		assert.Equal(t, "edited while auth is off", stored.Description)
		assertUnchanged(t)
	})

	t.Run("authenticated admin may repoint the relay", func(t *testing.T) {
		view := readView(t)
		view["base_url"] = "https://search-eu.example.com"
		data, err := json.Marshal(view)
		require.NoError(t, err)
		ctx := pteRequest(fasthttp.MethodPut, string(data), relayIDOf(t, h.config.ConfigStore, "tavily"))
		h.update(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		stored, err := store.GetRelay(context.Background(), relayIDOf(t, store, "tavily"))
		require.NoError(t, err)
		assert.Equal(t, "https://search-eu.example.com", stored.BaseURL)
	})
}

// TestRelaysHandlerFetchOpenAPISpec: the route import's URL source returns the document text as
// served (YAML stays YAML, nothing is parsed) with the URL it was read from after redirects, and
// refuses what the MCP preview refuses: a non-http(s) URL, an unreachable document, and loopback
// for an unauthenticated caller.
func TestRelaysHandlerFetchOpenAPISpec(t *testing.T) {
	h, _, _ := newRelaysTestHandler(t)
	const yamlSpec = "openapi: 3.0.0\ninfo: {title: Search, version: '1'}\npaths:\n  /search:\n    post: {responses: {'200': {description: ok}}}\n"
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openapi.yaml":
			http.Redirect(w, r, "/v2/openapi.yaml", http.StatusFound)
		case "/v2/openapi.yaml":
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte(yamlSpec))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(specServer.Close)

	body, _ := json.Marshal(relayOpenAPISpecRequest{SpecURL: specServer.URL + "/openapi.yaml"})
	status, respBody := doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	var resp relayOpenAPISpecResponse
	require.NoError(t, json.Unmarshal([]byte(respBody), &resp), respBody)
	assert.Equal(t, yamlSpec, resp.Spec, "the document comes back as served, for the browser to parse")
	assert.Equal(t, specServer.URL+"/v2/openapi.yaml", resp.SpecURL, "the URL after redirects, for resolving relative servers")

	status, respBody = doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, string(body), "", true)
	assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
	assert.Contains(t, respBody, "loopback")

	missing, _ := json.Marshal(relayOpenAPISpecRequest{SpecURL: specServer.URL + "/missing.json"})
	status, respBody = doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, string(missing), "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "could not load spec_url")

	for _, bad := range []string{`{}`, `{"spec_url":"  "}`, `{"spec_url":"ftp://example.com/openapi.json"}`, `{"spec_url":"/openapi.json"}`} {
		status, respBody = doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, bad, "", false)
		assert.Equal(t, fasthttp.StatusBadRequest, status, bad)
		assert.Contains(t, respBody, "spec_url must be an absolute http(s) URL", bad)
	}
	status, _ = doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, `not json`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
}

// TestOpenAPISpecFetchClientsByCaller: an unauthenticated caller's spec URL is fetched with the strict
// SSRF-safe client (core/network pins what strict refuses on the proxied path); an authenticated one
// may reach the operator's private network.
func TestOpenAPISpecFetchClientsByCaller(t *testing.T) {
	assert.Equal(t, reflect.ValueOf(network.NewStrictSSRFSafeHTTPClient).Pointer(), reflect.ValueOf(newUnauthenticatedSpecClient).Pointer())
	assert.Equal(t, reflect.ValueOf(network.NewPrivateNetworkHTTPClient).Pointer(), reflect.ValueOf(newAuthenticatedSpecClient).Pointer())

	h, _, _ := newRelaysTestHandler(t)
	var used []string
	strict, private := newUnauthenticatedSpecClient, newAuthenticatedSpecClient
	t.Cleanup(func() { newUnauthenticatedSpecClient, newAuthenticatedSpecClient = strict, private })
	// The stand-in clients fail at once, so nothing leaves the test.
	refuse := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("not dialed in tests") })}
	newUnauthenticatedSpecClient = func(time.Duration) *http.Client { used = append(used, "strict"); return refuse }
	newAuthenticatedSpecClient = func(time.Duration) *http.Client { used = append(used, "private"); return refuse }

	// A public IP literal passes the up-front private-target check without a DNS lookup.
	body := `{"spec_url":"https://1.1.1.1/openapi.json"}`
	doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, body, "", true)
	doMCPRequest(t, h.fetchOpenAPISpec, fasthttp.MethodPost, body, "", false)
	assert.Equal(t, []string{"strict", "private"}, used)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// relayLogsTestHandler wires a sqlite log store into the handler, so the Relay Logs API can be
// exercised the way the LLM logs API is.
func relayLogsTestHandler(t *testing.T, hideDeleted bool) (*RelaysHandler, logstore.LogStore) {
	t.Helper()
	logs, err := logstore.NewLogStore(context.Background(), &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "relay-logs.db")},
	}, &mockLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = logs.Close(context.Background()) })
	cfg, _, manager := relaysTestConfig(t, libtest.WithSettings(t, &lib.Config{LogsStore: logs}, libtest.Settings{Client: &configstore.ClientConfig{HideDeletedVirtualKeysInFilters: hideDeleted}}))
	h, err := NewRelaysHandler(manager, cfg)
	require.NoError(t, err)
	return h, logs
}

func relayLogsGet(query string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/api/relay-logs?" + query)
	return ctx
}

type fakeRelayRedactedKeys struct{ existing []string }

func (f fakeRelayRedactedKeys) GetAllRedactedKeys(context.Context, []string) []schemas.Key {
	return nil
}
func (f fakeRelayRedactedKeys) GetAllRedactedVirtualKeys(_ context.Context, ids []string) []tables.TableVirtualKey {
	var out []tables.TableVirtualKey
	for _, id := range ids {
		for _, known := range f.existing {
			if id == known {
				out = append(out, tables.TableVirtualKey{ID: id, Name: "key-" + id})
			}
		}
	}
	return out
}

// TestRelayLogsAPIMirrorsLLMLogsAPI pins the query surface the LLM logs API has and Relay Logs
// did not: a server-resolved period that wins over an explicit window, latency bounds, a
// session filter, cancelled calls in the stats, and a histogram bucket that follows the window.
func TestRelayLogsAPIMirrorsLLMLogsAPI(t *testing.T) {
	h, logs := relayLogsTestHandler(t, false)
	now := time.Now().UTC()
	_, err := logs.BatchCreateRelayLogsIfNotExists(context.Background(), []*logstore.RelayLog{
		{ID: "recent", RequestID: "recent", Timestamp: now.Add(-10 * time.Minute), RelayName: "docs", Status: logstore.RelayLogStatusSuccess, Latency: schemas.Ptr(40.0), SessionID: schemas.Ptr("s-1"),
			App: schemas.Ptr("Acme, Inc"), RequestBody: schemas.Ptr(`{"q":"wombat"}`), AgentCorrelationID: schemas.Ptr("a-1"), ParentRequestID: schemas.Ptr("p-1")},
		{ID: "gone", RequestID: "gone", Timestamp: now.Add(-10 * time.Minute), RelayName: "docs", Status: logstore.RelayLogStatusCancelled, Latency: schemas.Ptr(400.0)},
		{ID: "old", RequestID: "old", Timestamp: now.Add(-2 * time.Hour), RelayName: "docs", Status: logstore.RelayLogStatusSuccess, Latency: schemas.Ptr(900.0)},
	})
	require.NoError(t, err)

	t.Run("period wins over an explicit window", func(t *testing.T) {
		start, end := now.Add(-3*time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)
		ctx := relayLogsGet("period=1h&start_time=" + start + "&end_time=" + end)
		h.searchLogs(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var page logstore.RelayLogSearchResult
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.EqualValues(t, 2, page.Pagination.TotalCount, "the two-hour-old row is outside the period")
	})
	t.Run("an unsupported period is refused, not read as no window", func(t *testing.T) {
		for _, handle := range []func(*fasthttp.RequestCtx){h.searchLogs, h.logStats, h.logHistogram} {
			ctx := relayLogsGet("period=yesterday")
			handle(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		}
	})
	t.Run("latency and session filters", func(t *testing.T) {
		ctx := relayLogsGet("min_latency=100&max_latency=500")
		h.searchLogs(ctx)
		var page logstore.RelayLogSearchResult
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.Len(t, page.Logs, 1)
		require.Equal(t, "gone", page.Logs[0].ID)
		ctx = relayLogsGet("session_id=s-1")
		h.searchLogs(ctx)
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.Len(t, page.Logs, 1)
		require.Equal(t, "recent", page.Logs[0].ID)
	})
	t.Run("apps, content search and correlation ids are read as on /api/logs", func(t *testing.T) {
		for _, query := range []string{
			"apps=" + url.QueryEscape(`["Acme, Inc"]`), // a JSON array keeps a comma inside a name
			"content_search=wombat",
			"agent_correlation_id=a-1",
			"parent_request_id=p-1",
		} {
			ctx := relayLogsGet(query)
			h.searchLogs(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var page logstore.RelayLogSearchResult
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
			require.Len(t, page.Logs, 1, query)
			require.Equal(t, "recent", page.Logs[0].ID, query)
		}
	})
	t.Run("a value that does not parse is ignored, as on /api/logs", func(t *testing.T) {
		ctx := relayLogsGet("billable=maybe&min_cost=abc&max_latency=fast&start_time=yesterday&limit=many&offset=x")
		h.searchLogs(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var page logstore.RelayLogSearchResult
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.EqualValues(t, 3, page.Pagination.TotalCount, "every unparseable filter is dropped")
		for _, query := range []string{"limit=0", "limit=100000", "offset=-1"} {
			ctx = relayLogsGet(query)
			h.searchLogs(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%s: a number out of range is refused, as on /api/logs", query)
		}
	})
	t.Run("status filters by row status, named as on /api/logs", func(t *testing.T) {
		var page logstore.RelayLogSearchResult
		ctx := relayLogsGet("status=cancelled")
		h.searchLogs(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.Len(t, page.Logs, 1)
		require.Equal(t, "gone", page.Logs[0].ID)
		ctx = relayLogsGet("status=success,cancelled")
		h.searchLogs(ctx)
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.EqualValues(t, 3, page.Pagination.TotalCount)
		// The old name is gone: it filters nothing.
		ctx = relayLogsGet("statuses=cancelled")
		h.searchLogs(ctx)
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &page))
		require.EqualValues(t, 3, page.Pagination.TotalCount)
	})
	t.Run("stats count cancelled calls", func(t *testing.T) {
		ctx := relayLogsGet("period=1h")
		h.logStats(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var stats relayLogStatsResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &stats))
		require.EqualValues(t, 1, stats.CancelledCount)
		require.InDelta(t, 50, stats.SuccessRate, 1e-9)
	})
	t.Run("latency histogram carries the percentiles /api/logs/histogram/latency does", func(t *testing.T) {
		ctx := relayLogsGet("period=1h&bucket_size=3600")
		h.logLatencyHistogram(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var hist logstore.LatencyHistogramResult
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &hist))
		var requests int64
		var p99 float64
		for _, b := range hist.Buckets {
			requests += b.TotalRequests
			p99 = max(p99, b.P99Latency)
		}
		require.EqualValues(t, 2, requests, "the two finished calls in the window")
		require.Greater(t, p99, 40.0, "the slow call sets the tail")
		ctx = relayLogsGet("period=1h&bucket_size=420")
		h.logLatencyHistogram(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})
	t.Run("delete is audited and answered as /api/logs delete is", func(t *testing.T) {
		_, err := logs.BatchCreateRelayLogsIfNotExists(context.Background(), []*logstore.RelayLog{
			{ID: "doomed", RequestID: "doomed", Timestamp: now.Add(-3 * time.Hour), RelayName: "docs", Status: logstore.RelayLogStatusSuccess},
		})
		require.NoError(t, err)
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fasthttp.MethodDelete)
		ctx.Request.SetBodyString(`{"ids":["doomed","never-existed"]}`)
		h.deleteLogs(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.JSONEq(t, `{"message":"Relay logs deleted successfully"}`, string(ctx.Response.Body()))
		changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		require.Len(t, changes, 1)
		require.Equal(t, "relay_logs.deleted", changes[0].EventName)
		require.Contains(t, string(changes[0].Before), "doomed")
		_, err = logs.FindRelayLog(context.Background(), "doomed")
		require.ErrorIs(t, err, logstore.ErrNotFound)
	})
	t.Run("histogram bucket follows the window and validates an override", func(t *testing.T) {
		ctx := relayLogsGet("period=1h")
		h.logHistogram(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var hist logstore.RelayHistogramResult
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &hist))
		require.Equal(t, logstore.DefaultBucketSize(ResolvePeriod("1h", "")), hist.BucketSizeSeconds)
		require.NotEqual(t, int64(3600), hist.BucketSizeSeconds, "an hour window is not drawn as one bucket")

		ctx = relayLogsGet("period=1h&bucket_size=420")
		h.logHistogram(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "a size that does not divide an hour is refused, as on /api/logs/histogram")
		ctx = relayLogsGet("period=1h&bucket_size_seconds=300")
		h.logHistogram(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &hist))
		require.EqualValues(t, 300, hist.BucketSizeSeconds)
	})
}

// TestRelayLogRoutesFollowLogging pins that the Relay Logs API is mounted apart from the relay
// management API, so the server mounts it only with the LLM logs API: with logging off, both 404.
func TestRelayLogRoutesFollowLogging(t *testing.T) {
	h, _ := relayLogsTestHandler(t, false)
	served := func(register func(*router.Router)) int {
		r := router.New()
		register(r)
		ctx := relayLogsGet("")
		r.Handler(ctx)
		return ctx.Response.StatusCode()
	}
	assert.Equal(t, fasthttp.StatusNotFound, served(func(r *router.Router) { h.RegisterRoutes(r) }), "management routes alone do not serve relay logs")
	assert.Equal(t, fasthttp.StatusOK, served(func(r *router.Router) { h.RegisterRoutes(r); h.RegisterLogRoutes(r) }))
}

// TestRelayLogsFilterDataResolvesDeletedVirtualKeys pins hide_deleted_virtual_keys_in_filters on
// the Relay Logs filter data, as the LLM logs filter data honours it.
func TestRelayLogsFilterDataResolvesDeletedVirtualKeys(t *testing.T) {
	for _, hideDeleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hide_deleted=%v", hideDeleted), func(t *testing.T) {
			h, logs := relayLogsTestHandler(t, hideDeleted)
			h.SetRedactedKeysResolver(fakeRelayRedactedKeys{existing: []string{"vk-live"}})
			now := time.Now().UTC()
			_, err := logs.BatchCreateRelayLogsIfNotExists(context.Background(), []*logstore.RelayLog{
				{ID: "a", RequestID: "a", Timestamp: now, RelayName: "docs", Status: logstore.RelayLogStatusSuccess, VirtualKeyID: schemas.Ptr("vk-live"), VirtualKeyName: schemas.Ptr("live")},
				{ID: "b", RequestID: "b", Timestamp: now, RelayName: "docs", Status: logstore.RelayLogStatusSuccess, VirtualKeyID: schemas.Ptr("vk-gone"), VirtualKeyName: schemas.Ptr("gone")},
			})
			require.NoError(t, err)
			ctx := relayLogsGet("dimensions=virtual_keys")
			h.logFilterData(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var data logstore.RelayFilterData
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &data))
			names := map[string]string{}
			for _, option := range data.VirtualKeys {
				names[option.ID] = option.Name
			}
			require.Equal(t, "live", names["vk-live"])
			if hideDeleted {
				require.NotContains(t, names, "vk-gone", "a deleted key is hidden")
			} else {
				require.Equal(t, "gone (deleted)", names["vk-gone"], "a deleted key is labelled")
			}
		})
	}
}
