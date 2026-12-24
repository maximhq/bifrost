package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The document's client_id equals its URL and redirect_uris holds the callback. With a hosted document
// configured, client_id is the hosted URL and the callback stays on Bifrost's own base.
func TestClientMetadataDocument(t *testing.T) {
	const hosted = "https://public.example.com/bifrost/client.json"
	cases := []struct {
		name         string
		externalURL  string
		hostedURL    string
		host         string
		proto        string
		wantBase     string
		wantClientID string
		wantAppType  string
		identity     oauth2.ClientIdentity // mcp_oauth_client_name, mcp_oauth_client_uri, mcp_oauth_logo_uri
	}{
		{"external URL configured", "https://bifrost.example.com", "", "10.0.0.5:8080", "", "https://bifrost.example.com", "", "web", oauth2.ClientIdentity{}},
		{"from the request behind a TLS proxy", "", "", "gateway.example.com", "https", "https://gateway.example.com", "", "web", oauth2.ClientIdentity{}},
		{"local deployment", "", "", "localhost:8080", "", "http://localhost:8080", "", "native", oauth2.ClientIdentity{}},
		{"hosted document", "https://bifrost.internal.example", hosted, "10.0.0.5:8080", "", "https://bifrost.internal.example", hosted, "web", oauth2.ClientIdentity{}},
		{"configured identity", "https://bifrost.example.com", "", "10.0.0.5:8080", "", "https://bifrost.example.com", "", "web", oauth2.ClientIdentity{Name: "Acme AI Gateway", URI: "https://acme.example.com", LogoURI: "https://acme.example.com/logo.png"}},
		{"configured name only", "https://bifrost.example.com", "", "10.0.0.5:8080", "", "https://bifrost.example.com", "", "web", oauth2.ClientIdentity{Name: "Acme AI Gateway"}},
		{"configured identity on a hosted document", "https://bifrost.internal.example", hosted, "10.0.0.5:8080", "", "https://bifrost.internal.example", hosted, "web", oauth2.ClientIdentity{Name: "Acme AI Gateway", LogoURI: "https://acme.example.com/logo.png"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientConfig := &configstore.ClientConfig{MCPOAuthClientName: tc.identity.Name, MCPOAuthClientURI: tc.identity.URI, MCPOAuthLogoURI: tc.identity.LogoURI}
			if tc.externalURL != "" {
				clientConfig.MCPExternalClientURL = schemas.NewSecretVar(tc.externalURL)
			}
			if tc.hostedURL != "" {
				clientConfig.MCPClientMetadataURL = schemas.NewSecretVar(tc.hostedURL)
			}
			if tc.wantClientID == "" {
				tc.wantClientID = tc.wantBase + oauthClientMetadataPath
			}
			h := NewOAuthHandler(oauth2.NewOAuth2Provider(nil, bifrost.NewDefaultLogger(schemas.LogLevelError)), nil, &lib.Config{ClientConfig: clientConfig}, nil)
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetHost(tc.host)
			if tc.proto != "" {
				ctx.Request.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			ctx.Request.SetRequestURI(oauthClientMetadataPath)

			h.handleClientMetadataDocument(ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			assert.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
			var doc map[string]any
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &doc))
			assert.Equal(t, tc.wantClientID, doc["client_id"], "client_id must equal the URL the document is fetched from")
			assert.Equal(t, []any{tc.wantBase + "/api/oauth/callback"}, doc["redirect_uris"])
			wantName, wantURI := "Bifrost MCP Gateway", tc.wantBase
			if tc.identity.Name != "" {
				wantName = tc.identity.Name
			}
			if tc.identity.URI != "" {
				wantURI = tc.identity.URI
			}
			assert.Equal(t, wantName, doc["client_name"])
			assert.Equal(t, wantURI, doc["client_uri"])
			if tc.identity.LogoURI == "" {
				assert.NotContains(t, doc, "logo_uri")
			} else {
				assert.Equal(t, tc.identity.LogoURI, doc["logo_uri"])
			}
			assert.Equal(t, "none", doc["token_endpoint_auth_method"])
			assert.Equal(t, []any{"authorization_code", "refresh_token"}, doc["grant_types"])
			assert.Equal(t, []any{"code"}, doc["response_types"])
			assert.Equal(t, tc.wantAppType, doc["application_type"])
		})
	}
}

// BenchmarkClientMetadataDocument measures serving Bifrost's Client ID Metadata Document, with a
// configured external URL and with the base derived from the request.
func BenchmarkClientMetadataDocument(b *testing.B) {
	for name, externalURL := range map[string]string{"external URL": "https://bifrost.example.com", "from request": "", "configured identity": "https://bifrost.example.com"} {
		b.Run(name, func(b *testing.B) {
			clientConfig := &configstore.ClientConfig{}
			if name == "configured identity" {
				clientConfig.MCPOAuthClientName, clientConfig.MCPOAuthClientURI, clientConfig.MCPOAuthLogoURI = "Acme AI Gateway", "https://acme.example.com", "https://acme.example.com/logo.png"
			}
			if externalURL != "" {
				clientConfig.MCPExternalClientURL = schemas.NewSecretVar(externalURL)
			}
			h := NewOAuthHandler(oauth2.NewOAuth2Provider(nil, bifrost.NewDefaultLogger(schemas.LogLevelError)), nil, &lib.Config{ClientConfig: clientConfig}, nil)
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetHost("gateway.example.com")
			ctx.Request.SetRequestURI(oauthClientMetadataPath)
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				h.handleClientMetadataDocument(ctx)
			}
		})
	}
}

// RFC 9207: the callback checks iss against the issuer the flow recorded before it acts on the
// code or on an error, and on a mismatch acts on neither.
func TestHandleOAuthCallback_ChecksIssuer(t *testing.T) {
	const issuer = "https://auth.example.com"
	const (
		refused  = "did not come from"
		denied   = "denied or failed"
		redeemed = "OAuth authentication failed." // the code reached the (unreachable) token endpoint
	)
	for _, tc := range []struct {
		name   string
		query  string
		wanted string
	}{
		{"matching iss", "code=c&iss=" + url.QueryEscape(issuer), redeemed},
		{"another issuer", "code=c&iss=" + url.QueryEscape("https://attacker.example"), refused},
		{"missing iss the server advertises", "code=c", refused},
		{"error from the expected issuer", "error=access_denied&iss=" + url.QueryEscape(issuer), denied},
		{"error from another issuer", "error=access_denied&iss=" + url.QueryEscape("https://attacker.example"), refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			provider := oauth2.NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			h := NewOAuthHandler(provider, nil, &lib.Config{ConfigStore: store, ClientConfig: &configstore.ClientConfig{}, OAuthProvider: provider}, nil)
			ctx := bgCtx()
			require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{
				ID: "cfg-1", ClientID: schemas.NewSecretVar("client"), AuthorizeURL: issuer + "/authorize", TokenURL: "http://127.0.0.1:1/token",
				RedirectURI: "http://localhost:8080/api/oauth/callback", Status: "pending", Issuer: issuer, IssParameterSupported: true,
			}))
			require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
				ID: "flow-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-1", CodeVerifier: "verifier",
				RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
				Issuer: issuer, IssParameterSupported: true,
			}))

			var req fasthttp.Request
			req.SetRequestURI("/api/oauth/callback?state=state-1&" + tc.query)
			callback := initCtx(&req)
			h.handleOAuthCallback(callback)

			require.Equal(t, fasthttp.StatusFound, callback.Response.StatusCode())
			location, err := url.QueryUnescape(string(callback.Response.Header.Peek("Location")))
			require.NoError(t, err)
			assert.Contains(t, location, "/workspace/mcp-registry/oauth-callback?status=failed")
			assert.Contains(t, location, tc.wanted)
		})
	}
}

// setFlowOrigin records origin as the dashboard page the flow under state started from.
func setFlowOrigin(t *testing.T, store configstore.ConfigStore, state, origin string) {
	t.Helper()
	flow, err := store.GetOauthUserSessionByState(context.Background(), state)
	require.NoError(t, err)
	require.NotNil(t, flow)
	flow.Origin = origin
	require.NoError(t, store.UpdateOauthUserSession(context.Background(), flow))
}

// signInDashboardSession stores a live dashboard session and returns its cookie value.
func signInDashboardSession(t *testing.T, store configstore.ConfigStore) string {
	t.Helper()
	const token = "dashboard-session"
	require.NoError(t, store.CreateSession(context.Background(), &tables.SessionsTable{Token: token, ExpiresAt: time.Now().Add(time.Hour)}))
	return token
}

// callOAuthCallbackAs runs the callback with query, sending cookie as the dashboard session
// when it is set, and returns the path and query the browser is redirected to.
func callOAuthCallbackAs(t *testing.T, h *OAuthHandler, query, cookie string) string {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodGet)
	req.SetRequestURI("/api/oauth/callback?" + query)
	if cookie != "" {
		req.Header.SetCookie("token", cookie)
	}
	// The callback comes back to the browser that started the flow, so it carries the
	// flow cookie that flow-start set there (see refuseCallbackFromAnotherBrowser).
	bindCallbackToStartingBrowser(t, h, &req)
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	h.handleOAuthCallback(&ctx)
	require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	location, err := url.Parse(string(ctx.Response.Header.Peek(fasthttp.HeaderLocation)))
	require.NoError(t, err)
	return location.RequestURI()
}

// A per-user sign-in started from the Home page sends the browser back to Home, naming the client
// and how sign-in went, whether or not the callback request carries a session cookie this handler
// recognizes: only connect records an origin, and connect needs a signed-in user.
func TestOAuthCallback_ReturnsToThePageTheSignInStartedFrom(t *testing.T) {
	const home = "/workspace/home?tab=access"
	const code = "state=state-1&code=code-1"

	t.Run("signed in", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code, signInDashboardSession(t, store))

		assert.Equal(t, home+"&sign_in=connected&mcp_client_id=client-notes", location)
	})

	t.Run("without a session cookie", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code, "")

		assert.Equal(t, home+"&sign_in=connected&mcp_client_id=client-notes", location)
	})

	t.Run("denied at the provider, without a session cookie", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&error=access_denied", "")

		assert.Equal(t, home+"&sign_in=failed&mcp_client_id=client-notes&error="+url.QueryEscape("Authentication was denied or failed. Please try again."), location)
	})

	t.Run("under a base path", func(t *testing.T) {
		lib.SetBasePath("/bifrost")
		t.Cleanup(func() { lib.SetBasePath("") })
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code, signInDashboardSession(t, store))

		assert.Equal(t, "/bifrost"+home+"&sign_in=connected&mcp_client_id=client-notes", location)
	})

	t.Run("tools could not be loaded", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, true)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)
		manager := &signInMCPManager{verifyErr: errors.New("upstream unavailable")}

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, manager), code, signInDashboardSession(t, store))

		assert.Equal(t, home+"&sign_in=connected&mcp_client_id=client-notes&tools=pending&client=notes", location)
	})

	t.Run("denied at the provider", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&error=access_denied", signInDashboardSession(t, store))

		assert.Equal(t, home+"&sign_in=failed&mcp_client_id=client-notes&error="+url.QueryEscape("Authentication was denied or failed. Please try again."), location)
	})

	t.Run("token exchange fails", func(t *testing.T) {
		// Completing a flow deletes its row when the exchange fails, so the page is read before.
		cfg, store := newSignInConfig(t)
		require.NoError(t, store.CreateOauthConfig(context.Background(), &tables.TableOauthConfig{
			ID: "oauth-notes", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "http://127.0.0.1:1/token",
			AuthorizeURL: "https://idp.example/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
		}))
		createSignInClient(t, store, &schemas.MCPClientConfig{
			ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserOauth,
			OauthConfigID: schemas.Ptr("oauth-notes"), ToolsToExecute: []string{"*"},
		}, false)
		createUserOAuthFlow(t, store, "client-notes", "alice", "state-1")
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)

		location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code, signInDashboardSession(t, store))

		assert.Equal(t, home+"&sign_in=failed&mcp_client_id=client-notes&error="+url.QueryEscape("OAuth authentication failed. Please try again."), location)
	})
}

// The callback keeps the default page for a flow with no origin, or whose origin names no page it
// knows: a visitor without a dashboard session lands on the public page, a signed-in one on the
// sessions list.
func TestOAuthCallback_KeepsTheDefaultPageForAnUnknownOrigin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		origin   string
		signedIn bool
		want     string
	}{
		{name: "not signed in, no origin", want: "/workspace/mcp-sessions/auth-success"},
		{name: "not signed in, unknown origin", origin: "settings", want: "/workspace/mcp-sessions/auth-success"},
		{name: "no origin", signedIn: true, want: "/workspace/mcp-sessions?completed=1"},
		{name: "unknown origin", origin: "settings", signedIn: true, want: "/workspace/mcp-sessions?completed=1"},
		{name: "a path, not an origin", origin: "/workspace/home", signedIn: true, want: "/workspace/mcp-sessions?completed=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, _ := newOAuthSignIn(t, false)
			setFlowOrigin(t, store, "state-1", tc.origin)
			cookie := ""
			if tc.signedIn {
				cookie = signInDashboardSession(t, store)
			}

			location := callOAuthCallbackAs(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&code=code-1", cookie)

			assert.Equal(t, tc.want, location)
		})
	}
}

// setFlowReturnURL records returnURL on the flow under state, as an initiation that carried it does.
func setFlowReturnURL(t *testing.T, store configstore.ConfigStore, state, returnURL string) {
	t.Helper()
	flow, err := store.GetOauthUserSessionByState(context.Background(), state)
	require.NoError(t, err)
	require.NotNil(t, flow)
	flow.ReturnURL = returnURL
	require.NoError(t, store.UpdateOauthUserSession(context.Background(), flow))
}

// callOAuthCallbackLocation runs the callback with query and returns the whole Location, and whether
// it was marked as leaving Bifrost, which keeps the base path off it.
func callOAuthCallbackLocation(t *testing.T, h *OAuthHandler, query string) (string, bool) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodGet)
	req.SetRequestURI("/api/oauth/callback?" + query)
	// The callback comes back to the browser that started the flow (see callOAuthCallbackAs).
	bindCallbackToStartingBrowser(t, h, &req)
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	h.handleOAuthCallback(&ctx)
	require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	external, _ := ctx.UserValue(locationExternalKey).(bool)
	return string(ctx.Response.Header.Peek(fasthttp.HeaderLocation)), external
}

// A flow whose caller named a return_url sends the browser there with the outcome appended, in
// place of the Bifrost page, for per-user and admin flows alike.
func TestOAuthCallback_RedirectsToTheFlowsReturnURL(t *testing.T) {
	const returnURL = "https://app.example.com/mcp/done?tenant=acme"
	const code = "state=state-1&code=code-1"
	allow := func(cfg *lib.Config) {
		cfg.ClientConfig.MCPOAuthReturnURLAllowlist = []string{"https://app.example.com"}
	}

	t.Run("per-user sign-in succeeds", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		allow(cfg)
		setFlowReturnURL(t, store, "state-1", returnURL)

		location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code)

		assert.Equal(t, "https://app.example.com/mcp/done?status=success&tenant=acme", location)
		assert.True(t, external, "the base path must not be added to the caller's own page")
	})

	t.Run("a dashboard path needs no allowlist entry and gets the base path", func(t *testing.T) {
		lib.SetBasePath("/bifrost")
		t.Cleanup(func() { lib.SetBasePath("") })
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowReturnURL(t, store, "state-1", "/workspace/home?tab=access&mcp_client_id=client-notes")

		location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code)

		assert.Equal(t, "http:///bifrost/workspace/home?mcp_client_id=client-notes&status=success&tab=access", location)
		assert.False(t, external, "a dashboard page is not a third party")
	})

	t.Run("a dashboard path carries a failure", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowReturnURL(t, store, "state-1", "/workspace/home?tab=access")

		location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&error=access_denied")

		assert.Equal(t, "http:///workspace/home?error="+url.QueryEscape("Authentication was denied or failed. Please try again.")+"&status=failed&tab=access", location)
		assert.False(t, external)
	})

	t.Run("a stored path that is no dashboard page keeps the Bifrost page", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		setFlowReturnURL(t, store, "state-1", "/api/session/logout")

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code)

		assert.Equal(t, "http:///workspace/mcp-sessions/auth-success", location)
	})

	t.Run("return_url wins over a dashboard origin", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		allow(cfg)
		setFlowOrigin(t, store, "state-1", tables.MCPOauthFlowOriginHome)
		setFlowReturnURL(t, store, "state-1", returnURL)

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code)

		assert.Equal(t, "https://app.example.com/mcp/done?status=success&tenant=acme", location)
	})

	t.Run("tools could not be loaded", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, true)
		allow(cfg)
		setFlowReturnURL(t, store, "state-1", returnURL)
		manager := &signInMCPManager{verifyErr: errors.New("upstream unavailable")}

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, manager), code)

		assert.Equal(t, "https://app.example.com/mcp/done?client=notes&status=success&tenant=acme&tools=pending", location)
	})

	t.Run("denied at the provider", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		allow(cfg)
		setFlowReturnURL(t, store, "state-1", returnURL)

		location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&error=access_denied&error_description=secret-upstream-detail")

		assert.Equal(t, "https://app.example.com/mcp/done?error="+url.QueryEscape("Authentication was denied or failed. Please try again.")+"&status=failed&tenant=acme", location)
		assert.True(t, external)
	})

	t.Run("a status the caller put in return_url is replaced", func(t *testing.T) {
		cfg, store, _ := newOAuthSignIn(t, false)
		allow(cfg)
		setFlowReturnURL(t, store, "state-1", "https://app.example.com/done?status=success&error=x")

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&error=access_denied")

		assert.Equal(t, "https://app.example.com/done?error="+url.QueryEscape("Authentication was denied or failed. Please try again.")+"&status=failed", location)
	})

	t.Run("per-user token exchange fails", func(t *testing.T) {
		// Completing a flow deletes its row when the exchange fails, so the return URL is read before.
		cfg, store := newSignInConfig(t)
		allow(cfg)
		require.NoError(t, store.CreateOauthConfig(context.Background(), &tables.TableOauthConfig{
			ID: "oauth-notes", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "http://127.0.0.1:1/token",
			AuthorizeURL: "https://idp.example/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
		}))
		createUserOAuthFlow(t, store, "client-notes", "alice", "state-1")
		setFlowReturnURL(t, store, "state-1", returnURL)

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), code)

		assert.Equal(t, "https://app.example.com/mcp/done?error="+url.QueryEscape("OAuth authentication failed. Please try again.")+"&status=failed&tenant=acme", location)
	})

	// An admin flow is what client creation, initiate-verification, reauthorize and reregister start.
	adminFlow := func(t *testing.T, tokenURL string) (*lib.Config, configstore.ConfigStore) {
		cfg, store := newSignInConfig(t)
		allow(cfg)
		require.NoError(t, store.CreateOauthConfig(context.Background(), &tables.TableOauthConfig{
			ID: "cfg-admin", ClientID: schemas.NewSecretVar("bifrost"), TokenURL: tokenURL,
			AuthorizeURL: "https://idp.example/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "pending",
		}))
		require.NoError(t, store.CreateOauthUserSession(context.Background(), &tables.TableMCPOauthFlow{
			ID: "flow-admin", OauthConfigID: "cfg-admin", State: "state-1", CodeVerifier: "verifier",
			RedirectURI: "http://localhost/api/oauth/callback", FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
			ReturnURL: returnURL,
		}))
		return cfg, store
	}

	t.Run("admin sign-in succeeds", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"admin-token","token_type":"Bearer","expires_in":3600}`))
		}))
		t.Cleanup(upstream.Close)
		require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
		t.Cleanup(func() { require.NoError(t, lib.ApplyMCPOAuthPrivateAllowlist(nil)) })
		cfg, _ := adminFlow(t, upstream.URL+"/token")

		location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, nil), code)

		assert.Equal(t, "https://app.example.com/mcp/done?status=success&tenant=acme", location)
		assert.True(t, external)
	})

	t.Run("admin token exchange fails", func(t *testing.T) {
		cfg, _ := adminFlow(t, "http://127.0.0.1:1/token")

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, nil), code)

		assert.Equal(t, "https://app.example.com/mcp/done?error="+url.QueryEscape("OAuth authentication failed.")+"&status=failed&tenant=acme", location)
	})

	t.Run("admin sign-in denied at the provider", func(t *testing.T) {
		cfg, _ := adminFlow(t, "http://127.0.0.1:1/token")

		location, _ := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, nil), "state=state-1&error=access_denied")

		assert.Equal(t, "https://app.example.com/mcp/done?error="+url.QueryEscape("Authentication was denied or failed. Please try again.")+"&status=failed&tenant=acme", location)
	})
}

// A return_url whose origin is no longer on the allowlist when the callback arrives is not
// redirected to: the flow keeps its Bifrost page.
func TestOAuthCallback_IgnoresAReturnURLNoLongerAllowed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowlist []string
	}{
		{"allowlist emptied", nil},
		{"another origin listed", []string{"https://other.example.com"}},
		{"same host on another port", []string{"https://app.example.com:8443"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, _ := newOAuthSignIn(t, false)
			cfg.ClientConfig.MCPOAuthReturnURLAllowlist = tc.allowlist
			setFlowReturnURL(t, store, "state-1", "https://app.example.com/mcp/done")

			location, external := callOAuthCallbackLocation(t, NewOAuthHandler(cfg.OAuthProvider, nil, cfg, &signInMCPManager{}), "state=state-1&code=code-1")

			// The test request has no Host, so fasthttp resolves the path against an empty one.
			assert.Equal(t, "http:///workspace/mcp-sessions/auth-success", location)
			assert.False(t, external)
		})
	}
}

// newPerUserCallbackFixture stores an OAuth config and one pending flow of flowMode under state
// "state-1" whose token endpoint is unreachable, and returns a callback handler for them. A
// callback that redeems the code therefore ends with "OAuth authentication failed".
func newPerUserCallbackFixture(t *testing.T, store configstore.ConfigStore, flowMode string) *OAuthHandler {
	t.Helper()
	SetLogger(&mockLogger{})
	if store == nil {
		store = newRealOAuth2Store(t)
	}
	provider := oauth2.NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	h := NewOAuthHandler(provider, nil, &lib.Config{ConfigStore: store, OAuthProvider: provider, ClientConfig: &configstore.ClientConfig{}}, nil)
	ctx := bgCtx()
	require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{
		ID: "cfg-1", ClientID: schemas.NewSecretVar("client"), AuthorizeURL: "https://auth.example.com/authorize", TokenURL: "http://127.0.0.1:1/token",
		RedirectURI: "http://localhost:8080/api/oauth/callback", Status: "pending",
	}))
	require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "flow-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-1", CodeVerifier: "verifier",
		RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: flowMode, Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
	}))
	return h
}

// runPerUserCallback sends the callback for state-1 with no flow cookie and returns the unescaped
// Location the browser is sent to.
func runPerUserCallback(t *testing.T, h *OAuthHandler) string {
	t.Helper()
	var req fasthttp.Request
	req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
	ctx := initCtx(&req)
	h.handleOAuthCallback(ctx)
	require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
	location, err := url.QueryUnescape(string(ctx.Response.Header.Peek("Location")))
	require.NoError(t, err)
	return location
}

// A per-user sign-in is finished in the browser that started it. A callback that arrives
// without the flow's cookie, as it does in any other browser, leaves the flow pending, does not
// send the code to the token endpoint, and tells the user the sign-in was started in a different
// browser. An admin flow is driven through the API as well as the dashboard, so
// it is not tied to a browser.
func TestHandleOAuthCallback_PerUserFlowNeedsTheStartingBrowser(t *testing.T) {
	const (
		otherBrowser = "different browser"
		redeemed     = "OAuth authentication failed" // the code reached the (unreachable) token endpoint
	)
	for _, mode := range []string{"vk", "user", "session"} {
		t.Run(mode+" flow from another browser stays pending", func(t *testing.T) {
			store := newRealOAuth2Store(t)
			h := newPerUserCallbackFixture(t, store, mode)
			location := runPerUserCallback(t, h)
			assert.Contains(t, location, otherBrowser)
			assert.NotContains(t, location, redeemed, "the code must not reach the token endpoint")
			flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
			require.NoError(t, err)
			require.NotNil(t, flow)
			assert.Equal(t, "pending", flow.Status)
		})
	}
	t.Run("an admin flow is not tied to a browser", func(t *testing.T) {
		h := newPerUserCallbackFixture(t, nil, "admin")
		location := runPerUserCallback(t, h)
		assert.NotContains(t, location, otherBrowser)
		assert.Contains(t, location, redeemed)
	})
}

// failingFlowLookupStore fails the lookup the browser check makes, as a database fault would.
type failingFlowLookupStore struct {
	configstore.ConfigStore
}

// GetOauthUserSessionByState always fails, standing in for a database that cannot be read.
func (s failingFlowLookupStore) GetOauthUserSessionByState(context.Context, string) (*tables.TableMCPOauthFlow, error) {
	return nil, errors.New("database unavailable")
}

// When the browser check cannot read the flow it cannot tell whose browser this is, so the
// callback stops there. The code is not redeemed and the flow stays pending for a retry.
func TestHandleOAuthCallback_BrowserBindingLookupErrorDoesNotRedeem(t *testing.T) {
	store := newRealOAuth2Store(t)
	h := newPerUserCallbackFixture(t, failingFlowLookupStore{store}, "vk")
	location := runPerUserCallback(t, h)
	assert.NotContains(t, location, "OAuth authentication failed", "the code was sent to the token endpoint")
	flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
	require.NoError(t, err)
	require.NotNil(t, flow)
	assert.Equal(t, "pending", flow.Status, "the flow was claimed although the browser was never checked")
}

// bindCallbackToStartingBrowser records a browser binding on the per-user flow named by req's
// state and sets the matching flow cookie on req. Admin flows and unknown states are left alone.
func bindCallbackToStartingBrowser(t *testing.T, h *OAuthHandler, req *fasthttp.Request) {
	t.Helper()
	state := string(req.URI().QueryArgs().Peek("state"))
	flow, err := h.store.ConfigStore.GetOauthUserSessionByState(context.Background(), state)
	require.NoError(t, err)
	if flow == nil || flow.FlowMode == string(schemas.MCPAuthModeAdmin) {
		return
	}
	const value = "the-browser-that-started-this-flow"
	_, recorded, err := h.store.ConfigStore.RecordOAuthFlowBrowserBinding(context.Background(), flow.ID, state, oauthFlowBindingHash([]byte(value)))
	require.NoError(t, err)
	require.True(t, recorded)
	req.Header.SetCookie(oauthFlowCookieName(state), value)
}

// A per-user sign-in is finished in the browser that started it. Starting a flow
// from the authentication page leaves a cookie tied to that flow, and the callback
// only redeems the code when the cookie comes back with it. A callback arriving in
// any other browser leaves the flow pending and tells the user to start again.
// Admin flows are driven through the API as well as the dashboard, so they are
// not tied to a browser.
func TestHandleOAuthCallback_PerUserFlowFinishesInTheBrowserThatStartedIt(t *testing.T) {
	const (
		otherBrowser = "different browser"
		redeemed     = "OAuth authentication failed" // the code reached the (unreachable) token endpoint
	)
	setup := func(t *testing.T, flowMode string) (*OAuthHandler, configstore.ConfigStore) {
		SetLogger(&mockLogger{})
		store := newRealOAuth2Store(t)
		provider := oauth2.NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		h := &OAuthHandler{store: &lib.Config{ConfigStore: store, OAuthProvider: provider, ClientConfig: &configstore.ClientConfig{}}, oauthProvider: provider}
		ctx := bgCtx()
		require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{
			ID: "cfg-1", ClientID: schemas.NewSecretVar("client"), AuthorizeURL: "https://auth.example.com/authorize", TokenURL: "http://127.0.0.1:1/token",
			RedirectURI: "http://localhost:8080/api/oauth/callback", Status: "pending",
		}))
		require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
			ID: "flow-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-1", CodeVerifier: "verifier",
			RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: flowMode, Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
		}))
		return h, store
	}
	callback := func(h *OAuthHandler, cookieFrom *fasthttp.RequestCtx) string {
		var req fasthttp.Request
		req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
		if cookieFrom != nil {
			cookieFrom.Response.Header.VisitAllCookie(func(key, value []byte) {
				var c fasthttp.Cookie
				require.NoError(t, c.ParseBytes(value))
				req.Header.SetCookieBytesKV(c.Key(), c.Value())
			})
		}
		ctx := initCtx(&req)
		h.handleOAuthCallback(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
		location, err := url.QueryUnescape(string(ctx.Response.Header.Peek("Location")))
		require.NoError(t, err)
		return location
	}
	started := func(t *testing.T, store configstore.ConfigStore, upstreamURL string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		ctx := initCtx(&req)
		require.NoError(t, bindOAuthFlowToBrowser(ctx, store, "flow-1", upstreamURL))
		return ctx
	}

	t.Run("a start from another browser after the cookie check leaves the flow pending", func(t *testing.T) {
		h, store := setup(t, "vk")
		const upstream = "https://auth.example.com/authorize?state=state-1"
		browserA := started(t, store, upstream)
		var req fasthttp.Request
		req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
		browserA.Response.Header.VisitAllCookie(func(key, value []byte) {
			var c fasthttp.Cookie
			require.NoError(t, c.ParseBytes(value))
			req.Header.SetCookieBytesKV(c.Key(), c.Value())
		})
		ctx := initCtx(&req)
		require.False(t, h.refuseCallbackFromAnotherBrowser(ctx, "state-1"), "browser A's cookie passes the check")

		started(t, store, upstream) // browser B
		_, err := h.oauthProvider.CompleteUserOAuthFlow(ctx, "state-1", "c")
		assert.ErrorIs(t, err, schemas.ErrOAuth2NotPerUserSession, "browser A no longer holds the binding")
		flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
		require.NoError(t, err)
		require.NotNil(t, flow)
		assert.Equal(t, "pending", flow.Status, "the flow stays pending for browser B")
	})
	t.Run("a cookie for another flow does not count", func(t *testing.T) {
		h, store := setup(t, "user")
		require.NoError(t, store.CreateOauthUserSession(bgCtx(), &tables.TableMCPOauthFlow{
			ID: "flow-2", MCPClientID: "mcp-2", OauthConfigID: "cfg-1", State: "some-other-state", CodeVerifier: "verifier",
			RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: "user", Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
		}))
		var req fasthttp.Request
		other := initCtx(&req)
		require.NoError(t, bindOAuthFlowToBrowser(other, store, "flow-2", "https://auth.example.com/authorize?state=some-other-state"))
		assert.Contains(t, callback(h, other), otherBrowser)
	})
	t.Run("a flow that is no longer pending is not bound", func(t *testing.T) {
		_, store := setup(t, "vk")
		var req fasthttp.Request
		ctx := initCtx(&req)
		err := bindOAuthFlowToBrowser(ctx, store, "flow-1", "https://auth.example.com/authorize?state=a-renewed-state")
		require.ErrorIs(t, err, schemas.ErrOAuth2FlowNotPending)
		assert.Empty(t, ctx.Response.Header.Peek("Set-Cookie"), "no cookie is set for a flow that was not bound")
	})
	// The state is in the authorize URL and in the callback URL, so anything worked out from it
	// is known to whoever holds either URL. Only the value the starting browser was given counts.
	t.Run("a cookie computed from the state does not count", func(t *testing.T) {
		h, store := setup(t, "vk")
		sum := sha256.Sum256([]byte("state-1"))
		digest := hex.EncodeToString(sum[:])
		var req fasthttp.Request
		req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
		req.Header.SetCookie(oauthFlowCookiePrefix+digest[:12], digest[12:])
		ctx := initCtx(&req)
		h.handleOAuthCallback(ctx)
		location, err := url.QueryUnescape(string(ctx.Response.Header.Peek("Location")))
		require.NoError(t, err)
		assert.Contains(t, location, otherBrowser)
		flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
		require.NoError(t, err)
		assert.Equal(t, "pending", flow.Status)
	})
	// The flow is bound, and the callback carries the flow's own cookie name with another value.
	// This is the comparison itself: the name alone opens nothing.
	t.Run("the flow's cookie with a wrong value does not count", func(t *testing.T) {
		h, store := setup(t, "vk")
		started(t, store, "https://auth.example.com/authorize?client_id=client&state=state-1")
		var req fasthttp.Request
		req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
		req.Header.SetCookie(oauthFlowCookieName("state-1"), "not-the-value-this-browser-was-given")
		ctx := initCtx(&req)
		h.handleOAuthCallback(ctx)
		location, err := url.QueryUnescape(string(ctx.Response.Header.Peek("Location")))
		require.NoError(t, err)
		assert.Contains(t, location, otherBrowser)
		flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
		require.NoError(t, err)
		require.NotNil(t, flow)
		assert.Equal(t, "pending", flow.Status)
	})
	t.Run("the browser that started the flow completes it", func(t *testing.T) {
		h, store := setup(t, "vk")
		location := callback(h, started(t, store, "https://auth.example.com/authorize?client_id=client&state=state-1"))
		assert.NotContains(t, location, otherBrowser)
		assert.Contains(t, location, redeemed)
	})
	t.Run("the cookie is HttpOnly and expires with the flow", func(t *testing.T) {
		_, store := setup(t, "vk")
		ctx := started(t, store, "https://auth.example.com/authorize?state=state-1")
		var seen int
		ctx.Response.Header.VisitAllCookie(func(_, value []byte) {
			var c fasthttp.Cookie
			require.NoError(t, c.ParseBytes(value))
			seen++
			assert.True(t, c.HTTPOnly())
			assert.Equal(t, fasthttp.CookieSameSiteLaxMode, c.SameSite())
			assert.NotContains(t, string(c.Key())+string(c.Value()), "state-1", "the state itself is not stored in the cookie")
			flow, err := store.GetOauthUserSessionByState(bgCtx(), "state-1")
			require.NoError(t, err)
			assert.Equal(t, oauthFlowBindingHash(c.Value()), flow.BrowserBindingHash, "the flow stores the hash of the value")
			assert.NotEqual(t, string(c.Value()), flow.BrowserBindingHash, "the value itself is not stored")
		})
		assert.Equal(t, 1, seen)
	})
}

// failingFlowClaimStore fails the claim that completing a flow makes, as a database fault would.
type failingFlowClaimStore struct {
	configstore.ConfigStore
}

// ClaimOauthUserSessionByState fails as a database fault would.
func (s failingFlowClaimStore) ClaimOauthUserSessionByState(context.Context, string) (*tables.TableMCPOauthFlow, error) {
	return nil, errors.New("database unavailable")
}

// When completing the flow fails before it is claimed, the flow stays pending, so the browser
// keeps its cookie: the same browser coming back is the one the retry must accept.
func TestHandleOAuthCallback_ClaimErrorKeepsTheBrowserCookie(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	claimFails := failingFlowClaimStore{store}
	provider := oauth2.NewOAuth2Provider(claimFails, bifrost.NewDefaultLogger(schemas.LogLevelError))
	h := &OAuthHandler{store: &lib.Config{ConfigStore: claimFails, OAuthProvider: provider, ClientConfig: &configstore.ClientConfig{}}, oauthProvider: provider}
	ctx := bgCtx()
	require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{
		ID: "cfg-1", ClientID: schemas.NewSecretVar("client"), AuthorizeURL: "https://auth.example.com/authorize", TokenURL: "http://127.0.0.1:1/token",
		RedirectURI: "http://localhost:8080/api/oauth/callback", Status: "pending",
	}))
	require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "flow-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-1", CodeVerifier: "verifier",
		RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: "vk", Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
	}))
	const browserValue = "starting-browser"
	_, recorded, err := store.RecordOAuthFlowBrowserBinding(ctx, "flow-1", "state-1", oauthFlowBindingHash([]byte(browserValue)))
	require.NoError(t, err)
	require.True(t, recorded)

	var req fasthttp.Request
	req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
	req.Header.SetCookie(oauthFlowCookieName("state-1"), browserValue)
	callback := initCtx(&req)
	h.handleOAuthCallback(callback)

	callback.Response.Header.VisitAllCookie(func(key, _ []byte) {
		if strings.HasPrefix(string(key), oauthFlowCookiePrefix) {
			t.Errorf("the flow cookie %s was changed although the flow is still pending", key)
		}
	})
	flow, err := store.GetOauthUserSessionByState(ctx, "state-1")
	require.NoError(t, err)
	require.NotNil(t, flow)
	assert.Equal(t, "pending", flow.Status)
}

// The browser check runs once per OAuth callback, which is one request per sign-in and not on
// the inference path. It adds one indexed read of the flow by its state, a SHA-256 of the cookie
// and a constant-time compare. Both outcomes are measured against a real SQLite config store.
func BenchmarkOAuthCallbackBrowserCheck(b *testing.B) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(b)
	provider := oauth2.NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	h := &OAuthHandler{store: &lib.Config{ConfigStore: store, OAuthProvider: provider, ClientConfig: &configstore.ClientConfig{}}, oauthProvider: provider}
	require.NoError(b, store.CreateOauthUserSession(bgCtx(), &tables.TableMCPOauthFlow{
		ID: "flow-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-1", CodeVerifier: "verifier",
		RedirectURI: "http://localhost:8080/api/oauth/callback", FlowMode: "vk", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}))
	const browserValue = "benchmark-browser-value"
	_, recorded, err := store.RecordOAuthFlowBrowserBinding(bgCtx(), "flow-1", "state-1", oauthFlowBindingHash([]byte(browserValue)))
	require.NoError(b, err)
	require.True(b, recorded)

	for name, cookie := range map[string]string{"the starting browser": browserValue, "another browser": ""} {
		b.Run(name, func(b *testing.B) {
			var req fasthttp.Request
			req.SetRequestURI("/api/oauth/callback?state=state-1&code=c")
			if cookie != "" {
				req.Header.SetCookie(oauthFlowCookieName("state-1"), cookie)
			}
			ctx := initCtx(&req)
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				if refused := h.refuseCallbackFromAnotherBrowser(ctx, "state-1"); refused != (cookie == "") {
					b.Fatalf("refused = %v", refused)
				}
			}
		})
	}
}
