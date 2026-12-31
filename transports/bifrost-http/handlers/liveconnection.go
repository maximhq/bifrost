package handlers

import (
	"crypto/sha256"
	"sync"
	"time"

	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/pion/webrtc/v4"
	"github.com/valyala/fasthttp"
)

// Retain only the original route briefly after a ticket is used or expires so OpenAI can
// return a replacement (201) on refresh. The closed peer and session context are not retained.
const liveTicketRefreshGrace = 30 * time.Minute

// liveConnectionTicket owns a waiting relay until the browser activates it or the ticket expires.
// The two peers have already negotiated SDP, but the upstream answer is not applied yet.
// 中文：等待阶段仅保留协商结果及两段 PeerConnection；浏览器未连接时不会激活上游。
type liveConnectionTicket struct {
	mu             sync.Mutex
	id             string
	owner          string
	providerKey    schemas.ModelProvider
	keyID          string
	keyFingerprint [32]byte
	admission      *liveAdmission
	messages       *liveWebRTCMessages
	answer         string
	expiresAt      time.Time
	timer          *time.Timer
	active, closed bool
	retire         func(*liveConnectionTicket, *liveConnectionTicket) bool
	retired        bool
}

// expire checks the current deadline, since a refresh may have extended it while the old
// timer callback was waiting for the lock.
func (t *liveConnectionTicket) expire() {
	t.mu.Lock()
	expired := !t.active && !t.closed && !time.Now().Before(t.expiresAt)
	if expired {
		t.closed = true
	}
	t.mu.Unlock()
	if expired {
		t.messages.relay.close()
	}
}

func (t *liveConnectionTicket) setExpiry(expiresAt int64) {
	t.expiresAt = time.Unix(expiresAt, 0)
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(time.Until(t.expiresAt), t.expire)
}

// closePending runs under mu from the relay's close callback. An unused ticket has no duration
// to settle. The existing session controller handles usage when activation has happened.
func (t *liveConnectionTicket) closePending() {
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
	}
	t.retireRoute()
	if !t.active && t.admission != nil {
		t.admission.meter.abort(newRealtimeWireBifrostError(400, "invalid_request_error", "Live connection ticket ended before activation"))
	}
}

// retireRoute replaces the live handle with a small route-only entry for a possible refresh.
// 中文：连接已经启动或过期后释放 PeerConnection 引用，只短期保留刷新需要的身份信息。
func (t *liveConnectionTicket) retireRoute() bool {
	if t.retired || t.id == "" {
		return false
	}
	t.retired = true
	return t.retire(t, &liveConnectionTicket{
		id: t.id, owner: t.owner, providerKey: t.providerKey, keyID: t.keyID,
		keyFingerprint: t.keyFingerprint, closed: true, retired: true,
	})
}

// activate runs at downstream DTLS connection. Only now is the original upstream answer applied.
// The RTP and control-channel paths are the same as in ordinary WebRTC sessions.
func (t *liveConnectionTicket) activate(relay *webrtcRelay, answer string) {
	t.mu.Lock()
	if t.closed || !time.Now().Before(t.expiresAt) {
		t.mu.Unlock()
		go relay.close()
		return
	}
	// An evicted ticket must not start a provider session or reinsert its route.
	// 中文：被撤销的票据不能激活上游，也不能重新写入缓存。
	if !t.retireRoute() {
		t.closed = true
		t.mu.Unlock()
		go relay.close()
		return
	}
	t.active = true
	t.timer.Stop()
	admission := t.admission
	t.mu.Unlock()

	if err := setRemoteDescription(relay.upstreamPC, webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.messages.sendError(newRealtimeWireBifrostError(502, "upstream_connection_error", "invalid upstream ticket SDP answer"))
		relay.close()
		return
	}
	go t.messages.watchStale()
	go func() {
		select {
		case err := <-relay.upstreamConnectedOrError:
			if err != nil {
				relay.close()
			}
		case <-time.After(webrtcHandshakeTimeout):
			relay.close()
		case <-admission.ctx.Done():
		}
	}()
}

// handleConnection implements the official automatic-start Instant Connect create and refresh
// routes. A refresh returning 200 keeps the original peer; 201 uses the new offer and peer.
// Server-start tickets need sideband startup admission before an upstream session can run.
func (h *WebRTCLiveHandler) handleConnection(ctx *fasthttp.RequestCtx) {
	body := append([]byte(nil), ctx.PostBody()...)
	var create liveCreateRequest
	if err := schemas.Unmarshal(body, &create); err != nil || create.Transport == nil || create.Transport.Type != "webrtc" || create.Transport.SDP == "" {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", "transport must contain a WebRTC SDP offer"))
		return
	}
	start, err := liveStartRouting(body)
	if err != nil || start == nil || start.Model == "" {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", "Instant Connect automatic startup requires session.model; server-start tickets are not supported by the gateway yet"))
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
	target, bifrostErr := h.gateway.resolveTarget(req.preReqCtx, req.path, start)
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	provider, ok := target.provider.(schemas.LiveWebRTCControlProvider)
	if !ok {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(400, "invalid_request_error", "provider does not support Instant Connect"))
		return
	}
	owner := liveSessionVirtualKeyID(req.preReqCtx)
	connectionID, _ := ctx.UserValue("connection_id").(string)
	var previous *liveConnectionTicket
	reusable := false
	if connectionID != "" {
		previous, ok = h.tickets.Get(connectionID)
		if !ok {
			sendLiveHTTPError(ctx, newRealtimeWireBifrostError(404, "invalid_request_error", "Live connection ticket not found"))
			return
		}
		previous.mu.Lock()
		defer previous.mu.Unlock()
		if previous.owner != owner || previous.providerKey != target.providerKey {
			sendLiveHTTPError(ctx, newRealtimeWireBifrostError(404, "invalid_request_error", "Live connection ticket not found"))
			return
		}
		target.keyID = previous.keyID
		reusable = !previous.active && !previous.closed && time.Now().Before(previous.expiresAt)
	}
	sessionID := uuid.NewString()
	admission, bifrostErr := h.gateway.admit(req.setupHeaders, req.preReqCtx, req.middlewareValues, req.path, target, sessionID)
	if bifrostErr != nil {
		sendLiveHTTPError(ctx, bifrostErr)
		return
	}
	admission.meter.setTransport("webrtc")
	fail := func(bifrostErr *schemas.BifrostError) {
		admission.meter.abort(bifrostErr)
		admission.cancel()
		sendLiveHTTPError(ctx, bifrostErr)
	}
	// A refresh cannot move a ticket to an unrelated upstream project.
	if previous != nil && previous.keyFingerprint != sha256.Sum256([]byte(admission.key.Value.GetValue())) {
		fail(newRealtimeWireBifrostError(404, "invalid_request_error", "Live connection ticket not found"))
		return
	}
	body, err = rewriteLiveModels(body, start, admission.key, target.voiceModel, target.backendModel)
	if err != nil {
		fail(newRealtimeWireBifrostError(500, "server_error", "failed to prepare the ticket"))
		return
	}
	ticket := &liveConnectionTicket{
		owner: owner, admission: admission, providerKey: target.providerKey, keyID: admission.key.ID,
		keyFingerprint: sha256.Sum256([]byte(admission.key.Value.GetValue())),
		retire: func(current, route *liveConnectionTicket) bool {
			ok := livestore.CompareAndSwap(h.tickets, route.id, current, route)
			if ok {
				h.unregisterRelay("ticket:" + route.id)
			}
			return ok
		},
	}
	messages := &liveWebRTCMessages{clientEvents: clientEvents, ticket: ticket}
	ticket.messages = messages
	messages.liveSessionController = admission.controller(h.gateway, messages)
	messages.storeHistory = providerUtils.GetJSONField(body, "session.store").Bool()
	messages.ticketMinimum = providerUtils.GetJSONField(body, "session.wake_policy.type").Str != "speech"
	var created *schemas.LiveCreateResponse
	answer, bifrostErr := establishWebRTCRelay(webrtcRelaySetup{
		network:          h.network,
		requestType:      schemas.LiveRequest,
		handler:          messages,
		dataChannelLabel: liveWebRTCDataChannelLabel,
		browserOffer:     create.Transport.SDP,
		selectVideoCodec: selectLiveVideoCodec,
		videoInputError:  liveVideoInputError(admission.key.Aliases.Resolve(target.voiceModel)),
		dataChannelID:    dcid,
		handshakeCtx:     admission.ctx,
		activateUpstream: ticket.activate,
		exchangeSDP: func(offer string) (string, *schemas.BifrostError) {
			upstream, filter, err := liveWebRTCUpstreamOffer(body, offer)
			if err != nil {
				return "", err
			}
			created, err = provider.PrepareLiveWebRTCConnection(admission.ctx, admission.key, connectionID, upstream)
			if err != nil {
				return "", err
			}
			messages.serverEvents = filter
			if previous != nil && created.StatusCode == fasthttp.StatusOK {
				if !reusable {
					return "", newRealtimeWireBifrostError(409, "invalid_request_error", "the original ticket peer is no longer available; create a new Live connection")
				}
				// A 200 deliberately ignores the fresh offer. Do not connect the candidate relay
				// to the old answer; keep its admission for the original, waiting peer instead.
				ticket.mu.Lock()
				ticket.admission = nil
				ticket.mu.Unlock()
				return "", newRealtimeWireBifrostError(409, "invalid_request_error", "original Live ticket refreshed")
			}
			if created.Transport == nil || created.Transport.SDP == "" {
				return "", newRealtimeWireBifrostError(502, "upstream_connection_error", "Live connection response has no SDP answer")
			}
			return created.Transport.SDP, nil
		},
		onCreate: func(relay *webrtcRelay) {
			messages.relay = relay
			h.registerRelay(sessionID, relay)
		},
		onClose: func() {
			h.unregisterRelay(sessionID)
			ticket.mu.Lock()
			h.unregisterRelay("ticket:" + ticket.id)
			if ticket.admission != nil {
				ticket.admission.cancel()
			}
			ticket.mu.Unlock()
		},
	})
	if reusable && created != nil && created.StatusCode == fasthttp.StatusOK && ticket.admission == nil {
		// The old media peer and SDP are unchanged. The refresh replaces only session setup,
		// policy and expiry; its new admission is still unstarted and has no duration charge.
		previous.admission.meter.abort(newRealtimeWireBifrostError(400, "invalid_request_error", "Live connection ticket refreshed"))
		previous.admission.cancel()
		previous.admission = admission
		previous.messages.liveSessionController = admission.controller(h.gateway, previous.messages)
		previous.messages.clientEvents = messages.clientEvents
		previous.messages.serverEvents = messages.serverEvents
		previous.messages.storeHistory = messages.storeHistory
		previous.messages.ticketMinimum = messages.ticketMinimum
		previous.setExpiry(created.ExpiresAt)
		h.writeConnectionAnswer(ctx, created, previous.messages.serverEvents, previous.answer)
		return
	}
	if bifrostErr != nil {
		fail(bifrostErr)
		return
	}
	ticket.mu.Lock()
	if ticket.closed {
		ticket.mu.Unlock()
		fail(newRealtimeWireBifrostError(502, "upstream_connection_error", "Live ticket closed during preparation"))
		return
	}
	ticket.id, ticket.answer = created.ID, answer
	ticket.setExpiry(created.ExpiresAt)
	h.registerRelay("ticket:"+ticket.id, messages.relay)
	h.tickets.Put(ticket.id, ticket)
	ticket.mu.Unlock()
	if previous != nil && !previous.active && previous.messages != nil {
		previous.closed = true
		previous.retireRoute()
		// Release the refresh lock before closing the replaced relay.
		go previous.messages.relay.close()
	}
	h.writeConnectionAnswer(ctx, created, messages.serverEvents, answer)
}

func (h *WebRTCLiveHandler) writeConnectionAnswer(ctx *fasthttp.RequestCtx, created *schemas.LiveCreateResponse, filter *liveWebRTCEventFilter, answer string) {
	raw, err := liveWebRTCClientAnswer(created, filter, answer)
	if err != nil {
		sendLiveHTTPError(ctx, newRealtimeWireBifrostError(500, "server_error", "failed to encode Live connection answer"))
		return
	}
	ctx.SetStatusCode(created.StatusCode)
	ctx.SetContentType("application/json")
	ctx.Response.Header.Set("Cache-Control", "private, no-store")
	ctx.SetBody(raw)
}
