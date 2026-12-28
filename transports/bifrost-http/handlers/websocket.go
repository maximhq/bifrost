// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains WebSocket handlers for real-time log streaming.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// websocketWriteTimeout bounds a single write to a client connection.
const websocketWriteTimeout = 10 * time.Second

// errWebSocketClientClosed is returned when a write targets a client whose
// connection has already been handed back to the transport.
var errWebSocketClientClosed = errors.New("websocket client is closed")

// WebSocketClient represents a connected WebSocket client with its own mutex
type WebSocketClient struct {
	conn       *websocket.Conn
	mu         sync.Mutex // Per-connection mutex for thread-safe writes
	roleID     uint
	hasRole    bool
	localAdmin bool
	userID     string
	isAPIKey   bool
	// sessionToken is the dashboard session the upgrade authenticated with; "" when none did.
	// Ending that session closes this socket, so it cannot outlive the session it was opened under.
	sessionToken string

	closing atomic.Bool // set when a session end selects this socket; writes not yet holding mu skip it

	// closed is set under mu once the connection's owning handler is done with
	// it. It cannot be inferred from conn: fasthttp hands the upgrade handler a
	// pooled *hijackConn wrapper, so the connection stays non-nil while its
	// underlying net.Conn has been nil'd out from under it.
	closed bool
}

// close marks the client unusable and releases its connection.
//
// It blocks until any in-flight write finishes, which is what lets the caller
// safely return from the upgrade handler afterwards: fasthttp recycles the
// hijacked connection the moment that handler returns, nils its net.Conn and
// leases the wrapper to the next client. A write racing that recycle either
// panics on a nil dereference or, when the wrapper has already been re-leased,
// silently delivers to an unrelated client's socket.
func (c *WebSocketClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

// end closes a client whose upgrade handler is still running, from another goroutine. close() alone
// cannot: with fasthttp's default KeepHijackedConns, closing a hijacked connection is a no-op, and
// the socket closes only when the upgrade handler returns. So end tells the peer why with a close
// frame, then expires the read deadline so the handler's read fails and it returns, deregistering
// the client. The client is marked closed first, so no broadcast writes to it in between.
func (c *WebSocketClient) end(code int, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if conn := c.conn; conn != nil {
		now := time.Now()
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), now.Add(time.Second))
		_ = conn.SetReadDeadline(now)
	}
	c.closeLocked()
}

// closeLocked is close with c.mu already held.
func (c *WebSocketClient) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

// WebSocketHandler manages WebSocket connections for real-time updates
type WebSocketHandler struct {
	ctx            context.Context
	allowedOrigins []string
	clients        map[*websocket.Conn]*WebSocketClient
	mu             sync.RWMutex
	stopChan       chan struct{} // Channel to signal heartbeat goroutine to stop
	done           chan struct{} // Channel to signal when heartbeat goroutine has stopped

	sessions atomic.Pointer[configstore.ConfigStore] // where an upgrade re-reads its session after registering; nil skips the read

	closeAllGeneration atomic.Uint64 // advanced by CloseAllClients before its sweep; an upgrade stamped with an older value is ended
}

// closeAllGenerationKey holds, on a /ws request, the close generation read before the request
// was authenticated (stampCloseAllGeneration).
const closeAllGenerationKey = schemas.BifrostContextKey("bf-ws-close-all-generation")

// sessionReadTimeout bounds the session read an upgrade makes after it registers. A variable so
// tests can shorten it.
var sessionReadTimeout = 5 * time.Second

// NewWebSocketHandler creates a new WebSocket handler instance. ctx is required; allowedOrigins may
// be empty.
func NewWebSocketHandler(ctx context.Context, allowedOrigins []string) (*WebSocketHandler, error) {
	if ctx == nil {
		return nil, MissingDependency("websocket", "ctx")
	}
	return &WebSocketHandler{
		ctx:            ctx,
		allowedOrigins: allowedOrigins,
		clients:        make(map[*websocket.Conn]*WebSocketClient),
		stopChan:       make(chan struct{}),
		done:           make(chan struct{}),
	}, nil
}

// CheckSessionsWith sets the store an upgrade re-reads its dashboard session from once the
// socket is registered. A nil store turns the read off.
func (h *WebSocketHandler) CheckSessionsWith(store configstore.ConfigStore) {
	if store == nil {
		h.sessions.Store(nil)
		return
	}
	h.sessions.Store(&store)
}

// sessionStillActive reports whether the dashboard session a socket was opened under still
// exists and has not expired. A socket with no session token, or a handler with no session store,
// needs no read. A failed read counts as ended, and so does one that does not finish within
// sessionReadTimeout: the dashboard reconnects with a live session. One store read per upgrade
// that carries a session token.
func (h *WebSocketHandler) sessionStillActive(token string) bool {
	if token == "" {
		return true
	}
	store := h.sessions.Load()
	if store == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(h.ctx, sessionReadTimeout)
	defer cancel()
	return sessionActive(ctx, *store, token)
}

// stampCloseAllGeneration records on a /ws request the close generation as it is before the
// request is authenticated. It runs ahead of every other middleware on the route, so a socket
// whose credentials CloseAllClients superseded carries a generation older than the one it sees
// when it registers. Time O(1); no allocation.
func (h *WebSocketHandler) stampCloseAllGeneration(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		ctx.SetUserValue(closeAllGenerationKey, h.closeAllGeneration.Load())
		next(ctx)
	}
}

// RegisterRoutes registers all WebSocket-related routes
func (h *WebSocketHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	chain := make([]schemas.BifrostHTTPMiddleware, 0, len(middlewares)+1)
	chain = append(chain, h.stampCloseAllGeneration)
	r.GET("/ws", lib.ChainMiddlewares(h.connectStream, append(chain, middlewares...)...))
}

// getUpgrader returns a WebSocket upgrader configured with the current allowed origins
func (h *WebSocketHandler) getUpgrader() websocket.FastHTTPUpgrader {
	return websocket.FastHTTPUpgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(ctx *fasthttp.RequestCtx) bool {
			origin := string(ctx.Request.Header.Peek("Origin"))
			if origin == "" {
				// If no Origin header, check the Host header for direct connections
				host := string(ctx.Request.Header.Peek("Host"))
				return isLocalhost(host)
			}
			// Check if origin is allowed (localhost always allowed + configured origins)
			return IsOriginAllowed(origin, h.allowedOrigins)
		},
	}
}

// isLocalhost checks if the given host is localhost
func isLocalhost(host string) bool {
	// Remove port if present; SplitHostPort also unwraps IPv6 brackets ("[::1]:8080" -> "::1")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// Bare bracketed IPv6 literal without a port ("[::1]"); reject half-bracketed hosts
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return false
		}
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}

	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// connectStream handles WebSocket connections for real-time streaming
func (h *WebSocketHandler) connectStream(ctx *fasthttp.RequestCtx) {
	upgrader := h.getUpgrader()
	err := upgrader.Upgrade(ctx, func(ws *websocket.Conn) {
		// Read safety & liveness
		ws.SetReadLimit(50 << 20) // 50 MiB
		ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		// Create a new client with its own mutex
		client := &WebSocketClient{
			conn: ws,
		}
		// A pong extends the read deadline under the client lock, the lock end() holds while it
		// expires that deadline, so a pong read after end() cannot restore it; a pong on a closing
		// client fails the read instead.
		ws.SetPongHandler(func(string) error {
			client.mu.Lock()
			defer client.mu.Unlock()
			if client.closed || client.closing.Load() {
				return errWebSocketClientClosed
			}
			return ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		})
		client.roleID, client.hasRole = notificationRoleID(ctx)
		client.localAdmin, _ = ctx.UserValue(schemas.IsLocalAdminContextKey).(bool)
		client.sessionToken, _ = ctx.UserValue(schemas.BifrostContextKeySessionToken).(string)
		client.userID, _ = ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
		client.isAPIKey, _ = ctx.UserValue(schemas.IsAPIKeyAuthContextKey).(bool)

		// Register new client. The close generation is read under the same lock CloseAllClients'
		// sweep takes after advancing it, so either the sweep sees this client or this read sees
		// the advanced generation.
		stamped, _ := ctx.UserValue(closeAllGenerationKey).(uint64)
		h.mu.Lock()
		h.clients[ws] = client
		superseded := h.closeAllGeneration.Load() != stamped
		h.mu.Unlock()

		// Clean up on disconnect.
		//
		// The client is deregistered first so no new broadcast picks it up, then
		// closed. close() waits on the client's write lock, so this returns only
		// once every in-flight write has finished — required, because returning
		// from this function lets fasthttp recycle ws underneath any goroutine
		// still holding it from an earlier snapshot.
		//
		// h.mu is released before taking the client lock: writes hold the client
		// lock and take h.mu to deregister themselves, so holding both here in
		// the opposite order would deadlock.
		defer func() {
			h.mu.Lock()
			delete(h.clients, ws)
			h.mu.Unlock()

			client.close()
		}()

		// The session was checked before the upgrade, but a sign-out can delete it and close its
		// sockets before this socket is in h.clients. Reading it once more now that the socket is
		// registered closes that gap: either the sign-out's close sees the socket, or this read
		// sees the session gone.
		if superseded || !h.sessionStillActive(client.sessionToken) {
			client.closing.Store(true)
			client.end(websocket.ClosePolicyViolation, "session ended")
			return
		}

		// Keep connection alive and handle client messages
		// This loop continuously reads and discards incoming WebSocket messages to:
		// 1. Keep the connection alive by processing client pings and control frames
		// 2. Detect when the client disconnects by watching for close frames or errors
		// 3. Maintain proper WebSocket protocol handling without accumulating messages
		for {
			_, _, err := ws.ReadMessage()
			if err != nil {
				// Only log unexpected close errors
				if websocket.IsUnexpectedCloseError(err,
					websocket.CloseNormalClosure,
					websocket.CloseGoingAway,
					websocket.CloseAbnormalClosure,
					websocket.CloseNoStatusReceived) {
					logger.Error("websocket read error: %v", err)
				}
				break
			}
		}
	})

	if err != nil {
		logger.Error("websocket upgrade error: %v", err)
		return
	}
}

// writeSafely runs write against the client's connection under the client's
// write lock, with the client discarded on any failure.
//
// Holding the lock for the whole write is what gives close() something to wait
// on, so a client can never be written to after its handler has released the
// underlying connection.
func (h *WebSocketHandler) writeSafely(client *WebSocketClient, write func(conn *websocket.Conn) error) (writeErr error) {
	if client == nil {
		return fmt.Errorf("websocket client is nil")
	}

	if client.closing.Load() {
		return errWebSocketClientClosed
	}
	client.mu.Lock()
	defer client.mu.Unlock()

	// closing is read again under the lock: a write that passed the check above and then waited
	// here while the session ended must not write after the sign-out returns.
	if client.closed || client.conn == nil || client.closing.Load() {
		return errWebSocketClientClosed
	}
	conn := client.conn

	// discard drops the client on any failure. It runs with client.mu held, and
	// takes h.mu via removeClient — never the reverse.
	discard := func() {
		client.closeLocked()
		h.removeClient(conn)
	}

	defer func() {
		if r := recover(); r != nil {
			writeErr = fmt.Errorf("panic while writing websocket message: %v", r)
			discard()
		}
	}()

	if err := write(conn); err != nil {
		discard()
		return err
	}

	return nil
}

// sendMessageSafely sends a message to a client with proper locking and error handling.
//
// A non-nil allow runs under the client's write lock, right before the write, and the message is skipped
// when it returns false. Checking after the lock is held means a write queued behind a slow one still sees
// a permission revoked while it waited. Because allow runs under the client lock, it must be quick and must
// not call back into the handler.
func (h *WebSocketHandler) sendMessageSafely(client *WebSocketClient, messageType int, data []byte, allow func(client *WebSocketClient) bool) error {
	return h.writeSafely(client, func(conn *websocket.Conn) error {
		if allow != nil && !allow(client) {
			return nil
		}
		// Set a write deadline to prevent hanging connections
		if err := conn.SetWriteDeadline(time.Now().Add(websocketWriteTimeout)); err != nil {
			return err
		}
		if err := conn.WriteMessage(messageType, data); err != nil {
			return err
		}
		// Clear write deadline on successful write.
		return conn.SetWriteDeadline(time.Time{})
	})
}

// sendPingSafely sends a keepalive ping to a client.
//
// Pings go out via WriteControl rather than WriteMessage: WriteControl frames
// the message on its own buffer, so a failed ping cannot leave the connection's
// concurrent-write detector latched and turn every later write on that
// connection into a spurious "concurrent write" panic.
func (h *WebSocketHandler) sendPingSafely(client *WebSocketClient) error {
	return h.writeSafely(client, func(conn *websocket.Conn) error {
		return conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(websocketWriteTimeout))
	})
}

func (h *WebSocketHandler) removeClient(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	h.mu.Lock()
	delete(h.clients, conn)
	h.mu.Unlock()
}

// BroadcastUpdatesToClients sends a store update notification to all connected WebSocket clients
// The tags parameter should match RTK Query tagTypes (e.g., "Providers", "VirtualKeys", "MCPClients")
func (h *WebSocketHandler) BroadcastUpdatesToClients(tags []string) {
	message := struct {
		Type string   `json:"type"`
		Tags []string `json:"tags"`
	}{
		Type: "store_update",
		Tags: tags,
	}

	data, err := sonic.Marshal(message)
	if err != nil {
		logger.Error("failed to marshal store update: %v", err)
		return
	}

	h.BroadcastMarshaledMessage(data)
}

// BroadcastEvent sends a typed event to all connected WebSocket clients.
// Any subsystem can use this to push real-time updates to the frontend.
func (h *WebSocketHandler) BroadcastEvent(eventType string, data interface{}) {
	message := struct {
		Type string      `json:"type"`
		Data interface{} `json:"data"`
	}{
		Type: eventType,
		Data: data,
	}

	bytes, err := sonic.Marshal(message)
	if err != nil {
		logger.Error("failed to marshal event %s: %v", eventType, err)
		return
	}

	h.BroadcastMarshaledMessage(bytes)
}

// BroadcastNotification sends a dedicated notification event only to clients
// whose authenticated role is part of the notification audience.
func (h *WebSocketHandler) BroadcastNotification(notification *schemas.Notification) {
	message := struct {
		Type string                `json:"type"`
		Data *schemas.Notification `json:"data"`
	}{Type: "notification", Data: notification}
	data, err := sonic.Marshal(message)
	if err != nil {
		logger.Error("failed to marshal notification: %v", err)
		return
	}
	h.mu.RLock()
	clients := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		if client.localAdmin || notificationVisibleToRole(notification, client.roleID, client.hasRole) {
			clients = append(clients, client)
		}
	}
	h.mu.RUnlock()
	for _, client := range clients {
		if err := h.sendMessageSafely(client, websocket.TextMessage, data, nil); err != nil && !errors.Is(err, errWebSocketClientClosed) {
			logger.Error("failed to send notification to client: %v", err)
		}
	}
}

// BroadcastMarshaledMessage sends an adaptive routing update to all connected WebSocket clients
func (h *WebSocketHandler) BroadcastMarshaledMessage(data []byte) {
	// Get a snapshot of clients to avoid holding the lock during writes
	h.mu.RLock()
	clients := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.mu.RUnlock()

	// Send message to each client safely. A client that disconnected between the
	// snapshot and the write is expected, not an error worth logging.
	for _, client := range clients {
		if err := h.sendMessageSafely(client, websocket.TextMessage, data, nil); err != nil && !errors.Is(err, errWebSocketClientClosed) {
			logger.Error("failed to send message to client: %v", err)
		}
	}
}

// DashboardSockets closes open dashboard sockets when the sessions they were opened under end.
// Authentication is checked once, at the upgrade, so whatever ends a session must also end its
// sockets, or they keep receiving events after the logout.
type DashboardSockets interface {
	// CloseSessionClients closes every socket opened under the session token.
	CloseSessionClients(token string)
	// CloseAllClients closes every socket, for when every session ends at once.
	CloseAllClients()
}

// CloseSessionClients closes every socket opened under the session token. An empty token matches
// nothing: sockets no session opened end only with CloseAllClients.
func (h *WebSocketHandler) CloseSessionClients(token string) {
	if token == "" {
		return
	}
	h.closeClients(func(client *WebSocketClient) bool { return client.sessionToken == token })
}

// CloseAllClients closes every open socket. The handler keeps accepting new upgrades. It advances
// the close generation before the sweep, so an upgrade authenticated before the call that
// registers after the sweep ends itself, with or without a session token.
func (h *WebSocketHandler) CloseAllClients() {
	h.closeAllGeneration.Add(1)
	h.closeClients(func(*WebSocketClient) bool { return true })
}

// dashboardSocketCloseWait bounds how long ending a session waits for its sockets to close, in
// total, however many there are. A variable so tests can shorten it.
var dashboardSocketCloseWait = 2 * time.Second

// closeClients ends the sockets match selects. Each socket's upgrade handler then sees its read
// fail and deregisters it, as on any disconnect. end() runs outside h.mu: it waits on the client's
// write lock, and a write holding that lock takes h.mu to deregister itself.
//
// The caller is an HTTP handler (sign-out, a password change), so a socket stalled on a slow write
// must not hold up its response. Every matched socket is marked closing first, so writes not yet
// holding its lock skip it, then all are ended at once, and the wait for them is bounded by one
// dashboardSocketCloseWait deadline. A socket still busy at the deadline finishes closing in the
// background, within its own write deadline. Time is O(len(h.clients)) for the match plus one
// goroutine per matched socket; the response waits at most dashboardSocketCloseWait.
func (h *WebSocketHandler) closeClients(match func(*WebSocketClient) bool) {
	h.mu.RLock()
	matched := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		if match(client) {
			client.closing.Store(true)
			matched = append(matched, client)
		}
	}
	h.mu.RUnlock()
	if len(matched) == 0 {
		return
	}
	var wg sync.WaitGroup
	var unfinished atomic.Int64
	unfinished.Store(int64(len(matched)))
	wg.Add(len(matched))
	for _, client := range matched {
		go func() {
			defer wg.Done()
			defer unfinished.Add(-1)
			client.end(websocket.ClosePolicyViolation, "session ended")
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(dashboardSocketCloseWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logger.Warn("ending a session: %d of %d dashboard sockets still closing after %s; they finish in the background", unfinished.Load(), len(matched), dashboardSocketCloseWait)
	}
}

// BroadcastMarshaledMessageTo sends data only to the connected clients allow accepts, for messages not every
// signed-in user may see. allow runs for each client right before its write, under that client's write lock
// and outside the client-list lock, so a permission that changes while earlier writes are in progress, or while
// this write waits for the client's lock, applies to every client not yet written to. Because it runs under
// the client's write lock, allow must be quick and must not call back into the handler.
// A client's identity is the one it connected with (see RoleID and IsLocalAdmin).
func (h *WebSocketHandler) BroadcastMarshaledMessageTo(data []byte, allow func(client *WebSocketClient) bool) {
	h.mu.RLock()
	clients := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.mu.RUnlock()

	for _, client := range clients {
		if err := h.sendMessageSafely(client, websocket.TextMessage, data, allow); err != nil && !errors.Is(err, errWebSocketClientClosed) {
			logger.Error("failed to send message to client: %v", err)
		}
	}
}

// RoleID returns the role the client authenticated with when it connected, and false when it has none, as for
// a local admin or an API key.
func (c *WebSocketClient) RoleID() (uint, bool) {
	return c.roleID, c.hasRole
}

// IsLocalAdmin reports whether the client connected as the local admin.
func (c *WebSocketClient) IsLocalAdmin() bool {
	return c.localAdmin
}

// UserID returns the user ID the auth middleware set when the client connected, and "" when it set none, as for
// a local admin. For an API-key connection it can hold the key creator's ID, which is not a session login, so a
// permission check must test IsAPIKey before trusting it.
func (c *WebSocketClient) UserID() string {
	return c.userID
}

// IsAPIKey reports whether the client authenticated with an API key when it connected, rather than with a
// session.
func (c *WebSocketClient) IsAPIKey() bool {
	return c.isAPIKey
}

// StartHeartbeat starts sending periodic heartbeat messages to keep connections alive
func (h *WebSocketHandler) StartHeartbeat() {
	ticker := time.NewTicker(30 * time.Second)
	go func() {
		defer func() {
			ticker.Stop()
			close(h.done)
		}()

		for {
			select {
			case <-h.ctx.Done():
				logger.Info("got context cancel(), stopping webserver")
				return
			case <-ticker.C:
				// Get a snapshot of clients to avoid holding the lock during writes
				h.mu.RLock()
				clients := make([]*WebSocketClient, 0, len(h.clients))
				for _, client := range h.clients {
					clients = append(clients, client)
				}
				h.mu.RUnlock()

				// Send heartbeat to each client safely
				for _, client := range clients {
					if err := h.sendPingSafely(client); err != nil && !errors.Is(err, errWebSocketClientClosed) {
						logger.Error("failed to send heartbeat: %v", err)
					}
				}
			case <-h.stopChan:
				return
			}
		}
	}()
}

// Stop gracefully shuts down the WebSocket handler
func (h *WebSocketHandler) Stop() {
	close(h.stopChan) // Signal heartbeat goroutine to stop
	<-h.done          // Wait for heartbeat goroutine to finish

	// Close all client connections.
	//
	// Detach the map under h.mu, then close outside it: close() waits on each
	// client's write lock, and a write holding that lock takes h.mu to
	// deregister itself. Closing while holding h.mu would deadlock.
	h.mu.Lock()
	clients := make([]*WebSocketClient, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.clients = make(map[*websocket.Conn]*WebSocketClient)
	h.mu.Unlock()

	for _, client := range clients {
		client.close()
	}
}
