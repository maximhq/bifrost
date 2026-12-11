package handlers

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// newRealOAuth2Store builds a real sqlite-backed ConfigStore (full migrations,
// including the OAuth2 issuance tables) so issuance handlers exercise the actual
// atomic store semantics rather than a hand-rolled mock.
func newRealOAuth2Store(t testing.TB) configstore.ConfigStore {
	t.Helper()
	cs, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "oauth2.db")},
	}, &mockLogger{})
	require.NoError(t, err)
	require.NotNil(t, cs)
	return cs
}

func newIssuanceHandler(t *testing.T) (*OAuth2IssuanceHandler, configstore.ConfigStore, *lib.Config) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false)
	h, err := NewOAuth2IssuanceHandler(cfg, nil, nil)
	require.NoError(t, err)
	return h, store, cfg
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// initCtx prepares a RequestCtx for handler use. Init sets a (fake) server so
// that, when the handler passes ctx to the store as a context.Context, the
// database/sql layer's ctx.Done() call does not panic on a bare RequestCtx.
func initCtx(req *fasthttp.Request) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(req, nil, nil)
	return ctx
}

// bgCtx returns an initialized, empty RequestCtx for store-backed calls made
// directly from a test (e.g. verifying a minted token against the live store).
func bgCtx() *fasthttp.RequestCtx {
	var req fasthttp.Request
	return initCtx(&req)
}

func formPostCtx(body string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString(body)
	return initCtx(&req)
}

func getCtx(uri string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("GET")
	req.SetRequestURI(uri)
	return initCtx(&req)
}

// seedClient registers a client directly via the store and returns its client_id.
func seedClient(t *testing.T, store configstore.ConfigStore, redirectURIs []string) string {
	t.Helper()
	client := &configtables.TableOAuth2Client{
		ID:           "client-row-1",
		ClientID:     "client-1",
		ClientName:   "Test Client",
		RedirectURIs: redirectURIs,
		GrantTypes:   []string{"authorization_code", "refresh_token"},
		Scope:        "mcp",
		CreatedAt:    time.Now(),
	}
	require.NoError(t, store.CreateOAuth2Client(context.Background(), client))
	return client.ClientID
}

// registerConfidential registers a confidential client through the DCR endpoint
// and returns its client_id and the secret it was issued.
func registerConfidential(t *testing.T, h *OAuth2IssuanceHandler, method string) (clientID, secret string) {
	t.Helper()
	ctx := formPostCtx("")
	ctx.Request.SetBodyString(fmt.Sprintf(`{"client_name":"Cli","redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":%q}`, method))
	ctx.Request.Header.SetContentType("application/json")

	h.handleRegister(ctx)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	clientID, _ = resp["client_id"].(string)
	secret, _ = resp["client_secret"].(string)
	require.NotEmpty(t, clientID)
	require.NotEmpty(t, secret)
	return clientID, secret
}

// basicAuthHeader builds the HTTP Basic Authorization header carrying the
// client credentials, form-encoded as RFC 6749 §2.3.1 requires.
func basicAuthHeader(clientID, secret string) string {
	creds := url.QueryEscape(clientID) + ":" + url.QueryEscape(secret)
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
}

// seedConsentedRequest stores a consented authorize request bound to the given
// identity, with a code hash and PKCE challenge, returning the plaintext code.
func seedConsentedRequest(t *testing.T, store configstore.ConfigStore, id, clientID, code, challenge, bfMode, bfSub string, expires time.Time) {
	t.Helper()
	seedConsentedRequestFor(t, store, testMCPResource, id, clientID, code, challenge, bfMode, bfSub, expires)
}

// seedConsentedRequestFor is seedConsentedRequest for a grant bound to resource.
func seedConsentedRequestFor(t *testing.T, store configstore.ConfigStore, resource, id, clientID, code, challenge, bfMode, bfSub string, expires time.Time) {
	t.Helper()
	h := hashSHA256Hex(code)
	req := &configtables.TableOAuth2AuthorizeRequest{
		ID:                  id,
		ClientID:            clientID,
		RedirectURI:         "http://127.0.0.1/cb",
		State:               "state",
		Scope:               "mcp",
		Resource:            resource,
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		Status:              configtables.OAuth2AuthorizeRequestStatusConsented,
		BfMode:              bfMode,
		BfSub:               bfSub,
		CodeHash:            &h,
		ExpiresAt:           expires,
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	require.NoError(t, store.CreateOAuth2AuthorizeRequest(context.Background(), req))
}

func TestHandleRegister_DCR(t *testing.T) {
	t.Run("valid registration returns 201 with defaults", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"client_name":"Cli","redirect_uris":["http://127.0.0.1:1234/cb"]}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode())

		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.NotEmpty(t, resp["client_id"])
		assert.Equal(t, "none", resp["token_endpoint_auth_method"])
		assert.Equal(t, "mcp", resp["scope"])
		assert.Equal(t, []any{"authorization_code"}, resp["grant_types"])
	})

	// RFC 7591 §2 puts no bound on client_name or scope; both were varchar(255),
	// which Postgres enforces, so a long value failed registration with an opaque
	// server_error. They must be stored and echoed verbatim.
	t.Run("long client_name and scope are accepted and stored verbatim", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		longName := strings.Repeat("n", 1024)
		longScope := longScopeValue()
		body, err := json.Marshal(map[string]any{
			"client_name":   longName,
			"redirect_uris": []string{"http://127.0.0.1:1234/cb"},
			"scope":         longScope,
		})
		require.NoError(t, err)
		ctx := formPostCtx("")
		ctx.Request.SetBody(body)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, longScope, resp["scope"])
		stored, err := store.GetOAuth2ClientByClientID(context.Background(), resp["client_id"].(string))
		require.NoError(t, err)
		assert.Equal(t, longName, stored.ClientName)
		assert.Equal(t, longScope, stored.Scope)
	})

	// Registration bodies real DCR clients send, as built by their source on 2026-11-03.
	for _, tc := range []struct{ name, body string }{
		// gemini-cli packages/core/src/mcp/oauth-provider.ts registerClient (scope is "" with no configured scopes)
		{"Gemini CLI", `{"client_name":"Gemini CLI MCP Client","redirect_uris":["http://localhost:7777/oauth/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none","scope":""}`},
		// zed crates/context_server/src/oauth.rs dcr_registration_body (scope omitted with no advertised scopes)
		{"Zed", `{"client_name":"Zed","redirect_uris":["http://127.0.0.1:12345/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`},
	} {
		t.Run("real client "+tc.name+" registers", func(t *testing.T) {
			h, _, _ := newIssuanceHandler(t)
			ctx := formPostCtx("")
			ctx.Request.SetBodyString(tc.body)
			ctx.Request.Header.SetContentType("application/json")

			h.handleRegister(ctx)
			require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var resp map[string]any
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			assert.Equal(t, []any{"authorization_code", "refresh_token"}, resp["grant_types"])
			assert.Equal(t, "mcp", resp["scope"])
		})
	}

	t.Run("missing redirect_uris is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"client_name":"Cli"}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_redirect_uri")
	})

	t.Run("unsupported auth method is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"private_key_jwt"}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client_metadata")
	})

	t.Run("malformed JSON is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{not json`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_request")
	})

	t.Run("unsupported grant_type is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"redirect_uris":["http://127.0.0.1/cb"],"grant_types":["client_credentials"]}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client_metadata")
	})

	t.Run("unsupported response_type is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"redirect_uris":["http://127.0.0.1/cb"],"response_types":["token"]}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client_metadata")
	})
}

// TestHandleRegister_ConfidentialClient pins that a confidential client is
// registered with the auth method it asked for and a secret handed out once,
// while a public registration stays secret-free.
func TestHandleRegister_ConfidentialClient(t *testing.T) {
	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			h, store, _ := newIssuanceHandler(t)
			ctx := formPostCtx("")
			ctx.Request.SetBodyString(fmt.Sprintf(`{"client_name":"Cli","redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":%q}`, method))
			ctx.Request.Header.SetContentType("application/json")

			h.handleRegister(ctx)
			require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			var resp map[string]any
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			assert.Equal(t, method, resp["token_endpoint_auth_method"])
			secret, _ := resp["client_secret"].(string)
			assert.NotEmpty(t, secret)
			assert.Equal(t, float64(0), resp["client_secret_expires_at"])
			// The response carries a secret, so it must not be stored.
			assert.Equal(t, "no-store", string(ctx.Response.Header.Peek("Cache-Control")))
			assert.Equal(t, "no-cache", string(ctx.Response.Header.Peek("Pragma")))

			// Only the hash of the secret is stored.
			stored, err := store.GetOAuth2ClientByClientID(context.Background(), resp["client_id"].(string))
			require.NoError(t, err)
			assert.Equal(t, method, stored.TokenEndpointAuthMethod)
			assert.True(t, stored.IsConfidential())
			assert.NotEqual(t, secret, stored.ClientSecretHash)
			assert.Equal(t, hashSHA256Hex(secret), stored.ClientSecretHash)
		})
	}

	t.Run("a public registration gets no secret", func(t *testing.T) {
		for _, body := range []string{
			`{"redirect_uris":["http://127.0.0.1/cb"]}`,
			`{"redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"none"}`,
		} {
			h, store, _ := newIssuanceHandler(t)
			ctx := formPostCtx("")
			ctx.Request.SetBodyString(body)
			ctx.Request.Header.SetContentType("application/json")

			h.handleRegister(ctx)
			require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			var resp map[string]any
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			assert.Equal(t, "none", resp["token_endpoint_auth_method"])
			assert.NotContains(t, resp, "client_secret")

			stored, err := store.GetOAuth2ClientByClientID(context.Background(), resp["client_id"].(string))
			require.NoError(t, err)
			assert.False(t, stored.IsConfidential())
			assert.Empty(t, stored.ClientSecretHash)
		}
	})

	t.Run("an unsupported auth method is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx("")
		ctx.Request.SetBodyString(`{"redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"private_key_jwt"}`)
		ctx.Request.Header.SetContentType("application/json")

		h.handleRegister(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client_metadata")
	})
}

func TestHandleAuthorize(t *testing.T) {
	base := func(clientID, redirect string) url.Values {
		v := url.Values{}
		v.Set("client_id", clientID)
		v.Set("redirect_uri", redirect)
		v.Set("response_type", "code")
		v.Set("code_challenge", "challenge")
		v.Set("code_challenge_method", "S256")
		v.Set("resource", testMCPResource)
		v.Set("state", "xyz")
		return v
	}

	t.Run("happy path redirects to the consent page", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1:1234/cb"})
		ctx := getCtx("/oauth2/authorize?" + base(cid, "http://127.0.0.1:1234/cb").Encode())

		h.handleAuthorize(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Header.Peek("Location")), "/oauth/consent?flow=")
	})

	t.Run("browser_base_url hosts the consent page", func(t *testing.T) {
		h, store, cfg := newIssuanceHandler(t)
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
			s.OAuth2ServerConfig.BrowserBaseURL = schemas.NewSecretVar(testBrowserBase)
		})
		cid := seedClient(t, store, []string{"http://127.0.0.1:1234/cb"})
		// The resource is still the issuer's /mcp, so the request is accepted.
		ctx := getCtx("/oauth2/authorize?" + base(cid, "http://127.0.0.1:1234/cb").Encode())

		h.handleAuthorize(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode(), string(ctx.Response.Header.Peek("Location")))
		assert.True(t, strings.HasPrefix(string(ctx.Response.Header.Peek("Location")), testBrowserBase+"/oauth/consent?flow="))
	})

	t.Run("an additional issuer's resource is accepted on another hostname", func(t *testing.T) {
		h, store, cfg := newIssuanceHandler(t)
		withTunnelIssuer(t, cfg)
		cid := seedClient(t, store, []string{"http://127.0.0.1:1234/cb"})
		for resource, stored := range map[string]string{testTunnelIssuer + "/mcp": testTunnelIssuer + "/mcp", "": testMCPResource} {
			v := base(cid, "http://127.0.0.1:1234/cb")
			v.Set("resource", resource)
			// No Host: the request arrives on the primary's (browser's) hostname.
			ctx := getCtx("/oauth2/authorize?" + v.Encode())
			h.handleAuthorize(ctx)
			require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
			loc, err := url.Parse(string(ctx.Response.Header.Peek("Location")))
			require.NoError(t, err)
			require.Contains(t, loc.Path, "/oauth/consent", loc.String())
			req, err := store.GetOAuth2AuthorizeRequestByID(context.Background(), loc.Query().Get("flow"))
			require.NoError(t, err)
			assert.Equal(t, stored, req.Resource, "resource %q", resource)
		}
	})

	t.Run("loopback redirect matches on any port", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1:1234/cb"})
		// Registered port 1234, request uses 55555 — must still match (RFC 8252).
		ctx := getCtx("/oauth2/authorize?" + base(cid, "http://127.0.0.1:55555/cb").Encode())

		h.handleAuthorize(ctx)
		assert.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
	})

	t.Run("unknown client_id is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := getCtx("/oauth2/authorize?" + base("nope", "http://127.0.0.1/cb").Encode())

		h.handleAuthorize(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
	})

	t.Run("unregistered redirect_uri is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		ctx := getCtx("/oauth2/authorize?" + base(cid, "https://evil.example/cb").Encode())

		h.handleAuthorize(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_redirect_uri")
	})

	// Once client + redirect validate, protocol errors redirect back to the client.
	redirectCases := []struct {
		name    string
		mutate  func(url.Values)
		errCode string
	}{
		{"non-code response_type", func(v url.Values) { v.Set("response_type", "token") }, "unsupported_response_type"},
		{"non-S256 challenge method", func(v url.Values) { v.Set("code_challenge_method", "plain") }, "invalid_request"},
		{"mismatched resource", func(v url.Values) { v.Set("resource", "https://evil.example/mcp") }, "invalid_target"},
		{"scope exceeds registered", func(v url.Values) { v.Set("scope", "mcp admin") }, "invalid_scope"},
	}
	for _, tc := range redirectCases {
		t.Run(tc.name+" redirects with error", func(t *testing.T) {
			h, store, _ := newIssuanceHandler(t)
			cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
			v := base(cid, "http://127.0.0.1/cb")
			tc.mutate(v)
			ctx := getCtx("/oauth2/authorize?" + v.Encode())

			h.handleAuthorize(ctx)
			require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
			assert.Contains(t, string(ctx.Response.Header.Peek("Location")), "error="+tc.errCode)
		})
	}

	// RFC 8707: this server exposes exactly one protected resource (/mcp), so a
	// client that omits resource defaults to the canonical one and proceeds.
	t.Run("omitted resource defaults to canonical and proceeds", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		v := base(cid, "http://127.0.0.1/cb")
		v.Del("resource")
		ctx := getCtx("/oauth2/authorize?" + v.Encode())

		h.handleAuthorize(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Header.Peek("Location")), "/oauth/consent?flow=")
	})

	// RFC 6749 §4.1.1 puts no bound on state, and platforms pack connector
	// context into it (620 chars in the reported case). The column used to be
	// varchar(512), which Postgres enforces, turning the request into an opaque
	// server_error. It must reach consent with the state stored verbatim.
	t.Run("state longer than 512 chars reaches consent and is stored verbatim", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		v := base(cid, "http://127.0.0.1/cb")
		longState := strings.Repeat("s", 620)
		v.Set("state", longState)
		ctx := getCtx("/oauth2/authorize?" + v.Encode())

		h.handleAuthorize(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
		loc, err := url.Parse(string(ctx.Response.Header.Peek("Location")))
		require.NoError(t, err)
		require.Contains(t, loc.Path, "/oauth/consent")
		flowID := loc.Query().Get("flow")
		require.NotEmpty(t, flowID)

		stored, err := store.GetOAuth2AuthorizeRequestByID(context.Background(), flowID)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, longState, stored.State)
	})

	// RFC 6749 §3.3 puts no bound on scope either. It is copied from the
	// registration into the request and later the tokens, so a long registered
	// scope must be requestable in full.
	t.Run("long scope within the registered scope reaches consent and is stored verbatim", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		longScope := longScopeValue()
		client := &configtables.TableOAuth2Client{
			ID:           "client-row-long",
			ClientID:     "client-long",
			ClientName:   "Long Scope Client",
			RedirectURIs: []string{"http://127.0.0.1/cb"},
			GrantTypes:   []string{"authorization_code"},
			Scope:        longScope,
			CreatedAt:    time.Now(),
		}
		require.NoError(t, store.CreateOAuth2Client(context.Background(), client))
		v := base(client.ClientID, "http://127.0.0.1/cb")
		v.Set("scope", longScope)
		ctx := getCtx("/oauth2/authorize?" + v.Encode())

		h.handleAuthorize(ctx)
		require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())
		loc, err := url.Parse(string(ctx.Response.Header.Peek("Location")))
		require.NoError(t, err)
		require.Contains(t, loc.Path, "/oauth/consent", loc.String())

		stored, err := store.GetOAuth2AuthorizeRequestByID(context.Background(), loc.Query().Get("flow"))
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, longScope, stored.Scope)
	})
}

// longScopeValue returns a well-formed space-separated scope far past the old
// varchar(255) bound, with unique tokens so the subset check sees no duplicates.
func longScopeValue() string {
	parts := []string{"mcp"}
	for i := 0; i < 200; i++ {
		parts = append(parts, fmt.Sprintf("read:%d", i))
	}
	return strings.Join(parts, " ")
}

func TestHandleToken_AuthorizationCode(t *testing.T) {
	const verifier = "test-verifier-string-of-sufficient-length-1234567890"
	challenge := pkceChallenge(verifier)

	t.Run("happy path issues a verifiable token pair", func(t *testing.T) {
		h, store, cfg := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		body := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {cid},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode()
		ctx := formPostCtx(body)
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, "Bearer", resp["token_type"])
		assert.NotEmpty(t, resp["refresh_token"])

		// The minted access token verifies under the same issuer/signing key.
		signingKey, keyErr := cfg.ConfigStore.GetOAuth2SigningKey(bgCtx())
		require.NoError(t, keyErr)
		claims, err := verifyMCPJWT(bgCtx(), resp["access_token"].(string), cfg, signingKey)
		require.NoError(t, err)
		assert.Equal(t, "session", claims.BfMode)
		assert.Equal(t, "sess-1", claims.Subject)
	})

	t.Run("PKCE mismatch is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := formPostCtx(url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {"wrong-verifier"},
			"client_id":     {cid},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_grant")
	})

	t.Run("code is single-use", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		body := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {cid},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode()
		first := formPostCtx(body)
		h.handleToken(first)
		require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode())

		second := formPostCtx(body)
		h.handleToken(second)
		assert.Equal(t, fasthttp.StatusBadRequest, second.Response.StatusCode())
		assert.Contains(t, string(second.Response.Body()), "invalid_grant")
	})

	t.Run("expired code is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(-time.Minute))

		ctx := formPostCtx(url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {cid},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_grant")
		assert.Contains(t, string(ctx.Response.Body()), "authorization code expired")
	})

	t.Run("parallel exchanges of one code issue one token pair", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		body := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {cid},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode()
		statuses := make([]int, 2)
		var wg sync.WaitGroup
		for i := range statuses {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := formPostCtx(body)
				h.handleToken(ctx)
				statuses[i] = ctx.Response.StatusCode()
			}()
		}
		wg.Wait()
		assert.ElementsMatch(t, []int{fasthttp.StatusOK, fasthttp.StatusBadRequest}, statuses)
	})

	t.Run("client_id mismatch is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := formPostCtx(url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {"other-client"},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_grant")
	})

	t.Run("missing redirect_uri is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedConsentedRequest(t, store, "req-1", cid, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := formPostCtx(url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {cid},
		}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_grant")
	})

	t.Run("missing required fields are rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx(url.Values{"grant_type": {"authorization_code"}}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_request")
	})

	t.Run("unsupported grant_type is rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx(url.Values{"grant_type": {"password"}}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "unsupported_grant_type")
	})
}

// TestHandleToken_ConfidentialClient pins that a confidential client proves its
// identity at the token endpoint — with the secret in the form or in an HTTP
// Basic header — and that a refused attempt leaves the grant untouched.
func TestHandleToken_ConfidentialClient(t *testing.T) {
	const verifier = "test-verifier-string-of-sufficient-length-1234567890"
	challenge := pkceChallenge(verifier)

	codeExchange := func(clientID, secret string) *fasthttp.RequestCtx {
		values := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"code-1"},
			"code_verifier": {verifier},
			"client_id":     {clientID},
			"redirect_uri":  {"http://127.0.0.1/cb"},
		}
		if secret != "" {
			values.Set("client_secret", secret)
		}
		return formPostCtx(values.Encode())
	}

	t.Run("the secret in the form exchanges the code", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_post")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange(clientID, secret)
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	})

	t.Run("the secret in a Basic header exchanges the code", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_basic")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange("", "")
		ctx.Request.Header.Set("Authorization", basicAuthHeader(clientID, secret))
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	})

	t.Run("a wrong secret is refused and leaves the code usable", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_post")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange(clientID, "wrong-secret")
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")

		// The code was not consumed: the right secret still works.
		retry := codeExchange(clientID, secret)
		h.handleToken(retry)
		require.Equal(t, fasthttp.StatusOK, retry.Response.StatusCode(), string(retry.Response.Body()))
	})

	t.Run("a missing secret is refused", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, _ := registerConfidential(t, h, "client_secret_post")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange(clientID, "")
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
	})

	t.Run("a wrong Basic secret is refused with a challenge", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, _ := registerConfidential(t, h, "client_secret_basic")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange("", "")
		ctx.Request.Header.Set("Authorization", basicAuthHeader(clientID, "wrong-secret"))
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
		assert.Equal(t, `Basic realm="oauth2"`, string(ctx.Response.Header.Peek("WWW-Authenticate")))
	})

	t.Run("a secret in the query string is not accepted", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_post")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange(clientID, "")
		ctx.Request.SetRequestURI("/oauth2/token?" + url.Values{"client_secret": {secret}}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
	})

	t.Run("a Basic username that differs from the form client_id is refused", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_post")
		seedConsentedRequest(t, store, "req-1", clientID, "code-1", challenge, "session", "sess-1", time.Now().Add(time.Minute))

		ctx := codeExchange(clientID, secret)
		ctx.Request.Header.Set("Authorization", basicAuthHeader("other-client", secret))
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_request")
	})
}

// TestHandleToken_RefreshConfidentialClient pins that a confidential client
// proves its identity when it refreshes a token.
func TestHandleToken_RefreshConfidentialClient(t *testing.T) {
	seedRefresh := func(t *testing.T, store configstore.ConfigStore, plain, clientID string) {
		t.Helper()
		seedConsentedRequest(t, store, "fam-1", clientID, "auth-code", pkceChallenge("v"), "session", "sess-1", time.Now().Add(time.Minute))
		rt := &configtables.TableOAuth2RefreshToken{
			ID: "rt-1", TokenHash: hashSHA256Hex(plain), FamilyID: "fam-1", ClientID: clientID,
			BfMode: "session", BfSub: "sess-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
		}
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-1", rt))
	}
	refresh := func(clientID, secret string) *fasthttp.RequestCtx {
		values := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {"refresh-plain-1"},
			"client_id":     {clientID},
		}
		if secret != "" {
			values.Set("client_secret", secret)
		}
		return formPostCtx(values.Encode())
	}

	t.Run("a wrong secret is refused", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, _ := registerConfidential(t, h, "client_secret_post")
		seedRefresh(t, store, "refresh-plain-1", clientID)

		ctx := refresh(clientID, "wrong-secret")
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
	})

	t.Run("a missing secret is refused", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, _ := registerConfidential(t, h, "client_secret_post")
		seedRefresh(t, store, "refresh-plain-1", clientID)

		ctx := refresh(clientID, "")
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_client")
	})

	t.Run("the right secret rotates the token", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		clientID, secret := registerConfidential(t, h, "client_secret_post")
		seedRefresh(t, store, "refresh-plain-1", clientID)

		ctx := refresh(clientID, secret)
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.NotEmpty(t, resp["refresh_token"])
	})
}

func TestHandleToken_RefreshRotationAndReplay(t *testing.T) {
	// Seed an initial active refresh token via the real consume path so the row
	// is created exactly as issuance would.
	seedRefresh := func(t *testing.T, store configstore.ConfigStore, plain string) {
		t.Helper()
		seedConsentedRequest(t, store, "fam-1", "client-1", "auth-code", pkceChallenge("v"), "session", "sess-1", time.Now().Add(time.Minute))
		rt := &configtables.TableOAuth2RefreshToken{
			ID: "rt-1", TokenHash: hashSHA256Hex(plain), FamilyID: "fam-1", ClientID: "client-1",
			BfMode: "session", BfSub: "sess-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
		}
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-1", rt))
	}

	t.Run("rotation issues a new pair and carries the family", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedRefresh(t, store, "refresh-plain-1")

		ctx := formPostCtx(url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {"refresh-plain-1"},
			"client_id":     {"client-1"},
		}.Encode())
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		newRefresh := resp["refresh_token"].(string)
		assert.NotEqual(t, "refresh-plain-1", newRefresh)

		// The new token is active under the same family.
		active, err := store.GetOAuth2RefreshTokenByHash(context.Background(), hashSHA256Hex(newRefresh))
		require.NoError(t, err)
		assert.Equal(t, "fam-1", active.FamilyID)
		// The old token is no longer active.
		_, err = store.GetOAuth2RefreshTokenByHash(context.Background(), hashSHA256Hex("refresh-plain-1"))
		assert.ErrorIs(t, err, configstore.ErrNotFound)
	})

	t.Run("replaying a rotated token revokes the whole family", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedRefresh(t, store, "refresh-plain-1")

		rotate := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-plain-1"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(rotate)
		require.Equal(t, fasthttp.StatusOK, rotate.Response.StatusCode())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rotate.Response.Body(), &resp))
		newRefresh := resp["refresh_token"].(string)

		// Replay the now-revoked original.
		replay := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-plain-1"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(replay)
		assert.Equal(t, fasthttp.StatusBadRequest, replay.Response.StatusCode())
		assert.Contains(t, string(replay.Response.Body()), "invalid_grant")

		// The family is now fully revoked: the freshly issued token no longer works.
		after := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {newRefresh}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(after)
		assert.Equal(t, fasthttp.StatusBadRequest, after.Response.StatusCode())
		assert.Contains(t, string(after.Response.Body()), "invalid_grant")
	})

	t.Run("debug lines trace a replay and never carry a token", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		capLogger := &captureLogger{}
		SetLogger(capLogger)
		defer SetLogger(&mockLogger{})
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedRefresh(t, store, "refresh-plain-1")

		rotate := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-plain-1"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(rotate)
		require.Equal(t, fasthttp.StatusOK, rotate.Response.StatusCode())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rotate.Response.Body(), &resp))

		replay := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-plain-1"}, "client_id": {"client-1"},
		}.Encode())
		replay.Request.Header.Set("x-request-id", "req-replay")
		h.handleToken(replay)
		require.Equal(t, fasthttp.StatusBadRequest, replay.Response.StatusCode())

		logs := strings.Join(capLogger.debugs, "\n")
		assert.Contains(t, logs, "[oauth2-token] event=refresh.rotated")
		assert.Contains(t, logs, "event=refresh.lookup")
		assert.Contains(t, logs, "outcome=previously_revoked refresh_token_id=rt-1 family_id=fam-1")
		assert.Contains(t, logs, "event=family.revoked")
		assert.Contains(t, logs, "reason=refresh_replay family_id=fam-1 refresh_token_id=rt-1 revoked_rows=1")
		assert.NotEmpty(t, rotate.Request.Header.Peek("x-request-id"), "an untraced token request gets a request ID")
		assert.Contains(t, logs, `request_id="`+string(rotate.Request.Header.Peek("x-request-id"))+`"`)
		assert.Contains(t, logs, `request_id="req-replay"`)
		assert.Contains(t, logs, `grant_type="refresh_token"`)
		assert.Contains(t, logs, `status=400 error=invalid_grant error_description="refresh token not found or revoked"`)
		for _, secret := range []string{"refresh-plain-1", resp["refresh_token"].(string), resp["access_token"].(string)} {
			assert.NotContains(t, logs, secret)
		}
	})

	t.Run("client_id mismatch is rejected", func(t *testing.T) {
		h, store, _ := newIssuanceHandler(t)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedRefresh(t, store, "refresh-plain-1")

		ctx := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-plain-1"}, "client_id": {"other"},
		}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_grant")
	})

	t.Run("missing fields are rejected", func(t *testing.T) {
		h, _, _ := newIssuanceHandler(t)
		ctx := formPostCtx(url.Values{"grant_type": {"refresh_token"}}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "invalid_request")
	})
}

func TestHandleToken_RefreshVKIdentityDisabled(t *testing.T) {
	seedVKRefresh := func(t *testing.T, store configstore.ConfigStore, plain string) {
		t.Helper()
		seedConsentedRequest(t, store, "fam-vk", "client-1", "auth-code-vk", pkceChallenge("v"), "vk", "vk-1", time.Now().Add(time.Minute))
		rt := &configtables.TableOAuth2RefreshToken{
			ID: "rt-vk", TokenHash: hashSHA256Hex(plain), FamilyID: "fam-vk", ClientID: "client-1",
			BfMode: "vk", BfSub: "vk-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
		}
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-vk", rt))
	}

	refreshReq := func() *fasthttp.RequestCtx {
		return formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-vk-1"}, "client_id": {"client-1"},
		}.Encode())
	}

	t.Run("vk refresh rejected when disabled and user mode available", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false)
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.DisableVKIdentity = true })
		h, err := NewOAuth2IssuanceHandler(cfg, nil, &fakeResolver{userModeAvailable: true})
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedVKRefresh(t, store, "refresh-vk-1")

		ctx := refreshReq()
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		body := string(ctx.Response.Body())
		assert.Contains(t, body, "invalid_grant")
		assert.Contains(t, body, "no longer accepted")
	})

	t.Run("vk refresh not blocked by flag when user mode unavailable", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false)
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.DisableVKIdentity = true })
		// nil resolver → user mode unavailable → the flag is ignored and the flow
		// falls through to the VK liveness check, which rejects the (unseeded) VK
		// with a different message. That proves the cutoff did not fire.
		h, err := NewOAuth2IssuanceHandler(cfg, nil, nil)
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedVKRefresh(t, store, "refresh-vk-1")

		ctx := refreshReq()
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		body := string(ctx.Response.Body())
		assert.NotContains(t, body, "no longer accepted")
		assert.Contains(t, body, "no longer active")
	})
}

// TestHandleToken_RefreshVKLiveness pins that a VK-mode refresh is refused once its key has expired,
// though the key is still active. Only the active flag was checked, so an expired key's grant kept
// refreshing access tokens after every other request with that key was refused.
func TestHandleToken_RefreshVKLiveness(t *testing.T) {
	seed := func(t *testing.T, store configstore.ConfigStore, expiresAt *time.Time) {
		t.Helper()
		require.NoError(t, store.CreateVirtualKey(context.Background(), &configtables.TableVirtualKey{
			ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: new(true), ExpiresAt: expiresAt,
		}))
		seedConsentedRequest(t, store, "fam-vk", "client-1", "auth-code-vk", pkceChallenge("v"), "vk", "vk-1", time.Now().Add(time.Minute))
		rt := &configtables.TableOAuth2RefreshToken{
			ID: "rt-vk", TokenHash: hashSHA256Hex("refresh-vk-1"), FamilyID: "fam-vk", ClientID: "client-1",
			BfMode: "vk", BfSub: "vk-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
		}
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-vk", rt))
	}
	refresh := func(h *OAuth2IssuanceHandler) *fasthttp.RequestCtx {
		ctx := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-vk-1"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(ctx)
		return ctx
	}

	t.Run("an expired, active key is refused", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false), nil, nil)
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		past := time.Now().UTC().Add(-time.Second)
		seed(t, store, &past)

		ctx := refresh(h)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		body := string(ctx.Response.Body())
		assert.Contains(t, body, "invalid_grant")
		assert.Contains(t, body, "virtual key has expired")
	})

	t.Run("control: a key that has not expired passes the check", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false), nil, nil)
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		future := time.Now().UTC().Add(time.Hour)
		seed(t, store, &future)

		ctx := refresh(h)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &tokens))
		assert.NotEmpty(t, tokens.AccessToken)
		assert.NotEmpty(t, tokens.RefreshToken)
	})
}

// TestHandleToken_RefreshAfterIssuerChange pins that a grant bound to a resource this server no longer
// serves cannot refresh. Changing issuer_url moves the /mcp resource, and the refresh carried the old one
// forward, minting access tokens that /mcp then rejected for their audience.
// TestHandleToken_AdditionalIssuer pins that a grant bound to an additional
// issuer's /mcp gets tokens naming that issuer whichever hostname the token
// request arrives on, that they refresh on any hostname, and that removing the
// issuer ends the grant.
func TestHandleToken_AdditionalIssuer(t *testing.T) {
	const verifier = "test-verifier-string-of-sufficient-length-1234567890"
	h, store, cfg := newIssuanceHandler(t)
	withTunnelIssuer(t, cfg)
	cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
	seedConsentedRequestFor(t, store, testTunnelIssuer+"/mcp", "req-tunnel", cid, "code-tunnel", pkceChallenge(verifier), "session", "sess-1", time.Now().Add(time.Minute))
	seedConsentedRequestFor(t, store, testTunnelIssuer+"/mcp", "req-removed", cid, "code-removed", pkceChallenge(verifier), "session", "sess-1", time.Now().Add(time.Minute))
	signingKey, err := cfg.ConfigStore.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)

	tokens := func(ctx *fasthttp.RequestCtx) (access, refresh string) {
		t.Helper()
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var resp map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		access, _ = resp["access_token"].(string)
		refresh, _ = resp["refresh_token"].(string)
		claims := jwt.MapClaims{}
		_, _, err := jwt.NewParser().ParseUnverified(access, claims)
		require.NoError(t, err)
		assert.Equal(t, testTunnelIssuer, claims["iss"])
		assert.Equal(t, []any{testTunnelIssuer + "/mcp"}, claims["aud"])
		for _, host := range []string{"bifrost-tunnel.test", "bifrost.test"} {
			_, err := verifyMCPJWT(hostCtx(host), access, cfg, signingKey)
			assert.NoError(t, err, "accepted on %s", host)
		}
		return access, refresh
	}

	// The exchange arrives on the primary's hostname, not the tunnel's.
	exchange := formPostCtx(url.Values{
		"grant_type": {"authorization_code"}, "code": {"code-tunnel"}, "code_verifier": {verifier},
		"client_id": {cid}, "redirect_uri": {"http://127.0.0.1/cb"},
	}.Encode())
	h.handleToken(exchange)
	_, refresh := tokens(exchange)

	renewed := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {cid}}.Encode())
	h.handleToken(renewed)
	_, refresh = tokens(renewed)

	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AdditionalIssuerURLs = nil })
	ended := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {cid}}.Encode())
	h.handleToken(ended)
	assert.Equal(t, fasthttp.StatusBadRequest, ended.Response.StatusCode())
	assert.Contains(t, string(ended.Response.Body()), "no longer serves")

	// A code consented through the removed issuer is refused rather than exchanged for an unusable token.
	orphaned := formPostCtx(url.Values{
		"grant_type": {"authorization_code"}, "code": {"code-removed"}, "code_verifier": {verifier},
		"client_id": {cid}, "redirect_uri": {"http://127.0.0.1/cb"},
	}.Encode())
	h.handleToken(orphaned)
	assert.Equal(t, fasthttp.StatusBadRequest, orphaned.Response.StatusCode(), string(orphaned.Response.Body()))
	assert.Contains(t, string(orphaned.Response.Body()), "invalid_grant")
	assert.Contains(t, string(orphaned.Response.Body()), "no longer serves")
}

func TestHandleToken_RefreshAfterIssuerChange(t *testing.T) {
	refresh := func(t *testing.T, resource string) *fasthttp.RequestCtx {
		t.Helper()
		store := newRealOAuth2Store(t)
		h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false), nil, nil)
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		require.NoError(t, store.CreateVirtualKey(context.Background(), &configtables.TableVirtualKey{
			ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: new(true),
		}))
		seedConsentedRequest(t, store, "fam-vk", "client-1", "auth-code-vk", pkceChallenge("v"), "vk", "vk-1", time.Now().Add(time.Minute))
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-vk", &configtables.TableOAuth2RefreshToken{
			ID: "rt-vk", TokenHash: hashSHA256Hex("refresh-vk-1"), FamilyID: "fam-vk", ClientID: "client-1",
			BfMode: "vk", BfSub: "vk-1", Scope: "mcp", Resource: resource, CreatedAt: time.Now(),
		}))
		ctx := formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-vk-1"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(ctx)
		return ctx
	}

	moved := refresh(t, "https://old-issuer.example/mcp")
	assert.Equal(t, fasthttp.StatusBadRequest, moved.Response.StatusCode())
	assert.Contains(t, string(moved.Response.Body()), "invalid_grant")
	assert.Contains(t, string(moved.Response.Body()), "the grant was issued for a resource this server no longer serves")

	current := refresh(t, testMCPResource)
	assert.Equal(t, fasthttp.StatusOK, current.Response.StatusCode(), "control: a grant for the current resource refreshes: %s", current.Response.Body())
}

// TestHandleToken_RefreshByAClientRegisteredWithoutTheRefreshGrant pins that a client registered for
// authorization_code only, which is what RFC 7591 records when a registration omits grant_types, still
// refreshes the refresh token its code exchange was issued. Neither the MCP authorization spec nor RFC
// 7591 asks the token endpoint to enforce the registered grant types, and refusing here stopped every
// existing grant of such a client from refreshing on upgrade.
func TestHandleToken_RefreshByAClientRegisteredWithoutTheRefreshGrant(t *testing.T) {
	store := newRealOAuth2Store(t)
	h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false), nil, nil)
	require.NoError(t, err)
	require.NoError(t, store.CreateOAuth2Client(context.Background(), &configtables.TableOAuth2Client{
		ID: "client-row-1", ClientID: "client-1", ClientName: "Code only", RedirectURIs: []string{"http://127.0.0.1/cb"},
		GrantTypes: []string{"authorization_code"}, Scope: "mcp", CreatedAt: time.Now(),
	}))
	require.NoError(t, store.CreateVirtualKey(context.Background(), &configtables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: new(true),
	}))
	seedConsentedRequest(t, store, "fam-vk", "client-1", "auth-code-vk", pkceChallenge("v"), "vk", "vk-1", time.Now().Add(time.Minute))
	require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-vk", &configtables.TableOAuth2RefreshToken{
		ID: "rt-vk", TokenHash: hashSHA256Hex("refresh-vk-1"), FamilyID: "fam-vk", ClientID: "client-1",
		BfMode: "vk", BfSub: "vk-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
	}))

	ctx := formPostCtx(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"refresh-vk-1"}, "client_id": {"client-1"},
	}.Encode())
	h.handleToken(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var tokens map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &tokens))
	assert.NotEmpty(t, tokens["access_token"], "the refresh issues a new access token")
	assert.NotEmpty(t, tokens["refresh_token"], "the refresh rotates the refresh token")
}

// TestHandleToken_CodeReplayRevokesItsTokens pins RFC 6749 section 4.1.2: an authorization code used a
// second time is refused, and the refresh token issued from its first use is revoked. The replay was
// refused but the grant it came from kept refreshing.
func TestHandleToken_CodeReplayRevokesItsTokens(t *testing.T) {
	store := newRealOAuth2Store(t)
	h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false), nil, nil)
	require.NoError(t, err)
	seedClient(t, store, []string{"http://127.0.0.1/cb"})
	require.NoError(t, store.CreateVirtualKey(context.Background(), &configtables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1"), IsActive: new(true),
	}))
	seedConsentedRequest(t, store, "fam-vk", "client-1", "auth-code-vk", pkceChallenge("v"), "vk", "vk-1", time.Now().Add(time.Minute))
	exchange := func() *fasthttp.RequestCtx {
		ctx := formPostCtx(url.Values{
			"grant_type": {"authorization_code"}, "code": {"auth-code-vk"}, "code_verifier": {"v"},
			"redirect_uri": {"http://127.0.0.1/cb"}, "client_id": {"client-1"},
		}.Encode())
		h.handleToken(ctx)
		return ctx
	}

	first := exchange()
	require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode(), string(first.Response.Body()))
	var issued struct {
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal(first.Response.Body(), &issued))
	require.NotEmpty(t, issued.RefreshToken)

	replay := exchange()
	assert.Equal(t, fasthttp.StatusBadRequest, replay.Response.StatusCode())
	assert.Contains(t, string(replay.Response.Body()), "authorization code not found or already used")

	refresh := formPostCtx(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {issued.RefreshToken}, "client_id": {"client-1"},
	}.Encode())
	h.handleToken(refresh)
	assert.Equal(t, fasthttp.StatusBadRequest, refresh.Response.StatusCode(), "the grant the replayed code produced no longer refreshes: %s", refresh.Response.Body())
	assert.Contains(t, string(refresh.Response.Body()), "refresh token not found or revoked")
}

func TestHandleToken_RefreshUserLiveness(t *testing.T) {
	seedUserRefresh := func(t *testing.T, store configstore.ConfigStore, plain string) {
		t.Helper()
		seedConsentedRequest(t, store, "fam-user", "client-1", "auth-code-user", pkceChallenge("v"), "user", "user-1", time.Now().Add(time.Minute))
		rt := &configtables.TableOAuth2RefreshToken{
			ID: "rt-user", TokenHash: hashSHA256Hex(plain), FamilyID: "fam-user", ClientID: "client-1",
			BfMode: "user", BfSub: "user-1", Scope: "mcp", Resource: testMCPResource, CreatedAt: time.Now(),
		}
		require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "fam-user", rt))
	}

	refreshReq := func() *fasthttp.RequestCtx {
		return formPostCtx(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {"refresh-user-1"}, "client_id": {"client-1"},
		}.Encode())
	}

	t.Run("user refresh rejected when the user is no longer active", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false)
		// Resolver reports the user as gone: refresh must be denied rather than
		// minting a new access token, mirroring the VK-mode liveness check.
		h, err := NewOAuth2IssuanceHandler(cfg, nil, &fakeResolver{userModeAvailable: true, userInactive: true})
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedUserRefresh(t, store, "refresh-user-1")

		ctx := refreshReq()
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		body := string(ctx.Response.Body())
		assert.Contains(t, body, "invalid_grant")
		assert.Contains(t, body, "user is no longer active")
	})

	t.Run("user refresh succeeds when the user is active", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false)
		// Active user (default resolver) must pass the liveness check and rotate.
		h, err := NewOAuth2IssuanceHandler(cfg, nil, &fakeResolver{userModeAvailable: true})
		require.NoError(t, err)
		seedClient(t, store, []string{"http://127.0.0.1/cb"})
		seedUserRefresh(t, store, "refresh-user-1")

		ctx := refreshReq()
		h.handleToken(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.NotContains(t, string(ctx.Response.Body()), "user is no longer active")
	})
}

// putConfigCtx builds an initialized PUT /api/config request carrying a JSON body.
func putConfigCtx(body string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("PUT")
	req.Header.SetContentType("application/json")
	req.SetBodyString(body)
	return initCtx(&req)
}

// TestUpdateConfig_RejectsAuthCodeTTLAboveMax covers the API-layer guard: a save
// with auth_code_ttl above the cap is rejected with 400 in every mode — including
// headers, so the API can never persist a value the load-time validator would
// later reject at boot — before any live runtime mutation. The handler returns at
// the validation, so the manager is never invoked (left nil).
func TestUpdateConfig_RejectsAuthCodeTTLAboveMax(t *testing.T) {
	for _, mode := range []configtables.MCPServerAuthMode{
		configtables.MCPServerAuthModeOAuth,
		configtables.MCPServerAuthModeBoth,
		configtables.MCPServerAuthModeHeaders,
	} {
		t.Run(string(mode), func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, mode, false)
			h := &ConfigHandler{store: cfg}

			// issuer_url is set so oauth/both modes clear the (separate) issuer_url-required
			// check and this test exercises only the auth_code_ttl guard it's named for.
			body := `{"client_config":{"mcp_server_auth_mode":"` + string(mode) +
				`","oauth2_server_config":{"issuer_url":"https://issuer.example.com","auth_code_ttl":5000,"access_token_ttl":600}}}`
			ctx := putConfigCtx(body)
			h.updateConfig(ctx)

			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
			assert.Contains(t, string(ctx.Response.Body()), "auth_code_ttl must not exceed")
		})
	}
}

// TestUpdateConfig_RejectsMissingIssuerURLForDiscovery covers the API-layer guard
// added with the pinned-issuer requirement: switching to OAuth discovery
// (oauth|both) from a starting config with no issuer_url pinned is rejected with
// 400 before any live runtime mutation, since the fallback would derive the
// issuer from the unauthenticated, per-request Host header. Starts from headers
// mode with no OAuth2ServerConfig at all (the zero-config default) so the request
// itself must supply everything needed to turn discovery on. The handler returns
// at this validation, so the manager is never invoked (left nil), same
// harness shape as TestUpdateConfig_RejectsAuthCodeTTLAboveMax. The allowed
// (headers-mode, no restriction) path isn't exercised here for the same reason
// noted there: it proceeds into live-mutation code that needs a fully-wired
// manager, which this lightweight harness doesn't provide.
func TestUpdateConfig_RejectsMissingIssuerURLForDiscovery(t *testing.T) {
	for _, mode := range []configtables.MCPServerAuthMode{
		configtables.MCPServerAuthModeOAuth,
		configtables.MCPServerAuthModeBoth,
	} {
		t.Run(string(mode), func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{MCPServerAuthMode: configtables.MCPServerAuthModeHeaders}})
			h := &ConfigHandler{store: cfg}

			for name, body := range map[string]string{
				"omitted":             `{"client_config":{"mcp_server_auth_mode":"` + string(mode) + `"}}`,
				"unset env reference": `{"client_config":{"mcp_server_auth_mode":"` + string(mode) + `","oauth2_server_config":{"issuer_url":"env.BIFROST_TEST_UNSET_ISSUER_URL"}}}`,
			} {
				t.Run(name, func(t *testing.T) {
					ctx := putConfigCtx(body)
					h.updateConfig(ctx)

					require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
					assert.Contains(t, string(ctx.Response.Body()), "issuer_url")
				})
			}
		})
	}
}

// TestUpdateConfig_ClaudeCodeGatewayRequiresIssuerURL pins that the Claude Code
// gateway, which works in any MCP auth mode, cannot be stored on without a
// pinned issuer_url, including via a partial update that clears the issuer.
func TestUpdateConfig_ClaudeCodeGatewayRequiresIssuerURL(t *testing.T) {
	SetLogger(&mockLogger{})

	for name, body := range map[string]string{
		"issuer omitted":       `{"client_config":{"oauth2_server_config":{"gateways":{"claude_code":{"enabled":true}}}}}`,
		"issuer env unset":     `{"client_config":{"oauth2_server_config":{"issuer_url":"env.BIFROST_TEST_UNSET_ISSUER_URL","gateways":{"claude_code":{"enabled":true}}}}}`,
		"issuer cleared later": `{"client_config":{"oauth2_server_config":{"issuer_url":"","gateways":{"claude_code":{"enabled":true}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: newRealOAuth2Store(t)}, libtest.Settings{Client: &configstore.ClientConfig{MCPServerAuthMode: configtables.MCPServerAuthModeHeaders}})
			h := &ConfigHandler{store: cfg}
			ctx := putConfigCtx(body)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), "oauth2_server_config.gateways")
		})
	}
}

// TestUpdateConfig_ClientGatewayTelemetryValidated pins that PUT /api/config
// refuses a switched-on telemetry block that could not forward or would store a
// collector credential in the config: no destination, a non-http endpoint, or a
// plain-text header value. A valid block passes telemetry validation.
func TestUpdateConfig_ClientGatewayTelemetryValidated(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Setenv("BIFROST_TEST_OTEL_TOKEN", "secret")
	gateway := func(telemetry string) string {
		return `{"client_config":{"oauth2_server_config":{"issuer_url":"https://bifrost.example.com","gateways":{"claude_code":{"enabled":true,"telemetry":` + telemetry + `}}}}}`
	}
	for name, tc := range map[string]struct {
		body    string
		wantErr string
	}{
		"no destinations":    {gateway(`{"enabled":true}`), "destinations must list at least one collector"},
		"non-http endpoint":  {gateway(`{"enabled":true,"destinations":[{"endpoint":"ftp://otel.example.com"}]}`), "must be an http or https URL"},
		"plain-text header":  {gateway(`{"enabled":true,"destinations":[{"endpoint":"https://otel.example.com","headers":{"authorization":"Bearer abc"}}]}`), ""},
		"empty header value": {gateway(`{"enabled":true,"destinations":[{"endpoint":"https://otel.example.com","headers":{"authorization":" "}}]}`), "needs a value"},
		"valid":              {gateway(`{"enabled":true,"destinations":[{"endpoint":"https://otel.example.com","headers":{"authorization":"env.BIFROST_TEST_OTEL_TOKEN"}}],"drop_attributes":["prompt"]}`), ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := libtest.WithSettings(t, &lib.Config{ConfigStore: newRealOAuth2Store(t)}, libtest.Settings{Client: &configstore.ClientConfig{MCPServerAuthMode: configtables.MCPServerAuthModeHeaders}})
			h := &ConfigHandler{store: cfg}
			ctx := putConfigCtx(tc.body)
			h.updateConfig(ctx)
			if tc.wantErr == "" {
				// The partial body may still be refused for unrelated required fields;
				// what matters here is that telemetry validation passed.
				assert.NotContains(t, string(ctx.Response.Body()), "telemetry", string(ctx.Response.Body()))
				return
			}
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), tc.wantErr)
		})
	}
}

// TestHandleAuthorize_AuthCodeTTLResolution covers the issuance-layer resolution
// of the configured auth_code_ttl into the authorization code's ExpiresAt:
// over-cap is clamped to the max, zero falls back to the default, and an in-range
// value is used verbatim. The three expected values are far enough apart that the
// generous timing tolerance cannot mask the wrong branch.
func TestHandleAuthorize_AuthCodeTTLResolution(t *testing.T) {
	cases := []struct {
		name       string
		configured int
		wantTTL    int
	}{
		{"above cap is clamped", 5000, configtables.MaxAuthCodeTTL},
		{"zero falls back to default", 0, configtables.DefaultAuthCodeTTL},
		{"in-range used verbatim", 120, 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, store, cfg := newIssuanceHandler(t)
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AuthCodeTTL = tc.configured })
			cid := seedClient(t, store, []string{"http://127.0.0.1:1234/cb"})

			v := url.Values{}
			v.Set("client_id", cid)
			v.Set("redirect_uri", "http://127.0.0.1:1234/cb")
			v.Set("response_type", "code")
			v.Set("code_challenge", "challenge")
			v.Set("code_challenge_method", "S256")
			v.Set("resource", testMCPResource)
			v.Set("state", "xyz")

			before := time.Now()
			ctx := getCtx("/oauth2/authorize?" + v.Encode())
			h.handleAuthorize(ctx)
			require.Equal(t, fasthttp.StatusFound, ctx.Response.StatusCode())

			loc := string(ctx.Response.Header.Peek("Location"))
			u, err := url.Parse(loc)
			require.NoError(t, err)
			flowID := u.Query().Get("flow")
			require.NotEmpty(t, flowID)

			req, err := store.GetOAuth2AuthorizeRequestByID(context.Background(), flowID)
			require.NoError(t, err)

			wantDeadline := before.Add(time.Duration(tc.wantTTL) * time.Second)
			assert.WithinDuration(t, wantDeadline, req.ExpiresAt, 30*time.Second)
		})
	}
}

// TestIssuance_GatedOnAuthMode mirrors TestDiscovery_GatedOnAuthMode for the
// issuer side: in headers mode the three issuance endpoints must 404 exactly
// like the discovery documents do, so turning MCP OAuth off turns the whole
// authorization server off, not just its metadata. In oauth/both modes the
// same requests reach the handlers (any status other than 404).
func TestIssuance_GatedOnAuthMode(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	requests := func() []*fasthttp.RequestCtx {
		register := formPostCtx("")
		register.Request.SetBodyString(`{"client_name":"Cli","redirect_uris":["http://127.0.0.1:1234/cb"]}`)
		register.Request.Header.SetContentType("application/json")
		return []*fasthttp.RequestCtx{
			register,
			getCtx("/oauth2/authorize?client_id=nope&redirect_uri=http://127.0.0.1/cb&response_type=code"),
			formPostCtx("grant_type=authorization_code&code=x&code_verifier=y&client_id=z"),
		}
	}

	t.Run("headers mode returns 404 on all issuance endpoints", func(t *testing.T) {
		h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false), nil, nil)
		require.NoError(t, err)
		ctxs := requests()
		for i, fn := range []func(*fasthttp.RequestCtx){h.handleRegister, h.handleAuthorize, h.handleToken} {
			fn(ctxs[i])
			assert.Equal(t, fasthttp.StatusNotFound, ctxs[i].Response.StatusCode(), "endpoint %d: %s", i, ctxs[i].Response.Body())
		}
	})

	t.Run("oauth and both modes serve issuance", func(t *testing.T) {
		for _, mode := range []configtables.MCPServerAuthMode{configtables.MCPServerAuthModeBoth, configtables.MCPServerAuthModeOAuth} {
			h, err := NewOAuth2IssuanceHandler(newTestOAuth2Config(t, store, mode, false), nil, nil)
			require.NoError(t, err)
			ctxs := requests()
			for i, fn := range []func(*fasthttp.RequestCtx){h.handleRegister, h.handleAuthorize, h.handleToken} {
				fn(ctxs[i])
				assert.NotEqual(t, fasthttp.StatusNotFound, ctxs[i].Response.StatusCode(), "%s endpoint %d", mode, i)
			}
		}
	})
}

// TestHandleRegister_RejectsOversizeMetadata pins the application-level bounds on
// the free-text DCR fields. Registration is anonymous and the columns are text
// since the varchar bounds were lifted, so without these caps a caller could park
// request-body-sized payloads in the config store. The caps sit well above the
// sizes the "long client_name and scope" case above pins as accepted.
func TestHandleRegister_RejectsOversizeMetadata(t *testing.T) {
	manyURIs := make([]string, 33)
	for i := range manyURIs {
		manyURIs[i] = fmt.Sprintf("https://app.example/cb/%d", i)
	}
	cases := []struct {
		name    string
		body    map[string]any
		wantErr string
	}{
		{"client_name over cap", map[string]any{"client_name": strings.Repeat("n", 2049), "redirect_uris": []string{"https://app.example/cb"}}, "invalid_client_metadata"},
		{"scope over cap", map[string]any{"scope": strings.Repeat("s", 4097), "redirect_uris": []string{"https://app.example/cb"}}, "invalid_client_metadata"},
		{"too many redirect_uris", map[string]any{"redirect_uris": manyURIs}, "invalid_redirect_uri"},
		{"redirect_uri over cap", map[string]any{"redirect_uris": []string{"https://app.example/" + strings.Repeat("p", 2049)}}, "invalid_redirect_uri"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newIssuanceHandler(t)
			body, err := json.Marshal(tc.body)
			require.NoError(t, err)
			ctx := formPostCtx("")
			ctx.Request.SetBody(body)
			ctx.Request.Header.SetContentType("application/json")

			h.handleRegister(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var resp map[string]string
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
			assert.Equal(t, tc.wantErr, resp["error"])
		})
	}
}

// TestHandleAuthorize_RejectsOversizeParameters pins that an over-cap state is
// refused with a direct 400 before any row is written or redirect built: the
// oversize value must not be persisted, and must not be echoed back into a
// redirect to the client either. 8192 bytes is comfortably above the 4096-char
// state the long-fields regression pins as accepted.
func TestHandleAuthorize_RejectsOversizeParameters(t *testing.T) {
	h, store, _ := newIssuanceHandler(t)
	clientID := seedClient(t, store, []string{"https://app.example/cb"})
	ctx := getCtx("/oauth2/authorize?client_id=" + clientID +
		"&redirect_uri=https://app.example/cb&response_type=code&code_challenge=" + pkceChallenge("verifier") +
		"&code_challenge_method=S256&state=" + strings.Repeat("s", 8193))

	h.handleAuthorize(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Empty(t, string(ctx.Response.Header.Peek("Location")), "oversize request must not be redirected")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	assert.Equal(t, "invalid_request", resp["error"])
}

func TestHandleRegister_RedirectPolicy(t *testing.T) {
	for _, uri := range []string{"https://unlisted.example/cb", "https:///callback", "https:callback", "http://127.0.0.1/cb#fragment", "http://127.0.0.1/cb#", "http://name@127.0.0.1/cb", "javascript:alert(1)"} {
		t.Run(uri, func(t *testing.T) {
			h, _, _ := newIssuanceHandler(t)
			body, err := json.Marshal(map[string]any{"redirect_uris": []string{uri}})
			require.NoError(t, err)
			ctx := formPostCtx("")
			ctx.Request.SetBody(body)
			h.handleRegister(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Contains(t, string(ctx.Response.Body()), "invalid_redirect_uri")
		})
	}
}

func TestHandleRegister_ApprovedRemoteCallback(t *testing.T) {
	h, _, cfg := newIssuanceHandler(t)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.AllowedRedirectURIs = []string{"https://app.example/cb"}
	})
	for _, tc := range []struct {
		uri    string
		status int
	}{
		{"https://app.example/cb", 201}, {"https://app.example/other", 400}, {"https://app.example/cb?next=https://other.example", 400},
		{"http://127.0.0.1:1234/cb", 201}, {"cursor://anysphere.cursor-mcp/oauth/callback", 201},
	} {
		body, err := schemas.MarshalSorted(map[string]any{"redirect_uris": []string{tc.uri}})
		require.NoError(t, err)
		ctx := formPostCtx("")
		ctx.Request.SetBody(body)
		h.handleRegister(ctx)
		require.Equal(t, tc.status, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

func TestHandleRegister_WildcardCallback(t *testing.T) {
	h, _, cfg := newIssuanceHandler(t)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AllowedRedirectURIs = []string{"*"} })
	for _, tc := range []struct {
		uri    string
		status int
	}{
		{"https://www.cursor.com/agents/mcp/oauth/callback", 201}, {"https://any.example/cb?next=1", 201},
		// The wildcard waives the allowlist, never the callback shape checks.
		{"http://remote.example/cb", 400}, {"https://user@any.example/cb", 400}, {"https://any.example/cb#frag", 400}, {"javascript://any.example/cb", 400},
		// Private-use schemes stay exact-match only; the built-in Cursor callback is unaffected.
		{"cursor://other.example/cb", 400}, {"cursor://anysphere.cursor-mcp/oauth/callback", 201},
	} {
		body, err := schemas.MarshalSorted(map[string]any{"redirect_uris": []string{tc.uri}})
		require.NoError(t, err)
		ctx := formPostCtx("")
		ctx.Request.SetBody(body)
		h.handleRegister(ctx)
		require.Equal(t, tc.status, ctx.Response.StatusCode(), "%s: %s", tc.uri, string(ctx.Response.Body()))
	}
}

func TestHandleAuthorize_WildcardAllowsRegisteredCallback(t *testing.T) {
	h, store, cfg := newIssuanceHandler(t)
	cid := seedClient(t, store, []string{"https://unlisted.example/cb"})
	authorize := func() *fasthttp.RequestCtx {
		ctx := getCtx("/oauth2/authorize?" + url.Values{"client_id": {cid}, "redirect_uri": {"https://unlisted.example/cb"}, "response_type": {"code"}, "code_challenge": {pkceChallenge("verifier")}, "code_challenge_method": {"S256"}}.Encode())
		h.handleAuthorize(ctx)
		return ctx
	}
	require.Equal(t, 400, authorize().Response.StatusCode())
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AllowedRedirectURIs = []string{"*"} })
	ctx := authorize()
	require.NotEqual(t, 400, ctx.Response.StatusCode(), string(ctx.Response.Body()))
}

// A client registered while its custom-scheme callback was listed must be refused
// at authorize once the list holds only "*": the wildcard covers https only.
func TestHandleAuthorize_WildcardRefusesPrivateUseCallback(t *testing.T) {
	h, store, cfg := newIssuanceHandler(t)
	const callback = "cursor://other.example/cb"
	cid := seedClient(t, store, []string{callback})
	authorize := func() *fasthttp.RequestCtx {
		ctx := getCtx("/oauth2/authorize?" + url.Values{"client_id": {cid}, "redirect_uri": {callback}, "response_type": {"code"}, "code_challenge": {pkceChallenge("verifier")}, "code_challenge_method": {"S256"}}.Encode())
		h.handleAuthorize(ctx)
		return ctx
	}
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AllowedRedirectURIs = []string{callback} })
	ctx := authorize()
	require.NotEqual(t, 400, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AllowedRedirectURIs = []string{"*"} })
	ctx = authorize()
	require.Equal(t, 400, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Empty(t, ctx.Response.Header.Peek("Location"))
}

func TestUpdateConfig_RedirectPolicyWildcard(t *testing.T) {
	_, _, cfg := newIssuanceHandler(t)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"oauth2_server_config":{"issuer_url":"https://bifrost.test","allowed_redirect_uris":["*"]}}}`)
	h.updateConfig(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, []string{"*"}, cfg.ClientSettings().OAuth2ServerConfig.AllowedRedirectURIs)

	// Only a bare "*" is a wildcard; a partial pattern would silently match nothing.
	for _, uri := range []string{"https://*.example.com/cb", "https://app.example.com/*", "**"} {
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"oauth2_server_config":{"issuer_url":"https://bifrost.test","allowed_redirect_uris":["` + uri + `"]}}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%s: %s", uri, string(ctx.Response.Body()))
		require.Equal(t, []string{"*"}, cfg.ClientSettings().OAuth2ServerConfig.AllowedRedirectURIs)
	}
}

func TestHandleAuthorize_RechecksCallbackPolicy(t *testing.T) {
	h, store, _ := newIssuanceHandler(t)
	cid := seedClient(t, store, []string{"https://unlisted.example/cb"})
	ctx := getCtx("/oauth2/authorize?" + url.Values{"client_id": {cid}, "redirect_uri": {"https://unlisted.example/cb"}, "response_type": {"code"}, "code_challenge": {pkceChallenge("verifier")}, "code_challenge_method": {"S256"}}.Encode())
	h.handleAuthorize(ctx)
	require.Equal(t, 400, ctx.Response.StatusCode())
	require.Empty(t, ctx.Response.Header.Peek("Location"))
}

func TestUpdateConfig_RedirectPolicyRequiresAdmin(t *testing.T) {
	_, _, cfg := newIssuanceHandler(t)
	h := &ConfigHandler{store: cfg}
	ctx := putConfigCtx(`{"client_config":{"oauth2_server_config":{"issuer_url":"https://bifrost.test","allowed_redirect_uris":["https://new.example/cb"]}}}`)
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(ctx)
	require.Equal(t, 403, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Empty(t, cfg.ClientSettings().OAuth2ServerConfig.AllowedRedirectURIs)
}

// TestUpdateConfig_ConcurrentSavesAreSerialized runs under -race: overlapping saves
// must not snapshot the live config while another save publishes it.
func TestUpdateConfig_ConcurrentSavesAreSerialized(t *testing.T) {
	_, _, cfg := newIssuanceHandler(t)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	for _, uri := range []string{"https://a.example/cb", "https://b.example/cb"} {
		wg.Add(1)
		go func(uri string) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"oauth2_server_config":{"issuer_url":"https://bifrost.test","allowed_redirect_uris":["` + uri + `"]}}}`)
				h.updateConfig(ctx)
				if ctx.Response.StatusCode() != fasthttp.StatusOK {
					mu.Lock()
					failures = append(failures, string(ctx.Response.Body()))
					mu.Unlock()
				}
			}
		}(uri)
	}
	wg.Wait()
	require.Empty(t, failures, "overlapping saves must each succeed")
}

// TestUpdateConfig_RedirectPolicyPublishRacesNoReader runs under -race: an
// authenticated save publishes a new allowlist while an OAuth flow step reads it.
func TestUpdateConfig_RedirectPolicyPublishRacesNoReader(t *testing.T) {
	_, _, cfg := newIssuanceHandler(t)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				oauth2RedirectAllowed(cfg, "https://new.example/cb")
			}
		}
	}()
	for i := 0; i < 20; i++ {
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"oauth2_server_config":{"issuer_url":"https://bifrost.test","allowed_redirect_uris":["https://new.example/cb"]}}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	close(stop)
	<-done
	require.True(t, oauth2RedirectAllowed(cfg, "https://new.example/cb"))
}

// fakeGrantExtension serves one grant type and adds one metadata field; off
// turns the extension off.
type fakeGrantExtension struct {
	grantType string
	grant     OAuth2GrantHandler
	off       bool
}

// Active reports whether the fake extension is on.
func (f fakeGrantExtension) Active() bool { return !f.off }

// GrantHandler returns the fake grant for its own type only.
func (f fakeGrantExtension) GrantHandler(grantType string) OAuth2GrantHandler {
	if grantType == f.grantType {
		return f.grant
	}
	return nil
}

// ExtendASMetadata appends the fake grant to the advertised grant types.
func (f fakeGrantExtension) ExtendASMetadata(_ *fasthttp.RequestCtx, doc map[string]any) {
	doc["grant_types_supported"] = append(doc["grant_types_supported"].([]string), f.grantType)
}

// TestHandleToken_ExtensionGrant checks an extension grant is dispatched, signs
// through the shared issuer with its own audience and extra claims, and gets no
// refresh token, while grants no one serves stay unsupported.
func TestHandleToken_ExtensionGrant(t *testing.T) {
	h, _, cfg := newIssuanceHandler(t)
	var signErr error
	h.SetExtensions(fakeGrantExtension{grantType: "urn:test:grant", grant: func(ctx *fasthttp.RequestCtx, issuer OAuth2TokenIssuer) {
		_, signErr = issuer.SignAccessToken(ctx, AccessTokenSpec{Subject: "u1", ExtraClaims: map[string]any{"sub": "evil"}})
		tok, err := issuer.SignAccessToken(ctx, AccessTokenSpec{
			Mode: string(schemas.MCPAuthModeUser), Subject: "u1", Scope: "mcp llm", TTL: 120,
			Audience:    []string{issuer.MCPResourceURL(ctx), issuer.GatewayAudience(ctx)},
			ExtraClaims: map[string]any{"bf_test": "client-1"},
		})
		if err != nil {
			issuer.WriteOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", err.Error())
			return
		}
		issuer.WriteToken(ctx, tok, "mcp llm", 120)
	}})

	ctx := formPostCtx(url.Values{"grant_type": {"urn:test:grant"}}.Encode())
	h.handleToken(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Error(t, signErr, "an extra claim may not override a claim the server sets")
	var body map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	assert.NotContains(t, body, "refresh_token")
	assert.Equal(t, "mcp llm", body["scope"])
	assert.Equal(t, float64(120), body["expires_in"])

	key, err := cfg.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	for _, audience := range []string{oauth2MCPResourceURL(bgCtx(), cfg), oauth2GatewayAudience(bgCtx(), cfg)} {
		claims, err := verifyBifrostJWT(bgCtx(), body["access_token"].(string), cfg, key, audience)
		require.NoError(t, err, "the token is valid for %s", audience)
		public := claims.public(body["access_token"].(string))
		assert.Equal(t, "u1", public.Subject)
		assert.Equal(t, string(schemas.MCPAuthModeUser), public.Mode)
		assert.Equal(t, map[string]any{"bf_test": "client-1"}, public.Extra)
	}

	unknown := formPostCtx(url.Values{"grant_type": {"password"}}.Encode())
	h.handleToken(unknown)
	assert.Equal(t, fasthttp.StatusBadRequest, unknown.Response.StatusCode())
	assert.Contains(t, string(unknown.Response.Body()), "unsupported_grant_type")
}

// okGrant writes a fixed token, for tests that only check dispatch.
func okGrant(ctx *fasthttp.RequestCtx, issuer OAuth2TokenIssuer) {
	issuer.WriteToken(ctx, "tok", "mcp", 60)
}

// TestHandleToken_GrantsFollowTheirFeature checks each grant on the shared
// token endpoint is served only while its own feature is on: the MCP OAuth
// grants, client registration and authorize with MCP OAuth mode, an extension
// grant with its extension, and the extension only with a pinned issuer.
func TestHandleToken_GrantsFollowTheirFeature(t *testing.T) {
	h, _, cfg := newIssuanceHandler(t)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.MCPServerAuthMode = configtables.MCPServerAuthModeHeaders })
	h.SetExtensions(fakeGrantExtension{grantType: "urn:test:grant", grant: okGrant})

	ext := formPostCtx(url.Values{"grant_type": {"urn:test:grant"}}.Encode())
	h.handleToken(ext)
	assert.Equal(t, fasthttp.StatusOK, ext.Response.StatusCode(), "an extension grant works with MCP OAuth off: %s", ext.Response.Body())
	for _, grant := range []string{"authorization_code", "refresh_token"} {
		ctx := formPostCtx(url.Values{"grant_type": {grant}, "code": {"c"}, "refresh_token": {"r"}}.Encode())
		h.handleToken(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), grant)
		assert.Contains(t, string(ctx.Response.Body()), "unsupported_grant_type", "%s needs MCP OAuth", grant)
	}
	register := formPostCtx(`{"redirect_uris":["http://localhost/cb"]}`)
	h.handleRegister(register)
	assert.Equal(t, fasthttp.StatusNotFound, register.Response.StatusCode(), "client registration needs MCP OAuth")
	authorize := getCtx("/oauth2/authorize?client_id=c")
	h.handleAuthorize(authorize)
	assert.Equal(t, fasthttp.StatusNotFound, authorize.Response.StatusCode(), "authorize needs MCP OAuth")

	issuer := cfg.ClientSettings().OAuth2ServerConfig.IssuerURL
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.IssuerURL = nil })
	unpinned := formPostCtx(url.Values{"grant_type": {"urn:test:grant"}}.Encode())
	h.handleToken(unpinned)
	assert.Equal(t, fasthttp.StatusNotFound, unpinned.Response.StatusCode(), "an extension never runs on a Host-derived issuer")
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.IssuerURL = issuer })

	h.SetExtensions(fakeGrantExtension{grantType: "urn:test:grant", grant: okGrant, off: true})
	off := formPostCtx(url.Values{"grant_type": {"urn:test:grant"}}.Encode())
	h.handleToken(off)
	assert.Equal(t, fasthttp.StatusNotFound, off.Response.StatusCode(), "nothing is served with both features off")

	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.MCPServerAuthMode = configtables.MCPServerAuthModeBoth })
	refused := formPostCtx(url.Values{"grant_type": {"urn:test:grant"}}.Encode())
	h.handleToken(refused)
	assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode())
	assert.Contains(t, string(refused.Response.Body()), "unsupported_grant_type", "an extension grant needs its extension on")
}

// A metadata-document client's grant keeps the name it was consented under, and a refresh carries it.
func TestIssueTokenPair_KeepsConsentedClientName(t *testing.T) {
	h, _, _ := newIssuanceHandler(t)
	host := newMetadataHost(t)
	h.clientMetadata = newOAuth2ClientMetadataResolver(host.server.Client())
	clientID := host.document("/named.json", nil, nil)

	// Init attaches a server, so the store's queries can use the request as their context.
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&fasthttp.Request{}, nil, nil)
	assert.Equal(t, "Example MCP Client", h.consentedClientName(ctx, clientID))
	assert.Empty(t, h.consentedClientName(ctx, "registered-client"), "a registered client is named by its client row")
	assert.Empty(t, h.consentedClientName(ctx, host.server.URL+"/missing.json"), "an unresolvable document leaves no name")

	_, _, rt, err := h.issueTokenPair(ctx, "family", clientID, "user", "sub", "mcp", "https://bifrost.example.com/mcp", "Example MCP Client")
	require.NoError(t, err)
	assert.Equal(t, "Example MCP Client", rt.ClientDisplayName)
}

// TestHandleToken_IssuedAccessTokenClaims issues an access token for a VK consent through the token
// endpoint and checks every claim it carries, and that it is signed by the one key JWKS publishes.
func TestHandleToken_IssuedAccessTokenClaims(t *testing.T) {
	const verifier = "test-verifier-string-of-sufficient-length-1234567890"
	h, store, cfg := newIssuanceHandler(t)
	cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
	seedConsentedRequest(t, store, "req-1", cid, "code-1", pkceChallenge(verifier), "vk", "vk-row-1", time.Now().Add(time.Minute))

	ctx := formPostCtx(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"code-1"},
		"code_verifier": {verifier},
		"client_id":     {cid},
		"redirect_uri":  {"http://127.0.0.1/cb"},
	}.Encode())
	h.handleToken(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))

	jwksCtx := bgCtx()
	discovery, err := NewOAuth2DiscoveryHandler(cfg)
	require.NoError(t, err)
	discovery.handleJWKS(jwksCtx)
	require.Equal(t, fasthttp.StatusOK, jwksCtx.Response.StatusCode(), string(jwksCtx.Response.Body()))
	assert.Equal(t, "no-store", string(jwksCtx.Response.Header.Peek("Cache-Control")))
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(jwksCtx.Response.Body(), &jwks))
	require.Len(t, jwks.Keys, 1)
	jwk := jwks.Keys[0]
	assert.Equal(t, "RSA", jwk.Kty)
	assert.Equal(t, "sig", jwk.Use)
	assert.Equal(t, "RS256", jwk.Alg)
	n, err := base64.RawURLEncoding.DecodeString(jwk.N)
	require.NoError(t, err)
	e, err := base64.RawURLEncoding.DecodeString(jwk.E)
	require.NoError(t, err)
	published := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}

	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(resp.AccessToken, claims, func(*jwt.Token) (any, error) { return published, nil },
		jwt.WithValidMethods([]string{"RS256"}))
	require.NoError(t, err, "the access token must verify with the key JWKS publishes")
	assert.Equal(t, "RS256", token.Header["alg"])
	assert.Equal(t, jwk.Kid, token.Header["kid"], "the token names the published key")

	assert.Equal(t, testIssuer, claims["iss"])
	aud, err := claims.GetAudience()
	require.NoError(t, err)
	assert.Equal(t, jwt.ClaimStrings{testMCPResource}, aud)
	assert.Equal(t, "vk-row-1", claims["sub"])
	assert.Equal(t, "vk", claims["bf_mode"])
	assert.Equal(t, "mcp", claims["scope"])
	iat, err := claims.GetIssuedAt()
	require.NoError(t, err)
	exp, err := claims.GetExpirationTime()
	require.NoError(t, err)
	nbf, err := claims.GetNotBefore()
	require.NoError(t, err)
	assert.Equal(t, time.Duration(configtables.DefaultAccessTokenTTL)*time.Second, exp.Sub(iat.Time), "exp - iat is the access token TTL")
	assert.Equal(t, iat.Unix(), nbf.Unix(), "nbf is iat")
}

// TestConsentFlowSubmit_ConcurrentSubmitsMintOneCode races consent submits on one pending flow:
// exactly one mints a code, every other is told the flow is already completed, and only the
// winner's code is stored and exchanges.
func TestConsentFlowSubmit_ConcurrentSubmitsMintOneCode(t *testing.T) {
	const verifier = "test-verifier-string-of-sufficient-length-1234567890"
	h, store, cfg := newIssuanceHandler(t)
	cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
	active := true
	require.NoError(t, store.CreateVirtualKey(context.Background(), &configtables.TableVirtualKey{
		ID: "vk-row-1", Name: "consent race", Value: *schemas.NewSecretVar("sk-bf-consent-race"), IsActive: &active,
	}))
	require.NoError(t, store.CreateOAuth2AuthorizeRequest(context.Background(), &configtables.TableOAuth2AuthorizeRequest{
		ID:                  "flow-1",
		ClientID:            cid,
		RedirectURI:         "http://127.0.0.1/cb",
		State:               "st",
		Scope:               "mcp",
		Resource:            testMCPResource,
		CodeChallenge:       pkceChallenge(verifier),
		CodeChallengeMethod: "S256",
		Status:              configtables.OAuth2AuthorizeRequestStatusPending,
		ExpiresAt:           time.Now().Add(time.Minute),
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}))
	consent, err := NewOAuth2ConsentHandler(cfg, nil, nil)
	require.NoError(t, err)

	const submits = 8
	ctxs := make([]*fasthttp.RequestCtx, submits)
	for i := range ctxs {
		var req fasthttp.Request
		req.Header.SetMethod("PUT")
		req.SetBodyString(`{"mode":"vk","value":"sk-bf-consent-race"}`)
		ctxs[i] = initCtx(&req)
		ctxs[i].SetUserValue("id", "flow-1")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, ctx := range ctxs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			consent.flowSubmit(ctx)
		}()
	}
	close(start)
	wg.Wait()

	var winner *fasthttp.RequestCtx
	for _, ctx := range ctxs {
		switch status := ctx.Response.StatusCode(); status {
		case fasthttp.StatusOK:
			require.Nil(t, winner, "a second submit minted a code: %s", ctx.Response.Body())
			winner = ctx
		case fasthttp.StatusConflict, fasthttp.StatusGone:
			assert.Contains(t, string(ctx.Response.Body()), "authorization flow has already been completed")
		default:
			t.Errorf("submit answered %d: %s", status, ctx.Response.Body())
		}
	}
	require.NotNil(t, winner, "no submit minted a code")

	var submitted consentFlowSubmitResponse
	require.NoError(t, json.Unmarshal(winner.Response.Body(), &submitted))
	redirect, err := url.Parse(submitted.RedirectURL)
	require.NoError(t, err)
	code := redirect.Query().Get("code")
	require.NotEmpty(t, code)
	stored, err := store.GetOAuth2AuthorizeRequestByID(context.Background(), "flow-1")
	require.NoError(t, err)
	require.NotNil(t, stored.CodeHash)
	assert.Equal(t, hashSHA256Hex(code), *stored.CodeHash, "the stored code is the winner's")

	exchange := formPostCtx(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"client_id":     {cid},
		"redirect_uri":  {"http://127.0.0.1/cb"},
	}.Encode())
	h.handleToken(exchange)
	assert.Equal(t, fasthttp.StatusOK, exchange.Response.StatusCode(), string(exchange.Response.Body()))
}

// TestHandleRegister_RejectedRedirectURIIsRedacted pins that the error for a
// redirect URI outside the allowlist names the callback without echoing its
// userinfo, query or fragment.
func TestHandleRegister_RejectedRedirectURIIsRedacted(t *testing.T) {
	h, _, _ := newIssuanceHandler(t)
	ctx := formPostCtx("")
	ctx.Request.SetBodyString(`{"redirect_uris":["https://user:pw@remote.example/cb/path?token=abc#frag"]}`)
	ctx.Request.Header.SetContentType("application/json")

	h.handleRegister(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	assert.Equal(t, "invalid_redirect_uri", resp["error"])
	desc, _ := resp["error_description"].(string)
	assert.Contains(t, desc, `"https://remote.example/cb/path"`)
	for _, leaked := range []string{"user", "pw", "token", "abc", "frag"} {
		assert.NotContains(t, desc, leaked)
	}
}

// The registration limit keeps its windows in a live-store table, so it is attached to the one
// handler that serves /oauth2/register rather than made by every handler: a live store holds one
// table of a name. Without a live store the limit cannot be kept, and that is an error, never a
// handler that registers without a limit.
func TestLimitRegistrationsAttachesTheLimitOncePerLiveStore(t *testing.T) {
	h, _, _ := newIssuanceHandler(t)
	require.Nil(t, h.registerLimiter, "a new handler carries no limit until it is attached")

	require.ErrorIs(t, h.LimitRegistrations(nil), livestore.ErrNoLiveStore)
	require.Nil(t, h.registerLimiter)

	live := liveStoreForTest(t)
	require.NoError(t, h.LimitRegistrations(live))
	require.NotNil(t, h.registerLimiter)

	other, _, _ := newIssuanceHandler(t)
	require.Error(t, other.LimitRegistrations(live), "a second handler on the same live store cannot take the same table")
	require.Nil(t, other.registerLimiter)
}

// Dynamic client registration is open by design (RFC 7591), and every accepted
// registration is a stored row. One address can register a bounded number of
// clients per window; past that it is told to retry later and nothing is stored.
func TestHandleRegister_BoundsRegistrationsPerAddress(t *testing.T) {
	h, store, _ := newIssuanceHandler(t)
	limiter, err := newIPRateLimiter(liveStoreForTest(t), "windows", 3, time.Hour)
	require.NoError(t, err)
	h.registerLimiter = limiter

	const valid = `{"client_name":"limited","redirect_uris":["http://127.0.0.1:1234/cb"]}`
	register := func(body string) *fasthttp.RequestCtx {
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodPost)
		req.Header.SetContentType("application/json")
		req.SetBodyString(body)
		ctx := initCtx(&req)
		h.handleRegister(ctx)
		return ctx
	}
	storedClients := func() int64 {
		var n int64
		require.NoError(t, store.DB().Model(&configtables.TableOAuth2Client{}).Count(&n).Error)
		return n
	}

	// A request that is not a valid registration is answered 400 and does not count.
	for range 5 {
		require.Equal(t, fasthttp.StatusBadRequest, register(`{"client_name":"no redirect uris"}`).Response.StatusCode())
	}
	for i := range 3 {
		ctx := register(valid)
		require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "registration %d: %s", i+1, ctx.Response.Body())
	}
	require.EqualValues(t, 3, storedClients())

	refused := register(valid)
	require.Equal(t, fasthttp.StatusTooManyRequests, refused.Response.StatusCode(), string(refused.Response.Body()))
	assert.NotEmpty(t, string(refused.Response.Header.Peek("Retry-After")))
	assert.NotContains(t, string(refused.Response.Body()), "client_id")
	assert.EqualValues(t, 3, storedClients(), "a refused registration stores nothing")
}

// The registration limiter runs on every valid registration. The benchmark covers an address
// inside its allowance and one past it; both are a map lookup under one mutex.
func BenchmarkRegisterLimiterAllow(b *testing.B) {
	now := time.Now()
	b.Run("within the limit", func(b *testing.B) {
		// The allowance cannot be sized from b.N: with b.Loop it is only final after the loop.
		l, err := newIPRateLimiter(liveStoreForTest(b), "windows", math.MaxInt, time.Hour)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if !l.allow("203.0.113.10", now) {
				b.Fatal("a call inside the allowance was refused")
			}
		}
	})
	b.Run("past the limit", func(b *testing.B) {
		l, err := newIPRateLimiter(liveStoreForTest(b), "windows", 1, time.Hour)
		if err != nil {
			b.Fatal(err)
		}
		l.allow("203.0.113.10", now)
		b.ReportAllocs()
		for b.Loop() {
			if l.allow("203.0.113.10", now) {
				b.Fatal("a call past the allowance was allowed")
			}
		}
	})
}
