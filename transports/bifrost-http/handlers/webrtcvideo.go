package handlers

import (
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/pion/rtcp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/valyala/fasthttp"
)

// webrtcVideoInput owns one optional browser-to-provider video track. The codec policy belongs
// to the API handler; this media component only negotiates and forwards the selected codec.
// 中文：管理一路可选的浏览器到上游视频轨道。编码策略由 API 处理器决定；
// 此模块只负责协商、RTP 转发和 RTCP 反馈，不知道具体模型或业务事件。
type webrtcVideoInput struct {
	track       *webrtc.TrackLocalStaticRTP
	receiver    *webrtc.RTPReceiver
	payloadType webrtc.PayloadType
	codec       webrtc.RTPCodecParameters
	source      atomic.Pointer[webrtc.TrackRemote]
}

// mediaSectionRejected distinguishes a rejected port-zero m-line from a BUNDLE-only
// section sharing another media section's transport (RFC 9143).
// 中文：端口为零通常表示拒绝；属于 BUNDLE 分组且标记 bundle-only 的媒体段共享传输。
func mediaSectionRejected(description *sdp.SessionDescription, media *sdp.MediaDescription) bool {
	if media.MediaName.Port.Value != 0 {
		return false
	}
	mid, hasMID := media.Attribute("mid")
	if _, bundleOnly := media.Attribute("bundle-only"); bundleOnly && hasMID {
		for _, attr := range description.Attributes {
			if attr.Key != "group" {
				continue
			}
			fields := strings.Fields(attr.Value)
			if len(fields) > 1 && fields[0] == "BUNDLE" && slices.Contains(fields[1:], mid) {
				return false
			}
		}
	}
	return true
}

// configureVideoInput runs after the browser offer is applied and before the upstream offer.
// With no sending video transceiver it leaves the audio-only session unchanged.
// 中文：必须在浏览器 Offer 生效后、上游 Offer 创建前调用；没有视频输入时保持原来
// 的音频行为。收到多路视频或无法直接转发的编码时明确报错，而不是在 VPS 上转码。
func (r *webrtcRelay) configureVideoInput(setup webrtcRelaySetup) *schemas.BifrostError {
	// Pion can retain a recvonly transceiver for a rejected (port-zero) video m-line.
	// 中文：只排除真正被拒绝的视频段；BUNDLE-only 视频仍参与能力协商。
	rejected := make(map[string]bool)
	if remote := r.downstreamPC.RemoteDescription(); remote != nil {
		if description, err := remote.Unmarshal(); err == nil {
			for _, media := range description.MediaDescriptions {
				if mid, ok := media.Attribute("mid"); ok && mediaSectionRejected(description, media) {
					rejected[mid] = true
				}
			}
		}
	}
	var incoming *webrtc.RTPTransceiver
	for _, transceiver := range r.downstreamPC.GetTransceivers() {
		if transceiver.Kind() != webrtc.RTPCodecTypeVideo || rejected[transceiver.Mid()] {
			continue
		}
		direction := transceiver.Direction()
		if direction != webrtc.RTPTransceiverDirectionRecvonly && direction != webrtc.RTPTransceiverDirectionSendrecv {
			continue
		}
		if incoming != nil {
			return setup.fail(fasthttp.StatusBadRequest, "invalid_request_error", "only one video input track is supported", nil)
		}
		incoming = transceiver
	}
	if incoming == nil {
		return nil
	}
	if setup.videoInputError != nil {
		return setup.videoInputError
	}
	receiver := incoming.Receiver()
	if receiver == nil {
		return setup.fail(fasthttp.StatusBadRequest, "invalid_request_error", "video input has no receiver", nil)
	}
	codec, ok := setup.selectVideoCodec(receiver.GetParameters().Codecs)
	if !ok {
		return setup.fail(fasthttp.StatusBadRequest, "invalid_request_error", "browser offer has no supported video input codec", nil)
	}
	if err := incoming.SetCodecPreferences([]webrtc.RTPCodecParameters{codec}); err != nil {
		return setup.fail(fasthttp.StatusBadRequest, "invalid_request_error", "failed to negotiate the browser video codec", err)
	}

	track, err := webrtc.NewTrackLocalStaticRTP(codec.RTPCodecCapability, "video", "bifrost-browser-video")
	if err != nil {
		return setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to create provider video track", err)
	}
	outgoing, err := r.upstreamPC.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		return setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to attach provider video track", err)
	}

	// Payload type numbers are local to an SDP negotiation. Let Pion choose the upstream
	// payload type for the exact same codec; do not copy the browser's numeric identifier.
	// 中文：Payload Type 编号只在各自的 SDP 会话中有效，编码格式保持不变，
	// 由 Pion 为上游连接分配编号，避免与该连接中的 Opus 等轨道发生冲突。
	browserPayloadType := codec.PayloadType
	codec.PayloadType = 0
	if err := outgoing.SetCodecPreferences([]webrtc.RTPCodecParameters{codec}); err != nil {
		return setup.fail(fasthttp.StatusInternalServerError, "server_error", "failed to negotiate the provider video codec", err)
	}

	r.videoInput = &webrtcVideoInput{track: track, receiver: receiver, payloadType: browserPayloadType, codec: codec}
	go r.videoInput.forwardFeedback(outgoing.Sender(), r.downstreamPC)
	return nil
}

// liveH264Format extracts the two relevant negotiated format parameters without translating
// payloads. RFC 6184 defaults to packetization mode 0 and profile-level-id 42e01f when omitted.
// 中文：只读取封包模式与 profile-level-id，不转换媒体；缺省值遵循 H.264 SDP 规范。
func liveH264Format(codec webrtc.RTPCodecParameters) (string, string, bool) {
	if !strings.EqualFold(codec.MimeType, webrtc.MimeTypeH264) || codec.ClockRate != 90000 {
		return "", "", false
	}
	mode, profile := "0", "42e01f"
	for _, parameter := range strings.Split(codec.SDPFmtpLine, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "packetization-mode":
			mode = strings.TrimSpace(value)
		case "profile-level-id":
			profile = strings.ToLower(strings.TrimSpace(value))
		}
	}
	_, err := strconv.ParseUint(profile, 16, 24)
	return mode, profile, (mode == "0" || mode == "1") && len(profile) == 6 && err == nil
}

// acceptsCodec requires identical packetization and profile/level on both legs. A different
// profile or level is not necessarily decodable; fail the handshake rather than transcode.
// 中文：上下游实际接受的封包模式与 profile/level 必须一致，不兼容时明确报错。
func (v *webrtcVideoInput) acceptsCodec(codecs []webrtc.RTPCodecParameters) (webrtc.RTPCodecParameters, bool) {
	mode, profile, ok := liveH264Format(v.codec)
	if ok {
		for _, codec := range codecs {
			gotMode, gotProfile, valid := liveH264Format(codec)
			if valid && mode == gotMode && profile == gotProfile {
				return codec, true
			}
		}
	}
	return webrtc.RTPCodecParameters{}, false
}

// videoAnswerReceives checks that the upstream SDP accepts the offered video codec and direction.
// A successful ICE handshake by itself does not prove video was accepted.
// 中文：ICE 连接成功不代表视频通道已被接受。上游 SDP 必须同时接受视频方向和编码；
// 否则返回明确错误，避免会话只有声音、却让客户端误以为摄像头已连接。
func videoAnswerReceives(answer string, selectCodec func([]webrtc.RTPCodecParameters) (webrtc.RTPCodecParameters, bool)) bool {
	description := webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}
	parsed, err := description.Unmarshal()
	if err != nil {
		return false
	}
	for _, media := range parsed.MediaDescriptions {
		if media.MediaName.Media != "video" || mediaSectionRejected(parsed, media) {
			continue
		}
		_, recvonly := media.Attribute("recvonly")
		_, sendrecv := media.Attribute("sendrecv")
		if !recvonly && !sendrecv {
			if _, ok := media.Attribute("sendonly"); ok {
				continue
			}
			if _, ok := media.Attribute("inactive"); ok {
				continue
			}
			// Session-level direction applies if the media section has no direction.
			// 中文：媒体段未声明方向时继承会话方向，两级均省略则默认为 sendrecv。
			if _, ok := parsed.Attribute("sendonly"); ok {
				continue
			}
			if _, ok := parsed.Attribute("inactive"); ok {
				continue
			}
		}
		for _, format := range media.MediaName.Formats {
			pt, err := strconv.ParseUint(format, 10, 8)
			if err != nil {
				continue
			}
			codec, err := parsed.GetCodecForPayloadType(uint8(pt))
			if err != nil {
				continue
			}
			if _, ok := selectCodec([]webrtc.RTPCodecParameters{{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType:    "video/" + codec.Name,
					ClockRate:   codec.ClockRate,
					SDPFmtpLine: codec.Fmtp,
				},
				PayloadType: webrtc.PayloadType(pt),
			}}); ok {
				return true
			}
		}
	}
	return false
}

// forwardTrack forwards compressed video RTP without decoding or re-encoding. Restrict the
// input to the negotiated receiver and one active source, so simulcast streams are not mixed.
// 中文：只接受已协商的接收器以及一路活跃源，避免将不同视频流的 RTP 包混到同一轨道。
// 保留压缩后的媒体载荷、时间戳和序号；每段 WebRTC 自己负责加密和传输控制。
func (v *webrtcVideoInput) forwardTrack(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) error {
	if receiver != v.receiver || !v.source.CompareAndSwap(nil, track) {
		return nil
	}
	defer v.source.CompareAndSwap(track, nil)
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			return nil
		}
		// Only the negotiated codec's payload type is valid on this input track.
		// 中文：只转发已协商的编码，避免将意外的其它编码当作当前格式发送。
		if packet.PayloadType != uint8(v.payloadType) {
			continue
		}
		// Header extension IDs are negotiated per peer connection (MID, TWCC, etc.).
		// Drop incoming extensions rather than leaking mismatched IDs to the other leg.
		// 中文：扩展头编号（MID、TWCC 等）是每段连接独立协商的，不能直接复制；
		// 丢弃入站扩展头，让上游连接按自己的协议重新生成，媒体数据本身不变。
		packet.Extension = false
		packet.ExtensionProfile = 0
		packet.Extensions = nil
		if err := v.track.WriteRTP(packet); err != nil {
			return err
		}
	}
}

// forwardFeedback translates upstream keyframe requests to the source SSRC. Other RTCP
// (receiver reports, congestion feedback, retransmission) is handled per WebRTC leg by Pion.
// 中文：两段连接的 SSRC 不同，上游 PLI/FIR 必须换成浏览器视频源的 SSRC 才能请求关键帧。
// 其它 RTCP（接收报告、拥塞控制、重传等）由各自连接处理，不能盲目跨连接透传。
func (v *webrtcVideoInput) forwardFeedback(sender *webrtc.RTPSender, downstreamPC *webrtc.PeerConnection) {
	if sender == nil {
		return
	}
	buf := make([]byte, 1500)
	for {
		n, _, err := sender.Read(buf)
		if err != nil {
			return
		}
		packets, err := rtcp.Unmarshal(buf[:n])
		if err != nil {
			continue
		}
		for _, packet := range packets {
			switch packet.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if source := v.source.Load(); source != nil {
					_ = downstreamPC.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{
						MediaSSRC: uint32(source.SSRC()),
					}})
				}
			}
		}
	}
}
