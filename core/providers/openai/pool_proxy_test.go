package openai

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
)

// A provider built with a proxy pool sends its requests through the pool's exits, built
// through the same constructor the gateway uses.
func TestProviderProxyPoolSendsRequestsThroughExits(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
	}
	pool := &schemas.ProxyConfig{Type: schemas.PoolProxy, Strategy: schemas.PoolRoundRobin}
	for _, r := range exits {
		pool.Exits = append(pool.Exits, schemas.PoolExit{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:" + r.Port())})
	}
	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "http://pool-target.example", DefaultRequestTimeoutInSeconds: 5},
		ProxyConfig:   pool,
	}, testNoopLogger{})

	ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key"), Models: []string{"*"}}
	for range 4 {
		// The recorders answer with an empty body, so the listing itself fails to parse;
		// only the route each request took is under test.
		_, _ = provider.ListModels(ctx, []schemas.Key{key}, &schemas.BifrostListModelsRequest{Provider: schemas.OpenAI})
	}

	for _, r := range exits {
		if n := len(r.Seen()); n != 2 {
			t.Fatalf("exit %s saw %d requests, want 2 (round robin over 4 requests)", r.Name, n)
		}
	}
}
