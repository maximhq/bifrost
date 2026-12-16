package utils

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// httpExitPool is a pool whose exits are HTTP proxies at the given recorders.
func httpExitPool(strategy schemas.PoolStrategy, recorders ...*proxytest.Recorder) *schemas.ProxyConfig {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: strategy}
	for _, r := range recorders {
		pool.Exits = append(pool.Exits, schemas.PoolExit{
			Type: schemas.HTTPProxy,
			URL:  schemas.NewSecretVar("http://127.0.0.1:" + r.Port()),
		})
	}
	return pool
}

// poolClient is the fasthttp client an inference provider builds for a pool.
func poolClient(pool *schemas.ProxyConfig) *fasthttp.Client {
	client := &fasthttp.Client{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	client = ConfigureProxy(client, pool, testLogger{})
	return ConfigureDialer(client, false)
}

// doPoolRequest sends one GET to url on client, bound to ctx as a provider request is.
func doPoolRequest(ctx context.Context, client *fasthttp.Client, url string) error {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI(url)
	unbind := bindRequestContext(req, ctx)
	defer unbind()
	if err := client.Do(req, resp); err != nil {
		return err
	}
	if resp.StatusCode() != fasthttp.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode())
	}
	return nil
}

func hitCounts(recorders []*proxytest.Recorder) []int {
	counts := make([]int, len(recorders))
	for i, r := range recorders {
		counts[i] = len(r.Seen())
	}
	return counts
}

// exitGrown returns the exit whose count went up between before and after, or -1.
func exitGrown(before, after []int) int {
	grown := -1
	for i := range after {
		if after[i] > before[i] {
			if grown != -1 {
				return -1
			}
			grown = i
		}
	}
	return grown
}

func TestPoolRoundRobinCyclesThroughExits(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
		proxytest.NewHTTPRecorder(t, "c", "tcp4"),
	}
	client := poolClient(httpExitPool(schemas.PoolRoundRobin, exits...))

	var order []int
	for range 6 {
		before := hitCounts(exits)
		if err := doPoolRequest(t.Context(), client, "http://pool-target.example/resource"); err != nil {
			t.Fatalf("request through pool: %v", err)
		}
		order = append(order, exitGrown(before, hitCounts(exits)))
	}

	// The rotation visits every exit once per cycle, whichever exit it starts from.
	if order[0] == order[1] || order[1] == order[2] || order[0] == order[2] {
		t.Fatalf("first three requests reused an exit: %v", order)
	}
	for i := range 3 {
		if order[i] != order[i+3] {
			t.Fatalf("rotation does not repeat every three requests: %v", order)
		}
	}
}

func TestPoolSessionStickyKeepsASessionOnOneExit(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
		proxytest.NewHTTPRecorder(t, "c", "tcp4"),
	}
	client := poolClient(httpExitPool(schemas.PoolSessionSticky, exits...))
	ctx := context.WithValue(t.Context(), schemas.BifrostContextKeySessionID, "session-under-test")

	first := -1
	for range 4 {
		before := hitCounts(exits)
		if err := doPoolRequest(ctx, client, "http://pool-target.example/resource"); err != nil {
			t.Fatalf("request through pool: %v", err)
		}
		exit := exitGrown(before, hitCounts(exits))
		if exit == -1 {
			t.Fatal("request did not go through exactly one exit")
		}
		if first == -1 {
			first = exit
		} else if exit != first {
			t.Fatalf("session moved from exit %d to exit %d", first, exit)
		}
	}
}

// A request routed to an exit that cannot be set up must fail, never leave another way.
func TestPoolExitThatCannotBeSetUpFailsItsRequests(t *testing.T) {
	healthy := proxytest.NewHTTPRecorder(t, "healthy", "tcp4")
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy}, // no URL
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:" + healthy.Port())},
	}}
	client := poolClient(pool)

	failures, successes := 0, 0
	for range 4 {
		err := doPoolRequest(t.Context(), client, "http://pool-target.example/resource")
		switch {
		case err == nil:
			successes++
		case strings.Contains(err.Error(), "pool exit 0"):
			failures++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if failures != 2 || successes != 2 {
		t.Fatalf("failures=%d successes=%d, want 2 and 2", failures, successes)
	}
	if n := len(healthy.Seen()); n != 2 {
		t.Fatalf("healthy exit saw %d requests, want 2", n)
	}
}

// A "none" exit reaches the target from this host's own address.
func TestPoolNoneExitSendsRequestsDirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	t.Cleanup(target.Close)
	proxied := proxytest.NewHTTPRecorder(t, "proxied", "tcp4")
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
		{Type: schemas.NoProxy},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:" + proxied.Port())},
	}}
	client := poolClient(pool)

	for range 2 {
		if err := doPoolRequest(t.Context(), client, target.URL+"/resource"); err != nil {
			t.Fatalf("request through pool: %v", err)
		}
	}
	if n := len(proxied.Seen()); n != 1 {
		t.Fatalf("proxied exit saw %d requests, want 1", n)
	}
}

// A streaming client derived from a pool client sends through the same exits.
func TestPoolStreamingClientSendsThroughExits(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
	}
	streaming := BuildStreamingClient(poolClient(httpExitPool(schemas.PoolRoundRobin, exits...)))

	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI("http://stream-target.example/resource")
	before := hitCounts(exits)
	if err := DoStreamingRequest(t.Context(), streaming, req, resp); err != nil {
		t.Fatalf("streaming request through pool: %v", err)
	}
	resp.CloseBodyStream()
	if resp.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode())
	}
	if exitGrown(before, hitCounts(exits)) == -1 {
		t.Fatal("streaming request did not go through exactly one exit")
	}
}

func TestResolvePoolExitRotatesAndPassesNonPoolsThrough(t *testing.T) {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
		{Type: schemas.NoProxy},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")},
		{Type: schemas.Socks5Proxy, URL: schemas.NewSecretVar("socks5://b.example:1080")},
	}}
	seen := map[schemas.ProxyType]bool{}
	for range 3 {
		seen[resolvePoolExit(pool, "").Type] = true
	}
	if len(seen) != 3 {
		t.Fatalf("three consecutive picks covered %d exits, want 3", len(seen))
	}

	direct := &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")}
	if resolvePoolExit(direct, "") != direct {
		t.Fatal("a non-pool proxy must resolve to itself")
	}
}

// Picking a pool's exit on a side fetch or a WebSocket get reads state computed once per
// config, so it allocates nothing per call, however many exits the pool has.
func TestPoolExitPickDoesNotAllocate(t *testing.T) {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolSessionSticky}
	for i := range 32 {
		pool.Exits = append(pool.Exits, schemas.PoolExit{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(fmt.Sprintf("http://exit-%d.example:3128", i))})
	}
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeySessionID, "session-under-test")
	if allocs := testing.AllocsPerRun(100, func() { _ = resolvePoolExit(pool, "") }); allocs != 0 {
		t.Errorf("resolvePoolExit allocates %v times per call, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _, _ = StickyPoolExit(ctx, pool) }); allocs != 0 {
		t.Errorf("StickyPoolExit allocates %v times per call, want 0", allocs)
	}
}

// A pool's cached state and its round-robin counter go away with the last config of that
// content, so editing a pool leaves nothing behind; configs with the same content share one
// rotation while both are alive.
func TestPoolStateIsFreedWithItsConfig(t *testing.T) {
	newPool := func() *schemas.ProxyConfig {
		return &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
			{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://freed-a.example:3128")},
			{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://freed-b.example:3128")},
		}}
	}
	generation := func() string {
		a, b := newPool(), newPool()
		if poolStateOf(a).rotation != poolStateOf(b).rotation {
			t.Fatal("two configs with the same pool content do not share one rotation")
		}
		return poolStateOf(a).generation
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		poolsMu.RLock()
		_, kept := poolRotations[generation]
		poolsMu.RUnlock()
		if !kept {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the rotation of a pool no config uses any more was never freed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The net/http selector sends each request through the proxy of the exit it picks; a
// direct exit yields no proxy, so net/http connects itself.
func TestNetHTTPPoolProxyRotatesOverExits(t *testing.T) {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")},
		{Type: schemas.NoProxy},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://b.example:3128")},
	}}
	proxy, _, _, err := NetHTTPProxyWithHopTLS(pool)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://target.example/resource", nil)
	picks := map[string]int{}
	for range 3 {
		u, err := proxy(req)
		if err != nil {
			t.Fatal(err)
		}
		if u == nil {
			picks["direct"]++
		} else {
			picks[u.Host]++
		}
	}
	if picks["a.example:3128"] != 1 || picks["b.example:3128"] != 1 || picks["direct"] != 1 {
		t.Fatalf("three picks = %v, want each exit once", picks)
	}
}

func TestNetHTTPPoolProxyStickySessionStaysOnOneExit(t *testing.T) {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolSessionSticky, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://b.example:3128")},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://c.example:3128")},
	}}
	proxy, _, _, err := NetHTTPProxyWithHopTLS(pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeySessionID, "net-session")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://target.example/resource", nil)
	first, err := proxy(req)
	if err != nil || first == nil {
		t.Fatalf("first pick: %v, %v", first, err)
	}
	for range 5 {
		u, err := proxy(req)
		if err != nil || u == nil || u.Host != first.Host {
			t.Fatalf("session left %s for %v (err %v)", first.Host, u, err)
		}
	}
}

// Exits on a net/http transport share one transport, so their proxy TLS settings must match.
func TestNetHTTPPoolRejectsExitsWithDifferentProxyTLS(t *testing.T) {
	tlsProxy := proxytest.NewHTTPSRecorder(t, "tls")
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128"), CACertPEM: schemas.NewSecretVar(tlsProxy.CAPEM)},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://b.example:3128")},
	}}
	_, _, _, err := NetHTTPProxyWithHopTLS(pool)
	if err == nil || !strings.Contains(err.Error(), "must share") {
		t.Fatalf("err = %v, want a must-share error", err)
	}
}

// fasthttp deletes an outer HostClient that holds no connection, and an egress outer never
// holds one. Exit clients must therefore be shared by settings: a new outer HostClient with
// the same settings gets the same exits, so their connections survive the cleanup.
func TestPoolExitClientsSurviveOuterHostClientReplacement(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
	}
	client := poolClient(httpExitPool(schemas.PoolRoundRobin, exits...))
	tr, ok := client.Transport.(*egressTransport)
	if !ok {
		t.Fatalf("pool client transport is %T, want *egressTransport", client.Transport)
	}

	first := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "pool-target.example:80"}))
	replaced := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "pool-target.example:80"}))
	for i := range first {
		if first[i] != replaced[i] {
			t.Fatalf("exit %d was rebuilt for an identical outer client", i)
		}
	}

	other := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "other.example:80"}))
	if other[0] == first[0] {
		t.Fatal("exits for a different host must not be shared")
	}
}

// BenchmarkPoolRoundTrip compares a request on a client without a proxy to the same
// request through a pool of two "none" exits, so the difference is the pool's own cost
// (exit selection and the per-exit HostClient lookup) rather than a proxy hop.
func BenchmarkPoolRoundTrip(b *testing.B) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	b.Cleanup(target.Close)
	url := target.URL + "/resource"
	clients := []struct {
		name   string
		client *fasthttp.Client
	}{
		{"direct", poolClient(&schemas.ProxyConfig{Type: schemas.NoProxy})},
		{"pool", poolClient(&schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
			{Type: schemas.NoProxy},
			{Type: schemas.NoProxy},
		}})},
	}
	for _, c := range clients {
		b.Run(c.name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if err := doPoolRequest(ctx, c.client, url); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// On net/http transports an https:// proxy is dialed outside net/http's connection pool
// keys, so a pool refuses it instead of letting exits share tunnels. Only the requests routed
// to that exit fail.
func TestNetHTTPPoolRefusesHTTPSExits(t *testing.T) {
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("https://127.0.0.1:3129")},
	}}
	proxy, _, _, err := NetHTTPProxyWithHopTLS(pool)
	if err != nil {
		t.Fatalf("building the pool: %v", err)
	}
	assertPoolExitPicks(t, proxy, "a.example:3128", "https://")
}

// An exit that names a proxy but has no URL fails the requests routed to it on the net/http
// and fetch paths, as it does on the fasthttp stack, instead of sending them from this host;
// the other exits keep working.
func TestPoolExitWithoutURLFailsClosed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	t.Cleanup(target.Close)

	mixed := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128")},
		{Type: schemas.HTTPProxy},
	}}
	proxy, _, _, err := NetHTTPProxyWithHopTLS(mixed)
	if err != nil {
		t.Fatalf("net/http: one broken exit failed the whole pool: %v", err)
	}
	assertPoolExitPicks(t, proxy, "a.example:3128", "did not set up its proxy")

	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{{Type: schemas.HTTPProxy}}}
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyProviderProxyConfig, pool)
	client, err := fetchClientFor(ctx)
	if err != nil {
		t.Fatalf("fetchClientFor: %v", err)
	}
	resp, err := client.Get(target.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("fetch through a pool exit without a URL reached the target directly")
	}
	if !strings.Contains(err.Error(), "did not set up its proxy") {
		t.Fatalf("fetch: err = %v, want a set-up failure", err)
	}
}

// A pool exit whose CA does not parse fails its side fetches, as it fails its inference
// requests, instead of fetching through the exit's proxy without that CA.
func TestPoolExitWithInvalidCAFailsFetches(t *testing.T) {
	prev := fetchResolveTarget
	fetchResolveTarget = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.IPv4(127, 0, 0, 1)}, nil }
	t.Cleanup(func() { fetchResolveTarget = prev })
	exit := proxytest.NewHTTPRecorder(t, "bad-ca", "tcp4")
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{{
		Type:      schemas.HTTPProxy,
		URL:       schemas.NewSecretVar("http://127.0.0.1:" + exit.Port()),
		CACertPEM: schemas.NewSecretVar("not a PEM"),
	}}}
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyProviderProxyConfig, pool)
	client, err := fetchClientFor(ctx)
	if err != nil {
		t.Fatalf("fetchClientFor: %v", err)
	}
	resp, err := client.Get("http://fetch-target.example/img.png")
	if err == nil {
		resp.Body.Close()
		t.Fatal("a fetch through a pool exit with an invalid CA succeeded")
	}
	if !strings.Contains(err.Error(), "invalid CA certificate") {
		t.Fatalf("fetch: err = %v, want an invalid CA failure", err)
	}
	if hits := len(exit.Seen()); hits != 0 {
		t.Fatalf("the exit's proxy was reached %d times", hits)
	}
}

// assertPoolExitPicks runs two round-robin picks of a two-exit net/http pool selector and
// requires one to reach okHost and the other to fail with an error containing wantErr.
func assertPoolExitPicks(t *testing.T, proxy func(*http.Request) (*url.URL, error), okHost, wantErr string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "https://target.example/resource", nil)
	var hosts, errs []string
	for range 2 {
		u, err := proxy(req)
		switch {
		case err != nil:
			errs = append(errs, err.Error())
		case u != nil:
			hosts = append(hosts, u.Host)
		default:
			hosts = append(hosts, "direct")
		}
	}
	if len(hosts) != 1 || hosts[0] != okHost {
		t.Fatalf("picks reached %v, want only %s", hosts, okHost)
	}
	if len(errs) != 1 || !strings.Contains(errs[0], wantErr) {
		t.Fatalf("picks failed with %v, want one error containing %q", errs, wantErr)
	}
}

// The pool's shared proxy TLS comes from an exit that sets up a proxy, not from a direct exit
// listed first, which builds no TLS of its own.
func TestNetHTTPPoolTakesSharedTLSFromAProxiedExit(t *testing.T) {
	tlsProxy := proxytest.NewHTTPSRecorder(t, "tls")
	ca := schemas.NewSecretVar(tlsProxy.CAPEM)
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
		{Type: schemas.NoProxy, CACertPEM: ca},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://a.example:3128"), CACertPEM: ca},
	}}
	_, targetTLS, _, err := NetHTTPProxyWithHopTLS(pool)
	if err != nil {
		t.Fatal(err)
	}
	if targetTLS == nil || targetTLS.RootCAs == nil {
		t.Fatalf("targetTLS = %+v, want the exits' shared CA", targetTLS)
	}
}

// A provider whose network_config.ca_cert_pem names an unset secret fails every request,
// as a direct client does: a pool must not send them through its exits with default trust.
func TestPoolFailsWhenNetworkTLSConfigIsInvalid(t *testing.T) {
	exit := proxytest.NewHTTPRecorder(t, "a", "tcp4")
	client := &fasthttp.Client{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	client = ConfigureProxy(client, httpExitPool(schemas.PoolRoundRobin, exit), testLogger{})
	client = ConfigureTLS(client, schemas.NetworkConfig{CACertPEM: schemas.NewSecretVar("env.BIFROST_POOL_TLS_TEST_UNSET_CA")}, testLogger{})
	client = ConfigureDialer(client, false)

	err := doPoolRequest(t.Context(), client, "http://pool-tls-target.example/")
	if err == nil || !strings.Contains(err.Error(), "network_config.ca_cert_pem") {
		t.Fatalf("err = %v, want the network_config.ca_cert_pem error", err)
	}
	if seen := len(exit.Seen()); seen != 0 {
		t.Fatalf("exit saw %d requests, want none", seen)
	}
}
