package oauth2

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"strings"
)

// clientCredentialsServer is one host playing the MCP server, its protected
// resource metadata and its authorization server, recording token requests.
type clientCredentialsServer struct {
	server   *httptest.Server
	metadata map[string]any // authorization server metadata; nil serves none

	mu       sync.Mutex
	requests []*http.Request
	forms    []url.Values
	reject   bool // answer token requests with 401 invalid_client
}

func newClientCredentialsServer(t testing.TB, metadata func(base string) map[string]any) *clientCredentialsServer {
	t.Helper()
	s := &clientCredentialsServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.server.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": s.server.URL + "/mcp", "authorization_servers": []string{s.server.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		if s.metadata == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(s.metadata)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		s.mu.Lock()
		s.requests = append(s.requests, r)
		s.forms = append(s.forms, r.PostForm)
		reject := s.reject
		n := len(s.forms)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client", "error_description": "unknown client"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-" + string(rune('0'+n)), "token_type": "Bearer", "expires_in": 3600})
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	if metadata != nil {
		s.metadata = metadata(s.server.URL)
	}
	return s
}

func (s *clientCredentialsServer) tokenRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.forms)
}

func (s *clientCredentialsServer) lastRequest() (*http.Request, url.Values) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[len(s.requests)-1], s.forms[len(s.forms)-1]
}

func ccMetadata(grants, methods, algs []string) func(string) map[string]any {
	return func(base string) map[string]any {
		doc := map[string]any{"issuer": base, "token_endpoint": base + "/token"}
		if grants != nil {
			doc["grant_types_supported"] = grants
		}
		if methods != nil {
			doc["token_endpoint_auth_methods_supported"] = methods
		}
		if algs != nil {
			doc["token_endpoint_auth_signing_alg_values_supported"] = algs
		}
		return doc
	}
}

func ccPEM(t testing.TB, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func ccSecretConfig() *schemas.MCPClientCredentialsConfig {
	return &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), ClientSecret: schemas.NewSecretVar("s3cret"), Scopes: []string{"mcp:read"}}
}

func newCCProvider(t testing.TB) *OAuth2Provider {
	t.Helper()
	p, err := NewOAuth2Provider(nil, testLiveStore(t), nil)
	if err != nil {
		t.Fatalf("NewOAuth2Provider: %v", err)
	}
	p.retryBaseDelay = time.Millisecond
	return p
}

// TestPrepareClientCredentials pins discovery on save: the token endpoint comes
// from the MCP server's metadata, the grant, method and algorithm must be
// advertised when the server lists them, and empty settings are filled in.
func TestPrepareClientCredentials(t *testing.T) {
	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyConfig := func(key any, alg string) *schemas.MCPClientCredentialsConfig {
		return &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), PrivateKey: schemas.NewSecretVar(ccPEM(t, key)), SigningAlgorithm: alg}
	}
	cc := []string{"client_credentials"}

	t.Run("discovers the endpoint and the body auth method", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, []string{"client_secret_post"}, nil))
		got, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
		require.NoError(t, err)
		assert.Equal(t, s.server.URL+"/token", got.TokenURL)
		assert.Equal(t, schemas.ClientSecretPost, got.AuthMethod)
	})
	t.Run("defaults to basic", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, nil, nil))
		got, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
		require.NoError(t, err)
		assert.Equal(t, schemas.ClientSecretBasic, got.AuthMethod)
	})
	t.Run("refuses a server that does not list the grant", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(nil, nil, nil))
		_, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
		require.ErrorContains(t, err, "does not advertise the client_credentials grant")
	})
	t.Run("refuses an unadvertised auth method", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, []string{"private_key_jwt"}, nil))
		_, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
		require.ErrorContains(t, err, "does not accept client_secret_basic")
	})
	t.Run("derives ES384 from a P-384 key", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, []string{"private_key_jwt"}, []string{"ES384"}))
		got, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, keyConfig(ecKey, ""), nil)
		require.NoError(t, err)
		assert.Equal(t, "ES384", got.SigningAlgorithm)
	})
	t.Run("derives the advertised RSA algorithm", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, nil, []string{"PS256"}))
		got, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, keyConfig(rsaKey, ""), nil)
		require.NoError(t, err)
		assert.Equal(t, "PS256", got.SigningAlgorithm)
	})
	t.Run("refuses an unadvertised algorithm", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, nil, []string{"PS256"}))
		_, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, keyConfig(rsaKey, "RS256"), nil)
		require.ErrorContains(t, err, "does not accept the RS256 signing algorithm")
	})
	t.Run("refuses a key that cannot sign the algorithm", func(t *testing.T) {
		s := newClientCredentialsServer(t, ccMetadata(cc, nil, nil))
		_, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, keyConfig(ecKey, "RS256"), nil)
		require.ErrorContains(t, err, "needs an RSA private key")
	})
	t.Run("a configured token_url skips discovery", func(t *testing.T) {
		s := newClientCredentialsServer(t, nil)
		cfg := ccSecretConfig()
		cfg.TokenURL = s.server.URL + "/token"
		got, err := PrepareClientCredentials(context.Background(), s.server.URL+"/mcp", false, cfg, nil)
		require.NoError(t, err)
		assert.Equal(t, s.server.URL+"/token", got.TokenURL)
		assert.Equal(t, schemas.ClientSecretBasic, got.AuthMethod)
	})
}

// TestMintClientCredentialsToken pins the token request for each client
// authentication method.
func TestMintClientCredentialsToken(t *testing.T) {
	s := newClientCredentialsServer(t, nil)
	p := newCCProvider(t)
	serverURL := s.server.URL + "/mcp"
	base := func() *schemas.MCPClientCredentialsConfig {
		cfg := ccSecretConfig()
		cfg.TokenURL = s.server.URL + "/token"
		return cfg
	}

	t.Run("basic", func(t *testing.T) {
		_, err := p.mintClientCredentialsToken(context.Background(), base(), serverURL)
		require.NoError(t, err)
		r, form := s.lastRequest()
		user, pass, ok := r.BasicAuth()
		require.True(t, ok)
		assert.Equal(t, "bifrost", user)
		assert.Equal(t, "s3cret", pass)
		assert.Equal(t, "client_credentials", form.Get("grant_type"))
		assert.Equal(t, "mcp:read", form.Get("scope"))
		assert.Equal(t, serverURL, form.Get("resource"), "resource defaults to the MCP server URL")
		assert.Empty(t, form.Get("client_secret"))
	})
	t.Run("post", func(t *testing.T) {
		cfg := base()
		cfg.AuthMethod = schemas.ClientSecretPost
		empty := ""
		cfg.Resource = &empty
		_, err := p.mintClientCredentialsToken(context.Background(), cfg, serverURL)
		require.NoError(t, err)
		r, form := s.lastRequest()
		_, _, ok := r.BasicAuth()
		assert.False(t, ok)
		assert.Equal(t, "bifrost", form.Get("client_id"))
		assert.Equal(t, "s3cret", form.Get("client_secret"))
		assert.False(t, form.Has("resource"), "an empty resource is not sent")
	})
	t.Run("private_key_jwt", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		cfg := base()
		cfg.ClientSecret = nil
		cfg.PrivateKey = schemas.NewSecretVar(ccPEM(t, key))
		cfg.SigningAlgorithm = "ES256"
		cfg.KeyID = "k1"
		_, err = p.mintClientCredentialsToken(context.Background(), cfg, serverURL)
		require.NoError(t, err)
		_, form := s.lastRequest()
		assert.Equal(t, "urn:ietf:params:oauth:client-assertion-type:jwt-bearer", form.Get("client_assertion_type"))
		claims := jwt.MapClaims{}
		token, err := jwt.ParseWithClaims(form.Get("client_assertion"), claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil })
		require.NoError(t, err)
		assert.Equal(t, "k1", token.Header["kid"])
		assert.Equal(t, "bifrost", claims["iss"])
		assert.Equal(t, "bifrost", claims["sub"])
		assert.Equal(t, s.server.URL+"/token", claims["aud"])
		assert.NotEmpty(t, claims["jti"])
		assert.Empty(t, form.Get("client_secret"))
	})
}

// TestGetClientCredentialsAccessToken pins the shared cache: one token request
// serves every call, an edit or a force refresh mints anew, and a refused
// credential is reported without the endpoint being retried on every call.
func TestGetClientCredentialsAccessToken(t *testing.T) {
	s := newClientCredentialsServer(t, nil)
	p := newCCProvider(t)
	cfg := ccSecretConfig()
	cfg.TokenURL = s.server.URL + "/token"
	config := &schemas.MCPClientConfig{ID: "cc-1", Name: "cc", AuthType: schemas.MCPAuthTypeClientCredentials, ConnectionString: schemas.NewSecretVar(s.server.URL + "/mcp"), ClientCredentials: cfg}

	first, err := p.GetClientCredentialsAccessToken(context.Background(), config)
	require.NoError(t, err)
	second, err := p.GetClientCredentialsAccessToken(context.Background(), config)
	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Equal(t, 1, s.tokenRequests(), "the cached token serves every call")

	require.NoError(t, p.ForceRefreshAccessToken(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), config))
	assert.Equal(t, 2, s.tokenRequests(), "a force refresh mints a new token")
	third, err := p.GetClientCredentialsAccessToken(context.Background(), config)
	require.NoError(t, err)
	assert.NotEqual(t, first, third)

	edited := *config
	editedCfg := *cfg
	editedCfg.ClientSecret = schemas.NewSecretVar("rotated")
	edited.ClientCredentials = &editedCfg
	_, err = p.GetClientCredentialsAccessToken(context.Background(), &edited)
	require.NoError(t, err)
	assert.Equal(t, 3, s.tokenRequests(), "a rotated secret never reuses the old token")

	s.mu.Lock()
	s.reject = true
	s.mu.Unlock()
	rejected := *config
	rejected.ID = "cc-2"
	_, err = p.GetClientCredentialsAccessToken(context.Background(), &rejected)
	require.ErrorContains(t, err, "refused the client credentials of MCP client cc: invalid_client: unknown client")
	_, err = p.GetClientCredentialsAccessToken(context.Background(), &rejected)
	require.Error(t, err)
	assert.Equal(t, 4, s.tokenRequests(), "a refused credential backs off instead of retrying on every call")
}

// BenchmarkGetClientCredentialsAccessToken measures a tool call's cost once the
// token is cached: the cache key hash and one map load. A private key enters the
// hash, so it is measured too.
func BenchmarkGetClientCredentialsAccessToken(b *testing.B) {
	s := newClientCredentialsServer(b, nil)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(b, err)
	keyCfg := &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), PrivateKey: schemas.NewSecretVar(ccPEM(b, ecKey)), SigningAlgorithm: "ES256"}
	for name, cfg := range map[string]*schemas.MCPClientCredentialsConfig{"secret": ccSecretConfig(), "private_key": keyCfg} {
		b.Run(name, func(b *testing.B) {
			p := newCCProvider(b)
			cfg.TokenURL = s.server.URL + "/token"
			config := &schemas.MCPClientConfig{ID: "cc-" + name, Name: "cc", AuthType: schemas.MCPAuthTypeClientCredentials, ConnectionString: schemas.NewSecretVar(s.server.URL + "/mcp"), ClientCredentials: cfg}
			_, err := p.GetClientCredentialsAccessToken(context.Background(), config)
			require.NoError(b, err)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := p.GetClientCredentialsAccessToken(context.Background(), config); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestResolveClientCredentialsRequestsAToken: credentials the server refuses
// fail the save.
func TestResolveClientCredentialsRequestsAToken(t *testing.T) {
	s := newClientCredentialsServer(t, ccMetadata([]string{"client_credentials"}, nil, nil))
	p := newCCProvider(t)
	got, err := p.ResolveClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
	require.NoError(t, err)
	assert.Equal(t, s.server.URL+"/token", got.TokenURL)
	assert.Equal(t, 1, s.tokenRequests())

	s.mu.Lock()
	s.reject = true
	s.mu.Unlock()
	_, err = p.ResolveClientCredentials(context.Background(), s.server.URL+"/mcp", false, ccSecretConfig(), nil)
	require.ErrorContains(t, err, "the token endpoint refused the client credentials: invalid_client: unknown client")
}

// TestClientCredentialsErrorsHideUpstreamText: a token endpoint's raw body and the
// query of an MCP URL or token_url never reach the error text; the status and the
// OAuth error do.
func TestClientCredentialsErrorsHideUpstreamText(t *testing.T) {
	var status int
	var body string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(upstream.Close)
	p := newCCProvider(t)
	cfg := ccSecretConfig()
	cfg.TokenURL = upstream.URL + "/token"
	config := &schemas.MCPClientConfig{ID: "cc-hide", Name: "cc", AuthType: schemas.MCPAuthTypeClientCredentials, ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"), ClientCredentials: cfg}

	for name, tc := range map[string]struct {
		status int
		want   string
	}{
		"unclassified status": {http.StatusTeapot, "the token endpoint answered status 418"},
		"transient status":    {http.StatusBadGateway, "the token endpoint answered status 502"},
		"200 without a token": {http.StatusOK, "the token response has no access_token"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body = tc.status, "<html>internal diagnostics</html>"
			_, err := p.ResolveClientCredentials(context.Background(), upstream.URL+"/mcp", false, cfg, nil)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "internal diagnostics")
			config.ID = "cc-hide-" + name
			_, err = p.GetClientCredentialsAccessToken(context.Background(), config)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "internal diagnostics")
		})
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	// A token_url carrying a query credential keeps it out of a refusal and a connection failure.
	for name, tokenURL := range map[string]string{
		"refusing token_url":    upstream.URL + "/token?api_key=SECRET",
		"unreachable token_url": closed.URL + "/token?api_key=SECRET",
	} {
		t.Run(name, func(t *testing.T) {
			status, body = http.StatusTeapot, "nope"
			withQuery := ccSecretConfig()
			withQuery.TokenURL = tokenURL
			_, err := p.ResolveClientCredentials(context.Background(), upstream.URL+"/mcp", false, withQuery, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "SECRET")
			_, err = p.GetClientCredentialsAccessToken(context.Background(), &schemas.MCPClientConfig{ID: "cc-q-" + name, Name: "cc", AuthType: schemas.MCPAuthTypeClientCredentials, ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"), ClientCredentials: withQuery})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "SECRET")
		})
	}
	s := newClientCredentialsServer(t, ccMetadata([]string{"authorization_code"}, nil, nil))
	for name, serverURL := range map[string]string{
		"unreachable server": closed.URL + "/mcp?api_key=SECRET",
		"grant not offered":  s.server.URL + "/mcp?api_key=SECRET",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := PrepareClientCredentials(context.Background(), serverURL, false, ccSecretConfig(), nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "SECRET")
		})
	}
}

// TestClientCredentials_UsesMCPClientTLSConfig pins that client_credentials
// honours the MCP client's tls_config across endpoint discovery, save-time
// verification and runtime token minting/refresh.
func TestClientCredentials_UsesMCPClientTLSConfig(t *testing.T) {
	var mu sync.Mutex
	var minted int
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": server.URL + "/mcp", "authorization_servers": []string{server.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(ccMetadata([]string{"client_credentials"}, nil, nil)(server.URL))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		minted++
		n := minted
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tls-cc-token-" + string(rune('0'+n)), "token_type": "Bearer", "expires_in": 3600})
	})
	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	tlsCfg := &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(ca)}
	p := newCCProvider(t)
	mcpURL := server.URL + "/mcp"

	_, err := PrepareClientCredentials(context.Background(), mcpURL, false, ccSecretConfig(), nil)
	require.ErrorContains(t, err, "certificate signed by unknown authority")

	explicitCfg := ccSecretConfig()
	explicitCfg.TokenURL = server.URL + "/token"
	_, err = p.ResolveClientCredentials(context.Background(), mcpURL, false, explicitCfg, nil)
	require.ErrorContains(t, err, "certificate signed by unknown authority")

	resolved, err := p.ResolveClientCredentials(context.Background(), mcpURL, false, ccSecretConfig(), tlsCfg)
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/token", resolved.TokenURL)

	noTLSClient := &schemas.MCPClientConfig{
		ID: "cc-no-tls", Name: "cc_no_tls", AuthType: schemas.MCPAuthTypeClientCredentials,
		ConnectionString: schemas.NewSecretVar(mcpURL), ClientCredentials: resolved,
	}
	_, err = p.GetClientCredentialsAccessToken(context.Background(), noTLSClient)
	require.ErrorContains(t, err, "certificate signed by unknown authority")

	tlsClient := &schemas.MCPClientConfig{
		ID: "cc-tls", Name: "cc_tls", AuthType: schemas.MCPAuthTypeClientCredentials,
		ConnectionString: schemas.NewSecretVar(mcpURL), ClientCredentials: resolved, TLSConfig: tlsCfg,
	}
	token, err := p.GetClientCredentialsAccessToken(context.Background(), tlsClient)
	require.NoError(t, err)
	assert.Equal(t, "tls-cc-token-2", token)

	require.NoError(t, p.forceRefreshClientCredentials(context.Background(), tlsClient))
	refreshed, err := p.GetClientCredentialsAccessToken(context.Background(), tlsClient)
	require.NoError(t, err)
	assert.Equal(t, "tls-cc-token-3", refreshed)
}

// wellKnownAS replicates how a widely deployed authorization server answers a
// client_credentials request, per its public docs, so a request shape one of
// them refuses fails here before a customer hits it.
type wellKnownAS struct {
	issuerPath string
	tokenPath  string
	// metadataPaths serve the metadata document; none serves no metadata.
	metadataPaths []string
	metadata      func(issuer, tokenURL string) map[string]any
	// refuse returns the OAuth error for a request it rejects, else "".
	refuse func(form url.Values, assertionAud, issuer, tokenURL string) (status int, code, description string)
}

const replicaAPIAudience = "https://api.example.com/mcp"

var wellKnownASes = map[string]wellKnownAS{
	// Auth0 picks the API from its own audience parameter; without the Resource
	// Parameter Compatibility Profile it ignores resource on client_credentials.
	"auth0": {
		issuerPath: "/",
		tokenPath:  "/oauth/token",
		refuse: func(form url.Values, _, _, _ string) (int, string, string) {
			switch aud := form.Get("audience"); aud {
			case "":
				return http.StatusForbidden, "access_denied", "No audience parameter was provided, and no default audience has been configured"
			case replicaAPIAudience:
				return 0, "", ""
			default:
				return http.StatusForbidden, "access_denied", "Service not found: " + aud
			}
		},
	},
	// Entra ID v2 publishes only OpenID metadata, without grant_types_supported,
	// rejects resource, and needs one {App ID URI}/.default scope.
	"entra": {
		issuerPath:    "/tenant/v2.0",
		tokenPath:     "/tenant/oauth2/v2.0/token",
		metadataPaths: []string{"/tenant/v2.0/.well-known/openid-configuration"},
		metadata: func(issuer, tokenURL string) map[string]any {
			return map[string]any{"issuer": issuer, "token_endpoint": tokenURL,
				"token_endpoint_auth_methods_supported": []string{"client_secret_post", "private_key_jwt", "client_secret_basic"}}
		},
		refuse: func(form url.Values, _, _, _ string) (int, string, string) {
			if form.Has("resource") {
				return http.StatusBadRequest, "invalid_request", "AADSTS901002: The 'resource' request parameter is not supported."
			}
			if scope := form.Get("scope"); strings.Contains(scope, " ") || !strings.HasSuffix(scope, "/.default") {
				return http.StatusBadRequest, "invalid_scope", "AADSTS1002012: Client credential flows must have a scope value with /.default suffixed to the resource identifier."
			}
			return 0, "", ""
		},
	},
	// An Okta custom authorization server needs a scope when it has no default
	// one, and the client assertion aud must be its token endpoint.
	"okta": {
		issuerPath:    "/oauth2/default",
		tokenPath:     "/oauth2/default/v1/token",
		metadataPaths: []string{"/oauth2/default/.well-known/oauth-authorization-server", "/oauth2/default/.well-known/openid-configuration"},
		metadata: func(issuer, tokenURL string) map[string]any {
			return map[string]any{"issuer": issuer, "token_endpoint": tokenURL,
				"grant_types_supported":                            []string{"authorization_code", "refresh_token", "client_credentials"},
				"token_endpoint_auth_methods_supported":            []string{"client_secret_basic", "client_secret_post", "client_secret_jwt", "private_key_jwt"},
				"token_endpoint_auth_signing_alg_values_supported": []string{"RS256", "ES256"}}
		},
		refuse: func(form url.Values, assertionAud, _, tokenURL string) (int, string, string) {
			if form.Get("scope") == "" {
				return http.StatusBadRequest, "invalid_scope", "The authorization server resource does not have any configured default scopes, 'scope' must be provided."
			}
			if assertionAud != "" && assertionAud != tokenURL {
				return http.StatusUnauthorized, "invalid_client", "The audience claim for client_assertion must be the endpoint invoking the client_assertion."
			}
			return 0, "", ""
		},
	},
	// Keycloak serves OpenID metadata under the realm and accepts its issuer or
	// token endpoint as the client assertion aud.
	"keycloak": {
		issuerPath:    "/realms/mcp",
		tokenPath:     "/realms/mcp/protocol/openid-connect/token",
		metadataPaths: []string{"/realms/mcp/.well-known/openid-configuration"},
		metadata: func(issuer, tokenURL string) map[string]any {
			return map[string]any{"issuer": issuer, "token_endpoint": tokenURL,
				"grant_types_supported":                 []string{"authorization_code", "client_credentials", "refresh_token"},
				"token_endpoint_auth_methods_supported": []string{"private_key_jwt", "client_secret_basic", "client_secret_post", "client_secret_jwt"}}
		},
		refuse: func(_ url.Values, assertionAud, issuer, tokenURL string) (int, string, string) {
			if assertionAud != "" && assertionAud != issuer && assertionAud != tokenURL {
				return http.StatusBadRequest, "invalid_client", "Invalid token audience"
			}
			return 0, "", ""
		},
	},
}

// newWellKnownASServer serves an MCP server whose protected resource metadata
// names as, and as itself, on one host.
func newWellKnownASServer(t *testing.T, as wellKnownAS, key *rsa.PublicKey) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	mux := http.NewServeMux()
	issuer := func() string { return server.URL + as.issuerPath }
	tokenURL := func() string { return server.URL + as.tokenPath }
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": server.URL + "/mcp", "authorization_servers": []string{issuer()}})
	})
	for _, path := range as.metadataPaths {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(as.metadata(issuer(), tokenURL()))
		})
	}
	mux.HandleFunc(as.tokenPath, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, code, description string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
		}
		var assertionAud string
		if assertion := r.PostForm.Get("client_assertion"); assertion != "" {
			claims := jwt.MapClaims{}
			if _, err := jwt.ParseWithClaims(assertion, claims, func(*jwt.Token) (any, error) { return key, nil }, jwt.WithoutClaimsValidation()); err != nil || claims["sub"] != "bifrost" {
				fail(http.StatusUnauthorized, "invalid_client", "bad client assertion")
				return
			}
			auds, _ := claims.GetAudience()
			assertionAud = strings.Join(auds, " ")
		} else if user, pass, ok := r.BasicAuth(); !(ok && user == "bifrost" && pass == "s3cret") &&
			(r.PostForm.Get("client_id") != "bifrost" || r.PostForm.Get("client_secret") != "s3cret") {
			fail(http.StatusUnauthorized, "invalid_client", "unknown client")
			return
		}
		if r.PostForm.Get("grant_type") != "client_credentials" {
			fail(http.StatusBadRequest, "unsupported_grant_type", "")
			return
		}
		if status, code, description := as.refuse(r.PostForm, assertionAud, issuer(), tokenURL()); status != 0 {
			fail(status, code, description)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "replica-token", "token_type": "Bearer", "expires_in": 3600})
	})
	server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// TestClientCredentialsAgainstWellKnownServers saves a client_credentials block
// configured as the docs describe for each authorization server, and pins the
// refusal a customer sees when the server-specific setting is missing.
func TestClientCredentialsAgainstWellKnownServers(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	noResource := ""
	cases := []struct {
		name, as string
		config   func(issuer, tokenURL string) *schemas.MCPClientCredentialsConfig
		wantErr  string
	}{
		{"auth0 with audience", "auth0", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL, cfg.Audience = tokenURL, replicaAPIAudience
			return cfg
		}, ""},
		{"auth0 without audience", "auth0", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL = tokenURL
			return cfg
		}, "access_denied: No audience parameter was provided, and no default audience has been configured"},
		{"auth0 without the compatibility profile ignores resource", "auth0", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL, cfg.Resource = tokenURL, new(replicaAPIAudience)
			return cfg
		}, "No audience parameter was provided"},
		{"entra with .default scope and no resource", "entra", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL, cfg.Scopes, cfg.Resource = tokenURL, []string{"api://mcp-server/.default"}, &noResource
			return cfg
		}, ""},
		{"entra with resource", "entra", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL, cfg.Scopes = tokenURL, []string{"api://mcp-server/.default"}
			return cfg
		}, "AADSTS901002"},
		{"entra with a plain scope", "entra", func(_, tokenURL string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.TokenURL, cfg.Resource = tokenURL, &noResource
			return cfg
		}, "AADSTS1002012"},
		{"entra without token_url", "entra", func(_, _ string) *schemas.MCPClientCredentialsConfig {
			return ccSecretConfig()
		}, "does not advertise the client_credentials grant"},
		{"okta discovered, with a scope", "okta", func(_, _ string) *schemas.MCPClientCredentialsConfig {
			return ccSecretConfig()
		}, ""},
		{"okta without a scope", "okta", func(_, _ string) *schemas.MCPClientCredentialsConfig {
			cfg := ccSecretConfig()
			cfg.Scopes = nil
			return cfg
		}, "invalid_scope"},
		{"okta private key, default assertion aud", "okta", func(_, _ string) *schemas.MCPClientCredentialsConfig {
			return &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), PrivateKey: schemas.NewSecretVar(ccPEM(t, rsaKey)), Scopes: []string{"mcp:read"}}
		}, ""},
		{"keycloak discovered", "keycloak", func(_, _ string) *schemas.MCPClientCredentialsConfig {
			return ccSecretConfig()
		}, ""},
		{"keycloak private key, issuer as assertion aud", "keycloak", func(issuer, _ string) *schemas.MCPClientCredentialsConfig {
			return &schemas.MCPClientCredentialsConfig{ClientID: schemas.NewSecretVar("bifrost"), PrivateKey: schemas.NewSecretVar(ccPEM(t, rsaKey)), AssertionAudience: issuer}
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := wellKnownASes[tc.as]
			server := newWellKnownASServer(t, as, &rsaKey.PublicKey)
			cfg := tc.config(server.URL+as.issuerPath, server.URL+as.tokenPath)
			got, err := newCCProvider(t).ResolveClientCredentials(context.Background(), server.URL+"/mcp", false, cfg, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, server.URL+as.tokenPath, got.TokenURL)
		})
	}
}
