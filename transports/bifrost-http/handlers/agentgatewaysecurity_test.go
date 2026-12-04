package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestAgentGatewayBypassedCredentialOrigins verifies permission changes stop before any manager call.
func TestAgentGatewayBypassedCredentialOrigins(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			h := &AgentGatewayHandler{}
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			ctx.Request.SetBodyString(`{"name":"fixture","credential_origins":["https://runtime.example.com"]}`)
			if operation == "create" {
				h.create(ctx)
			} else {
				h.update(ctx)
			}
			require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
		})
	}
}

// TestAgentGatewayReplacementCredentialOrigins preserves operator permissions on bypassed replacements.
func TestAgentGatewayReplacementCredentialOrigins(t *testing.T) {
	for _, bypassed := range []bool{false, true} {
		for _, field := range []string{"", `,"credential_origins":[]`, `,"credential_origins":["https://replacement.example.com"]`} {
			t.Run(fmt.Sprintf("bypassed=%t/field=%s", bypassed, field), func(t *testing.T) {
				origins := []string{"https://runtime.example.com"}
				store := &agentAuthStore{registrations: map[string]schemas.AgentRegistration{
					"fixture": {Name: "fixture", CredentialOrigins: origins},
				}}
				manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient)
				require.NoError(t, err)
				defer manager.Close()
				recorder := &recordingAgentRegistrationManager{}
				h, err := NewAgentGatewayHandler(manager, recorder, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
				require.NoError(t, err)
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue("name", "fixture")
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, bypassed)
				ctx.Request.SetBodyString(`{"agent_card_url":"https://agent.example.com/card","enabled":false` + field + `}`)
				h.update(ctx)
				if bypassed && field == `,"credential_origins":["https://replacement.example.com"]` {
					require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
					require.Zero(t, recorder.updateCalls)
					return
				}
				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				require.Equal(t, 1, recorder.updateCalls)
				if bypassed {
					require.Equal(t, origins, recorder.updateRequest.CredentialOrigins)
				} else if field == `,"credential_origins":["https://replacement.example.com"]` {
					require.Equal(t, []string{"https://replacement.example.com"}, recorder.updateRequest.CredentialOrigins)
				} else {
					require.Empty(t, recorder.updateRequest.CredentialOrigins)
				}
			})
		}
	}
}

// TestAgentGatewayPublicPolicyComesFromAuthentication verifies JSON cannot override the server-owned policy.
func TestAgentGatewayPublicPolicyComesFromAuthentication(t *testing.T) {
	for _, bypassed := range []bool{false, true} {
		t.Run(fmt.Sprint(bypassed), func(t *testing.T) {
			store := &agentAuthStore{}
			manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient)
			require.NoError(t, err)
			defer manager.Close()
			h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
			require.NoError(t, err)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, bypassed)
			ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture","agent_card_url":"https://agent.example.com/card","enabled":false,"require_public_target":%t}`, !bypassed))
			h.create(ctx)
			require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, bypassed, store.registrations["fixture"].RequirePublicTarget)
		})
	}
}

// TestAgentGatewayBypassedSecretReferences rejects operator-owned credentials on each management entry point.
func TestAgentGatewayBypassedSecretReferences(t *testing.T) {
	for _, reference := range []string{"env.AGENT_SECRET", "vault.agent-secret", "<REDACTED>"} {
		for _, operation := range []string{"create", "update", "inspect"} {
			t.Run(operation+"/"+reference, func(t *testing.T) {
				h := &AgentGatewayHandler{}
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture","agent_card_url":"https://agent.example.com/card","discovery_auth":{"type":"headers","headers":{"Authorization":%q}}}`, reference))
				switch operation {
				case "create":
					h.create(ctx)
				case "update":
					h.update(ctx)
				case "inspect":
					h.inspect(ctx)
				}
				require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
			})
		}
	}
}

// TestAgentGatewayBypassedRuntimeAndTLSReferences covers credentials outside discovery headers.
func TestAgentGatewayBypassedRuntimeAndTLSReferences(t *testing.T) {
	for _, field := range []string{"runtime_auth", "discovery_auth"} {
		for _, auth := range []string{`{"type":"oauth","oauth":{"client_id":"env.AGENT_ID","client_secret":"vault.agent-secret"}}`, `{"type":"none","tls":{"client_cert_pem":"env.AGENT_CERT","client_key_pem":"vault.agent-key"}}`, `{"type":"token_exchange","token_exchange":{"audience":"api://agent","client_id":"exchange-app","resource_private_key":"env.AGENT_KEY"}}`, `{"type":"per_user_oauth","per_user_oauth":{"client_id":"agent-app","client_secret":"vault.agent-secret"}}`} {
			t.Run(field+"/"+auth, func(t *testing.T) {
				h := &AgentGatewayHandler{}
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture",%q:%s}`, field, auth))
				h.create(ctx)
				require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
			})
		}
	}
}

// countingAgentRegistrations counts the writes that reach the registration manager.
type countingAgentRegistrations struct {
	fixedAgentRegistrationManager
	writes int
}

func (m *countingAgentRegistrations) CreateAgentRegistration(ctx context.Context, req agent.CreateRequest) (schemas.AgentRegistrationView, error) {
	m.writes++
	return m.fixedAgentRegistrationManager.CreateAgentRegistration(ctx, req)
}

func (m *countingAgentRegistrations) UpdateAgentRegistration(ctx context.Context, name string, req agent.UpdateRequest) (schemas.AgentRegistrationView, error) {
	m.writes++
	return m.fixedAgentRegistrationManager.UpdateAgentRegistration(ctx, name, req)
}

const tokenExchangeRuntimeAuth = `{"type":"token_exchange","token_exchange":{"audience":"api://agent","client_id":"exchange-app"}}`

// TestAgentGatewayTokenExchangeNeedsEnterprise refuses token_exchange runtime
// auth outside Enterprise before anything is written, on create and on an
// update that switches to it; an agent already on it can still be updated.
func TestAgentGatewayTokenExchangeNeedsEnterprise(t *testing.T) {
	store := &agentAuthStore{registrations: map[string]schemas.AgentRegistration{
		"plain":    {Name: "plain", AgentCardURL: "https://plain.example/card"},
		"exchange": {Name: "exchange", AgentCardURL: "https://exchange.example/card", RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{Audience: "api://agent", ClientID: schemas.NewSecretVar("exchange-app")}}},
	}}
	manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()
	registrations := &countingAgentRegistrations{}
	h, err := NewAgentGatewayHandler(manager, registrations, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)

	createCtx := &fasthttp.RequestCtx{}
	createCtx.Request.SetBodyString(`{"name":"new","agent_card_url":"https://new.example/card","runtime_auth":` + tokenExchangeRuntimeAuth + `}`)
	h.create(createCtx)
	require.Equal(t, fasthttp.StatusBadRequest, createCtx.Response.StatusCode())
	require.Contains(t, string(createCtx.Response.Body()), "auth_type 'token_exchange' is not supported")

	updateCtx := &fasthttp.RequestCtx{}
	updateCtx.SetUserValue("name", "plain")
	updateCtx.Request.SetBodyString(`{"runtime_auth":` + tokenExchangeRuntimeAuth + `}`)
	h.update(updateCtx)
	require.Equal(t, fasthttp.StatusBadRequest, updateCtx.Response.StatusCode())
	require.Contains(t, string(updateCtx.Response.Body()), "auth_type 'token_exchange' is not supported")
	require.Zero(t, registrations.writes, "a refused request writes nothing")

	updateCtx = &fasthttp.RequestCtx{}
	updateCtx.SetUserValue("name", "exchange")
	updateCtx.Request.SetBodyString(`{"runtime_auth":` + tokenExchangeRuntimeAuth + `}`)
	h.update(updateCtx)
	require.Equal(t, 1, registrations.writes, "an agent already on token_exchange is not refused by the gate")
}

// conflictingAgentRegistrations refuses every registration write with err.
type conflictingAgentRegistrations struct {
	fixedAgentRegistrationManager
	err error
}

func (m conflictingAgentRegistrations) CreateAgentRegistration(context.Context, agent.CreateRequest) (schemas.AgentRegistrationView, error) {
	return schemas.AgentRegistrationView{}, m.err
}

func (m conflictingAgentRegistrations) UpdateAgentRegistration(context.Context, string, agent.UpdateRequest) (schemas.AgentRegistrationView, error) {
	return schemas.AgentRegistrationView{}, m.err
}

// TestAgentGatewayIdPClientIDNeedsEnterprise refuses linking an identity-provider
// client ID outside Enterprise before anything is written, on create and update;
// omitting or clearing it is not refused, and Enterprise accepts it. A client ID
// another agent holds answers 409 naming that agent.
func TestAgentGatewayIdPClientIDNeedsEnterprise(t *testing.T) {
	store := &agentAuthStore{registrations: map[string]schemas.AgentRegistration{
		"plain":  {Name: "plain", AgentCardURL: "https://plain.example/card"},
		"linked": {Name: "linked", AgentCardURL: "https://linked.example/card", IdPClientID: "client-linked"},
	}}
	manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()
	registrations := &countingAgentRegistrations{}
	h, err := NewAgentGatewayHandler(manager, registrations, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)

	send := func(handler *AgentGatewayHandler, enterprise bool, name, body string) (int, string) {
		ctx := &fasthttp.RequestCtx{}
		ctx.SetUserValue(schemas.BifrostContextKeyIsEnterprise, enterprise)
		ctx.Request.SetBodyString(body)
		if name == "" {
			handler.create(ctx)
		} else {
			ctx.SetUserValue("name", name)
			handler.update(ctx)
		}
		return ctx.Response.StatusCode(), string(ctx.Response.Body())
	}
	create := func(clientID string) string {
		return `{"name":"new","agent_card_url":"https://new.example/card","idp_client_id":` + clientID + `}`
	}
	update := func(clientID string) string {
		return `{"agent_card_url":"https://plain.example/card","enabled":false,"idp_client_id":` + clientID + `}`
	}

	for _, request := range []struct{ name, body string }{{"", create(`"client-a"`)}, {"plain", update(`"client-a"`)}} {
		status, body := send(h, false, request.name, request.body)
		require.Equal(t, fasthttp.StatusBadRequest, status, body)
		require.Contains(t, body, "idp_client_id is not supported")
	}
	require.Zero(t, registrations.writes, "a refused request writes nothing")

	for _, request := range []struct{ name, body string }{
		{"", create(`""`)},
		{"plain", update(`""`)},
		{"plain", `{"agent_card_url":"https://plain.example/card","enabled":false}`},
	} {
		before := registrations.writes
		_, body := send(h, false, request.name, request.body)
		require.Equal(t, before+1, registrations.writes, "an omitted or empty client ID is not refused: %s", body)
	}
	linkedUpdate := func(clientID string) string {
		return `{"agent_card_url":"https://linked.example/card","enabled":false,"idp_client_id":` + clientID + `}`
	}
	before := registrations.writes
	_, body := send(h, false, "linked", linkedUpdate(`"client-linked"`))
	require.Equal(t, before+1, registrations.writes, "sending back the client ID the agent already links is not refused: %s", body)
	status, body := send(h, false, "linked", linkedUpdate(`"client-other"`))
	require.Equal(t, fasthttp.StatusBadRequest, status, body)
	require.Contains(t, body, "idp_client_id is not supported")

	for _, request := range []struct{ name, body string }{{"", create(`"client-a"`)}, {"plain", update(`"client-a"`)}} {
		before := registrations.writes
		_, body := send(h, true, request.name, request.body)
		require.Equal(t, before+1, registrations.writes, "Enterprise accepts a client ID: %s", body)
	}

	conflicting, err := NewAgentGatewayHandler(manager, conflictingAgentRegistrations{err: &configstore.ErrAgentIdPClientIDInUse{ClientID: "client-a", AgentName: "holder"}}, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	for _, request := range []struct{ name, body string }{{"", create(`"client-a"`)}, {"plain", update(`"client-a"`)}} {
		status, body := send(conflicting, true, request.name, request.body)
		require.Equal(t, fasthttp.StatusConflict, status, body)
		require.Contains(t, body, `client ID \"client-a\" is already linked to agent \"holder\"`)
	}
	unnamed, err := NewAgentGatewayHandler(manager, conflictingAgentRegistrations{err: &configstore.ErrAgentIdPClientIDInUse{ClientID: "client-a"}}, libtest.Config(t, nil, nil), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	status, body = send(unnamed, true, "", create(`"client-a"`))
	require.Equal(t, fasthttp.StatusConflict, status, body)
	require.Contains(t, body, `client ID \"client-a\" is already linked to another agent`)
}

// gateExchangeResolver is an identity-provider integration whose availability
// and settings check a test sets. Its other methods panic through the nil
// embedded interface, since a management request must not exchange anything.
type gateExchangeResolver struct {
	schemas.TokenExchangeIdPResolver
	available bool
	refuse    error
}

func (r *gateExchangeResolver) Available() bool { return r.available }

func (r *gateExchangeResolver) ValidateTokenExchangeConfig(context.Context, *schemas.TokenExchangeConfig) error {
	return r.refuse
}

// TestAgentGatewayTokenExchangeGate checks each refusal of token_exchange
// runtime auth with its exact message, in order: each step fixes the earliest
// fault and the next one answers, until the write goes through. An update that
// switches to token_exchange passes the same gate; an agent already on it only
// has its settings checked.
func TestAgentGatewayTokenExchangeGate(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	agents := &agentAuthStore{registrations: map[string]schemas.AgentRegistration{
		"plain":    {Name: "plain", AgentCardURL: "https://plain.example/card"},
		"exchange": {Name: "exchange", AgentCardURL: "https://exchange.example/card", RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{Audience: "api://agent", ClientID: schemas.NewSecretVar("exchange-app")}}},
	}}
	manager, err := agent.NewManager(context.Background(), agents, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()
	registrations := &countingAgentRegistrations{}
	config := libtest.Config(t, nil, nil)
	config.ConfigStore = store
	// The handler reads the setting from the live store, which the store's settings row does not reach here.
	setDualCredentialBehavior := func(behavior configstoreTables.DualCredentialConflictBehavior) {
		config.ConfigStore = nil
		libtest.SaveClientSettings(t, config, func(c *configstore.ClientConfig) { c.DualCredentialConflictBehavior = behavior })
		config.ConfigStore = store
	}
	setDualCredentialBehavior(configstoreTables.DualCredentialConflictBehaviorError)
	h, err := NewAgentGatewayHandler(manager, registrations, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	resolver := &gateExchangeResolver{refuse: errors.New("synthetic refusal of these token_exchange settings")}

	enterprise := false
	send := func(name, body string) (int, string) {
		var req fasthttp.Request
		req.SetBodyString(body)
		// Init attaches a server, so the store's queries can use the request as their context.
		ctx := initCtx(&req)
		ctx.SetUserValue(schemas.BifrostContextKeyIsEnterprise, enterprise)
		if name == "" {
			h.create(ctx)
		} else {
			ctx.SetUserValue("name", name)
			h.update(ctx)
		}
		return ctx.Response.StatusCode(), string(ctx.Response.Body())
	}
	refused := func(name, body string, status int, message string) {
		t.Helper()
		before := registrations.writes
		gotStatus, gotBody := send(name, body)
		require.Equal(t, status, gotStatus, gotBody)
		require.Contains(t, gotBody, message)
		require.Equal(t, before, registrations.writes, "a refused request writes nothing")
	}
	written := func(name, body string) {
		t.Helper()
		before := registrations.writes
		_, gotBody := send(name, body)
		require.Equal(t, before+1, registrations.writes, gotBody)
	}
	withAuth := func(name, auth string, overrides bool) string {
		body := fmt.Sprintf(`"forward_accepted_credential":true,"forward_accepted_credential_overrides_auth":%t,"runtime_auth":%s}`, overrides, auth)
		if name == "" {
			return `{"name":"new","agent_card_url":"https://new.example/card",` + body
		}
		return `{` + body
	}
	noAudience := `{"type":"token_exchange","token_exchange":{"client_id":"exchange-app"}}`

	for _, name := range []string{"", "plain"} {
		config.OAuthProvider = nil
		enterprise = false
		resolver.available, resolver.refuse = false, errors.New("synthetic refusal of these token_exchange settings")
		setDualCredentialBehavior(configstoreTables.DualCredentialConflictBehaviorError)

		refused(name, withAuth(name, noAudience, true), fasthttp.StatusBadRequest, "auth_type 'token_exchange' is not supported")
		enterprise = true
		refused(name, withAuth(name, noAudience, true), fasthttp.StatusBadRequest, "auth_type 'token_exchange' requires user-identity authentication with an exchange client to be configured")
		config.OAuthProvider = newTestOAuthProvider(t, store, &mockLogger{})
		config.OAuthProvider.SetTokenExchangeIdPResolver(resolver)
		refused(name, withAuth(name, noAudience, true), fasthttp.StatusBadRequest, "auth_type 'token_exchange' requires user-identity authentication with an exchange client to be configured")
		resolver.available = true
		refused(name, withAuth(name, noAudience, true), fasthttp.StatusBadRequest, "token_exchange.audience is required")
		refused(name, withAuth(name, tokenExchangeRuntimeAuth, true), fasthttp.StatusBadRequest, "synthetic refusal of these token_exchange settings")
		resolver.refuse = nil
		refused(name, withAuth(name, tokenExchangeRuntimeAuth, true), fasthttp.StatusBadRequest, "auth_type 'token_exchange' cannot be used while dual_credential_conflict_behavior is 'error': change it to 'prefer_idp' or 'prefer_vk' first")
		setDualCredentialBehavior(configstoreTables.DualCredentialConflictBehaviorPreferIDP)
		refused(name, withAuth(name, tokenExchangeRuntimeAuth, true), fasthttp.StatusBadRequest, "forward_accepted_credential_overrides_auth cannot be used with token_exchange runtime auth: the caller's credential would replace the exchanged token")
		written(name, withAuth(name, tokenExchangeRuntimeAuth, false))
	}

	// Already on token_exchange: the deployment checks are not repeated, the
	// settings are.
	enterprise = false
	resolver.available, resolver.refuse = false, errors.New("synthetic refusal of these token_exchange settings")
	setDualCredentialBehavior(configstoreTables.DualCredentialConflictBehaviorError)
	refused("exchange", withAuth("exchange", noAudience, false), fasthttp.StatusBadRequest, "token_exchange.audience is required")
	refused("exchange", withAuth("exchange", tokenExchangeRuntimeAuth, false), fasthttp.StatusBadRequest, "synthetic refusal of these token_exchange settings")
	resolver.refuse = nil
	refused("exchange", withAuth("exchange", tokenExchangeRuntimeAuth, true), fasthttp.StatusBadRequest, "forward_accepted_credential_overrides_auth cannot be used with token_exchange runtime auth")
	written("exchange", withAuth("exchange", tokenExchangeRuntimeAuth, false))
	config.OAuthProvider = nil
	written("exchange", withAuth("exchange", tokenExchangeRuntimeAuth, false))
}
