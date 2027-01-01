package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/valyala/fasthttp"
)

const (
	webrtcHandshakeTimeout       = 10 * time.Second
	webrtcICEGatherTimeout       = 3 * time.Second
	webrtcUpstreamDrainTimeout   = 10 * time.Second
	webrtcDownstreamDrainTimeout = 10 * time.Second
	webrtcMaxPendingMessages     = 1000
)

var defaultAudioCodec = webrtc.RTPCodecCapability{
	MimeType:    webrtc.MimeTypeOpus,
	ClockRate:   48000,
	Channels:    2,
	SDPFmtpLine: "minptime=10;useinbandfec=1",
}

var sdpMaxMessageSizePattern = regexp.MustCompile(`(?m)^a=max-message-size:(\d+)\s*$`)

// webrtcMessageHandler is what an API plugs into a WebRTC relay. The relay owns the peer
// connections, media tracks and data-channel queueing; the handler owns the API's events.
type webrtcMessageHandler interface {
	// fromBrowser and fromProvider receive each data-channel message and decide what is sent on.
	fromBrowser(relay *webrtcRelay, msg webrtc.DataChannelMessage)
	fromProvider(relay *webrtcRelay, msg webrtc.DataChannelMessage)
	// browserGone runs when the browser's connection or data channel ends before the provider's.
	browserGone(relay *webrtcRelay)
	// closed runs once, as the relay closes.
	closed()
}

// webrtcRelaySetup is what establishWebRTCRelay needs from the API it relays.
type webrtcRelaySetup struct {
	network          *WebRTCNetwork
	requestType      schemas.RequestType // the relayed API, for errors
	handler          webrtcMessageHandler
	dataChannelLabel string // empty for an API without a data channel
	browserOffer     string
	handshakeCtx     context.Context
	// selectVideoCodec is nil for audio-only APIs. A Live adapter may opt in to one inbound video track.
	// 中文：纯音频 API 保持 nil；Live 适配器可选择启用一路视频输入并决定支持的编码。
	selectVideoCodec func([]webrtc.RTPCodecParameters) (webrtc.RTPCodecParameters, bool)
	videoInputError  *schemas.BifrostError
	dataChannelID    *uint16 // pre-negotiated channel ID, nil for standard in-band negotiation
	// exchangeSDP sends the relay's upstream offer to the provider and returns its SDP answer.
	exchangeSDP func(upstreamOffer string) (string, *schemas.BifrostError)
	// activateUpstream is set only by Instant Connect. Keep the provider answer unapplied
	// until the downstream peer actually connects; applying it earlier activates a paid ticket.
	// 中文：预连接阶段只保存上游 Answer，浏览器真正连接后才启动上游 ICE。
	activateUpstream func(*webrtcRelay, string)
	// onCreate registers the relay as soon as it exists, so shutdown can reach it mid-handshake.
	onCreate func(relay *webrtcRelay)
	onClose  func()
	cancel   context.CancelFunc
}

// webrtcRelay terminates WebRTC on both sides: one peer connection to the browser, one to the
// provider. Media RTP is forwarded as packets and never decoded.
// 中文：两段 WebRTC 各自协商和加密，媒体编码数据直接转发，不做解码或转码。
type webrtcRelay struct {
	downstreamPC *webrtc.PeerConnection
	upstreamPC   *webrtc.PeerConnection

	downstreamChannel *webrtc.DataChannel
	upstreamChannel   *webrtc.DataChannel

	providerToBrowserTrack *webrtc.TrackLocalStaticRTP
	browserToProviderTrack *webrtc.TrackLocalStaticRTP
	videoInput             *webrtcVideoInput

	handler          webrtcMessageHandler
	dataChannelLabel string
	dataChannelID    *uint16
	cancel           context.CancelFunc
	onClose          func()

	closeOnce  sync.Once
	setupState atomic.Int32 // relaySettingUp until establishment and a close race for it

	channelMu                sync.Mutex
	closing                  bool        // guarded by channelMu
	failure                  string      // first client-safe transport failure, guarded by channelMu
	upstreamDrainTimer       *time.Timer // terminal transport state waits for the channel reader
	pendingToUpstream        []queuedDataChannelMessage
	pendingToDownstream      []queuedDataChannelMessage
	upstreamConnectedOrError chan error
}

type queuedDataChannelMessage struct {
	payload  []byte
	isString bool
}

// establishWebRTCRelay sets up the bidirectional relay between the browser and the provider and
// returns the SDP answer for the browser.
func establishWebRTCRelay(setup webrtcRelaySetup) (string, *schemas.BifrostError) {
	downstreamPC, err := setup.network.downstreamAPI(setup.handshakeCtx, setup.activateUpstream != nil).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create browser peer connection", err)
	}
	// Only browser-facing connections need the published UDP listener. Use ordinary
	// ICE upstream so separate sessions connecting to the same provider endpoint have
	// distinct local UDP addresses and cannot overwrite each other's mux routing.
	// 中文：只有客户端入口需要固定公网端口。上游复用原有 ICE 连接，
	// 让连接到同一上游 IP:端口的不同会话使用独立本地 UDP 地址，避免串扰。
	upstreamPC, err := newWebRTCPeerConnection()
	if err != nil {
		_ = downstreamPC.Close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create upstream peer connection", err)
	}

	relay := &webrtcRelay{
		downstreamPC:     downstreamPC,
		upstreamPC:       upstreamPC,
		handler:          setup.handler,
		dataChannelLabel: strings.TrimSpace(setup.dataChannelLabel),
		dataChannelID:    setup.dataChannelID,
		cancel:           setup.cancel,
		onClose:          setup.onClose,
	}
	relay.installCloseHandlers()
	if setup.onCreate != nil {
		setup.onCreate(relay)
	}

	// Downstream local audio track carries provider audio back to the browser.
	providerToBrowserTrack, err := webrtc.NewTrackLocalStaticRTP(defaultAudioCodec, "audio", "bifrost-provider-audio")
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create browser audio track", err)
	}
	providerToBrowserSender, err := downstreamPC.AddTrack(providerToBrowserTrack)
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to attach browser audio track", err)
	}
	relay.providerToBrowserTrack = providerToBrowserTrack
	go relay.forwardRTCP(providerToBrowserSender, upstreamPC)

	// Upstream local audio track carries browser audio to the provider.
	browserToProviderTrack, err := webrtc.NewTrackLocalStaticRTP(defaultAudioCodec, "audio", "bifrost-browser-audio")
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create provider audio track", err)
	}
	browserToProviderSender, err := upstreamPC.AddTrack(browserToProviderTrack)
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to attach provider audio track", err)
	}
	relay.browserToProviderTrack = browserToProviderTrack
	go relay.forwardRTCP(browserToProviderSender, downstreamPC)

	if err := relay.installDataChannelRelay(); err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create upstream data channel", err)
	}

	if err := setRemoteDescription(downstreamPC, webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  setup.browserOffer,
	}); err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusBadRequest, "invalid_request_error", "invalid browser SDP offer", err)
	}

	// Inspect the browser offer before creating the upstream offer so both legs agree on video.
	// 中文：先读取浏览器已协商的媒体能力，再创建上游 Offer，保证两段连接可使用相同的视频编码。
	if setup.selectVideoCodec != nil {
		if videoErr := relay.configureVideoInput(setup); videoErr != nil {
			relay.close()
			return "", videoErr
		}
	}
	relay.installTrackForwarders()

	upstreamOffer, err := relay.createOffer(upstreamPC)
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create upstream SDP offer", err)
	}
	upstreamOffer = constrainSDPMaxMessageSize(upstreamOffer, setup.browserOffer)

	upstreamAnswer, exchangeErr := setup.exchangeSDP(upstreamOffer)
	if exchangeErr != nil {
		relay.close()
		return "", exchangeErr
	}

	if setup.activateUpstream == nil {
		if err := setRemoteDescription(upstreamPC, webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  upstreamAnswer,
		}); err != nil {
			relay.close()
			return "", setup.fail(fasthttp.StatusBadGateway, "upstream_connection_error", "invalid upstream SDP answer", err)
		}
	}

	if relay.videoInput != nil && !videoAnswerReceives(upstreamAnswer, relay.videoInput.acceptsCodec) {
		relay.close()
		return "", setup.fail(fasthttp.StatusBadGateway, "upstream_connection_error", "upstream did not accept the video track", nil)
	}

	if setup.activateUpstream == nil {
		waitCtx, waitCancel := context.WithTimeout(setup.handshakeCtx, webrtcHandshakeTimeout)
		defer waitCancel()
		if err := relay.waitForUpstream(waitCtx); err != nil {
			relay.close()
			return "", setup.fail(fasthttp.StatusBadGateway, "upstream_connection_error", "upstream WebRTC connection failed", err)
		}
	} else {
		relay.installTicketActivation(func() { setup.activateUpstream(relay, upstreamAnswer) })
	}

	browserAnswer, err := relay.createAnswer(downstreamPC)
	if err != nil {
		relay.close()
		return "", setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create browser SDP answer", err)
	}

	// A close that landed while the answer was being made wins: the session never ran, and the
	// caller's failure path accounts for it; returning success would leave its meter open.
	if !relay.markEstablished() {
		return "", setup.fail(fasthttp.StatusBadGateway, "upstream_connection_error", "the WebRTC session closed during setup", nil)
	}
	return browserAnswer, nil
}

// Setup and close race for a relay once: whichever transition happens first decides whether the
// relay ran a session (established) or never did (closed during setup).
const (
	relaySettingUp int32 = iota
	relayEstablished
	relayClosedDuringSetup
)

// markEstablished records that setup completed, unless a close got there first.
func (r *webrtcRelay) markEstablished() bool {
	return r.setupState.CompareAndSwap(relaySettingUp, relayEstablished)
}

// closedDuringSetup records a close that beat establishment and reports whether it did; a close
// on an established relay reports false and is handled as the end of a session.
func (r *webrtcRelay) closedDuringSetup() bool {
	return r != nil && r.setupState.CompareAndSwap(relaySettingUp, relayClosedDuringSetup)
}

// fail builds a relay setup error attributed to the relayed API.
func (setup webrtcRelaySetup) fail(status int, errorType, message string, err error) *schemas.BifrostError {
	bifrostErr := newRealtimeWebRTCError(status, errorType, message, err)
	bifrostErr.ExtraFields.RequestType = setup.requestType
	return bifrostErr
}

// installCloseHandlers closes the relay when the provider side ends, and lets the handler decide
// what the browser side ending means.
func (r *webrtcRelay) installCloseHandlers() {
	r.upstreamConnectedOrError = make(chan error, 1)
	r.upstreamPC.OnConnectionStateChange(r.onUpstreamState)
	r.downstreamPC.OnConnectionStateChange(r.onDownstreamState)
}

// onUpstreamState and onDownstreamState end a leg only on failed or closed. Disconnected means ICE
// consent checks lapsed and can recover (a busy host does this); pion moves a connection that does
// not recover to failed after its failed timeout, so a dropped peer still ends the leg.
func (r *webrtcRelay) onUpstreamState(state webrtc.PeerConnectionState) {
	switch state {
	case webrtc.PeerConnectionStateConnected:
		select {
		case r.upstreamConnectedOrError <- nil:
		default:
		}
	case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
		if state == webrtc.PeerConnectionStateFailed {
			r.channelMu.Lock()
			r.recordFailureLocked("upstream WebRTC connection failed")
			r.channelMu.Unlock()
		}
		select {
		case r.upstreamConnectedOrError <- fmt.Errorf("peer connection state %s", state.String()):
		default:
		}
		r.closeAfterUpstreamDrain()
	}
}

// SCTP acknowledges data before OnMessage consumes it. Pion closes the peer on a
// DTLS CloseNotify, but its channel reader can still drain received messages.
// Closing the relay here would suppress those callbacks and lose final usage.
// OnClose/OnError finalize after the reader drains; the timer bounds a channel
// that never opened or a callback that does not return.
func (r *webrtcRelay) closeAfterUpstreamDrain() {
	r.channelMu.Lock()
	if r.closing {
		r.channelMu.Unlock()
		return
	}
	if r.upstreamChannel == nil || r.setupState.Load() != relayEstablished {
		r.channelMu.Unlock()
		r.close()
		return
	}
	if r.upstreamDrainTimer == nil {
		r.upstreamDrainTimer = time.AfterFunc(webrtcUpstreamDrainTimeout, r.close)
	}
	r.channelMu.Unlock()
}

func (r *webrtcRelay) onDownstreamState(state webrtc.PeerConnectionState) {
	switch state {
	case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
		r.handler.browserGone(r)
	}
}

// installTicketActivation lets a prepared browser peer wait until its ticket expiry rather than
// Pion's ordinary initial ICE checking deadline. Once connected, preserve the ordinary
// disconnected/failed grace period with a timer; RTP forwarding is unchanged.
// 中文：预连接允许等待用户真正开始通话；连接后仍按原来的断线宽限时间关闭上游。
func (r *webrtcRelay) installTicketActivation(activate func()) {
	var once sync.Once
	var mu sync.Mutex
	var disconnected *time.Timer
	var generation uint64
	r.downstreamPC.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		mu.Lock()
		generation++
		if disconnected != nil {
			disconnected.Stop()
			disconnected = nil
		}
		if state == webrtc.PeerConnectionStateDisconnected {
			current := generation
			disconnected = time.AfterFunc(webrtcICEFailedTimeout, func() {
				mu.Lock()
				stillDisconnected := current == generation
				mu.Unlock()
				if stillDisconnected {
					r.handler.browserGone(r)
				}
			})
		}
		mu.Unlock()
		r.onDownstreamState(state)
		if state == webrtc.PeerConnectionStateConnected {
			once.Do(activate)
		}
	})
}

func (r *webrtcRelay) installTrackForwarders() {
	r.downstreamPC.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		switch track.Kind() {
		case webrtc.RTPCodecTypeAudio:
			r.forwardRTPTrack(track, r.browserToProviderTrack, r.upstreamPC)
		case webrtc.RTPCodecTypeVideo:
			if r.videoInput != nil {
				if err := r.videoInput.forwardTrack(track, receiver); err != nil {
					r.mediaWriteFailed("video", r.upstreamPC, err)
				}
			}
		}
	})

	r.upstreamPC.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if track.Kind() != webrtc.RTPCodecTypeAudio {
			return
		}
		r.forwardRTPTrack(track, r.providerToBrowserTrack, r.downstreamPC)
	})
}

func (r *webrtcRelay) installDataChannelRelay() error {
	if r.dataChannelLabel == "" {
		return nil
	}
	var options *webrtc.DataChannelInit
	if r.dataChannelID != nil {
		options = &webrtc.DataChannelInit{Negotiated: new(true), ID: r.dataChannelID}
	}
	upstreamDC, err := r.upstreamPC.CreateDataChannel(r.dataChannelLabel, options)
	if err != nil {
		return err
	}
	r.bindUpstreamChannel(upstreamDC)

	// Negotiated channels do not fire OnDataChannel. Each leg creates its channel directly.
	// 中文：预协商通道不会触发 OnDataChannel；两段连接各自主动建立相同编号的通道。
	if options != nil {
		downstreamDC, err := r.downstreamPC.CreateDataChannel(r.dataChannelLabel, options)
		if err != nil {
			return err
		}
		r.bindDownstreamChannel(downstreamDC)
		return nil
	}
	r.downstreamPC.OnDataChannel(func(dc *webrtc.DataChannel) {
		r.bindDownstreamChannel(dc)
	})
	return nil
}

func (r *webrtcRelay) bindUpstreamChannel(dc *webrtc.DataChannel) {
	r.channelMu.Lock()
	r.upstreamChannel = dc
	r.channelMu.Unlock()

	dc.OnOpen(func() {
		r.flushPending()
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		r.handler.fromProvider(r, msg)
	})
	dc.OnClose(func() { r.close() })
	dc.OnError(func(err error) {
		logger.Warn("upstream WebRTC data channel error: %v", err)
		r.channelMu.Lock()
		r.recordFailureLocked("upstream WebRTC data channel failed")
		r.channelMu.Unlock()
		r.close()
	})
}

func (r *webrtcRelay) bindDownstreamChannel(dc *webrtc.DataChannel) {
	r.channelMu.Lock()
	if r.downstreamChannel != nil {
		r.channelMu.Unlock()
		_ = dc.Close()
		return
	}
	r.downstreamChannel = dc
	r.channelMu.Unlock()

	dc.OnOpen(func() {
		r.flushPending()
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		r.handler.fromBrowser(r, msg)
	})
	dc.OnClose(func() { r.handler.browserGone(r) })
	dc.OnError(func(err error) {
		logger.Warn("browser WebRTC data channel error: %v", err)
		r.handler.browserGone(r)
	})
}

func (r *webrtcRelay) createOffer(pc *webrtc.PeerConnection) (string, error) {
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return "", err
	}
	select {
	case <-gatherComplete:
	case <-time.After(webrtcICEGatherTimeout):
	}
	if pc.LocalDescription() == nil {
		return "", errors.New("local description not set")
	}
	return pc.LocalDescription().SDP, nil
}

func (r *webrtcRelay) createAnswer(pc *webrtc.PeerConnection) (string, error) {
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	select {
	case <-gatherComplete:
	case <-time.After(webrtcICEGatherTimeout):
	}
	if pc.LocalDescription() == nil {
		return "", errors.New("local description not set")
	}
	return pc.LocalDescription().SDP, nil
}

func (r *webrtcRelay) waitForUpstream(ctx context.Context) error {
	select {
	case err := <-r.upstreamConnectedOrError:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *webrtcRelay) forwardRTPTrack(track *webrtc.TrackRemote, target *webrtc.TrackLocalStaticRTP, targetPC *webrtc.PeerConnection) {
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			return
		}
		if err := target.WriteRTP(packet); err != nil {
			r.mediaWriteFailed("audio", targetPC, err)
			return
		}
	}
}

// mediaWriteFailed reports a broken relay output rather than silently leaving the
// browser with a dead audio/video track. An input track ending normally is not a failure.
// 中文：媒体转发写入失败时通知下游，不让客户端在会话仍连接时无声丢失音视频；
// 正常关闭摄像头或源轨道 EOF 不属于中转故障。
func (r *webrtcRelay) mediaWriteFailed(kind string, target *webrtc.PeerConnection, err error) {
	// Peer teardown already has its own drain path. Don't interrupt final usage
	// after a browser/provider closes just because an in-flight RTP packet cannot be sent.
	// 中文：连接关闭本身已有收尾逻辑，不能因为最后一个 RTP 包写入失败而提前终止用量结算。
	if target != nil {
		switch target.ConnectionState() {
		case webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateFailed:
			return
		}
	}
	logger.Warn("WebRTC %s RTP forwarding failed: %v", kind, err)
	r.channelMu.Lock()
	r.recordFailureLocked("failed to forward WebRTC " + kind + " RTP")
	r.channelMu.Unlock()
	go r.close()
}

func (r *webrtcRelay) forwardRTCP(sender *webrtc.RTPSender, target *webrtc.PeerConnection) {
	if sender == nil || target == nil {
		return
	}
	buf := make([]byte, 1500)
	for {
		n, _, readErr := sender.Read(buf)
		if readErr != nil {
			return
		}
		pkts, parseErr := rtcp.Unmarshal(buf[:n])
		if parseErr != nil {
			continue
		}
		if writeErr := target.WriteRTCP(pkts); writeErr != nil {
			return
		}
	}
}

func (r *webrtcRelay) sendUpstream(payload []byte, isString bool) {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	if isDataChannelOpen(r.upstreamChannel) {
		if err := sendDataChannelMessage(r.upstreamChannel, payload, isString); err != nil {
			r.recordFailureLocked("failed to send a WebRTC event upstream")
			go r.close()
		}
		return
	}
	if len(r.pendingToUpstream) >= webrtcMaxPendingMessages {
		logger.Warn("upstream pending buffer exceeded %d messages, closing relay", webrtcMaxPendingMessages)
		r.recordFailureLocked("WebRTC upstream event queue is full")
		go r.close()
		return
	}
	r.pendingToUpstream = append(r.pendingToUpstream, queuedDataChannelMessage{payload: append([]byte(nil), payload...), isString: isString})
}

func (r *webrtcRelay) sendDownstream(payload []byte, isString bool) {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	if isDataChannelOpen(r.downstreamChannel) {
		if err := sendDataChannelMessage(r.downstreamChannel, payload, isString); err != nil {
			r.recordFailureLocked("failed to send a WebRTC event downstream")
			go r.close()
		}
		return
	}
	if len(r.pendingToDownstream) >= webrtcMaxPendingMessages {
		// Reserve exactly one extra slot for a final error while closing a full queue.
		// 中文：下游队列已满时，仅为关闭前的最后一条错误预留一个位置。
		if r.closing && len(r.pendingToDownstream) == webrtcMaxPendingMessages && dataChannelEventType(payload) == "error" {
			r.pendingToDownstream = append(r.pendingToDownstream, queuedDataChannelMessage{payload: append([]byte(nil), payload...), isString: isString})
			return
		}
		logger.Warn("downstream pending buffer exceeded %d messages, closing relay", webrtcMaxPendingMessages)
		r.recordFailureLocked("WebRTC downstream event queue is full")
		go r.close()
		return
	}
	r.pendingToDownstream = append(r.pendingToDownstream, queuedDataChannelMessage{payload: append([]byte(nil), payload...), isString: isString})
}

func (r *webrtcRelay) flushPending() {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()

	if isDataChannelOpen(r.upstreamChannel) && len(r.pendingToUpstream) > 0 {
		for _, msg := range r.pendingToUpstream {
			if err := sendDataChannelMessage(r.upstreamChannel, msg.payload, msg.isString); err != nil {
				r.recordFailureLocked("failed to send a queued WebRTC event upstream")
				go r.close()
				break
			}
		}
		r.pendingToUpstream = nil
	}
	if isDataChannelOpen(r.downstreamChannel) && len(r.pendingToDownstream) > 0 {
		for _, msg := range r.pendingToDownstream {
			if err := sendDataChannelMessage(r.downstreamChannel, msg.payload, msg.isString); err != nil {
				r.recordFailureLocked("failed to send a queued WebRTC event downstream")
				go r.close()
				break
			}
		}
		r.pendingToDownstream = nil
	}
}

// recordFailureLocked keeps the first concrete failure rather than replacing it with
// a later generic connection closed error. The caller holds channelMu.
// 中文：优先保留最早出现的可公开错误，避免后续的连接关闭信息覆盖真正原因。
func (r *webrtcRelay) recordFailureLocked(message string) {
	if r.failure == "" && !r.closing {
		r.failure = message
	}
}

func (r *webrtcRelay) failureReason() string {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	return r.failure
}

func (r *webrtcRelay) close() {
	r.closeOnce.Do(func() {
		r.channelMu.Lock()
		r.closing = true
		if r.upstreamDrainTimer != nil {
			r.upstreamDrainTimer.Stop()
			r.upstreamDrainTimer = nil
		}
		r.channelMu.Unlock()
		if r.handler != nil {
			r.handler.closed()
		}
		r.drainDownstream(webrtcDownstreamDrainTimeout)
		if r.onClose != nil {
			r.onClose()
		}
		if r.cancel != nil {
			r.cancel()
		}

		r.channelMu.Lock()
		if r.downstreamChannel != nil {
			_ = r.downstreamChannel.Close()
		}
		if r.upstreamChannel != nil {
			_ = r.upstreamChannel.Close()
		}
		r.channelMu.Unlock()

		if r.downstreamPC != nil {
			_ = r.downstreamPC.Close()
		}
		if r.upstreamPC != nil {
			_ = r.upstreamPC.Close()
		}
	})
}

// Sending only queues SCTP data. Keep the browser leg alive until final events
// (including errors produced by handler.closed) are acknowledged. A channel that
// has not opened yet can still flush its pending events through OnOpen. A lost
// browser cannot hold teardown beyond timeout.
func (r *webrtcRelay) drainDownstream(timeout time.Duration) {
	if !r.hasPendingDownstream() {
		return
	}
	deadline := time.Now().Add(timeout)
	for r.hasPendingDownstream() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *webrtcRelay) hasPendingDownstream() bool {
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	if r.downstreamChannel == nil {
		return false
	}
	switch r.downstreamChannel.ReadyState() {
	case webrtc.DataChannelStateConnecting:
		return len(r.pendingToDownstream) > 0
	case webrtc.DataChannelStateOpen:
		return len(r.pendingToDownstream) > 0 || r.downstreamChannel.BufferedAmount() > 0
	default:
		return false
	}
}

func (r *webrtcRelay) closeWithShutdownSignal() {
	r.close()
}

// closeWithErrorEvent sends a final event to the browser, then drains and closes the relay.
func (r *webrtcRelay) closeWithErrorEvent(payload []byte) {
	r.channelMu.Lock()
	dc := r.downstreamChannel
	r.channelMu.Unlock()

	if isDataChannelOpen(dc) && len(payload) > 0 {
		sendDataChannelMessage(dc, payload, true)
		go r.close()
		return
	}

	r.close()
}

// webrtcRelayRegistry tracks a handler's open relays so shutdown can close them.
type webrtcRelayRegistry struct {
	mu     sync.Mutex
	relays map[string]*webrtcRelay
}

func (reg *webrtcRelayRegistry) registerRelay(sessionID string, relay *webrtcRelay) {
	if strings.TrimSpace(sessionID) == "" || relay == nil {
		return
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.relays == nil {
		reg.relays = make(map[string]*webrtcRelay)
	}
	reg.relays[sessionID] = relay
}

func (reg *webrtcRelayRegistry) unregisterRelay(sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	delete(reg.relays, sessionID)
}

func (reg *webrtcRelayRegistry) closeAll() {
	reg.mu.Lock()
	relays := make([]*webrtcRelay, 0, len(reg.relays))
	for _, relay := range reg.relays {
		relays = append(relays, relay)
	}
	reg.mu.Unlock()

	for _, relay := range relays {
		relay.closeWithShutdownSignal()
	}
}

// ICE timing for both relay legs, measured from the last packet a peer sent. A leg rides out a
// disconnected stall and ends on failed (onUpstreamState / onDownstreamState), so a peer that
// vanishes without closing is detected after webrtcICEDisconnectedTimeout + webrtcICEFailedTimeout
// (10 s) instead of pion's default 30 s.
const (
	webrtcICEDisconnectedTimeout = 5 * time.Second
	webrtcICEFailedTimeout       = 5 * time.Second
	webrtcICEKeepaliveInterval   = 2 * time.Second
)

// webrtcRelayAPI is shared by relays using ordinary ICE: NewAPI registers pion's default codecs and
// interceptors, and each peer connection copies the media engine and builds its own interceptors.
var webrtcRelayAPI = func() *webrtc.API {
	se := newWebRTCSettingEngine()
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}()

// Ticket expiry is owned by the Live handler, not the ICE initial checking timeout.
var webrtcTicketAPI = func() *webrtc.API {
	se := newWebRTCSettingEngine()
	se.SetICETimeouts(webrtcICEDisconnectedTimeout, 0, webrtcICEKeepaliveInterval)
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}()

func newWebRTCPeerConnection() (*webrtc.PeerConnection, error) {
	return webrtcRelayAPI.NewPeerConnection(webrtc.Configuration{})
}

// setRemoteDescription applies desc to pc and converts a panic raised inside the
// SDP parser into an error. The description is caller-supplied bytes, and the
// handler runs on the request goroutine, so a parser panic that escaped here
// would end the whole process instead of failing the one request.
func setRemoteDescription(pc *webrtc.PeerConnection, desc webrtc.SessionDescription) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("sdp rejected: %v", r)
		}
	}()
	return pc.SetRemoteDescription(desc)
}

func isDataChannelOpen(dc *webrtc.DataChannel) bool {
	return dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen
}

func dataChannelEventType(payload []byte) string {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Type)
}

func parseSDPMaxMessageSize(sdp string) (int64, bool) {
	matches := sdpMaxMessageSizePattern.FindStringSubmatch(sdp)
	if len(matches) < 2 {
		return 0, false
	}
	size, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil || size <= 0 {
		return 0, false
	}
	return size, true
}

func setSDPMaxMessageSize(sdp string, maxMessageSize int64) string {
	line := "a=max-message-size:" + strconv.FormatInt(maxMessageSize, 10)
	if sdpMaxMessageSizePattern.MatchString(sdp) {
		return sdpMaxMessageSizePattern.ReplaceAllString(sdp, line)
	}
	if strings.Contains(sdp, "\r\nm=application ") {
		return strings.Replace(sdp, "\r\nm=application ", "\r\n"+line+"\r\nm=application ", 1)
	}
	if strings.Contains(sdp, "\nm=application ") {
		return strings.Replace(sdp, "\nm=application ", "\n"+line+"\nm=application ", 1)
	}
	return sdp
}

func constrainSDPMaxMessageSize(upstreamOffer string, browserOffer string) string {
	browserMax, ok := parseSDPMaxMessageSize(browserOffer)
	if !ok {
		return upstreamOffer
	}

	upstreamMax, ok := parseSDPMaxMessageSize(upstreamOffer)
	if ok && upstreamMax <= browserMax {
		return upstreamOffer
	}

	return setSDPMaxMessageSize(upstreamOffer, browserMax)
}

func sendDataChannelMessage(dc *webrtc.DataChannel, payload []byte, isString bool) error {
	if dc == nil {
		return errors.New("WebRTC data channel is not available")
	}
	var err error
	if isString {
		err = dc.SendText(string(payload))
	} else {
		err = dc.Send(payload)
	}
	if err != nil {
		eventType := dataChannelEventType(payload)
		if eventType != "" {
			logger.Warn("failed to send WebRTC data channel message: type=%s size=%d bytes err=%v", eventType, len(payload), err)
			return err
		}
		logger.Warn("failed to send WebRTC data channel message: size=%d bytes err=%v", len(payload), err)
	}
	return err
}
