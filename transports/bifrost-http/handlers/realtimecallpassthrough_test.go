package handlers

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const (
	callGateway      schemas.ModelProvider = "call_gateway"
	callGatewayOff   schemas.ModelProvider = "call_gateway_off"
	callGatewayAzure schemas.ModelProvider = "call_gateway_azure"
)

// farGateway is the upstream a passthrough provider points at: another gateway that signals calls
// itself. It answers /v1/realtime/calls with a Location naming a new call and serves each call's
// sideband, recording what reached it.
type farGateway struct {
	url string

	mu       sync.Mutex
	offers   []string
	auths    []string
	sideband []string // call_id of each sideband handshake
	models   []string // model of each signaling request and sideband handshake, in order
	conns    []*ws.Conn
	frames   []string
}

func newFarGateway(t *testing.T) *farGateway {
	t.Helper()
	g := &farGateway{}
	upgrader := ws.FastHTTPUpgrader{CheckOrigin: func(*fasthttp.RequestCtx) bool { return true }, Subprotocols: []string{"realtime"}}
	r := router.New()
	r.POST("/v1/realtime/calls", func(ctx *fasthttp.RequestCtx) {
		g.mu.Lock()
		g.offers = append(g.offers, string(ctx.Request.Body()))
		g.auths = append(g.auths, string(ctx.Request.Header.Peek("Authorization")))
		g.models = append(g.models, string(ctx.QueryArgs().Peek("model")))
		id := "rtc_" + string(rune('a'+len(g.offers)-1))
		g.mu.Unlock()
		ctx.Response.Header.Set("Location", "/v1/realtime/calls/"+id)
		ctx.SetContentType("application/sdp")
		ctx.SetStatusCode(fasthttp.StatusCreated)
		ctx.SetBodyString("v=0 answer")
	})
	r.GET("/v1/realtime", func(ctx *fasthttp.RequestCtx) {
		callID, model := string(ctx.QueryArgs().Peek("call_id")), string(ctx.QueryArgs().Peek("model"))
		_ = upgrader.Upgrade(ctx, func(conn *ws.Conn) {
			defer conn.Close()
			g.mu.Lock()
			g.sideband = append(g.sideband, callID)
			g.models = append(g.models, model)
			g.conns = append(g.conns, conn)
			g.mu.Unlock()
			for {
				_, frame, err := conn.ReadMessage()
				if err != nil {
					return
				}
				g.mu.Lock()
				g.frames = append(g.frames, string(frame))
				g.mu.Unlock()
				if string(frame) == `{"type":"response.create"}` {
					_ = conn.WriteMessage(ws.TextMessage, []byte(`{"type":"response.done","response":{"id":"resp_`+strconv.Itoa(len(g.frames))+`","status":"completed","output":[],"usage":{"total_tokens":30,"input_tokens":10,"output_tokens":20}}}`))
				}
			}
		})
	})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// Bodies are kept as received, as the gateway's own server keeps them: a pre-parsed multipart form is
	// written back with its fields in random order.
	srv := &fasthttp.Server{Handler: r.Handler, KeepHijackedConns: true, DisablePreParseMultipartForm: true}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	g.url = "http://" + ln.Addr().String()
	return g
}

// respond sends one completed response of 30 tokens to every attached sideband, as a provider does.
func (g *farGateway) respond(t *testing.T, id string) {
	t.Helper()
	g.send(t, `{"type":"response.done","response":{"id":"`+id+`","status":"completed","output":[],"usage":{"total_tokens":30,"input_tokens":10,"output_tokens":20}}}`)
}

// send sends frame on every open sideband.
func (g *farGateway) send(t *testing.T, frame string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, conn := range g.conns {
		require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(frame)))
	}
}

func (g *farGateway) seen() (offers, sidebands, frames int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.offers), len(g.sideband), len(g.frames)
}

// callerPlugin resolves each request's virtual key the way governance does: sk-bf-a and sk-bf-b are
// two keys granted call_gateway/gpt-realtime only, sk-bf-all is granted every provider, and any other
// sk-bf- key resolves to nothing. It records every realtime turn the pipeline runs.
type callerPlugin struct {
	*liveTurnRecorder
	revoked *atomic.Bool // sk-bf-a resolves to nothing once set
}

func (p callerPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	vk, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	var permit schemas.Permit
	switch vk {
	case "sk-bf-a", "sk-bf-b":
		if vk == "sk-bf-a" && p.revoked.Load() {
			break
		}
		permit = modelLimitedTestPermit{provider: callGateway, model: "gpt-realtime"}
	case "sk-bf-all":
		permit = usableTestPermit{}
	}
	if permit != nil {
		g := ctx.Grant()
		if g == nil {
			g = grant.New()
			ctx.SetGrant(g)
		}
		g.SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, vk), nil, &schemas.EntityRef{ID: "vk-" + strings.TrimPrefix(vk, "sk-bf-")}, nil, nil, nil, nil))
		g.SetAccess(grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil))
	}
	return p.liveTurnRecorder.PreRequestHook(ctx, req)
}

type passthroughGateway struct {
	webrtc   *WebRTCRealtimeHandler
	ws       *WSRealtimeHandler
	recorder *liveTurnRecorder
	revoked  *atomic.Bool
	far      *farGateway
	config   *lib.Config
	url      string // ws://host of the gateway's realtime routes
}

// newPassthroughGateway boots the realtime handlers over a config whose call_gateway provider opted
// in to call passthrough and points at a far gateway; call_gateway_off is the same provider without
// the flag, and call_gateway_azure sets the flag on another base type.
func newPassthroughGateway(t *testing.T, enforceAuth bool, maxConns int) *passthroughGateway {
	t.Helper()
	recorder, revoked := &liveTurnRecorder{}, &atomic.Bool{}
	g := newPassthroughGatewayWith(t, enforceAuth, maxConns, nil, func(*lib.Config) schemas.LLMPlugin {
		return callerPlugin{recorder, revoked}
	})
	g.recorder, g.revoked = recorder, revoked
	return g
}

// newPassthroughGatewayWith is newPassthroughGateway with the virtual keys of gov and the plugin
// newPlugin builds over the config.
func newPassthroughGatewayWith(t *testing.T, enforceAuth bool, maxConns int, gov *configstore.GovernanceConfig, newPlugin func(*lib.Config) schemas.LLMPlugin) *passthroughGateway {
	t.Helper()
	SetLogger(&mockLogger{})
	far := newFarGateway(t)
	network := &schemas.NetworkConfig{BaseURL: far.url, DefaultRequestTimeoutInSeconds: 10}
	custom := func(base schemas.ModelProvider, optIn bool) configstore.ProviderConfig {
		return configstore.ProviderConfig{NetworkConfig: network, CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: base, RealtimeCallPassthrough: optIn}}
	}
	key := func(id string) []schemas.Key {
		return []schemas.Key{{ID: id, Name: id, Value: *schemas.NewSecretVar("operator-" + id), Weight: 1, Models: []string{"*"}}}
	}
	config := libtest.FileOnlyGovernance(t, libtest.WithSettings(t, &lib.Config{WebSocketConfig: &schemas.WebSocketConfig{MaxConnections: maxConns}}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: enforceAuth}}),
		map[schemas.ModelProvider]configstore.ProviderConfig{
			callGateway:      custom(schemas.OpenAI, true),
			callGatewayOff:   custom(schemas.OpenAI, false),
			callGatewayAzure: custom(schemas.Azure, true),
		},
		map[schemas.ModelProvider][]schemas.Key{callGateway: key("gw-key"), callGatewayOff: key("off-key"), callGatewayAzure: key("az-key")}, gov)
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    lib.NewBaseAccount(config),
		LLMPlugins: []schemas.LLMPlugin{newPlugin(config)},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	config.SetBifrostClient(client)
	webrtcHandler, err := NewWebRTCRealtimeHandler(client, config)
	require.NoError(t, err)
	pool := bfws.NewPool(nil)
	t.Cleanup(pool.Close)
	wsHandler, err := NewWSRealtimeHandler(client, config, pool)
	require.NoError(t, err)
	t.Cleanup(wsHandler.Close)

	r := router.New()
	wsHandler.RegisterRoutes(r)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &fasthttp.Server{Handler: r.Handler, KeepHijackedConns: true}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return &passthroughGateway{webrtc: webrtcHandler, ws: wsHandler, far: far, config: config, url: "ws://" + ln.Addr().String()}
}

// signal sends POST /v1/realtime/calls?model=<model> through handleCallsRequest with the given
// Authorization and returns the response.
func (g *passthroughGateway) signal(model, authorization string, contentType string, body []byte) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI("/v1/realtime/calls?model=" + model)
	ctx.Request.Header.SetContentType(contentType)
	if authorization != "" {
		ctx.Request.Header.Set("Authorization", authorization)
	}
	ctx.Request.SetBody(body)
	g.webrtc.handleCallsRequest(ctx)
	return ctx
}

func (g *passthroughGateway) openCall(t *testing.T, vk string) string {
	t.Helper()
	ctx := g.signal(string(callGateway)+"/gpt-realtime", "Bearer "+vk, "application/sdp", []byte("v=0 offer"))
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	location := string(ctx.Response.Header.Peek("Location"))
	return location[strings.LastIndexByte(location, '/')+1:]
}

// dialSideband attaches a call's sideband through the registered realtime route.
func (g *passthroughGateway) dialSideband(callID string, header http.Header) (*ws.Conn, *http.Response, error) {
	return ws.DefaultDialer.Dial(g.url+"/v1/realtime?model="+string(callGateway)+"/gpt-realtime&call_id="+callID, header)
}

func bearer(vk string) http.Header { return http.Header{"Authorization": {"Bearer " + vk}} }

// TestRealtimeCallSignalingThroughHandleCallsRequest drives POST /v1/realtime/calls through the
// handler: an opted-in provider's offer reaches the far gateway verbatim on the operator key and its
// 201, SDP answer and Location come back; a provider without the flag and one of another base type
// take the regular WebRTC path and never reach the far gateway's signaling.
func TestRealtimeCallSignalingThroughHandleCallsRequest(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)

	ctx := g.signal(string(callGateway)+"/gpt-realtime", "Bearer sk-bf-a", "application/sdp", []byte("v=0 offer"))
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, "v=0 answer", string(ctx.Response.Body()))
	require.Equal(t, "application/sdp", string(ctx.Response.Header.ContentType()))
	require.Equal(t, "/v1/realtime/calls/rtc_a", string(ctx.Response.Header.Peek("Location")))
	g.far.mu.Lock()
	require.Equal(t, []string{"v=0 offer"}, g.far.offers)
	require.Equal(t, []string{"Bearer operator-gw-key"}, g.far.auths)
	g.far.mu.Unlock()
	requests, responses := g.recorder.turns()
	require.Equal(t, 1, requests, "signaling runs one realtime turn")
	require.Equal(t, 1, responses)

	for _, provider := range []schemas.ModelProvider{callGatewayOff, callGatewayAzure} {
		// sk-bf-all may use every provider, so passthrough admission would accept the call: only the
		// dispatch keeps it on the regular path.
		ctx := g.signal(string(provider)+"/gpt-realtime", "Bearer sk-bf-all", "application/sdp", []byte("v=0 offer"))
		require.NotEqual(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "%s fell into passthrough", provider)
		offers, _, _ := g.far.seen()
		require.Equal(t, 1, offers, "%s must take the regular WebRTC path, not passthrough signaling", provider)
	}
}

// TestRealtimeCallSignalingAdmission pins the refusals on POST /v1/realtime/calls, each before the
// far gateway is reached: no credential with auth enforced, a client secret, a forged virtual key,
// a model the key was not granted, and a body naming another model than the query.
func TestRealtimeCallSignalingAdmission(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)
	multipartBody := func(session string) (string, []byte) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		require.NoError(t, w.WriteField("sdp", "v=0 offer"))
		require.NoError(t, w.WriteField("session", session))
		require.NoError(t, w.Close())
		return w.FormDataContentType(), buf.Bytes()
	}
	otherModelType, otherModelBody := multipartBody(`{"type":"realtime","model":"openai/gpt-realtime-pro"}`)
	sameModelType, sameModelBody := multipartBody(`{"type":"realtime","model":"` + string(callGateway) + `/gpt-realtime"}`)

	for _, tc := range []struct {
		name, model, auth, contentType string
		body                           []byte
		status                         int
	}{
		{"no credential", "gpt-realtime", "", "application/sdp", []byte("v=0 offer"), fasthttp.StatusUnauthorized},
		{"client secret", "gpt-realtime", "Bearer ek_secret", "application/sdp", []byte("v=0 offer"), fasthttp.StatusUnauthorized},
		{"forged virtual key", "gpt-realtime", "Bearer sk-bf-forged", "application/sdp", []byte("v=0 offer"), fasthttp.StatusUnauthorized},
		{"model not granted", "gpt-realtime-pro", "Bearer sk-bf-a", "application/sdp", []byte("v=0 offer"), fasthttp.StatusForbidden},
		{"body names another model", "gpt-realtime", "Bearer sk-bf-a", otherModelType, otherModelBody, fasthttp.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := g.signal(string(callGateway)+"/"+tc.model, tc.auth, tc.contentType, tc.body)
			require.Equal(t, tc.status, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			offers, _, _ := g.far.seen()
			require.Zero(t, offers, "a refused call never reaches the provider")
		})
	}

	ctx := g.signal(string(callGateway)+"/gpt-realtime", "Bearer sk-bf-a", sameModelType, sameModelBody)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "a body naming the query's model is accepted: %s", ctx.Response.Body())
	g.far.mu.Lock()
	require.Equal(t, []string{string(sameModelBody)}, g.far.offers, "an accepted body is forwarded as it was sent")
	g.far.mu.Unlock()
}

// TestRealtimeCallSidebandThroughHandleUpgrade drives the call_id sideband through the registered
// realtime route: only the key that opened the call may attach, a call the gateway never signaled is
// refused, a model the key was not granted is refused, and an attached sideband relays frames and
// meters each response.done through the realtime turn pipeline.
func TestRealtimeCallSidebandThroughHandleUpgrade(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)
	callID := g.openCall(t, "sk-bf-a")

	for _, tc := range []struct {
		name   string
		url    string
		header http.Header
		status int
	}{
		{"another key", "", bearer("sk-bf-b"), http.StatusForbidden},
		{"no credential", "", nil, http.StatusUnauthorized},
		{"client secret", "", bearer("ek_secret"), http.StatusUnauthorized},
		{"call never signaled", g.url + "/v1/realtime?model=" + string(callGateway) + "/gpt-realtime&call_id=rtc_other", bearer("sk-bf-a"), http.StatusForbidden},
		{"model not granted", g.url + "/v1/realtime?model=" + string(callGateway) + "/gpt-realtime-pro&call_id=" + callID, bearer("sk-bf-a"), http.StatusForbidden},
		{"another model than the call's", g.url + "/v1/realtime?model=" + string(callGateway) + "/gpt-realtime-mini&call_id=" + g.openCall(t, "sk-bf-all"), bearer("sk-bf-all"), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := tc.url
			if url == "" {
				url = g.url + "/v1/realtime?model=" + string(callGateway) + "/gpt-realtime&call_id=" + callID
			}
			conn, resp, err := ws.DefaultDialer.Dial(url, tc.header)
			if conn != nil {
				_ = conn.Close()
			}
			require.Error(t, err)
			require.NotNil(t, resp)
			require.Equal(t, tc.status, resp.StatusCode)
			_, sidebands, _ := g.far.seen()
			require.Zero(t, sidebands, "a refused sideband never reaches the provider")
		})
	}

	turnsBefore, _ := g.recorder.turns()
	conn, _, err := g.dialSideband(callID, bearer("sk-bf-a"))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(`{"type":"response.create"}`)))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, frame, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(frame), `"response.done"`)
	g.far.mu.Lock()
	require.Equal(t, []string{callID}, g.far.sideband)
	require.Equal(t, []string{`{"type":"response.create"}`}, g.far.frames)
	g.far.mu.Unlock()
	require.Eventually(t, func() bool {
		requests, responses := g.recorder.turns()
		return requests == turnsBefore+1 && responses == turnsBefore+1
	}, 5*time.Second, 10*time.Millisecond, "each response.done runs one metered turn")
	g.recorder.mu.Lock()
	usage := g.recorder.responses[len(g.recorder.responses)-1].ResponsesResponse.Usage
	g.recorder.mu.Unlock()
	require.NotNil(t, usage)
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 20, usage.OutputTokens)
}

// TestRealtimeCallSidebandRefusesARevokedKey pins that the owner record outlives the key but never
// admits it: a key that resolves to nothing after it opened a call cannot attach, with auth enforced
// or not.
func TestRealtimeCallSidebandRefusesARevokedKey(t *testing.T) {
	for enforceAuth, status := range map[bool]int{true: http.StatusUnauthorized, false: http.StatusForbidden} {
		g := newPassthroughGateway(t, enforceAuth, 10)
		callID := g.openCall(t, "sk-bf-a")
		g.revoked.Store(true)
		_, resp, err := g.dialSideband(callID, bearer("sk-bf-a"))
		require.ErrorIs(t, err, ws.ErrBadHandshake)
		require.Equal(t, status, resp.StatusCode, "enforceAuth=%v", enforceAuth)
		_, sidebands, _ := g.far.seen()
		require.Zero(t, sidebands)
	}
}

// realtimeCallForm is a multipart call body whose session field holds each of sessions in turn.
func realtimeCallForm(t *testing.T, sessions ...string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("sdp", "v=0 offer"))
	for _, session := range sessions {
		require.NoError(t, w.WriteField("session", session))
	}
	require.NoError(t, w.Close())
	return w.FormDataContentType(), buf.Bytes()
}

// TestRealtimeCallBodyModel pins that a signaling body is held to the model a receiving gateway would
// route it on: every spelling that would select another model is refused before the provider is
// reached, and an accepted body reaches the provider as it was sent.
func TestRealtimeCallBodyModel(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)
	const nested = `"audio":{"input":{"transcription":{"model":"openai/other"}}}`
	for _, tc := range []struct {
		name    string
		session string
		ok      bool
	}{
		{"root model", `{"model":"gpt-realtime"}`, true},
		{"root model with the provider", `{"model":"call_gateway/gpt-realtime"}`, true},
		{"no model", `{"type":"realtime"}`, true},
		{"root model beside a transcription model", `{"model":"gpt-realtime",` + nested + `}`, true},
		{"other root model", `{"model":"openai/other"}`, false},
		{"transcription model alone", `{` + nested + `}`, false},
		{"transcription model under keys of another case", `{"audio":{"INPUT":{"Transcription":{"model":"openai/other"}}}}`, false},
		{"repeated model", `{"model":"gpt-realtime","model":"openai/other"}`, false},
		{"repeated audio", `{"audio":{},` + nested + `}`, false},
		{"escaped model key", `{"model":"gpt-realtime","\u006dodel":"openai/other"}`, false},
		{"empty root model over a transcription model", `{"model":"",` + nested + `}`, false},
		{"model that is not a string", `{"model":["openai/other"]}`, false},
		{"session that is not an object", `["openai/other"]`, false},
	} {
		formType, form := realtimeCallForm(t, tc.session)
		for contentType, body := range map[string][]byte{
			formType:                          form,
			"Application/JSON; charset=utf-8": []byte(`{"sdp":"v=0 offer","session":` + tc.session + `}`),
		} {
			t.Run(tc.name+"/"+strings.ToLower(contentType[:strings.IndexByte(contentType, ';')]), func(t *testing.T) {
				before, _, _ := g.far.seen()
				ctx := g.signal(string(callGateway)+"/gpt-realtime", "Bearer sk-bf-a", contentType, body)
				after, _, _ := g.far.seen()
				if !tc.ok {
					require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
					require.Equal(t, before, after, "a refused body never reaches the provider")
					return
				}
				require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				g.far.mu.Lock()
				defer g.far.mu.Unlock()
				require.Equal(t, string(body), g.far.offers[len(g.far.offers)-1], "an accepted body is forwarded as it was sent")
			})
		}
	}

	twiceType, twice := realtimeCallForm(t, `{"model":"gpt-realtime"}`, `{"model":"openai/other"}`)
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	file, err := w.CreateFormFile("session", "session.json")
	require.NoError(t, err)
	_, err = file.Write([]byte(`{"model":"openai/other"}`))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	for _, tc := range []struct {
		name, contentType string
		body              []byte
	}{
		{"session field sent twice", twiceType, twice},
		{"session field sent as a file", w.FormDataContentType(), buf.Bytes()},
		{"repeated session key", "application/json", []byte(`{"session":{"model":"gpt-realtime"},"session":{"model":"openai/other"}}`)},
		{"model outside the session", "application/json", []byte(`{"model":"openai/other","session":{"model":"gpt-realtime"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, _, _ := g.far.seen()
			ctx := g.signal(string(callGateway)+"/gpt-realtime", "Bearer sk-bf-a", tc.contentType, tc.body)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			after, _, _ := g.far.seen()
			require.Equal(t, before, after)
		})
	}
}

// setAlias maps alias to model on call_gateway's key, as a saved key edit does.
func (g *passthroughGateway) setAlias(alias, model string) {
	keys := []schemas.Key{{ID: "gw-key", Name: "gw-key", Value: *schemas.NewSecretVar("operator-gw-key"), Weight: 1, Models: []string{"*"}, Aliases: schemas.KeyAliases{alias: {ModelID: model}}}}
	g.config.LiveStore.Views.ProviderKeyLists.Put(string(callGateway), &keys)
}

// TestRealtimeCallBodyModelFollowsTheKeyAlias pins that a body under an aliased query names the model
// the alias stands for, which is what the provider is asked for, and nothing else.
func TestRealtimeCallBodyModelFollowsTheKeyAlias(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)
	g.setAlias("voice", "openai/gpt-realtime")
	for model, status := range map[string]int{
		"openai/gpt-realtime": fasthttp.StatusCreated,
		"openai/other":        fasthttp.StatusBadRequest,
		"voice":               fasthttp.StatusBadRequest, // the provider would read it as a model of its own
	} {
		contentType, body := realtimeCallForm(t, `{"model":"`+model+`"}`)
		before, _, _ := g.far.seen()
		ctx := g.signal(string(callGateway)+"/voice", "Bearer sk-bf-all", contentType, body)
		require.Equal(t, status, ctx.Response.StatusCode(), "%s: %s", model, ctx.Response.Body())
		after, _, _ := g.far.seen()
		if status != fasthttp.StatusCreated {
			require.Equal(t, before, after, "%s: a refused body never reaches the provider", model)
			continue
		}
		g.far.mu.Lock()
		require.Equal(t, string(body), g.far.offers[len(g.far.offers)-1])
		g.far.mu.Unlock()
	}

	// The alias does not stand in for a grant: sk-bf-a was given gpt-realtime only.
	contentType, body := realtimeCallForm(t, `{"model":"openai/gpt-realtime"}`)
	before, _, _ := g.far.seen()
	ctx := g.signal(string(callGateway)+"/voice", "Bearer sk-bf-a", contentType, body)
	require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	after, _, _ := g.far.seen()
	require.Equal(t, before, after)
}

// newGovernedPassthroughGateway is newPassthroughGateway behind the real governance plugin, with the
// key sk-bf-limited, whose rate limit is "vk-limit", the key sk-bf-voice, which is given the model
// "voice" only and has the rate limit "voice-provider" on its use of the provider, and a rate limit per
// model of models named after the model. tokens reads what a rate limit was charged.
func newGovernedPassthroughGateway(t *testing.T, vkLimit int64, models ...string) (g *passthroughGateway, tokens func(limitID string) int64) {
	t.Helper()
	window, provider := "1h", string(callGateway)
	limit := func(id string, tokens int64) configtables.TableRateLimit {
		return configtables.TableRateLimit{ID: id, TokenMaxLimit: &tokens, TokenResetDuration: &window, TokenLastReset: time.Now()}
	}
	onKey, onProvider := limit("vk-limit", vkLimit), limit("voice-provider", 1000)
	gov := &configstore.GovernanceConfig{
		RateLimits: []configtables.TableRateLimit{onKey, onProvider},
		VirtualKeys: []configtables.TableVirtualKey{{
			ID: "vk-limited", Name: "limited", Value: *schemas.NewSecretVar("sk-bf-limited"), IsActive: new(true), RateLimitID: &onKey.ID, RateLimit: &onKey,
			ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{Provider: provider, AllowedModels: schemas.WhiteList{"*"}, AllowAllKeys: true}},
		}, {
			ID: "vk-voice", Name: "voice", Value: *schemas.NewSecretVar("sk-bf-voice"), IsActive: new(true),
			ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{Provider: provider, AllowedModels: schemas.WhiteList{"voice"}, AllowAllKeys: true, RateLimitID: &onProvider.ID, RateLimit: &onProvider}},
		}},
	}
	for _, model := range models {
		onModel := limit(model, 1000)
		gov.RateLimits = append(gov.RateLimits, onModel)
		gov.ModelConfigs = append(gov.ModelConfigs, configtables.TableModelConfig{ID: "config-" + model, ModelName: model, Provider: &provider, Scope: configtables.ModelConfigScopeGlobal, RateLimitID: &onModel.ID, RateLimit: &onModel})
	}
	var plugin *governance.GovernancePlugin
	g = newPassthroughGatewayWith(t, true, 10, gov, func(config *lib.Config) schemas.LLMPlugin {
		var err error
		plugin, err = governance.Init(t.Context(), nil, bifrost.NewNoOpLogger(), nil, config.LiveStore, nil, nil)
		require.NoError(t, err)
		return plugin
	})
	return g, func(limitID string) int64 {
		return plugin.GetGovernanceStore().GetGovernanceData(t.Context()).RateLimits[limitID].TokenCurrentUsage
	}
}

// TestRealtimeCallSidebandKeepsTheModelTheCallOpenedWith pins that an alias repointed while a call is
// open changes neither the model its sideband is dialed on nor the model its usage is charged to.
func TestRealtimeCallSidebandKeepsTheModelTheCallOpenedWith(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 1000, "model-a", "model-b")
	g.setAlias("voice", "model-a")
	ctx := g.signal(string(callGateway)+"/voice", "Bearer sk-bf-limited", "application/sdp", []byte("v=0 offer"))
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	g.setAlias("voice", "model-b")

	conn, _, err := ws.DefaultDialer.Dial(g.url+"/v1/realtime?model="+string(callGateway)+"/voice&call_id=rtc_a", bearer("sk-bf-limited"))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(`{"type":"response.create"}`)))
	require.Eventually(t, func() bool { return tokens("vk-limit") == 30 && tokens("model-a") == 30 }, 5*time.Second, 10*time.Millisecond, "charged to the model the call was opened with")
	require.Zero(t, tokens("model-b"), "charged to the alias's new model")
	g.far.mu.Lock()
	require.Equal(t, []string{"model-a", "model-a"}, g.far.models)
	g.far.mu.Unlock()
}

// TestRealtimeCallOnAnAliasOnlyGrant pins that a key given only an alias can open a call on it and
// attach the call's sideband, also once the alias stands for another model, that the usage is charged to
// the model the call was opened with and to the key's limit on the provider, and that the key still
// cannot name that model itself.
func TestRealtimeCallOnAnAliasOnlyGrant(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 1000, "model-a")
	g.setAlias("voice", "model-a")
	ctx := g.signal(string(callGateway)+"/model-a", "Bearer sk-bf-voice", "application/sdp", []byte("v=0 offer"))
	require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	ctx = g.signal(string(callGateway)+"/voice", "Bearer sk-bf-voice", "application/sdp", []byte("v=0 offer"))
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	for i, target := range []string{"model-a", "model-b"} {
		g.setAlias("voice", target)
		conn, _, err := ws.DefaultDialer.Dial(g.url+"/v1/realtime?model="+string(callGateway)+"/voice&call_id=rtc_a", bearer("sk-bf-voice"))
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(`{"type":"response.create"}`)))
		want := int64(30 * (i + 1))
		require.Eventually(t, func() bool { return tokens("model-a") == want && tokens("voice-provider") == want }, 5*time.Second, 10*time.Millisecond, "alias on %s", target)
		require.NoError(t, conn.Close())
	}
}

// TestRealtimeCallMetersAnEscapedResponseDone pins that a response.done whose type is spelled with
// JSON escapes is charged as the plain spelling is.
func TestRealtimeCallMetersAnEscapedResponseDone(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 1000)
	conn, _, err := g.dialSideband(g.openCall(t, "sk-bf-limited"), bearer("sk-bf-limited"))
	require.NoError(t, err)
	defer conn.Close()
	require.Eventually(t, func() bool { _, sidebands, _ := g.far.seen(); return sidebands == 1 }, 5*time.Second, 10*time.Millisecond)
	g.far.send(t, `{"type":"response\u002edone","response":{"id":"resp_a","status":"completed","output":[],"usage":{"total_tokens":30,"input_tokens":10,"output_tokens":20}}}`)
	require.Eventually(t, func() bool { return tokens("vk-limit") == 30 }, 5*time.Second, 10*time.Millisecond)
}

// TestRealtimeCallResponseOverTheLimitEndsEverySideband pins that a response over the limit, relayed to
// two sidebands of one call, sends both the refusal and closes both, and is charged once.
func TestRealtimeCallResponseOverTheLimitEndsEverySideband(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 30)
	callID := g.openCall(t, "sk-bf-limited")
	var conns []*ws.Conn
	for range 2 {
		conn, _, err := g.dialSideband(callID, bearer("sk-bf-limited"))
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
		conns = append(conns, conn)
	}
	require.Eventually(t, func() bool { _, sidebands, _ := g.far.seen(); return sidebands == 2 }, 5*time.Second, 10*time.Millisecond)
	g.far.respond(t, "resp_a")
	require.Eventually(t, func() bool { return tokens("vk-limit") == 30 }, 5*time.Second, 10*time.Millisecond)
	g.far.respond(t, "resp_b")
	for i, conn := range conns {
		for _, want := range []string{"resp_a", "resp_b", `"type":"error"`} {
			_, frame, err := conn.ReadMessage()
			require.NoError(t, err, "sideband %d", i)
			require.Contains(t, string(frame), want, "sideband %d", i)
		}
		_, _, err := conn.ReadMessage()
		require.True(t, ws.IsCloseError(err, ws.ClosePolicyViolation), "the refusal ends sideband %d: %v", i, err)
	}
	require.Eventually(t, func() bool { return tokens("vk-limit") >= 60 }, 5*time.Second, 10*time.Millisecond, "the refused response is charged")
	require.Never(t, func() bool { return tokens("vk-limit") != 60 }, 300*time.Millisecond, 10*time.Millisecond, "the refused response is charged once")
}

// TestRealtimeCallResponseIsChargedOncePerCall pins that a response relayed to two sidebands of one
// call is charged once, and the next response is charged again.
func TestRealtimeCallResponseIsChargedOncePerCall(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 1000)
	callID := g.openCall(t, "sk-bf-limited")
	var conns []*ws.Conn
	for range 2 {
		conn, _, err := g.dialSideband(callID, bearer("sk-bf-limited"))
		require.NoError(t, err)
		defer conn.Close()
		conns = append(conns, conn)
	}
	require.Eventually(t, func() bool { _, sidebands, _ := g.far.seen(); return sidebands == 2 }, 5*time.Second, 10*time.Millisecond)
	for i, id := range []string{"resp_a", "resp_b"} {
		g.far.respond(t, id)
		for _, conn := range conns {
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, frame, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Contains(t, string(frame), id, "every sideband receives the response")
		}
		want := int64(30 * (i + 1))
		require.Eventually(t, func() bool { return tokens("vk-limit") >= want }, 5*time.Second, 10*time.Millisecond)
		require.Never(t, func() bool { return tokens("vk-limit") != want }, 300*time.Millisecond, 10*time.Millisecond, "%s is charged once", id)
	}
}

// TestRealtimeCallSidebandChargesAResponseOverTheLimit runs the real governance plugin with a key
// whose token limit the first response exhausts: the second response.done is refused and ends the
// sideband, and its tokens are charged all the same, since the provider already produced it.
func TestRealtimeCallSidebandChargesAResponseOverTheLimit(t *testing.T) {
	g, tokens := newGovernedPassthroughGateway(t, 30)
	charged := func() int64 { return tokens("vk-limit") }

	callID := g.openCall(t, "sk-bf-limited")
	conn, _, err := g.dialSideband(callID, bearer("sk-bf-limited"))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	respond := func() {
		require.NoError(t, conn.WriteMessage(ws.TextMessage, []byte(`{"type":"response.create"}`)))
		_, frame, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(frame), `"response.done"`)
	}
	respond()
	require.Eventually(t, func() bool { return charged() == 30 }, 5*time.Second, 10*time.Millisecond, "the first response is charged")

	respond()
	_, frame, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(frame), `"error"`, "the refusal reaches the client")
	_, _, err = conn.ReadMessage()
	require.True(t, ws.IsCloseError(err, ws.ClosePolicyViolation), "the refusal ends the sideband: %v", err)
	require.Eventually(t, func() bool { return charged() == 60 }, 5*time.Second, 10*time.Millisecond, "the refused response's tokens are charged")
}

// TestPipeRealtimeCallInspectsAFrameTheClientDidNotTake pins that an upstream frame is inspected once
// whether or not the write to the client succeeded, so a completed response is metered when the
// client is gone.
func TestPipeRealtimeCallInspectsAFrameTheClientDidNotTake(t *testing.T) {
	pair := func() (server, peer *ws.Conn) {
		conns := make(chan *ws.Conn, 1)
		release := make(chan struct{})
		upgrader := ws.FastHTTPUpgrader{CheckOrigin: func(*fasthttp.RequestCtx) bool { return true }}
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
			_ = upgrader.Upgrade(ctx, func(conn *ws.Conn) { conns <- conn; <-release })
		}, KeepHijackedConns: true}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { close(release); _ = srv.Shutdown() })
		peer, _, err = ws.DefaultDialer.Dial("ws://"+ln.Addr().String(), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })
		return <-conns, peer
	}
	client, _ := pair()
	upstream, provider := pair()
	// A sent close frame makes every later write to the client fail while its read side stays open.
	require.NoError(t, client.WriteControl(ws.CloseMessage, nil, time.Now().Add(time.Second)))
	require.NoError(t, provider.WriteMessage(ws.TextMessage, []byte(`{"type":"response.done"}`)))
	var inspected []string
	pipeRealtimeCall(newRealtimeClientConn(client), newRealtimeClientConn(upstream), func(frame []byte) *schemas.BifrostError {
		inspected = append(inspected, string(frame))
		return nil
	})
	require.Equal(t, []string{`{"type":"response.done"}`}, inspected)
}

// TestCloseReasonKeepsWholeRunes pins that a reason over the close frame's limit is cut between
// characters: a peer refuses a close frame whose reason is not valid UTF-8.
func TestCloseReasonKeepsWholeRunes(t *testing.T) {
	ascii := strings.Repeat("a", maxCloseReasonBytes-1)
	require.Equal(t, ascii, closeReason(ascii+"é"))
	require.Equal(t, ascii+"b", closeReason(ascii+"bc"))
	require.True(t, utf8.ValidString(closeReason("bad \xff byte")))
}

// TestRealtimeCallSidebandSubprotocolCredential pins that a browser's subprotocol credential admits
// a sideband when auth is enforced, as it admits the regular realtime socket.
func TestRealtimeCallSidebandSubprotocolCredential(t *testing.T) {
	g := newPassthroughGateway(t, true, 10)
	callID := g.openCall(t, "sk-bf-a")
	conn, resp, err := g.dialSideband(callID, http.Header{"Sec-WebSocket-Protocol": {"realtime, openai-insecure-api-key.sk-bf-a"}})
	if resp != nil && err != nil {
		t.Fatalf("subprotocol credential refused with %d", resp.StatusCode)
	}
	require.NoError(t, err)
	_ = conn.Close()
}

// TestRealtimeCallSidebandHonorsTheConnectionLimit pins that sidebands count against the realtime
// connection limit and close with the handler.
func TestRealtimeCallSidebandHonorsTheConnectionLimit(t *testing.T) {
	g := newPassthroughGateway(t, true, 1)
	callID := g.openCall(t, "sk-bf-a")
	first, _, err := g.dialSideband(callID, bearer("sk-bf-a"))
	require.NoError(t, err)
	defer first.Close()
	require.Eventually(t, func() bool { return g.ws.sessions.Count() == 1 }, 5*time.Second, 10*time.Millisecond)

	second, _, err := g.dialSideband(callID, bearer("sk-bf-a"))
	require.NoError(t, err)
	defer second.Close()
	require.NoError(t, second.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, frame, err := second.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(frame), "rate_limit_exceeded")

	g.ws.Close()
	require.NoError(t, first.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		if _, _, err = first.ReadMessage(); err != nil {
			break
		}
	}
	var netErr net.Error
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "closing the handler ends the sideband, not the read deadline: %v", err)
}

// TestRealtimeCallCloseReportsTransportFailure pins that an upstream that drops without a close frame
// reaches the caller as 1011, not as a normal close.
func TestRealtimeCallCloseReportsTransportFailure(t *testing.T) {
	require.Equal(t, ws.FormatCloseMessage(ws.CloseInternalServerErr, "realtime call connection failed"), realtimeCallClose(&ws.CloseError{Code: ws.CloseAbnormalClosure}))
	require.Equal(t, ws.FormatCloseMessage(4001, "call ended"), realtimeCallClose(&ws.CloseError{Code: 4001, Text: "call ended"}))
	require.Equal(t, ws.FormatCloseMessage(ws.CloseNoStatusReceived, ""), realtimeCallClose(&ws.CloseError{Code: ws.CloseNoStatusReceived}))
}

// BenchmarkRealtimeCallDispatch measures what the passthrough check costs the realtime routes for a
// provider that did not opt in: POST /v1/realtime/calls and a WebSocket upgrade with a call_id.
func BenchmarkRealtimeCallDispatch(b *testing.B) {
	config := libtest.FileOnly(b, &lib.Config{}, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, nil)
	p := newRealtimeCallPassthrough(nil, config)
	calls := &fasthttp.RequestCtx{}
	calls.Request.SetRequestURI("/v1/realtime/calls?model=openai/gpt-realtime")
	sideband := &fasthttp.RequestCtx{}
	sideband.Request.SetRequestURI("/v1/realtime?model=openai/gpt-realtime&call_id=rtc_1")
	b.Run("signaling", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.target(calls)
		}
	})
	b.Run("sideband", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.sidebandTarget(sideband)
		}
	})
}
