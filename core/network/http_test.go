package network

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// TestStaleConnectionRetryIfErr validates the error-matching logic of
// StaleConnectionRetryIfErr for different error types and attempt counts.
func TestStaleConnectionRetryIfErr(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		attempts  int
		wantReset bool
		wantRetry bool
	}{
		{
			name:      "retries on whitespace error (first attempt)",
			err:       fmt.Errorf(`error when reading response headers: cannot find whitespace in the first line of response "217\r\ndata: ..."`),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on connection reset by peer",
			err:       fmt.Errorf("read tcp 10.0.0.1:54321->10.0.0.2:443: read: connection reset by peer"),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on io.EOF (server closed connection)",
			err:       io.EOF,
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on wrapped io.EOF",
			err:       fmt.Errorf("read response: %w", io.EOF),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on unexpected EOF",
			err:       io.ErrUnexpectedEOF,
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on wrapped unexpected EOF",
			err:       fmt.Errorf("read response: %w", io.ErrUnexpectedEOF),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on broken pipe (write to closed connection)",
			err:       fmt.Errorf("write tcp 10.0.0.1:53374->10.0.0.2:30000: write: broken pipe"),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on use of closed network connection",
			err:       fmt.Errorf("read tcp 10.0.0.1:53374->10.0.0.2:443: use of closed network connection"),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on server closed connection",
			err:       fmt.Errorf("server closed connection before returning the first response byte"),
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			// fasthttp.ErrConnectionClosed is treated as retryable: it means the server
			// closed an idle keep-alive connection before sending any response byte (a
			// stale connection). In fasthttp v1.68.0 the callback actually receives raw
			// io.EOF — the sentinel is only produced AFTER the retry loop (client.go:1413) —
			// but we match it explicitly to stay correct if a future version surfaces it.
			name:      "retries on fasthttp.ErrConnectionClosed sentinel",
			err:       fasthttp.ErrConnectionClosed,
			attempts:  1,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "retries on second stale-connection attempt",
			err:       io.EOF,
			attempts:  2,
			wantReset: true,
			wantRetry: true,
		},
		{
			name:      "does not retry after max stale-connection attempts",
			err:       io.EOF,
			attempts:  4,
			wantReset: false,
			wantRetry: false,
		},
		{
			name:      "does not retry on nil error",
			err:       nil,
			attempts:  1,
			wantReset: false,
			wantRetry: false,
		},
		{
			name:      "does not retry on unrelated error",
			err:       fmt.Errorf("dial tcp: lookup api.example.com: no such host"),
			attempts:  1,
			wantReset: false,
			wantRetry: false,
		},
		{
			name:      "does not retry on timeout",
			err:       fasthttp.ErrTimeout,
			attempts:  1,
			wantReset: false,
			wantRetry: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetTimeout, retry := StaleConnectionRetryIfErr(nil, tt.attempts, tt.err)
			if resetTimeout != tt.wantReset {
				t.Errorf("resetTimeout = %v, want %v", resetTimeout, tt.wantReset)
			}
			if retry != tt.wantRetry {
				t.Errorf("retry = %v, want %v", retry, tt.wantRetry)
			}
		})
	}
}

// TestStaleConnectionRetryWithTTLMismatch simulates the scenario from issue #1613:
//
//   - Server idle timeout: 10 seconds (server closes keep-alive connections after 10s idle)
//   - Client MaxIdleConnDuration: 15 seconds (client holds connections for 15s)
//
// Between 10-15 seconds of idle time, the client still considers the connection
// valid, but the server has already closed it. The next request on the stale
// connection should be retried automatically via StaleConnectionRetryIfErr.
//
// Without the retry, POST requests fail because fasthttp's default isIdempotent
// only retries GET/HEAD/PUT.
func TestStaleConnectionRetryWithTTLMismatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping TTL mismatch test in short mode (requires 11s wait)")
	}

	const (
		serverIdleTimeout = 10 * time.Second
		clientIdleTimeout = 15 * time.Second
		waitBetween       = 11 * time.Second // > server TTL, < client TTL
	)

	var requestCount atomic.Int32

	// Start a test server with a 10-second idle timeout.
	// After 10s of idle time on a keep-alive connection, the server closes it.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: {\"message\": \"ok\", \"request\": %d}\n\n", requestCount.Load())
	}))
	server.Config.IdleTimeout = serverIdleTimeout
	server.Start()
	defer server.Close()

	t.Run("with_retry_policy_POST_succeeds", func(t *testing.T) {
		client := &fasthttp.Client{
			MaxIdleConnDuration: clientIdleTimeout,
			MaxConnsPerHost:     10,
			RetryIfErr:          StaleConnectionRetryIfErr,
		}

		// --- First request: fresh connection, must succeed ---
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		req.SetRequestURI(server.URL)
		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")
		req.SetBodyString(`{"prompt": "hello"}`)

		if err := client.Do(req, resp); err != nil {
			t.Fatalf("First POST request failed: %v", err)
		}
		if resp.StatusCode() != 200 {
			t.Fatalf("First POST request: expected 200, got %d", resp.StatusCode())
		}

		// Read body to ensure connection is returned to pool
		_ = resp.Body()
		t.Logf("First POST request succeeded (status=%d)", resp.StatusCode())

		// --- Wait for server's idle timeout to expire ---
		// The server will close the connection after 10s, but the client
		// still holds it in its pool (MaxIdleConnDuration=15s).
		t.Logf("Waiting %v for server idle timeout (%v) to expire...", waitBetween, serverIdleTimeout)
		time.Sleep(waitBetween)

		// --- Second request: stale connection, should retry and succeed ---
		req2 := fasthttp.AcquireRequest()
		resp2 := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req2)
		defer fasthttp.ReleaseResponse(resp2)

		req2.SetRequestURI(server.URL)
		req2.Header.SetMethod(http.MethodPost)
		req2.Header.SetContentType("application/json")
		req2.SetBodyString(`{"prompt": "world"}`)

		if err := client.Do(req2, resp2); err != nil {
			t.Fatalf("Second POST request failed (StaleConnectionRetryIfErr should have retried): %v", err)
		}
		if resp2.StatusCode() != 200 {
			t.Fatalf("Second POST request: expected 200, got %d", resp2.StatusCode())
		}
		t.Logf("Second POST request succeeded after TTL mismatch (status=%d)", resp2.StatusCode())
	})

	t.Run("without_retry_policy_POST_fails", func(t *testing.T) {
		// Reset request count
		requestCount.Store(0)

		client := &fasthttp.Client{
			MaxIdleConnDuration: clientIdleTimeout,
			MaxConnsPerHost:     10,
			// No RetryIfErr — uses default isIdempotent (POST not retried)
		}

		// --- First request: fresh connection, must succeed ---
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		req.SetRequestURI(server.URL)
		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")
		req.SetBodyString(`{"prompt": "hello"}`)

		if err := client.Do(req, resp); err != nil {
			t.Fatalf("First POST request failed: %v", err)
		}
		if resp.StatusCode() != 200 {
			t.Fatalf("First POST request: expected 200, got %d", resp.StatusCode())
		}
		_ = resp.Body()
		t.Logf("First POST request succeeded (status=%d)", resp.StatusCode())

		// --- Wait for server's idle timeout to expire ---
		t.Logf("Waiting %v for server idle timeout (%v) to expire...", waitBetween, serverIdleTimeout)
		time.Sleep(waitBetween)

		// --- Second request: stale connection, POST NOT retried by default ---
		req2 := fasthttp.AcquireRequest()
		resp2 := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req2)
		defer fasthttp.ReleaseResponse(resp2)

		req2.SetRequestURI(server.URL)
		req2.Header.SetMethod(http.MethodPost)
		req2.Header.SetContentType("application/json")
		req2.SetBodyString(`{"prompt": "world"}`)

		err := client.Do(req2, resp2)
		if err != nil {
			// Expected: POST request fails on stale connection without retry
			t.Logf("Second POST request failed as expected without retry policy: %v", err)
		} else {
			// The OS may have already delivered the FIN and fasthttp detected it,
			// creating a new connection transparently. This is acceptable — the
			// retry policy provides defense-in-depth for cases where FIN delivery
			// is delayed (common with TLS, proxies, and load balancers in K8s).
			t.Logf("Second POST request succeeded (OS delivered FIN before reuse) — retry policy still provides defense-in-depth")
		}
	})
}

// TestMaxConnDurationForcesReconnection verifies that MaxConnDuration causes
// fasthttp to close and replace connections after the configured lifetime,
// preventing stale long-lived connections from accumulating during sustained
// back-to-back request traffic.
//
// Uses the server's ConnState callback to reliably count new TCP connections
// (r.RemoteAddr is unreliable because the OS can reuse ephemeral ports).
func TestMaxConnDurationForcesReconnection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping MaxConnDuration test in short mode (requires ~4s wait)")
	}

	const maxConnDuration = 2 * time.Second

	// Track new connections via ConnState (fires once per new TCP accept)
	var newConnCount atomic.Int32

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConnCount.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	t.Run("with_MaxConnDuration_connection_is_recycled", func(t *testing.T) {
		newConnCount.Store(0)

		client := &fasthttp.Client{
			MaxConnsPerHost: 1,
			MaxConnDuration: maxConnDuration,
		}

		// First request: establishes connection A
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		req.SetRequestURI(server.URL)
		req.Header.SetMethod(http.MethodPost)
		req.SetBodyString(`{"test": 1}`)

		if err := client.Do(req, resp); err != nil {
			t.Fatalf("First request failed: %v", err)
		}
		_ = resp.Body()

		connsAfterFirst := newConnCount.Load()
		t.Logf("After first request: %d new connections", connsAfterFirst)

		// Wait for MaxConnDuration to expire
		t.Logf("Waiting %v for MaxConnDuration to expire...", maxConnDuration+500*time.Millisecond)
		time.Sleep(maxConnDuration + 500*time.Millisecond)

		// Second request: reuses connection A but sends Connection: close
		// (fasthttp's MaxConnDuration sets Connection: close on expired conns,
		// telling the server to close the connection after the response)
		req2 := fasthttp.AcquireRequest()
		resp2 := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req2)
		defer fasthttp.ReleaseResponse(resp2)

		req2.SetRequestURI(server.URL)
		req2.Header.SetMethod(http.MethodPost)
		req2.SetBodyString(`{"test": 2}`)

		if err := client.Do(req2, resp2); err != nil {
			t.Fatalf("Second request failed: %v", err)
		}
		_ = resp2.Body()

		// Third request: connection A is now closed by server → must create connection B
		req3 := fasthttp.AcquireRequest()
		resp3 := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req3)
		defer fasthttp.ReleaseResponse(resp3)

		req3.SetRequestURI(server.URL)
		req3.Header.SetMethod(http.MethodPost)
		req3.SetBodyString(`{"test": 3}`)

		if err := client.Do(req3, resp3); err != nil {
			t.Fatalf("Third request failed: %v", err)
		}

		connsAfterThird := newConnCount.Load()
		if connsAfterThird < 2 {
			t.Errorf("expected at least 2 new connections after MaxConnDuration recycling, got %d", connsAfterThird)
		} else {
			t.Logf("Connection recycled: %d total new connections", connsAfterThird)
		}
	})

	t.Run("without_MaxConnDuration_connection_is_reused", func(t *testing.T) {
		newConnCount.Store(0)

		client := &fasthttp.Client{
			MaxConnsPerHost: 1,
			// No MaxConnDuration — connections live forever
		}

		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		req.SetRequestURI(server.URL)
		req.Header.SetMethod(http.MethodPost)
		req.SetBodyString(`{"test": 1}`)

		if err := client.Do(req, resp); err != nil {
			t.Fatalf("First request failed: %v", err)
		}
		_ = resp.Body()

		// Wait same duration as above
		time.Sleep(maxConnDuration + 500*time.Millisecond)

		req2 := fasthttp.AcquireRequest()
		resp2 := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req2)
		defer fasthttp.ReleaseResponse(resp2)

		req2.SetRequestURI(server.URL)
		req2.Header.SetMethod(http.MethodPost)
		req2.SetBodyString(`{"test": 2}`)

		if err := client.Do(req2, resp2); err != nil {
			t.Fatalf("Second request failed: %v", err)
		}

		totalConns := newConnCount.Load()
		// Without MaxConnDuration, the same connection should be reused
		if totalConns == 1 {
			t.Logf("Connection reused as expected: only 1 new connection total")
		} else {
			// OS/server may have closed it — that's acceptable
			t.Logf("Saw %d new connections (OS/server may have recycled)", totalConns)
		}
	})
}

// TestMaxConnWaitTimeoutAlignedWithReadTimeout verifies that when the connection
// pool is exhausted, requests wait for MaxConnWaitTimeout (aligned with ReadTimeout)
// before failing, not the old hardcoded 10s.
func TestMaxConnWaitTimeoutAlignedWithReadTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping pool exhaustion test in short mode (requires ~4s wait)")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hold the connection for 3 seconds to simulate a slow provider
		time.Sleep(3 * time.Second)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	client := &fasthttp.Client{
		MaxConnsPerHost:    1,               // Only 1 connection allowed — second request must wait
		MaxConnWaitTimeout: 2 * time.Second, // Wait up to 2s for a free connection slot
		ReadTimeout:        5 * time.Second,
		WriteTimeout:       5 * time.Second,
	}

	// Fire first request (occupies the only connection slot for 3s)
	var wg sync.WaitGroup
	firstReqErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		req.SetRequestURI(server.URL)
		req.Header.SetMethod(http.MethodPost)
		req.SetBodyString(`{"slot": "occupied"}`)

		firstReqErr <- client.Do(req, resp)
	}()

	// Brief pause to ensure first request is in-flight
	time.Sleep(100 * time.Millisecond)

	// Second request: pool is full, should timeout after ~2s (MaxConnWaitTimeout)
	start := time.Now()
	req2 := fasthttp.AcquireRequest()
	resp2 := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req2)
	defer fasthttp.ReleaseResponse(resp2)

	req2.SetRequestURI(server.URL)
	req2.Header.SetMethod(http.MethodPost)
	req2.SetBodyString(`{"waiting": true}`)

	err := client.Do(req2, resp2)
	elapsed := time.Since(start)

	wg.Wait()

	if firstErr := <-firstReqErr; firstErr != nil {
		t.Fatalf("first request failed; pool-exhaustion scenario was not exercised: %v", firstErr)
	}

	if err == nil {
		// The first request may have finished before MaxConnWaitTimeout expired,
		// allowing the second request to succeed. This is acceptable.
		t.Logf("Second request succeeded (first request completed in time, elapsed=%v)", elapsed)
		return
	}

	// Verify the wait time is close to MaxConnWaitTimeout (2s), not 0s or 5s
	if elapsed < 1500*time.Millisecond || elapsed > 3500*time.Millisecond {
		t.Errorf("expected pool wait ~2s, but elapsed=%v (err=%v)", elapsed, err)
	} else {
		t.Logf("Pool exhaustion timeout at %v as expected (err=%v)", elapsed, err)
	}
}

// TestDefaultClientConfigValues verifies that DefaultClientConfig contains
// the expected values for connection pool settings.
func TestDefaultClientConfigValues(t *testing.T) {
	if DefaultClientConfig.ReadTimeout != 60*time.Second {
		t.Errorf("ReadTimeout = %v, want 60s", DefaultClientConfig.ReadTimeout)
	}
	if DefaultClientConfig.WriteTimeout != 60*time.Second {
		t.Errorf("WriteTimeout = %v, want 60s", DefaultClientConfig.WriteTimeout)
	}
	if DefaultClientConfig.MaxIdleConnDuration != 30*time.Second {
		t.Errorf("MaxIdleConnDuration = %v, want 30s", DefaultClientConfig.MaxIdleConnDuration)
	}
	if DefaultClientConfig.MaxConnDuration != 300*time.Second {
		t.Errorf("MaxConnDuration = %v, want 300s", DefaultClientConfig.MaxConnDuration)
	}
	if DefaultClientConfig.MaxConnsPerHost != 200 {
		t.Errorf("MaxConnsPerHost = %d, want 200", DefaultClientConfig.MaxConnsPerHost)
	}
	// Verify the provider-level constant matches
	if schemas.DefaultMaxConnDurationInSeconds != 300 {
		t.Errorf("DefaultMaxConnDurationInSeconds = %d, want 300", schemas.DefaultMaxConnDurationInSeconds)
	}
}

// TestCreateFasthttpClientPoolSettings verifies that the HTTPClientFactory
// creates fasthttp clients with the correct pool settings including
// MaxConnDuration, MaxConnWaitTimeout, and FIFO ConnPoolStrategy.
func TestCreateFasthttpClientPoolSettings(t *testing.T) {
	factory := NewHTTPClientFactory(nil, nil)
	client := factory.GetFasthttpClient(ClientPurposeInference)

	if client.MaxConnDuration != DefaultClientConfig.MaxConnDuration {
		t.Errorf("MaxConnDuration = %v, want %v", client.MaxConnDuration, DefaultClientConfig.MaxConnDuration)
	}
	if client.MaxConnWaitTimeout != DefaultClientConfig.ReadTimeout {
		t.Errorf("MaxConnWaitTimeout = %v, want %v (aligned with ReadTimeout)", client.MaxConnWaitTimeout, DefaultClientConfig.ReadTimeout)
	}
	if client.ConnPoolStrategy != fasthttp.FIFO {
		t.Errorf("ConnPoolStrategy = %v, want FIFO (%v)", client.ConnPoolStrategy, fasthttp.FIFO)
	}
	if client.MaxIdleConnDuration != DefaultClientConfig.MaxIdleConnDuration {
		t.Errorf("MaxIdleConnDuration = %v, want %v", client.MaxIdleConnDuration, DefaultClientConfig.MaxIdleConnDuration)
	}
	if client.MaxConnsPerHost != DefaultClientConfig.MaxConnsPerHost {
		t.Errorf("MaxConnsPerHost = %d, want %d", client.MaxConnsPerHost, DefaultClientConfig.MaxConnsPerHost)
	}
}

// TestFactoryFasthttpProxyReachesIPv6ProxyAndHonoursNoProxyList pins two things on the
// factory's fasthttp proxy dialer (SCIM, guardrails and other API clients):
//   - a proxy given as an IPv6 literal is reachable. The non-DualStack fasthttpproxy
//     constructors dial the proxy over tcp4 only and fail with "couldn't find dns entries".
//   - every entry of a comma-separated no_proxy list is honoured, not just a
//     single-entry list.
func TestFactoryFasthttpProxyReachesIPv6ProxyAndHonoursNoProxyList(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatalf("listen on IPv6 loopback: %v", err)
	}
	var mu sync.Mutex
	var targets []string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targets = append(targets, r.Host)
		mu.Unlock()
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			conn.Close()
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())

	factory := NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled:      true,
		Type:         GlobalProxyTypeHTTP,
		URL:          "http://[::1]:" + port,
		NoProxy:      "other.test, bypass.bifrost.test",
		EnableForAPI: true,
	}, nil)
	client := factory.GetFasthttpClient(ClientPurposeAPI)
	send := func(url string) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI(url)
		// The recorder closes every tunnel, and a direct dial to a .test name has
		// nowhere to go, so only the proxy's log tells the cases apart.
		_ = client.DoTimeout(req, resp, 3*time.Second)
	}

	send("https://api.bifrost.test/v1/check")
	// The second no_proxy entry must bypass the proxy.
	send("https://bypass.bifrost.test/v1/check")

	mu.Lock()
	defer mu.Unlock()
	if len(targets) != 1 || targets[0] != "api.bifrost.test:443" {
		t.Fatalf("proxy saw %v, want exactly [api.bifrost.test:443]", targets)
	}
}

// factoryMatrixSource is one state of the global proxy config for a purpose.
type factoryMatrixSource struct {
	name   string
	config func(s *proxytest.Set, purpose ClientPurpose) *GlobalProxyConfig
	route  proxytest.Route
}

// enabledFor returns a global proxy config enabled only for purpose.
func enabledFor(purpose ClientPurpose, proxyType GlobalProxyType, proxyURL string) *GlobalProxyConfig {
	return &GlobalProxyConfig{
		Enabled:            true,
		Type:               proxyType,
		URL:                proxyURL,
		EnableForSCIM:      purpose == ClientPurposeSCIM,
		EnableForAPI:       purpose == ClientPurposeAPI,
		EnableForInference: purpose == ClientPurposeInference,
	}
}

func otherPurpose(purpose ClientPurpose) ClientPurpose {
	if purpose == ClientPurposeAPI {
		return ClientPurposeSCIM
	}
	return ClientPurposeAPI
}

var factoryMatrixSources = []factoryMatrixSource{
	{name: "no-global-proxy", config: func(*proxytest.Set, ClientPurpose) *GlobalProxyConfig { return nil }},
	{name: "disabled", config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeHTTP, "http://127.0.0.1:"+s.Config.Port())
		cfg.Enabled = false
		return cfg
	}},
	{name: "enabled-for-other-purpose", config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		return enabledFor(otherPurpose(p), GlobalProxyTypeHTTP, "http://127.0.0.1:"+s.Config.Port())
	}},
	{name: "http-ip", route: proxytest.Route{Proxy: "config"}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		return enabledFor(p, GlobalProxyTypeHTTP, "http://127.0.0.1:"+s.Config.Port())
	}},
	{name: "http-hostname", route: proxytest.Route{Proxy: "config"}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		return enabledFor(p, GlobalProxyTypeHTTP, "http://localhost:"+s.Config.Port())
	}},
	{name: "http-ipv6", route: proxytest.Route{Proxy: "config6"}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		return enabledFor(p, GlobalProxyTypeHTTP, "http://[::1]:"+s.Config6.Port())
	}},
	{name: "http-credentials", route: proxytest.Route{Proxy: "config", Auth: proxytest.BasicAuth}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeHTTP, "http://127.0.0.1:"+s.Config.Port())
		cfg.Username, cfg.Password = proxytest.User, proxytest.Pass
		return cfg
	}},
	// An https:// global proxy. The global proxy has no CA field, so its self-signed
	// certificate is accepted through skip_tls_verify, which already covers every TLS
	// session the global proxy carries.
	{name: "https-skip-verify", route: proxytest.Route{Proxy: "config-tls"}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeHTTP, "https://127.0.0.1:"+s.TLS.Port())
		cfg.SkipTLSVerify = true
		return cfg
	}},
	{name: "https-credentials", route: proxytest.Route{Proxy: "config-tls", Auth: proxytest.BasicAuth}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeHTTP, "https://127.0.0.1:"+s.TLS.Port())
		cfg.SkipTLSVerify = true
		cfg.Username, cfg.Password = proxytest.User, proxytest.Pass
		return cfg
	}},
	{name: "socks5", route: proxytest.Route{Proxy: "socks"}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		return enabledFor(p, GlobalProxyTypeSOCKS5, "socks5://127.0.0.1:"+s.Socks.Port())
	}},
	{name: "socks5-credentials", route: proxytest.Route{Proxy: "socks", Auth: proxytest.SOCKSAuth(proxytest.User, proxytest.Pass)}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeSOCKS5, "socks5://127.0.0.1:"+s.Socks.Port())
		cfg.Username, cfg.Password = proxytest.User, proxytest.Pass
		return cfg
	}},
	{name: "socks5-rejected", route: proxytest.Route{Proxy: "socks", Auth: proxytest.SOCKSAuth(proxytest.User, proxytest.RejectedPass), MustFail: true}, config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeSOCKS5, "socks5://127.0.0.1:"+s.Socks.Port())
		cfg.Username, cfg.Password = proxytest.User, proxytest.RejectedPass
		return cfg
	}},
	{name: "http+no_proxy", config: func(s *proxytest.Set, p ClientPurpose) *GlobalProxyConfig {
		cfg := enabledFor(p, GlobalProxyTypeHTTP, "http://127.0.0.1:"+s.Config.Port())
		cfg.NoProxy = "other.example, " + proxytest.TargetHost + ", " + proxytest.FetchTargetHost
		return cfg
	}},
}

// sendFactoryMatrixRequest sends one request for targetURL through a client of kind and
// returns its error. The route is read from the recorders.
func sendFactoryMatrixRequest(t *testing.T, factory *HTTPClientFactory, purpose ClientPurpose, kind, targetURL, hostPort string, expectDirect bool) error {
	t.Helper()
	timeout := 3 * time.Second
	if expectDirect && kind == "ssrf" {
		// A direct fetch to the documentation-range target never connects.
		timeout = 150 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	switch kind {
	case "fasthttp":
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI(targetURL)
		return factory.GetFasthttpClient(purpose).DoTimeout(req, resp, timeout)
	case "grpc":
		conn, err := factory.GRPCDialer(purpose)(ctx, hostPort)
		if err == nil {
			conn.Close()
		}
		return err
	case "http", "tls", "ssrf":
		client := factory.GetHTTPClient(purpose)
		switch kind {
		case "tls":
			client = factory.HTTPClientWithTLS(purpose, factoryMatrixTLS)
		case "ssrf":
			client = &http.Client{Transport: factory.PolicyTransport(purpose, factoryMatrixSSRFPolicy)}
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	t.Fatalf("unknown client kind %q", kind)
	return nil
}

// factoryMatrixSSRFPolicy is the policy the "ssrf" client kind enforces.
var factoryMatrixSSRFPolicy = SSRFPolicy(nil)

// factoryMatrixTLS stands in for a caller's own TLS settings (HTTPClientWithTLS).
var factoryMatrixTLS = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "custom.example"}

// TestHTTPClientFactoryProxyMatrix pins, for every purpose and every kind of client the
// factory hands out, where a request goes for every global proxy state: which proxy saw
// it, for which target, with which credentials, that it went direct, or that it failed
// rather than going direct when the proxy refused the login.
func TestHTTPClientFactoryProxyMatrix(t *testing.T) {
	set := proxytest.NewSet(t)
	for _, purpose := range []ClientPurpose{ClientPurposeSCIM, ClientPurposeAPI, ClientPurposeInference} {
		for _, source := range factoryMatrixSources {
			for _, kind := range []string{"fasthttp", "http", "tls", "grpc", "ssrf"} {
				for _, scheme := range []string{"https", "http"} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", purpose, source.name, kind, scheme), func(t *testing.T) {
						set.Reset()
						host := proxytest.TargetHost
						if kind == "ssrf" {
							host = proxytest.FetchTargetHost
						}
						port := "443"
						if scheme == "http" {
							port = "80"
						}
						hostPort := net.JoinHostPort(host, port)
						factory := NewHTTPClientFactory(source.config(set, purpose), noopTestLogger{})
						err := sendFactoryMatrixRequest(t, factory, purpose, kind, scheme+"://"+hostPort+"/resource", hostPort, source.route.Proxy == "")
						proxytest.AssertRoute(t, set, source.route, hostPort, err)
					})
				}
			}
		}
	}
}

// TestDialHTTPSProxyReachesTheProxyWithTheGivenDialer pins that the hop to an https://
// proxy goes through the caller's dialer: the dialer sees the proxy's address (never the
// target's), its refusal fails the dial before the proxy sees a CONNECT, and once it
// connects the CONNECT for the target reaches the proxy over TLS.
func TestDialHTTPSProxyReachesTheProxyWithTheGivenDialer(t *testing.T) {
	recorder := proxytest.NewHTTPSRecorder(t, "tls-dialer")
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(recorder.CAPEM)) {
		t.Fatal("recorder CA does not parse")
	}
	proxyURL, err := url.Parse("https://127.0.0.1:" + recorder.Port())
	if err != nil {
		t.Fatal(err)
	}
	const target = "api.bifrost.test:443"
	var dialed []string
	recording := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	conn, err := DialHTTPSProxy(context.Background(), recording, proxyURL, target, &tls.Config{RootCAs: roots})
	if err != nil {
		t.Fatalf("dial through the https proxy failed: %v", err)
	}
	conn.Close()
	if want := []string{"127.0.0.1:" + recorder.Port()}; len(dialed) != 1 || dialed[0] != want[0] {
		t.Fatalf("the dialer must be asked for the proxy only, got %v", dialed)
	}
	if seen := recorder.Seen(); len(seen) != 1 || seen[0].Target != target {
		t.Fatalf("the proxy must receive one CONNECT for %s, got %+v", target, seen)
	}

	recorder.Reset()
	refuse := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("blocked connection to link-local address")
	}
	if conn, err := DialHTTPSProxy(context.Background(), refuse, proxyURL, target, &tls.Config{RootCAs: roots}); err == nil {
		conn.Close()
		t.Fatal("a proxy the dialer refuses must not be reached")
	} else if !strings.Contains(err.Error(), "dial proxy: blocked connection to link-local address") {
		t.Fatalf("got %v, want the dialer's refusal", err)
	}
	if seen := recorder.Seen(); len(seen) != 0 {
		t.Fatalf("a refused proxy must see nothing, got %+v", seen)
	}
}

// TestDialTLSProxyVerifiesTheProxyWithTheGivenDialer pins the TLS connection to an
// https:// proxy for a client that speaks to the proxy itself: the dialer is asked for
// the proxy's address, the proxy's certificate is verified with the given roots, and an
// absolute-form request written over the connection reaches the proxy.
func TestDialTLSProxyVerifiesTheProxyWithTheGivenDialer(t *testing.T) {
	recorder := proxytest.NewHTTPSRecorder(t, "tls-forward")
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(recorder.CAPEM)) {
		t.Fatal("recorder CA does not parse")
	}
	proxyURL, err := url.Parse("https://127.0.0.1:" + recorder.Port())
	if err != nil {
		t.Fatal(err)
	}
	var dialed []string
	recording := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	if _, err := DialTLSProxy(context.Background(), recording, proxyURL, nil); err == nil || !strings.Contains(err.Error(), "proxy TLS handshake") {
		t.Fatalf("a proxy the system roots do not trust must fail the handshake, got %v", err)
	}
	conn, err := DialTLSProxy(context.Background(), recording, proxyURL, &tls.Config{RootCAs: roots})
	if err != nil {
		t.Fatalf("dial the https proxy: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET http://api.bifrost.test/v1 HTTP/1.1\r\nHost: api.bifrost.test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := "127.0.0.1:" + recorder.Port()
	if len(dialed) != 2 || dialed[0] != want || dialed[1] != want {
		t.Fatalf("the dialer must be asked for the proxy only, got %v", dialed)
	}
	if seen := recorder.Seen(); len(seen) != 1 || seen[0].Target != "api.bifrost.test:80" {
		t.Fatalf("the proxy must receive the absolute-form request, got %+v", seen)
	}
}

// TestDialViaProxyTLSVerifiesTheProxy pins the TLS hop to an https:// proxy: the proxy's
// certificate must verify against the given roots (the system roots when none are given)
// and match the proxy's host, and a proxy that fails verification never sees the
// CONNECT, so a spoofed proxy never learns the target or the credentials.
func TestDialViaProxyTLSVerifiesTheProxy(t *testing.T) {
	recorder := proxytest.NewHTTPSRecorder(t, "tls")
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(recorder.CAPEM)) {
		t.Fatal("recorder CA does not parse")
	}
	trusted := &tls.Config{RootCAs: roots}
	const target = "api.bifrost.test:443"

	for _, tc := range []struct {
		name     string
		proxyURL string
		tls      *tls.Config
		wantErr  string
	}{
		{"trusted CA", "https://" + proxytest.User + ":" + proxytest.Pass + "@127.0.0.1:" + recorder.Port(), trusted, ""},
		{"system roots reject a private CA", "https://127.0.0.1:" + recorder.Port(), nil, "proxy TLS handshake"},
		{"certificate must match the proxy host", "https://localhost:" + recorder.Port(), trusted, "proxy TLS handshake"},
		{"skip verify", "https://localhost:" + recorder.Port(), &tls.Config{InsecureSkipVerify: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			proxyURL, err := url.Parse(tc.proxyURL)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := DialViaProxyTLS(ctx, proxyURL, target, tc.tls)
			if tc.wantErr != "" {
				if err == nil {
					conn.Close()
					t.Fatalf("dial succeeded, want %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
				if seen := recorder.Seen(); len(seen) != 0 {
					t.Fatalf("an unverified proxy saw %+v", seen)
				}
				return
			}
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			// The tunnel must not look like a finished TLS session: clients (fasthttp)
			// skip their TLS to the target for any connection with a Handshake method.
			if _, ok := conn.(interface{ Handshake() error }); ok {
				t.Error("the tunnel through an https:// proxy exposes Handshake, so clients would send target traffic in plaintext")
			}
			conn.Close()
			want := proxytest.Hit{Target: target}
			if proxyURL.User != nil {
				want.Auth = proxytest.BasicAuth
			}
			if seen := recorder.Seen(); len(seen) != 1 || seen[0] != want {
				t.Fatalf("proxy saw %+v, want [%+v]", seen, want)
			}
		})
	}
}

// TestDialPolicyPreservesConfiguredProxyTLS verifies guarded tunnels honor the
// operator's HTTPS proxy TLS configuration while pinning the destination IP.
func TestDialPolicyPreservesConfiguredProxyTLS(t *testing.T) {
	recorder := proxytest.NewHTTPSRecorder(t, "tls-policy")
	previous := defaultFactory.Load()
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })
	config := &GlobalProxyConfig{Enabled: true, EnableForAPI: true, Type: GlobalProxyTypeHTTP, URL: "https://127.0.0.1:" + recorder.Port(), SkipTLSVerify: true}
	factory := NewHTTPClientFactory(config, noopTestLogger{})
	SetDefaultHTTPClientFactory(factory)
	proxyURL, err := url.Parse(config.URL)
	if err != nil {
		t.Fatal(err)
	}
	policy := NewDialPolicy((&net.Dialer{}).DialContext, func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.10")}, nil })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := policy.DialContext(ctx, "tcp", "agent.example:443", proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	hits := recorder.Seen()
	if len(hits) != 1 || hits[0].Target != "203.0.113.10:443" {
		t.Fatalf("proxy got %+v, want checked IP", hits)
	}
}

// TestHTTPClientFactoryClientsAreLive pins that a client handed out before a proxy
// change follows it: the same object goes direct, then through the proxy, then direct
// again. Callers keep factory clients for their whole life (alerting senders, JWT
// validators, guardrail providers), so a client that captured the proxy at creation
// would silently ignore every later change.
func TestHTTPClientFactoryClientsAreLive(t *testing.T) {
	set := proxytest.NewSet(t)
	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	hostPort := net.JoinHostPort(proxytest.TargetHost, "443")
	targetURL := "https://" + hostPort + "/resource"
	proxied := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://127.0.0.1:"+set.Config.Port())

	fasthttpClient := factory.GetFasthttpClient(ClientPurposeAPI)
	httpClient := factory.GetHTTPClient(ClientPurposeAPI)
	tlsClient := factory.HTTPClientWithTLS(ClientPurposeAPI, factoryMatrixTLS)
	dialer := factory.GRPCDialer(ClientPurposeAPI)

	for _, step := range []struct {
		name   string
		config *GlobalProxyConfig
		route  proxytest.Route
	}{
		{"before any proxy", nil, proxytest.Direct},
		{"after enabling the proxy", proxied, proxytest.Route{Proxy: "config"}},
		{"after disabling it again", nil, proxytest.Direct},
	} {
		factory.UpdateProxyConfig(step.config)
		for _, kind := range []string{"fasthttp", "http", "tls", "grpc"} {
			set.Reset()
			err := sendFactoryMatrixRequest(t, factory, ClientPurposeAPI, kind, targetURL, hostPort, step.route.Proxy == "")
			t.Run(step.name+"/"+kind, func(t *testing.T) { proxytest.AssertRoute(t, set, step.route, hostPort, err) })
		}
	}

	if factory.GetFasthttpClient(ClientPurposeAPI) != fasthttpClient || factory.GetHTTPClient(ClientPurposeAPI) != httpClient ||
		factory.HTTPClientWithTLS(ClientPurposeAPI, factoryMatrixTLS) != tlsClient {
		t.Error("the factory must hand out the same client objects across proxy changes")
	}
	_ = dialer
}

// hangingProxy accepts connections and never answers.
func hangingProxy(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return "http://" + listener.Addr().String()
}

// TestHTTPClientFactoryLiveClientsKeepTimeouts pins that the live wrappers do not lose
// deadlines: fasthttp's DoTimeout (kept on the request) and the global proxy timeout on
// the net/http client both still end a request stuck on an unresponsive proxy.
func TestHTTPClientFactoryLiveClientsKeepTimeouts(t *testing.T) {
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, hangingProxy(t))
	cfg.Timeout = 1
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})

	start := time.Now()
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI("https://api.bifrost.test/resource")
	if err := factory.GetFasthttpClient(ClientPurposeAPI).DoTimeout(req, resp, 200*time.Millisecond); err == nil {
		t.Error("fasthttp request through a hanging proxy succeeded")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("DoTimeout(200ms) took %v through the live client", elapsed)
	}

	start = time.Now()
	if resp, err := factory.GetHTTPClient(ClientPurposeAPI).Get("https://api.bifrost.test/resource"); err == nil {
		resp.Body.Close()
		t.Error("net/http request through a hanging proxy succeeded")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the 1s global proxy timeout took %v to end the request", elapsed)
	}
}

// TestHTTPClientFactoryNeverProxiesLocalOrMetadata pins that local and instance-metadata
// targets connect directly on every client kind, even with the proxy on.
func TestHTTPClientFactoryNeverProxiesLocalOrMetadata(t *testing.T) {
	for _, host := range []string{"169.254.169.254", "metadata.google.internal", "100.100.100.200", "fd00:ec2::254", "localhost", "127.0.0.1", "::1"} {
		if !IsLocalOrMetadataHost(host) {
			t.Errorf("IsLocalOrMetadataHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"login.microsoftonline.com", "10.0.0.5", "203.0.113.10"} {
		if IsLocalOrMetadataHost(host) {
			t.Errorf("IsLocalOrMetadataHost(%q) = true, want false", host)
		}
	}

	set := proxytest.NewSet(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer target.Close()
	factory := NewHTTPClientFactory(enabledFor(ClientPurposeSCIM, GlobalProxyTypeHTTP, "http://127.0.0.1:"+set.Config.Port()), noopTestLogger{})

	resp, err := factory.GetHTTPClient(ClientPurposeSCIM).Get(target.URL)
	if err != nil {
		t.Fatalf("net/http request to a loopback target failed: %v", err)
	}
	resp.Body.Close()

	req := fasthttp.AcquireRequest()
	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(fresp)
	req.SetRequestURI(target.URL)
	if err := factory.GetFasthttpClient(ClientPurposeSCIM).DoTimeout(req, fresp, 3*time.Second); err != nil {
		t.Fatalf("fasthttp request to a loopback target failed: %v", err)
	}

	conn, err := factory.GRPCDialer(ClientPurposeSCIM)(t.Context(), strings.TrimPrefix(target.URL, "http://"))
	if err != nil {
		t.Fatalf("gRPC dial to a loopback target failed: %v", err)
	}
	conn.Close()

	if seen := set.Config.Seen(); len(seen) != 0 {
		t.Errorf("the proxy saw %+v, want no requests for a loopback target", seen)
	}
}

// noopTestLogger satisfies schemas.Logger for factories built in tests.
type noopTestLogger struct{}

func (noopTestLogger) Debug(string, ...any)                   {}
func (noopTestLogger) Info(string, ...any)                    {}
func (noopTestLogger) Warn(string, ...any)                    {}
func (noopTestLogger) Error(string, ...any)                   {}
func (noopTestLogger) Fatal(string, ...any)                   {}
func (noopTestLogger) SetLevel(schemas.LogLevel)              {}
func (noopTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (noopTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// TestPolicyTransport_ProxiedTunnelIsBoundToTheCheckedAddress pins that a proxied
// request from a policy transport reaches the proxy as a tunnel to the address the
// policy checked, never as the hostname. The proxy would otherwise resolve the name
// again, and a DNS answer that changed after the check (rebinding) would let a target
// that passed as public reach an internal one. Plain http:// targets are tunneled too,
// so no request leaves bound only to a name.
func TestPolicyTransport_ProxiedTunnelIsBoundToTheCheckedAddress(t *testing.T) {
	set := proxytest.NewSet(t)
	factory := NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled:      true,
		Type:         GlobalProxyTypeHTTP,
		URL:          "http://127.0.0.1:" + set.Config.Port(),
		EnableForAPI: true,
	}, noopTestLogger{})
	resolver := hostResolver{
		"rebind.example":   {net.ParseIP("203.0.113.10")},
		"internal.example": {net.ParseIP("10.0.0.5")},
	}
	policy := NewDialPolicy(SSRFSafeDialContext(0), publicTargetCheck(resolver, nil))
	client := &http.Client{Transport: factory.PolicyTransport(ClientPurposeAPI, policy)}

	for _, tc := range []struct {
		url, want string
	}{
		{"https://rebind.example/hook", "203.0.113.10:443"},
		{"http://rebind.example/hook", "203.0.113.10:80"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			set.Reset()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, tc.url, nil)
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
			proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, tc.want, nil)
		})
	}

	t.Run("a target resolving to a private address never reaches the proxy", func(t *testing.T) {
		set.Reset()
		_, err := client.Get("https://internal.example/hook")
		if err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("expected the policy to refuse the target, got %v", err)
		}
		proxytest.AssertRoute(t, set, proxytest.Direct, "", nil)
	})
}

// TestDefaultHTTPClientFactoryRouting pins the process defaults (DefaultTransport,
// DefaultProxyFunc, DefaultGRPCDialer) that outbound call sites without a factory handle
// use: they follow the registered factory's global proxy for the purpose, fall back to
// http.DefaultTransport's own selector when the global proxy is off or no factory is
// registered, and resolve the factory per request, so clients built before the server
// registers it still follow it.
func TestDefaultHTTPClientFactoryRouting(t *testing.T) {
	set := proxytest.NewSet(t)
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })

	// Stand-in for an environment proxy: the selector http.DefaultTransport carries.
	envProxy, _ := url.Parse("http://127.0.0.1:" + set.EnvHTTPS.Port())
	defaultTransport := http.DefaultTransport.(*http.Transport)
	previous := defaultTransport.Proxy
	defaultTransport.Proxy = http.ProxyURL(envProxy)
	t.Cleanup(func() { defaultTransport.Proxy = previous })

	// Built before any factory is registered.
	client := &http.Client{Transport: DefaultTransport(ClientPurposeAPI)}
	proxyFunc := DefaultProxyFunc(ClientPurposeAPI)
	dialer := DefaultGRPCDialer(ClientPurposeAPI)
	req, _ := http.NewRequest(http.MethodGet, "https://api.bifrost.test/v1", nil)

	send := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.bifrost.test/v1", nil)
		if resp, err := client.Do(r); err == nil {
			resp.Body.Close()
		}
	}

	// No factory: exactly http.DefaultTransport.
	set.Reset()
	send()
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "env-https"}, "api.bifrost.test:443", nil)
	if got, _ := proxyFunc(req); got == nil || got.Host != envProxy.Host {
		t.Errorf("no factory: DefaultProxyFunc = %v, want the DefaultTransport selector's %v", got, envProxy)
	}

	// Factory with the global proxy on for API: every default follows it.
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled: true, Type: GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(),
		NoProxy: "bypass.bifrost.test", EnableForAPI: true,
	}, noopTestLogger{}))
	set.Reset()
	send()
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, "api.bifrost.test:443", nil)
	if got, _ := proxyFunc(req); got == nil || got.Port() != set.Config.Port() {
		t.Errorf("global proxy on: DefaultProxyFunc = %v, want the global proxy", got)
	}
	for _, host := range []string{"bypass.bifrost.test", "169.254.169.254", "localhost"} {
		direct, _ := http.NewRequest(http.MethodGet, "https://"+host+"/v1", nil)
		if got, _ := proxyFunc(direct); got != nil {
			t.Errorf("DefaultProxyFunc(%s) = %v, want a direct connection", host, got)
		}
	}
	set.Reset()
	if conn, err := dialer(t.Context(), "api.bifrost.test:443"); err == nil {
		conn.Close()
	}
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, "api.bifrost.test:443", nil)

	// Factory with the global proxy off for API: back to DefaultTransport's selector.
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled: true, Type: GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForSCIM: true,
	}, noopTestLogger{}))
	set.Reset()
	send()
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "env-https"}, "api.bifrost.test:443", nil)
}

// TestGRPCDialersConnectUnixSockets pins that the gRPC dialers connect a unix-socket
// target to the socket itself, never over TCP or through a proxy, with or without a
// registered factory and with the global proxy on. GRPCPassthroughTarget leaves unix:
// targets alone, and gRPC then hands a custom dialer "unix:///abs/path" or
// "unix:relative-path" (abstract sockets arrive as "\x00name"); an OTel collector
// listening on a unix socket must keep working once the OTel plugin uses these dialers.
func TestGRPCDialersConnectUnixSockets(t *testing.T) {
	set := proxytest.NewSet(t)
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })
	// A short directory: unix socket paths are capped near 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "grpcsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "otel.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on %s: %v", socket, err)
	}
	t.Cleanup(func() { listener.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	t.Chdir(dir)
	addrs := []string{"unix://" + socket, "unix:otel.sock"}
	if runtime.GOOS == "linux" {
		abstract, err := net.Listen("unix", "@bifrost-grpc-dialer-test")
		if err != nil {
			t.Fatalf("listen on abstract socket: %v", err)
		}
		t.Cleanup(func() { abstract.Close() })
		go func() {
			for {
				conn, err := abstract.Accept()
				if err != nil {
					return
				}
				accepted.Add(1)
				conn.Close()
			}
		}()
		addrs = append(addrs, "\x00bifrost-grpc-dialer-test")
	}

	proxied := NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled: true, Type: GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForAPI: true,
	}, noopTestLogger{})
	dialers := []struct {
		name  string
		setup func()
		dial  func(context.Context, string) (net.Conn, error)
	}{
		{"default dialer, no factory", func() { SetDefaultHTTPClientFactory(nil) }, DefaultGRPCDialer(ClientPurposeAPI)},
		{"default dialer, global proxy on", func() { SetDefaultHTTPClientFactory(proxied) }, DefaultGRPCDialer(ClientPurposeAPI)},
		{"factory dialer, global proxy on", func() {}, proxied.GRPCDialer(ClientPurposeAPI)},
	}
	for _, d := range dialers {
		for _, addr := range addrs {
			t.Run(d.name+"/"+strings.ReplaceAll(addr, "\x00", "@"), func(t *testing.T) {
				d.setup()
				set.Reset()
				before := accepted.Load()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				conn, err := d.dial(ctx, addr)
				if err != nil {
					t.Fatalf("dial %q: %v", addr, err)
				}
				conn.Close()
				deadline := time.Now().Add(2 * time.Second)
				for accepted.Load() == before && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if accepted.Load() == before {
					t.Fatalf("dial %q did not reach the unix socket", addr)
				}
				proxytest.AssertRoute(t, set, proxytest.Direct, "", nil)
			})
		}
	}
}

func TestGRPCPassthroughTarget(t *testing.T) {
	tests := map[string]string{
		"collector.example:4317":       "passthrough:///collector.example:4317",
		"10.0.0.9:4317":                "passthrough:///10.0.0.9:4317",
		"[::1]:4317":                   "passthrough:///[::1]:4317",
		"dns:///collector.example:443": "dns:///collector.example:443",
		"unix:/var/run/otel.sock":      "unix:/var/run/otel.sock",
	}
	for endpoint, want := range tests {
		if got := GRPCPassthroughTarget(endpoint); got != want {
			t.Errorf("GRPCPassthroughTarget(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

// TestHTTPClientFactoryApplyOptions pins that options applied to a factory after it
// handed out clients reach them: enterprise adds its SCIM header buffer sizes to the
// factory the config loader built.
func TestHTTPClientFactoryApplyOptions(t *testing.T) {
	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	live := factory.GetFasthttpClient(ClientPurposeSCIM)
	if inner := factory.currentFasthttpClient(ClientPurposeSCIM); inner.ReadBufferSize != 0 {
		t.Fatalf("ReadBufferSize = %d before any option, want fasthttp's default (0)", inner.ReadBufferSize)
	}
	factory.ApplyOptions(WithFasthttpBufferSizes(64*1024, 32*1024))
	inner := factory.currentFasthttpClient(ClientPurposeSCIM)
	if inner.ReadBufferSize != 64*1024 || inner.WriteBufferSize != 32*1024 {
		t.Errorf("SCIM inner client buffers = %d/%d, want 65536/32768", inner.ReadBufferSize, inner.WriteBufferSize)
	}
	if factory.GetFasthttpClient(ClientPurposeSCIM) != live {
		t.Error("ApplyOptions must keep the live client object")
	}
}

func TestDefaultHTTPClientFactoryGetter(t *testing.T) {
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })
	SetDefaultHTTPClientFactory(nil)
	if DefaultHTTPClientFactory() != nil {
		t.Fatal("no factory registered: want nil")
	}
	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	SetDefaultHTTPClientFactory(factory)
	if DefaultHTTPClientFactory() != factory {
		t.Fatal("want the registered factory")
	}
}

// TestLiveFasthttpClientHonorsDisablePathNormalizing pins that a copy of the live
// client with DisablePathNormalizing set still sends an escaped path segment (%2F)
// as written, while a client that did not ask for it keeps fasthttp's default
// normalization. The live client forwards to an inner client, and fasthttp applies
// the inner client's setting right before writing the request.
func TestLiveFasthttpClientHonorsDisablePathNormalizing(t *testing.T) {
	const escaped = "/guardrail/arn:aws:bedrock:us-east-1:123456789012:guardrail%2Ftest/version/1/apply"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan string, 4)
	go func() {
		_ = fasthttp.Serve(ln, func(ctx *fasthttp.RequestCtx) {
			received <- string(ctx.RequestURI())
		})
	}()
	t.Cleanup(func() { _ = ln.Close() })

	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	send := func(client *fasthttp.Client) string {
		t.Helper()
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI("http://" + ln.Addr().String() + escaped)
		if err := client.DoTimeout(req, resp, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		return <-received
	}

	live := factory.GetFasthttpClient(ClientPurposeAPI)
	raw := &fasthttp.Client{Transport: live.Transport, DisablePathNormalizing: true}

	if got := send(raw); got != escaped {
		t.Errorf("client with DisablePathNormalizing sent %q, want %q", got, escaped)
	}
	if got := send(live); got == escaped {
		t.Errorf("default client sent %q unchanged, want fasthttp's normalized path", got)
	}
}

// TestRawPathInnerClientFollowsProxyUpdates pins that UpdateProxyConfig drops the
// raw-path inner client along with the default one, so a request that keeps escaped
// path segments never reuses a client built for the previous proxy config.
func TestRawPathInnerClientFollowsProxyUpdates(t *testing.T) {
	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	key := fasthttpClientKey{purpose: ClientPurposeAPI, rawPath: true}

	first := factory.currentFasthttpClientFor(key)
	if !first.DisablePathNormalizing {
		t.Fatal("raw-path inner client must have DisablePathNormalizing set")
	}
	if factory.currentFasthttpClient(ClientPurposeAPI).DisablePathNormalizing {
		t.Fatal("default inner client must keep fasthttp's path normalization")
	}

	factory.UpdateProxyConfig(&GlobalProxyConfig{})
	if second := factory.currentFasthttpClientFor(key); second == first {
		t.Error("raw-path inner client survived UpdateProxyConfig")
	}
}

// TestGRPCGuardedProxyRebinding uses a real gRPC exchange through CONNECT.
// The mocked DNS record changes from public to private before a new connection.
func TestGRPCGuardedProxyRebinding(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(server, healthServer)
	go server.Serve(listener)
	defer server.Stop()
	var tunnels atomic.Int32
	var connectTarget atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Error("expected CONNECT")
			http.Error(w, "CONNECT required", 405)
			return
		}
		tunnels.Add(1)
		connectTarget.Store(r.Host)
		upstream, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		downstream, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		defer downstream.Close()
		defer upstream.Close()
		_, _ = downstream.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		done := make(chan struct{})
		go func() { _, _ = io.Copy(upstream, downstream); upstream.Close(); close(done) }()
		_, _ = io.Copy(downstream, upstream)
		downstream.Close()
		<-done
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	var private atomic.Bool
	var resolutions atomic.Int32
	var blocked atomic.Bool
	resolve := func(ctx context.Context, host string) ([]net.IP, error) {
		resolutions.Add(1)
		ip := net.ParseIP("203.0.113.10")
		if private.Load() {
			ip = net.ParseIP("10.0.0.10")
		}
		ips, err := publicTargetCheck(hostResolver{host: []net.IP{ip}}, nil)(ctx, host)
		if err != nil {
			blocked.Store(true)
		}
		return ips, err
	}
	policy := NewDialPolicy((&net.Dialer{}).DialContext, resolve)
	newClient := func() *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///agent.example:9000", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(), grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return policy.DialContext(ctx, "tcp", addr, proxyURL)
		}))
		require.NoError(t, err)
		return conn
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn := newClient()
	result, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, result.Status)
	require.Equal(t, "203.0.113.10:9000", connectTarget.Load())
	require.EqualValues(t, 1, tunnels.Load())
	conn.Close()
	private.Store(true)
	conn = newClient()
	defer conn.Close()
	ctx2, cancel2 := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel2()
	_, err = healthpb.NewHealthClient(conn).Check(ctx2, &healthpb.HealthCheckRequest{})
	require.Error(t, err)
	require.True(t, blocked.Load(), "private DNS answer must be rejected by policy")
	require.GreaterOrEqual(t, resolutions.Load(), int32(2))
	require.EqualValues(t, 1, tunnels.Load(), "private answer must not reach CONNECT proxy")
}

// tlsTarget is an HTTPS server for upstream.test whose certificate is signed by a CA
// generated for the test, standing in for a provider (or a TLS-inspecting proxy's forged
// certificate for it). caPEM is that CA.
func tlsTarget(t *testing.T) (addr, caPEM string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "target test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "upstream.test"}, DNSNames: []string{"upstream.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
}

// tunnelingHTTPSProxy is an https:// forward proxy (httptest's certificate, which no
// system trusts) that tunnels every CONNECT to upstreamAddr. caPEM is its certificate.
func tunnelingHTTPSProxy(t *testing.T, upstreamAddr string) (proxyURL, caPEM string) {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", upstreamAddr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(upstream, conn); upstream.Close() }()
		go func() { _, _ = io.Copy(conn, upstream); conn.Close() }()
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	return "https://" + server.Listener.Addr().String(), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

// TestGlobalProxyTLSScope pins what the global proxy's TLS settings cover, for the
// factory's fasthttp and net/http clients. skip_tls_verify skips only the certificate of
// the https:// proxy itself: targets reached through the proxy are always verified, so a
// TLS-inspecting proxy cannot pass off a forged certificate. ca_cert_pem is trusted for
// both hops: the proxy's own certificate and certificates through the proxy (a
// TLS-inspecting proxy's CA).
func TestGlobalProxyTLSScope(t *testing.T) {
	targetAddr, targetCA := tlsTarget(t)
	proxyURL, proxyCA := tunnelingHTTPSProxy(t, targetAddr)
	_, targetPort, _ := net.SplitHostPort(targetAddr)
	targetURL := "https://upstream.test:" + targetPort + "/"

	for _, tc := range []struct {
		name    string
		skip    bool
		caPEM   string
		wantErr string
	}{
		{"skip covers the proxy hop only, not the target", true, "", "certificate"},
		{"skip for the hop, target verified by the proxy CA", true, targetCA, ""},
		{"no skip: the CA verifies the proxy and the target", false, proxyCA + targetCA, ""},
		{"no skip, CA for the target only: the proxy hop is verified and refused", false, targetCA, "certificate"},
	} {
		cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
		cfg.SkipTLSVerify = tc.skip
		cfg.CACertPEM = tc.caPEM
		factory := NewHTTPClientFactory(cfg, noopTestLogger{})

		t.Run("fasthttp/"+tc.name, func(t *testing.T) {
			req := fasthttp.AcquireRequest()
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI(targetURL)
			assertTLSOutcome(t, factory.GetFasthttpClient(ClientPurposeAPI).DoTimeout(req, resp, 5*time.Second), tc.wantErr)
		})
		t.Run("net/http/"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			resp, err := factory.GetHTTPClient(ClientPurposeAPI).Do(r)
			if err == nil {
				resp.Body.Close()
			}
			assertTLSOutcome(t, err, tc.wantErr)
		})
	}
}

func assertTLSOutcome(t *testing.T, err error, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("request succeeded, want a %q failure: an unverified certificate was accepted", wantErr)
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("got %v, want a %q failure", err, wantErr)
	}
}

// TestGlobalProxyCAFollowsUpdates pins that clients handed out before a CA was added
// trust it on their next request: the settings page adds the CA to a running server
// through UpdateProxyConfig, and callers keep their factory clients for life.
func TestGlobalProxyCAFollowsUpdates(t *testing.T) {
	targetAddr, targetCA := tlsTarget(t)
	proxyURL, proxyCA := tunnelingHTTPSProxy(t, targetAddr)
	_, targetPort, _ := net.SplitHostPort(targetAddr)
	targetURL := "https://upstream.test:" + targetPort + "/"

	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})
	fasthttpClient := factory.GetFasthttpClient(ClientPurposeAPI)
	httpClient := factory.GetHTTPClient(ClientPurposeAPI)
	send := func() (error, error) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI(targetURL)
		fastErr := fasthttpClient.DoTimeout(req, resp, 5*time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		res, httpErr := httpClient.Do(r)
		if httpErr == nil {
			res.Body.Close()
		}
		return fastErr, httpErr
	}

	if fastErr, httpErr := send(); fastErr == nil || httpErr == nil {
		t.Fatalf("without the CA both requests must fail verification, got fasthttp=%v net/http=%v", fastErr, httpErr)
	}
	updated := *cfg
	updated.CACertPEM = proxyCA + targetCA
	factory.UpdateProxyConfig(&updated)
	if fastErr, httpErr := send(); fastErr != nil || httpErr != nil {
		t.Fatalf("after adding the CA both requests must pass, got fasthttp=%v net/http=%v", fastErr, httpErr)
	}
}

// TestDefaultProxyRouteReadsOneConfig pins the whole proxy decision for one
// request: the global proxy's URL comes with the config it was read from and that
// config's CA roots and hop TLS; no_proxy and local targets connect directly; with
// the global proxy off for the purpose, or no factory, the environment decides and
// no global settings come with it.
func TestDefaultProxyRouteReadsOneConfig(t *testing.T) {
	_, caPEM := tlsTarget(t)
	config := &GlobalProxyConfig{
		Enabled: true, Type: GlobalProxyTypeHTTP, URL: "https://proxy.internal:3128", EnableForAPI: true,
		NoProxy: "internal.example.com", CACertPEM: caPEM, SkipTLSVerify: true,
	}
	factory := NewHTTPClientFactory(config, nil)
	SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })
	request := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		require.NoError(t, err)
		return req
	}

	route, err := DefaultProxyRoute(ClientPurposeAPI, request("https://auth.example.com/token"))
	require.NoError(t, err)
	require.NotNil(t, route.URL)
	require.Equal(t, "proxy.internal:3128", route.URL.Host)
	require.Same(t, factory.GetProxyConfig(), route.Global, "the route carries the config its URL was read from")
	require.NotNil(t, route.Roots, "the route carries that config's CA roots")
	hop := route.HopTLS()
	require.NotNil(t, hop)
	require.True(t, hop.InsecureSkipVerify, "skip_tls_verify applies to the hop to the proxy")
	require.Same(t, route.Roots, hop.RootCAs)
	for _, raw := range []string{"http://proxy.internal:3128", "socks5://proxy.internal:1080"} {
		plain, err := url.Parse(raw)
		require.NoError(t, err)
		require.Nil(t, ProxyRoute{URL: plain, Global: config, Roots: route.Roots}.HopTLS(), "%s: a proxy not reached over TLS gets no hop TLS", raw)
	}

	for _, raw := range []string{"https://internal.example.com/token", "http://localhost:8080/token", "http://127.0.0.1/token"} {
		route, err := DefaultProxyRoute(ClientPurposeAPI, request(raw))
		require.NoError(t, err, raw)
		require.Equal(t, ProxyRoute{}, route, raw)
	}

	// Stand-in for an environment proxy: the selector http.DefaultTransport carries.
	envProxy, err := url.Parse("http://env-proxy.internal:8080")
	require.NoError(t, err)
	defaultTransport := http.DefaultTransport.(*http.Transport)
	previous := defaultTransport.Proxy
	defaultTransport.Proxy = http.ProxyURL(envProxy)
	t.Cleanup(func() { defaultTransport.Proxy = previous })

	SetDefaultHTTPClientFactory(NewHTTPClientFactory(&GlobalProxyConfig{Enabled: true, Type: GlobalProxyTypeHTTP, URL: "http://proxy.internal:3128", EnableForInference: true}, nil))
	route, err = DefaultProxyRoute(ClientPurposeAPI, request("https://auth.example.com/token"))
	require.NoError(t, err)
	require.Equal(t, envProxy, route.URL, "the environment decides when the global proxy is off for the purpose")
	require.Nil(t, route.Global, "a global proxy off for the purpose contributes nothing")
	require.Nil(t, route.Roots)
	require.Nil(t, route.HopTLS(), "an environment proxy is verified against the system roots")

	SetDefaultHTTPClientFactory(nil)
	route, err = DefaultProxyRoute(ClientPurposeAPI, request("https://auth.example.com/token"))
	require.NoError(t, err)
	require.Equal(t, ProxyRoute{URL: envProxy}, route, "with no factory the environment decides")
}

// caSignedTarget is an HTTPS server whose certificate, for upstream.test and
// 127.0.0.1, is signed by a CA generated for the test. caPEM is that CA, which
// the tests configure as the proxy's CA.
func caSignedTarget(t testing.TB) (addr, caPEM string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "proxy test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "upstream.test"},
		DNSNames: []string{"upstream.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
}

// directFasthttpGet sends one GET through client and returns its error.
func directFasthttpGet(client *fasthttp.Client, target string) error {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI(target)
	return client.DoTimeout(req, resp, 5*time.Second)
}

// directHTTPGet sends one GET through rt and returns its error.
func directHTTPGet(t *testing.T, rt http.RoundTripper, target string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	resp, err := rt.RoundTrip(r)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

// TestProxyCAIsNotTrustedForDirectConnections: the proxy's CA verifies only
// connections that go through the proxy. A connection that goes direct (the
// proxy off for the client's purpose, a local target, a no_proxy host) is
// verified against the target's own roots, so a certificate signed only by the
// proxy CA is refused there.
func TestProxyCAIsNotTrustedForDirectConnections(t *testing.T) {
	targetAddr, proxyCA := caSignedTarget(t)
	_, port, _ := net.SplitHostPort(targetAddr)
	local := "https://127.0.0.1:" + port + "/"

	offForPurpose := enabledFor(ClientPurposeInference, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
	offForPurpose.CACertPEM = proxyCA
	onForPurpose := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
	onForPurpose.CACertPEM = proxyCA
	onForPurpose.NoProxy = "upstream.test"

	for name, cfg := range map[string]*GlobalProxyConfig{"proxy off for the purpose": offForPurpose, "local target": onForPurpose} {
		factory := NewHTTPClientFactory(cfg, noopTestLogger{})
		t.Run("fasthttp/"+name, func(t *testing.T) {
			assertTLSOutcome(t, directFasthttpGet(factory.GetFasthttpClient(ClientPurposeAPI), local), "certificate")
		})
		t.Run("net/http/"+name, func(t *testing.T) {
			assertTLSOutcome(t, directHTTPGet(t, factory.GetHTTPClient(ClientPurposeAPI).Transport, local), "certificate")
		})
	}

	resolveToLoopback(t, "upstream.test")
	noProxyHost := "https://upstream.test:" + port + "/"
	noProxyFactory := NewHTTPClientFactory(onForPurpose, noopTestLogger{})
	t.Run("fasthttp/no_proxy host", func(t *testing.T) {
		assertTLSOutcome(t, directFasthttpGet(noProxyFactory.GetFasthttpClient(ClientPurposeAPI), noProxyHost), "certificate")
	})
	t.Run("net/http/no_proxy host", func(t *testing.T) {
		assertTLSOutcome(t, directHTTPGet(t, noProxyFactory.GetHTTPClient(ClientPurposeAPI).Transport, noProxyHost), "certificate")
	})

	t.Run("policy transport/no_proxy host", func(t *testing.T) {
		factory := NewHTTPClientFactory(onForPurpose, noopTestLogger{})
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		policy := NewDialPolicy(func(ctx context.Context, netw, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, netw, targetAddr)
		}, func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil })
		assertTLSOutcome(t, directHTTPGet(t, factory.PolicyTransport(ClientPurposeAPI, policy), "https://upstream.test:"+port+"/"), "certificate")
	})
}

// TestProxyCAStopsBeingTrustedWhenThePurposeIsTurnedOff: a client handed out
// while the proxy served its purpose stops trusting the proxy CA once an update
// turns the proxy off for that purpose.
func TestProxyCAStopsBeingTrustedWhenThePurposeIsTurnedOff(t *testing.T) {
	targetAddr, proxyCA := caSignedTarget(t)
	_, port, _ := net.SplitHostPort(targetAddr)
	local := "https://127.0.0.1:" + port + "/"
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
	cfg.CACertPEM = proxyCA
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})
	fast := factory.GetFasthttpClient(ClientPurposeAPI)
	std := factory.GetHTTPClient(ClientPurposeAPI)

	updated := *cfg
	updated.EnableForAPI = false
	updated.EnableForInference = true
	factory.UpdateProxyConfig(&updated)
	assertTLSOutcome(t, directFasthttpGet(fast, local), "certificate")
	assertTLSOutcome(t, directHTTPGet(t, std.Transport, local), "certificate")
}

// TestDirectConnectionsKeepTheTargetsOwnRoots: a direct connection verified
// against the roots its caller supplied still succeeds with a proxy CA
// configured, with the proxy on or off for the purpose.
func TestDirectConnectionsKeepTheTargetsOwnRoots(t *testing.T) {
	targetAddr, targetCA := caSignedTarget(t)
	_, otherCA := caSignedTarget(t)
	_, port, _ := net.SplitHostPort(targetAddr)
	local := "https://127.0.0.1:" + port + "/"
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(targetCA)))

	for name, purpose := range map[string]ClientPurpose{"proxy on for the purpose": ClientPurposeAPI, "proxy off for the purpose": ClientPurposeInference} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledFor(purpose, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
			cfg.CACertPEM = otherCA
			factory := NewHTTPClientFactory(cfg, noopTestLogger{})
			client := factory.HTTPClientWithTLS(ClientPurposeAPI, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})
			assertTLSOutcome(t, directHTTPGet(t, client.Transport, local), "")
		})
	}
}

// BenchmarkHTTPClientFactoryClientGet measures handing out factory clients,
// picking the proxy URL, and the per-request route pick of a net/http client
// whose proxy has a CA (routeSplitTransport) against a populated no_proxy list,
// for a proxied host and a no_proxy host.
func BenchmarkHTTPClientFactoryClientGet(b *testing.B) {
	_, proxyCA := caSignedTarget(b)
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
	cfg.NoProxy = "internal.example.com,.svc,*.corp.example,metadata.local"
	cfg.CACertPEM = proxyCA
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})
	b.Run("fasthttp", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = factory.GetFasthttpClient(ClientPurposeAPI)
		}
	})
	b.Run("net/http", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = factory.GetHTTPClient(ClientPurposeAPI)
		}
	})
	b.Run("route", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = factory.ProxyURLForPurpose(ClientPurposeAPI)
		}
	})
	split, ok := factory.currentHTTPClient(httpClientKey{purpose: ClientPurposeAPI}).Transport.(*routeSplitTransport)
	if !ok {
		b.Fatal("a proxy with a CA builds a route-split transport")
	}
	for name, target := range map[string]string{"proxied host": "https://api.example.com/v1", "no_proxy host": "https://svc.internal.example.com/v1"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		b.Run("route split/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = split.transportFor(req)
			}
		})
	}
}

// TestFasthttpHostClientsTrustTheProxyCAOnlyOnTheirProxiedRoute: each per-host
// fasthttp client gets the TLS config of its own route: a host reached through
// the proxy trusts the proxy CA, a no_proxy, local or metadata host keeps the
// client's default roots. The hook is set only when the proxy serves the
// purpose and has a CA.
func TestFasthttpHostClientsTrustTheProxyCAOnlyOnTheirProxiedRoute(t *testing.T) {
	_, proxyCA := caSignedTarget(t)
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://127.0.0.1:1")
	cfg.CACertPEM = proxyCA
	cfg.NoProxy = "upstream.test,.internal.example.com"
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})

	factory.mu.Lock()
	client := factory.createFasthttpClient(ClientPurposeAPI)
	off := factory.createFasthttpClient(ClientPurposeInference)
	factory.mu.Unlock()
	require.NotNil(t, client.ConfigureClient, "a proxied purpose with a CA decides TLS per host")
	require.Nil(t, off.ConfigureClient, "a purpose the proxy does not serve never trusts the CA")
	require.Nil(t, off.TLSConfig.RootCAs)

	for addr, proxied := range map[string]bool{
		"api.example.com:443":           true,
		"upstream.test:443":             false,
		"svc.internal.example.com:8443": false,
		"127.0.0.1:443":                 false,
		"169.254.169.254:80":            false,
	} {
		t.Run(addr, func(t *testing.T) {
			hc := &fasthttp.HostClient{Addr: addr, TLSConfig: client.TLSConfig}
			require.NoError(t, client.ConfigureClient(hc))
			if proxied {
				require.NotNil(t, hc.TLSConfig.RootCAs, "a proxied host trusts the proxy CA")
			} else {
				require.Same(t, client.TLSConfig, hc.TLSConfig, "a direct host keeps the default roots")
				require.Nil(t, hc.TLSConfig.RootCAs)
			}
		})
	}
}

// testCA is a certificate authority generated for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

// newTestCA generates a CA.
func newTestCA(t testing.TB) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "route test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// serveSignedBy starts an HTTPS server for upstream.test and 127.0.0.1 whose
// certificate ca signs, and returns its address.
func serveSignedBy(t testing.TB, ca testCA, handler http.Handler) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "upstream.test"},
		DNSNames: []string{"upstream.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// fixedTunnelProxy is a plain HTTP proxy that answers every CONNECT by tunneling
// to target, whatever host the client named, and counts the tunnels it opened.
func fixedTunnelProxy(t testing.TB, target string) (string, *atomic.Int32) {
	t.Helper()
	var tunnels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		tunnels.Add(1)
		w.WriteHeader(http.StatusOK)
		client, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		go func() { _, _ = io.Copy(upstream, buffered); upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); client.Close() }()
	}))
	t.Cleanup(server.Close)
	return server.URL, &tunnels
}

// TestRetainedHandlesFollowARouteChange: handles that already reached a
// non-local host through the proxy go direct for it once no_proxy names it, so
// the proxy sees no new tunnel and the proxy CA no longer verifies it.
func TestRetainedHandlesFollowARouteChange(t *testing.T) {
	ca := newTestCA(t)
	target := serveSignedBy(t, ca, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	proxyURL, tunnels := fixedTunnelProxy(t, target)
	_, port, _ := net.SplitHostPort(target)
	targetURL := "https://upstream.test:" + port + "/"

	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
	cfg.CACertPEM = ca.pem
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})
	fast := factory.GetFasthttpClient(ClientPurposeAPI)
	std := factory.GetHTTPClient(ClientPurposeAPI)

	assertTLSOutcome(t, directFasthttpGet(fast, targetURL), "")
	assertTLSOutcome(t, directHTTPGet(t, std.Transport, targetURL), "")
	warm := tunnels.Load()
	require.Positive(t, warm, "the warm requests went through the proxy")

	resolveToLoopback(t, "upstream.test")
	updated := *cfg
	updated.NoProxy = "upstream.test"
	factory.UpdateProxyConfig(&updated)
	assertTLSOutcome(t, directFasthttpGet(fast, targetURL), "certificate")
	assertTLSOutcome(t, directHTTPGet(t, std.Transport, targetURL), "certificate")

	// The direct route reaches the target: its own roots verify it there.
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	trusted := factory.HTTPClientWithTLS(ClientPurposeAPI, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})
	assertTLSOutcome(t, directHTTPGet(t, trusted.Transport, targetURL), "")
	assertTLSOutcome(t, directFasthttpGet(&fasthttp.Client{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}, targetURL), "")
	require.Equal(t, warm, tunnels.Load(), "a request for a no_proxy host still went through the proxy")
}

// resolveToLoopback answers lookups of host with 127.0.0.1 for the rest of the
// test, so a direct dial to it reaches a local fixture. Every other name gets
// no answer. It replaces net.DefaultResolver, so the test must not run in parallel.
func resolveToLoopback(t *testing.T, host string) {
	t.Helper()
	original := net.DefaultResolver
	name := dnsmessage.MustNewName(host + ".")
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var length [2]byte
			if _, err := io.ReadFull(server, length[:]); err != nil {
				return
			}
			body := make([]byte, binary.BigEndian.Uint16(length[:]))
			if _, err := io.ReadFull(server, body); err != nil {
				return
			}
			var query dnsmessage.Message
			if err := query.Unpack(body); err != nil {
				return
			}
			response := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true, Authoritative: true, RecursionAvailable: true}, Questions: query.Questions}
			for _, question := range query.Questions {
				if question.Type == dnsmessage.TypeA && strings.EqualFold(question.Name.String(), name.String()) {
					response.Answers = append(response.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
						Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
					})
				}
			}
			packet, err := response.Pack()
			if err != nil {
				return
			}
			binary.BigEndian.PutUint16(length[:], uint16(len(packet)))
			_, _ = server.Write(append(length[:], packet...))
		}()
		return client, nil
	}}
	t.Cleanup(func() { net.DefaultResolver = original })
}

// TestRedirectsAcrossRouteScopesKeepEachHopsTrust: a redirect from a proxied
// host to a direct one is verified without the proxy CA, and one from a direct
// host to a proxied one is verified with it, since every hop picks its own route.
func TestRedirectsAcrossRouteScopesKeepEachHopsTrust(t *testing.T) {
	proxyCA := newTestCA(t)
	directCA := newTestCA(t)
	directTarget := serveSignedBy(t, proxyCA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	proxied := serveSignedBy(t, proxyCA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/to-direct" {
			http.Redirect(w, r, "https://"+directTarget+"/", http.StatusFound)
			return
		}
		w.Header().Set("X-Served-By", "proxied")
	}))
	proxyURL, tunnels := fixedTunnelProxy(t, proxied)
	_, proxiedPort, _ := net.SplitHostPort(proxied)
	directStart := serveSignedBy(t, directCA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://upstream.test:"+proxiedPort+"/landing", http.StatusFound)
	}))

	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
	cfg.CACertPEM = proxyCA.pem
	factory := NewHTTPClientFactory(cfg, noopTestLogger{})
	roots := x509.NewCertPool()
	roots.AddCert(directCA.cert)
	client := factory.HTTPClientWithTLS(ClientPurposeAPI, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})

	t.Run("proxied to direct", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://upstream.test:"+proxiedPort+"/to-direct", nil)
		resp, err := client.Do(r)
		if err == nil {
			resp.Body.Close()
		}
		assertTLSOutcome(t, err, "certificate")
	})
	t.Run("direct to proxied", func(t *testing.T) {
		client.CloseIdleConnections() // so the proxied hop opens a tunnel of its own
		before := tunnels.Load()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+directStart+"/", nil)
		resp, err := client.Do(r)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, "proxied", resp.Header.Get("X-Served-By"))
		require.Greater(t, tunnels.Load(), before, "the proxied hop did not go through the proxy")
	})
}

// TestIsLocalOrMetadataHostKeepsIPLiteralsAndNames: IP literals are still
// classified after the name precheck, and names are never parsed as IPs.
func TestIsLocalOrMetadataHostKeepsIPLiteralsAndNames(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "169.254.169.254": true, "fe80::1": true, "localhost": true,
		"metadata.google.internal": true, "10.0.0.5": false, "8.8.8.8": false, "api.example.com": false,
		"1example.com": false, "": false,
	} {
		require.Equal(t, want, IsLocalOrMetadataHost(host), host)
	}
}

// tunnelProxy starts a CONNECT proxy that tunnels every target to targetAddr and
// counts the tunnels it opened, so a test can send a request for any host name to a
// local TLS server through it.
func tunnelProxy(t *testing.T, targetAddr string) (*url.URL, *atomic.Int32) {
	t.Helper()
	var tunnels atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				req, err := http.ReadRequest(reader)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				upstream, err := net.Dial("tcp", targetAddr)
				if err != nil {
					return
				}
				defer upstream.Close()
				tunnels.Add(1)
				_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(conn, upstream)
			}(conn)
		}
	}()
	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	return proxyURL, &tunnels
}

// TestProxiedTLSWithoutAProxyCAVerifiesAgainstTheTargetsRoots pins that with no proxy
// CA configured, an HTTPS request tunnelled through the global proxy or through the
// environment proxy is verified against the roots its caller supplied and succeeds:
// the factory client, and a transport built elsewhere on DefaultProxyFunc (the MCP
// client path), with the global proxy on, and that transport with the global proxy
// off and an environment proxy set.
func TestProxiedTLSWithoutAProxyCAVerifiesAgainstTheTargetsRoots(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(target.Close)
	roots := x509.NewCertPool()
	roots.AddCert(target.Certificate())
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())
	targetURL := "https://example.com:" + port + "/"
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })

	get := func(t *testing.T, rt http.RoundTripper) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err, "the target's own roots must verify it through the tunnel")
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "ok", string(body))
	}
	mcpStyle := func(purpose ClientPurpose) http.RoundTripper {
		return &http.Transport{Proxy: DefaultProxyFunc(purpose), TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	}

	t.Run("global proxy, factory client", func(t *testing.T) {
		proxyURL, tunnels := tunnelProxy(t, target.Listener.Addr().String())
		factory := NewHTTPClientFactory(enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL.String()), noopTestLogger{})
		get(t, factory.HTTPClientWithTLS(ClientPurposeAPI, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}).Transport)
		require.Equal(t, int32(1), tunnels.Load(), "the request goes through the global proxy")
	})
	t.Run("global proxy, transport on DefaultProxyFunc", func(t *testing.T) {
		proxyURL, tunnels := tunnelProxy(t, target.Listener.Addr().String())
		SetDefaultHTTPClientFactory(NewHTTPClientFactory(enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL.String()), noopTestLogger{}))
		get(t, mcpStyle(ClientPurposeAPI))
		require.Equal(t, int32(1), tunnels.Load(), "the request goes through the global proxy")
	})
	t.Run("environment proxy, global proxy off", func(t *testing.T) {
		proxyURL, tunnels := tunnelProxy(t, target.Listener.Addr().String())
		defaultTransport := http.DefaultTransport.(*http.Transport)
		previous := defaultTransport.Proxy
		defaultTransport.Proxy = http.ProxyURL(proxyURL)
		t.Cleanup(func() { defaultTransport.Proxy = previous })
		SetDefaultHTTPClientFactory(NewHTTPClientFactory(nil, noopTestLogger{}))
		get(t, mcpStyle(ClientPurposeAPI))
		require.Equal(t, int32(1), tunnels.Load(), "the request goes through the environment proxy")
	})
}

// TestRouteSplitSendsAnInternationalizedNoProxyHostDirect: a no_proxy entry
// in either spelling of an internationalized host takes the request off the
// proxy: the route pick (from the URL's Unicode or ASCII host) and the direct
// dialer (from the ASCII address net/http dials) agree, so the proxy is never
// used for it.
func TestRouteSplitSendsAnInternationalizedNoProxyHostDirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "target")
	}))
	defer target.Close()
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.Header().Set("X-Served-By", "proxy")
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())

	for _, tc := range []struct{ name, urlHost, noProxy string }{
		{"unicode URL, ASCII entry", "bücher.example", "xn--bcher-kva.example"},
		{"ASCII URL, unicode entry", "xn--bcher-kva.example", "bücher.example"},
		{"mixed case URL with a trailing dot", "BÜCHER.example.", "xn--bcher-kva.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dialed []string
			dial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
				dialed = append(dialed, addr)
				return (&net.Dialer{}).DialContext(ctx, netw, target.Listener.Addr().String())
			}
			rt := splitByRoute(&http.Transport{Proxy: http.ProxyURL(proxyURL)}, nil, dial, &GlobalProxyConfig{NoProxy: tc.noProxy})
			defer rt.CloseIdleConnections()
			req, _ := http.NewRequest(http.MethodGet, "http://"+tc.urlHost+":"+port+"/", nil)
			resp, err := (&http.Client{Transport: rt}).Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			resp.Body.Close()
			if got := resp.Header.Get("X-Served-By"); got != "target" || proxied.Load() != 0 {
				t.Fatalf("served by %q, proxy used %d times: a no_proxy host went through the proxy", got, proxied.Load())
			}
			if len(dialed) != 1 || normalizeRouteHost(DialAddrHost(dialed[0])) != "xn--bcher-kva.example" {
				t.Fatalf("direct dials = %v, want one to the ASCII host", dialed)
			}
		})
	}
}

// TestAnIDNAEquivalentOfALocalNameConnectsDirectly: a host that the IDNA lookup maps
// to a local or metadata name connects directly with an empty no_proxy list, on the
// net/http route split (direct transport, direct trust) and in the fasthttp per-host
// TLS hook (the proxy roots are not given to it), the same as its ASCII spelling.
func TestAnIDNAEquivalentOfALocalNameConnectsDirectly(t *testing.T) {
	cfg := installedProxyConfig(&GlobalProxyConfig{})
	directTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	proxiedTLS := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "proxied"}
	rt := splitByRoute(&http.Transport{}, directTLS, (&net.Dialer{}).DialContext, cfg)
	defer rt.CloseIdleConnections()
	hook := proxiedHostTLS(cfg, proxiedTLS)
	for _, host := range []string{"ｌｏｃａｌｈｏｓｔ", "ＬＯＣＡＬＨＯＳＴ", "localhost。", "metadata．google．internal"} {
		req, err := http.NewRequest(http.MethodGet, "https://"+host+":8443/", nil)
		if err != nil {
			t.Fatalf("%q: %v", host, err)
		}
		if got := rt.transportFor(req); got != rt.direct || got.TLSClientConfig != directTLS {
			t.Errorf("%q: picked the proxied transport, want the direct one with the direct trust", host)
		}
		hc := &fasthttp.HostClient{Addr: host + ":8443"}
		if err := hook(hc); err != nil {
			t.Fatalf("%q: %v", host, err)
		}
		if hc.TLSConfig == proxiedTLS {
			t.Errorf("%q: the per-host client was given the proxy roots", host)
		}
	}
}

// TestDirectDialsUseTheASCIIFormOfAnInternationalizedHost: a host that the IDNA
// lookup maps to a local name connects directly behind a proxy, and the direct dial
// goes to the ASCII form, as net/http dials it: a fasthttp request to
// http://ｌｏｃａｌｈｏｓｔ:<port>/ reaches the local server, and so does a gRPC dial to
// ｌｏｃａｌｈｏｓｔ:<port>. The proxy itself is unreachable, so neither can go through it.
func TestDirectDialsUseTheASCIIFormOfAnInternationalizedHost(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("direct"))
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())
	for _, purpose := range []ClientPurpose{ClientPurposeAPI, ClientPurposeInference} {
		factory := NewHTTPClientFactory(enabledFor(purpose, GlobalProxyTypeHTTP, "http://127.0.0.1:1"), noopTestLogger{})
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		req.SetRequestURI("http://ｌｏｃａｌｈｏｓｔ:" + port + "/")
		err := factory.GetFasthttpClient(purpose).DoTimeout(req, resp, 5*time.Second)
		if err != nil {
			t.Errorf("%s: fasthttp request to the internationalized local name: %v", purpose, err)
		} else if got := string(resp.Body()); got != "direct" {
			t.Errorf("%s: body %q, want the local server's", purpose, got)
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := factory.GRPCDialer(purpose)(ctx, "ｌｏｃａｌｈｏｓｔ:"+port)
		cancel()
		if err != nil {
			t.Errorf("%s: gRPC dial to the internationalized local name: %v", purpose, err)
			continue
		}
		_ = conn.Close()
	}
}

// TestFasthttpTLSNameIsTheASCIIFormOfAnInternationalizedHost: the per-host TLS
// config names the server by the ASCII form of an internationalized host, the name
// the connection is dialed by, on the direct route and on the proxied one (which
// keeps the proxy's roots); an ASCII host keeps the config it was given.
func TestFasthttpTLSNameIsTheASCIIFormOfAnInternationalizedHost(t *testing.T) {
	cfg := installedProxyConfig(&GlobalProxyConfig{})
	roots := x509.NewCertPool()
	proxiedTLS := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	hook := proxiedHostTLS(cfg, proxiedTLS)
	for _, tc := range []struct{ addr, want string }{
		{"ｌｏｃａｌｈｏｓｔ:443", "localhost"},
		{"bücher.example:443", "xn--bcher-kva.example"},
	} {
		hc := &fasthttp.HostClient{Addr: tc.addr}
		if err := hook(hc); err != nil {
			t.Fatalf("%s: %v", tc.addr, err)
		}
		if hc.TLSConfig == nil || hc.TLSConfig.ServerName != tc.want {
			t.Errorf("%s: TLS server name %v, want %q", tc.addr, hc.TLSConfig, tc.want)
		}
	}
	hc := &fasthttp.HostClient{Addr: "bücher.example:443"}
	_ = hook(hc)
	if hc.TLSConfig == nil || hc.TLSConfig.RootCAs != roots {
		t.Error("the proxied route lost the proxy's roots")
	}
	plain := &fasthttp.HostClient{Addr: "api.example:443"}
	_ = hook(plain)
	if plain.TLSConfig != proxiedTLS {
		t.Error("an ASCII proxied host did not keep the proxied config as given")
	}
}
