package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// agentAccess allows each user the agents named for them and, when others is
// set, acting on anyone's connection.
type agentAccess struct {
	allowed map[string][]string
	others  bool
}

func (a agentAccess) IsAgentAllowedForUser(_ context.Context, agentName, userID string) bool {
	for _, name := range a.allowed[userID] {
		if name == agentName {
			return true
		}
	}
	return false
}

func (a agentAccess) IsAgentConnectionActionAllowedOnOthers(*fasthttp.RequestCtx) bool {
	return a.others
}

// connectionsGateway serves the agent management and connections routes over a
// SQLite config store holding agent "tasks" (per_user_oauth with an entered
// client and endpoints at https://as.example) and agent "plain" (no auth).
type connectionsGateway struct {
	router  *router.Router
	store   configstore.ConfigStore
	cache   *evictionLog
	manager *agent.Manager
	config  *lib.Config
}

func newConnectionsGateway(t *testing.T, access agentAccess) *connectionsGateway {
	t.Helper()
	cfg, store := newSignInConfig(t)
	libtest.SaveClientSettings(t, cfg, func(c *configstore.ClientConfig) {
		c.A2AExternalClientURL = schemas.NewSecretVar("https://gateway.example")
	})
	card := &a2a.AgentCard{Name: "fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("http://unused/rpc", a2a.TransportProtocolJSONRPC)}}
	upstream := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	t.Cleanup(upstream.Close)
	gatewayStore, ok := store.(agent.Store)
	require.True(t, ok)
	newManager := func() *agent.Manager {
		manager, err := agent.NewManager(context.Background(), gatewayStore, nil, "", http.DefaultClient, agent.ManagerConfig{
			PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} },
			ExternalURLProvider:      cfg.GetA2AExternalClientURL,
			UserOAuth:                cfg.OAuthProvider,
		})
		require.NoError(t, err)
		t.Cleanup(manager.Close)
		return manager
	}
	manager := newManager()
	var err error
	cardURL := upstream.URL + a2asrv.WellKnownAgentCardPath
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "tasks", AgentCardURL: cardURL, CredentialOrigins: []string{"http://unused"}, RuntimeAuth: &schemas.UpstreamAuth{
		Type: schemas.MCPAuthTypePerUserOauth,
		PerUserOAuth: &schemas.AgentPerUserOAuth{
			ClientID:     schemas.NewSecretVar("agent-app"),
			AuthorizeURL: "https://as.example/authorize",
			TokenURL:     "https://as.example/token",
			Scopes:       []string{"tasks.read"},
		},
	}})
	require.NoError(t, err)
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "plain", AgentCardURL: cardURL, CredentialOrigins: []string{"http://unused"}})
	require.NoError(t, err)
	// "down" uses per_user_oauth but its card server has stopped answering.
	stopped := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "down", AgentCardURL: stopped.URL + a2asrv.WellKnownAgentCardPath, CredentialOrigins: []string{"http://unused"}, RuntimeAuth: &schemas.UpstreamAuth{
		Type:         schemas.MCPAuthTypePerUserOauth,
		PerUserOAuth: &schemas.AgentPerUserOAuth{ClientID: schemas.NewSecretVar("agent-app"), AuthorizeURL: "https://as.example/authorize", TokenURL: "https://as.example/token"},
	}})
	require.NoError(t, err)
	stopped.Close()
	// Serve from a manager loaded from the store, as after a restart, so every
	// agent's card is fetched again on first use.
	manager.Close()
	manager = newManager()

	cache := &evictionLog{}
	r := router.New()
	gateway, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, cfg, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	gateway.RegisterManagementRoutes(r)
	connections, err := NewAgentConnectionsHandler(manager, localAgentManager{runtime: manager}, access, cache, cfg)
	require.NoError(t, err)
	connections.RegisterRoutes(r)
	return &connectionsGateway{router: r, store: store, cache: cache, manager: manager, config: cfg}
}

// call sends method path with body as callerUserID ("" for none) and returns
// the status and the decoded answer (nil for an empty body).
func (g *connectionsGateway) call(t *testing.T, method, path, body, callerUserID string) (int, map[string]any) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.Header.SetHost("localhost:8080")
	req.SetRequestURI(path)
	req.SetBodyString(body)
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	if callerUserID != "" {
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, callerUserID)
	}
	g.router.Handler(&ctx)
	if len(ctx.Response.Body()) == 0 {
		return ctx.Response.StatusCode(), nil
	}
	var answer map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &answer), string(ctx.Response.Body()))
	return ctx.Response.StatusCode(), answer
}

// seedConnection stores an active credential of mode for owner at upstream.
func (g *connectionsGateway) seedConnection(t *testing.T, id string, upstream schemas.UpstreamRef, mode schemas.MCPAuthMode, owner string) {
	t.Helper()
	configID := tables.AgentOAuthConfigID(upstream.ID)
	if upstream.Kind == schemas.UpstreamKindMCPClient {
		configID = "mcp-config-" + id
	}
	if existing, err := g.store.GetOauthConfigByID(context.Background(), configID); err == nil && existing == nil {
		require.NoError(t, g.store.CreateOauthConfig(context.Background(), &tables.TableOauthConfig{ID: configID, AuthorizeURL: "https://as.example/authorize", TokenURL: "https://as.example/token", RedirectURI: "https://gateway.example/api/oauth/callback", Status: "authorized"}))
	}
	token := &tables.TableMCPOauthToken{ID: id, AuthMode: string(mode), Status: "active", AccessToken: "access-" + id, TokenType: "Bearer", OauthConfigID: configID, Scopes: `["tasks.read"]`}
	if mode == schemas.MCPAuthModeUser {
		token.UserID = &owner
	} else {
		token.VirtualKeyID = &owner
	}
	token.SetUpstream(upstream)
	require.NoError(t, g.store.CreateOauthToken(context.Background(), token))
}

func connectionIDs(answer map[string]any) []string {
	var ids []string
	for _, row := range answer["connections"].([]any) {
		ids = append(ids, row.(map[string]any)["id"].(string))
	}
	return ids
}

// A signed-in user allowed to call a per_user_oauth agent starts their own
// sign-in at its authorization server, bound to their user ID and the agent;
// the pending sign-in is reused, and everything else is refused.
func TestAgentConnectionsConnect(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{allowed: map[string][]string{"alice": {"tasks", "plain", "down"}}})

	status, answer := g.call(t, fasthttp.MethodPost, "/api/agents/connections/connect", `{"agent_name":"tasks","origin":"home"}`, "alice")
	require.Equal(t, fasthttp.StatusOK, status, answer)
	require.True(t, strings.HasPrefix(answer["authorize_url"].(string), "https://as.example/authorize?"), answer["authorize_url"])
	flowID := answer["flow_id"].(string)
	flow, err := g.store.GetOauthUserSessionByID(context.Background(), flowID)
	require.NoError(t, err)
	require.Equal(t, schemas.AgentRef("tasks"), flow.Upstream())
	require.Equal(t, string(schemas.MCPAuthModeUser), flow.FlowMode)
	require.Equal(t, "alice", *flow.UserID)
	require.NotEmpty(t, flow.BrowserBindingHash, "the sign-in is bound to the browser that started it, or its callback is refused")
	require.Equal(t, tables.MCPOauthFlowOriginHome, flow.Origin)
	require.Equal(t, "https://gateway.example/api/oauth/callback", flow.RedirectURI)

	status, again := g.call(t, fasthttp.MethodPost, "/api/agents/connections/connect", `{"agent_name":"tasks"}`, "alice")
	require.Equal(t, fasthttp.StatusOK, status, again)
	require.Equal(t, flowID, again["flow_id"], "the pending sign-in is reused")

	for _, test := range []struct {
		name, body, user string
		status           int
		message          string
	}{
		{"no user", `{"agent_name":"tasks"}`, "", fasthttp.StatusForbidden, "Connecting to an agent needs a signed-in user."},
		{"not allowed", `{"agent_name":"tasks"}`, "bob", fasthttp.StatusNotFound, "Agent not found"},
		{"not per_user_oauth", `{"agent_name":"plain"}`, "alice", fasthttp.StatusNotFound, "Agent not found, or it does not use per-user OAuth"},
		{"no agent name", `{}`, "alice", fasthttp.StatusBadRequest, "agent_name is required"},
		{"unknown origin", `{"agent_name":"tasks","origin":"elsewhere"}`, "alice", fasthttp.StatusBadRequest, `Unknown origin "elsewhere"`},
		{"card unreachable", `{"agent_name":"down"}`, "alice", fasthttp.StatusInternalServerError, "the sign-in to agent down could not be started: the gateway logs say why"},
	} {
		status, answer := g.call(t, fasthttp.MethodPost, "/api/agents/connections/connect", test.body, test.user)
		require.Equal(t, test.status, status, test.name)
		require.Equal(t, test.message, answer["error"].(map[string]any)["message"], test.name)
	}
}

// The list holds agent connections only, newest first, filtered and paged,
// with what the caller may do on each.
func TestAgentConnectionsList(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{})
	g.seedConnection(t, "alice-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeUser, "alice")
	time.Sleep(10 * time.Millisecond)
	g.seedConnection(t, "vk-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeVK, "vk-1")
	time.Sleep(10 * time.Millisecond)
	g.seedConnection(t, "bob-notes", schemas.AgentRef("notes"), schemas.MCPAuthModeUser, "bob")
	g.seedConnection(t, "alice-mcp", schemas.MCPClientRef("tasks"), schemas.MCPAuthModeUser, "alice")

	status, answer := g.call(t, fasthttp.MethodGet, "/api/agents/connections", "", "alice")
	require.Equal(t, fasthttp.StatusOK, status, answer)
	require.Equal(t, []string{"bob-notes", "vk-tasks", "alice-tasks"}, connectionIDs(answer))
	require.EqualValues(t, 3, answer["total"])
	rows := answer["connections"].([]any)
	own := rows[2].(map[string]any)
	require.Equal(t, map[string]any{
		"id": "alice-tasks", "kind": "connection", "agent_name": "tasks", "auth_mode": "user", "user_id": "alice",
		"status": "active", "scopes": []any{"tasks.read"}, "created_at": own["created_at"], "can_reconnect": true, "can_revoke": true,
	}, own)
	other := rows[0].(map[string]any)
	require.Equal(t, false, other["can_reconnect"], "another user's connection")
	require.Equal(t, false, other["can_revoke"], "another user's connection")
	key := rows[1].(map[string]any)
	require.Equal(t, true, key["can_reconnect"], "a virtual key's connection")
	require.Equal(t, map[string]any{"id": "vk-1", "name": ""}, key["virtual_key"])

	for _, test := range []struct {
		query string
		ids   []string
	}{
		{"agent=tasks", []string{"vk-tasks", "alice-tasks"}},
		{"auth_mode=vk", []string{"vk-tasks"}},
		{"user_id=alice,bob", []string{"bob-notes", "alice-tasks"}},
		{"status=needs_reauth", nil},
		{"limit=1&offset=1", []string{"vk-tasks"}},
	} {
		status, answer := g.call(t, fasthttp.MethodGet, "/api/agents/connections?"+test.query, "", "alice")
		require.Equal(t, fasthttp.StatusOK, status, test.query)
		require.Equal(t, test.ids, connectionIDs(answer), test.query)
	}
	for query, message := range map[string]string{
		"auth_mode=session": `Unknown auth_mode "session": agent connections belong to a user or a virtual key`,
		"limit=0":           "limit must be between 1 and 200",
		"offset=-1":         "offset must be zero or more",
	} {
		status, answer := g.call(t, fasthttp.MethodGet, "/api/agents/connections?"+query, "", "alice")
		require.Equal(t, fasthttp.StatusBadRequest, status, query)
		require.Equal(t, message, answer["error"].(map[string]any)["message"], query)
	}
}

// A user reconnects their own connection and a virtual key's, each sign-in
// bound to the connection's owner; another user's is refused and an MCP
// credential is not an agent connection.
func TestAgentConnectionsReauth(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{})
	g.seedConnection(t, "alice-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeUser, "alice")
	g.seedConnection(t, "vk-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeVK, "vk-1")
	g.seedConnection(t, "alice-mcp", schemas.MCPClientRef("tasks"), schemas.MCPAuthModeUser, "alice")

	for id, owner := range map[string]struct {
		mode, identity string
		of             func(*tables.TableMCPOauthFlow) *string
	}{
		"alice-tasks": {"user", "alice", func(f *tables.TableMCPOauthFlow) *string { return f.UserID }},
		"vk-tasks":    {"vk", "vk-1", func(f *tables.TableMCPOauthFlow) *string { return f.VirtualKeyID }},
	} {
		status, answer := g.call(t, fasthttp.MethodPost, "/api/agents/connections/"+id+"/reauth", "", "alice")
		require.Equal(t, fasthttp.StatusOK, status, answer)
		flow, err := g.store.GetOauthUserSessionByID(context.Background(), answer["flow_id"].(string))
		require.NoError(t, err)
		require.Equal(t, owner.mode, flow.FlowMode, id)
		require.NotNil(t, owner.of(flow), id)
		require.Equal(t, owner.identity, *owner.of(flow), id)
		require.Equal(t, schemas.AgentRef("tasks"), flow.Upstream(), id)
	}

	status, answer := g.call(t, fasthttp.MethodPost, "/api/agents/connections/alice-tasks/reauth", "", "bob")
	require.Equal(t, fasthttp.StatusForbidden, status)
	require.Equal(t, "Only the user a connection belongs to can reconnect it.", answer["error"].(map[string]any)["message"])
	status, answer = g.call(t, fasthttp.MethodPost, "/api/agents/connections/alice-mcp/reauth", "", "alice")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "Agent connection not found", answer["error"].(map[string]any)["message"])
}

// Revoking a connection deletes it with its pending sign-ins and evicts it;
// a sign-in in progress is revoked alone. Another user's connection needs the
// server's permission, and an MCP credential is not an agent connection.
func TestAgentConnectionsRevoke(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{allowed: map[string][]string{"alice": {"tasks"}}})
	g.seedConnection(t, "alice-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeUser, "alice")
	g.seedConnection(t, "alice-mcp", schemas.MCPClientRef("tasks"), schemas.MCPAuthModeUser, "alice")
	_, started := g.call(t, fasthttp.MethodPost, "/api/agents/connections/connect", `{"agent_name":"tasks"}`, "alice")
	pending := started["flow_id"].(string)

	status, answer := g.call(t, fasthttp.MethodDelete, "/api/agents/connections/alice-tasks", "", "bob")
	require.Equal(t, fasthttp.StatusForbidden, status)
	require.Equal(t, "You can only revoke your own agent connections.", answer["error"].(map[string]any)["message"])
	status, answer = g.call(t, fasthttp.MethodDelete, "/api/agents/connections/alice-mcp", "", "alice")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "Agent connection not found", answer["error"].(map[string]any)["message"])

	status, _ = g.call(t, fasthttp.MethodDelete, "/api/agents/connections/alice-tasks", "", "alice")
	require.Equal(t, fasthttp.StatusNoContent, status)
	token, err := g.store.GetOauthUserTokenByID(context.Background(), "alice-tasks")
	require.NoError(t, err)
	require.Nil(t, token)
	flow, err := g.store.GetOauthUserSessionByID(context.Background(), pending)
	require.NoError(t, err)
	require.Nil(t, flow, "the pending sign-in goes with the connection")
	require.Contains(t, g.cache.logged(), "token alice-tasks")
	mcp, err := g.store.GetOauthUserTokenByID(context.Background(), "alice-mcp")
	require.NoError(t, err)
	require.NotNil(t, mcp)

	_, started = g.call(t, fasthttp.MethodPost, "/api/agents/connections/connect", `{"agent_name":"tasks"}`, "alice")
	status, _ = g.call(t, fasthttp.MethodDelete, "/api/agents/connections/"+started["flow_id"].(string), "", "alice")
	require.Equal(t, fasthttp.StatusNoContent, status)
	flow, err = g.store.GetOauthUserSessionByID(context.Background(), started["flow_id"].(string))
	require.NoError(t, err)
	require.Nil(t, flow)

	others := newConnectionsGateway(t, agentAccess{others: true})
	others.seedConnection(t, "alice-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeUser, "alice")
	status, _ = others.call(t, fasthttp.MethodDelete, "/api/agents/connections/alice-tasks", "", "bob")
	require.Equal(t, fasthttp.StatusNoContent, status, "the server lets bob act on others' connections")
}

// Re-registering a per_user_oauth agent's client asks its callers to sign in
// again; an agent without per_user_oauth answers 404.
func TestAgentConnectionsReregister(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{})
	g.seedConnection(t, "alice-tasks", schemas.AgentRef("tasks"), schemas.MCPAuthModeUser, "alice")

	status, _ := g.call(t, fasthttp.MethodPost, "/api/agents/tasks/oauth/reregister", "", "alice")
	require.Equal(t, fasthttp.StatusNoContent, status)
	token, err := g.store.GetOauthUserTokenByID(context.Background(), "alice-tasks")
	require.NoError(t, err)
	require.Equal(t, "needs_reauth", token.Status)
	client, err := g.store.GetOauthConfigByID(context.Background(), tables.AgentOAuthConfigID("tasks"))
	require.NoError(t, err)
	require.Nil(t, client)

	for _, name := range []string{"plain", "missing"} {
		status, answer := g.call(t, fasthttp.MethodPost, "/api/agents/"+name+"/oauth/reregister", "", "alice")
		require.Equal(t, fasthttp.StatusNotFound, status, name)
		require.Equal(t, "Agent not found, or it does not use per-user OAuth", answer["error"].(map[string]any)["message"], name)
	}
}

// A re-register the deployment saved but could not apply everywhere is still
// recorded and answered as saved; one that failed outright records nothing.
func TestAgentConnectionsReregisterSavedButNotApplied(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{})
	reregister := func(err error) (int, string, []configstore.AuditChange) {
		var ctx fasthttp.RequestCtx
		ctx.SetUserValue("name", "tasks")
		h, newErr := NewAgentConnectionsHandler(g.manager, deleteResultRegistrations{resetErr: err}, agentAccess{}, g.cache, g.config)
		require.NoError(t, newErr)
		h.reregister(&ctx)
		changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		var answer struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(ctx.Response.Body(), &answer)
		return ctx.Response.StatusCode(), answer.Error.Message, changes
	}

	status, message, changes := reregister(&lib.SavedNotAppliedError{Err: errors.New("broadcast failed")})
	require.Equal(t, fasthttp.StatusInternalServerError, status)
	require.Equal(t, "The agent's OAuth client was reset in database but failed to reload in-memory state", message)
	require.Len(t, changes, 1)
	require.Equal(t, "agent.oauth_reregistered", changes[0].EventName)

	status, message, changes = reregister(errors.New("store down"))
	require.Equal(t, fasthttp.StatusInternalServerError, status)
	require.NotContains(t, message, "store down")
	require.Empty(t, changes)
}

// The connections routes sit beside the agent routes without reserving a
// name: an agent named "connections" keeps its update, delete and
// re-register routes, and only GET /api/agents/connections lists connections.
func TestAgentConnectionsRoutesResolve(t *testing.T) {
	g := newConnectionsGateway(t, agentAccess{})

	status, answer := g.call(t, fasthttp.MethodGet, "/api/agents/connections", "", "")
	require.Equal(t, fasthttp.StatusOK, status)
	require.Contains(t, answer, "connections")
	status, answer = g.call(t, fasthttp.MethodPost, "/api/agents/connections/oauth/reregister", "", "")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "Agent not found, or it does not use per-user OAuth", answer["error"].(map[string]any)["message"], "the agent named connections is re-registered")
	status, answer = g.call(t, fasthttp.MethodDelete, "/api/agents/connections/some-row", "", "")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "Agent connection not found", answer["error"].(map[string]any)["message"])
	status, answer = g.call(t, fasthttp.MethodDelete, "/api/agents/connections", "", "")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "agent not found", answer["error"].(map[string]any)["message"], "the agent named connections is deleted through the agent route")
	status, answer = g.call(t, fasthttp.MethodPut, "/api/agents/connections", `{"agent_card_url":"https://agent.example/card"}`, "")
	require.Equal(t, fasthttp.StatusNotFound, status)
	require.Equal(t, "agent not found", answer["error"].(map[string]any)["message"], "the agent named connections is updated through the agent route")
}
