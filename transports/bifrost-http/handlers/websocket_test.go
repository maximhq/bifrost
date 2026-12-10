package handlers

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// panicWatchLogger counts broadcast errors that carry a recovered panic.
//
// sendMessageSafely converts panics into errors, so a panic inside the websocket
// library is only observable through the message the broadcaster logs.
type panicWatchLogger struct {
	mockLogger

	mu       sync.Mutex
	panics   atomic.Int64
	messages []string
}

func TestBroadcastNotificationTargetsMatchingRole(t *testing.T) {
	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	matching := dialWebSocket(t, addr)
	defer matching.Close()
	waitForClientCount(t, h, 1)
	matchingServerClient := snapshotClients(h)[0]
	matchingServerClient.roleID = 7
	matchingServerClient.hasRole = true

	nonMatching := dialWebSocket(t, addr)
	defer nonMatching.Close()
	waitForClientCount(t, h, 2)
	for _, client := range snapshotClients(h) {
		if client != matchingServerClient {
			client.roleID = 8
			client.hasRole = true
		}
	}

	h.BroadcastNotification(&schemas.Notification{
		ID: "notification-1", Audience: schemas.NotificationAudienceRoles, RoleIDs: []uint{7}, Severity: schemas.NotificationSeverityInfo,
		Title: "For role seven", Message: "message", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	})

	requireReadDeadline := time.Now().Add(time.Second)
	if err := matching.SetReadDeadline(requireReadDeadline); err != nil {
		t.Fatal(err)
	}
	_, payload, err := matching.ReadMessage()
	if err != nil {
		t.Fatalf("matching role did not receive notification: %v", err)
	}
	if !strings.Contains(string(payload), `"type":"notification"`) || !strings.Contains(string(payload), `"id":"notification-1"`) {
		t.Fatalf("unexpected notification payload: %s", payload)
	}

	if err := nonMatching.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := nonMatching.ReadMessage(); err == nil {
		t.Fatalf("non-matching role received notification: %s", payload)
	}
}

// sessionFromQuery stands in for the auth middleware: it stamps the session the upgrade
// authenticated with, here taken from the ?session= query argument.
func sessionFromQuery(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if session := string(ctx.QueryArgs().Peek("session")); session != "" {
			ctx.SetUserValue(schemas.BifrostContextKeySessionToken, session)
		}
		next(ctx)
	}
}

// dialWebSocketPath opens a client connection to path on the test server.
func dialWebSocketPath(t *testing.T, addr, path string) *websocket.Conn {
	t.Helper()

	client, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+path, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return client
}

// requireSocketClosed fails unless the server closes conn within a second.
func requireSocketClosed(t *testing.T, conn *websocket.Conn, name string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s: socket still open after its session ended", name)
		}
		return
	}
}

// TestDashboardSocketsCloseWithTheirSession checks a socket ends with the session it was opened
// under: ending one session closes only that session's sockets, and a flush of every session
// closes every socket, including ones no session opened.
func TestDashboardSocketsCloseWithTheirSession(t *testing.T) {
	SetLogger(&mockLogger{})
	h, addr, stop := startWebSocketTestServer(t, sessionFromQuery)
	defer stop()

	first := dialWebSocketPath(t, addr, "/ws?session=s1")
	defer first.Close()
	other := dialWebSocketPath(t, addr, "/ws?session=s2")
	defer other.Close()
	second := dialWebSocketPath(t, addr, "/ws?session=s1")
	defer second.Close()
	noSession := dialWebSocketPath(t, addr, "/ws")
	defer noSession.Close()
	waitForClientCount(t, h, 4)

	h.CloseSessionClients("s1")
	requireSocketClosed(t, first, "first s1 socket")
	requireSocketClosed(t, second, "second s1 socket")
	waitForClientCount(t, h, 2)

	h.BroadcastNotification(&schemas.Notification{
		ID: "after-logout", Audience: schemas.NotificationAudienceAll, Severity: schemas.NotificationSeverityInfo,
		Title: "still here", Message: "message", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	})
	if err := other.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := other.ReadMessage(); err != nil || !strings.Contains(string(payload), "after-logout") {
		t.Fatalf("another session's socket should stay open and keep receiving: %s %v", payload, err)
	}

	h.CloseAllClients()
	requireSocketClosed(t, other, "s2 socket")
	requireSocketClosed(t, noSession, "socket with no session")
	waitForClientCount(t, h, 0)
}

func (l *panicWatchLogger) Error(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !strings.Contains(msg, "panic") {
		return
	}
	l.panics.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.messages) < 10 {
		l.messages = append(l.messages, msg)
	}
}

func (l *panicWatchLogger) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.messages...)
}

// startWebSocketTestServer serves the real /ws route on a random local port, behind middlewares.
func startWebSocketTestServer(t *testing.T, middlewares ...schemas.BifrostHTTPMiddleware) (*WebSocketHandler, string, func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	h, err := NewWebSocketHandler(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	r := router.New()
	h.RegisterRoutes(r, middlewares...)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatalf("listen: %v", err)
	}

	// Stop() waits on the heartbeat goroutine's done channel, so the heartbeat
	// has to be running for the handler to be stoppable at all.
	h.StartHeartbeat()

	srv := &fasthttp.Server{Handler: r.Handler}
	go func() { _ = srv.Serve(ln) }()

	// Shutting down drains the heartbeat goroutine before the test returns.
	// Without that, it outlives the test and races the next SetLogger call on
	// the package-level logger.
	var once sync.Once
	return h, ln.Addr().String(), func() {
		once.Do(func() {
			h.Stop()
			_ = srv.Shutdown()
			cancel()
		})
	}
}

// waitForClientCount blocks until the handler's client map reaches want.
func waitForClientCount(t *testing.T, h *WebSocketHandler, want int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		got := len(h.clients)
		h.mu.RUnlock()
		if got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d connected websocket clients", want)
}

// dialWebSocket opens a client connection to the test server's /ws route.
//
// The handshake response is closed rather than discarded: on a failed upgrade it carries
// the server's real body, and on a successful one it is an empty placeholder, so closing
// it unconditionally is both correct and what bodyclose expects. It is closed inline
// rather than deferred because the disconnect-storm test dials in a loop, where deferred
// closes would pile up until the test returns.
func dialWebSocket(t *testing.T, addr string) *websocket.Conn {
	t.Helper()

	client, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return client
}

// snapshotClients mirrors the snapshot BroadcastMarshaledMessage takes before
// it writes outside the handler lock.
func snapshotClients(h *WebSocketHandler) []*WebSocketClient {
	h.mu.RLock()
	defer h.mu.RUnlock()

	clients := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	return clients
}

// TestWebSocketWriteAfterHandlerReturn covers a broadcaster that snapshotted a
// client just before that client disconnected.
//
// Once the upgrade closure returns, fasthttp calls releaseHijackConn on the
// hijacked connection, which nils the embedded net.Conn and returns the wrapper
// to a pool. A write issued after that point dereferences the nil net.Conn deep
// inside the websocket library, and the panic leaves the connection's isWriting
// flag latched so every later write reports a bogus "concurrent write".
func TestWebSocketWriteAfterHandlerReturn(t *testing.T) {
	SetLogger(&mockLogger{})

	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	client := dialWebSocket(t, addr)
	waitForClientCount(t, h, 1)

	stale := snapshotClients(h)
	if len(stale) != 1 {
		t.Fatalf("expected 1 client in snapshot, got %d", len(stale))
	}

	// The client vanishes, the read loop fails, and the upgrade closure returns.
	_ = client.UnderlyingConn().Close()
	waitForClientCount(t, h, 0)
	time.Sleep(250 * time.Millisecond) // let fasthttp recycle the hijacked conn

	// Three writes: the first would nil-deref, the rest would report a
	// "concurrent write" that never happened.
	for i := range 3 {
		err := h.sendMessageSafely(stale[0], websocket.TextMessage, []byte(`{"type":"store_update"}`))
		if err == nil {
			t.Fatalf("write %d to a disconnected client unexpectedly succeeded", i+1)
		}
		if strings.Contains(err.Error(), "panic") {
			t.Fatalf("write %d panicked inside the websocket library: %v", i+1, err)
		}
	}
}

// TestWebSocketBroadcastDuringDisconnectStorm exercises the real race: a
// broadcast loop running while clients connect and drop.
func TestWebSocketBroadcastDuringDisconnectStorm(t *testing.T) {
	watcher := &panicWatchLogger{}
	SetLogger(watcher)
	defer SetLogger(&mockLogger{})

	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	done := make(chan struct{})
	var broadcasters sync.WaitGroup
	// t.Fatalf stops the test goroutine with runtime.Goexit, which runs deferred calls
	// but not the statements below them, and explicitly does not stop other goroutines.
	// The dial and both waitForClientCount calls in the loop can each end the test that
	// way, so the shutdown has to be deferred -- otherwise four goroutines keep
	// broadcasting for the rest of the package run, racing the package-level SetLogger
	// the next test performs.
	var stopBroadcastersOnce sync.Once
	stopBroadcasters := func() {
		stopBroadcastersOnce.Do(func() {
			close(done)
			broadcasters.Wait()
		})
	}
	// Registered after defer stop(), so LIFO drains the broadcasters before the handler
	// shuts down and before the logger is restored.
	defer stopBroadcasters()

	for range 4 {
		broadcasters.Add(1)
		go func() {
			defer broadcasters.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				h.BroadcastUpdatesToClients([]string{"Providers"})
			}
		}()
	}

	for range 40 {
		client := dialWebSocket(t, addr)
		waitForClientCount(t, h, 1)
		_ = client.UnderlyingConn().Close()
		waitForClientCount(t, h, 0)
	}

	stopBroadcasters()

	if n := watcher.panics.Load(); n > 0 {
		t.Fatalf("broadcasting during disconnects recovered %d panic(s): %v", n, watcher.recorded())
	}
}

// TestWebSocketStopClosesClients checks that Stop marks live clients closed so
// no write can reach them afterwards.
func TestWebSocketStopClosesClients(t *testing.T) {
	SetLogger(&mockLogger{})

	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	client := dialWebSocket(t, addr)
	defer client.Close()
	waitForClientCount(t, h, 1)

	stale := snapshotClients(h)
	stop() // calls h.Stop()

	if err := h.sendMessageSafely(stale[0], websocket.TextMessage, []byte(`{"type":"store_update"}`)); err == nil {
		t.Fatal("write to a stopped handler's client unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "panic") {
		t.Fatalf("write after Stop panicked inside the websocket library: %v", err)
	}
}
