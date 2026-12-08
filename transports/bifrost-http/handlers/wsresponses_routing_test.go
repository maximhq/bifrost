package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fasthttp/websocket"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wsRoutingChainAccount serves OpenAI (native WebSocket), OpenRouter (HTTP only) and xAI, each
// from its own base URL, so the provider a turn reaches is visible to the fake behind it.
type wsRoutingChainAccount struct {
	baseURLs map[schemas.ModelProvider]string
}

func (a wsRoutingChainAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.OpenAI, schemas.OpenRouter, schemas.XAI}, nil
}

func (a wsRoutingChainAccount) GetKeysForProvider(_ context.Context, p schemas.ModelProvider) ([]schemas.Key, error) {
	if _, ok := a.baseURLs[p]; !ok {
		return nil, nil
	}
	id := string(p) + "-key"
	return []schemas.Key{{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}, Weight: 1.0}}, nil
}

func (a wsRoutingChainAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	baseURL, ok := a.baseURLs[p]
	if !ok {
		return nil, fmt.Errorf("unsupported provider %s", p)
	}
	networkConfig := schemas.DefaultNetworkConfig
	networkConfig.BaseURL = baseURL
	return &schemas.ProviderConfig{
		NetworkConfig:            networkConfig,
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
	}, nil
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a wsRoutingChainAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a wsRoutingChainAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a wsRoutingChainAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// routingChainPlugin rewrites the provider like two routing rules, A -> B and B -> C, with
// A = OpenAI, B = OpenRouter and C = xAI, and counts how often its PreRequestHook runs.
type routingChainPlugin struct{ preRequestCalls atomic.Int32 }

func (p *routingChainPlugin) GetName() string { return "routing-chain" }
func (p *routingChainPlugin) Cleanup() error  { return nil }

func (p *routingChainPlugin) PreRequestHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	p.preRequestCalls.Add(1)
	provider, _, _ := req.GetRequestFields()
	switch provider {
	case schemas.OpenAI:
		req.SetProvider(schemas.OpenRouter)
	case schemas.OpenRouter:
		req.SetProvider(schemas.XAI)
	}
	return nil
}

func (p *routingChainPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

func (p *routingChainPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// countingServer counts every request it receives and answers each one with 500.
func countingServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestResponsesWSRoutesOnceThroughTheHTTPBridge covers a response.create whose routing rules send
// it from a native WebSocket provider (A) to one without native WebSocket (B), with a further rule
// B -> C. The handler runs the pre-request hooks to pick the upstream, then hands the turn to the
// HTTP bridge, whose inference path must not run them again: the turn reaches B, not C, and the
// hooks run once.
func TestResponsesWSRoutesOnceThroughTheHTTPBridge(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))

	var openAIHits, xAIHits atomic.Int32
	openAISrv := countingServer(t, &openAIHits)
	xAISrv := countingServer(t, &xAIHits)
	openRouter := &fakeOpenAIResponses{}
	openRouterSrv := httptest.NewServer(openRouter)
	t.Cleanup(openRouterSrv.Close)

	relayed := make(chan string, 256)
	clientSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := newWSTestUpgrader()
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			relayed <- string(data)
		}
	}))
	t.Cleanup(clientSrv.Close)

	plugin := &routingChainPlugin{}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: wsRoutingChainAccount{baseURLs: map[schemas.ModelProvider]string{
			schemas.OpenAI:     openAISrv.URL,
			schemas.OpenRouter: openRouterSrv.URL,
			schemas.XAI:        xAISrv.URL,
		}},
		LLMPlugins: []schemas.LLMPlugin{plugin},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	pool := bfws.NewPool(&schemas.WSPoolConfig{})
	t.Cleanup(pool.Close)

	h := &WSResponsesHandler{
		client: client,
		config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.OpenAI: {}, schemas.OpenRouter: {}, schemas.XAI: {},
		}, nil),
		handlerStore: testWSHandlerStore{},
		pool:         pool,
		sessions:     bfws.NewSessionManager(10),
	}

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(clientSrv.URL, "http"), nil)
	require.NoError(t, err)
	session := bfws.NewSession(clientConn)
	t.Cleanup(session.Close)

	h.handleResponseCreate(session, nil, []byte(`{"type":"response.create","model":"openai/gpt-5.5","input":"hello"}`))
	msg := awaitTerminalWSMessage(t, relayed)
	require.Contains(t, msg, `"response.completed"`, "the turn should complete on B: %s", msg)

	assert.Equal(t, int32(1), plugin.preRequestCalls.Load(), "the pre-request hooks must run once per response.create")
	openRouter.mu.Lock()
	assert.Len(t, openRouter.httpBodies, 1, "the turn should reach B through the HTTP bridge")
	assert.Empty(t, openRouter.wsAuth, "B has no native WebSocket")
	openRouter.mu.Unlock()
	assert.Zero(t, openAIHits.Load(), "A was routed away and must not be called")
	assert.Zero(t, xAIHits.Load(), "a second pass of the rules would have moved the turn on to C")
}
