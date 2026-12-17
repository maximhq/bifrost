package oauth2

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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
		transport, ok := client.Transport.(*oauthTransport)
		require.True(t, ok)
		require.NotNil(t, transport.direct.DialContext)

		_, err := transport.direct.DialContext(context.Background(), "tcp", "127.0.0.1:80")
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

	transport, ok := newOAuthDiscoveryHTTPClient(ctx, time.Second).Transport.(*oauthTransport)
	require.True(t, ok)
	_, err = transport.direct.DialContext(context.Background(), "tcp", "169.254.169.254:80")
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

// TestNewOAuthDiscoveryTransportHonorsProxyEnvironment pins that OAuth
// requests still route through the environment proxy (the selector
// http.DefaultTransport carries, HTTPS_PROXY/HTTP_PROXY) when no global proxy
// applies to API traffic, with no factory registered and with the global proxy
// on for inference only: a proxy-only installation must keep discovery,
// registration and token exchange working.
func TestNewOAuthDiscoveryTransportHonorsProxyEnvironment(t *testing.T) {
	recorder := proxytest.NewHTTPRecorder(t, "env", "tcp4")
	useEnvironmentProxy(t, "http://127.0.0.1:"+recorder.Port())
	useProxiedTestResolver(t, proxiedTestResolver)

	for _, factory := range []*network.HTTPClientFactory{nil, network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:1", EnableForInference: true,
	}, nil)} {
		recorder.Reset()
		network.SetDefaultHTTPClientFactory(factory)
		resp, err := newOAuthDiscoveryHTTPClient(context.Background(), 2*time.Second).Get("http://auth.example.com/token")
		require.NoError(t, err, "the OAuth request must reach the environment proxy")
		resp.Body.Close()
		require.Equal(t, []proxytest.Hit{{Target: "auth.example.com:80"}}, recorder.Seen())
	}
	network.SetDefaultHTTPClientFactory(nil)
}

// useEnvironmentProxy makes raw the environment proxy for the rest of the
// test, through the selector http.DefaultTransport carries.
func useEnvironmentProxy(t *testing.T, raw string) {
	t.Helper()
	proxyURL, err := url.Parse(raw)
	require.NoError(t, err)
	defaultTransport := http.DefaultTransport.(*http.Transport)
	previous := defaultTransport.Proxy
	defaultTransport.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(func() { defaultTransport.Proxy = previous; network.SetDefaultHTTPClientFactory(nil) })
}

// useProxiedTestResolver answers the lookups that vet proxied destinations
// with resolver for the rest of the test.
func useProxiedTestResolver(t *testing.T, resolver network.IPLookuper) {
	t.Helper()
	previous := proxiedDestinationResolver
	proxiedDestinationResolver = resolver
	t.Cleanup(func() { proxiedDestinationResolver = previous })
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

// fakeResolver answers LookupIP from a fixed table; a host it does not know
// fails the way an unresolvable name does.
type fakeResolver map[string][]net.IP

// LookupIP returns the table's addresses for host, or a not-found DNS error.
func (r fakeResolver) LookupIP(_ context.Context, _, host string) ([]net.IP, error) {
	if ips, ok := r[host]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// proxiedTestResolver maps the hostnames the proxied-destination tests use.
var proxiedTestResolver = fakeResolver{
	"auth.example.com":      {net.ParseIP("203.0.113.7")},
	"private.example.com":   {net.ParseIP("10.0.0.5")},
	"loopback.example.com":  {net.ParseIP("127.0.0.1")},
	"mixed.example.com":     {net.ParseIP("203.0.113.7"), net.ParseIP("10.0.0.5")},
	"metadata.example.com":  {net.ParseIP("169.254.169.254")},
	"xn--bcher-kva.example": {net.ParseIP("203.0.113.8")}, // bücher.example
	"xn--priv-epa.example":  {net.ParseIP("10.0.0.6")},    // privé.example
}

// newProxiedTestRequest builds a GET request for raw, failing the test on a bad URL.
func newProxiedTestRequest(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	require.NoError(t, err)
	return req
}

// errReachedProxy marks a test request that passed every check and reached the
// dial of its proxy.
var errReachedProxy = errors.New("reached the proxy dial")

// proxiedVerdict sends a request for raw through an oauthTransport that routes
// everything to a proxy and vets it with check. It returns nil when the request
// passed the check and reached the proxy dial, else the transport's error. A
// direct dial fails the test.
func proxiedVerdict(t *testing.T, check proxiedDestinationCheck, raw string) error {
	t.Helper()
	proxy, _ := url.Parse("http://proxy.internal:3128")
	direct := func(context.Context, string, string) (net.Conn, error) {
		t.Errorf("%s: a proxied request must never be dialed directly", raw)
		return nil, errors.New("direct dial")
	}
	viaDial := func(context.Context, string, string) (net.Conn, error) { return nil, errReachedProxy }
	transport := newOAuthTransport(func(*http.Request) (network.ProxyRoute, error) { return network.ProxyRoute{URL: proxy}, nil }, direct, viaDial, check)
	_, err := transport.RoundTrip(newProxiedTestRequest(t, raw))
	if errors.Is(err, errReachedProxy) {
		return nil
	}
	require.Error(t, err, raw)
	return err
}

// TestStrictProxiedDestinationGuardsDestination pins the public-only policy applied
// when a proxy is chosen: a public IP literal, or a hostname that resolves
// locally to public addresses only, goes through the proxy; a private,
// loopback or link-local IP literal, a hostname resolving to any non-public
// address, and a hostname the local resolver cannot answer are refused before
// the proxy could forward to them; with no proxy chosen the check does not run
// and the dial-time guard remains the only check.
func TestStrictProxiedDestinationGuardsDestination(t *testing.T) {
	check := strictProxiedDestination(proxiedTestResolver)
	// An internationalized name gets the decision of its ASCII form, in either spelling.
	for _, raw := range []string{"https://203.0.113.5/.well-known/oauth-authorization-server", "https://auth.example.com/token", "https://bücher.example/token", "https://xn--bcher-kva.example/token"} {
		require.NoError(t, proxiedVerdict(t, check, raw), raw)
	}

	for _, tc := range []struct{ raw, reason string }{
		{"http://127.0.0.1:8080/token", "non-public address"},
		{"http://10.0.0.5/register", "non-public address"},
		{"http://169.254.169.254/latest/meta-data/", "non-public address"},
		{"https://private.example.com/token", "non-public address 10.0.0.5"},
		{"https://loopback.example.com/register", "non-public address 127.0.0.1"},
		{"https://mixed.example.com/token", "non-public address 10.0.0.5"},
		{"https://unresolved.example.com/token", "DNS lookup failed"},
		{"https://privé.example/token", "non-public address 10.0.0.6 (host xn--priv-epa.example)"},
		{"https://xn--priv-epa.example/token", "non-public address 10.0.0.6 (host xn--priv-epa.example)"},
	} {
		err := proxiedVerdict(t, check, tc.raw)
		require.Error(t, err, tc.raw)
		require.ErrorIs(t, err, ErrProxiedDestinationBlocked, tc.raw)
		require.NotErrorIs(t, err, ErrProxiedLookupUnavailable, tc.raw)
		require.Contains(t, err.Error(), "blocked proxied connection: ", tc.raw)
		require.Contains(t, err.Error(), tc.reason, tc.raw)
	}

	var directDials atomic.Int32
	direct := func(context.Context, string, string) (net.Conn, error) {
		directDials.Add(1)
		return nil, errors.New("direct dial")
	}
	unchecked := func(context.Context, string) error {
		t.Error("with no proxy chosen the proxied check must not run")
		return nil
	}
	transport := newOAuthTransport(func(*http.Request) (network.ProxyRoute, error) { return network.ProxyRoute{}, nil }, direct, direct, unchecked)
	_, err := transport.RoundTrip(newProxiedTestRequest(t, "https://private.example.com/token"))
	require.Error(t, err)
	require.EqualValues(t, 1, directDials.Load(), "with no proxy the dial-time guard remains the only check")
}

// TestAllowlistedProxiedDestinationGuardsDestination pins the allowlisted
// policy applied when a proxy is chosen: a public destination goes through;
// a private IP literal, or a hostname resolving to a private address, goes
// through only when the allowlist permits that address or hostname; a
// link-local or metadata address is refused even behind an allowlisted
// hostname; a hostname the local resolver cannot answer is left to the proxy
// (a proxy-only egress deployment resolves names there).
func TestAllowlistedProxiedDestinationGuardsDestination(t *testing.T) {
	var al *network.Allowlist
	check := allowlistedProxiedDestination(proxiedTestResolver, func() *network.Allowlist { return al })
	passes := func(raw string) {
		t.Helper()
		require.NoError(t, proxiedVerdict(t, check, raw), raw)
	}
	refused := func(raw, reason string) {
		t.Helper()
		err := proxiedVerdict(t, check, raw)
		require.Error(t, err, raw)
		require.Contains(t, err.Error(), "blocked proxied connection", raw)
		require.Contains(t, err.Error(), reason, raw)
	}

	passes("https://203.0.113.5/token")
	passes("https://auth.example.com/token")
	passes("https://chaos.proxy.test/token")
	refused("http://127.0.0.1:8080/token", "non-public address")
	refused("https://private.example.com/token", "non-public address 10.0.0.5")
	refused("https://mixed.example.com/token", "non-public address 10.0.0.5")
	refused("https://metadata.example.com/token", "link-local")

	var err error
	al, err = network.ValidatePrivateTargetAllowlist([]string{"127.0.0.1", "10.0.0.5"})
	require.NoError(t, err)
	passes("http://127.0.0.1:8080/token")
	passes("https://private.example.com/token")
	passes("https://mixed.example.com/token")
	refused("http://10.0.0.6/register", "non-public address")
	refused("http://169.254.169.254/latest/meta-data/", "link-local")

	al, err = network.ValidatePrivateTargetAllowlist([]string{"private.example.com", "metadata.example.com"})
	require.NoError(t, err)
	passes("https://private.example.com/token")
	refused("https://loopback.example.com/token", "non-public address 127.0.0.1")
	refused("https://metadata.example.com/token", "link-local")
}

// TestOAuthTransportKeepsItsProxyDecisionWhenTheProxyChanges pins that a
// proxied OAuth request is sent under the one proxy decision made for it: the
// global proxy withdrawn after the decision and before the dial neither sends
// the request direct nor lets it skip the destination check, and the proxied
// side refuses a request that carries no decision instead of dialing its
// destination itself.
func TestOAuthTransportKeepsItsProxyDecisionWhenTheProxyChanges(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	factory := network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil)
	network.SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	var directDials, checks atomic.Int32
	direct := func(context.Context, string, string) (net.Conn, error) {
		directDials.Add(1)
		return nil, errors.New("direct dial")
	}
	check := func(ctx context.Context, host string) error {
		checks.Add(1)
		// The global proxy is withdrawn between the proxy decision and the dial.
		factory.UpdateProxyConfig(&network.GlobalProxyConfig{})
		return strictProxiedDestination(proxiedTestResolver)(ctx, host)
	}
	transport := newOAuthTransport(defaultOAuthRoute, direct, network.PrivateNetworkDialContext(2*time.Second), check)
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	resp, err := client.Get("http://auth.example.com/token")
	require.NoError(t, err, "the request must go through the proxy it was routed to")
	resp.Body.Close()
	require.EqualValues(t, 1, proxied.Load())
	require.EqualValues(t, 1, checks.Load())
	require.Zero(t, directDials.Load(), "a proxied request must never be dialed directly")

	// The proxied side has no route of its own to fall back on.
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	via := transport.proxied(network.ProxyRoute{URL: proxyURL}).transport
	_, err = via.RoundTrip(newProxiedTestRequest(t, "http://192.168.1.10:8080/token"))
	require.ErrorIs(t, err, errNoProxyRoute)
	require.EqualValues(t, 1, proxied.Load(), "a request without a decision must not reach the proxy or its destination")
	require.Zero(t, directDials.Load())
}

// TestOAuthTransportReachesAnHTTPSProxyWithTheProxyDialer pins the hop to an
// https global proxy: it is dialed with the same proxy dialer as an http or
// socks5 proxy, asked for the proxy's address only, over TLS verified with the
// proxy CA, and the destination is never dialed. A plain http target is sent in
// absolute form; an https target is tunnelled with CONNECT. A proxy address the
// production proxy dialer refuses (link-local) is never contacted.
func TestOAuthTransportReachesAnHTTPSProxyWithTheProxyDialer(t *testing.T) {
	recorder := proxytest.NewHTTPSRecorder(t, "https-proxy")
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "https://127.0.0.1:" + recorder.Port(), EnableForAPI: true, CACertPEM: recorder.CAPEM,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	direct := func(context.Context, string, string) (net.Conn, error) {
		t.Error("a request routed to the proxy must never be dialed directly")
		return nil, errors.New("direct dial")
	}
	var mu sync.Mutex
	var dialed []string
	viaDial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	transport := newOAuthTransport(defaultOAuthRoute, direct, viaDial, strictProxiedDestination(proxiedTestResolver))
	resp, err := (&http.Client{Transport: transport, Timeout: 3 * time.Second}).Get("http://auth.example.com/token")
	require.NoError(t, err, "the request must go through the https proxy")
	resp.Body.Close()
	require.Equal(t, []string{"127.0.0.1:" + recorder.Port()}, dialed, "the proxy dialer is asked for the proxy only")
	require.Equal(t, []proxytest.Hit{{Target: "auth.example.com:80"}}, recorder.Seen())

	// The recorder answers a tunnel in plain http, so the TLS to the target fails; the CONNECT is what counts.
	recorder.Reset()
	dialed = nil
	if resp, err := (&http.Client{Transport: transport, Timeout: 3 * time.Second}).Get("https://auth.example.com/token"); err == nil {
		resp.Body.Close()
	}
	require.Equal(t, []string{"127.0.0.1:" + recorder.Port()}, dialed, "the proxy dialer is asked for the proxy only")
	require.Equal(t, []proxytest.Hit{{Target: "auth.example.com:443"}}, recorder.Seen(), "an https target is tunnelled")

	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "https://169.254.169.254:443", EnableForAPI: true,
	}, nil))
	guarded := newOAuthTransport(defaultOAuthRoute, direct, network.PrivateNetworkDialContext(time.Second), strictProxiedDestination(proxiedTestResolver))
	_, err = (&http.Client{Transport: guarded, Timeout: 3 * time.Second}).Get("https://auth.example.com/token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to link-local address", "an https proxy on a link-local address is refused like any other proxy")
}

// TestOAuthSendsPlainHTTPToAnHTTPSProxyInAbsoluteForm pins how a plain http
// OAuth endpoint is reached through an https global proxy that forwards http
// requests and refuses CONNECT: the request goes to the proxy in absolute form
// over a TLS connection verified with the proxy CA and opened by the proxy
// dialer, never as a tunnel and never directly. Discovery GETs and the
// registration and token POSTs all get through.
func TestOAuthSendsPlainHTTPToAnHTTPSProxyInAbsoluteForm(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.String())
		mu.Unlock()
		if r.Method == http.MethodConnect {
			http.Error(w, "CONNECT refused", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "forwarded")
	}))
	defer proxy.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}))
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true, CACertPEM: caPEM,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	direct := func(context.Context, string, string) (net.Conn, error) {
		t.Error("a request routed to the proxy must never be dialed directly")
		return nil, errors.New("direct dial")
	}
	var dialed atomic.Int32
	viaDial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dialed.Add(1)
		require.Equal(t, proxy.Listener.Addr().String(), addr, "the proxy dialer is asked for the proxy only")
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	transport := newOAuthTransport(defaultOAuthRoute, direct, viaDial, strictProxiedDestination(proxiedTestResolver))
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	send := func(method, raw string) {
		t.Helper()
		req, err := http.NewRequest(method, raw, strings.NewReader("grant_type=authorization_code"))
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err, "%s %s through an https proxy that refuses CONNECT", method, raw)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "forwarded", string(body))
	}
	send(http.MethodGet, "http://auth.example.com/.well-known/oauth-authorization-server")
	send(http.MethodPost, "http://auth.example.com/register")
	send(http.MethodPost, "http://auth.example.com/token")
	require.Equal(t, []string{
		"GET http://auth.example.com/.well-known/oauth-authorization-server",
		"POST http://auth.example.com/register",
		"POST http://auth.example.com/token",
	}, seen, "each request reached the proxy in absolute form, none as CONNECT")
	require.Positive(t, dialed.Load())
}

// TestOAuthTransportFollowsGlobalProxyChanges pins the proxied transport across
// a change of the global proxy: the next request goes through the new proxy on a
// new transport, and the old transport's pooled connection to the old proxy is
// closed rather than kept.
func TestOAuthTransportFollowsGlobalProxyChanges(t *testing.T) {
	type proxyServer struct {
		server       *httptest.Server
		hits, closed atomic.Int32
	}
	start := func() *proxyServer {
		p := &proxyServer{}
		p.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		p.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				p.closed.Add(1)
			}
		}
		p.server.Start()
		t.Cleanup(p.server.Close)
		return p
	}
	first, second := start(), start()
	factory := network.NewHTTPClientFactory(&network.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: first.server.URL, EnableForAPI: true}, nil)
	network.SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })
	direct := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("direct dial") }
	transport := newOAuthTransport(defaultOAuthRoute, direct, (&net.Dialer{}).DialContext, strictProxiedDestination(proxiedTestResolver))
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	get := func() {
		t.Helper()
		resp, err := client.Get("http://auth.example.com/token")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close() // the connection to the proxy goes back to the pool
	}

	get()
	require.EqualValues(t, 1, first.hits.Load())
	before := transport.via
	factory.UpdateProxyConfig(&network.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: second.server.URL, EnableForAPI: true})
	get()
	require.EqualValues(t, 1, second.hits.Load(), "the next request goes through the new proxy")
	require.EqualValues(t, 1, first.hits.Load())
	require.NotSame(t, before, transport.via, "a new config gets a new proxied transport")
	require.Eventually(t, func() bool { return first.closed.Load() == 1 }, 2*time.Second, 10*time.Millisecond,
		"the old proxy's pooled connection must be closed")
}

// TestOAuthRetiredTransportPoolsNoConnection pins the retirement of a replaced
// proxied transport: two requests that selected the transport for proxy A, then
// waited while another request replaced it with proxy B's, still get usable
// responses through A, and each of A's connections closes as soon as its
// response is done, while the other request is still in flight, instead of
// idling in the retired pool.
func TestOAuthRetiredTransportPoolsNoConnection(t *testing.T) {
	var closedA atomic.Int32
	proxyA := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "through A")
	}))
	proxyA.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closedA.Add(1)
		}
	}
	proxyA.Start()
	defer proxyA.Close()
	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer proxyB.Close()
	factory := network.NewHTTPClientFactory(&network.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxyA.URL, EnableForAPI: true}, nil)
	network.SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	// The first two requests wait after selecting their transport, each until its gate opens.
	gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
	selected := make(chan struct{}, len(gates))
	var calls atomic.Int32
	proxiedSelected = func() {
		if n := int(calls.Add(1)) - 1; n < len(gates) {
			selected <- struct{}{}
			<-gates[n]
		}
	}
	t.Cleanup(func() { proxiedSelected = nil })
	direct := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("direct dial") }
	transport := newOAuthTransport(defaultOAuthRoute, direct, (&net.Dialer{}).DialContext, strictProxiedDestination(proxiedTestResolver))
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}

	type result struct {
		body string
		err  error
	}
	results := make(chan result, len(gates))
	for range gates {
		go func() {
			resp, err := client.Get("http://auth.example.com/token")
			if err != nil {
				results <- result{err: err}
				return
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			results <- result{body: string(body), err: err}
		}()
	}
	for range gates { // both requests hold A's transport and have not started their RoundTrip
		select {
		case <-selected:
		case got := <-results:
			t.Fatalf("a request finished before selecting its transport: body=%q err=%v", got.body, got.err)
		case <-time.After(5 * time.Second):
			t.Fatal("a request never selected its transport")
		}
	}

	factory.UpdateProxyConfig(&network.GlobalProxyConfig{Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxyB.URL, EnableForAPI: true})
	resp, err := client.Get("http://auth.example.com/token")
	require.NoError(t, err)
	resp.Body.Close()

	for n := range gates {
		close(gates[n])
		var got result
		select {
		case got = <-results:
		case <-time.After(5 * time.Second):
			t.Fatal("a request dispatched before the switch never completed")
		}
		require.NoError(t, got.err, "a request dispatched before the switch completes through A")
		require.Equal(t, "through A", got.body)
		require.Eventually(t, func() bool { return closedA.Load() == int32(n+1) }, time.Second, 10*time.Millisecond,
			"A's connection must close once its response is done, not idle in the retired pool")
	}
}

// TestOAuthProxiedTransportRefusesARouteForAnotherConfig pins that the proxied
// transport built for one global proxy config takes neither its proxy nor its
// connection from a route made under another config.
func TestOAuthProxiedTransportRefusesARouteForAnotherConfig(t *testing.T) {
	proxyURL, err := url.Parse("http://proxy.internal:3128")
	require.NoError(t, err)
	reached := func(context.Context, string, string) (net.Conn, error) { return nil, errReachedProxy }
	transport := newOAuthTransport(nil, reached, reached, nil)
	built, other := &network.GlobalProxyConfig{URL: proxyURL.String()}, &network.GlobalProxyConfig{URL: proxyURL.String()}
	via := transport.proxied(network.ProxyRoute{URL: proxyURL, Global: built}).transport
	foreign := network.ProxyRoute{URL: proxyURL, Global: other}

	req := newProxiedTestRequest(t, "http://auth.example.com/token")
	_, err = via.RoundTrip(req.WithContext(context.WithValue(req.Context(), oauthRouteKey{}, foreign)))
	require.ErrorIs(t, err, errNoProxyRoute)
	_, err = via.DialContext(context.WithValue(context.Background(), oauthRouteKey{}, foreign), "tcp", "proxy.internal:3128")
	require.ErrorIs(t, err, errNoProxyRoute)
	_, err = via.DialContext(context.WithValue(context.Background(), oauthRouteKey{}, network.ProxyRoute{URL: proxyURL, Global: built}), "tcp", "proxy.internal:3128")
	require.ErrorIs(t, err, errReachedProxy, "the route it was built for is dialed")

	otherProxy, err := url.Parse("https://other-proxy.internal:443")
	require.NoError(t, err)
	_, err = via.DialContext(context.WithValue(context.Background(), oauthRouteKey{}, network.ProxyRoute{URL: otherProxy, Global: built}), "tcp", "auth.example.com:443")
	require.ErrorIs(t, err, errNoProxyRoute, "a route naming another proxy under the same config is refused")
}

// TestOAuthTransportNeverReusesATunnelThroughAnotherHTTPSProxy pins that a
// tunnel opened through one https proxy serves only requests routed to that
// proxy: with a tunnel through proxy A to an https destination still open in
// the pool, a request to the same destination routed to proxy B opens a tunnel
// through B.
func TestOAuthTransportNeverReusesATunnelThroughAnotherHTTPSProxy(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	targetRoots := x509.NewCertPool()
	targetRoots.AddCert(target.Certificate())
	proxyA, tunnelsA := tlsTunnelProxy(t, target.Listener.Addr().String())
	proxyB, tunnelsB := tlsTunnelProxy(t, target.Listener.Addr().String())
	urlA, err := url.Parse(proxyA.URL)
	require.NoError(t, err)
	urlB, err := url.Parse(proxyB.URL)
	require.NoError(t, err)
	// One config for both routes, as when an application's per-request selector
	// picks the proxy; skip_tls_verify covers only the hop to the test proxies.
	config := &network.GlobalProxyConfig{SkipTLSVerify: true}
	selected := urlA
	route := func(*http.Request) (network.ProxyRoute, error) {
		return network.ProxyRoute{URL: selected, Global: config, Roots: targetRoots}, nil
	}
	direct := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("direct dial") }
	transport := newOAuthTransport(route, direct, (&net.Dialer{}).DialContext, strictProxiedDestination(fakeResolver{"example.com": {net.ParseIP("203.0.113.9")}}))
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	get := func() {
		t.Helper()
		resp, err := client.Get("https://example.com/token")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close() // the tunnel goes back to the pool, still open
	}

	get()
	get()
	require.EqualValues(t, 1, tunnelsA.Load(), "requests routed to the same proxy reuse its tunnel")
	selected = urlB
	get()
	require.EqualValues(t, 1, tunnelsB.Load(), "a request routed to proxy B must open a tunnel through B")
	require.EqualValues(t, 1, tunnelsA.Load(), "proxy A's pooled tunnel must not carry it")
}

// tlsTunnelProxy is tunnelProxy behind TLS: an https proxy whose tunnels stay
// open across requests.
func tlsTunnelProxy(t *testing.T, target string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	plain, tunnels := tunnelProxy(t, target)
	server := httptest.NewUnstartedServer(plain.Config.Handler)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, tunnels
}

// tunnelProxy starts an HTTP proxy that answers every CONNECT with a tunnel to
// target, whatever host the CONNECT names, and counts the tunnels it opens.
func tunnelProxy(t *testing.T, target string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var tunnels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunnels.Add(1)
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(upstream, buffered); upstream.Close() }()
		_, _ = io.Copy(conn, upstream)
		conn.Close()
	}))
	t.Cleanup(server.Close)
	return server, &tunnels
}

// TestOAuthTrustsTheGlobalProxyCAOnlyOnTheGlobalProxyRoute pins the scope of
// the global proxy's ca_cert_pem: a target re-signed with it verifies on a
// request sent through the global proxy, and the same target fails
// verification on a request sent through the environment proxy or directly.
func TestOAuthTrustsTheGlobalProxyCAOnlyOnTheGlobalProxyRoute(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw}))
	proxy, tunnels := tunnelProxy(t, target.Listener.Addr().String())
	useProxiedTestResolver(t, fakeResolver{"example.com": {net.ParseIP("203.0.113.9")}})
	useEnvironmentProxy(t, proxy.URL)
	get := func(raw string) error {
		resp, err := newOAuthDiscoveryHTTPClient(context.Background(), 3*time.Second).Get(raw)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true, CACertPEM: caPEM,
	}, nil))
	require.NoError(t, get("https://example.com/token"), "a target signed with the global proxy CA verifies through that proxy")
	require.EqualValues(t, 1, tunnels.Load())

	// Loopback is never proxied: the same target and CA, reached directly.
	err := get(target.URL + "/token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "certificate signed by unknown authority", "a direct request gains no trust from the global proxy CA")

	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForInference: true, CACertPEM: caPEM,
	}, nil))
	err = get("https://example.com/token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "certificate signed by unknown authority", "an environment proxy request gains no trust from the global proxy CA")
	require.EqualValues(t, 2, tunnels.Load(), "the environment proxy was used")
}

// TestOAuthProxiedRedirectToAPrivateNameIsRefused pins that a redirect on the
// proxied path is vetted like the first hop: a discovery GET redirected to a
// name that resolves to a private address is refused before the proxy sees it.
func TestOAuthProxiedRedirectToAPrivateNameIsRefused(t *testing.T) {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "http://private.example.com/token", http.StatusFound)
	}))
	defer proxy.Close()
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })
	useProxiedTestResolver(t, proxiedTestResolver)

	_, err := newOAuthDiscoveryHTTPClient(context.Background(), 2*time.Second).Get("http://auth.example.com/.well-known/oauth-authorization-server")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked proxied connection: blocked connection to non-public address 10.0.0.5 (host private.example.com)")
	require.EqualValues(t, 1, hits.Load(), "only the first hop reached the proxy")
}

// blockingResolver never answers: each lookup waits for its context to end.
type blockingResolver struct{}

// LookupIP blocks until ctx ends and returns its error.
func (blockingResolver) LookupIP(ctx context.Context, _, _ string) ([]net.IP, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestProxiedLookupThatNeverAnswersCountsAsUnresolved pins the bound on the
// local lookup that vets a proxied destination: it is well under the OAuth
// requests' budgets, and a lookup that runs out of time counts as unresolved,
// so an authenticated admin's client still reaches the proxy within the
// request's deadline. A public-only client is held back without waiting for
// the request's deadline, with ErrProxiedLookupUnavailable rather than a policy
// refusal, as it is for a temporary DNS failure; a name that does not exist
// stays a refusal (TestStrictProxiedDestinationGuardsDestination).
func TestProxiedLookupThatNeverAnswersCountsAsUnresolved(t *testing.T) {
	require.LessOrEqual(t, proxiedLookupTimeout, 3*time.Second, "the lookup leaves most of a 10s request to the proxy")
	previous := proxiedLookupTimeout
	proxiedLookupTimeout = 200 * time.Millisecond
	t.Cleanup(func() { proxiedLookupTimeout = previous })
	recorder := proxytest.NewHTTPRecorder(t, "slow-dns", "tcp4")
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + recorder.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })
	useProxiedTestResolver(t, blockingResolver{})

	resp, err := newOAuthDiscoveryHTTPClient(withRequirePublicTarget(context.Background(), false), time.Second).Get("http://slow.example.com/token")
	require.NoError(t, err, "an unanswered lookup leaves the name to the proxy for an admin's client")
	resp.Body.Close()
	require.Equal(t, []proxytest.Hit{{Target: "slow.example.com:80"}}, recorder.Seen())

	recorder.Reset()
	began := time.Now()
	_, err = newOAuthDiscoveryHTTPClient(withRequirePublicTarget(context.Background(), true), time.Second).Get("http://slow.example.com/token")
	require.ErrorIs(t, err, ErrProxiedLookupUnavailable)
	require.NotErrorIs(t, err, ErrProxiedDestinationBlocked, "a lookup outage is not a policy refusal")
	require.Less(t, time.Since(began), 900*time.Millisecond, "held back once the lookup's own bound ends")
	require.Empty(t, recorder.Seen())

	useProxiedTestResolver(t, temporaryFailureResolver{})
	_, err = newOAuthDiscoveryHTTPClient(withRequirePublicTarget(context.Background(), true), time.Second).Get("http://slow.example.com/token")
	require.ErrorIs(t, err, ErrProxiedLookupUnavailable, "a temporary DNS failure is held back the same way")
	require.NotErrorIs(t, err, ErrProxiedDestinationBlocked)
	require.Empty(t, recorder.Seen())
}

// TestInitiateOAuthFlowKeepsRetryGuidanceForALookupOutage pins how a proxied
// discovery request held back before the proxy reaches the bootstrap caller: a
// local lookup outage stays ErrProxiedLookupUnavailable, with the retry message
// and not ErrOAuthDiscoveryFailed's request to enter the endpoints by hand,
// while a destination refused by policy stays a discovery failure the caller
// fixes by changing the request.
func TestInitiateOAuthFlowKeepsRetryGuidanceForALookupOutage(t *testing.T) {
	recorder := proxytest.NewHTTPRecorder(t, "bootstrap", "tcp4")
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + recorder.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })
	provider, _ := newDCRProvider(t)
	initiate := func(serverURL string) error {
		t.Helper()
		_, err := provider.InitiateOAuthFlow(context.Background(), &schemas.OAuth2Config{
			ServerURL: serverURL, RedirectURI: "https://bifrost.example.com/api/oauth/callback", RequirePublicTarget: true,
		})
		require.Error(t, err)
		return err
	}

	useProxiedTestResolver(t, temporaryFailureResolver{})
	err := initiate("http://auth.example.com/mcp")
	require.ErrorIs(t, err, ErrProxiedLookupUnavailable)
	require.NotErrorIs(t, err, ErrOAuthDiscoveryFailed, "a lookup outage is not a discovery the caller replaces by hand")
	require.Contains(t, err.Error(), "try again later")
	require.NotContains(t, err.Error(), "manually")

	useProxiedTestResolver(t, proxiedTestResolver)
	err = initiate("http://private.example.com/mcp")
	require.ErrorIs(t, err, ErrOAuthDiscoveryFailed)
	require.ErrorIs(t, err, ErrProxiedDestinationBlocked)
	require.NotErrorIs(t, err, ErrProxiedLookupUnavailable)
	require.Empty(t, recorder.Seen(), "neither request reached the proxy")
}

// temporaryFailureResolver answers every lookup with a temporary DNS failure.
type temporaryFailureResolver struct{}

// LookupIP fails temporarily.
func (temporaryFailureResolver) LookupIP(_ context.Context, _, host string) ([]net.IP, error) {
	return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
}

// TestNewOAuthDiscoveryTransportDialsConfiguredProxyOnPrivateAddress pins the
// proxy-only deployment shape: an operator-configured proxy on a private or
// loopback address must be dialable, while the destination is never dialed
// directly and a non-proxy private address stays blocked. The production
// guarded dialers are used, so TestMain's override is cleared for this test.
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

	useProxy := true
	decide := func(*http.Request) (network.ProxyRoute, error) {
		if useProxy {
			return network.ProxyRoute{URL: proxyURL}, nil
		}
		return network.ProxyRoute{}, nil
	}
	transport := newOAuthTransport(decide, network.SSRFSafeDialContext(2*time.Second), network.PrivateNetworkDialContext(2*time.Second), strictProxiedDestination(proxiedTestResolver))
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	// TEST-NET-3 is never routable; the only way these succeed is through the proxy.
	for _, raw := range []string{"http://203.0.113.5/.well-known/oauth-authorization-server", "http://auth.example.com/token"} {
		resp, err := client.Get(raw)
		require.NoError(t, err, "a configured proxy on a private address must be dialable")
		resp.Body.Close()
	}
	require.Equal(t, []string{"203.0.113.5", "auth.example.com"}, proxied)

	// A hostname resolving to a private address never reaches the proxy.
	_, err = client.Get("http://private.example.com/token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked proxied connection")
	require.Len(t, proxied, 2)

	// With no proxy chosen, a private destination is refused at dial time,
	// the proxy's own address included.
	useProxy = false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a private destination must never be dialed directly")
	}))
	defer other.Close()
	for _, raw := range []string{other.URL, proxy.URL} {
		_, err = client.Get(raw)
		require.Error(t, err, raw)
		require.Contains(t, err.Error(), "blocked connection to non-public address", raw)
	}
	require.Len(t, proxied, 2)
}

// TestOAuthClientNeverDialsTheProxyAddressDirectly pins that being the
// configured proxy is no exemption for a request the proxy decision sends
// direct: a public-only OAuth request to the global proxy's own loopback
// address (loopback is never proxied) is refused by the destination dialer
// instead of being dialed because the address matches the proxy's.
func TestOAuthClientNeverDialsTheProxyAddressDirectly(t *testing.T) {
	useProductionOAuthDialer(t)
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	for _, ctx := range []context.Context{context.Background(), withRequirePublicTarget(context.Background(), false)} {
		_, err := newOAuthDiscoveryHTTPClient(ctx, 2*time.Second).Get(proxy.URL + "/token")
		require.Error(t, err, "a direct request to the proxy's address must be refused")
		require.Contains(t, err.Error(), "blocked connection to non-public address")
	}
	require.Zero(t, hits.Load(), "the proxy address must never be dialed as a destination")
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
	// An admin-registered client's policy: the test name does not resolve
	// locally, so the proxy resolves it, as in a proxy-only deployment.
	_, _ = DiscoverOAuthMetadata(withRequirePublicTarget(ctx, false), "https://mcp.bifrost.test/mcp")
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
	firstBase := newOAuthDiscoveryTransport((&net.Dialer{}).DialContext, liveResolver{})
	secondBase := newOAuthDiscoveryTransport((&net.Dialer{}).DialContext, liveResolver{})
	first := oauthTransportWithTLS(firstBase, config)
	second := oauthTransportWithTLS(secondBase, config)
	require.Same(t, first, oauthTransportWithTLS(firstBase, config), "touching first moves it ahead of second in the LRU")

	for range maxOAuthTLSTransports - 1 {
		oauthTransportWithTLS(newOAuthDiscoveryTransport((&net.Dialer{}).DialContext, liveResolver{}), config)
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
