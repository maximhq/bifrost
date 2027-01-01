package live

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Admission: what the gateway refuses before a session costs anything, and how it rewrites
// the session it forwards.

// openFakeSession starts a session on the fake upstream under a key and returns both ends.
func openFakeSession(t *testing.T, tr transport, vk virtualKey, backend string, extra map[string]any) (*liveClient, *fakeSession) {
	t.Helper()
	session := sessionFor(t, voiceModel, backend, extra)
	c := openLive(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
	s := fake.WaitSession(t, session["instructions"].(string))
	require.Equal(t, s.ID(), c.ProviderSessionID, "the client sees the provider's session id")
	require.Equal(t, string(tr), s.Transport(), "the session reaches the provider on the transport the app chose")
	s.WaitConnections(t, 1)
	return c, s
}

func TestAdmission_AnonymousIsRefusedBeforeUpgrade(t *testing.T) {
	requireFake(t)
	t.Parallel()
	_, status, err := dialLive(t, "/v1/live/sessions", nil)
	require.Error(t, err, "no credential: the upgrade itself is refused")
	assert.Equal(t, http.StatusUnauthorized, status)
}

func TestAdmission_UnknownVirtualKeyIsRefused(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		session := sessionFor(t, voiceModel, backendModel, nil)
		refusal := openRefused(t, tr, clientOptions{headers: map[string]string{"x-bf-vk": "sk-bf-does-not-exist"}, session: session})
		assert.NotEmpty(t, errorMessage(refusal))
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)), "nothing reaches the provider")
	})
}

func TestAdmission_VoiceModelNotAllowedByVirtualKey(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{allowedModels: []string{"gpt-4o-mini"}})
		session := sessionFor(t, voiceModel, backendModel, nil)
		refusal := openRefused(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		assert.Contains(t, strings.ToLower(errorMessage(refusal)), "model")
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)), "nothing reaches the provider")
	})
}

func TestAdmission_BackendModelNotAllowedByVirtualKey(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{allowedModels: []string{voiceModel}})
		session := sessionFor(t, voiceModel, backendModel, nil)
		refusal := openRefused(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		assert.NotEmpty(t, errorMessage(refusal), "the backend model is admitted with the session, not on first use")
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)), "nothing reaches the provider")
	})
}

func TestAdmission_BackendOnAnotherProviderIsRefused(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{})
		session := sessionFor(t, voiceModel, "anthropic/claude-sonnet-4-5", nil)
		refusal := openRefused(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		assert.Contains(t, errorMessage(refusal), "must be served by openai")
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)))
	})
}

func TestAdmission_ProviderPrefixesAreStrippedOnTheWire(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{})
		c, s := openFakeSession(t, tr, vk, "openai/"+backendModel, map[string]any{"model": "openai/" + voiceModel})
		assert.Equal(t, voiceModel, s.StartModel(), "OpenAI receives the bare voice model")
		assert.Equal(t, backendModel, s.StartBackend(), "OpenAI receives the bare backend model")
		assert.Equal(t, "Bearer sk-fake-live-upstream", s.Auth(), "the provider key, never the virtual key, goes upstream")
		c.CloseSession()
	})
}

func TestAdmission_DirectKeyGoesUpstream(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		// A direct key names no provider, and a bare voice model may resolve to azure.
		session := sessionFor(t, "openai/"+voiceModel, backendModel, nil)
		headers := map[string]string{"x-bf-direct-key": "true", "Authorization": "Bearer sk-direct-live"}
		c := openLive(t, tr, clientOptions{headers: headers, session: session})
		s := fake.WaitSession(t, session["instructions"].(string))
		assert.Equal(t, "Bearer sk-direct-live", s.Auth(), "the caller's own key goes upstream, not a registered one")
		c.CloseSession()
		row := findLiveLog(t, s.ID())
		assert.Equal(t, "header-provided", row.Get("selected_key_name").Str, "the log row names the caller's key")
	})
}

func TestAdmission_OpenAIIntegrationRouteServesSessions(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{})
		session := sessionFor(t, voiceModel, backendModel, nil)
		c := openLive(t, tr, clientOptions{path: "/openai/v1/live/sessions", headers: vkHeaders(vk), session: session})
		s := fake.WaitSession(t, session["instructions"].(string))
		assert.Equal(t, s.ID(), c.ProviderSessionID)
		c.CloseSession()
	})
}

// On /openai a model without a provider prefix runs where the session's attach and content routes
// default to, as file and batch creates do: Azure for the Azure OpenAI SDK, whose later attach then
// finds the session on Azure, else OpenAI. An Azure-only key names Azure with the azure/ prefix.
func TestAdmission_OpenAIRouteResolvesBareModelsAsControlRoutesDo(t *testing.T) {
	requireFake(t)
	t.Parallel()
	const azureSDK = "AzureOpenAI/Python 1.109.1"
	for _, tc := range []struct {
		name      string
		spec      virtualKeySpec
		userAgent string
		upstream  string // empty: refused, the route's OpenAI default is not allowed for the key
	}{
		{name: "an Azure-only key must name Azure", spec: virtualKeySpec{provider: "azure"}},
		{name: "OpenAI is the default when the key allows both", spec: virtualKeySpec{alsoProviders: []string{"azure"}}, upstream: "openai"},
		{name: "the Azure OpenAI SDK prefers Azure", spec: virtualKeySpec{alsoProviders: []string{"azure"}}, userAgent: azureSDK, upstream: "azure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, tr transport) {
				vk := createVirtualKey(t, tc.spec)
				headers := vkHeaders(vk)
				if tc.userAgent != "" {
					headers["User-Agent"] = tc.userAgent
				}
				session := sessionFor(t, voiceModel, backendModel, nil)
				opts := clientOptions{path: "/openai/v1/live/sessions", headers: headers, session: session}
				if tc.upstream == "" {
					assert.Contains(t, errorMessage(openRefused(t, tr, opts)), "Provider 'openai' is not allowed")
					return
				}
				c := openLive(t, tr, opts)
				s := fake.WaitSession(t, session["instructions"].(string))
				assert.Equal(t, tc.upstream, s.Upstream())
				if tr == webrtcTransport && tc.userAgent != "" {
					sideband, status, err := dialLive(t, "/openai/v1/live/sessions/"+s.ID()+"/attach", headers)
					require.NoError(t, err, "HTTP %d", status)
					assert.Equal(t, s.ID(), sideband.WaitFor("session.started").Get("session.id").Str, "the attach finds the session where it was created")
				}
				c.CloseSession()
				assert.Equal(t, tc.upstream, findLiveLog(t, s.ID()).Get("provider").Str)
			})
		})
	}
}

// An Azure session runs on the key's resource, under the deployment names the key's aliases give
// both models, and bills both.
func TestAdmission_AzureSessionRunsOnTheResourceDeployments(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		budget := 10.0
		vk := createVirtualKey(t, virtualKeySpec{provider: "azure", budgetUSD: &budget})
		session := sessionFor(t, "azure/"+voiceModel, backendModel, nil)
		c := openLive(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		s := fake.WaitSession(t, session["instructions"].(string))
		assert.Equal(t, s.ID(), c.ProviderSessionID)
		assert.Equal(t, "azure", s.Upstream(), "the session is created under /openai/v1/live on the resource")
		assert.Equal(t, "api-key fake-azure-key", s.Auth(), "the resource's api-key goes upstream")
		assert.Equal(t, azureVoiceDeployment, s.StartModel())
		assert.Equal(t, azureBackendDeployment, s.StartBackend(), "a bare backend model is the session provider's deployment")

		s.Play(delegation{ID: "item_1", ResponseID: "resp_1", Model: backendModel, Created: true, Input: 1000, Output: 100, Items: []string{messageItem("msg_1", "Done.")}})
		c.WaitFor("response.event")
		s.EmitUsage(42)
		c.WaitFor("session.usage.updated")
		settle()
		c.CloseSession()

		row := findLiveLog(t, s.ID())
		assert.Equal(t, "azure", row.Get("provider").Str)
		assert.Equal(t, 42.0, row.Get("live_session.voice_seconds").Float())
		require.Len(t, row.Get("live_session.delegations").Array(), 1)
		cost := 42*fakeVoiceCostPerSecond + 1000*fakeInputCostPerToken + 100*fakeOutputCostPerToken
		assert.InDelta(t, cost, row.Get("cost").Float(), 1e-9)
		waitBudgetUsage(t, vk.BudgetID, cost)
	})
}

func TestAdmission_WebRTCCreateIsValidatedAndAuthenticated(t *testing.T) {
	requireFake(t)
	t.Parallel()
	vk := createVirtualKey(t, virtualKeySpec{})
	status, raw, err := apiCall(http.MethodPost, "/v1/live/sessions", map[string]any{"session": map[string]any{"model": voiceModel}}, vkHeaders(vk))
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, status, "no transport: %s", raw)
	assert.Contains(t, string(raw), "transport")

	status, raw, err = apiCall(http.MethodPost, "/v1/live/sessions", map[string]any{"session": map[string]any{"model": voiceModel}, "transport": map[string]any{"type": "webrtc", "sdp": "v=0"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, status, "no credential: %s", raw)
}

// splitProvider is a second OpenAI-based provider on the fake with a key per model and one key
// for every model, so a virtual key can be limited to keys that serve one model each.
const splitProvider = "openai-split"

func TestAdmission_VirtualKeyKeysMustServeBothModels(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{provider: splitProvider, keyNames: []string{"split-voice", "split-backend"}})
		session := sessionFor(t, splitProvider+"/"+voiceModel, splitProvider+"/"+backendModel, nil)
		refusal := openRefused(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		assert.Contains(t, strings.ToLower(errorMessage(refusal)), "key", "no allowed key serves both models")
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)), "nothing reaches the provider")
	})
}

func TestAdmission_SessionUsesOnlyTheVirtualKeysKeys(t *testing.T) {
	requireFake(t)
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{provider: splitProvider, keyNames: []string{"split-voice", "split-backend"}})
		session := sessionFor(t, splitProvider+"/"+voiceModel, "", nil)
		c := openLive(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		s := fake.WaitSession(t, session["instructions"].(string))
		assert.Equal(t, "Bearer sk-fake-split-voice", s.Auth(), "the one allowed key that serves the voice model, not the provider's key for every model")
		s.WaitConnections(t, 1)
		c.CloseSession()
		row := findLiveLog(t, c.ProviderSessionID)
		assert.Equal(t, "split-voice", row.Get("selected_key_name").Str)
	})
}

// noLiveProvider is an OpenAI-based provider on the fake whose allowed requests leave live out.
const noLiveProvider = "openai-nolive"

func TestAdmission_ProviderWithoutLiveIsRefusedAsUnsupported(t *testing.T) {
	requireFake(t)
	t.Parallel()
	vk := createVirtualKey(t, virtualKeySpec{provider: noLiveProvider})
	session := sessionFor(t, noLiveProvider+"/"+voiceModel, "", nil)
	forEachTransport(t, func(t *testing.T, tr transport) {
		refusal := openRefused(t, tr, clientOptions{headers: vkHeaders(vk), session: session})
		assert.Equal(t, "unsupported_operation", refusal.Get("error.code").Str, "%s", refusal.Raw)
		assert.Contains(t, errorMessage(refusal), "not supported")
		if tr == wsTransport {
			assert.Equal(t, "invalid_request_error", refusal.Get("error.type").Str, "the provider's policy is the caller's problem, not a server fault: %s", refusal.Raw)
		}
		assert.Equal(t, 0, fake.SessionCount(session["instructions"].(string)), "nothing reaches the provider")
	})
}

// TestAdmission_LiveWebRTCVideoRTP uses the real gateway HTTP routes and a fake provider.
// 中文：通过实际的 Bifrost HTTP 接口建立会话，模拟上游接收 RTP，不消耗任何 OpenAI 额度。
// A received identical payload proves the camera track is not dropped or transcoded by the gateway.
func TestAdmission_LiveWebRTCVideoRTP(t *testing.T) {
	requireFake(t)
	for _, path := range []string{"/v1/live/sessions", "/openai/v1/live/sessions"} {
		t.Run(path, func(t *testing.T) {
			vk := createVirtualKey(t, virtualKeySpec{})
			camera, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
			}, "camera", "live-e2e")
			require.NoError(t, err)
			session := sessionFor(t, "openai/gpt-live-1.2", backendModel, nil)
			c := createWebRTCSession(t, clientOptions{
				path:    path,
				headers: vkHeaders(vk),
				session: session,
				camera:  camera,
			})
			s := fake.WaitSession(t, session["instructions"].(string))
			assert.Equal(t, "gpt-live-1.2", s.StartModel())
			s.WaitConnections(t, 1)
			payload := []byte{0x65, 0xab, 0xcd, 0x10}
			ticker := time.NewTicker(30 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			var got *rtp.Packet
			var sequence uint16
			for got == nil {
				select {
				case got = <-s.videoPackets:
				case <-ticker.C:
					sequence++
					require.NoError(t, camera.WriteRTP(&rtp.Packet{
						Header: rtp.Header{
							Version:        2,
							Marker:         true,
							SequenceNumber: sequence,
							Timestamp:      uint32(sequence) * 3000,
						},
						Payload: payload,
					}))
				case <-deadline.C:
					t.Fatal("camera RTP did not reach the fake OpenAI provider")
				}
			}
			assert.Equal(t, payload, got.Payload)
			assert.True(t, got.Marker)
			assert.Equal(t, uint32(got.SequenceNumber)*3000, got.Timestamp)
			c.CloseSession()
		})
	}
}

// TestAdmission_LiveWebRTCErrors checks both HTTP creation and established data-channel errors.
// 中文：同一测试覆盖会话创建失败与建立后的错误，验证实际网关不重写上游报错。
func TestAdmission_LiveWebRTCErrors(t *testing.T) {
	requireFake(t)
	for _, path := range []string{"/v1/live/sessions", "/openai/v1/live/sessions"} {
		t.Run(path, func(t *testing.T) {
			vk := createVirtualKey(t, virtualKeySpec{})
			opts := clientOptions{path: path, headers: vkHeaders(vk), session: sessionFor(t, voiceModel, backendModel, nil)}
			fake.SetRefuse(http.StatusTooManyRequests)
			t.Cleanup(func() { fake.SetRefuse(0) })
			c, status, body := offerWebRTCSession(t, opts)
			fake.SetRefuse(0)
			require.Nil(t, c)
			require.Equal(t, http.StatusTooManyRequests, status)
			require.Equal(t, rawWebRTCRefusal, string(body))

			c = createWebRTCSession(t, opts)
			s := fake.WaitSession(t, opts.session["instructions"].(string))
			s.WaitConnections(t, 1)
			event := `{ "type":"error", "event_id":"evt_raw", "error":{"type":"invalid_request_error","code":"future_code","message":"original","unknown":{"value":7}} }`
			s.Emit(event)
			require.Equal(t, event, c.WaitFor("error").Raw)
			s.Drop()
			// A gateway-detected transport ending also reaches the client before teardown.
			// 中文：连接非正常结束时，网关会尽力先送达自己的错误事件，再关闭下游。
			local := c.WaitFor("error")
			assert.NotEmpty(t, errorMessage(local))
			assert.NotEqual(t, event, local.Raw)
			c.WaitGone()
		})
	}
}

// TestAdmission_LiveVersionMatrix keeps the shared voice protocol working across model versions
// and both route families. 中文：1、1.1、1.2 使用相同音频转发通路，模型号不被替换。
func TestAdmission_LiveVersionMatrix(t *testing.T) {
	requireFake(t)
	for _, model := range []string{"gpt-live-1", "gpt-live-1.1", "gpt-live-1.2"} {
		t.Run(model, func(t *testing.T) {
			for _, path := range []string{"/v1/live/sessions", "/openai/v1/live/sessions"} {
				t.Run(path, func(t *testing.T) {
					for _, tr := range transports {
						t.Run(string(tr), func(t *testing.T) {
							vk := createVirtualKey(t, virtualKeySpec{})
							extra := map[string]any{"future_config": map[string]any{"enabled": true, "items": []any{1, "keep"}}}
							if model == "gpt-live-1.2" {
								extra["speech_eagerness"] = "low"
								extra["delegation"] = map[string]any{"type": "responses", "responses": map[string]any{
									"model": backendModel, "include_input_audio": true,
								}}
							}
							opts := clientOptions{path: path, headers: vkHeaders(vk), session: sessionFor(t, "openai/"+model, backendModel, extra)}
							c := openLive(t, tr, opts)
							s := fake.WaitSession(t, opts.session["instructions"].(string))
							assert.Equal(t, model, s.StartModel())
							start := s.WaitInbound(t, "session.start", 1)
							assert.JSONEq(t, `{"enabled":true,"items":[1,"keep"]}`, start.Get("session.future_config").Raw)
							if model == "gpt-live-1.2" {
								assert.Equal(t, "low", start.Get("session.speech_eagerness").Str)
								assert.True(t, start.Get("session.delegation.responses.include_input_audio").Bool())
							}
							// The fake accepts future commands, as a future upstream could. The relay
							// must not discard or reserialize them merely because its schema is older.
							// 中文：模拟未来命令与事件，验证上下游原始 JSON 均不被旧版结构体过滤。
							const command = `{ "type":"session.future.command", "event_id":"future_client", "extra":{"data":[true,7]} }`
							c.Send(command)
							assert.Equal(t, command, s.WaitInbound(t, "session.future.command", 1).Raw)
							const event = `{ "type":"session.future.event", "event_id":"future_server", "extra":[{"unknown":42}] }`
							s.Emit(event)
							assert.Equal(t, event, c.WaitFor("session.future.event").Raw)
							c.CloseSession()
						})
					}
				})
			}
		})
	}
}

// TestAdmission_LiveWebSocketHandshakeError covers the actual gateway after the downstream
// upgrade. 中文：上游握手 429 仍保留 HTTP 状态及错误正文，不变成 502。
func TestAdmission_LiveWebSocketHandshakeError(t *testing.T) {
	requireFake(t)
	for _, path := range []string{"/v1/live/sessions", "/openai/v1/live/sessions"} {
		t.Run(path, func(t *testing.T) {
			vk := createVirtualKey(t, virtualKeySpec{})
			fake.SetRefuse(http.StatusTooManyRequests)
			defer fake.SetRefuse(0)
			refusal := openRefused(t, wsTransport, clientOptions{path: path, headers: vkHeaders(vk), session: sessionFor(t, voiceModel, backendModel, nil)})
			assert.Equal(t, int64(429), refusal.Get("http_status").Int())
			assert.Equal(t, "the provider refused the session", refusal.Get("error.message").Str)
		})
	}
}

// TestAdmission_LiveWebRTCVideoVersionGuard rejects known audio-only model IDs without
// creating a provider session. 中文：旧模型带视频请求时应明确拒绝，不能静默降级或创建收费会话。
func TestAdmission_LiveWebRTCVideoVersionGuard(t *testing.T) {
	requireFake(t)
	for _, model := range []string{"gpt-live-1", "gpt-live-1.1"} {
		for _, path := range []string{"/v1/live/sessions", "/openai/v1/live/sessions"} {
			t.Run(model+path, func(t *testing.T) {
				vk := createVirtualKey(t, virtualKeySpec{})
				camera, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
					MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
					SDPFmtpLine: "packetization-mode=1;profile-level-id=42e01f",
				}, "camera", "live-version-guard")
				require.NoError(t, err)
				session := sessionFor(t, "openai/"+model, backendModel, nil)
				client, status, body := offerWebRTCSession(t, clientOptions{path: path, headers: vkHeaders(vk), session: session, camera: camera})
				require.Nil(t, client)
				assert.Equal(t, http.StatusBadRequest, status)
				assert.Contains(t, string(body), "does not support video input")
				assert.Zero(t, fake.SessionCount(session["instructions"].(string)))
			})
		}
	}
}

// Use the complete official startup message format, including a developer/user/assistant
// history, and verify the provider receives each message unchanged on both transports.
// 中文：使用官方完整消息格式，验证网关不重建或丢弃任何启动历史字段。
const liveHistoryInput = `[{"type":"message","role":"developer","content":[{"type":"input_text","text":"Keep replies brief."}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"我叫小明 🐱"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好，小明。"}]}]`

func TestAdmission_LiveHistoryInput(t *testing.T) {
	requireFake(t)
	forEachTransport(t, func(t *testing.T, tr transport) {
		vk := createVirtualKey(t, virtualKeySpec{})
		c, upstream := openFakeSession(t, tr, vk, "openai/"+backendModel, map[string]any{
			"model": "openai/" + voiceModel,
			"input": json.RawMessage(liveHistoryInput),
		})
		assert.JSONEq(t, liveHistoryInput, string(upstream.startInput))
		c.CloseSession()
	})
}

func TestAdmission_LiveWebRTCInstantConnect(t *testing.T) {
	requireFake(t)
	vk := createVirtualKey(t, virtualKeySpec{})
	session := sessionFor(t, "openai/"+voiceModel, backendModel, map[string]any{"input": json.RawMessage(liveHistoryInput)})
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	client := &liveClient{pc: pc, t: t}
	t.Cleanup(client.Close)
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)
	dc, err := pc.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	opened := client.bindWebRTCChannel(dc)
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	<-gathered
	body := map[string]any{"session": session, "transport": map[string]any{"type": "webrtc", "sdp": pc.LocalDescription().SDP}}
	status, raw, err := apiCall(http.MethodPost, "/v1/live/connections", body, vkHeaders(vk))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, status, "%s", raw)
	id := gjson.GetBytes(raw, "id").Str
	require.NotEmpty(t, id)
	answer := gjson.GetBytes(raw, "transport.sdp").Str
	require.NotEmpty(t, answer)
	require.False(t, gjson.GetBytes(raw, "session.id").Exists())
	upstream := fake.WaitSession(t, session["instructions"].(string))
	assert.JSONEq(t, liveHistoryInput, string(upstream.startInput))
	assert.Zero(t, upstream.Connections())
	other := createVirtualKey(t, virtualKeySpec{})
	status, _, err = apiCall(http.MethodPost, "/v1/live/connections/"+id, body, vkHeaders(other))
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, status)
	status, raw, err = apiCall(http.MethodPost, "/v1/live/connections/"+id, body, vkHeaders(vk))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, "%s", raw)
	assert.Equal(t, id, gjson.GetBytes(raw, "id").Str)
	assert.Equal(t, answer, gjson.GetBytes(raw, "transport.sdp").Str)
	assert.Zero(t, upstream.Connections(), "neither create nor refresh activates OpenAI")
	require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}))
	await(t, opened, "downstream ticket data channel")
	started := client.WaitFor("session.started")
	assert.Equal(t, upstream.ID(), started.Get("session.id").Str)
	client.CloseSession()

	// The provider now returns 201 for the used ticket. A new browser peer must receive a
	// new answer, and the first primary's credentials remain bound to the refresh.
	replacement, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	next := &liveClient{pc: replacement, t: t}
	t.Cleanup(next.Close)
	_, err = replacement.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)
	nextDC, err := replacement.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	nextOpened := next.bindWebRTCChannel(nextDC)
	offer, err = replacement.CreateOffer(nil)
	require.NoError(t, err)
	gathered = webrtc.GatheringCompletePromise(replacement)
	require.NoError(t, replacement.SetLocalDescription(offer))
	<-gathered
	body["transport"] = map[string]any{"type": "webrtc", "sdp": replacement.LocalDescription().SDP}
	status, raw, err = apiCall(http.MethodPost, "/v1/live/connections/"+id, body, vkHeaders(vk))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, status, "%s", raw)
	assert.NotEqual(t, id, gjson.GetBytes(raw, "id").Str)
	newAnswer := gjson.GetBytes(raw, "transport.sdp").Str
	assert.NotEqual(t, answer, newAnswer)
	require.NoError(t, replacement.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: newAnswer}))
	await(t, nextOpened, "replacement ticket data channel")
	replacementStarted := next.WaitFor("session.started")
	assert.NotEqual(t, upstream.ID(), replacementStarted.Get("session.id").Str)
	assert.JSONEq(t, liveHistoryInput, replacementStarted.Get("session.input").Raw)
	next.CloseSession()
}

// TestAdmission_LiveTicketRevocationDuringPreparation holds the provider response
// while the caller is removed, covering both a new ticket and a 201 replacement.
// 中文：在上游返回 SDP 之前撤销调用方，覆盖新建票据和 201 替换票据两条路径。
func TestAdmission_LiveTicketRevocationDuringPreparation(t *testing.T) {
	requireFake(t)
	for _, mode := range []string{"create", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			vk := createVirtualKey(t, virtualKeySpec{})
			session := sessionFor(t, "openai/"+voiceModel, "", nil)
			originalSession := sessionFor(t, "openai/"+voiceModel, "", map[string]any{"instructions": session["instructions"].(string) + "-original"})
			offerBody := func(session map[string]any) map[string]any {
				pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
				require.NoError(t, err)
				t.Cleanup(func() { _ = pc.Close() })
				_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
				require.NoError(t, err)
				_, err = pc.CreateDataChannel("oai-events", nil)
				require.NoError(t, err)
				offer, err := pc.CreateOffer(nil)
				require.NoError(t, err)
				gathered := webrtc.GatheringCompletePromise(pc)
				require.NoError(t, pc.SetLocalDescription(offer))
				<-gathered
				return map[string]any{"session": session, "transport": map[string]any{"type": "webrtc", "sdp": pc.LocalDescription().SDP}}
			}
			prepared := make(chan *fakeSession, 1)
			release := make(chan struct{})
			fake.mu.Lock()
			fake.beforeTicketAnswer = func(s *fakeSession, pc *webrtc.PeerConnection) {
				if s.marker == originalSession["instructions"].(string) || s.marker == session["instructions"].(string) {
					// The provider's waiting peer never opens a data channel, so the test owns its cleanup.
					// 中文：测试中上游等待连接没有打开数据通道，由测试释放其资源。
					t.Cleanup(func() { _ = pc.Close() })
				}
				if s.marker == session["instructions"].(string) {
					prepared <- s
					<-release
				}
			}
			fake.mu.Unlock()
			defer func() {
				close(release)
				fake.mu.Lock()
				fake.beforeTicketAnswer = nil
				fake.mu.Unlock()
			}()
			path := "/v1/live/connections"
			var original *fakeSession
			if mode == "replacement" {
				status, raw, err := apiCall(http.MethodPost, path, offerBody(originalSession), vkHeaders(vk))
				require.NoError(t, err)
				require.Equal(t, http.StatusCreated, status, "%s", raw)
				id := gjson.GetBytes(raw, "id").Str
				require.NotEmpty(t, id)
				path += "/" + id
				original = fake.WaitSession(t, originalSession["instructions"].(string))
				// Only the provider expires the ticket, so the refresh returns 201 rather than 200.
				// 中文：仅让模拟上游的票据失效，网关仍持有原等待连接，刷新时返回 201。
				original.Drop()
			}
			body := offerBody(session)
			type response struct {
				status int
				raw    []byte
				err    error
			}
			result := make(chan response, 1)
			go func() {
				status, raw, err := apiCall(http.MethodPost, path, body, vkHeaders(vk))
				result <- response{status, raw, err}
			}()
			var upstream *fakeSession
			select {
			case upstream = <-prepared:
			case <-time.After(frameTimeout):
				t.Fatal("provider did not prepare the ticket")
			}
			require.Zero(t, upstream.Connections())
			mustAPI(t, http.MethodDelete, "/api/governance/virtual-keys/"+vk.ID, nil)
			// Let the pending SDP response complete only after the key removal has returned.
			// 中文：确认密钥撤销完成后，才允许上游返回 SDP。
			release <- struct{}{}
			select {
			case res := <-result:
				require.NoError(t, res.err)
				require.Equal(t, http.StatusForbidden, res.status, "%s", res.raw)
				require.Contains(t, string(res.raw), "authorization was revoked")
			case <-time.After(frameTimeout):
				t.Fatal("gateway did not respond to the revoked caller")
			}
			require.Zero(t, upstream.Connections(), "the revoked caller never activates upstream")
			if original != nil {
				require.Zero(t, original.Connections(), "the replaced ticket must not activate")
			}
		})
	}
}
