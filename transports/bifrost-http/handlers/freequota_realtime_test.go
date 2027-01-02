package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type quotaTransportAccount struct {
	wsSpanTestAccount
	baseURL string
}

func (a quotaTransportAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	config, err := a.wsSpanTestAccount.GetConfigForProvider(p)
	if err == nil {
		config.NetworkConfig.BaseURL = a.baseURL
	}
	return config, err
}

type quotaTransportPlugin struct{}

func (*quotaTransportPlugin) GetName() string                              { return "transport-free-only" }
func (*quotaTransportPlugin) Cleanup() error                               { return nil }
func (p *quotaTransportPlugin) OpenAIQuotaGuard() schemas.OpenAIQuotaGuard { return p }
func (*quotaTransportPlugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (*quotaTransportPlugin) Reserve(context.Context, schemas.OpenAIQuotaRequest, schemas.OpenAIInputCounter) ([]byte, schemas.OpenAIQuotaLease, *schemas.BifrostError) {
	return nil, nil, schemas.NewFreeOnlyError("unexpected_inference", "unsupported transport reached inference")
}
func (*quotaTransportPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (*quotaTransportPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, err, nil
}

func TestFreeOnlyRealtimeTransportsRefuseBeforeUpstream(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	var upstreamContacts atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamContacts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"local upstream trap"}}`)
	}))
	defer upstream.Close()
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account:    quotaTransportAccount{baseURL: upstream.URL},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
		LLMPlugins: []schemas.LLMPlugin{&quotaTransportPlugin{}},
	})
	require.NoError(t, err)
	defer client.Shutdown()
	config := libtest.WithProviders(t, &lib.Config{WebSocketConfig: &schemas.WebSocketConfig{MaxConnections: 10}},
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, nil)
	// An open deployment: these checks are about the free-only route, not realtime credentials.
	libtest.SaveClientSettings(t, config, func(c *configstore.ClientConfig) { c.EnforceAuthOnInference = false })
	pool := bfws.NewPool(&schemas.WSPoolConfig{})
	defer pool.Close()
	r := router.New()
	responses, err := NewWSResponsesHandler(client, config, pool, func(*schemas.BifrostContext) (schemas.Access, error) { return nil, nil })
	require.NoError(t, err)
	responses.RegisterRoutes(r)
	defer responses.Close()
	realtime, err := NewWSRealtimeHandler(client, config, pool)
	require.NoError(t, err)
	realtime.RegisterRoutes(r)
	defer realtime.Close()
	rtc, err := NewWebRTCRealtimeHandler(client, config)
	require.NoError(t, err)
	rtc.RegisterRoutes(r)
	defer rtc.Close()
	secrets, err := NewRealtimeClientSecretsHandler(client, config)
	require.NoError(t, err)
	secrets.RegisterRoutes(r)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: r.Handler}
	go func() { _ = server.Serve(listener) }()
	defer server.Shutdown()
	baseURL := "http://" + listener.Addr().String()
	wsURL := "ws://" + listener.Addr().String()

	assertPolicy := func(t *testing.T, body []byte) {
		t.Helper()
		var event struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &event), string(body))
		require.Equal(t, "free_only_route", event.Error.Code, string(body))
	}
	t.Run("native responses", func(t *testing.T) {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL+"/v1/responses", nil)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"openai/gpt-4o-mini-2024-07-18","input":"hello"}`)))
		_, body, err := conn.ReadMessage()
		require.NoError(t, err)
		assertPolicy(t, body)
		var event struct {
			Type   string `json:"type"`
			Status int    `json:"status"`
		}
		require.NoError(t, json.Unmarshal(body, &event))
		require.Equal(t, "error", event.Type)
		require.Equal(t, 403, event.Status)
		require.Zero(t, upstreamContacts.Load(), "policy refusal must precede a native dial and must not fall back to HTTP")
	})
	t.Run("realtime upgrade", func(t *testing.T) {
		conn, response, err := websocket.DefaultDialer.Dial(wsURL+"/v1/realtime?model=openai/gpt-4o-mini-2024-07-18", nil)
		if conn != nil {
			conn.Close()
		}
		require.Error(t, err)
		require.NotNil(t, response)
		defer response.Body.Close()
		require.Equal(t, http.StatusForbidden, response.StatusCode)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		assertPolicy(t, body)
		require.Zero(t, upstreamContacts.Load())
	})
	t.Run("transcription bootstrap", func(t *testing.T) {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL+"/v1/realtime?intent=transcription", nil)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"openai/gpt-4o-transcribe"}}}}}`)))
		_, body, err := conn.ReadMessage()
		require.NoError(t, err)
		assertPolicy(t, body)
		require.Zero(t, upstreamContacts.Load())
	})

	peer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.CreateDataChannel("oai-events", nil)
	require.NoError(t, err)
	offer, err := peer.CreateOffer(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, path, contentType, body string
	}{
		{"webrtc calls", "/openai/v1/realtime/calls?model=gpt-4o-mini-2024-07-18", "application/sdp", offer.SDP},
		{"webrtc legacy", "/openai/v1/realtime?model=gpt-4o-mini-2024-07-18", "application/sdp", offer.SDP},
		{"client secret", "/v1/realtime/client_secrets", "application/json", `{"session":{"type":"realtime","model":"openai/gpt-4o-mini-2024-07-18"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := http.Post(baseURL+tc.path, tc.contentType, strings.NewReader(tc.body))
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusForbidden, response.StatusCode, string(body))
			assertPolicy(t, body)
			require.Zero(t, upstreamContacts.Load())
		})
	}
}
