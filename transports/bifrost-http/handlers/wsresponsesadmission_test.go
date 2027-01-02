package handlers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// responsesAdmissionFixture serves GET /v1/responses over a real listener, behind the real
// governance plugin, in front of a fake OpenAI that counts the sockets opened to it.
type responsesAdmissionFixture struct {
	url           string
	upstreamDials atomic.Int32
	live          *livestore.Store
	recorder      *codexPipelineRecorder
}

// newResponsesAdmissionFixture holds three virtual keys: sk-bf-any may use every OpenAI model,
// sk-bf-limited only gpt-allowed, and sk-bf-inactive exists but is switched off.
func newResponsesAdmissionFixture(t *testing.T, enforceAuth bool, maxConnections int) *responsesAdmissionFixture {
	t.Helper()
	f := &responsesAdmissionFixture{recorder: &codexPipelineRecorder{}}

	openAI := &fakeOpenAIResponses{}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			f.upstreamDials.Add(1)
		}
		openAI.ServeHTTP(w, r)
	}))
	t.Cleanup(upstreamSrv.Close)

	virtualKey := func(name string, active bool, models ...string) configtables.TableVirtualKey {
		return configtables.TableVirtualKey{
			ID: name, Name: name, Value: *schemas.NewSecretVar("sk-bf-" + name), IsActive: new(active),
			ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{Provider: "openai", AllowedModels: models, AllowAllKeys: true}},
		}
	}
	config := libtest.FileOnlyGovernance(t, libtest.WithSettings(t, &lib.Config{
		WebSocketConfig: &schemas.WebSocketConfig{MaxConnections: maxConnections},
	}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: enforceAuth}}), map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {},
	}, map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {{ID: "key-a", Models: schemas.WhiteList{"*"}, Value: *schemas.NewSecretVar("sk-a"), Weight: 1}},
	}, &configstore.GovernanceConfig{VirtualKeys: []configtables.TableVirtualKey{
		virtualKey("any", true, "*"), virtualKey("limited", true, "gpt-allowed"), virtualKey("inactive", false, "*"),
	}})
	plugin, err := governance.Init(t.Context(), nil, bifrost.NewNoOpLogger(), nil, config.LiveStore, nil, nil)
	require.NoError(t, err)
	f.live = config.LiveStore

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    wsTwoKeyAccount{baseURL: upstreamSrv.URL},
		LLMPlugins: []schemas.LLMPlugin{f.recorder, plugin},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	pool := bfws.NewPool(&schemas.WSPoolConfig{})
	t.Cleanup(pool.Close)
	h, err := NewWSResponsesHandler(client, config, pool, plugin.ResolveAccess)
	require.NoError(t, err)
	t.Cleanup(h.Close)

	r := router.New()
	h.RegisterRoutes(r)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &fasthttp.Server{Handler: r.Handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	f.url = "ws://" + ln.Addr().String() + "/v1/responses"
	return f
}

// connect dials the gateway and requires it to accept the connection.
func (f *responsesAdmissionFixture) connect(t *testing.T, headers http.Header) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(f.url, headers)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// turn sends a response.create for model and returns the event that ends the turn.
func (f *responsesAdmissionFixture) turn(t *testing.T, conn *websocket.Conn, model string) string {
	t.Helper()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`","input":"hello"}`)))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	return string(data)
}

// virtualKeyHeader is a handshake presenting a virtual key.
func virtualKeyHeader(key string) http.Header {
	return http.Header{"X-Bf-Vk": []string{key}}
}

// TestResponsesWSRefusesUnusableCredentialsBeforeUpgrade is the reported issue: with auth enforced,
// a caller holding no usable credential is refused on the handshake, so it never holds a connection
// slot, never learns which models are configured, and never makes the gateway open a socket to the
// provider on the operator's key.
func TestResponsesWSRefusesUnusableCredentialsBeforeUpgrade(t *testing.T) {
	for name, headers := range map[string]http.Header{
		"no credential":        nil,
		"forged virtual key":   virtualKeyHeader("sk-bf-forged"),
		"inactive virtual key": virtualKeyHeader("sk-bf-inactive"),
		"raw provider key":     {"Authorization": []string{"Bearer sk-someone"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResponsesAdmissionFixture(t, true, 1)

			conn, resp, err := websocket.DefaultDialer.Dial(f.url, headers)
			if err == nil {
				t.Cleanup(func() { _ = conn.Close() })
				reply := f.turn(t, conn, "openai/gpt-any")
				t.Fatalf("the connection was accepted; its turn got %s after %d upstream dials", reply, f.upstreamDials.Load())
			}
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			assert.Zero(t, f.upstreamDials.Load())

			// The one connection slot is still free for a real caller.
			assert.Contains(t, f.turn(t, f.connect(t, virtualKeyHeader("sk-bf-any")), "openai/gpt-any"), `"response.completed"`)
		})
	}
}

// TestResponsesWSRefusesAnUngrantedTurnBeforeDialing: a real key asking for a model or provider it
// was not given is refused by governance without a socket being opened, forwarded headers included
// (those dial per turn), and the refusal still passes through the plugin pipeline exactly once, which
// is what puts it in the logs.
func TestResponsesWSRefusesAnUngrantedTurnBeforeDialing(t *testing.T) {
	for name, extra := range map[string]string{"pooled": "", "forwarded headers": "1"} {
		t.Run(name, func(t *testing.T) {
			f := newResponsesAdmissionFixture(t, true, 10)
			headers := virtualKeyHeader("sk-bf-limited")
			if extra != "" {
				headers.Set("x-bf-eh-x-trace", extra)
			}
			conn := f.connect(t, headers)

			reply := f.turn(t, conn, "openai/gpt-denied")
			assert.Contains(t, reply, `"type":"error"`)
			assert.Contains(t, reply, "gpt-denied")
			assert.Zero(t, f.upstreamDials.Load(), "a refused turn opened a socket to the provider")
			f.recorder.mu.Lock()
			assert.Len(t, f.recorder.preTypes, 1, "the refused turn runs the pipeline once")
			f.recorder.mu.Unlock()

			// The connection stays usable for what the key was given.
			assert.Contains(t, f.turn(t, conn, "openai/gpt-allowed"), `"response.completed"`)
			assert.EqualValues(t, 1, f.upstreamDials.Load())
		})
	}
}

// TestResponsesWSRefusesAKeyDeletedMidConnection: the handshake check runs once, so a key deleted
// afterwards is caught on the next turn, before anything is dialed for it.
func TestResponsesWSRefusesAKeyDeletedMidConnection(t *testing.T) {
	f := newResponsesAdmissionFixture(t, true, 10)
	conn := f.connect(t, virtualKeyHeader("sk-bf-any"))
	require.NoError(t, f.live.Refresh(t.Context(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: "any", Remove: true}}))

	reply := f.turn(t, conn, "openai/gpt-any")
	assert.Contains(t, reply, `"type":"error"`)
	assert.Zero(t, f.upstreamDials.Load())
}

// TestResponsesWSServesAdmittedCallers: a key that may use the model, and anyone at all on a
// deployment that does not enforce auth, is served over one reused provider socket as before.
func TestResponsesWSServesAdmittedCallers(t *testing.T) {
	for name, tc := range map[string]struct {
		enforceAuth bool
		headers     http.Header
	}{
		"valid virtual key":                {enforceAuth: true, headers: virtualKeyHeader("sk-bf-any")},
		"valid virtual key as bearer":      {enforceAuth: true, headers: http.Header{"Authorization": []string{"Bearer sk-bf-any"}}},
		"no credential, auth not enforced": {enforceAuth: false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResponsesAdmissionFixture(t, tc.enforceAuth, 10)
			conn := f.connect(t, tc.headers)
			assert.Contains(t, f.turn(t, conn, "openai/gpt-any"), `"response.completed"`)
			assert.Contains(t, f.turn(t, conn, "openai/gpt-any"), `"response.completed"`)
			assert.EqualValues(t, 1, f.upstreamDials.Load())
			f.recorder.mu.Lock()
			assert.Len(t, f.recorder.preTypes, 2, "each turn runs the pipeline once")
			f.recorder.mu.Unlock()
		})
	}
}
