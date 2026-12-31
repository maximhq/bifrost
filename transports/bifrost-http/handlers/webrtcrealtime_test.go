package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/azure"
	openaiProvider "github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// TestWebRTCRealtimeAudioCommitStartsOnlyTranscription checks manual and automatic response lifecycles.
func TestWebRTCRealtimeAudioCommitStartsOnlyTranscription(t *testing.T) {
	for _, provider := range []schemas.RealtimeProvider{&openaiProvider.OpenAIProvider{}, &azure.AzureProvider{}} {
		for _, mode := range []string{"manual", "automatic", "transcription"} {
			t.Run(fmt.Sprintf("%T/%s", provider, mode), func(t *testing.T) {
				gateway := newLiveOwnerTestGateway(t, nil)
				session := bfws.NewSession(nil)
				t.Cleanup(session.Close)
				messages := &realtimeWebRTCMessages{client: gateway.client, session: session, bifrostCtx: liveCallerCtx(t, ""), provider: provider, providerKey: schemas.OpenAI, model: "gpt-realtime-mini", transcriptionSession: mode == "transcription"}
				relay := &webrtcRelay{handler: messages}
				messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"input_audio_buffer.committed","item_id":"audio"}`), IsString: true})
				if mode == "transcription" {
					require.NotNil(t, session.PeekRealtimeTurnHooks(), "transcription admission starts at committed input")
					messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"audio","transcript":"hello"}`), IsString: true})
					require.Nil(t, session.PeekRealtimeTurnHooks(), "transcription completion must release the pipeline")
					return
				}
				require.Nil(t, session.PeekRealtimeTurnHooks(), "accepted audio is not an active response")
				if mode == "manual" {
					messages.fromBrowser(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"response.create"}`), IsString: true})
					require.Len(t, relay.pendingToUpstream, 1, "explicit generation must reach the provider")
					require.NotNil(t, session.PeekRealtimeTurnHooks())
				}
				started := session.PeekRealtimeTurnHooks()
				messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"response.created","response":{"id":"response"}}`), IsString: true})
				require.NotNil(t, session.PeekRealtimeTurnHooks(), "automatic generation must run admission hooks")
				if started != nil {
					require.Same(t, started, session.PeekRealtimeTurnHooks(), "provider acknowledgment must not start a second pipeline")
				}
				messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"response.done","response":{"id":"response","status":"completed"}}`), IsString: true})
				require.Nil(t, session.PeekRealtimeTurnHooks(), "response completion must release the pipeline")
			})
		}
	}
}

// TestWebRTCRealtimeLateTranscriptUsesPersistedLookup verifies the data-channel consumer uses pending-only updates.
func TestWebRTCRealtimeLateTranscriptUsesPersistedLookup(t *testing.T) {
	sink := &transcriptSink{}
	config := &lib.Config{}
	plugins := []schemas.LLMPlugin{sink}
	config.LLMPlugins.Store(&plugins)
	session := bfws.NewSession(nil)
	messages := &realtimeWebRTCMessages{session: session, config: config, provider: &openaiProvider.OpenAIProvider{}, providerKey: schemas.OpenAI, model: "realtime"}
	relay := &webrtcRelay{handler: messages}
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"conversation.item.added","item":{"id":"old","type":"message","role":"user","content":[{"type":"input_audio","transcript":null}]}}`), IsString: true})
	require.Len(t, session.ConsumeRealtimeTurnInputs(), 1)
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"conversation.item.added","item":{"id":"next","type":"message","role":"user","content":[{"type":"input_text","text":"next turn"}]}}`), IsString: true})
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"old","transcript":"late words"}`), IsString: true})
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: []byte(`{"type":"conversation.item.done","item":{"id":"old","type":"message","role":"user","content":[{"type":"input_audio","transcript":null}]}}`), IsString: true})
	require.Equal(t, 1, sink.calls)
	require.Equal(t, "old", sink.itemID)
	inputs := session.ConsumeRealtimeTurnInputs()
	require.Len(t, inputs, 1)
	require.Equal(t, "next", inputs[0].ItemID)
	// All native events still reach the browser; only server-side bookkeeping differs.
	require.Len(t, relay.pendingToDownstream, 4)
}

// TestWebRTCRealtimeProviderErrorPreserved keeps native errors and the data relay usable.
func TestWebRTCRealtimeProviderErrorPreserved(t *testing.T) {
	session := bfws.NewSession(nil)
	calls, cleanups := 0, 0
	session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{
		RequestID: "turn", StartedAt: time.Now(),
		PostHookRunner: func(_ *schemas.BifrostContext, response *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			calls++
			return response, err
		},
		Cleanup: func() { cleanups++ },
	})
	messages := &realtimeWebRTCMessages{session: session, provider: &openaiProvider.OpenAIProvider{}, providerKey: schemas.OpenAI, model: "realtime"}
	relay := &webrtcRelay{handler: messages}
	raw := []byte(`{"type":"error","event_id":"server_event","error":{"type":"invalid_request_error","code":"invalid_value","message":"recoverable","param":"response.output_modalities","event_id":"client_event","extra":true}}`)
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: raw, IsString: true})
	require.Equal(t, 1, calls)
	require.Equal(t, 1, cleanups)
	require.Len(t, relay.pendingToDownstream, 1)
	require.Equal(t, string(raw), string(relay.pendingToDownstream[0].payload))
	followup := []byte(`{"type":"response.done","response":{"status":"completed"}}`)
	messages.fromProvider(relay, webrtc.DataChannelMessage{Data: followup, IsString: true})
	require.Len(t, relay.pendingToDownstream, 2)
	require.Equal(t, string(followup), string(relay.pendingToDownstream[1].payload))
}

// TestWebRTCSetupErrorsNameTheBaseProvider pins that a refused SDP exchange reports base_provider in the
// body and in the header on both WebRTC routes for a custom provider, and in neither for a built-in one.
func TestWebRTCSetupErrorsNameTheBaseProvider(t *testing.T) {
	SetLogger(&mockLogger{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"Invalid SDP offer."}}`))
	}))
	t.Cleanup(upstream.Close)
	network := &schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true}
	providers := map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {NetworkConfig: network},
		"my-openai":    {NetworkConfig: network, CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI}},
	}
	keys := map[schemas.ModelProvider][]schemas.Key{}
	for name := range providers {
		keys[name] = []schemas.Key{{ID: string(name), Name: string(name), Value: *schemas.NewSecretVar("sk-test"), Weight: 1, Models: schemas.WhiteList{"*"}}}
	}
	config := libtest.FileOnly(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), providers, keys)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{Account: lib.NewBaseAccount(config), Logger: bifrost.NewNoOpLogger()})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	realtime, err := NewWebRTCRealtimeHandler(client, config)
	require.NoError(t, err)
	t.Cleanup(realtime.Close)
	live, err := NewWebRTCLiveHandler(client, config)
	require.NoError(t, err)
	t.Cleanup(live.Close)

	browser := newWebRTCTestPeer(t)
	_, err = browser.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)
	_, err = browser.pc.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	offer, err := browser.pc.CreateOffer(nil)
	require.NoError(t, err)
	sdp := gatheredSDP(t, browser.pc, offer)
	liveBody := func(provider string) []byte {
		body, err := json.Marshal(map[string]any{"session": map[string]any{"model": provider + "/gpt-live-1"}, "transport": map[string]any{"type": "webrtc", "sdp": sdp}})
		require.NoError(t, err)
		return body
	}

	for _, tc := range []struct{ provider, base string }{{"my-openai", "openai"}, {"openai", ""}} {
		for _, route := range []struct {
			name, uri, contentType string
			body                   []byte
			handle                 fasthttp.RequestHandler
		}{
			{"realtime", "/v1/realtime/calls?model=" + tc.provider + "/gpt-realtime", "application/sdp", []byte(sdp), realtime.handleRequest},
			{"live", "/v1/live/sessions", "application/json", liveBody(tc.provider), live.handleCreate},
		} {
			t.Run(tc.provider+"/"+route.name, func(t *testing.T) {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.SetRequestURI(route.uri)
				ctx.Request.Header.SetMethod(http.MethodPost)
				ctx.Request.Header.SetContentType(route.contentType)
				ctx.Request.SetBody(route.body)
				route.handle(ctx)
				body := ctx.Response.Body()
				require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(body))
				require.Equal(t, "Invalid SDP offer.", gjson.GetBytes(body, "error.message").String(), string(body))
				require.Equal(t, tc.provider, gjson.GetBytes(body, "extra_fields.routing_info.provider").String(), string(body))
				require.Equal(t, tc.base, gjson.GetBytes(body, "extra_fields.routing_info.base_provider").String(), string(body))
				require.Equal(t, tc.base != "", gjson.GetBytes(body, "extra_fields.routing_info.base_provider").Exists(), string(body))
				require.Equal(t, tc.base, string(ctx.Response.Header.Peek(lib.HeaderBifrostRoutingInfoBaseProvider)))
			})
		}
	}
}

// realtimeKeysForTest returns a live store and the shared tables on it, as AttachLiveStore
// creates them.
func realtimeKeysForTest(t *testing.T) (*livestore.Store, *lib.SharedTables) {
	t.Helper()
	live, err := livestore.New()
	if err != nil {
		t.Fatalf("livestore.New() error = %v", err)
	}
	t.Cleanup(live.Close)
	config := &lib.Config{}
	if err := config.AttachLiveStore(live); err != nil {
		t.Fatalf("AttachLiveStore() error = %v", err)
	}
	return live, config.SharedTables
}

type testHandlerStore struct {
	tables *lib.SharedTables
}

func (s testHandlerStore) GetHeaderMatcher() *lib.HeaderMatcher { return nil }
func (s testHandlerStore) GetStreamChunkInterceptor() lib.StreamChunkInterceptor {
	return nil
}
func (s testHandlerStore) GetAsyncJobExecutor() *logstore.AsyncJobExecutor  { return nil }
func (s testHandlerStore) GetAsyncJobResultTTL() int                        { return 0 }
func (s testHandlerStore) GetSharedTables() *lib.SharedTables               { return s.tables }
func (s testHandlerStore) GetMCPHeaderCombinedAllowlist() schemas.WhiteList { return nil }
func (s testHandlerStore) ShouldAllowPerRequestStorageOverride() bool       { return false }
func (s testHandlerStore) ShouldAllowPerRequestRawOverride() bool           { return false }
func (s testHandlerStore) ShouldAllowDirectKeys() bool                      { return false }
func (s testHandlerStore) ShouldSendExtraFieldsInHeaders() bool             { return false }
func (s testHandlerStore) ShouldCaptureClientIP() bool                      { return false }
func (s testHandlerStore) IsProviderConfigured(schemas.ModelProvider) bool  { return false }
func (s testHandlerStore) GetMCPExternalServerURL() string                  { return "" }
func (s testHandlerStore) GetMCPExternalClientURL() string                  { return "" }

func (s testHandlerStore) GetCustomProviderPassthrough(schemas.ModelProvider) (schemas.ModelProvider, bool, bool) {
	return "", false, false
}

func (s testHandlerStore) IsChatGPTPassthroughExcludedFromLimits() bool { return false }

func TestExtractRealtimeTokenFromAuth(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		setupHeaders *sessionHeaders
		want         string
	}{
		"authorization bearer": {setupHeaders: &sessionHeaders{authorization: "Bearer ek_auth"}, want: "ek_auth"},
		"virtual key header":   {setupHeaders: &sessionHeaders{virtualKey: "ek_vk"}, want: "ek_vk"},
		"api key header":       {setupHeaders: &sessionHeaders{apiKey: "ek_api"}, want: "ek_api"},
		"google api key":       {setupHeaders: &sessionHeaders{googAPIKey: "ek_google"}, want: "ek_google"},
		"authorization wins":   {setupHeaders: &sessionHeaders{authorization: "Bearer ek_auth", virtualKey: "ek_vk"}, want: "ek_auth"},
		"nil":                  {setupHeaders: nil, want: ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := extractRealtimeTokenFromAuth(test.setupHeaders); got != test.want {
				t.Fatalf("extractRealtimeTokenFromAuth() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestResolveRealtimeSDPTarget_BaseRouteRequiresProviderPrefix(t *testing.T) {
	var ctx fasthttp.RequestCtx
	cfg := &lib.Config{}
	_, _, _, _, err := resolveRealtimeSDPTarget(&ctx, cfg, "/v1/realtime", []byte(`{"model":"gpt-4o-realtime-preview"}`))
	if err == nil {
		t.Fatal("expected provider/model validation error")
	}
	if err.Error == nil || err.Error.Message != "session.model must use provider/model on /v1 realtime routes" {
		t.Fatalf("unexpected error: %#v", err)
	}
}

func TestResolveRealtimeSDPTarget_BaseRouteNormalizesModel(t *testing.T) {
	var ctx fasthttp.RequestCtx
	cfg := &lib.Config{}
	provider, model, normalized, transcriptionSession, err := resolveRealtimeSDPTarget(&ctx, cfg, "/v1/realtime", []byte(`{"model":"openai/gpt-4o-realtime-preview","voice":"alloy"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if transcriptionSession {
		t.Fatal("normal realtime session was classified as transcription")
	}
	if provider != schemas.OpenAI {
		t.Fatalf("expected provider %s, got %s", schemas.OpenAI, provider)
	}
	if model != "gpt-4o-realtime-preview" {
		t.Fatalf("unexpected normalized model: %s", model)
	}

	var root map[string]json.RawMessage
	if unmarshalErr := json.Unmarshal(normalized, &root); unmarshalErr != nil {
		t.Fatalf("failed to unmarshal normalized session: %v", unmarshalErr)
	}
	var sessionModel string
	if unmarshalErr := json.Unmarshal(root["model"], &sessionModel); unmarshalErr != nil {
		t.Fatalf("failed to unmarshal model: %v", unmarshalErr)
	}
	if sessionModel != "gpt-4o-realtime-preview" {
		t.Fatalf("unexpected marshaled model: %s", sessionModel)
	}
}

func TestResolveRealtimeSDPTarget_OpenAIRouteDefaultsProvider(t *testing.T) {
	var ctx fasthttp.RequestCtx
	cfg := &lib.Config{}
	provider, model, _, transcriptionSession, err := resolveRealtimeSDPTarget(&ctx, cfg, "/openai/v1/realtime", []byte(`{"model":"gpt-4o-realtime-preview"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if transcriptionSession {
		t.Fatal("normal OpenAI realtime session was classified as transcription")
	}
	if provider != schemas.OpenAI {
		t.Fatalf("expected provider %s, got %s", schemas.OpenAI, provider)
	}
	if model != "gpt-4o-realtime-preview" {
		t.Fatalf("unexpected model: %s", model)
	}
}

func TestParseCallsWebRTCRequest_RawSDPKeepsGARoute(t *testing.T) {
	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/openai/v1/realtime/calls?model=gpt-realtime")
	ctx.Request.Header.SetContentType("application/sdp")
	ctx.Request.SetBodyString("v=0\r\n")

	sdpOffer, provider, model, session, transcriptionSession, err := parseCallsWebRTCRequest(&ctx, &lib.Config{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if transcriptionSession {
		t.Fatal("raw SDP request was classified as transcription")
	}
	if sdpOffer != "v=0\r\n" {
		t.Fatalf("unexpected sdp offer: %q", sdpOffer)
	}
	if provider != schemas.OpenAI {
		t.Fatalf("expected provider %s, got %s", schemas.OpenAI, provider)
	}
	if model != "gpt-realtime" {
		t.Fatalf("unexpected model: %s", model)
	}
	if session != nil {
		t.Fatalf("expected nil session for raw SDP /calls request, got %s", string(session))
	}
}

func TestResolveRealtimeSDPTargetDedicatedTranscription(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	provider, model, normalized, transcriptionSession, err := resolveRealtimeSDPTarget(
		&ctx, &lib.Config{}, "/v1/realtime/calls",
		[]byte(`{"audio":{"input":{"transcription":{"model":"openai/gpt-4o-transcribe","language":"en"}}}}`),
	)
	if err != nil {
		t.Fatalf("resolveRealtimeSDPTarget() error = %v", err)
	}
	if !transcriptionSession {
		t.Fatal("expected dedicated transcription classification")
	}
	if provider != schemas.OpenAI || model != "gpt-4o-transcribe" {
		t.Fatalf("target = %s/%s, want openai/gpt-4o-transcribe", provider, model)
	}

	var session map[string]any
	if err := json.Unmarshal(normalized, &session); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if session["type"] != "transcription" {
		t.Fatalf("session.type = %v, want transcription", session["type"])
	}
	if _, ok := session["model"]; ok {
		t.Fatal("dedicated transcription session must not gain a root model")
	}
	transcription := session["audio"].(map[string]any)["input"].(map[string]any)["transcription"].(map[string]any)
	if transcription["model"] != "openai/gpt-4o-transcribe" || transcription["language"] != "en" {
		t.Fatalf("transcription = %#v, want original routing model and sibling fields", transcription)
	}
}

func TestResolveRealtimeSDPTargetRootModelPreservesNormalRealtime(t *testing.T) {
	t.Parallel()

	var ctx fasthttp.RequestCtx
	_, model, normalized, transcriptionSession, err := resolveRealtimeSDPTarget(
		&ctx, &lib.Config{}, "/v1/realtime/calls",
		[]byte(`{"model":"openai/gpt-realtime","audio":{"input":{"transcription":{"model":"openai/whisper-1"}}}}`),
	)
	if err != nil {
		t.Fatalf("resolveRealtimeSDPTarget() error = %v", err)
	}
	if transcriptionSession {
		t.Fatal("normal realtime with optional input transcription was classified as dedicated transcription")
	}
	if model != "gpt-realtime" {
		t.Fatalf("routing model = %q, want gpt-realtime", model)
	}

	var session map[string]any
	if err := json.Unmarshal(normalized, &session); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	transcription := session["audio"].(map[string]any)["input"].(map[string]any)["transcription"].(map[string]any)
	if transcription["model"] != "whisper-1" {
		t.Fatalf("nested transcription model = %v, want whisper-1", transcription["model"])
	}
}

func TestPinRealtimeSDPTranscriptionModelPreservesSession(t *testing.T) {
	t.Parallel()

	normalized, err := pinRealtimeSDPTranscriptionModel(
		[]byte(`{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"transcription":{"model":"openai/transcription-alias","language":"en"}}}}`),
		"gpt-4o-transcribe",
	)
	if err != nil {
		t.Fatalf("pinRealtimeSDPTranscriptionModel() error = %v", err)
	}
	var session map[string]any
	if err := json.Unmarshal(normalized, &session); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	input := session["audio"].(map[string]any)["input"].(map[string]any)
	transcription := input["transcription"].(map[string]any)
	if transcription["model"] != "gpt-4o-transcribe" || transcription["language"] != "en" {
		t.Fatalf("transcription = %#v, want alias-resolved model and preserved language", transcription)
	}
	if input["format"] == nil {
		t.Fatal("input format was not preserved")
	}
}

// The relay is the request kept alive, so the turns derived from it must find the grant the
// request was settled with; governance refuses a turn that carries none.
func TestNewRealtimeRelayContextCarriesRequestGrant(t *testing.T) {
	requestCtx, requestCancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer requestCancel()
	lib.RecordCredential(requestCtx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-relay"))

	relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
	defer relayCancel()

	if relayCtx.Grant() != requestCtx.Grant() {
		t.Fatal("relay context should carry the request's grant")
	}
	if got := relayCtx.Grant().Identity().Credential(); got.Value != "sk-bf-relay" {
		t.Fatalf("credential = %+v, want the request's virtual key", got)
	}

	bare, bareCancel := newRealtimeRelayContext(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	defer bareCancel()
	if bare.Grant() != nil {
		t.Fatal("relay of a request with no grant should carry none")
	}
}

// A session on an errors_only provider must carry the mode to every turn, through the relay too,
// so the logging plugin keeps raw payloads off successful turns.
func TestRealtimeRawModeReachesTurnContexts(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		storeRaw, errorsOnly bool
		want                 bool
	}{
		{"errors_only with store", true, true, true},
		{"all with store", true, false, false},
		{"errors_only without store", false, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			applyRealtimeRawStorageContext(requestCtx, tt.storeRaw)
			applyRealtimeRawModeContext(requestCtx, tt.errorsOnly)

			relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
			defer relayCancel()
			for _, base := range []*schemas.BifrostContext{requestCtx, relayCtx} {
				turn := newRealtimeTurnContext(base, "turn", "session", "", "", "", nil)
				applyRealtimeRawStorageContext(turn, shouldStoreRealtimeRawPayloads(base))
				if got, _ := turn.Value(schemas.BifrostContextKeyCaptureRawErrorsOnly).(bool); got != tt.want {
					t.Fatalf("%s = %v, want %v", schemas.BifrostContextKeyCaptureRawErrorsOnly, got, tt.want)
				}
				if got, _ := turn.Value(schemas.BifrostContextKeyCaptureRawRequest).(bool); got != tt.storeRaw {
					t.Fatalf("turn capture = %v, want %v: realtime input history is built from the raw request", got, tt.storeRaw)
				}
			}
		})
	}
}

// regionReportingProvider reports a fixed processing region, as an OpenAI provider pointed at a
// data residency endpoint does.
type regionReportingProvider struct{ region schemas.ProcessingRegion }

func (p regionReportingProvider) ProcessingRegion() schemas.ProcessingRegion { return p.region }

// TestUpstreamProcessingRegionReachesTurnContexts pins that the region recorded for a realtime
// session's upstream (on the session context for WebSocket, on the relay for WebRTC) reaches every
// turn context, including "no region", so core prices turns for the connection rather than the
// provider's configuration at turn time.
func TestUpstreamProcessingRegionReachesTurnContexts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		provider any
		want     schemas.ProcessingRegion
	}{
		{"regional endpoint", regionReportingProvider{schemas.ProcessingRegionEU}, schemas.ProcessingRegionEU},
		{"provider without a region", struct{}{}, schemas.ProcessingRegionNone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sessionCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			recordUpstreamProcessingRegion(sessionCtx, tt.provider)

			requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
			defer relayCancel()
			recordUpstreamProcessingRegion(relayCtx, tt.provider)

			for _, base := range []*schemas.BifrostContext{sessionCtx, relayCtx} {
				turn := newRealtimeTurnContext(base, "turn", "session", "", "", "", nil)
				got, ok := schemas.ProcessingRegionFromContext(turn)
				if !ok || got != tt.want {
					t.Fatalf("turn region = %d (recorded %v), want %d", got, ok, tt.want)
				}
			}
		})
	}
}

// The SDP exchange runs on the relay, so the resolved alias must reach it for per-alias provider
// overrides such as Azure's use_voice_live_endpoints.
func TestNewRealtimeRelayContextCarriesResolvedAlias(t *testing.T) {
	requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	alias := &schemas.ResolvedAlias{Key: "gpt-realtime-vl", Config: &schemas.AliasConfig{ModelID: "gpt-realtime"}}
	requestCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, alias)

	relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
	defer relayCancel()
	if got := schemas.GetResolvedAlias(relayCtx); got != alias {
		t.Fatalf("relay alias = %+v, want the request's", got)
	}
}

// A WebRTC turn is checked on a context derived from the relay, so the relay carries the caller's direct
// key: without it governance would hold each turn to what the configured keys serve.
func TestNewRealtimeRelayContextCarriesDirectKeyToTurns(t *testing.T) {
	t.Parallel()

	for _, direct := range []bool{true, false} {
		requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if direct {
			requestCtx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "header-provided"})
		}
		relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
		defer relayCancel()
		turnCtx := newRealtimeTurnContext(relayCtx, "", "session", "", realtimeTurnSourceEI, "", nil)
		if _, got := turnCtx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); got != direct {
			t.Errorf("request has a direct key: %v, turn has one: %v", direct, got)
		}
	}
}

// TestWebRTCRealtimeSessionFollowsTheCredential opens sessions through the HTTP handler, with real peers and
// the governance plugin, on a model the configured key does not serve. The virtual key allows every model,
// so on the caller's own key the session opens and its turns run. On the configured key admission refuses
// it before a key is selected, also through a client secret minted on that key and sent as a direct key.
func TestWebRTCRealtimeSessionFollowsTheCredential(t *testing.T) {
	SetLogger(&mockLogger{})
	const model = "gpt-realtime-mini"
	for _, tc := range []struct {
		name         string
		mintedOn     string // key the client secret was minted on; empty sends no client secret
		direct       bool
		wantUpstream string // credential the provider is sent; empty when the session must not open
	}{
		{name: "direct key", direct: true, wantUpstream: "Bearer caller-key"},
		{name: "configured key"},
		{name: "client secret minted on a configured key", mintedOn: "openai-key", direct: true},
		{name: "client secret minted on a direct key", mintedOn: "header-provided", direct: true, wantUpstream: "Bearer ek_upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := newWebRTCTestPeer(t)
			provider.pc.OnDataChannel(provider.bind)
			upstreamAuth := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamAuth <- r.Header.Get("Authorization")
				err := provider.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: r.FormValue("sdp")})
				var answer webrtc.SessionDescription
				if err == nil {
					answer, err = provider.pc.CreateAnswer(nil)
				}
				gathered := webrtc.GatheringCompletePromise(provider.pc)
				if err == nil {
					err = provider.pc.SetLocalDescription(answer)
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				<-gathered
				_, _ = w.Write([]byte(provider.pc.LocalDescription().SDP))
			}))
			t.Cleanup(upstream.Close)

			log := bifrost.NewNoOpLogger()
			catalog, err := modelcatalog.NewTestCatalog(nil)
			require.NoError(t, err)
			keys := []schemas.Key{{ID: "openai-key", Name: "openai-key", Models: schemas.WhiteList{"gpt-realtime"}, Value: *schemas.NewSecretVar("configured-key"), Weight: 1}}
			config := libtest.FileOnlyGovernance(t, libtest.WithSettings(t, &lib.Config{ModelCatalog: catalog}, libtest.Settings{
				Client: &configstore.ClientConfig{AllowDirectKeys: true, EnforceAuthOnInference: true},
			}), map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {
				NetworkConfig:            &schemas.NetworkConfig{BaseURL: upstream.URL, AllowPrivateNetwork: true},
				ConcurrencyAndBufferSize: &schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 10},
			}}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: keys}, &configstore.GovernanceConfig{VirtualKeys: []configtables.TableVirtualKey{{
				ID: "vk", Name: "vk", Value: *schemas.NewSecretVar("sk-bf-webrtc"), IsActive: new(true),
				ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, AllowAllKeys: true}},
			}}})
			catalog.SetKeyConfigForProvider(schemas.OpenAI, config.GetProviderKeys(schemas.OpenAI))
			catalog.UpsertLive(schemas.OpenAI, "openai-key", false, []string{"gpt-realtime"})
			plugin, err := governance.Init(t.Context(), nil, log, nil, config.LiveStore, catalog, nil)
			require.NoError(t, err)
			client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
				Account: lib.NewBaseAccount(config), Logger: log, ModelCatalog: catalog, LLMPlugins: []schemas.LLMPlugin{plugin},
			})
			require.NoError(t, err)
			t.Cleanup(client.Shutdown)
			handler, err := NewWebRTCRealtimeHandler(client, config)
			require.NoError(t, err)
			t.Cleanup(handler.Close)

			browser := newWebRTCTestPeer(t)
			_, err = browser.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
			require.NoError(t, err)
			channel, err := browser.pc.CreateDataChannel("oai-events", nil)
			require.NoError(t, err)
			browser.bind(channel)
			offer, err := browser.pc.CreateOffer(nil)
			require.NoError(t, err)

			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			require.NoError(t, writer.WriteField("sdp", gatheredSDP(t, browser.pc, offer)))
			require.NoError(t, writer.WriteField("session", `{"type":"realtime","model":"openai/`+model+`"}`))
			require.NoError(t, writer.Close())
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("/v1/realtime/calls")
			ctx.Request.Header.SetMethod(http.MethodPost)
			ctx.Request.Header.SetContentType(writer.FormDataContentType())
			ctx.Request.SetBody(body.Bytes())
			ctx.Request.Header.Set("x-bf-vk", "sk-bf-webrtc")
			if tc.direct {
				ctx.Request.Header.Set("x-bf-direct-key", "true")
				ctx.Request.Header.Set("Authorization", "Bearer caller-key")
			}
			if tc.mintedOn != "" {
				minted := &schemas.BifrostPassthroughResponse{Body: fmt.Appendf(nil, `{"value":"ek_upstream","expires_at":%d}`, time.Now().Add(time.Minute).Unix())}
				require.Nil(t, replaceAndCacheRealtimeEphemeralToken(config.SharedTables.RealtimeKeys, minted, tc.mintedOn, "sk-bf-webrtc"))
				var secret struct {
					Value string `json:"value"`
				}
				require.NoError(t, json.Unmarshal(minted.Body, &secret))
				ctx.Request.Header.Set("Authorization", "Bearer "+secret.Value)
			}

			handler.handleRequest(ctx)
			if tc.wantUpstream == "" {
				require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				require.Contains(t, string(ctx.Response.Body()), "Model '"+model+"' is not allowed")
				require.Empty(t, upstreamAuth, "a refused session must not reach the provider")
				return
			}
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, tc.wantUpstream, <-upstreamAuth)
			require.NoError(t, browser.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(ctx.Response.Body())}))
			browser.waitOpen(t)
			provider.waitOpen(t)

			browser.send(t, `{"type":"response.create"}`)
			select {
			case event := <-provider.messages:
				require.Contains(t, event, "response.create")
			case refusal := <-browser.messages:
				t.Fatalf("the turn was refused: %s", refusal)
			case <-time.After(10 * time.Second):
				t.Fatal("the turn never reached the provider")
			}
		})
	}
}

func TestNewRealtimeRelayContextCopiesValuesWithoutRequestCancellation(t *testing.T) {
	type metadataKey uint8
	const userKey metadataKey = 0
	const requestOnlyKey metadataKey = 1
	requestCtx, requestCancel := schemas.NewBifrostContextWithCancel(context.Background())
	requestCtx.SetValueForRealtimeTurns(userKey, "test-alice")
	requestCtx.SetValue(requestOnlyKey, "request-only")
	requestCtx.SetValueForRealtimeTurns(schemas.BifrostContextKeyTraceID, "dead-trace")
	requestCtx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	requestCtx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")
	requestCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk_test")

	relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
	defer relayCancel()

	requestCancel()
	requestCtx.SetValueForRealtimeTurns(userKey, "after-snapshot")
	if relayCtx.Value(userKey) != "test-alice" || relayCtx.Value(requestOnlyKey) != nil {
		t.Fatal("relay must snapshot opted-in metadata only")
	}
	if relayCtx.Value(schemas.BifrostContextKeyTraceID) != nil {
		t.Fatal("relay must not retain the setup trace")
	}
	turn := newRealtimeTurnContext(relayCtx, "turn", "session", "", "", "", nil)
	if turn.Value(userKey) != "test-alice" {
		t.Fatal("WebRTC turn lost the setup metadata")
	}

	select {
	case <-requestCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected request context to be cancelled")
	}

	select {
	case <-relayCtx.Done():
		t.Fatal("relay context should outlive cancelled request context")
	default:
	}

	if got := relayCtx.Value(schemas.BifrostContextKeyHTTPRequestType); got != schemas.RealtimeRequest {
		t.Fatalf("request type = %v, want %v", got, schemas.RealtimeRequest)
	}
	if got := relayCtx.Value(schemas.BifrostContextKeyIntegrationType); got != "openai" {
		t.Fatalf("integration type = %v, want %q", got, "openai")
	}
	if got := relayCtx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID); got != "vk_test" {
		t.Fatalf("virtual key id = %v, want %q", got, "vk_test")
	}
}

func TestParseRealtimeEventPreservesExtraParams(t *testing.T) {
	event, err := schemas.ParseRealtimeEvent([]byte(`{"type":"conversation.item.truncate","item_id":"item_123","content_index":0,"audio_end_ms":640}`))
	if err != nil {
		t.Fatalf("ParseRealtimeEvent() error = %v", err)
	}

	var itemID string
	if err := json.Unmarshal(event.ExtraParams["item_id"], &itemID); err != nil {
		t.Fatalf("json.Unmarshal(item_id) error = %v", err)
	}
	if itemID != "item_123" {
		t.Fatalf("item_id = %q, want %q", itemID, "item_123")
	}

	var contentIndex int
	if err := json.Unmarshal(event.ExtraParams["content_index"], &contentIndex); err != nil {
		t.Fatalf("json.Unmarshal(content_index) error = %v", err)
	}
	if contentIndex != 0 {
		t.Fatalf("content_index = %d, want 0", contentIndex)
	}
}

func TestExtractRealtimeBearerToken(t *testing.T) {
	var ctx fasthttp.RequestCtx
	ctx.Request.Header.Set("Authorization", "Bearer ek_test_123")

	if got := extractRealtimeBearerToken(&ctx); got != "ek_test_123" {
		t.Fatalf("extractRealtimeBearerToken() = %q, want %q", got, "ek_test_123")
	}
}

func TestLookupRealtimeEphemeralKeyMappingKeepsEntryUntilTTLExpiry(t *testing.T) {
	t.Parallel()

	_, tables := realtimeKeysForTest(t)
	store := tables.RealtimeKeys
	store.PutWithTTL(buildRealtimeEphemeralKeyMappingKey("ek_test_123"), lib.RealtimeKeyMapping{KeyID: "key_123", VirtualKey: "sk-bf-test"}, time.Minute)

	mapping, ok := lookupRealtimeEphemeralKeyMapping(store, "ek_test_123")
	if !ok {
		t.Fatal("expected mapping to be consumed")
	}
	if mapping.KeyID != "key_123" {
		t.Fatalf("mapping.KeyID = %q, want %q", mapping.KeyID, "key_123")
	}
	if mapping.VirtualKey != "sk-bf-test" {
		t.Fatalf("mapping.VirtualKey = %q, want %q", mapping.VirtualKey, "sk-bf-test")
	}

	if _, ok := store.Get(buildRealtimeEphemeralKeyMappingKey("ek_test_123")); !ok {
		t.Fatal("expected mapping to remain until TTL expiry")
	}
}

// TestCacheRealtimeEphemeralKeyMappingPreservesVirtualKeyThroughJSON checks that the cached
// mapping keeps the key, the virtual key and the provider's token, in the table and through its
// JSON form.
func TestCacheRealtimeEphemeralKeyMappingPreservesVirtualKeyThroughJSON(t *testing.T) {
	t.Parallel()

	_, source := realtimeKeysForTest(t)

	body, err := json.Marshal(map[string]any{
		"value":      "ek_test_replicated",
		"expires_at": time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp := &schemas.BifrostPassthroughResponse{Body: body}
	if bifrostErr := replaceAndCacheRealtimeEphemeralToken(source.RealtimeKeys, resp, "key_123", "sk-bf-test"); bifrostErr != nil {
		t.Fatalf("replaceAndCacheRealtimeEphemeralToken() error = %v", bifrostErr)
	}

	var rewritten struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(resp.Body, &rewritten); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	cached, ok := lookupRealtimeEphemeralKeyMapping(source.RealtimeKeys, rewritten.Value)
	if !ok {
		t.Fatal("expected cached mapping")
	}
	if cached.VirtualKey != "sk-bf-test" {
		t.Fatalf("cached.VirtualKey = %q, want %q", cached.VirtualKey, "sk-bf-test")
	}
	encoded, err := json.Marshal(cached)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var mapping lib.RealtimeKeyMapping
	if err := json.Unmarshal(encoded, &mapping); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if mapping.KeyID != "key_123" {
		t.Fatalf("mapping.KeyID = %q, want %q", mapping.KeyID, "key_123")
	}
	if mapping.VirtualKey != "sk-bf-test" {
		t.Fatalf("mapping.VirtualKey = %q, want %q", mapping.VirtualKey, "sk-bf-test")
	}
	if mapping.ProviderToken != "ek_test_replicated" {
		t.Fatalf("mapping.ProviderToken = %q, want %q", mapping.ProviderToken, "ek_test_replicated")
	}
}

func TestLookupRealtimeEphemeralKeyMapping_BackwardsCompatibleStringValue(t *testing.T) {
	t.Parallel()

	_, tables := realtimeKeysForTest(t)

	// Earlier versions wrote the bare key ID string.
	var legacy lib.RealtimeKeyMapping
	if err := json.Unmarshal([]byte(`" key_legacy "`), &legacy); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	tables.RealtimeKeys.PutWithTTL(buildRealtimeEphemeralKeyMappingKey("ek_test_legacy"), legacy, time.Minute)

	mapping, ok := lookupRealtimeEphemeralKeyMapping(tables.RealtimeKeys, "ek_test_legacy")
	if !ok {
		t.Fatal("expected legacy mapping to be consumed")
	}
	if mapping.KeyID != "key_legacy" {
		t.Fatalf("mapping.KeyID = %q, want %q", mapping.KeyID, "key_legacy")
	}
	if mapping.VirtualKey != "" {
		t.Fatalf("mapping.VirtualKey = %q, want empty", mapping.VirtualKey)
	}
}

func TestWebRTCRealtimeRelayCloseFinalizesActiveTurnHooks(t *testing.T) {
	t.Parallel()

	session := bfws.NewSession(nil)
	session.SetProviderSessionID("sess_provider_123")
	session.AddRealtimeInput("hello from user", `{"type":"conversation.item.added"}`)

	var (
		capturedErr *schemas.BifrostError
		cleanedUp   bool
	)
	session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{
		RequestID: "req_realtime_123",
		StartedAt: time.Now().Add(-time.Second),
		PostHookRunner: func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			capturedErr = err
			return result, nil
		},
		Cleanup: func() {
			cleanedUp = true
		},
	})

	relay := &webrtcRelay{handler: &realtimeWebRTCMessages{
		session:     session,
		providerKey: schemas.OpenAI,
		model:       "gpt-realtime",
	}}

	relay.close()

	if capturedErr == nil {
		t.Fatal("expected active turn to be finalized with an error on close")
	}
	if capturedErr.ExtraFields.RequestType != schemas.RealtimeRequest {
		t.Fatalf("request type = %q, want %q", capturedErr.ExtraFields.RequestType, schemas.RealtimeRequest)
	}
	if capturedErr.Error == nil || capturedErr.Error.Message != "realtime WebRTC session closed before turn completed" {
		t.Fatalf("error message = %#v, want realtime close message", capturedErr.Error)
	}
	if session.PeekRealtimeTurnHooks() != nil {
		t.Fatal("expected active realtime turn hooks to be cleared")
	}
	if !cleanedUp {
		t.Fatal("expected realtime hook cleanup to run")
	}
}

func TestResolveRealtimeWebRTCKeys_UnmappedEphemeralTokenStaysAnonymous(t *testing.T) {
	t.Parallel()

	_, store := realtimeKeysForTest(t)

	handler := &WebRTCRealtimeHandler{
		handlerStore: testHandlerStore{tables: store},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, "selected")
	bifrostCtx.SetValue(schemas.BifrostContextKeySelectedKeyName, "selected-name")
	bifrostCtx.SetValue(schemas.BifrostContextKeyAPIKeyID, "mapped-id")
	bifrostCtx.SetValue(schemas.BifrostContextKeyAPIKeyName, "mapped-name")

	authKey, selectedKey, err := handler.resolveRealtimeWebRTCKeys(bifrostCtx, schemas.OpenAI, "gpt-realtime", "ek_bf_test_unmapped", lib.RealtimeKeyMapping{}, false)
	if err != nil {
		t.Fatalf("resolveRealtimeWebRTCKeys() error = %v", err)
	}
	if got := authKey.Value.GetValue(); got != "ek_bf_test_unmapped" {
		t.Fatalf("auth key value = %q, want %q", got, "ek_bf_test_unmapped")
	}
	if selectedKey != nil {
		t.Fatalf("selectedKey = %#v, want nil", selectedKey)
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeySelectedKeyID); got != nil {
		t.Fatalf("selected key id context = %#v, want nil", got)
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeySelectedKeyName); got != nil {
		t.Fatalf("selected key name context = %#v, want nil", got)
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeyAPIKeyID); got != nil {
		t.Fatalf("api key id context = %#v, want nil", got)
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeyAPIKeyName); got != nil {
		t.Fatalf("api key name context = %#v, want nil", got)
	}
}

// TestResolveRealtimeWebRTCKeys_UnmappedEphemeralTokenOnAzureIsRefused pins the hand-off
// between the handler and the Azure provider: the bare key an unmapped ephemeral token
// resolves to carries no Azure config, and the provider answers that with a 400 instead of
// failing inside the session.
func TestResolveRealtimeWebRTCKeys_UnmappedEphemeralTokenOnAzureIsRefused(t *testing.T) {
	t.Parallel()

	_, store := realtimeKeysForTest(t)

	handler := &WebRTCRealtimeHandler{handlerStore: testHandlerStore{tables: store}}
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	authKey, selectedKey, err := handler.resolveRealtimeWebRTCKeys(bifrostCtx, schemas.Azure, "gpt-realtime", "ek_bf_test_unmapped", lib.RealtimeKeyMapping{}, false)
	if err != nil || selectedKey != nil || authKey.AzureKeyConfig != nil {
		t.Fatalf("resolveRealtimeWebRTCKeys() = (%#v, %#v, %v), want a bare key with no Azure config", authKey, selectedKey, err)
	}

	provider := &azure.AzureProvider{}
	if _, urlErr := provider.RealtimeWebSocketURL(nil, authKey, "gpt-realtime", ""); urlErr == nil || urlErr.StatusCode == nil || *urlErr.StatusCode != fasthttp.StatusBadRequest {
		t.Fatalf("RealtimeWebSocketURL() error = %#v, want a 400", urlErr)
	}
	answer, sdpErr := provider.ExchangeRealtimeWebRTCSDP(bifrostCtx, authKey, "gpt-realtime", "v=0", nil)
	if sdpErr == nil || sdpErr.StatusCode == nil || *sdpErr.StatusCode != fasthttp.StatusBadRequest || answer != "" {
		t.Fatalf("ExchangeRealtimeWebRTCSDP() = %q, %#v, want a 400 and no answer", answer, sdpErr)
	}
}

func TestApplyRealtimeEphemeralKeyMapping_RestoresVirtualKeyAndKeyID(t *testing.T) {
	t.Parallel()

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	applyRealtimeEphemeralKeyMapping(bifrostCtx, lib.RealtimeKeyMapping{
		KeyID:      "key_123",
		VirtualKey: "sk-bf-test",
	})

	if got := bifrostCtx.Value(schemas.BifrostContextKeyVirtualKey); got != "sk-bf-test" {
		t.Fatalf("virtual key context = %#v, want %q", got, "sk-bf-test")
	}
	if got := bifrostCtx.Value(schemas.BifrostContextKeyAPIKeyID); got != "key_123" {
		t.Fatalf("api key id context = %#v, want %q", got, "key_123")
	}
}

// A minted token sent as a direct key stays one only when a direct key minted it: a token minted on a
// configured key runs on that key, so it must be held to what the configured keys may serve.
func TestApplyRealtimeEphemeralKeyMapping_DirectKeyMarkerFollowsTheMint(t *testing.T) {
	t.Parallel()

	for mintedOn, wantDirect := range map[string]bool{"key_123": false, "": false, "header-provided": true} {
		bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		key, ok := lib.DirectKeyFromHeaders(directKeyStore{}, "true", "Bearer ek_bf_token", "", "")
		if !ok {
			t.Fatal("the token was not read as a direct key")
		}
		bifrostCtx.SetValue(schemas.BifrostContextKeyDirectKey, key)
		applyRealtimeEphemeralKeyMapping(bifrostCtx, lib.RealtimeKeyMapping{KeyID: mintedOn, VirtualKey: "sk-bf-test"})
		if _, direct := bifrostCtx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); direct != wantDirect {
			t.Errorf("minted on %q: direct key = %v, want %v", mintedOn, direct, wantDirect)
		}
	}
}

type directKeyStore struct{ lib.HandlerStore }

func (directKeyStore) ShouldAllowDirectKeys() bool { return true }

// malformedSimulcastOffer is a syntactically valid offer whose simulcast
// attribute carries an empty rid segment (`send ;`). Older pion releases
// indexed the empty segment and panicked inside SetRemoteDescription.
const malformedSimulcastOffer = "v=0\r\n" +
	"o=- 0 0 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"a=group:BUNDLE 0\r\n" +
	"a=msid-semantic: WMS\r\n" +
	"m=audio 9 UDP/TLS/RTP/SAVPF 0\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=rtcp:9 IN IP4 0.0.0.0\r\n" +
	"a=ice-ufrag:AAAA\r\n" +
	"a=ice-pwd:AAAAAAAAAAAAAAAAAAAAAA\r\n" +
	"a=fingerprint:sha-256 00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00\r\n" +
	"a=setup:actpass\r\n" +
	"a=mid:0\r\n" +
	"a=sendrecv\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=simulcast:send ;\r\n"

func TestSetRemoteDescription_MalformedSimulcastOfferDoesNotPanic(t *testing.T) {
	pc, err := newWebRTCPeerConnection()
	if err != nil {
		t.Fatalf("new peer connection: %v", err)
	}
	defer pc.Close()

	// Must return (error or nil), never unwind the goroutine.
	_ = setRemoteDescription(pc, webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: malformedSimulcastOffer})
}

func TestSetRemoteDescription_RecoversParserPanicAsError(t *testing.T) {
	// A nil peer connection panics inside pion before any parsing; the wrapper
	// must surface that as an error for the one request.
	err := setRemoteDescription(nil, webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "v=0\r\n"})
	if err == nil {
		t.Fatal("expected a recovered panic to surface as an error")
	}
	if !strings.Contains(err.Error(), "sdp rejected") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestRealtimeContextsCarryVirtualKeyMetadata pins the local copy of the governance plugin's
// virtual key metadata context key and checks both realtime paths carry it, so realtime log rows
// get the key's metadata like any other request.
func TestRealtimeContextsCarryVirtualKeyMetadata(t *testing.T) {
	if governanceVirtualKeyMetadataContextKey != schemas.BifrostContextKey("bifrost-governance-virtual-key-metadata") {
		t.Fatalf("governanceVirtualKeyMetadataContextKey = %q, must match the governance plugin's key", governanceVirtualKeyMetadataContextKey)
	}
	if !slices.Contains(realtimeMiddlewareKeys, any(governanceVirtualKeyMetadataContextKey)) {
		t.Fatal("realtimeMiddlewareKeys should snapshot the virtual key metadata")
	}

	requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	requestCtx.SetValue(governanceVirtualKeyMetadataContextKey, map[string]string{"cost_center": "cc-42"})
	relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
	defer relayCancel()
	got, _ := relayCtx.Value(governanceVirtualKeyMetadataContextKey).(map[string]string)
	if got["cost_center"] != "cc-42" {
		t.Fatalf("relay virtual key metadata = %#v, want the request's", got)
	}
}

// Realtime turns are logged on the relay, so it must carry every content-logging layer the request
// was stamped with, and the resolved marker, or a turn would resolve content differently from the
// request that opened the session.
func TestNewRealtimeRelayContextCarriesContentLoggingLayers(t *testing.T) {
	requestCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, key := range schemas.ContentLoggingContextKeys() {
		requestCtx.SetValue(key, true)
	}

	relayCtx, relayCancel := newRealtimeRelayContext(requestCtx)
	defer relayCancel()

	for _, key := range schemas.ContentLoggingContextKeys() {
		if got := relayCtx.Value(key); got != true {
			t.Errorf("%s = %v on the relay, want true", key, got)
		}
	}
}

// TestWebRTCRealtimeRefusesAModelTheKeyWasNotGranted pins the model question's place in the WebRTC
// relay: a key whose access does not grant the requested model is refused with governance's 403
// before a provider key is selected, and the SDP exchange never reaches the provider. A granted
// model still reaches the exchange.
func TestWebRTCRealtimeRefusesAModelTheKeyWasNotGranted(t *testing.T) {
	SetLogger(&mockLogger{})
	config := libtest.FileOnly(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: false}}),
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}},
		map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {{ID: "key-1", Name: "openai", Value: *schemas.NewSecretVar("sk-test"), Weight: 1, Models: []string{"*"}}}})
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    lib.NewBaseAccount(config),
		LLMPlugins: []schemas.LLMPlugin{modelLimitingRecorder{liveTurnRecorder: &liveTurnRecorder{}, provider: schemas.OpenAI, model: "gpt-realtime"}},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	config.SetBifrostClient(client)
	handler := &WebRTCRealtimeHandler{client: client, config: config, handlerStore: config}

	browser := newWebRTCTestPeer(t)
	_, err = browser.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)
	_, err = browser.pc.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	offer, err := browser.pc.CreateOffer(nil)
	require.NoError(t, err)
	browserOffer := gatheredSDP(t, browser.pc, offer)

	exchanges := 0
	exchange := func(*schemas.BifrostContext, schemas.Key, string, []byte) (string, *schemas.BifrostError) {
		exchanges++
		return "", newRealtimeWebRTCError(fasthttp.StatusBadGateway, "upstream_connection_error", "test exchange", nil)
	}

	denied := &fasthttp.RequestCtx{}
	handler.runWebRTCRelay(denied, &openaiProvider.OpenAIProvider{}, schemas.OpenAI, "gpt-realtime-mini", browserOffer, nil, false, exchange)
	require.Equal(t, fasthttp.StatusForbidden, denied.Response.StatusCode(), string(denied.Response.Body()))
	require.Zero(t, exchanges, "a model the key was not granted never reaches the provider's SDP exchange")

	granted := &fasthttp.RequestCtx{}
	handler.runWebRTCRelay(granted, &openaiProvider.OpenAIProvider{}, schemas.OpenAI, "gpt-realtime", browserOffer, nil, false, exchange)
	require.Equal(t, 1, exchanges, "a granted model still reaches the exchange")
}
