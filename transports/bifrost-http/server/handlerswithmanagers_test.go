package server

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// relayListingStore is a config store holding no relays over the database of the store it wraps.
// It counts each time the relays are listed, so a test can tell a rebuild from the startup load.
type relayListingStore struct {
	configstore.ConfigStore
	lists atomic.Int32
}

// ListRelays answers every load of the relays with none and counts the call.
func (s *relayListingStore) ListRelays(context.Context) ([]*schemas.RelayConfig, error) {
	s.lists.Add(1)
	return nil, nil
}

// routeStatus serves one request through r and returns its status, with any route r does not
// know answered 418 so a missing route cannot pass for a refused request.
func routeStatus(r *router.Router, method, path string) int {
	r.NotFound = func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusTeapot) }
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(path)
	r.Handler(ctx)
	return ctx.Response.StatusCode()
}

// TestRelaysHandlerIsBuiltWhenTheRelaysLoad checks that the relays handler exists from the moment
// the relays load, before any route is registered: a global proxy change applied then rebuilds the
// relays through it, and the management routes still wait for RegisterAPIRoutes.
func TestRelaysHandlerIsBuiltWhenTheRelaysLoad(t *testing.T) {
	SetLogger(noopTestLogger{})
	t.Cleanup(func() { SetLogger(nil) })
	db, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	store := &relayListingStore{ConfigStore: db}
	config := &lib.Config{ConfigStore: store}
	live := liveStoreForTest(t)
	require.NoError(t, config.AttachLiveStore(live))
	require.NoError(t, live.LoadAll(context.Background(), db.DB()))
	s := &BifrostHTTPServer{
		Ctx:    schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		Config: config,
		Router: router.New(),
	}

	s.InitializeRelays(context.Background(), nil)
	require.Equal(t, int32(1), store.lists.Load(), "the relays load once at startup")

	require.NoError(t, s.ReloadProxyConfig(context.Background(), nil))
	require.Equal(t, int32(2), store.lists.Load(), "a proxy change applied before the routes are registered rebuilds the relays")
	require.NotNil(t, s.RelaysHandler, "the relays handler is built when the relays load")
	require.Equal(t, fasthttp.StatusTeapot, routeStatus(s.Router, fasthttp.MethodGet, "/api/relays"), "the management routes are registered by RegisterAPIRoutes")
}

// TestSidekiqRoutesWithoutARunnerAnswerUnavailable registers the API routes with a config store
// and no background job runner: the job routes answer 503 from the handler's own check, so a
// missing runner is never called.
func TestSidekiqRoutesWithoutARunnerAnswerUnavailable(t *testing.T) {
	SetLogger(noopTestLogger{})
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
	t.Cleanup(func() { SetLogger(nil) })
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	t.Cleanup(cancel)
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	live := liveStoreForTest(t)
	config := &lib.Config{ConfigStore: store}
	require.NoError(t, config.AttachLiveStore(live))
	config.FeatureFlags, err = featureflags.New(live, featureflags.Config{})
	require.NoError(t, err)
	config.OAuthProvider, err = oauth2.NewOAuth2Provider(store, live, noopTestLogger{})
	require.NoError(t, err)
	config.MCPHeadersProvider, err = mcp_headers.NewProvider(store, live, noopTestLogger{})
	require.NoError(t, err)
	config.MCPPerUserDiscoveryStore, err = mcpdiscovery.NewPerUserStore(store, live, noopTestLogger{})
	require.NoError(t, err)
	plugins := []schemas.BasePlugin{namedPlugin{name: governance.PluginName}}
	config.BasePlugins.Store(&plugins)
	s := &BifrostHTTPServer{Ctx: ctx, Config: config, Router: router.New(), Client: &bifrost.Bifrost{}}
	require.NoError(t, s.RegisterAPIRoutes(ctx, s))
	t.Cleanup(func() {
		if s.WarpHandler != nil {
			s.WarpHandler.Shutdown()
		}
		s.skillsServingHandler.Close()
	})

	require.Equal(t, fasthttp.StatusServiceUnavailable, routeStatus(s.Router, fasthttp.MethodGet, "/api/sidekiq/jobs"), "listing jobs without a runner")
	require.Equal(t, fasthttp.StatusServiceUnavailable, routeStatus(s.Router, fasthttp.MethodPost, "/api/sidekiq/jobs/x/cancel"), "cancelling a job without a runner")
}
