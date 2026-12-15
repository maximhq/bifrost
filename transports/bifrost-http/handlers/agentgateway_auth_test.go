package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

type agentAuthStore struct {
	byID          map[string]*tables.TableVirtualKey
	byValue       map[string]*tables.TableVirtualKey
	registrations map[string]schemas.AgentRegistration
	getErr        error
}

func (s *agentAuthStore) CreateAgentRegistration(_ context.Context, reg *schemas.AgentRegistration) error {
	if s.registrations == nil {
		s.registrations = map[string]schemas.AgentRegistration{}
	}
	s.registrations[reg.Name] = *reg
	return nil
}
func (*agentAuthStore) UpdateAgentRegistration(context.Context, *schemas.AgentRegistration) error {
	return nil
}
func (*agentAuthStore) ListAgentRegistrations(context.Context) ([]schemas.AgentRegistration, error) {
	return nil, nil
}
func (s *agentAuthStore) GetAgentRegistration(_ context.Context, name string) (*schemas.AgentRegistration, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if reg, ok := s.registrations[name]; ok {
		return &reg, nil
	}
	return nil, agent.ErrNotFound
}

// DeleteAgentRegistration accepts every delete.
func (*agentAuthStore) DeleteAgentRegistration(context.Context, string) error { return nil }
func (s *agentAuthStore) GetVirtualKey(_ context.Context, id string) (*tables.TableVirtualKey, error) {
	vk := s.byID[id]
	if vk == nil {
		return nil, configstore.ErrNotFound
	}
	return vk, nil
}

type recordingAgentRegistrationManager struct {
	updateCalls   int
	deleteCalls   int
	updateRequest agent.UpdateRequest
}

// CreateAgentRegistration records no state because these tests exercise only replacement and deletion.
func (*recordingAgentRegistrationManager) CreateAgentRegistration(context.Context, agent.CreateRequest) (schemas.AgentRegistrationView, error) {
	return schemas.AgentRegistrationView{}, nil
}

// UpdateAgentRegistration records an attempted replacement.
func (m *recordingAgentRegistrationManager) UpdateAgentRegistration(_ context.Context, _ string, req agent.UpdateRequest) (schemas.AgentRegistrationView, error) {
	m.updateCalls++
	m.updateRequest = req
	return schemas.AgentRegistrationView{}, nil
}

// DeleteAgentRegistration records an attempted deletion.
func (m *recordingAgentRegistrationManager) DeleteAgentRegistration(context.Context, string) error {
	m.deleteCalls++
	return nil
}

// ResetAgentOAuthClient is not reached by these tests.
func (m *recordingAgentRegistrationManager) ResetAgentOAuthClient(context.Context, string) error {
	return nil
}

// TestAgentGatewayRegistrationMutationErrorClassifiesClientAndInternalFailures verifies registration errors do not leak internal details.
func TestAgentGatewayRegistrationMutationErrorClassifiesClientAndInternalFailures(t *testing.T) {
	h := &AgentGatewayHandler{}

	clientCtx := &fasthttp.RequestCtx{}
	h.registrationMutationError(clientCtx, fmt.Errorf("%w: name is required", agent.ErrInvalidRegistration))
	require.Equal(t, fasthttp.StatusBadRequest, clientCtx.Response.StatusCode())
	require.Contains(t, string(clientCtx.Response.Body()), "name is required")

	internalCtx := &fasthttp.RequestCtx{}
	h.registrationMutationError(internalCtx, errors.New("database password leaked"))
	require.Equal(t, fasthttp.StatusInternalServerError, internalCtx.Response.StatusCode())
	require.Contains(t, string(internalCtx.Response.Body()), "agent operation failed")
	require.NotContains(t, string(internalCtx.Response.Body()), "database password leaked")
}

// TestAgentGatewayMutationStopsWhenPreviousRegistrationReadFails verifies grant state is never mutated when it cannot be captured for cache refresh.
func TestAgentGatewayMutationStopsWhenPreviousRegistrationReadFails(t *testing.T) {
	store := &agentAuthStore{getErr: errors.New("registration store unavailable")}
	manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()

	mutations := &recordingAgentRegistrationManager{}
	h, err := NewAgentGatewayHandler(manager, mutations, &lib.Config{LiveStore: liveStoreForTest(t)}, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)

	updateCtx := &fasthttp.RequestCtx{}
	updateCtx.SetUserValue("name", "agent-one")
	updateCtx.Request.SetBodyString(`{}`)
	h.update(updateCtx)
	require.Equal(t, fasthttp.StatusInternalServerError, updateCtx.Response.StatusCode())
	require.Zero(t, mutations.updateCalls)

	deleteCtx := &fasthttp.RequestCtx{}
	deleteCtx.SetUserValue("name", "agent-one")
	h.delete(deleteCtx)
	require.Equal(t, fasthttp.StatusInternalServerError, deleteCtx.Response.StatusCode())
	require.Zero(t, mutations.deleteCalls)
}

// TestAgentGatewayRemoveRegistrationReturnsTheRecordRemovalError pins that removing a
// registration deleted elsewhere returns the error when its record cannot be dropped, so the caller
// can report it instead of it being only logged.
func TestAgentGatewayRemoveRegistrationReturnsTheRecordRemovalError(t *testing.T) {
	manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()

	h, err := NewAgentGatewayHandler(manager, &recordingAgentRegistrationManager{}, &lib.Config{LiveStore: liveStoreForTest(t)}, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	err = h.RemoveRegistration(context.Background(), "agent-one")
	require.Error(t, err)
	require.True(t, lib.IsSavedNotApplied(err), "the error is the saved-but-not-loaded marker: %v", err)
}

// agentAuthCache serves the store's keys as the governance store does, as records.
type agentAuthCache struct {
	store *agentAuthStore
}

// GetVirtualKey returns the record of the key stored under this value.
func (c *agentAuthCache) GetVirtualKey(_ context.Context, value string) (*registry.VirtualKey, bool) {
	return agentAuthRecord(c.store.byValue[value])
}

// agentAuthRecord is vk's record, false for no key.
func agentAuthRecord(vk *tables.TableVirtualKey) (*registry.VirtualKey, bool) {
	if vk == nil {
		return nil, false
	}
	return registry.VirtualKeyFromTable(vk, nil, nil), true
}

// newAgentAuthMiddleware returns the agent gateway authentication middleware over store, with
// inference auth enforced when enforce is set.
func newAgentAuthMiddleware(t testing.TB, enforce bool, store *agentAuthStore) schemas.BifrostHTTPMiddleware {
	return AgentGatewayAuthenticationMiddleware(libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: enforce}}), &agentAuthCache{store: store}, nil)
}

func runAgentAuthentication(ctx *fasthttp.RequestCtx, middleware schemas.BifrostHTTPMiddleware) (agentAuthenticationResult, bool) {
	called := false
	middleware(func(*fasthttp.RequestCtx) { called = true })(ctx)
	authentication, _ := ctx.UserValue(agentGatewayAuthenticationContextKey).(agentAuthenticationResult)
	return authentication, called
}

func TestAgentGatewayRejectsUnsupportedA2AVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{"", true},
		{"1.0", true},
		{"1.5", true},
		{"0.3", false},
		{"99.0", false},
		{"2.0", false},
	} {
		require.Equal(t, tc.ok, supportedA2AVersion(tc.version), "version %q", tc.version)
	}

	// JSON-RPC rejection: HTTP 200 with code -32009 and the request id echoed.
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"jsonrpc":"2.0","id":7,"method":"SendMessage"}`))
	writeVersionNotSupported(ctx, agentBindingJSONRPC)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	var rpc struct {
		ID    json.RawMessage `json:"id"`
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &rpc))
	require.Equal(t, -32009, rpc.Error.Code)
	require.JSONEq(t, "7", string(rpc.ID))

	// REST rejection: HTTP 400 with FAILED_PRECONDITION.
	ctx = &fasthttp.RequestCtx{}
	writeVersionNotSupported(ctx, agentBindingREST)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	var rest struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &rest))
	require.Equal(t, "FAILED_PRECONDITION", rest.Error.Status)
}

func TestAgentGatewayNormalizesJSONRPCParamKeys(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"t1","history_length":1,"metadata":{"snake_key":"kept"}}}`))
	normalizeJSONRPCParamKeys(ctx)
	var request struct {
		Params map[string]json.RawMessage `json:"params"`
	}
	require.NoError(t, json.Unmarshal(ctx.Request.Body(), &request))
	require.JSONEq(t, "1", string(request.Params["historyLength"]))
	require.NotContains(t, request.Params, "history_length")
	require.JSONEq(t, `{"snake_key":"kept"}`, string(request.Params["metadata"]), "nested user-controlled keys are untouched")

	// A camelCase key already present wins; the snake_case duplicate is not moved.
	ctx = &fasthttp.RequestCtx{}
	original := `{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"historyLength":2,"history_length":9}}`
	ctx.Request.SetBody([]byte(original))
	normalizeJSONRPCParamKeys(ctx)
	require.NoError(t, json.Unmarshal(ctx.Request.Body(), &request))
	require.JSONEq(t, "2", string(request.Params["historyLength"]))

	// Non-object bodies pass through untouched.
	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`not json`))
	normalizeJSONRPCParamKeys(ctx)
	require.Equal(t, "not json", string(ctx.Request.Body()))
}

func TestAgentGatewayAuthenticateHeaderPrecedence(t *testing.T) {
	active := true
	keys := func(id, value string) *tables.TableVirtualKey {
		return &tables.TableVirtualKey{ID: id, Value: *schemas.NewSecretVar(value), IsActive: &active}
	}
	one, two, three, four, five, six := keys("vk-1", "sk-bf-one"), keys("vk-2", "sk-bf-two"), keys("vk-3", "sk-bf-three"), keys("vk-4", "sk-bf-four"), keys("vk-5", "sk-bf-five"), keys("vk-6", "sk-bf-six")
	store := &agentAuthStore{
		byID:    map[string]*tables.TableVirtualKey{"vk-1": one, "vk-2": two, "vk-3": three, "vk-4": four, "vk-5": five, "vk-6": six},
		byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": one, "sk-bf-two": two, "sk-bf-three": three, "sk-bf-four": four, "sk-bf-five": five, "sk-bf-six": six},
	}
	middleware := newAgentAuthMiddleware(t, true, store)

	for _, tc := range []struct {
		name       string
		headers    map[string]string
		wantValue  string
		wantSource lib.VirtualKeyHeaderSource
	}{
		{"canonical only", map[string]string{"x-bf-vk": "sk-bf-one"}, "sk-bf-one", lib.VirtualKeyHeaderSourceXBfVK},
		{"bearer only", map[string]string{"Authorization": "Bearer sk-bf-two"}, "sk-bf-two", lib.VirtualKeyHeaderSourceAuthorization},
		{"x-api-key only", map[string]string{"x-api-key": "sk-bf-three"}, "sk-bf-three", lib.VirtualKeyHeaderSourceXAPIKey},
		{"x-goog-api-key only", map[string]string{"x-goog-api-key": "sk-bf-four"}, "sk-bf-four", lib.VirtualKeyHeaderSourceXGoogAPIKey},
		{"api-key only", map[string]string{"api-key": "sk-bf-five"}, "sk-bf-five", lib.VirtualKeyHeaderSourceAPIKey},
		{"xi-api-key only", map[string]string{"xi-api-key": "sk-bf-six"}, "sk-bf-six", lib.VirtualKeyHeaderSourceXiAPIKey},
		{"api-key beats xi-api-key", map[string]string{"api-key": "sk-bf-five", "xi-api-key": "sk-bf-six"}, "sk-bf-five", lib.VirtualKeyHeaderSourceAPIKey},
		{"canonical beats bearer", map[string]string{"x-bf-vk": "sk-bf-one", "Authorization": "Bearer sk-bf-two"}, "sk-bf-one", lib.VirtualKeyHeaderSourceXBfVK},
		{"bearer beats x-api-key", map[string]string{"Authorization": "Bearer sk-bf-two", "x-api-key": "sk-bf-three"}, "sk-bf-two", lib.VirtualKeyHeaderSourceAuthorization},
		{"x-api-key beats x-goog-api-key", map[string]string{"x-api-key": "sk-bf-three", "x-goog-api-key": "sk-bf-four"}, "sk-bf-three", lib.VirtualKeyHeaderSourceXAPIKey},
		{"x-goog-api-key beats api-key", map[string]string{"x-goog-api-key": "sk-bf-four", "api-key": "sk-bf-five"}, "sk-bf-four", lib.VirtualKeyHeaderSourceXGoogAPIKey},
		{"same value uses first source", map[string]string{"Authorization": "Bearer sk-bf-one", "x-api-key": "sk-bf-one"}, "sk-bf-one", lib.VirtualKeyHeaderSourceAuthorization},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			for header, value := range tc.headers {
				ctx.Request.Header.Set(header, value)
			}
			authentication, called := runAgentAuthentication(ctx, middleware)
			require.True(t, called)
			require.Equal(t, tc.wantValue, authentication.rawVirtualKey)
			require.Equal(t, tc.wantSource, authentication.credentialSource)
		})
	}
}

func TestAgentGatewayCapturesOnlyAcceptedForwardableCredentials(t *testing.T) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	resolver := AgentGatewayIdentityResolver(func(_ context.Context, credential string) (AgentGatewayIdentity, bool) {
		return AgentGatewayIdentity{UserID: "user-1"}, credential == "Bearer valid-jwt"
	})
	middleware := AgentGatewayAuthenticationMiddleware(libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true}}), &agentAuthCache{store: store}, resolver)

	for _, tc := range []struct {
		name   string
		header string
		value  string
	}{
		{"canonical", "x-bf-vk", "sk-bf-one"},
		{"authorization alias", "Authorization", "Bearer sk-bf-one"},
		{"x-api-key alias", "x-api-key", "sk-bf-one"},
		{"x-goog-api-key alias", "x-goog-api-key", "sk-bf-one"},
		{"api-key alias", "api-key", "sk-bf-one"},
		{"xi-api-key alias", "xi-api-key", "sk-bf-one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.Set(tc.header, tc.value)
			authentication, called := runAgentAuthentication(ctx, middleware)
			require.True(t, called)
			require.Equal(t, &schemas.AcceptedBifrostCredential{Header: strings.ToLower(tc.header), Value: tc.value}, authentication.acceptedCredential)
			require.Empty(t, ctx.Request.Header.Peek(tc.header))
		})
	}

	user := &fasthttp.RequestCtx{}
	user.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
	user.Request.Header.Set("Authorization", "Bearer valid-jwt")
	authentication, called := runAgentAuthentication(user, middleware)
	require.True(t, called)
	require.Equal(t, &schemas.AcceptedBifrostCredential{Header: "Authorization", Value: "Bearer valid-jwt"}, authentication.acceptedCredential)
	require.Empty(t, user.Request.Header.Peek("Authorization"))

	unvalidated := &fasthttp.RequestCtx{}
	unvalidated.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
	unvalidated.Request.Header.Set("Authorization", "Bearer invalid-jwt")
	authentication, called = runAgentAuthentication(unvalidated, middleware)
	require.True(t, called)
	require.Nil(t, authentication.acceptedCredential)
	require.Equal(t, "Bearer invalid-jwt", string(unvalidated.Request.Header.Peek("Authorization")))
}

func TestAgentGatewayInspectRouteUsesAdminMiddlewareAndNormalizesSecurity(t *testing.T) {
	card := &a2a.AgentCard{
		Name:                "inspect-fixture",
		Description:         "inspect me",
		Version:             "1",
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("https://agent.example/rpc", a2a.TransportProtocolJSONRPC)},
		SecuritySchemes: a2a.NamedSecuritySchemes{
			"bearer": a2a.HTTPAuthSecurityScheme{Scheme: "bearer", BearerFormat: "JWT"},
			"apiKey": a2a.APIKeySecurityScheme{Name: "x-api-key", Location: a2a.APIKeySecuritySchemeLocationHeader},
		},
		SecurityRequirements: a2a.SecurityRequirementsOptions{{"bearer": {}, "apiKey": {}}},
	}
	upstream := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	defer upstream.Close()

	manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }})
	require.NoError(t, err)
	defer manager.Close()
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")}}), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	authenticated := false
	h.RegisterManagementRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			authenticated = true
			next(ctx)
		}
	})

	server := &fasthttp.Server{Handler: r.Handler}
	listener := fasthttputil.NewInmemoryListener()
	go server.Serve(listener) //nolint:errcheck
	defer listener.Close()
	defer server.Shutdown()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return listener.Dial() }}
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetRequestURI("http://test.local/api/agents/inspect")
	req.SetBodyString(`{"agent_card_url":` + strconv.Quote(upstream.URL+a2asrv.WellKnownAgentCardPath) + `}`)
	require.NoError(t, client.Do(req, resp))

	require.True(t, authenticated)
	require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
	var response agent.InspectResponse
	require.NoError(t, json.Unmarshal(resp.Body(), &response))
	require.Equal(t, "inspect-fixture", response.Name)
	require.Equal(t, [][]string{{"apiKey", "bearer"}}, response.SecurityRequirements)
	require.Equal(t, []agent.InspectedSecurityScheme{
		{Name: "apiKey", Type: "apiKey", Location: "header", Header: "x-api-key"},
		{Name: "bearer", Type: "http", Scheme: "bearer", BearerFormat: "JWT"},
	}, response.SecuritySchemes)
}

// TestAgentGatewaySavedAgentInspectRouteRestoresMaskedCredentials checks that
// only the route naming a saved agent swaps masked placeholders for the stored
// credentials, so the nameless route used before an agent exists never does.
func TestAgentGatewaySavedAgentInspectRouteRestoresMaskedCredentials(t *testing.T) {
	card := &a2a.AgentCard{Name: "saved-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("https://agent.example/rpc", a2a.TransportProtocolJSONRPC)}}
	cardHandler := a2asrv.NewStaticAgentCardHandler(card)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "stored-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		cardHandler.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	cardURL := upstream.URL + a2asrv.WellKnownAgentCardPath
	store := &agentAuthStore{registrations: map[string]schemas.AgentRegistration{"saved": {
		Name:          "saved",
		AgentCardURL:  cardURL,
		DiscoveryAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"X-Api-Key": *schemas.NewSecretVar("stored-key")}},
	}}}
	manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }})
	require.NoError(t, err)
	defer manager.Close()
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t)}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")}}), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterManagementRoutes(r)
	server := &fasthttp.Server{Handler: r.Handler}
	listener := fasthttputil.NewInmemoryListener()
	go server.Serve(listener) //nolint:errcheck
	defer listener.Close()
	defer server.Shutdown()
	client := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return listener.Dial() }}
	body := `{"agent_card_url":` + strconv.Quote(cardURL) + `,"discovery_auth":{"type":"headers","headers":{"X-Api-Key":{"value":"<REDACTED>"}}}}`
	inspect := func(path string) *fasthttp.Response {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		resp := &fasthttp.Response{}
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://test.local" + path)
		req.SetBodyString(body)
		require.NoError(t, client.Do(req, resp))
		return resp
	}

	resp := inspect("/api/agents/saved/inspect")
	require.Equal(t, fasthttp.StatusOK, resp.StatusCode(), string(resp.Body()))
	var response agent.InspectResponse
	require.NoError(t, json.Unmarshal(resp.Body(), &response))
	require.Equal(t, "saved-fixture", response.Name)

	resp = inspect("/api/agents/inspect")
	require.Equal(t, fasthttp.StatusBadRequest, resp.StatusCode(), "the nameless route sends the placeholder as submitted: %s", resp.Body())

	resp = inspect("/api/agents/missing/inspect")
	require.Equal(t, fasthttp.StatusNotFound, resp.StatusCode(), string(resp.Body()))

	store.getErr = errors.New("database unavailable")
	resp = inspect("/api/agents/saved/inspect")
	require.Equal(t, fasthttp.StatusInternalServerError, resp.StatusCode(), string(resp.Body()))
	require.NotContains(t, string(resp.Body()), "database unavailable", "store errors are not sent to the client")
}

func TestAgentGatewayManagementErrorMapsNotFoundSentinels(t *testing.T) {
	h := &AgentGatewayHandler{}
	for _, err := range []error{configstore.ErrNotFound, agent.ErrNotFound} {
		ctx := &fasthttp.RequestCtx{}
		h.managementError(ctx, err)
		require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
	}

	ctx := &fasthttp.RequestCtx{}
	h.managementError(ctx, errors.New("store unavailable"))
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
}

func TestAgentGatewayManagementHistoryRoutesUseAdminMiddlewareAndHydrateDetail(t *testing.T) {
	logs, err := logstore.NewLogStore(context.Background(), &logstore.Config{Type: logstore.LogStoreTypeSQLite, Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "agent-history.db")}}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logs.Close(context.Background())) })
	taskID := "task-1"
	body := `{"kind":"status-update","headers":{"Authorization":"Bearer secret","X-Request-ID":"request-1"},"access_token":"token"}`
	_, err = logs.BatchCreateAgentLogsIfNotExists(context.Background(), []*logstore.AgentLog{{ID: "history-1", Timestamp: time.Now().UTC(), RecordKind: "event", Operation: "tasks/subscribe", Status: "success", AgentName: "fixture", RequestID: "request-1", TaskID: &taskID, EventBody: &body}})
	require.NoError(t, err)

	manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, &lib.Config{LiveStore: liveStoreForTest(t), LogsStore: logs}, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	authenticated := false
	adminMiddleware := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			authenticated = true
			next(ctx)
		}
	}
	h.RegisterManagementRoutes(r, adminMiddleware)

	listCtx := &fasthttp.RequestCtx{}
	listCtx.Request.Header.SetMethod(fasthttp.MethodGet)
	listCtx.Request.SetRequestURI("/api/agents/history?task_id=task-1")
	r.Handler(listCtx)
	require.True(t, authenticated)
	require.Equal(t, fasthttp.StatusOK, listCtx.Response.StatusCode())
	var listEnvelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &listEnvelope))
	require.NotContains(t, string(listEnvelope["logs"]), "event_body")
	require.NotContains(t, string(listEnvelope["logs"]), "has_object")
	require.NotContains(t, string(listEnvelope["logs"]), "payload_reference")
	var listResult logstore.AgentLogHistoryResult
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &listResult))
	require.Len(t, listResult.Logs, 1)

	authenticated = false
	detailCtx := &fasthttp.RequestCtx{}
	detailCtx.Request.Header.SetMethod(fasthttp.MethodGet)
	detailCtx.Request.SetRequestURI("/api/agents/history/history-1")
	r.Handler(detailCtx)
	require.True(t, authenticated)
	require.Equal(t, fasthttp.StatusOK, detailCtx.Response.StatusCode())
	var detail logstore.AgentLogDetail
	require.NoError(t, json.Unmarshal(detailCtx.Response.Body(), &detail))
	require.NotNil(t, detail.EventBody)
	require.NotContains(t, *detail.EventBody, "Bearer secret")
	require.NotContains(t, *detail.EventBody, `"access_token":"token"`)
	require.Contains(t, *detail.EventBody, schemas.RedactedAttrValue)
	require.NotContains(t, string(detailCtx.Response.Body()), "has_object")
	require.NotContains(t, string(detailCtx.Response.Body()), "payload_reference")
}

func TestParseAgentHistorySearchValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	validRange := "?agent_name=fixture&operation=tasks/get&user_id=user-1&virtual_key_id=vk-1&team_id=team-1&customer_id=customer-1&business_unit_id=bu-1&project_id=project-1&request_id=req-1&trace_id=trace-1&task_id=task-1&context_id=context-1&push_config_id=push-1&delivery_id=delivery-1&attempt_id=attempt-1&caller_correlation_id=task-parent&calling_agent_client_id=client-a&calling_agent_client_id=client-b&event_type=status-update&task_state=completed&selected_id=log-1&start_time=" + now.Format(time.RFC3339) + "&end_time=" + now.Add(time.Hour).Format(time.RFC3339) + "&limit=25&offset=5"

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/agents/history" + validRange)
	filter, pagination, err := parseAgentHistorySearch(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"fixture"}, filter.AgentName)
	require.Equal(t, []string{"tasks/get"}, filter.Operation)
	require.Equal(t, []string{"user-1"}, filter.UserID)
	require.Equal(t, []string{"vk-1"}, filter.VirtualKeyID)
	require.Equal(t, []string{"team-1"}, filter.TeamID)
	require.Equal(t, []string{"customer-1"}, filter.CustomerID)
	require.Equal(t, []string{"bu-1"}, filter.BusinessUnitID)
	require.Equal(t, []string{"project-1"}, filter.ProjectID)
	require.Equal(t, "req-1", filter.RequestID)
	require.Equal(t, "trace-1", filter.TraceID)
	require.Equal(t, "task-1", filter.TaskID)
	require.Equal(t, "context-1", filter.ContextID)
	require.Equal(t, "push-1", filter.PushConfigID)
	require.Equal(t, "delivery-1", filter.DeliveryID)
	require.Equal(t, "attempt-1", filter.AttemptID)
	require.Equal(t, "task-parent", filter.CallerCorrelationID)
	require.Equal(t, []string{"client-a", "client-b"}, filter.CallingAgentClientID)
	require.Equal(t, []string{"status-update"}, filter.EventType)
	require.Equal(t, []string{"completed"}, filter.TaskState)
	require.Equal(t, 25, pagination.Limit)
	require.Equal(t, 5, pagination.Offset)
	require.Equal(t, "desc", pagination.Order)
	require.Equal(t, "log-1", pagination.SelectedID)

	// A client ID is taken whole: a comma in it does not split it into two.
	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/api/agents/history?calling_agent_client_id=a%2Cb")
	filter, _, err = parseAgentHistorySearch(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a,b"}, filter.CallingAgentClientID)

	for _, uri := range []string{
		"/api/agents/history?start_time=bad&end_time=" + now.Format(time.RFC3339),
		"/api/agents/history?task_id=task-1&limit=0",
		fmt.Sprintf("/api/agents/history?task_id=task-1&limit=%d", logstore.AgentLogHistoryMaxLimit+1),
		"/api/agents/history?task_id=task-1&offset=-1",
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetRequestURI(uri)
		_, _, err := parseAgentHistorySearch(ctx)
		require.Error(t, err, uri)
	}
}

func TestAgentGatewayAuthenticationPreAuthenticatedUserPreservesIdentity(t *testing.T) {
	middleware := newAgentAuthMiddleware(t, true, &agentAuthStore{})

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
	recordedCredential := grant.NewCredential(grant.CredentialAPIKey, "api-key-1")
	ctx.SetUserValue(schemas.BifrostContextKeyAuthCredential, recordedCredential)
	authentication, called := runAgentAuthentication(ctx, middleware)
	require.True(t, called)
	require.Equal(t, "user-1", authentication.userID)
	require.Empty(t, authentication.rawVirtualKey)
	require.Empty(t, authentication.credentialSource)

	bifrostCtx, ok := ctx.UserValue(agentGatewayBifrostContextKey).(*schemas.BifrostContext)
	require.True(t, ok)
	settledGrant := bifrostCtx.Grant()
	require.NotNil(t, settledGrant)
	require.NotNil(t, settledGrant.Identity())
	require.Equal(t, recordedCredential, settledGrant.Identity().Credential())
	require.Equal(t, "user-1", settledGrant.Identity().User().ID)
	require.Nil(t, settledGrant.Identity().VirtualKey())
}

// liveStoreWithLinkedAgent returns a live store holding one agent registration, name, linked to the
// identity-provider client clientID.
func liveStoreWithLinkedAgent(tb testing.TB, name, clientID string, client *configstore.ClientConfig) *livestore.Store {
	tb.Helper()
	store := liveStoreForTest(tb)
	require.NoError(tb, store.LoadRecords(context.Background(), []livestore.Record{
		livestore.Rec(store.Singletons.ClientSettings.Collection, client),
		livestore.Rec(store.Collections.Agents, &registry.Agent{Name: name, IdPClientID: clientID}),
	}))
	return store
}

// TestAgentGatewayAuthenticationRecordsTheCallingAgent checks that the calling agent reaches the
// request context only for a user whose identity-provider token the resolver accepts as that same
// user: its client ID always, and the name of the agent linked to it when one is.
func TestAgentGatewayAuthenticationRecordsTheCallingAgent(t *testing.T) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	resolved := AgentGatewayIdentity{UserID: "user-1", UserName: "User One", CallingClientID: "client-a"}
	resolver := AgentGatewayIdentityResolver(func(context.Context, string) (AgentGatewayIdentity, bool) { return resolved, true })

	for _, tc := range []struct {
		name       string
		linkedTo   string
		identity   AgentGatewayIdentity
		userID     string
		virtualKey string
		wantClient string
		wantName   string
	}{
		{name: "linked client", linkedTo: "client-a", identity: resolved, userID: "user-1", wantClient: "client-a", wantName: "planner"},
		{name: "client no agent links", linkedTo: "client-b", identity: resolved, userID: "user-1", wantClient: "client-a"},
		{name: "token of another user", linkedTo: "client-a", identity: AgentGatewayIdentity{UserID: "user-2", CallingClientID: "client-a"}, userID: "user-1"},
		{name: "no calling client", linkedTo: "client-a", identity: AgentGatewayIdentity{UserID: "user-1"}, userID: "user-1"},
		{name: "virtual key", linkedTo: "client-a", identity: resolved, userID: "user-1", virtualKey: "sk-bf-one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved = tc.identity
			config := &lib.Config{LiveStore: liveStoreWithLinkedAgent(t, "planner", tc.linkedTo, &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true})}
			middleware := AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, resolver)

			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyUserID, tc.userID)
			ctx.Request.Header.Set(fasthttp.HeaderAuthorization, "Bearer idp-token")
			if tc.virtualKey != "" {
				ctx.Request.Header.Set("x-bf-vk", tc.virtualKey)
			}
			authentication, called := runAgentAuthentication(ctx, middleware)
			require.True(t, called)
			require.Equal(t, tc.wantClient, authentication.callingAgentClientID)
			require.Equal(t, tc.wantName, authentication.callingAgentName)

			bifrostCtx, ok := ctx.UserValue(agentGatewayBifrostContextKey).(*schemas.BifrostContext)
			require.True(t, ok)
			if tc.wantClient == "" {
				require.Nil(t, bifrostCtx.Value(schemas.BifrostContextKeyCallingAgentClientID))
			} else {
				require.Equal(t, tc.wantClient, bifrostCtx.Value(schemas.BifrostContextKeyCallingAgentClientID))
			}
			if tc.wantName == "" {
				require.Nil(t, bifrostCtx.Value(schemas.BifrostContextKeyCallingAgentName))
			} else {
				require.Equal(t, tc.wantName, bifrostCtx.Value(schemas.BifrostContextKeyCallingAgentName))
			}
		})
	}

	t.Run("resolver refuses the credential", func(t *testing.T) {
		refusing := AgentGatewayIdentityResolver(func(context.Context, string) (AgentGatewayIdentity, bool) {
			return AgentGatewayIdentity{UserID: "user-1", CallingClientID: "client-a"}, false
		})
		config := &lib.Config{LiveStore: liveStoreWithLinkedAgent(t, "planner", "client-a", &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")})}
		ctx := &fasthttp.RequestCtx{}
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
		ctx.Request.Header.Set(fasthttp.HeaderAuthorization, "Bearer idp-token")
		authentication, called := runAgentAuthentication(ctx, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, refusing))
		require.True(t, called)
		require.Empty(t, authentication.callingAgentClientID)
		require.Empty(t, authentication.callingAgentName)
	})
}

func TestAgentGatewayAuthenticationUserAndInvalidSelectedIdentity(t *testing.T) {
	active, inactive := true, false
	one := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	two := &tables.TableVirtualKey{ID: "vk-2", Value: *schemas.NewSecretVar("sk-bf-two"), IsActive: &inactive}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": one, "vk-2": two}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": one, "sk-bf-two": two}}
	middleware := newAgentAuthMiddleware(t, true, store)

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
	ctx.Request.Header.Set("x-bf-vk", "missing-canonical")
	ctx.Request.Header.Set("Authorization", "Bearer sk-bf-one")
	_, called := runAgentAuthentication(ctx, middleware)
	require.False(t, called, "a selected invalid credential blocks even a pre-authenticated user")
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())

	ctx = &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "not-a-real-key")
	ctx.Request.Header.Set("Authorization", "Bearer sk-bf-one")
	_, called = runAgentAuthentication(ctx, middleware)
	require.False(t, called, "malformed canonical input is selected verbatim like inference and blocks later aliases")
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())

	ctx = &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-two")
	ctx.Request.Header.Set("Authorization", "Bearer sk-bf-one")
	_, called = runAgentAuthentication(ctx, middleware)
	require.False(t, called)
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())

	middleware = newAgentAuthMiddleware(t, false, store)
	authentication, called := runAgentAuthentication(&fasthttp.RequestCtx{}, middleware)
	require.True(t, called)
	require.Empty(t, authentication.userID)

	ctx = &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "missing")
	_, called = runAgentAuthentication(ctx, middleware)
	require.False(t, called, "a selected invalid canonical credential must fail even when authentication is optional")
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
}

func TestAgentGatewayRejectsMCPJWTAsIdentityAndPreservesIt(t *testing.T) {
	key, priv := newTestSigningKey(t)
	oauthStore := &mockOAuth2Store{signingKey: key}
	_ = newTestOAuth2Config(t, oauthStore, tables.MCPServerAuthModeBoth, true)
	middleware := newAgentAuthMiddleware(t, true, &agentAuthStore{})
	raw := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
		c["bf_mode"] = string(schemas.MCPAuthModeVK)
		c["sub"] = "vk-1"
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Authorization", "Bearer "+raw)

	_, called := runAgentAuthentication(ctx, middleware)
	require.False(t, called)
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Equal(t, "Bearer "+raw, string(ctx.Request.Header.Peek("Authorization")))
}

func TestAgentGatewaySelectedIdentityRemovalPreservesUnselectedHeaders(t *testing.T) {
	allHeaders := map[string]string{
		"x-bf-vk":        "sk-bf-one",
		"Authorization":  "Bearer sk-bf-two",
		"x-api-key":      "sk-bf-three",
		"x-goog-api-key": "sk-bf-four",
		"api-key":        "sk-bf-five",
		"X-Upstream":     "ordinary-secret",
	}
	for _, tc := range []struct {
		name    string
		source  lib.VirtualKeyHeaderSource
		removed string
	}{
		{"preauthenticated user removes nothing", lib.VirtualKeyHeaderSourceNone, ""},
		{"canonical selected", lib.VirtualKeyHeaderSourceXBfVK, "x-bf-vk"},
		{"bearer selected", lib.VirtualKeyHeaderSourceAuthorization, "Authorization"},
		{"x-api-key selected", lib.VirtualKeyHeaderSourceXAPIKey, "x-api-key"},
		{"x-goog-api-key selected", lib.VirtualKeyHeaderSourceXGoogAPIKey, "x-goog-api-key"},
		{"api-key selected", lib.VirtualKeyHeaderSourceAPIKey, "api-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			for header, value := range allHeaders {
				ctx.Request.Header.Set(header, value)
			}
			removeBifrostIdentityHeader(ctx, agentAuthenticationResult{credentialSource: tc.source})
			for header, value := range allHeaders {
				if header == tc.removed {
					require.Empty(t, ctx.Request.Header.Peek(header))
				} else {
					require.Equal(t, value, string(ctx.Request.Header.Peek(header)), header)
				}
			}
		})
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("Authorization", "Bearer upstream-token")
	ctx.Request.Header.Set("x-api-key", "upstream-key")
	_, called := runAgentAuthentication(ctx, newAgentAuthMiddleware(t, true, &agentAuthStore{}))
	require.False(t, called)
	require.Equal(t, "Bearer upstream-token", string(ctx.Request.Header.Peek("Authorization")))
	require.Equal(t, "upstream-key", string(ctx.Request.Header.Peek("x-api-key")))
}

func TestBifrostIdentityContextIncludesRequestHeaders(t *testing.T) {
	fastCtx := &fasthttp.RequestCtx{}
	fastCtx.Request.Header.Set(schemas.HeaderGovernanceProjectID, "project-1")

	bifrostCtx := bifrostIdentityContext(fastCtx, context.Background(), agentAuthenticationResult{})
	defer bifrostCtx.Cancel()

	headers, ok := bifrostCtx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	require.True(t, ok)
	require.Equal(t, "project-1", headers[schemas.HeaderGovernanceProjectID])
}

// grantPipeline is a stand-in for the governance plugin: it implements the same
// narrow A2A plugin pipeline the core wires in, and denies any virtual key that is
// not in its allow set. It lets these transport tests prove the handler maps a
// plugin decision onto HTTP without depending on the real governance plugin.
type grantPipeline struct {
	mu      sync.Mutex
	granted map[string]bool
	denials atomic.Int64
}

func (p *grantPipeline) allow(rawVirtualKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.granted[rawVirtualKey] = true
}

func (p *grantPipeline) revoke(rawVirtualKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.granted, rawVirtualKey)
}

func (p *grantPipeline) RunA2APreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest, entered func(int)) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, int) {
	if entered != nil {
		entered(1)
	}
	if req == nil {
		return req, nil, 1
	}
	rawVirtualKey, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	if rawVirtualKey == "" {
		// Anonymous traffic never reaches the gate in the handler, but if it did
		// the grant lookup would still be skipped.
		return req, nil, 1
	}
	p.mu.Lock()
	allowed := p.granted[rawVirtualKey]
	p.mu.Unlock()
	if !allowed {
		p.denials.Add(1)
		return req, &schemas.A2APluginShortCircuit{Error: &schemas.BifrostError{
			StatusCode: schemas.Ptr(403),
			Error:      &schemas.ErrorField{Message: "agent not granted"},
		}}, 1
	}
	return req, nil, 1
}

func (p *grantPipeline) RunA2APostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostA2AResponse, bErr *schemas.BifrostError, _ int) (*schemas.BifrostA2AResponse, *schemas.BifrostError) {
	return resp, bErr
}

func (p *grantPipeline) ObserveA2AEvent(_ *schemas.BifrostContext, _ *schemas.BifrostA2AEvent, _ int) {
}

func TestAgentGatewayRegisteredProtocolRouteResolvesUserAndEnforcesGrant(t *testing.T) {
	card := &a2a.AgentCard{Name: "route-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("http://unused/rpc", a2a.TransportProtocolJSONRPC)}}
	upstream := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	defer upstream.Close()

	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	manager, err := agent.NewManager(context.Background(), store, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }})
	require.NoError(t, err)
	defer manager.Close()
	view, err := manager.Create(context.Background(), agent.CreateRequest{Name: "route-fixture", CredentialOrigins: []string{"http://unused"}, AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath, VirtualKeyIDs: []string{"vk-1"}})
	require.NoError(t, err)

	// Authorization is decided by the plugin gate, not the handler, so the grant
	// under test lives in the pipeline rather than in the manager.
	pipeline := &grantPipeline{granted: map[string]bool{"sk-bf-one": true}}
	manager.SetPluginPipeline(func() agent.PluginPipeline { return pipeline }, func(agent.PluginPipeline) {})
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), MCPServerAuthMode: tables.MCPServerAuthModeHeaders, EnforceAuthOnInference: true}}), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	credential := "sk-bf-one"
	r.GET("/agents/a2a/{name}/.well-known/agent-card.json", func(ctx *fasthttp.RequestCtx) {
		if credential != "" {
			ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
			ctx.Request.Header.Set("x-bf-vk", credential)
		}
		AgentGatewayAuthenticationMiddleware(h.config, &agentAuthCache{store: store}, nil)(h.card)(ctx)
	})
	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()
	client := &fasthttp.Client{
		Dial:         func(string) (net.Conn, error) { return ln.Dial() },
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}
	request := func() int {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodGet)
		req.SetRequestURI("http://test.local/agents/a2a/" + view.Name + "/.well-known/agent-card.json")
		require.NoError(t, client.Do(req, resp))
		return resp.StatusCode()
	}
	requestAgent := func(name string) int {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodGet)
		req.SetRequestURI("http://test.local/agents/a2a/" + name + "/.well-known/agent-card.json")
		require.NoError(t, client.Do(req, resp))
		return resp.StatusCode()
	}

	require.Equal(t, fasthttp.StatusOK, request())

	// A granted identity asking for an agent that does not exist gets 404, not 403:
	// the unknown-agent answer is only reached after authorization admits the call.
	require.Equal(t, fasthttp.StatusNotFound, requestAgent("no-such-agent"))

	// Card discovery constructs a typed get-agent-card operation inside the
	// manager, so it passes through the same plugin authorization gate.
	store.byID["vk-ungranted"] = &tables.TableVirtualKey{ID: "vk-ungranted", Value: *schemas.NewSecretVar("sk-bf-ungranted"), IsActive: &active}
	store.byValue["sk-bf-ungranted"] = store.byID["vk-ungranted"]
	credential = "sk-bf-ungranted"
	require.Equal(t, fasthttp.StatusForbidden, request())

	pipeline.allow("sk-bf-ungranted")
	require.Equal(t, fasthttp.StatusOK, request())
	pipeline.revoke("sk-bf-ungranted")
	require.Equal(t, fasthttp.StatusForbidden, request())

	// Missing identity under enforcement -> 401.
	credential = ""
	require.Equal(t, fasthttp.StatusUnauthorized, request())

	h.config.Mu.Lock()
	libtest.SaveClientSettings(t, h.config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = false })
	h.config.Mu.Unlock()
	before := pipeline.denials.Load()
	require.Equal(t, fasthttp.StatusOK, request(), "anonymous card access follows disabled global inference authentication without requiring a grant")
	require.Equal(t, before, pipeline.denials.Load(), "anonymous traffic skips the grant lookup entirely")
}

// TestAgentGatewayCardUsesConfiguredOrigin verifies request headers cannot change published URLs.
func TestAgentGatewayCardUsesConfiguredOrigin(t *testing.T) {
	upstreamExecutor := &testAgentExecutor{execute: func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) { yield(nil, a2a.ErrUnsupportedOperation) }
	}}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{Name: "card-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor)))

	store := &agentAuthStore{}
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: false}})
	manager, err := agent.NewManager(context.Background(), store, nil, "", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	defer manager.Close()
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "card-fixture", AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath})
	require.NoError(t, err)
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)

	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil))
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()

	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	req.Header.SetMethod(http.MethodGet)
	req.SetRequestURI("http://" + ln.Addr().String() + "/agents/a2a/card-fixture/.well-known/agent-card.json")
	req.Header.SetHost("bifrost.example:8443")
	req.Header.Set("X-Forwarded-Proto", "https, http")
	req.Header.Set("X-Forwarded-Host", "attacker.example")
	require.NoError(t, fasthttp.Do(req, resp))
	require.Equal(t, fasthttp.StatusOK, resp.StatusCode())

	// Cards are stored privately but revalidated on every use so a live authentication
	// policy change cannot leave an anonymous response fresh in a client cache.
	require.Equal(t, "private, no-cache", string(resp.Header.Peek(fasthttp.HeaderCacheControl)))
	require.Contains(t, string(resp.Header.Peek(fasthttp.HeaderVary)), "Authorization")
	require.Contains(t, string(resp.Header.Peek(fasthttp.HeaderVary)), "x-bf-vk")
	require.NotEmpty(t, resp.Header.Peek(fasthttp.HeaderETag))
	require.NotEmpty(t, resp.Header.Peek(fasthttp.HeaderLastModified))
	etag := string(resp.Header.Peek(fasthttp.HeaderETag))

	resp.Reset()
	req.Header.Set(fasthttp.HeaderIfNoneMatch, etag)
	require.NoError(t, fasthttp.Do(req, resp))
	require.Equal(t, fasthttp.StatusNotModified, resp.StatusCode())
	require.Empty(t, resp.Body())

	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = true })
	config.Mu.Unlock()
	resp.Reset()
	require.NoError(t, fasthttp.Do(req, resp))
	require.Equal(t, fasthttp.StatusUnauthorized, resp.StatusCode(), "authentication policy changes must run before conditional card revalidation")

	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = false })
	config.Mu.Unlock()
	resp.Reset()
	req.Header.Del(fasthttp.HeaderIfNoneMatch)
	require.NoError(t, fasthttp.Do(req, resp))
	require.Equal(t, fasthttp.StatusOK, resp.StatusCode())

	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(resp.Body(), &payload))
	require.NotContains(t, payload, "url", "strict A2A v1 rejects the legacy top-level URL field")
	var strictCard a2a.AgentCard
	require.NoError(t, json.Unmarshal(resp.Body(), &strictCard))
	require.Len(t, strictCard.SupportedInterfaces, 2)
	gatewayURL := "http://gateway/agents/a2a/card-fixture"
	require.Equal(t, gatewayURL+agent.GatewayJSONRPCPathSuffix, strictCard.SupportedInterfaces[0].URL)
	require.Equal(t, a2a.TransportProtocolJSONRPC, strictCard.SupportedInterfaces[0].ProtocolBinding)
	require.Equal(t, gatewayURL+agent.GatewayRESTPathSuffix, strictCard.SupportedInterfaces[1].URL)
	require.Equal(t, a2a.TransportProtocolHTTPJSON, strictCard.SupportedInterfaces[1].ProtocolBinding)
	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.A2AExternalClientURL = nil })
	config.Mu.Unlock()
	resp.Reset()
	require.NoError(t, fasthttp.Do(req, resp))
	require.Equal(t, fasthttp.StatusServiceUnavailable, resp.StatusCode())
}

// TestAgentGatewayRESTBindingSharesSecurityPath proves the HTTP+JSON routes are
// governed by exactly the same authentication and authorization path as JSON-RPC:
// same 401 without a credential under enforcement, same plugin-decided 403, same
// 404 for an unknown agent after authorization, and the same success otherwise.
func TestAgentGatewayRESTBindingSharesSecurityPath(t *testing.T) {
	upstreamExecutor := &testAgentExecutor{execute: func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")), nil)
		}
	}}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{Name: "rest-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor)))

	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true}})
	manager, err := agent.NewManager(context.Background(), store, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	defer manager.Close()
	pipeline := &grantPipeline{granted: map[string]bool{"sk-bf-one": true}}
	manager.SetPluginPipeline(func() agent.PluginPipeline { return pipeline }, func(agent.PluginPipeline) {})
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "rest-fixture", AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath, VirtualKeyIDs: []string{"vk-1"}})
	require.NoError(t, err)

	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil))
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()

	call := func(name, credential string) int {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://" + ln.Addr().String() + "/agents/a2a/" + name + agent.GatewayRESTPathSuffix + "/message:send")
		req.Header.SetContentType("application/json")
		req.SetBodyString(`{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"messageId":"m-1","kind":"message"}}`)
		if credential != "" {
			req.Header.Set("x-bf-vk", credential)
		}
		require.NoError(t, fasthttp.Do(req, resp))
		return resp.StatusCode()
	}

	require.Equal(t, fasthttp.StatusOK, call("rest-fixture", "sk-bf-one"))
	require.Equal(t, fasthttp.StatusUnauthorized, call("rest-fixture", ""), "REST enforces authentication exactly as JSON-RPC does")
	require.Equal(t, fasthttp.StatusNotFound, call("no-such-agent", "sk-bf-one"), "an unknown agent is answered only after authorization")
	pipeline.revoke("sk-bf-one")
	require.Equal(t, fasthttp.StatusForbidden, call("rest-fixture", "sk-bf-one"), "the same plugin decision governs REST")
}

func TestAgentGatewayGovernanceDenialIsNativeAndSkipsUpstream(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstreamExecutor := &testAgentExecutor{execute: func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			upstreamCalls.Add(1)
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("unexpected")), nil)
		}
	}}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{Name: "denied-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor)))

	active := true
	vk := &tables.TableVirtualKey{ID: "vk-denied", Value: *schemas.NewSecretVar("sk-bf-denied"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-denied": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-denied": vk}}
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true}})
	manager, err := agent.NewManager(context.Background(), store, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	defer manager.Close()
	manager.SetPluginPipeline(func() agent.PluginPipeline { return &grantPipeline{granted: map[string]bool{}} }, func(agent.PluginPipeline) {})
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "denied-fixture", AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath})
	require.NoError(t, err)

	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil))
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()

	call := func(path, body string) (int, []byte) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://" + ln.Addr().String() + path)
		req.Header.SetContentType("application/json")
		req.Header.Set("x-bf-vk", "sk-bf-denied")
		req.SetBodyString(body)
		require.NoError(t, fasthttp.Do(req, resp))
		return resp.StatusCode(), append([]byte(nil), resp.Body()...)
	}

	t.Run("JSON-RPC", func(t *testing.T) {
		status, body := call("/agents/a2a/denied-fixture"+agent.GatewayJSONRPCPathSuffix, `{"jsonrpc":"2.0","id":"rpc-denied","method":"SendMessage","params":{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"messageId":"m-jsonrpc","kind":"message"}}}`)
		require.Equal(t, fasthttp.StatusOK, status, "JSON-RPC transports protocol errors in a successful HTTP envelope")
		var payload struct {
			ID    string `json:"id"`
			Error struct {
				Code int              `json:"code"`
				Data []map[string]any `json:"data"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "rpc-denied", payload.ID)
		require.Equal(t, -31403, payload.Error.Code)
		require.NotEmpty(t, payload.Error.Data)
		require.Equal(t, "UNAUTHORIZED", payload.Error.Data[0]["reason"])
		require.Equal(t, int64(0), upstreamCalls.Load())
	})

	t.Run("REST", func(t *testing.T) {
		status, body := call("/agents/a2a/denied-fixture"+agent.GatewayRESTPathSuffix+"/message:send", `{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"messageId":"m-rest","kind":"message"}}`)
		require.Equal(t, fasthttp.StatusForbidden, status)
		var payload struct {
			Error struct {
				Code    int              `json:"code"`
				Status  string           `json:"status"`
				Details []map[string]any `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, fasthttp.StatusForbidden, payload.Error.Code)
		require.Equal(t, "PERMISSION_DENIED", payload.Error.Status)
		require.NotEmpty(t, payload.Error.Details)
		require.Equal(t, "UNAUTHORIZED", payload.Error.Details[0]["reason"])
		require.Equal(t, int64(0), upstreamCalls.Load())
	})
}

func TestAgentGatewayAnonymousProtocolFollowsLiveEnforcement(t *testing.T) {
	type countingExecutor struct{ calls atomic.Int64 }
	var executor countingExecutor
	execute := func(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			executor.calls.Add(1)
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")), nil)
		}
	}
	upstreamExecutor := &testAgentExecutor{execute: execute}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{Name: "protocol-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor)))

	store := &agentAuthStore{}
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: false}})
	manager, err := agent.NewManager(context.Background(), store, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	defer manager.Close()
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil))
	view, err := manager.Create(context.Background(), agent.CreateRequest{Name: "protocol-fixture", AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath})
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()
	client, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface("http://"+ln.Addr().String()+"/agents/a2a/"+view.Name+agent.GatewayJSONRPCPathSuffix, a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(http.DefaultClient))
	require.NoError(t, err)
	defer client.Destroy()

	_, err = client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))})
	require.NoError(t, err)
	require.Equal(t, int64(1), executor.calls.Load())

	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = true })
	config.Mu.Unlock()
	_, err = client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("blocked"))})
	require.Error(t, err)
	require.Equal(t, int64(1), executor.calls.Load(), "authentication rejection must precede upstream effects")

	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = false })
	config.Mu.Unlock()
	require.NoError(t, manager.Delete(context.Background(), view.Name))
	_, err = client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("deleted"))})
	require.Error(t, err, "the generic route remains registered but the deleted runtime is immediately absent")
	require.Equal(t, int64(1), executor.calls.Load())
}

// TestAgentGatewayExtendedCardFollowsEnforcementSetting proves the extended card
// obeys the same global rule as every other protocol operation: with inference
// authentication disabled an anonymous request is forwarded and the upstream
// agent decides, and with it enabled an anonymous request is refused with 401. A
// valid identity without a grant is refused with 403 by the plugin at the
// transport boundary, and a granted identity receives the gateway-rewritten card.
func TestAgentGatewayExtendedCardFollowsEnforcementSetting(t *testing.T) {
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	card := &a2a.AgentCard{
		Name:                "extended-fixture",
		Version:             "1",
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)},
		Capabilities:        a2a.AgentCapabilities{ExtendedAgentCard: true},
	}
	extended := &a2a.AgentCard{
		Name:                "extended-fixture-private",
		Version:             "1",
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)},
		Capabilities:        a2a.AgentCapabilities{ExtendedAgentCard: true},
		Signatures:          []a2a.AgentCardSignature{{Protected: "p", Signature: "s"}},
	}
	upstreamExecutor := &testAgentExecutor{execute: func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) { yield(nil, a2a.ErrUnsupportedOperation) }
	}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor,
		a2asrv.WithCapabilityChecks(&a2a.AgentCapabilities{ExtendedAgentCard: true}),
		a2asrv.WithExtendedAgentCard(extended))))

	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	// Enforcement is deliberately disabled: anonymous traffic is otherwise allowed.
	config := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: false}})
	manager, err := agent.NewManager(context.Background(), store, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	defer manager.Close()
	pipeline := &grantPipeline{granted: map[string]bool{"sk-bf-one": true}}
	manager.SetPluginPipeline(func() agent.PluginPipeline { return pipeline }, func(agent.PluginPipeline) {})
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: "extended-fixture", AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath, VirtualKeyIDs: []string{"vk-1"}})
	require.NoError(t, err)

	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterProtocolRoutes(r, AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil))
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()

	call := func(path, credential string) (int, []byte) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodGet)
		req.SetRequestURI("http://" + ln.Addr().String() + path)
		if credential != "" {
			req.Header.Set("x-bf-vk", credential)
		}
		require.NoError(t, fasthttp.Do(req, resp))
		return resp.StatusCode(), append([]byte(nil), resp.Body()...)
	}

	publicPath := "/agents/a2a/extended-fixture/.well-known/agent-card.json"
	extendedPath := "/agents/a2a/extended-fixture" + agent.GatewayRESTPathSuffix + "/extendedAgentCard"

	status, _ := call(publicPath, "")
	require.Equal(t, fasthttp.StatusOK, status, "public discovery stays anonymous when enforcement is disabled")

	status, body := call(extendedPath, "")
	require.Equal(t, fasthttp.StatusOK, status, "with enforcement disabled the anonymous request is forwarded and the upstream decides")
	var anonymous a2a.AgentCard
	require.NoError(t, json.Unmarshal(body, &anonymous))
	require.Equal(t, "extended-fixture-private", anonymous.Name)

	config.Mu.Lock()
	libtest.SaveClientSettings(t, config, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = true })
	config.Mu.Unlock()
	status, _ = call(extendedPath, "")
	require.Equal(t, fasthttp.StatusUnauthorized, status, "with enforcement enabled an anonymous extended-card read is refused")

	pipeline.revoke("sk-bf-one")
	status, _ = call(extendedPath, "sk-bf-one")
	require.Equal(t, fasthttp.StatusForbidden, status, "a valid identity without a grant is denied by the plugin")

	pipeline.allow("sk-bf-one")
	status, body = call(extendedPath, "sk-bf-one")
	require.Equal(t, fasthttp.StatusOK, status)
	var served a2a.AgentCard
	require.NoError(t, json.Unmarshal(body, &served))
	require.Equal(t, "extended-fixture-private", served.Name, "the upstream extended content is served")
	require.Nil(t, served.Signatures, "the upstream signature does not survive the gateway rewrite")
	require.Len(t, served.SupportedInterfaces, 2)
	require.Equal(t, "http://gateway/agents/a2a/extended-fixture"+agent.GatewayJSONRPCPathSuffix, served.SupportedInterfaces[0].URL)
	require.Contains(t, served.SecuritySchemes, a2a.SecuritySchemeName("bifrostVirtualKey"))
}

type testAgentExecutor struct {
	execute func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error]
}

func (e *testAgentExecutor) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return e.execute(ctx, ec)
}
func (*testAgentExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { yield(nil, a2a.ErrUnsupportedOperation) }
}

// TestAgentHistoryPreservesOAuthDefinitions verifies public flow definitions survive credential redaction.
func TestAgentHistoryPreservesOAuthDefinitions(t *testing.T) {
	body := `{"oauth2SecurityScheme":{"flows":{"authorizationCode":{"authorizationUrl":"https://example.com/authorize","tokenUrl":"https://example.com/token","refreshUrl":"https://example.com/refresh","scopes":{"research:read":"Read documents"},"client_secret":"private"}}},"Authorization":"Bearer private","authorizationCode":"private"}`
	sanitized := sanitizeAgentHistoryPayload(&body)
	require.NotNil(t, sanitized)
	require.Contains(t, *sanitized, `"authorizationUrl":"https://example.com/authorize"`)
	require.Contains(t, *sanitized, `"tokenUrl":"https://example.com/token"`)
	require.Contains(t, *sanitized, `"refreshUrl":"https://example.com/refresh"`)
	require.Contains(t, *sanitized, `"research:read":"Read documents"`)
	require.Contains(t, *sanitized, `"client_secret":"REDACTED"`)
	require.Contains(t, *sanitized, `"Authorization":"REDACTED"`)
	require.Contains(t, *sanitized, `"authorizationCode":"REDACTED"`)
	require.NotContains(t, *sanitized, "private")
}

// TestAgentGatewayRequiresExternalURL keeps management available while every protocol route is disabled.
func TestAgentGatewayRequiresExternalURL(t *testing.T) {
	manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "", http.DefaultClient, agent.ManagerConfig{})
	require.NoError(t, err)
	defer manager.Close()
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{}), pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	shortCircuit := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) }
	}
	h.RegisterProtocolRoutes(r, shortCircuit)
	h.RegisterPushIngressRoute(r, shortCircuit)
	h.RegisterManagementRoutes(r)
	for _, request := range []struct{ method, path string }{
		{"GET", "/agents/a2a/missing/.well-known/agent-card.json"},
		{"POST", "/agents/a2a/missing/json-rpc"},
		{"GET", "/agents/a2a/missing/rest/tasks/1"},
		{"POST", "/agents/a2a/missing/push/callback"},
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(request.method)
		ctx.Request.SetRequestURI("http://spoofed.example" + request.path)
		r.Handler(ctx)
		require.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode(), request.path)
		require.Contains(t, string(ctx.Response.Body()), "a2a_external_client_url")
		var body schemas.BifrostError
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
		require.True(t, body.IsBifrostError, request.path)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("http://spoofed.example/api/agents")
	r.Handler(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
}

// BenchmarkAgentGatewayExternalURLRead measures the live configuration read added to protocol dispatch.
func BenchmarkAgentGatewayExternalURLRead(b *testing.B) {
	config := libtest.WithSettings(b, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("https://gateway.example")}})
	b.ReportAllocs()
	for b.Loop() {
		_ = config.GetA2AExternalClientURL()
	}
}

// TestAgentGatewayLocalErrorAttribution preserves statuses while identifying gateway-generated failures.
func TestAgentGatewayLocalErrorAttribution(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 500, 503} {
		ctx := &fasthttp.RequestCtx{}
		sendAgentGatewayError(ctx, status, "gateway failure")
		require.Equal(t, status, ctx.Response.StatusCode())
		var body schemas.BifrostError
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
		require.True(t, body.IsBifrostError)
		require.Equal(t, "gateway failure", body.Error.Message)
	}
}

// TestAgentGatewayInspectionErrorAttribution distinguishes local validation and policy from an upstream rejection.
func TestAgentGatewayInspectionErrorAttribution(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name  string
		url   string
		allow []string
		local bool
	}{
		{name: "invalid URL", url: "not-a-url", local: true},
		{name: "private destination blocked", url: upstream.URL, local: true},
		{name: "upstream rejection", url: upstream.URL, allow: []string{"127.0.0.1"}, local: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "", http.DefaultClient, agent.ManagerConfig{
				PrivateAllowlistProvider: func() []string { return tc.allow },
			})
			require.NoError(t, err)
			defer manager.Close()
			handler, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, &lib.Config{LiveStore: liveStoreForTest(t)}, pricingOverrideTestGovernanceManager{})
			require.NoError(t, err)
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(`{"agent_card_url":` + strconv.Quote(tc.url) + `}`)
			handler.inspect(ctx)
			require.Equal(t, http.StatusBadRequest, ctx.Response.StatusCode())
			var body schemas.BifrostError
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
			require.Equal(t, tc.local, body.IsBifrostError)
			// Enabled registration performs the same discovery before persisting anything.
			ctx = &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(`{"name":"attribution-test","enabled":true,"agent_card_url":` + strconv.Quote(tc.url) + `}`)
			handler.create(ctx)
			require.Equal(t, http.StatusBadRequest, ctx.Response.StatusCode())
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
			require.Equal(t, tc.local, body.IsBifrostError)

		})
	}
}

// recordedA2AOperation is one operation as a plugin's post-hook saw it.
type recordedA2AOperation struct {
	requestType schemas.A2ARequestType
	agentName   string
	err         *schemas.BifrostError
	values      map[schemas.BifrostContextKey]any
}

// refusalRecordingPipeline is the A2A plugin pipeline as a logging plugin sees it: every operation
// that reaches the post-hooks is recorded with the context values a plugin could read. Keys in deny
// are refused the way governance refuses an ungranted key.
type refusalRecordingPipeline struct {
	mu         sync.Mutex
	deny       map[string]bool
	operations []recordedA2AOperation
}

func (p *refusalRecordingPipeline) RunA2APreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest, entered func(int)) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, int) {
	if entered != nil {
		entered(1)
	}
	rawVirtualKey, _ := ctx.Value(schemas.BifrostContextKeyVirtualKey).(string)
	p.mu.Lock()
	denied := p.deny[rawVirtualKey]
	p.mu.Unlock()
	if denied {
		return req, &schemas.A2APluginShortCircuit{Error: &schemas.BifrostError{
			StatusCode: schemas.Ptr(fasthttp.StatusForbidden),
			Error:      &schemas.ErrorField{Message: "agent not granted"},
		}}, 1
	}
	return req, nil, 1
}

func (p *refusalRecordingPipeline) RunA2APostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostA2AResponse, bErr *schemas.BifrostError, _ int) (*schemas.BifrostA2AResponse, *schemas.BifrostError) {
	operation := recordedA2AOperation{err: bErr, values: map[schemas.BifrostContextKey]any{}}
	if bErr != nil {
		operation.requestType, operation.agentName = bErr.ExtraFields.A2ARequestType, bErr.ExtraFields.A2AAgentName
	}
	for _, key := range append([]schemas.BifrostContextKey{
		schemas.BifrostContextKeyAuthenticationRefusal,
		schemas.BifrostContextKeyRequestID,
		schemas.BifrostContextKeyA2ADownstreamTransport,
		schemas.BifrostContextKeyTraceID,
	}, identityKeys...) {
		if value := ctx.Value(key); value != nil {
			operation.values[key] = value
		}
	}
	p.mu.Lock()
	p.operations = append(p.operations, operation)
	p.mu.Unlock()
	return resp, bErr
}

func (p *refusalRecordingPipeline) ObserveA2AEvent(*schemas.BifrostContext, *schemas.BifrostA2AEvent, int) {
}

// takeRefusals returns the recorded authentication refusals and forgets every recorded operation.
func (p *refusalRecordingPipeline) takeRefusals() []recordedA2AOperation {
	p.mu.Lock()
	defer p.mu.Unlock()
	var refusals []recordedA2AOperation
	for _, operation := range p.operations {
		if refused, _ := operation.values[schemas.BifrostContextKeyAuthenticationRefusal].(bool); refused {
			refusals = append(refusals, operation)
		}
	}
	p.operations = nil
	return refusals
}

// refusalGateway serves the A2A protocol routes of one registered agent through the chain the
// server builds: a tracing stand-in, the refusal observer spliced where authentication starts, an
// earlier authentication layer, and the Agent Gateway's own authentication.
type refusalGateway struct {
	addr       string
	manager    *agent.Manager
	pipeline   *refusalRecordingPipeline
	config     *lib.Config
	traceStore *tracing.TraceStore
	lastTrace  atomic.Value
}

const refusalGatewayAgent = "refusal-fixture"

func newRefusalGateway(t *testing.T, observe bool, validator AgentGatewayVirtualKeyValidator) *refusalGateway {
	t.Helper()
	SetLogger(&mockLogger{})
	upstreamExecutor := &testAgentExecutor{execute: func(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")), nil)
		}
	}}
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	t.Cleanup(upstream.Close)
	card := &a2a.AgentCard{Name: refusalGatewayAgent, Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)}}
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(upstreamExecutor)))

	config := libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t)}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true}})
	manager, err := agent.NewManager(context.Background(), &agentAuthStore{}, nil, "http://gateway", http.DefaultClient, agent.ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, AuthPolicy: AgentGatewayAuthPolicy(config)})
	require.NoError(t, err)
	t.Cleanup(manager.Close)
	pipeline := &refusalRecordingPipeline{deny: map[string]bool{}}
	manager.SetPluginPipeline(func() agent.PluginPipeline { return pipeline }, func(agent.PluginPipeline) {})
	_, err = manager.Create(context.Background(), agent.CreateRequest{Name: refusalGatewayAgent, AgentCardURL: upstream.URL + a2asrv.WellKnownAgentCardPath})
	require.NoError(t, err)

	traceStore := tracing.NewTraceStore(time.Minute, nil)
	t.Cleanup(traceStore.Stop)
	tracer := tracing.NewTracer(traceStore, nil, nil)
	t.Cleanup(tracer.Stop)
	gateway := &refusalGateway{manager: manager, pipeline: pipeline, config: config, traceStore: traceStore}

	// traceAndIdentity stands in for the tracing middleware and for request conversion, which
	// leave the trace and the caller's identity on the request before authentication runs.
	traceAndIdentity := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			traceID := tracer.CreateTrace("")
			gateway.lastTrace.Store(traceID)
			ctx.SetUserValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
			ctx.SetUserValue(schemas.BifrostContextKeyTraceID, traceID)
			if len(ctx.Request.Header.Peek("x-test-identity")) > 0 {
				ctx.SetUserValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-presented")
				ctx.SetUserValue(schemas.BifrostContextKeyAcceptedCredential, schemas.AcceptedBifrostCredential{Header: "x-bf-vk", Value: "sk-bf-presented"})
				ctx.SetUserValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-bf-vk": "sk-bf-presented"})
				ctx.SetUserValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-custom": {"kept"}})
			}
			next(ctx)
		}
	}
	h, err := NewAgentGatewayHandler(manager, localAgentManager{runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	middlewares := []schemas.BifrostHTTPMiddleware{traceAndIdentity, earlyRefusalMiddleware}
	if observe {
		middlewares = WithAuthenticationRefusalObserver(middlewares, 1, h.AuthenticationRefusalMiddleware())
	}
	middlewares = append(middlewares, AgentGatewayAuthenticationMiddleware(config, validator, nil))
	r := router.New()
	h.RegisterProtocolRoutes(r, middlewares...)
	server := &fasthttp.Server{Handler: r.Handler}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown() })
	gateway.addr = ln.Addr().String()
	return gateway
}

// refusalGatewayResponse is what a caller received.
type refusalGatewayResponse struct {
	status          int
	body            string
	wwwAuthenticate string
}

func (g *refusalGateway) call(t *testing.T, method, path, body string, headers map[string]string) refusalGatewayResponse {
	t.Helper()
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	req.Header.SetMethod(method)
	req.SetRequestURI("http://" + g.addr + path)
	if body != "" {
		req.Header.SetContentType("application/json")
		req.SetBodyString(body)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	require.NoError(t, fasthttp.DoTimeout(req, resp, 10*time.Second))
	return refusalGatewayResponse{status: resp.StatusCode(), body: string(resp.Body()), wwwAuthenticate: string(resp.Header.Peek("WWW-Authenticate"))}
}

// authSpan returns the a2a.auth span of the last request's trace.
func (g *refusalGateway) authSpan(t *testing.T) *schemas.Span {
	t.Helper()
	traceID, _ := g.lastTrace.Load().(string)
	trace := g.traceStore.GetTrace(traceID)
	require.NotNil(t, trace)
	for _, span := range trace.Spans {
		if span.Name == "a2a.auth" {
			return span
		}
	}
	t.Fatalf("no a2a.auth span in trace %s", traceID)
	return nil
}

// refusalBindings are one request of each A2A binding, for the registered agent or another name.
type refusalBinding struct {
	name, method, path, body string
	requestType              schemas.A2ARequestType
	transport                string
}

func refusalBindings(agentName string) []refusalBinding {
	base := "/agents/a2a/" + agentName
	return []refusalBinding{
		{"card", fasthttp.MethodGet, base + "/.well-known/agent-card.json", "", schemas.A2ARequestTypeGetAgentCard, agentBindingCard.String()},
		{"JSON-RPC SendMessage", fasthttp.MethodPost, base + agent.GatewayJSONRPCPathSuffix, `{"jsonrpc":"2.0","id":"rpc-1","method":"SendMessage","params":{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"messageId":"m-1","kind":"message"}}}`, schemas.A2ARequestTypeSendMessage, agentBindingJSONRPC.String()},
		{"REST message:send", fasthttp.MethodPost, base + agent.GatewayRESTPathSuffix + "/message:send", `{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"messageId":"m-1","kind":"message"}}`, schemas.A2ARequestTypeSendMessage, agentBindingREST.String()},
	}
}

// requireOneA2ARefusal checks exactly one refusal was recorded for the operation, with the status
// and reason the caller received and none of the caller's identity.
func requireOneA2ARefusal(t *testing.T, refusals []recordedA2AOperation, binding refusalBinding, status int, reason schemas.AuthenticationRefusalReason) {
	t.Helper()
	require.Len(t, refusals, 1)
	refusal := refusals[0]
	assert.Equal(t, binding.requestType, refusal.requestType)
	assert.Equal(t, refusalGatewayAgent, refusal.agentName)
	require.NotNil(t, refusal.err)
	require.NotNil(t, refusal.err.StatusCode)
	assert.Equal(t, status, *refusal.err.StatusCode)
	require.NotNil(t, refusal.err.Type)
	assert.Equal(t, string(reason), *refusal.err.Type)
	assert.Equal(t, binding.transport, refusal.values[schemas.BifrostContextKeyA2ADownstreamTransport])
	for _, key := range identityKeys {
		assert.Nil(t, refusal.values[key], key)
	}
}

func TestAgentGatewayRecordsAuthenticationRefusals(t *testing.T) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	vkDenied := &tables.TableVirtualKey{ID: "vk-2", Value: *schemas.NewSecretVar("sk-bf-denied"), IsActive: &active}
	store := &agentAuthStore{
		byID:    map[string]*tables.TableVirtualKey{"vk-1": vk, "vk-2": vkDenied},
		byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk, "sk-bf-denied": vkDenied},
	}
	gateway := newRefusalGateway(t, true, &agentAuthCache{store: store})
	gateway.pipeline.deny["sk-bf-denied"] = true

	for _, binding := range refusalBindings(refusalGatewayAgent) {
		t.Run(binding.name, func(t *testing.T) {
			t.Run("missing credential under enforcement is recorded as credential_required", func(t *testing.T) {
				resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-request-id": "req-missing"})
				require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
				refusals := gateway.pipeline.takeRefusals()
				requireOneA2ARefusal(t, refusals, binding, fasthttp.StatusUnauthorized, schemas.AuthenticationRefusalCredentialRequired)
				assert.Equal(t, "req-missing", refusals[0].values[schemas.BifrostContextKeyRequestID])

				span := gateway.authSpan(t)
				assert.Equal(t, schemas.SpanStatusError, span.Status)
				assert.Equal(t, string(schemas.AuthenticationRefusalCredentialRequired), span.Attributes[schemas.AttrBifrostAuthenticationRefusalReason])
			})

			t.Run("invalid key is recorded as credential_invalid without the caller's identity", func(t *testing.T) {
				resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-bf-vk": "sk-bf-wrong", "x-test-identity": "1"})
				require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
				requireOneA2ARefusal(t, gateway.pipeline.takeRefusals(), binding, fasthttp.StatusUnauthorized, schemas.AuthenticationRefusalCredentialInvalid)

				span := gateway.authSpan(t)
				assert.Equal(t, schemas.SpanStatusError, span.Status)
				assert.Equal(t, string(schemas.AuthenticationRefusalCredentialInvalid), span.Attributes[schemas.AttrBifrostAuthenticationRefusalReason])
			})

			t.Run("a refusal before the gateway's authentication is recorded as authentication_refused", func(t *testing.T) {
				resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-test-early-refuse": "1"})
				require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
				assert.Equal(t, "refused upstream", resp.body)
				requireOneA2ARefusal(t, gateway.pipeline.takeRefusals(), binding, fasthttp.StatusUnauthorized, schemas.AuthenticationRefusalAuthenticationRefused)
			})

			t.Run("an admitted request records no refusal", func(t *testing.T) {
				resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-bf-vk": "sk-bf-one"})
				require.Equal(t, fasthttp.StatusOK, resp.status, resp.body)
				assert.Empty(t, gateway.pipeline.takeRefusals())

				span := gateway.authSpan(t)
				assert.NotEqual(t, schemas.SpanStatusError, span.Status)
				assert.Nil(t, span.Attributes[schemas.AttrBifrostAuthenticationRefusalReason])
			})

			t.Run("a governance refusal after admission records no authentication refusal", func(t *testing.T) {
				resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-bf-vk": "sk-bf-denied"})
				if binding.transport == agentBindingJSONRPC.String() {
					require.Equal(t, fasthttp.StatusOK, resp.status, "JSON-RPC carries the denial in its envelope: %s", resp.body)
					require.Contains(t, resp.body, "-31403")
				} else {
					require.Equal(t, fasthttp.StatusForbidden, resp.status, resp.body)
				}
				assert.Empty(t, gateway.pipeline.takeRefusals())
			})
		})
	}

	t.Run("unknown agent records nothing", func(t *testing.T) {
		binding := refusalBindings("no-such-agent")[0]
		resp := gateway.call(t, binding.method, binding.path, binding.body, nil)
		require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})

	t.Run("unknown JSON-RPC method records nothing", func(t *testing.T) {
		resp := gateway.call(t, fasthttp.MethodPost, "/agents/a2a/"+refusalGatewayAgent+agent.GatewayJSONRPCPathSuffix, `{"jsonrpc":"2.0","id":"rpc-1","method":"NoSuchMethod","params":{}}`, nil)
		require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})

	t.Run("unknown REST route records nothing", func(t *testing.T) {
		resp := gateway.call(t, fasthttp.MethodPost, "/agents/a2a/"+refusalGatewayAgent+agent.GatewayRESTPathSuffix+"/no-such-route", `{}`, nil)
		require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})

	t.Run("a disabled gateway answers before authentication and records nothing", func(t *testing.T) {
		libtest.SaveClientSettings(t, gateway.config, func(c *configstore.ClientConfig) { c.A2AExternalClientURL = nil })
		t.Cleanup(func() {
			libtest.SaveClientSettings(t, gateway.config, func(c *configstore.ClientConfig) { c.A2AExternalClientURL = schemas.NewSecretVar("http://gateway") })
		})
		binding := refusalBindings(refusalGatewayAgent)[0]
		resp := gateway.call(t, binding.method, binding.path, binding.body, nil)
		require.Equal(t, fasthttp.StatusServiceUnavailable, resp.status, resp.body)
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})
}

func TestAgentGatewayRecordsUnavailableAuthenticationWithoutValidator(t *testing.T) {
	gateway := newRefusalGateway(t, true, nil)
	for _, binding := range refusalBindings(refusalGatewayAgent) {
		t.Run(binding.name, func(t *testing.T) {
			resp := gateway.call(t, binding.method, binding.path, binding.body, map[string]string{"x-bf-vk": "sk-bf-one"})
			require.Equal(t, fasthttp.StatusUnauthorized, resp.status, resp.body)
			requireOneA2ARefusal(t, gateway.pipeline.takeRefusals(), binding, fasthttp.StatusUnauthorized, schemas.AuthenticationRefusalAuthenticationUnavailable)
			span := gateway.authSpan(t)
			assert.Equal(t, schemas.SpanStatusError, span.Status)
			assert.Equal(t, string(schemas.AuthenticationRefusalAuthenticationUnavailable), span.Attributes[schemas.AttrBifrostAuthenticationRefusalReason])
		})
	}
}

// The binding is read after the agent's name, so a name that contains a binding suffix does not
// select that binding.
func TestAgentProtocolBindingReadsTheRouteAfterTheAgentName(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		want       agentBinding
	}{
		{"restaurant", "/agents/a2a/restaurant/.well-known/agent-card.json", agentBindingCard},
		{"restaurant", "/agents/a2a/restaurant/json-rpc", agentBindingJSONRPC},
		{"restaurant", "/agents/a2a/restaurant/rest/message:send", agentBindingREST},
		{"json-rpc-proxy", "/agents/a2a/json-rpc-proxy/.well-known/agent-card.json", agentBindingCard},
		{"json-rpc-proxy", "/agents/a2a/json-rpc-proxy/rest/tasks", agentBindingREST},
		{"rest", "/agents/a2a/rest/json-rpc", agentBindingJSONRPC},
		{"fixture", "/agents/a2a/fixture/rest/tasks/json-rpc", agentBindingREST},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(tc.path)
			ctx.SetUserValue("name", tc.name)
			assert.Equal(t, tc.want, agentProtocolBinding(ctx))
		})
	}
}

func TestRefusedA2AOperationMapsTheRESTRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, restPath string
		want             schemas.A2ARequestType
	}{
		{fasthttp.MethodPost, "message:send", schemas.A2ARequestTypeSendMessage},
		{fasthttp.MethodPost, "/message:send", schemas.A2ARequestTypeSendMessage},
		{fasthttp.MethodPost, "message:stream", schemas.A2ARequestTypeSendStreamingMessage},
		{fasthttp.MethodGet, "extendedAgentCard", schemas.A2ARequestTypeGetExtendedAgentCard},
		{fasthttp.MethodGet, "tasks", schemas.A2ARequestTypeListTasks},
		{fasthttp.MethodGet, "tasks/task-1", schemas.A2ARequestTypeGetTask},
		{fasthttp.MethodGet, "tasks/task-1:cancel", schemas.A2ARequestTypeGetTask},
		{fasthttp.MethodGet, "tasks/task-1:subscribe", schemas.A2ARequestTypeSubscribeToTask},
		{fasthttp.MethodPost, "tasks/task-1:subscribe", schemas.A2ARequestTypeSubscribeToTask},
		{fasthttp.MethodPost, "tasks/task-1:cancel", schemas.A2ARequestTypeCancelTask},
		{fasthttp.MethodPost, "tasks/task-1/pushNotificationConfigs", schemas.A2ARequestTypeCreateTaskPushConfig},
		{fasthttp.MethodGet, "tasks/task-1/pushNotificationConfigs", schemas.A2ARequestTypeListTaskPushConfigs},
		{fasthttp.MethodGet, "tasks/task-1/pushNotificationConfigs/config-1", schemas.A2ARequestTypeGetTaskPushConfig},
		{fasthttp.MethodDelete, "tasks/task-1/pushNotificationConfigs/config-1", schemas.A2ARequestTypeDeleteTaskPushConfig},
		// Routes or methods the A2A SDK does not serve.
		{fasthttp.MethodGet, "message:send", ""},
		{fasthttp.MethodGet, "message:stream", ""},
		{fasthttp.MethodPost, "extendedAgentCard", ""},
		{fasthttp.MethodPost, "tasks", ""},
		{fasthttp.MethodDelete, "tasks/task-1", ""},
		{fasthttp.MethodPost, "tasks/task-1", ""},
		{fasthttp.MethodPost, "tasks/:cancel", ""},
		{fasthttp.MethodGet, "tasks/:subscribe", ""},
		{fasthttp.MethodDelete, "tasks/task-1:subscribe", ""},
		{fasthttp.MethodDelete, "tasks/task-1/pushNotificationConfigs", ""},
		{fasthttp.MethodPost, "tasks/task-1/pushNotificationConfigs/config-1", ""},
		{fasthttp.MethodGet, "tasks/task-1/other", ""},
		{fasthttp.MethodGet, "tasks/task-1/pushNotificationConfigs/config-1/extra", ""},
		{fasthttp.MethodGet, "", ""},
		{fasthttp.MethodGet, "tasks/", ""},
		{fasthttp.MethodPost, "message:send/", ""},
		{fasthttp.MethodGet, "tasks/task-1/", ""},
		{fasthttp.MethodGet, "tasks/task-1/pushNotificationConfigs/", ""},
		{fasthttp.MethodGet, "unknown", ""},
		{fasthttp.MethodPost, "v1/message:send", ""},
	} {
		t.Run(tc.method+" "+tc.restPath, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(tc.method)
			ctx.SetUserValue("restpath", tc.restPath)
			got, ok := refusedA2AOperation(ctx, agentBindingREST)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("JSON-RPC reads the method from the body", func(t *testing.T) {
		// Every operation name is checked against the a2apb method names in the gRPC test.
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBodyString(`{"jsonrpc":"2.0","id":1,"method":"SendMessage"}`)
		got, ok := refusedA2AOperation(ctx, agentBindingJSONRPC)
		assert.True(t, ok)
		assert.Equal(t, schemas.A2ARequestTypeSendMessage, got)
		for _, body := range []string{`{"method":"GetAgentCard"}`, `{"method":"message/send"}`, `[{"method":"SendMessage"}]`, `not json`, ``} {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(body)
			_, ok := refusedA2AOperation(ctx, agentBindingJSONRPC)
			assert.False(t, ok, body)
		}
	})

	t.Run("the card is always the public card operation", func(t *testing.T) {
		got, ok := refusedA2AOperation(&fasthttp.RequestCtx{}, agentBindingCard)
		assert.True(t, ok)
		assert.Equal(t, schemas.A2ARequestTypeGetAgentCard, got)
	})
}

// BenchmarkAgentGatewayRefusalObserverAdmitted measures what the refusal observer adds to an
// admitted A2A request: the Agent Gateway's authentication with a valid key, then a no-op handler.
func BenchmarkAgentGatewayRefusalObserverAdmitted(b *testing.B) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	config := libtest.WithSettings(b, &lib.Config{LiveStore: liveStoreForTest(b)}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true}})
	authentication := AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, nil)
	h := &AgentGatewayHandler{config: config}
	noop := func(*fasthttp.RequestCtx) {}
	const agentName = "customer-support-triage-agent"
	for _, observe := range []bool{false, true} {
		name := "without observer"
		handler := authentication(noop)
		if observe {
			name = "with observer"
			handler = h.AuthenticationRefusalMiddleware()(handler)
		}
		b.Run(name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("/agents/a2a/" + agentName + agent.GatewayRESTPathSuffix + "/message:send")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				ctx.SetUserValue("name", agentName)
				ctx.Request.Header.Set("x-bf-vk", "sk-bf-one")
				handler(ctx)
			}
			if ctx.UserValue(authenticationAdmittedKey) == nil {
				b.Fatal("request was not admitted")
			}
		})
	}
}

// BenchmarkAgentGatewayAuthenticationMiddleware measures the Agent Gateway's authentication of a
// virtual-key caller and of a user whose identity-provider token the resolver accepts, issued to a
// client a registered agent links.
func BenchmarkAgentGatewayAuthenticationMiddleware(b *testing.B) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{byID: map[string]*tables.TableVirtualKey{"vk-1": vk}, byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk}}
	config := &lib.Config{LiveStore: liveStoreWithLinkedAgent(b, "planner", "client-a", &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway"), EnforceAuthOnInference: true})}
	resolver := AgentGatewayIdentityResolver(func(context.Context, string) (AgentGatewayIdentity, bool) {
		return AgentGatewayIdentity{UserID: "user-1", CallingClientID: "client-a"}, true
	})
	middleware := AgentGatewayAuthenticationMiddleware(config, &agentAuthCache{store: store}, resolver)(func(*fasthttp.RequestCtx) {})
	for _, tc := range []struct {
		name    string
		prepare func(*fasthttp.RequestCtx)
	}{
		{"virtual key", func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("x-bf-vk", "sk-bf-one") }},
		{"identity-provider user", func(ctx *fasthttp.RequestCtx) {
			ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")
			ctx.Request.Header.Set(fasthttp.HeaderAuthorization, "Bearer idp-token")
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			ctx.Request.SetRequestURI("/agents/a2a/bench" + agent.GatewayRESTPathSuffix + "/message:send")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				tc.prepare(ctx)
				middleware(ctx)
			}
			if ctx.UserValue(authenticationAdmittedKey) == nil {
				b.Fatal("request was not admitted")
			}
		})
	}
}
