package handlers

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// TestAgentDisabledWhileItsRecordIsStaleKeepsServing checks an agent whose disable is saved but
// cannot be brought into memory: the route answers the shared saved-but-not-loaded 500, and the agent
// keeps serving as the record governance reads says, since its runtime follows the live store, never
// the request. Record and runtime change together once a reload succeeds.
func TestAgentDisabledWhileItsRecordIsStaleKeepsServing(t *testing.T) {
	card := &a2a.AgentCard{Name: "alpha", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("http://unused/rpc", a2a.TransportProtocolJSONRPC)}}
	upstream := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	defer upstream.Close()
	cardURL := upstream.URL + a2asrv.WellKnownAgentCardPath

	ctx := context.Background()
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	config := agentTestConfig(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), MCPServerAuthMode: tables.MCPServerAuthModeHeaders, EnforceAuthOnInference: true}}))
	// The plugin gate admits the key, as governance does while the agent's record reads enabled.
	pipeline := &grantPlugin{granted: map[string]bool{"sk-bf-one": true}}
	manager := newAgentTestClient(t, config, schemas.AgentsConfig{PrivateAllowlist: func() []string { return []string{"127.0.0.1"} }, ExternalURL: func() string { return "http://gateway" }}, pipeline)
	alpha, err := registerTestAgent(config, manager, "alpha", cardURL, agentRegistrationFields{CredentialOrigins: []string{"http://unused"}})
	require.NoError(t, err)

	stale := &liveAgentManager{config: config, runtime: manager, err: &lib.SavedNotAppliedError{Err: errors.New("re-read failed")}}
	h, err := NewAgentGatewayHandler(stale, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)

	r := router.New()
	r.GET("/agents/a2a/{name}/.well-known/agent-card.json", func(rctx *fasthttp.RequestCtx) {
		rctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
		rctx.Request.Header.Set("x-bf-vk", "sk-bf-one")
		AgentGatewayAuthenticationMiddleware(h.config, &agentAuthCache{store: store}, nil)(h.card)(rctx)
	})
	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	call := func() int {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodGet)
		req.SetRequestURI("http://test.local/agents/a2a/alpha/.well-known/agent-card.json")
		require.NoError(t, client.Do(req, resp))
		return resp.StatusCode()
	}
	require.Equal(t, fasthttp.StatusOK, call(), "the enabled agent answers a granted key")

	update := agentRequest(alpha.ID, `{"agent_card_url":`+strconv.Quote(cardURL)+`,"enabled":false,"credential_origins":["http://unused"]}`)
	h.update(update)
	require.Equal(t, fasthttp.StatusInternalServerError, update.Response.StatusCode(), string(update.Response.Body()))
	require.Contains(t, string(update.Response.Body()), "Agent updated in database but failed to reload in-memory state")
	stored, err := config.ConfigStore.GetAgentRegistration(ctx, alpha.ID)
	require.NoError(t, err)
	require.False(t, stored.Enabled, "the disable is saved")
	record, ok := config.LiveStore.Collections.Agents.Get(alpha.ID)
	require.True(t, ok)
	require.True(t, record.Enabled, "the record governance reads still says enabled")
	require.Equal(t, fasthttp.StatusOK, call(), "the runtime serves as its record says until a reload succeeds")

	stale.err = nil
	require.NoError(t, stale.ReloadAgentRegistration(ctx, alpha.ID))
	require.Equal(t, fasthttp.StatusNotFound, call(), "a successful reload retires the disabled agent")
}
