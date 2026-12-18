package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// liveAgentManager is the AgentManager a server passes its agent gateway handler, over a test
// config and a client whose agent runtime reads its account: a reload re-reads the registration
// into the live store, then has the client rebuild the agent; a removal drops the record, the keys
// that granted it being re-read, then has the client follow it. The other methods reach the
// client's agent runtime. It records the agent IDs reloads and removals are called with, and when
// err is set answers it instead of reading. A registration the runtime refuses is a *lib.NotAppliedError,
// as the server returns it.
type liveAgentManager struct {
	config   *lib.Config
	runtime  *bifrost.Bifrost
	err      error
	reloads  []string
	removals []string
}

// ReloadAgentRegistration records id, then refreshes the record and rebuilds the runtime, or
// answers err.
func (m *liveAgentManager) ReloadAgentRegistration(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	m.reloads = append(m.reloads, id)
	if m.err != nil {
		return m.err
	}
	if err := lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindAgent, ID: id}}, opts...); err != nil {
		return err
	}
	if err := m.runtime.ReloadAgentRegistration(id); err != nil {
		return &lib.NotAppliedError{Kind: livestore.KindAgent, ID: id, Err: err}
	}
	return nil
}

// RemoveAgentRegistration records id, then drops the record, the keys that granted it being
// re-read, and has the runtime follow it, or answers err.
func (m *liveAgentManager) RemoveAgentRegistration(ctx context.Context, id string) error {
	m.removals = append(m.removals, id)
	if m.err != nil {
		return m.err
	}
	err := lib.RefreshLiveStore(ctx, m.config.LiveStore, []livestore.Ref{{Kind: livestore.KindAgent, ID: id, Remove: true}})
	return errors.Join(err, m.runtime.RemoveAgentRegistration(id))
}

// ValidateAgent checks reg against the client's agent runtime.
func (m *liveAgentManager) ValidateAgent(ctx context.Context, reg *schemas.AgentRegistration) error {
	return m.runtime.ValidateAgent(ctx, reg)
}

// InspectAgent inspects a card through the client's agent runtime.
func (m *liveAgentManager) InspectAgent(ctx context.Context, agentCardURL string, discoveryAuth *schemas.UpstreamAuth) (agent.InspectResponse, error) {
	return m.runtime.InspectAgent(ctx, agentCardURL, discoveryAuth)
}

// AgentCardHandler returns the card binding of the agent with ID id from the client.
func (m *liveAgentManager) AgentCardHandler(id, requestOrigin string) (http.Handler, bool) {
	return m.runtime.AgentCardHandler(id, requestOrigin)
}

// AgentRESTHandler returns the HTTP+JSON binding of the agent with ID id from the client.
func (m *liveAgentManager) AgentRESTHandler(id string) (http.Handler, bool) {
	return m.runtime.AgentRESTHandler(id)
}

// AgentProtocolHandler returns the JSON-RPC binding of the agent with ID id from the client.
func (m *liveAgentManager) AgentProtocolHandler(id string) (http.Handler, bool) {
	return m.runtime.AgentProtocolHandler(id)
}

// AgentRequestHandler returns the request handler of the agent with ID id from the client.
func (m *liveAgentManager) AgentRequestHandler(id string) (a2asrv.RequestHandler, bool) {
	return m.runtime.AgentRequestHandler(id)
}

// AcceptAgentPushCallback queues one upstream push through the client's agent runtime.
func (m *liveAgentManager) AcceptAgentPushCallback(ctx context.Context, agentID, token string, body []byte) (int, error) {
	return m.runtime.AcceptAgentPushCallback(ctx, agentID, token, body)
}

// ListAgentPushConfigs pages through the stored push configurations through the client.
func (m *liveAgentManager) ListAgentPushConfigs(ctx context.Context, query schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfigView, int64, error) {
	return m.runtime.ListAgentPushConfigs(ctx, query)
}

// ListAgentPushConfigAgents lists the agents holding a stored push configuration through the
// client.
func (m *liveAgentManager) ListAgentPushConfigAgents(ctx context.Context) ([]schemas.AgentPushConfigAgent, error) {
	return m.runtime.ListAgentPushConfigAgents(ctx)
}

// DeleteAgentPushConfig deletes one stored push configuration through the client.
func (m *liveAgentManager) DeleteAgentPushConfig(ctx context.Context, agentID, taskID, configID string) (bool, error) {
	return m.runtime.DeleteAgentPushConfig(ctx, agentID, taskID, configID)
}

// agentTestConfig gives c a new config store and a live store loaded from it, and returns it.
func agentTestConfig(t *testing.T, c *lib.Config) *lib.Config {
	t.Helper()
	return libtest.WithProviders(t, c, nil, nil)
}

// newAgentTestClient builds a client whose agent runtime reads config's account, as Bootstrap
// has it built (BifrostConfig.AgentConfig, here agents), with plugins as its A2A plugins, and shuts
// it down when the test ends.
func newAgentTestClient(tb testing.TB, config *lib.Config, agents schemas.AgentsConfig, plugins ...schemas.A2APlugin) *bifrost.Bifrost {
	tb.Helper()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:     lib.NewBaseAccount(config),
		Logger:      bifrost.NewDefaultLogger(schemas.LogLevelError),
		A2APlugins:  plugins,
		AgentConfig: &agents,
	})
	require.NoError(tb, err)
	tb.Cleanup(client.Shutdown)
	return client
}

// newAgentTestRuntime builds a client whose agent runtime reads config's account, with loopback
// upstreams allowed, and shuts it down when the test ends.
func newAgentTestRuntime(t *testing.T, config *lib.Config) *bifrost.Bifrost {
	t.Helper()
	return newAgentTestClient(t, config, schemas.AgentsConfig{PrivateAllowlist: func() []string { return []string{"127.0.0.1"} }})
}

// registerTestAgent registers an enabled agent named name as the create route does: the registration
// is built from what the route's body sends, the runtime validates it, the config store writes it,
// then the live store and the runtime follow.
func registerTestAgent(config *lib.Config, runtime *bifrost.Bifrost, name, agentCardURL string, fields agentRegistrationFields) (schemas.AgentRegistrationView, error) {
	ctx := context.Background()
	reg := newAgentRegistration(name, agentCardURL, true, false, fields)
	if err := runtime.ValidateAgent(ctx, reg); err != nil {
		return schemas.AgentRegistrationView{}, err
	}
	if err := config.ConfigStore.CreateAgentRegistration(ctx, reg); err != nil {
		return schemas.AgentRegistrationView{}, err
	}
	if err := (&liveAgentManager{config: config, runtime: runtime}).ReloadAgentRegistration(ctx, reg.ID); err != nil {
		return schemas.AgentRegistrationView{}, err
	}
	return reg.Redacted(), nil
}

// agentCardUpstream serves an Agent Card with a JSON-RPC interface on the same host and returns the
// card's URL.
func agentCardUpstream(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	card := &a2a.AgentCard{Name: "upstream", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(server.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	return server.URL + a2asrv.WellKnownAgentCardPath
}

// agentRequest builds a management request for the agent with ID id with body.
func agentRequest(id, body string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	if id != "" {
		ctx.SetUserValue("id", id)
	}
	ctx.Request.SetBodyString(body)
	return ctx
}

// agentIDNamed returns the ID of the agent the config store holds under name, failing the test when
// it holds none.
func agentIDNamed(tb testing.TB, config *lib.Config, name string) string {
	tb.Helper()
	ids, err := config.ConfigStore.GetAgentIDsByName(context.Background(), []string{name})
	require.NoError(tb, err)
	id, ok := ids[name]
	require.True(tb, ok, "agent %q is stored", name)
	return id
}

// agentStoreFaults wraps a config store and fails its agent registration reads with getErr, or its
// deletes with deleteErr, when set.
type agentStoreFaults struct {
	configstore.ConfigStore
	getErr, deleteErr error
}

// GetAgentRegistration answers getErr when set, and the wrapped store's read otherwise.
func (s agentStoreFaults) GetAgentRegistration(ctx context.Context, id string) (*schemas.AgentRegistration, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.ConfigStore.GetAgentRegistration(ctx, id)
}

// DeleteAgentRegistration answers deleteErr when set, and the wrapped store's delete otherwise.
func (s agentStoreFaults) DeleteAgentRegistration(ctx context.Context, id string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.ConfigStore.DeleteAgentRegistration(ctx, id)
}

// TestAgentRoutesWriteTheRowThenHaveTheManagerFollow checks that each agent write route writes the
// registration's row itself and then makes one manager call naming it, after which the live store
// and the runtime hold what the row holds: a create is served, a disable stops it, and a delete
// drops the record. The read routes answer from the rows.
func TestAgentRoutesWriteTheRowThenHaveTheManagerFollow(t *testing.T) {
	ctx := context.Background()
	config := agentTestConfig(t, &lib.Config{})
	runtime := newAgentTestRuntime(t, config)
	manager := &liveAgentManager{config: config, runtime: runtime}
	h, err := NewAgentGatewayHandler(manager, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	cardURL := agentCardUpstream(t)

	create := agentRequest("", `{"name":"alpha","agent_card_url":`+strconv.Quote(cardURL)+`,"allow_by_default":true}`)
	h.create(create)
	require.Equal(t, fasthttp.StatusCreated, create.Response.StatusCode(), string(create.Response.Body()))
	requireSingleAuditChange(t, create, "agent.created")
	id := agentIDNamed(t, config, "alpha")
	require.Contains(t, string(create.Response.Body()), `"id":"`+id+`"`, "the answer carries the agent's ID")
	stored, err := config.ConfigStore.GetAgentRegistration(ctx, id)
	require.NoError(t, err)
	require.True(t, stored.AllowByDefault)
	require.Equal(t, []string{id}, manager.reloads)
	record, ok := config.LiveStore.Collections.Agents.Get(id)
	require.True(t, ok)
	require.True(t, record.AllowByDefault)
	_, ok = runtime.AgentProtocolHandler(id)
	require.True(t, ok, "the created agent is served")

	list := agentRequest("", "")
	h.list(list)
	require.Equal(t, fasthttp.StatusOK, list.Response.StatusCode())
	require.Contains(t, string(list.Response.Body()), `"name":"alpha"`)

	update := agentRequest(id, `{"agent_card_url":`+strconv.Quote(cardURL)+`,"enabled":false}`)
	h.update(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), string(update.Response.Body()))
	requireSingleAuditChange(t, update, "agent.updated")
	require.Equal(t, []string{id, id}, manager.reloads)
	record, ok = config.LiveStore.Collections.Agents.Get(id)
	require.True(t, ok)
	require.False(t, record.Enabled)
	require.Equal(t, "alpha", record.Name, "an update that sends no name keeps the name")
	_, ok = runtime.AgentProtocolHandler(id)
	require.False(t, ok, "the disabled agent is no longer served")

	get := agentRequest(id, "")
	h.get(get)
	require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode())
	require.Contains(t, string(get.Response.Body()), `"enabled":false`)

	remove := agentRequest(id, "")
	h.delete(remove)
	require.Equal(t, fasthttp.StatusNoContent, remove.Response.StatusCode(), string(remove.Response.Body()))
	requireSingleAuditChange(t, remove, "agent.deleted")
	require.Equal(t, []string{id}, manager.removals)
	_, err = config.ConfigStore.GetAgentRegistration(ctx, id)
	require.ErrorIs(t, err, configstore.ErrNotFound)
	_, ok = config.LiveStore.Collections.Agents.Get(id)
	require.False(t, ok, "the deleted agent's record is dropped")

	missing := agentRequest(id, "")
	h.delete(missing)
	require.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode())
	require.Empty(t, liveAuditChanges(missing), "a missing agent records nothing")
	require.Equal(t, []string{id}, manager.removals, "a missing agent reaches no manager")
}

// TestAgentReloadFailureAnswersTheSharedFiveHundred checks that an agent write saved whose memory
// cannot follow is recorded, keeps its row and answers the shared saved-but-not-loaded 500, and
// that a create or update still reloads the virtual keys that gained or lost the agent's grant: a
// retried create is refused as a duplicate, and a retried update reads the registration already
// written, so neither would reload a key this write changed.
func TestAgentReloadFailureAnswersTheSharedFiveHundred(t *testing.T) {
	ctx := context.Background()
	config := agentTestConfig(t, &lib.Config{})
	for _, id := range []string{"vk-v", "vk-w"} {
		seedVirtualKey(t, ctx, config.ConfigStore, id, "", "")
	}
	runtime := newAgentTestRuntime(t, config)
	manager := &liveAgentManager{config: config, runtime: runtime, err: &lib.SavedNotAppliedError{Err: errors.New("re-read failed")}}
	reloader := &reloadCountingGovernanceManager{}
	h, err := NewAgentGatewayHandler(manager, config, reloader)
	require.NoError(t, err)

	create := agentRequest("", `{"name":"alpha","agent_card_url":"https://alpha.example/card","enabled":false,"virtual_key_ids":["vk-v"]}`)
	h.create(create)
	require.Equal(t, fasthttp.StatusInternalServerError, create.Response.StatusCode(), string(create.Response.Body()))
	require.Contains(t, string(create.Response.Body()), "Agent created in database but failed to reload in-memory state")
	require.Contains(t, string(create.Response.Body()), SavedNotAppliedCode)
	requireSingleAuditChange(t, create, "agent.created")
	require.Equal(t, [][]string{{"vk-v"}}, reloader.reloadedBatches, "the key the new agent granted is reloaded")
	id := agentIDNamed(t, config, "alpha")
	_, err = config.ConfigStore.GetAgentRegistration(ctx, id)
	require.NoError(t, err, "the created row is kept")

	reloader.reloadedBatches = nil
	update := agentRequest(id, `{"agent_card_url":"https://alpha.example/card","enabled":false,"virtual_key_ids":["vk-w"]}`)
	h.update(update)
	require.Equal(t, fasthttp.StatusInternalServerError, update.Response.StatusCode(), string(update.Response.Body()))
	require.Contains(t, string(update.Response.Body()), "Agent updated in database but failed to reload in-memory state")
	requireSingleAuditChange(t, update, "agent.updated")
	require.Equal(t, [][]string{{"vk-v", "vk-w"}}, reloader.reloadedBatches, "the keys the update dropped and granted are reloaded")
	stored, err := config.ConfigStore.GetAgentRegistration(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []string{"vk-w"}, stored.VirtualKeyIDs, "the updated row is kept")

	reloader.reloadedBatches = nil
	remove := agentRequest(id, "")
	h.delete(remove)
	require.Equal(t, fasthttp.StatusInternalServerError, remove.Response.StatusCode(), string(remove.Response.Body()))
	require.Contains(t, string(remove.Response.Body()), "Agent deleted in database but failed to reload in-memory state")
	requireSingleAuditChange(t, remove, "agent.deleted")
	require.Empty(t, reloader.reloadedBatches, "a delete leaves the keys that granted the agent to its manager")
	require.Equal(t, []string{id}, manager.removals)
}

// TestAgentCreateChecksTheNameBeforeTheCard checks that creating an enabled agent with a name
// another agent has answers 409 without fetching the new agent's card, so the conflict is reported
// whether or not the card is reachable; a free name's card is then fetched and refused.
func TestAgentCreateChecksTheNameBeforeTheCard(t *testing.T) {
	config := agentTestConfig(t, &lib.Config{})
	runtime := newAgentTestRuntime(t, config)
	_, err := registerTestAgent(config, runtime, "alpha", agentCardUpstream(t), agentRegistrationFields{AllowByDefault: true})
	require.NoError(t, err)
	var fetches atomic.Int32
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(missing.Close)
	h, err := NewAgentGatewayHandler(&liveAgentManager{config: config, runtime: runtime}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	cardURL := missing.URL + a2asrv.WellKnownAgentCardPath

	taken := agentRequest("", `{"name":"alpha","agent_card_url":"`+cardURL+`","enabled":true}`)
	h.create(taken)
	require.Equal(t, fasthttp.StatusConflict, taken.Response.StatusCode(), string(taken.Response.Body()))
	require.Contains(t, string(taken.Response.Body()), "agent already exists: alpha")
	require.Zero(t, fetches.Load(), "the card is not fetched")

	free := agentRequest("", `{"name":"beta","agent_card_url":"`+cardURL+`","enabled":true}`)
	h.create(free)
	require.Equal(t, fasthttp.StatusBadRequest, free.Response.StatusCode(), string(free.Response.Body()))
	require.NotZero(t, fetches.Load(), "a free name's card is fetched")
}

// TestAgentWriteThatFailsLeavesMemoryAlone checks that an agent write the database refuses, or
// whose stored row cannot be read first, records nothing and reaches no manager, so the runtime
// and the record stay as they were.
func TestAgentWriteThatFailsLeavesMemoryAlone(t *testing.T) {
	config := agentTestConfig(t, &lib.Config{})
	runtime := newAgentTestRuntime(t, config)
	alpha, err := registerTestAgent(config, runtime, "alpha", agentCardUpstream(t), agentRegistrationFields{AllowByDefault: true})
	require.NoError(t, err)
	manager := &liveAgentManager{config: config, runtime: runtime}

	h, err := NewAgentGatewayHandler(manager, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	duplicate := agentRequest("", `{"name":"alpha","agent_card_url":"https://alpha.example/card","enabled":false}`)
	h.create(duplicate)
	require.Equal(t, fasthttp.StatusConflict, duplicate.Response.StatusCode())
	require.Contains(t, string(duplicate.Response.Body()), "agent already exists: alpha")
	require.Empty(t, liveAuditChanges(duplicate), "a refused write records nothing")

	store := config.ConfigStore
	config.ConfigStore = agentStoreFaults{ConfigStore: store, getErr: errors.New("registration store unavailable")}
	update := agentRequest(alpha.ID, `{"agent_card_url":"https://alpha.example/card","enabled":false}`)
	h.update(update)
	require.Equal(t, fasthttp.StatusInternalServerError, update.Response.StatusCode())
	remove := agentRequest(alpha.ID, "")
	h.delete(remove)
	require.Equal(t, fasthttp.StatusInternalServerError, remove.Response.StatusCode())

	config.ConfigStore = agentStoreFaults{ConfigStore: store, deleteErr: errors.New("delete failed")}
	remove = agentRequest(alpha.ID, "")
	h.delete(remove)
	config.ConfigStore = store
	require.Equal(t, fasthttp.StatusInternalServerError, remove.Response.StatusCode())
	require.NotContains(t, string(remove.Response.Body()), "deleted in database", "a failed delete is not answered as saved")
	require.Empty(t, liveAuditChanges(remove), "a failed delete records nothing")

	require.Empty(t, manager.reloads, "no failed write reaches the manager")
	require.Empty(t, manager.removals, "no failed write reaches the manager")
	_, ok := runtime.AgentProtocolHandler(alpha.ID)
	require.True(t, ok, "the agent is still served")
	record, ok := config.LiveStore.Collections.Agents.Get(alpha.ID)
	require.True(t, ok)
	require.True(t, record.Enabled, "the record is unchanged")
}

// TestAgentListAndGetAnswerWithoutSecrets checks that the list and get routes answer a stored
// registration with its credentials masked: a header's stored value never leaves the gateway.
func TestAgentListAndGetAnswerWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	config := agentTestConfig(t, &lib.Config{})
	runtime := newAgentTestRuntime(t, config)
	h, err := NewAgentGatewayHandler(&liveAgentManager{config: config, runtime: runtime}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	auth := &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"x-api-key": *schemas.NewSecretVar("sk-agent-route-secret")}}
	now := time.Now().UTC()
	alpha := &schemas.AgentRegistration{Name: "alpha", AgentCardURL: "https://alpha.example/card", DiscoveryAuth: auth, RuntimeAuth: auth, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, alpha))

	list := agentRequest("", "")
	h.list(list)
	get := agentRequest(alpha.ID, "")
	h.get(get)
	for route, request := range map[string]*fasthttp.RequestCtx{"list": list, "get": get} {
		body := string(request.Response.Body())
		require.Equal(t, fasthttp.StatusOK, request.Response.StatusCode(), body)
		require.Contains(t, body, `"name":"alpha"`, route)
		require.Contains(t, body, `\u003cREDACTED\u003e`, "%s masks the stored credentials", route)
		require.NotContains(t, body, "sk-agent-route-secret", "%s never answers a stored secret", route)
	}
}
