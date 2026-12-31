package openai

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestSignalRealtimeCallGoesThroughTheProviderProxy pins that a passthrough call's offer is sent on
// the provider's own client, so a provider reachable only through its proxy_config is signaled
// through that proxy, and that the provider's status, Location and answer come back as given: the
// Location is returned, not followed.
func TestSignalRealtimeCallGoesThroughTheProviderProxy(t *testing.T) {
	var hits atomic.Int32
	var seen atomic.Value
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "gateway.example" {
			http.Error(w, "unexpected target "+r.URL.Host, http.StatusBadGateway)
			return
		}
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		seen.Store([3]string{r.URL.RequestURI(), r.Header.Get("Authorization"), string(body)})
		w.Header().Set("Location", "/v1/realtime/calls/rtc_abc")
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0 answer"))
	})
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "http://gateway.example", DefaultRequestTimeoutInSeconds: 10},
		ProxyConfig:   &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(proxy.URL)},
	}, testNoopLogger{})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key := schemas.Key{Value: *schemas.NewSecretVar("gateway-key")}
	resp, bifrostErr := provider.SignalRealtimeCall(ctx, key, "gpt-realtime", "application/sdp", []byte("v=0 offer"))
	if bifrostErr != nil {
		t.Fatalf("signal failed: %+v", bifrostErr.Error)
	}
	if hits.Load() != 1 {
		t.Fatalf("proxy forwarded %d signaling requests, want 1", hits.Load())
	}
	got := seen.Load().([3]string)
	if got[0] != "/v1/realtime/calls?model=gpt-realtime" || got[1] != "Bearer gateway-key" || got[2] != "v=0 offer" {
		t.Fatalf("provider received %q", got)
	}
	if resp.StatusCode != http.StatusCreated || string(resp.Body) != "v=0 answer" {
		t.Fatalf("answer = %d %q", resp.StatusCode, resp.Body)
	}
	if resp.Headers["Location"] != "/v1/realtime/calls/rtc_abc" || resp.Headers["Content-Type"] != "application/sdp" {
		t.Fatalf("answer headers = %v", resp.Headers)
	}
}
