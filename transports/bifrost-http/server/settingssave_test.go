package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// rereadFailingStore, once armed, makes the database unreadable for one settings table right after
// the write named in failAfter commits, as a database lost between a save and its re-read is:
// every read of the table fails from then on, so the write stands and the re-read that follows it
// fails. With failOnce set only the first read fails, so a retry succeeds.
type rereadFailingStore struct {
	configstore.ConfigStore
	failAfter string
	armed     *atomic.Bool
	failing   *atomic.Bool
	failOnce  *atomic.Bool
	failed    *atomic.Int32
}

// failAfterWrite turns the read failure on when the store is armed and write is the one it fails
// after.
func (s rereadFailingStore) failAfterWrite(write string, err error) error {
	if err == nil && write == s.failAfter && s.armed.Load() {
		s.failing.Store(true)
	}
	return err
}

// recover makes the table readable again and disarms the store.
func (s rereadFailingStore) recover() {
	s.armed.Store(false)
	s.failing.Store(false)
}

// UpdateClientConfig writes the client settings, then fails reads when the test names them.
func (s rereadFailingStore) UpdateClientConfig(ctx context.Context, config *configstore.ClientConfig) error {
	return s.failAfterWrite("client", s.ConfigStore.UpdateClientConfig(ctx, config))
}

// UpdateFrameworkConfig writes the framework settings, then fails reads when the test names them.
func (s rereadFailingStore) UpdateFrameworkConfig(ctx context.Context, config *configstoreTables.TableFrameworkConfig) error {
	return s.failAfterWrite("framework", s.ConfigStore.UpdateFrameworkConfig(ctx, config))
}

// UpdateProxyConfig writes the proxy settings, then fails reads when the test names them.
func (s rereadFailingStore) UpdateProxyConfig(ctx context.Context, config *configstoreTables.GlobalProxyConfig) error {
	return s.failAfterWrite("proxy", s.ConfigStore.UpdateProxyConfig(ctx, config))
}

// UpdateAuthConfig writes the auth settings, then fails reads when the test names them.
func (s rereadFailingStore) UpdateAuthConfig(ctx context.Context, config *configstore.AuthConfig) error {
	return s.failAfterWrite("auth", s.ConfigStore.UpdateAuthConfig(ctx, config))
}

// settingsSaveServer returns a server over a config whose live store is loaded from a new
// database, with an auth middleware, an HTTP client factory and a routing plugin, a router serving
// the config and routing handlers' routes with the server as their manager, as the gateway wires
// them, and the config's store: once armed, reads of table fail after the failAfter write commits.
func settingsSaveServer(t *testing.T, failAfter, table string) (*BifrostHTTPServer, *router.Router, rereadFailingStore) {
	t.Helper()
	cfg := libtest.Config(t, nil, nil)
	failing, failOnce, failed := &atomic.Bool{}, &atomic.Bool{}, &atomic.Int32{}
	db := cfg.ConfigStore.DB()
	name := "test:fail_settings_reads_" + table
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if failing.Load() && tx.Statement.Table == table {
			_ = tx.AddError(errors.New("connection reset by peer"))
			failed.Add(1)
			failing.Store(!failOnce.Load())
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	store := rereadFailingStore{ConfigStore: cfg.ConfigStore, failAfter: failAfter, armed: &atomic.Bool{}, failing: failing, failOnce: failOnce, failed: failed}
	cfg.ConfigStore = store
	cfg.HTTPClientFactory = network.NewHTTPClientFactory(nil, nil)
	plugins := []schemas.BasePlugin{&routing.RoutingPlugin{}}
	cfg.BasePlugins.Store(&plugins)

	s := &BifrostHTTPServer{Config: cfg, AuthMiddleware: &handlers.AuthMiddleware{}}
	r := router.New()
	configHandler, err := handlers.NewConfigHandler(s, cfg)
	require.NoError(t, err)
	configHandler.RegisterRoutes(r)
	routingHandler, err := handlers.NewRoutingHandler(s, cfg.ConfigStore)
	require.NoError(t, err)
	routingHandler.RegisterRoutes(r)
	return s, r, store
}

// serveSettings sends a JSON request to r and returns its context.
func serveSettings(r *router.Router, method, path, body string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.Header.SetContentType("application/json")
	req.SetRequestURI(path)
	req.SetBodyString(body)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	r.Handler(ctx)
	return ctx
}

// requireSavedNotLoaded checks that ctx answered the shared saved-but-not-loaded 500 for saved.
func requireSavedNotLoaded(t *testing.T, ctx *fasthttp.RequestCtx, saved string) {
	t.Helper()
	body := string(ctx.Response.Body())
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), body)
	require.Contains(t, body, saved+" in database but failed to reload in-memory state")
	require.Contains(t, body, `"code":"`+handlers.SavedNotAppliedCode+`"`)
}

// requireOK checks that ctx answered 200.
func requireOK(t *testing.T, ctx *fasthttp.RequestCtx) {
	t.Helper()
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
}

// silenceSettingsSaveLoggers swaps the server, handler and lib loggers for no-op ones until the
// test ends.
func silenceSettingsSaveLoggers(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = prevLogger })
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
}

// TestClientSettingsSaveFollowsTheRereadRecord checks PUT /api/config with client settings: a save
// whose re-read succeeds updates the client settings record and the header matcher built from it;
// a save whose re-read keeps failing answers the shared saved-but-not-loaded 500 and leaves the
// record and the matcher on the previous save while the row holds the new one.
func TestClientSettingsSaveFollowsTheRereadRecord(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "client", "config_client")
	cfg := s.Config

	requireOK(t, serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7,"header_filter_config":{"denylist":["x-tenant"]}}}`))
	require.Equal(t, 7, cfg.ClientSettings().LogRetentionDays, "the record follows a save")
	require.False(t, cfg.GetHeaderMatcher().ShouldAllow("x-tenant"), "the matcher follows a save")

	store.armed.Store(true)
	ctx := serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":9,"header_filter_config":{"denylist":["x-other"]}}}`)
	requireSavedNotLoaded(t, ctx, "Client config updated")
	require.Equal(t, 7, cfg.ClientSettings().LogRetentionDays, "a failed re-read keeps the previous record")
	require.False(t, cfg.GetHeaderMatcher().ShouldAllow("x-tenant"), "and the matcher built from it")
	require.True(t, cfg.GetHeaderMatcher().ShouldAllow("x-other"), "the unread denylist is not applied")
	store.recover()
	stored, err := cfg.ConfigStore.GetClientConfig(context.Background())
	require.NoError(t, err)
	require.Equal(t, 9, stored.LogRetentionDays, "the save stands in the database")
}

// TestCompatPluginFollowsTheRereadRecord checks the compat settings in PUT /api/config: the running
// compat plugin follows a save whose re-read succeeds, stays on the previous settings when the re-read
// keeps failing, and follows the same save sent again.
func TestCompatPluginFollowsTheRereadRecord(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "client", "config_client")
	plugin, err := InstantiatePlugin(context.Background(), compat.PluginName, nil, &compat.Config{}, s.Config)
	require.NoError(t, err)
	require.NoError(t, s.Config.ReloadPlugin(plugin))
	converts := func() bool {
		running, err := lib.FindPluginAs[*compat.CompatPlugin](s.Config, compat.PluginName)
		require.NoError(t, err)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, _, err = running.PreLLMHook(ctx, &schemas.BifrostRequest{
			RequestType:     schemas.DecisionRequest,
			DecisionRequest: &schemas.BifrostDecisionRequest{Provider: schemas.OpenAI, Model: "gpt-4o"},
		})
		require.NoError(t, err)
		return ctx.Value(schemas.BifrostContextKeyChangeRequestType) != nil
	}
	save := func(convert bool) *fasthttp.RequestCtx {
		return serveSettings(r, "PUT", "/api/config", fmt.Sprintf(`{"client_config":{"log_retention_days":7,"compat":{"convert_decision_to_responses":%t}}}`, convert))
	}

	requireOK(t, save(true))
	require.True(t, converts(), "the plugin follows a save")

	store.armed.Store(true)
	requireSavedNotLoaded(t, save(false), "Client config updated")
	require.True(t, converts(), "a failed re-read keeps the plugin on the previous settings")

	store.recover()
	requireOK(t, save(false))
	require.False(t, converts(), "the plugin follows the next save")
}

// TestFrameworkSettingsSaveKeepsThePreviousRecordOnAFailedReread checks PUT /api/config with
// framework settings whose re-read keeps failing: the route answers the shared
// saved-but-not-loaded 500, and the framework settings record and the live model refresher's
// interval stay on what they were.
func TestFrameworkSettingsSaveKeepsThePreviousRecordOnAFailedReread(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "framework", "framework_configs")
	store.armed.Store(true)
	before := *s.Config.FrameworkSettings().Pricing.PricingSyncInterval
	interval := s.LiveModelsSyncInterval()

	ctx := serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200,"live_models_sync_interval":7200}}`)
	requireSavedNotLoaded(t, ctx, "Framework config updated")
	require.Equal(t, before, *s.Config.FrameworkSettings().Pricing.PricingSyncInterval, "a failed re-read keeps the previous record")
	require.Equal(t, interval, s.LiveModelsSyncInterval(), "and the refresher interval read from it")
}

// TestProxySettingsSaveFollowsTheRereadRecord checks PUT /api/proxy-config: a save whose re-read
// succeeds updates the proxy settings record and the HTTP client factory; a save whose re-read
// keeps failing answers the shared saved-but-not-loaded 500 and leaves both on the previous proxy.
func TestProxySettingsSaveFollowsTheRereadRecord(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "proxy", "governance_config")
	factory := s.Config.HTTPClientFactory

	requireOK(t, serveSettings(r, "PUT", "/api/proxy-config", `{"enabled":true,"type":"http","url":"http://10.0.0.5:3128","enable_for_api":true}`))
	require.Equal(t, "http://10.0.0.5:3128", s.Config.GlobalProxyConfig().URL, "the record follows a save")
	require.Equal(t, "http://10.0.0.5:3128", factory.GetProxyConfig().URL, "the factory follows a save")

	store.armed.Store(true)
	ctx := serveSettings(r, "PUT", "/api/proxy-config", `{"enabled":true,"type":"http","url":"http://10.0.0.6:3128","enable_for_api":true}`)
	requireSavedNotLoaded(t, ctx, "Proxy config updated")
	require.Equal(t, "http://10.0.0.5:3128", s.Config.GlobalProxyConfig().URL, "a failed re-read keeps the previous record")
	require.Equal(t, "http://10.0.0.5:3128", factory.GetProxyConfig().URL, "and the factory built from it")
}

// TestAuthSettingsSaveFollowsTheRereadRecord checks PUT /api/config with auth settings over a stored
// admin account with auth off: a save whose re-read keeps failing answers the shared
// saved-but-not-loaded 500 and leaves the record and the auth middleware on the previous settings,
// though the sessions opened under the replaced credentials end with the save; the same save sent
// again is in force.
func TestAuthSettingsSaveFollowsTheRereadRecord(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "auth", "governance_config")
	hash, err := encrypt.Hash("Current-Pass-1234!")
	require.NoError(t, err)
	require.NoError(t, store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(hash),
	}))
	require.NoError(t, s.ReloadAuthConfig(context.Background()))
	require.NoError(t, store.CreateSession(context.Background(), &configstoreTables.SessionsTable{Token: "session-1", ExpiresAt: time.Now().Add(time.Hour)}))

	body := `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`
	store.armed.Store(true)
	requireSavedNotLoaded(t, serveSettings(r, "PUT", "/api/config", body), "Auth config updated")
	require.False(t, s.Config.AuthSettings().IsEnabled, "a failed re-read keeps the previous record")
	require.False(t, s.AuthMiddleware.IsDashboardAuthActive(), "and the middleware that follows it")
	store.recover()
	session, err := store.GetSession(context.Background(), "session-1")
	require.NoError(t, err)
	require.Nil(t, session, "the save ends the sessions opened under the replaced credentials")

	requireOK(t, serveSettings(r, "PUT", "/api/config", body))
	require.True(t, s.Config.AuthSettings().IsEnabled, "the record follows the next save")
	require.True(t, s.AuthMiddleware.IsDashboardAuthActive(), "and so does the middleware")
}

// TestFirstAdminSentAgainAfterAFailedRereadIsEnforced checks creating the first admin account with
// the setup token through the API auth middleware: a save whose re-read keeps failing answers the
// shared saved-but-not-loaded 500 with no admin account in force, and the same request sent again,
// which finds the account stored, puts it in force.
func TestFirstAdminSentAgainAfterAFailedRereadIsEnforced(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "auth", "governance_config")
	middleware, err := handlers.InitAuthMiddleware(store, s.Config.ClientSettings(), nil, nil, "setup-token")
	require.NoError(t, err)
	s.AuthMiddleware = middleware
	gated := router.New()
	gated.Handle("PUT", "/api/config", middleware.APIMiddleware()(r.Handler))

	body := `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"First-Pass-1234!","setup_token":"setup-token"}}`
	store.armed.Store(true)
	requireSavedNotLoaded(t, serveSettings(gated, "PUT", "/api/config", body), "Auth config updated")
	require.False(t, s.AuthMiddleware.IsDashboardAuthActive(), "a failed re-read keeps the previous settings")

	store.recover()
	requireOK(t, serveSettings(gated, "PUT", "/api/config", body))
	require.True(t, s.AuthMiddleware.IsDashboardAuthActive(), "the first admin account is enforced")
}

// TestOAuthAllowlistFollowsTheRereadRecord checks mcp_oauth_private_allowlist in PUT /api/config: the
// hosts MCP OAuth requests may reach follow a save whose re-read succeeds, stay as they are when the
// re-read keeps failing, and follow the same save sent again.
func TestOAuthAllowlistFollowsTheRereadRecord(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	t.Cleanup(func() { require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil)) })
	_, r, store := settingsSaveServer(t, "client", "config_client")
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	reachable := func() bool {
		resp, err := oauth2.NewAdminConfiguredHTTPClient(2 * time.Second).Get(server.URL)
		if err != nil {
			require.ErrorContains(t, err, "blocked connection to non-public address")
			return false
		}
		return resp.Body.Close() == nil
	}

	requireOK(t, serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7,"mcp_oauth_private_allowlist":["127.0.0.1"]}}`))
	require.True(t, reachable(), "the allowlist follows a save")

	removal := `{"client_config":{"log_retention_days":7,"mcp_oauth_private_allowlist":[]}}`
	store.armed.Store(true)
	requireSavedNotLoaded(t, serveSettings(r, "PUT", "/api/config", removal), "Client config updated")
	require.True(t, reachable(), "a failed re-read keeps the previous allowlist")

	store.recover()
	requireOK(t, serveSettings(r, "PUT", "/api/config", removal))
	require.False(t, reachable(), "the allowlist follows the next save")
}

// TestSettingsSaveRecordsTheRestartItNeedsWhenItsRereadFails checks the two settings routes that ask
// for a restart: a save whose re-read keeps failing still records it, since a save sent again finds
// the new values stored and no longer sees a change.
func TestSettingsSaveRecordsTheRestartItNeedsWhenItsRereadFails(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	for _, tc := range []struct{ kind, table, path, body, saved, reason string }{
		{"client", "config_client", "/api/config", `{"client_config":{"log_retention_days":7,"allowed_origins":["https://app.example.com"]}}`, "Client config updated", "Allowed origins"},
		{"proxy", "governance_config", "/api/proxy-config", `{"enabled":true,"type":"http","url":"http://10.0.0.5:3128","enable_for_api":true}`, "Proxy config updated", "Proxy configuration"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			_, r, store := settingsSaveServer(t, tc.kind, tc.table)
			store.armed.Store(true)
			requireSavedNotLoaded(t, serveSettings(r, "PUT", tc.path, tc.body), tc.saved)
			store.recover()
			restart, err := store.GetRestartRequiredConfig(context.Background())
			require.NoError(t, err)
			require.NotNil(t, restart)
			require.True(t, restart.Required)
			require.Contains(t, restart.Reason, tc.reason)
		})
	}
}

// TestSettingsSaveIsAppliedWhenARetriedRereadSucceeds checks every settings kind: a save whose first
// re-read fails and whose retry succeeds answers 200 and its record follows the save.
func TestSettingsSaveIsAppliedWhenARetriedRereadSucceeds(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	for _, tc := range []struct {
		kind, table, path, body string
		setup                   func(t *testing.T, s *BifrostHTTPServer, store configstore.ConfigStore)
		applied                 func(s *BifrostHTTPServer) bool
	}{
		{kind: "client", table: "config_client", path: "/api/config", body: `{"client_config":{"log_retention_days":9}}`,
			applied: func(s *BifrostHTTPServer) bool { return s.Config.ClientSettings().LogRetentionDays == 9 }},
		{kind: "framework", table: "framework_configs", path: "/api/config", body: `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200}}`,
			setup: func(t *testing.T, s *BifrostHTTPServer, store configstore.ConfigStore) {
				withSettingsSaveCatalog(t, s, store)
			},
			applied: func(s *BifrostHTTPServer) bool {
				return *s.Config.FrameworkSettings().Pricing.PricingSyncInterval == 7200
			}},
		{kind: "proxy", table: "governance_config", path: "/api/proxy-config", body: `{"enabled":true,"type":"http","url":"http://10.0.0.5:3128","enable_for_api":true}`,
			applied: func(s *BifrostHTTPServer) bool {
				return s.Config.GlobalProxyConfig() != nil && s.Config.GlobalProxyConfig().URL == "http://10.0.0.5:3128"
			}},
		{kind: "auth", table: "governance_config", path: "/api/config", body: `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`,
			setup: func(t *testing.T, s *BifrostHTTPServer, store configstore.ConfigStore) {
				require.NoError(t, store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("hash")}))
				require.NoError(t, s.ReloadAuthConfig(context.Background()))
			},
			applied: func(s *BifrostHTTPServer) bool { return s.Config.AuthSettings().IsEnabled }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s, r, store := settingsSaveServer(t, tc.kind, tc.table)
			if tc.setup != nil {
				tc.setup(t, s, store)
			}
			require.False(t, tc.applied(s))
			store.failOnce.Store(true)
			store.armed.Store(true)
			requireOK(t, serveSettings(r, "PUT", tc.path, tc.body))
			require.EqualValues(t, 1, store.failed.Load(), "the first re-read failed")
			require.True(t, tc.applied(s), "the record follows the save")
		})
	}
}

// flushFailingStore is a config store whose session flush always fails.
type flushFailingStore struct{ configstore.ConfigStore }

// FlushSessions fails.
func (flushFailingStore) FlushSessions(context.Context) error {
	return errors.New("connection reset by peer")
}

// TestAuthSettingsAreAppliedWhenTheSessionFlushFails checks that a saved auth change is in force
// even when the session flush that follows it fails, which the answer names.
func TestAuthSettingsAreAppliedWhenTheSessionFlushFails(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "auth", "governance_config")
	hash, err := encrypt.Hash("Current-Pass-1234!")
	require.NoError(t, err)
	require.NoError(t, store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(hash),
	}))
	require.NoError(t, s.ReloadAuthConfig(context.Background()))
	s.Config.ConfigStore = flushFailingStore{ConfigStore: store}

	ctx := serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`)
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.Contains(t, string(ctx.Response.Body()), "failed to flush existing sessions")
	require.True(t, s.Config.AuthSettings().IsEnabled, "the record follows the save")
	require.True(t, s.AuthMiddleware.IsDashboardAuthActive(), "the saved settings are enforced")
}

// saveAuth writes the auth rows and reloads them, as a settings save does.
func saveAuth(t *testing.T, s *BifrostHTTPServer, store configstore.ConfigStore, user string, enabled bool) {
	t.Helper()
	require.NoError(t, store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar(user), AdminPassword: schemas.NewSecretVar("hash"), IsEnabled: enabled,
	}))
	require.NoError(t, s.ReloadAuthConfig(context.Background()))
}

// TestAReloadWithoutAuthRowsKeepsTheAPIClosed checks that a reload that finds the auth rows deleted
// clears the record and leaves the middleware on the credentials it runs, so a request without any is
// still refused, and that rows written again reach the middleware.
func TestAReloadWithoutAuthRowsKeepsTheAPIClosed(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, _, store := settingsSaveServer(t, "auth", "governance_config")
	status := func() int {
		c := &fasthttp.RequestCtx{}
		c.Request.Header.SetMethod(fasthttp.MethodGet)
		c.Request.SetRequestURI("/api/providers")
		s.AuthMiddleware.APIMiddleware()(func(c *fasthttp.RequestCtx) { c.SetStatusCode(fasthttp.StatusOK) })(c)
		return c.Response.StatusCode()
	}
	saveAuth(t, s, store, "admin", true)
	require.Equal(t, fasthttp.StatusUnauthorized, status())

	require.NoError(t, store.DB().Delete(&configstoreTables.TableGovernanceConfig{}, "key IN ?", []string{
		configstoreTables.ConfigAdminUsernameKey, configstoreTables.ConfigAdminPasswordKey, configstoreTables.ConfigIsAuthEnabledKey,
	}).Error)
	require.NoError(t, s.ReloadAuthConfig(context.Background()))
	require.Nil(t, s.Config.AuthSettings(), "the record follows the rows")
	require.Equal(t, fasthttp.StatusUnauthorized, status(), "a request without credentials once the rows are gone")

	saveAuth(t, s, store, "successor", false)
	require.False(t, s.AuthMiddleware.IsDashboardAuthActive(), "rows that turn auth off reach the middleware")
}

// TestAReloadWithoutAuthRowsKeepsTheSetupToken checks that a reload that finds no auth rows does not use
// up the setup token, so the first admin can still be created with it.
func TestAReloadWithoutAuthRowsKeepsTheSetupToken(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, _, store := settingsSaveServer(t, "auth", "governance_config")
	var err error
	s.AuthMiddleware, err = handlers.InitAuthMiddleware(store, s.Config.ClientSettings(), nil, nil, "setup-token")
	require.NoError(t, err)
	require.NoError(t, s.ReloadAuthConfig(context.Background()))
	require.False(t, s.ValidateSetupToken("wrong"))
	require.True(t, s.ValidateSetupToken("setup-token"))

	saveAuth(t, s, store, "admin", true)
	require.True(t, s.AuthMiddleware.IsDashboardAuthActive(), "the first admin is enforced")
}

// pricingWriteFailingStore is a config store whose datasheet pricing writes fail while failing is
// set, so a pricing sync fails.
type pricingWriteFailingStore struct {
	configstore.ConfigStore
	failing *atomic.Bool
}

// UpsertModelPricesBatch fails while failing is set.
func (s pricingWriteFailingStore) UpsertModelPricesBatch(ctx context.Context, pricing []configstoreTables.TableModelPricing, tx ...*gorm.DB) error {
	if s.failing.Load() {
		return errors.New("connection reset by peer")
	}
	return s.ConfigStore.UpsertModelPricesBatch(ctx, pricing, tx...)
}

// withSettingsSaveCatalog gives s a model catalog that reads its datasheets from files, saved as the
// framework settings, and returns the switch that makes its pricing syncs fail.
func withSettingsSaveCatalog(t *testing.T, s *BifrostHTTPServer, store configstore.ConfigStore) *atomic.Bool {
	t.Helper()
	dir, disabled := t.TempDir(), int64(0)
	pricingURL, paramsURL := "file://"+filepath.Join(dir, "pricing.json"), "file://"+filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","max_output_tokens":16384}}`), 0o600))
	require.NoError(t, store.UpdateFrameworkConfig(context.Background(), &configstoreTables.TableFrameworkConfig{
		PricingURL: &pricingURL, ModelParametersURL: &paramsURL, MCPLibrarySyncInterval: &disabled, LiveModelsSyncInterval: &disabled,
	}))
	require.NoError(t, s.Config.RefreshFrameworkSettings(context.Background()))
	failing := &atomic.Bool{}
	catalog, err := modelcatalog.Init(context.Background(), s.Config.FrameworkSettings().Pricing, pricingWriteFailingStore{ConfigStore: store, failing: failing}, s.Config.LiveStore, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = catalog.Cleanup() })
	// Drain the startup notification before counting settings and manual syncs.
	catalog.SetAfterSyncHook(func(context.Context) {})
	s.Config.ModelCatalog = catalog
	return failing
}

func TestFrameworkSettingsManualPricingSyncCallback(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, _, store := settingsSaveServer(t, "", "framework_configs")
	withSettingsSaveCatalog(t, s, store)
	var manager handlers.ConfigManager = s
	require.NoError(t, manager.ForceReloadPricing(t.Context()))

	var commits [][2]bool
	record := func(pricing, params bool) {
		commits = append(commits, [2]bool{pricing, params})
	}
	require.Error(t, manager.ForceReloadPricing(t.Context(), record, record))
	require.Empty(t, commits)
	require.NoError(t, manager.ForceReloadPricing(t.Context(), record))
	require.Len(t, commits, 2)
	require.NotEqual(t, commits[0][0], commits[0][1])
	require.Equal(t, [2]bool{true, true}, commits[1])
}

func TestFrameworkSettingsManualPricingSyncWhenDisabled(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "", "framework_configs")
	unavailable := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	require.Equal(t, fasthttp.StatusInternalServerError, unavailable.Response.StatusCode())
	require.Empty(t, unavailable.UserValue(configstore.AuditChangesUserValueKey))

	withSettingsSaveCatalog(t, s, store)
	var syncs atomic.Int32
	s.Config.ModelCatalog.SetAfterSyncHook(func(context.Context) { syncs.Add(1) })

	requireOK(t, serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":0}}`))
	require.Zero(t, syncs.Load())
	for _, path := range []string{"/api/config", "/api/config?from_db=true"} {
		ctx := serveSettings(r, "GET", path, "")
		requireOK(t, ctx)
		require.Contains(t, string(ctx.Response.Body()), `"pricing_sync_interval":0`)
	}

	// Both files are valid, but this node cannot sync while its gate is closed.
	s.Config.ModelCatalog.SetShouldSyncGate(func(context.Context) bool { return false })
	skipped := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	require.Equal(t, fasthttp.StatusInternalServerError, skipped.Response.StatusCode())
	require.Contains(t, string(skipped.Response.Body()), "failed to force pricing sync")
	require.NotContains(t, string(skipped.Response.Body()), handlers.SavedNotAppliedCode)
	require.Empty(t, skipped.UserValue(configstore.AuditChangesUserValueKey))
	require.Zero(t, syncs.Load())

	s.Config.ModelCatalog.SetShouldSyncGate(nil)
	ctx := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	requireOK(t, ctx)
	require.EqualValues(t, 1, syncs.Load())
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	require.Len(t, changes, 1)
	require.Equal(t, "pricing.synced", changes[0].EventName)
	require.Zero(t, *s.Config.FrameworkSettings().Pricing.PricingSyncInterval)

	// The peer can only see a committed update when the hook tells it to reload.
	pricing := s.Config.FrameworkSettings().Pricing
	live := livestoretest.New(t)
	require.NoError(t, live.LoadAll(t.Context(), store.DB()))
	peer, err := modelcatalog.Init(t.Context(), pricing, store, live, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Cleanup() })
	var peerErr error
	var atHook []configstore.AuditChange
	s.Config.ModelCatalog.SetAfterSyncHook(func(ctx context.Context) {
		syncs.Add(1)
		changes, _ := ctx.Value(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		atHook = append(atHook[:0], changes...)
		peerErr = peer.ReloadFromDB(ctx)
	})
	pricingPath := strings.TrimPrefix(*pricing.PricingURL, "file://")
	paramsPath := strings.TrimPrefix(*pricing.ModelParametersURL, "file://")
	require.NoError(t, os.WriteFile(pricingPath, []byte(`{"new-model":{"provider":"openai","mode":"chat","input_cost_per_token":0.00001}}`), 0o600))
	require.NoError(t, os.WriteFile(paramsPath, []byte(`{"new-model":{"provider":"openai","mode":"chat","model_parameters":[{"id":"temperature"}]}}`), 0o600))
	for _, path := range []string{pricingPath, paramsPath} {
		t.Run(filepath.Base(path)+" unavailable", func(t *testing.T) {
			before := syncs.Load()
			require.NoError(t, os.Rename(path, path+".bak"))
			failed := serveSettings(r, "POST", "/api/pricing/force-sync", "")
			require.NoError(t, os.Rename(path+".bak", path))
			require.Equal(t, fasthttp.StatusInternalServerError, failed.Response.StatusCode())
			require.NotContains(t, string(failed.Response.Body()), path)
			changes, _ := failed.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
			require.Len(t, changes, 1)
			require.Equal(t, "pricing.partially_synced", changes[0].EventName)
			expected := fmt.Sprintf(`{"forced":true,"pricing_updated":%t,"model_parameters_updated":%t}`, path != pricingPath, path != paramsPath)
			require.JSONEq(t, expected, string(changes[0].After))
			require.Equal(t, before+1, syncs.Load())
			require.Len(t, atHook, 1)
			require.Equal(t, "pricing.partially_synced", atHook[0].EventName)
			require.JSONEq(t, expected, string(atHook[0].After))
			require.NoError(t, peerErr)
			if path == pricingPath {
				require.Contains(t, peer.GetSupportedParameters("new-model"), "temperature")
				require.Nil(t, peer.GetPricingEntryForModel("new-model", schemas.OpenAI))
			} else {
				require.NotNil(t, peer.GetPricingEntryForModel("new-model", schemas.OpenAI))
			}
		})
	}

	// No fresh rows means no broadcast or audit, even with a populated DB.
	require.NoError(t, os.WriteFile(pricingPath, []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(paramsPath, []byte("{}"), 0o600))
	before := syncs.Load()
	failed := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	require.Equal(t, fasthttp.StatusInternalServerError, failed.Response.StatusCode())
	require.Empty(t, failed.UserValue(configstore.AuditChangesUserValueKey))
	require.Equal(t, before, syncs.Load())
}

type observedPricingSyncStore struct {
	configstore.ConfigStore
	writes            atomic.Int32
	auditedBeforeRead atomic.Bool
}

func (s *observedPricingSyncStore) UpsertModelPricesBatch(ctx context.Context, rows []configstoreTables.TableModelPricing, tx ...*gorm.DB) error {
	s.writes.Add(1)
	return s.ConfigStore.UpsertModelPricesBatch(ctx, rows, tx...)
}

func (s *observedPricingSyncStore) GetModelPrices(ctx context.Context) ([]configstoreTables.TableModelPricing, error) {
	changes, _ := ctx.Value(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) == 1 && changes[0].EventName == "pricing.partially_synced" {
		s.auditedBeforeRead.Store(true)
	}
	return s.ConfigStore.GetModelPrices(ctx)
}

func TestFrameworkSettingsManualPricingSyncTransientRead(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "", configstoreTables.TableModelPricing{}.TableName())
	observed := &observedPricingSyncStore{ConfigStore: store}
	withSettingsSaveCatalog(t, s, observed)
	requireOK(t, serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":0}}`))
	before := observed.writes.Load()
	var atHook []configstore.AuditChange
	s.Config.ModelCatalog.SetAfterSyncHook(func(ctx context.Context) {
		changes, _ := ctx.Value(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		atHook = append(atHook, changes...)
	})
	store.failOnce.Store(true)
	store.failing.Store(true)
	ctx := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	requireOK(t, ctx)
	require.EqualValues(t, 1, store.failed.Load())
	require.Equal(t, before+1, observed.writes.Load(), "only the local read is retried")
	require.True(t, observed.auditedBeforeRead.Load())
	require.Len(t, atHook, 1)
	require.JSONEq(t, `{"forced":true,"pricing_updated":true,"model_parameters_updated":true}`, string(atHook[0].After))
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	require.Len(t, changes, 1)
	require.Equal(t, "pricing.synced", changes[0].EventName)
	require.JSONEq(t, `{"forced":true}`, string(changes[0].After))
	require.Zero(t, *s.Config.FrameworkSettings().Pricing.PricingSyncInterval)
}

func TestFrameworkSettingsManualPricingSyncReloadFailure(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "", configstoreTables.TableModelPricing{}.TableName())
	withSettingsSaveCatalog(t, s, store)
	var syncs atomic.Int32
	s.Config.ModelCatalog.SetAfterSyncHook(func(context.Context) { syncs.Add(1) })
	store.failing.Store(true)
	ctx := serveSettings(r, "POST", "/api/pricing/force-sync", "")
	requireSavedNotLoaded(t, ctx, "Pricing updated")
	require.Greater(t, store.failed.Load(), int32(1), "a persistent failure exhausts the read retries")
	require.EqualValues(t, 1, syncs.Load())
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	require.Len(t, changes, 1)
	require.Equal(t, "pricing.partially_synced", changes[0].EventName)
	require.JSONEq(t, `{"forced":true,"pricing_updated":true,"model_parameters_updated":true,"pricing_reload_failed":true}`, string(changes[0].After))
}

// TestFrameworkSettingsSaveSucceedsWhenThePricingSyncFails checks that a framework settings save is
// applied and answers 200 when the pricing sync it starts fails: the next sync retries it.
func TestFrameworkSettingsSaveSucceedsWhenThePricingSyncFails(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "", "framework_configs")
	withSettingsSaveCatalog(t, s, store).Store(true)
	var syncs atomic.Int32
	s.Config.ModelCatalog.SetAfterSyncHook(func(context.Context) { syncs.Add(1) })

	requireOK(t, serveSettings(r, "PUT", "/api/config", `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200}}`))
	require.EqualValues(t, 7200, *s.Config.FrameworkSettings().Pricing.PricingSyncInterval, "the record follows the save")
	require.EqualValues(t, 1, syncs.Load(), "peers still reload the updated model parameters")
}

// TestFrameworkSettingsSentAgainAfterAFailedRereadAreApplied checks that a framework settings save
// sent again after its re-read failed is applied, though the stored row already holds its values.
func TestFrameworkSettingsSentAgainAfterAFailedRereadAreApplied(t *testing.T) {
	silenceSettingsSaveLoggers(t)
	s, r, store := settingsSaveServer(t, "framework", "framework_configs")
	withSettingsSaveCatalog(t, s, store)
	body := `{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200}}`

	store.armed.Store(true)
	requireSavedNotLoaded(t, serveSettings(r, "PUT", "/api/config", body), "Framework config updated")
	store.recover()
	requireOK(t, serveSettings(r, "PUT", "/api/config", body))
	require.EqualValues(t, 7200, *s.Config.FrameworkSettings().Pricing.PricingSyncInterval, "the record follows the second save")
}
