package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

const (
	realtimeWSPingInterval                  = 15 * time.Second
	realtimeWSPongTimeout                   = 45 * time.Second
	realtimeWSPingWriteTimeout              = 10 * time.Second
	realtimeWSWriteTimeout                  = 30 * time.Second
	realtimeTranscriptionBootstrapTimeout   = 15 * time.Second
	realtimeTranscriptionBootstrapMaxFrames = 16
	realtimeTranscriptionBootstrapMaxBytes  = 1 << 20
)

type realtimeWebSocketFrame struct {
	messageType int
	data        []byte
}

// WSRealtimeHandler handles bidirectional WebSocket proxying for the Realtime API.
type WSRealtimeHandler struct {
	client       *bifrost.Bifrost
	config       *lib.Config
	handlerStore lib.HandlerStore
	pool         *bfws.Pool
	sessions     *bfws.SessionManager
}

// NewWSRealtimeHandler creates a new Realtime WebSocket handler.
func NewWSRealtimeHandler(client *bifrost.Bifrost, config *lib.Config, pool *bfws.Pool) *WSRealtimeHandler {
	maxConns := config.WebSocketConfig.MaxConnections

	return &WSRealtimeHandler{
		client:       client,
		config:       config,
		handlerStore: config,
		pool:         pool,
		sessions:     bfws.NewSessionManager(maxConns),
	}
}

// RegisterRoutes registers the Realtime WebSocket endpoint at the base path and the OpenAI and Azure integration paths,
// and the Gemini Live endpoints a Google GenAI client opens on the GenAI integration path, for the Gemini API and
// for Vertex AI.
func (h *WSRealtimeHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handler := lib.ChainMiddlewares(h.handleUpgrade, middlewares...)
	r.GET("/v1/realtime", handler)
	for _, path := range integrations.OpenAIRealtimePaths("/openai") {
		r.GET(path, handler)
	}
	// The JavaScript Voice Live SDK replaces the endpoint's path with /voice-live/realtime, so it is also served at the root.
	for _, path := range append(integrations.AzureRealtimePaths("/azure"), azureVoiceLiveRootPath) {
		r.GET(path, handler)
	}
	liveHandler := lib.ChainMiddlewares(h.handleGeminiLiveUpgrade, middlewares...)
	for _, path := range append(integrations.GenAIRealtimePaths("/genai"), integrations.GenAIVertexRealtimePaths("/genai")...) {
		r.GET(path, liveHandler)
	}
	// An ElevenLabs client's Scribe socket, on the /elevenlabs base URL its SDK is given.
	r.GET(elevenlabsScribePath, lib.ChainMiddlewares(h.handleElevenlabsScribeUpgrade, middlewares...))
}

// Close closes active realtime connections.
func (h *WSRealtimeHandler) Close() {
	if h == nil || h.sessions == nil {
		return
	}
	h.sessions.CloseAll()
}

// handleUpgrade authenticates a realtime connection before opening its provider session.
func (h *WSRealtimeHandler) handleUpgrade(ctx *fasthttp.RequestCtx) {
	path := string(ctx.Path())
	modelParam := string(ctx.QueryArgs().Peek("model"))
	deploymentParam := string(ctx.QueryArgs().Peek("deployment"))
	setupHeaders := captureSessionHeaders(ctx)
	// Browser clients carry native credentials in a subprotocol because their
	// WebSocket API cannot set Authorization. Retain explicit header precedence.
	if setupHeaders.authorization == "" {
		token, err := extractRealtimeSubprotocolAPIKey(ctx)
		if err != nil {
			SendBifrostError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
			return
		}
		if token != "" {
			setupHeaders.authorization = "Bearer " + token
		}
	}
	if setupHeaders.authorization == "" {
		if key := extractRealtimeAzureAPIKey(ctx, path); key != "" {
			setupHeaders.authorization = "Bearer " + key
		}
	}

	// The pre-request context is built first because the admission gate below reads the
	// credentials it records. Realtime bypasses handleRequest (per-turn pipelines instead), so
	// the routing phase is invoked explicitly further down. Mutations to provider/model are
	// read back into the local vars and copied to fasthttp user values so
	// snapshotRealtimeMiddlewareValues picks up any ctx changes (governance team/customer IDs,
	// routing engine logs).
	preReqCtx, preReqCancel := createBifrostContextFromHeaders(h.handlerStore, setupHeaders)
	if preReqCtx == nil {
		preReqCancel()
		upgrader := h.websocketUpgrader("")
		upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
			defer conn.Close()
			defer recoverWebSocketSession(conn)
			clientConn := newRealtimeClientConn(conn)
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(500, "server_error", "failed to create request context"))
		})
		if upgradeErr != nil {
			logger.Warn("websocket upgrade failed for %s: %v", path, upgradeErr)
		}
		return
	}
	preReqCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	if integrationType := realtimeIntegrationTypeForPath(path); integrationType != "" {
		preReqCtx.SetValue(schemas.BifrostContextKeyIntegrationType, integrationType)
	}

	// Admission check, before the upgrade, before any routing work, and before the target is
	// even resolved: completing this upgrade selects the operator's provider key and opens an
	// upstream session, which the per-turn governance pipeline only gets to inspect one turn
	// too late. Refused with a plain 401 on the HTTP request rather than an in-band error
	// frame, matching how the auth middleware already refuses unauthenticated WebSocket
	// upgrades. Ordering it ahead of resolveRealtimeTarget matters: that resolver's error path
	// upgrades the connection to report in-band, so an anonymous caller with a missing or
	// malformed model would otherwise get a completed upgrade and a way to probe which models
	// and paths the deployment accepts, without ever presenting a credential.
	if authErr := refuseUnauthenticatedRealtime(
		h.config.ClientConfig.EnforceAuthOnInference,
		preReqCtx,
		setupHeaders.authorization,
	); authErr != nil {
		preReqCancel()
		SendBifrostError(ctx, authErr)
		return
	}

	if strings.EqualFold(strings.TrimSpace(string(ctx.QueryArgs().Peek("intent"))), "transcription") {
		populateRealtimeRequestContext(ctx, preReqCtx)
		h.handleTranscriptionUpgrade(ctx, preReqCtx, preReqCancel, setupHeaders, path)
		return
	}

	// Resolve any Bifrost-minted ephemeral token mapping before the per-request pipeline runs,
	// so governance resolves the originating virtual key rather than the opaque token string.
	// This is what lets the resolution check below refuse a mapped token whose virtual key has
	// since been revoked, instead of deferring that refusal to the first turn.
	token := extractRealtimeTokenFromAuth(setupHeaders)
	preMapping, preMapped := lookupRealtimeEphemeralKeyMapping(h.handlerStore.GetKVStore(), token)
	if preMapped {
		applyRealtimeEphemeralKeyMapping(preReqCtx, preMapping)
	}

	providerKey, model, err := resolveRealtimeTarget(ctx, h.config, path, modelParam, deploymentParam)
	if err != nil {
		preReqCancel()
		upgrader := h.websocketUpgrader("")
		upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
			defer conn.Close()
			defer recoverWebSocketSession(conn)
			clientConn := newRealtimeClientConn(conn)
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		})
		if upgradeErr != nil {
			logger.Warn("websocket upgrade failed for %s: %v", path, upgradeErr)
		}
		return
	}
	populateRealtimeRequestContext(ctx, preReqCtx)

	preReq := &schemas.BifrostRequest{
		RequestType: schemas.RealtimeRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: providerKey,
			Model:    model,
		},
	}
	h.client.RunPreRequestHooks(preReqCtx, preReq)
	// Second admission question, now that the pipeline has resolved the request's access: a
	// presented credential that resolved to nothing (forged or revoked sk-bf-*) is refused with
	// a plain 401 before the upgrade, before a session slot is allocated, and before an
	// upstream session opens on the operator's key.
	if authErr := refuseUnresolvedRealtimeCredential(
		h.config.ClientConfig.EnforceAuthOnInference,
		preReqCtx,
		token,
		preMapped && preMapping.VirtualKey != "",
	); authErr != nil {
		preReqCancel()
		SendBifrostError(ctx, authErr)
		return
	}
	routedProvider, routedModel, _ := preReq.GetRequestFields()
	if routedProvider == "" {
		// Mirror the empty-provider check in core handleRequest. No routing layer
		// (governance routing rules / LB / modelcatalogresolver) could pick a provider
		// for this model — caller's input is unresolvable.
		upgrader := h.websocketUpgrader("")
		upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
			defer conn.Close()
			defer recoverWebSocketSession(conn)
			clientConn := newRealtimeClientConn(conn)
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", fmt.Sprintf("no provider could be resolved for model %q (set as provider/model or configure the model catalog)", model)))
		})
		if upgradeErr != nil {
			logger.Warn("websocket upgrade failed for %s: %v", path, upgradeErr)
		}
		preReqCancel()
		return
	}
	providerKey = routedProvider
	if routedModel != "" {
		model = routedModel
	}
	preReqCancel()

	provider := h.client.GetProviderByKey(providerKey)
	rtProvider, ok := provider.(schemas.RealtimeProvider)
	if provider == nil || !ok || !rtProvider.SupportsRealtimeAPI() {
		upgrader := h.websocketUpgrader("")
		upgradeErr := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
			defer conn.Close()
			defer recoverWebSocketSession(conn)
			clientConn := newRealtimeClientConn(conn)
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "provider does not support realtime: "+string(providerKey)))
		})
		if upgradeErr != nil {
			logger.Warn("websocket upgrade failed for %s: %v", path, upgradeErr)
		}
		return
	}

	// Capture governance/routing values set by the transport middleware.
	// TransportInterceptorMiddleware copies BifrostContext user values to individual
	// fasthttp UserValue slots after HTTPTransportPreHook runs. We snapshot them now
	// because the fasthttp RequestCtx is recycled after the handler returns — the
	// WebSocket session outlives it.
	middlewareContextValues := snapshotRealtimeMiddlewareValues(ctx)

	upgrader := h.websocketUpgrader(realtimeClientProtocol(rtProvider, model, "").RealtimeWebSocketSubprotocol())
	err = upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		defer conn.Close()
		defer recoverWebSocketSession(conn)
		clientConn := newRealtimeClientConn(conn)

		session, sessionErr := h.sessions.Create(conn)
		if sessionErr != nil {
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(429, "rate_limit_exceeded", sessionErr.Error()))
			return
		}
		defer h.sessions.Remove(conn)

		h.runRealtimeSession(clientConn, session, setupHeaders, path, providerKey, model, "", nil, middlewareContextValues)
	})
	if err != nil {
		logger.Warn("websocket upgrade failed for %s: %v", path, err)
	}
}

// populateRealtimeRequestContext carries transport metadata into the realtime request pipeline.
func populateRealtimeRequestContext(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) {
	allHeaders := make(map[string]string)
	ctx.Request.Header.All()(func(key, value []byte) bool {
		allHeaders[strings.ToLower(string(key))] = string(value)
		return true
	})
	bifrostCtx.SetValue(schemas.BifrostContextKeyRequestHeaders, allHeaders)
	if queryArgs := ctx.Request.URI().QueryArgs(); queryArgs.Len() > 0 {
		allQuery := make(map[string]string, queryArgs.Len())
		queryArgs.All()(func(key, value []byte) bool {
			allQuery[strings.ToLower(string(key))] = string(value)
			return true
		})
		bifrostCtx.SetValue(schemas.BifrostContextKeyRequestQuery, allQuery)
	}
}

// handleTranscriptionUpgrade discovers the transcription model before entering the governed realtime session.
func (h *WSRealtimeHandler) handleTranscriptionUpgrade(
	ctx *fasthttp.RequestCtx,
	preReqCtx *schemas.BifrostContext,
	preReqCancel context.CancelFunc,
	setupHeaders *sessionHeaders,
	path string,
) {
	upgrader := h.websocketUpgrader("realtime")
	err := upgrader.Upgrade(ctx, func(conn *ws.Conn) {
		defer conn.Close()
		defer recoverWebSocketSession(conn)
		// Every exit below cancels the pre-request context itself; this covers the one a
		// recovered panic takes, which would otherwise leave it open for its lifetime.
		defer preReqCancel()
		clientConn := newRealtimeClientConn(conn)

		frames, rawModel, bootstrapErr := bufferRealtimeTranscriptionBootstrap(clientConn)
		if bootstrapErr != nil {
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", bootstrapErr.Error()))
			preReqCancel()
			return
		}

		h.runBootstrappedRealtimeSession(ctx, conn, clientConn, preReqCtx, preReqCancel, setupHeaders, path, rawModel, "transcription", frames)
	})
	if err != nil {
		preReqCancel()
		logger.Warn("websocket upgrade failed for %s: %v", path, err)
	}
}

// runBootstrappedRealtimeSession finishes admitting a connection whose model arrived in-band after the
// upgrade, then runs its session. Every refusal is reported on the connection, the upgrade being done.
func (h *WSRealtimeHandler) runBootstrappedRealtimeSession(
	ctx *fasthttp.RequestCtx,
	conn *ws.Conn,
	clientConn *realtimeClientConn,
	preReqCtx *schemas.BifrostContext,
	preReqCancel context.CancelFunc,
	setupHeaders *sessionHeaders,
	path string,
	rawModel string,
	intent string,
	frames []realtimeWebSocketFrame,
) {
	providerKey, model := schemas.ParseModelString(rawModel, realtimeDefaultProviderForPath(path))
	// Same pre-pipeline mapping resolution as the main upgrade path: a Bifrost-minted
	// token's virtual key must be on the context before governance resolves access.
	token := extractRealtimeTokenFromAuth(setupHeaders)
	mapping, mapped := lookupRealtimeEphemeralKeyMapping(h.handlerStore.GetKVStore(), token)
	if mapped {
		applyRealtimeEphemeralKeyMapping(preReqCtx, mapping)
	}
	preReq := &schemas.BifrostRequest{
		RequestType: schemas.RealtimeRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: providerKey,
			Model:    model,
		},
	}
	h.client.RunPreRequestHooks(preReqCtx, preReq)
	// The model arrives in-band after the upgrade, so the resolution check
	// necessarily runs post-upgrade here. It still runs before the session slot and the
	// upstream connection, so an unresolved credential spends nothing beyond the socket.
	if authErr := refuseUnresolvedRealtimeCredential(
		h.config.ClientConfig.EnforceAuthOnInference,
		preReqCtx,
		token,
		mapped && mapping.VirtualKey != "",
	); authErr != nil {
		clientConn.writeRealtimeError(authErr)
		preReqCancel()
		return
	}
	providerKey, model, _ = preReq.GetRequestFields()
	if providerKey == "" || strings.TrimSpace(model) == "" {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", fmt.Sprintf("no provider could be resolved for model %q (set as provider/model or configure the model catalog)", model)))
		preReqCancel()
		return
	}
	middlewareValues := snapshotRealtimeMiddlewareValuesWithContext(ctx, preReqCtx)
	preReqCancel()

	provider, ok := h.client.GetProviderByKey(providerKey).(schemas.RealtimeProvider)
	if !ok || !provider.SupportsRealtimeAPI() {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "provider does not support realtime: "+string(providerKey)))
		return
	}
	session, sessionErr := h.sessions.Create(conn)
	if sessionErr != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(429, "rate_limit_exceeded", sessionErr.Error()))
		return
	}
	defer h.sessions.Remove(conn)
	h.runRealtimeSession(clientConn, session, setupHeaders, path, providerKey, model, intent, frames, middlewareValues)
}

// bufferRealtimeTranscriptionBootstrap retains bounded bootstrap frames until the transcription model is known.
func bufferRealtimeTranscriptionBootstrap(clientConn *realtimeClientConn) ([]realtimeWebSocketFrame, string, error) {
	if err := clientConn.conn.SetReadDeadline(time.Now().Add(realtimeTranscriptionBootstrapTimeout)); err != nil {
		return nil, "", err
	}
	defer clientConn.refreshReadDeadline()

	frames := make([]realtimeWebSocketFrame, 0, realtimeTranscriptionBootstrapMaxFrames)
	totalBytes := 0
	for len(frames) < realtimeTranscriptionBootstrapMaxFrames {
		messageType, message, err := clientConn.conn.ReadMessage()
		if err != nil {
			return nil, "", fmt.Errorf("transcription session.update model was not received within bootstrap limits: %w", err)
		}
		totalBytes += len(message)
		if totalBytes > realtimeTranscriptionBootstrapMaxBytes {
			return nil, "", errors.New("transcription bootstrap exceeded 1 MiB")
		}
		frame := realtimeWebSocketFrame{messageType: messageType, data: append([]byte(nil), message...)}
		frames = append(frames, frame)
		if messageType == ws.TextMessage {
			if model := discoverRealtimeTranscriptionModel(message); model != "" {
				return frames, model, nil
			}
		}
	}
	return nil, "", errors.New("transcription bootstrap exceeded 16 frames before session.update supplied a model")
}

// discoverRealtimeTranscriptionModel reads an explicit transcription model from a session update.
func discoverRealtimeTranscriptionModel(message []byte) string {
	var event struct {
		Type    string `json:"type"`
		Session struct {
			Audio struct {
				Input struct {
					Transcription struct {
						Model string `json:"model"`
					} `json:"transcription"`
				} `json:"input"`
			} `json:"audio"`
		} `json:"session"`
	}
	if json.Unmarshal(message, &event) != nil || event.Type != string(schemas.RTEventSessionUpdate) {
		return ""
	}
	return strings.TrimSpace(event.Session.Audio.Input.Transcription.Model)
}

// websocketUpgrader applies configured origin policy and the provider subprotocol.
func (h *WSRealtimeHandler) websocketUpgrader(subprotocol string) ws.FastHTTPUpgrader {
	upgrader := ws.FastHTTPUpgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(ctx *fasthttp.RequestCtx) bool {
			origin := string(ctx.Request.Header.Peek("Origin"))
			if origin == "" {
				return true
			}
			return IsOriginAllowed(origin, h.config.ClientConfig.AllowedOrigins)
		},
	}
	if strings.TrimSpace(subprotocol) != "" {
		upgrader.Subprotocols = []string{subprotocol}
	}
	return upgrader
}

// runRealtimeSession restores mapped identity and connects the selected realtime provider.
func (h *WSRealtimeHandler) runRealtimeSession(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	setupHeaders *sessionHeaders,
	path string,
	providerKey schemas.ModelProvider,
	model string,
	intent string,
	buffered []realtimeWebSocketFrame,
	middlewareValues map[any]any,
) {
	clientConn.startHeartbeat()
	defer clientConn.stopHeartbeat()

	bifrostCtx, cancel := createBifrostContextFromHeaders(h.handlerStore, setupHeaders)
	if bifrostCtx == nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(500, "server_error", "failed to create request context"))
		return
	}
	defer cancel()

	// Restore governance and routing values from the transport middleware context.
	// These include routing rule ID/name, virtual key ID/name, routing engines,
	// routing engine logs, raw-storage header overrides, and other values set by
	// HTTPTransportPreHook plugins (governance, prompts, etc.).
	applyRealtimeMiddlewareValues(bifrostCtx, middlewareValues)
	// The middleware values may replace identity values the session context settled from the
	// captured setup, so the identity is settled again from what is on it now.
	lib.SettleIdentity(bifrostCtx)

	token := extractRealtimeTokenFromAuth(setupHeaders)
	mapping, mapped := lookupRealtimeEphemeralKeyMapping(h.handlerStore.GetKVStore(), token)
	if mapped {
		applyRealtimeEphemeralKeyMapping(bifrostCtx, mapping)
	}

	bifrostCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	if integration := realtimeIntegrationType(path, clientConn.native); integration != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyIntegrationType, integration)
	}

	provider := h.client.GetProviderByKey(providerKey)
	if provider == nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "provider not found: "+string(providerKey)))
		return
	}

	rtProvider, ok := provider.(schemas.RealtimeProvider)
	if !ok || !rtProvider.SupportsRealtimeAPI() {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "provider does not support realtime: "+string(providerKey)))
		return
	}
	nativeProvider, speaksNatively := rtProvider.(schemas.RealtimeNativeProvider)
	// A route the client's URL addresses is opened by its own protocol, which refuses a provider it cannot serve.
	if clientConn.native != nil && clientConn.native.open == nil && !speaksNatively {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error",
			fmt.Sprintf("provider %s cannot serve %s clients; use %s for it", providerKey, clientConn.native.name, lib.WithBasePath("/v1/realtime"))))
		return
	}

	var key schemas.Key
	if isRealtimeEphemeralToken(token) && !mapped {
		bifrostCtx.ClearValue(schemas.BifrostContextKeyAPIKeyID)
		bifrostCtx.ClearValue(schemas.BifrostContextKeyAPIKeyName)
		bifrostCtx.ClearValue(schemas.BifrostContextKeySelectedKeyID)
		bifrostCtx.ClearValue(schemas.BifrostContextKeySelectedKeyName)
		key = schemas.Key{Value: *schemas.NewSecretVar(token)}
	} else {
		var err error
		key, err = h.client.SelectKeyForProviderRequestType(bifrostCtx, schemas.RealtimeRequest, providerKey, model)
		if err != nil {
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
			return
		}
		if mapped && mapping.ProviderToken != "" {
			key.Value = *schemas.NewSecretVar(mapping.ProviderToken)
		}
	}

	// Resolve model alias so the provider receives the actual model identifier, and keep the
	// alias on the session context for its per-alias overrides, as core does for inference.
	if aliasConfig := key.Aliases.ResolveConfig(model); aliasConfig != nil {
		bifrostCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: model, Config: aliasConfig})
		model = aliasConfig.ModelID
	}
	if clientConn.native != nil && clientConn.native.open == nil {
		// The first frame carried the model the client asked for; Live gets the one Bifrost resolved, on the key's own project.
		setup, setupErr := nativeProvider.NativeRealtimeSetup(bifrostCtx, key, buffered[0].data, model)
		if setupErr != nil {
			clientConn.writeRealtimeError(setupErr)
			return
		}
		buffered = []realtimeWebSocketFrame{{messageType: buffered[0].messageType, data: setup}}
	}

	// Compute raw storage flag from provider config + per-request header overrides.
	// Normal inference computes this inside bifrost.executeRequest, which is bypassed
	// for realtime WebSocket connections. Setting it on the session context ensures
	// turn-level hooks can read it via shouldStoreRealtimeRawPayloads().
	applyRealtimeRawStorageContext(bifrostCtx, h.client.ComputeRawStorageForProvider(bifrostCtx, providerKey))
	applyRealtimeRawModeContext(bifrostCtx, h.client.RawErrorsOnlyForProvider(providerKey))

	// Tag the session context with transport type for downstream logging/metadata.
	bifrostCtx.SetValue(schemas.BifrostContextKeyRealtimeTransport, "websocket")
	// The session dials its upstream from rtProvider, and every turn context copies this one.
	recordUpstreamProcessingRegion(bifrostCtx, rtProvider)

	var translator schemas.RealtimeTranslator
	if clientConn.native == nil {
		var translatorErr *schemas.BifrostError
		if translator, translatorErr = newRealtimeTranslator(bifrostCtx, rtProvider, key, model, intent); translatorErr != nil {
			clientConn.writeRealtimeError(translatorErr)
			return
		}
	}
	// A route addressed by the client's own URL names its upstream and its hooks from the client's query.
	var native *nativeUpstream
	if clientConn.native != nil && clientConn.native.open != nil {
		var nativeErr *schemas.BifrostError
		if native, nativeErr = clientConn.native.open(bifrostCtx, providerKey, rtProvider, key, clientConn.nativeQuery, model); nativeErr != nil {
			clientConn.writeRealtimeError(nativeErr)
			return
		}
	}
	upstream, releaseUpstream, upstreamErr := h.openRealtimeUpstream(bifrostCtx, rtProvider, providerKey, key, model, intent, buffered, native)
	if upstreamErr != nil {
		clientConn.writeRealtimeError(upstreamErr)
		return
	}
	defer releaseUpstream()

	// A translated connection speaks OpenAI Realtime to the client, so OpenAI's rules govern the relays.
	// A native one speaks the provider's own protocol, which the provider governs as it does for itself.
	protocol := realtimeClientProtocol(rtProvider, model, intent)
	if clientConn.native != nil {
		protocol = rtProvider
		if native != nil {
			protocol = native.protocol
		}
	}
	if translator != nil {
		session.SetRealtimeTranslator(translator)
		if err := h.openRealtimeTranslator(clientConn, session, upstream, translator, protocol, bifrostCtx, providerKey, model, key, intent == "transcription"); err != nil {
			logger.Warn("realtime translator failed to open for %s/%s on %s: %v", providerKey, model, path, err)
			return
		}
	}

	relaysEnd := &realtimeRelaysEnd{now: time.Now}
	defer endRealtimeAvatar(bifrostCtx, session, providerKey, model, &key, relaysEnd.time)
	logErr := runRealtimeRelays(clientConn.conn,
		func() error {
			return h.relayClientToRealtimeProvider(clientConn, session, upstream, protocol, bifrostCtx, providerKey, model, key, intent == "transcription", buffered)
		},
		func() error {
			return h.relayRealtimeProviderToClient(clientConn, session, upstream, protocol, bifrostCtx, providerKey, model, key, intent == "transcription")
		},
		func() {
			relaysEnd.mark()
			// close client side first, it marks the teardown, so the upstream read this close ends is
			// not reported to the client as a provider failure.
			_ = clientConn.Close()
			_ = upstream.Close()
		})
	if logErr != nil {
		logger.Warn("realtime websocket relay ended for %s/%s on %s: %v", providerKey, model, path, logErr)
	}
}

// openRealtimeUpstream uses the provider's own transport when it has one, else a pooled WebSocket.
func (h *WSRealtimeHandler) openRealtimeUpstream(
	bifrostCtx *schemas.BifrostContext,
	rtProvider schemas.RealtimeProvider,
	providerKey schemas.ModelProvider,
	key schemas.Key,
	model string,
	intent string,
	buffered []realtimeWebSocketFrame,
	native *nativeUpstream,
) (schemas.RealtimeUpstream, func(), *schemas.BifrostError) {
	if connector, ok := rtProvider.(schemas.RealtimeConnector); ok {
		// A connector builds its own upstream request (Bedrock signs it); its header setter reads the
		// selection before signing. The selection goes on a delivery scope of the session context,
		// as a WebSocket handshake's does, so the context the relay turns derive from never holds it.
		connectCtx := forwardSetupContext(bifrostCtx, sessionMatcher(h.client, h.config, rtProvider, providerKey))
		upstream, bifrostErr := connector.ConnectRealtime(connectCtx, key, model, intent)
		if bifrostErr != nil {
			return nil, nil, bifrostErr
		}
		return upstream, func() { _ = upstream.Close() }, nil
	}

	var wsURL string
	var urlErr *schemas.BifrostError
	if native != nil {
		wsURL = native.url
	} else if dialer, ok := rtProvider.(schemas.RealtimeBootstrapDialer); ok && len(buffered) > 0 {
		frames := make([][]byte, 0, len(buffered))
		for _, frame := range buffered {
			if frame.messageType == ws.TextMessage {
				frames = append(frames, frame.data)
			}
		}
		wsURL, urlErr = dialer.RealtimeWebSocketURLForBootstrap(bifrostCtx, key, model, intent, frames)
	} else {
		wsURL, urlErr = rtProvider.RealtimeWebSocketURL(bifrostCtx, key, model, intent)
	}
	if urlErr != nil {
		return nil, nil, urlErr
	}
	var realtimeHeaders map[string]string
	if native != nil {
		realtimeHeaders = native.headers
	} else {
		var headerErr *schemas.BifrostError
		if realtimeHeaders, headerErr = rtProvider.RealtimeHeaders(bifrostCtx, key); headerErr != nil {
			return nil, nil, headerErr
		}
	}
	var proxyConfig *schemas.ProxyConfig
	if providerCfg, cfgErr := h.config.GetProviderConfigRaw(providerKey); cfgErr == nil && providerCfg != nil {
		proxyConfig = providerCfg.ProxyConfig
	}
	upstream, err := getSessionUpstream(h.pool, h.client, h.config, rtProvider, bifrostCtx, bfws.PoolKey{
		Provider: providerKey,
		KeyID:    key.ID,
		Endpoint: wsURL,
	}, realtimeHeaders, proxyConfig)
	if err != nil {
		return nil, nil, newRealtimeWireBifrostError(502, "server_error", err.Error())
	}
	return upstream, func() { h.pool.Discard(upstream) }, nil
}

// runRealtimeRelays runs the two relays of a realtime session, each on its own goroutine, and
// ends the session when the first one returns: closeBoth tears down both connections. When the
// client side ends first, both relays' errors count; when the upstream ends first, the client is
// released (releaseRealtimeClient) and its read's error is not reported.
// A panic inside a relay ends the session the same way (see runWebSocketRelay). The result is
// the error worth logging, if any (see selectRealtimeRelayError).
func runRealtimeRelays(conn *ws.Conn, toProvider, toClient func() error, closeBoth func()) error {
	clientDone := make(chan error, 1) // the relay reading the client
	upstreamDone := make(chan error, 1)
	go func() { clientDone <- runWebSocketRelay(conn, toProvider) }()
	go func() { upstreamDone <- runWebSocketRelay(conn, toClient) }()

	select {
	case clientErr := <-clientDone:
		closeBoth() // closing the upstream releases its relay
		sendRealtimeSessionEnded(conn)
		return selectRealtimeRelayError(clientErr, <-upstreamDone)
	case upstreamErr := <-upstreamDone:
		closeBoth()
		return selectRealtimeRelayError(upstreamErr, releaseRealtimeClient(conn, clientDone))
	}
}

// realtimeCloseHandshakeGrace bounds the wait for the client's close reply before its read is cut off.
const realtimeCloseHandshakeGrace = time.Second

// sendRealtimeSessionEnded sends the client a normal close frame
func sendRealtimeSessionEnded(conn *ws.Conn) {
	if conn != nil {
		_ = conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.CloseNormalClosure, "realtime session ended"), time.Now().Add(realtimeCloseHandshakeGrace))
	}
}

// releaseRealtimeClient sends the client a close frame and, if it does not answer in time, forces its
// pending read to return (Close cannot interrupt it on a hijacked connection). It returns how the
// client relay ended, except for the timeout that forced read produces.
func releaseRealtimeClient(conn *ws.Conn, clientDone <-chan error) error {
	if conn == nil {
		return <-clientDone
	}
	sendRealtimeSessionEnded(conn)
	select {
	case err := <-clientDone:
		return err
	case <-time.After(realtimeCloseHandshakeGrace):
	}
	for {
		_ = conn.SetReadDeadline(time.Now())
		select {
		case err := <-clientDone:
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return nil
			}
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// relayClientToRealtimeProvider forwards client frames through the realtime turn pipeline.
func (h *WSRealtimeHandler) relayClientToRealtimeProvider(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	upstream schemas.RealtimeUpstream,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	buffered []realtimeWebSocketFrame,
) error {
	for _, frame := range buffered {
		if stop, err := h.processRealtimeClientMessage(clientConn, session, upstream, provider, bifrostCtx, providerKey, model, key, transcriptionSession, frame.messageType, frame.data); stop {
			return err
		}
	}
	for {
		messageType, message, err := clientConn.ReadMessage()
		if err != nil {
			finalizeRealtimeTurnHooksOnTransportError(
				h.client,
				bifrostCtx,
				session,
				providerKey,
				model,
				&key,
				499,
				"client_closed_request",
				"client realtime websocket disconnected before turn completed",
			)
			if isNormalWebSocketClosure(err) {
				return nil
			}
			return err
		}
		if stop, processErr := h.processRealtimeClientMessage(clientConn, session, upstream, provider, bifrostCtx, providerKey, model, key, transcriptionSession, messageType, message); stop {
			return processErr
		}
	}
}

// processRealtimeClientMessage parses and governs client events before provider serialization.
func (h *WSRealtimeHandler) processRealtimeClientMessage(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	upstream schemas.RealtimeUpstream,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	messageType int,
	message []byte,
) (bool, error) {
	if messageType != ws.TextMessage && !(clientConn.native != nil && messageType == ws.BinaryMessage) {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "realtime websocket only accepts text messages"))
		return true, nil
	}

	var event *schemas.BifrostRealtimeEvent
	var err error
	if clientConn.native != nil {
		event, err = provider.ToBifrostRealtimeEvent(message)
	} else {
		event, err = schemas.ParseRealtimeEvent(message)
	}
	if err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "failed to parse realtime event JSON"))
		return false, nil
	}
	// Extract pending tool/input summaries but defer recording until the event
	// passes validation — rejected events must not pollute session state.
	toolItemID, toolSummary := pendingRealtimeToolOutputUpdate(event)
	inputItemID, inputSummary := pendingRealtimeInputUpdate(event)

	startsTurn := provider.ShouldStartRealtimeTurn(event)
	if startsTurn && clientConn.native != nil && session.PeekRealtimeTurnHooks() != nil {
		// A native client may speak over the model, which ends the response in progress; its turn is open already.
		startsTurn = false
	}
	if startsTurn {
		if session.PeekRealtimeTurnHooks() != nil {
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "Conversation already has an active response in progress."))
			return false, nil
		}
		if toolSummary != "" {
			session.RecordRealtimeToolOutput(toolItemID, toolSummary, string(message))
		}
		if inputSummary != "" {
			session.RecordRealtimeInput(inputItemID, inputSummary, string(message))
		}
		if bifrostErr := startRealtimeTurnHooks(h.client, bifrostCtx, session, provider, providerKey, model, &key, event); bifrostErr != nil {
			clientConn.writeRealtimeError(bifrostErr)
			return true, nil
		}
	}

	if err := pinRealtimeTranscriptionModel(event, model, transcriptionSession); err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return false, nil
	}
	sanitizeRealtimeSessionEventForProvider(event)
	var providerEvent json.RawMessage
	var translation schemas.RealtimeTranslation
	translator := session.RealtimeTranslator()
	if translator != nil {
		session.LockRealtimeTranslator()
		defer session.UnlockRealtimeTranslator()
		translation, err = translator.ToProvider(event)
	} else {
		providerEvent, err = provider.ToProviderRealtimeEvent(event)
	}
	if err != nil {
		if startsTurn {
			if finalizeErr := finalizeRealtimeTurnHooksWithError(
				h.client,
				bifrostCtx,
				session,
				providerKey,
				model,
				&key,
				schemas.RTEventError,
				nil,
				newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()),
			); finalizeErr != nil {
				clientConn.writeRealtimeError(finalizeErr)
				return true, nil
			}
		}
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return false, nil
	}

	// Track session metadata only after provider translation succeeds. Rejected
	// session.update events must not affect later turn logs.
	updateRealtimeSessionFromEvent(session, event)

	// Record tool output / input only after the event passed validation.
	if !startsTurn {
		if toolSummary != "" {
			session.RecordRealtimeToolOutput(toolItemID, toolSummary, string(message))
		}
		if inputSummary != "" {
			session.RecordRealtimeInput(inputItemID, inputSummary, string(message))
		}
	}

	var writeErr error
	if translator != nil {
		// Replies go first so an acknowledgement cannot arrive after the provider's answer.
		if stop, replyErr := h.forwardTranslatedRealtimeFrames(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, translation.Client, nil); stop {
			return true, replyErr
		}
		writeErr = writeRealtimeProviderFrames(upstream, translation)
	} else {
		writeErr = upstream.WriteMessage(messageType, providerEvent)
	}
	if writeErr != nil {
		finalizeRealtimeTurnHooksWithError(
			h.client,
			bifrostCtx,
			session,
			providerKey,
			model,
			&key,
			schemas.RTEventError,
			nil,
			newRealtimeWireBifrostError(502, "server_error", "failed to write realtime event upstream"),
		)
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to write realtime event upstream"))
		return true, writeErr
	}
	return false, nil
}

// pinRealtimeTranscriptionModel keeps transcription updates bound to the selected routing model.
func pinRealtimeTranscriptionModel(event *schemas.BifrostRealtimeEvent, model string, transcriptionSession bool) error {
	if !transcriptionSession || event == nil || event.Type != schemas.RTEventSessionUpdate || event.Session == nil || strings.TrimSpace(model) == "" {
		return nil
	}
	if event.Session.ExtraParams == nil {
		return nil
	}

	audioRaw, ok := event.Session.ExtraParams["audio"]
	if !ok {
		return nil
	}
	var audio map[string]json.RawMessage
	if err := json.Unmarshal(audioRaw, &audio); err != nil {
		return nil
	}
	inputRaw, ok := audio["input"]
	if !ok {
		return nil
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(inputRaw, &input); err != nil {
		return nil
	}
	transcriptionRaw, ok := input["transcription"]
	if !ok || string(transcriptionRaw) == "null" {
		return nil
	}
	var transcription map[string]json.RawMessage
	if err := json.Unmarshal(transcriptionRaw, &transcription); err != nil {
		return nil
	}
	if _, ok := transcription["model"]; !ok {
		return nil
	}

	pinnedModel, err := json.Marshal(model)
	if err != nil {
		return err
	}
	transcription["model"] = pinnedModel
	input["transcription"], err = json.Marshal(transcription)
	if err != nil {
		return err
	}
	audio["input"], err = json.Marshal(input)
	if err != nil {
		return err
	}
	event.Session.ExtraParams["audio"], err = json.Marshal(audio)
	return err
}

// realtimeTurnFinalEvent chooses the actual completion event for the session mode.
func realtimeTurnFinalEvent(provider schemas.RealtimeProvider, transcriptionSession bool) schemas.RealtimeEventType {
	if transcriptionSession {
		return schemas.RTEventInputAudioTransCompleted
	}
	return provider.RealtimeTurnFinalEvent()
}

// realtimeTurnCompletionContent collects completed output without losing pending input attribution.
func realtimeTurnCompletionContent(session *bfws.Session, event *schemas.BifrostRealtimeEvent, transcriptionSession bool) (string, string, string) {
	inputItemID, inputSummary := pendingRealtimeInputUpdate(event)
	contentOverride := session.ConsumeRealtimeOutputText()
	if transcriptionSession {
		return "", "", finalizedRealtimeInputSummary(event)
	}
	return inputItemID, inputSummary, contentOverride
}

// relayRealtimeProviderToClient processes provider events and forwards their native payloads.
func (h *WSRealtimeHandler) relayRealtimeProviderToClient(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	upstream schemas.RealtimeUpstream,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
) error {
	lastEventWasError := false
	translator := session.RealtimeTranslator()
	for {
		messageType, message, err := upstream.ReadMessage()
		if err != nil {
			turnPending := session.PeekRealtimeTurnHooks() != nil || len(session.PeekRealtimeTurnInputs()) > 0
			status, code, reason := 502, "upstream_connection_error", "upstream realtime websocket closed before turn completed"
			if clientConn.closing() {
				// The gateway closed the upstream to end the session, so the provider did not fail the turn.
				status, code, reason = 499, "client_closed_request", "realtime session ended before turn completed"
			}
			var closeErr *ws.CloseError
			isClose := errors.As(err, &closeErr)
			if translator != nil && isClose {
				h.relayTranslatedProviderClose(clientConn, session, translator, provider, bifrostCtx, providerKey, model, key, transcriptionSession, closeErr)
			}
			finalizeRealtimeTurnHooksOnTransportError(
				h.client,
				bifrostCtx,
				session,
				providerKey,
				model,
				&key,
				status,
				code,
				reason,
			)
			if isClose && closeErr.Code != ws.CloseAbnormalClosure && closeErr.Code != ws.CloseTLSHandshake {
				// A provider close frame is the terminal result, not another error event.
				// FormatCloseMessage also preserves an empty close payload for code 1005.
				_ = clientConn.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(closeErr.Code, closeErr.Text), time.Now().Add(realtimeWSWriteTimeout))
				return nil
			}
			if isNormalWebSocketClosure(err) || isRealtimeConnectorEnd(provider, err, turnPending) || clientConn.closing() {
				return nil
			}
			finalizeRealtimeTurnHooksWithError(
				h.client,
				bifrostCtx,
				session,
				providerKey,
				model,
				&key,
				schemas.RTEventError,
				nil,
				newRealtimeWireBifrostError(502, "server_error", "upstream realtime websocket stream interrupted"),
			)
			if !lastEventWasError {
				clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "upstream realtime websocket stream interrupted"))
			}
			// 1006 is an observation, not a valid wire close code. A lost upstream
			// without a close frame is a gateway transport failure.
			_ = clientConn.conn.WriteControl(ws.CloseMessage, ws.FormatCloseMessage(ws.CloseInternalServerErr, "upstream realtime websocket stream interrupted"), time.Now().Add(realtimeWSWriteTimeout))
			return err
		}

		if translator != nil && (messageType == ws.TextMessage || messageType == ws.BinaryMessage) {
			if stop, translateErr := h.relayTranslatedProviderFrame(clientConn, session, upstream, translator, provider, bifrostCtx, providerKey, model, key, transcriptionSession, message, &lastEventWasError); stop {
				return translateErr
			}
			continue
		}
		if stop, forwardErr := h.forwardRealtimeProviderFrame(clientConn, session, provider, bifrostCtx, providerKey, model, key, transcriptionSession, messageType, message, &lastEventWasError); stop {
			return forwardErr
		}
	}
}

// forwardRealtimeProviderFrame runs one frame bound for the client through the turn pipeline and writes it.
// stop reports that the relay must end with err; lastEventWasError, when set, records whether the frame was
// a provider error event.
func (h *WSRealtimeHandler) forwardRealtimeProviderFrame(
	clientConn *realtimeClientConn,
	session *bfws.Session,
	provider schemas.RealtimeProvider,
	bifrostCtx *schemas.BifrostContext,
	providerKey schemas.ModelProvider,
	model string,
	key schemas.Key,
	transcriptionSession bool,
	messageType int,
	message []byte,
	lastEventWasError *bool,
) (bool, error) {
	if messageType == ws.TextMessage || (clientConn.native != nil && messageType == ws.BinaryMessage) {
		event, err := provider.ToBifrostRealtimeEvent(message)
		if err != nil {
			finalizeRealtimeTurnHooksWithError(
				h.client,
				bifrostCtx,
				session,
				providerKey,
				model,
				&key,
				schemas.RTEventError,
				message,
				newRealtimeWireBifrostError(502, "server_error", "failed to translate upstream realtime event"),
			)
			clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to translate upstream realtime event"))
			return true, err
		}
		if event != nil {
			if lastEventWasError != nil {
				*lastEventWasError = event.Error != nil
			}
			if event.Session != nil && event.Session.ID != "" {
				session.SetProviderSessionID(event.Session.ID)
			}
			// Track session tool definitions from session.created/session.updated.
			updateRealtimeSessionFromEvent(session, event)
			if h.client != nil {
				if bifrostErr := observeRealtimeAvatar(h.client, bifrostCtx, session, providerKey, model, &key, event, time.Now); bifrostErr != nil {
					clientConn.writeRealtimeError(bifrostErr)
					return true, nil
				}
			}
			if event.Delta != nil && provider.ShouldAccumulateRealtimeOutput(event.Type) {
				session.AppendRealtimeOutputText(event.Delta.Text)
				session.AppendRealtimeOutputText(event.Delta.Transcript)
			}
			// A commit starts an input unit only for transcription-only sessions.
			startsTurn := provider.ShouldStartRealtimeTurn(event) || (transcriptionSession && event.Type == schemas.RTEventInputAudioBufferCommitted)
			if startsTurn && session.PeekRealtimeTurnHooks() == nil {
				if bifrostErr := startRealtimeTurnHooks(h.client, bifrostCtx, session, provider, providerKey, model, &key, event); bifrostErr != nil {
					clientConn.writeRealtimeError(bifrostErr)
					return true, nil
				}
			}
		}
		if event != nil {
			if !provider.ShouldForwardRealtimeEvent(event) {
				return false, nil
			}
			terminalEventType := realtimeTurnFinalEvent(provider, transcriptionSession)
			if event.Type != terminalEventType && len(event.ExtraParams) > 0 {
				if interim, ok := provider.(schemas.RealtimeInterimUsageExtractor); ok {
					session.AddRealtimeInterimUsage(interim.ExtractRealtimeInterimUsage(event))
				}
			}
			if event.Type == terminalEventType {
				inputItemID, inputSummary, contentOverride := realtimeTurnCompletionContent(session, event, transcriptionSession)
				if inputSummary != "" {
					session.RecordRealtimeInput(inputItemID, inputSummary, string(message))
				}
				if bifrostErr := finalizeRealtimeTurnHooks(h.client, bifrostCtx, session, provider, providerKey, model, &key, message, contentOverride, terminalEventType, transcriptionSession); bifrostErr != nil {
					clientConn.writeRealtimeError(bifrostErr)
					return true, nil
				}
			} else if event.Error != nil {
				turnErr := newBifrostErrorFromRealtimeError(providerKey, model, message, event.Error)
				finalizeErr := finalizeRealtimeTurnHooksWithError(
					h.client,
					bifrostCtx,
					session,
					providerKey,
					model,
					&key,
					event.Type,
					message,
					turnErr,
				)
				if finalizeErr != nil {
					clientConn.writeRealtimeError(finalizeErr)
					return true, nil
				}
				// An error event does not necessarily end the provider session.
				// Forward it unchanged and let the upstream close frame decide.
			} else {
				recordRealtimeProviderInput(h.config, session, event, string(message))
			}
			if len(event.RawData) == 0 {
				message, err = provider.ToProviderRealtimeEvent(event)
				if err != nil {
					clientConn.writeRealtimeError(newRealtimeWireBifrostError(502, "server_error", "failed to encode translated realtime event"))
					return true, err
				}
			}
		}
	}

	if err := clientConn.WriteMessage(messageType, message); err != nil {
		finalizeRealtimeTurnHooksOnTransportError(
			h.client,
			bifrostCtx,
			session,
			providerKey,
			model,
			&key,
			499,
			"client_closed_request",
			"client realtime websocket disconnected before turn completed",
		)
		if isNormalWebSocketClosure(err) {
			return true, nil
		}
		return true, err
	}
	return false, nil
}

// resolveRealtimeTarget resolves explicit model or deployment selectors using the route default.
func resolveRealtimeTarget(_ *fasthttp.RequestCtx, _ *lib.Config, path, modelParam, deploymentParam string) (schemas.ModelProvider, string, error) {
	defaultProvider := realtimeDefaultProviderForPath(path)

	var rawParam string
	switch {
	case strings.TrimSpace(modelParam) != "":
		rawParam = strings.TrimSpace(modelParam)
	case strings.TrimSpace(deploymentParam) != "":
		rawParam = strings.TrimSpace(deploymentParam)
	default:
		return "", "", errRealtimeModelRequired
	}

	provider, model := schemas.ParseModelString(rawParam, defaultProvider)
	if strings.TrimSpace(model) == "" {
		return "", "", errRealtimeModelFormat
	}

	// Provider may be empty here when no path-default applies and the model has
	// no explicit prefix. The modelcatalogresolver PreRequestHook will fill it in
	// (or surface a clear error if no provider matches) — no inline lookup needed.
	return provider, model, nil
}

// realtimeDefaultProviderForPath supplies the provider an integration prefix stands for, and none for generic routes.
func realtimeDefaultProviderForPath(path string) schemas.ModelProvider {
	switch {
	case strings.HasPrefix(path, "/openai/"):
		return schemas.OpenAI
	case strings.HasPrefix(path, "/genai/") && strings.Contains(path, ".LlmBidiService/"):
		return schemas.Vertex
	case strings.HasPrefix(path, "/genai/"):
		return schemas.Gemini
	case strings.HasPrefix(path, "/elevenlabs/"):
		return schemas.Elevenlabs
	}
	return ""
}

// realtimeIntegrationType names the integration a session's route belongs to, which governance and logs record.
func realtimeIntegrationType(path string, native *nativeProtocol) string {
	switch {
	case strings.HasPrefix(path, "/openai"):
		return "openai"
	case native != nil:
		return native.integration
	}
	return ""
}

// realtimeIntegrationTypeForPath names the integration a realtime path belongs to, which the model catalog
// uses to prefer that integration's provider for a model named without one.
func realtimeIntegrationTypeForPath(path string) string {
	switch {
	case strings.HasPrefix(path, "/openai/"):
		return "openai"
	case strings.HasPrefix(path, "/azure/") || path == azureVoiceLiveRootPath:
		return "azure"
	}
	return ""
}

// isNormalWebSocketClosure recognizes protocol close codes that do not indicate relay failure.
func isNormalWebSocketClosure(err error) bool {
	return ws.IsCloseError(err, ws.CloseNormalClosure, ws.CloseGoingAway, ws.CloseNoStatusReceived)
}

// isRealtimeConnectorEnd reports a provider-owned transport ending its stream with no turn pending; it
// sends any failure in-band before it ends, so that end is not an interruption, but ending mid-turn is.
func isRealtimeConnectorEnd(provider schemas.RealtimeProvider, err error, turnPending bool) bool {
	_, isConnector := provider.(schemas.RealtimeConnector)
	return isConnector && !turnPending && (errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed))
}

// isExpectedRealtimeRelayShutdown ignores normal transport errors caused by paired connection teardown.
func isExpectedRealtimeRelayShutdown(err error) bool {
	if err == nil {
		return true
	}
	if isNormalWebSocketClosure(err) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	// Relay teardown closes the opposite socket after the first side exits, which can
	// surface as a plain network-close read error instead of a websocket close frame.
	return strings.Contains(err.Error(), "use of closed network connection")
}

// selectRealtimeRelayError prefers actionable errors over expected teardown errors.
func selectRealtimeRelayError(errs ...error) error {
	for _, err := range errs {
		if err != nil && !isExpectedRealtimeRelayShutdown(err) {
			return err
		}
	}
	return nil
}

var (
	errRealtimeModelRequired    = errorf("model or deployment query parameter is required for realtime websocket")
	errRealtimeModelFormat      = errorf("model query parameter must resolve to provider/model for realtime websocket")
	errRealtimeDeploymentFormat = errorf("deployment query parameter must resolve to provider/model for realtime websocket")
)

// nativeProtocol is a provider's own protocol that a client speaks on an integration route, which the gateway
// relays instead of translating. The route supplies it, so the shared code assumes nothing about which one.
type nativeProtocol struct {
	name        string // names the protocol in an error, such as "Gemini Live"
	integration string // the integration the route belongs to, which governance and logs record

	open       nativeOpener                                                  // names the upstream and the hooks from the client's URL; nil when the first frame addresses the model
	writeError func(c *realtimeClientConn, bifrostErr *schemas.BifrostError) // how the protocol's clients read a failure; Live's close with a code
}

// nativeOpener is how a route addressed by the client's own URL reaches the provider, which it asks for the upstream
// that URL names, on the key it selected, and for the hooks the connection's frames pass through.
type nativeOpener func(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, provider schemas.RealtimeProvider, key schemas.Key, rawQuery, model string) (*nativeUpstream, *schemas.BifrostError)

// nativeUpstream is where a native client's URL sends the connection, and the hooks its frames pass through.
type nativeUpstream struct {
	url      string
	headers  map[string]string
	protocol schemas.RealtimeProvider
}

type realtimeClientConn struct {
	conn      *ws.Conn
	writeMu   sync.Mutex
	closeOnce sync.Once
	done      chan struct{}
	native    *nativeProtocol // set when the client speaks the provider's own protocol, which reports every failure by closing
	// nativeQuery is the raw query of the URL a native client called, which a route addressed by it forwards.
	nativeQuery string

	// pingInterval is the heartbeat period. It is a field rather than a constant
	// so tests can drive the heartbeat without waiting out realtimeWSPingInterval.
	pingInterval time.Duration

	// heartbeatStarted guards heartbeatDone: waiting on it is only valid once the
	// heartbeat goroutine exists to close it.
	heartbeatStarted atomic.Bool
	heartbeatDone    chan struct{}
}

// newRealtimeClientConn initializes synchronized writes and heartbeat lifecycle state.
func newRealtimeClientConn(conn *ws.Conn) *realtimeClientConn {
	return &realtimeClientConn{
		conn:          conn,
		done:          make(chan struct{}),
		pingInterval:  realtimeWSPingInterval,
		heartbeatDone: make(chan struct{}),
	}
}

// ReadMessage refreshes the heartbeat deadline after a successful client read.
func (c *realtimeClientConn) ReadMessage() (messageType int, p []byte, err error) {
	messageType, p, err = c.conn.ReadMessage()
	if err == nil {
		c.refreshReadDeadline()
	}
	return messageType, p, err
}

// WriteMessage serializes writes with a bounded write deadline.
func (c *realtimeClientConn) WriteMessage(messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(realtimeWSWriteTimeout)); err != nil {
		return err
	}
	if err := c.conn.WriteMessage(messageType, data); err != nil {
		return err
	}
	return c.conn.SetWriteDeadline(time.Time{})
}

// startHeartbeat starts at most one ping loop for the client connection.
func (c *realtimeClientConn) startHeartbeat() {
	c.installPongHandler()
	c.refreshReadDeadline()

	if !c.heartbeatStarted.CompareAndSwap(false, true) {
		return
	}

	go func() {
		defer close(c.heartbeatDone)

		ticker := time.NewTicker(c.pingInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if err := c.writePing(); err != nil {
					_ = c.Close()
					return
				}
			case <-c.done:
				return
			}
		}
	}()
}

// stopHeartbeat signals the heartbeat goroutine and waits for it to exit.
//
// The wait is what makes it safe for the upgrade handler to return afterwards.
// fasthttp recycles the hijacked connection as soon as that handler returns,
// nilling the net.Conn underneath it, and a ping already inside WriteMessage
// would dereference it. Unlike the /ws broadcast path there is no recover here,
// so that panic would take the whole process down.
//
// A ping in flight can hold this up for at most realtimeWSPingWriteTimeout.
func (c *realtimeClientConn) stopHeartbeat() {
	c.closeDone()
	if c.heartbeatStarted.Load() {
		<-c.heartbeatDone
	}
}

// installPongHandler refreshes the read deadline when a client answers a heartbeat.
func (c *realtimeClientConn) installPongHandler() {
	c.conn.SetPongHandler(func(string) error {
		return c.refreshReadDeadline()
	})
}

// refreshReadDeadline bounds how long a silent client can retain its connection.
func (c *realtimeClientConn) refreshReadDeadline() error {
	return c.conn.SetReadDeadline(time.Now().Add(realtimeWSPongTimeout))
}

// writePing serializes bounded heartbeat writes with data writes.
func (c *realtimeClientConn) writePing() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(realtimeWSPingWriteTimeout)); err != nil {
		return err
	}
	if err := c.conn.WriteMessage(ws.PingMessage, nil); err != nil {
		return err
	}
	return c.conn.SetWriteDeadline(time.Time{})
}

// closeDone signals shutdown once across concurrent relay exits.
func (c *realtimeClientConn) closeDone() {
	c.closeOnce.Do(func() {
		close(c.done)
	})
}

// closing reports whether the session has begun tearing down its client side.
func (c *realtimeClientConn) closing() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// writeRealtimeError sends the canonical wire error without changing its status.
func (c *realtimeClientConn) writeRealtimeError(bifrostErr *schemas.BifrostError) {
	if c.native != nil {
		if c.native.writeError != nil {
			c.native.writeError(c, bifrostErr)
			return
		}
		c.writeNativeClose(bifrostErr)
		return
	}
	payload := newRealtimeTurnErrorEventPayload(bifrostErr)
	_ = c.WriteMessage(ws.TextMessage, payload)
}

// Close closes active realtime connections.
func (c *realtimeClientConn) Close() error {
	c.closeDone()
	return c.conn.Close()
}

// getSessionUpstream checks out the upstream WebSocket of a realtime, Live or speech session served
// by provider (the instance whose URL and headers the caller used). When that instance's config
// has a forward_headers list, the captured client headers it names are written to the handshake
// once, with the precedence of addForwardedSessionHeaders, and the connection is a fresh-only
// checkout: it never borrows an idle socket, so one caller's headers never reach another caller's
// session. Otherwise it is the pool's usual Get.
func getSessionUpstream(pool *bfws.Pool, client *bifrost.Bifrost, store lib.HandlerStore, provider any, ctx *schemas.BifrostContext, key bfws.PoolKey, providerHeaders map[string]string, proxyConfig *schemas.ProxyConfig) (*bfws.UpstreamConn, error) {
	headers := mapToHTTPHeader(providerHeaders)
	if ctx != nil {
		if matcher, fresh := sessionForwardMatcher(client, store, provider, key.Provider); fresh {
			// The selection is written into the handshake headers here and never stays on the
			// session context the relay lives on.
			addForwardedSessionHeaders(forwardSetupContext(ctx, matcher), headers)
			return pool.GetFresh(key, headers, proxyConfig)
		}
	}
	return pool.Get(key, headers, proxyConfig)
}

// sessionMatcher returns the forward_headers matcher for a setup request made by provider (a
// request the provider builds by hand: SDP exchange, Live WebRTC setup, client secrets, a
// connector's signed request). Setup requests share no connection, so only the matcher matters.
func sessionMatcher(client *bifrost.Bifrost, store lib.HandlerStore, provider any, providerKey schemas.ModelProvider) *schemas.ForwardHeaderMatcher {
	matcher, _ := sessionForwardMatcher(client, store, provider, providerKey)
	return matcher
}

// forwardSetupContext returns the context a session's setup request (handshake, SDP exchange,
// create call, signed connection) reads its forwarded headers from. With a matcher, the selection
// is made on a delivery scope of ctx, so ctx, which the session's relay turns derive from, never
// holds it; the scope reads every other value from ctx. A scope starts no watcher and shares ctx's
// cancellation, so there is nothing to release, and it must not be cancelled (that would end the
// session). With no matcher it returns ctx itself, which holds no selection. Setup only; O(C) for
// C candidates.
func forwardSetupContext(ctx *schemas.BifrostContext, matcher *schemas.ForwardHeaderMatcher) *schemas.BifrostContext {
	if matcher == nil {
		return ctx
	}
	setup := ctx.ForDelivery()
	setup.SelectForwardedHeaders(matcher)
	return setup
}

// sessionForwardMatcher returns the forward_headers matcher compiled for the provider instance a
// session already resolved, and whether the session must use a fresh-only upstream. The policy
// comes from the serving generation's own matcher, never from the store's capture union, which a
// reload rebuilds separately: while the union lags, a forwarding provider still dials fresh. When
// core has published a newer instance since (the config changed mid-session), it forwards nothing
// and dials fresh if either generation may carry a list (the new one has one, or the union still
// names one), so one generation's list never meets another's endpoint and nothing it dialed reaches
// the shared pool. One sync.Map load, plus one atomic load on a mid-session change; no lock.
func sessionForwardMatcher(client *bifrost.Bifrost, store lib.HandlerStore, provider any, providerKey schemas.ModelProvider) (*schemas.ForwardHeaderMatcher, bool) {
	if client == nil {
		return nil, false
	}
	current, matcher := client.GetProviderForSession(providerKey)
	if current != nil && any(current) == provider {
		return matcher, matcher != nil
	}
	return nil, matcher != nil || (store != nil && store.GetProviderForwardMatcher() != nil)
}

// mapToHTTPHeader converts provider headers for the upstream WebSocket dial.
func mapToHTTPHeader(headers map[string]string) http.Header {
	merged := http.Header{}
	for key, value := range headers {
		merged.Set(key, value)
	}
	return merged
}

// newRealtimeWireBifrostError constructs a realtime error with an explicit HTTP status.
func newRealtimeWireBifrostError(status int, code, message string) *schemas.BifrostError {
	errType := code
	return &schemas.BifrostError{
		StatusCode: &status,
		Type:       &errType,
		Error: &schemas.ErrorField{
			Type:    &errType,
			Code:    &errType,
			Message: message,
		},
	}
}

// applyRealtimeMiddlewareValues copies governance and routing values from the transport
// middleware BifrostContext (populated by HTTPTransportPreHook plugins) to the long-lived
// WebSocket session context. Without this, values set by the governance plugin during
// the HTTP upgrade (routing rule ID/name, VK ID/name, routing engines, routing engine
// logs, raw-storage overrides) would be lost because the WebSocket handler creates a
// fresh BifrostContext that outlives the fasthttp request.
//
// Values already explicitly set by createBifrostContextFromHeaders (VK, parent request ID,
// request headers, extra headers) are preserved — middleware values do not overwrite them
// since createBifrostContextFromHeaders runs first.
func extractRealtimeTokenFromAuth(setupHeaders *sessionHeaders) string {
	if setupHeaders == nil {
		return ""
	}
	if token := extractRealtimeBearerTokenFromHeader(setupHeaders.authorization); token != "" {
		return token
	}
	for _, token := range []string{setupHeaders.virtualKey, setupHeaders.apiKey, setupHeaders.googAPIKey} {
		if token = strings.TrimSpace(token); token != "" {
			return token
		}
	}
	return ""
}

// governanceVirtualKeyMetadataContextKey is the context key under which the governance plugin
// publishes the resolved virtual key's metadata (governance.VirtualKeyMetadataContextKey), which
// the logging plugin snapshots onto realtime log rows. Declared locally, like the logging plugin's
// copy, so it does not depend on a new core or governance release; the string must stay identical.
const governanceVirtualKeyMetadataContextKey schemas.BifrostContextKey = "bifrost-governance-virtual-key-metadata"

// realtimeMiddlewareKeys lists the BifrostContext keys that TransportInterceptorMiddleware
// copies from the governance plugin's context onto individual fasthttp UserValue slots.
// We snapshot exactly these keys before the WebSocket upgrade so the long-lived session
// has access to routing rule info, virtual key resolution, routing engine logs, etc.
var realtimeMiddlewareKeys = []any{
	schemas.BifrostContextKeyGovernanceVirtualKeyID,
	schemas.BifrostContextKeyGovernanceVirtualKeyName,
	governanceVirtualKeyMetadataContextKey,
	schemas.BifrostContextKeyGovernanceRoutingRuleID,
	schemas.BifrostContextKeyGovernanceRoutingRuleName,
	schemas.BifrostContextKeyGovernanceCustomerID,
	schemas.BifrostContextKeyGovernanceCustomerName,
	schemas.BifrostContextKeyGovernanceTeamID,
	schemas.BifrostContextKeyGovernanceTeamName,
	schemas.BifrostContextKeyGovernanceBusinessUnitID,
	schemas.BifrostContextKeyGovernanceBusinessUnitName,
	schemas.BifrostContextKeyGovernanceProjectID,
	schemas.BifrostContextKeyGovernanceProjectName,
	schemas.BifrostContextKeyGovernanceIncludeOnlyKeys,
	schemas.BifrostContextKeyGovernancePluginName,
	schemas.BifrostContextKeyRoutingEnginesUsed,
	schemas.BifrostContextKeyRoutingEngineLogs,
	schemas.BifrostContextKeyShouldStoreRawInLogs,
	schemas.BifrostContextKeyCaptureRawRequest,
	schemas.BifrostContextKeyCaptureRawResponse,
	schemas.BifrostContextKeyDropRawRequestFromClient,
	schemas.BifrostContextKeyDropRawResponseFromClient,
	schemas.BifrostContextKeyUserID,
	schemas.BifrostContextKeyUserName,
	schemas.BifrostContextKeyUserEmail,
	schemas.BifrostContextKeyAPIKeyID,
	schemas.BifrostContextKeyAPIKeyName,
	schemas.BifrostContextKeySelectedKeyID,
	schemas.BifrostContextKeySelectedKeyName,
	// NOTE: BifrostContextKeyTraceID (and its W3C export, BifrostContextKeyExportTraceID)
	// are intentionally NOT inherited here. The upgrade request's trace is already ended
	// by the time realtime turns run, so inheriting it would route each turn's log entry
	// into pendingLogsToInject under a dead trace ID whose Inject() never fires, dropping
	// the row. Each realtime turn mints its own trace in RunRealtimeTurnPreHooks instead.
	schemas.BifrostContextKeyTransportPluginLogs,
}

// snapshotRealtimeMiddlewareValues reads governance/routing values from the fasthttp
// context's UserValue store. TransportInterceptorMiddleware copies them there as
// individual key-value pairs (not inside a BifrostContext). Routing engine logs
// emitted by PreRequestHook (governance routing rules, LB, modelcatalogresolver)
// are surfaced through the same mechanism — the hooks write them onto preReqCtx
// and handleUpgrade mirrors that ctx's user values onto the fasthttp ctx before
// this function is called.
func snapshotRealtimeMiddlewareValuesWithContext(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) map[any]any {
	if bifrostCtx != nil {
		for key, value := range bifrostCtx.GetUserValues() {
			ctx.SetUserValue(key, value)
		}
	}
	return mergeRealtimeTurnValues(snapshotRealtimeMiddlewareValues(ctx), bifrostCtx)
}

// snapshotRealtimeMiddlewareValues retains transport middleware values for the upgraded session.
func snapshotRealtimeMiddlewareValues(ctx *fasthttp.RequestCtx) map[any]any {
	result := make(map[any]any)
	if values, ok := ctx.UserValue(realtimeTurnValuesContextKey{}).(map[any]any); ok {
		for key, value := range values {
			result[key] = value
		}
	}
	for _, key := range realtimeMiddlewareKeys {
		if value := ctx.UserValue(key); value != nil {
			result[key] = value
		}
	}
	if bifrostCtx, ok := ctx.UserValue(lib.FastHTTPUserValueBifrostContext).(*schemas.BifrostContext); ok {
		result = mergeRealtimeTurnValues(result, bifrostCtx)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// mergeRealtimeTurnValues adds plugin-opted metadata without carrying transport
// trace handles into a session. Auth-resolved values still win when applied.
func mergeRealtimeTurnValues(values map[any]any, ctx *schemas.BifrostContext) map[any]any {
	if ctx == nil {
		return values
	}
	if retained, ok := ctx.Value(realtimeTurnValuesContextKey{}).(map[any]any); ok {
		if values == nil && len(retained) > 0 {
			values = make(map[any]any, len(retained))
		}
		for key, value := range retained {
			values[key] = value
		}
	}
	if len(values) > 0 {
		// Later HTTP hook contexts may overwrite or clear a key opted in earlier.
		// Reconcile only retained keys so ordinary new values remain request-local.
		writes := ctx.GetUserValues()
		for key := range values {
			if value, ok := writes[key]; ok {
				values[key] = value
			}
		}
	}
	for key, value := range ctx.GetRealtimeTurnValues() {
		if key == schemas.BifrostContextKeyTraceID || key == schemas.BifrostContextKeyExportTraceID {
			continue
		}
		if values == nil {
			values = make(map[any]any)
		}
		values[key] = value
	}
	return values
}

// realtimeTurnValuesContextKey carries only opted-in metadata between HTTP middleware phases.
type realtimeTurnValuesContextKey struct{}

// retainRealtimeTurnValues snapshots opt-in metadata before the hook context is
// discarded. No context or request-owned resource is retained by this handoff.
func retainRealtimeTurnValues(ctx *fasthttp.RequestCtx, hookCtx *schemas.BifrostContext) {
	var values map[any]any
	if retained, ok := ctx.UserValue(realtimeTurnValuesContextKey{}).(map[any]any); ok {
		values = make(map[any]any, len(retained))
		for key, value := range retained {
			values[key] = value
		}
	}
	if values = mergeRealtimeTurnValues(values, hookCtx); len(values) > 0 {
		ctx.SetUserValue(realtimeTurnValuesContextKey{}, values)
	}
}

// applyRealtimeMiddlewareValues restores saved middleware values to the realtime session context.
func applyRealtimeMiddlewareValues(ctx *schemas.BifrostContext, middlewareValues map[any]any) {
	if ctx == nil || len(middlewareValues) == 0 {
		return
	}
	for key, value := range middlewareValues {
		if value == nil {
			continue
		}
		// Skip values already set by createBifrostContextFromHeaders to avoid overwriting
		// auth-resolved values with stale middleware copies.
		if existing := ctx.Value(key); existing != nil {
			continue
		}
		ctx.SetValue(key, value)
	}
}
