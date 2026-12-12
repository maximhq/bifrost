package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	ws "github.com/fasthttp/websocket"
	openaiProvider "github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// gatewayCallProvider is a custom OpenAI-compatible provider whose realtime socket is a gateway's.
type gatewayCallProvider struct {
	*openaiProvider.OpenAIProvider
	base string
}

func (p *gatewayCallProvider) RealtimeWebSocketURL(_ *schemas.BifrostContext, _ schemas.Key, model, _ string) (string, *schemas.BifrostError) {
	return strings.Replace(p.base, "http", "ws", 1) + "/v1/realtime?model=" + model, nil
}

func (p *gatewayCallProvider) RealtimeHeaders(*schemas.BifrostContext, schemas.Key) (map[string]string, *schemas.BifrostError) {
	return map[string]string{"Authorization": "Bearer gateway-key"}, nil
}

// TestRealtimeCallSignalingForwardsTheOfferAndLocation pins that a passthrough call's offer reaches the
// provider's /v1/realtime/calls verbatim with the provider's key, and that its status, answer and
// Location come back untouched (the caller derives the call id from Location).
func TestRealtimeCallSignalingForwardsTheOfferAndLocation(t *testing.T) {
	type seen struct {
		uri, auth, contentType, body string
	}
	requests := make(chan seen, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- seen{r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}
		w.Header().Set("Location", "/v1/realtime/calls/rtc_abc")
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0 answer"))
	}))
	defer gateway.Close()

	passthrough := newRealtimeCallPassthrough(nil, nil)
	provider := &gatewayCallProvider{OpenAIProvider: &openaiProvider.OpenAIProvider{}, base: gateway.URL}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	offer := []byte(`{"sdp":"v=0 offer","session":{"voice":"marin"}}`)
	status, header, answer, bifrostErr := passthrough.signal(ctx, provider, schemas.Key{}, "gpt-realtime", offer, []byte("application/json"))
	require.Nil(t, bifrostErr)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "/v1/realtime/calls/rtc_abc", header.Get("Location"))
	require.Equal(t, "v=0 answer", string(answer))

	got := <-requests
	target, err := url.ParseRequestURI(got.uri)
	require.NoError(t, err)
	require.Equal(t, "/v1/realtime/calls", target.Path)
	require.Equal(t, "gpt-realtime", target.Query().Get("model"))
	require.Equal(t, "Bearer gateway-key", got.auth)
	require.Equal(t, "application/json", got.contentType)
	require.Equal(t, string(offer), got.body)
}

// TestPipeRealtimeCallRelaysFramesAndTheClose pins the sideband relay: frames pass both ways
// verbatim and the far end's close code reaches the caller.
func TestPipeRealtimeCallRelaysFramesAndTheClose(t *testing.T) {
	upgrader := ws.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(ws.TextMessage, []byte(`{"type":"session.started"}`))
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(ws.TextMessage, append([]byte("echo:"), data...))
		_ = conn.WriteMessage(ws.CloseMessage, ws.FormatCloseMessage(4001, "call ended"))
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		far, _, err := ws.DefaultDialer.Dial("ws"+strings.TrimPrefix(upstream.URL, "http"), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		near, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			_ = far.Close()
			return
		}
		pipeRealtimeCall(near, far)
	}))
	defer relay.Close()

	client, _, err := ws.DefaultDialer.Dial("ws"+strings.TrimPrefix(relay.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	_, first, err := client.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"session.started"}`, string(first))
	require.NoError(t, client.WriteMessage(ws.TextMessage, []byte("hello")))
	_, echoed, err := client.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "echo:hello", string(echoed))
	_, _, err = client.ReadMessage()
	var closeErr *ws.CloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, 4001, closeErr.Code)
	require.Equal(t, "call ended", closeErr.Text)
}
