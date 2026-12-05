package integrations

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// OpenAI-shaped custom providers the search route reaches through x-model-provider: one allows the
// search route in its passthrough policy, one allows only another route, one never opted in, and
// one speaks the Anthropic API.
const (
	searchProvider          schemas.ModelProvider = "search-upstream"
	searchProviderOtherOnly schemas.ModelProvider = "search-upstream-files-only"
	searchProviderOff       schemas.ModelProvider = "search-upstream-off"
	searchProviderAnthropic schemas.ModelProvider = "search-upstream-anthropic"
)

type openAISearchTestAccount struct {
	baseURL string
}

func (a openAISearchTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{searchProvider, searchProviderOtherOnly, searchProviderOff, searchProviderAnthropic}, nil
}

func (a openAISearchTestAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{
		ID:     "search-test-key-" + string(p),
		Value:  *schemas.NewSecretVar("sk-" + string(p)),
		Models: schemas.WhiteList{"*"},
		Weight: 1.0,
	}}, nil
}

func (a openAISearchTestAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	nc := schemas.DefaultNetworkConfig
	nc.BaseURL = a.baseURL
	config := &schemas.ProviderConfig{
		NetworkConfig:            nc,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
		CustomProviderConfig:     &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI},
	}
	switch p {
	case searchProvider:
		config.Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{fasthttp.MethodPost}, Path: OpenAISearchPath},
		}}
	case searchProviderOtherOnly:
		config.Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{fasthttp.MethodPost}, Path: "/v1/files"},
		}}
	case searchProviderOff:
	case searchProviderAnthropic:
		config.CustomProviderConfig = &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic}
		config.Passthrough = &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
			{Methods: []string{fasthttp.MethodPost}, Path: OpenAISearchPath},
		}}
	default:
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	return config, nil
}

func (a openAISearchTestAccount) GetConfiguredMCPClients() ([]string, error) { return nil, nil }

func (a openAISearchTestAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

func (a openAISearchTestAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

func openAISearchTestStore() *mockHandlerStore {
	return &mockHandlerStore{customProviders: map[schemas.ModelProvider]mockCustomProvider{
		searchProvider:          {base: schemas.OpenAI, passthrough: true},
		searchProviderOtherOnly: {base: schemas.OpenAI, passthrough: true},
		searchProviderOff:       {base: schemas.OpenAI},
		searchProviderAnthropic: {base: schemas.Anthropic, passthrough: true},
	}}
}

// TestOpenAISearchRouterRegistersOnlySearchPost pins the route surface: the search route answers a
// POST on the root and the /openai prefix, and nothing else under /v1/alpha becomes reachable.
func TestOpenAISearchRouterRegistersOnlySearchPost(t *testing.T) {
	r := router.New()
	NewOpenAISearchPassthroughRouter(nil, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.SetStatusCode(fasthttp.StatusNoContent)
		}
	})

	cases := []struct {
		method string
		uri    string
		want   int
	}{
		{fasthttp.MethodPost, "/v1/alpha/search", fasthttp.StatusNoContent},
		{fasthttp.MethodPost, "/openai/v1/alpha/search", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/v1/alpha/search", fasthttp.StatusMethodNotAllowed},
		{fasthttp.MethodPost, "/v1/alpha/other", fasthttp.StatusNotFound},
		{fasthttp.MethodPost, "/v1/alpha/search/x", fasthttp.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.uri, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.SetRequestURI(tc.uri)
			r.Handler(&ctx)
			require.Equal(t, tc.want, ctx.Response.StatusCode())
		})
	}
}

// TestOpenAISearchForwardsToOptedInCustomProvider drives the search route end to end against a real
// Bifrost instance and a local upstream. The body reaches the custom provider byte for byte on
// /v1/alpha/search with the provider's own key, and only a provider whose passthrough policy allows
// the route, and whose API is OpenAI's, receives anything. A ChatGPT actor credential the caller
// sends never reaches the provider, and an upstream that lacks the route answers with its own 404.
func TestOpenAISearchForwardsToOptedInCustomProvider(t *testing.T) {
	type hit struct {
		path, auth, actor, body string
	}
	var mu sync.Mutex
	var hits []hit
	// upstreamStatus is what the upstream answers; 0 means a search result.
	var upstreamStatus int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, hit{path: r.URL.RequestURI(), auth: r.Header.Get("Authorization"), actor: r.Header.Get(openAIActorAuthorizationHeader), body: string(body)})
		status := upstreamStatus
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"output":[{"type":"search_results"}]}`))
	}))
	defer upstream.Close()
	takeHits := func() []hit {
		mu.Lock()
		defer mu.Unlock()
		out := hits
		hits = nil
		return out
	}

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: openAISearchTestAccount{baseURL: upstream.URL},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	identity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler { return next }
	NewOpenAISearchPassthroughRouter(client, openAISearchTestStore(), nil, &testLogger{}).RegisterRoutes(r, identity)

	// The shape Codex sends for a standalone web search.
	const body = `{"id":"thread-1","model":"gpt-5.5","input":[{"role":"user","content":"weather"}],"commands":{"search_query":[{"q":"weather"}]},"settings":{"external_web_access":false},"max_output_tokens":10000}`

	cases := []struct {
		name         string
		uri          string
		provider     schemas.ModelProvider
		wantStatus   int
		wantUpstream bool
		wantBodyHas  string
		upstream     int // status the upstream answers with; 0 for a search result
	}{
		{name: "root route reaches the opted-in provider", uri: "/v1/alpha/search", provider: searchProvider, wantStatus: fasthttp.StatusOK, wantUpstream: true},
		{name: "openai prefix reaches the opted-in provider", uri: "/openai/v1/alpha/search", provider: searchProvider, wantStatus: fasthttp.StatusOK, wantUpstream: true},
		{name: "upstream without the route answers 404, passed on", uri: "/v1/alpha/search", provider: searchProvider, upstream: fasthttp.StatusNotFound, wantStatus: fasthttp.StatusNotFound, wantUpstream: true, wantBodyHas: "not found"},
		{name: "policy without the search route refuses", uri: "/v1/alpha/search", provider: searchProviderOtherOnly, wantStatus: fasthttp.StatusForbidden, wantBodyHas: "passthrough_route_not_allowed"},
		{name: "provider without a policy refuses", uri: "/v1/alpha/search", provider: searchProviderOff, wantStatus: fasthttp.StatusForbidden, wantBodyHas: "passthrough is not enabled"},
		{name: "provider on another API refuses", uri: "/v1/alpha/search", provider: searchProviderAnthropic, wantStatus: fasthttp.StatusBadRequest, wantBodyHas: "provider does not match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI(tc.uri)
			ctx.Request.Header.SetContentType("application/json")
			ctx.Request.Header.Set("Authorization", "Bearer sk-bf-caller-virtual-key")
			ctx.Request.Header.Set("x-model-provider", string(tc.provider))
			ctx.Request.Header.Set(openAIActorAuthorizationHeader, "Bearer chatgpt-actor-token")
			mu.Lock()
			upstreamStatus = tc.upstream
			mu.Unlock()
			ctx.Request.SetBodyString(body)
			r.Handler(&ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantBodyHas != "" {
				require.Contains(t, string(ctx.Response.Body()), tc.wantBodyHas)
			}
			got := takeHits()
			if !tc.wantUpstream {
				require.Empty(t, got, "a refused search must not reach any upstream")
				return
			}
			require.Len(t, got, 1)
			require.Equal(t, OpenAISearchPath, got[0].path)
			require.Equal(t, "Bearer sk-"+string(tc.provider), got[0].auth, "the provider's own key goes upstream, never the caller's")
			require.Empty(t, got[0].actor, "the ChatGPT actor credential stays at the gateway")
			require.JSONEq(t, body, got[0].body)
			if tc.upstream != 0 {
				return
			}
			require.JSONEq(t, `{"output":[{"type":"search_results"}]}`, string(ctx.Response.Body()))
		})
	}
}
