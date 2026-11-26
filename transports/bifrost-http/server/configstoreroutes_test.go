package server

import (
	"context"
	"regexp"
	"strings"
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
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/valyala/fasthttp"
)

// configStoreRefusal is the body RequireConfigStoreMiddleware answers with.
const configStoreRefusal = "config store not available"

// routeParam matches a path parameter such as {id} or {filepath:*}.
var routeParam = regexp.MustCompile(`\{[^}]+\}`)

// namedPlugin stands in for a loaded plugin: route registration only looks plugins up by name.
type namedPlugin struct {
	schemas.LLMPlugin
	name string
}

// GetName returns the name the plugin was registered under.
func (p namedPlugin) GetName() string { return p.name }

// configStoreOpenRoute reports whether an /api route keeps working with the config store
// disabled: the dashboard shell and version, the vector stores list (read-only then, its
// settings coming from config.json alone), sign-in and session, the log stores, cache clearing
// and dev profiling. Every other /api route is configuration.
func configStoreOpenRoute(method, path string) bool {
	switch {
	case method == fasthttp.MethodGet && (path == "/api/config" || path == "/api/version" || path == "/api/config/vector-stores"):
		return true
	case strings.HasPrefix(path, "/api/logs/recalculate-cost"):
		return false // a background job kept in the config store
	}
	for _, prefix := range []string{"/api/session/", "/api/logs", "/api/mcp-logs", "/api/relay-logs", "/api/agents/history", "/api/cache/", "/api/dev/"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// serveRoute sends one request through the router and reports whether the config store guard
// refused it. A handler that panics on the test's empty dependencies was reached, so it was not
// refused.
func serveRoute(r *router.Router, method, path string) (refused bool, status int) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(routeParam.ReplaceAllString(path, "x"))
	defer func() {
		if recover() != nil {
			refused, status = false, 0
		}
	}()
	r.Handler(ctx)
	status = ctx.Response.StatusCode()
	return status == fasthttp.StatusServiceUnavailable && strings.Contains(string(ctx.Response.Body()), configStoreRefusal), status
}

// TestFileOnlyModeRefusesConfigurationRoutes registers the API routes with the config store
// disabled and sends a request to every /api route. Each configuration route, reads included,
// answers 503 from RequireConfigStoreMiddleware; the open routes are not refused. Handlers that
// used to be skipped without a store must now be registered and refuse too.
func TestFileOnlyModeRefusesConfigurationRoutes(t *testing.T) {
	SetLogger(noopTestLogger{})
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	t.Cleanup(cancel)

	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})
	live := config.LiveStore
	// The feature flags, the OAuth provider, the per-user headers provider and the per-user
	// discovery store are built by config loading in every mode, and the client by boot; the
	// handlers that need them are not built without them.
	flags, err := featureflags.New(live, featureflags.Config{})
	if err != nil {
		t.Fatal(err)
	}
	config.FeatureFlags = flags
	if config.OAuthProvider, err = oauth2.NewOAuth2Provider(nil, live, noopTestLogger{}); err != nil {
		t.Fatal(err)
	}
	if config.MCPHeadersProvider, err = mcp_headers.NewProvider(nil, live, noopTestLogger{}); err != nil {
		t.Fatal(err)
	}
	if config.MCPPerUserDiscoveryStore, err = mcpdiscovery.NewPerUserStore(nil, live, noopTestLogger{}); err != nil {
		t.Fatal(err)
	}
	plugins := []schemas.BasePlugin{namedPlugin{name: governance.PluginName}}
	config.BasePlugins.Store(&plugins)
	s := &BifrostHTTPServer{Ctx: ctx, Config: config, Router: router.New(), Client: &bifrost.Bifrost{}}
	if err := s.RegisterAPIRoutes(ctx, s); err != nil {
		t.Fatalf("RegisterAPIRoutes with the config store disabled: %v", err)
	}
	t.Cleanup(func() {
		if s.WarpHandler != nil {
			s.WarpHandler.Shutdown()
		}
		s.skillsServingHandler.Close()
	})

	refusedPaths := map[string]bool{}
	for method, paths := range s.Router.List() {
		for _, path := range paths {
			if !strings.HasPrefix(path, "/api/") {
				continue
			}
			refused, status := serveRoute(s.Router, method, path)
			if configStoreOpenRoute(method, path) {
				if refused {
					t.Errorf("%s %s is open but was refused for the config store", method, path)
				}
				continue
			}
			if !refused {
				t.Errorf("%s %s answered %d, want 503 %q: register it behind RequireConfigStoreMiddleware or add it to the open routes", method, path, status, configStoreRefusal)
			}
			refusedPaths[method+" "+path] = true
		}
	}

	// One route from each handler that used to be skipped without a store, and from each
	// handler that guards its own routes.
	for _, route := range []string{
		"GET /api/governance/virtual-keys",
		"GET /api/routing/rules",
		"GET /api/routing/model-routers",
		"GET /api/mcp/virtual-mcps",
		"GET /api/prompt-repo/prompts",
		"GET /api/skills",
		"GET /api/skills/serve/all/download.zip",
		"GET /api/sidekiq/jobs",
		"PUT /api/config",
		"GET /api/providers",
	} {
		if !refusedPaths[route] {
			t.Errorf("%s is not registered behind the config store guard", route)
		}
	}
}

// TestCreateHandlerReportsWhetherTheHandlerCanBeUsed pins how the server builds a handler: a
// constructor error is logged and reported as not usable, and a successful constructor's handler is
// returned as usable.
func TestCreateHandlerReportsWhetherTheHandlerCanBeUsed(t *testing.T) {
	SetLogger(noopTestLogger{})
	if _, ok := CreateHandler(handlers.NewCacheHandler(nil)); ok {
		t.Fatal("a handler whose constructor failed must not be usable")
	}
	h, ok := CreateHandler(handlers.NewCacheHandler(func() handlers.CacheClearer { return nil }))
	if !ok || h == nil {
		t.Fatalf("CreateHandler(built handler) = %v, %v; want the handler and true", h, ok)
	}
}

// TestRequireConfigStoreMiddlewarePassesWithAStore checks that the guard adds nothing when the
// config store is enabled: the route's own handler is returned unchanged.
func TestRequireConfigStoreMiddlewarePassesWithAStore(t *testing.T) {
	called := false
	next := func(*fasthttp.RequestCtx) { called = true }
	guarded := handlers.RequireConfigStoreMiddleware(&updateStatusOnlyConfigStore{})(next)
	guarded(&fasthttp.RequestCtx{})
	if !called {
		t.Fatal("with a config store the guard must call the route's handler")
	}
}
