package handlers

import (
	"context"
	"encoding/json"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestARenamedAgentIsServedOnlyUnderItsNewName checks that an update naming a new name renames the
// agent under the same ID: the gateway then serves it only under the new name, its card advertises
// the new name's URLs, and a name another agent has is refused with 409, leaving the agent as it
// was. An agent registered again under a deleted agent's name is a new agent with an ID of its own.
func TestARenamedAgentIsServedOnlyUnderItsNewName(t *testing.T) {
	execute := func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")), nil)
		}
	}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{Name: "upstream", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(&testAgentExecutor{execute: execute})))
	cardURL := upstream.URL + a2asrv.WellKnownAgentCardPath

	config := agentTestConfig(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")}}))
	runtime := newAgentTestClient(t, config, schemas.AgentsConfig{PrivateAllowlist: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config), ExternalURL: func() string { return "http://gateway" }})
	h, err := NewAgentGatewayHandler(&liveAgentManager{config: config, runtime: runtime}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: &agentAuthStore{}}, nil))
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()
	base := "http://" + ln.Addr().String() + "/agents/a2a/"
	send := func(name string) error {
		client, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface(base+name+agent.GatewayJSONRPCPathSuffix, a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(http.DefaultClient))
		require.NoError(t, err)
		defer client.Destroy()
		_, err = client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))})
		return err
	}

	planner, err := registerTestAgent(config, runtime, "planner", cardURL, agentRegistrationFields{})
	require.NoError(t, err)
	require.NoError(t, send("planner"))

	rename := agentRequest(planner.ID, `{"name":"strategist","agent_card_url":`+strconv.Quote(cardURL)+`,"enabled":true}`)
	h.update(rename)
	require.Equal(t, fasthttp.StatusOK, rename.Response.StatusCode(), string(rename.Response.Body()))
	var renamed schemas.AgentRegistrationView
	require.NoError(t, json.Unmarshal(rename.Response.Body(), &renamed))
	require.Equal(t, planner.ID, renamed.ID, "a rename keeps the agent's ID")
	require.Equal(t, "strategist", renamed.Name)
	require.NoError(t, send("strategist"), "the new name serves the agent")
	require.Error(t, send("planner"), "the old name serves nothing")

	resp, err := http.Get(base + "strategist/.well-known/agent-card.json")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var served a2a.AgentCard
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&served))
	require.NotEmpty(t, served.SupportedInterfaces)
	for _, iface := range served.SupportedInterfaces {
		require.True(t, strings.Contains(iface.URL, "/agents/a2a/strategist"), "the card advertises the new name: %s", iface.URL)
	}

	writer, err := registerTestAgent(config, runtime, "writer", cardURL, agentRegistrationFields{})
	require.NoError(t, err)
	taken := agentRequest(planner.ID, `{"name":"writer","agent_card_url":`+strconv.Quote(cardURL)+`,"enabled":true}`)
	h.update(taken)
	require.Equal(t, fasthttp.StatusConflict, taken.Response.StatusCode(), string(taken.Response.Body()))
	require.Contains(t, string(taken.Response.Body()), "agent already exists: writer")
	require.NoError(t, send("strategist"), "a refused rename leaves the agent served under its name")
	require.NoError(t, send("writer"), "and the other agent under its own")

	remove := agentRequest(planner.ID, "")
	h.delete(remove)
	require.Equal(t, fasthttp.StatusNoContent, remove.Response.StatusCode(), string(remove.Response.Body()))
	again := agentRequest("", `{"name":"strategist","agent_card_url":`+strconv.Quote(cardURL)+`}`)
	h.create(again)
	require.Equal(t, fasthttp.StatusCreated, again.Response.StatusCode(), string(again.Response.Body()))
	recreated := agentIDNamed(t, config, "strategist")
	require.NotEqual(t, planner.ID, recreated, "an agent registered again under a deleted agent's name is a new agent")
	require.NotEqual(t, writer.ID, recreated)
	require.NoError(t, send("strategist"))
}
