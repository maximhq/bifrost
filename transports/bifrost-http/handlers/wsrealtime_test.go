package handlers

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fasthttp/router"
	ws "github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/valyala/fasthttp"
)

// stubRealtimeUpstream is an in-memory provider connection.
type stubRealtimeUpstream struct{ closed bool }

func (u *stubRealtimeUpstream) ReadMessage() (int, []byte, error) { return 0, nil, nil }
func (u *stubRealtimeUpstream) WriteMessage(int, []byte) error    { return nil }
func (u *stubRealtimeUpstream) Close() error                      { u.closed = true; return nil }

// connectorRealtimeProvider owns its realtime transport; the websocket methods must not be used.
type connectorRealtimeProvider struct {
	schemas.RealtimeProvider
	upstream *stubRealtimeUpstream
	model    string
	intent   string
}

func (p *connectorRealtimeProvider) ConnectRealtime(_ *schemas.BifrostContext, _ schemas.Key, model, intent string) (schemas.RealtimeUpstream, *schemas.BifrostError) {
	p.model, p.intent = model, intent
	return p.upstream, nil
}

func (p *connectorRealtimeProvider) RealtimeWebSocketURL(*schemas.BifrostContext, schemas.Key, string, string) (string, *schemas.BifrostError) {
	panic("a RealtimeConnector provider must not be dialed as a websocket")
}

// TestOpenRealtimeUpstreamPrefersProviderConnector pins that providers with their own realtime
// transport (Bedrock Nova Sonic) are connected through it instead of the websocket pool, which
// this handler deliberately leaves nil.
func TestOpenRealtimeUpstreamPrefersProviderConnector(t *testing.T) {
	provider := &connectorRealtimeProvider{upstream: &stubRealtimeUpstream{}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	upstream, release, bifrostErr := (&WSRealtimeHandler{}).openRealtimeUpstream(ctx, provider, schemas.Bedrock, schemas.Key{}, "amazon.nova-2-sonic-v1:0", "", nil, nil)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %+v", bifrostErr)
	}
	if upstream != provider.upstream || provider.model != "amazon.nova-2-sonic-v1:0" {
		t.Fatalf("connector was not used: upstream=%v model=%q", upstream, provider.model)
	}
	release()
	if !provider.upstream.closed {
		t.Fatal("release must close the provider connection")
	}
}

// bedrockRealtimeForwardAccount configures Bedrock with a forward_headers list, IAM credentials
// and a runtime endpoint pointed at a local HTTP/2 stand-in.
type bedrockRealtimeForwardAccount struct{ host string }

func (bedrockRealtimeForwardAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.Bedrock}, nil
}

func (a bedrockRealtimeForwardAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	if p != schemas.Bedrock {
		return nil, nil
	}
	return []schemas.Key{{ID: "bedrock-key", Models: schemas.WhiteList{"*"}, Weight: 1, BedrockKeyConfig: &schemas.BedrockKeyConfig{
		AccessKey: *schemas.NewSecretVar("AKIDEXAMPLE"), SecretKey: *schemas.NewSecretVar("secret"),
		Region: schemas.NewSecretVar("us-east-1"), Endpoints: &schemas.BedrockEndpoints{Runtime: schemas.NewSecretVar(a.host)},
	}}}, nil
}

func (a bedrockRealtimeForwardAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.ForwardHeaders = []string{"x-team-id"}
	networkConfig.InsecureSkipVerify = true
	networkConfig.AllowPrivateNetwork = true
	return &schemas.ProviderConfig{NetworkConfig: networkConfig, ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize}, nil
}

// TestOpenRealtimeUpstreamForwardsOnTheProviderConnector pins the provider-owned realtime
// transport (Bedrock Nova Sonic) to the same forward_headers rule as a WebSocket session: the
// listed client header reaches the provider's own request stream, an unlisted one does not, and
// the session context the relay turns derive from holds no selection afterwards.
func TestOpenRealtimeUpstreamForwardsOnTheProviderConnector(t *testing.T) {
	seen := make(chan http.Header, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Header.Clone():
		default:
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: bedrockRealtimeForwardAccount{host: strings.TrimPrefix(srv.URL, "https://")},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	provider, _ := client.GetProviderForSession(schemas.Bedrock)
	rtProvider, ok := provider.(schemas.RealtimeProvider)
	if !ok {
		t.Fatal("bedrock must be a realtime provider")
	}
	keys, _ := bedrockRealtimeForwardAccount{host: strings.TrimPrefix(srv.URL, "https://")}.GetKeysForProvider(context.Background(), schemas.Bedrock)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	candidates := schemas.NewForwardCandidates(2)
	candidates.Add("x-team-id", "t1")
	candidates.Add("x-unlisted", "u")
	ctx.SetForwardCandidates(candidates)

	h := &WSRealtimeHandler{client: client}
	upstream, release, bifrostErr := h.openRealtimeUpstream(ctx, rtProvider, schemas.Bedrock, keys[0], "amazon.nova-2-sonic-v1:0", "", nil, nil)
	if bifrostErr != nil {
		t.Fatalf("connect: %+v", bifrostErr.Error)
	}
	defer release()
	if ctx.ForwardedHeaders() != nil {
		t.Fatal("the selection must ride on the provider's request stream alone, never on the session context")
	}
	if err := upstream.WriteMessage(ws.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-seen:
		if got.Get("X-Team-Id") != "t1" || got.Get("X-Unlisted") != "" {
			t.Fatalf("the listed client header must reach the provider's stream and nothing else: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the provider stream never opened")
	}
}

// failedRealtimeUpstream is a provider connection whose reads fail with err.
type failedRealtimeUpstream struct {
	stubRealtimeUpstream
	err error
}

func (u *failedRealtimeUpstream) ReadMessage() (int, []byte, error) { return 0, nil, u.err }

// TestRelayRealtimeProviderToClientReportsOnlyRealUpstreamFailures pins that an upstream read error
// reaches the client only when the provider failed: not when the gateway is tearing the session
// down itself, and not when a provider-owned transport (Bedrock) signals its stream ended, which it
// does with io.EOF after any failure has already been sent in-band, unless it ends mid-turn.
func TestRelayRealtimeProviderToClientReportsOnlyRealUpstreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    schemas.RealtimeProvider // nil is a pooled websocket provider
		readErr     error
		tearingDown bool
		turnActive  bool
		inputQueued bool // user input recorded, but the provider has not opened its response yet
		wantError   bool
	}{
		{name: "websocket provider dropped", readErr: net.ErrClosed, wantError: true},
		{name: "gateway ended the session", readErr: net.ErrClosed, tearingDown: true},
		{name: "connector stream ended", provider: &connectorRealtimeProvider{}, readErr: io.EOF},
		{name: "connector closed", provider: &connectorRealtimeProvider{}, readErr: net.ErrClosed},
		{name: "connector stream ended mid-turn", provider: &connectorRealtimeProvider{}, readErr: io.EOF, turnActive: true, wantError: true},
		{name: "connector stream ended with input awaiting a response", provider: &connectorRealtimeProvider{}, readErr: io.EOF, inputQueued: true, wantError: true},
		{name: "gateway ended a connector session mid-turn", provider: &connectorRealtimeProvider{}, readErr: net.ErrClosed, tearingDown: true, turnActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, client, cleanup := dialRealtimeTestConn(t)
			defer cleanup()
			clientConn := newRealtimeClientConn(serverConn)
			session, err := bfws.NewSessionManager(1).Create(serverConn)
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			if tc.tearingDown {
				clientConn.closeDone()
			}
			if tc.inputQueued {
				session.RecordRealtimeInput("item_1", "What is the capital of France?", `{"type":"conversation.item.create"}`)
			}
			if tc.turnActive {
				session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{RequestID: "turn", StartedAt: time.Now(), PostHookRunner: func(_ *schemas.BifrostContext, _ *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					return nil, err
				}})
			}

			_ = (&WSRealtimeHandler{}).relayRealtimeProviderToClient(clientConn, session, &failedRealtimeUpstream{err: tc.readErr}, tc.provider, ctx, schemas.OpenAI, "gpt-realtime", schemas.Key{}, false)

			_ = client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			_, frame, readErr := client.ReadMessage()
			if gotError := readErr == nil; gotError != tc.wantError {
				t.Fatalf("client received an error frame: %v, want %v (frame %s, read error %v)", gotError, tc.wantError, frame, readErr)
			}
		})
	}
}

// TestRelayRealtimeProviderToClientBlamesTheTurnOnTheRightSide pins how a turn in progress is ended
// when the upstream read fails: as a provider failure only when the provider dropped, and as a
// client-side end when the gateway closed the upstream itself while tearing the session down.
func TestRelayRealtimeProviderToClientBlamesTheTurnOnTheRightSide(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tearingDown bool
		wantStatus  int
		wantCode    string
	}{
		{name: "provider dropped", wantStatus: 502, wantCode: "upstream_connection_error"},
		{name: "gateway ended the session", tearingDown: true, wantStatus: 499, wantCode: "client_closed_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, _, cleanup := dialRealtimeTestConn(t)
			defer cleanup()
			clientConn := newRealtimeClientConn(serverConn)
			session, err := bfws.NewSessionManager(1).Create(serverConn)
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			var ended *schemas.BifrostError
			session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{RequestID: "turn", StartedAt: time.Now(), PostHookRunner: func(_ *schemas.BifrostContext, _ *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				ended = err
				return nil, err
			}})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			if tc.tearingDown {
				clientConn.closeDone()
			}

			_ = (&WSRealtimeHandler{}).relayRealtimeProviderToClient(clientConn, session, &failedRealtimeUpstream{err: net.ErrClosed}, nil, ctx, schemas.OpenAI, "gpt-realtime", schemas.Key{}, false)

			if ended == nil || ended.StatusCode == nil || ended.Error == nil || ended.Error.Code == nil {
				t.Fatalf("the turn was not ended with an error: %+v", ended)
			}
			if *ended.StatusCode != tc.wantStatus || *ended.Error.Code != tc.wantCode {
				t.Fatalf("turn ended as %d %s, want %d %s", *ended.StatusCode, *ended.Error.Code, tc.wantStatus, tc.wantCode)
			}
		})
	}
}

// TestResolveRealtimeTargetAzurePaths pins that the Azure realtime paths read Voice Live's model and Azure
// OpenAI's deployment selectors without choosing a provider: a bare model is left for routing, and a
// provider prefix still picks its provider.
func TestResolveRealtimeTargetAzurePaths(t *testing.T) {
	for _, tc := range []struct {
		path, model, deployment string
		wantProvider            schemas.ModelProvider
		wantModel               string
	}{
		{"/azure/voice-live/realtime", "gpt-realtime", "", "", "gpt-realtime"},
		{"/voice-live/realtime", "gpt-realtime-vl", "", "", "gpt-realtime-vl"},
		{"/azure/openai/realtime", "", "gpt-realtime", "", "gpt-realtime"},
		{"/azure/openai/v1/realtime", "openai/gpt-realtime", "", schemas.OpenAI, "gpt-realtime"},
		{"/v1/realtime", "gpt-realtime", "", "", "gpt-realtime"},
	} {
		provider, model, err := resolveRealtimeTarget(nil, nil, tc.path, tc.model, tc.deployment)
		if err != nil || provider != tc.wantProvider || model != tc.wantModel {
			t.Errorf("%s: %q %q %v, want %q %q", tc.path, provider, model, err, tc.wantProvider, tc.wantModel)
		}
	}
}

// TestRealtimeIntegrationTypeForPath pins the integration a realtime path reports to routing, which the
// model catalog uses to prefer that integration's provider for a bare model.
func TestRealtimeIntegrationTypeForPath(t *testing.T) {
	for path, want := range map[string]string{
		"/openai/v1/realtime":        "openai",
		"/azure/voice-live/realtime": "azure",
		"/voice-live/realtime":       "azure",
		"/azure/openai/realtime":     "azure",
		"/v1/realtime":               "",
	} {
		if got := realtimeIntegrationTypeForPath(path); got != want {
			t.Errorf("realtimeIntegrationTypeForPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestWSRealtimeRegistersAzurePaths pins the WebSocket paths Azure clients build from a resource endpoint.
func TestWSRealtimeRegistersAzurePaths(t *testing.T) {
	r := router.New()
	(&WSRealtimeHandler{}).RegisterRoutes(r)
	for _, path := range []string{"/azure/voice-live/realtime", "/voice-live/realtime", "/azure/openai/realtime", "/azure/openai/v1/realtime"} {
		if handler, _ := r.Lookup(fasthttp.MethodGet, path, &fasthttp.RequestCtx{}); handler == nil {
			t.Errorf("%s is not registered", path)
		}
	}
}

// An ElevenLabs client's sockets are served under the /elevenlabs base URL its SDK is given, and their sessions are
// ElevenLabs' unless the model names another provider.
func TestElevenlabsSocketsAreServedUnderTheBaseURL(t *testing.T) {
	r := router.New()
	(&WSRealtimeHandler{}).RegisterRoutes(r)
	(&WSSpeechSessionHandler{}).RegisterRoutes(r)
	for _, path := range []string{"/elevenlabs/v1/speech-to-text/realtime", "/elevenlabs/v1/text-to-dialogue/stream-input"} {
		if handler, _ := r.Lookup(fasthttp.MethodGet, path, &fasthttp.RequestCtx{}); handler == nil {
			t.Errorf("%s is not served", path)
		}
		if got := realtimeDefaultProviderForPath(path); got != schemas.Elevenlabs {
			t.Errorf("%s defaults to %q, want elevenlabs", path, got)
		}
	}
	if !isRealtimeTransportEndpoint("/elevenlabs/v1/speech-to-text/realtime") {
		t.Error("the Scribe socket is not a realtime transport endpoint, so the auth middleware would answer it as plain HTTP")
	}
}

// The Google GenAI SDK in Vertex mode dials the Vertex AI service name, under the same prefix as the Gemini API path, and
// its sessions are Vertex's unless the model names another provider.
func TestRealtimeServesTheVertexLivePathsOfTheGenAIRoute(t *testing.T) {
	r := router.New()
	(&WSRealtimeHandler{}).RegisterRoutes(r)
	for _, path := range []string{
		"/genai/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent",
		"/genai/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent",
	} {
		handler, _ := r.Lookup(fasthttp.MethodGet, path, nil)
		if handler == nil {
			t.Errorf("%s is not served", path)
		}
		if got := realtimeDefaultProviderForPath(path); got != schemas.Vertex {
			t.Errorf("%s defaults to %q, want vertex", path, got)
		}
		if !isRealtimeTransportEndpoint(path) {
			t.Errorf("%s is not a realtime transport endpoint, so the auth middleware would answer it as plain HTTP", path)
		}
	}
	if got := realtimeDefaultProviderForPath("/genai/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"); got != schemas.Gemini {
		t.Errorf("the Gemini API path defaults to %q, want gemini", got)
	}
}

// A route that relays a provider's own protocol names its integration itself: the shared code must not label every
// native client with the first one that existed.
func TestRealtimeIntegrationTypeFollowsTheRoute(t *testing.T) {
	scribe := &nativeProtocol{name: "ElevenLabs Scribe", integration: "elevenlabs"}
	for name, tc := range map[string]struct {
		path   string
		native *nativeProtocol
		want   string
	}{
		"the OpenAI integration":     {"/openai/v1/realtime", nil, "openai"},
		"the GenAI route":            {"/genai/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent", geminiLiveProtocol, "genai"},
		"another native route":       {"/elevenlabs/v1/speech-to-text/realtime", scribe, "elevenlabs"},
		"the generic realtime route": {"/v1/realtime", nil, ""},
	} {
		if got := realtimeIntegrationType(tc.path, tc.native); got != tc.want {
			t.Errorf("%s: integration type %q, want %q", name, got, tc.want)
		}
	}
}

// startHeaderRecordingWSServer starts a WebSocket server that records every handshake's headers.
func startHeaderRecordingWSServer(t *testing.T) (*httptest.Server, *[]http.Header, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var seen []http.Header
	upgrader := ws.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server, &seen, &mu
}

// TestGetSessionUpstreamForwardsAndNeverShares pins the session dial: with a forward_headers list
// the handshake carries the selected headers once and the connection is dialed fresh even when an
// idle socket is seeded and nothing matched; without a list the seeded idle socket is reused.
func TestGetSessionUpstreamForwardsAndNeverShares(t *testing.T) {
	server, seen, mu := startHeaderRecordingWSServer(t)
	pool := bfws.NewPool(&schemas.WSPoolConfig{MaxIdlePerKey: 5, MaxTotalConnections: 10, IdleTimeoutSeconds: 300, MaxConnectionLifetimeSeconds: 3600})
	defer pool.Close()
	key := bfws.PoolKey{Provider: schemas.OpenAI, KeyID: "k", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}
	store := &lib.Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}},
	}}
	store.RebuildProviderForwardMatcher()
	fwdClient, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsForwardTestAccount{wsSpanTestAccount: wsSpanTestAccount{baseURL: server.URL}, forward: []string{"x-team-id"}},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fwdClient.Shutdown()
	provider := fwdClient.GetProviderByKey(schemas.OpenAI)
	sessionCtx := func(extra map[string][]string, values ...string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		c := schemas.NewForwardCandidates(2)
		for _, v := range values {
			c.Add("x-team-id", v)
		}
		c.Add("x-unlisted", "u")
		ctx.SetForwardCandidates(c)
		if extra != nil {
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, extra)
		}
		return ctx
	}
	lastHandshake := func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		return (*seen)[len(*seen)-1]
	}
	handshakes := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(*seen)
	}

	seeded, err := pool.Get(key, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool.Return(seeded)

	// Forwarded over static, auth intact, unlisted absent, idle socket never borrowed, and the
	// session context the relay lives on holds no selection afterwards.
	firstCtx := sessionCtx(nil, "t1", "t2")
	fresh, err := getSessionUpstream(pool, fwdClient, store, provider, firstCtx, key, map[string]string{"Authorization": "Bearer provider", "X-Team-Id": "static"}, nil)
	if err != nil || fresh == seeded {
		t.Fatalf("a provider with a list must dial fresh, err %v", err)
	}
	if firstCtx.ForwardedHeaders() != nil {
		t.Fatal("the selection must ride on the handshake alone, never on the session context")
	}
	if got := lastHandshake(); strings.Join(got.Values("X-Team-Id"), ",") != "t1,t2" || got.Get("Authorization") != "Bearer provider" || got.Get("X-Unlisted") != "" {
		t.Fatalf("handshake headers %v", got)
	}
	pool.Discard(fresh)

	// Static only: no client value, the provider's header arrives once.
	staticOnly, err := getSessionUpstream(pool, fwdClient, store, provider, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, map[string]string{"X-Team-Id": "static"}, nil)
	if err != nil || staticOnly == seeded {
		t.Fatal("a provider with a list dials fresh even with no matching header")
	}
	if got := lastHandshake().Values("X-Team-Id"); strings.Join(got, ",") != "static" {
		t.Fatalf("static only: %v", got)
	}
	pool.Discard(staticOnly)

	// Extra header over forwarded: the caller's x-bf-eh value is written once.
	override, err := getSessionUpstream(pool, fwdClient, store, provider, sessionCtx(map[string][]string{"X-Team-Id": {"from-eh"}}, "t1"), key, map[string]string{"X-Team-Id": "static"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := lastHandshake().Values("X-Team-Id"); strings.Join(got, ",") != "from-eh" {
		t.Fatalf("extra header over forwarded: %v", got)
	}
	pool.Discard(override)

	// An extra header named with no values suppresses the forwarded value, as on HTTP: membership
	// decides, and the provider's static value stays.
	emptyOverride, err := getSessionUpstream(pool, fwdClient, store, provider, sessionCtx(map[string][]string{"X-Team-Id": {}}, "t1"), key, map[string]string{"X-Team-Id": "static"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := lastHandshake().Values("X-Team-Id"); strings.Join(got, ",") != "static" {
		t.Fatalf("empty extra header over forwarded: %v", got)
	}
	pool.Discard(emptyOverride)

	// The provider changed under the session: forward nothing, still fresh.
	stale, err := getSessionUpstream(pool, fwdClient, store, struct{ schemas.Provider }{provider}, sessionCtx(nil, "t1"), key, nil, nil)
	if err != nil || stale == seeded || lastHandshake().Get("X-Team-Id") != "" {
		t.Fatal("a session holding an older instance forwards nothing and never borrows the idle socket")
	}
	pool.Discard(stale)

	// The serving generation has a list while the capture union lags (nil): the generation's own
	// matcher decides, so the dial is fresh and carries the selected header.
	before := handshakes()
	lagging, err := getSessionUpstream(pool, fwdClient, &lib.Config{}, provider, sessionCtx(nil, "t1"), key, nil, nil)
	if err != nil || handshakes() != before+1 || lastHandshake().Get("X-Team-Id") != "t1" {
		t.Fatalf("the serving generation's list decides the checkout while the union lags: err %v, handshakes %d -> %d", err, before, handshakes())
	}
	pool.Discard(lagging)

	// No list anywhere: the idle socket is reused as before (no new handshake).
	plainClient, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: wsSpanTestAccount{baseURL: server.URL}, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer plainClient.Shutdown()
	before = handshakes()
	reused, err := getSessionUpstream(pool, plainClient, &lib.Config{}, plainClient.GetProviderByKey(schemas.OpenAI), sessionCtx(nil, "t1"), key, nil, nil)
	if err != nil || handshakes() != before {
		t.Fatal("a provider without a list reuses the idle socket as today")
	}
	pool.Discard(reused)
}
