package websocket

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startTestHTTPProxy starts a minimal CONNECT-based forward proxy. Used to prove that a
// configured HTTP proxy actually sits in the WebSocket dial path (via the CONNECT tunnel),
// not just that a Dialer.Proxy func was set.
func startTestHTTPProxy(t *testing.T) (proxyURL string, connectCount *atomic.Int32) {
	t.Helper()
	var count atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT supported", http.StatusMethodNotAllowed)
			return
		}
		count.Add(1)

		destConn, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer destConn.Close()

		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		clientConn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer clientConn.Close()

		if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			return
		}

		go io.Copy(destConn, clientConn) //nolint:errcheck
		io.Copy(clientConn, destConn)    //nolint:errcheck
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL, &count
}

func startTestWSServer(t *testing.T) *httptest.Server {
	t.Helper()
	upgrader := ws.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			conn.WriteMessage(mt, msg)
		}
	}))
	return server
}

func TestPoolGetAndReturn(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	// Get a new connection (pool is empty, should dial)
	conn, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, conn)
	assert.Equal(t, schemas.OpenAI, conn.Provider())
	assert.Equal(t, "test-key", conn.KeyID())
	assert.False(t, conn.IsClosed())

	// Return to pool
	pool.Return(conn)

	// Get again — should reuse the same connection
	conn2, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, conn2)
	assert.Same(t, conn, conn2)
	pool.Return(conn2)
}

func TestPoolMaxIdlePerKey(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                2,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	// Get 3 connections
	var conns []*UpstreamConn
	for range 3 {
		conn, err := pool.Get(context.Background(), key, nil, nil)
		require.NoError(t, err)
		conns = append(conns, conn)
	}

	// Return all 3 — only 2 should be kept (MaxIdlePerKey=2)
	for _, conn := range conns {
		pool.Return(conn)
	}

	pool.mu.Lock()
	idleCount := len(pool.idle[key])
	pool.mu.Unlock()

	assert.Equal(t, 2, idleCount)
}

func TestPoolClose(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{}
	config.CheckAndSetDefaults()
	pool := NewPool(config)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	conn, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	pool.Close()

	// Getting from a closed pool should fail
	_, err = pool.Get(context.Background(), key, nil, nil)
	assert.Error(t, err)
}

func TestPoolDialIncludesHandshakeDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid websocket token"))
	}))
	defer server.Close()

	config := &schemas.WSPoolConfig{}
	config.CheckAndSetDefaults()
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	_, err := pool.Get(context.Background(), key, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401 Unauthorized")
	assert.Contains(t, err.Error(), "invalid websocket token")
}

func TestDialUpstreamCloseDoesNotAffectPoolCapacityCounters(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                1,
		MaxTotalConnections:          1,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	unpooled, err := DialUpstream(context.Background(), wsURL, nil, schemas.OpenAI, "test-key", nil)
	require.NoError(t, err)
	require.NotNil(t, unpooled)
	require.NoError(t, unpooled.Close())

	pool.mu.Lock()
	inFlight := pool.inFlight
	pool.mu.Unlock()
	assert.Equal(t, 0, inFlight)

	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}
	pooled, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, pooled)
	pool.Discard(pooled)
}

func TestPoolExpiredConnection(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           1,
		MaxConnectionLifetimeSeconds: 1,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	conn, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	// Wait for connection to expire
	time.Sleep(1500 * time.Millisecond)

	// Get should dial a new connection (old one expired)
	conn2, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, conn2)
	assert.NotSame(t, conn, conn2)
	pool.Discard(conn2)
}

func TestPoolGetSkipsStaleIdleConnection(t *testing.T) {
	var connectionCount atomic.Int32
	serverClosed := make(chan struct{})
	secondConnAccepted := make(chan struct{})
	upgrader := ws.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		current := connectionCount.Add(1)
		if current == 1 {
			_ = conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.CloseNormalClosure, "done"), time.Now().Add(time.Second))
			_ = conn.Close()
			close(serverClosed)
			return
		}
		if current == 2 {
			close(secondConnAccepted)
		}
		defer conn.Close()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(mt, msg)
		}
	}))
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}

	conn, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	// Wait for the server to finish sending the close frame before the next
	// borrow attempt so the close is in the client's TCP receive buffer.
	select {
	case <-serverClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not close the first connection in time")
	}

	freshConn, err := pool.Get(context.Background(), key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, freshConn)
	assert.NotSame(t, conn, freshConn)

	// The pool's Get returns as soon as the handshake completes, which can be
	// before the server handler goroutine has recorded the new connection.
	// Wait for that bookkeeping instead of racing it.
	select {
	case <-secondConnAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not accept the second connection in time")
	}
	assert.EqualValues(t, 2, connectionCount.Load())
	pool.Discard(freshConn)
}

// TestPoolGetDialsThroughConfiguredHTTPProxy proves the WebSocket proxy fix actually works
// end-to-end: the dial goes through the configured HTTP CONNECT proxy (not directly to the
// origin), and application data still round-trips correctly over the tunneled connection.
func TestPoolGetDialsThroughConfiguredHTTPProxy(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	proxyURL, connectCount := startTestHTTPProxy(t)

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}
	proxyConfig := &schemas.ProxyConfig{
		Type: schemas.HTTPProxy,
		URL:  schemas.NewSecretVar(proxyURL),
	}

	conn, err := pool.Get(context.Background(), key, nil, proxyConfig)
	require.NoError(t, err)
	require.NotNil(t, conn)
	assert.EqualValues(t, 1, connectCount.Load(), "expected the WebSocket dial to route through the configured HTTP proxy via CONNECT")

	require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte("ping")))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "ping", string(msg))

	pool.Discard(conn)
}

// TestPoolGetFailsWithUnreachableProxy is the regression guard: a broken proxy must fail
// the dial, not silently fall back to a direct connection.
func TestPoolGetFailsWithUnreachableProxy(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()

	config := &schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	}
	pool := NewPool(config)
	defer pool.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}
	proxyConfig := &schemas.ProxyConfig{
		Type: schemas.HTTPProxy,
		URL:  schemas.NewSecretVar("http://127.0.0.1:1"), // reserved, always-unreachable port
	}

	_, err := pool.Get(context.Background(), key, nil, proxyConfig)
	require.Error(t, err)
}

// TestPoolSessionStickyKeepsASessionOnOneExit checks a session_sticky pool of two CONNECT proxies:
// every dial of one session goes through the same proxy, idle reuse keeps it there, and the
// session is never handed a connection another session opened through the other proxy.
func TestPoolSessionStickyKeepsASessionOnOneExit(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	urlA, countA := startTestHTTPProxy(t)
	urlB, countB := startTestHTTPProxy(t)
	proxyConfig := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolSessionSticky, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(urlA)},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(urlB)},
	}}
	pool := NewPool(&schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          10,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	})
	defer pool.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	session := func(id string) context.Context {
		return context.WithValue(context.Background(), schemas.BifrostContextKeySessionID, id)
	}
	counts := func() (int32, int32) { return countA.Load(), countB.Load() }

	// Three dials for one session, none returned in between, so each opens a new connection.
	sticky := session("session-1")
	conns := make([]*UpstreamConn, 3)
	for i := range conns {
		conn, err := pool.Get(sticky, key, nil, proxyConfig)
		require.NoError(t, err)
		require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte("ping")))
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "ping", string(msg))
		conns[i] = conn
	}
	a, b := counts()
	require.True(t, (a == 3 && b == 0) || (a == 0 && b == 3), "one session's dials went through both exits: %d and %d CONNECTs", a, b)
	stickyOnA := a == 3

	// Returned and borrowed again, the session gets its own connections back without dialing.
	for _, conn := range conns {
		pool.Return(conn)
	}
	for i := range conns {
		conn, err := pool.Get(sticky, key, nil, proxyConfig)
		require.NoError(t, err)
		conns[i] = conn
	}
	a2, b2 := counts()
	require.Equal(t, a, a2, "reuse dialed a new connection")
	require.Equal(t, b, b2, "reuse dialed a new connection")
	for _, conn := range conns {
		pool.Discard(conn)
	}

	// Find a session that leaves through the other exit and park its connection in the pool.
	var other *UpstreamConn
	for i := 0; i < 64 && other == nil; i++ {
		beforeA, beforeB := counts()
		conn, err := pool.Get(session(fmt.Sprintf("other-%d", i)), key, nil, proxyConfig)
		require.NoError(t, err)
		afterA, afterB := counts()
		if (stickyOnA && afterB > beforeB) || (!stickyOnA && afterA > beforeA) {
			other = conn
			continue
		}
		pool.Discard(conn)
	}
	require.NotNil(t, other, "no session id picked the other exit")
	pool.Return(other)

	// The sticky session's idle connections are gone, so it must dial through its own exit
	// rather than borrow the other session's idle connection.
	beforeA, beforeB := counts()
	conn, err := pool.Get(sticky, key, nil, proxyConfig)
	require.NoError(t, err)
	afterA, afterB := counts()
	if stickyOnA {
		require.Equal(t, beforeA+1, afterA, "the session did not dial through its own exit")
		require.Equal(t, beforeB, afterB)
	} else {
		require.Equal(t, beforeB+1, afterB, "the session did not dial through its own exit")
		require.Equal(t, beforeA, afterA)
	}
	require.NotSame(t, other, conn, "the session was handed a connection opened through the other exit")
	pool.Discard(conn)
}

// TestPoolSessionStickyDropsIdleConnectionsOfAnEditedPool checks that idle connections filed
// under a session_sticky pool the provider no longer has do not hold capacity: with room for one
// connection, a session whose pool was edited, or replaced by a plain proxy, still gets one.
func TestPoolSessionStickyDropsIdleConnectionsOfAnEditedPool(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	urlA, _ := startTestHTTPProxy(t)
	urlB, _ := startTestHTTPProxy(t)
	sticky := func(urls ...string) *schemas.ProxyConfig {
		pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolSessionSticky}
		for _, u := range urls {
			pool.Exits = append(pool.Exits, schemas.PoolExit{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(u)})
		}
		return pool
	}
	pool := NewPool(&schemas.WSPoolConfig{
		MaxIdlePerKey:                5,
		MaxTotalConnections:          1,
		IdleTimeoutSeconds:           300,
		MaxConnectionLifetimeSeconds: 3600,
	})
	defer pool.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeySessionID, "session-1")

	for _, next := range []*schemas.ProxyConfig{sticky(urlB, urlA), {Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(urlA)}} {
		old, err := pool.Get(ctx, key, nil, sticky(urlA, urlB))
		require.NoError(t, err)
		pool.Return(old)

		conn, err := pool.Get(ctx, key, nil, next)
		require.NoError(t, err, "the idle connection of the old pool still held the only slot")
		require.True(t, old.IsClosed(), "the idle connection of the old pool was kept")
		pool.Discard(conn)
	}
}
