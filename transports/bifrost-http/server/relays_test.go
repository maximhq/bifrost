package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// With logging off the job lookup still goes in, as it reads only the config store, so a job
// started earlier keeps free status checks; nothing settles until logs are back.
func TestRelayJobLookupWithLoggingOff(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	s := &BifrostHTTPServer{Config: &lib.Config{ConfigStore: cs}, Client: &bifrost.Bifrost{}}
	lookup := s.RelaysConfig().JobLookup
	require.NotNil(t, lookup, "status checks can still be confirmed")
	known, err := lookup(ctx, "search", "status", "job-1")
	require.NoError(t, err, "a job the store does not hold is no job, not a failed lookup")
	require.False(t, known)
	s.startEndpointJobSweeper(nil)
	require.Nil(t, s.endpointSweeperCancel, "and no sweeper runs without a log store")
}

// At boot the relays come up before the tracer, and a job settled with no tracer never reports its
// cost. So the sweeper waits for the tracer, and starts once Bootstrap has built it.
func TestRelaySweeperWaitsForTheTracer(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	config := &lib.Config{ConfigStore: cs, LogsStore: ls}
	plugins := []schemas.BasePlugin{&logging.LoggerPlugin{}}
	config.BasePlugins.Store(&plugins)
	s := &BifrostHTTPServer{Config: config, Client: &bifrost.Bifrost{}}

	s.startEndpointJobSweeper(nil)
	require.Nil(t, s.endpointSweeperCancel, "no sweeper before the tracer exists")

	s.TracingMiddleware = handlers.NewTracingMiddleware(tracing.NewTracer(tracing.NewTraceStore(time.Minute, noopTestLogger{}), nil, noopTestLogger{}))
	s.startEndpointJobSweeper(nil)
	require.NotNil(t, s.endpointSweeperCancel, "the sweeper starts once the tracer is there")
	s.endpointSweeperCancel()
}

// relayServer returns a governed server whose client serves relays over the account, and read
// failures installed on its database and off.
func relayServer(t *testing.T) (*BifrostHTTPServer, *readFailures) {
	t.Helper()
	server, _ := governedServer(t)
	reads := &readFailures{}
	reads.install(t, server.Config.ConfigStore.DB())
	buildRelayClient(t, server, server.RelaysConfig())
	return server, reads
}

// buildRelayClient builds the server's client as Bootstrap does, with the relay runtime config
// describes, which loads the relays the live store holds.
func buildRelayClient(t *testing.T, server *BifrostHTTPServer, config *schemas.RelaysConfig) {
	t.Helper()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:     lib.NewBaseAccount(server.Config),
		Logger:      bifrost.NewDefaultLogger(schemas.LogLevelError),
		RelayConfig: config,
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	server.Client = client
}

// testRelay is a bearer relay named name with a credential, a description and two routes, POST
// /search and POST /extract, sent without IDs.
func testRelay(name, description string) *schemas.RelayConfig {
	return &schemas.RelayConfig{
		Name: name, Description: description, BaseURL: "https://" + name + ".example.com",
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-" + name)},
		Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}, {Method: "POST", Path: "/extract"}},
	}
}

// liveRelay returns the relay record the server's live store holds under name.
func liveRelay(server *BifrostHTTPServer, name string) (*registry.Relay, bool) {
	return server.Config.LiveStore.Collections.Relays.GetBy(registry.RelayByName, name)
}

// relayID is the ID of the stored relay named name.
func relayID(t *testing.T, server *BifrostHTTPServer, name string) string {
	t.Helper()
	ids, err := server.Config.ConfigStore.GetRelayIDsByName(context.Background(), []string{name})
	require.NoError(t, err)
	require.Contains(t, ids, name, "a relay named %s is stored", name)
	return ids[name]
}

// storedRelay is the stored relay named name.
func storedRelay(t *testing.T, server *BifrostHTTPServer, name string) *schemas.RelayConfig {
	t.Helper()
	cfg, err := server.Config.ConfigStore.GetRelay(context.Background(), relayID(t, server, name))
	require.NoError(t, err)
	return cfg
}

// withRelayID gives cfg the ID of the stored relay its name names, so an update replaces that relay.
func withRelayID(t *testing.T, server *BifrostHTTPServer, cfg *schemas.RelayConfig) *schemas.RelayConfig {
	t.Helper()
	cfg.ID = relayID(t, server, cfg.Name)
	return cfg
}

// deleteRelay deletes the stored relay named name and returns its ID.
func deleteRelay(t *testing.T, server *BifrostHTTPServer, name string) string {
	t.Helper()
	id := relayID(t, server, name)
	require.NoError(t, server.Config.ConfigStore.DeleteRelay(context.Background(), id))
	return id
}

// credentialUpstream is an upstream that answers every call and records the credential the last
// one carried, with the relay config that sends calls to it under a credential.
func credentialUpstream(t *testing.T) (relayTo func(name, credential string) *schemas.RelayConfig, received func() string) {
	t.Helper()
	var mu sync.Mutex
	var last string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Header.Get("Authorization")
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	relayTo = func(name, credential string) *schemas.RelayConfig {
		return &schemas.RelayConfig{
			Name: name, BaseURL: upstream.URL, Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
			Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar(credential)},
			Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}},
		}
	}
	received = func() string {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	return relayTo, received
}

// servedCredential relays one call through the relay named and returns the credential the upstream
// received with it.
func servedCredential(t *testing.T, server *BifrostHTTPServer, name string, received func() string) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	_, bErr := server.Client.ServeRelay(ctx, relay.Request{Endpoint: name, Method: "POST", Path: "/search", Headers: map[string]string{}, Body: []byte(`{}`)})
	require.Nil(t, bErr)
	return received()
}

// TestRelayReloadBringsTheRelayIntoTheLiveStoreAndTheRuntime checks that ReloadRelay re-reads a
// written relay into the live store, keyed by name, as the config store reads it, and that the
// runtime then serves it from that record; that a reload after an update replaces both; and that
// RemoveRelay drops the record and stops serving the relay.
func TestRelayReloadBringsTheRelayIntoTheLiveStoreAndTheRuntime(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()
	relayTo, received := credentialUpstream(t)

	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, relayTo("search", "sk-first"), ""))
	require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
	record, ok := liveRelay(server, "search")
	require.True(t, ok, "a written relay is in the live store")
	stored := storedRelay(t, server, "search")
	require.Equal(t, *stored, record.Config, "the record is the stored relay")
	require.Len(t, record.Config.Routes, 1, "the record holds the relay's routes")
	require.Equal(t, "Bearer sk-first", servedCredential(t, server, "search", received))

	require.NoError(t, server.Config.ConfigStore.UpdateRelay(ctx, withRelayID(t, server, relayTo("search", "sk-second")), ""))
	require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
	record, ok = liveRelay(server, "search")
	require.True(t, ok)
	require.Equal(t, "sk-second", record.Config.Credential.Value.GetValue(), "an updated relay replaces its record")
	require.Equal(t, "Bearer sk-second", servedCredential(t, server, "search", received), "the runtime serves the updated relay")

	searchID := deleteRelay(t, server, "search")
	require.NoError(t, server.RemoveRelay(ctx, searchID))
	_, ok = liveRelay(server, "search")
	require.False(t, ok, "a deleted relay leaves the live store")
	require.Empty(t, server.Client.RelayNames(), "a deleted relay is no longer served")
}

// TestRelaysAreBuiltFromTheLiveStore checks that the relay runtime serves what the account serves
// from the live store, not the config store: a row the live store does not hold yet is not served
// when the runtime is built, and a proxy reload rebuilds the relays, serving it once the live store
// holds it.
func TestRelaysAreBuiltFromTheLiveStore(t *testing.T) {
	server, _ := governedServer(t)
	ctx := context.Background()
	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "first"), ""))
	buildRelayClient(t, server, server.RelaysConfig())
	require.Empty(t, server.Client.RelayNames(), "a row the live store does not hold is not served")
	require.NoError(t, server.Config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindRelay, ID: "search"}}))
	require.NoError(t, server.ReloadProxyConfig(ctx))
	require.Equal(t, []string{"search"}, server.Client.RelayNames(), "a proxy reload rebuilds the relays from what the live store holds")
}

// TestRelayReloadRetriesAFailedReread checks that a relay reload whose re-read into the live store
// fails once, after a create or an update, reads it again and succeeds: the record holds the written
// relay and the runtime serves it.
func TestRelayReloadRetriesAFailedReread(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		server, reads := relayServer(t)
		ctx := context.Background()
		relayTo, received := credentialUpstream(t)
		require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, relayTo("search", "sk-first"), ""))
		id := relayID(t, server, "search")
		reads.left.Store(1)
		require.NoError(t, server.ReloadRelay(ctx, id), "the retry reads the created relay")
		require.Zero(t, reads.left.Load(), "the first re-read failed")
		record, ok := liveRelay(server, "search")
		require.True(t, ok, "the created relay is in the live store")
		require.Equal(t, "sk-first", record.Config.Credential.Value.GetValue())
		require.Equal(t, "Bearer sk-first", servedCredential(t, server, "search", received), "the runtime serves the created relay")
	})
	t.Run("update", func(t *testing.T) {
		server, reads := relayServer(t)
		ctx := context.Background()
		relayTo, received := credentialUpstream(t)
		require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, relayTo("search", "sk-first"), ""))
		require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
		require.NoError(t, server.Config.ConfigStore.UpdateRelay(ctx, withRelayID(t, server, relayTo("search", "sk-second")), ""))
		id := relayID(t, server, "search")
		reads.left.Store(1)
		require.NoError(t, server.ReloadRelay(ctx, id), "the retry reads the updated relay")
		require.Zero(t, reads.left.Load(), "the first re-read failed")
		record, ok := liveRelay(server, "search")
		require.True(t, ok)
		require.Equal(t, "sk-second", record.Config.Credential.Value.GetValue(), "the record is the updated relay")
		require.Equal(t, "Bearer sk-second", servedCredential(t, server, "search", received), "the runtime serves the updated relay")
	})
}

// TestRelayReloadKeepsThePreviousStateWhenItsRereadFails checks a relay reload whose re-read into
// the live store fails every time, after the relay was written: the error says the write is saved
// but not loaded, the record keeps its previous state (none after a create), and the runtime keeps
// serving what it served before: nothing after a create, and the previous credential after an
// update, so an update never goes live before memory holds it.
func TestRelayReloadKeepsThePreviousStateWhenItsRereadFails(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		server, reads := relayServer(t)
		require.NoError(t, server.Config.ConfigStore.CreateRelay(context.Background(), testRelay("search", "first"), ""))
		id := relayID(t, server, "search")
		reads.left.Store(-1)
		err := server.ReloadRelay(shortDeadline(t), id)
		reads.left.Store(0)
		require.Error(t, err)
		require.True(t, lib.IsSavedNotApplied(err), "the error says the create is saved: %v", err)
		_, ok := liveRelay(server, "search")
		require.False(t, ok, "the live store holds no record of the relay")
		require.Empty(t, server.Client.RelayNames(), "a relay memory does not hold is not served")
	})
	t.Run("update", func(t *testing.T) {
		server, reads := relayServer(t)
		ctx := context.Background()
		relayTo, received := credentialUpstream(t)
		require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, relayTo("search", "sk-first"), ""))
		require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
		require.Equal(t, "Bearer sk-first", servedCredential(t, server, "search", received))

		require.NoError(t, server.Config.ConfigStore.UpdateRelay(ctx, withRelayID(t, server, relayTo("search", "sk-second")), ""))
		id := relayID(t, server, "search")
		reads.left.Store(-1)
		err := server.ReloadRelay(shortDeadline(t), id)
		reads.left.Store(0)
		require.Error(t, err)
		require.True(t, lib.IsSavedNotApplied(err), "the error says the update is saved: %v", err)
		record, ok := liveRelay(server, "search")
		require.True(t, ok)
		require.Equal(t, "sk-first", record.Config.Credential.Value.GetValue(), "the record keeps its previous state")
		require.Equal(t, "Bearer sk-first", servedCredential(t, server, "search", received), "an update whose re-read failed does not go live")
	})
}

// TestARelayRemovedWhileARebuildRunsIsNotServed checks that removing a deleted relay leaves no
// endpoint serving it when a rebuild of the relay, the last step of an update that read the row
// before it was deleted, runs at the same time: whichever finishes last, the runtime follows the
// record, which the removal dropped. Each round starts the two together, so a removal that retires
// the endpoint before it drops the record lets a rebuild landing in between serve the deleted relay.
func TestARelayRemovedWhileARebuildRunsIsNotServed(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()
	for round := range 300 {
		require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "first"), ""))
		require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
		searchID := deleteRelay(t, server, "search")
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_ = server.Client.ReloadRelay("search")
		})
		var removeErr error
		wg.Go(func() {
			<-start
			removeErr = server.RemoveRelay(ctx, searchID)
		})
		close(start)
		wg.Wait()
		require.NoError(t, removeErr, "round %d", round)
		require.NotContains(t, server.Client.RelayNames(), "search", "round %d: the deleted relay is not served", round)
	}
}

// TestARelayCreatedAgainUnderADeletedRelaysNameIsANewRelay checks that a relay deleted and created
// again under the same name is a new relay: it gets a new ID, a key whose re-read failed after the
// delete, so it still holds the deleted relay's grant, is not allowed on the new relay, and a late
// removal of the deleted relay leaves the new one held and served.
func TestARelayCreatedAgainUnderADeletedRelaysNameIsANewRelay(t *testing.T) {
	server, reads := relayServer(t)
	ctx := context.Background()
	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "first"), ""))
	oldID := relayID(t, server, "search")
	require.NoError(t, server.ReloadRelay(ctx, oldID))
	require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
		RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-1", RelayID: relayID(t, server, "search"), Routes: schemas.WhiteList{"*"}}},
	}))
	require.NoError(t, server.ReloadVirtualKey(ctx, "vk-1"))

	require.Equal(t, oldID, deleteRelay(t, server, "search"), "a delete returns the deleted relay's ID")
	reads.left.Store(-1)
	require.Error(t, server.RemoveRelay(shortDeadline(t), oldID), "the key's re-read fails")
	reads.left.Store(0)

	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "second"), ""))
	newID := relayID(t, server, "search")
	require.NotEqual(t, oldID, newID, "the relay created again gets a new ID")
	require.NoError(t, server.ReloadRelay(ctx, newID))

	key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	require.Equal(t, []string{oldID}, registry.GrantedRelays(key.Grants), "the key still holds the deleted relay's grant")
	permit := grant.NewPermit(grant.PermitVirtualKey, key.ID, key.Name, true, false, nil, nil, grant.WithRelayPermits(key.Grants.Relays))
	access := grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil)
	require.False(t, access.IsRelayAllowed(newID, ""), "the deleted relay's grant does not reach the new relay")

	require.NoError(t, server.RemoveRelay(ctx, oldID), "a late removal of the deleted relay")
	record, ok := liveRelay(server, "search")
	require.True(t, ok, "a late removal of the deleted relay leaves the new one in memory")
	require.Equal(t, newID, record.Config.ID)
	require.Equal(t, []string{"search"}, server.Client.RelayNames(), "and served")
}

// TestRelayRemoveDropsTheRecordWithoutReadingIt checks that RemoveRelay drops a deleted relay's
// record by ID, and stops serving it, with every read failing: with no key granting it, it reads
// nothing and succeeds, and with a key that held a grant of the relay the record still leaves while
// the key's failed re-read, through the grant link, is returned as saved but not loaded and the key
// keeps its previous record.
func TestRelayRemoveDropsTheRecordWithoutReadingIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		granted bool
	}{
		{name: "no holder"},
		{name: "a key holds a grant", granted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, reads := relayServer(t)
			ctx := context.Background()
			require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "first"), ""))
			require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
			if tc.granted {
				require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
					ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
					RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-1", RelayID: relayID(t, server, "search")}},
				}))
				err := server.ReloadVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
			}
			_, ok := liveRelay(server, "search")
			require.True(t, ok, "memory holds the relay before the delete")
			searchID := deleteRelay(t, server, "search")

			reads.left.Store(-1)
			err := server.RemoveRelay(shortDeadline(t), searchID)
			reads.left.Store(0)

			_, ok = liveRelay(server, "search")
			require.False(t, ok, "the record leaves memory without a read")
			require.Empty(t, server.Client.RelayNames(), "the relay is no longer served")
			if !tc.granted {
				require.NoError(t, err, "removing the record reads nothing")
				return
			}
			require.Error(t, err)
			require.True(t, lib.IsSavedNotApplied(err), "the error says the delete is saved: %v", err)
			key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
			require.True(t, ok)
			require.Equal(t, []string{searchID}, registry.GrantedRelays(key.Grants), "the key keeps its previous record")
		})
	}
}

// proxyAfterCreateStore is the config store with one change: once a relay create commits, the global
// proxy the relay runtime reads becomes unreadable, so a relay that compiled before its write no
// longer compiles after it.
type proxyAfterCreateStore struct {
	configstore.ConfigStore
	broken *atomic.Bool
}

// CreateRelay writes the relay, then breaks the global proxy.
func (s proxyAfterCreateStore) CreateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error {
	err := s.ConfigStore.CreateRelay(ctx, cfg, configHash)
	if err == nil {
		s.broken.Store(true)
	}
	return err
}

// relayRoutes registers the relays management routes with the server as their manager.
func relayRoutes(t *testing.T, server *BifrostHTTPServer) *router.Router {
	t.Helper()
	h, err := handlers.NewRelaysHandler(server, server.Config)
	require.NoError(t, err)
	r := router.New()
	h.RegisterRoutes(r)
	return r
}

// serveRelayRoute sends one request with body through r.
func serveRelayRoute(r *router.Router, method, path, body string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(path)
	ctx.Request.SetBodyString(body)
	r.Handler(ctx)
	return ctx
}

// TestRelayCreateWhoseEndpointDoesNotCompileOnceStoredIsKept checks the relay create route when the
// relay passes the create checks before its write but its endpoint does not compile once stored (the
// global proxy became unreadable): the row and the record are kept, nothing is served, and the answer
// is the saved-but-not-applied 500. Once the proxy reads again, the next reload serves the relay.
func TestRelayCreateWhoseEndpointDoesNotCompileOnceStoredIsKept(t *testing.T) {
	server, _ := relayServer(t)
	broken := &atomic.Bool{}
	server.Config.ConfigStore = proxyAfterCreateStore{ConfigStore: server.Config.ConfigStore, broken: broken}
	buildRelayClient(t, server, &schemas.RelaysConfig{GlobalProxy: func() (*schemas.ProxyConfig, error) {
		if broken.Load() {
			return nil, errors.New("global proxy is unreadable")
		}
		return nil, nil
	}})
	routes := relayRoutes(t, server)
	const body = `{"name":"search","base_url":"https://search.example.com","auth":{"type":"bearer"},"credential":{"value":"sk-search"}}`

	create := serveRelayRoute(routes, fasthttp.MethodPost, "/api/relays", body)
	require.Equal(t, fasthttp.StatusInternalServerError, create.Response.StatusCode(), string(create.Response.Body()))
	require.Contains(t, string(create.Response.Body()), handlers.SavedNotAppliedCode)
	storedRelay(t, server, "search") // the row is kept
	_, ok := liveRelay(server, "search")
	require.True(t, ok, "memory holds the record")
	require.Empty(t, server.Client.RelayNames(), "nothing is served")

	broken.Store(false)
	require.NoError(t, server.ReloadRelay(context.Background(), relayID(t, server, "search")))
	require.Equal(t, []string{"search"}, server.Client.RelayNames(), "a reload once the proxy reads again serves the relay")
}

// TestRelayEditThatDropsARouteRereadsTheKeysGrantedIt checks the relay update route when an edit
// removes a route, whose write prunes the route from the grants naming it: those keys follow in
// memory, so a key granted only that route loses its grant of the relay, as its row does, and a
// key granted every route keeps its grant. An edit that sends every route back by ID changes
// neither key.
func TestRelayEditThatDropsARouteRereadsTheKeysGrantedIt(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()
	routes := relayRoutes(t, server)
	const relayFields = `"base_url":"https://search.example.com","auth":{"type":"bearer"},"credential":{"value":"sk-search"}`
	create := serveRelayRoute(routes, fasthttp.MethodPost, "/api/relays", `{"name":"search",`+relayFields+`,"routes":[{"method":"POST","path":"/search"},{"method":"POST","path":"/extract"}]}`)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	stored := storedRelay(t, server, "search")
	require.Len(t, stored.Routes, 2)
	search, extract := stored.Routes[0].ID, stored.Routes[1].ID
	for id, granted := range map[string]schemas.WhiteList{"vk-route": {extract}, "vk-every": {"*"}} {
		require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
			ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true),
			RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: id, RelayID: relayID(t, server, "search"), Routes: granted}},
		}))
		require.NoError(t, server.ReloadVirtualKey(ctx, id))
	}
	grants := func(id string) []schemas.RelayPermit {
		key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get(id)
		require.True(t, ok, "memory holds %s", id)
		return key.Grants.Relays
	}
	every := []schemas.RelayPermit{{RelayID: relayID(t, server, "search"), Routes: schemas.WhiteList{"*"}}}
	route := func(id, path string) string { return `{"id":"` + id + `","method":"POST","path":"` + path + `"}` }

	keep := serveRelayRoute(routes, fasthttp.MethodPut, "/api/relays/"+relayID(t, server, "search"), `{`+relayFields+`,"routes":[`+route(search, "/search")+`,`+route(extract, "/extract")+`]}`)
	require.Equal(t, fasthttp.StatusOK, keep.Response.StatusCode(), string(keep.Response.Body()))
	require.Equal(t, []schemas.RelayPermit{{RelayID: relayID(t, server, "search"), Routes: schemas.WhiteList{extract}}}, grants("vk-route"), "an edit that keeps every route keeps the grant")
	require.Equal(t, every, grants("vk-every"))

	drop := serveRelayRoute(routes, fasthttp.MethodPut, "/api/relays/"+relayID(t, server, "search"), `{`+relayFields+`,"routes":[`+route(search, "/search")+`]}`)
	require.Equal(t, fasthttp.StatusOK, drop.Response.StatusCode(), string(drop.Response.Body()))
	require.Empty(t, grants("vk-route"), "the key granted only the dropped route loses its grant, as its row does")
	require.Equal(t, every, grants("vk-every"), "a key granted every route keeps its grant")
}

// TestRelayChangesReachMemoryBeforeTheRelayRuntimeIsBuilt checks a relay change applied before the
// relay runtime is built: the record still follows the row (a reload loads it, a removal drops it
// and re-reads the keys that granted the relay), so the runtime built afterwards from the account
// serves what the database holds, and each call still says the runtime did not follow.
func TestRelayChangesReachMemoryBeforeTheRelayRuntimeIsBuilt(t *testing.T) {
	server, _ := governedServer(t)
	ctx := context.Background()
	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, testRelay("search", "first"), ""))

	require.ErrorIs(t, server.ReloadRelay(ctx, relayID(t, server, "search")), errRelaysNotInitialized, "the call says the runtime did not follow")
	_, ok := liveRelay(server, "search")
	require.True(t, ok, "the record follows the row before the runtime exists")

	require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
		RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-1", RelayID: relayID(t, server, "search")}},
	}))
	require.NoError(t, server.ReloadVirtualKey(ctx, "vk-1"))
	searchID := deleteRelay(t, server, "search")

	require.ErrorIs(t, server.RemoveRelay(ctx, searchID), errRelaysNotInitialized, "the call says the runtime did not follow")
	_, ok = liveRelay(server, "search")
	require.False(t, ok, "the record is dropped before the runtime exists")
	key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	require.Empty(t, registry.GrantedRelays(key.Grants), "the key that granted the relay is re-read")

	buildRelayClient(t, server, server.RelaysConfig())
	require.Empty(t, server.Client.RelayNames(), "the runtime built afterwards does not serve the removed relay")
}

// TestAProxyChangeReadsTheRelaysAgainBeforeRebuildingThem checks that a proxy change reads every
// relay's row again before the endpoints are rebuilt, so a secret a relay reads from the environment
// or a vault is resolved again: the rebuilt endpoint sends what the reference resolves to now.
func TestAProxyChangeReadsTheRelaysAgainBeforeRebuildingThem(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()
	relayTo, received := credentialUpstream(t)
	t.Setenv("BIFROST_TEST_RELAY_TOKEN", "sk-first")
	require.NoError(t, server.Config.ConfigStore.CreateRelay(ctx, relayTo("search", "env.BIFROST_TEST_RELAY_TOKEN"), ""))
	require.NoError(t, server.ReloadRelay(ctx, relayID(t, server, "search")))
	require.Equal(t, "Bearer sk-first", servedCredential(t, server, "search", received), "fixture check: the endpoint sends the resolved secret")

	t.Setenv("BIFROST_TEST_RELAY_TOKEN", "sk-rotated")
	require.NoError(t, server.ReloadProxyConfig(ctx))
	require.Equal(t, "Bearer sk-rotated", servedCredential(t, server, "search", received), "the rebuilt endpoint sends the secret the reference resolves to now")
}

// TestBootstrapStartsTheRelaySweeperWithLoggingOn checks that a server booted with the logs store
// on runs the relay job sweeper once Bootstrap returns, so a relay job nobody polls still settles.
// Bootstrap installs process-wide settings, so the server boots in a process of its own.
func TestBootstrapStartsTheRelaySweeperWithLoggingOn(t *testing.T) {
	const appDirEnv = "BIFROST_TEST_RELAY_SWEEPER_APP_DIR"
	if dir := os.Getenv(appDirEnv); dir != "" {
		log := bifrost.NewNoOpLogger()
		SetLogger(log)
		lib.SetLogger(log)
		handlers.SetLogger(log)
		s := &BifrostHTTPServer{AppDir: dir}
		require.NoError(t, s.Bootstrap(t.Context()))
		s.endpointSweeperMu.Lock()
		running := s.endpointSweeperCancel != nil
		s.endpointSweeperMu.Unlock()
		require.True(t, running, "the relay sweeper runs once Bootstrap returns")
		return
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "catalog.json"), []byte("{}"), 0o600))
	config := `{
		"$schema": "https://www.getbifrost.ai/schema",
		"config_store": {"enabled": true, "type": "sqlite", "config": {"path": "config.db"}},
		"logs_store": {"enabled": true, "type": "sqlite", "config": {"path": "logs.db"}},
		"framework": {"pricing": {
			"pricing_url": "file://./catalog.json",
			"model_parameters_url": "file://./catalog.json",
			"mcp_library_sync_interval": 0
		}}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600))
	testBinary, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), testBinary, "-test.run=^"+t.Name()+"$", "-test.timeout=1m")
	cmd.Dir = dir
	cmd.Env = []string{appDirEnv + "=" + dir}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}
