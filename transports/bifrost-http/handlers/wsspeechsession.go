package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/encoder"
	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

const (
	speechSessionConfigTimeout   = 15 * time.Second
	speechSessionIdleTimeout     = 5 * time.Minute
	speechSessionMaxMessageBytes = 1 << 20
	speechSessionMaxSetupFrames  = 128
)

const speechSessionAuthRefusalMessage = "authentication is required for speech sessions. Provide a virtual key (x-bf-vk or an sk-bf- bearer token)."

// speechSessionConfigKnownFields are the speech.config fields that are not provider extra params.
var speechSessionConfigKnownFields = func() map[string]bool {
	fields := maps.Clone(speechParamsKnownFields)
	fields["type"] = true
	return fields
}()

// WSSpeechSessionHandler serves incremental text-to-speech: the client streams text in over a WebSocket
// and the provider's audio streams back while the text is still being written.
type WSSpeechSessionHandler struct {
	client   *bifrost.Bifrost
	config   *lib.Config
	pool     *bfws.Pool
	sessions *bfws.SessionManager
}

// NewWSSpeechSessionHandler creates a new speech session WebSocket handler. client, config and
// pool are required.
func NewWSSpeechSessionHandler(client *bifrost.Bifrost, config *lib.Config, pool *bfws.Pool) (*WSSpeechSessionHandler, error) {
	if err := requireWSDependencies("ws speech session", client, config, pool); err != nil {
		return nil, err
	}
	return &WSSpeechSessionHandler{
		client:   client,
		config:   config,
		pool:     pool,
		sessions: bfws.NewSessionManager(config.WebSocketConfig.MaxConnections),
	}, nil
}

// RegisterRoutes registers the speech session endpoint.
func (h *WSSpeechSessionHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/v1/audio/speech/stream", lib.ChainMiddlewares(h.handleUpgrade, middlewares...))
	// An ElevenLabs client's text-to-dialogue socket, on the /elevenlabs base URL its SDK is given.
	r.GET(elevenlabsDialoguePath, lib.ChainMiddlewares(h.handleElevenlabsDialogueUpgrade, middlewares...))
}

// Close closes active speech sessions.
func (h *WSSpeechSessionHandler) Close() {
	if h == nil || h.sessions == nil {
		return
	}
	h.sessions.CloseAll()
}

// handleUpgrade refuses an anonymous caller with a plain 401 before anything is opened on the operator's key.
func (h *WSSpeechSessionHandler) handleUpgrade(ctx *fasthttp.RequestCtx) {
	path := string(ctx.Path())
	setupHeaders := captureSessionHeaders(ctx)
	preReqCtx, cancel := createBifrostContextFromHeaders(h.config, setupHeaders)
	preReqCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.SpeechStreamRequest)
	if h.config.ClientSettings().EnforceAuthOnInference && !governance.PresentedAnyCredential(preReqCtx) {
		cancel()
		SendBifrostError(ctx, newRealtimeWireBifrostError(401, "invalid_request_error", speechSessionAuthRefusalMessage))
		return
	}
	populateRealtimeRequestContext(ctx, preReqCtx)
	middlewareValues := snapshotRealtimeMiddlewareValues(ctx)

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
		defer cancel()
		h.serve(newRealtimeClientConn(conn), preReqCtx, setupHeaders, middlewareValues)
	})
	if err != nil {
		cancel()
		logger.Warn("websocket upgrade failed for %s: %v", path, err)
	}
}

// serve runs one speech session: config, admission, provider session, relay, settlement.
func (h *WSSpeechSessionHandler) serve(clientConn *realtimeClientConn, preReqCtx *schemas.BifrostContext, setupHeaders *sessionHeaders, middlewareValues map[any]any) {
	clientConn.startHeartbeat()
	defer clientConn.stopHeartbeat()

	frame, err := readSpeechSessionConfig(clientConn)
	if err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return
	}
	req, err := parseSpeechSessionConfig(frame)
	if err != nil {
		clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return
	}
	// The model arrives in-band, so the pre-request pipeline runs after the upgrade, still before a
	// session slot or a provider connection exists.
	provider, bifrostErr := h.resolveTarget(preReqCtx, req)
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

	ctx, cancel := createBifrostContextFromHeaders(h.config, setupHeaders)
	defer cancel()
	applyRealtimeMiddlewareValues(ctx, liveMiddlewareValues(middlewareValues, preReqCtx))
	lib.SettleIdentity(ctx)
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.SpeechStreamRequest)

	unit, bifrostErr := openSpeechSessionUnit(h.client, ctx, session.ID(), req)
	if bifrostErr != nil {
		clientConn.writeRealtimeError(bifrostErr)
		return
	}
	// Every exit from here on settles the session, a panic included.
	var (
		key     schemas.Key
		run     *speechSessionRun
		failure *schemas.BifrostError
	)
	defer func() { unit.settleRun(req, key, run, failure) }()
	key, err = h.client.SelectKeyForProviderRequestType(unit.ctx, schemas.SpeechStreamRequest, req.Provider, req.Model)
	if err != nil {
		failure = newRealtimeWireBifrostError(400, "invalid_request_error", err.Error())
		clientConn.writeRealtimeError(failure)
		return
	}
	// The provider receives the model the alias resolves to; the alias stays on the context for its overrides.
	sessionReq := *req
	if aliasConfig := key.Aliases.ResolveConfig(req.Model); aliasConfig != nil {
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: req.Model, Config: aliasConfig})
		sessionReq.Model = aliasConfig.ModelID
	}

	frames, stopReader := readSpeechSessionFrames(clientConn)
	defer stopReader()
	finishSetup := bufferSpeechSessionSetup(frames, cancel)
	speech, bifrostErr := provider.OpenSpeechSession(ctx, key, &sessionReq, sessionDialer(h.config, h.pool, req.Provider, key))
	pending, inputErr := finishSetup()
	if speech != nil {
		defer func() { _ = speech.Close() }()
	}
	if inputErr != nil {
		failure = inputErr
		clientConn.writeRealtimeError(failure)
		return
	}
	routing := schemas.BuildRoutingInfo(ctx, req.Provider, req.Model, key)
	failure = speechSessionOpenFailure(ctx, bifrostErr)
	if failure != nil {
		failure.ExtraFields.RequestType = schemas.SpeechStreamRequest
		failure.PopulateRoutingInfo(routing)
	}
	if ctx.Err() != nil {
		return // Settle any independent provider error without writing to a closed client.
	}
	if failure != nil {
		clientConn.writeRealtimeError(failure)
		return
	}

	format, sampleRate := speech.AudioFormat()
	run = &speechSessionRun{clientConn: clientConn, speech: speech, idleTimeout: speechSessionIdleTimeout, text: unit.text, routing: routing}
	created := &schemas.BifrostSpeechSessionEvent{
		Type:    schemas.SpeechSessionEventCreated,
		Session: &schemas.SpeechSessionInfo{ID: session.ID(), Model: string(req.Provider) + "/" + req.Model, ResponseFormat: format, SampleRate: sampleRate},
	}
	if err := run.write(created); err != nil {
		failure = speechSessionCreatedFailure(frames, err)
		return
	}

	logErr := runRealtimeRelays(clientConn.conn, func() error { return run.relayClient(pending, frames) }, run.relayEvents, func() {
		// The client side closes first, it marks the teardown, so the read this close ends is not reported as a provider failure.
		_ = clientConn.Close()
		_ = speech.Close()
	})
	if logErr != nil {
		logger.Warn("speech session %s ended with an error: %v", session.ID(), logErr)
	}
}

// resolveTarget runs the pre-request pipeline for the config's model, which may route it, and returns the
// provider that serves it. It sets the routed provider and model on req.
func (h *WSSpeechSessionHandler) resolveTarget(preReqCtx *schemas.BifrostContext, req *schemas.BifrostSpeechRequest) (schemas.SpeechSessionProvider, *schemas.BifrostError) {
	preReq := &schemas.BifrostRequest{RequestType: schemas.SpeechStreamRequest, SpeechRequest: req}
	h.client.RunPreRequestHooks(preReqCtx, preReq)
	if h.config.ClientSettings().EnforceAuthOnInference && !governance.PresentedCredentialResolved(preReqCtx) {
		return nil, newRealtimeWireBifrostError(401, "invalid_request_error", realtimeUnresolvedCredentialMessage)
	}
	providerKey, model, _ := preReq.GetRequestFields()
	if providerKey == "" || strings.TrimSpace(model) == "" {
		return nil, newRealtimeWireBifrostError(400, "invalid_request_error", fmt.Sprintf("no provider could be resolved for model %q (set as provider/model or configure the model catalog)", req.Model))
	}
	provider, ok := h.client.GetProviderByKey(providerKey).(schemas.SpeechSessionProvider)
	if !ok {
		return nil, newRealtimeWireBifrostError(400, "invalid_request_error", h.noIncrementalSpeechMessage(providerKey))
	}
	req.Provider, req.Model = providerKey, model
	return provider, nil
}

// noIncrementalSpeechMessage refuses a provider that takes no text incrementally and names the configured ones that do.
func (h *WSSpeechSessionHandler) noIncrementalSpeechMessage(providerKey schemas.ModelProvider) string {
	message := "provider does not support incremental speech: " + string(providerKey)
	configured, err := h.client.GetConfiguredProviders()
	if err != nil {
		return message
	}
	var capable []string
	for _, key := range configured {
		if _, ok := h.client.GetProviderByKey(key).(schemas.SpeechSessionProvider); ok {
			capable = append(capable, string(key))
		}
	}
	if len(capable) == 0 {
		return message
	}
	slices.Sort(capable)
	return message + "; it is available for " + strings.Join(capable, ", ")
}

// Settle an interrupted handshake as cancelled unless the provider failed independently.
func speechSessionOpenFailure(ctx context.Context, failure *schemas.BifrostError) *schemas.BifrostError {
	if err := ctx.Err(); err != nil && (failure == nil || (failure.Error != nil && errors.Is(failure.Error.Error, err))) {
		cancelled := newRealtimeWireBifrostError(499, schemas.RequestCancelled, schemas.ErrRequestCancelled)
		cancelled.Error.Error = err
		return cancelled
	}
	return failure
}

// sessionDialer opens a provider connection through the pool, which counts it and applies the provider's proxy.
func sessionDialer(cfg *lib.Config, pool *bfws.Pool, providerKey schemas.ModelProvider, key schemas.Key) schemas.SpeechSessionDialer {
	config := bfws.DialConfig{Network: &schemas.NetworkConfig{}, Logger: logger}
	if stored, ok := cfg.LiveStore.Collections.Providers.Get(string(providerKey)); ok {
		config.Proxy = stored.Config.ProxyConfig
		if stored.Config.NetworkConfig != nil {
			config.Network = stored.Config.NetworkConfig
		}
	}
	return func(ctx *schemas.BifrostContext, url string, headers map[string]string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
		upstream, err := pool.GetContext(ctx, bfws.PoolKey{Provider: providerKey, KeyID: key.ID, Endpoint: url}, mapToHTTPHeader(headers), config)
		if err != nil {
			// Only the status reaches the client; the URL and body stay in the server log.
			if ctx.Err() == nil {
				logger.Warn("session dial failed: %v", err)
			}
			failure := newRealtimeWireBifrostError(502, "server_error", "failed to open the session at the provider")
			if errors.Is(err, context.Canceled) {
				failure.Error.Error = context.Canceled
			}
			return nil, failure
		}
		return &speechSessionUpstream{UpstreamConn: upstream, pool: pool}, nil
	}
}

// speechSessionUpstream returns its connection to the pool's accounting when closed; a session's
// connection is never reused.
type speechSessionUpstream struct {
	*bfws.UpstreamConn
	pool *bfws.Pool
	once sync.Once
}

func (u *speechSessionUpstream) Close() error {
	u.once.Do(func() { u.pool.Discard(u.UpstreamConn) })
	return nil
}

// readSpeechSessionConfig reads the first frame, which must be speech.config.
func readSpeechSessionConfig(clientConn *realtimeClientConn) ([]byte, error) {
	clientConn.conn.SetReadLimit(speechSessionMaxMessageBytes)
	if err := clientConn.conn.SetReadDeadline(time.Now().Add(speechSessionConfigTimeout)); err != nil {
		return nil, err
	}
	defer clientConn.refreshReadDeadline()
	messageType, message, err := clientConn.conn.ReadMessage()
	if err != nil {
		return nil, fmt.Errorf("speech.config was not received: %w", err)
	}
	if messageType != ws.TextMessage {
		return nil, errors.New("speech sessions only accept text messages")
	}
	var event schemas.SpeechSessionClientEvent
	if err := sonic.Unmarshal(message, &event); err != nil || event.Type != schemas.SpeechSessionEventConfig {
		return nil, errors.New("the first event of a speech session must be speech.config")
	}
	return message, nil
}

// parseSpeechSessionConfig reads the fields of POST /v1/audio/speech, minus the input, from speech.config.
func parseSpeechSessionConfig(frame []byte) (*schemas.BifrostSpeechRequest, error) {
	var config SpeechRequest
	if err := sonic.Unmarshal(frame, &config); err != nil {
		return nil, errors.New("invalid speech.config payload")
	}
	provider, model := schemas.ParseModelString(config.Model, "")
	params := config.SpeechParameters
	if params == nil {
		params = &schemas.SpeechParameters{}
	}
	extraParams, err := extractExtraParams(frame, speechSessionConfigKnownFields)
	if err != nil {
		logger.Warn("Failed to extract extra params: %v", err)
	}
	params.ExtraParams = extraParams
	return &schemas.BifrostSpeechRequest{Provider: provider, Model: model, Input: &schemas.SpeechInput{}, Params: params}, nil
}

// speechSessionRun relays one open session between the client and its provider.
type speechSessionRun struct {
	clientConn  *realtimeClientConn
	speech      schemas.SpeechSession
	idleTimeout time.Duration      // how long the client may stay silent
	chars       atomic.Int64       // characters of text the client sent
	text        *speechSessionText // the text the client sent, for the session's log row
	routing     schemas.RoutingInfo
	terminal    sync.Once // Only one relay can finish the session or report a terminal error.
	failure     atomic.Pointer[schemas.BifrostError]
	payload     []byte // the encoded event being sent
}

// write sends one event to the client. One goroutine writes at a time, so the encode buffer is reused.
func (r *speechSessionRun) write(event *schemas.BifrostSpeechSessionEvent) error {
	r.payload = r.payload[:0]
	if err := encoder.EncodeInto(&r.payload, event, 0); err != nil {
		return err
	}
	return r.clientConn.WriteMessage(ws.TextMessage, r.payload)
}

// speechSessionFrame is one read of the client connection.
type speechSessionFrame struct {
	messageType int
	data        []byte
	err         error
}

// One reader owns the client connection from provider setup through the last relay event.
func readSpeechSessionFrames(client *realtimeClientConn) (<-chan speechSessionFrame, func()) {
	frames := make(chan speechSessionFrame, 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(frames)
		for {
			select {
			case <-stop:
				return
			default:
			}
			messageType, data, err := client.ReadMessage()
			select {
			case frames <- speechSessionFrame{messageType, data, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return frames, func() {
		close(stop)
		// fasthttp recycles the hijacked socket when serve returns. Interrupt and join its reader first.
		// An in-flight pong handler may refresh the deadline just after we set it.
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			_ = client.conn.SetReadDeadline(time.Now())
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}
}

// The setup reader may have handed off a terminal frame just as the open
// completed. A failed Created write means the relay will never consume it.
func speechSessionCreatedFailure(frames <-chan speechSessionFrame, writeErr error) *schemas.BifrostError {
	select {
	case frame := <-frames:
		if frame.err != nil && !isExpectedRealtimeRelayShutdown(frame.err) {
			return speechSessionReadError(frame.err)
		}
	default:
	}
	failure := newRealtimeWireBifrostError(500, "server_error", "failed to write speech.session.created")
	failure.Error.Error = writeErr
	return failure
}

func speechSessionReadError(err error) *schemas.BifrostError {
	failure := newRealtimeWireBifrostError(400, "invalid_request_error", "failed to read speech session input")
	failure.Error.Error = err
	return failure
}

// Buffer pipelined commands while the provider opens. A disconnect cancels the same context
// used by the dial. The caller takes ownership of the buffered commands when the open returns.
func bufferSpeechSessionSetup(frames <-chan speechSessionFrame, cancel context.CancelFunc) func() ([]speechSessionFrame, *schemas.BifrostError) {
	opened, done := make(chan struct{}), make(chan struct{})
	var pending []speechSessionFrame
	var failure *schemas.BifrostError
	go func() {
		defer close(done)
		totalBytes := 0
		for {
			select {
			case <-opened:
				return
			case frame, ok := <-frames:
				if !ok || frame.err != nil {
					if !isExpectedRealtimeRelayShutdown(frame.err) {
						failure = speechSessionReadError(frame.err)
					}
					cancel()
					return
				}
				totalBytes += len(frame.data)
				if len(pending) >= speechSessionMaxSetupFrames || totalBytes > speechSessionMaxMessageBytes {
					failure = newRealtimeWireBifrostError(400, "invalid_request_error", "too much input before speech.session.created")
					cancel()
					return
				}
				pending = append(pending, frame)
			}
		}
	}()
	return func() ([]speechSessionFrame, *schemas.BifrostError) {
		close(opened)
		<-done
		return pending, failure
	}
}

// relayClient applies the client's events to the provider session until the client leaves or stays silent
// for the idle timeout.
func (r *speechSessionRun) relayClient(pending []speechSessionFrame, frames <-chan speechSessionFrame) error {
	idle := time.NewTimer(r.idleTimeout)
	defer idle.Stop()
	for {
		var frame speechSessionFrame
		if len(pending) > 0 {
			frame, pending[0] = pending[0], speechSessionFrame{}
			pending = pending[1:]
		} else {
			select {
			case f, ok := <-frames:
				if !ok {
					return nil
				}
				frame = f
			case <-idle.C:
				r.fail(newRealtimeWireBifrostError(408, "timeout_error", "the speech session was idle for too long"))
				return nil
			}
		}
		messageType, message, err := frame.messageType, frame.data, frame.err
		if err != nil {
			if isExpectedRealtimeRelayShutdown(err) || r.clientConn.closing() {
				return nil
			}
			// The socket is gone, but settlement still needs the read failure.
			r.terminal.Do(func() { r.failure.Store(speechSessionReadError(err)) })
			return err
		}
		idle.Reset(r.idleTimeout)
		if messageType != ws.TextMessage {
			r.clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "speech sessions only accept text messages"))
			continue
		}
		var event schemas.SpeechSessionClientEvent
		if err := sonic.Unmarshal(message, &event); err != nil {
			r.clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", "failed to parse the event JSON"))
			continue
		}
		switch event.Type {
		case schemas.SpeechSessionEventText:
			// Providers without an upstream meter bill the text the session accepted.
			if err = r.speech.SendText(event.Text); err == nil {
				r.chars.Add(int64(utf8.RuneCountInString(event.Text)))
				r.text.add(event.Text)
			}
		case schemas.SpeechSessionEventFlush:
			err = r.speech.Flush()
		case schemas.SpeechSessionEventEnd:
			err = r.speech.End()
		case schemas.SpeechSessionEventCancel:
			err = r.speech.Cancel()
		default:
			err = fmt.Errorf("unsupported event type %q", event.Type)
		}
		if err != nil {
			r.clientConn.writeRealtimeError(newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		}
	}
}

// fail records and sends the first terminal error. A provider can retain its error after Close.
func (r *speechSessionRun) fail(err *schemas.BifrostError) {
	failure := *err
	failure.ExtraFields.RequestType = schemas.SpeechStreamRequest
	failure.PopulateRoutingInfo(r.routing)
	r.terminal.Do(func() {
		r.failure.Store(&failure)
		r.clientConn.writeRealtimeError(&failure)
	})
}

func (r *speechSessionRun) billedCharacters() int {
	if meter, ok := r.speech.(schemas.SpeechSessionInputMeter); ok {
		return meter.SubmittedCharacters()
	}
	return int(r.chars.Load())
}

// relayEvents forwards the provider session's events to the client until the session is over: its
// last event, speech.audio.done, carries the characters sent, and its events closing ends it too.
func (r *speechSessionRun) relayEvents() error {
	for event := range r.speech.Events() {
		if event.Type == schemas.SpeechSessionEventAudioDone {
			if event.Usage == nil {
				event.Usage = &schemas.SpeechUsage{}
			}
			event.Usage.InputChars = r.billedCharacters()
			var err error
			r.terminal.Do(func() {
				err = r.write(event)
				if err != nil {
					failure := newRealtimeWireBifrostError(500, "server_error", "failed to write speech.audio.done")
					failure.Error.Error = err
					r.failure.Store(failure)
				}
			})
			return err
		}
		if err := r.write(event); err != nil {
			return err
		}
	}
	if err := r.speech.Err(); err != nil {
		r.fail(err)
	}
	return nil
}

// speechSessionTextBytes bounds the text a session's log row keeps, since a session stays open as long as its client likes.
const speechSessionTextBytes = 1 << 20

// speechSessionText is the text the client sent in a session, which its log row keeps as its input. The client's relay
// is the only writer, and settling reads it after the relays have ended. A nil one keeps nothing.
type speechSessionText struct {
	text  []byte
	limit int
}

func newSpeechSessionText() *speechSessionText {
	return &speechSessionText{limit: speechSessionTextBytes}
}

// add keeps the text of one of the client's events, up to the bound and never part of a character.
func (t *speechSessionText) add(text string) {
	if t == nil {
		return
	}
	room := t.limit - len(t.text)
	if len(text) > room {
		text = text[:max(room, 0)]
		for len(text) > 0 {
			if r, size := utf8.DecodeLastRuneInString(text); r != utf8.RuneError || size != 1 {
				break
			}
			text = text[:len(text)-1]
		}
	}
	t.text = append(t.text, text...)
}

// String is the text kept.
func (t *speechSessionText) String() string {
	if t == nil {
		return ""
	}
	return string(t.text)
}

// speechSessionUnit is the session admitted as one request through the plugin pipeline: its
// pre-hooks have run, and settling runs the post-hooks that bill and log it.
type speechSessionUnit struct {
	ctx       *schemas.BifrostContext
	baseCtx   *schemas.BifrostContext
	hooks     *bifrost.RealtimeTurnHooks
	sessionID string
	requestID string
	traceID   string
	startedAt time.Time
	preValues map[any]any
	text      *speechSessionText
}

// openSpeechSessionUnit runs the plugin pre-hooks for the session. Governance admits it here: provider and
// model access, budgets and rate limits are checked once, when the session opens.
func openSpeechSessionUnit(client *bifrost.Bifrost, baseCtx *schemas.BifrostContext, sessionID string, req *schemas.BifrostSpeechRequest) (*speechSessionUnit, *schemas.BifrostError) {
	unit := &speechSessionUnit{baseCtx: baseCtx, sessionID: sessionID, requestID: sessionID, startedAt: time.Now(), text: newSpeechSessionText()}
	unit.ctx = unit.newContext()
	setRealtimeTurnStreamContext(unit.ctx, unit.startedAt, false)
	hooks, bifrostErr := client.RunRealtimeTurnPreHooks(unit.ctx, &schemas.BifrostRequest{RequestType: schemas.SpeechStreamRequest, SpeechRequest: req})
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	unit.hooks = hooks
	unit.traceID, _ = unit.ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	unit.preValues = unit.ctx.GetUserValues()
	return unit, nil
}

// newContext builds the context the session's hooks run under: the session's identity and grant, its own
// request id and trace, grouped under the session id.
func (u *speechSessionUnit) newContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for ctxKey, value := range u.baseCtx.GetUserValues() {
		// The unit mints its own trace; a session-level trace would strand its log entry.
		if value == nil || ctxKey == schemas.BifrostContextKeyTraceID || ctxKey == schemas.BifrostContextKeyExportTraceID {
			continue
		}
		ctx.SetValue(ctxKey, value)
	}
	if g := u.baseCtx.Grant(); g != nil {
		ctx.SetGrant(g)
	}
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.SpeechStreamRequest)
	ctx.SetValue(schemas.BifrostContextKeySpeechSession, true)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, u.requestID)
	parentID := u.sessionID
	if external, ok := u.baseCtx.Value(schemas.BifrostContextKeyParentRequestID).(string); ok && strings.TrimSpace(external) != "" {
		parentID = strings.TrimSpace(external)
	}
	ctx.SetValue(schemas.BifrostContextKeyParentRequestID, parentID)
	return ctx
}

// settleRun accounts for a provider's submitted text, including when a session fails.
func (u *speechSessionUnit) settleRun(req *schemas.BifrostSpeechRequest, key schemas.Key, run *speechSessionRun, failure *schemas.BifrostError) {
	chars := 0
	if run != nil {
		chars = run.billedCharacters()
		if failure == nil {
			failure = run.failure.Load()
		}
	}
	u.settle(req, key, chars, failure)
}

// settle runs the post-hooks. Whatever ended the session, the characters the client sent are billed:
// the provider spoke them, or was asked to. bifrostErr is set when the provider failed the session.
func (u *speechSessionUnit) settle(req *schemas.BifrostSpeechRequest, key schemas.Key, chars int, bifrostErr *schemas.BifrostError) {
	defer func() {
		if u.hooks.Cleanup != nil {
			u.hooks.Cleanup()
		}
	}()
	var resp *schemas.BifrostResponse
	if bifrostErr == nil || chars > 0 {
		resp = &schemas.BifrostResponse{SpeechStreamResponse: &schemas.BifrostSpeechStreamResponse{
			Type:         schemas.SpeechStreamResponseTypeDone,
			Usage:        &schemas.SpeechUsage{InputChars: chars},
			SessionInput: u.text.String(),
			ExtraFields:  schemas.BifrostResponseExtraFields{Latency: time.Since(u.startedAt).Milliseconds()},
		}}
	}
	if bifrostErr != nil {
		// The post-hooks annotate the error they settle; the client's copy stays as it was sent.
		postErr := *bifrostErr
		bifrostErr = &postErr
	}

	postCtx := u.newContext()
	applyRealtimeTurnContextValues(postCtx, u.preValues)
	if strings.TrimSpace(key.ID) != "" {
		postCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, key.ID)
	}
	if strings.TrimSpace(key.Name) != "" {
		postCtx.SetValue(schemas.BifrostContextKeySelectedKeyName, key.Name)
	}
	restoreRealtimeTurnTraceContext(postCtx, u.traceID, u.preValues)
	if config := key.Aliases.ResolveConfig(req.Model); config != nil {
		postCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: req.Model, Config: config})
	} else {
		postCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
	}
	routingInfo := schemas.BuildRoutingInfo(postCtx, req.Provider, req.Model, key)
	resp.PopulateRoutingInfo(routingInfo)
	bifrostErr.PopulateRoutingInfo(routingInfo)
	setRealtimeTurnStreamContext(postCtx, u.startedAt, true)
	if _, hookErr := u.hooks.PostHookRunner(postCtx, resp, bifrostErr); hookErr != nil && hookErr.Error != nil {
		logger.Warn("speech session %s post-hook returned an error: %s", u.sessionID, hookErr.Error.Message)
	}
	completeRealtimeTurnTrace(postCtx)
}
