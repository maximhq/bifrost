package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	"github.com/google/uuid"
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
// back through the pool exactly once before the session is removed; otherwise it stays counted in
// flight and a pool at its limit refuses every later borrow. A pin is either a pooled connection
// or the session's private fresh-only connection; both hold a pool slot. The session itself owns
// the release: endSession takes the pin under the session lock, and Close (a handler shutdown
// through SessionManager.CloseAll, which may run first and empties the manager) gives it back
// through the releaser handleUpgrade sets, so exactly one of them releases it.
func (h *WSResponsesHandler) endSession(conn *ws.Conn, session *bfws.Session) {
	if upstream := session.TakeUpstream(); upstream != nil && h.pool != nil {
		h.pool.Discard(upstream)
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
		if h.pool != nil {
			session.SetUpstreamReleaser(h.pool.Discard)
		}
		defer h.endSession(conn, session)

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

	// Who the auth middleware resolved the upgrade request to, such as the user behind an
	// identity-provider bearer token. A token like that is not a credential the headers alone
	// can name, so without these the connection would settle as anonymous.
	userID         string
	userName       string
	userEmail      string
	authCredential schemas.Credential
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
	capturedHeaders.userID, _ = ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
	capturedHeaders.userName, _ = ctx.UserValue(schemas.BifrostContextKeyUserName).(string)
	capturedHeaders.userEmail, _ = ctx.UserValue(schemas.BifrostContextKeyUserEmail).(string)
	capturedHeaders.authCredential, _ = ctx.UserValue(schemas.BifrostContextKeyAuthCredential).(schemas.Credential)
	return capturedHeaders
}

// eventLoop reads events from the client WebSocket and processes them.
func (h *WSResponsesHandler) eventLoop(conn *ws.Conn, session *bfws.Session, setupHeaders *sessionHeaders) {
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			if isExpectedResponsesClientClose(err, session) {
				return
			}
			logger.Warn("websocket read error: %v", err)
			return
		}

		// Parse the event type
		var envelope struct {
			Type string `json:"type"`
		}
		if err := sonic.Unmarshal(message, &envelope); err != nil {
			writeWSError(session, 400, "invalid_request_error", "failed to parse event JSON")
			continue
		}

		switch schemas.WebSocketEventType(envelope.Type) {
		case schemas.WSEventResponseCreate:
			h.handleResponseCreate(session, setupHeaders, message)
		case schemas.WSEventResponseInterrupt:
			// Read only after its turn ends; OpenAI ignores it too, and an error here fails the client's next turn.
		default:
			writeWSError(session, 400, "invalid_request_error", "unsupported event type: "+envelope.Type)
		}
	}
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

	// Store override: every turn is sent with store=true (Codex sends false by default but expects
	// true), or store=false when the provider config sets DisableStore. The client's store value is
	// replaced either way, on the native path and on the HTTP bridge.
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

	// Try native WS upstream first
	if h.tryNativeWSUpstream(session, bifrostCtx, bifrostReq, upstreamEvent) {
		cancel()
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
	// The provider instance and its forward_headers matcher come from one config generation, so
	// the endpoint, credentials, forwarded headers and the pooling decision always agree.
	provider, forwardMatcher := sessionProviderGeneration(h.client, req.Provider)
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
	var upstream *bfws.UpstreamConn

	var proxyConfig *schemas.ProxyConfig
	if providerCfg, cfgErr := h.config.GetProviderConfigRaw(req.Provider); cfgErr == nil && providerCfg != nil {
		proxyConfig = providerCfg.ProxyConfig
	}

	// sessionUsesPrivateUpstream decides, once, after the pre-hooks admit the turn, from the final
	// handshake inputs. A session that would use the pool on its inputs so far and holds no private
	// pin checks its pooled upstream out first, as v2.10.0 does: a failed checkout falls back to the
	// HTTP bridge before any hook runs, so the turn pays for one pre-hook pass, the bridge's. The
	// checkout decides nothing: if a pre-hook then adds a header, it is discarded unused.
	// A session holding a private pin checks nothing out before admission, so a refused or locally
	// answered turn keeps its pin.
	poolKey := bfws.PoolKey{Provider: req.Provider, KeyID: key.ID, Endpoint: wsURL}
	checkedOut := false // upstream was checked out of the pool for this turn, before the pre-hooks
	if pinned := session.Upstream(); !sessionUsesPrivateUpstream(ctx, forwardMatcher) && (pinned == nil || !pinned.FreshOnly()) {
		upstream, err = h.pooledSessionUpstream(session, ctx, wsProvider, key, poolKey, proxyConfig)
		if err != nil {
			logger.Warn("failed to get upstream WS connection for %s: %v, falling back to HTTP bridge", req.Provider, err)
			return false
		}
		checkedOut = upstream != pinned
	}

	// closeUpstream releases the turn's upstream through the pool, once, and unpins it. Every exit
	// that ends the turn on a broken or refused upstream calls it; a completed turn keeps the pin.
	closeUpstream := func() {
		if upstream != nil {
			h.pool.Discard(upstream)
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

	// abandonNativeAttempt closes the admitted native attempt when the private dial of a session
	// that carries client headers fails after admission, the one fallback exit this path adds: every
	// pre-hook that ran gets its post-hook with the failure, the way core closes a failed attempt
	// before a fallback, and the bridge gets its own attempt id so its log row does not overwrite
	// this attempt's. The final-chunk marker stays unset so the turn's trace is not flushed under
	// the bridge. The older fallback exits (upstream write failure, upstream closed before
	// replying, refused encrypted reasoning) keep their existing behavior and do not call it.
	abandonNativeAttempt := func(bifrostErr *schemas.BifrostError) {
		if _, postErr := hooks.PostHookRunner(ctx, nil, bifrostErr); postErr != nil {
			logger.Debug("native WS attempt for %s closed with post-hook error: %v", req.Provider, postErr)
		}
		ctx.SetValue(schemas.BifrostContextKeyFallbackRequestID, uuid.New().String())
	}

	if sessionUsesPrivateUpstream(ctx, forwardMatcher) {
		if checkedOut && session.TakeUpstream() == upstream {
			// A pre-hook made the turn private. The unused checkout is discarded, never idled: its
			// handshake carries this caller's credential (every direct key shares one key ID, so an
			// idle socket would match another caller), and Discard frees its slot for the private dial.
			h.pool.Discard(upstream)
		}
		// Reuse the session's private upstream, or dial one through the pool's fresh-only checkout,
		// which counts against pool capacity and is never shared. The rest of the turn (handshake,
		// span export, post-hooks) runs on the delivery scope that holds the selection.
		if forwardMatcher != nil {
			ctx = selectSessionForwardHeaders(ctx, forwardMatcher)
		}
		upstream, err = h.privateSessionUpstream(session, ctx, wsProvider, provider, key, poolKey, proxyConfig)
		if err != nil {
			logger.Warn("failed to dial upstream WS connection for %s with forwarded headers: %v, falling back to HTTP bridge", req.Provider, err)
			abandonNativeAttempt(newBifrostError(502, "upstream_connection_error", "failed to dial upstream websocket"))
			return false
		}
	} else if upstream == nil {
		// The session held a private pin it no longer needs: replace it with a pooled checkout, now
		// that the turn is admitted. A failed checkout closes the admitted attempt the way a failed
		// private dial does.
		upstream, err = h.pooledSessionUpstream(session, ctx, wsProvider, key, poolKey, proxyConfig)
		if err != nil {
			logger.Warn("failed to get upstream WS connection for %s: %v, falling back to HTTP bridge", req.Provider, err)
			abandonNativeAttempt(newBifrostError(502, "upstream_connection_error", "failed to get upstream websocket"))
			return false
		}
	}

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
			// The headers this turn sends the provider (forwarded, extra and passthrough), once
			// per name and redacted, as core records them on its own llm.call span.
			bifrost.ExportRequestHeaderSpanAttributes(ctx, span.SetAttribute)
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

	// Forward the raw event to upstream
	if err := upstream.WriteMessage(ws.TextMessage, rawEvent); err != nil {
		logger.Warn("upstream WS write failed for %s: %v, falling back to HTTP bridge", req.Provider, err)
		closeUpstream()
		return false
	}

	streamIdleTimeout := resolveWSStreamIdleTimeout(h.config, req.Provider)

	// Read response events from upstream and relay to client, running post-hooks per chunk
	forwardedAny := false
	for {
		if err := upstream.SetReadDeadline(time.Now().Add(streamIdleTimeout)); err != nil {
			// Fail closed: if we can't arm the idle timeout, don't risk hanging forever.
			logger.Warn("failed to set upstream WS read deadline for %s: %v, treating as terminal", req.Provider, err)
			closeUpstream()
			finalizeTerminalPostHooks(newBifrostError(502, "upstream_connection_error", "failed to arm upstream read deadline"))
			writeWSError(session, 502, "upstream_connection_error", "upstream websocket connection error")
			return true
		}

		msgType, data, readErr := upstream.ReadMessage()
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

		if err := upstream.SetReadDeadline(time.Time{}); err != nil {
			logger.Warn("failed to clear upstream WS read deadline for %s: %v", req.Provider, err)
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
				session.SetResponsesKey(req.Provider, key.ID)
			}
			return true
		}
	}
}

// sessionUsesPrivateUpstream is the one place a Responses WebSocket turn decides between a private
// upstream pinned to its session and the shared pool. It runs after the pre-hooks have admitted the
// turn, on the final handshake inputs: the serving generation's forward_headers matcher and the
// context extra headers as the pre-hooks left them (request-scoped x-bf-eh-* headers and any a
// plugin wrote). Any of them makes the handshake carry client headers, so the turn goes private
// and a shared-pool handshake never carries one. With none, the turn uses the pool. The matcher
// decides on the provider config alone: a provider with a list goes private even for a session
// that sent none of the listed headers, so the decision never depends on what one client sent.
// tryNativeWSUpstream also asks it before the pre-hooks, only to choose whether to check a pooled
// upstream out early; the answer after admission is the one that counts. O(E) for the E extra
// header names; no allocation.
func sessionUsesPrivateUpstream(ctx *schemas.BifrostContext, forwardMatcher *schemas.ForwardHeaderMatcher) bool {
	return forwardMatcher != nil || hasWebSocketForwardedHeaders(ctx)
}

// sessionPin records what a session's private upstream was dialed with beyond its provider, key
// and endpoint: the provider instance (rebuilt on every provider reload, so a key, proxy or dial
// settings change redials) and the exact client headers the handshake carried (the forwarded
// client headers and the context extra headers). The provider's own headers, its credential
// included, are left out, so a refreshed OAuth token keeps the socket and its response chain.
type sessionPin struct {
	provider      schemas.Provider
	clientHeaders http.Header
}

// privateSessionUpstream returns the private upstream for an admitted turn of a session whose
// handshake carries client headers. ctx is the turn's delivery scope, already holding the
// provider's forwarded headers. It reuses the session's pinned connection only when that is a
// private connection that is still open, for the same provider instance, key ID and endpoint,
// dialed with exactly the client headers this turn would send (names and ordered values; no hash
// decides). Invariant: a reused connection's handshake carried exactly this turn's client headers,
// so a changed denylist, MCP allowlist or pre-hook value redials, while a refreshed provider
// credential (the provider's own headers are not compared) keeps the socket, as a pooled pin
// does. Otherwise the pin (pooled or private) goes back through the pool once and a fresh-only
// connection is dialed with the provider's headers added, pinned and returned. A reused turn
// builds one http.Header of client headers and compares it: O(V) for the V header values; it
// dials nothing.
func (h *WSResponsesHandler) privateSessionUpstream(session *bfws.Session, ctx *schemas.BifrostContext, wsProvider schemas.WebSocketCapableProvider,
	provider schemas.Provider, key schemas.Key, poolKey bfws.PoolKey, proxyConfig *schemas.ProxyConfig) (*bfws.UpstreamConn, error) {
	clientHeaders := clientHandshakeHeaders(ctx) // one snapshot: the handshake, the pin and the compare
	if pinned := session.Upstream(); pinned != nil {
		if pin, ok := pinned.PinIdentity().(*sessionPin); ok && !pinned.IsClosed() && pinned.FreshOnly() &&
			pinned.Provider() == poolKey.Provider && pinned.KeyID() == poolKey.KeyID && pinned.Endpoint() == poolKey.Endpoint &&
			pin.provider == provider && sameHandshakeHeaders(pin.clientHeaders, clientHeaders) {
			return pinned, nil
		}
		h.pool.Discard(pinned)
		session.SetUpstream(nil)
	}
	fresh, err := h.pool.GetFresh(poolKey, handshakeHeaders(wsProvider.WebSocketHeaders(key), clientHeaders), proxyConfig)
	if err != nil {
		return nil, err
	}
	fresh.SetPinIdentity(&sessionPin{provider: provider, clientHeaders: clientHeaders})
	session.SetUpstream(fresh)
	return fresh, nil
}

// pooledSessionUpstream returns the shared-pool upstream for an admitted turn of a session whose
// handshake carries no client headers. It keeps the session's pin when that is an open pooled
// connection for the same provider, key and endpoint (a connection dialed before a base URL change
// still points at the old host). Otherwise the pin, including a private connection left from a turn
// that carried client headers, goes back through the pool once, and a pooled connection is checked
// out, pinned and returned. A failed checkout leaves the session unpinned. A kept pin costs the
// field comparisons and allocates nothing.
func (h *WSResponsesHandler) pooledSessionUpstream(session *bfws.Session, ctx *schemas.BifrostContext, wsProvider schemas.WebSocketCapableProvider,
	key schemas.Key, poolKey bfws.PoolKey, proxyConfig *schemas.ProxyConfig) (*bfws.UpstreamConn, error) {
	if pinned := session.Upstream(); pinned != nil {
		if !pinned.IsClosed() && !pinned.FreshOnly() &&
			pinned.Provider() == poolKey.Provider && pinned.KeyID() == poolKey.KeyID && pinned.Endpoint() == poolKey.Endpoint {
			return pinned, nil
		}
		h.pool.Discard(pinned)
		session.SetUpstream(nil)
	}
	upstream, err := h.pool.Get(poolKey, mergeWebSocketHeaders(ctx, wsProvider.WebSocketHeaders(key)), proxyConfig)
	if err != nil {
		return nil, err
	}
	session.SetUpstream(upstream)
	return upstream, nil
}

// sameHandshakeHeaders reports whether a and b hold the same header names with the same values in
// the same order. O(V) for the V values; no allocation.
func sameHandshakeHeaders(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for name, values := range a {
		other, ok := b[name]
		if !ok || !slices.Equal(values, other) {
			return false
		}
	}
	return true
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
func buildWSTurnSpanError(streamResp *schemas.BifrostResponsesStreamResponse) *schemas.BifrostError {
	if streamResp == nil || !isFailedTerminalStreamType(streamResp.Type) {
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
	// What the auth middleware resolved at upgrade is part of what the connection presented, and
	// it must be on the context before the identity settles: realtime admission reads that identity
	// before the session starts.
	if setupHeaders.userID != "" {
		ctx.SetValue(schemas.BifrostContextKeyUserID, setupHeaders.userID)
	}
	if setupHeaders.userName != "" {
		ctx.SetValue(schemas.BifrostContextKeyUserName, setupHeaders.userName)
	}
	if setupHeaders.userEmail != "" {
		ctx.SetValue(schemas.BifrostContextKeyUserEmail, setupHeaders.userEmail)
	}
	if setupHeaders.authCredential.Kind != "" {
		ctx.SetValue(schemas.BifrostContextKeyAuthCredential, setupHeaders.authCredential)
	}
	// The headers captured at upgrade are all this connection will ever present, so the identity is
	// settled here the way the HTTP path settles it, a connection that presented nothing included:
	// governance refuses a request nobody settled, and a keyless connection is not that.
	lib.SettleIdentity(ctx)

	// Provider-level header forwarding: the session's provider selects from these at setup.
	if candidates := lib.CaptureSessionForwardCandidates(handlerStore, setupHeaders.headers); candidates != nil {
		ctx.SetForwardCandidates(candidates)
	}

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
	return handshakeHeaders(providerHeaders, clientHandshakeHeaders(ctx))
}

// handshakeHeaders returns a session's upstream setup headers: the provider's own headers with the
// client headers (clientHandshakeHeaders) written over them, so a client header replaces the
// provider's static value of the same name. client is shared, not copied; neither is changed.
// One map, sized for both; O(P+C).
func handshakeHeaders(providerHeaders map[string]string, client http.Header) http.Header {
	merged := make(http.Header, len(providerHeaders)+len(client))
	for key, value := range providerHeaders {
		merged.Set(key, value)
	}
	for name, values := range client {
		merged[name] = values
	}
	return merged
}

// clientHandshakeHeaders builds the one snapshot of the client headers a session handshake carries,
// keyed by canonical name: the selected forwarded headers (addForwardedSessionHeaders) with the
// context extra headers as the pre-hooks left them written over them. Rule for extra header names
// that differ only in letter case: the spelling that sorts first in byte order wins, both for the
// value written and for the override of a forwarded value; the others are ignored. The result is
// therefore the same for the same context, so the handshake a private upstream is dialed with and
// the pin it is remembered by can be this one value. Values are copied, so a later change to the
// context leaves the snapshot alone. Nil, with no allocation, when there is nothing to send.
// O(E log E + F) for E extra header names and F forwarded names.
func clientHandshakeHeaders(ctx *schemas.BifrostContext) http.Header {
	extra := resolvedExtraHeaders(ctx)
	var out http.Header
	forwardedClientHeaders(ctx, extra, &out)
	for name, values := range extra {
		if len(values) == 0 || isSecurityDeniedExtraHeader(name) {
			continue
		}
		if out == nil {
			out = make(http.Header, len(extra))
		}
		out[name] = slices.Clone(values)
	}
	return out
}

// resolvedExtraHeaders returns the context extra headers keyed by canonical name, applying
// clientHandshakeHeaders' rule for names that differ only in letter case (the spelling that sorts
// first in byte order wins). A name present with no values is kept, since presence suppresses a
// forwarded value. Nil when the context has none.
func resolvedExtraHeaders(ctx *schemas.BifrostContext) map[string][]string {
	extraHeaders, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if len(extraHeaders) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(extraHeaders))
	resolved := make(map[string][]string, len(names))
	for _, name := range names {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if _, taken := resolved[canonical]; !taken {
			resolved[canonical] = extraHeaders[name]
		}
	}
	return resolved
}

// sessionProviderGeneration returns the provider instance that serves a session turn and the
// forward_headers matcher compiled for that same instance. The checkout policy reads this matcher
// and never the store's capture union, which a reload rebuilds separately: while it lags, a
// forwarding provider still gets a private connection. One sync.Map load; no lock, no allocation.
func sessionProviderGeneration(client *bifrost.Bifrost, provider schemas.ModelProvider) (schemas.Provider, *schemas.ForwardHeaderMatcher) {
	return client.GetProviderForSession(provider)
}

// selectSessionForwardHeaders returns the delivery scope a realtime or WebSocket session's egress
// uses, holding the captured client headers the serving provider's forward_headers matcher names.
// The scope is this egress's alone, so nothing else sharing ctx reads or replaces its selection.
// With nothing captured it returns ctx itself and allocates nothing.
func selectSessionForwardHeaders(ctx *schemas.BifrostContext, matcher *schemas.ForwardHeaderMatcher) *schemas.BifrostContext {
	delivery := ctx.ForDelivery()
	delivery.SelectForwardedHeaders(matcher)
	return delivery
}

// addForwardedSessionHeaders writes the selected provider-forwarded client headers into a
// session's upstream setup headers, which already hold the provider's own, with the precedence
// forwardedClientHeaders resolves. For setup paths that build their headers in place (realtime);
// the Responses WebSocket handshake uses clientHandshakeHeaders. No allocation when nothing was
// selected.
func addForwardedSessionHeaders(ctx *schemas.BifrostContext, headers http.Header) {
	if ctx.ForwardedHeaders() == nil {
		return
	}
	forwardedClientHeaders(ctx, resolvedExtraHeaders(ctx), &headers)
}

// forwardedClientHeaders writes the selected provider-forwarded client headers into *out (made on
// first use when nil) with the precedence resolved once: static extra headers < forwarded <
// context extra headers. extra is the context extra headers keyed by canonical name
// (resolvedExtraHeaders, which settles names that differ only in letter case), so a listed name
// the context extra headers also hold takes their values, and the winner reaches the handshake or
// setup request exactly once even on routes that apply no other extra header. Presence decides,
// as on the HTTP setters: a name the context extra headers hold with no values suppresses the
// forwarded value and leaves the provider's static value. A name forwarding refuses
// (schemas.IsForwardRefusedHeader: credentials, framing, sec-websocket-*, Origin) or the x-bf-eh-*
// denylist names is left alone. Values are copied.
func forwardedClientHeaders(ctx *schemas.BifrostContext, extra map[string][]string, out *http.Header) {
	forwarded := ctx.ForwardedHeaders()
	if forwarded == nil {
		return
	}
	for _, name := range forwarded.Names() {
		if schemas.IsForwardRefusedHeader(name) || isSecurityDeniedExtraHeader(name) {
			continue
		}
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		values := forwarded.Values(name)
		if override, ok := extra[canonical]; ok {
			if len(override) == 0 {
				continue
			}
			values = override
		}
		if *out == nil {
			*out = make(http.Header)
		}
		(*out)[canonical] = slices.Clone(values)
	}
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
