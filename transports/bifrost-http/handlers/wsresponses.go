package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

// wsWriter abstracts a WebSocket write target. Both *ws.Conn (pre-session)
// and *bfws.Session (post-session, mutex-protected) satisfy this interface.
type wsWriter interface {
	WriteMessage(messageType int, data []byte) error
}

// WSResponsesHandler handles WebSocket connections for the Responses API WebSocket Mode.
// Clients connect via `GET /v1/responses` with a WS upgrade and send `response.create` events.
// Each event is routed through the standard Bifrost inference pipeline (PreLLMHook, key selection,
// provider call, PostLLMHook) via the HTTP bridge, with native WS upstream as an optimization.
type WSResponsesHandler struct {
	client       *bifrost.Bifrost
	config       *lib.Config
	handlerStore lib.HandlerStore
	pool         *bfws.Pool
	sessions     *bfws.SessionManager
	upgrader     ws.FastHTTPUpgrader
}

// NewWSResponsesHandler creates a new WebSocket Responses handler.
func NewWSResponsesHandler(client *bifrost.Bifrost, config *lib.Config, pool *bfws.Pool) *WSResponsesHandler {
	maxConns := config.WebSocketConfig.MaxConnections

	return &WSResponsesHandler{
		client:       client,
		config:       config,
		handlerStore: config,
		pool:         pool,
		sessions:     bfws.NewSessionManager(maxConns),
		upgrader: ws.FastHTTPUpgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin: func(ctx *fasthttp.RequestCtx) bool {
				origin := string(ctx.Request.Header.Peek("Origin"))
				if origin == "" {
					return true
				}
				return IsOriginAllowed(origin, config.ClientConfig.AllowedOrigins)
			},
		},
	}
}

// Close gracefully shuts down all active WebSocket responses sessions.
func (h *WSResponsesHandler) Close() {
	if h == nil || h.sessions == nil {
		return
	}
	h.sessions.CloseAll()
}

// RegisterRoutes registers the WebSocket Responses endpoint at the base path
// and all OpenAI integration paths.
func (h *WSResponsesHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handler := lib.ChainMiddlewares(h.handleUpgrade, middlewares...)
	// Base path (outside integration prefix)
	r.GET("/v1/responses", handler)
	// OpenAI integration paths (/openai/v1/responses, /openai/responses, /openai/openai/responses)
	for _, path := range integrations.OpenAIWSResponsesPaths("/openai") {
		r.GET(path, handler)
	}
}

// endSession tears down a client's session when its connection ends, normally or after a
// recovered panic. The upstream a session pins between turns was borrowed from the pool, so it goes
// back through the pool exactly once before the session is removed: Session.Close only closes it,
// which would leave it counted in flight, and a pool at its limit then refuses every later borrow.
// Upstreams dialed with request-scoped headers are never pinned, so whatever is pinned is pooled.
func (h *WSResponsesHandler) endSession(conn *ws.Conn) {
	if session := h.sessions.Get(conn); session != nil {
		if upstream := session.Upstream(); upstream != nil {
			session.SetUpstream(nil)
			if h.pool != nil {
				h.pool.Discard(upstream)
			}
		}
	}
	h.sessions.Remove(conn)
}

// handleUpgrade upgrades the HTTP connection to WebSocket and starts the event loop.
func (h *WSResponsesHandler) handleUpgrade(ctx *fasthttp.RequestCtx) {
	err := h.upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		defer conn.Close()
		defer recoverWebSocketSession(conn)

		session, sessionErr := h.sessions.Create(conn)
		if sessionErr != nil {
			writeWSError(conn, 429, "websocket_connection_limit_reached", sessionErr.Error())
			return
		}
		defer h.endSession(conn)

		// Capture session headers from the upgrade request for per-event context creation
		sessionHeaders := captureSessionHeaders(ctx)

		h.eventLoop(conn, session, sessionHeaders)
	})
	if err != nil {
		logger.Warn("websocket upgrade failed for /v1/responses: %v", err)
	}
}

// sessionHeaders holds request headers and credentials captured during session setup.
type sessionHeaders struct {
	authorization string
	virtualKey    string
	apiKey        string
	googAPIKey    string
	xiAPIKey      string
	baggage       string
	headers       map[string][]string
	query         map[string]string // lowercased query params of the upgrade request
	clientIP      string            // forwarded client IP, else the TCP peer; stored only when capture_client_ip is on
}

// captureSessionHeaders copies all request headers for use after the setup request ends.
func captureSessionHeaders(ctx *fasthttp.RequestCtx) *sessionHeaders {
	capturedHeaders := &sessionHeaders{
		authorization: string(ctx.Request.Header.Peek("Authorization")),
		virtualKey:    string(ctx.Request.Header.Peek("x-bf-vk")),
		apiKey:        string(ctx.Request.Header.Peek("x-api-key")),
		googAPIKey:    string(ctx.Request.Header.Peek("x-goog-api-key")),
		xiAPIKey:      string(ctx.Request.Header.Peek("xi-api-key")),
		baggage:       string(ctx.Request.Header.Peek("baggage")),
		headers:       make(map[string][]string),
	}

	for key, value := range ctx.Request.Header.All() {
		k := strings.ToLower(string(key))
		capturedHeaders.headers[k] = append(capturedHeaders.headers[k], string(value))
	}
	if queryArgs := ctx.Request.URI().QueryArgs(); queryArgs.Len() > 0 {
		capturedHeaders.query = make(map[string]string, queryArgs.Len())
		for key, value := range queryArgs.All() {
			capturedHeaders.query[strings.ToLower(string(key))] = string(value)
		}
	}
	// Same order as ConvertToBifrostContext: the forwarding headers first, then the TCP peer.
	if clientIP := lib.ClientForwardedIP(ctx); clientIP != "" {
		capturedHeaders.clientIP = clientIP
	} else if ip := ctx.RemoteIP(); ip != nil && !ip.IsUnspecified() {
		capturedHeaders.clientIP = ip.String()
	}
	return capturedHeaders
}

// Upstream answers to a response.steer, relayed to the client as they arrive.
const (
	wsEventSteerAccepted = "response.steer.accepted"
	wsEventSteerPending  = "response.steer.pending"
	wsEventSteerFailed   = "response.steer.failed"

	wsIncompleteReasonSteered = "steered" // incomplete_details.reason of a response a steer ended
)

var wsSteerEventPrefix = []byte(`"response.steer.`)

// wsQueuedClientEvents bounds the client events read ahead while a turn runs.
const wsQueuedClientEvents = 16

// wsClientEvent is a client event with its parsed type; parseErr is set when the JSON was invalid.
type wsClientEvent struct {
	eventType schemas.WebSocketEventType
	message   []byte
	parseErr  bool
}

// eventLoop reads events from the client WebSocket and processes them. Turns run one at a time
// in arrival order, but a reader goroutine keeps reading while a turn runs so that a
// response.steer reaches the in-flight response instead of waiting behind it.
func (h *WSResponsesHandler) eventLoop(conn *ws.Conn, session *bfws.Session, setupHeaders *sessionHeaders) {
	events := make(chan wsClientEvent, wsQueuedClientEvents)
	done := make(chan struct{})
	defer close(done)
	go h.readClientEvents(conn, session, events, done)

	for event := range events {
		if event.parseErr {
			writeWSError(session, 400, "invalid_request_error", "failed to parse event JSON")
			continue
		}
		switch event.eventType {
		case schemas.WSEventResponseCreate:
			h.handleResponseCreate(session, setupHeaders, event.message)
		case schemas.WSEventResponseSteer:
			h.handleIdleSteer(session, setupHeaders, event.message)
		default:
			writeWSError(session, 400, "invalid_request_error", "unsupported event type: "+string(event.eventType))
		}
	}
}

// readClientEvents reads client events until the connection fails. A response.steer is handled
// here at once, and response.interrupt is dropped (OpenAI ignores it too, and an error for it fails
// the client's next turn). Every other event is queued for eventLoop in arrival order; one that
// finds the queue full is refused with an error instead, so the reader never blocks and a steer
// sent behind it still reaches the in-flight turn. It closes events when it stops.
func (h *WSResponsesHandler) readClientEvents(conn *ws.Conn, session *bfws.Session, events chan<- wsClientEvent, done <-chan struct{}) {
	defer close(events)
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			if !isExpectedResponsesClientClose(err, session) {
				logger.Warn("websocket read error: %v", err)
			}
			return
		}

		var envelope struct {
			Type string `json:"type"`
		}
		event := wsClientEvent{message: message}
		if err := sonic.Unmarshal(message, &envelope); err != nil {
			event.parseErr = true
		} else {
			event.eventType = schemas.WebSocketEventType(envelope.Type)
		}
		if event.eventType == schemas.WSEventResponseSteer && h.forwardSteer(session, message) {
			continue
		}
		if event.eventType == schemas.WSEventResponseInterrupt {
			continue
		}
		select {
		case events <- event:
		case <-done:
			return
		default:
			name := string(event.eventType)
			if name == "" {
				name = "the event"
			}
			writeWSError(session, 429, "rate_limit_exceeded", "too many events queued while a response is in progress; "+name+" was not run")
		}
	}
}

// forwardSteer writes a response.steer to the upstream carrying the in-flight turn and reports
// whether it did. The upstream answers on that socket (response.steer.accepted, .pending or
// .failed), and the relay passes the answer on. A steer that arrives with no turn in flight is
// left for eventLoop, which runs it as a turn of its own (handleIdleSteer).
func (h *WSResponsesHandler) forwardSteer(session *bfws.Session, message []byte) bool {
	upstream := session.ClaimSteerTarget(message)
	if upstream == nil {
		return false
	}
	if err := upstream.WriteMessage(ws.TextMessage, message); err != nil {
		session.SteerResolved()
		logger.Warn("upstream WS write of response.steer failed: %v", err)
		writeWSError(session, 502, "upstream_connection_error", "failed to forward response.steer upstream")
	}
	return true
}

// handleIdleSteer sends a response.steer that arrived between turns. OpenAI answers a steer
// to a finished response by starting a new one on the same socket, so the event goes to the
// session's pinned upstream and the response it starts is relayed as a turn. A session whose
// last turn was not served on a pooled native socket has no response to steer. The response is
// admitted (key selection and plugin pre-hooks) before the steer is written, so a refused steer
// starts no work upstream.
func (h *WSResponsesHandler) handleIdleSteer(session *bfws.Session, setupHeaders *sessionHeaders, message []byte) {
	upstream := session.Upstream()
	providerKey, model := session.ResponsesModel()
	if upstream == nil || upstream.IsClosed() || model == "" {
		writeWSError(session, 400, "invalid_request_error", "response.steer needs an earlier response on this connection served over a native websocket")
		return
	}
	turn, bifrostErr := h.admitSteeredResponse(session, setupHeaders, message, providerKey, model)
	if bifrostErr != nil {
		writeWSBifrostError(session, bifrostErr)
		return
	}
	if turn.hooks.ShortCircuitResponse != nil {
		writeWSShortCircuitResponse(session, turn.hooks.ShortCircuitResponse)
		turn.release()
		return
	}
	session.AddForwardedSteer(message)
	if err := upstream.WriteMessage(ws.TextMessage, message); err != nil {
		session.ClearSteers()
		h.pool.Discard(upstream)
		session.SetUpstream(nil)
		logger.Warn("upstream WS write of response.steer failed: %v", err)
		turn.abandon(newBifrostError(502, "upstream_connection_error", "failed to forward response.steer upstream"))
		writeWSError(session, 502, "upstream_connection_error", "failed to forward response.steer upstream")
		return
	}
	h.relaySteeredResponses(session, setupHeaders, turn)
}

// steeredTurn is a response a steer starts, admitted as a turn of its own: its request, context
// and the plugin pre-hooks that ran for it.
type steeredTurn struct {
	ctx        *schemas.BifrostContext
	cancel     context.CancelFunc
	req        *schemas.BifrostResponsesRequest
	bifrostReq *schemas.BifrostRequest
	hooks      *bifrost.WSStreamHooks
}

// release frees the turn's hooks and context.
func (t *steeredTurn) release() {
	t.hooks.Cleanup()
	t.cancel()
}

// abandon ends an admitted turn that never started upstream with bifrostErr, so the post-hooks
// that opened a log row for it close that row, then releases it.
func (t *steeredTurn) abandon(bifrostErr *schemas.BifrostError) {
	t.ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, postErr := t.hooks.PostHookRunner(t.ctx, nil, bifrostErr); postErr != nil {
		logger.Warn("failed to finalize WS post-hooks for an unstarted steer: %v", postErr)
	}
	t.release()
}

// admitSteeredResponse admits the response a steer starts as a turn on the session's model: the
// steer event is its input, the session's key pin and key selection apply, and the plugin
// pre-hooks run. The caller releases the returned turn.
func (h *WSResponsesHandler) admitSteeredResponse(session *bfws.Session, setupHeaders *sessionHeaders, steer []byte, providerKey schemas.ModelProvider, model string) (*steeredTurn, *schemas.BifrostError) {
	var event schemas.WebSocketResponsesEvent
	_ = sonic.Unmarshal(steer, &event)
	event.Model = string(providerKey) + "/" + model
	req, err := h.convertEventToRequest(&event)
	if err != nil {
		req = &schemas.BifrostResponsesRequest{Provider: providerKey, Model: model}
	}

	ctx, cancel := createBifrostContextFromHeaders(h.handlerStore, setupHeaders)
	if ctx == nil {
		return nil, newBifrostError(500, "server_error", "failed to create request context")
	}
	if parentRequestID, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parentRequestID == "" {
		ctx.SetValue(schemas.BifrostContextKeyParentRequestID, session.ID())
	}
	h.pinSessionKey(ctx, session, req)
	if _, err := h.client.SelectKeyForProviderRequestType(ctx, schemas.WebSocketResponsesRequest, req.Provider, req.Model); err != nil {
		cancel()
		return nil, newBifrostError(400, "invalid_request_error", err.Error())
	}
	if wsProvider, ok := h.client.GetProviderByKey(req.Provider).(schemas.WebSocketCapableProvider); ok {
		recordUpstreamProcessingRegion(ctx, wsProvider)
	}

	bifrostReq := &schemas.BifrostRequest{RequestType: schemas.WebSocketResponsesRequest, ResponsesRequest: req}
	hooks, preErr := h.client.RunStreamPreHooks(ctx, bifrostReq)
	if preErr != nil {
		cancel()
		return nil, preErr
	}
	return &steeredTurn{ctx: ctx, cancel: cancel, req: req, bifrostReq: bifrostReq, hooks: hooks}, nil
}

// errSteerStartedNoResponse ends an admitted steer turn the upstream started no response for.
func errSteerStartedNoResponse() *schemas.BifrostError {
	return newBifrostError(400, "invalid_request_error", "response.steer started no response: the upstream refused or deferred it")
}

// relaySteeredResponses relays the responses the upstream starts for steers after the turn that
// took them ended. An accepted steer ends the in-flight response (response.incomplete, reason
// "steered") or lets it complete, and either way a new response follows on the same socket
// without another response.create. Each one is relayed, logged and billed as its own turn.
//
// admitted, when set, is the turn already admitted for the first of those responses (a steer sent
// between turns); it is ended with an error if the upstream starts no response for it.
func (h *WSResponsesHandler) relaySteeredResponses(session *bfws.Session, setupHeaders *sessionHeaders, admitted *steeredTurn) {
	defer func() {
		if admitted != nil {
			admitted.abandon(errSteerStartedNoResponse())
		}
	}()
	for session.PendingSteers() > 0 {
		upstream := session.Upstream()
		if upstream == nil || upstream.IsClosed() {
			session.ClearSteers()
			return
		}
		if !h.relaySteeredResponse(session, setupHeaders, upstream, &admitted) {
			return
		}
	}
}

// relaySteeredResponse waits for the next response a steer starts, relaying the upstream's
// steer acknowledgements meanwhile, then relays that response as a turn. It takes the turn in
// *admitted for that response when one is set, and admits one otherwise. It reports whether the
// upstream is still usable for the next one.
func (h *WSResponsesHandler) relaySteeredResponse(session *bfws.Session, setupHeaders *sessionHeaders, upstream *bfws.UpstreamConn, admitted **steeredTurn) bool {
	providerKey, model := session.ResponsesModel()
	closeUpstream := func() {
		session.ClearSteers()
		h.pool.Discard(upstream)
		session.SetUpstream(nil)
	}
	session.SetSteerTarget(upstream)
	defer session.SetSteerTarget(nil)

	idleTimeout := resolveWSStreamIdleTimeout(h.config, providerKey)
	var first, steer []byte
	for first == nil {
		// Closing the window and seeing no steer pending is one step, so no steer is claimed
		// after this relay decides to stop reading.
		if session.CloseSteerWindowIfIdle() {
			return false
		}
		if err := upstream.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
			closeUpstream()
			writeWSError(session, 502, "upstream_connection_error", "upstream websocket connection error")
			return false
		}
		_, data, err := upstream.ReadMessage()
		if err != nil {
			closeUpstream()
			if isWSReadTimeout(err) {
				writeWSError(session, 504, "upstream_timeout", "upstream websocket stream timed out")
			} else {
				writeWSError(session, 502, "upstream_connection_error", "upstream websocket stream interrupted")
			}
			return false
		}
		_ = upstream.SetReadDeadline(time.Time{})
		switch eventType := providerUtils.GetJSONField(data, "type").String(); {
		case eventType == wsEventSteerAccepted:
			session.SteerAccepted()
		case eventType == wsEventSteerFailed || eventType == wsEventSteerPending:
			session.SteerResolved()
		case eventType == string(schemas.WSEventError):
			session.ClearSteers()
		default:
			steer = session.StartSteeredResponse()
			first = data
			continue
		}
		if err := session.WriteMessage(ws.TextMessage, data); err != nil {
			closeUpstream()
			return false
		}
	}

	// The response is the steer's: its input is the steer current when it started, on the
	// session's model. A steer sent between turns was admitted before it was written; a steer
	// that reached a running turn is admitted now, and since the upstream is already producing
	// its response, a refusal discards the socket.
	turn := *admitted
	*admitted = nil
	if turn == nil {
		var bifrostErr *schemas.BifrostError
		if turn, bifrostErr = h.admitSteeredResponse(session, setupHeaders, steer, providerKey, model); bifrostErr != nil {
			closeUpstream()
			writeWSBifrostError(session, bifrostErr)
			return false
		}
	}
	defer turn.release()
	h.relayNativeTurn(session, turn.ctx, turn.req, turn.bifrostReq, turn.hooks, upstream, upstream.KeyID(), closeUpstream, first)
	return !upstream.IsClosed()
}

// handleResponseCreate processes a response.create event.
// Strategy: try native WS upstream for providers that support it, otherwise use HTTP bridge.
// If native WS upstream fails mid-stream, falls back to HTTP bridge.
func (h *WSResponsesHandler) handleResponseCreate(session *bfws.Session, setupHeaders *sessionHeaders, message []byte) {
	var event schemas.WebSocketResponsesEvent

	if err := sonic.Unmarshal(message, &event); err != nil {
		writeWSError(session, 400, "invalid_request_error", "failed to parse response.create event")
		return
	}

	// Store override: default to store=true (Codex sends false by default but expects true).
	// If DisableStore is set in provider config, force store=false.
	// If client explicitly sets store, respect that value unless DisableStore overrides it.
	provider, modelName := schemas.ParseModelString(event.Model, schemas.OpenAI)
	if provider == "" || modelName == "" {
		writeWSError(session, 400, "invalid_request_error", "failed to parse model string")
		return
	}

	if providerCfg, cfgErr := h.config.GetProviderConfigRaw(provider); cfgErr == nil &&
		providerCfg.OpenAIConfig != nil && providerCfg.OpenAIConfig.DisableStore {
		event.Store = schemas.Ptr(false)
	} else {
		event.Store = schemas.Ptr(true)
	}

	bifrostReq, err := h.convertEventToRequest(&event)
	if err != nil {
		writeWSError(session, 400, "invalid_request_error", err.Error())
		return
	}

	// Extract extra params (unknown fields) and forward them, matching the HTTP path behavior
	extraParams, extractErr := extractExtraParams(message, wsResponsesKnownFields)
	if extractErr == nil && len(extraParams) > 0 {
		if bifrostReq.Params == nil {
			bifrostReq.Params = &schemas.ResponsesParameters{}
		}
		bifrostReq.Params.ExtraParams = extraParams
	}

	bifrostCtx, cancel := createBifrostContextFromHeaders(h.handlerStore, setupHeaders)
	if bifrostCtx == nil {
		writeWSError(session, 500, "server_error", "failed to create request context")
		return
	}
	if parentRequestID, _ := bifrostCtx.Value(schemas.BifrostContextKeyParentRequestID).(string); parentRequestID == "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyParentRequestID, session.ID())
	}
	h.pinSessionKey(bifrostCtx, session, bifrostReq)

	// Rewrite the raw event for upstream: strip provider/ prefix from model,
	// apply store override. The original bytes contain the bifrost-format model
	// (e.g. "openai/gpt-5.5") which upstream providers don't understand.
	upstreamEvent, rewriteErr := rewriteUpstreamEvent(message, bifrostReq.Model, event.Store)
	if rewriteErr != nil {
		logger.Warn("failed to rewrite upstream event: %v, using original", rewriteErr)
		upstreamEvent = message
	}

	// Until this turn is served on the native socket, the session has no response to steer.
	session.SetResponsesModel("", "")

	// Try native WS upstream first
	if h.tryNativeWSUpstream(session, bifrostCtx, bifrostReq, upstreamEvent) {
		cancel()
		h.relaySteeredResponses(session, setupHeaders, nil)
		return
	}

	// Fall back to HTTP bridge
	h.executeHTTPBridge(session, bifrostCtx, cancel, bifrostReq)
}

// pinSessionKey keeps a Responses WS turn on the key that served the session's last turn.
// OpenAI binds a reasoning item's encrypted_content to the organization of the key that minted
// it, and clients such as Codex replay those items on every turn, so a turn that rotates to a key
// in another organization fails with invalid_encrypted_content. The pin is the explicit key id,
// which both the native path and the HTTP bridge honor. A caller's own key pin wins, and a pinned
// key that has left the pool is dropped so the turn selects a key as usual.
func (h *WSResponsesHandler) pinSessionKey(ctx *schemas.BifrostContext, session *bfws.Session, req *schemas.BifrostResponsesRequest) {
	keyID := session.ResponsesKey(req.Provider)
	if keyID == "" {
		return
	}
	if id, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); strings.TrimSpace(id) != "" {
		return
	}
	if name, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); strings.TrimSpace(name) != "" {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, keyID)
	if _, err := h.client.SelectKeyForProviderRequestType(ctx, schemas.WebSocketResponsesRequest, req.Provider, req.Model); err != nil {
		ctx.ClearValue(schemas.BifrostContextKeyAPIKeyID)
	}
}

// isServedResponsesTurn reports whether a terminal event means a key produced the turn's output.
func isServedResponsesTurn(t schemas.ResponsesStreamResponseType) bool {
	return t == schemas.ResponsesStreamResponseTypeCompleted || t == schemas.ResponsesStreamResponseTypeIncomplete
}

// isEncryptedReasoningRefusalEvent reports whether an upstream WS event is OpenAI's refusal of a
// replayed reasoning item it cannot decrypt for this key's organization.
func isEncryptedReasoningRefusalEvent(data []byte) bool {
	return providerUtils.GetJSONField(data, "error.code").String() == "invalid_encrypted_content"
}

// tryNativeWSUpstream attempts to forward the event to a native WS upstream connection.
// Returns true if the event was handled (successfully or with error sent to client).
// Returns false if the provider doesn't support WS and we should fall back to HTTP bridge.
func (h *WSResponsesHandler) tryNativeWSUpstream(
	session *bfws.Session,
	ctx *schemas.BifrostContext,
	req *schemas.BifrostResponsesRequest,
	rawEvent []byte,
) bool {
	provider := h.client.GetProviderByKey(req.Provider)
	if provider == nil {
		return false
	}

	wsProvider, ok := provider.(schemas.WebSocketCapableProvider)
	if !ok || !wsProvider.SupportsWebSocketMode() {
		return false
	}

	key, err := h.client.SelectKeyForProviderRequestType(ctx, schemas.WebSocketResponsesRequest, req.Provider, req.Model)
	if err != nil {
		writeWSError(session, 400, "invalid_request_error", err.Error())
		return true
	}

	wsURL := wsProvider.WebSocketResponsesURL(key)
	upstream := session.Upstream()
	upstreamFromPool := true

	var proxyConfig *schemas.ProxyConfig
	if providerCfg, cfgErr := h.config.GetProviderConfigRaw(req.Provider); cfgErr == nil && providerCfg != nil {
		proxyConfig = providerCfg.ProxyConfig
	}

	// Validate the pinned upstream matches the current request's provider, key and endpoint: a
	// connection dialed before a base URL change still points at the old host.
	hasForwardedHeaders := hasWebSocketForwardedHeaders(ctx)
	if upstream != nil && !upstream.IsClosed() &&
		(upstream.Provider() != req.Provider || upstream.KeyID() != key.ID || upstream.Endpoint() != wsURL || hasForwardedHeaders) {
		h.pool.Discard(upstream)
		session.SetUpstream(nil)
		upstream = nil
	}

	// If request-scoped headers are present, do not use the shared pool: pooling
	// those dials either leaks metadata across clients or explodes pool key cardinality.
	if hasForwardedHeaders {
		headers := mergeWebSocketHeaders(ctx, wsProvider.WebSocketHeaders(key))
		upstream, err = bfws.DialUpstream(wsURL, headers, req.Provider, key.ID, proxyConfig)
		if err != nil {
			logger.Warn("failed to dial upstream WS connection for %s with forwarded headers: %v, falling back to HTTP bridge", req.Provider, err)
			return false
		}
		upstreamFromPool = false
		defer upstream.Close()
	} else if upstream == nil || upstream.IsClosed() {
		poolKey := bfws.PoolKey{
			Provider: req.Provider,
			KeyID:    key.ID,
			Endpoint: wsURL,
		}

		headers := mergeWebSocketHeaders(ctx, wsProvider.WebSocketHeaders(key))

		upstream, err = h.pool.Get(poolKey, headers, proxyConfig)
		if err != nil {
			logger.Warn("failed to get upstream WS connection for %s: %v, falling back to HTTP bridge", req.Provider, err)
			return false
		}
		session.SetUpstream(upstream)
	}

	// Steers forwarded to a discarded socket start no response, including when the turn then
	// moves to the HTTP bridge, which leaves no relay to read them.
	closeUpstream := func() {
		session.ClearSteers()
		if upstreamFromPool {
			h.pool.Discard(upstream)
		} else if upstream != nil {
			upstream.Close()
		}
		session.SetUpstream(nil)
	}

	// Run plugin pre-hooks before forwarding to upstream
	bifrostReq := &schemas.BifrostRequest{
		RequestType:      schemas.WebSocketResponsesRequest,
		ResponsesRequest: req,
	}

	// The upstream was dialed to wsURL, which wsProvider built.
	recordUpstreamProcessingRegion(ctx, wsProvider)
	hooks, preErr := h.client.RunStreamPreHooks(ctx, bifrostReq)
	if preErr != nil {
		writeWSBifrostError(session, preErr)
		return true
	}
	defer hooks.Cleanup()

	// If a plugin short-circuited with a cached response, write it and skip upstream
	if hooks.ShortCircuitResponse != nil {
		writeWSShortCircuitResponse(session, hooks.ShortCircuitResponse)
		return true
	}

	// Forward the raw event to upstream
	if err := upstream.WriteMessage(ws.TextMessage, rawEvent); err != nil {
		logger.Warn("upstream WS write failed for %s: %v, falling back to HTTP bridge", req.Provider, err)
		closeUpstream()
		return false
	}
	// A turn on a per-turn dial has no socket left for the response a steer starts.
	if upstreamFromPool {
		session.SetSteerTarget(upstream)
		defer session.SetSteerTarget(nil)
	}
	return h.relayNativeTurn(session, ctx, req, bifrostReq, hooks, upstream, key.ID, closeUpstream, nil)
}

// relayNativeTurn relays one upstream response to the client, running post-hooks per chunk,
// until its terminal event. first is an event already read from upstream, which also marks the
// turn as committed: a turn that started on a steer has no request to resend over the HTTP
// bridge. It returns false only when nothing reached the client and the bridge may retry.
func (h *WSResponsesHandler) relayNativeTurn(
	session *bfws.Session,
	ctx *schemas.BifrostContext,
	req *schemas.BifrostResponsesRequest,
	bifrostReq *schemas.BifrostRequest,
	hooks *bifrost.WSStreamHooks,
	upstream *bfws.UpstreamConn,
	keyID string,
	closeUpstream func(),
	first []byte,
) bool {
	// Retrieve tracer and traceID up front: they drive both chunk accumulation and
	// the llm.call span this path is responsible for. Without an llm.call span,
	// span-based observability connectors export the turn unattributed (issue #6265).
	tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)

	// llm.call span for this realtime turn. Started lazily once the native path is
	// committed (first upstream event, or a terminal error), so a fallback to the
	// HTTP bridge does not leave a dangling span alongside the one core starts.
	var (
		llmSpanHandle  schemas.SpanHandle
		llmSpanStarted bool
		llmSpanEnded   bool
	)
	startLLMSpan := func() {
		if llmSpanStarted || tracer == nil || traceID == "" {
			return
		}
		llmSpanStarted = true
		otelOp := schemas.OTelOperationName(schemas.WebSocketResponsesRequest)
		spanID, handle := tracer.StartSpanID(ctx, otelOp+" "+req.Model, schemas.SpanKindLLMCall)
		llmSpanHandle = handle
		if span := tracer.SpanFromHandle(handle); span != nil {
			span.SetAttribute(schemas.AttrProviderName, schemas.OTelProviderName(req.Provider))
			span.SetAttribute(schemas.AttrBifrostProviderName, string(req.Provider))
			span.SetAttribute(schemas.AttrRequestModel, req.Model)
			span.SetAttribute(schemas.AttrOperationName, otelOp)
			span.SetAttribute(schemas.AttrLegacyRequestType, string(schemas.WebSocketResponsesRequest))
		}
		tracer.PopulateLLMRequestAttributes(handle, bifrostReq)
		// Nest per-chunk post-hook spans under the llm.call span.
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}
	}
	// endLLMSpan populates response attributes and ends the span. It must run
	// before the terminal post-hook flush so the exported trace carries the span.
	endLLMSpan := func(resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
		if !llmSpanStarted || llmSpanEnded || tracer == nil {
			return
		}
		llmSpanEnded = true
		tracer.PopulateLLMResponseAttributes(ctx, llmSpanHandle, resp, bifrostErr)
		// Error attributes are stamped by PopulateLLMResponseAttributes above.
		if bifrostErr != nil {
			tracer.EndSpan(llmSpanHandle, schemas.SpanStatusError, "request failed")
			return
		}
		tracer.EndSpan(llmSpanHandle, schemas.SpanStatusOk, "")
	}

	finalizeTerminalPostHooks := func(bifrostErr *schemas.BifrostError) {
		if bifrostErr == nil {
			return
		}
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		// Attribute the errored turn to an llm.call span, then end it before the flush.
		startLLMSpan()
		endLLMSpan(nil, bifrostErr)
		if _, postErr := hooks.PostHookRunner(ctx, nil, bifrostErr); postErr != nil {
			logger.Warn("failed to finalize WS post-hooks for %s: %v", req.Provider, postErr)
		}
	}

	streamIdleTimeout := resolveWSStreamIdleTimeout(h.config, req.Provider)

	// Read response events from upstream and relay to client, running post-hooks per chunk
	forwardedAny := first != nil
	for {
		msgType, data := ws.TextMessage, first
		first = nil
		// A steered response's first event was read before its turn started.
		if data == nil {
			if err := upstream.SetReadDeadline(time.Now().Add(streamIdleTimeout)); err != nil {
				// Fail closed: if we can't arm the idle timeout, don't risk hanging forever.
				logger.Warn("failed to set upstream WS read deadline for %s: %v, treating as terminal", req.Provider, err)
				closeUpstream()
				finalizeTerminalPostHooks(newBifrostError(502, "upstream_connection_error", "failed to arm upstream read deadline"))
				writeWSError(session, 502, "upstream_connection_error", "upstream websocket connection error")
				return true
			}

			nextType, next, readErr := upstream.ReadMessage()
			if readErr != nil {
				if isWSReadTimeout(readErr) {
					logger.Warn("upstream WS idle timeout for %s after %s", req.Provider, streamIdleTimeout)
					closeUpstream()
					finalizeTerminalPostHooks(newBifrostError(504, "upstream_timeout", "upstream websocket stream timed out"))
					writeWSError(session, 504, "upstream_timeout", "upstream websocket stream timed out")
					return true
				}

				logger.Warn("upstream WS read failed for %s: %v, falling back to HTTP bridge", req.Provider, readErr)
				closeUpstream()
				if !forwardedAny {
					return false
				}
				finalizeTerminalPostHooks(newBifrostError(502, "upstream_connection_error", "upstream websocket stream interrupted"))
				writeWSError(session, 502, "upstream_connection_error", "upstream websocket stream interrupted")
				return true
			}
			msgType, data = nextType, next

			if err := upstream.SetReadDeadline(time.Time{}); err != nil {
				logger.Warn("failed to clear upstream WS read deadline for %s: %v", req.Provider, err)
			}
		}

		// Only steer answers move the steer count; the byte check keeps other events unparsed.
		if bytes.Contains(data, wsSteerEventPrefix) {
			switch providerUtils.GetJSONField(data, "type").String() {
			case wsEventSteerAccepted:
				session.SteerAccepted()
			case wsEventSteerFailed, wsEventSteerPending:
				session.SteerResolved()
			}
		}

		// Nothing has reached the client yet, so a refused replay of encrypted reasoning goes to
		// the HTTP bridge, whose retry loop strips encrypted_content and retries once.
		if !forwardedAny && isEncryptedReasoningRefusalEvent(data) {
			logger.Warn("upstream WS refused replayed encrypted reasoning for %s/%s, retrying through the HTTP bridge", req.Provider, req.Model)
			closeUpstream()
			return false
		}

		streamResp := parseUpstreamWSEvent(data, req.Provider, req.Model)
		isTerminal := streamResp != nil && isTerminalStreamType(streamResp.Type)

		if isTerminal {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			// Stop steering before the client can see the turn end and send its next event; a
			// steer forwarded before this point stays pending for relaySteeredResponses.
			session.EndSteerWindow()
		}

		if streamResp != nil {
			// Commit to the native path: start the llm.call span on the first event.
			startLLMSpan()

			resp := &schemas.BifrostResponse{ResponsesStreamResponse: streamResp}

			if tracer != nil && traceID != "" {
				tracer.AddStreamingChunk(traceID, resp)
			}

			// End the llm.call span before the terminal post-hook flush so the
			// exported trace carries provider/model/usage for this turn. Failed
			// terminal events (response.failed/error/incomplete) end the span with
			// error status carrying the provider's error, not as a success.
			var terminalErr *schemas.BifrostError
			if isTerminal {
				terminalErr = buildWSTurnSpanError(streamResp)
				region, _ := schemas.ProcessingRegionFromContext(ctx)
				endLLMSpan(buildWSTurnSpanResponse(streamResp, req, region), terminalErr)
			}

			_, postErr := hooks.PostHookRunner(ctx, resp, terminalErr)
			if postErr != nil && terminalErr == nil {
				logger.Warn("WS post-hook returned an error for %s: %v", req.Provider, postErr)
			}
		}

		if writeErr := session.WriteMessage(msgType, data); writeErr != nil {
			closeUpstream()
			// Only finalize post-hooks if they haven't already run for this chunk.
			// When isTerminal && streamResp != nil, PostHookRunner already ran above (line 366),
			// so calling finalizeTerminalPostHooks again would double-fire the end-of-stream signal.
			if streamResp == nil || !isTerminal {
				finalizeTerminalPostHooks(newBifrostError(499, "client_connection_error", "client websocket connection interrupted"))
			}
			return true
		}
		forwardedAny = true

		if isTerminal {
			session.MarkResponsesTurnCompleted()
			h.trackResponseID(session, data)
			if isServedResponsesTurn(streamResp.Type) {
				session.SetResponsesKey(req.Provider, keyID)
				session.SetResponsesModel(req.Provider, req.Model)
			}
			return true
		}
	}
}

func resolveWSStreamIdleTimeout(config *lib.Config, provider schemas.ModelProvider) time.Duration {
	idleTimeoutSeconds := schemas.DefaultStreamIdleTimeoutInSeconds
	if config != nil {
		if providerCfg, err := config.GetProviderConfigRaw(provider); err == nil && providerCfg != nil &&
			providerCfg.NetworkConfig != nil && providerCfg.NetworkConfig.StreamIdleTimeoutInSeconds > 0 {
			idleTimeoutSeconds = providerCfg.NetworkConfig.StreamIdleTimeoutInSeconds
		}
	}
	if idleTimeoutSeconds <= 0 {
		idleTimeoutSeconds = schemas.DefaultStreamIdleTimeoutInSeconds
	}
	return time.Duration(idleTimeoutSeconds) * time.Second
}

func isWSReadTimeout(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isExpectedResponsesClientClose(err error, session *bfws.Session) bool {
	if err == nil {
		return true
	}
	if !ws.IsUnexpectedCloseError(err, ws.CloseGoingAway, ws.CloseNormalClosure) {
		return true
	}
	if session != nil && session.HasCompletedResponsesTurn() && isResponsesEOFClose(err) {
		return true
	}
	return false
}

func isResponsesEOFClose(err error) bool {
	var closeErr *ws.CloseError
	if !errors.As(err, &closeErr) {
		return false
	}
	return closeErr.Code == ws.CloseAbnormalClosure || closeErr.Code == ws.CloseNoStatusReceived
}

func newBifrostError(statusCode int, errType, message string) *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(statusCode),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr(errType),
			Message: message,
		},
	}
}

// writeWSShortCircuitResponse writes a short-circuited plugin response as WS events.
func writeWSShortCircuitResponse(session *bfws.Session, resp *schemas.BifrostResponse) {
	if resp.ResponsesResponse != nil {
		data, err := sonic.Marshal(resp.ResponsesResponse)
		if err != nil {
			return
		}
		if err := session.WriteMessage(ws.TextMessage, data); err != nil {
			return
		}
		if resp.ResponsesResponse.ID != nil && *resp.ResponsesResponse.ID != "" {
			session.SetLastResponseID(*resp.ResponsesResponse.ID)
		}
	} else if resp.ResponsesStreamResponse != nil {
		data, err := sonic.Marshal(resp.ResponsesStreamResponse)
		if err != nil {
			return
		}
		session.WriteMessage(ws.TextMessage, data)
	}
}

// parseUpstreamWSEvent attempts to parse a raw upstream WS event into a BifrostResponsesStreamResponse.
// It populates ExtraFields so downstream plugins (logging, tracing) can identify the request type.
// Returns nil if the data cannot be parsed (non-fatal, the raw bytes are still relayed).
func parseUpstreamWSEvent(data []byte, provider schemas.ModelProvider, model string) *schemas.BifrostResponsesStreamResponse {
	var streamResp schemas.BifrostResponsesStreamResponse
	if err := sonic.Unmarshal(data, &streamResp); err != nil {
		// shell_call_output_content.delta sends `delta` as an object, which the string
		// field rejects; the event is relayed either way, this keeps it in the logs.
		streamResp = schemas.BifrostResponsesStreamResponse{}
		if err := schemas.UnmarshalResponsesStreamObjectDelta(data, &streamResp); err != nil {
			return nil
		}
	}
	if streamResp.Type == "" {
		return nil
	}
	streamResp.ExtraFields.RequestType = schemas.ResponsesStreamRequest
	streamResp.ExtraFields.Provider = provider
	streamResp.ExtraFields.OriginalModelRequested = model
	// Use SequenceNumber as ChunkIndex so each event gets a unique index.
	// Without this, all chunks default to ChunkIndex=0 and the accumulator's
	// dedup (ResponsesChunksSeen) drops every chunk after the first — losing
	// output text, token usage, and cost data from the logs.
	streamResp.ExtraFields.ChunkIndex = streamResp.SequenceNumber
	return &streamResp
}

// buildWSTurnSpanResponse builds the response used to populate the llm.call span's
// usage/model/cost attributes from a terminal upstream event. The response.completed
// event carries the final usage on streamResp.Response. Returns nil if the terminal
// event has no response payload, in which case the span keeps only its request attributes.
// region is the processing region of the upstream connection the turn was sent to.
func buildWSTurnSpanResponse(streamResp *schemas.BifrostResponsesStreamResponse, req *schemas.BifrostResponsesRequest, region schemas.ProcessingRegion) *schemas.BifrostResponse {
	if streamResp == nil || streamResp.Response == nil {
		return nil
	}
	resp := &schemas.BifrostResponse{ResponsesResponse: streamResp.Response}
	// Populate ExtraFields so cost calculation and alias resolution have provider/model.
	resp.PopulateExtraFields(schemas.WebSocketResponsesRequest, req.Provider, req.Model, req.Model)
	// The span is ended before the post-hooks stamp the turn's region, and it is priced from this
	// response alone, so it carries the region of the upstream connection itself.
	resp.ApplyProcessingRegion(region)
	return resp
}

// isFailedTerminalStreamType returns true if a terminal event signals failure
// rather than a normal completion.
func isFailedTerminalStreamType(t schemas.ResponsesStreamResponseType) bool {
	switch t {
	case schemas.ResponsesStreamResponseTypeFailed,
		schemas.ResponsesStreamResponseTypeIncomplete,
		schemas.ResponsesStreamResponseTypeError:
		return true
	}
	return false
}

// buildWSTurnSpanError returns a BifrostError describing a failed terminal event
// (response.failed / response.error / response.incomplete), or nil for a normal
// completion. It lets the llm.call span end with error status carrying the
// provider's error code and message. Error details are read from the response.error
// object, the top-level error event, or incomplete_details.reason, in that order.
// A response a steer ended (reason "steered") is a normal handover to the response
// that follows, so it ends as a success and its usage is logged and billed.
func buildWSTurnSpanError(streamResp *schemas.BifrostResponsesStreamResponse) *schemas.BifrostError {
	if streamResp == nil || !isFailedTerminalStreamType(streamResp.Type) {
		return nil
	}
	if streamResp.Type == schemas.ResponsesStreamResponseTypeIncomplete && streamResp.Response != nil &&
		streamResp.Response.IncompleteDetails != nil && streamResp.Response.IncompleteDetails.Reason == wsIncompleteReasonSteered {
		return nil
	}
	code := "upstream_error"
	message := "upstream websocket response failed"
	switch {
	case streamResp.Response != nil && streamResp.Response.Error != nil:
		if streamResp.Response.Error.Code != "" {
			code = streamResp.Response.Error.Code
		}
		if streamResp.Response.Error.Message != "" {
			message = streamResp.Response.Error.Message
		}
	case streamResp.Error != nil:
		if streamResp.Error.Code != "" {
			code = streamResp.Error.Code
		}
		if streamResp.Error.Message != "" {
			message = streamResp.Error.Message
		}
	case streamResp.Message != nil && *streamResp.Message != "":
		message = *streamResp.Message
		if streamResp.Code != nil && *streamResp.Code != "" {
			code = *streamResp.Code
		}
	case streamResp.Response != nil && streamResp.Response.IncompleteDetails != nil && streamResp.Response.IncompleteDetails.Reason != "":
		code = "incomplete"
		message = streamResp.Response.IncompleteDetails.Reason
	}
	return newBifrostError(502, code, message)
}

// isTerminalStreamType returns true if the event type signals the end of a response stream.
func isTerminalStreamType(t schemas.ResponsesStreamResponseType) bool {
	switch t {
	case schemas.ResponsesStreamResponseTypeCompleted,
		schemas.ResponsesStreamResponseTypeFailed,
		schemas.ResponsesStreamResponseTypeIncomplete,
		schemas.ResponsesStreamResponseTypeError:
		return true
	}
	return false
}

// trackResponseID extracts and stores the response ID from terminal events.
func (h *WSResponsesHandler) trackResponseID(session *bfws.Session, data []byte) {
	var envelope struct {
		Response struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	if err := sonic.Unmarshal(data, &envelope); err == nil && envelope.Response.ID != "" {
		session.SetLastResponseID(envelope.Response.ID)
	}
}

// convertEventToRequest converts a WebSocket response.create event to a BifrostResponsesRequest.
func (h *WSResponsesHandler) convertEventToRequest(event *schemas.WebSocketResponsesEvent) (*schemas.BifrostResponsesRequest, error) {
	provider, modelName := schemas.ParseModelString(event.Model, schemas.OpenAI)
	if provider == "" || modelName == "" {
		return nil, errModelFormat
	}

	var input []schemas.ResponsesMessage
	if event.Input != nil {
		// Try parsing as array first
		if err := sonic.Unmarshal(event.Input, &input); err != nil {
			// Try as string
			var inputStr string
			if strErr := sonic.Unmarshal(event.Input, &inputStr); strErr != nil {
				return nil, errInputRequired
			}
			input = []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: &inputStr},
				},
			}
		}
	}
	if len(input) == 0 {
		return nil, errInputRequired
	}

	params := &schemas.ResponsesParameters{}
	if event.Temperature != nil {
		params.Temperature = event.Temperature
	}
	if event.TopP != nil {
		params.TopP = event.TopP
	}
	if event.MaxOutputTokens != nil {
		params.MaxOutputTokens = event.MaxOutputTokens
	}
	if event.Instructions != "" {
		params.Instructions = &event.Instructions
	}
	if event.PreviousResponseID != "" {
		params.PreviousResponseID = &event.PreviousResponseID
	}
	if event.Store != nil {
		params.Store = event.Store
	}
	if event.Tools != nil {
		var tools []schemas.ResponsesTool
		if err := sonic.Unmarshal(event.Tools, &tools); err == nil {
			params.Tools = tools
		}
	}
	if event.ToolChoice != nil {
		var tc schemas.ResponsesToolChoice
		if err := sonic.Unmarshal(event.ToolChoice, &tc); err == nil {
			params.ToolChoice = &tc
		}
	}
	if event.Reasoning != nil {
		var reasoning schemas.ResponsesParametersReasoning
		if err := sonic.Unmarshal(event.Reasoning, &reasoning); err == nil {
			params.Reasoning = &reasoning
		}
	}
	if event.Text != nil {
		var text schemas.ResponsesTextConfig
		if err := sonic.Unmarshal(event.Text, &text); err == nil {
			params.Text = &text
		}
	}
	if event.AccessPrograms != nil {
		params.AccessPrograms = event.AccessPrograms
	}
	if event.Metadata != nil {
		var metadata map[string]any
		if err := sonic.Unmarshal(event.Metadata, &metadata); err == nil {
			params.Metadata = &metadata
		}
	}
	if event.Truncation != "" {
		params.Truncation = &event.Truncation
	}

	return &schemas.BifrostResponsesRequest{
		Provider: schemas.ModelProvider(provider),
		Model:    modelName,
		Input:    input,
		Params:   params,
	}, nil
}

// createBifrostContextFromHeaders builds a BifrostContext from captured session setup headers.
func createBifrostContextFromHeaders(handlerStore lib.HandlerStore, setupHeaders *sessionHeaders) (*schemas.BifrostContext, context.CancelFunc) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	if setupHeaders == nil {
		return ctx, cancel
	}

	if len(setupHeaders.headers) > 0 {
		requestHeaders := make(map[string]string, len(setupHeaders.headers))
		for name, values := range setupHeaders.headers {
			if len(values) > 0 {
				requestHeaders[name] = values[len(values)-1]
			}
		}
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, requestHeaders)
		// Session stickiness: x-bf-session-id, else the harness's own session header, the same
		// resolver ConvertToBifrostContext uses.
		if sessionID := lib.ResolveSessionIDFromHeaders(requestHeaders); sessionID != "" {
			ctx.SetValue(schemas.BifrostContextKeySessionID, sessionID)
		}
	}
	if len(setupHeaders.query) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyRequestQuery, setupHeaders.query)
	}
	schemas.ExtractAndSetUserAgentFromHeaders(setupHeaders.headers, ctx)

	if sessionID := lib.ParseSessionIDFromBaggage(setupHeaders.baggage); sessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeyParentRequestID, sessionID)
	}

	if setupHeaders.virtualKey != "" {
		ctx.SetValue(schemas.BifrostContextKeyVirtualKey, setupHeaders.virtualKey)
	}

	// Virtual key via Authorization: Bearer or a provider key header, matched case-insensitively
	// like ConvertToBifrostContext.
	if len(setupHeaders.authorization) > len("bearer ") && strings.EqualFold(setupHeaders.authorization[:len("bearer ")], "bearer ") {
		token := strings.TrimSpace(setupHeaders.authorization[len("bearer "):])
		if isVirtualKeyValue(token) {
			ctx.SetValue(schemas.BifrostContextKeyVirtualKey, token)
		}
	}
	for _, value := range []string{
		setupHeaders.apiKey,
		setupHeaders.googAPIKey,
		setupHeaders.xiAPIKey,
		lastHeaderValue(setupHeaders.headers, "api-key"),
		lastHeaderValue(setupHeaders.headers, "ocp-apim-subscription-key"),
	} {
		if isVirtualKeyValue(value) {
			ctx.SetValue(schemas.BifrostContextKeyVirtualKey, value)
		}
	}
	// The caller's own provider key, under the same gate as on HTTP, set before the identity
	// settles so governance sees a resolved credential.
	var directKey string
	if v := setupHeaders.headers["x-bf-direct-key"]; len(v) > 0 {
		directKey = v[0]
	}
	if key, ok := lib.DirectKeyFromHeaders(handlerStore, directKey, setupHeaders.authorization, setupHeaders.apiKey, setupHeaders.googAPIKey); ok {
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, key)
	}
	// The headers captured at upgrade are all this connection will ever present, so the identity is
	// settled here the way the HTTP path settles it, a connection that presented nothing included:
	// governance refuses a request nobody settled, and a keyless connection is not that.
	lib.SettleIdentity(ctx)

	// Forward x-bf-* headers
	matcher := (*lib.HeaderMatcher)(nil)
	if handlerStore != nil {
		matcher = handlerStore.GetHeaderMatcher()
		// Same gate as ConvertToBifrostContext: without it the logging plugin ignores the
		// per-request storage headers below on every turn of the session.
		ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestStorageOverride, handlerStore.ShouldAllowPerRequestStorageOverride())
		ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, handlerStore.ShouldAllowPerRequestRawOverride())
		if handlerStore.ShouldCaptureClientIP() && setupHeaders.clientIP != "" {
			ctx.SetValue(schemas.BifrostContextKeyClientIP, setupHeaders.clientIP)
		}
	}
	extraHeaders := make(map[string][]string)
	dimensions := make(map[string]string)
	maximTags := make(map[string]string)
	for k, values := range setupHeaders.headers {
		for _, v := range values {
			switch {
			case k == "x-bf-vk":
				// Already handled above
			case k == "x-bf-api-key":
				if keyName := strings.TrimSpace(v); keyName != "" {
					ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, keyName)
				}
			case k == "x-bf-api-key-id":
				if keyID := strings.TrimSpace(v); keyID != "" {
					ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, keyID)
				}
			case k == "x-bf-send-back-raw-request":
				if b, err := strconv.ParseBool(v); err == nil {
					ctx.SetValue(schemas.BifrostContextKeySendBackRawRequest, b)
				}
			case k == "x-bf-send-back-raw-response":
				if b, err := strconv.ParseBool(v); err == nil {
					ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, b)
				}
			case k == "x-bf-session-ttl":
				if ttl := lib.ParseSessionTTL(v); ttl > 0 {
					ctx.SetValue(schemas.BifrostContextKeySessionTTL, ttl)
				}
			case k == "x-bf-session-affinity":
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "on", "true", "1":
					ctx.SetValue(schemas.BifrostContextKeySessionAffinity, true)
				case "off", "false", "0":
					ctx.SetValue(schemas.BifrostContextKeySessionAffinity, false)
				}
			case strings.HasPrefix(k, "x-bf-dim-"):
				if name := strings.TrimPrefix(k, "x-bf-dim-"); name != "" && name != "path" && name != "method" {
					dimensions[name] = v
				}
			case strings.HasPrefix(k, "x-bf-maxim-"):
				switch name := strings.TrimPrefix(k, "x-bf-maxim-"); name {
				case string(maxim.GenerationIDKey), string(maxim.TraceIDKey), string(maxim.SessionIDKey),
					string(maxim.TraceNameKey), string(maxim.GenerationNameKey), string(maxim.LogRepoIDKey):
					ctx.SetValue(schemas.BifrostContextKey(name), v)
				default:
					maximTags[name] = v
				}
			case k == "x-bf-disable-content-logging":
				if b, err := strconv.ParseBool(v); err == nil {
					ctx.SetValue(schemas.BifrostContextKeyDisableContentLogging, b)
				}
			case k == "x-bf-store-raw-request-response":
				if b, err := strconv.ParseBool(v); err == nil {
					ctx.SetValue(schemas.BifrostContextKeyStoreRawRequestResponse, b)
				}
			case strings.HasPrefix(k, "x-bf-eh-"):
				addForwardedHeader(extraHeaders, matcher, strings.TrimPrefix(k, "x-bf-eh-"), v)
			case matcher != nil && matcher.HasAllowlist() && matcher.MatchesAllow(k):
				if !strings.HasPrefix(k, "x-bf-") && !isSecurityDeniedExtraHeader(k) && !matcher.MatchesDeny(k) {
					extraHeaders[k] = append(extraHeaders[k], v)
				}
			}
		}
	}
	if len(extraHeaders) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, extraHeaders)
	}
	if len(dimensions) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyDimensions, dimensions)
	}
	if len(maximTags) > 0 {
		ctx.SetValue(schemas.BifrostContextKey(maxim.TagsKey), maximTags)
	}

	return ctx, cancel
}

// isVirtualKeyValue reports whether a credential header value is a Bifrost virtual key.
func isVirtualKeyValue(value string) bool {
	return strings.HasPrefix(strings.ToLower(value), governance.VirtualKeyPrefix)
}

// lastHeaderValue returns the last value of a lowercased captured header, or "".
func lastHeaderValue(headers map[string][]string, name string) string {
	if values := headers[name]; len(values) > 0 {
		return values[len(values)-1]
	}
	return ""
}

func addForwardedHeader(extraHeaders map[string][]string, matcher *lib.HeaderMatcher, name string, value string) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || isSecurityDeniedExtraHeader(name) {
		return
	}
	if matcher != nil && !matcher.ShouldAllow(name) {
		return
	}
	extraHeaders[name] = append(extraHeaders[name], value)
}

func isSecurityDeniedExtraHeader(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(name, "sec-websocket-") {
		return true
	}
	switch name {
	case "authorization", "proxy-authorization", "cookie", "host", "content-length", "connection", "transfer-encoding",
		"upgrade", "origin", "x-api-key", "x-goog-api-key", "xi-api-key", "x-bf-api-key", "x-bf-api-key-id", "x-bf-vk":
		return true
	default:
		return false
	}
}

func mergeWebSocketHeaders(ctx *schemas.BifrostContext, providerHeaders map[string]string) http.Header {
	merged := http.Header{}
	for key, value := range providerHeaders {
		merged.Set(key, value)
	}
	if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
		for key, values := range extraHeaders {
			if len(values) == 0 || isSecurityDeniedExtraHeader(key) {
				continue
			}
			merged.Del(key)
			for _, value := range values {
				merged.Add(key, value)
			}
		}
	}
	return merged
}

func hasWebSocketForwardedHeaders(ctx *schemas.BifrostContext) bool {
	extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok {
		return false
	}
	for key, values := range extraHeaders {
		if len(values) > 0 && !isSecurityDeniedExtraHeader(key) {
			return true
		}
	}
	return false
}

// executeHTTPBridge runs the response through the existing streaming inference pipeline.
func (h *WSResponsesHandler) executeHTTPBridge(
	session *bfws.Session,
	ctx *schemas.BifrostContext,
	cancel context.CancelFunc,
	req *schemas.BifrostResponsesRequest,
) {
	defer cancel()
	// Flush the trace after the stream completes so the log entry is persisted
	// to the log store. Without this, the trace is created by tryStreamRequest
	// but never flushed — logs won't appear in the dashboard.
	defer completeTrace(ctx)

	stream, bifrostErr := h.client.ResponsesStreamRequest(ctx, req)
	if bifrostErr != nil {
		writeWSBifrostError(session, bifrostErr)
		return
	}

	// Relay streaming chunks as WS messages
	for chunk := range stream {
		if chunk == nil {
			continue
		}

		chunkJSON, err := sonic.Marshal(chunk)
		if err != nil {
			logger.Warn("failed to marshal stream chunk: %v", err)
			continue
		}

		if writeErr := session.WriteMessage(ws.TextMessage, chunkJSON); writeErr != nil {
			return
		}

		// Track terminal responses for session chaining and close classification.
		if chunk.BifrostResponsesStreamResponse != nil &&
			isTerminalStreamType(chunk.BifrostResponsesStreamResponse.Type) {
			session.MarkResponsesTurnCompleted()
			if chunk.BifrostResponsesStreamResponse.Response != nil &&
				chunk.BifrostResponsesStreamResponse.Response.ID != nil &&
				*chunk.BifrostResponsesStreamResponse.Response.ID != "" {
				session.SetLastResponseID(*chunk.BifrostResponsesStreamResponse.Response.ID)
			}
			if keyID, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string); keyID != "" &&
				isServedResponsesTurn(chunk.BifrostResponsesStreamResponse.Type) {
				session.SetResponsesKey(req.Provider, keyID)
			}
		}
	}
}

// writeWSError sends a JSON error event to a WebSocket write target.
// Accepts either a raw *ws.Conn (pre-session) or a *bfws.Session (mutex-protected).
func writeWSError(w wsWriter, status int, code, message string) {
	data, err := wsErrorEvent(status, code, message)
	if err != nil {
		return
	}
	w.WriteMessage(ws.TextMessage, data)
}

// wsErrorEvent encodes the JSON error event writeWSError sends.
func wsErrorEvent(status int, code, message string) ([]byte, error) {
	return sonic.Marshal(schemas.WebSocketErrorEvent{
		Type:   schemas.WSEventError,
		Status: status,
		Error: &schemas.WebSocketErrorBody{
			Code:    code,
			Message: message,
		},
	})
}

// writeWSBifrostError converts a BifrostError to a WS error event.
func writeWSBifrostError(w wsWriter, bifrostErr *schemas.BifrostError) {
	status, code, msg := wsBifrostErrorFields(bifrostErr)
	writeWSError(w, status, code, msg)
}

// wsBifrostErrorFields is the status, code and message a BifrostError is sent as on a WS error event.
func wsBifrostErrorFields(bifrostErr *schemas.BifrostError) (int, string, string) {
	status := 500
	if bifrostErr.StatusCode != nil && *bifrostErr.StatusCode > 0 {
		status = *bifrostErr.StatusCode
	}
	code := "server_error"
	msg := "internal server error"
	if bifrostErr.Error != nil {
		if bifrostErr.Error.Code != nil && *bifrostErr.Error.Code != "" {
			code = *bifrostErr.Error.Code
		} else if bifrostErr.Error.Type != nil && *bifrostErr.Error.Type != "" {
			code = *bifrostErr.Error.Type
		}
		if bifrostErr.Error.Message != "" {
			msg = bifrostErr.Error.Message
		}
	}
	return status, code, msg
}

// wsResponsesKnownFields lists the fields explicitly handled by WebSocketResponsesEvent.
// Anything not in this set is treated as an extra param and forwarded as-is to the provider.
var wsResponsesKnownFields = map[string]bool{
	"type":                 true,
	"model":                true,
	"store":                true,
	"input":                true,
	"instructions":         true,
	"previous_response_id": true,
	"tools":                true,
	"tool_choice":          true,
	"temperature":          true,
	"top_p":                true,
	"max_output_tokens":    true,
	"reasoning":            true,
	"metadata":             true,
	"text":                 true,
	"truncation":           true,
	"access_programs":      true,
}

// rewriteUpstreamEvent modifies the raw JSON event for upstream consumption:
// - Replaces "model" with provider-native name (strips provider/ prefix)
// - Applies store override if modified
// Uses json.RawMessage to preserve all other field values exactly as-is.
// Re-marshaling via a map may reorder object fields; Responses JSON is
// order-insensitive, and this path only preserves semantics, not byte order.
func rewriteUpstreamEvent(rawEvent []byte, nativeModel string, store *bool) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := sonic.Unmarshal(rawEvent, &m); err != nil {
		return nil, err
	}

	modelBytes, err := sonic.Marshal(nativeModel)
	if err != nil {
		return nil, err
	}
	m["model"] = json.RawMessage(modelBytes)

	if store != nil {
		storeBytes, err := sonic.Marshal(*store)
		if err != nil {
			return nil, err
		}
		m["store"] = json.RawMessage(storeBytes)
	}

	return sonic.Marshal(m)
}

// completeTrace flushes the trace so the log entry is persisted to the log store.
func completeTrace(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || tracer == nil {
		return
	}
	traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if !ok || traceID == "" {
		return
	}
	tracer.CompleteAndFlushTrace(traceID)
}

var (
	errModelFormat   = errorf("model should be in provider/model format")
	errInputRequired = errorf("input is required for responses")
)

func errorf(msg string) error {
	return &simpleError{msg: msg}
}

type simpleError struct {
	msg string
}

func (e *simpleError) Error() string {
	return e.msg
}

// recordUpstreamProcessingRegion records on ctx the processing region of the upstream connection a
// WebSocket or realtime turn is sent to, read from the provider instance that built the URL the
// connection was dialed to. Turns are priced for that region even if the provider's configuration
// changes while the connection stays open.
func recordUpstreamProcessingRegion(ctx *schemas.BifrostContext, provider any) {
	ctx.SetValue(schemas.BifrostContextKeyProcessingRegion, schemas.ProviderProcessingRegion(provider))
}
