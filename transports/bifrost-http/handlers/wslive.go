package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

const (
	liveBootstrapTimeout = 15 * time.Second
	liveMaxFrameBytes    = 16 << 20
)

// WSLiveHandler relays GPT Live primary WebSocket sessions and bills them as they run.
type WSLiveHandler struct {
	gateway  *liveGateway
	config   *lib.Config
	pool     *bfws.Pool
	sessions *bfws.SessionManager
}

// NewWSLiveHandler creates a new GPT Live WebSocket handler. client, config and pool are required.
func NewWSLiveHandler(client *bifrost.Bifrost, config *lib.Config, pool *bfws.Pool) (*WSLiveHandler, error) {
	if err := requireWSDependencies("ws live", client, config, pool); err != nil {
		return nil, err
	}
	return &WSLiveHandler{
		gateway:  &liveGateway{client: client, config: config, handlerStore: config},
		config:   config,
		pool:     pool,
		sessions: bfws.NewSessionManager(config.WebSocketConfig.MaxConnections),
	}, nil
}

// RegisterRoutes registers the GPT Live primary and sideband endpoints at the base path and the
// OpenAI integration paths.
func (h *WSLiveHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	primary := lib.ChainMiddlewares(h.handleUpgrade, middlewares...)
	r.GET("/v1/live/sessions", primary)
	for _, path := range integrations.OpenAILivePaths("/openai") {
		r.GET(path, primary)
	}
	fork := lib.ChainMiddlewares(h.handleFork, middlewares...)
	r.GET("/v1/live/sessions/{session_id}/fork", fork)
	for _, path := range integrations.OpenAILiveSessionPaths("/openai", "fork") {
		r.GET(path, fork)
	}
	attach := lib.ChainMiddlewares(h.handleAttach, middlewares...)
	r.GET("/v1/live/sessions/{session_id}/attach", attach)
	for _, path := range integrations.OpenAILiveSessionPaths("/openai", "attach") {
		r.GET(path, attach)
	}
}

func (h *WSLiveHandler) Close() {
	if h == nil || h.sessions == nil {
		return
	}
	h.sessions.CloseAll()
}

// upgrade completes the WebSocket upgrade and reports whether it succeeded; serve then runs on
// the connection once this handler returns.
func (h *WSLiveHandler) upgrade(ctx *fasthttp.RequestCtx, up *liveRequest, serve func(clientConn *realtimeClientConn)) bool {
	upgrader := ws.FastHTTPUpgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(ctx *fasthttp.RequestCtx) bool {
			origin := string(ctx.Request.Header.Peek("Origin"))
			return origin == "" || IsOriginAllowed(origin, h.config.ClientSettings().AllowedOrigins)
		},
	}
	err := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		defer conn.Close()
		defer recoverWebSocketSession(conn)
		defer up.cancel()
		serve(newRealtimeClientConn(conn))
	})
	if err != nil {
		up.cancel()
		logger.Warn("websocket upgrade failed for %s: %v", up.path, err)
		return false
	}
	return true
}

func (h *WSLiveHandler) handleUpgrade(ctx *fasthttp.RequestCtx) {
	up, ok := h.gateway.prepareRequest(ctx)
	if !ok {
		return
	}
	h.upgrade(ctx, up, func(clientConn *realtimeClientConn) {
		h.serveSession(clientConn, up.preReqCtx, up.setupHeaders, up.path, up.middlewareValues)
	})
}

// handleFork creates a new primary on a stored conversation, not a sideband on the old one.
func (h *WSLiveHandler) handleFork(ctx *fasthttp.RequestCtx) {
	up, ok := h.gateway.prepareRequest(ctx)
	if !ok || !h.gateway.resolveSession(ctx, up) {
		return
	}
	h.upgrade(ctx, up, func(clientConn *realtimeClientConn) {
		h.serveSession(clientConn, up.preReqCtx, up.setupHeaders, up.path, up.middlewareValues, up)
	})
}

// handleAttach joins a sideband to a running session. The sideband bills nothing, the primary does.
func (h *WSLiveHandler) handleAttach(ctx *fasthttp.RequestCtx) {
	up, ok := h.gateway.prepareRequest(ctx)
	if !ok || !h.gateway.resolveSession(ctx, up) {
		return
	}
	// Unlike a new session, a sideband needs nothing from the client after the upgrade, so its
	// key and upstream are settled first and a refusal is a plain HTTP status.
	relay, bifrostErr := h.openSideband(up)
	if bifrostErr != nil {
		up.cancel()
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	if !h.upgrade(ctx, up, func(clientConn *realtimeClientConn) { h.serveSideband(relay, clientConn) }) {
		closeSideband(relay.ctx, relay.hooks, relay.provider, relay.key, relay.startedAt, sidebandUpgradeRefusal(ctx.Response.StatusCode()))
		relay.cancel()
		h.pool.Discard(relay.upstream)
	}
}

// openSideband selects a key and dials the provider's attach endpoint on it.
func (h *WSLiveHandler) openSideband(up *liveRequest) (*liveSidebandRelay, *schemas.BifrostError) {
	ctx, cancel := h.gateway.sessionContext(up.setupHeaders, up.preReqCtx, up.middlewareValues, up.path)
	startedAt := time.Now()
	hooks, bifrostErr := h.gateway.admitSideband(ctx, up.providerKey, up.sessionID)
	if bifrostErr != nil {
		cancel()
		return nil, bifrostErr
	}
	key, bifrostErr := h.gateway.controlKey(ctx, up.providerKey)
	if bifrostErr != nil {
		closeSideband(ctx, hooks, up.providerKey, schemas.Key{}, startedAt, bifrostErr)
		cancel()
		return nil, bifrostErr
	}
	upstream, bifrostErr := h.dial(ctx, up.provider, up.providerKey, key, schemas.LiveConnectionSideband, up.sessionID)
	if bifrostErr != nil {
		closeSideband(ctx, hooks, up.providerKey, key, startedAt, bifrostErr)
		cancel()
		return nil, bifrostErr
	}
	return &liveSidebandRelay{
		liveUpdatePolicy: liveUpdatePolicy{models: h.gateway.client, provider: up.providerKey, key: key, checkKeyModels: true},
		upstream:         upstream,
		cancel:           cancel,
		ctx:              ctx,
		hooks:            hooks,
		startedAt:        startedAt,
	}, nil
}

// sidebandUpgradeRefusal describes an upgrade the WebSocket upgrader refused, with the status it
// answered: 403 for an origin the deployment does not allow, 400 for a bad handshake.
func sidebandUpgradeRefusal(status int) *schemas.BifrostError {
	if status < 400 {
		status = 400
	}
	return newRealtimeWireBifrostError(status, "invalid_request_error", "the sideband's WebSocket upgrade was refused")
}

// serveSideband relays one sideband on an upgraded connection and releases what openSideband took.
func (h *WSLiveHandler) serveSideband(relay *liveSidebandRelay, clientConn *realtimeClientConn) {
	defer relay.cancel()
	defer h.pool.Discard(relay.upstream)
	clientConn.startHeartbeat()
	defer clientConn.stopHeartbeat()

	if _, sessionErr := h.sessions.Create(clientConn.conn); sessionErr != nil {
		refusal := newRealtimeWireBifrostError(429, "rate_limit_exceeded", sessionErr.Error())
		clientConn.writeRealtimeError(refusal)
		closeSideband(relay.ctx, relay.hooks, relay.provider, relay.key, relay.startedAt, refusal)
		return
	}
	defer h.sessions.Remove(clientConn.conn)
	relay.clientConn = clientConn
	ended := relay.run()
	closeSideband(relay.ctx, relay.hooks, relay.provider, relay.key, relay.startedAt, ended)
}

// serveSession runs one live session: bootstrap, admission, dial, relay, close.
func (h *WSLiveHandler) serveSession(clientConn *realtimeClientConn, preReqCtx *schemas.BifrostContext, setupHeaders *sessionHeaders, path string, middlewareValues map[any]any, fork ...*liveRequest) {
	clientConn.startHeartbeat()
	defer clientConn.stopHeartbeat()

	isFork := len(fork) > 0
	startFrame, start, err := readLiveSessionStart(clientConn, isFork)
	if err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return
	}
	// The model arrives in-band, so the pre-request pipeline runs after the upgrade, still before
	// a session slot or an upstream connection exists.
	var target liveTarget
	var bifrostErr *schemas.BifrostError
	if isFork {
		target, bifrostErr = h.gateway.resolveForkTarget(fork[0], startFrame, start)
	} else {
		target, bifrostErr = h.gateway.resolveTarget(preReqCtx, path, start)
	}
	if bifrostErr != nil {
		clientConn.writeRealtimeError(bifrostErr)
		return
	}

	session, sessionErr := h.sessions.Create(clientConn.conn)
	if sessionErr != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(429, "rate_limit_exceeded", sessionErr.Error()))
		return
	}
	defer h.sessions.Remove(clientConn.conn)

	admission, bifrostErr := h.gateway.admit(setupHeaders, preReqCtx, middlewareValues, path, target, session.ID())
	if bifrostErr != nil {
		clientConn.writeRealtimeError(bifrostErr)
		return
	}
	admission.meter.setTransport("websocket")
	defer admission.cancel()
	// Every exit from here on bills what OpenAI reported; a session.closed finish runs first.
	defer func() { admission.meter.finish(admission.meter.lastReportedSeconds()) }()

	// A failure before the session runs is the session's outcome: abort posts it to the plugins
	// and makes the deferred finish a no-op, so no transport minimum is billed as a success.
	if isFork {
		startFrame, err = rewriteLiveForkModels(startFrame, start, admission)
	} else {
		startFrame, err = rewriteLiveModels(startFrame, start, admission.key, target.voiceModel, target.backendModel)
	}
	if err != nil {
		bifrostErr := newRealtimeWireBifrostError(500, "server_error", "failed to prepare session.start: "+err.Error())
		admission.meter.abort(bifrostErr)
		clientConn.writeRealtimeError(bifrostErr)
		return
	}
	kind, sourceID := schemas.LiveConnectionPrimary, ""
	if isFork {
		kind, sourceID = schemas.LiveConnectionFork, fork[0].sessionID
	}
	upstream, bifrostErr := h.dial(admission.ctx, admission.provider, admission.providerKey, admission.key, kind, sourceID)
	if bifrostErr != nil {
		admission.meter.abort(bifrostErr)
		_ = clientConn.WriteMessage(ws.TextMessage, liveHandshakeEvent(bifrostErr))
		return
	}
	// A live socket is one session; it is never returned to the pool for reuse.
	defer h.pool.Discard(upstream)
	if err := upstream.WriteMessage(ws.TextMessage, startFrame); err != nil {
		bifrostErr := newRealtimeWireBifrostError(502, "server_error", "failed to send session.start upstream")
		admission.meter.abort(bifrostErr)
		clientConn.writeRealtimeError(bifrostErr)
		return
	}

	relay := &liveWSRelay{clientConn: clientConn, upstream: upstream}
	relay.liveSessionController = admission.controller(h.gateway, relay)
	relay.storeHistory = providerUtils.GetJSONField(startFrame, "session.store").Bool() || isFork && !providerUtils.JSONFieldExists(startFrame, "session.store")
	relay.run()
}

// dial opens an upstream live WebSocket of the given kind on key.
func (h *WSLiveHandler) dial(ctx *schemas.BifrostContext, provider schemas.LiveProvider, providerKey schemas.ModelProvider, key schemas.Key, kind schemas.LiveConnectionKind, sessionID string) (*bfws.UpstreamConn, *schemas.BifrostError) {
	wsURL, bifrostErr := provider.LiveWebSocketURL(key, kind, sessionID)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	headers, bifrostErr := provider.LiveHeaders(ctx, key)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	var proxyConfig *schemas.ProxyConfig
	if stored, ok := h.config.LiveStore.Collections.Providers.Get(string(providerKey)); ok {
		proxyConfig = stored.Config.ProxyConfig
	}
	upstream, err := h.pool.Get(bfws.PoolKey{Provider: providerKey, KeyID: key.ID, Endpoint: wsURL}, mapToHTTPHeader(headers), proxyConfig)
	if err != nil {
		var handshake *bfws.HandshakeError
		if errors.As(err, &handshake) && handshake.StatusCode >= 400 && handshake.StatusCode <= 599 {
			// Do not log the captured provider body; it may contain caller data.
			// 中文：错误原文提供给调用方，不在网关日志中额外复制敏感正文。
			logger.Warn("live %s dial rejected with HTTP status %d", kind, handshake.StatusCode)
			return nil, liveHandshakeError(handshake)
		}
		logger.Warn("live %s dial failed", kind)
		return nil, newRealtimeWireBifrostError(502, "server_error", fmt.Sprintf("failed to open the %s live connection at the provider", kind))
	}
	return upstream, nil
}

// liveHandshakeError saves only representation and diagnostic headers, never authentication or
// hop-by-hop ones. HTTP sidebands can then answer the original status without rebuilding JSON.
// 中文：上游握手失败时只保留内容及诊断头；鉴权、Cookie、逐跳连接头不能跨连接转发。
func liveHandshakeError(handshake *bfws.HandshakeError) *schemas.BifrostError {
	err := newRealtimeWireBifrostError(handshake.StatusCode, "upstream_connection_error", "upstream live websocket handshake rejected")
	response := &schemas.LiveHTTPErrorResponse{
		StatusCode: handshake.StatusCode, Body: handshake.Body, Truncated: handshake.Truncated,
		Headers: make(map[string]string),
	}
	for key, values := range handshake.Headers {
		name := strings.ToLower(key)
		switch name {
		case "content-type", "content-encoding", "retry-after", "x-request-id", "openai-request-id":
			response.Headers[name] = strings.Join(values, ", ")
		default:
			if strings.HasPrefix(name, "x-ratelimit-") {
				response.Headers[name] = strings.Join(values, ", ")
			}
		}
	}
	err.LiveHTTPResponse = response
	return err
}

// liveHandshakeEvent adapts an HTTP rejection only when the downstream is already upgraded.
// Preserve the raw JSON error object and extensions, and carry HTTP status separately. Non-JSON
// or truncated bytes use base64 so even invalid UTF-8 survives; no fabricated upstream error.
// 中文：主 WS 已升级，不能再发 HTTP 状态行。保留原始 error 对象及扩展字段，
// 其他正文用 base64 无损携带，并注明截断状态。
func liveHandshakeEvent(err *schemas.BifrostError) []byte {
	payload := newRealtimeTurnErrorEventPayload(err)
	if err == nil || err.LiveHTTPResponse == nil {
		return payload
	}
	raw := err.LiveHTTPResponse
	// SetRawJSONField uses raw JSON rather than parsing and serializing the provider's object.
	providerError := providerUtils.GetJSONField(raw.Body, "error")
	if !raw.Truncated && gjson.ValidBytes(raw.Body) && providerError.IsObject() {
		if updated, setErr := providerUtils.SetRawJSONField(raw.Body, "type", []byte(`"error"`)); setErr == nil {
			payload = updated
		}
	} else {
		body, _ := schemas.Marshal(base64.StdEncoding.EncodeToString(raw.Body))
		payload, _ = providerUtils.SetRawJSONField(payload, "upstream_body_base64", body)
		if raw.Truncated {
			payload, _ = providerUtils.SetRawJSONField(payload, "upstream_body_truncated", []byte("true"))
		}
	}
	status, _ := schemas.Marshal(raw.StatusCode)
	payload, _ = providerUtils.SetRawJSONField(payload, "http_status", status)
	return payload
}

// readLiveSessionStart reads the bootstrap frame, which must be session.start.
func readLiveSessionStart(clientConn *realtimeClientConn, fork ...bool) ([]byte, *schemas.LiveSession, error) {
	clientConn.conn.SetReadLimit(liveMaxFrameBytes)
	if err := clientConn.conn.SetReadDeadline(time.Now().Add(liveBootstrapTimeout)); err != nil {
		return nil, nil, err
	}
	defer clientConn.refreshReadDeadline()
	messageType, message, err := clientConn.conn.ReadMessage()
	if err != nil {
		return nil, nil, fmt.Errorf("session.start was not received: %w", err)
	}
	if messageType != ws.TextMessage {
		return nil, nil, errors.New("live sessions only accept text messages")
	}
	if schemas.LiveEventTypeOf(message) != schemas.LiveEventSessionStart {
		return nil, nil, errors.New("the first event of a live session must be session.start")
	}
	session, err := liveStartRouting(message)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse session.start JSON: %w", err)
	}
	if session == nil || (len(fork) == 0 || !fork[0]) && strings.TrimSpace(session.Model) == "" {
		return nil, nil, errors.New("session.start requires session.model (or a session overrides object for a fork)")
	}
	return message, session, nil
}

// liveWSRelay carries a live session over WebSockets. Frames pass through untouched; the
// controller reads control events by type, without decoding audio.
type liveWSRelay struct {
	*liveSessionController
	clientConn *realtimeClientConn
	upstream   *bfws.UpstreamConn
}

func (r *liveWSRelay) sendUpstream(message []byte) error {
	return r.upstream.WriteMessage(ws.TextMessage, message)
}

func (r *liveWSRelay) sendClient(message []byte) error {
	return r.clientConn.WriteMessage(ws.TextMessage, message)
}

func (r *liveWSRelay) abandonUpstream() {
	_ = r.upstream.Close()
}

func (r *liveWSRelay) run() {
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		defer r.recoverPump()
		r.pumpClient()
	}()
	go func() {
		defer r.recoverPump()
		r.watchStale()
	}()
	r.pumpUpstreamRecovering()
	releaseLiveClient(r.clientConn, r.clientGone.Load(), clientDone)
}

// pumpUpstreamRecovering runs the upstream pump and, if it panics (a billing post-hook, say),
// ends the session the way an upstream drop does: the panic is logged, the client is told, the
// upstream is abandoned and upstreamEnded releases the stale watcher and bills what was spent.
// The upgrade callback's own recover would keep the process alive but skip all of that, leaving
// a watcher per failure behind.
func (r *liveWSRelay) pumpUpstreamRecovering() {
	defer func() {
		if rec := recover(); rec != nil {
			logWebSocketPanic(r.clientConn.conn, rec)
			r.sendError(newRealtimeWireBifrostError(500, "server_error", "the live session is ending after an internal error"))
			r.abandonUpstream()
			// Ending the session bills what was spent through the same hooks that may have
			// just panicked; a second panic is logged and the watcher is still released.
			defer func() {
				if again := recover(); again != nil {
					logWebSocketPanic(r.clientConn.conn, again)
				}
			}()
			r.upstreamEnded()
		}
	}()
	r.pumpUpstream()
}

// recoverPump is deferred on the goroutines of a live session that run past the recover of the
// upgrade callback (the client pump, where plugin hooks run, and the stale watcher). A panic
// there ends this session the way a refusal does, with the client told and the usage spent so
// far still billed, instead of ending the process. The client sees a fixed message, never the
// panic value.
func (r *liveWSRelay) recoverPump() {
	if rec := recover(); rec != nil {
		logWebSocketPanic(r.clientConn.conn, rec)
		r.sendError(newRealtimeWireBifrostError(500, "server_error", "the live session is ending after an internal error"))
		r.requestClose()
	}
}

// liveCloseHandshakeGrace bounds the wait for the client's close reply before its socket is dropped.
const liveCloseHandshakeGrace = time.Second

// releaseLiveClient ends the client side once the upstream is gone. A client still connected is
// sent a close frame and given liveCloseHandshakeGrace to answer it: dropping the socket sooner
// can make its library discard frames read alongside the close frame, losing session.closed.
// Close on a fasthttp hijacked connection does not interrupt a pending read, so a repeated read
// deadline releases it after that (a pong pushes one deadline out).
func releaseLiveClient(clientConn *realtimeClientConn, clientGone bool, clientDone <-chan struct{}) {
	if !clientGone {
		// WriteControl is safe alongside the connection's other writers.
		_ = clientConn.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.CloseNormalClosure, "live session ended"), time.Now().Add(realtimeWSWriteTimeout))
		select {
		case <-clientDone:
			return
		case <-time.After(liveCloseHandshakeGrace):
		}
	}
	for {
		_ = clientConn.conn.SetReadDeadline(time.Now())
		select {
		case <-clientDone:
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// liveSidebandRelay carries a sideband: client commands pass the session's update check, upstream
// events pass through. The client leaving ends only the sideband.
type liveSidebandRelay struct {
	liveUpdatePolicy
	clientConn *realtimeClientConn
	upstream   *bfws.UpstreamConn
	cancel     context.CancelFunc // the sideband's context; nil in tests
	clientGone atomic.Bool

	ctx       *schemas.BifrostContext    // the sideband's request context, which its row is written on
	hooks     *bifrost.RealtimeTurnHooks // nil in tests
	startedAt time.Time
}

// run relays until either side ends. It reports an upstream that ended while the client was still
// attached, so the sideband's row records the failure the client was told about; a client that
// left, or an upstream that closed normally, is not a failure.
func (r *liveSidebandRelay) run() *schemas.BifrostError {
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		// pumpClient closes the upstream on the way out, which ends the sideband; a panic
		// in the update check takes that same exit instead of ending the process.
		defer recoverWebSocketSession(r.clientConn.conn)
		r.pumpClient()
	}()
	ended := r.pumpUpstream()
	releaseLiveClient(r.clientConn, r.clientGone.Load(), clientDone)
	return ended
}

func (r *liveSidebandRelay) pumpClient() {
	defer func() { _ = r.upstream.Close() }()
	for {
		messageType, message, err := r.clientConn.ReadMessage()
		if err != nil {
			r.clientGone.Store(true)
			return
		}
		if messageType != ws.TextMessage {
			r.clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "live sessions only accept text messages"))
			continue
		}
		if !liveUniqueFields(gjson.ParseBytes(message), "type") {
			r.clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "duplicate event type"))
			continue
		}
		if schemas.LiveEventTypeOf(message) == schemas.LiveEventSessionUpdate {
			checked, _, bifrostErr := r.check(message)
			if bifrostErr != nil {
				r.clientConn.writeRealtimeError(bifrostErr)
				continue
			}
			message = checked
		}
		if err := r.upstream.WriteMessage(ws.TextMessage, message); err != nil {
			return
		}
	}
}

func (r *liveSidebandRelay) pumpUpstream() *schemas.BifrostError {
	for {
		messageType, message, err := r.upstream.ReadMessage()
		if err != nil {
			if r.clientGone.Load() {
				return nil
			}
			forwarded := forwardLiveClose(r.clientConn, err)
			if isNormalWebSocketClosure(err) {
				return nil
			}
			ended := newRealtimeWireBifrostError(502, "server_error", "the live session's upstream connection ended")
			// A forwarded abnormal close still fails the post-hooks.
			// 中文：原样转发异常关闭帧，但计费、日志等后置钩子仍收到失败。
			if !forwarded {
				r.clientConn.writeRealtimeError(ended)
			}
			return ended
		}
		if r.clientGone.Load() {
			continue
		}
		if err := r.clientConn.WriteMessage(messageType, message); err != nil {
			r.clientGone.Store(true)
		}
	}
}

func (r *liveWSRelay) pumpClient() {
	for {
		messageType, message, err := r.clientConn.ReadMessage()
		if err != nil {
			r.clientLeft()
			return
		}
		if messageType != ws.TextMessage {
			r.sendError(newRealtimeWireBifrostError(400, "invalid_request_error", "live sessions only accept text messages"))
			continue
		}
		forward, ok := r.fromClient(message)
		if !ok {
			continue
		}
		if err := r.sendUpstream(forward); err != nil {
			return
		}
	}
}

func (r *liveWSRelay) pumpUpstream() {
	for {
		messageType, message, err := r.upstream.ReadMessage()
		if err != nil {
			// An unexpected terminal close before session.closed still reports the incomplete
			// session to the app, followed by the actual provider close if present.
			// 中文：没有收到 session.closed 时仍提示会话未完成，然后透传真实关闭帧。
			r.upstreamEndedEarly("")
			if !r.clientGone.Load() {
				forwardLiveClose(r.clientConn, err)
			}
			return
		}
		if messageType != ws.TextMessage {
			if !r.clientGone.Load() {
				_ = r.clientConn.WriteMessage(messageType, message)
			}
			continue
		}
		sessionClosed := r.fromUpstream(message)
		r.forwardToClient(message)
		if sessionClosed {
			return
		}
	}
}

// forwardLiveClose relays a real provider close frame, not local synthetic TCP/TLS failures.
// 中文：收到真实 Close 帧才传递原关闭码及原因；无帧的异常断开继续发送网关错误。
func forwardLiveClose(client *realtimeClientConn, err error) bool {
	var closeErr *ws.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code == ws.CloseAbnormalClosure || closeErr.Code == ws.CloseTLSHandshake {
		return false
	}
	_ = client.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(closeErr.Code, closeErr.Text), time.Now().Add(realtimeWSWriteTimeout))
	return true
}
