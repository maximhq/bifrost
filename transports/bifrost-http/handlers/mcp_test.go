package handlers

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/providers/utils/awsauth"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// TestMain points the OAuth discovery/registration client at an unguarded
// dialer for this package: the MCP OAuth tests here register against
// loopback-bound httptest.Server instances, which the production guard in
// framework/oauth2 refuses to dial. The guard has its own coverage there.
//
// It also installs the handlers and lib loggers before any test runs. Production sets
// them at startup, and code such as the WebSocket panic recovery logs through
// them unconditionally, so a test that reaches that code must not depend on an
// earlier test in the run having set them.
func TestMain(m *testing.M) {
	oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	os.Exit(m.Run())
}

// newTestProviderLiveStore returns a new, empty live store closed when the test ends.
var newTestProviderLiveStore = livestoretest.New

// newTestOAuthProvider returns an OAuth provider over store with its caches in a live store of its
// own.
func newTestOAuthProvider(t testing.TB, store configstore.ConfigStore, logger schemas.Logger) *oauth2.OAuth2Provider {
	t.Helper()
	p, err := oauth2.NewOAuth2Provider(store, newTestProviderLiveStore(t), logger)
	if err != nil {
		t.Fatalf("oauth provider: %v", err)
	}
	return p
}

// newTestHeadersProvider returns a header credential provider over store with its cache in a live
// store of its own.
func newTestHeadersProvider(t testing.TB, store configstore.ConfigStore, logger schemas.Logger) *mcp_headers.Provider {
	t.Helper()
	p, err := mcp_headers.NewProvider(store, newTestProviderLiveStore(t), logger)
	if err != nil {
		t.Fatalf("headers provider: %v", err)
	}
	return p
}

// newTestPerUserDiscovery returns a per-user discovery store over store, with a live store of its
// own loaded from store's database, as a process loads it at boot.
func newTestPerUserDiscovery(t testing.TB, store configstore.ConfigStore, logger schemas.Logger) *mcpdiscovery.PerUserStore {
	t.Helper()
	live := newTestProviderLiveStore(t)
	s, err := mcpdiscovery.NewPerUserStore(store, live, logger)
	if err != nil {
		t.Fatalf("per-user discovery store: %v", err)
	}
	if store != nil {
		if err := live.LoadAll(context.Background(), store.DB()); err != nil {
			t.Fatalf("load the live store: %v", err)
		}
	}
	return s
}

// =============================================================================
// POST /api/mcp/client/{id}/reregister and /reauthorize, driven through
// startMCPClientReauthorization against a real sqlite store, a real
// OAuth2Provider, and a fake RFC 7591 authorization server. Only the two
// collaborators whose calls are under test (the credential cache and the MCP
// manager) are fakes.
// =============================================================================

// reregisterAuthServer is the registration half of an authorization server,
// with the two answers the handler has to tell apart scripted in.
type reregisterAuthServer struct {
	mu            sync.Mutex
	registrations int
	refuseWith    int    // when non-zero, /register answers with this status
	reissue       string // when set, /register hands back this client_id
	server        *httptest.Server
}

func newReregisterAuthServer(t *testing.T) *reregisterAuthServer {
	t.Helper()
	as := &reregisterAuthServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		as.mu.Lock()
		if as.refuseWith != 0 {
			status := as.refuseWith
			as.mu.Unlock()
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client_metadata"})
			return
		}
		as.registrations++
		clientID := as.reissue
		if clientID == "" {
			clientID = fmt.Sprintf("dyn-client-%d", as.registrations)
		}
		as.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": clientID})
	})
	as.server = httptest.NewServer(mux)
	t.Cleanup(as.server.Close)
	return as
}

func (as *reregisterAuthServer) set(refuseWith int, reissue string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.refuseWith, as.reissue = refuseWith, reissue
}

func (as *reregisterAuthServer) registrationCount() int {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.registrations
}

// recordingCredentialCache embeds the interface so any eviction other than the
// one under test panics rather than passing unnoticed.
type recordingCredentialCache struct {
	MCPManager
	evictedClients          []string
	evictedDiscoveryClients []string
}

func (c *recordingCredentialCache) EvictOauthTokenCacheByMCPClient(_ context.Context, mcpClientID string) {
	c.evictedClients = append(c.evictedClients, mcpClientID)
}

func (c *recordingCredentialCache) EvictMCPPerUserDiscoveryCacheByMCPClient(_ context.Context, mcpClientID string) {
	c.evictedDiscoveryClients = append(c.evictedDiscoveryClients, mcpClientID)
}

// recordingMCPManager embeds the interface for the same reason.
type recordingMCPManager struct {
	MCPManager
	config        *lib.Config // the handler's config, whose live store a client row reload refreshes
	closedClients []string
}

// ReloadMCPClient re-reads the client's row into the handler's live store, as the server does.
func (m *recordingMCPManager) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	return lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}, opts...)
}

func (m *recordingMCPManager) CloseAndMarkNeedsReauth(_ context.Context, id string) error {
	m.closedClients = append(m.closedClients, id)
	return nil
}

// flowFailingStore is the real store with one failure scripted in: the flow row
// the consent step needs cannot be written. Everything before it, the rotation
// included, goes through to sqlite and commits for real.
type flowFailingStore struct {
	configstore.ConfigStore
	failFlowCreate bool
}

func (s *flowFailingStore) CreateOauthUserSession(ctx context.Context, session *configtables.TableMCPOauthFlow) error {
	if s.failFlowCreate {
		return errors.New("database is locked")
	}
	return s.ConfigStore.CreateOauthUserSession(ctx, session)
}

const reregisterMCPClientID = "mcp-grafana"

type reregisterFixture struct {
	handler            *MCPHandler
	store              *flowFailingStore
	as                 *reregisterAuthServer
	cache              *recordingCredentialCache
	manager            *recordingMCPManager
	oauthConfigID      string
	registeredClientID string
	lastCtx            *fasthttp.RequestCtx // the request the last call ran, for audit assertions
}

// newReregisterFixture bootstraps a shared-OAuth MCP client whose client_id was
// issued through dynamic registration, which is the only kind of client the
// reregister route has anything to do for.
func newReregisterFixture(t *testing.T) *reregisterFixture {
	t.Helper()
	SetLogger(&mockLogger{})
	ctx := context.Background()

	as := newReregisterAuthServer(t)
	store := &flowFailingStore{ConfigStore: newRealOAuth2Store(t)}
	provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))

	initiation, err := provider.InitiateOAuthFlow(ctx, &schemas.OAuth2Config{
		AuthorizeURL:    as.server.URL + "/authorize",
		TokenURL:        as.server.URL + "/token",
		RegistrationURL: bifrost.Ptr(as.server.URL + "/register"),
		RedirectURI:     "http://localhost:8080/api/oauth/callback",
		ServerURL:       as.server.URL,
		Scopes:          []string{"openid"},
	})
	require.NoError(t, err)
	require.Equal(t, 1, as.registrationCount(), "bootstrap must dynamically register exactly one client")

	bootstrapped, err := store.GetOauthConfigByID(ctx, initiation.OauthConfigID)
	require.NoError(t, err)
	require.NotNil(t, bootstrapped)

	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               reregisterMCPClientID,
		Name:             "grafana",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(as.server.URL + "/mcp"),
		AuthType:         schemas.MCPAuthTypeOauth,
		OauthConfigID:    bifrost.Ptr(initiation.OauthConfigID),
	}, nil))

	cache := &recordingCredentialCache{}
	cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: &configstore.ClientConfig{}})
	manager := &recordingMCPManager{config: cfg}
	return &reregisterFixture{
		handler:            &MCPHandler{store: cfg, manager: withEvictions(manager, cache), governanceManager: pricingOverrideTestGovernanceManager{}},
		store:              store,
		as:                 as,
		cache:              cache,
		manager:            manager,
		oauthConfigID:      initiation.OauthConfigID,
		registeredClientID: bootstrapped.GetResolvedClientID(),
	}
}

// call runs one of the two routes and returns the status and decoded body.
func (f *reregisterFixture) call(t *testing.T, route func(*fasthttp.RequestCtx)) (int, map[string]any, string) {
	t.Helper()
	return f.callWithBody(t, route, "")
}

// callWithBody is call with a JSON request body.
func (f *reregisterFixture) callWithBody(t *testing.T, route func(*fasthttp.RequestCtx), requestBody string) (int, map[string]any, string) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetHost("bifrost.example.com")
	req.SetBodyString(requestBody)
	ctx := initCtx(&req)
	ctx.SetUserValue("id", reregisterMCPClientID)

	route(ctx)
	f.lastCtx = ctx

	raw := string(ctx.Response.Body())
	var body map[string]any
	_ = json.Unmarshal(ctx.Response.Body(), &body)
	return ctx.Response.StatusCode(), body, raw
}

func (f *reregisterFixture) storedClientID(t *testing.T) string {
	t.Helper()
	row, err := f.store.GetOauthConfigByID(context.Background(), f.oauthConfigID)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row.GetResolvedClientID()
}

// TestReregisterMCPClient_InvalidatesInMemoryStateWhenItRotates pins that a
// rotation through this route leaves nothing in memory still serving the
// credentials it just invalidated.
//
// RotateMCPOAuthConfig cascades every bound token to needs_reauth in the
// database, but two things outlive that: the OAuth provider's token cache, which
// GetUserAccessTokenByMode answers from before it ever reads a row, and a
// shared client's live connection, which has the old bearer baked into its
// transport. The update-client route has always dropped both after rotating;
// this route rotates through the same store call and has to as well. Eviction
// goes through the handler's cache manager rather than the provider directly
// because a clustered deployment overrides it to notify peers.
func TestReregisterMCPClient_InvalidatesInMemoryStateWhenItRotates(t *testing.T) {
	f := newReregisterFixture(t)

	status, body, raw := f.call(t, f.handler.reregisterMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)
	require.NotEqual(t, f.registeredClientID, body["registered_client_id"], "fixture check: a replacement was issued")

	assert.Equal(t, []string{reregisterMCPClientID}, f.cache.evictedClients,
		"cached tokens issued under the replaced client must be evicted, or they keep being served over a needs_reauth row")
	assert.Equal(t, []string{reregisterMCPClientID}, f.manager.closedClients,
		"the live connection still carries the replaced client's bearer and must be closed")
}

// TestReregisterMCPClient_DropsCallersDiscoveriesWhenItRotates: for a client
// that keeps a discovery per caller, the rotation's needs_reauth cascade deletes
// every caller's discovery too, and every node drops its cached copies.
func TestReregisterMCPClient_DropsCallersDiscoveriesWhenItRotates(t *testing.T) {
	f := newReregisterFixture(t)
	ctx := context.Background()
	row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
	require.NoError(t, err)
	row.PerUserDiscovery = schemas.Ptr(true)
	require.NoError(t, f.store.UpdateMCPClientConfig(ctx, reregisterMCPClientID, row))
	seedDiscovery(t, f.store, schemas.MCPAuthModeUser, "alice", reregisterMCPClientID)

	status, _, raw := f.call(t, f.handler.reregisterMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)

	assert.Nil(t, storedDiscovery(f.store, schemas.MCPAuthModeUser, "alice", reregisterMCPClientID))
	assert.Equal(t, []string{reregisterMCPClientID}, f.cache.evictedDiscoveryClients)
}

// TestReregisterMCPClient_LeavesInMemoryStateAloneWhenNothingRotated is the
// other side of the gate: a provider that hands back the registration it
// already holds invalidated nothing, so there is nothing to tear down, and
// closing a working connection over it would be self-inflicted.
func TestReregisterMCPClient_LeavesInMemoryStateAloneWhenNothingRotated(t *testing.T) {
	f := newReregisterFixture(t)
	f.as.set(0, f.registeredClientID)

	status, body, raw := f.call(t, f.handler.reregisterMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)
	require.Equal(t, f.registeredClientID, body["registered_client_id"], "fixture check: the provider re-issued the same client")

	assert.Empty(t, f.cache.evictedClients)
	assert.Empty(t, f.manager.closedClients)
}

// TestReauthorizeMCPClient_NeverInvalidatesInMemoryState keeps the new
// invalidation on its own side of the route split: plain reauthorize rotates
// nothing and must not start behaving as though it had.
func TestReauthorizeMCPClient_NeverInvalidatesInMemoryState(t *testing.T) {
	f := newReregisterFixture(t)

	status, _, raw := f.call(t, f.handler.reauthorizeMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)

	assert.Equal(t, 1, f.as.registrationCount(), "plain reauthorize must not register anything")
	assert.Empty(t, f.cache.evictedClients)
	assert.Empty(t, f.manager.closedClients)
}

// TestReregisterMCPClient_ReportsACommittedRotationWhenConsentSetupFails pins
// what the caller is told when the route half-succeeds.
//
// Registration and rotation commit before the consent flow is opened, and the
// upstream registration cannot be rolled back, so a failure opening the flow
// leaves the replacement client installed. A bare "failed to initiate
// reauthorization" reads as "nothing happened, try again", and trying again
// registers yet another client. The response has to say the rotation is done,
// name both ids, and point at the route that finishes the job without
// registering anything.
func TestReregisterMCPClient_ReportsACommittedRotationWhenConsentSetupFails(t *testing.T) {
	f := newReregisterFixture(t)
	f.store.failFlowCreate = true

	status, _, raw := f.call(t, f.handler.reregisterMCPClient)

	replacement := f.storedClientID(t)
	require.NotEqual(t, f.registeredClientID, replacement, "fixture check: the rotation committed before the failure")

	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Contains(t, raw, replacement, "must name the client_id that is now installed")
	assert.Contains(t, raw, f.registeredClientID, "must name the client_id it replaced")
	assert.Contains(t, raw, "reauthorize", "must point at the route that completes consent without registering another client")
	assert.Contains(t, raw, "database is locked", "must still carry the underlying cause")

	assert.Equal(t, []string{reregisterMCPClientID}, f.cache.evictedClients,
		"the rotation committed, so its invalidation must have run regardless of what failed after it")
}

func TestReregisterMCPClient_AuditsCommittedRotationWhenConsentSetupFails(t *testing.T) {
	f := newReregisterFixture(t)
	f.store.failFlowCreate = true

	f.call(t, f.handler.reregisterMCPClient)

	change := requireSingleAuditChange(t, f.lastCtx, "mcp_client.reregistered")
	assert.Equal(t, reregisterMCPClientID, change.TargetID)
}

// TestReauthorizeMCPClient_ConsentSetupFailure_ClaimsNoRotation is the
// counterpart: with nothing committed there is nothing to report, and the
// plain failure message stays what it was.
func TestReauthorizeMCPClient_ConsentSetupFailure_ClaimsNoRotation(t *testing.T) {
	f := newReregisterFixture(t)
	f.store.failFlowCreate = true

	status, _, raw := f.call(t, f.handler.reauthorizeMCPClient)

	assert.Equal(t, fasthttp.StatusInternalServerError, status)
	assert.Contains(t, raw, "Failed to initiate reauthorization")
	assert.NotContains(t, raw, "registered")
}

// TestReregisterMCPClient_StatusSaysWhoseProblemItIs pins the status each
// registration failure is reported under. 400 tells the caller its request can
// be changed to succeed, which is true of exactly two failures: there is no
// registration endpoint to ask (set one, or reauthorize instead), and the
// provider understood the request and refused it. A provider outage is neither,
// and reporting it as the caller's mistake sends them to fix a request that was
// never wrong.
func TestReregisterMCPClient_StatusSaysWhoseProblemItIs(t *testing.T) {
	t.Run("no registration endpoint is the caller's to fix", func(t *testing.T) {
		f := newReregisterFixture(t)
		ctx := context.Background()
		row, err := f.store.GetOauthConfigByID(ctx, f.oauthConfigID)
		require.NoError(t, err)
		row.RegistrationURL = nil
		require.NoError(t, f.store.UpdateOauthConfig(ctx, row))

		status, _, raw := f.call(t, f.handler.reregisterMCPClient)
		assert.Equal(t, fasthttp.StatusBadRequest, status, raw)
		assert.Contains(t, raw, "registration endpoint")
	})

	t.Run("a provider refusal is the caller's to fix", func(t *testing.T) {
		f := newReregisterFixture(t)
		f.as.set(http.StatusForbidden, "")

		status, _, raw := f.call(t, f.handler.reregisterMCPClient)
		assert.Equal(t, fasthttp.StatusBadRequest, status, raw)
		assert.Contains(t, raw, "status 403")
	})

	t.Run("a provider outage is not", func(t *testing.T) {
		f := newReregisterFixture(t)
		f.as.set(http.StatusServiceUnavailable, "")

		status, _, raw := f.call(t, f.handler.reregisterMCPClient)
		assert.Equal(t, fasthttp.StatusInternalServerError, status, raw)
		assert.Contains(t, raw, "status 503")
		assert.Equal(t, f.registeredClientID, f.storedClientID(t), "a failed attempt must leave the stored client alone")
		assert.Empty(t, f.cache.evictedClients, "nothing rotated, so nothing may be invalidated")
	})
}

// =============================================================================
// POST /api/mcp/client with auth_type oauth against an OAuth-protected MCP
// server on loopback, with the production OAuth dialer.
// =============================================================================

// newLoopbackOAuthMCPServer serves the RFC 8414 discovery document and RFC 7591
// registration an OAuth-protected MCP server on the operator's own host
// exposes (the shape of examples/mcps/oauth-demo-server).
func newLoopbackOAuthMCPServer(t *testing.T) *httptest.Server {
	server, _ := newLoopbackOAuthMCPServerWithCIMD(t, false)
	return server
}

// newLoopbackOAuthMCPServerWithCIMD is newLoopbackOAuthMCPServer, optionally advertising
// Client ID Metadata Document support. It counts requests to its OAuth endpoints.
func newLoopbackOAuthMCPServerWithCIMD(t *testing.T, supportsCIMD bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var oauthRequests atomic.Int32
	mux := http.NewServeMux()
	var server *httptest.Server
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		oauthRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                server.URL,
			"authorization_endpoint":                server.URL + "/authorize",
			"token_endpoint":                        server.URL + "/token",
			"registration_endpoint":                 server.URL + "/register",
			"client_id_metadata_document_supported": supportsCIMD,
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		oauthRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "loopback-client"})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &oauthRequests
}

// TestAddMCPClient_OAuthOnLoopbackFollowsPrivateAllowlist pins the fix for MCP
// OAuth servers on localhost: once the OAuth chain was put behind the
// public-only dialer, an authenticated admin could not add one at all. With
// the server's host on mcp_oauth_private_allowlist the admin's registration
// discovers, registers and returns an authorize URL; without it the chain is
// still refused, and a caller with auth bypassed is refused regardless.
func TestAddMCPClient_OAuthOnLoopbackFollowsPrivateAllowlist(t *testing.T) {
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})

	for _, tc := range []struct {
		name         string
		authType     string
		allow        []string
		authBypassed bool
		wantStatus   int
		wantBody     string
	}{
		{name: "authenticated, loopback allowlisted", allow: []string{"127.0.0.1"}, wantStatus: fasthttp.StatusOK, wantBody: "authorize_url"},
		{name: "authenticated, no allowlist", wantStatus: fasthttp.StatusBadRequest, wantBody: "blocked connection to non-public address"},
		{name: "authenticated, no allowlist, per-user OAuth", authType: "per_user_oauth", wantStatus: fasthttp.StatusBadRequest, wantBody: "blocked connection to non-public address"},
		{name: "auth bypassed, loopback allowlisted", allow: []string{"127.0.0.1"}, authBypassed: true, wantStatus: fasthttp.StatusForbidden, wantBody: privateMCPTargetRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(tc.allow))
			server := newLoopbackOAuthMCPServer(t)
			store := newRealOAuth2Store(t)
			provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: &configstore.ClientConfig{}})
			h := &MCPHandler{store: cfg, manager: failingMCPManager{}, oauthHandler: newMCPOAuthHandler(t, provider, cfg), governanceManager: pricingOverrideTestGovernanceManager{}}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.Header.SetHost("bifrost.example.com")
			authType := tc.authType
			if authType == "" {
				authType = "oauth"
			}
			req.SetBodyString(`{"name":"local_oauth","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + authType + `","oauth_config":{}}`)
			ctx := initCtx(&req)
			if tc.authBypassed {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}
			h.addMCPClient(ctx)

			body := string(ctx.Response.Body())
			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), body)
			assert.Contains(t, body, tc.wantBody)
		})
	}
}

// TestAddMCPClient_RecordsAnAllowedReturnURL: creating an OAuth client stores a
// return_url whose origin is on mcp_oauth_return_url_allowlist on the bootstrap
// flow, for both OAuth auth types, and refuses any other before the
// authorization server is contacted.
func TestAddMCPClient_RecordsAnAllowedReturnURL(t *testing.T) {
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})
	require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))

	for _, authType := range []string{"oauth", "per_user_oauth"} {
		t.Run(authType, func(t *testing.T) {
			SetLogger(&mockLogger{})
			server, oauthRequests := newLoopbackOAuthMCPServerWithCIMD(t, false)
			store := newRealOAuth2Store(t)
			provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			cfg := libtest.FromStore(t, libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: &configstore.ClientConfig{}}))
			h := &MCPHandler{store: cfg, manager: failingMCPManager{}, oauthHandler: newMCPOAuthHandler(t, provider, cfg), governanceManager: pricingOverrideTestGovernanceManager{}}
			add := func(returnURL string) (int, map[string]any, string) {
				var req fasthttp.Request
				req.Header.SetMethod(fasthttp.MethodPost)
				req.Header.SetContentType("application/json")
				req.Header.SetHost("bifrost.example.com")
				req.SetBodyString(`{"name":"local_oauth","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + authType + `","oauth_config":{},"return_url":"` + returnURL + `"}`)
				ctx := initCtx(&req)
				h.addMCPClient(ctx)
				var body map[string]any
				_ = json.Unmarshal(ctx.Response.Body(), &body)
				return ctx.Response.StatusCode(), body, string(ctx.Response.Body())
			}

			status, _, raw := add("https://app.example.com/mcp/done")
			require.Equal(t, fasthttp.StatusBadRequest, status, raw)
			assert.Contains(t, raw, "mcp_oauth_return_url_allowlist")
			assert.Zero(t, oauthRequests.Load(), "a refused return_url contacts no authorization server")

			libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
				cc.MCPOAuthReturnURLAllowlist = []string{"https://app.example.com"}
			})
			status, body, raw := add("https://app.example.com/mcp/done")
			require.Equal(t, fasthttp.StatusOK, status, raw)
			var flows []configtables.TableMCPOauthFlow
			require.NoError(t, store.DB().Where("oauth_config_id = ?", body["oauth_config_id"]).Find(&flows).Error)
			require.Len(t, flows, 1, raw)
			assert.Equal(t, "https://app.example.com/mcp/done", flows[0].ReturnURL)
		})
	}
}

// Across the shared and per-user auth types, OAuth ones present Bifrost's Client ID Metadata
// Document as client_id when the upstream supports it (no dynamic registration), and header ones
// never contact the authorization server.
func TestAddMCPClient_OAuthUsesClientIDMetadataDocument(t *testing.T) {
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})
	require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
	const documentURL = "https://bifrost.example.com/api/oauth/client-metadata.json"
	const hostedURL = "https://public.example.com/bifrost/client.json"

	const toggle = `,"oauth_config":{"use_client_metadata_document":true}`
	for _, tc := range []struct {
		authType   string
		extra      string // extra request fields
		hosted     string // mcp_client_metadata_url
		local      bool   // Bifrost on http://localhost:8080 with no external URL, whose own document cannot be fetched
		wantStatus int    // header types stop at the stub manager's connect
		wantCIMD   bool
	}{
		{authType: "oauth", extra: `,"oauth_config":{}`, wantStatus: fasthttp.StatusOK, wantCIMD: true},
		{authType: "oauth", extra: `,"oauth_config":{}`, hosted: hostedURL, wantStatus: fasthttp.StatusOK, wantCIMD: true},
		// A hosted copy is what lets a local Bifrost use the toggle at all.
		{authType: "oauth", extra: toggle, local: true, wantStatus: fasthttp.StatusBadRequest},
		{authType: "oauth", extra: toggle, hosted: hostedURL, local: true, wantStatus: fasthttp.StatusOK, wantCIMD: true},
		{authType: "per_user_oauth", extra: `,"oauth_config":{}`, wantStatus: fasthttp.StatusOK, wantCIMD: true},
		{authType: "headers", extra: `,"headers":{"Authorization":"Bearer shared"}`, wantStatus: fasthttp.StatusUnprocessableEntity},
		{authType: "per_user_headers", extra: `,"per_user_header_keys":["Authorization"],"user_headers":{"Authorization":"Bearer sample"}`, wantStatus: fasthttp.StatusUnprocessableEntity},
	} {
		t.Run(fmt.Sprintf("%s/hosted=%s/local=%v", tc.authType, tc.hosted, tc.local), func(t *testing.T) {
			SetLogger(&mockLogger{})
			server, oauthRequests := newLoopbackOAuthMCPServerWithCIMD(t, true)
			store := newRealOAuth2Store(t)
			provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			base, host := "https://bifrost.example.com", "bifrost.example.com"
			if tc.local {
				base, host = "http://localhost:8080", "localhost:8080"
			}
			clientConfig := &configstore.ClientConfig{MCPClientMetadataURL: schemas.NewSecretVar(tc.hosted)}
			if !tc.local {
				clientConfig.MCPExternalClientURL = schemas.NewSecretVar(base)
			}
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: clientConfig})
			h := &MCPHandler{store: cfg, manager: failingMCPManager{}, oauthHandler: newMCPOAuthHandler(t, provider, cfg), governanceManager: pricingOverrideTestGovernanceManager{}}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.Header.SetHost(host)
			req.SetBodyString(`{"name":"cimd_` + tc.authType + `","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + tc.authType + `"` + tc.extra + `}`)
			ctx := initCtx(&req)
			h.addMCPClient(ctx)

			body := string(ctx.Response.Body())
			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), body)
			if tc.local && !tc.wantCIMD {
				assert.Contains(t, body, "public HTTPS address", "the toggle is refused without a fetchable document")
				return
			}
			if !tc.wantCIMD {
				assert.Contains(t, body, "manager must not be reached", "reaches the connection step")
				assert.NotContains(t, body, "authorize_url")
				assert.Zero(t, oauthRequests.Load(), "header auth never contacts the authorization server")
				return
			}
			var resp struct {
				AuthorizeURL string `json:"authorize_url"`
			}
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			authorize, err := url.Parse(resp.AuthorizeURL)
			require.NoError(t, err)
			wantClientID := documentURL
			if tc.hosted != "" {
				wantClientID = tc.hosted
			}
			assert.Equal(t, wantClientID, authorize.Query().Get("client_id"))
			assert.Equal(t, base+"/api/oauth/callback", authorize.Query().Get("redirect_uri"), "the callback stays on Bifrost's base")
			assert.Equal(t, int32(1), oauthRequests.Load(), "metadata fetched once, no dynamic registration")
		})
	}
}

// removeRecordingMCPManager records RemoveMCPClient calls; any other manager call panics.
type removeRecordingMCPManager struct {
	MCPManager
	removed []string
}

// RemoveMCPClient records the removal.
func (m *removeRecordingMCPManager) RemoveMCPClient(_ context.Context, id string) error {
	m.removed = append(m.removed, id)
	return nil
}

// TestDeleteMCPClient_UnknownIDIsNotFound pins that deleting an MCP client id with
// no row answers 404 and leaves the runtime manager untouched, while a known id is
// still removed from both the store and the manager.
func TestDeleteMCPClient_UnknownIDIsNotFound(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	manager := &removeRecordingMCPManager{}
	h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t), ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
	del := func(id string) (int, string) {
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodDelete)
		ctx := initCtx(&req)
		ctx.SetUserValue("id", id)
		h.deleteMCPClient(ctx)
		return ctx.Response.StatusCode(), string(ctx.Response.Body())
	}

	status, body := del("3f8e2a1c-0000-4000-8000-000000000000")
	assert.Equal(t, fasthttp.StatusNotFound, status, body)
	assert.Contains(t, body, "not found")
	assert.Empty(t, manager.removed, "an unknown id must not reach the runtime manager")

	require.NoError(t, store.CreateMCPClientConfig(context.Background(), &schemas.MCPClientConfig{
		ID:               "mcp-delete-known",
		Name:             "delete_known",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
	}, nil))
	status, body = del("mcp-delete-known")
	assert.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, []string{"mcp-delete-known"}, manager.removed)
	_, err := store.GetMCPClientByID(context.Background(), "mcp-delete-known")
	assert.ErrorIs(t, err, configstore.ErrNotFound)
}

// TestDeleteMCPClient_MakesOneRemovalAndNoKeyReloadOfItsOwn pins that deleting a client cascades over
// the virtual keys' grants of it in the store and makes one removal call and no key reload of its
// own: the removal re-reads the keys that granted the client through the live store's links
// (TestDeleteRoutesFollowTheDeleteRule checks the re-read), so no key keeps a grant that would apply
// again to a client created later under the same client_id.
func TestDeleteMCPClient_MakesOneRemovalAndNoKeyReloadOfItsOwn(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := newRealOAuth2Store(t)
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "mcp-delete-granted",
		Name:             "delete_granted",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
	}, nil))
	row, err := store.GetMCPClientByID(ctx, "mcp-delete-granted")
	require.NoError(t, err)
	active := true
	for _, id := range []string{"vk-grant-a", "vk-grant-b", "vk-no-grant"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &configtables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: &active}))
	}
	for _, id := range []string{"vk-grant-a", "vk-grant-b"} {
		require.NoError(t, store.CreateVirtualKeyMCPConfig(ctx, &configtables.TableVirtualKeyMCPConfig{VirtualKeyID: id, MCPClientID: row.ID, ToolsToExecute: []string{"*"}}))
	}

	governance := &reloadCountingGovernanceManager{}
	manager := &removeRecordingMCPManager{}
	h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t), ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: manager, governanceManager: governance}
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodDelete)
	reqCtx := initCtx(&req)
	reqCtx.SetUserValue("id", "mcp-delete-granted")
	h.deleteMCPClient(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))

	assert.Equal(t, []string{"mcp-delete-granted"}, manager.removed, "one removal call")
	assert.Empty(t, governance.reloadedBatches, "no separate key reload")
	assert.Empty(t, governance.reloaded, "no separate key reload")
	remaining, err := store.GetVirtualKeyMCPConfigsByMCPClientID(ctx, row.ID)
	require.NoError(t, err)
	assert.Empty(t, remaining, "the grants are gone from the store, so the re-read drops them from memory")
}

// TestUpdateMCPClient_VKConfigsReloadTheAffectedKeysOnce pins that an update with vk_configs reloads
// every key it affects (those granting the client before and those granting it after) in one batch,
// after the assignments are saved, and answers from that batch alone. It used to reload the keys
// already assigned first and then the whole set again, keeping the first batch's error, so an update
// whose full reload succeeded could still answer 500.
func TestUpdateMCPClient_VKConfigsReloadTheAffectedKeysOnce(t *testing.T) {
	ctx := context.Background()
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, existing.ID)
	require.NoError(t, err)
	active := true
	for _, id := range []string{"vk-keep", "vk-drop", "vk-add"} {
		require.NoError(t, h.store.ConfigStore.CreateVirtualKey(ctx, &configtables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: &active}))
	}
	for _, id := range []string{"vk-keep", "vk-drop"} {
		require.NoError(t, h.store.ConfigStore.CreateVirtualKeyMCPConfig(ctx, &configtables.TableVirtualKeyMCPConfig{VirtualKeyID: id, MCPClientID: row.ID, ToolsToExecute: []string{"*"}}))
	}
	governance := &reloadCountingGovernanceManager{}
	h.governanceManager = governance
	h.manager = withEvictions(h.manager, &evictionLog{})

	update := `{"name":"petstore_renamed","vk_configs":[{"virtual_key_id":"vk-keep","tools_to_execute":["*"]},{"virtual_key_id":"vk-add","tools_to_execute":["listPets"]}]}`
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, update, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Equal(t, [][]string{{"vk-add", "vk-drop", "vk-keep"}}, governance.reloadedBatches, "one batch, holding every key the update affects")
	assert.Empty(t, governance.reloaded, "no per-key reloads")
	granting, err := h.store.ConfigStore.GetVirtualKeyMCPConfigsByMCPClientID(ctx, row.ID)
	require.NoError(t, err)
	var grantingIDs []string
	for _, g := range granting {
		grantingIDs = append(grantingIDs, g.VirtualKeyID)
	}
	sort.Strings(grantingIDs)
	assert.Equal(t, []string{"vk-add", "vk-keep"}, grantingIDs, "the assignments were saved before the reload")

	// A batch that fails still answers 500: the update is saved but the keys are stale.
	governance.batchErr = errors.New("database unreachable")
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"vk_configs":[{"virtual_key_id":"vk-keep","tools_to_execute":["*"]}]}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusInternalServerError, status, respBody)
	assert.Contains(t, respBody, "failed to reload in-memory state")

	// When the assignments cannot be saved, no key reloads: the transaction left every assignment
	// as it was, and a key's record holds nothing of the client's own row.
	governance.batchErr, governance.reloadedBatches = nil, nil
	h.store.ConfigStore = vkAssignmentFailingStore{h.store.ConfigStore}
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"vk_configs":[{"virtual_key_id":"vk-keep","tools_to_execute":["*"]},{"virtual_key_id":"vk-drop","tools_to_execute":["*"]}]}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusInternalServerError, status, respBody)
	assert.Contains(t, respBody, "VK assignment update failed")
	assert.Empty(t, governance.reloadedBatches, "no key reloads")
	assert.Empty(t, governance.reloaded, "no key reloads")
}

// TestUpdateMCPClient_ARenameReloadsNoKey pins that an update without vk_configs reloads none of
// the keys granting the client: a key's record holds the client's ID, not its name, and a permit
// names the client from the MCP clients the live store holds.
func TestUpdateMCPClient_ARenameReloadsNoKey(t *testing.T) {
	ctx := context.Background()
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, existing.ID)
	require.NoError(t, err)
	active := true
	for _, id := range []string{"vk-a", "vk-b"} {
		require.NoError(t, h.store.ConfigStore.CreateVirtualKey(ctx, &configtables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: &active}))
		require.NoError(t, h.store.ConfigStore.CreateVirtualKeyMCPConfig(ctx, &configtables.TableVirtualKeyMCPConfig{VirtualKeyID: id, MCPClientID: row.ID, ToolsToExecute: []string{"*"}}))
	}
	governance := &reloadCountingGovernanceManager{}
	h.governanceManager = governance
	h.manager = withEvictions(h.manager, &evictionLog{})

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"petstore_renamed"}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Empty(t, governance.reloadedBatches, "no key reloads")
	assert.Empty(t, governance.reloaded, "no key reloads")
}

// vkAssignmentFailingStore is a config store that cannot create a virtual key's MCP assignment.
type vkAssignmentFailingStore struct{ configstore.ConfigStore }

// CreateVirtualKeyMCPConfig always fails.
func (vkAssignmentFailingStore) CreateVirtualKeyMCPConfig(context.Context, *configtables.TableVirtualKeyMCPConfig, ...*gorm.DB) error {
	return errors.New("database unavailable")
}

// savedNotLoadedError is what a manager returns for a write whose row is saved but whose
// in-memory refresh failed.
func savedNotLoadedError() error {
	return &lib.SavedNotAppliedError{Err: errors.New("database unreachable")}
}

// credentialsNotLoadedManager applies every update, but reports the row behind a credential update
// as saved and not loaded into memory.
type credentialsNotLoadedManager struct {
	*openAPIRecordingManager
}

// ReloadMCPClientCredentials records the call and reports the saved row as not loaded.
func (m credentialsNotLoadedManager) ReloadMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	_ = m.openAPIRecordingManager.ReloadMCPClientCredentials(ctx, id, opts...)
	return savedNotLoadedError()
}

// TestUpdateMCPClient_SavedButNotLoadedStillAppliesTheRestOfTheUpdate checks that an update whose
// client row is saved but not loaded into memory, by the client update or by the credential update
// after it, still saves the virtual key assignments the request sent and reloads those keys, then
// answers the saved-but-not-loaded 500 with the update recorded once.
func TestUpdateMCPClient_SavedButNotLoadedStillAppliesTheRestOfTheUpdate(t *testing.T) {
	for _, step := range []string{"client update", "credential update"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			h, mgr := newOpenAPITestHandler(t)
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
				`{"name":"notes","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers","headers":{"X-Api-Key":"old"}}`, "", false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			require.Len(t, mgr.added, 1)
			id := mgr.added[0].ID
			loadMCPClient(t, h, id)
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
			require.NoError(t, err)
			active := true
			require.NoError(t, h.store.ConfigStore.CreateVirtualKey(ctx, &configtables.TableVirtualKey{ID: "vk-add", Name: "vk-add", Value: *schemas.NewSecretVar("sk-bf-vk-add"), IsActive: &active}))
			governance := &reloadCountingGovernanceManager{}
			h.governanceManager = governance

			body := `{"vk_configs":[{"virtual_key_id":"vk-add","tools_to_execute":["*"]}]}`
			if step == "client update" {
				mgr.updateErr = savedNotLoadedError()
				h.manager = withEvictions(mgr, &evictionLog{})
			} else {
				body = `{"headers":{"X-Api-Key":"new"},"vk_configs":[{"virtual_key_id":"vk-add","tools_to_execute":["*"]}]}`
				h.manager = withEvictions(credentialsNotLoadedManager{mgr}, &evictionLog{})
			}
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPut)
			req.Header.SetContentType("application/json")
			req.SetBodyString(body)
			rctx := initCtx(&req)
			rctx.SetUserValue("id", id)
			h.updateMCPClient(rctx)

			if step == "credential update" {
				require.Len(t, mgr.reconnected, 1, "fixture check: the credential update ran")
			}
			granting, err := h.store.ConfigStore.GetVirtualKeyMCPConfigsByMCPClientID(ctx, row.ID)
			require.NoError(t, err)
			require.Len(t, granting, 1, "the virtual key assignment is saved")
			assert.Equal(t, "vk-add", granting[0].VirtualKeyID)
			assert.Equal(t, [][]string{{"vk-add"}}, governance.reloadedBatches, "the assigned key is reloaded")
			assert.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), string(rctx.Response.Body()))
			assert.Contains(t, string(rctx.Response.Body()), "MCP client updated in database but failed to reload in-memory state")
			requireSingleAuditChange(t, rctx, "mcp_client.updated")
		})
	}
}

// =============================================================================
// GET /api/mcp/library installed flag
// =============================================================================

// libraryInstalledStore serves one library page and a client table of any size,
// honoring the limit/offset the handler asks for.
type libraryInstalledStore struct {
	configstore.ConfigStore
	entries     []configtables.TableMCPLibrary
	clients     []configtables.TableMCPClient
	clientPages int
}

func (s *libraryInstalledStore) GetMCPLibraryPaginated(_ context.Context, _ configstore.MCPLibraryQueryParams) ([]configtables.TableMCPLibrary, int64, error) {
	return s.entries, int64(len(s.entries)), nil
}

func (s *libraryInstalledStore) GetMCPClientsPaginated(_ context.Context, params configstore.MCPClientsQueryParams) ([]configtables.TableMCPClient, int64, error) {
	s.clientPages++
	if params.Offset >= len(s.clients) {
		return nil, int64(len(s.clients)), nil
	}
	end := min(params.Offset+params.Limit, len(s.clients))
	return s.clients[params.Offset:end], int64(len(s.clients)), nil
}

func fillerMCPClients(n int) []configtables.TableMCPClient {
	clients := make([]configtables.TableMCPClient, n)
	for i := range clients {
		clients[i] = configtables.TableMCPClient{
			ClientID:         fmt.Sprintf("filler-%d", i),
			Name:             fmt.Sprintf("filler_%d", i),
			EndpointSlug:     fmt.Sprintf("filler-%d", i),
			ConnectionType:   string(schemas.MCPConnectionTypeHTTP),
			ConnectionString: schemas.NewSecretVar(fmt.Sprintf("https://filler.example.com/%d", i)),
		}
	}
	return clients
}

func TestGetMCPLibrary_InstalledLooksPastFirstHundredClients(t *testing.T) {
	clients := append(fillerMCPClients(250), configtables.TableMCPClient{
		ClientID:         "context7",
		Name:             "Context7",
		EndpointSlug:     "context7",
		ConnectionType:   string(schemas.MCPConnectionTypeHTTP),
		ConnectionString: schemas.NewSecretVar("https://mcp.context7.com/mcp"),
	})
	store := &libraryInstalledStore{
		entries: []configtables.TableMCPLibrary{
			{Slug: "context7", Name: "Context7", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://mcp.context7.com/mcp"},
			{Slug: "linear", Name: "Linear", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://mcp.linear.app/mcp"},
		},
		clients: clients,
	}
	h := &MCPHandler{store: &lib.Config{ConfigStore: store}, governanceManager: pricingOverrideTestGovernanceManager{}}

	ctx := &fasthttp.RequestCtx{}
	h.getMCPLibrary(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp struct {
		Servers []struct {
			Slug      string `json:"slug"`
			Installed bool   `json:"installed"`
		} `json:"servers"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	require.Len(t, resp.Servers, 2)
	assert.Equal(t, "context7", resp.Servers[0].Slug)
	assert.True(t, resp.Servers[0].Installed, "client #251 installs context7")
	assert.Equal(t, "linear", resp.Servers[1].Slug)
	assert.False(t, resp.Servers[1].Installed)
	assert.Equal(t, 3, store.clientPages, "251 clients read in pages of 100")
}

// With no model catalog, force-sync reads the library URL and its public-only
// mark from the framework config. A URL saved through the API carries the mark
// and must not reach a loopback catalog; a config.json URL carries none and may.
func TestForceSyncMCPLibraryNilCatalogHonoursPublicOnlyMark(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"servers":[{"name":"Loopback Entry","connection_type":"http","connection_url":"https://mcp.example.invalid/loopback/mcp","auth_type":"none"}]}`)
	}))
	t.Cleanup(srv.Close)

	// Init gives the context a server, which the sync's retry loop needs for Done.
	newCtx := func() *fasthttp.RequestCtx {
		var req fasthttp.Request
		ctx := &fasthttp.RequestCtx{}
		ctx.Init(&req, nil, nil)
		return ctx
	}
	newHandler := func(publicOnly bool) *MCPHandler {
		return &MCPHandler{store: libtest.WithSettings(t, &lib.Config{ConfigStore: newTestConfigStore(t)}, libtest.Settings{
			Framework: &configtables.TableFrameworkConfig{
				MCPLibraryURL:           new(srv.URL + "/catalog.json"),
				MCPLibraryURLPublicOnly: publicOnly,
			},
		})}
	}

	t.Run("marked public-only: refused before any request", func(t *testing.T) {
		hits.Store(0)
		ctx := newCtx()
		newHandler(true).forceSyncMCPLibrary(ctx)

		require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "non-public address")
		assert.Equal(t, int32(0), hits.Load(), "the loopback catalog must never be fetched")
	})

	t.Run("not marked: the loopback catalog syncs", func(t *testing.T) {
		hits.Store(0)
		ctx := newCtx()
		newHandler(false).forceSyncMCPLibrary(ctx)

		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "MCP library sync completed, 1 entries synced")
		assert.Equal(t, int32(1), hits.Load())
	})
}

func TestIsMCPLibraryEntryInstalled(t *testing.T) {
	httpEntry := configtables.TableMCPLibrary{
		Name:           "Context7",
		ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionURL:  "https://mcp.context7.com/mcp",
	}
	stdioEntry := configtables.TableMCPLibrary{
		Name:           "File System",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig:    &schemas.MCPStdioConfig{Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-filesystem"}},
	}
	cases := []struct {
		name   string
		entry  configtables.TableMCPLibrary
		client configtables.TableMCPClient
		want   bool
	}{
		{
			name:   "http renamed client still matches by url",
			entry:  httpEntry,
			client: configtables.TableMCPClient{Name: "docs_lookup", EndpointSlug: "context7", ConnectionString: schemas.NewSecretVar("https://mcp.context7.com/mcp")},
			want:   true,
		},
		{
			name:   "http url with trailing slash matches",
			entry:  httpEntry,
			client: configtables.TableMCPClient{Name: "docs_lookup", EndpointSlug: "docs-lookup", ConnectionString: schemas.NewSecretVar("https://mcp.context7.com/mcp/")},
			want:   true,
		},
		{
			name:   "stdio renamed client matches by immutable endpoint slug",
			entry:  stdioEntry,
			client: configtables.TableMCPClient{Name: "my_files", EndpointSlug: "file-system", StdioConfig: &schemas.MCPStdioConfig{Command: "npx", Args: []string{"-y", "other"}}},
			want:   true,
		},
		{
			name:   "stdio renamed client matches by command and args",
			entry:  stdioEntry,
			client: configtables.TableMCPClient{Name: "my_files", EndpointSlug: "my-files", StdioConfig: &schemas.MCPStdioConfig{Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-filesystem"}}},
			want:   true,
		},
		{
			name:   "stdio client with same command but other args does not match",
			entry:  stdioEntry,
			client: configtables.TableMCPClient{Name: "my_files", EndpointSlug: "my-files", StdioConfig: &schemas.MCPStdioConfig{Command: "npx", Args: []string{"-y", "other"}}},
			want:   false,
		},
		{
			name:   "name match is case-insensitive",
			entry:  stdioEntry,
			client: configtables.TableMCPClient{Name: "file_system", EndpointSlug: "custom"},
			want:   true,
		},
		{
			name:   "unrelated client does not match",
			entry:  httpEntry,
			client: configtables.TableMCPClient{Name: "other", EndpointSlug: "other", ConnectionString: schemas.NewSecretVar("https://other.example.com/mcp")},
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isMCPLibraryEntryInstalled(&tc.entry, []configtables.TableMCPClient{tc.client})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSanitizeMCPLibraryServerName(t *testing.T) {
	cases := map[string]string{
		"Context7":         "Context7",
		"Maxim AI":         "Maxim_AI",
		"  File - System ": "File_System",
		"a-_b":             "a__b",
		"-lead":            "lead",
		"1Password":        "mcp_1Password",
		"***":              "mcp_",
	}
	for in, want := range cases {
		assert.Equal(t, want, sanitizeMCPLibraryServerName(in), in)
	}
}

// newMCPOAuthHandler builds the OAuth handler an MCP handler test starts its flows through. Its
// manager refuses every call: no flow these tests run reaches it. A cfg without a per-user
// discovery store gets one over its config store, as config loading gives every config.
func newMCPOAuthHandler(t testing.TB, provider *oauth2.OAuth2Provider, cfg *lib.Config) *OAuthHandler {
	t.Helper()
	if cfg.MCPPerUserDiscoveryStore == nil {
		cfg.MCPPerUserDiscoveryStore = newTestPerUserDiscovery(t, cfg.ConfigStore, &mockLogger{})
	}
	h, err := NewOAuthHandler(provider, cfg, failingMCPManager{})
	require.NoError(t, err)
	return h
}

// The use_client_metadata_document toggle reaches the provider on every bootstrap path: the create
// request (through InitiateOAuthFlow) and a config.json client's stored pending config.
func TestUseClientMetadataDocument_ReachesTheProvider(t *testing.T) {
	handler := newMCPOAuthHandler(t, newTestOAuthProvider(t, nil, bifrost.NewDefaultLogger(schemas.LogLevelError)), &lib.Config{})
	_, err := handler.InitiateOAuthFlow(context.Background(), OAuthInitiationRequest{
		ClientID:                  schemas.NewSecretVar("preset"),
		ClientMetadataURL:         "https://bifrost.example.com/api/oauth/client-metadata.json",
		UseClientMetadataDocument: true,
	})
	require.ErrorIs(t, err, oauth2.ErrClientMetadataDocumentWithClientID, "the toggle was dropped before the provider")

	req := pendingOAuthConfigToRequest(&schemas.OAuth2Config{UseClientMetadataDocument: true})
	assert.True(t, req.UseClientMetadataDocument, "a config.json client's toggle survives to initiate-verification")
}

// A proxied OAuth bootstrap held back before the proxy answers by what the caller can do: a
// destination refused by policy is a 400, while a local lookup that runs out of time is a 500
// carrying the retry guidance, also when a layer wraps it in a discovery failure.
func TestOAuthBootstrapErrorStatusForAProxiedDestination(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no bootstrap request may reach the proxy, got %s %s", r.Method, r.URL)
	}))
	defer proxy.Close()
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })
	handler := newMCPOAuthHandler(t, newTestOAuthProvider(t, nil, bifrost.NewDefaultLogger(schemas.LogLevelError)), &lib.Config{})
	initiate := func(ctx context.Context, serverURL string) error {
		t.Helper()
		_, err := handler.InitiateOAuthFlow(ctx, OAuthInitiationRequest{ServerURL: serverURL, RedirectURI: "https://bifrost.example.com/api/oauth/callback", RequirePublicTarget: true})
		require.Error(t, err)
		return err
	}

	refused := initiate(context.Background(), "http://10.0.0.5/mcp")
	require.ErrorIs(t, refused, oauth2.ErrProxiedDestinationBlocked)
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(refused), refused.Error())

	// A deadline that has already passed makes the local lookup run out of time.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	outage := initiate(expired, "http://auth.example.com/mcp")
	require.ErrorIs(t, outage, oauth2.ErrProxiedLookupUnavailable)
	assert.Equal(t, fasthttp.StatusInternalServerError, oauthBootstrapErrorStatus(outage), outage.Error())
	assert.Contains(t, fmt.Sprintf("Failed to initiate OAuth flow: %v", outage), "try again later")
	assert.NotContains(t, outage.Error(), "manually")
	wrapped := fmt.Errorf("%w: %w", oauth2.ErrOAuthDiscoveryFailed, oauth2.ErrProxiedLookupUnavailable)
	assert.Equal(t, fasthttp.StatusInternalServerError, oauthBootstrapErrorStatus(wrapped), "the outage wins over a discovery failure wrapping it")
}

// A toggle the caller set wrongly is a 400, not a server error.
func TestOAuthBootstrapErrorStatus(t *testing.T) {
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrClientMetadataDocumentWithClientID)))
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrClientMetadataDocumentUnavailable)))
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", &network.PrivateTargetNotAllowedError{Host: "127.0.0.1", IP: net.ParseIP("127.0.0.1")})))
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrOAuthDiscoveryFailed)), "endpoints the caller has to provide")
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrInvalidAuthorizeURL)), "an authorize_url the caller typed that is not a web address")
	assert.Equal(t, fasthttp.StatusBadRequest, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrProxiedDestinationBlocked)), "a destination refused before the proxy")
	assert.Equal(t, fasthttp.StatusInternalServerError, oauthBootstrapErrorStatus(fmt.Errorf("x: %w", oauth2.ErrProxiedLookupUnavailable)), "a lookup outage the caller cannot fix by editing the request")
	assert.Equal(t, fasthttp.StatusInternalServerError, oauthBootstrapErrorStatus(errors.New("discovery failed")))
}

// capturingAddMCPManager records the config the add handler checks before its write, then refuses
// it, so nothing is stored.
type capturingAddMCPManager struct {
	failingMCPManager
	got *schemas.MCPClientConfig
}

// VerifyMCPClient keeps the configuration it was asked to check and refuses it, so the create
// stops before its write.
func (m *capturingAddMCPManager) VerifyMCPClient(_ context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	m.got = config
	return nil, errors.New("stop after capture")
}

func (m *capturingAddMCPManager) VerifyHeadersConnection(_ context.Context, config *schemas.MCPClientConfig, _ map[string]string) (*schemas.MCPDiscovery, error) {
	m.got = config
	return nil, errors.New("stop after capture")
}

// A new MCP client follows the global max protocol version unless the caller sets one; an
// unsupported value is rejected before anything is dialed.
func TestAddMCPClient_MaxProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		name, field, want string
		wantStatus        int
	}{
		{"omitted follows the global setting", ``, "", fasthttp.StatusUnprocessableEntity},
		{"explicit cap is kept", `,"max_protocol_version":"2025-11-25"`, schemas.MCPProtocolVersion20251125, fasthttp.StatusUnprocessableEntity},
		{"unsupported value rejected", `,"max_protocol_version":"2024-11-05"`, "", fasthttp.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			manager := &capturingAddMCPManager{}
			h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBodyString(`{"name":"capped","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers","headers":{"Authorization":"Bearer x"}` + tc.field + `}`)
			ctx := initCtx(&req)
			h.addMCPClient(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantStatus == fasthttp.StatusBadRequest {
				assert.Nil(t, manager.got, "rejected before dialing")
				assert.Contains(t, string(ctx.Response.Body()), "max_protocol_version")
				return
			}
			require.NotNil(t, manager.got)
			assert.Equal(t, tc.want, manager.got.MaxProtocolVersion)
		})
	}
}

// capturingUpdateMCPManager accepts the check an update runs before its write and records the
// config it checked, and counts the reloads that follow the write.
type capturingUpdateMCPManager struct {
	fakeMCPManagerVerifyOnly
	got *schemas.MCPClientConfig
}

// VerifyMCPClient counts the check, keeps the configuration it was asked to check and accepts it.
func (m *capturingUpdateMCPManager) VerifyMCPClient(_ context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	m.verifyCalls++
	m.got = config
	return nil, nil
}

// capturingUpdateConfigStore records the row the update handler writes.
type capturingUpdateConfigStore struct {
	mockUpdateConfigStore
	row *configtables.TableMCPClient
}

func (s *capturingUpdateConfigStore) UpdateMCPClientConfig(_ context.Context, _ string, row *configtables.TableMCPClient) error {
	s.row = row
	return nil
}

// An update sets, keeps or rejects the per-client max protocol version: the stored row gets the
// result, a changed cap is checked against the upstream with it before the write, and memory
// follows the row.
func TestUpdateMCPClient_MaxProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		want       string
		wantStatus int
		checked    bool
	}{
		{"set", `{"max_protocol_version":"2025-06-18"}`, schemas.MCPProtocolVersion20250618, fasthttp.StatusOK, true},
		{"back to the global setting", `{"max_protocol_version":""}`, "", fasthttp.StatusOK, true},
		{"omitted keeps the current value", `{"is_code_mode_client":false}`, schemas.MCPProtocolVersion20251125, fasthttp.StatusOK, false},
		{"unsupported value rejected", `{"max_protocol_version":"latest"}`, "", fasthttp.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			existing := &schemas.MCPClientConfig{
				ID: "client-1", Name: "capped", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
				ConnectionString:   schemas.NewSecretVar("https://example.invalid/mcp"),
				MaxProtocolVersion: schemas.MCPProtocolVersion20251125,
			}
			cfg := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
			libtest.MCPClients(t, cfg, existing)
			store := &capturingUpdateConfigStore{mockUpdateConfigStore: mockUpdateConfigStore{stored: mcpClientRow(existing)}}
			cfg.ConfigStore = store
			manager := &capturingUpdateMCPManager{}
			h := &MCPHandler{store: cfg, manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", existing.ID)
			ctx.Request.SetBodyString(tc.body)
			h.updateMCPClient(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantStatus != fasthttp.StatusOK {
				assert.Nil(t, store.row, "nothing stored")
				assert.Nil(t, manager.got, "nothing checked")
				assert.Zero(t, manager.reloadCalls, "nothing applied")
				return
			}
			require.NotNil(t, store.row)
			assert.Equal(t, tc.want, store.row.MaxProtocolVersion, "stored")
			assert.Equal(t, 1, manager.reloadCalls, "memory and the runtime follow the stored row")
			if !tc.checked {
				assert.Nil(t, manager.got, "an unchanged cap is not checked")
				return
			}
			require.NotNil(t, manager.got)
			assert.Equal(t, tc.want, manager.got.MaxProtocolVersion, "checked with the new cap")
		})
	}
}

// An ordinary settings edit of a client with saved discovery keeps its saved resources, prompts and
// instructions: the edit carries the saved tools forward, and that is not a new discovery.
func TestUpdateMCPClient_SettingsEditKeepsSavedSnapshot(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := newTestConfigStore(t)
	existing := &schemas.MCPClientConfig{
		ID: "client-1", Name: "docs", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
	}
	require.NoError(t, store.CreateMCPClientConfig(ctx, existing, nil))
	require.NoError(t, store.UpdateMCPClientDiscovery(ctx, existing.ID, &schemas.MCPDiscovery{
		Tools:        map[string]schemas.ChatTool{"docs-search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "docs-search"}}},
		Instructions: "Use the handbook first.",
		Resources:    []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")},
		Prompts:      []mcpgo.Prompt{mcpgo.NewPrompt("docs-review")},
	}))
	cfg := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}, ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{}})
	libtest.MCPClients(t, cfg, existing)
	h := &MCPHandler{store: cfg, manager: &capturingUpdateMCPManager{}, governanceManager: pricingOverrideTestGovernanceManager{}}
	// Init attaches a server, so the store's queries can use the request as their context.
	var req fasthttp.Request
	req.SetBodyString(`{"is_code_mode_client":true}`)
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Init(&req, nil, nil)
	reqCtx.SetUserValue("id", existing.ID)
	h.updateMCPClient(reqCtx)
	require.Equal(t, fasthttp.StatusOK, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))

	row, err := store.GetMCPClientByID(ctx, existing.ID)
	require.NoError(t, err)
	assert.True(t, row.IsCodeModeClient, "fixture check: the edit was stored")
	assert.Len(t, row.DiscoveredTools, 1)
	assert.Len(t, row.DiscoveredResources, 1, "the saved resources survive the edit")
	assert.Len(t, row.DiscoveredPrompts, 1, "the saved prompts survive the edit")
	assert.Equal(t, "Use the handbook first.", row.DiscoveredInstructions)
}

// A new client exposes every prompt and resource unless the caller lists them; an invalid list is
// rejected before anything is dialed.
func TestAddMCPClient_ExposeLists(t *testing.T) {
	for _, tc := range []struct {
		name, field        string
		prompts, resources schemas.WhiteList
		wantStatus         int
	}{
		{"omitted exposes everything", ``, nil, nil, fasthttp.StatusUnprocessableEntity},
		{"lists are kept", `,"prompts_to_expose":[],"resources_to_expose":["repo://{owner}/{name}"]`, schemas.WhiteList{}, schemas.WhiteList{"repo://{owner}/{name}"}, fasthttp.StatusUnprocessableEntity},
		{"invalid list rejected", `,"prompts_to_expose":["*","review"]`, nil, nil, fasthttp.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			manager := &capturingAddMCPManager{}
			h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{ConfigStore: newRealOAuth2Store(t)}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBodyString(`{"name":"docs","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers","headers":{"Authorization":"Bearer x"}` + tc.field + `}`)
			ctx := initCtx(&req)
			h.addMCPClient(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantStatus == fasthttp.StatusBadRequest {
				assert.Nil(t, manager.got, "rejected before dialing")
				assert.Contains(t, string(ctx.Response.Body()), "prompts_to_expose")
				return
			}
			require.NotNil(t, manager.got)
			assert.Equal(t, tc.prompts, manager.got.PromptsToExpose)
			assert.Equal(t, tc.resources, manager.got.ResourcesToExpose)
		})
	}
}

// An update sets, keeps or rejects the allow-lists: the stored row gets the result, and memory follows the row.
func TestUpdateMCPClient_ExposeLists(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		want       schemas.WhiteList
		wantStatus int
	}{
		{"set to none", `{"prompts_to_expose":[]}`, schemas.WhiteList{}, fasthttp.StatusOK},
		{"back to all", `{"prompts_to_expose":["*"]}`, schemas.WhiteList{"*"}, fasthttp.StatusOK},
		{"omitted keeps the current list", `{"is_code_mode_client":false}`, schemas.WhiteList{"review"}, fasthttp.StatusOK},
		{"invalid list rejected", `{"resources_to_expose":["file:///a","FILE:///A"]}`, nil, fasthttp.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			existing := &schemas.MCPClientConfig{
				ID: "client-1", Name: "docs", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
				ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
				PromptsToExpose:  schemas.WhiteList{"review"},
			}
			cfg := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
			libtest.MCPClients(t, cfg, existing)
			store := &capturingUpdateConfigStore{mockUpdateConfigStore: mockUpdateConfigStore{stored: mcpClientRow(existing)}}
			cfg.ConfigStore = store
			manager := &capturingUpdateMCPManager{}
			h := &MCPHandler{store: cfg, manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue("id", existing.ID)
			ctx.Request.SetBodyString(tc.body)
			h.updateMCPClient(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantStatus != fasthttp.StatusOK {
				assert.Nil(t, store.row, "nothing stored")
				assert.Zero(t, manager.reloadCalls, "nothing applied")
				return
			}
			require.NotNil(t, store.row)
			assert.Equal(t, tc.want, store.row.PromptsToExpose, "stored")
			assert.Equal(t, 1, manager.reloadCalls, "memory and the runtime follow the stored row")
		})
	}
}

// refusingExchangeResolver is an available identity-provider integration that refuses every
// token_exchange settings it is asked to check. Its other methods panic through the nil embedded
// interface, since a refused save must not resolve or exchange anything.
type refusingExchangeResolver struct {
	schemas.TokenExchangeIdPResolver
}

// Available reports the integration as configured, so token_exchange clients can be created.
func (refusingExchangeResolver) Available() bool { return true }

// ValidateTokenExchangeConfig refuses the settings with a synthetic reason.
func (refusingExchangeResolver) ValidateTokenExchangeConfig(context.Context, *schemas.MCPTokenExchangeConfig) error {
	return errors.New("synthetic refusal of these token_exchange settings")
}

// newRefusingExchangeProvider is an OAuth provider whose identity-provider integration is refusingExchangeResolver.
func newRefusingExchangeProvider(t testing.TB, store configstore.ConfigStore) *oauth2.OAuth2Provider {
	t.Helper()
	provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	provider.SetTokenExchangeIdPResolver(refusingExchangeResolver{})
	return provider
}

// A token_exchange client whose settings the identity-provider integration refuses is rejected at
// create with the integration's reason, before anything is stored or dialed.
func TestAddMCPClient_TokenExchangeSettingsRefused(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	manager := &capturingAddMCPManager{}
	h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: newRefusingExchangeProvider(t, store)}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: manager, governanceManager: pricingOverrideTestGovernanceManager{}}
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"name":"exchange","connection_type":"http","connection_string":"http://127.0.0.1:1/mcp","auth_type":"token_exchange","token_exchange":{"audience":"api://exchange","use_idp_credentials":true}}`)
	ctx := initCtx(&req)
	ctx.SetUserValue(schemas.BifrostContextKeyIsEnterprise, true)
	h.addMCPClient(ctx)

	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Contains(t, string(ctx.Response.Body()), "synthetic refusal of these token_exchange settings")
	assert.Nil(t, manager.got, "rejected before dialing")
}

// An edit to a token_exchange client's settings that the identity-provider integration refuses is
// rejected with the integration's reason, and neither the stored nor the live client changes.
func TestUpdateMCPClient_TokenExchangeSettingsRefused(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	existing := &schemas.MCPClientConfig{
		ID: "client-1", Name: "exchange", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:1/mcp"),
		AuthType:         schemas.MCPAuthTypeTokenExchange,
		TokenExchange:    &schemas.MCPTokenExchangeConfig{Audience: "api://exchange", UseIdPCredentials: true},
	}
	require.NoError(t, store.CreateMCPClientConfig(context.Background(), existing, nil))
	manager := &capturingUpdateMCPManager{}
	cfg := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}, ConfigStore: store, OAuthProvider: newRefusingExchangeProvider(t, store)}, libtest.Settings{Client: &configstore.ClientConfig{}})
	libtest.MCPClients(t, cfg, existing)
	h := &MCPHandler{store: cfg, manager: withEvictions(manager, &recordingCredentialCache{}), governanceManager: pricingOverrideTestGovernanceManager{}}
	// Init attaches a server, so the store's queries can use the request as their context.
	var req fasthttp.Request
	req.SetBodyString(`{"token_exchange":{"audience":"api://edited","use_idp_credentials":true}}`)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	ctx.SetUserValue("id", existing.ID)
	h.updateMCPClient(ctx)

	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Contains(t, string(ctx.Response.Body()), "synthetic refusal of these token_exchange settings")
	assert.Nil(t, manager.got, "nothing applied")
	assert.Equal(t, "api://exchange", existing.TokenExchange.Audience, "the live client keeps its settings")
	stored, err := storedMCPClient(context.Background(), store, existing.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.TokenExchange)
	assert.Equal(t, "api://exchange", stored.TokenExchange.Audience, "the stored client keeps its settings")
}

// Moving an OAuth client to new endpoints needs the secret resent only when one is stored: a public
// client has none to carry over, so it can follow its MCP server to a new authorization server.
func TestUpdateMCPClient_EndpointChangeNeedsStoredSecretResent(t *testing.T) {
	cases := []struct {
		name         string
		storedSecret string
		sentSecret   string
		wantStatus   int
	}{
		{name: "public client", wantStatus: fasthttp.StatusOK},
		{name: "confidential client without the secret", storedSecret: "old-secret", wantStatus: fasthttp.StatusBadRequest},
		{name: "confidential client resending the secret", storedSecret: "old-secret", sentSecret: "new-secret", wantStatus: fasthttp.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			bg := context.Background()
			oauthRow := &configtables.TableOauthConfig{
				ID:           "oauth-1",
				ClientID:     schemas.NewSecretVar("old-client"),
				AuthorizeURL: "https://old-as.example.com/authorize",
				TokenURL:     "https://old-as.example.com/token",
				RedirectURI:  "http://localhost:8080/api/oauth/callback",
				Status:       "authorized",
				ServerURL:    "https://mcp.example.com/mcp",
			}
			if tc.storedSecret != "" {
				oauthRow.ClientSecret = schemas.NewSecretVar(tc.storedSecret)
			}
			require.NoError(t, store.CreateOauthConfig(bg, oauthRow))
			existing := &schemas.MCPClientConfig{
				ID: "client-1", Name: "moved", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
				AuthType:         schemas.MCPAuthTypeOauth,
				OauthConfigID:    bifrost.Ptr(oauthRow.ID),
			}
			require.NoError(t, store.CreateMCPClientConfig(bg, existing, nil))
			cfg := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}, ConfigStore: store, OAuthProvider: newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))}, libtest.Settings{Client: &configstore.ClientConfig{}})
			libtest.MCPClients(t, cfg, existing)
			h := &MCPHandler{store: cfg, manager: withEvictions(&capturingUpdateMCPManager{}, &recordingCredentialCache{}), governanceManager: pricingOverrideTestGovernanceManager{}}

			secret := ""
			if tc.sentSecret != "" {
				secret = `,"client_secret":"` + tc.sentSecret + `"`
			}
			var req fasthttp.Request
			req.SetBodyString(`{"oauth_config":{"client_id":"new-client","authorize_url":"https://new-as.example.com/authorize","token_url":"https://new-as.example.com/token"` + secret + `}}`)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, nil, nil)
			ctx.SetUserValue("id", existing.ID)
			h.updateMCPClient(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			stored, err := store.GetOauthConfigByID(bg, oauthRow.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			if tc.wantStatus != fasthttp.StatusOK {
				assert.Contains(t, string(ctx.Response.Body()), "client_secret must be resent")
				assert.Equal(t, "https://old-as.example.com/token", stored.TokenURL, "a refused edit changes nothing")
				return
			}
			assert.Equal(t, "https://new-as.example.com/token", stored.TokenURL)
			assert.Equal(t, "new-client", stored.GetResolvedClientID())
			assert.Equal(t, tc.sentSecret, stored.ClientSecret.GetValue(), "a public client stays without a secret")
		})
	}
}

// The authorize URL is opened in the user's browser, so an update cannot store
// one that is not an absolute http(s) URL; the stored config is left as it was.
func TestUpdateMCPClient_RefusesNonWebAuthorizeURL(t *testing.T) {
	for _, authorizeURL := range []string{"javascript:alert(1)", "data:text/html,x", "/relative/authorize", "https:///authorize"} {
		t.Run(authorizeURL, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			bg := context.Background()
			oauthRow := &configtables.TableOauthConfig{
				ID:           "oauth-1",
				ClientID:     schemas.NewSecretVar("client"),
				ClientSecret: schemas.NewSecretVar("old-secret"),
				AuthorizeURL: "https://as.example.com/authorize",
				TokenURL:     "https://as.example.com/token",
				RedirectURI:  "http://localhost:8080/api/oauth/callback",
				Status:       "authorized",
				ServerURL:    "https://mcp.example.com/mcp",
			}
			require.NoError(t, store.CreateOauthConfig(bg, oauthRow))
			existing := &schemas.MCPClientConfig{
				ID: "client-1", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
				AuthType:         schemas.MCPAuthTypeOauth,
				OauthConfigID:    new(oauthRow.ID),
			}
			require.NoError(t, store.CreateMCPClientConfig(bg, existing, nil))
			cfg := &lib.Config{
				MCPConfig:     &schemas.MCPConfig{},
				ConfigStore:   store,
				OAuthProvider: newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError)),
			}
			libtest.MCPClients(t, cfg, existing)
			manager := &capturingUpdateMCPManager{}
			h := &MCPHandler{store: cfg, manager: withEvictions(manager, &recordingCredentialCache{}), governanceManager: pricingOverrideTestGovernanceManager{}}

			body, err := json.Marshal(map[string]any{"oauth_config": map[string]any{"authorize_url": authorizeURL, "client_secret": "new-secret"}})
			require.NoError(t, err)
			var req fasthttp.Request
			req.SetBody(body)
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&req, nil, nil)
			ctx.SetUserValue("id", existing.ID)
			h.updateMCPClient(ctx)

			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), "invalid authorize_url")
			assert.Nil(t, manager.got, "nothing applied")
			stored, err := store.GetOauthConfigByID(bg, oauthRow.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, "https://as.example.com/authorize", stored.AuthorizeURL, "a refused edit changes nothing")
			assert.Equal(t, "old-secret", stored.ClientSecret.GetValue())
		})
	}
}

// The resources and prompts lists are always arrays on the wire, empty when the server offers none, so clients
// can iterate them like tools.
func TestMCPClientResponse_ResourcesAndPromptsAreAlwaysArrays(t *testing.T) {
	var empty MCPClientResponse
	empty.setResourcesAndPrompts(nil)
	data, err := json.Marshal(empty)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"resources":[]`)
	assert.Contains(t, string(data), `"resource_templates":[]`)
	assert.Contains(t, string(data), `"prompts":[]`)

	var full MCPClientResponse
	full.setResourcesAndPrompts(&schemas.MCPClient{
		Resources: []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")},
		Prompts:   []mcpgo.Prompt{mcpgo.NewPrompt("docs-review")},
	})
	data, err = json.Marshal(full)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"uri":"file:///handbook.md"`)
	assert.Contains(t, string(data), `"name":"docs-review"`)
	assert.Contains(t, string(data), `"resource_templates":[]`)
}

// decodeSyncInterval runs a raw JSON value through the request field exactly
// as a handler would, so these tests exercise the real decode path rather than
// a restatement of it.
func decodeSyncInterval(t *testing.T, raw string) (*MCPSyncInterval, error) {
	t.Helper()
	var body struct {
		ToolSyncInterval *MCPSyncInterval `json:"tool_sync_interval,omitempty"`
	}
	err := json.Unmarshal([]byte(`{"tool_sync_interval":`+raw+`}`), &body)
	return body.ToolSyncInterval, err
}

func TestSyncIntervalAcceptsDurationStrings(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{`"1s"`, time.Second},
		{`"30s"`, 30 * time.Second},
		{`"5m"`, 5 * time.Minute},
		{`"1h30m"`, 90 * time.Minute},
		{`"90s"`, 90 * time.Second},
		{`"10m"`, 10 * time.Minute},
	} {
		got, err := decodeSyncInterval(t, tc.raw)
		if err != nil {
			t.Errorf("tool_sync_interval=%s should decode, got %v", tc.raw, err)
			continue
		}
		if got.Duration != tc.want {
			t.Errorf("tool_sync_interval=%s: expected %v, got %v", tc.raw, tc.want, got.Duration)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("tool_sync_interval=%s should validate, got %v", tc.raw, err)
		}
	}
}

// TestSyncIntervalBareNumberStillMeansMinutes is the compatibility guarantee.
// Every deployment already sending a plain number means minutes by it, and
// reinterpreting those values would change how often each of them checks its
// MCP servers without anyone asking for it.
func TestSyncIntervalBareNumberStillMeansMinutes(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{`0`, 0},
		{`1`, time.Minute},
		{`10`, 10 * time.Minute},
		{`60`, time.Hour},
		{`1440`, 24 * time.Hour},
	} {
		got, err := decodeSyncInterval(t, tc.raw)
		if err != nil {
			t.Errorf("tool_sync_interval=%s should decode, got %v", tc.raw, err)
			continue
		}
		if got.Duration != tc.want {
			t.Errorf("tool_sync_interval=%s: expected %v, got %v", tc.raw, tc.want, got.Duration)
		}
	}
}

// TestSyncIntervalRejectsFractionalSeconds covers the trap the string form
// introduces, across its whole range rather than just the tail. The column
// stores whole seconds, so "500ms" truncates to 0 and means "follow the global
// setting", the opposite of what a caller asking for a short interval wants,
// while "90500ms" keeps its seconds and silently drops the rest. Both are the
// same loss.
func TestSyncIntervalRejectsFractionalSeconds(t *testing.T) {
	for _, raw := range []string{`"1ms"`, `"500ms"`, `"999ms"`, `"1ns"`, `"1500ms"`, `"90500ms"`} {
		got, err := decodeSyncInterval(t, raw)
		if err != nil {
			continue // rejected at decode is equally acceptable
		}
		if err := got.Validate(); err == nil {
			t.Errorf("tool_sync_interval=%s loses precision on persistence and must be rejected", raw)
		}
	}
}

func TestSyncIntervalRejectsNegatives(t *testing.T) {
	for _, raw := range []string{`-1`, `-10`, `"-5m"`, `"-1s"`} {
		got, err := decodeSyncInterval(t, raw)
		if err != nil {
			continue
		}
		if err := got.Validate(); err == nil {
			t.Errorf("tool_sync_interval=%s is negative and must be rejected", raw)
		}
	}
}

// TestSyncIntervalRejectsNanosecondEchoes keeps the protection that predates
// the string form: a caller echoing back a nanosecond count as a bare number
// must still be refused, since it would otherwise be read as that many minutes
// and park tool sync centuries out.
func TestSyncIntervalRejectsNanosecondEchoes(t *testing.T) {
	for _, override := range []time.Duration{time.Minute, 10 * time.Minute, time.Hour} {
		nanos := int64(override) // what an older GET response carried for this override
		got, err := decodeSyncInterval(t, jsonInt(nanos))
		if err != nil {
			continue
		}
		if err := got.Validate(); err == nil {
			t.Errorf("tool_sync_interval=%d (nanoseconds for a %v override) must be rejected as a bare number", nanos, override)
		}
	}
}

// TestSyncIntervalRejectsFractionalBareNumbers pins that a fractional number is
// an error rather than being truncated, so "5.5" cannot quietly become five
// minutes.
func TestSyncIntervalRejectsFractionalBareNumbers(t *testing.T) {
	for _, raw := range []string{`5.5`, `0.5`, `1e3`} {
		if _, err := decodeSyncInterval(t, raw); err == nil {
			t.Errorf("tool_sync_interval=%s must be rejected; a bare number has to be whole minutes", raw)
		}
	}
}

func TestSyncIntervalRejectsUnparseableStrings(t *testing.T) {
	for _, raw := range []string{`"soon"`, `"5 minutes"`, `"m5"`, `"5x"`} {
		if _, err := decodeSyncInterval(t, raw); err == nil {
			t.Errorf("tool_sync_interval=%s must be rejected as an invalid duration", raw)
		}
	}
}

// TestSyncIntervalSurvivesPersistence asserts an accepted value round-trips
// through the seconds column it is stored in, which is the conversion that
// makes sub-second values meaningless in the first place.
func TestSyncIntervalSurvivesPersistence(t *testing.T) {
	for _, raw := range []string{`"1s"`, `"30s"`, `"5m"`, `10`, `1440`} {
		got, err := decodeSyncInterval(t, raw)
		if err != nil {
			t.Fatalf("tool_sync_interval=%s should decode, got %v", raw, err)
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("tool_sync_interval=%s should validate, got %v", raw, err)
		}
		seconds := int(got.Duration / time.Second)
		if restored := time.Duration(seconds) * time.Second; restored != got.Duration {
			t.Errorf("tool_sync_interval=%s does not round-trip through the seconds column: %v became %v",
				raw, got.Duration, restored)
		}
	}
}

// TestResolveSyncIntervalKeepsExistingWhenAbsent pins the PATCH semantics the
// update endpoint documents: a field the caller did not send must not change.
// It also pins that Resolve is nil-safe, since an absent field is exactly a
// nil pointer and every call site relies on not having to check for it.
func TestResolveSyncIntervalKeepsExistingWhenAbsent(t *testing.T) {
	existing := 7 * time.Minute
	var absent *MCPSyncInterval
	got, err := absent.Resolve(existing)
	if err != nil {
		t.Fatalf("absent field should resolve cleanly, got %v", err)
	}
	if got != existing {
		t.Errorf("expected the existing %v to survive an absent field, got %v", existing, got)
	}

	// Zero is a value, not an absence: it hands the client back to the global
	// setting and must override an existing override.
	sent := &MCPSyncInterval{Duration: 0}
	got, err = sent.Resolve(existing)
	if err != nil {
		t.Fatalf("zero should resolve cleanly, got %v", err)
	}
	if got != 0 {
		t.Errorf("expected an explicit 0 to clear the override, got %v", got)
	}
}

func TestSyncIntervalMarshalsAsDurationString(t *testing.T) {
	out, err := json.Marshal(MCPSyncInterval{Duration: 90 * time.Second})
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if string(out) != `"1m30s"` {
		t.Errorf(`expected "1m30s", got %s`, out)
	}
}

// jsonInt renders an int64 as a JSON number literal.
func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestCreateRequestShadowedFieldReceivesTheValue is the one that matters for
// the create path. MCPClientRequest embeds TableMCPClient, which carries its
// own tool_sync_interval column field, and the request field shadows it. Go
// resolves the shallower field, so the value must land on the request field
// and the embedded column field must stay untouched. Getting that backwards
// would silently drop the caller's interval on every create.
func TestCreateRequestShadowedFieldReceivesTheValue(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{`"30s"`, 30 * time.Second},
		{`"5m"`, 5 * time.Minute},
		{`10`, 10 * time.Minute},
	} {
		var req MCPClientRequest
		body := `{"name":"c","connection_type":"http","tool_sync_interval":` + tc.raw + `}`
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatalf("%s should decode, got %v", body, err)
		}
		if req.ToolSyncInterval == nil {
			t.Fatalf("%s: the request field is nil, so the value was lost", body)
		}
		if req.ToolSyncInterval.Duration != tc.want {
			t.Errorf("%s: expected %v, got %v", body, tc.want, req.ToolSyncInterval.Duration)
		}
		// The embedded column field is written from the resolved duration at
		// the persistence boundary, not by the decoder, so it stays zero here.
		if req.TableMCPClient.ToolSyncInterval != 0 {
			t.Errorf("%s: the embedded column field should stay untouched, got %d",
				body, req.TableMCPClient.ToolSyncInterval)
		}
		// The value the handler resolves is what a create would persist.
		got, err := req.ToolSyncInterval.Resolve(0)
		if err != nil {
			t.Fatalf("%s should resolve, got %v", body, err)
		}
		if got != tc.want {
			t.Errorf("%s: resolved to %v, expected %v", body, got, tc.want)
		}
	}
}

// TestCreateRequestAbsentFieldResolvesToZero pins that omitting the field
// still means "use the global setting", which is what the create path relied
// on when the embedded int defaulted to 0.
func TestCreateRequestAbsentFieldResolvesToZero(t *testing.T) {
	var req MCPClientRequest
	if err := json.Unmarshal([]byte(`{"name":"c","connection_type":"http"}`), &req); err != nil {
		t.Fatalf("should decode, got %v", err)
	}
	if req.ToolSyncInterval != nil {
		t.Fatalf("expected an absent field to stay nil, got %+v", req.ToolSyncInterval)
	}
	got, err := req.ToolSyncInterval.Resolve(0)
	if err != nil || got != 0 {
		t.Errorf("expected an absent field to resolve to 0, got %v (%v)", got, err)
	}
}

// TestUpdateRequestDecodesBothForms covers the update struct, whose field was
// a plain *int before and where a nil pointer still has to mean "unchanged".
func TestUpdateRequestDecodesBothForms(t *testing.T) {
	var withValue MCPClientUpdateRequest
	if err := json.Unmarshal([]byte(`{"tool_sync_interval":"45s"}`), &withValue); err != nil {
		t.Fatalf("should decode, got %v", err)
	}
	got, err := withValue.ToolSyncInterval.Resolve(9 * time.Minute)
	if err != nil {
		t.Fatalf("should resolve, got %v", err)
	}
	if got != 45*time.Second {
		t.Errorf("expected 45s to override the existing value, got %v", got)
	}

	var absent MCPClientUpdateRequest
	if err := json.Unmarshal([]byte(`{"name":"n"}`), &absent); err != nil {
		t.Fatalf("should decode, got %v", err)
	}
	got, err = absent.ToolSyncInterval.Resolve(9 * time.Minute)
	if err != nil {
		t.Fatalf("should resolve, got %v", err)
	}
	if got != 9*time.Minute {
		t.Errorf("expected an absent field to keep the existing 9m, got %v", got)
	}
}

func TestSyncIntervalHTTPValidationErrors(t *testing.T) {
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	existing := &schemas.MCPClientConfig{ID: "interval-client", Name: "interval-client", ToolSyncInterval: 7 * time.Minute}
	cfg.MCPConfig = &schemas.MCPConfig{}
	libtest.MCPClients(t, cfg, existing)
	h := &MCPHandler{store: cfg, governanceManager: pricingOverrideTestGovernanceManager{}}
	for _, tc := range []struct{ raw, want string }{
		{`""`, "tool_sync_interval must not be blank"},
		{`"   "`, "tool_sync_interval must not be blank"},
		{`"soon"`, "expected a duration"},
		{`5.5`, "whole number of minutes"},
		{jsonInt(maxToolSyncIntervalMinutes + 1), "must be at most"},
		{`true`, "duration string or a number of minutes"},
	} {
		for _, update := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/update=%t", tc.raw, update), func(t *testing.T) {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.SetBodyString(`{"name":"interval-client","connection_type":"http","connection_string":"https://example.com/mcp","tool_sync_interval":` + tc.raw + `}`)
				if update {
					ctx.SetUserValue("id", existing.ID)
					h.updateMCPClient(ctx)
				} else {
					h.addMCPClient(ctx)
				}
				require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
				assert.Contains(t, string(ctx.Response.Body()), "tool_sync_interval")
				assert.Contains(t, string(ctx.Response.Body()), tc.want)
				assert.Equal(t, 7*time.Minute, existing.ToolSyncInterval)
			})
		}
	}
	// Unrelated decoder errors must retain the generic response.
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"name":true}`)
	h.addMCPClient(ctx)
	assert.Contains(t, string(ctx.Response.Body()), "Invalid request payload")
}

func TestSyncIntervalBlankUpdateKeepsOverride(t *testing.T) {
	for _, raw := range []string{`""`, `"   "`} {
		field, err := decodeSyncInterval(t, raw)
		if err == nil {
			resolved, resolveErr := field.Resolve(7 * time.Minute)
			t.Fatalf("blank update must fail decoding; got interval %v, error %v", resolved, resolveErr)
		}
	}
}

func TestParseRequestDurationUnits(t *testing.T) {
	for _, tc := range []struct {
		field, label string
		unit         time.Duration
	}{
		{"sync_interval", "minutes", time.Minute},
		{"execution_timeout", "seconds", time.Second},
		{"retry_backoff", "milliseconds", time.Millisecond},
	} {
		t.Run(tc.field, func(t *testing.T) {
			got, err := parseRequestDuration([]byte(`2`), tc.field, tc.unit, tc.label)
			require.NoError(t, err)
			assert.Equal(t, 2*tc.unit, got)
			got, err = parseRequestDuration([]byte(`"1500ms"`), tc.field, tc.unit, tc.label)
			require.NoError(t, err)
			assert.Equal(t, 1500*time.Millisecond, got) // Precision is field-specific.
			max := int64(1<<63-1) / int64(tc.unit)
			got, err = parseRequestDuration([]byte(jsonInt(max)), tc.field, tc.unit, tc.label)
			require.NoError(t, err)
			assert.Equal(t, time.Duration(max)*tc.unit, got)
			for _, raw := range []string{`""`, `"  "`, `"soon"`, `-1`, `"-1s"`, `1.5`, `1e3`, `true`, jsonInt(max + 1)} {
				_, err := parseRequestDuration([]byte(raw), tc.field, tc.unit, tc.label)
				require.Error(t, err, raw)
				assert.Contains(t, requestDurationDecodeError(err), tc.field)
			}
			for _, raw := range []string{`0`, `"0s"`, `null`} {
				got, err := parseRequestDuration([]byte(raw), tc.field, tc.unit, tc.label)
				require.NoError(t, err)
				assert.Zero(t, got)
			}
		})
	}
}

// TestAddMCPClient_PerUserHeadersKeepsAdminCredential: creating a per_user_headers
// client keeps the admin's sample values as its admin credential, the one periodic
// tool discovery connects with, just as verify-headers keeps them. Without it the
// client's first discovery check finds no credential and marks it unstable.
func TestAddMCPClient_PerUserHeadersKeepsAdminCredential(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	h.store.MCPHeadersProvider = newTestHeadersProvider(t, h.store.ConfigStore, &mockLogger{})

	body, err := json.Marshal(map[string]any{
		"name": "acme_h", "connection_type": "http", "connection_string": "http://127.0.0.1:1/mcp",
		"auth_type": "per_user_headers", "per_user_header_keys": []string{"X-Api-Key"},
		"user_headers": map[string]string{"X-Api-Key": "sample-key"}, "tools_to_execute": []string{"*"},
	})
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)

	cred, err := h.store.MCPHeadersProvider.GetCredentialByMode(context.Background(), schemas.MCPAuthModeAdmin, "", mgr.added[0].ID)
	require.NoError(t, err, "the create call keeps an admin credential")
	require.NotNil(t, cred)
	assert.Equal(t, map[string]string{"x-api-key": "sample-key"}, cred.Headers, "the sample value, under its canonical key")
	assert.Equal(t, schemas.MCPHeadersUserCredentialStatusActive, cred.Status)
}

// failingHeaderCredentialStore is a config store whose header credential writes fail.
type failingHeaderCredentialStore struct{ configstore.ConfigStore }

// UpsertMCPPerUserHeaderCredential always fails.
func (failingHeaderCredentialStore) UpsertMCPPerUserHeaderCredential(context.Context, *configtables.TableMCPPerUserHeaderCredential) error {
	return errors.New("credential table unavailable")
}

// TestAddMCPClient_PerUserHeadersCreatesWhenTheCredentialCannotBeKept: keeping the
// sample values is best effort, so a failed credential write leaves the verified
// client created and registered; verify-headers can store the credential later.
func TestAddMCPClient_PerUserHeadersCreatesWhenTheCredentialCannotBeKept(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	h.store.MCPHeadersProvider = newTestHeadersProvider(t, failingHeaderCredentialStore{h.store.ConfigStore}, &mockLogger{})

	body, err := json.Marshal(map[string]any{
		"name": "acme_h", "connection_type": "http", "connection_string": "http://127.0.0.1:1/mcp",
		"auth_type": "per_user_headers", "per_user_header_keys": []string{"X-Api-Key"},
		"user_headers": map[string]string{"X-Api-Key": "sample-key"}, "tools_to_execute": []string{"*"},
	})
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1, "the client is registered without the credential")
	_, err = h.store.MCPHeadersProvider.GetCredentialByMode(context.Background(), schemas.MCPAuthModeAdmin, "", mgr.added[0].ID)
	assert.Error(t, err, "no admin credential was kept")
}

// TestAddMCPClient_MissingConnectionTargetIs400 pins that a client created without
// the target its connection type needs is a caller error: 400 with the reason, and
// nothing is stored or handed to the runtime. It was a 500 after a create and a
// rollback.
func TestAddMCPClient_MissingConnectionTargetIs400(t *testing.T) {
	for _, tc := range []struct {
		body, name, want string
	}{
		{body: `{"name":"no_url","connection_type":"http","auth_type":"none"}`, name: "no_url", want: "connection_string is required for http connection type"},
		{body: `{"name":"no_command","connection_type":"stdio","auth_type":"none"}`, name: "no_command", want: "stdio_config is required for stdio connection type"},
		{body: `{"name":"empty_command","connection_type":"stdio","auth_type":"none","stdio_config":{"command":""}}`, name: "empty_command", want: "stdio_config.command is required for stdio connection type"},
		{body: `{"name":"blank_command","connection_type":"stdio","auth_type":"none","stdio_config":{"command":"  "}}`, name: "blank_command", want: "stdio_config.command is required for stdio connection type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, tc.body, "", false)
			require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
			assert.Contains(t, respBody, tc.want)
			assert.Empty(t, mgr.added, "the runtime is not asked to connect")
			_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), tc.name)
			assert.ErrorIs(t, err, configstore.ErrNotFound, "no row is stored")
		})
	}
}

// TestAddMCPClient_UnknownAuthTypeIs400 pins that an auth_type no credential
// resolver handles is refused at create with the accepted values, and nothing is
// stored or handed to the runtime.
func TestAddMCPClient_UnknownAuthTypeIs400(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	body := `{"name":"bogus_auth","connection_type":"http","connection_string":"http://127.0.0.1:9/mcp","auth_type":"bogus"}`
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, `Invalid auth_type \"bogus\": must be one of none, headers, oauth, per_user_oauth, per_user_headers, token_exchange`)
	assert.Empty(t, mgr.added, "the runtime is not asked to connect")
	_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "bogus_auth")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "no row is stored")
}

// TestAddMCPClient_SignerRefusalIs400 pins the status of a create whose client could not
// connect: a request the aws_sigv4 signer refused for its origin or a redirect is the
// client's own configuration and answers 400, any other connect failure 500; either way no
// row stays.
func TestAddMCPClient_SignerRefusalIs400(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"origin mismatch", fmt.Errorf("failed to initialize MCP client: transport error: failed to send request: %w", &url.Error{Op: "Post", URL: "http://127.0.0.1:9/mcp", Err: awsauth.ErrAWSSigV4OriginMismatch}), fasthttp.StatusBadRequest},
		{"redirect refusal", fmt.Errorf("failed to initialize MCP client: transport error: failed to send request: %w", awsauth.ErrAWSSigV4Redirect), fasthttp.StatusBadRequest},
		{"other failure", errors.New("failed to initialize MCP client: transport error: connection refused"), fasthttp.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			mgr.verifyErr = tc.err
			name := "signer_" + strings.ReplaceAll(tc.name, " ", "_")
			body := `{"name":"` + name + `","connection_type":"http","connection_string":"http://127.0.0.1:9/mcp","auth_type":"aws_sigv4","aws_sigv4":{"region":"us-east-1"}}`
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
			require.Equal(t, tc.want, status, respBody)
			assert.Contains(t, respBody, "The MCP server refused the connection, so nothing was saved: ")
			_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), name)
			assert.ErrorIs(t, err, configstore.ErrNotFound, "nothing is saved")
			assert.Empty(t, mgr.added, "nothing is loaded")
		})
	}
}

// clientCredentialsUpstream is an MCP server whose authorization server issues
// client_credentials tokens to client "bifrost" with secret "good".
func clientCredentialsUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": srv.URL, "token_endpoint": srv.URL + "/token", "grant_types_supported": []string{"client_credentials"}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if user, pass, ok := r.BasicAuth(); !ok || user != "bifrost" || pass != "good" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "cc-token", "expires_in": 3600})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestAddMCPClient_ClientCredentials pins create for client_credentials: the
// token endpoint is discovered and stored, credentials the server refuses fail
// the create with nothing stored, and the block is refused on other auth types.
func TestAddMCPClient_ClientCredentials(t *testing.T) {
	upstream := clientCredentialsUpstream(t)
	body := func(name, secret string) string {
		return `{"name":"` + name + `","connection_type":"http","connection_string":"` + upstream.URL + `/mcp","auth_type":"client_credentials",` +
			`"client_credentials":{"client_id":"bifrost","client_secret":"` + secret + `"}}`
	}

	t.Run("discovers and stores the token endpoint", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		p, err := oauth2.NewOAuth2Provider(h.store.ConfigStore, h.store.LiveStore, nil)
		require.NoError(t, err)
		h.store.OAuthProvider = p
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body("cc_ok", "good"), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		require.Len(t, mgr.added, 1)
		require.NotNil(t, mgr.added[0].ClientCredentials)
		assert.Equal(t, upstream.URL+"/token", mgr.added[0].ClientCredentials.TokenURL)
		stored, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "cc_ok")
		require.NoError(t, err)
		require.NotNil(t, stored.ClientCredentials)
		assert.Equal(t, upstream.URL+"/token", stored.ClientCredentials.TokenURL)
		assert.Equal(t, schemas.ClientSecretBasic, stored.ClientCredentials.AuthMethod)
	})
	t.Run("refused credentials fail the create", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		p, err := oauth2.NewOAuth2Provider(h.store.ConfigStore, h.store.LiveStore, nil)
		require.NoError(t, err)
		h.store.OAuthProvider = p
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body("cc_bad", "wrong"), "", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, "the token endpoint refused the client credentials: invalid_client")
		assert.Empty(t, mgr.added)
		_, lookupErr := h.store.ConfigStore.GetMCPClientByName(context.Background(), "cc_bad")
		assert.ErrorIs(t, lookupErr, configstore.ErrNotFound)
	})
	t.Run("the block is refused on another auth type", func(t *testing.T) {
		h, _ := newOpenAPITestHandler(t)
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
			`{"name":"hdr","connection_type":"http","connection_string":"`+upstream.URL+`/mcp","auth_type":"headers","client_credentials":{"client_id":"x","client_secret":"y"}}`, "", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, "client_credentials can only be set for client_credentials clients")
	})
}

// TestAddMCPClient_ClientCredentialsBlockRefusedBeforeOAuth pins that an OAuth
// create carrying a client_credentials block is refused before the OAuth flow
// starts, instead of storing a pending OAuth config that ignores the block.
func TestAddMCPClient_ClientCredentialsBlockRefusedBeforeOAuth(t *testing.T) {
	for _, authType := range []string{"oauth", "per_user_oauth"} {
		t.Run(authType, func(t *testing.T) {
			h, _, server := newLoopbackOAuthMCPHandler(t)
			body := func(name, extra string) string {
				return `{"name":"` + name + `","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + authType + `","oauth_config":{}` + extra + `}`
			}
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body("with_block", `,"client_credentials":{"client_id":"x","client_secret":"y"}`), "", false)
			require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
			assert.Contains(t, respBody, "client_credentials can only be set for client_credentials clients")
			assert.NotContains(t, respBody, "pending_oauth")

			status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body("without_block", ""), "", false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			assert.Contains(t, respBody, "pending_oauth", "the same create without the block starts OAuth")
		})
	}
}

// TestUpdateMCPClient_ClientCredentials pins update for client_credentials: a
// masked round trip keeps the stored secret, a cleared token_url cannot carry a
// masked secret to a newly discovered endpoint, a new secret is checked against
// the token endpoint before it is stored, and an unauthenticated edit cannot
// reach a private token endpoint.
func TestUpdateMCPClient_ClientCredentials(t *testing.T) {
	upstream := clientCredentialsUpstream(t)
	h, mgr := newOpenAPITestHandler(t)
	p, err := oauth2.NewOAuth2Provider(h.store.ConfigStore, h.store.LiveStore, nil)
	require.NoError(t, err)
	h.store.OAuthProvider = p
	ctx := context.Background()
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
		`{"name":"cc_upd","connection_type":"http","connection_string":"`+upstream.URL+`/mcp","auth_type":"client_credentials","client_credentials":{"client_id":"bifrost","client_secret":"good"}}`, "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	id := mgr.added[0].ID
	loadMCPClient(t, h, id)
	masked := schemas.NewSecretVar("good").Redacted().GetValue()
	update := func(block string) (int, string) {
		return doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"client_credentials":`+block+`}`, id, false)
	}
	storedSecret := func() string {
		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
		require.NoError(t, err)
		return row.ClientCredentials.ClientSecret.GetValue()
	}

	status, respBody = update(`{"token_url":"` + upstream.URL + `/token","client_id":"bifrost","client_secret":"` + masked + `","auth_method":"client_secret_basic"}`)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Equal(t, "good", storedSecret(), "a masked secret keeps the stored one")

	status, respBody = update(`{"token_url":"` + upstream.URL + `/token","client_id":"bifrost","client_secret":"` + masked + `","auth_method":"client_secret_basic","audience":"https://api.example.com"}`)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "https://api.example.com", row.ClientCredentials.Audience, "an audience-only edit is stored")

	status, respBody = update(`{"client_id":"bifrost","client_secret":"` + masked + `"}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "must be resent explicitly")

	status, respBody = update(`{"token_url":"` + upstream.URL + `/token","client_id":"bifrost","client_secret":"wrong"}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "refused the client credentials")
	assert.Equal(t, "good", storedSecret(), "a refused secret is not stored")

	// With the real dialer and loopback allowlisted, an admin-created client edited
	// with no credential check is resolved public-only, so the endpoint is not reached.
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})
	require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"client_credentials":{"token_url":"`+upstream.URL+`/token","client_id":"bifrost","client_secret":"good","scopes":["read"]}}`, id, true)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "could not obtain a token")
	row, err = h.store.ConfigStore.GetMCPClientByID(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, row.ClientCredentials.Scopes, "the refused block is not stored")
}

// TestAddMCPClient_AWSSigV4 pins create for aws_sigv4: the block is stored and
// handed to the manager, and an invalid or misplaced block, a header the signer
// owns, STDIO, or a caller with no credential check is refused with nothing stored.
func TestAddMCPClient_AWSSigV4(t *testing.T) {
	const gateway = "https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp"
	body := func(name, extra string) string {
		return `{"name":"` + name + `","connection_type":"http","connection_string":"` + gateway + `","auth_type":"aws_sigv4"` + extra + `}`
	}

	t.Run("stores the block", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
			body("sigv4_ok", `,"aws_sigv4":{"region":"us-east-1","role_arn":"arn:aws:iam::123456789012:role/gateway","external_id":"ext"}`), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		require.Len(t, mgr.added, 1)
		require.NotNil(t, mgr.added[0].AWSSigV4)
		assert.Equal(t, "us-east-1", mgr.added[0].AWSSigV4.Region.GetValue())
		stored, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "sigv4_ok")
		require.NoError(t, err)
		require.NotNil(t, stored.AWSSigV4)
		assert.Equal(t, "arn:aws:iam::123456789012:role/gateway", stored.AWSSigV4.RoleARN.GetValue())
		assert.Equal(t, "ext", stored.AWSSigV4.ExternalID.GetValue())
	})
	for name, tc := range map[string]struct {
		body, want string
	}{
		"missing block":                 {body("sigv4_none", ""), "aws_sigv4 is required for aws_sigv4 auth type"},
		"service outside the allowlist": {body("sigv4_s3", `,"aws_sigv4":{"region":"us-east-1","service":"s3"}`), "aws_sigv4.service must be one of"},
		"bad region":                    {body("sigv4_region", `,"aws_sigv4":{"region":"east"}`), "aws_sigv4.region must be an AWS region"},
		"authorization header":          {body("sigv4_hdr", `,"aws_sigv4":{"region":"us-east-1"},"headers":{"Authorization":"Bearer x"}`), "is set by the SigV4 signer and cannot be configured"},
		"forwarded x-amz header":        {body("sigv4_extra", `,"aws_sigv4":{"region":"us-east-1"},"allowed_extra_headers":["X-Amz-Target"]`), "it is set by the SigV4 signer"},
		"block on another type":         {`{"name":"hdr","connection_type":"http","connection_string":"` + gateway + `","auth_type":"headers","aws_sigv4":{"region":"us-east-1"}}`, "aws_sigv4 can only be set for aws_sigv4 clients"},
		"block on a per-user type":      {`{"name":"puh","connection_type":"http","connection_string":"` + gateway + `","auth_type":"per_user_headers","per_user_header_keys":["x-key"],"user_headers":{"x-key":"v"},"aws_sigv4":{"region":"us-east-1"}}`, "aws_sigv4 can only be set for aws_sigv4 clients"},
		"stdio":                         {`{"name":"sigv4_stdio","connection_type":"stdio","stdio_config":{"command":"server"},"auth_type":"aws_sigv4","aws_sigv4":{"region":"us-east-1"}}`, "is not supported for connection_type 'stdio'"},
	} {
		t.Run(name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, tc.body, "", false)
			require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
			assert.Contains(t, respBody, tc.want)
			assert.Empty(t, mgr.added)
		})
	}
	t.Run("a caller with no credential check is refused", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body("sigv4_open", `,"aws_sigv4":{"region":"us-east-1"}`), "", true)
		require.Equal(t, fasthttp.StatusForbidden, status, respBody)
		assert.Contains(t, respBody, "requires an authenticated admin session")
		assert.Empty(t, mgr.added)
	})
}

// TestUpdateMCPClient_AWSSigV4 pins update for aws_sigv4: a changed block is
// stored, a masked secret reference keeps the stored one, the signer's headers
// cannot be added later, the block is refused on other clients, and a caller with
// no credential check cannot change it.
func TestUpdateMCPClient_AWSSigV4(t *testing.T) {
	t.Setenv("SIGV4_TEST_ROLE", "arn:aws:iam::123456789012:role/from-env")
	h, mgr := newOpenAPITestHandler(t)
	ctx := context.Background()
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
		`{"name":"sigv4_upd","connection_type":"http","connection_string":"https://gw.gateway.bedrock-agentcore.us-east-1.amazonaws.com/mcp","auth_type":"aws_sigv4","aws_sigv4":{"region":"us-east-1","role_arn":"env.SIGV4_TEST_ROLE"}}`, "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
		`{"name":"plain_hdr","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers"}`, "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 2)
	id, otherID := mgr.added[0].ID, mgr.added[1].ID
	loadMCPClient(t, h, id)
	loadMCPClient(t, h, otherID)
	stored := func() *schemas.AWSSigV4Config {
		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
		require.NoError(t, err)
		return row.AWSSigV4
	}
	update := func(body string, bypassed bool) (int, string) {
		return doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, body, id, bypassed)
	}
	masked := stored().RoleARN.Redacted().GetValue()

	status, respBody = update(`{"aws_sigv4":{"region":"us-west-2","role_arn":"`+masked+`"}}`, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Equal(t, "us-west-2", stored().Region.GetValue())
	assert.True(t, stored().RoleARN.IsFromEnv(), "a masked role_arn keeps the stored env reference")
	require.Len(t, mgr.reconnected, 1, "a changed block reconnects the live client")
	require.NotNil(t, mgr.reconnected[0].AWSSigV4)
	assert.Equal(t, "us-west-2", mgr.reconnected[0].AWSSigV4.Region.GetValue())

	// Reload the live store so the update handler sees the now-stored region.
	loadMCPClient(t, h, id)
	status, respBody = update(`{"aws_sigv4":{"region":"us-west-2","role_arn":"`+masked+`"}}`, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Len(t, mgr.reconnected, 1, "an unchanged block does not reconnect")

	// A header the live connection sends is applied by reconnecting, without the unsigned pre-flight.
	status, respBody = update(`{"headers":{"X-Api-Key":"new"}}`, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.reconnected, 2, "a header edit reconnects the live client")
	apiKey := mgr.reconnected[1].Headers["X-Api-Key"]
	assert.Equal(t, "new", apiKey.GetValue())
	loadMCPClient(t, h, id)
	status, respBody = update(`{"headers":{"X-Api-Key":"new"}}`, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Len(t, mgr.reconnected, 2, "unchanged headers do not reconnect")

	status, respBody = update(`{"aws_sigv4":{"region":"us-west-2","service":"s3"}}`, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "aws_sigv4.service must be one of")

	status, respBody = update(`{"headers":{"X-Amz-Security-Token":"forged"}}`, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "X-Amz-Security-Token")
	assert.Contains(t, respBody, "is set by the SigV4 signer and cannot be configured")

	status, respBody = update(`{"aws_sigv4":{"region":"eu-west-1"}}`, true)
	require.Equal(t, fasthttp.StatusForbidden, status, respBody)
	assert.Equal(t, "us-west-2", stored().Region.GetValue(), "a refused update changes nothing")

	status, respBody = update(`{"tls_config":{"insecure_skip_verify":true}}`, true)
	require.Equal(t, fasthttp.StatusForbidden, status, "a caller with no credential check cannot weaken TLS: "+respBody)
	assert.Contains(t, respBody, "Changing the TLS settings of an aws_sigv4 MCP client")
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, row.TLSConfig, "a refused TLS edit changes nothing")
	status, respBody = update(`{"tls_config":{"insecure_skip_verify":true}}`, false)
	require.Equal(t, fasthttp.StatusOK, status, "an admin may change it: "+respBody)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"aws_sigv4":{"region":"us-east-1"}}`, otherID, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "aws_sigv4 can only be set for aws_sigv4 clients")
}

// TestAddMCPClient_OmittedAuthTypeRunsAsStored pins that a client created
// without an auth_type reaches the runtime with the auth_type its stored row
// carries, headers, so it connects the same way before and after a restart. The
// runtime used to get an empty auth_type, which connects with a persistent
// connection, while the reloaded row connects per call.
func TestAddMCPClient_OmittedAuthTypeRunsAsStored(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	body := `{"name":"no_auth_type","connection_type":"http","connection_string":"http://127.0.0.1:9/mcp","tools_to_execute":["*"]}`
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	stored, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "no_auth_type")
	require.NoError(t, err)
	assert.Equal(t, string(schemas.MCPAuthTypeHeaders), stored.AuthType, "the stored row")
	assert.Equal(t, stored.AuthType, string(mgr.added[0].AuthType), "the runtime config matches the stored row")
}

// TestAddMCPClient_PerUserAuthTypeNeedsHTTP pins that the per-user auth types,
// which open a new streamable HTTP connection for each call, are refused at
// create on SSE and STDIO, where that connection cannot be made, before anything
// is stored or verified.
func TestAddMCPClient_PerUserAuthTypeNeedsHTTP(t *testing.T) {
	targets := map[string]string{
		"sse":   `"connection_string":"http://127.0.0.1:9/sse"`,
		"stdio": `"stdio_config":{"command":"true"}`,
	}
	for _, authType := range []string{"per_user_oauth", "per_user_headers", "token_exchange"} {
		for connectionType, target := range targets {
			t.Run(authType+"_"+connectionType, func(t *testing.T) {
				h, mgr := newOpenAPITestHandler(t)
				name := authType + "_" + connectionType
				body := fmt.Sprintf(`{"name":%q,"connection_type":%q,%s,"auth_type":%q,"per_user_header_keys":["x-key"],"user_headers":{"x-key":"v"}}`, name, connectionType, target, authType)
				status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
				require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
				assert.Contains(t, respBody, fmt.Sprintf(`auth_type \"%s\" is not supported for connection_type '%s' (use connection_type 'http')`, authType, connectionType))
				assert.Empty(t, mgr.added, "the runtime is not asked to connect")
				_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), name)
				assert.ErrorIs(t, err, configstore.ErrNotFound, "no row is stored")
			})
		}
	}
}

// TestUpdateMCPClient_RenameToATakenNameIs409 pins that renaming a client to
// another client's name answers 409, like creating one with that name, and
// applies nothing. It was a 500.
func TestUpdateMCPClient_RenameToATakenNameIs409(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	for _, name := range []string{"petstore", "petstore_b"} {
		createBody, _ := json.Marshal(map[string]any{
			"name": name, "connection_type": "openapi", "auth_type": "none",
			"tools_to_execute": []string{"listPets"},
			"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
		})
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
	}
	second := mgr.added[1]

	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"petstore"}`, second.ID, false)
	require.Equal(t, fasthttp.StatusConflict, status, respBody)
	assert.Contains(t, respBody, "An MCP client with this name already exists")
	assert.Empty(t, mgr.updated, "the runtime client is not touched")
	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), second.ID)
	require.NoError(t, err)
	assert.Equal(t, "petstore_b", stored.Name, "the stored row keeps its name")
}

// TestAddMCPClient_IgnoresToolPricing pins that create does not take
// tool_pricing; prices are set with an update. A price taken from the create
// body was never stored, yet sat in the running config until the next edit
// stored and applied it.
func TestAddMCPClient_IgnoresToolPricing(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"tool_pricing":     map[string]float64{"listPets": 0.25},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	assert.Empty(t, mgr.added[0].ToolPricing)
}

// TestGetMCPClients_ReturnsMaxInstructionsLength pins that the client list carries
// a client's max_instructions_length, so a reader sees the stored cap and an edit
// that sends the listed config back keeps it. The list used to leave it out.
func TestGetMCPClients_ReturnsMaxInstructionsLength(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	h.client = newVerificationRuntime(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute":        []string{"listPets"},
		"max_instructions_length": 50,
		"openapi_config":          map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)

	status, respBody = doMCPRequest(t, h.getMCPClients, fasthttp.MethodGet, "", "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	var list struct {
		Clients []MCPClientResponse `json:"clients"`
	}
	require.NoError(t, json.Unmarshal([]byte(respBody), &list), respBody)
	require.Len(t, list.Clients, 1)
	assert.Equal(t, 50, list.Clients[0].Config.MaxInstructionsLength)
}

// TestMCPClientDescription pins the description on create and update, in both the runtime config and
// the stored row: create trims it; an update that omits it keeps it, one that sends it replaces it,
// and "" clears it; and a description longer than schemas.MaxMCPClientDescriptionLength characters
// or not on one line is answered 400 before anything is stored or applied.
func TestMCPClientDescription(t *testing.T) {
	invalid := []struct{ name, description, wantErr string }{
		{"too long", strings.Repeat("é", schemas.MaxMCPClientDescriptionLength+1), "description must be at most 200 characters"},
		{"control character", "Dashboards\nalerts", "description must be a single line without control characters"},
		{"line separator", "Dashboards\u2028alerts", "description must be a single line without control characters"},
	}
	h, mgr := newOpenAPITestHandler(t)
	create := func(description string) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"name": "petstore", "connection_type": "openapi", "auth_type": "none",
			"description":      description,
			"tools_to_execute": []string{"listPets"},
			"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
		})
		return doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	}

	for _, tc := range invalid {
		status, respBody := create(tc.description)
		require.Equal(t, fasthttp.StatusBadRequest, status, "create %s: %s", tc.name, respBody)
		assert.Contains(t, respBody, tc.wantErr, "create %s", tc.name)
	}
	require.Empty(t, mgr.added, "a refused create applies nothing")

	status, respBody := create("  Pets: list, adopt and return  ")
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	id := mgr.added[0].ID
	stored := func() string {
		row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
		require.NoError(t, err)
		return row.Description
	}
	assert.Equal(t, "Pets: list, adopt and return", mgr.added[0].Description, "create trims the description")
	assert.Equal(t, "Pets: list, adopt and return", stored(), "create stores the trimmed description")

	for _, tc := range invalid {
		body, _ := json.Marshal(map[string]any{"description": tc.description})
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, string(body), id, false)
		require.Equal(t, fasthttp.StatusBadRequest, status, "update %s: %s", tc.name, respBody)
		assert.Contains(t, respBody, tc.wantErr, "update %s", tc.name)
	}
	require.Empty(t, mgr.updated, "a refused update applies nothing")
	assert.Equal(t, "Pets: list, adopt and return", stored(), "a refused update stores nothing")

	for _, tc := range []struct{ name, body, want string }{
		{"omitted keeps it", `{"name":"petstore_renamed"}`, "Pets: list, adopt and return"},
		{"sent replaces it", `{"description":" Pet adoption "}`, "Pet adoption"},
		{"empty clears it", `{"description":""}`, ""},
	} {
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, tc.body, id, false)
		require.Equal(t, fasthttp.StatusOK, status, "%s: %s", tc.name, respBody)
		assert.Equal(t, tc.want, mgr.updated[len(mgr.updated)-1].Description, "%s: runtime config", tc.name)
		assert.Equal(t, tc.want, stored(), "%s: stored row", tc.name)
	}
}

// dialFailingUpdateManager follows every row the handler wrote, then reports the
// connect that followed as failed, as the runtime does for a client whose upstream
// is down: the record is loaded and the client kept with a checker retrying.
type dialFailingUpdateManager struct {
	*openAPIRecordingManager
}

// ReloadMCPClient loads the row and reports its connect as failed.
func (m *dialFailingUpdateManager) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := m.openAPIRecordingManager.ReloadMCPClient(ctx, id, opts...); err != nil {
		return err
	}
	return lib.NotApplied(livestore.KindMCPClient, id, fmt.Errorf("mcp client enabled, but establishing its connection failed for '%s': connection refused", id))
}

// TestUpdateMCPClient_FailedConnectKeepsTheSavedEdit checks that an update whose connect fails after
// the write answers the saved-but-not-applied 500, keeps the stored edit, and records it once.
func TestUpdateMCPClient_FailedConnectKeepsTheSavedEdit(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	id := mgr.added[0].ID
	h.manager = withEvictions(&dialFailingUpdateManager{openAPIRecordingManager: mgr}, &evictionLog{})

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPut)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"name":"petstore_renamed"}`)
	rctx := initCtx(&req)
	rctx.SetUserValue("id", id)
	h.updateMCPClient(rctx)

	body := string(rctx.Response.Body())
	require.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), body)
	assert.Contains(t, body, "MCP client updated in database but failed to reload in-memory state")
	assert.Contains(t, body, `"code":"`+SavedNotAppliedCode+`"`)
	assert.NotContains(t, body, "partial_success")
	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "petstore_renamed", stored.Name, "the edit stays saved")
	require.NotEmpty(t, mgr.updated)
	assert.Equal(t, "petstore_renamed", mgr.updated[len(mgr.updated)-1].Name, "memory holds the saved edit")
	requireSingleAuditChange(t, rctx, "mcp_client.updated")
}

// TestAddMCPClient_RefusedCheckStoresNothing checks that a create whose check against the upstream
// fails answers 422 and stores nothing, so memory and the runtime are not asked to follow anything.
func TestAddMCPClient_RefusedCheckStoresNothing(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	rec := &connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: errors.New("upstream answered 401")}
	h.manager = rec
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
		`{"name":"notes","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers","headers":{"X-Api-Key":"wrong"}}`, "", false)
	require.Equal(t, fasthttp.StatusUnprocessableEntity, status, respBody)
	assert.Contains(t, respBody, "The MCP server refused the connection, so nothing was saved")
	require.Len(t, rec.verified, 1, "the client is checked before the write")
	checkedKey := rec.verified[0].Headers["X-Api-Key"]
	assert.Equal(t, "wrong", checkedKey.GetValue(), "with its own credential")
	assert.Empty(t, mgr.added, "memory and the runtime follow nothing")
	_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "notes")
	assert.ErrorIs(t, err, configstore.ErrNotFound, "nothing was stored")
}

// TestAddMCPClient_ATakenNameOrSlugAnswers409BeforeTheCheck checks that a create naming a client
// or an endpoint slug another client already has answers 409 without connecting to the upstream,
// so the conflict is reported even when the upstream would refuse the connection.
func TestAddMCPClient_ATakenNameOrSlugAnswers409BeforeTheCheck(t *testing.T) {
	for _, tc := range []struct{ name, body, message string }{
		{"name", `{"name":"notes","endpoint_slug":"other-notes","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"none"}`, "An MCP client with this name already exists"},
		{"slug", `{"name":"notes_two","endpoint_slug":"notes","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"none"}`, "An MCP endpoint with this slug already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			storeMCPClient(t, h, &schemas.MCPClientConfig{
				ID: "client-notes", Name: "notes", EndpointSlug: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
				ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
			})
			rec := &connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: errors.New("dial tcp: connection refused")}
			h.manager = rec
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, tc.body, "", false)
			require.Equal(t, fasthttp.StatusConflict, status, respBody)
			assert.Contains(t, respBody, tc.message)
			assert.Empty(t, rec.verified, "the upstream is not contacted")
		})
	}
}

// TestAddMCPClient_ClientCredentialsChecksTheNameBeforeTheToken checks that a client_credentials
// create naming a client another client already has answers 409 before its token is requested, so
// the conflict is reported even when the token endpoint would refuse the credentials.
func TestAddMCPClient_ClientCredentialsChecksTheNameBeforeTheToken(t *testing.T) {
	upstream := clientCredentialsUpstream(t)
	h, mgr := newOpenAPITestHandler(t)
	p, err := oauth2.NewOAuth2Provider(h.store.ConfigStore, h.store.LiveStore, nil)
	require.NoError(t, err)
	h.store.OAuthProvider = p
	storeMCPClient(t, h, &schemas.MCPClientConfig{
		ID: "client-notes", Name: "notes", EndpointSlug: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
	})
	rec := &connectionEditRecorder{openAPIRecordingManager: mgr}
	h.manager = rec
	body := `{"name":"notes","endpoint_slug":"other-notes","connection_type":"http","connection_string":"` + upstream.URL + `/mcp","auth_type":"client_credentials",` +
		`"client_credentials":{"client_id":"bifrost","client_secret":"wrong"}}`
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
	require.Equal(t, fasthttp.StatusConflict, status, respBody)
	assert.Contains(t, respBody, "An MCP client with this name already exists")
	assert.Empty(t, rec.verified, "the upstream is not contacted")
}

// TestUpdateMCPClient_RenameToATakenNameIs409BeforeTheCheck checks that an edit renaming a client
// to another client's name answers 409 before the edit is checked against the upstream, so the
// conflict is reported even when the upstream would refuse the connection, and changes nothing.
func TestUpdateMCPClient_RenameToATakenNameIs409BeforeTheCheck(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	for _, name := range []string{"notes", "wiki"} {
		storeMCPClient(t, h, &schemas.MCPClientConfig{
			ID: "client-" + name, Name: name, EndpointSlug: name, ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
			ConnectionString: schemas.NewSecretVar("https://mcp.example.com/" + name), Disabled: name == "wiki",
		})
	}
	rec := &connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: errors.New("dial tcp: connection refused")}
	h.manager = withEvictions(rec, &evictionLog{})
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"notes","disabled":false}`, "client-wiki", false)
	require.Equal(t, fasthttp.StatusConflict, status, respBody)
	assert.Contains(t, respBody, "An MCP client with this name already exists")
	assert.Empty(t, rec.verified, "the upstream is not contacted")
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), "client-wiki")
	require.NoError(t, err)
	assert.Equal(t, "wiki", row.Name, "the client keeps its name")
	assert.True(t, row.Disabled, "and stays disabled")
}

// TestMCPClient_AStdioCommandNotFoundAnswers400 checks that a stdio client whose command the check
// before the write does not find is refused with 400 and nothing changed, on a create and on an
// enable.
func TestMCPClient_AStdioCommandNotFoundAnswers400(t *testing.T) {
	notFound := fmt.Errorf("%w: %w", schemas.ErrMCPStdioCommandUnavailable, errors.New(`exec: "no-such-binary": executable file not found in $PATH`))
	t.Run("create", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		h.manager = &connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: notFound}
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
			`{"name":"notes","connection_type":"stdio","auth_type":"none","stdio_config":{"command":"no-such-binary"}}`, "", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, `The stdio command cannot be started, so nothing was saved: exec: \"no-such-binary\": executable file not found in $PATH`)
		assert.Empty(t, mgr.added, "memory and the runtime follow nothing")
		_, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "notes")
		assert.ErrorIs(t, err, configstore.ErrNotFound, "nothing was stored")
	})
	t.Run("enable", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		storeMCPClient(t, h, &schemas.MCPClientConfig{
			ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeSTDIO, AuthType: schemas.MCPAuthTypeNone,
			StdioConfig: &schemas.MCPStdioConfig{Command: "no-such-binary"}, Disabled: true,
		})
		h.manager = withEvictions(&connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: notFound}, &evictionLog{})
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"disabled":false}`, "client-notes", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, "The stdio command cannot be started, so the client was not enabled and nothing was changed: ")
		row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), "client-notes")
		require.NoError(t, err)
		assert.True(t, row.Disabled, "the client stays disabled")
	})
}

// TestAddMCPClient_FailedConnectKeepsTheClient checks that a create whose connect fails once its row
// is written keeps the row and the record memory loaded, records the create once and answers the
// saved-but-not-applied 500, for a client the check can dial and for a stdio client whose command
// the check finds but whose process does not start.
func TestAddMCPClient_FailedConnectKeepsTheClient(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"http", `{"name":"notes","connection_type":"http","connection_string":"https://mcp.example.com/mcp","auth_type":"headers","headers":{"X-Api-Key":"v1"}}`},
		{"stdio", `{"name":"notes","connection_type":"stdio","auth_type":"none","stdio_config":{"command":"true"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			h.manager = &dialFailingUpdateManager{openAPIRecordingManager: mgr}
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBodyString(tc.body)
			rctx := initCtx(&req)
			h.addMCPClient(rctx)

			body := string(rctx.Response.Body())
			require.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), body)
			assert.Contains(t, body, "MCP client created in database but failed to reload in-memory state")
			assert.Contains(t, body, `"code":"`+SavedNotAppliedCode+`"`)
			row, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "notes")
			require.NoError(t, err, "the client stays saved")
			require.Len(t, mgr.added, 1, "memory holds the saved client")
			assert.Equal(t, row.ClientID, mgr.added[0].ID)
			requireSingleAuditChange(t, rctx, "mcp_client.created")
		})
	}
}

// TestUpdateMCPClient_EnableWhoseConnectFailsStaysEnabled checks that enabling a client whose check
// passed but whose connect fails once the row is written keeps it enabled in the row and in memory,
// and answers the saved-but-not-applied 500: the runtime keeps retrying it.
func TestUpdateMCPClient_EnableWhoseConnectFailsStaysEnabled(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	storeMCPClient(t, h, &schemas.MCPClientConfig{
		ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"), Disabled: true,
	})
	h.manager = withEvictions(&dialFailingUpdateManager{openAPIRecordingManager: mgr}, &evictionLog{})

	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"disabled":false}`, "client-notes", false)
	require.Equal(t, fasthttp.StatusInternalServerError, status, respBody)
	assert.Contains(t, respBody, `"code":"`+SavedNotAppliedCode+`"`)
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), "client-notes")
	require.NoError(t, err)
	assert.False(t, row.Disabled, "the enable stays saved")
	require.NotEmpty(t, mgr.updated)
	assert.False(t, mgr.updated[len(mgr.updated)-1].Disabled, "memory holds the enabled client")
}

// reconnectRecordingMCPManager records reconnect calls and answers them as the
// server does for an id it has no config for.
type reconnectRecordingMCPManager struct {
	MCPManager
	reconnected []string
}

// ReconnectMCPClient records the id and reports it unknown.
func (m *reconnectRecordingMCPManager) ReconnectMCPClient(_ context.Context, id string) error {
	m.reconnected = append(m.reconnected, id)
	return fmt.Errorf("MCP client '%s' not found", id)
}

// TestReconnectMCPClient_UnknownIDIsNotFound pins that reconnecting an id no
// client has answers 404, like refreshing its tools, without reaching the
// runtime. It was a 500.
func TestReconnectMCPClient_UnknownIDIsNotFound(t *testing.T) {
	SetLogger(&mockLogger{})
	mgr := &reconnectRecordingMCPManager{}
	h := &MCPHandler{
		store:             libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t), ConfigStore: newRealOAuth2Store(t), MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}}),
		manager:           mgr,
		governanceManager: pricingOverrideTestGovernanceManager{},
	}
	status, respBody := doMCPRequest(t, h.reconnectMCPClient, fasthttp.MethodPost, "", "no-such-client", false)
	require.Equal(t, fasthttp.StatusNotFound, status, respBody)
	assert.Contains(t, respBody, "mcp client not found")
	assert.Empty(t, mgr.reconnected)
}

// newLoopbackOAuthMCPHandler returns an MCP handler whose OAuth creates discover
// against a loopback authorization server the private allowlist permits.
func newLoopbackOAuthMCPHandler(t *testing.T) (*MCPHandler, *oauth2.OAuth2Provider, *httptest.Server) {
	t.Helper()
	SetLogger(&mockLogger{})
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})
	require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
	server := newLoopbackOAuthMCPServer(t)
	store := newRealOAuth2Store(t)
	provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider, MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
	return &MCPHandler{store: cfg, manager: failingMCPManager{}, oauthHandler: newMCPOAuthHandler(t, provider, cfg), governanceManager: pricingOverrideTestGovernanceManager{}}, provider, server
}

// TestAddMCPClient_OAuthRefusesATakenNameOrSlugBeforeAuthorizing pins that an
// OAuth create whose name or endpoint slug is already taken answers 409 at
// create, before anyone is sent to consent. The conflict used to surface only
// when the flow was completed.
func TestAddMCPClient_OAuthRefusesATakenNameOrSlugBeforeAuthorizing(t *testing.T) {
	for _, tc := range []struct {
		name, authType, body, want string
	}{
		{name: "oauth, same name", authType: "oauth", body: `"name":"taken"`, want: "An MCP endpoint with this slug already exists"},
		{name: "per-user OAuth, same name", authType: "per_user_oauth", body: `"name":"taken"`, want: "An MCP endpoint with this slug already exists"},
		{name: "oauth, another name with the taken slug", authType: "oauth", body: `"name":"other","endpoint_slug":"taken"`, want: "An MCP endpoint with this slug already exists"},
		{name: "oauth, same name with another slug", authType: "oauth", body: `"name":"taken","endpoint_slug":"other"`, want: "An MCP client with this name already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, server := newLoopbackOAuthMCPHandler(t)
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(context.Background(), &schemas.MCPClientConfig{
				ID: "taken-id", Name: "taken", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("https://taken.example.com/mcp"), AuthType: schemas.MCPAuthTypeNone,
			}, nil))
			body := `{` + tc.body + `,"connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + tc.authType + `","oauth_config":{}}`
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
			require.Equal(t, fasthttp.StatusConflict, status, respBody)
			assert.Contains(t, respBody, tc.want)
			assert.NotContains(t, respBody, "authorize_url")
		})
	}
}

// TestAddMCPClient_OAuthKeepsTheEndpointSlug pins that an OAuth create's
// endpoint_slug is kept for the client its completion creates. It was dropped,
// so the client got the slug derived from its name.
func TestAddMCPClient_OAuthKeepsTheEndpointSlug(t *testing.T) {
	for _, authType := range []string{"oauth", "per_user_oauth"} {
		t.Run(authType, func(t *testing.T) {
			h, provider, server := newLoopbackOAuthMCPHandler(t)
			body := `{"name":"slugged","endpoint_slug":"custom-slug","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"` + authType + `","oauth_config":{}}`
			status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, body, "", false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			var resp struct {
				OauthConfigID string `json:"oauth_config_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(respBody), &resp))
			pending, err := provider.GetPendingMCPClient(resp.OauthConfigID)
			require.NoError(t, err)
			require.NotNil(t, pending)
			assert.Equal(t, "custom-slug", pending.EndpointSlug)
		})
	}
}

// TestRevokeOAuthConfig_UnknownIDIsNotFound pins that deleting an OAuth config
// id that does not exist answers 404. It was a 500 reading
// "oauth config not found: %!w(<nil>)".
func TestRevokeOAuthConfig_UnknownIDIsNotFound(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: &configstore.ClientConfig{}})
	h := newMCPOAuthHandler(t, provider, cfg)
	status, respBody := doMCPRequest(t, h.revokeOAuthConfig, fasthttp.MethodDelete, "", "no-such-config", false)
	require.Equal(t, fasthttp.StatusNotFound, status, respBody)
	assert.Contains(t, respBody, "oauth config not found")
	assert.NotContains(t, respBody, "%!w")
}

// TestAddMCPClient_OAuthURLsCarryBasePath pins that the complete_url and status_url
// handed back from an OAuth bootstrap are prefixed with server.base_path: an API
// client behind a prefix-routing proxy follows them as given, so a root-relative
// path would land outside the prefix and 404. At the domain root they are unchanged.
func TestAddMCPClient_OAuthURLsCarryBasePath(t *testing.T) {
	oauth2.SetDiscoveryDialContextForTests(nil)
	t.Cleanup(func() {
		oauth2.SetDiscoveryDialContextForTests((&net.Dialer{}).DialContext)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil))
	})
	require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))

	for _, tc := range []struct {
		basePath, wantPrefix string
	}{
		{basePath: "", wantPrefix: ""},
		{basePath: "/bifrost", wantPrefix: "/bifrost"},
	} {
		t.Run("base_path="+tc.basePath, func(t *testing.T) {
			SetLogger(&mockLogger{})
			lib.SetBasePath(tc.basePath)
			t.Cleanup(func() { lib.SetBasePath("") })
			server, _ := newLoopbackOAuthMCPServerWithCIMD(t, true)
			store := newRealOAuth2Store(t)
			provider := newTestOAuthProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store, OAuthProvider: provider}, libtest.Settings{Client: &configstore.ClientConfig{
				MCPExternalClientURL: schemas.NewSecretVar("https://bifrost.example.com" + tc.basePath),
			}})
			h := &MCPHandler{store: cfg, manager: failingMCPManager{}, oauthHandler: newMCPOAuthHandler(t, provider, cfg), governanceManager: pricingOverrideTestGovernanceManager{}}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.Header.SetHost("bifrost.example.com")
			req.SetBodyString(`{"name":"bp_oauth","connection_type":"http","connection_string":"` + server.URL + `/mcp","auth_type":"oauth","oauth_config":{}}`)
			ctx := initCtx(&req)
			h.addMCPClient(ctx)

			body := string(ctx.Response.Body())
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), body)
			var resp struct {
				OAuthConfigID string `json:"oauth_config_id"`
				CompleteURL   string `json:"complete_url"`
				StatusURL     string `json:"status_url"`
			}
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			assert.Equal(t, tc.wantPrefix+"/api/mcp/client/"+resp.OAuthConfigID+"/complete-oauth", resp.CompleteURL)
			assert.True(t, strings.HasPrefix(resp.StatusURL, tc.wantPrefix+"/api/oauth/config/"+resp.OAuthConfigID+"/status"), resp.StatusURL)
		})
	}
}

// TestAddMCPClient_PerUserHeadersKeepsTLSConfig: a per_user_headers client keeps
// its tls_config. Verification dials with the config handed to the runtime, so
// without it a server behind a custom CA failed verification and the client
// could not be created.
func TestAddMCPClient_PerUserHeadersKeepsTLSConfig(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	caPEM := testCACertPEM(t)

	body, err := json.Marshal(map[string]any{
		"name": "acme_tls", "connection_type": "http", "connection_string": "https://127.0.0.1:1/mcp",
		"auth_type": "per_user_headers", "per_user_header_keys": []string{"X-Api-Key"},
		"user_headers": map[string]string{"X-Api-Key": "sample-key"}, "tools_to_execute": []string{"*"},
		"tls_config": map[string]any{"ca_cert_pem": caPEM},
	})
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	require.NotNil(t, mgr.added[0].TLSConfig, "verification and the runtime see the tls_config")
	assert.Equal(t, caPEM, mgr.added[0].TLSConfig.CACertPEM.GetValue())

	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), mgr.added[0].ID)
	require.NoError(t, err)
	require.NotNil(t, stored.TLSConfig, "the stored client keeps the tls_config")
	assert.Equal(t, caPEM, stored.TLSConfig.CACertPEM.GetValue())
}

// testCACertPEM returns a real certificate in PEM form, a CA bundle every MCP client validator
// accepts: the one an httptest TLS server serves.
func testCACertPEM(t *testing.T) string {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

// caCertPEMBody is an MCP client update body that sets only the TLS CA bundle to caPEM.
func caCertPEMBody(caPEM string) string {
	body, _ := json.Marshal(map[string]any{"tls_config": map[string]any{"ca_cert_pem": caPEM}})
	return string(body)
}

// TestMCPClientWritesRefuseARecordTheValidatorRefuses pins that a create and an update check the
// record they are about to store with mcp.ValidateClientConfig, the validator the runtime runs again
// before it adds or edits a client: a record it refuses (here a CA bundle that is no certificate)
// answers 400, and nothing is stored or handed to the runtime.
func TestMCPClientWritesRefuseARecordTheValidatorRefuses(t *testing.T) {
	const notACert = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	t.Run("create", func(t *testing.T) {
		h, mgr := newOpenAPITestHandler(t)
		body, err := json.Marshal(map[string]any{
			"name": "acme_tls", "connection_type": "http", "connection_string": "https://127.0.0.1:1/mcp",
			"auth_type": "headers", "headers": map[string]string{"X-Key": "v1"}, "tools_to_execute": []string{"*"},
			"tls_config": map[string]any{"ca_cert_pem": notACert},
		})
		require.NoError(t, err)
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, "tls_config.ca_cert_pem is not a valid PEM certificate")
		assert.Empty(t, mgr.added, "the runtime was handed nothing")
		_, err = h.store.ConfigStore.GetMCPClientByName(context.Background(), "acme_tls")
		assert.ErrorIs(t, err, configstore.ErrNotFound, "nothing was stored")
	})
	t.Run("update", func(t *testing.T) {
		h, rec, id := newConnectionEditHandler(t, "http", nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, caCertPEMBody(notACert), id, false)
		require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
		assert.Contains(t, respBody, "tls_config.ca_cert_pem is not a valid PEM certificate")
		assert.Empty(t, rec.verified, "the upstream is not tried with a record the validator refuses")
		assert.Empty(t, rec.updated, "the runtime was not updated")
		stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
		require.NoError(t, err)
		assert.Nil(t, stored.TLSConfig, "the stored client keeps its TLS settings")
	})
}

// connectionEditRecorder stands in for the runtime on a client edit: it answers
// VerifyMCPClient with verifyErr and records the configs the check before the
// write tried and the records the live client was reconnected with.
type connectionEditRecorder struct {
	*openAPIRecordingManager
	verifyErr error
	applyErr  error
	verified  []*schemas.MCPClientConfig
	applied   []*schemas.MCPClientConfig
}

// VerifyMCPClient records the config it was asked to try and answers verifyErr.
func (m *connectionEditRecorder) VerifyMCPClient(_ context.Context, c *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	m.verified = append(m.verified, c)
	if m.verifyErr != nil {
		return nil, m.verifyErr
	}
	return &schemas.MCPDiscovery{}, nil
}

// ReloadMCPClientCredentials re-reads the client's row and records the record the live client is
// reconnected with, the one memory then holds, and answers applyErr.
func (m *connectionEditRecorder) ReloadMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := m.refreshHeld(ctx, id, opts...); err != nil {
		return err
	}
	m.applied = append(m.applied, m.heldMCPClient(id))
	return m.applyErr
}

// newConnectionEditHandler creates a sticky headers client of connectionType
// through the handler, then puts a connectionEditRecorder answering verifyErr
// in front of the runtime. It returns the handler, the recorder and the id.
func newConnectionEditHandler(t *testing.T, connectionType string, verifyErr error) (*MCPHandler, *connectionEditRecorder, string) {
	t.Helper()
	h, mgr := newOpenAPITestHandler(t)
	url := "https://upstream.example/mcp"
	if connectionType == "sse" {
		url = "https://upstream.example/sse"
	}
	createBody, _ := json.Marshal(map[string]any{
		"name": "edited", "connection_type": connectionType, "connection_string": url, "auth_type": "headers",
		"headers": map[string]string{"X-Key": "v1"}, "tools_to_execute": []string{"*"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	rec := &connectionEditRecorder{openAPIRecordingManager: mgr, verifyErr: verifyErr}
	h.manager = rec
	return h, rec, mgr.added[0].ID
}

// TestUpdateMCPClient_TLSEditIsTriedThenApplied: a TLS edit on a client with a
// live connection is tried against the upstream first, then applied to the
// live client by redialing, as a header edit is. It used to be stored only, so
// the open connection kept the old settings until something else redialed.
func TestUpdateMCPClient_TLSEditIsTriedThenApplied(t *testing.T) {
	pemB := testCACertPEM(t)
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, caCertPEMBody(pemB), id, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, rec.verified, 1, "the edit is tried first")
	assert.Equal(t, pemB, rec.verified[0].TLSConfig.CACertPEM.GetValue())
	require.Len(t, rec.applied, 1, "then applied to the live client")
	assert.Equal(t, pemB, rec.applied[0].TLSConfig.CACertPEM.GetValue())
}

// TestUpdateMCPClient_RejectedTLSEditChangesNothing: a TLS edit the upstream
// cannot be reached with is refused with 422 and nothing is stored or applied.
func TestUpdateMCPClient_RejectedTLSEditChangesNothing(t *testing.T) {
	pemB := testCACertPEM(t)
	h, rec, id := newConnectionEditHandler(t, "http", errors.New("x509: certificate signed by unknown authority"))
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, caCertPEMBody(pemB), id, false)
	require.Equal(t, fasthttp.StatusUnprocessableEntity, status, respBody)
	assert.Contains(t, respBody, "The new TLS settings were rejected by the MCP server, so nothing was changed")
	assert.Empty(t, rec.updated, "the runtime was not updated")
	assert.Empty(t, rec.applied, "the live client was not redialed")
	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, stored.TLSConfig, "the stored client keeps its TLS settings")
}

// TestUpdateMCPClient_FailedTLSApplyKeepsTheSavedEdit: a TLS edit that passed its check but could
// not be applied to the live client stays stored, and the answer is the saved-but-not-applied 500.
func TestUpdateMCPClient_FailedTLSApplyKeepsTheSavedEdit(t *testing.T) {
	pemB := testCACertPEM(t)
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	rec.applyErr = lib.NotApplied(livestore.KindMCPClient, id, errors.New("dial tcp: connection refused"))
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, caCertPEMBody(pemB), id, false)
	require.Equal(t, fasthttp.StatusInternalServerError, status, respBody)
	assert.Contains(t, respBody, "MCP client updated in database but failed to reload in-memory state")
	assert.Contains(t, respBody, `"code":"`+SavedNotAppliedCode+`"`)
	require.Len(t, rec.applied, 1, "the live client was tried")
	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, stored.TLSConfig, "the edit is stored")
	assert.Equal(t, pemB, stored.TLSConfig.CACertPEM.GetValue())
}

// TestUpdateMCPClient_UnchangedTLSIsNotReapplied: sending TLS settings that dial
// the same way, as an editor saving an untouched form does, neither tries nor
// redials anything. Neither does an edit that leaves the connection settings out.
func TestUpdateMCPClient_UnchangedTLSIsNotReapplied(t *testing.T) {
	for _, body := range []string{`{"tls_config":{"insecure_skip_verify":false}}`, `{"allowed_extra_headers":["x-tenant"]}`} {
		h, rec, id := newConnectionEditHandler(t, "http", nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, body, id, false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		assert.Empty(t, rec.verified, body)
		assert.Empty(t, rec.applied, body)
	}
}

// TestUpdateMCPClient_ConnectionEditIsAppliedWhenTheRunningClientDiffers: an edit
// whose headers or TLS settings the stored row already holds, while the running
// client still dials with the earlier ones, is tried and applied to the live
// client: the redial compares with the running client, not the row.
func TestUpdateMCPClient_ConnectionEditIsAppliedWhenTheRunningClientDiffers(t *testing.T) {
	pemB := testCACertPEM(t)
	for _, tc := range []struct {
		name  string
		store func(row *configtables.TableMCPClient)
		body  string
	}{
		{"headers", func(row *configtables.TableMCPClient) {
			row.Headers = map[string]schemas.SecretVar{"X-Key": *schemas.NewSecretVar("v2")}
		}, `{"headers":{"X-Key":"v2"}}`},
		{"tls", func(row *configtables.TableMCPClient) {
			row.TLSConfig = &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(pemB)}
		}, caCertPEMBody(pemB)},
		{"headers the edit leaves out", func(row *configtables.TableMCPClient) {
			row.Headers = map[string]schemas.SecretVar{"X-Key": *schemas.NewSecretVar("v2")}
		}, `{"allowed_extra_headers":["x-tenant"]}`},
		{"tls the edit leaves out", func(row *configtables.TableMCPClient) {
			row.TLSConfig = &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(pemB)}
		}, `{"allowed_extra_headers":["x-tenant"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, rec, id := newConnectionEditHandler(t, "http", nil)
			ctx := context.Background()
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
			require.NoError(t, err)
			tc.store(row)
			require.NoError(t, h.store.ConfigStore.UpdateMCPClientConfig(ctx, id, row))

			status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, tc.body, id, false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			assert.Len(t, rec.verified, 1, "the edit is tried first")
			assert.Len(t, rec.applied, 1, "then applied to the live client")
		})
	}

	for _, tc := range []struct {
		name   string
		client schemas.MCPClientConfig
		store  func(row *configtables.TableMCPClient)
	}{
		{"client_credentials the edit leaves out", schemas.MCPClientConfig{AuthType: schemas.MCPAuthTypeClientCredentials, ClientCredentials: &schemas.MCPClientCredentialsConfig{
			TokenURL: "https://idp.example/token", ClientID: schemas.NewSecretVar("bifrost"), ClientSecret: schemas.NewSecretVar("v1"),
		}}, func(row *configtables.TableMCPClient) {
			row.ClientCredentials.ClientSecret = schemas.NewSecretVar("v2")
		}},
		{"aws_sigv4 the edit leaves out", schemas.MCPClientConfig{AuthType: schemas.MCPAuthTypeAWSSigV4, AWSSigV4: &schemas.MCPAWSSigV4Config{
			Region: schemas.NewSecretVar("us-east-1"),
		}}, func(row *configtables.TableMCPClient) { row.AWSSigV4.Region = schemas.NewSecretVar("us-west-2") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mgr := newOpenAPITestHandler(t)
			ctx := context.Background()
			client := tc.client
			client.ID, client.Name = "behind", "behind"
			client.ConnectionType, client.ConnectionString = schemas.MCPConnectionTypeHTTP, schemas.NewSecretVar("https://upstream.example/mcp")
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &client, nil))
			loadMCPClient(t, h, client.ID)
			status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"allowed_extra_headers":["x-team"]}`, client.ID, false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			require.Empty(t, mgr.reconnected, "a client that runs the stored credentials is left connected")
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, client.ID)
			require.NoError(t, err)
			tc.store(row)
			require.NoError(t, h.store.ConfigStore.UpdateMCPClientConfig(ctx, client.ID, row))

			status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"allowed_extra_headers":["x-tenant"]}`, client.ID, false)
			require.Equal(t, fasthttp.StatusOK, status, respBody)
			assert.Len(t, mgr.reconnected, 1, "the live client is redialed with the stored credentials")
		})
	}
}

// TestUpdateMCPClient_SSEHeaderEditIsTriedThenApplied: a header edit on an SSE
// client is tried over SSE and then applied to the live client by redialing,
// as on an HTTP client. SSE clients used to store the new headers only.
func TestUpdateMCPClient_SSEHeaderEditIsTriedThenApplied(t *testing.T) {
	h, rec, id := newConnectionEditHandler(t, "sse", nil)
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"headers":{"X-Key":"v2"}}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, rec.verified, 1, "the edit is tried first")
	assert.Equal(t, schemas.MCPConnectionTypeSSE, rec.verified[0].ConnectionType)
	verifiedKey := rec.verified[0].Headers["X-Key"]
	assert.Equal(t, "v2", verifiedKey.GetValue())
	require.Len(t, rec.applied, 1, "then applied to the live client")
	appliedKey := rec.applied[0].Headers["X-Key"]
	assert.Equal(t, "v2", appliedKey.GetValue())
}

// TestUpdateMCPClient_DropsCallersCachedDiscoveriesOfAPerUserDiscoveryClient:
// an update of a client that keeps a discovery per caller may delete their
// discoveries (here, by adding a required header key), so every node drops its
// cached copies. Any other client's update evicts nothing.
func TestUpdateMCPClient_DropsCallersCachedDiscoveriesOfAPerUserDiscoveryClient(t *testing.T) {
	for _, perUser := range []bool{true, false} {
		t.Run(fmt.Sprintf("per_user_discovery=%v", perUser), func(t *testing.T) {
			h, _ := newOpenAPITestHandler(t)
			log := &evictionLog{}
			h.manager = withEvictions(h.manager, log)
			client := headersNotesClient()
			createSignInClient(t, h.store.ConfigStore, client, perUser)
			loadMCPClient(t, h, client.ID)
			if perUser {
				seedDiscovery(t, h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID)
			}

			status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_header_keys":["x-api-key","x-team"]}`, client.ID, false)
			require.Equal(t, fasthttp.StatusOK, status, body)

			if perUser {
				assert.Nil(t, storedDiscovery(h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID), "callers resubmit their headers, then rediscover")
				assert.Contains(t, log.logged(), "discoveries of "+client.ID)
			} else {
				assert.NotContains(t, log.logged(), "discoveries of "+client.ID)
			}
		})
	}
}

// TestUpdateMCPClient_TurningPerUserDiscoveryOnOrOff: an update turns
// per_user_discovery on or off. The store applies what the change deletes,
// every node drops its cached copies, and the runtime is handed the record of
// the admin step the store reset. The flag is refused where it cannot apply.
func TestUpdateMCPClient_TurningPerUserDiscoveryOnOrOff(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, client *schemas.MCPClientConfig, perUser bool) (*MCPHandler, *openAPIRecordingManager, *evictionLog) {
		h, mgr := newOpenAPITestHandler(t)
		log := &evictionLog{}
		h.manager = withEvictions(h.manager, log)
		createSignInClient(t, h.store.ConfigStore, client, perUser)
		loadMCPClient(t, h, client.ID)
		return h, mgr, log
	}

	t.Run("on", func(t *testing.T) {
		client := headersNotesClient()
		h, mgr, log := setup(t, client, false)
		tools := map[string]schemas.ChatTool{"notes-search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "notes-search"}}}
		require.NoError(t, h.store.ConfigStore.UpdateMCPClientDiscovery(ctx, client.ID, &schemas.MCPDiscovery{Tools: tools}))
		require.NoError(t, h.store.ConfigStore.UpsertMCPPerUserHeaderCredential(ctx, &configtables.TableMCPPerUserHeaderCredential{MCPClientID: client.ID, AuthMode: "admin", Status: "active", HeadersJSON: `{"x-api-key":"sample"}`}))

		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":true}`, client.ID, false)
		require.Equal(t, fasthttp.StatusOK, status, body)

		stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
		require.NoError(t, err)
		assert.Equal(t, schemas.Ptr(true), stored.PerUserDiscovery)
		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, client.ID)
		require.NoError(t, err)
		assert.Nil(t, row.DiscoveredTools, "the admin's tools are not kept")
		admin, err := h.store.ConfigStore.GetAdminMCPPerUserHeaderCredentialsByClientIDs(ctx, []string{client.ID})
		require.NoError(t, err)
		assert.Empty(t, admin, "nor is the admin's credential")
		require.Len(t, mgr.updated, 1)
		assert.Equal(t, schemas.Ptr(true), mgr.updated[0].PerUserDiscovery)
		assert.False(t, mgr.updated[0].PendingVerification, "still verified")
		assert.Contains(t, log.logged(), "tokens of "+client.ID)
		assert.Contains(t, log.logged(), "header credentials of "+client.ID)
	})

	t.Run("off", func(t *testing.T) {
		client := headersNotesClient()
		h, mgr, log := setup(t, client, true)
		seedDiscovery(t, h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID)

		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":false}`, client.ID, false)
		require.Equal(t, fasthttp.StatusOK, status, body)

		assert.Nil(t, storedDiscovery(h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID))
		require.Len(t, mgr.updated, 1)
		assert.Equal(t, schemas.Ptr(false), mgr.updated[0].PerUserDiscovery)
		assert.True(t, mgr.updated[0].PendingVerification, "back to its admin step: it stored no tools while the flag was on")
		assert.Contains(t, log.logged(), "discoveries of "+client.ID)
	})

	t.Run("refused for a shared auth type", func(t *testing.T) {
		client := headersNotesClient()
		client.AuthType = schemas.MCPAuthTypeHeaders
		client.PerUserHeaderKeys = nil
		h, mgr, _ := setup(t, client, false)

		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":true}`, client.ID, false)
		assert.Equal(t, fasthttp.StatusBadRequest, status, body)
		assert.Contains(t, body, "per_user_discovery is only valid for per-user auth types")
		stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
		require.NoError(t, err)
		assert.Equal(t, schemas.Ptr(false), stored.PerUserDiscovery)
		assert.Empty(t, mgr.updated)
	})

	// failures are the steps after a flip commits that can fail.
	failures := []struct {
		name   string
		breaks func(h *MCPHandler, mgr *openAPIRecordingManager) (repair func())
	}{
		{name: "reading it back", breaks: func(h *MCPHandler, _ *openAPIRecordingManager) func() {
			store := &readBackFailingStore{ConfigStore: h.store.ConfigStore}
			h.store.ConfigStore = store
			return func() { h.store.ConfigStore = store.ConfigStore }
		}},
		{name: "the reload", breaks: func(h *MCPHandler, mgr *openAPIRecordingManager) func() {
			mgr.updateErr = savedNotLoadedError()
			return func() { mgr.updateErr = nil }
		}},
	}
	// failAFlipOn turns the flag on with one of those steps broken, so the store
	// holds the flip while the runtime still has the flag off.
	failAFlipOn := func(t *testing.T, breaks func(h *MCPHandler, mgr *openAPIRecordingManager) func()) (*schemas.MCPClientConfig, *MCPHandler, *openAPIRecordingManager, *evictionLog) {
		client := headersNotesClient()
		h, mgr, log := setup(t, client, false)
		tools := map[string]schemas.ChatTool{"notes-search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "notes-search"}}}
		require.NoError(t, h.store.ConfigStore.UpdateMCPClientDiscovery(ctx, client.ID, &schemas.MCPDiscovery{Tools: tools}))
		require.NoError(t, h.store.ConfigStore.UpsertMCPPerUserHeaderCredential(ctx, &configtables.TableMCPPerUserHeaderCredential{MCPClientID: client.ID, AuthMode: "admin", Status: "active", HeadersJSON: `{"x-api-key":"sample"}`}))
		repair := breaks(h, mgr)

		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":true}`, client.ID, false)
		require.Equal(t, fasthttp.StatusInternalServerError, status, body)
		repair()
		stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
		require.NoError(t, err)
		assert.Equal(t, schemas.Ptr(true), stored.PerUserDiscovery, "the flip that deleted the admin's credential stands")
		return client, h, mgr, log
	}

	// A flip that committed has deleted what the client kept, which no rollback
	// brings back: a failure after it keeps the flip, and the same request sent
	// again finds the store already flipped and brings the runtime up to it.
	t.Run("a failure after the flip commits keeps it", func(t *testing.T) {
		for _, tc := range failures {
			t.Run(tc.name, func(t *testing.T) {
				client, h, mgr, _ := failAFlipOn(t, tc.breaks)

				status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":true}`, client.ID, false)
				require.Equal(t, fasthttp.StatusOK, status, body)
				require.NotEmpty(t, mgr.updated)
				last := mgr.updated[len(mgr.updated)-1]
				assert.Equal(t, schemas.Ptr(true), last.PerUserDiscovery, "sending it again brings the runtime up to the store")
				assert.False(t, last.PendingVerification, "still verified: no second flip ran over the first")
			})
		}
	})

	// Undoing that flip instead of resending it is a flip too, though the runtime
	// already has the value asked for: the store holds the other one, so it runs
	// the reverse flip, and the runtime takes the admin step it reset from the
	// read-back, with every node's cached discoveries dropped.
	t.Run("undoing a flip whose runtime update failed runs the reverse flip", func(t *testing.T) {
		for _, tc := range failures {
			t.Run(tc.name, func(t *testing.T) {
				client, h, mgr, log := failAFlipOn(t, tc.breaks)

				status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_discovery":false}`, client.ID, false)
				require.Equal(t, fasthttp.StatusOK, status, body)
				stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
				require.NoError(t, err)
				assert.Equal(t, schemas.Ptr(false), stored.PerUserDiscovery)
				assert.True(t, stored.PendingVerification, "the reverse flip reset the admin step")
				require.NotEmpty(t, mgr.updated)
				last := mgr.updated[len(mgr.updated)-1]
				assert.Equal(t, schemas.Ptr(false), last.PerUserDiscovery)
				assert.True(t, last.PendingVerification, "the runtime awaits verification like the store")
				assert.Contains(t, log.logged(), "discoveries of "+client.ID)
			})
		}
	})
}

// An update that leaves per_user_discovery out writes nothing for it. A runtime
// that missed a committed flip (its read-back or its own update failed) would
// otherwise hand its stale value to the store, which runs the reverse flip and
// deletes what callers hold, while the runtime never learns of it.
func TestUpdateMCPClient_AnUpdateWithoutTheFlagLeavesAStoredFlipAlone(t *testing.T) {
	ctx := context.Background()
	h, _ := newOpenAPITestHandler(t)
	h.manager = withEvictions(h.manager, &evictionLog{})
	client := headersNotesClient()
	createSignInClient(t, h.store.ConfigStore, client, true)
	seedDiscovery(t, h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID)
	// The live store missed the flip: it still reads the flag off while the row has it on.
	// The column is written directly, so the store's own flip handling runs neither time.
	setPerUserDiscoveryColumn := func(on bool) {
		require.NoError(t, h.store.ConfigStore.DB().Model(&configtables.TableMCPClient{}).Where("client_id = ?", client.ID).UpdateColumn("per_user_discovery", on).Error)
	}
	setPerUserDiscoveryColumn(false)
	loadMCPClient(t, h, client.ID)
	setPerUserDiscoveryColumn(true)

	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["*"]}`, client.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, body)

	stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
	require.NoError(t, err)
	assert.Equal(t, schemas.Ptr(true), stored.PerUserDiscovery, "the stored flip stands")
	assert.NotNil(t, storedDiscovery(h.store.ConfigStore, schemas.MCPAuthModeUser, "alice", client.ID), "and the caller keeps their discovery")
}

// readBackFailingStore fails every read of an MCP client's config once the
// client has been written, as a database that drops out right after a commit.
type readBackFailingStore struct {
	configstore.ConfigStore
	written bool
}

func (s *readBackFailingStore) UpdateMCPClientConfig(ctx context.Context, id string, client *configtables.TableMCPClient) error {
	if err := s.ConfigStore.UpdateMCPClientConfig(ctx, id, client); err != nil {
		return err
	}
	s.written = true
	return nil
}

// GetMCPClientByID fails every read of a client once the client has been written.
func (s *readBackFailingStore) GetMCPClientByID(ctx context.Context, id string) (*configtables.TableMCPClient, error) {
	if s.written {
		return nil, errors.New("connection reset by peer")
	}
	return s.ConfigStore.GetMCPClientByID(ctx, id)
}

// TestGetMCPClients_APerUserDiscoveryClientListsTheToolNamesItsCallersSee: a
// client with per_user_discovery on has no tools of its own, so the list gives
// the names seen in its callers' discoveries with how many callers see each,
// none until someone connects, and no credential of its own to show or to
// project a state from.
func TestGetMCPClients_APerUserDiscoveryClientListsTheToolNamesItsCallersSee(t *testing.T) {
	ctx := context.Background()
	notes := headersNotesClient()
	notes.PerUserDiscovery = schemas.Ptr(true)
	wiki := headersNotesClient()
	wiki.ID, wiki.Name, wiki.PerUserDiscovery = "client-wiki", "wiki", schemas.Ptr(true)
	h, _ := newVerificationHandler(t, newVerificationRuntime(t, notes, wiki))
	for _, client := range []*schemas.MCPClientConfig{notes, wiki} {
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
	}
	tool := func(names ...string) map[string]schemas.ChatTool {
		tools := make(map[string]schemas.ChatTool, len(names))
		for _, name := range names {
			tools[name] = schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name, Description: schemas.Ptr("seen by one caller")}}
		}
		return tools
	}
	for _, discovery := range []*configtables.TableMCPPerUserDiscovery{
		{MCPClientID: notes.ID, AuthMode: "user", UserID: schemas.Ptr("alice"), Tools: tool("search", "read"), DiscoveryHash: "hash-shared"},
		{MCPClientID: notes.ID, AuthMode: "user", UserID: schemas.Ptr("bob"), Tools: tool("search", "read"), DiscoveryHash: "hash-shared"},
		{MCPClientID: notes.ID, AuthMode: "vk", VirtualKeyID: schemas.Ptr("vk-1"), Tools: tool("search"), DiscoveryHash: "hash-vk-1"},
	} {
		require.NoError(t, h.store.ConfigStore.UpsertMCPPerUserDiscovery(ctx, discovery))
	}
	// An admin credential left from before the flag was on is not the client's.
	require.NoError(t, h.store.ConfigStore.UpsertMCPPerUserHeaderCredential(ctx, &configtables.TableMCPPerUserHeaderCredential{MCPClientID: notes.ID, AuthMode: "admin", Status: "needs_update", HeadersJSON: `{"x-api-key":"old"}`}))

	status, body := doMCPRequest(t, h.getMCPClients, fasthttp.MethodGet, "", "", false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	var list struct {
		Clients []MCPClientResponse `json:"clients"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &list), body)
	listed := map[string]MCPClientResponse{}
	for _, client := range list.Clients {
		listed[client.Config.ID] = client
	}

	got := listed[notes.ID]
	assert.Equal(t, []schemas.MCPClientTool{{ChatToolFunction: schemas.ChatToolFunction{Name: "read"}}, {ChatToolFunction: schemas.ChatToolFunction{Name: "search"}}}, got.Tools, "names only, sorted")
	assert.Equal(t, map[string]int{"search": 3, "read": 2}, got.CallersByTool)
	assert.Nil(t, got.Credential)
	assert.Equal(t, schemas.MCPConnectionStateHealthy, got.State, "no credential state is projected")
	assert.NotContains(t, body, "seen by one caller", "no caller's description is shown")

	assert.Empty(t, listed[wiki.ID].Tools, "no tools until someone connects")
	assert.Nil(t, listed[wiki.ID].CallersByTool)
}

// listingDiscoveryStore serves installed discoveries and counts how many times
// each client's was read, so a listing request can be shown not to walk off-page
// catalogs. The previous eager GetMCPClients() path increments every connected
// client, including ones the page does not return.
type listingDiscoveryStore struct {
	mu    sync.Mutex
	byID  map[string]*schemas.MCPDiscovery
	reads map[string]int
}

func newListingDiscoveryStore() *listingDiscoveryStore {
	return &listingDiscoveryStore{byID: map[string]*schemas.MCPDiscovery{}, reads: map[string]int{}}
}

func (s *listingDiscoveryStore) GetDiscovery(_ context.Context, client *schemas.MCPClientConfig) *schemas.MCPDiscovery {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[client.ID]++
	return s.byID[client.ID]
}

func (s *listingDiscoveryStore) SetDiscovery(_ context.Context, client *schemas.MCPClientConfig, discovery *schemas.MCPDiscovery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[client.ID] = discovery
	return nil
}

func (s *listingDiscoveryStore) DeleteDiscovery(_ context.Context, client *schemas.MCPClientConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, client.ID)
	return nil
}

func (s *listingDiscoveryStore) readsOf(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[id]
}

func (s *listingDiscoveryStore) totalReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.reads {
		n += v
	}
	return n
}

func (s *listingDiscoveryStore) resetReads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = map[string]int{}
}

func alphaListingTools() []schemas.MCPClientTool {
	return []schemas.MCPClientTool{
		{ChatToolFunction: schemas.ChatToolFunction{Name: "index"}},
		{ChatToolFunction: schemas.ChatToolFunction{Name: "zeta"}},
	}
}

func alphaListingDiscovery() *schemas.MCPDiscovery {
	return &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{
			"alpha-zeta":  {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "alpha-zeta"}},
			"alpha-index": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "alpha-index"}},
		},
		Prompts: []mcpgo.Prompt{mcpgo.NewPrompt("alpha-review")},
	}
}

func betaListingDiscovery(n int) *schemas.MCPDiscovery {
	tools := make(map[string]schemas.ChatTool, n)
	for i := range n {
		name := fmt.Sprintf("beta-%04d", i)
		tools[name] = schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name}}
	}
	if n == 1 {
		tools = map[string]schemas.ChatTool{
			"beta-only": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "beta-only"}},
		}
	}
	return &schemas.MCPDiscovery{
		Tools:   tools,
		Prompts: []mcpgo.Prompt{mcpgo.NewPrompt("beta-review")},
	}
}

type mcpClientsList struct {
	Clients    []MCPClientResponse `json:"clients"`
	Count      int                 `json:"count"`
	TotalCount int                 `json:"total_count"`
}

func getMCPClientsList(t testing.TB, h *MCPHandler, uri string) mcpClientsList {
	t.Helper()
	rctx := getCtx(uri)
	h.getMCPClients(rctx)
	require.Equal(t, fasthttp.StatusOK, rctx.Response.StatusCode(), string(rctx.Response.Body()))
	var got mcpClientsList
	require.NoError(t, json.Unmarshal(rctx.Response.Body(), &got), string(rctx.Response.Body()))
	return got
}

func newListingHandler(t testing.TB, shared *listingDiscoveryStore, clients ...*schemas.MCPClientConfig) *MCPHandler {
	t.Helper()
	runtime := newVerificationRuntimeWithDiscovery(t, shared, newListingDiscoveryStore(), clients...)
	for _, client := range clients {
		if client.ID == "client-alpha" {
			runtime.SetClientDiscovery(client.ID, alphaListingDiscovery())
			continue
		}
		runtime.SetClientDiscovery(client.ID, betaListingDiscovery(1))
	}
	h, _ := newVerificationHandler(t, runtime)
	for _, client := range clients {
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(context.Background(), client, nil))
	}
	return h
}

func listingClients() (*schemas.MCPClientConfig, *schemas.MCPClientConfig) {
	alpha := &schemas.MCPClientConfig{
		ID: "client-alpha", Name: "alpha", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:1"), Disabled: true, ToolsToExecute: schemas.WhiteList{"*"},
	}
	beta := &schemas.MCPClientConfig{
		ID: "client-beta", Name: "beta", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:2"), Disabled: true, ToolsToExecute: schemas.WhiteList{"*"},
	}
	return alpha, beta
}

// TestGetMCPClients_APageReturnsItsOwnRowsWithTools: GET /api/mcp/clients with a server filter and
// limit=1 answers that one client with its live tools, prompts and state. The catalogs of the
// other connected clients are neither returned nor read to build the page (issue #11839), and a
// page with no rows reads none at all. Growing beta's catalog must not add discovery reads while
// alpha's page stays fixed; the previous eager GetMCPClients() path would fail those assertions.
func TestGetMCPClients_APageReturnsItsOwnRowsWithTools(t *testing.T) {
	alpha, beta := listingClients()
	shared := newListingDiscoveryStore()
	h := newListingHandler(t, shared, alpha, beta)

	shared.resetReads()
	// The previous eager listing reads every connected catalog before selecting
	// the page, so it would increment beta here. The handler must not.
	_, err := h.client.GetMCPClients()
	require.NoError(t, err)
	require.Greater(t, shared.readsOf(beta.ID), 0, "GetMCPClients reads off-page catalogs; the handler path below must not")
	require.Greater(t, shared.readsOf(alpha.ID), 0)

	shared.resetReads()
	// The dashboards' per-server count read: one row, only that client's catalog.
	page := getMCPClientsList(t, h, "/api/mcp/clients?server="+alpha.ID+"&limit=1")
	require.Equal(t, 1, page.TotalCount)
	require.Len(t, page.Clients, 1)
	got := page.Clients[0]
	assert.Equal(t, alpha.ID, got.Config.ID)
	assert.Equal(t, alphaListingTools(), got.Tools, "only alpha's tools, prefix trimmed and sorted")
	assert.Equal(t, []mcpgo.Prompt{mcpgo.NewPrompt("alpha-review")}, got.Prompts)
	assert.NotContains(t, fmt.Sprint(got), "beta-only")
	assert.Equal(t, 1, shared.readsOf(alpha.ID), "alpha's page reads only alpha")
	assert.Zero(t, shared.readsOf(beta.ID), "off-page catalogs are not read")

	// Every row in one page carries its own catalog, not a shared one.
	all := getMCPClientsList(t, h, "/api/mcp/clients")
	require.Len(t, all.Clients, 2)
	byID := map[string]MCPClientResponse{}
	for _, c := range all.Clients {
		byID[c.Config.ID] = c
	}
	assert.Len(t, byID[alpha.ID].Tools, 2)
	require.Len(t, byID[beta.ID].Tools, 1)
	assert.Equal(t, "only", byID[beta.ID].Tools[0].Name)

	// Growing beta's catalog must not change alpha's page or cause a beta read.
	h.client.SetClientDiscovery(beta.ID, betaListingDiscovery(200))
	shared.resetReads()
	page = getMCPClientsList(t, h, "/api/mcp/clients?server="+alpha.ID+"&limit=1")
	require.Len(t, page.Clients, 1)
	assert.Equal(t, alphaListingTools(), page.Clients[0].Tools)
	assert.Equal(t, 1, shared.readsOf(alpha.ID))
	assert.Zero(t, shared.readsOf(beta.ID), "a larger off-page catalog is still not read")

	shared.resetReads()
	none := getMCPClientsList(t, h, "/api/mcp/clients?server=client-missing")
	assert.Empty(t, none.Clients)
	assert.Zero(t, none.TotalCount)
	assert.Zero(t, shared.totalReads(), "an empty page reads no discovery")
}

// TestAttachMCPPageCatalogs_KeepsTheFilterSnapshot: catalogs overlay tools onto
// the state snapshot used for filtering. A later read's State and LastFailure
// are ignored, a client that appeared only in the catalog read is not added,
// and a client that disappeared from it keeps the snapshot membership.
func TestAttachMCPPageCatalogs_KeepsTheFilterSnapshot(t *testing.T) {
	healthyFailure := &schemas.MCPConnectionFailure{Message: "snapshot"}
	laterFailure := &schemas.MCPConnectionFailure{Message: "later"}
	alphaCfg := &schemas.MCPClientConfig{ID: "alpha"}
	betaCfg := &schemas.MCPClientConfig{ID: "beta"}
	gammaCfg := &schemas.MCPClientConfig{ID: "gamma"}
	states := map[string]schemas.MCPClient{
		"alpha": {Config: alphaCfg, State: schemas.MCPConnectionStateHealthy, LastFailure: healthyFailure},
		"beta":  {Config: betaCfg, State: schemas.MCPConnectionStateHealthy},
	}
	catalogs := []schemas.MCPClient{
		{
			Config:      alphaCfg,
			State:       schemas.MCPConnectionStateUnstable,
			LastFailure: laterFailure,
			Tools:       []schemas.MCPClientTool{{ChatToolFunction: schemas.ChatToolFunction{Name: "zeta"}}},
			Prompts:     []mcpgo.Prompt{mcpgo.NewPrompt("alpha-review")},
		},
		{
			Config: gammaCfg,
			State:  schemas.MCPConnectionStateHealthy,
			Tools:  []schemas.MCPClientTool{{ChatToolFunction: schemas.ChatToolFunction{Name: "new"}}},
		},
	}

	attachMCPPageCatalogs(states, catalogs)

	require.Contains(t, states, "alpha")
	require.Contains(t, states, "beta")
	assert.NotContains(t, states, "gamma", "a client added between reads is not connected")
	assert.Equal(t, schemas.MCPConnectionStateHealthy, states["alpha"].State)
	assert.Same(t, healthyFailure, states["alpha"].LastFailure)
	assert.Equal(t, []schemas.MCPClientTool{{ChatToolFunction: schemas.ChatToolFunction{Name: "zeta"}}}, states["alpha"].Tools)
	assert.Equal(t, []mcpgo.Prompt{mcpgo.NewPrompt("alpha-review")}, states["alpha"].Prompts)
	assert.Equal(t, schemas.MCPConnectionStateHealthy, states["beta"].State)
	assert.Empty(t, states["beta"].Tools, "a client missing from the catalog read keeps snapshot membership")
}

const listingBenchOffPageTools = 2500

// BenchmarkGetMCPClients_OneServerLimit1 is the dashboard's per-server count
// read (GET /api/mcp/clients?server=<id>&limit=1) with a large catalog on the
// client that is not on the page. Allocations must stay those of the listed
// client, not of the off-page catalog.
func BenchmarkGetMCPClients_OneServerLimit1(b *testing.B) {
	alpha, beta := listingClients()
	shared := newListingDiscoveryStore()
	runtime := newVerificationRuntimeWithDiscovery(b, shared, newListingDiscoveryStore(), alpha, beta)
	runtime.SetClientDiscovery(alpha.ID, alphaListingDiscovery())
	runtime.SetClientDiscovery(beta.ID, betaListingDiscovery(listingBenchOffPageTools))
	h, _ := newVerificationHandler(b, runtime)
	for _, client := range []*schemas.MCPClientConfig{alpha, beta} {
		if err := h.store.ConfigStore.CreateMCPClientConfig(context.Background(), client, nil); err != nil {
			b.Fatal(err)
		}
	}
	uri := "/api/mcp/clients?server=" + alpha.ID + "&limit=1"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rctx := getCtx(uri)
		h.getMCPClients(rctx)
		if rctx.Response.StatusCode() != fasthttp.StatusOK {
			b.Fatalf("status %d: %s", rctx.Response.StatusCode(), rctx.Response.Body())
		}
	}
}

// verificationRecorder stands in for the runtime on the admin verification
// routes: verification finds one tool, and it records whether the result was
// handed over as tools or as a config recording the verification.
type verificationRecorder struct {
	MCPManager
	live      *livestore.Store // the handler's live store, which a client row reload refreshes
	mu        sync.Mutex
	toolsSet  []string
	verified  []string                   // clients asked to reconnect with their stored credentials
	activated []*schemas.MCPClientConfig // records memory held when they were
	added     []*schemas.MCPClientConfig // records of clients a reload loaded that memory did not hold
	onVerify  func()                     // runs while a per-user OAuth verification is in flight
}

// verifiedDiscovery is what verification finds: a tool, the server's instructions, a resource and
// a prompt.
func (r *verificationRecorder) verifiedDiscovery(config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	name := config.Name + "-search"
	return &schemas.MCPDiscovery{
		Tools:        map[string]schemas.ChatTool{name: {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name}}},
		Instructions: "Search before you write.",
		Resources:    []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")},
		Prompts:      []mcpgo.Prompt{mcpgo.NewPrompt(config.Name + "-review")},
	}, nil
}

func (r *verificationRecorder) VerifyHeadersConnection(_ context.Context, config *schemas.MCPClientConfig, _ map[string]string) (*schemas.MCPDiscovery, error) {
	return r.verifiedDiscovery(config)
}

func (r *verificationRecorder) VerifyPerUserOAuthConnection(_ context.Context, config *schemas.MCPClientConfig, _ string) (*schemas.MCPDiscovery, error) {
	if r.onVerify != nil {
		r.onVerify()
	}
	return r.verifiedDiscovery(config)
}

// VerifyMCPClient checks nothing: every client here connects per call, which a build does not dial.
func (r *verificationRecorder) VerifyMCPClient(context.Context, *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	return nil, nil
}

// heldMCPClient returns a copy of the client record memory holds for id, or nil.
func (r *verificationRecorder) heldMCPClient(id string) *schemas.MCPClientConfig {
	record, ok := r.live.Collections.MCPClients.Get(id)
	if !ok {
		return nil
	}
	config := record.Config
	return &config
}

func (r *verificationRecorder) RequiresPerCallConnection(*schemas.MCPClientConfig) bool { return true }

// ReloadMCPClient re-reads the client's row into the handler's live store, as the server does, and
// records a client memory did not hold before as added.
func (r *verificationRecorder) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	held := r.heldMCPClient(id) != nil
	if err := lib.RefreshLiveStore(ctx, r.live, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}, opts...); err != nil {
		return err
	}
	if record := r.heldMCPClient(id); record != nil && !held {
		r.mu.Lock()
		r.added = append(r.added, record)
		r.mu.Unlock()
	}
	return nil
}

func (r *verificationRecorder) SetClientDiscovery(clientID string, _ *schemas.MCPDiscovery) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolsSet = append(r.toolsSet, clientID)
}

// ReloadMCPClientCredentials records that the client was asked to reconnect with its stored
// credentials, then re-reads its row, as the server does, and records the record memory then holds.
func (r *verificationRecorder) ReloadMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	r.mu.Lock()
	r.verified = append(r.verified, id)
	r.mu.Unlock()
	if err := lib.RefreshLiveStore(ctx, r.live, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}, opts...); err != nil {
		return err
	}
	config := r.heldMCPClient(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activated = append(r.activated, config)
	return nil
}

// exchangeIdP is an identity-provider integration whose token endpoint is
// stubbed to issue "exchanged-admin".
type exchangeIdP struct{ tokenEndpoint string }

func (exchangeIdP) Available() bool { return true }

func (e exchangeIdP) Resolve(context.Context, *schemas.MCPClientConfig) (*schemas.TokenExchangeIdP, error) {
	return &schemas.TokenExchangeIdP{TokenEndpoint: e.tokenEndpoint, GrantShape: schemas.TokenExchangeGrantRFC8693}, nil
}

func (exchangeIdP) StoredSubjectToken(context.Context, string, bool) (string, error) {
	return "", errors.New("no stored sign-in")
}

// recordFailingStore is the real store with recording a verification failing.
type recordFailingStore struct {
	configstore.ConfigStore
}

func (recordFailingStore) ClearMCPClientPendingVerification(context.Context, string) error {
	return errors.New("database is locked")
}

// newVerificationHandler returns an MCP handler over a real store, with the
// providers the verification routes use and runtime as its engine. Its live
// store is loaded from that store's database, as at boot, so the reloads after
// a write read the row back.
func newVerificationHandler(t testing.TB, runtime *bifrost.Bifrost) (*MCPHandler, *verificationRecorder) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	provider := newTestOAuthProvider(t, store, logger)
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "exchanged-admin", "issued_token_type": "urn:ietf:params:oauth:token-type:access_token", "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(tokens.Close)
	provider.SetTokenExchangeIdPResolver(exchangeIdP{tokenEndpoint: tokens.URL})
	cfg := libtest.FromStore(t, libtest.WithSettings(t, &lib.Config{ConfigStore: store, MCPConfig: &schemas.MCPConfig{}, OAuthProvider: provider, MCPHeadersProvider: newTestHeadersProvider(t, store, logger), MCPPerUserDiscoveryStore: newTestPerUserDiscovery(t, store, logger)}, libtest.Settings{Client: &configstore.ClientConfig{}}))
	recorder := &verificationRecorder{live: cfg.LiveStore}
	h := &MCPHandler{store: cfg, manager: withEvictions(recorder, &evictionLog{}), client: runtime, governanceManager: pricingOverrideTestGovernanceManager{}}
	oauthHandler, err := NewOAuthHandler(provider, cfg, recorder)
	require.NoError(t, err)
	h.oauthHandler = oauthHandler
	return h, recorder
}

// mcpClientsAccount is an Account whose MCP clients are clients, with everything else from the
// embedded Account.
type mcpClientsAccount struct {
	schemas.Account
	clients []*schemas.MCPClientConfig
}

// GetConfiguredMCPClients lists the IDs of the account's clients.
func (a mcpClientsAccount) GetConfiguredMCPClients() ([]string, error) {
	ids := make([]string, 0, len(a.clients))
	for _, client := range a.clients {
		ids = append(ids, client.ID)
	}
	return ids, nil
}

// GetConfigForMCPClient returns the account's client with this ID.
func (a mcpClientsAccount) GetConfigForMCPClient(id string) (*schemas.MCPClientConfig, error) {
	for _, client := range a.clients {
		if client.ID == id {
			return client, nil
		}
	}
	return nil, fmt.Errorf("MCP client %s is not configured", id)
}

// GetConfigForMCPClientByName returns the account's client with this name.
func (a mcpClientsAccount) GetConfigForMCPClientByName(name string) (*schemas.MCPClientConfig, error) {
	for _, client := range a.clients {
		if client.Name == name {
			return client, nil
		}
	}
	return nil, fmt.Errorf("MCP client %s is not configured", name)
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a mcpClientsAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a mcpClientsAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a mcpClientsAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a mcpClientsAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// newVerificationRuntime returns an engine holding clients.
func newVerificationRuntime(t testing.TB, clients ...*schemas.MCPClientConfig) *bifrost.Bifrost {
	t.Helper()
	return newVerificationRuntimeWithDiscovery(t, nil, nil, clients...)
}

// newVerificationRuntimeWithDiscovery is newVerificationRuntime with the manager's
// discovery stores already installed, so a listing test can count catalog reads.
func newVerificationRuntimeWithDiscovery(t testing.TB, shared, perUser schemas.MCPDiscoveryStore, clients ...*schemas.MCPClientConfig) *bifrost.Bifrost {
	t.Helper()
	mcpCfg := &schemas.MCPConfig{
		SharedDiscoveryStore:  shared,
		PerUserDiscoveryStore: perUser,
	}
	runtime, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account:   mcpClientsAccount{Account: wsSpanTestAccount{}, clients: clients},
		Logger:    bifrost.NewDefaultLogger(schemas.LogLevelError),
		MCPConfig: mcpCfg,
	})
	require.NoError(t, err)
	t.Cleanup(runtime.Shutdown)
	runtime.ConnectConfiguredMCPClients(t.Context(), nil)
	return runtime
}

// withInboundBearer has the request carry the admin's identity-provider token,
// as the auth layer sets it.
func withInboundBearer(t *testing.T, ctx *fasthttp.RequestCtx, token string) {
	t.Helper()
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bctx.SetValue(schemas.BifrostContextKeyMCPInboundBearer, token)
	ctx.SetUserValue(lib.FastHTTPUserValueBifrostContext, bctx)
	ctx.SetUserValue(lib.FastHTTPUserValueBifrostCancel, context.CancelFunc(func() {}))
}

// TestAdminVerification_RecordsTheStepAndKeepsOnlyWhatTheClientUses runs each
// admin verification route on a client still pending it. Every route records
// the step on the row. A client without per_user_discovery keeps the admin's
// credential and the tools found; a client with it keeps neither, and the
// runtime is handed the config recording the step rather than tools.
func TestAdminVerification_RecordsTheStepAndKeepsOnlyWhatTheClientUses(t *testing.T) {
	ctx := context.Background()
	for _, perUser := range []bool{false, true} {
		t.Run(fmt.Sprintf("per_user_headers/per_user_discovery=%v", perUser), func(t *testing.T) {
			client := &schemas.MCPClientConfig{
				ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
				PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
			}
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t, client))
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))

			status, body := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-api-key":"sample"}}`, client.ID, false)
			require.Equal(t, fasthttp.StatusOK, status, body)

			stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
			require.NoError(t, err)
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, client.ID)
			require.NoError(t, err)
			assert.False(t, stored.PendingVerification, "the step is recorded")
			admin, err := h.store.ConfigStore.GetAdminMCPPerUserHeaderCredentialsByClientIDs(ctx, []string{client.ID})
			require.NoError(t, err)
			if perUser {
				assert.Nil(t, row.DiscoveredTools)
				assert.Nil(t, row.DiscoveredResources, "nor the resources and prompts the admin's credential found")
				assert.Nil(t, row.DiscoveredPrompts)
				assert.Empty(t, row.DiscoveredInstructions)
				require.Len(t, recorder.activated, 1, "the client reconnects with its stored credentials")
				require.NotNil(t, recorder.heldMCPClient(client.ID))
				assert.False(t, recorder.heldMCPClient(client.ID).PendingVerification, "memory holds the record of the step")
				assert.Empty(t, admin, "the admin's sample headers are not kept")
				assert.Equal(t, []string{client.ID}, recorder.verified)
				assert.Empty(t, recorder.toolsSet)
			} else {
				assert.Contains(t, row.DiscoveredTools, "notes-search")
				assert.Len(t, admin, 1)
				assert.Equal(t, []string{client.ID}, recorder.toolsSet)
				assert.Empty(t, recorder.verified)
			}
		})

		t.Run(fmt.Sprintf("token_exchange/per_user_discovery=%v", perUser), func(t *testing.T) {
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			client := &schemas.MCPClientConfig{
				ID: "client-jira", Name: "jira", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypeTokenExchange,
				TokenExchange:  &schemas.MCPTokenExchangeConfig{Audience: "api://jira", ClientID: schemas.NewSecretVar("exchange-app")},
				ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
			}
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			rctx := initCtx(&req)
			rctx.SetUserValue("id", client.ID)
			withInboundBearer(t, rctx, "admin-idp-token")
			h.verifyMCPClientExchange(rctx)
			require.Equal(t, fasthttp.StatusOK, rctx.Response.StatusCode(), string(rctx.Response.Body()))

			stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
			require.NoError(t, err)
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, client.ID)
			require.NoError(t, err)
			assert.False(t, stored.PendingVerification, "the step is recorded")
			admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, client.ID)
			require.NoError(t, err)
			if perUser {
				assert.Nil(t, row.DiscoveredTools)
				assert.Nil(t, row.DiscoveredResources, "nor the resources and prompts the admin's credential found")
				assert.Nil(t, row.DiscoveredPrompts)
				assert.Empty(t, row.DiscoveredInstructions)
				require.Len(t, recorder.activated, 1, "the client reconnects with its stored credentials")
				require.NotNil(t, recorder.heldMCPClient(client.ID))
				assert.False(t, recorder.heldMCPClient(client.ID).PendingVerification, "memory holds the record of the step")
				assert.Nil(t, admin, "the admin's exchanged token is not kept")
				assert.Equal(t, []string{client.ID}, recorder.verified)
				assert.Empty(t, recorder.toolsSet)
			} else {
				assert.Contains(t, row.DiscoveredTools, "jira-search")
				assert.NotNil(t, admin)
				assert.Equal(t, []string{client.ID}, recorder.toolsSet)
				assert.Empty(t, recorder.verified)
			}
		})

		t.Run(fmt.Sprintf("per_user_oauth/per_user_discovery=%v", perUser), func(t *testing.T) {
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
				ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
				AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
			}))
			client := &schemas.MCPClientConfig{
				ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
				OauthConfigID: schemas.Ptr("oauth-wiki"), PendingOAuthConfig: &schemas.OAuth2Config{}, ToolsToExecute: []string{"*"},
				// Without the flag the stash alone marks it pending, as a client
				// created by a node from before the record would be.
				PendingVerification: perUser, PerUserDiscovery: schemas.Ptr(perUser),
			}
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			// The admin's sign-in, as the OAuth callback stores it.
			require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
				ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
			}))

			status, body := doMCPRequest(t, h.completeMCPClientOAuth, fasthttp.MethodPost, "", "oauth-wiki", false)
			require.Equal(t, fasthttp.StatusOK, status, body)

			stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
			require.NoError(t, err)
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, client.ID)
			require.NoError(t, err)
			assert.False(t, stored.PendingVerification, "the step is recorded")
			assert.Nil(t, stored.PendingOAuthConfig)
			admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, client.ID)
			require.NoError(t, err)
			staging, err := h.store.ConfigStore.GetSharedOauthTokenByConfigID(ctx, "oauth-wiki")
			require.NoError(t, err)
			assert.Nil(t, staging, "the sign-in is promoted or deleted, never left behind")
			if perUser {
				assert.Nil(t, row.DiscoveredTools)
				assert.Nil(t, row.DiscoveredResources, "nor the resources and prompts the admin's credential found")
				assert.Nil(t, row.DiscoveredPrompts)
				assert.Empty(t, row.DiscoveredInstructions)
				require.Len(t, recorder.activated, 1, "the client reconnects with its stored credentials")
				require.NotNil(t, recorder.heldMCPClient(client.ID))
				assert.False(t, recorder.heldMCPClient(client.ID).PendingVerification, "memory holds the record of the step")
				assert.Nil(t, admin, "the admin's sign-in is not kept")
				assert.Equal(t, []string{client.ID}, recorder.verified)
				assert.Empty(t, recorder.toolsSet)
			} else {
				assert.Contains(t, row.DiscoveredTools, "wiki-search")
				assert.NotNil(t, admin)
				assert.Equal(t, []string{client.ID}, recorder.toolsSet)
				assert.Empty(t, recorder.verified)
			}
		})
	}
}

// Verification dials the client's stored connection string, so it follows the
// rule client creation already has: a caller that reached the API with no
// credential check may only point Bifrost at a public address. An authenticated
// admin keeps the documented ability to verify a client on a private network.
func TestVerifyMCPClient_PrivateTargetNeedsAnAuthenticatedCaller(t *testing.T) {
	ctx := context.Background()
	headersClient := &schemas.MCPClientConfig{
		ID: "client-private-notes", Name: "private_notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:3001/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true,
	}
	exchangeClient := &schemas.MCPClientConfig{
		ID: "client-private-jira", Name: "private_jira", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:3002/mcp"), AuthType: schemas.MCPAuthTypeTokenExchange,
		TokenExchange:  &schemas.MCPTokenExchangeConfig{Audience: "api://jira", ClientID: schemas.NewSecretVar("exchange-app")},
		ToolsToExecute: []string{"*"}, PendingVerification: true,
	}

	t.Run("verify-headers without a credential check is refused", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t, headersClient))
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, headersClient, nil))

		status, body := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-api-key":"sample"}}`, headersClient.ID, true)
		require.Equal(t, fasthttp.StatusForbidden, status, body)
		assert.Equal(t, privateMCPTargetRefusal, errorMessageOf(t, body))

		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, headersClient.ID)
		require.NoError(t, err)
		assert.True(t, configstore.MCPClientConfigFromTable(row).PendingVerification, "nothing was verified")
		assert.Empty(t, recorder.activated)
	})

	t.Run("verify-headers from an authenticated admin still works", func(t *testing.T) {
		h, _ := newVerificationHandler(t, newVerificationRuntime(t, headersClient))
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, headersClient, nil))

		status, body := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-api-key":"sample"}}`, headersClient.ID, false)
		require.Equal(t, fasthttp.StatusOK, status, body)
	})

	t.Run("verify-exchange without a credential check is refused", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, exchangeClient, nil))

		status, body := doMCPRequest(t, h.verifyMCPClientExchange, fasthttp.MethodPost, ``, exchangeClient.ID, true)
		require.Equal(t, fasthttp.StatusForbidden, status, body)
		assert.Equal(t, privateMCPTargetRefusal, errorMessageOf(t, body))
		assert.Empty(t, recorder.activated)
	})
}

// errorMessageOf returns error.message from a SendError body.
func errorMessageOf(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &e), body)
	return e.Error.Message
}

// The address check before verification resolves the hostname once, and the
// verification then dials it again. So the dial itself follows the public-address
// rule for a caller that passed no credential check: verification runs on a copy of
// the client config with RequirePublicTarget set. The stored config is not changed,
// and an authenticated caller verifies with the config as stored.
func TestVerificationConfigFor_UnauthenticatedCallerDialsPublicOnly(t *testing.T) {
	stored := &schemas.MCPClientConfig{
		ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
	}
	newCtx := func(authBypassed bool) *fasthttp.RequestCtx {
		var req fasthttp.Request
		ctx := initCtx(&req)
		if authBypassed {
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		}
		return ctx
	}

	forUnauthenticated := verificationConfigFor(newCtx(true), stored)
	require.NotSame(t, stored, forUnauthenticated)
	assert.True(t, forUnauthenticated.RequirePublicTarget)
	assert.False(t, stored.RequirePublicTarget, "the stored config is left as it was")
	assert.Equal(t, stored.ID, forUnauthenticated.ID)
	assert.Same(t, stored.ConnectionString, forUnauthenticated.ConnectionString)

	assert.Same(t, stored, verificationConfigFor(newCtx(false), stored), "an authenticated caller verifies with the stored config")

	alreadyPublic := &schemas.MCPClientConfig{ID: "p", RequirePublicTarget: true}
	assert.Same(t, alreadyPublic, verificationConfigFor(newCtx(true), alreadyPublic))
}

// TestReauthorizeMCPClient_RefusesAClientStillPendingVerification: a client
// still needing its first sign-in (a config.json client with its bootstrap
// stash) is sent to initiate-verification by both routes, and nothing is
// registered.
func TestReauthorizeMCPClient_RefusesAClientStillPendingVerification(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypeOauth, schemas.MCPAuthTypePerUserOauth} {
		for name, route := range map[string]func(*MCPHandler) func(*fasthttp.RequestCtx){
			"reauthorize": func(h *MCPHandler) func(*fasthttp.RequestCtx) { return h.reauthorizeMCPClient },
			"reregister":  func(h *MCPHandler) func(*fasthttp.RequestCtx) { return h.reregisterMCPClient },
		} {
			t.Run(string(authType)+"/"+name, func(t *testing.T) {
				f := newReregisterFixture(t)
				ctx := context.Background()
				row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
				require.NoError(t, err)
				require.NoError(t, f.store.DB().Model(row).Updates(map[string]any{"auth_type": string(authType), "pending_verification": true, "pending_oauth_config_json": `{}`}).Error)

				status, _, raw := f.call(t, route(f.handler))
				assert.Equal(t, fasthttp.StatusBadRequest, status, raw)
				assert.Contains(t, raw, "use initiate-verification instead")
				assert.Equal(t, 1, f.as.registrationCount(), "nothing is registered")
			})
		}
	}
}

// turnPerUserDiscoveryOff makes the fixture's client what turning
// per_user_discovery off leaves, through the store's own update as the client
// edit route does it: a per_user_oauth client that keeps its registration, has
// no admin discovery and no bootstrap stash, and is pending its admin step.
func (f *reregisterFixture) turnPerUserDiscoveryOff(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
	require.NoError(t, err)
	require.NoError(t, f.store.DB().Model(row).Updates(map[string]any{"auth_type": string(schemas.MCPAuthTypePerUserOauth), "per_user_discovery": true}).Error)
	row, err = f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
	require.NoError(t, err)
	row.PerUserDiscovery = schemas.Ptr(false)
	require.NoError(t, f.store.UpdateMCPClientConfig(ctx, reregisterMCPClientID, row))
	stored, err := storedMCPClient(ctx, f.store, reregisterMCPClientID)
	require.NoError(t, err)
	require.True(t, stored.PendingVerification, "fixture check: turning per_user_discovery off leaves it pending")
	require.Nil(t, stored.PendingOAuthConfig, "fixture check: no bootstrap stash")
}

// requireAdminSignInOnTheRegistration checks a pending_oauth answer opens the
// admin sign-in on the client's own OAuth config, with a status URL that
// follows the flow: the config has read "authorized" since the client was
// first verified, so its bare status would say so before anyone signed in.
func requireAdminSignInOnTheRegistration(t *testing.T, f *reregisterFixture, body map[string]any, raw string) {
	t.Helper()
	assert.Equal(t, "pending_oauth", body["status"], raw)
	assert.Equal(t, f.oauthConfigID, body["oauth_config_id"], raw)
	flowID, _ := body["flow_id"].(string)
	require.NotEmpty(t, flowID, raw)
	assert.Contains(t, fmt.Sprint(body["status_url"]), "flow_id="+url.QueryEscape(flowID))
	assert.NotEmpty(t, body["authorize_url"], raw)
	after, err := storedMCPClient(context.Background(), f.store, reregisterMCPClientID)
	require.NoError(t, err)
	require.NotNil(t, after.OauthConfigID)
	assert.Equal(t, f.oauthConfigID, *after.OauthConfigID, "the client stays linked to its OAuth config")
	assert.True(t, after.PendingVerification, "pending until the sign-in completes")
}

// TestReauthorizeMCPClient_SignsInOnTheRegistrationAfterPerUserDiscoveryOff:
// turning per_user_discovery off leaves a per_user_oauth client pending, and
// reauthorize, which is how its admin credential has always been refreshed,
// still signs the admin in on the registration it has: nothing is registered,
// so callers keep their sign-ins.
func TestReauthorizeMCPClient_SignsInOnTheRegistrationAfterPerUserDiscoveryOff(t *testing.T) {
	f := newReregisterFixture(t)
	f.turnPerUserDiscoveryOff(t)

	status, body, raw := f.call(t, f.handler.reauthorizeMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)
	requireAdminSignInOnTheRegistration(t, f, body, raw)
	assert.Equal(t, 1, f.as.registrationCount(), "nothing is registered")
	assert.Equal(t, f.registeredClientID, f.storedClientID(t))
	requireSingleAuditChange(t, f.lastCtx, "mcp_client.reauthorization_started")
}

// TestReregisterMCPClient_RegistersANewClientAfterPerUserDiscoveryOff: the
// same client whose provider no longer recognises its client_id can get a new
// one while it is pending. The admin sign-in that follows runs on it.
func TestReregisterMCPClient_RegistersANewClientAfterPerUserDiscoveryOff(t *testing.T) {
	f := newReregisterFixture(t)
	f.turnPerUserDiscoveryOff(t)

	status, body, raw := f.call(t, f.handler.reregisterMCPClient)
	require.Equal(t, fasthttp.StatusOK, status, raw)
	requireAdminSignInOnTheRegistration(t, f, body, raw)
	assert.Equal(t, 2, f.as.registrationCount(), "a new client is registered")
	assert.Equal(t, f.registeredClientID, body["previous_client_id"], raw)
	assert.NotEqual(t, f.registeredClientID, body["registered_client_id"], raw)
	assert.Equal(t, body["registered_client_id"], f.storedClientID(t))
	requireSingleAuditChange(t, f.lastCtx, "mcp_client.reregistered")
}

// TestInitiateMCPClientVerification_SignsInOnTheRegistrationTheClientKept: a
// per_user_oauth client pending its admin step with no bootstrap stash, which is
// what turning per_user_discovery off leaves, is verified by an admin sign-in on
// the registration it already has. Nothing is registered and the client keeps
// its OAuth config, so its callers keep their sign-ins, and the status URL
// follows the flow, because the config has read "authorized" since the client
// was first verified.
func TestInitiateMCPClientVerification_SignsInOnTheRegistrationTheClientKept(t *testing.T) {
	f := newReregisterFixture(t)
	f.turnPerUserDiscoveryOff(t)

	status, body, raw := f.call(t, f.handler.initiateMCPClientVerification)
	require.Equal(t, fasthttp.StatusOK, status, raw)
	requireAdminSignInOnTheRegistration(t, f, body, raw)
	assert.Equal(t, 1, f.as.registrationCount(), "nothing is registered")
	assert.Equal(t, f.registeredClientID, f.storedClientID(t))
	requireSingleAuditChange(t, f.lastCtx, "mcp_client.verification_initiated")
}

// TestMCPClientAdminSignIn_RecordsAnAllowedReturnURL: reauthorize, reregister and
// initiate-verification store a return_url whose origin is on
// mcp_oauth_return_url_allowlist on the flow they open. Any other is refused
// before anything is registered or started, and a later call without one clears
// it, so its callback keeps the Bifrost page.
func TestMCPClientAdminSignIn_RecordsAnAllowedReturnURL(t *testing.T) {
	const returnURL = "https://app.example.com/mcp/done"
	for _, tc := range []struct {
		name  string
		route func(*reregisterFixture) func(*fasthttp.RequestCtx)
		setup func(*testing.T, *reregisterFixture)
	}{
		{name: "reauthorize", route: func(f *reregisterFixture) func(*fasthttp.RequestCtx) { return f.handler.reauthorizeMCPClient }},
		{name: "reregister", route: func(f *reregisterFixture) func(*fasthttp.RequestCtx) { return f.handler.reregisterMCPClient }},
		{
			name:  "initiate-verification",
			route: func(f *reregisterFixture) func(*fasthttp.RequestCtx) { return f.handler.initiateMCPClientVerification },
			setup: func(t *testing.T, f *reregisterFixture) { f.turnPerUserDiscoveryOff(t) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReregisterFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			flowReturnURL := func(body map[string]any) string {
				flow, err := f.store.GetOauthFlowByID(context.Background(), fmt.Sprint(body["flow_id"]))
				require.NoError(t, err)
				require.NotNil(t, flow)
				return flow.ReturnURL
			}

			for _, refused := range []string{
				`{"return_url":"` + returnURL + `"}`,   // nothing allowlisted yet
				`{"return_url":"/api/mcp/clients"}`,    // a path off the dashboard
				`{"return_url":"javascript:alert(1)"}`, // not http(s)
				`{"return_url":"https://[EMAIL-1]"}`,   // userinfo
				`{not json`,
			} {
				status, _, raw := f.callWithBody(t, tc.route(f), refused)
				require.Equal(t, fasthttp.StatusBadRequest, status, "%s: %s", refused, raw)
			}
			assert.Equal(t, 1, f.as.registrationCount(), "a refused return_url registers nothing")

			libtest.SaveClientSettings(t, f.handler.store, func(cc *configstore.ClientConfig) {
				cc.MCPOAuthReturnURLAllowlist = []string{"https://app.example.com"}
			})
			status, body, raw := f.callWithBody(t, tc.route(f), `{"return_url":"`+returnURL+`"}`)
			require.Equal(t, fasthttp.StatusOK, status, raw)
			assert.Equal(t, returnURL, flowReturnURL(body))

			libtest.SaveClientSettings(t, f.handler.store, func(cc *configstore.ClientConfig) { cc.MCPOAuthReturnURLAllowlist = nil })
			status, body, raw = f.callWithBody(t, tc.route(f), `{"return_url":"/workspace/mcp-registry?from=sign-in"}`)
			require.Equal(t, fasthttp.StatusOK, status, raw)
			assert.Equal(t, "/workspace/mcp-registry?from=sign-in", flowReturnURL(body), "a dashboard page needs no allowlist entry")

			status, body, raw = f.call(t, tc.route(f))
			require.Equal(t, fasthttp.StatusOK, status, raw)
			assert.Empty(t, flowReturnURL(body), "a sign-in started without a return_url forgets the earlier one")
		})
	}
}

// TestInitiateMCPClientVerification_LeavesAPerUserOauthClientWithNoRecordAlone:
// a per_user_oauth client with no tools stored but no record of a pending admin
// step, as one stored before that record existed can be, is not pending, and
// initiate-verification refuses it as it always has.
func TestInitiateMCPClientVerification_LeavesAPerUserOauthClientWithNoRecordAlone(t *testing.T) {
	f := newReregisterFixture(t)
	ctx := context.Background()
	row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
	require.NoError(t, err)
	require.NoError(t, f.store.DB().Model(row).Updates(map[string]any{"auth_type": string(schemas.MCPAuthTypePerUserOauth), "pending_verification": false, "discovered_tools_json": ""}).Error)
	stored, err := storedMCPClient(ctx, f.store, reregisterMCPClientID)
	require.NoError(t, err)
	require.False(t, stored.PendingVerification, "no record, no stash: not pending")

	status, _, raw := f.call(t, f.handler.initiateMCPClientVerification)
	assert.Equal(t, fasthttp.StatusBadRequest, status, raw)
	assert.Contains(t, raw, "no pending OAuth bootstrap config")
	assert.Equal(t, 1, f.as.registrationCount(), "nothing is registered")
}

// TestCompleteMCPClientOAuth_WaitsForTheAdminSignInOnAKeptRegistration: the
// config of a client verifying on the registration it kept has read
// "authorized" since the client was first verified, so a completion sent
// before the admin has signed in gets past the status check. With no fresh
// admin sign-in token there is nothing to verify with: it is refused as not
// finished yet, and the client stays pending.
func TestCompleteMCPClientOAuth_WaitsForTheAdminSignInOnAKeptRegistration(t *testing.T) {
	f := newReregisterFixture(t)
	ctx := context.Background()
	f.turnPerUserDiscoveryOff(t)
	oauthRow, err := f.store.GetOauthConfigByID(ctx, f.oauthConfigID)
	require.NoError(t, err)
	oauthRow.Status = "authorized"
	require.NoError(t, f.store.UpdateOauthConfig(ctx, oauthRow))
	f.handler.oauthHandler = newMCPOAuthHandler(t, f.handler.store.OAuthProvider, f.handler.store)
	status, _, raw := f.call(t, f.handler.initiateMCPClientVerification)
	require.Equal(t, fasthttp.StatusOK, status, raw)

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	rctx := initCtx(&req)
	rctx.SetUserValue("id", f.oauthConfigID)
	f.handler.completeMCPClientOAuth(rctx)

	assert.Equal(t, fasthttp.StatusConflict, rctx.Response.StatusCode(), string(rctx.Response.Body()))
	assert.Contains(t, string(rctx.Response.Body()), "the admin has not finished signing in")
	stored, err := storedMCPClient(ctx, f.store, reregisterMCPClientID)
	require.NoError(t, err)
	assert.True(t, stored.PendingVerification, "still pending its admin step")
}

// TestAddMCPClient_TokenExchangeWithoutTheAdminsTokenIsStoredPending: with no
// identity-provider token to verify as, the client is created pending its admin
// step, and that is what the row and the runtime are given.
func TestAddMCPClient_TokenExchangeWithoutTheAdminsTokenIsStoredPending(t *testing.T) {
	h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
	ctx := context.Background()
	body := `{"name":"jira","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"token_exchange",` +
		`"token_exchange":{"audience":"api://jira","client_id":"exchange-app"},"tools_to_execute":["*"]}`
	// A deployment that supports token exchange, and no identity-provider token
	// on the request.
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bctx.SetValue(schemas.BifrostContextKeyIsEnterprise, true)
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBodyString(body)
	rctx := initCtx(&req)
	rctx.SetUserValue(lib.FastHTTPUserValueBifrostContext, bctx)
	rctx.SetUserValue(lib.FastHTTPUserValueBifrostCancel, context.CancelFunc(func() {}))
	h.addMCPClient(rctx)
	require.Equal(t, fasthttp.StatusOK, rctx.Response.StatusCode(), string(rctx.Response.Body()))

	require.Len(t, recorder.added, 1)
	assert.True(t, recorder.added[0].PendingVerification, "the runtime parks it")
	stored, err := storedMCPClient(ctx, h.store.ConfigStore, recorder.added[0].ID)
	require.NoError(t, err)
	assert.True(t, stored.PendingVerification, "and the row records it")
}

// TestAddMCPClient_TokenExchangeRefusedWhileTheClientSettingsRecordSaysError checks that the
// dual_credential_conflict_behavior gate on a token_exchange create reads the client settings
// record, not the stored row: with the record at 'error' the create is refused while the row says
// prefer_idp, and nothing reaches the runtime.
func TestAddMCPClient_TokenExchangeRefusedWhileTheClientSettingsRecordSaysError(t *testing.T) {
	h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
	libtest.WithSettings(t, h.store, libtest.Settings{Client: &configstore.ClientConfig{DualCredentialConflictBehavior: configtables.DualCredentialConflictBehaviorError}})
	require.NoError(t, h.store.ConfigStore.UpdateClientConfig(context.Background(), &configstore.ClientConfig{DualCredentialConflictBehavior: configtables.DualCredentialConflictBehaviorPreferIDP}))
	bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bctx.SetValue(schemas.BifrostContextKeyIsEnterprise, true)
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"name":"jira","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"token_exchange",` +
		`"token_exchange":{"audience":"api://jira","client_id":"exchange-app"},"tools_to_execute":["*"]}`)
	rctx := initCtx(&req)
	rctx.SetUserValue(lib.FastHTTPUserValueBifrostContext, bctx)
	rctx.SetUserValue(lib.FastHTTPUserValueBifrostCancel, context.CancelFunc(func() {}))
	h.addMCPClient(rctx)

	require.Equal(t, fasthttp.StatusBadRequest, rctx.Response.StatusCode(), string(rctx.Response.Body()))
	assert.Contains(t, string(rctx.Response.Body()), "dual_credential_conflict_behavior is 'error'")
	assert.Empty(t, recorder.added, "refused before the runtime is given the client")
}

// TestVerifyMCPClientHeaders_AFailedRecordFailsOnlyAClientReadFromIt: a client
// without per_user_discovery is read from the tools verification stores, so a
// failure to also record the step is logged and the verification succeeds. A
// client with it is read from the record alone, so the same failure fails the
// request, leaving the client pending and the retry open.
func TestVerifyMCPClientHeaders_AFailedRecordFailsOnlyAClientReadFromIt(t *testing.T) {
	ctx := context.Background()
	for _, perUser := range []bool{false, true} {
		t.Run(fmt.Sprintf("per_user_discovery=%v", perUser), func(t *testing.T) {
			client := &schemas.MCPClientConfig{
				ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
				PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
			}
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t, client))
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			h.store.ConfigStore = recordFailingStore{h.store.ConfigStore}

			status, body := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-api-key":"sample"}}`, client.ID, false)

			stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
			require.NoError(t, err)
			if perUser {
				assert.Equal(t, fasthttp.StatusInternalServerError, status, body)
				assert.True(t, stored.PendingVerification, "still pending, so a retry re-runs verification")
				assert.Empty(t, recorder.verified)
			} else {
				assert.Equal(t, fasthttp.StatusOK, status, body)
				assert.False(t, stored.PendingVerification, "the stored tools record the step")
				assert.Equal(t, []string{client.ID}, recorder.toolsSet)
			}
		})
	}
}

// reloadFailingRecordStore is the real store with every read of its database failing once a
// verification is recorded, as a database that drops out right after that commit.
type reloadFailingRecordStore struct {
	configstore.ConfigStore
	readsFail *atomic.Bool
}

// ClearMCPClientPendingVerification records the verification, then fails the reads after it.
func (s reloadFailingRecordStore) ClearMCPClientPendingVerification(ctx context.Context, id string) error {
	if err := s.ConfigStore.ClearMCPClientPendingVerification(ctx, id); err != nil {
		return err
	}
	s.readsFail.Store(true)
	return nil
}

// failReadsWhile has every query on db fail while readsFail is set.
func failReadsWhile(t *testing.T, db *gorm.DB, readsFail *atomic.Bool) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:fail_reads", func(tx *gorm.DB) {
		if readsFail.Load() {
			_ = tx.AddError(errors.New("sql: database is closed"))
		}
	}))
}

// TestAdminVerification_ARecordNotReloadedStillActivatesTheClient: once the store records a
// client's admin verification, a retry finds the client verified and cannot run the step again.
// So when only reading that record back into memory fails, each admin verification route still
// hands the runtime the verification's result, then answers the failed reload.
func TestAdminVerification_ARecordNotReloadedStillActivatesTheClient(t *testing.T) {
	ctx := context.Background()
	for _, route := range []string{"verify-headers", "verify-exchange"} {
		for _, perUser := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/per_user_discovery=%v", route, perUser), func(t *testing.T) {
				var (
					h        *MCPHandler
					recorder *verificationRecorder
					client   *schemas.MCPClientConfig
				)
				if route == "verify-headers" {
					client = &schemas.MCPClientConfig{
						ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
						ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
						PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
					}
					h, recorder = newVerificationHandler(t, newVerificationRuntime(t, client))
				} else {
					client = &schemas.MCPClientConfig{
						ID: "client-jira", Name: "jira", ConnectionType: schemas.MCPConnectionTypeHTTP,
						ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypeTokenExchange,
						TokenExchange:  &schemas.MCPTokenExchangeConfig{Audience: "api://jira", ClientID: schemas.NewSecretVar("exchange-app")},
						ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
					}
					h, recorder = newVerificationHandler(t, newVerificationRuntime(t))
				}
				require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
				readsFail := &atomic.Bool{}
				failReadsWhile(t, h.store.ConfigStore.DB(), readsFail)
				h.store.ConfigStore = reloadFailingRecordStore{ConfigStore: h.store.ConfigStore, readsFail: readsFail}

				var req fasthttp.Request
				req.Header.SetMethod(fasthttp.MethodPost)
				req.Header.SetContentType("application/json")
				if route == "verify-headers" {
					req.SetBodyString(`{"user_headers":{"x-api-key":"sample"}}`)
				}
				rctx := initCtx(&req)
				rctx.SetUserValue("id", client.ID)
				if route == "verify-headers" {
					h.verifyMCPClientHeaders(rctx)
				} else {
					withInboundBearer(t, rctx, "admin-idp-token")
					h.verifyMCPClientExchange(rctx)
				}
				readsFail.Store(false)
				status, body := rctx.Response.StatusCode(), string(rctx.Response.Body())

				assert.Equal(t, fasthttp.StatusInternalServerError, status, body)
				assert.Contains(t, body, "failed to reload in-memory state", "the failed reload is reported, not a retry that can no longer run")
				requireSingleAuditChange(t, rctx, map[string]string{"verify-headers": "mcp_client.headers_verified", "verify-exchange": "mcp_client.exchange_verified"}[route])
				stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
				require.NoError(t, err)
				assert.False(t, stored.PendingVerification, "the step is recorded")
				if perUser {
					assert.Equal(t, []string{client.ID}, recorder.verified, "the client is still asked to reconnect with its stored credentials")
				} else {
					assert.Equal(t, []string{client.ID}, recorder.toolsSet, "the runtime is handed the tools found")
				}
			})
		}
	}
}

// TestAdminVerification_AFailedRecordStillAuditsTheStoredTools: with per_user_discovery on, a
// failed verification record answers 500, but the tools write before it is saved, so the
// verification is still recorded in the audit log.
func TestAdminVerification_AFailedRecordStillAuditsTheStoredTools(t *testing.T) {
	ctx := context.Background()
	client := &schemas.MCPClientConfig{
		ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(true),
	}
	h, _ := newVerificationHandler(t, newVerificationRuntime(t, client))
	require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
	h.store.ConfigStore = recordFailingStore{ConfigStore: h.store.ConfigStore}

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"user_headers":{"x-api-key":"sample"}}`)
	rctx := initCtx(&req)
	rctx.SetUserValue("id", client.ID)
	h.verifyMCPClientHeaders(rctx)

	assert.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), string(rctx.Response.Body()))
	assert.Contains(t, string(rctx.Response.Body()), "recording the verification failed")
	requireSingleAuditChange(t, rctx, "mcp_client.headers_verified")
}

// toolsReloadFailingStore is the real store with every read of the MCP client rows failing once a
// verification's tools are persisted, as a database that drops those reads right after that commit.
type toolsReloadFailingStore struct {
	configstore.ConfigStore
	readsFail *atomic.Bool
}

// UpdateMCPClientConfig persists the client, then fails the client row reads after it.
func (s toolsReloadFailingStore) UpdateMCPClientConfig(ctx context.Context, id string, client *configtables.TableMCPClient) error {
	if err := s.ConfigStore.UpdateMCPClientConfig(ctx, id, client); err != nil {
		return err
	}
	s.readsFail.Store(true)
	return nil
}

// failMCPClientReadsWhile has every query of the MCP client rows on db fail while readsFail is
// set, leaving the credential tables readable.
func failMCPClientReadsWhile(t *testing.T, db *gorm.DB, readsFail *atomic.Bool) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:fail_mcp_client_reads", func(tx *gorm.DB) {
		if readsFail.Load() && tx.Statement.Table == (configtables.TableMCPClient{}).TableName() {
			_ = tx.AddError(errors.New("sql: database is closed"))
		}
	}))
}

// TestAdminVerification_ToolsNotReloadedStillActivatesTheClient: once a client without
// per_user_discovery has its discovered tools stored, it reads as verified, so a retry stops at the
// replay guard and cannot finish the step. So when only reading the row back into memory fails,
// each admin verification route still records the step, hands the runtime the tools found and
// keeps the admin's credential, then answers the failed reload.
func TestAdminVerification_ToolsNotReloadedStillActivatesTheClient(t *testing.T) {
	ctx := context.Background()
	for _, route := range []string{"verify-headers", "verify-exchange"} {
		t.Run(route, func(t *testing.T) {
			var (
				h        *MCPHandler
				recorder *verificationRecorder
				client   *schemas.MCPClientConfig
			)
			if route == "verify-headers" {
				client = &schemas.MCPClientConfig{
					ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
					PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(false),
				}
				h, recorder = newVerificationHandler(t, newVerificationRuntime(t, client))
			} else {
				client = &schemas.MCPClientConfig{
					ID: "client-jira", Name: "jira", ConnectionType: schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypeTokenExchange,
					TokenExchange:  &schemas.MCPTokenExchangeConfig{Audience: "api://jira", ClientID: schemas.NewSecretVar("exchange-app")},
					ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(false),
				}
				h, recorder = newVerificationHandler(t, newVerificationRuntime(t))
			}
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			readsFail := &atomic.Bool{}
			failMCPClientReadsWhile(t, h.store.ConfigStore.DB(), readsFail)
			h.store.ConfigStore = toolsReloadFailingStore{ConfigStore: h.store.ConfigStore, readsFail: readsFail}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			if route == "verify-headers" {
				req.SetBodyString(`{"user_headers":{"x-api-key":"sample"}}`)
			}
			rctx := initCtx(&req)
			rctx.SetUserValue("id", client.ID)
			if route == "verify-headers" {
				h.verifyMCPClientHeaders(rctx)
			} else {
				withInboundBearer(t, rctx, "admin-idp-token")
				h.verifyMCPClientExchange(rctx)
			}
			readsFail.Store(false)
			status, body := rctx.Response.StatusCode(), string(rctx.Response.Body())

			assert.Equal(t, fasthttp.StatusInternalServerError, status, body)
			assert.Contains(t, body, "failed to reload in-memory state", "the failed reload is reported, not a retry that can no longer run")
			requireSingleAuditChange(t, rctx, map[string]string{"verify-headers": "mcp_client.headers_verified", "verify-exchange": "mcp_client.exchange_verified"}[route])
			stored, err := storedMCPClient(ctx, h.store.ConfigStore, client.ID)
			require.NoError(t, err)
			assert.False(t, stored.PendingVerification, "the stored tools record the step")
			assert.Equal(t, []string{client.ID}, recorder.toolsSet, "the runtime is handed the tools found, so it leaves pending_verification")
			if route == "verify-headers" {
				admin, err := h.store.ConfigStore.GetAdminMCPPerUserHeaderCredentialsByClientIDs(ctx, []string{client.ID})
				require.NoError(t, err)
				assert.Len(t, admin, 1, "the admin's sample headers are kept")
			} else {
				admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, client.ID)
				require.NoError(t, err)
				assert.NotNil(t, admin, "the admin's exchanged token is kept")
			}
		})
	}
}

// concurrentVerifier is a verificationRecorder whose header verification records the client as
// verified in the database before it answers, as a concurrent verify-headers request finishing first
// does. reloadErr, when set, is what every reload of the client returns.
type concurrentVerifier struct {
	*verificationRecorder
	store     configstore.ConfigStore
	reloadErr error
}

// VerifyHeadersConnection verifies through the recorder, then records the client as verified in
// the database before it answers.
func (v *concurrentVerifier) VerifyHeadersConnection(ctx context.Context, config *schemas.MCPClientConfig, headers map[string]string) (*schemas.MCPDiscovery, error) {
	discovery, err := v.verificationRecorder.VerifyHeadersConnection(ctx, config, headers)
	if err != nil {
		return nil, err
	}
	if err := v.store.UpdateMCPClientDiscovery(ctx, config.ID, discovery); err != nil {
		return nil, err
	}
	return discovery, v.store.ClearMCPClientPendingVerification(ctx, config.ID)
}

// ReloadMCPClient answers reloadErr when it is set, and otherwise reloads through the recorder.
func (v *concurrentVerifier) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if v.reloadErr != nil {
		return v.reloadErr
	}
	return v.verificationRecorder.ReloadMCPClient(ctx, id, opts...)
}

// TestVerifyHeaders_AConcurrentVerificationIsReloaded: when another verify-headers request records
// the client as verified while this one dials, this request stops at the replay guard and answers
// the other's result, and memory is brought up to the verified row, since that request's own reload
// may have failed. A reload that fails here answers saved but not applied.
func TestVerifyHeaders_AConcurrentVerificationIsReloaded(t *testing.T) {
	ctx := context.Background()
	for _, reloadFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "reloaded", true: "reload fails"}[reloadFails], func(t *testing.T) {
			client := &schemas.MCPClientConfig{
				ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders,
				PerUserHeaderKeys: []string{"x-api-key"}, ToolsToExecute: []string{"*"}, PendingVerification: true, PerUserDiscovery: schemas.Ptr(false),
			}
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t, client))
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			verifier := &concurrentVerifier{verificationRecorder: recorder, store: h.store.ConfigStore}
			if reloadFails {
				verifier.reloadErr = lib.NotApplied(livestore.KindMCPClient, client.ID, errors.New("connect refused"))
			}
			h.manager = verifier

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			req.SetBodyString(`{"user_headers":{"x-api-key":"sample"}}`)
			rctx := initCtx(&req)
			rctx.SetUserValue("id", client.ID)
			h.verifyMCPClientHeaders(rctx)
			status, body := rctx.Response.StatusCode(), string(rctx.Response.Body())

			if reloadFails {
				assert.Equal(t, fasthttp.StatusInternalServerError, status, body)
				assert.Contains(t, body, SavedNotAppliedCode)
				return
			}
			assert.Equal(t, fasthttp.StatusOK, status, body)
			assert.Contains(t, body, "MCP client verified. 1 tools discovered.")
			held := recorder.heldMCPClient(client.ID)
			require.NotNil(t, held, "memory holds the client")
			assert.False(t, held.PendingVerification, "memory holds the verified row")
			assert.Empty(t, recorder.toolsSet, "the other request's result is not applied a second time")
		})
	}
}

// TestAdminCredentialRoutes_RefuseAVerifiedPerUserDiscoveryClient: a verified
// client with per_user_discovery on keeps no admin credential, so the routes that
// refresh one refuse it: reauthorize, and verify-headers or verify-exchange once
// the client is verified. Reregister still runs, since callers need the new
// client registration it makes.
func TestAdminCredentialRoutes_RefuseAVerifiedPerUserDiscoveryClient(t *testing.T) {
	ctx := context.Background()
	t.Run("reauthorize", func(t *testing.T) {
		f := newReregisterFixture(t)
		row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
		require.NoError(t, err)
		require.NoError(t, f.store.DB().Model(row).Updates(map[string]any{"auth_type": string(schemas.MCPAuthTypePerUserOauth), "per_user_discovery": true}).Error)

		status, _, raw := f.call(t, f.handler.reauthorizeMCPClient)
		assert.Equal(t, fasthttp.StatusBadRequest, status, raw)
		assert.Contains(t, raw, "keeps no admin credential")

		status, _, raw = f.call(t, f.handler.reregisterMCPClient)
		assert.Equal(t, fasthttp.StatusOK, status, raw)
	})

	t.Run("verify-headers", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		client := headersNotesClient()
		createSignInClient(t, h.store.ConfigStore, client, true)

		status, body := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-api-key":"sample"}}`, client.ID, false)
		assert.Equal(t, fasthttp.StatusBadRequest, status, body)
		assert.Contains(t, body, "keeps no admin credential")
		assert.Empty(t, recorder.verified)
	})

	t.Run("verify-exchange", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		client := &schemas.MCPClientConfig{
			ID: "client-jira", Name: "jira", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypeTokenExchange,
			TokenExchange:  &schemas.MCPTokenExchangeConfig{Audience: "api://jira", ClientID: schemas.NewSecretVar("exchange-app")},
			ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(true),
		}
		require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))

		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		rctx := initCtx(&req)
		rctx.SetUserValue("id", client.ID)
		withInboundBearer(t, rctx, "admin-idp-token")
		h.verifyMCPClientExchange(rctx)
		assert.Equal(t, fasthttp.StatusBadRequest, rctx.Response.StatusCode(), string(rctx.Response.Body()))
		assert.Contains(t, string(rctx.Response.Body()), "keeps no admin credential")
		assert.Empty(t, recorder.verified)
	})
}

// TestCompleteMCPClientOAuth_ARepairSignInOfAPerUserDiscoveryClientKeepsNothing:
// an admin sign-in completing for a verified client with per_user_discovery on
// (after a new client registration, say) only verifies it: the sign-in is
// deleted and nothing found with it is kept.
func TestCompleteMCPClientOAuth_ARepairSignInOfAPerUserDiscoveryClientKeepsNothing(t *testing.T) {
	ctx := context.Background()
	h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
	require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
		ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
		AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
	}))
	require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
		OauthConfigID: schemas.Ptr("oauth-wiki"), ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(true),
	}, nil))
	require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
		ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
	}))

	status, body := doMCPRequest(t, h.completeMCPClientOAuth, fasthttp.MethodPost, "", "oauth-wiki", false)
	require.Equal(t, fasthttp.StatusOK, status, body)

	staging, err := h.store.ConfigStore.GetSharedOauthTokenByConfigID(ctx, "oauth-wiki")
	require.NoError(t, err)
	assert.Nil(t, staging, "the sign-in is deleted")
	admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, "client-wiki")
	require.NoError(t, err)
	assert.Nil(t, admin, "and not kept as the admin credential")
	stored, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
	require.NoError(t, err)
	assert.Nil(t, stored.DiscoveredTools)
	assert.Empty(t, recorder.toolsSet)
}

// TestCompleteMCPClientOAuth_KeepsADescriptionEditedDuringVerification: verification is a call to
// the upstream and can take a while. A description edited meanwhile is the latest one, so
// completing the sign-in must not write the description it read before verifying back over it, in
// the database or in the runtime.
func TestCompleteMCPClientOAuth_KeepsADescriptionEditedDuringVerification(t *testing.T) {
	ctx := context.Background()
	h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
	require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
		ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
		AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
	}))
	require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID: "client-wiki", Name: "wiki", Description: "Wiki search", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
		OauthConfigID: schemas.Ptr("oauth-wiki"), PendingOAuthConfig: &schemas.OAuth2Config{}, ToolsToExecute: []string{"*"},
	}, nil))
	require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
		ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
	}))
	recorder.onVerify = func() {
		row, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
		require.NoError(t, err)
		row.Description = "Edited while verifying"
		require.NoError(t, h.store.ConfigStore.UpdateMCPClientConfig(ctx, "client-wiki", row))
	}

	status, body := doMCPRequest(t, h.completeMCPClientOAuth, fasthttp.MethodPost, "", "oauth-wiki", false)
	require.Equal(t, fasthttp.StatusOK, status, body)

	stored, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
	require.NoError(t, err)
	assert.Equal(t, "Edited while verifying", stored.Description)
	held := recorder.heldMCPClient("client-wiki")
	require.NotNil(t, held, "memory holds the client")
	assert.Equal(t, "Edited while verifying", held.Description, "memory, which the runtime follows, holds the database's description")
}

// refusingPerUserVerifier is the verification recorder whose per-user verification the MCP
// server refuses.
type refusingPerUserVerifier struct{ *verificationRecorder }

// VerifyPerUserOAuthConnection answers what an upstream that refuses the token answers.
func (refusingPerUserVerifier) VerifyPerUserOAuthConnection(context.Context, *schemas.MCPClientConfig, string) (*schemas.MCPDiscovery, error) {
	return nil, errors.New("authorization required")
}

// TestCompleteMCPClientOAuth_APerUserSignInTheServerRefusesAnswers422: when the MCP server
// refuses the admin's per-user sign-in, the completion answers 422 and saves nothing, both for a
// client whose sign-in is still pending and for a repair of an existing client.
func TestCompleteMCPClientOAuth_APerUserSignInTheServerRefusesAnswers422(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		message string
	}{
		{name: "pending sign-in", pending: true, message: "The MCP server refused the connection with the new OAuth credentials, so nothing was saved: "},
		{name: "repair", message: "The MCP server refused the connection with the new OAuth credentials, so nothing was changed: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			h.manager = withEvictions(refusingPerUserVerifier{recorder}, &evictionLog{})
			require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
				ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
				AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
			}))
			client := &schemas.MCPClientConfig{
				ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
				OauthConfigID: schemas.Ptr("oauth-wiki"), ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(false),
			}
			if tc.pending {
				client.PendingOAuthConfig = &schemas.OAuth2Config{}
				client.PendingVerification = true
			}
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
				ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
			}))

			status, body := doMCPRequest(t, h.completeMCPClientOAuth, fasthttp.MethodPost, "", "oauth-wiki", false)
			require.Equal(t, fasthttp.StatusUnprocessableEntity, status, body)
			assert.Contains(t, body, tc.message+"authorization required")

			stored, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
			require.NoError(t, err)
			assert.Equal(t, tc.pending, stored.PendingVerification, "the client is as it was")
			assert.Nil(t, stored.DiscoveredTools)
			admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, "client-wiki")
			require.NoError(t, err)
			assert.Nil(t, admin, "the sign-in is not kept as the admin credential")
			assert.Empty(t, recorder.toolsSet)
		})
	}
}

// reloadFailingToolListStore is the real store whose reads start failing once an MCP client's
// tool list is written, as a database that drops out right after that commit.
type reloadFailingToolListStore struct {
	configstore.ConfigStore
	readsFail *atomic.Bool
}

// UpdateMCPClientConfig writes the client, then turns the read failures on.
func (s reloadFailingToolListStore) UpdateMCPClientConfig(ctx context.Context, id string, client *configtables.TableMCPClient) error {
	if err := s.ConfigStore.UpdateMCPClientConfig(ctx, id, client); err != nil {
		return err
	}
	s.readsFail.Store(true)
	return nil
}

// TestCompleteMCPClientOAuth_AnAdminRepairNotReloadedStillHandsTheRuntimeItsDiscovery: once an
// admin repair sign-in is promoted to the admin credential, a retried completion finds no sign-in
// to promote and answers 409. So the read of the repaired client back into memory is retried: one
// failed read is read again and the route succeeds. When every retry fails, the route still
// persists and hands the runtime what verification found, keeps the client's previous record, and
// answers the failed reload.
func TestCompleteMCPClientOAuth_AnAdminRepairNotReloadedStillHandsTheRuntimeItsDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failOnce bool
	}{
		{name: "a read failing once is retried", failOnce: true},
		{name: "reads failing past the retries keep the previous record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
				ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
				AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
			}))
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
				ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
				OauthConfigID: schemas.Ptr("oauth-wiki"), ToolsToExecute: []string{"*"},
			}, nil))
			require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
				ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
			}))
			require.NoError(t, h.manager.ReloadMCPClient(ctx, "client-wiki"))
			previous := findMCPClientConfig(h.store, "client-wiki")
			require.NotNil(t, previous)
			readsFail := &atomic.Bool{}
			require.NoError(t, h.store.ConfigStore.DB().Callback().Query().Before("gorm:query").Register("test:fail_reads", func(tx *gorm.DB) {
				if tc.failOnce && !readsFail.CompareAndSwap(true, false) || !tc.failOnce && !readsFail.Load() {
					return
				}
				_ = tx.AddError(errors.New("sql: database is closed"))
			}))
			h.store.ConfigStore = reloadFailingToolListStore{ConfigStore: h.store.ConfigStore, readsFail: readsFail}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			req.Header.SetContentType("application/json")
			rctx := initCtx(&req)
			rctx.SetUserValue("id", "oauth-wiki")
			h.completeMCPClientOAuth(rctx)
			status, body := rctx.Response.StatusCode(), string(rctx.Response.Body())
			requireSingleAuditChange(t, rctx, "mcp_client.oauth_completed")
			failedRead := !tc.failOnce || !readsFail.Load()
			readsFail.Store(false)
			require.True(t, failedRead, "the reload's first read failed")
			current := findMCPClientConfig(h.store, "client-wiki")
			require.NotNil(t, current)
			if tc.failOnce {
				assert.Equal(t, fasthttp.StatusOK, status, body, "the retried read brings the client into memory")
			} else {
				assert.Equal(t, fasthttp.StatusInternalServerError, status, body)
				assert.Contains(t, body, "failed to reload in-memory state", "the failed reload is reported, not a retry that can no longer run")
				assert.Same(t, previous, current, "the client keeps its previous record")
			}

			admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, "client-wiki")
			require.NoError(t, err)
			require.NotNil(t, admin, "the sign-in is promoted to the admin credential")
			stored, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
			require.NoError(t, err)
			assert.Contains(t, stored.DiscoveredTools, "wiki-search", "the tool list is written")
			assert.Equal(t, "Search before you write.", stored.DiscoveredInstructions, "the rest of the discovery is persisted")
			assert.Equal(t, []string{"client-wiki"}, recorder.toolsSet, "the runtime is handed the discovery")
		})
	}
}

// assertKeepsNoDiscovery checks the client's stored row keeps nothing the admin's verification
// found: no tools, instructions, resources or prompts.
func assertKeepsNoDiscovery(t *testing.T, h *MCPHandler, clientID string) {
	t.Helper()
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), clientID)
	require.NoError(t, err)
	assert.Nil(t, row.DiscoveredTools)
	assert.Empty(t, row.DiscoveredInstructions)
	assert.Nil(t, row.DiscoveredResources)
	assert.Nil(t, row.DiscoveredResourceTemplates)
	assert.Nil(t, row.DiscoveredPrompts)
}

// TestAddMCPClient_WithPerUserDiscoveryKeepsNothingFromVerification: a client
// created with per_user_discovery on is verified the same way, and keeps neither
// the tools found nor the admin's credential. The flag is refused where it
// cannot apply.
func TestAddMCPClient_WithPerUserDiscoveryKeepsNothingFromVerification(t *testing.T) {
	ctx := context.Background()
	create := func(t *testing.T, h *MCPHandler, body string, values map[schemas.BifrostContextKey]any) (int, string) {
		t.Helper()
		bctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		for key, value := range values {
			bctx.SetValue(key, value)
		}
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		req.Header.SetContentType("application/json")
		req.SetBodyString(body)
		rctx := initCtx(&req)
		rctx.SetUserValue(lib.FastHTTPUserValueBifrostContext, bctx)
		rctx.SetUserValue(lib.FastHTTPUserValueBifrostCancel, context.CancelFunc(func() {}))
		h.addMCPClient(rctx)
		return rctx.Response.StatusCode(), string(rctx.Response.Body())
	}

	t.Run("per_user_headers", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		status, body := create(t, h, `{"name":"notes","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"per_user_headers",`+
			`"per_user_header_keys":["x-api-key"],"user_headers":{"x-api-key":"sample"},"tools_to_execute":["*"],"per_user_discovery":true}`, nil)
		require.Equal(t, fasthttp.StatusOK, status, body)

		require.Len(t, recorder.added, 1)
		assert.Equal(t, schemas.Ptr(true), recorder.added[0].PerUserDiscovery)
		stored, err := storedMCPClient(ctx, h.store.ConfigStore, recorder.added[0].ID)
		require.NoError(t, err)
		assert.Equal(t, schemas.Ptr(true), stored.PerUserDiscovery)
		assertKeepsNoDiscovery(t, h, recorder.added[0].ID)
		assert.False(t, stored.PendingVerification, "verified")
		_, err = h.store.MCPHeadersProvider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "", recorder.added[0].ID)
		assert.Error(t, err, "the admin's sample headers are not kept as a credential")
	})

	t.Run("token_exchange", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		status, body := create(t, h, `{"name":"jira","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"token_exchange",`+
			`"token_exchange":{"audience":"api://jira","client_id":"exchange-app"},"tools_to_execute":["*"],"per_user_discovery":true}`,
			map[schemas.BifrostContextKey]any{schemas.BifrostContextKeyIsEnterprise: true, schemas.BifrostContextKeyMCPInboundBearer: "admin-idp-token"})
		require.Equal(t, fasthttp.StatusOK, status, body)

		require.Len(t, recorder.added, 1)
		stored, err := storedMCPClient(ctx, h.store.ConfigStore, recorder.added[0].ID)
		require.NoError(t, err)
		assert.Equal(t, schemas.Ptr(true), stored.PerUserDiscovery)
		assertKeepsNoDiscovery(t, h, recorder.added[0].ID)
		assert.False(t, stored.PendingVerification, "verified")
		admin, err := h.store.ConfigStore.GetAdminOauthTokenByMCPClientID(ctx, recorder.added[0].ID)
		require.NoError(t, err)
		assert.Nil(t, admin, "the admin's exchanged token is not kept")
	})

	t.Run("per_user_oauth", func(t *testing.T) {
		h, _ := newVerificationHandler(t, newVerificationRuntime(t))
		status, body := create(t, h, `{"name":"wiki","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"per_user_oauth",`+
			`"oauth_config":{"client_id":"bifrost","authorize_url":"https://idp.invalid/authorize","token_url":"https://idp.invalid/token"},"tools_to_execute":["*"],"per_user_discovery":true}`, nil)
		require.Equal(t, fasthttp.StatusOK, status, body)

		// Created once the admin's sign-in completes, from the config kept until then.
		var started struct {
			OauthConfigID string `json:"oauth_config_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &started))
		pending, err := h.oauthHandler.GetPendingMCPClient(started.OauthConfigID)
		require.NoError(t, err)
		require.NotNil(t, pending)
		assert.Equal(t, schemas.Ptr(true), pending.PerUserDiscovery)
	})

	t.Run("refused for a shared auth type", func(t *testing.T) {
		h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
		status, body := create(t, h, `{"name":"notes","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"headers",`+
			`"tools_to_execute":["*"],"per_user_discovery":true}`, nil)
		assert.Equal(t, fasthttp.StatusBadRequest, status, body)
		assert.Contains(t, body, "per_user_discovery is only valid for per-user auth types")
		assert.Empty(t, recorder.added)
	})
}

// oauthLinkReadFailingStore links a client to its OAuth config, then fails every read after it,
// as a database that drops out right after that commit.
type oauthLinkReadFailingStore struct {
	configstore.ConfigStore
	readsFail *atomic.Bool
}

func (s oauthLinkReadFailingStore) UpdateMCPClientOAuthConfigID(ctx context.Context, id string, oauthConfigID *string) error {
	if err := s.ConfigStore.UpdateMCPClientOAuthConfigID(ctx, id, oauthConfigID); err != nil {
		return err
	}
	s.readsFail.Store(true)
	return nil
}

// TestInitiateMCPClientVerification_RecordedWhenTheReloadAfterTheLinkFails: a bootstrapped
// client's verification links it to a new OAuth config; when the read back into memory then
// fails, the route answers 500 and the saved link is still recorded.
func TestInitiateMCPClientVerification_RecordedWhenTheReloadAfterTheLinkFails(t *testing.T) {
	f := newReregisterFixture(t)
	ctx := context.Background()
	stash, err := json.Marshal(&schemas.OAuth2Config{
		AuthorizeURL:    f.as.server.URL + "/authorize",
		TokenURL:        f.as.server.URL + "/token",
		RegistrationURL: bifrost.Ptr(f.as.server.URL + "/register"),
		RedirectURI:     "http://localhost:8080/api/oauth/callback",
		ServerURL:       f.as.server.URL,
		Scopes:          []string{"openid"},
	})
	require.NoError(t, err)
	row, err := f.store.GetMCPClientByID(ctx, reregisterMCPClientID)
	require.NoError(t, err)
	require.NoError(t, f.store.DB().Model(row).Updates(map[string]any{"pending_oauth_config_json": string(stash), "pending_verification": true}).Error)
	f.handler.store = libtest.FromStore(t, f.handler.store)
	f.handler.oauthHandler = newMCPOAuthHandler(t, f.handler.store.OAuthProvider, f.handler.store)
	readsFail := &atomic.Bool{}
	failReadsWhile(t, f.store.DB(), readsFail)
	f.handler.store.ConfigStore = oauthLinkReadFailingStore{ConfigStore: f.store, readsFail: readsFail}

	status, _, raw := f.call(t, f.handler.initiateMCPClientVerification)
	linked := readsFail.Load()
	readsFail.Store(false)

	require.True(t, linked, "fixture check: the link was written: %s", raw)
	require.Equal(t, fasthttp.StatusInternalServerError, status, raw)
	requireSingleAuditChange(t, f.lastCtx, "mcp_client.verification_initiated")
}

// TestCompleteMCPClientOAuth_BootstrapCompletionRecordedWhenALaterStepFails: completing the
// admin sign-in of a client bootstrapped from config.json saves the verification, then clears
// the bootstrap record and reads the client back. Either step failing answers 500 with the
// completion still recorded once; bootstrap_verified is claimed only when the clear committed.
func TestCompleteMCPClientOAuth_BootstrapCompletionRecordedWhenALaterStepFails(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypeOauth} {
		for _, tc := range []struct {
			step    string
			outcome string
		}{
			{step: "clear", outcome: "credentials_updated"},
			{step: "read after clear", outcome: "bootstrap_verified"},
		} {
			t.Run(fmt.Sprintf("%s/%s fails", authType, tc.step), func(t *testing.T) {
				ctx := context.Background()
				h, _ := newVerificationHandler(t, newVerificationRuntime(t))
				require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
					ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
					AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
				}))
				require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
					ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: authType,
					OauthConfigID: schemas.Ptr("oauth-wiki"), PendingOAuthConfig: &schemas.OAuth2Config{}, ToolsToExecute: []string{"*"},
					PendingVerification: true, PerUserDiscovery: schemas.Ptr(false),
				}, nil))
				require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
					ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
				}))
				readsFail := &atomic.Bool{}
				if tc.step == "clear" {
					h.store.ConfigStore = recordFailingStore{h.store.ConfigStore}
				} else {
					failReadsWhile(t, h.store.ConfigStore.DB(), readsFail)
					h.store.ConfigStore = reloadFailingRecordStore{ConfigStore: h.store.ConfigStore, readsFail: readsFail}
				}

				var req fasthttp.Request
				req.Header.SetMethod(fasthttp.MethodPost)
				rctx := initCtx(&req)
				rctx.SetUserValue("id", "oauth-wiki")
				h.completeMCPClientOAuth(rctx)
				readsFail.Store(false)

				require.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), string(rctx.Response.Body()))
				if tc.step == "clear" {
					assert.Contains(t, string(rctx.Response.Body()), "clearing the pending bootstrap config failed")
				} else {
					assert.Contains(t, string(rctx.Response.Body()), "failed to reload in-memory state")
				}
				change := requireSingleAuditChange(t, rctx, "mcp_client.oauth_completed")
				var after map[string]any
				require.NoError(t, json.Unmarshal(change.After, &after))
				assert.Equal(t, tc.outcome, after["outcome"], string(change.After))
			})
		}
	}
}

// runtimeUpdateFailingManager loads every row the handler wrote, then reports the runtime as
// refusing it, as a runtime whose connect fails does, and sets failed once it has.
type runtimeUpdateFailingManager struct {
	*verificationRecorder
	failed *atomic.Bool
}

// ReloadMCPClient loads the row through the recorder, then reports the runtime as refusing it.
func (m runtimeUpdateFailingManager) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := m.verificationRecorder.ReloadMCPClient(ctx, id, opts...); err != nil {
		return err
	}
	m.failed.Store(true)
	return lib.NotApplied(livestore.KindMCPClient, id, errors.New("runtime refused the update"))
}

// ReloadMCPClientCredentials loads the row through the recorder, then reports the runtime as
// refusing it.
func (m runtimeUpdateFailingManager) ReloadMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := m.verificationRecorder.ReloadMCPClientCredentials(ctx, id, opts...); err != nil {
		return err
	}
	m.failed.Store(true)
	return lib.NotApplied(livestore.KindMCPClient, id, errors.New("runtime refused the update"))
}

// writesAfterRefusalStore is the real store counting the MCP client row writes made once the
// runtime refused one.
type writesAfterRefusalStore struct {
	configstore.ConfigStore
	failed *atomic.Bool
	writes *atomic.Int32
}

// UpdateMCPClientConfig counts the write once the runtime refused one, then writes the row.
func (s writesAfterRefusalStore) UpdateMCPClientConfig(ctx context.Context, id string, client *configtables.TableMCPClient) error {
	if s.failed.Load() {
		s.writes.Add(1)
	}
	return s.ConfigStore.UpdateMCPClientConfig(ctx, id, client)
}

// DeleteMCPClientConfig counts the delete once the runtime refused one, then deletes the row.
func (s writesAfterRefusalStore) DeleteMCPClientConfig(ctx context.Context, id string, tx ...*gorm.DB) error {
	if s.failed.Load() {
		s.writes.Add(1)
	}
	return s.ConfigStore.DeleteMCPClientConfig(ctx, id, tx...)
}

// TestCompleteMCPClientOAuth_RuntimeRefusalKeepsTheSavedBootstrap: when the runtime refuses a
// bootstrapped client once its row is saved, nothing is written back: the row stays saved, the
// bootstrap record is cleared and the completion is recorded as bootstrap_verified, and the answer
// is the saved-but-not-applied 500.
func TestCompleteMCPClientOAuth_RuntimeRefusalKeepsTheSavedBootstrap(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypeOauth} {
		t.Run(string(authType), func(t *testing.T) {
			ctx := context.Background()
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, &configtables.TableOauthConfig{
				ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
				AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
			}))
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
				ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: authType,
				OauthConfigID: schemas.Ptr("oauth-wiki"), PendingOAuthConfig: &schemas.OAuth2Config{}, ToolsToExecute: []string{"*"},
				PendingVerification: true, PerUserDiscovery: schemas.Ptr(false),
			}, nil))
			require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
				ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
			}))
			require.NoError(t, recorder.ReloadMCPClient(ctx, "client-wiki"))
			failed, writes := &atomic.Bool{}, &atomic.Int32{}
			h.manager = withEvictions(runtimeUpdateFailingManager{verificationRecorder: recorder, failed: failed}, &evictionLog{})
			h.store.ConfigStore = writesAfterRefusalStore{ConfigStore: h.store.ConfigStore, failed: failed, writes: writes}

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			rctx := initCtx(&req)
			rctx.SetUserValue("id", "oauth-wiki")
			h.completeMCPClientOAuth(rctx)

			body := string(rctx.Response.Body())
			require.True(t, failed.Load(), "fixture check: the runtime refused the client: %s", body)
			require.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), body)
			assert.Contains(t, body, `"code":"`+SavedNotAppliedCode+`"`)
			assert.Zero(t, writes.Load(), "nothing is written back once the runtime refused the client")
			row, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
			require.NoError(t, err)
			assert.False(t, row.AwaitsAdminVerification(), "the bootstrap record is cleared")
			change := requireSingleAuditChange(t, rctx, "mcp_client.oauth_completed")
			var after map[string]any
			require.NoError(t, json.Unmarshal(change.After, &after))
			assert.Equal(t, "bootstrap_verified", after["outcome"], string(change.After))
		})
	}
}

// runtimeNotLoadedManager applies every runtime update of an MCP client, but reports the saved row
// as not loaded into memory.
type runtimeNotLoadedManager struct {
	*verificationRecorder
}

// ReloadMCPClient reports the saved row as not loaded.
func (m runtimeNotLoadedManager) ReloadMCPClient(context.Context, string, ...livestore.RefreshOption) error {
	return savedNotLoadedError()
}

// ReloadMCPClientCredentials reports the saved row as not loaded.
func (m runtimeNotLoadedManager) ReloadMCPClientCredentials(context.Context, string, ...livestore.RefreshOption) error {
	return savedNotLoadedError()
}

// TestCompleteMCPClientOAuth_SavedButNotLoadedStillSettlesTheSignIn checks that an OAuth completion
// whose client row is saved but not loaded into memory still runs the writes that settle the
// sign-in: a client bootstrapped from config.json has its pending verification record cleared, a
// per-user OAuth client with per_user_discovery on has the admin's sign-in deleted, a per-user OAuth
// update with shared discovery stores everything verification found and hands it to the runtime,
// and a shared OAuth update drops the pending client entry it came from. It then answers the
// saved-but-not-loaded 500 with the completion recorded once.
func TestCompleteMCPClientOAuth_SavedButNotLoadedStillSettlesTheSignIn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authType  schemas.MCPAuthType
		bootstrap bool // the client row waits for its admin step; otherwise a pending entry updates it
		reauth    bool // no pending entry either: a signed-in shared client completes a reauthorize
		perUser   bool
		outcome   string
	}{
		{name: "per-user OAuth bootstrap", authType: schemas.MCPAuthTypePerUserOauth, bootstrap: true, perUser: true, outcome: "bootstrap_verified"},
		{name: "shared OAuth bootstrap", authType: schemas.MCPAuthTypeOauth, bootstrap: true, outcome: "bootstrap_verified"},
		{name: "per-user OAuth update with shared discovery", authType: schemas.MCPAuthTypePerUserOauth, outcome: "credentials_updated"},
		{name: "shared OAuth update", authType: schemas.MCPAuthTypeOauth, outcome: "credentials_updated"},
		{name: "shared OAuth reauthorize", authType: schemas.MCPAuthTypeOauth, reauth: true, outcome: "reauthorized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h, recorder := newVerificationHandler(t, newVerificationRuntime(t))
			oauthRow := &configtables.TableOauthConfig{
				ID: "oauth-wiki", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
				AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
			}
			require.NoError(t, h.store.ConfigStore.CreateOauthConfig(ctx, oauthRow))
			client := &schemas.MCPClientConfig{
				ID: "client-wiki", Name: "wiki", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: tc.authType,
				OauthConfigID: schemas.Ptr("oauth-wiki"), ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(tc.perUser),
			}
			if tc.bootstrap {
				client.PendingOAuthConfig, client.PendingVerification = &schemas.OAuth2Config{}, true
			}
			require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
			if !tc.bootstrap && !tc.reauth {
				require.NoError(t, h.oauthHandler.StorePendingMCPClient("oauth-wiki", *client))
			}
			require.NoError(t, h.store.ConfigStore.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
				ID: "token-admin", AuthMode: "shared", OauthConfigID: "oauth-wiki", Status: "active", AccessToken: "admin-token", TokenType: "Bearer",
			}))
			h.manager = withEvictions(runtimeNotLoadedManager{verificationRecorder: recorder}, &evictionLog{})

			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost)
			rctx := initCtx(&req)
			rctx.SetUserValue("id", "oauth-wiki")
			h.completeMCPClientOAuth(rctx)

			stored, err := h.store.ConfigStore.GetMCPClientByID(ctx, "client-wiki")
			require.NoError(t, err)
			assert.False(t, stored.PendingVerification, "the client is no longer pending its admin step")
			pending, err := h.oauthHandler.GetPendingMCPClient("oauth-wiki")
			require.NoError(t, err)
			assert.Nil(t, pending, "the pending client entry is dropped")
			if tc.perUser {
				staging, err := h.store.ConfigStore.GetSharedOauthTokenByConfigID(ctx, "oauth-wiki")
				require.NoError(t, err)
				assert.Nil(t, staging, "the admin's sign-in is deleted")
			}
			if tc.authType == schemas.MCPAuthTypePerUserOauth && !tc.perUser {
				assert.Contains(t, stored.DiscoveredTools, "wiki-search", "the tool list is stored")
				assert.Equal(t, "Search before you write.", stored.DiscoveredInstructions, "the rest of the discovery is stored")
				assert.Len(t, stored.DiscoveredPrompts, 1, "the prompts are stored")
				assert.Equal(t, []string{"client-wiki"}, recorder.toolsSet, "the runtime is handed the discovery")
			}
			assert.Equal(t, fasthttp.StatusInternalServerError, rctx.Response.StatusCode(), string(rctx.Response.Body()))
			assert.Contains(t, string(rctx.Response.Body()), "in database but failed to reload in-memory state")
			change := requireSingleAuditChange(t, rctx, "mcp_client.oauth_completed")
			var after map[string]any
			require.NoError(t, json.Unmarshal(change.After, &after))
			assert.Equal(t, tc.outcome, after["outcome"], string(change.After))
		})
	}
}

// storedMCPClient reads one MCP client's row and converts it with configstore.MCPClientConfigFromTable,
// as the handlers do.
func storedMCPClient(ctx context.Context, store configstore.ConfigStore, id string) (*schemas.MCPClientConfig, error) {
	row, err := store.GetMCPClientByID(ctx, id)
	if err != nil {
		return nil, err
	}
	config := configstore.MCPClientConfigFromTable(row)
	return &config, nil
}

// lastUserCredentialClient is a verified per_user_oauth client for the last_user_credential tests.
func lastUserCredentialClient(id, name string, flag schemas.MCPLastUserCredential) *schemas.MCPClientConfig {
	return &schemas.MCPClientConfig{
		ID: id, Name: name, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
		OauthConfigID: schemas.Ptr("oauth-" + name), ToolsToExecute: []string{"*"}, LastUserCredential: flag,
	}
}

// createLastUserCredentialClient stores client with the OAuth registration it names.
func createLastUserCredentialClient(t *testing.T, store configstore.ConfigStore, client *schemas.MCPClientConfig) {
	t.Helper()
	require.NoError(t, store.CreateOauthConfig(context.Background(), &configtables.TableOauthConfig{
		ID: *client.OauthConfigID, ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "http://127.0.0.1:1/token",
		AuthorizeURL: "https://idp.example/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
	}))
	require.NoError(t, store.CreateMCPClientConfig(context.Background(), client, nil))
}

// TestGetMCPClients_ACallersSignInStandsInForADeadAdminCredential: a
// per_user_oauth client whose admin credential is dead is listed needs_reauth,
// unless last_user_credential is on for it (its own setting, or the global one
// it inherits) and an active caller sign-in is recorded as its stand-in. The
// response then names that sign-in.
func TestGetMCPClients_ACallersSignInStandsInForADeadAdminCredential(t *testing.T) {
	ctx := context.Background()
	enabled, disabled, inherit := schemas.MCPLastUserCredentialEnabled, schemas.MCPLastUserCredentialDisabled, schemas.MCPLastUserCredentialInherit
	standIn := lastUserCredentialClient("client-standin", "standin", enabled)
	unrecorded := lastUserCredentialClient("client-unrecorded", "unrecorded", enabled)
	deadSignIn := lastUserCredentialClient("client-dead", "dead", enabled)
	off := lastUserCredentialClient("client-off", "off", disabled)
	inheriting := lastUserCredentialClient("client-inherit", "inherit", inherit)
	clients := []*schemas.MCPClientConfig{standIn, unrecorded, deadSignIn, off, inheriting}
	h, _ := newVerificationHandler(t, newVerificationRuntime(t, clients...))
	store := h.store.ConfigStore
	usedAt := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	for _, client := range clients {
		createLastUserCredentialClient(t, store, client)
		require.NoError(t, store.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
			ID: "admin-" + client.ID, AuthMode: "admin", MCPClientID: client.ID, OauthConfigID: *client.OauthConfigID,
			AccessToken: "dead", TokenType: "Bearer", Status: "needs_reauth",
		}))
		// Every client has a caller's sign-in; all but one are recorded as the stand-in.
		status := "active"
		if client == deadSignIn {
			status = "needs_reauth"
		}
		require.NoError(t, store.CreateOauthToken(ctx, &configtables.TableMCPOauthToken{
			ID: "vk-" + client.ID, AuthMode: "vk", VirtualKeyID: schemas.Ptr("vk-1"), MCPClientID: client.ID, OauthConfigID: *client.OauthConfigID,
			AccessToken: "caller", TokenType: "Bearer", Status: status,
		}))
		if client != unrecorded {
			require.NoError(t, store.SetOauthStandInToken(ctx, client.ID, "vk-"+client.ID, usedAt))
		}
	}

	list := func() map[string]MCPClientResponse {
		status, body := doMCPRequest(t, h.getMCPClients, fasthttp.MethodGet, "", "", false)
		require.Equal(t, fasthttp.StatusOK, status, body)
		var parsed struct {
			Clients []MCPClientResponse `json:"clients"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &parsed), body)
		listed := map[string]MCPClientResponse{}
		for _, client := range parsed.Clients {
			listed[client.Config.ID] = client
		}
		require.Len(t, listed, len(clients), body)
		return listed
	}

	libtest.SaveClientSettings(t, h.store, func(cc *configstore.ClientConfig) { cc.MCPLastUserCredential = false })
	listed := list()
	// The fixture has no upstream to check, so the runtime state passes through as it is.
	assert.NotEqual(t, schemas.MCPConnectionStateNeedsReauth, listed[standIn.ID].State, "a caller's sign-in stands in")
	inUse := listed[standIn.ID].LastUserCredentialInUse
	require.NotNil(t, inUse)
	assert.Equal(t, "vk", inUse.AuthMode)
	require.NotNil(t, inUse.VirtualKey)
	assert.Equal(t, "vk-1", inUse.VirtualKey.ID)
	assert.Equal(t, usedAt.Format(time.RFC3339), inUse.UsedAt)
	assert.NotNil(t, inUse.SignedInAt)
	assert.Equal(t, enabled, listed[standIn.ID].Config.LastUserCredential)
	for _, tc := range []struct {
		client *schemas.MCPClientConfig
		why    string
	}{
		{unrecorded, "a sign-in that was never used to refresh is not a stand-in"},
		{deadSignIn, "the recorded sign-in is no longer active"},
		{off, "the setting is disabled for the client"},
		{inheriting, "the client inherits a global setting that is off"},
	} {
		assert.Equal(t, schemas.MCPConnectionStateNeedsReauth, listed[tc.client.ID].State, tc.why)
		assert.Nil(t, listed[tc.client.ID].LastUserCredentialInUse, tc.why)
	}

	// The global setting turns it on for the client that inherits, and only for it.
	libtest.SaveClientSettings(t, h.store, func(cc *configstore.ClientConfig) { cc.MCPLastUserCredential = true })
	listed = list()
	assert.NotEqual(t, schemas.MCPConnectionStateNeedsReauth, listed[inheriting.ID].State)
	assert.NotNil(t, listed[inheriting.ID].LastUserCredentialInUse)
	assert.Equal(t, schemas.MCPConnectionStateNeedsReauth, listed[off.ID].State, "disabled overrides the global setting")
	assert.Nil(t, listed[off.ID].LastUserCredentialInUse)
}

// TestUpdateMCPClient_LastUserCredential: an update sets the override and
// clears it with "inherit", one that leaves it out keeps the stored value, an
// unknown value is refused, and so is enabling it off per_user_oauth.
func TestUpdateMCPClient_LastUserCredential(t *testing.T) {
	ctx := context.Background()
	oauthClient := lastUserCredentialClient("client-notes", "notes", schemas.MCPLastUserCredentialInherit)
	headersClient := headersNotesClient()
	headersClient.ID, headersClient.Name = "client-wiki", "wiki"
	h, _ := newVerificationHandler(t, newVerificationRuntime(t, oauthClient, headersClient))
	createLastUserCredentialClient(t, h.store.ConfigStore, oauthClient)
	require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(ctx, headersClient, nil))
	require.NoError(t, lib.RefreshLiveStore(ctx, h.store.LiveStore, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: oauthClient.ID}, {Kind: livestore.KindMCPClient, ID: headersClient.ID}}))
	stored := func(id string) schemas.MCPLastUserCredential {
		config, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
		require.NoError(t, err)
		return config.LastUserCredential
	}
	put := func(id, body string) (int, string) {
		return doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, body, id, false)
	}

	status, body := put(oauthClient.ID, `{"last_user_credential":"enabled"}`)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, schemas.MCPLastUserCredentialEnabled, stored(oauthClient.ID))

	status, body = put(oauthClient.ID, `{"description":"team notes"}`)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, schemas.MCPLastUserCredentialEnabled, stored(oauthClient.ID), "an update that leaves it out keeps it")

	status, body = put(oauthClient.ID, `{"last_user_credential":"disabled"}`)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, schemas.MCPLastUserCredentialDisabled, stored(oauthClient.ID))

	status, body = put(oauthClient.ID, `{"last_user_credential":"inherit"}`)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, schemas.MCPLastUserCredentialInherit, stored(oauthClient.ID), "inherit clears the override")

	status, body = put(oauthClient.ID, `{"last_user_credential":"on"}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, body)
	assert.Contains(t, body, "invalid last_user_credential")

	status, body = put(headersClient.ID, `{"last_user_credential":"enabled"}`)
	require.Equal(t, fasthttp.StatusBadRequest, status, body)
	assert.Contains(t, body, "last_user_credential can only be enabled for the per_user_oauth auth type")
	assert.Equal(t, schemas.MCPLastUserCredentialInherit, stored(headersClient.ID))

	status, body = put(headersClient.ID, `{"last_user_credential":"disabled"}`)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Equal(t, schemas.MCPLastUserCredentialDisabled, stored(headersClient.ID), "disabling it is accepted on any auth type")
}

// TestAddMCPClient_RefusesLastUserCredentialOffPerUserOAuth: create applies the same rule, before anything is dialed.
func TestAddMCPClient_RefusesLastUserCredentialOffPerUserOAuth(t *testing.T) {
	h, _ := newVerificationHandler(t, newVerificationRuntime(t))
	for _, authType := range []string{"headers", "oauth"} {
		status, body := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost,
			`{"name":"wiki","connection_type":"http","connection_string":"http://upstream.invalid/mcp","auth_type":"`+authType+`","tools_to_execute":["*"],"last_user_credential":"enabled"}`, "", false)
		require.Equal(t, fasthttp.StatusBadRequest, status, authType+": "+body)
		assert.Contains(t, body, "last_user_credential can only be enabled for the per_user_oauth auth type", authType)
	}
}
