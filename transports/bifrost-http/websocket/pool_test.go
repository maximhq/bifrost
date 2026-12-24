package websocket

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
	conn, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, conn)
	assert.Equal(t, schemas.OpenAI, conn.Provider())
	assert.Equal(t, "test-key", conn.KeyID())
	assert.False(t, conn.IsClosed())

	// Return to pool
	pool.Return(conn)

	// Get again — should reuse the same connection
	conn2, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, conn2)
	assert.Same(t, conn.conn, conn2.conn, "the same socket is reused under a checkout of its own")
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
		conn, err := pool.Get(key, nil, nil)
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

	conn, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	pool.Close()

	// Getting from a closed pool should fail
	_, err = pool.Get(key, nil, nil)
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

	_, err := pool.Get(key, nil, nil)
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
	unpooled, err := DialUpstream(wsURL, nil, schemas.OpenAI, "test-key", nil)
	require.NoError(t, err)
	require.NotNil(t, unpooled)
	require.NoError(t, unpooled.Close())

	pool.mu.Lock()
	inFlight := pool.inFlight
	pool.mu.Unlock()
	assert.Equal(t, 0, inFlight)

	key := PoolKey{Provider: schemas.OpenAI, KeyID: "test-key", Endpoint: wsURL}
	pooled, err := pool.Get(key, nil, nil)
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

	conn, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	// Wait for connection to expire
	time.Sleep(1500 * time.Millisecond)

	// Get should dial a new connection (old one expired)
	conn2, err := pool.Get(key, nil, nil)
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

	conn, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	pool.Return(conn)

	// Wait for the server to finish sending the close frame before the next
	// borrow attempt so the close is in the client's TCP receive buffer.
	select {
	case <-serverClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not close the first connection in time")
	}

	freshConn, err := pool.Get(key, nil, nil)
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

	conn, err := pool.Get(key, nil, proxyConfig)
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

	_, err := pool.Get(key, nil, proxyConfig)
	require.Error(t, err)
}

// TestPoolGetFreshNeverBorrowsAndRestoresCapacity pins the fresh-only checkout: it dials even
// when an idle connection is seeded, Return discards it instead of idling it, a failed dial
// unwinds its reservation, and capacity is enforced like Get.
func TestPoolGetFreshNeverBorrowsAndRestoresCapacity(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 2, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
	defer pool.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: wsURL}

	seeded, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	pool.Return(seeded)

	fresh, err := pool.GetFresh(key, nil, nil)
	require.NoError(t, err)
	assert.NotSame(t, seeded, fresh, "a fresh checkout must not borrow the idle connection")
	_, err = pool.GetFresh(key, nil, nil)
	require.Error(t, err, "capacity counts the idle and the fresh connection")

	pool.Return(fresh)
	assert.True(t, fresh.IsClosed(), "a fresh connection is closed on Return, never idled")
	pool.mu.Lock()
	idle, inFlight := len(pool.idle[key]), pool.inFlight
	pool.mu.Unlock()
	assert.Equal(t, 1, idle)
	assert.Equal(t, 0, inFlight)

	_, err = pool.GetFresh(PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws://127.0.0.1:1/none"}, nil, nil)
	require.Error(t, err)
	pool.mu.Lock()
	inFlight = pool.inFlight
	pool.mu.Unlock()
	assert.Equal(t, 0, inFlight, "a failed dial unwinds its reservation")

	again, err := pool.Get(key, nil, nil)
	require.NoError(t, err)
	assert.Same(t, seeded.conn, again.conn, "without a fresh checkout the seeded idle socket is reused")
	pool.Discard(again)
}

// TestPoolReleasesAConnectionOnce pins that a checked-out connection gives back its capacity slot
// exactly once, whichever release path runs first and however many run: Discard after Discard,
// Return after Discard and Discard after Return leave the in-flight count at zero, never below,
// so a double release on an error path cannot grow the pool past its limit.
func TestPoolReleasesAConnectionOnce(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	for _, tc := range []struct {
		name    string
		release func(pool *Pool, c *UpstreamConn)
	}{
		{"discard twice", func(pool *Pool, c *UpstreamConn) { pool.Discard(c); pool.Discard(c) }},
		{"discard then return", func(pool *Pool, c *UpstreamConn) { pool.Discard(c); pool.Return(c) }},
		{"return fresh then discard", func(pool *Pool, c *UpstreamConn) { pool.Return(c); pool.Discard(c) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 2, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
			defer pool.Close()
			conn, err := pool.GetFresh(key, nil, nil)
			require.NoError(t, err)
			tc.release(pool, conn)
			pool.mu.Lock()
			inFlight := pool.inFlight
			pool.mu.Unlock()
			assert.Equal(t, 0, inFlight, "the slot is released once")
		})
	}
}

// TestPoolNeverIdlesASocketAConcurrentDiscardClosed pins the race between Return and Discard on
// one checkout: Return may decide a connection is healthy, and a Discard may close it before
// Return idles it. The close and the hand-off claim the socket with one compare-and-swap, so
// whichever loses gives the socket up: a socket in the idle list is always open, and the
// capacity slot is freed exactly once.
func TestPoolNeverIdlesASocketAConcurrentDiscardClosed(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}

	t.Run("a hand-off after a close idles nothing", func(t *testing.T) {
		pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 2, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
		defer pool.Close()
		conn, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		conn.Close() // what a concurrent Discard does between Return's checks and its hand-off
		assert.Nil(t, conn.handOff(), "a socket a close claimed must not be handed to the idle list")
		pool.Discard(conn)
	})

	t.Run("concurrent return and discard", func(t *testing.T) {
		pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 1, MaxTotalConnections: 1, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
		defer pool.Close()
		for i := range 300 {
			conn, err := pool.Get(key, nil, nil)
			require.NoError(t, err, "round %d", i)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); pool.Return(conn) }()
			go func() { defer wg.Done(); pool.Discard(conn) }()
			wg.Wait()
			pool.mu.Lock()
			inFlight, idle := pool.inFlight, slices.Clone(pool.idle[key])
			pool.mu.Unlock()
			require.Equal(t, 0, inFlight, "round %d: the slot is freed exactly once", i)
			for _, c := range idle {
				// A deadline on a closed socket fails with "use of closed network connection";
				// on an open one it succeeds and sends nothing, so the probe leaves no data behind.
				require.NoError(t, c.conn.NetConn().SetWriteDeadline(time.Now().Add(time.Minute)), "round %d: an idled socket must be open", i)
			}
			// Each round starts from an empty pool: re-borrowing one socket every round would run
			// Get's idle probe hundreds of times on it, which this test is not about.
			pool.mu.Lock()
			for _, c := range pool.idle[key] {
				c.Close()
			}
			delete(pool.idle, key)
			pool.mu.Unlock()
		}
	})
}

// TestPoolScopesReleaseToACheckout pins that a release belongs to one checkout of a connection:
// a closed checkout still gives its slot back, a stale release of an earlier checkout of the same
// socket neither closes the socket nor frees the later checkout's slot, and each checkout of a
// re-borrowed socket releases exactly once.
func TestPoolScopesReleaseToACheckout(t *testing.T) {
	server := startTestWSServer(t)
	defer server.Close()
	key := PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	newPool := func(t *testing.T) *Pool {
		pool := NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 2, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
		t.Cleanup(pool.Close)
		return pool
	}
	counts := func(pool *Pool) (inFlight, idle int) {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.inFlight, len(pool.idle[key])
	}

	t.Run("a closed checkout returned gives its slot back", func(t *testing.T) {
		pool := newPool(t)
		conn, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		conn.Close()
		pool.Return(conn)
		inFlight, idle := counts(pool)
		assert.Equal(t, 0, inFlight, "a closed checkout still releases its slot")
		assert.Equal(t, 0, idle, "a closed connection is never idled")
	})

	t.Run("a stale discard of an earlier checkout leaves the re-borrowed socket alone", func(t *testing.T) {
		pool := newPool(t)
		first, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		pool.Return(first)
		second, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		pool.Discard(first)
		assert.False(t, second.IsClosed(), "a stale discard must not close the socket another checkout holds")
		inFlight, _ := counts(pool)
		assert.Equal(t, 1, inFlight, "a stale discard must not free the later checkout's slot")
		pool.Return(second)
		inFlight, idle := counts(pool)
		assert.Equal(t, 0, inFlight)
		assert.Equal(t, 1, idle, "the socket is idle again")
	})

	t.Run("each checkout of a re-borrowed socket releases once", func(t *testing.T) {
		pool := newPool(t)
		first, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		pool.Return(first)
		second, err := pool.Get(key, nil, nil)
		require.NoError(t, err)
		pool.Return(second)
		pool.Return(second)
		pool.Discard(second)
		inFlight, idle := counts(pool)
		assert.Equal(t, 0, inFlight, "the second checkout released once")
		assert.Equal(t, 1, idle, "a later release of a returned checkout does not close the idle socket")
	})
}
