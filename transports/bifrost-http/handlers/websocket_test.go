package handlers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestBroadcastMarshaledMessageToSkipsRejectedClients checks that a client the filter rejects receives nothing,
// while an accepted one receives the message: the rejected client's next message is a later broadcast to all.
func TestBroadcastMarshaledMessageToSkipsRejectedClients(t *testing.T) {
	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	allowed := dialWebSocket(t, addr)
	defer allowed.Close()
	waitForClientCount(t, h, 1)
	allowedServerClient := snapshotClients(h)[0]
	rejected := dialWebSocket(t, addr)
	defer rejected.Close()
	waitForClientCount(t, h, 2)

	h.BroadcastMarshaledMessageTo([]byte(`{"type":"private"}`), func(client *WebSocketClient) bool {
		return client == allowedServerClient
	})
	h.BroadcastMarshaledMessage([]byte(`{"type":"public"}`))

	for _, c := range []struct {
		conn *websocket.Conn
		want string
	}{{allowed, `{"type":"private"}`}, {rejected, `{"type":"public"}`}} {
		if err := c.conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, payload, err := c.conn.ReadMessage()
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if string(payload) != c.want {
			t.Fatalf("first message = %s, want %s", payload, c.want)
		}
	}
}

// TestBroadcastMarshaledMessageToRechecksBeforeEachWrite checks that allow is asked about a client right before
// its write, not for every client up front. The permission is revoked once the first client has received the
// message, so the second client must be refused. Asked up front, allow would answer for the second client
// before any write happened, wait out its timeout, and let the message through.
func TestBroadcastMarshaledMessageToRechecksBeforeEachWrite(t *testing.T) {
	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	conns := []*websocket.Conn{dialWebSocket(t, addr), dialWebSocket(t, addr)}
	for _, conn := range conns {
		defer conn.Close()
	}
	waitForClientCount(t, h, 2)

	// Whichever client receives the private message first revokes the permission for the rest.
	revoked := make(chan struct{})
	var revokeOnce sync.Once
	first := make([]chan string, len(conns))
	for i, conn := range conns {
		first[i] = make(chan string, 1)
		go func() {
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				first[i] <- err.Error()
				return
			}
			_, payload, err := conn.ReadMessage()
			if err != nil {
				first[i] <- err.Error()
				return
			}
			if string(payload) == `{"type":"private"}` {
				revokeOnce.Do(func() { close(revoked) })
			}
			first[i] <- string(payload)
		}()
	}

	var calls atomic.Int32
	h.BroadcastMarshaledMessageTo([]byte(`{"type":"private"}`), func(*WebSocketClient) bool {
		if calls.Add(1) == 1 {
			return true
		}
		select {
		case <-revoked:
			return false
		case <-time.After(2 * time.Second):
			return true
		}
	})
	h.BroadcastMarshaledMessage([]byte(`{"type":"public"}`))

	got := []string{<-first[0], <-first[1]}
	private, public := 0, 0
	for _, payload := range got {
		switch payload {
		case `{"type":"private"}`:
			private++
		case `{"type":"public"}`:
			public++
		}
	}
	if private != 1 || public != 1 {
		t.Fatalf("first messages = %v, want one private and one public", got)
	}
}

// TestBroadcastMarshaledMessageToRechecksAfterWaitingForTheWriteLock checks that a write queued behind another
// write to the same client asks allow again once it holds the client's write lock. The test holds the lock as
// the earlier write would, revokes the permission while the broadcast waits, then releases the lock: the client
// must not receive the private message. Asked before taking the lock, allow would answer true and the queued
// write would go out after the revoke.
func TestBroadcastMarshaledMessageToRechecksAfterWaitingForTheWriteLock(t *testing.T) {
	h, addr, stop := startWebSocketTestServer(t)
	defer stop()

	conn := dialWebSocket(t, addr)
	defer conn.Close()
	waitForClientCount(t, h, 1)
	client := snapshotClients(h)[0]

	var permitted atomic.Bool
	permitted.Store(true)
	client.mu.Lock()
	// A failed wait below must not leave the lock held, or the server's cleanup would block on it.
	unlock := sync.OnceFunc(client.mu.Unlock)
	defer unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.BroadcastMarshaledMessageTo([]byte(`{"type":"private"}`), func(*WebSocketClient) bool {
			return permitted.Load()
		})
	}()
	waitForWriteLockWaiter(t)
	permitted.Store(false)
	unlock()
	<-done

	h.BroadcastMarshaledMessage([]byte(`{"type":"public"}`))
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(payload) != `{"type":"public"}` {
		t.Fatalf("first message = %s, want the public one: the queued write ignored the revoked permission", payload)
	}
}

// waitForWriteLockWaiter waits until a goroutine is blocked on a client's write lock inside writeSafely, so a
// test that holds that lock knows the write is queued behind it. The handler does not expose its waiters, so
// the test reads the goroutine stacks.
func waitForWriteLockWaiter(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		for _, stack := range strings.Split(string(buf), "\n\n") {
			lock := strings.Index(stack, "sync.(*Mutex).Lock(")
			if lock >= 0 && strings.Contains(stack[lock:], ").writeSafely(") {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no write queued behind the client's write lock")
}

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
		err := h.sendMessageSafely(stale[0], websocket.TextMessage, []byte(`{"type":"store_update"}`), nil)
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

	if err := h.sendMessageSafely(stale[0], websocket.TextMessage, []byte(`{"type":"store_update"}`), nil); err == nil {
		t.Fatal("write to a stopped handler's client unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "panic") {
		t.Fatalf("write after Stop panicked inside the websocket library: %v", err)
	}
}

// TestWebSocketClientRecordsAPIKeyAuth checks that a client remembers the identity it connected with: whether
// it authenticated with an API key, its user, its role and whether it is the local admin. The test server
// stands in for the auth middleware: it sets each identity value from a test header, and leaves it unset when
// the header is absent.
func TestWebSocketClientRecordsAPIKeyAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := NewWebSocketHandler(ctx, nil)
	if err != nil {
		t.Fatalf("NewWebSocketHandler: %v", err)
	}
	r := router.New()
	h.RegisterRoutes(r)
	h.StartHeartbeat()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &fasthttp.Server{Handler: func(rc *fasthttp.RequestCtx) {
		if string(rc.Request.Header.Peek("X-Test-Api-Key")) == "1" {
			rc.SetUserValue(schemas.IsAPIKeyAuthContextKey, true)
		}
		if userID := string(rc.Request.Header.Peek("X-Test-User-Id")); userID != "" {
			rc.SetUserValue(schemas.BifrostContextKeyUserID, userID)
		}
		if string(rc.Request.Header.Peek("X-Test-Role-Id")) == "7" {
			rc.SetUserValue(schemas.BifrostContextKeyUserRoleID, uint(7))
		}
		if string(rc.Request.Header.Peek("X-Test-Local-Admin")) == "1" {
			rc.SetUserValue(schemas.IsLocalAdminContextKey, true)
		}
		r.Handler(rc)
	}}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		h.Stop()
		_ = srv.Shutdown()
	}()

	for _, tc := range []struct {
		name           string
		headers        map[string]string
		wantAPIKey     bool
		wantUserID     string
		wantRoleID     uint
		wantHasRole    bool
		wantLocalAdmin bool
	}{
		{name: "anonymous"},
		{
			name:        "session",
			headers:     map[string]string{"X-Test-User-Id": "user-1", "X-Test-Role-Id": "7"},
			wantUserID:  "user-1",
			wantRoleID:  7,
			wantHasRole: true,
		},
		{
			name:       "api key",
			headers:    map[string]string{"X-Test-Api-Key": "1", "X-Test-User-Id": "creator-1"},
			wantAPIKey: true,
			wantUserID: "creator-1",
		},
		{
			name:           "local admin",
			headers:        map[string]string{"X-Test-Local-Admin": "1"},
			wantLocalAdmin: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			for name, value := range tc.headers {
				headers.Set(name, value)
			}
			conn, resp, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/ws", headers)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			waitForClientCount(t, h, 1)
			client := snapshotClients(h)[0]
			if got := client.IsAPIKey(); got != tc.wantAPIKey {
				t.Fatalf("IsAPIKey() = %v, want %v", got, tc.wantAPIKey)
			}
			if got := client.UserID(); got != tc.wantUserID {
				t.Fatalf("UserID() = %q, want %q", got, tc.wantUserID)
			}
			if gotRole, gotHasRole := client.RoleID(); gotRole != tc.wantRoleID || gotHasRole != tc.wantHasRole {
				t.Fatalf("RoleID() = (%d, %v), want (%d, %v)", gotRole, gotHasRole, tc.wantRoleID, tc.wantHasRole)
			}
			if got := client.IsLocalAdmin(); got != tc.wantLocalAdmin {
				t.Fatalf("IsLocalAdmin() = %v, want %v", got, tc.wantLocalAdmin)
			}
			_ = conn.Close()
			waitForClientCount(t, h, 0)
		})
	}
}

// TestDashboardSocketsOpenedUnderASessionKeepReceiving pins today's delivery: a socket opened
// under a session, a second one under the same session and one opened with no session all stay
// registered and each receives a broadcast. Closing a session's sockets on logout must leave this
// unchanged while the session lives.
func TestDashboardSocketsOpenedUnderASessionKeepReceiving(t *testing.T) {
	SetLogger(&mockLogger{})
	h, addr, stop := startWebSocketTestServer(t, sessionFromQuery)
	defer stop()

	conns := map[string]*websocket.Conn{
		"first s1 socket":        dialWebSocketPath(t, addr, "/ws?session=s1"),
		"second s1 socket":       dialWebSocketPath(t, addr, "/ws?session=s1"),
		"socket with no session": dialWebSocketPath(t, addr, "/ws"),
	}
	for _, conn := range conns {
		defer conn.Close()
	}
	waitForClientCount(t, h, len(conns))

	h.BroadcastNotification(&schemas.Notification{
		ID: "while-signed-in", Audience: schemas.NotificationAudienceAll, Severity: schemas.NotificationSeverityInfo,
		Title: "hello", Message: "message", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	})
	for name, conn := range conns {
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, payload, err := conn.ReadMessage(); err != nil || !strings.Contains(string(payload), "while-signed-in") {
			t.Fatalf("%s should receive the broadcast: %s %v", name, payload, err)
		}
	}
	waitForClientCount(t, h, len(conns))
}

// stalledSessionSockets registers n sockets opened under session whose write lock is held, as by
// a broadcast stuck on a slow peer, and returns the function that releases them.
func stalledSessionSockets(h *WebSocketHandler, session string, n int) ([]*WebSocketClient, func()) {
	clients := make([]*WebSocketClient, n)
	h.mu.Lock()
	for i := range clients {
		client := &WebSocketClient{sessionToken: session}
		client.mu.Lock()
		clients[i] = client
		h.clients[new(websocket.Conn)] = client
	}
	h.mu.Unlock()
	return clients, func() {
		for _, client := range clients {
			client.mu.Unlock()
		}
	}
}

// closeWarnRecorder keeps the warnings the session-ending path logs.
type closeWarnRecorder struct {
	mockLogger
	mu    sync.Mutex
	warns []string
}

func (l *closeWarnRecorder) Warn(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

// TestDashboardSocketCloseWarningCountsOnlyUnfinishedSockets checks the warning logged when the
// close wait runs out names how many sockets are still closing, not how many were selected: of
// five sockets of a session, the three that are not stalled close in time and only the two
// stalled ones are reported.
func TestDashboardSocketCloseWarningCountsOnlyUnfinishedSockets(t *testing.T) {
	log := &closeWarnRecorder{}
	SetLogger(log)
	t.Cleanup(func() { SetLogger(&mockLogger{}) })
	prev := dashboardSocketCloseWait
	dashboardSocketCloseWait = 200 * time.Millisecond
	t.Cleanup(func() { dashboardSocketCloseWait = prev })
	h, err := NewWebSocketHandler(context.Background(), nil)
	require.NoError(t, err)
	_, release := stalledSessionSockets(h, "s1", 2)
	defer release()
	h.mu.Lock()
	for range 3 {
		h.clients[new(websocket.Conn)] = &WebSocketClient{sessionToken: "s1"}
	}
	h.mu.Unlock()

	h.CloseSessionClients("s1")
	log.mu.Lock()
	defer log.mu.Unlock()
	require.Len(t, log.warns, 1)
	assert.Contains(t, log.warns[0], "2 of 5 dashboard sockets still closing")
}

// TestDashboardSocketPongAfterEndKeepsTheExpiredDeadline checks a pong handled after end() has
// expired a socket's read deadline fails the read instead of extending the deadline, so a peer
// that ignores the close frame and keeps sending pongs cannot keep the socket's handler running.
func TestDashboardSocketPongAfterEndKeepsTheExpiredDeadline(t *testing.T) {
	SetLogger(&mockLogger{})
	h, addr, stop := startWebSocketTestServer(t, sessionFromQuery)
	defer stop()
	conn := dialWebSocketPath(t, addr, "/ws?session=s1")
	defer conn.Close()
	waitForClientCount(t, h, 1)
	client := snapshotClients(h)[0]
	client.mu.Lock()
	ws := client.conn
	client.mu.Unlock()
	require.NotNil(t, ws)
	pong := ws.PongHandler()

	client.end(websocket.ClosePolicyViolation, "session ended")
	assert.ErrorIs(t, pong(""), errWebSocketClientClosed, "a pong after end must not extend the read deadline")
}

// blockingSessionStore is a config store whose session read waits until its context ends.
type blockingSessionStore struct {
	configstore.ConfigStore
}

func (blockingSessionStore) GetSession(ctx context.Context, _ string) (*tables.SessionsTable, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestDashboardSocketSessionReadIsBounded checks the session read an upgrade makes after it
// registers gives up after sessionReadTimeout and counts as an ended session, so a stalled store
// cannot keep a registered socket's handler waiting.
func TestDashboardSocketSessionReadIsBounded(t *testing.T) {
	prev := sessionReadTimeout
	sessionReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { sessionReadTimeout = prev })
	h, err := NewWebSocketHandler(context.Background(), nil)
	require.NoError(t, err)
	h.CheckSessionsWith(blockingSessionStore{})
	done := make(chan bool, 1)
	go func() { done <- h.sessionStillActive("s1") }()
	select {
	case active := <-done:
		assert.False(t, active, "a read that times out counts as an ended session")
	case <-time.After(2 * time.Second):
		t.Fatal("the session read did not give up")
	}
}

// TestDashboardSocketsCloseWithinOneDeadline checks ending a session answers within one bound
// however many of its sockets are stalled: the sockets close together, the wait for them is one
// dashboardSocketCloseWait deadline in total, they are marked closing at once so new writes skip
// them, and each still closes once its stalled write lets go.
func TestDashboardSocketsCloseWithinOneDeadline(t *testing.T) {
	SetLogger(&mockLogger{})
	prev := dashboardSocketCloseWait
	dashboardSocketCloseWait = 200 * time.Millisecond
	t.Cleanup(func() { dashboardSocketCloseWait = prev })
	h, err := NewWebSocketHandler(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	clients, release := stalledSessionSockets(h, "s1", 5)
	_, releaseOther := stalledSessionSockets(h, "s2", 1)
	defer releaseOther()

	start := time.Now()
	h.CloseSessionClients("s1")
	elapsed := time.Since(start)
	if elapsed > dashboardSocketCloseWait+300*time.Millisecond {
		t.Fatalf("ending a session with 5 stalled sockets took %s, want about %s", elapsed, dashboardSocketCloseWait)
	}
	for i, client := range clients {
		if !client.closing.Load() {
			t.Fatalf("socket %d is not marked closing", i)
		}
		if err := h.sendMessageSafely(client, websocket.TextMessage, []byte("x"), nil); !errors.Is(err, errWebSocketClientClosed) {
			t.Fatalf("a write to closing socket %d should skip it without waiting, got %v", i, err)
		}
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for _, client := range clients {
		for {
			client.mu.Lock()
			closed := client.closed
			client.mu.Unlock()
			if closed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("a stalled socket did not close once its write let go")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// TestDashboardSocketWriteQueuedAtSignOutDoesNotWrite checks a broadcast already waiting on a
// socket's write lock when sign-out marks the socket closing does not write once it gets the
// lock: the closing mark is checked again under the lock, so nothing reaches the peer after the
// sign-out returns.
func TestDashboardSocketWriteQueuedAtSignOutDoesNotWrite(t *testing.T) {
	SetLogger(&mockLogger{})
	h, addr, stop := startWebSocketTestServer(t, sessionFromQuery)
	defer stop()

	conn := dialWebSocketPath(t, addr, "/ws?session=s1")
	defer conn.Close()
	waitForClientCount(t, h, 1)
	client := snapshotClients(h)[0]

	client.mu.Lock()
	unlock := sync.OnceFunc(client.mu.Unlock)
	defer unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.BroadcastMarshaledMessage([]byte(`{"type":"queued before sign-out"}`))
	}()
	waitForWriteLockWaiter(t)
	// What closeClients does first for every socket of the ended session.
	client.closing.Store(true)
	unlock()
	<-done

	if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := conn.ReadMessage(); err == nil {
		t.Fatalf("a write queued before sign-out reached the peer after it: %s", payload)
	}
}

// TestDashboardSocketAuthenticatedBeforeCloseAllIsEnded checks a socket that authenticated
// without a session (Basic or encoded admin credentials) before every session ended, and
// registered only after CloseAllClients swept the registered sockets, does not stay open: the
// upgrade compares the close generation it was stamped with before authentication with the
// current one when it registers. A sessionless socket that authenticated after the close stays
// open.
func TestDashboardSocketAuthenticatedBeforeCloseAllIsEnded(t *testing.T) {
	SetLogger(&mockLogger{})
	authenticated := make(chan struct{}, 1)
	release := make(chan struct{})
	pauseAfterAuth := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			if string(ctx.QueryArgs().Peek("pause")) == "1" {
				authenticated <- struct{}{}
				<-release
			}
			next(ctx)
		}
	}
	h, addr, stop := startWebSocketTestServer(t, pauseAfterAuth)
	defer stop()

	type dialed struct {
		conn *websocket.Conn
		err  error
	}
	result := make(chan dialed, 1)
	go func() {
		conn, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws?pause=1", nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		result <- dialed{conn, err}
	}()
	<-authenticated
	// The credentials change while the upgrade sits between authentication and registration.
	h.CloseAllClients()
	close(release)
	late := <-result
	require.NoError(t, late.err)
	defer late.conn.Close()
	requireSocketClosed(t, late.conn, "sessionless socket authenticated before CloseAllClients")
	waitForClientCount(t, h, 0)

	fresh := dialWebSocketPath(t, addr, "/ws")
	defer fresh.Close()
	waitForClientCount(t, h, 1)
	h.BroadcastMarshaledMessage([]byte(`{"type":"live"}`))
	require.NoError(t, fresh.SetReadDeadline(time.Now().Add(time.Second)))
	_, payload, err := fresh.ReadMessage()
	require.NoError(t, err, "a sessionless socket authenticated after the close stays open")
	require.Equal(t, `{"type":"live"}`, string(payload))
}

// TestDashboardSocketRegisteredAfterItsSessionEndedIsEnded checks a socket whose upgrade passed
// the session check before a sign-out, but registered only after the sign-out deleted the
// session and closed that session's sockets, does not stay open: the upgrade reads the session
// once more after registering and ends the socket when the session is gone. The same holds for a
// flush of every session followed by CloseAllClients. A socket of a live session stays open.
func TestDashboardSocketRegisteredAfterItsSessionEndedIsEnded(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	for _, token := range []string{"s1", "s2"} {
		require.NoError(t, store.CreateSession(context.Background(), &tables.SessionsTable{Token: token, ExpiresAt: time.Now().Add(time.Hour)}))
	}
	h, addr, stop := startWebSocketTestServer(t, sessionFromQuery)
	defer stop()
	h.CheckSessionsWith(store)

	// The sign-out of s1 has finished: session deleted, its sockets closed (none were registered).
	require.NoError(t, store.DeleteSession(context.Background(), "s1"))
	h.CloseSessionClients("s1")

	late := dialWebSocketPath(t, addr, "/ws?session=s1")
	defer late.Close()
	requireSocketClosed(t, late, "s1 socket registered after its sign-out")
	// The late socket must be gone from h.clients before the live one opens, so the count of one
	// below is the live socket.
	waitForClientCount(t, h, 0)

	live := dialWebSocketPath(t, addr, "/ws?session=s2")
	defer live.Close()
	waitForClientCount(t, h, 1)
	h.BroadcastMarshaledMessage([]byte(`{"type":"live"}`))
	if err := live.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := live.ReadMessage(); err != nil || string(payload) != `{"type":"live"}` {
		t.Fatalf("a socket of a live session should stay open and receive: %s %v", payload, err)
	}

	// Every session flushed, every socket closed; an upgrade that registers afterwards is ended.
	require.NoError(t, store.FlushSessions(context.Background()))
	h.CloseAllClients()
	requireSocketClosed(t, live, "s2 socket at the flush")
	lateAfterFlush := dialWebSocketPath(t, addr, "/ws?session=s2")
	defer lateAfterFlush.Close()
	requireSocketClosed(t, lateAfterFlush, "s2 socket registered after the flush")
	waitForClientCount(t, h, 0)
}

// BenchmarkCloseSessionClients measures ending a session that has 100 open sockets among 1000,
// none of them stalled: the cost of the match and of closing the matched sockets together.
func BenchmarkCloseSessionClients(b *testing.B) {
	SetLogger(&mockLogger{})
	h, err := NewWebSocketHandler(context.Background(), nil)
	if err != nil {
		b.Fatal(err)
	}
	for range 900 {
		h.clients[new(websocket.Conn)] = &WebSocketClient{sessionToken: "other"}
	}
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		keys := make([]*websocket.Conn, 100)
		for i := range keys {
			keys[i] = new(websocket.Conn)
			h.clients[keys[i]] = &WebSocketClient{sessionToken: "s1"}
		}
		b.StartTimer()
		h.CloseSessionClients("s1")
		b.StopTimer()
		for _, key := range keys {
			delete(h.clients, key)
		}
		b.StartTimer()
	}
}
