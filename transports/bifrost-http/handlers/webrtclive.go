package handlers

import (
	"context"
	"strconv"
	"strings"

	"github.com/fasthttp/router"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/pion/webrtc/v4"
	"github.com/valyala/fasthttp"
)

const (
	// liveWebRTCDataChannelLabel is the data channel GPT Live carries its JSON events on.
	liveWebRTCDataChannelLabel = "oai-events"
	// liveWebRTCMinimumSeconds is what OpenAI bills a WebRTC session when it is created, credited
	// against its running time.
	liveWebRTCMinimumSeconds = 15.0
)

// WebRTCLiveHandler creates GPT Live WebRTC sessions and relays them. Bifrost terminates WebRTC on
// both sides, so every data-channel event passes the same checks and metering as the WebSocket.
type WebRTCLiveHandler struct {
	webrtcRelayRegistry
	gateway *liveGateway
	network *WebRTCNetwork
	tickets *livestore.Table[string, *liveConnectionTicket]
}

// NewWebRTCLiveHandler creates a new GPT Live WebRTC handler. client and config are required.
func NewWebRTCLiveHandler(client *bifrost.Bifrost, config *lib.Config, network *WebRTCNetwork) (*WebRTCLiveHandler, error) {
	if client == nil {
		return nil, MissingDependency("webrtc live", "client")
	}
	if config == nil {
		return nil, MissingDependency("webrtc live", "config")
	}
	if config.LiveStore == nil {
		return nil, MissingDependency("webrtc live", "config.LiveStore")
	}
	tickets, err := newLiveTicketTable(config.LiveStore)
	if err != nil {
		return nil, err
	}
	h := &WebRTCLiveHandler{gateway: &liveGateway{client: client, config: config, handlerStore: config}, network: network, tickets: tickets}
	h.watchTicketEviction()
	return h, nil
}

// Caller-keyed: removing a virtual key evicts its waiting and retired tickets.
// 中文：虚拟密钥撤销时，同步撤销尚未启用以及已失效的连接票据。
func newLiveTicketTable(live *livestore.Store) (*livestore.Table[string, *liveConnectionTicket], error) {
	return live.NewTable[string, *liveConnectionTicket](context.Background(), "live-webrtc-tickets",
		livestore.HoldsHandles(), livestore.WithTTL(liveTicketRefreshGrace),
		livestore.WithLabels(func(_ string, ticket *liveConnectionTicket) []string {
			if ticket.owner == "" {
				return nil
			}
			return []string{registry.CallerLabel(schemas.MCPAuthModeVK, ticket.owner)}
		}))
}

func (h *WebRTCLiveHandler) watchTicketEviction() {
	h.tickets.OnDelete(func(id string, _ int64) {
		// Only a waiting ticket has an entry in the relay registry under this key.
		// 中文：仅等待启动的连接以票据 ID 登记；已启动的会话仍由原有生命周期管理。
		h.mu.Lock()
		relay := h.relays["ticket:"+id]
		h.mu.Unlock()
		if relay != nil {
			go relay.close()
		}
	})
}

// RegisterRoutes registers session create at the base path and the OpenAI integration paths. The
// WebSocket handler serves GET on the same paths.
func (h *WebRTCLiveHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handler := lib.ChainMiddlewares(h.handleCreate, middlewares...)
	r.POST("/v1/live/sessions", handler)
	for _, path := range integrations.OpenAILivePaths("/openai") {
		r.POST(path, handler)
	}
	ticket := lib.ChainMiddlewares(h.handleConnection, middlewares...)
	for _, prefix := range []string{"/v1", "/openai/v1", "/openai"} {
		r.POST(prefix+"/live/connections", ticket)
		r.POST(prefix+"/live/connections/{connection_id}", ticket)
	}
	r.POST("/v1/live/sessions/{session_id}/fork", handler)
	for _, path := range integrations.OpenAILiveSessionPaths("/openai", "fork") {
		r.POST(path, handler)
	}
}

func (h *WebRTCLiveHandler) Close() {
	if h == nil {
		return
	}
	h.closeAll()
	if h.tickets != nil {
		_ = h.gateway.config.LiveStore.DropTable(context.Background(), h.tickets.Name())
	}
}

// liveCreateRequest is the WebRTC create body. It is relayed as sent, apart from model names and
// the SDP offer, which Bifrost replaces with its own.
type liveCreateRequest struct {
	Transport *schemas.LiveTransport `json:"transport"`
}

func (h *WebRTCLiveHandler) handleCreate(ctx *fasthttp.RequestCtx) {
	path := string(ctx.Path())
	isFork := strings.HasSuffix(path, "/fork")
	body := append([]byte(nil), ctx.PostBody()...)
	var create liveCreateRequest
	if err := schemas.Unmarshal(body, &create); err != nil {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", "the request body must be JSON with session and transport"))
		return
	}
	if create.Transport == nil || create.Transport.Type != "webrtc" || strings.TrimSpace(create.Transport.SDP) == "" {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", `transport must be {"type": "webrtc", "sdp": "<SDP offer>"}`))
		return
	}
	session, err := liveStartRouting(body)
	if err != nil {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", err.Error()))
		return
	}
	if !isFork && (session == nil || strings.TrimSpace(session.Model) == "") {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", "session.model is required"))
		return
	}
	dcid, bifrostErr := liveDataChannelID(body)
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	clientEvents, bifrostErr := liveWebRTCClientEvents(body)
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}

	req, ok := h.gateway.prepareRequest(ctx)
	if !ok {
		return
	}
	defer req.cancel()
	var target liveTarget
	if isFork {
		if !h.gateway.resolveSession(ctx, req) {
			return
		}
		target, bifrostErr = h.gateway.resolveForkTarget(req, body, session)
	} else {
		target, bifrostErr = h.gateway.resolveTarget(req.preReqCtx, path, session)
	}
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	sessionID := uuid.NewString()
	admission, bifrostErr := h.gateway.admit(req.setupHeaders, req.preReqCtx, req.middlewareValues, path, target, sessionID)
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	admission.meter.setTransport("webrtc")
	if isFork {
		body, err = rewriteLiveForkModels(body, session, admission)
	} else {
		body, err = rewriteLiveModels(body, session, admission.key, target.voiceModel, target.backendModel)
	}
	if err != nil {
		bifrostErr := newRealtimeWireBifrostError(500, "server_error", "failed to prepare the session: "+err.Error())
		admission.meter.abort(bifrostErr)
		admission.cancel()
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}

	messages := &liveWebRTCMessages{clientEvents: clientEvents}
	messages.liveSessionController = admission.controller(h.gateway, messages)
	messages.storeHistory = providerUtils.GetJSONField(body, "session.store").Bool() || isFork && !providerUtils.JSONFieldExists(body, "session.store")
	var created *schemas.LiveCreateResponse
	browserAnswer, bifrostErr := establishWebRTCRelay(webrtcRelaySetup{
		network:          h.network,
		requestType:      schemas.LiveRequest,
		handler:          messages,
		dataChannelLabel: liveWebRTCDataChannelLabel,
		browserOffer:     create.Transport.SDP,
		selectVideoCodec: selectLiveVideoCodec,
		videoInputError:  liveVideoInputError(admission.key.Aliases.Resolve(target.voiceModel)),
		dataChannelID:    dcid,
		handshakeCtx:     admission.ctx,
		exchangeSDP: func(upstreamOffer string) (string, *schemas.BifrostError) {
			created, messages.serverEvents, bifrostErr = createLiveWebRTCSession(admission, body, upstreamOffer, req.sessionID)
			if bifrostErr != nil {
				return "", bifrostErr
			}
			return created.Transport.SDP, nil
		},
		onCreate: func(relay *webrtcRelay) {
			messages.relay = relay
			h.registerRelay(sessionID, relay)
		},
		onClose: func() { h.unregisterRelay(sessionID) },
		cancel:  admission.cancel,
	})
	if bifrostErr != nil {
		// A relay that failed before it existed has not billed or released its admission yet.
		admission.meter.abort(bifrostErr)
		admission.cancel()
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	go messages.watchStale()

	response, err := liveWebRTCClientAnswer(created, messages.serverEvents, browserAnswer)
	if err != nil {
		messages.relay.close()
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(500, "server_error", "failed to encode the session response"))
		return
	}
	ctx.SetStatusCode(fasthttp.StatusCreated)
	ctx.SetContentType("application/json")
	ctx.SetBody(response)
}

// liveWebRTCClientAnswer keeps all provider response fields, replacing only the answer SDP
// that belongs to the downstream peer (and the original event policy when widened internally).
// 中文：成功响应同样保留原始 JSON，除下游 SDP 和内部临时扩展过的权限外不重新组装。
func liveWebRTCClientAnswer(created *schemas.LiveCreateResponse, filter *liveWebRTCEventFilter, answer string) ([]byte, error) {
	if len(created.RawResponse) == 0 {
		if created.ID != "" {
			return schemas.Marshal(schemas.LiveCreateResponse{ID: created.ID, ExpiresAt: created.ExpiresAt, Transport: &schemas.LiveTransport{Type: "webrtc", SDP: answer}})
		}
		return schemas.Marshal(schemas.LiveCreateResponse{
			Session:   &schemas.LiveSession{ID: created.Session.ID},
			Transport: &schemas.LiveTransport{Type: "webrtc", SDP: answer},
		})
	}
	sdp, err := schemas.Marshal(answer)
	if err != nil {
		return nil, err
	}
	raw, err := providerUtils.SetRawJSONField(created.RawResponse, "transport.sdp", sdp)
	if err != nil {
		return nil, err
	}
	if filter != nil && providerUtils.JSONFieldExists(raw, liveServerEventsPath) {
		return providerUtils.SetRawJSONField(raw, liveServerEventsPath, filter.original)
	}
	return raw, nil
}

// sendLiveHTTPError preserves an actual upstream HTTP failure. Admission, SDP and
// network errors without an HTTP response still use Bifrost's normal error writer.
// 中文：上游真的返回了 HTTP 响应时，保留状态码和响应体；本地错误继续走原有安全错误处理。
func sendLiveHTTPError(ctx *fasthttp.RequestCtx, bifrostErr *schemas.BifrostError) {
	if bifrostErr == nil || bifrostErr.LiveHTTPResponse == nil {
		ctx.Response.Header.Set(lib.HeaderBifrostErrorSource, "gateway")
		SendBifrostError(ctx, bifrostErr)
		return
	}
	lib.StampRootSpanError(ctx, bifrostErr)
	lib.ApplyBifrostErrorResponseHeaders(ctx, nil, bifrostErr.ExtraFields)
	response := bifrostErr.LiveHTTPResponse
	ctx.SetStatusCode(response.StatusCode)
	for name, value := range response.Headers {
		ctx.Response.Header.Set(name, value)
	}
	ctx.Response.Header.Set(lib.HeaderBifrostErrorSource, "upstream")
	// A provider might return HTML rather than JSON; never grant it active content rights.
	// 中文：上游可能返回 HTML，防止浏览器在网关域名下执行其内容。
	ctx.Response.Header.Set("X-Content-Type-Options", "nosniff")
	ctx.Response.Header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if response.Truncated {
		ctx.Response.Header.Del("Content-Encoding")
		ctx.Response.Header.Set("X-Bifrost-Upstream-Body-Truncated", "true")
		ctx.SetContentType("application/json")
		ctx.SetBody(liveHandshakeEvent(bifrostErr))
		return
	}
	ctx.SetBody(response.Body)
}

// createLiveWebRTCSession creates the session at the provider with Bifrost's own SDP offer, since
// Bifrost, not the browser, is the provider's WebRTC peer. The returned filter preserves the
// browser's permissions after the controller has processed the gateway's required events.
func createLiveWebRTCSession(admission *liveAdmission, body []byte, upstreamOffer string, source ...string) (*schemas.LiveCreateResponse, *liveWebRTCEventFilter, *schemas.BifrostError) {
	upstreamBody, filter, bifrostErr := liveWebRTCUpstreamOffer(body, upstreamOffer)
	if bifrostErr != nil {
		return nil, nil, bifrostErr
	}
	var created *schemas.LiveCreateResponse
	if len(source) > 0 && source[0] != "" {
		provider, ok := admission.provider.(schemas.LiveWebRTCControlProvider)
		if !ok {
			return nil, nil, newRealtimeWireBifrostError(400, "invalid_request_error", "provider does not support Live session forks")
		}
		created, bifrostErr = provider.ForkLiveWebRTCSession(admission.ctx, admission.key, source[0], upstreamBody)
	} else {
		created, bifrostErr = admission.provider.CreateLiveWebRTCSession(admission.ctx, admission.key, upstreamBody)
	}
	if bifrostErr != nil {
		return nil, nil, bifrostErr
	}
	if providerUtils.GetJSONField(body, "session.wake_policy.type").Str != "speech" {
		admission.meter.setMinimumSeconds(liveWebRTCMinimumSeconds)
	}
	if err := admission.meter.setProviderSessionID(created.Session.ID); err != nil {
		// The session exists at the provider and has incurred its minimum, but its id is never
		// answered: without an owner on record it would be reachable to every key on the provider.
		return nil, nil, liveSessionBindError(err)
	}
	// The session exists and has incurred its minimum even when its answer is unusable.
	if created.Transport == nil || created.Transport.SDP == "" {
		return nil, nil, newRealtimeWireBifrostError(502, "upstream_connection_error", "live session create response has no SDP answer")
	}
	return created, filter, nil
}

// liveWebRTCUpstreamOffer replaces only Bifrost-owned signaling and internal event permissions.
func liveWebRTCUpstreamOffer(body []byte, upstreamOffer string) ([]byte, *liveWebRTCEventFilter, *schemas.BifrostError) {
	upstreamBody, filter, bifrostErr := prepareLiveWebRTCEvents(body)
	if bifrostErr != nil {
		return nil, nil, bifrostErr
	}
	offer, err := schemas.Marshal(upstreamOffer)
	if err != nil {
		return nil, nil, newRealtimeWireBifrostError(500, "server_error", "failed to encode the SDP offer")
	}
	upstreamBody, err = providerUtils.SetRawJSONField(upstreamBody, "transport.sdp", offer)
	if err != nil {
		return nil, nil, newRealtimeWireBifrostError(500, "server_error", "failed to prepare the session: "+err.Error())
	}
	return upstreamBody, filter, nil
}

// liveWebRTCMessages carries a live session's data channel through the session controller.
// Audio and video travel on their media tracks and never reach it.
type liveWebRTCMessages struct {
	*liveSessionController
	relay        *webrtcRelay
	serverEvents *liveWebRTCEventFilter
	clientEvents *liveClientEventFilter
	ticket       *liveConnectionTicket
}

func (m *liveWebRTCMessages) sendUpstream(message []byte) error {
	m.relay.sendUpstream(message, true)
	return nil
}

func (m *liveWebRTCMessages) sendClient(message []byte) error {
	message, err := m.serverEvents.clientMessage(message)
	if err != nil || message == nil {
		return err
	}
	m.relay.sendDownstream(message, true)
	return nil
}

func (m *liveWebRTCMessages) abandonUpstream() {
	m.relay.close()
}

func (m *liveWebRTCMessages) fromBrowser(r *webrtcRelay, msg webrtc.DataChannelMessage) {
	if m.ticket != nil {
		m.ticket.mu.Lock()
		defer m.ticket.mu.Unlock()
		if !m.ticket.active {
			return
		}
	}
	if refusal := m.clientEvents.refusal(msg.Data); refusal != nil {
		m.forwardToClient(refusal)
		return
	}
	if forward, ok := m.fromClient(msg.Data); ok {
		r.sendUpstream(forward, msg.IsString)
	}
}

func (m *liveWebRTCMessages) fromProvider(r *webrtcRelay, msg webrtc.DataChannelMessage) {
	if m.ticket != nil {
		m.ticket.mu.Lock()
		defer m.ticket.mu.Unlock()
		if !m.ticket.active {
			return
		}
	}
	sessionClosed := m.fromUpstream(msg.Data)
	m.forwardToClient(msg.Data)
	if sessionClosed {
		// The relay drains browser output before closing the data channel.
		go r.close()
	}
}

// browserGone closes the session upstream and keeps the relay until session.closed, so the
// final usage is still billed.
func (m *liveWebRTCMessages) browserGone(relay *webrtcRelay) {
	if m.ticket != nil {
		m.ticket.mu.Lock()
		defer m.ticket.mu.Unlock()
		if !m.ticket.active {
			go relay.close()
			return
		}
	}
	m.clientLeft()
}

// closed bills what OpenAI last reported when the relay ends before session.closed.
func (m *liveWebRTCMessages) closed() {
	if m.ticket != nil {
		m.ticket.mu.Lock()
		defer m.ticket.mu.Unlock()
		m.ticket.closePending()
		if !m.ticket.active {
			return
		}
	}
	// A relay closed during setup never ran a session: establishment then fails and the create
	// handler aborts the meter with the failure, instead of finish billing a minimum as a success.
	if m.relay.closedDuringSetup() {
		return
	}
	m.upstreamEndedEarly(m.relay.failureReason())
}

// liveVideoInputError rejects video only for known audio-only Live models. Keep unknown model
// IDs open to normal negotiation and upstream validation; do not invent a version allowlist.
// 中文：仅判断已知不支持视频的旧模型，未知版本由实际 SDP 协商及上游验证决定。
func liveVideoInputError(model string) *schemas.BifrostError {
	switch model {
	case "gpt-live-1", "gpt-live-1.1":
		return newRealtimeWireBifrostError(400, "invalid_request_error", "the requested live model does not support video input")
	default:
		return nil
	}
}

// liveDataChannelID reads the optional WARP signaling field. Both peer connections must create
// their own negotiated channel with this ID; forwarding the field without doing so breaks SCTP.
// 中文：dcid 必须与两段连接实际建立的预协商通道一致，不能只透传字段而仍使用带内协商。
func liveDataChannelID(body []byte) (*uint16, *schemas.BifrostError) {
	value := providerUtils.GetJSONField(body, "transport.dcid")
	if !value.Exists() {
		return nil, nil
	}
	id, err := strconv.ParseUint(value.Raw, 10, 16)
	if err != nil || id > 65534 {
		return nil, newRealtimeWireBifrostError(400, "invalid_request_error", "transport.dcid must be an integer between 0 and 65534")
	}
	return new(uint16(id)), nil
}

// selectLiveVideoCodec expresses the Live API's input codec policy, separately from the relay.
// Select a H.264 format negotiated by Pion, preferring the common Constrained Baseline
// packetization-mode=1. The relay offers the selected format unchanged to the provider.
// 中文：从 Pion 已协商的 H.264 能力中优先选择浏览器常用格式；其他已协商格式也可尝试，
// 但上游必须接受同一格式，绝不在 VPS 上转码。
func selectLiveVideoCodec(codecs []webrtc.RTPCodecParameters) (webrtc.RTPCodecParameters, bool) {
	var fallback *webrtc.RTPCodecParameters
	for _, codec := range codecs {
		mode, profile, ok := liveH264Format(codec)
		if !ok {
			continue
		}
		if mode == "1" && profile == "42e01f" {
			return codec, true
		}
		if fallback == nil {
			fallback = new(codec)
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return webrtc.RTPCodecParameters{}, false
}
