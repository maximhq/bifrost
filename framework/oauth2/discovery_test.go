package oauth2

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewOAuthDiscoveryHTTPClientBlocksLoopback proves the OAuth discovery HTTP
// client is wired through the SSRF-safe dialer: a target the discovery chain
// picked up from a upstream MCP server's own response
// must not be reachable if it points at loopback or any other private/
// link-local/CGNAT address. A context that records no destination policy, and
// one recording the public-only policy, both stay public-only even when the
// private-target allowlist names the address. TestMain overrides the dialer
// package-wide for this package's other tests (which talk to real
// httptest.Server loopback addresses) - restore the production dialer for the
// duration of this test so it exercises the actual guard.
func TestNewOAuthDiscoveryHTTPClientBlocksLoopback(t *testing.T) {
	useProductionOAuthDialer(t, "127.0.0.1")

	for _, ctx := range []context.Context{context.Background(), withRequirePublicTarget(context.Background(), true)} {
		client := newOAuthDiscoveryHTTPClient(ctx, time.Second)
		transport, ok := client.Transport.(*http.Transport)
		require.True(t, ok)
		require.NotNil(t, transport.DialContext)

		_, err := transport.DialContext(context.Background(), "tcp", "127.0.0.1:80")
		require.Error(t, err)
		require.Contains(t, err.Error(), "blocked connection to non-public address")
	}
}

// TestNewOAuthDiscoveryHTTPClientFollowsPrivateTargetAllowlist pins the
// allowlisted policy an authenticated admin's MCP client gets: a loopback OAuth
// server is reachable once allowlisted, refused when it is not, and the cloud
// metadata address is refused even with an allowlist in place.
func TestNewOAuthDiscoveryHTTPClientFollowsPrivateTargetAllowlist(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx := withRequirePublicTarget(context.Background(), false)

	useProductionOAuthDialer(t)
	_, err := newOAuthDiscoveryHTTPClient(ctx, 2*time.Second).Get(server.URL)
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to non-public address")

	useProductionOAuthDialer(t, "127.0.0.1")
	resp, err := newOAuthDiscoveryHTTPClient(ctx, 2*time.Second).Get(server.URL)
	require.NoError(t, err, "an allowlisted loopback OAuth server must be reachable")
	resp.Body.Close()

	transport, ok := newOAuthDiscoveryHTTPClient(ctx, time.Second).Transport.(*http.Transport)
	require.True(t, ok)
	_, err = transport.DialContext(context.Background(), "tcp", "169.254.169.254:80")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to link-local address")
}

// TestSetPrivateTargetAllowlistDropsConnectionsApprovedUnderTheOldList pins
// that removing a host from the allowlist takes effect for the next request:
// the dial-time guard only runs when a connection is created, so a keep-alive
// connection approved under the old list must not be reused afterwards.
func TestSetPrivateTargetAllowlistDropsConnectionsApprovedUnderTheOldList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx := withRequirePublicTarget(context.Background(), false)

	useProductionOAuthDialer(t, "127.0.0.1")
	resp, err := newOAuthDiscoveryHTTPClient(ctx, 2*time.Second).Get(server.URL)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close() // the connection goes back to the pool for reuse

	SetPrivateTargetAllowlist(nil)
	resp, err = newOAuthDiscoveryHTTPClient(ctx, 2*time.Second).Get(server.URL)
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err, "a pooled connection approved under the old allowlist must not be reused")
	require.Contains(t, err.Error(), "blocked connection to non-public address")
}

// TestNewOAuthDiscoveryTransportHonorsProxyEnvironment pins that the shared
// transport still routes through HTTPS_PROXY/HTTP_PROXY the way the bare
// default-transport clients it replaced did: a proxy-only installation must
// keep discovery, registration and token exchange working.
func TestNewOAuthDiscoveryTransportHonorsProxyEnvironment(t *testing.T) {
	transport := newOAuthDiscoveryTransport((&net.Dialer{}).DialContext)
	require.NotNil(t, transport.Proxy, "transport must consult the proxy environment")
}

// TestNewOAuthDiscoveryHTTPClientRefusesRedirectForPOST pins that a 307/308 on
// the token or registration POST is not followed: Go would otherwise replay the
// credential-bearing body at whatever location the upstream server names.
func TestNewOAuthDiscoveryHTTPClientRefusesRedirectForPOST(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	client := newOAuthDiscoveryHTTPClient(context.Background(), 2*time.Second)
	resp, err := client.Post(redirector.URL, "application/x-www-form-urlencoded", strings.NewReader("grant_type=authorization_code&code=secret"))
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err, "a redirected POST must fail rather than be replayed")
	require.Zero(t, hits, "the redirect target must never receive the replayed POST body")

	// Discovery GETs may still follow a redirect.
	resp, err = client.Get(redirector.URL)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 1, hits)
}

// TestOAuthProxySelectorGuardsDestination pins the policy applied when a proxy
// is chosen: a public or hostname destination goes through the proxy, an
// IP-literal private, loopback or link-local destination is refused before the
// proxy could forward to it, and no proxy means no change.
func TestOAuthProxySelectorGuardsDestination(t *testing.T) {
	proxy, _ := url.Parse("http://proxy.internal:3128")
	viaProxy := oauthProxySelector(func(*http.Request) (*url.URL, error) { return proxy, nil })
	direct := oauthProxySelector(func(*http.Request) (*url.URL, error) { return nil, nil })
	mk := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		require.NoError(t, err)
		return req
	}

	got, err := viaProxy(mk("https://203.0.113.5/.well-known/oauth-authorization-server"))
	require.NoError(t, err)
	require.Equal(t, proxy, got)

	got, err = viaProxy(mk("https://auth.example.com/token"))
	require.NoError(t, err)
	require.Equal(t, proxy, got, "hostnames are resolved by the proxy")

	for _, raw := range []string{"http://127.0.0.1:8080/token", "http://10.0.0.5/register", "http://169.254.169.254/latest/meta-data/"} {
		_, err := viaProxy(mk(raw))
		require.Error(t, err, raw)
	}

	got, err = direct(mk("http://127.0.0.1:8080/token"))
	require.NoError(t, err)
	require.Nil(t, got, "with no proxy the dial-time guard remains the only check")

	// The allowlisted policy lets an allowlisted IP-literal destination through
	// the proxy, and still refuses unlisted private and link-local ones.
	al, err := network.ValidatePrivateTargetAllowlist([]string{"127.0.0.1"})
	require.NoError(t, err)
	allowlisted := oauthAllowlistedProxySelector(func(*http.Request) (*url.URL, error) { return proxy, nil }, func() *network.Allowlist { return al })
	got, err = allowlisted(mk("http://127.0.0.1:8080/token"))
	require.NoError(t, err)
	require.Equal(t, proxy, got)
	got, err = allowlisted(mk("https://auth.example.com/token"))
	require.NoError(t, err)
	require.Equal(t, proxy, got, "hostnames are resolved by the proxy")
	for _, raw := range []string{"http://10.0.0.5/register", "http://169.254.169.254/latest/meta-data/"} {
		_, err := allowlisted(mk(raw))
		require.Error(t, err, raw)
	}
}

// TestNewOAuthDiscoveryTransportDialsConfiguredProxyOnPrivateAddress pins the
// proxy-only deployment shape: an operator-configured proxy on a private or
// loopback address must be dialable, while the destination is never dialed
// directly and a non-proxy private address stays blocked. The production
// guarded dialer is used, so TestMain's override is cleared for this test.
func TestNewOAuthDiscoveryTransportDialsConfiguredProxyOnPrivateAddress(t *testing.T) {
	prev := testDialContextOverride
	testDialContextOverride = nil
	t.Cleanup(func() { testDialContextOverride = prev })

	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An HTTP proxy receives the absolute-form request; record the destination host.
		proxied = append(proxied, r.URL.Host)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	transport := newOAuthDiscoveryTransport(oauthDialContext(2*time.Second, network.SSRFSafeDialContext(2*time.Second), proxyURL))
	transport.Proxy = oauthProxySelector(func(*http.Request) (*url.URL, error) { return proxyURL, nil })
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	// TEST-NET-3 is never routable; the only way this succeeds is through the proxy.
	resp, err := client.Get("http://203.0.113.5/.well-known/oauth-authorization-server")
	require.NoError(t, err, "a configured proxy on a private address must be dialable")
	resp.Body.Close()
	require.Equal(t, []string{"203.0.113.5"}, proxied)

	// Only the configured proxy address is trusted: with no proxy chosen, any
	// other private destination is still refused at dial time.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a private destination must never be dialed directly")
	}))
	defer other.Close()
	transport.Proxy = oauthProxySelector(func(*http.Request) (*url.URL, error) { return nil, nil })
	_, err = client.Get(other.URL)
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to non-public address")
}

// TestDiscoverOAuthMetadataUsesGlobalProxy pins that MCP OAuth discovery honours the
// global proxy when it is enabled for API traffic. It used to follow only the
// environment proxy.
func TestDiscoverOAuthMetadataUsesGlobalProxy(t *testing.T) {
	set := proxytest.NewSet(t)
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = DiscoverOAuthMetadata(ctx, "https://mcp.bifrost.test/mcp")
	seen := set.Config.Seen()
	if len(seen) == 0 {
		t.Fatal("OAuth discovery never reached the global proxy")
	}
	for _, hit := range seen {
		if hit.Target != "mcp.bifrost.test:443" {
			t.Errorf("proxy saw %+v, want only CONNECTs to mcp.bifrost.test:443", hit)
		}
	}
}

// resourceMetadataServer is a fake MCP server that is also its own
// authorization server. advertised, when set, is served at /prm and named in the
// 401 WWW-Authenticate header; wellKnown maps a .well-known protected resource
// path to the document served there; asResource is put in the authorization
// server metadata.
type resourceMetadataServer struct {
	server     *httptest.Server
	advertised map[string]any
	wellKnown  map[string]map[string]any
	asResource string
}

func newResourceMetadataServer(t *testing.T, configure func(s *resourceMetadataServer)) *resourceMetadataServer {
	t.Helper()
	if logger == nil {
		logger = bifrost.NewNoOpLogger()
		t.Cleanup(func() { logger = nil })
	}
	s := &resourceMetadataServer{wellKnown: map[string]map[string]any{}}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if s.advertised != nil {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.server.URL+`/prm"`)
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		if s.advertised == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, s.advertised)
	})
	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		if doc, ok := s.wellKnown[r.URL.Path]; ok {
			writeJSON(w, doc)
			return
		}
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			doc := map[string]any{
				"issuer":                 s.server.URL,
				"authorization_endpoint": s.server.URL + "/authorize",
				"token_endpoint":         s.server.URL + "/token",
			}
			if s.asResource != "" {
				doc["resource"] = s.asResource
			}
			writeJSON(w, doc)
			return
		}
		http.NotFound(w, r)
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	configure(s)
	return s
}

// newOtherAuthServer is a second authorization server a protected resource
// metadata document can point at; its endpoints carry an "other-as" path.
func newOtherAuthServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/other-as/authorize",
			"token_endpoint":         srv.URL + "/other-as/token",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDiscoverOAuthMetadataIgnoresAdvertisedMetadataForAnotherResource pins
// RFC 9728 section 3.3 on the advertised path: a resource_metadata document
// whose resource names a different server is not used at all, neither its
// resource nor its authorization servers, and discovery falls back.
func TestDiscoverOAuthMetadataIgnoresAdvertisedMetadataForAnotherResource(t *testing.T) {
	otherAS := newOtherAuthServer(t)
	s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
		s.advertised = map[string]any{
			"resource":              "https://other-mcp.example/mcp",
			"authorization_servers": []string{otherAS.URL},
		}
	})

	metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
	require.NoError(t, err)
	require.Empty(t, metadata.Resource, "a resource naming another server must not be adopted")
	require.Equal(t, s.server.URL+"/authorize", metadata.AuthorizationURL,
		"authorization servers from a non-matching document must not be used")
}

// TestDiscoverOAuthMetadataSkipsWellKnownMetadataForAnotherResource pins the
// same rule on the .well-known path: a non-matching candidate is skipped and the
// next, matching candidate is used.
func TestDiscoverOAuthMetadataSkipsWellKnownMetadataForAnotherResource(t *testing.T) {
	otherAS := newOtherAuthServer(t)
	s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
		s.wellKnown["/.well-known/oauth-protected-resource/mcp"] = map[string]any{
			"resource":              "https://other-mcp.example/mcp",
			"authorization_servers": []string{otherAS.URL},
		}
		s.wellKnown["/.well-known/oauth-protected-resource"] = map[string]any{
			"resource":              s.server.URL,
			"authorization_servers": []string{s.server.URL},
		}
	})

	metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
	require.NoError(t, err)
	require.Equal(t, s.server.URL, metadata.Resource)
	require.Equal(t, s.server.URL+"/authorize", metadata.AuthorizationURL)
}

// TestDiscoverOAuthMetadataSkipsAllNonMatchingWellKnownMetadata pins the final
// fallback: when no candidate matches (here a path that only shares a prefix
// with the server path), no resource is adopted.
func TestDiscoverOAuthMetadataSkipsAllNonMatchingWellKnownMetadata(t *testing.T) {
	otherAS := newOtherAuthServer(t)
	s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
		doc := map[string]any{
			"resource":              s.server.URL + "/mcpx",
			"authorization_servers": []string{otherAS.URL},
		}
		s.wellKnown["/.well-known/oauth-protected-resource/mcp"] = doc
		s.wellKnown["/.well-known/oauth-protected-resource"] = doc
	})

	metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
	require.NoError(t, err)
	require.Empty(t, metadata.Resource)
	require.Equal(t, s.server.URL+"/authorize", metadata.AuthorizationURL)
}

// TestDiscoverOAuthMetadataIgnoresMetadataWithoutResource pins RFC 9728 section
// 3.3 for a document that omits resource: it identifies no protected resource,
// so neither the advertised document nor a .well-known candidate without one is
// used, and its authorization servers are never adopted.
func TestDiscoverOAuthMetadataIgnoresMetadataWithoutResource(t *testing.T) {
	otherAS := newOtherAuthServer(t)
	noResource := map[string]any{"authorization_servers": []string{otherAS.URL}}
	emptyResource := map[string]any{"resource": "", "authorization_servers": []string{otherAS.URL}}
	for name, doc := range map[string]map[string]any{"absent": noResource, "empty": emptyResource} {
		t.Run(name+" advertised", func(t *testing.T) {
			s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
				s.advertised = doc
			})
			metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
			require.NoError(t, err)
			require.Empty(t, metadata.Resource)
			require.Equal(t, s.server.URL+"/authorize", metadata.AuthorizationURL,
				"authorization servers from a document without a resource must not be used")
		})
		t.Run(name+" well-known", func(t *testing.T) {
			s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
				s.wellKnown["/.well-known/oauth-protected-resource/mcp"] = doc
				s.wellKnown["/.well-known/oauth-protected-resource"] = doc
			})
			metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
			require.NoError(t, err)
			require.Empty(t, metadata.Resource)
			require.Equal(t, s.server.URL+"/authorize", metadata.AuthorizationURL,
				"authorization servers from a document without a resource must not be used")
		})
	}
}

// TestDiscoverOAuthMetadataAdoptsMatchingAdvertisedResource pins that a
// matching document is still honoured, including a differently cased scheme and
// a trailing slash.
func TestDiscoverOAuthMetadataAdoptsMatchingAdvertisedResource(t *testing.T) {
	otherAS := newOtherAuthServer(t)
	var resource string
	s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
		resource = "HTTP" + strings.TrimPrefix(s.server.URL, "http") + "/mcp/"
		s.advertised = map[string]any{
			"resource":              resource,
			"authorization_servers": []string{otherAS.URL},
		}
	})

	metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
	require.NoError(t, err)
	require.Equal(t, resource, metadata.Resource)
	require.Equal(t, otherAS.URL+"/other-as/authorize", metadata.AuthorizationURL)
}

// TestDiscoverOAuthMetadataIgnoresAuthorizationServerResource pins that the
// resource indicator never comes from authorization server metadata, which RFC
// 8414 does not define a resource member for.
func TestDiscoverOAuthMetadataIgnoresAuthorizationServerResource(t *testing.T) {
	s := newResourceMetadataServer(t, func(s *resourceMetadataServer) {
		s.asResource = "https://other-mcp.example/mcp"
	})

	metadata, err := DiscoverOAuthMetadata(context.Background(), s.server.URL+"/mcp")
	require.NoError(t, err)
	require.Empty(t, metadata.Resource)
}

// TestFetchResourceMetadataMismatchErrorOmitsURLQueries pins that the mismatch
// error, which DiscoverOAuthMetadata logs at Warn, carries neither the server
// URL's query (MCP URLs can hold an API key there) nor the document's.
func TestFetchResourceMetadataMismatchErrorOmitsURLQueries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              "https://other-mcp.example/mcp?token=document-query-value",
			"authorization_servers": []string{"https://other-as.example"},
		})
	}))
	t.Cleanup(srv.Close)

	_, _, _, err := fetchResourceMetadata(context.Background(), srv.URL, "https://user:pass@mcp.example.com/mcp?api_key=server-query-secret")
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match")
	require.Contains(t, err.Error(), "https://mcp.example.com/mcp", "the error should still name the server")
	require.NotContains(t, err.Error(), "server-query-secret")
	require.NotContains(t, err.Error(), "user:pass")
	require.NotContains(t, err.Error(), "document-query-value")
}

func TestResourceMatchesServerURL(t *testing.T) {
	const server = "https://mcp.example.com/api/mcp"
	cases := []struct {
		resource string
		want     bool
	}{
		{"https://mcp.example.com/api/mcp", true},
		{"https://mcp.example.com/api/mcp/", true},
		{"HTTPS://MCP.Example.com/api/mcp", true},
		{"https://mcp.example.com:443/api/mcp", true},
		{"https://mcp.example.com/api", true},
		{"https://mcp.example.com", true},
		{"https://mcp.example.com/", true},
		{"https://mcp.example.com/api/mcpx", false},
		{"https://mcp.example.com/ap", false},
		{"https://mcp.example.com/api/mcp/tools", false},
		{"https://other.example.com/api/mcp", false},
		{"https://mcp.example.com.other.test/api/mcp", false},
		{"http://mcp.example.com/api/mcp", false},
		{"https://mcp.example.com:8443/api/mcp", false},
		{"https://user@mcp.example.com/api/mcp", false},
		{"https://mcp.example.com/api/mcp#frag", false},
		{"mcp.example.com/api/mcp", false},
		{"", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, resourceMatchesServerURL(tc.resource, server), "resource %q", tc.resource)
	}
	require.True(t, resourceMatchesServerURL("http://localhost:80/mcp", "http://LOCALHOST/mcp"))

	// A resource carrying a query names that query's resource, so it must match
	// the server URL's query exactly; a resource without one still matches a
	// server URL that carries, say, an API key in its query.
	const queried = "https://mcp.example.com/mcp?tenant=a"
	for _, tc := range []struct {
		resource string
		want     bool
	}{
		{"https://mcp.example.com/mcp?tenant=a", true},
		{"https://mcp.example.com/mcp", true},
		{"https://mcp.example.com", true},
		{"https://mcp.example.com/mcp?tenant=b", false},
		{"https://mcp.example.com/mcp?tenant=a&x=1", false},
		{"https://mcp.example.com?tenant=b", false},
	} {
		require.Equal(t, tc.want, resourceMatchesServerURL(tc.resource, queried), "resource %q", tc.resource)
	}
	require.False(t, resourceMatchesServerURL("https://mcp.example.com/mcp?tenant=a", "https://mcp.example.com/mcp"),
		"a query-qualified resource does not identify the unqualified server")
}

// DCR sends application_type: "native" for loopback redirects, else "web" (SEP-837).
func TestRegisterDynamicClient_SendsApplicationType(t *testing.T) {
	newDCRProvider(t) // sets the package logger
	var got atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ApplicationType string `json:"application_type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		got.Store(req.ApplicationType)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "registered"})
	})
	as := httptest.NewServer(mux)
	t.Cleanup(as.Close)

	for redirectURI, want := range map[string]string{
		"https://bifrost.example.com/api/oauth/callback": "web",
		"http://localhost:8080/api/oauth/callback":       "native",
		"http://127.0.0.1:8080/api/oauth/callback":       "native",
		"http://[::1]:8080/api/oauth/callback":           "native",
	} {
		t.Run(redirectURI, func(t *testing.T) {
			_, _, err := registerDynamicClient(context.Background(), as.URL+"/register", redirectURI, nil, ClientIdentity{})
			require.NoError(t, err)
			assert.Equal(t, want, got.Load())
		})
	}
}

// DCR sends the configured client identity, and the default name with no client_uri or logo_uri otherwise.
func TestRegisterDynamicClient_SendsClientIdentity(t *testing.T) {
	provider, _ := newDCRProvider(t)
	var got atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		got.Store(req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "registered"})
	})
	as := httptest.NewServer(mux)
	t.Cleanup(as.Close)
	register := func() map[string]any {
		t.Helper()
		_, _, err := registerDynamicClient(context.Background(), as.URL+"/register", "https://bifrost.example.com/api/oauth/callback", nil, provider.ClientIdentity())
		require.NoError(t, err)
		return got.Load().(map[string]any)
	}

	req := register()
	assert.Equal(t, ClientName, req["client_name"])
	assert.NotContains(t, req, "client_uri")
	assert.NotContains(t, req, "logo_uri")

	provider.SetClientIdentity(func() ClientIdentity {
		return ClientIdentity{Name: "Acme AI Gateway", URI: "https://acme.example.com", LogoURI: "https://acme.example.com/logo.png"}
	})
	req = register()
	assert.Equal(t, "Acme AI Gateway", req["client_name"])
	assert.Equal(t, "https://acme.example.com", req["client_uri"])
	assert.Equal(t, "https://acme.example.com/logo.png", req["logo_uri"])

	provider.SetClientIdentity(func() ClientIdentity { return ClientIdentity{LogoURI: "https://acme.example.com/logo.png"} })
	assert.Equal(t, ClientName, provider.ClientIdentity().Name, "an unset name falls back to the default")
	provider.SetClientIdentity(nil)
	assert.Equal(t, ClientIdentity{Name: ClientName}, provider.ClientIdentity())
	assert.Equal(t, ClientIdentity{Name: ClientName}, (*OAuth2Provider)(nil).ClientIdentity())
}

// Client ID Metadata Document URLs: https, a non-root path without dot segments, no credentials or fragment.
func TestIsClientMetadataURL(t *testing.T) {
	for clientID, want := range map[string]bool{
		"https://app.example.com/oauth/client.json":    true,
		"HTTPS://app.example.com/oauth/client.json":    true, // URI schemes are case-insensitive
		"Https://app.example.com/oauth/client.json":    true,
		"HTTP://app.example.com/oauth/client.json":     false,
		"https://:443/oauth/client.json":               false, // a port is not a host
		"https://app.example.com/":                     false, // needs a path
		"https://app.example.com":                      false,
		"http://app.example.com/oauth/client.json":     false, // https only
		"https://user:pw@app.example.com/client.json":  false, // no credentials
		"https://app.example.com/client.json#fragment": false,
		"https://app.example.com/a/../client.json":     false, // no dot segments
		"https://app.example.com/a/./client.json":      false,
		"https://app.example.com/a/%2e%2e/client.json": false, // encoded dot segments too
		"https://app.example.com/oauth/client/":        true,  // a trailing slash is allowed
		"https://app.example.com/a//client.json":       true,
		"3f2b6c1e-dynamically-registered-client-id":    false,
		"": false,
	} {
		assert.Equal(t, want, IsClientMetadataURL(clientID), clientID)
	}
}

// An issuer with a path (a Keycloak realm, an Entra tenant) may serve its metadata only at the OpenID
// Connect path-appended URL; the root document names another issuer and is skipped.
func TestDiscoverOAuthMetadata_PathIssuerUsesPathAppendedOpenIDConfiguration(t *testing.T) {
	newDCRProvider(t) // sets the package logger
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/.well-known/oauth-protected-resource"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": server.URL + "/mcp", "authorization_servers": []string{server.URL + "/realms/acme"}})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": server.URL, "authorization_endpoint": server.URL + "/authorize", "token_endpoint": server.URL + "/token"})
	})
	mux.HandleFunc("/realms/acme/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 server.URL + "/realms/acme",
			"authorization_endpoint": server.URL + "/realms/acme/auth",
			"token_endpoint":         server.URL + "/realms/acme/token",
		})
	})
	server = httptest.NewServer(mux)
	t.Cleanup(server.Close)

	metadata, err := DiscoverOAuthMetadata(context.Background(), server.URL+"/mcp")
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/realms/acme", metadata.Issuer)
	assert.Equal(t, server.URL+"/realms/acme/token", metadata.TokenURL)
}

// RFC 8414 3.3: metadata naming another issuer than the one it was fetched for is not used.
func TestDiscoverOAuthMetadata_RejectsMetadataNamingAnotherIssuer(t *testing.T) {
	newDCRProvider(t) // sets the package logger
	for _, tc := range []struct {
		name    string
		issuer  func(base string) string
		wantErr bool
	}{
		{"identical", func(base string) string { return base }, false},
		{"another issuer", func(string) string { return "https://honest.example" }, true},
		{"trailing slash", func(base string) string { return base + "/" }, true},
		{"missing", func(string) string { return "" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var server *httptest.Server
			mux := http.NewServeMux()
			mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/.well-known/oauth-protected-resource"`)
				w.WriteHeader(http.StatusUnauthorized)
			})
			mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"authorization_servers": []string{server.URL}})
			})
			mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                 tc.issuer(server.URL),
					"authorization_endpoint": server.URL + "/authorize",
					"token_endpoint":         server.URL + "/token",

					"authorization_response_iss_parameter_supported": true,
				})
			})
			server = httptest.NewServer(mux)
			t.Cleanup(server.Close)

			metadata, err := DiscoverOAuthMetadata(context.Background(), server.URL+"/mcp")
			if tc.wantErr {
				require.ErrorIs(t, err, ErrIssuerMismatch)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, server.URL, metadata.Issuer)
			assert.True(t, metadata.IssParameterSupported)
		})
	}
}

// RFC 9207 2.4 as the MCP authorization spec tabulates it.
func TestCheckAuthorizationResponseIssuer(t *testing.T) {
	const expected = "https://auth.example.com"
	for _, tc := range []struct {
		name     string
		expected string
		required bool
		iss      string
		hasIss   bool
		wantErr  bool
	}{
		{"advertised, matching", expected, true, expected, true, false},
		{"advertised, another issuer", expected, true, "https://attacker.example", true, true},
		{"advertised, missing", expected, true, "", false, true},
		{"not advertised, matching", expected, false, expected, true, false},
		{"not advertised, another issuer", expected, false, "https://attacker.example", true, true},
		{"not advertised, missing", expected, false, "", false, false},
		{"no normalization", expected, false, expected + "/", true, true},
		{"empty iss", expected, false, "", true, true},
		{"no recorded issuer", "", true, "https://attacker.example", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkAuthorizationResponseIssuer(tc.expected, tc.required, tc.iss, tc.hasIss)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrAuthorizationResponseIssuer)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// callerValueKey stands in for a request-scoped value on the caller's context,
// such as a *fasthttp.RequestCtx user value.
type callerValueKey struct{}

// TestOAuthRequestsNeverReadCallerValuesWhileDialing pins that an outbound OAuth
// request hands net/http a context without the caller's values. net/http dials
// on a goroutine that can outlive the request and reads values from its context
// as it dials; a handler passes its *fasthttp.RequestCtx, whose user values are
// not safe for concurrent use, and keeps writing them once the call returns, so
// a dial that could still read them raced the handler (go test -race).
// Cancellation must still reach the request.
func TestOAuthRequestsNeverReadCallerValuesWhileDialing(t *testing.T) {
	if logger == nil {
		logger = bifrost.NewNoOpLogger()
		t.Cleanup(func() { logger = nil })
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	var dialed atomic.Int32
	var leaked atomic.Value
	prev := testDialContextOverride
	testDialContextOverride = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed.Add(1)
		if v := ctx.Value(callerValueKey{}); v != nil {
			leaked.Store(v)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(func() { testDialContextOverride = prev })

	ctx := context.WithValue(withRequirePublicTarget(context.Background(), false), callerValueKey{}, "request-scoped")
	_, _ = DiscoverOAuthMetadata(ctx, server.URL)
	require.Positive(t, dialed.Load(), "the request must have dialed")
	assert.Nil(t, leaked.Load(), "the dial must not read the caller's values")

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	before := dialed.Load()
	_, err := DiscoverOAuthMetadata(cancelled, server.URL)
	require.Error(t, err, "a cancelled caller must still stop the request")
	assert.Equal(t, before, dialed.Load(), "a cancelled request must not dial")
}

type warningCaptureLogger struct {
	schemas.Logger
	warnings []string
}

func (l *warningCaptureLogger) Warn(msg string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}

func TestOAuthTLS_ReuseIsolationAndDestinationPolicy(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	useProductionOAuthDialer(t, "127.0.0.1", "localhost")
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	config := &schemas.MCPClientConfig{TLSConfig: &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(ca)}}
	ctx := withMCPClient(context.Background(), config)
	for range 3 {
		resp, err := newOAuthDiscoveryHTTPClient(ctx, time.Second).Get(server.URL)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	assert.Equal(t, int32(1), connections.Load(), "OAuth calls with the same trust policy reuse a connection")
	_, err := newOAuthDiscoveryHTTPClient(withMCPClient(context.Background(), &schemas.MCPClientConfig{}), time.Second).Get(server.URL)
	require.ErrorContains(t, err, "certificate signed by unknown authority", "another client does not inherit this CA")

	strict := *config
	strict.RequirePublicTarget = true
	_, err = newOAuthDiscoveryHTTPClient(withMCPClient(context.Background(), &strict), time.Second).Get(server.URL)
	require.ErrorContains(t, err, "blocked connection to non-public address")
	_, err = newOAuthDiscoveryHTTPClient(ctx, time.Second).Get("https://169.254.169.254/")
	require.ErrorContains(t, err, "blocked connection to link-local address")

	invalid := &schemas.MCPClientConfig{TLSConfig: &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar("invalid")}}
	_, err = newOAuthDiscoveryHTTPClient(withMCPClient(context.Background(), invalid), time.Second).Get(server.URL)
	require.ErrorContains(t, err, "failed to parse MCP CA certificate PEM")

	// InsecureSkipVerify applies only to the MCP connection_string host (here 127.0.0.1),
	// logs a warning, and keeps full certificate verification for any other host (such as localhost / external IdP).
	prevLogger := logger
	capture := &warningCaptureLogger{Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)}
	SetLogger(capture)
	t.Cleanup(func() { SetLogger(prevLogger) })

	insecureNoHost := &schemas.MCPClientConfig{TLSConfig: &schemas.MCPTLSConfig{InsecureSkipVerify: true}}
	_, err = newOAuthDiscoveryHTTPClient(withMCPClient(context.Background(), insecureNoHost), time.Second).Get(server.URL)
	require.ErrorContains(t, err, "certificate signed by unknown authority", "without a connection_string host, insecure_skip_verify must not disable verification")

	insecure := &schemas.MCPClientConfig{
		ConnectionString: schemas.NewSecretVar(server.URL + "/mcp"),
		TLSConfig:        &schemas.MCPTLSConfig{InsecureSkipVerify: true},
	}
	insecureCtx := withMCPClient(context.Background(), insecure)
	resp, err := newOAuthDiscoveryHTTPClient(insecureCtx, time.Second).Get(server.URL)
	require.NoError(t, err)
	resp.Body.Close()
	require.Len(t, capture.warnings, 1, "skipping TLS verification logs once per OAuth context")
	assert.Contains(t, capture.warnings[0], "skipping TLS verification for 127.0.0.1")

	externalIdPURL := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	_, err = newOAuthDiscoveryHTTPClient(insecureCtx, time.Second).Get(externalIdPURL)
	require.ErrorContains(t, err, "tls: failed to verify certificate", "a different host must still have its certificate verified")

	mismatchedHost := &schemas.MCPClientConfig{
		ConnectionString: schemas.NewSecretVar("https://mcp.internal.example/mcp"),
		TLSConfig:        &schemas.MCPTLSConfig{InsecureSkipVerify: true},
	}
	_, err = newOAuthDiscoveryHTTPClient(withMCPClient(context.Background(), mismatchedHost), time.Second).Get(server.URL)
	require.ErrorContains(t, err, "certificate signed by unknown authority", "an external OAuth token host must not inherit insecure_skip_verify")

	SetPrivateTargetAllowlist(nil)
	_, err = newOAuthDiscoveryHTTPClient(ctx, time.Second).Get(server.URL)
	require.ErrorContains(t, err, "blocked connection to non-public address", "removal invalidates custom-CA keep-alive connections too")
}

func TestOAuthTLSTransports_BoundedAndReusePolicy(t *testing.T) {
	useProductionOAuthDialer(t)
	config := &schemas.MCPTLSConfig{InsecureSkipVerify: true}
	firstBase := newOAuthDiscoveryTransport((&net.Dialer{}).DialContext)
	secondBase := newOAuthDiscoveryTransport((&net.Dialer{}).DialContext)
	first := oauthTransportWithTLS(firstBase, config)
	second := oauthTransportWithTLS(secondBase, config)
	require.Same(t, first, oauthTransportWithTLS(firstBase, config), "touching first moves it ahead of second in the LRU")

	for range maxOAuthTLSTransports - 1 {
		oauthTransportWithTLS(newOAuthDiscoveryTransport((&net.Dialer{}).DialContext), config)
	}
	oauthTLSCache.Lock()
	count := len(oauthTLSCache.entries)
	oauthTLSCache.Unlock()
	assert.Equal(t, maxOAuthTLSTransports, count)
	assert.Same(t, first, oauthTransportWithTLS(firstBase, config), "recently used entry survives eviction")
	assert.NotSame(t, second, oauthTransportWithTLS(secondBase, config), "least-recently-used entry was evicted")

	// Invalid PEM parse errors are cached too so bad env.* CAs do not re-parse under lock on every call.
	badCfg := &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar("not-a-valid-pem")}
	badRT := oauthTransportWithTLS(firstBase, badCfg)
	_, isErrRT := badRT.(oauthTransportError)
	require.True(t, isErrRT)
	oauthTLSCache.Lock()
	_, cachedBad := oauthTLSCache.entries[oauthTLSCacheKey{base: firstBase, ca: "not-a-valid-pem"}]
	oauthTLSCache.Unlock()
	assert.True(t, cachedBad, "invalid PEM result must be cached")

	assert.Same(t, firstBase, oauthTransportWithTLS(firstBase, nil), "the common path needs no custom pool")
}

func BenchmarkOAuthDiscoveryHTTPClient(b *testing.B) {
	old := testDialContextOverride
	testDialContextOverride = nil
	b.Cleanup(func() { testDialContextOverride = old })
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_ = newOAuthDiscoveryHTTPClient(ctx, time.Second)
	}
}
