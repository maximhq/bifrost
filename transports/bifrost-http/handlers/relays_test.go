package handlers

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/fasthttp/router"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"

	"fmt"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func newRelaysTestHandler(t *testing.T) (*RelaysHandler, configstore.ConfigStore, *relay.Manager) {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "pte.db")},
	}, &mockLogger{})
	require.NoError(t, err)
	manager := relay.NewManager(store, nil)
	return NewRelaysHandler(manager, nil, nil, nil), store, manager
}

func pteRequest(method, body string, name string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetBodyString(body)
	if name != "" {
		ctx.SetUserValue("name", name)
	}
	return ctx
}

func TestRelaysHandlerCRUD(t *testing.T) {
	h, store, manager := newRelaysTestHandler(t)

	create := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","auth":{"type":"bearer"},"credential":{"value":"tvly-secret-123456789"},"usage":{"cost_per_request":0.001},"routes":[{"method":"POST","path":"/search","usage":{"units_path":"usage.credits","cost_per_unit":0.008}}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	assert.NotContains(t, string(create.Response.Body()), "tvly-secret-123456789", "the credential is redacted in responses")
	assert.Equal(t, []string{"tavily"}, manager.Names(), "a created endpoint is live")

	dup := pteRequest(fasthttp.MethodPost, `{"name":"tavily","base_url":"https://search.example.com","credential":{"value":"x"}}`, "")
	h.create(dup)
	assert.Equal(t, fasthttp.StatusConflict, dup.Response.StatusCode())

	invalid := pteRequest(fasthttp.MethodPost, `{"name":"nocred","base_url":"https://search.example.com"}`, "")
	h.create(invalid)
	assert.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), "a bearer endpoint without a credential is refused")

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

	get := pteRequest(fasthttp.MethodGet, "", "tavily")
	h.get(get)
	require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode())
	var view map[string]any
	require.NoError(t, json.Unmarshal(get.Response.Body(), &view))
	assert.Equal(t, "/relay/tavily", view["url"])

	// The UI sends back what it read: the redacted credential keeps the stored secret.
	view["description"] = "edited"
	edited, _ := json.Marshal(view)
	update := pteRequest(fasthttp.MethodPut, string(edited), "tavily")
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	stored, err := store.GetRelay(context.Background(), "tavily")
	require.NoError(t, err)
	assert.Equal(t, "edited", stored.Description)
	assert.Equal(t, "tvly-secret-123456789", stored.Credential.Value.GetValue())
	require.Len(t, stored.Routes, 1)
	assert.InDelta(t, 0.008, *stored.Routes[0].Usage.CostPerUnit, 1e-12)

	rename := pteRequest(fasthttp.MethodPut, `{"name":"other","base_url":"https://search.example.com","credential":{"value":"x"}}`, "tavily")
	h.update(rename)
	assert.Equal(t, fasthttp.StatusBadRequest, rename.Response.StatusCode(), "names are immutable")

	preview := pteRequest(fasthttp.MethodPost, `{"name":"tavily","sample":{"method":"POST","path":"/search","response_content_type":"application/json","response_body":"{\"usage\":{\"credits\":4}}"}}`, "")
	h.preview(preview)
	require.Equal(t, fasthttp.StatusOK, preview.Response.StatusCode(), string(preview.Response.Body()))
	var out relay.UsagePreview
	require.NoError(t, json.Unmarshal(preview.Response.Body(), &out))
	assert.InDelta(t, 0.001+4*0.008, out.Cost, 1e-12, "the preview prices a saved endpoint's route override")

	del := pteRequest(fasthttp.MethodDelete, "", "tavily")
	h.delete(del)
	assert.Equal(t, fasthttp.StatusNoContent, del.Response.StatusCode())
	assert.Equal(t, []string{"exa"}, manager.Names(), "a deleted relay stops serving; the other keeps serving")
	missing := pteRequest(fasthttp.MethodGet, "", "tavily")
	h.get(missing)
	assert.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode())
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

	update := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"id":"`+extractID+`","method":"POST","path":"/extract"},{"id":"`+searchID+`","method":"POST","path":"/search"}]}`, "ids")
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	stored, err := store.GetRelay(context.Background(), "ids")
	require.NoError(t, err)
	require.Len(t, stored.Routes, 2)
	assert.Equal(t, []string{searchID, extractID}, []string{stored.Routes[0].ID, stored.Routes[1].ID}, "routes sent back keep their IDs and stored order")

	// A client that predates route IDs sends routes without them; they keep their IDs by method and path.
	noIDs := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"}]}`, "ids")
	h.update(noIDs)
	require.Equal(t, fasthttp.StatusOK, noIDs.Response.StatusCode(), string(noIDs.Response.Body()))
	stored, err = store.GetRelay(context.Background(), "ids")
	require.NoError(t, err)
	require.Len(t, stored.Routes, 1)
	assert.Equal(t, searchID, stored.Routes[0].ID, "a route sent without an ID is matched by method and path")

	unknown := pteRequest(fasthttp.MethodPut, `{"base_url":"https://api.example.com","auth":{"type":"none"},"routes":[{"id":"`+extractID+`","method":"POST","path":"/extract"}]}`, "ids")
	h.update(unknown)
	assert.Equal(t, fasthttp.StatusBadRequest, unknown.Response.StatusCode(), "an ID the relay no longer has is refused")
}

// relayChangeRecorder stands in for the virtual-key reloader and records what it was asked to
// reload; a failed reload is logged, never surfaced, as for agent grants.
type relayChangeRecorder struct {
	reloads     []string
	failReloads bool
}

func (r *relayChangeRecorder) ReloadVirtualKey(_ context.Context, id string) (*tables.TableVirtualKey, error) {
	r.reloads = append(r.reloads, id)
	if r.failReloads {
		return nil, errors.New("governance store unavailable")
	}
	return nil, nil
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

// A delete reloads every key whose grant it took away, and a failed reload does not fail the
// delete or block the name, exactly as the Agent Gateway handler treats agent grants.

func TestRelaysHandlerReloadsGrantedKeysOnDelete(t *testing.T) {
	_, store, _ := newRelaysTestHandler(t)
	recorder := &relayChangeRecorder{failReloads: true}
	h := NewRelaysHandler(relay.NewManager(store, nil), nil, nil, recorder)
	h.create(pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, ""))
	require.NoError(t, store.CreateVirtualKey(context.Background(), &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("sk-bf-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayName: "tavily"}}}))
	del := pteRequest("DELETE", "", "tavily")
	h.delete(del)
	assert.Equal(t, fasthttp.StatusNoContent, del.Response.StatusCode(), "a failed key reload does not fail the delete")
	assert.Equal(t, []string{"vk-granted"}, recorder.reloads, "the granted key is reloaded")

	ctx := pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-2"}}`, "")
	h.create(ctx)
	assert.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "the name is free to reuse at once")
}

// TestRelaysHandlerPrunesGrantsWhenRoutesRemoved checks an edit that removes a route prunes it from
// stored grants and reloads the keys granted the relay, as a delete does, and an edit that sends
// every route back by ID leaves grants and keys as they were.
func TestRelaysHandlerPrunesGrantsWhenRoutesRemoved(t *testing.T) {
	_, store, _ := newRelaysTestHandler(t)
	recorder := &relayChangeRecorder{}
	h := NewRelaysHandler(relay.NewManager(store, nil), nil, nil, recorder)
	create := pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"none"},"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/extract"}]}`, "")
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	stored, err := store.GetRelay(context.Background(), "tavily")
	require.NoError(t, err)
	search, extract := stored.Routes[0].ID, stored.Routes[1].ID
	require.NoError(t, store.CreateVirtualKey(context.Background(), &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("sk-bf-granted"), IsActive: schemas.Ptr(true)}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(context.Background(), "vk-granted", []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{extract}}}))

	keep := pteRequest("PUT", `{"base_url":"https://api.tavily.com","description":"kept","auth":{"type":"none"},"routes":[{"id":"`+search+`","method":"POST","path":"/search"},{"id":"`+extract+`","method":"POST","path":"/extract"}]}`, "tavily")
	h.update(keep)
	require.Equal(t, fasthttp.StatusOK, keep.Response.StatusCode(), string(keep.Response.Body()))
	ids, err := store.GetRelayGrantedVirtualKeyIDs(context.Background(), "tavily")
	require.NoError(t, err)
	assert.Equal(t, []string{"vk-granted"}, ids, "an edit that keeps every route keeps the grant")
	assert.Empty(t, recorder.reloads, "an edit that removes no route reloads no key")

	drop := pteRequest("PUT", `{"base_url":"https://api.tavily.com","auth":{"type":"none"},"routes":[{"id":"`+search+`","method":"POST","path":"/search"}]}`, "tavily")
	h.update(drop)
	require.Equal(t, fasthttp.StatusOK, drop.Response.StatusCode(), string(drop.Response.Body()))
	ids, err = store.GetRelayGrantedVirtualKeyIDs(context.Background(), "tavily")
	require.NoError(t, err)
	assert.Empty(t, ids, "its only granted route is gone, so the stored grant is too")
	assert.Equal(t, []string{"vk-granted"}, recorder.reloads, "the key granted the relay is reloaded, as on a delete")
}

// relayMutationRecorder stands in for a clustered server's RelayManager: it mutates locally and
// records what it would broadcast, so the handler's delegation can be checked.
type relayMutationRecorder struct {
	localRelayManager
	changes []string
}

func (r *relayMutationRecorder) CreateRelay(ctx context.Context, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	stored, err := r.localRelayManager.CreateRelay(ctx, cfg)
	if err == nil {
		r.changes = append(r.changes, "create:"+stored.Name)
	}
	return stored, err
}

func (r *relayMutationRecorder) UpdateRelay(ctx context.Context, name string, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	updated, err := r.localRelayManager.UpdateRelay(ctx, name, cfg)
	if err == nil {
		r.changes = append(r.changes, "update:"+name)
	}
	return updated, err
}

func (r *relayMutationRecorder) DeleteRelay(ctx context.Context, name string) ([]string, error) {
	ids, err := r.localRelayManager.DeleteRelay(ctx, name)
	if err == nil {
		r.changes = append(r.changes, "delete:"+name+":"+strings.Join(ids, ","))
	}
	return ids, err
}

// Every relay mutation goes through the RelayManager, so a clustered deployment can wrap it with a
// broadcast; a peer told of one brings its live relay in line with the store: upserted while the
// row exists, removed once it is gone.
func TestRelaysHandlerDelegatesMutationsAndReloads(t *testing.T) {
	_, store, _ := newRelaysTestHandler(t)
	manager := relay.NewManager(store, nil)
	recorder := &relayMutationRecorder{localRelayManager: localRelayManager{manager: manager}}
	h := NewRelaysHandler(manager, recorder, nil, nil)

	h.create(pteRequest("POST", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"}}`, ""))
	h.update(pteRequest("PUT", `{"name":"tavily","base_url":"https://api.tavily.com","auth":{"type":"bearer"},"credential":{"value":"tvly-1"},"description":"edited"}`, "tavily"))
	require.NoError(t, store.CreateVirtualKey(context.Background(), &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("sk-bf-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayName: "tavily"}}}))
	h.delete(pteRequest("DELETE", "", "tavily"))
	assert.Equal(t, []string{"create:tavily", "update:tavily", "delete:tavily:vk-granted"}, recorder.changes)
	assert.Empty(t, manager.Names(), "the local runtime followed the delete")

	// A peer replays the change from the store.
	peer := relay.NewManager(store, nil)
	peerHandler := NewRelaysHandler(peer, nil, nil, nil)
	require.NoError(t, store.CreateRelay(context.Background(), &schemas.RelayConfig{Name: "docs", BaseURL: "https://docs.example.com", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer}, Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("k")}}, ""))
	require.NoError(t, peerHandler.ReloadRelay(context.Background(), "docs"))
	assert.Contains(t, peer.Names(), "docs", "a created relay is served on the peer")
	require.NoError(t, store.DeleteRelay(context.Background(), "docs"))
	assert.ErrorIs(t, peerHandler.ReloadRelay(context.Background(), "docs"), configstore.ErrNotFound, "a reload of a deleted relay reports the missing row")
	peerHandler.RemoveRelay("docs")
	assert.NotContains(t, peer.Names(), "docs", "a deleted relay stops being served on the peer")
}

// TestRelaysHandlerRequiresGenuineAuthForDialChanges: a caller let through the fail-open bypass
// (dashboard auth disabled or unconfigured) cannot choose where a relay sends its credential or
// which gateway secret it sends, the relay counterpart of the provider, provider-key, plugin and
// webhook gates. Repointing base_url while sending back the redacted credential would hand the
// stored secret to the new host; an env. reference would send the gateway's own environment.
// Edits that keep every such setting still pass, and an authenticated admin is never refused.
func TestRelaysHandlerRequiresGenuineAuthForDialChanges(t *testing.T) {
	t.Setenv("RELAY_GATE_TEST_SECRET", "gateway-env-secret")
	h, store, manager := newRelaysTestHandler(t)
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
		get := pteRequest(fasthttp.MethodGet, "", "tavily")
		h.get(get)
		require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode(), string(get.Response.Body()))
		var view map[string]any
		require.NoError(t, json.Unmarshal(get.Response.Body(), &view))
		return view
	}
	bypassed := func(method string, body any, name string) *fasthttp.RequestCtx {
		raw, ok := body.(string)
		if !ok {
			data, err := json.Marshal(body)
			require.NoError(t, err)
			raw = string(data)
		}
		ctx := pteRequest(method, raw, name)
		ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		return ctx
	}
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		stored, err := store.GetRelay(context.Background(), "tavily")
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
		assert.Equal(t, []string{"tavily"}, manager.Names(), "the refused relay is not served")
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
			ctx := bypassed(fasthttp.MethodPut, view, "tavily")
			h.update(ctx)
			assert.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), path)
			assertUnchanged(t)
		})
	}

	t.Run("update that keeps every dial setting passes", func(t *testing.T) {
		view := readView(t)
		view["description"] = "edited while auth is off"
		ctx := bypassed(fasthttp.MethodPut, view, "tavily")
		h.update(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		stored, err := store.GetRelay(context.Background(), "tavily")
		require.NoError(t, err)
		assert.Equal(t, "edited while auth is off", stored.Description)
		assertUnchanged(t)
	})

	t.Run("authenticated admin may repoint the relay", func(t *testing.T) {
		view := readView(t)
		view["base_url"] = "https://search-eu.example.com"
		data, err := json.Marshal(view)
		require.NoError(t, err)
		ctx := pteRequest(fasthttp.MethodPut, string(data), "tavily")
		h.update(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		stored, err := store.GetRelay(context.Background(), "tavily")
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
	cfg := &lib.Config{LogsStore: logs, ClientConfig: &configstore.ClientConfig{HideDeletedVirtualKeysInFilters: hideDeleted}}
	h := NewRelaysHandler(relay.NewManager(nil, nil), nil, cfg, nil)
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
func (f fakeRelayRedactedKeys) GetAllRedactedRoutingRules(context.Context, []string) []tables.TableRoutingRule {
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
			h.SetRedactedKeysManager(fakeRelayRedactedKeys{existing: []string{"vk-live"}})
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

// Registering a relay's OAuth client sends its secret to the token endpoint the block names or
// discovers, so with auth bypassed an oauth_config is refused like a new base URL; a per_user_oauth
// relay with no oauth_config is refused before anything is registered.
func TestRelaysHandlerGuardsPerUserOAuthClients(t *testing.T) {
	assert.Equal(t, []string{"auth.oauth_config"}, relayDialChanges(&schemas.RelayConfig{BaseURL: "https://crm.example.com"},
		&schemas.RelayConfig{BaseURL: "https://crm.example.com", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfig: &schemas.OAuth2Config{}}}))

	h, _, _ := newRelaysTestHandler(t)
	missing := pteRequest(fasthttp.MethodPost, `{"name":"crm","base_url":"https://crm.example.com","auth":{"type":"per_user_oauth"}}`, "")
	h.create(missing)
	assert.Equal(t, fasthttp.StatusBadRequest, missing.Response.StatusCode())
	assert.Contains(t, string(missing.Response.Body()), "auth.oauth_config is required for auth.type per_user_oauth")

	// A client-sent oauth_config_id is server state and is ignored, so it cannot stand in for one.
	forged := pteRequest(fasthttp.MethodPost, `{"name":"crm","base_url":"https://crm.example.com","auth":{"type":"per_user_oauth","oauth_config_id":"someone-elses"}}`, "")
	h.create(forged)
	assert.Equal(t, fasthttp.StatusBadRequest, forged.Response.StatusCode(), string(forged.Response.Body()))
}

// An edit that leaves per-user credentials unusable marks them: every token of an OAuth client the
// relay no longer signs in with needs sign-in again, every set of header values lacking a newly
// declared header needs resubmitting, and the cached copies of the relay's credentials are dropped.
// Rows of an MCP client with the relay's name are left alone.
func TestRelaysHandlerRetiresPerUserCredentialsOnEdit(t *testing.T) {
	h, store, _ := newRelaysTestHandler(t)
	cache := &evictionLog{}
	h.config = &lib.Config{ConfigStore: store}
	h.SetCredentialCacheManager(cache)
	ctx := context.Background()
	active := true
	require.NoError(t, store.DB().Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-retire"), IsActive: &active}).Error)
	vk := "vk-1"
	for _, row := range []tables.TableMCPPerUserHeaderCredential{
		{TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "vk", VirtualKeyID: &vk, Status: "active", HeadersJSON: `{"x-user-key":"k"}`},
		{TargetKind: schemas.CredentialTargetMCPClient, TargetID: "crm", AuthMode: "vk", VirtualKeyID: &vk, Status: "active", HeadersJSON: `{"x-user-key":"k"}`},
	} {
		require.NoError(t, store.UpsertMCPPerUserHeaderCredential(ctx, &row))
	}

	created := pteRequest(fasthttp.MethodPost, `{"name":"crm","base_url":"https://crm.example.com","auth":{"type":"per_user_headers","per_user_header_keys":["X-User-Key"]}}`, "")
	h.create(created)
	require.Equal(t, fasthttp.StatusCreated, created.Response.StatusCode(), string(created.Response.Body()))
	sameKeys := pteRequest(fasthttp.MethodPut, `{"base_url":"https://crm.example.com","description":"edited","auth":{"type":"per_user_headers","per_user_header_keys":["x-user-key"]}}`, "crm")
	h.update(sameKeys)
	require.Equal(t, fasthttp.StatusOK, sameKeys.Response.StatusCode(), string(sameKeys.Response.Body()))
	relayCred, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.RelayCredentialTarget("crm"))
	require.NoError(t, err)
	assert.Equal(t, "active", relayCred.Status, "an edit that keeps the declared headers keeps the values usable")

	added := pteRequest(fasthttp.MethodPut, `{"base_url":"https://crm.example.com","auth":{"type":"per_user_headers","per_user_header_keys":["X-User-Key","X-Region"]}}`, "crm")
	h.update(added)
	require.Equal(t, fasthttp.StatusOK, added.Response.StatusCode(), string(added.Response.Body()))
	relayCred, err = store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.RelayCredentialTarget("crm"))
	require.NoError(t, err)
	assert.Equal(t, "needs_update", relayCred.Status)
	mcpCred, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.MCPClientCredentialTarget("crm"))
	require.NoError(t, err)
	assert.Equal(t, "active", mcpCred.Status, "an MCP client with the relay's name keeps its values")
	assert.Contains(t, cache.logged(), "header credentials of relay/crm")

	require.NoError(t, store.DB().Create(&tables.TableOauthConfig{ID: "oc-old", Status: "pending", RedirectURI: "http://localhost/api/oauth/callback"}).Error)
	require.NoError(t, store.DB().Create(&tables.TableMCPOauthToken{ID: "tok-1", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "vk", VirtualKeyID: &vk,
		OauthConfigID: "oc-old", Status: "active", AccessToken: "at", TokenType: "Bearer"}).Error)
	previous := &schemas.RelayConfig{Name: "crm", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-old"}}
	require.NoError(t, h.retirePerUserCredentials(ctx, previous, previous))
	token, err := store.GetOauthTokenByID(ctx, "tok-1")
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "an edit that keeps the OAuth client keeps the tokens")
	replaced := &schemas.RelayConfig{Name: "crm", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-new"}}
	require.NoError(t, h.retirePerUserCredentials(ctx, previous, replaced))
	token, err = store.GetOauthTokenByID(ctx, "tok-1")
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", token.Status)
	assert.Contains(t, cache.logged(), "tokens of relay/crm")
}

// relayCredentialAccess is a RelayCredentialManager granting each user the relays listed for them,
// and letting callers act on others' relay credentials when others is set.
type relayCredentialAccess struct {
	allowed map[string][]string
	others  bool
}

// IsRelayAllowedForUser answers from allowed.
func (a relayCredentialAccess) IsRelayAllowedForUser(_ context.Context, relayName, userID string) bool {
	for _, name := range a.allowed[userID] {
		if name == relayName {
			return true
		}
	}
	return false
}

// IsRelayCredentialActionAllowedOnOthers answers others for every action.
func (a relayCredentialAccess) IsRelayCredentialActionAllowedOnOthers(*fasthttp.RequestCtx, RelayCredentialAction) bool {
	return a.others
}

// callRelaySessions calls one relay sessions route as callerUserID ("" for none) and returns its
// status, body and the audit changes it recorded.
func callRelaySessions(t *testing.T, route func(*fasthttp.RequestCtx), method, uri, body, id, callerUserID string) (int, string, []configstore.AuditChange) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.Header.SetHost("localhost:8080")
	req.Header.SetContentType("application/json")
	req.SetRequestURI(uri)
	req.SetBodyString(body)
	ctx := initCtx(&req)
	if id != "" {
		ctx.SetUserValue("id", id)
	}
	if callerUserID != "" {
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, callerUserID)
	}
	route(ctx)
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	return ctx.Response.StatusCode(), string(ctx.Response.Body()), changes
}

// TestRelaySessionsConnect_ConnectsTheUsersOwnRelayCredential: a signed-in user connects their own
// credential to a per-user relay they may call: a sign-in to a per_user_oauth relay, a submission
// flow for a per_user_headers relay, both bound to their user ID and the relay. A relay out of
// reach answers as if it did not exist, one with a credential of its own takes none from them, and
// a request without relay_name or without a signed-in user is refused.
func TestRelaySessionsConnect_ConnectsTheUsersOwnRelayCredential(t *testing.T) {
	cfg, store := newConnectConfig(t)
	ctx := context.Background()
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "crm", BaseURL: "https://crm.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oauth-notes"}}, ""))
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "tickets", BaseURL: "https://tickets.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"X-User-Key"}}}, ""))
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "shared", BaseURL: "https://shared.example.com",
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk")}}, ""))
	h := NewRelaySessionsHandler(cfg, &evictionLog{}, relayCredentialAccess{allowed: map[string][]string{"alice": {"crm", "tickets", "shared"}}}, nil)
	connect := func(body, caller string) (int, map[string]any, []configstore.AuditChange) {
		status, raw, changes := callRelaySessions(t, h.connect, fasthttp.MethodPost, "/api/relay-sessions/connect", body, "", caller)
		var answer map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &answer), raw)
		return status, answer, changes
	}

	status, answer, changes := connect(`{"relay_name":"crm","origin":"home"}`, "alice")
	require.Equal(t, fasthttp.StatusOK, status, answer)
	assert.Equal(t, "oauth", answer["kind"])
	assert.True(t, strings.HasPrefix(answer["authorize_url"].(string), "https://idp.example/authorize?"), answer["authorize_url"])
	flow, err := store.GetOauthUserSessionByID(ctx, answer["flow_id"].(string))
	require.NoError(t, err)
	require.NotNil(t, flow)
	assert.Equal(t, schemas.RelayCredentialTarget("crm"), flow.Target())
	require.NotNil(t, flow.UserID)
	assert.Equal(t, "alice", *flow.UserID)
	assert.Equal(t, "home", flow.Origin)
	require.Len(t, changes, 1)
	assert.Equal(t, "relay_session.connect_started", changes[0].EventName)
	assert.Equal(t, "crm", changes[0].TargetName)

	status, answer, _ = connect(`{"relay_name":"tickets"}`, "alice")
	require.Equal(t, fasthttp.StatusOK, status, answer)
	assert.Equal(t, "headers", answer["kind"])
	assert.Equal(t, []any{"x-user-key"}, answer["required_header_keys"])
	assert.Equal(t, []any{}, answer["missing_header_keys"])
	headerFlow, err := store.GetMCPPerUserHeaderFlowByID(ctx, answer["flow_id"].(string))
	require.NoError(t, err)
	require.NotNil(t, headerFlow)
	assert.Equal(t, schemas.RelayCredentialTarget("tickets"), headerFlow.Target())

	for _, tc := range []struct {
		body, caller string
		status       int
		message      string
	}{
		{`{"relay_name":"crm"}`, "bob", fasthttp.StatusNotFound, "Relay not found"},
		{`{"relay_name":"gone"}`, "alice", fasthttp.StatusNotFound, "Relay not found"},
		{`{"relay_name":"crm"}`, "", fasthttp.StatusForbidden, "Connecting to a relay needs a signed-in user."},
		{`{"relay_name":"shared"}`, "alice", fasthttp.StatusConflict, "This relay does not take your own credentials."},
		{`{"mcp_client_id":"client-notes"}`, "alice", fasthttp.StatusBadRequest, "relay_name is required"},
		{`{"relay_name":"crm","origin":"elsewhere"}`, "alice", fasthttp.StatusBadRequest, "Unknown origin"},
	} {
		status, raw, changes := callRelaySessions(t, h.connect, fasthttp.MethodPost, "/api/relay-sessions/connect", tc.body, "", tc.caller)
		assert.Equal(t, tc.status, status, tc.body)
		assert.Contains(t, raw, tc.message, tc.body)
		assert.Empty(t, changes, tc.body)
	}
}

// TestRelaySessionsList_ListsRelayRowsAndOnlyTheCallersOwnWithoutAccessToOthers: the relay list
// carries relay credentials and pending sign-ins, never an MCP client's, each naming its relay. A
// caller who may act on others' relay credentials sees every one; any other caller sees only
// their own user-mode rows, and a request without a signed-in user sees none.
func TestRelaySessionsList_ListsRelayRowsAndOnlyTheCallersOwnWithoutAccessToOthers(t *testing.T) {
	cfg, store := newSignInConfig(t)
	ctx := context.Background()
	createSignInClient(t, store, headersNotesClient(), false)
	active := true
	require.NoError(t, store.DB().Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-relay-one"), IsActive: &active}).Error)
	for _, row := range []*tables.TableMCPPerUserHeaderCredential{
		{ID: "mcp-alice", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "client-notes", AuthMode: "user", UserID: schemas.Ptr("alice")},
		{ID: "relay-alice", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "user", UserID: schemas.Ptr("alice")},
		{ID: "relay-bob", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "user", UserID: schemas.Ptr("bob")},
		{ID: "relay-vk", TargetKind: schemas.CredentialTargetRelay, TargetID: "tickets", AuthMode: "vk", VirtualKeyID: schemas.Ptr("vk-1")},
	} {
		row.Status, row.HeadersJSON = "active", `{"x-user-key":"v"}`
		require.NoError(t, store.UpsertMCPPerUserHeaderCredential(ctx, row))
	}
	require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "relay-flow-alice", TargetKind: schemas.CredentialTargetRelay, TargetID: "calendar", OauthConfigID: "oauth-notes", State: "s-1",
		UserID: schemas.Ptr("alice"), FlowMode: "user", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}))
	list := func(h *RelaySessionsHandler, query, caller string) (ids []string, relays []string) {
		status, raw, _ := callRelaySessions(t, h.list, fasthttp.MethodGet, "/api/relay-sessions?"+query, "", "", caller)
		require.Equal(t, fasthttp.StatusOK, status, raw)
		var page relaySessionsListResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		assert.NotContains(t, raw, "mcp_client")
		for _, row := range page.Sessions {
			ids = append(ids, row.ID)
			relays = append(relays, row.Relay.Name)
		}
		return ids, relays
	}

	admin := NewRelaySessionsHandler(cfg, &evictionLog{}, relayCredentialAccess{others: true}, nil)
	ids, _ := list(admin, "", "")
	assert.ElementsMatch(t, []string{"relay-alice", "relay-bob", "relay-vk", "relay-flow-alice"}, ids)
	ids, relays := list(admin, "relay_name=crm", "")
	assert.ElementsMatch(t, []string{"relay-alice", "relay-bob"}, ids)
	assert.Equal(t, []string{"crm", "crm"}, relays)
	ids, _ = list(admin, "q=tick", "")
	assert.Equal(t, []string{"relay-vk"}, ids, "a search matches the relay name")

	own := NewRelaySessionsHandler(cfg, &evictionLog{}, relayCredentialAccess{}, nil)
	ids, _ = list(own, "", "alice")
	assert.ElementsMatch(t, []string{"relay-alice", "relay-flow-alice"}, ids)
	ids, _ = list(own, "auth_mode=vk", "alice")
	assert.Empty(t, ids)
	ids, _ = list(own, "user_id=bob", "alice")
	assert.Empty(t, ids)
	ids, _ = list(own, "", "")
	assert.Empty(t, ids)
}

// TestRelaySessionsRevoke_RemovesTheCallersOwnRelayRows: a caller revokes their own relay
// credential, and another identity's only when they may act on others' relay credentials. An MCP
// client's row answers 404 as an unknown ID does and stays in place.
func TestRelaySessionsRevoke_RemovesTheCallersOwnRelayRows(t *testing.T) {
	cfg, store := newSignInConfig(t)
	ctx := context.Background()
	createSignInClient(t, store, headersNotesClient(), false)
	active := true
	require.NoError(t, store.DB().Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-relay-one"), IsActive: &active}).Error)
	for _, row := range []*tables.TableMCPPerUserHeaderCredential{
		{ID: "mcp-alice", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "client-notes", AuthMode: "user", UserID: schemas.Ptr("alice")},
		{ID: "relay-alice", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "user", UserID: schemas.Ptr("alice")},
		{ID: "relay-bob", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "user", UserID: schemas.Ptr("bob")},
	} {
		row.Status, row.HeadersJSON = "active", `{"x-user-key":"v"}`
		require.NoError(t, store.UpsertMCPPerUserHeaderCredential(ctx, row))
	}
	require.NoError(t, store.CreateOauthToken(ctx, &tables.TableMCPOauthToken{ID: "relay-token-bob", TargetKind: schemas.CredentialTargetRelay, TargetID: "calendar",
		AuthMode: "user", UserID: schemas.Ptr("bob"), Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "oauth-notes"}))
	evictions := &evictionLog{}
	own := NewRelaySessionsHandler(cfg, evictions, relayCredentialAccess{}, nil)

	status, raw, changes := callRelaySessions(t, own.revoke, fasthttp.MethodDelete, "/api/relay-sessions/relay-alice", "", "relay-alice", "alice")
	require.Equal(t, fasthttp.StatusNoContent, status, raw)
	require.Len(t, changes, 1)
	assert.Equal(t, "relay_session.revoked", changes[0].EventName)
	assert.Equal(t, "crm", changes[0].TargetName)
	gone, err := store.GetMCPPerUserHeaderCredentialByID(ctx, "relay-alice")
	require.NoError(t, err)
	assert.Nil(t, gone)

	status, raw, _ = callRelaySessions(t, own.revoke, fasthttp.MethodDelete, "", "", "relay-bob", "alice")
	assert.Equal(t, fasthttp.StatusForbidden, status, raw)
	assert.Contains(t, raw, "You can only revoke your own relay sessions.")
	for _, rowID := range []string{"mcp-alice", "no-such-row"} {
		status, raw, _ = callRelaySessions(t, own.revoke, fasthttp.MethodDelete, "", "", rowID, "alice")
		assert.Equal(t, fasthttp.StatusNotFound, status, rowID)
		assert.Contains(t, raw, "Relay session not found", rowID)
	}
	kept, err := store.GetMCPPerUserHeaderCredentialByID(ctx, "mcp-alice")
	require.NoError(t, err)
	assert.NotNil(t, kept, "the MCP client's credential is left in place")

	admin := NewRelaySessionsHandler(cfg, evictions, relayCredentialAccess{others: true}, nil)
	for _, rowID := range []string{"relay-bob", "relay-token-bob"} {
		status, raw, _ = callRelaySessions(t, admin.revoke, fasthttp.MethodDelete, "", "", rowID, "alice")
		assert.Equal(t, fasthttp.StatusNoContent, status, raw)
	}
	tok, err := store.GetOauthUserTokenByID(ctx, "relay-token-bob")
	require.NoError(t, err)
	assert.Nil(t, tok)
}

// TestRelaySessionsOAuthFlowDetail_NamesTheRelay: the relay sign-in page reads a pending relay
// sign-in naming the relay; an MCP client's sign-in with the same target ID is not found there,
// and a user-mode sign-in is only its own user's.
func TestRelaySessionsOAuthFlowDetail_NamesTheRelay(t *testing.T) {
	cfg, store := newSignInConfig(t)
	ctx := context.Background()
	for _, kind := range []schemas.CredentialTargetKind{schemas.CredentialTargetRelay, schemas.CredentialTargetMCPClient} {
		require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
			ID: "flow-" + string(kind), TargetKind: kind, TargetID: "crm", OauthConfigID: "oauth-config-1", State: "state-" + string(kind),
			UserID: schemas.Ptr("alice"), FlowMode: "user", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
		}))
	}
	h := NewRelaySessionsHandler(cfg, &evictionLog{}, relayCredentialAccess{}, nil)

	status, raw, _ := callRelaySessions(t, h.oauthFlowDetail, fasthttp.MethodGet, "", "", "flow-relay", "alice")
	require.Equal(t, fasthttp.StatusOK, status, raw)
	var detail relayOAuthFlowDetailResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &detail))
	assert.Equal(t, "crm", detail.Relay.Name)
	assert.False(t, detail.HasActiveToken)
	assert.NotContains(t, raw, "mcp_client")

	status, raw, _ = callRelaySessions(t, h.oauthFlowDetail, fasthttp.MethodGet, "", "", "flow-relay", "bob")
	assert.Equal(t, fasthttp.StatusForbidden, status, raw)
	for _, route := range []func(*fasthttp.RequestCtx){h.oauthFlowDetail, h.oauthFlowStart} {
		status, raw, _ = callRelaySessions(t, route, fasthttp.MethodGet, "", "", "flow-mcp_client", "alice")
		assert.Equal(t, fasthttp.StatusNotFound, status, raw)
		assert.Contains(t, raw, "OAuth flow not found")
	}
}

// TestRelaySessionsHeaderFlow_StoresTheCallersValuesForTheRelay: the relay submission page serves a
// flow for a per_user_headers relay, naming the relay and the headers it declares, and stores the
// submitted values for the relay under the flow's identity, with nothing dialed. The audit row
// names the relay and the header names, never a value. An MCP client's flow, and a flow whose relay
// is gone, are not found there.
func TestRelaySessionsHeaderFlow_StoresTheCallersValuesForTheRelay(t *testing.T) {
	cfg, store := newSignInConfig(t)
	ctx := context.Background()
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "crm", BaseURL: "https://crm.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"X-User-Key"}}}, ""))
	active := true
	require.NoError(t, store.DB().Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-relay-one"), IsActive: &active}).Error)
	createHeadersFlow(t, store, &tables.TableMCPPerUserHeaderFlow{ID: "flow-relay-1", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", VirtualKeyID: schemas.Ptr("vk-1"), FlowMode: string(schemas.MCPAuthModeVK)})
	createHeadersFlow(t, store, &tables.TableMCPPerUserHeaderFlow{ID: "flow-relay-gone", TargetKind: schemas.CredentialTargetRelay, TargetID: "gone", VirtualKeyID: schemas.Ptr("vk-1"), FlowMode: string(schemas.MCPAuthModeVK)})
	createHeadersFlow(t, store, &tables.TableMCPPerUserHeaderFlow{ID: "flow-mcp", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "crm", VirtualKeyID: schemas.Ptr("vk-1"), FlowMode: string(schemas.MCPAuthModeVK)})
	h := NewRelaySessionsHandler(cfg, &evictionLog{}, relayCredentialAccess{}, nil)

	status, raw, _ := callRelaySessions(t, h.headerFlowDetail, fasthttp.MethodGet, "", "", "flow-relay-1", "")
	require.Equal(t, fasthttp.StatusOK, status, raw)
	assert.Contains(t, raw, `"required_header_keys":["x-user-key"]`)
	assert.Contains(t, raw, `"relay":{"name":"crm"}`)
	assert.NotContains(t, raw, "mcp_client")

	status, raw, _ = callRelaySessions(t, h.headerFlowSubmit, fasthttp.MethodPut, "", `{"headers":{"X-Other":"x"}}`, "flow-relay-1", "")
	require.Equal(t, fasthttp.StatusBadRequest, status, raw)
	assert.Contains(t, raw, "missing values for required keys: x-user-key")

	status, raw, changes := callRelaySessions(t, h.headerFlowSubmit, fasthttp.MethodPut, "", `{"headers":{"X-User-Key":"alice-key"}}`, "flow-relay-1", "")
	require.Equal(t, fasthttp.StatusOK, status, raw)
	require.Len(t, changes, 1)
	assert.Equal(t, "relay_header_credential.submitted", changes[0].EventName)
	assert.Equal(t, "crm", changes[0].TargetName)
	var after map[string]any
	require.NoError(t, json.Unmarshal(changes[0].After, &after))
	assert.Equal(t, map[string]any{"kind": "header_credential", "relay_name": "crm", "auth_mode": "vk", "virtual_key_id": "vk-1", "header_keys": []any{"x-user-key"}}, after)
	cred, err := cfg.MCPHeadersProvider.GetCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.RelayCredentialTarget("crm"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"x-user-key": "alice-key"}, cred.Headers)
	_, err = cfg.MCPHeadersProvider.GetCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.MCPClientCredentialTarget("crm"))
	assert.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound, "an MCP client with the relay's name holds nothing")

	for _, flowID := range []string{"flow-relay-gone", "flow-mcp"} {
		status, raw, _ = callRelaySessions(t, h.headerFlowDetail, fasthttp.MethodGet, "", "", flowID, "")
		assert.Equal(t, fasthttp.StatusNotFound, status, flowID)
		assert.Contains(t, raw, "Headers submission flow not found", flowID)
		status, raw, _ = callRelaySessions(t, h.headerFlowSubmit, fasthttp.MethodPut, "", `{"headers":{"X-User-Key":"v"}}`, flowID, "")
		assert.Equal(t, fasthttp.StatusNotFound, status, flowID)
	}
}
