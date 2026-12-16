package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/openapimcp"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const petstoreSpecJSON = `{
  "openapi": "3.0.3",
  "info": {"title": "Petstore", "version": "1.0.0"},
  "servers": [{"url": "https://petstore.example.com/v1"}],
  "components": {"securitySchemes": {"ApiKeyAuth": {"type": "apiKey", "in": "header", "name": "X-API-Key"}}},
  "security": [{"ApiKeyAuth": []}],
  "paths": {
    "/pets": {
      "get": {"operationId": "listPets", "summary": "List pets", "responses": {"200": {"description": "ok"}}},
      "post": {"operationId": "createPet", "requestBody": {"required": true, "content": {"application/json": {"schema": {"type": "object", "properties": {"name": {"type": "string"}}}}}}, "responses": {"201": {"description": "created"}}}
    },
    "/pets/{petId}": {
      "get": {"operationId": "getPetById", "parameters": [{"name": "petId", "in": "path", "required": true, "schema": {"type": "string"}}], "responses": {"200": {"description": "ok"}}}
    },
    "/pets/{petId}/photo": {
      "post": {"operationId": "uploadPetPhoto", "requestBody": {"content": {"multipart/form-data": {"schema": {"type": "object"}}}}, "responses": {"200": {"description": "ok"}}}
    }
  }
}`

const petstoreSpecYAML = "openapi: 3.0.3\ninfo:\n  title: Petstore YAML\n  version: 2.0.0\nservers:\n  - url: https://petstore.example.com/v2\npaths:\n  /pets:\n    get:\n      operationId: listPets\n      responses:\n        '200':\n          description: ok\n"

// openAPIRecordingManager stands in for the runtime: it follows every row the
// handler wrote and keeps the record each reload read, so tests can assert on what
// the runtime would have built from. A reload of a client memory did not hold is
// recorded as added, one of a client it held as updated.
type openAPIRecordingManager struct {
	MCPManager
	live        *livestore.Store // when set, a reload re-reads the client's row, as the server does
	added       []*schemas.MCPClientConfig
	updated     []*schemas.MCPClientConfig
	refreshed   []string
	reconnected []*schemas.MCPClientConfig
	updateErr   error // when set, a reload of a client memory holds fails with it and records nothing
	verifyErr   error // when set, the check before a create refuses every client with it
}

// heldMCPClient returns a copy of the client record memory holds for id, or nil.
func (m *openAPIRecordingManager) heldMCPClient(id string) *schemas.MCPClientConfig {
	if m.live == nil {
		return nil
	}
	record, ok := m.live.Collections.MCPClients.Get(id)
	if !ok {
		return nil
	}
	config := record.Config
	return &config
}

// refreshHeld re-reads a client's row into the live store when one is set, as the server does
// before it reconnects the client.
func (m *openAPIRecordingManager) refreshHeld(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if m.live == nil {
		return nil
	}
	return lib.RefreshLiveStore(ctx, m.live, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}, opts...)
}

// UpdateMCPClientCredentials re-reads the client's row and records the record memory then holds,
// the one the server reconnects with.
func (m *openAPIRecordingManager) UpdateMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if err := m.refreshHeld(ctx, id, opts...); err != nil {
		return err
	}
	m.reconnected = append(m.reconnected, m.heldMCPClient(id))
	return nil
}

// ReloadMCPClient re-reads the client's row into the live store, as the server does, and records
// the record it read as added or updated; updateErr fails the reload of a held client.
func (m *openAPIRecordingManager) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if m.live == nil {
		return nil
	}
	held := m.heldMCPClient(id) != nil
	if held && m.updateErr != nil {
		return m.updateErr
	}
	if err := lib.RefreshLiveStore(ctx, m.live, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}, opts...); err != nil {
		return err
	}
	record := m.heldMCPClient(id)
	switch {
	case record == nil:
	case held:
		m.updated = append(m.updated, record)
	default:
		m.added = append(m.added, record)
	}
	return nil
}

// VerifyMCPClient dials nothing and accepts every client, or refuses it with verifyErr when set.
func (m *openAPIRecordingManager) VerifyMCPClient(context.Context, *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	return nil, m.verifyErr
}

// RefreshMCPClientTools records the client whose tools were refreshed.
func (m *openAPIRecordingManager) RefreshMCPClientTools(_ context.Context, id string) (int, error) {
	m.refreshed = append(m.refreshed, id)
	return 0, nil
}

// RequiresPerCallConnection reports a shared connection for every client.
func (m *openAPIRecordingManager) RequiresPerCallConnection(*schemas.MCPClientConfig) bool {
	return false
}

// VerifyHeadersConnection mirrors core: verification dials a remote MCP server,
// so a config without a connection URL cannot be verified.
func (m *openAPIRecordingManager) VerifyHeadersConnection(_ context.Context, c *schemas.MCPClientConfig, _ map[string]string) (*schemas.MCPDiscovery, error) {
	if c.ConnectionString == nil || c.ConnectionString.GetValue() == "" {
		return nil, errors.New("connection URL is required for per-user headers verification")
	}
	return &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}, nil
}

func newOpenAPITestHandler(t *testing.T) (*MCPHandler, *openAPIRecordingManager) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := libtest.FromStore(t, libtest.WithSettings(t, &lib.Config{ConfigStore: newRealOAuth2Store(t), MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}}))
	store.OAuthProvider = newTestOAuthProvider(t, store.ConfigStore, &mockLogger{})
	store.MCPHeadersProvider = newTestHeadersProvider(t, store.ConfigStore, &mockLogger{})
	store.MCPPerUserDiscoveryStore = newTestPerUserDiscovery(t, store.ConfigStore, &mockLogger{})
	mgr := &openAPIRecordingManager{live: store.LiveStore}
	h := &MCPHandler{store: store, manager: mgr, governanceManager: pricingOverrideTestGovernanceManager{}}
	return h, mgr
}

// loadMCPClient re-reads an MCP client's row into the handler's live store.
func loadMCPClient(t *testing.T, h *MCPHandler, id string) {
	t.Helper()
	require.NoError(t, h.store.LiveStore.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindMCPClient, ID: id}}))
}

// storeMCPClient writes client as a new row and loads it into the handler's live store.
func storeMCPClient(t *testing.T, h *MCPHandler, client *schemas.MCPClientConfig) {
	t.Helper()
	require.NoError(t, h.store.ConfigStore.CreateMCPClientConfig(context.Background(), client, nil))
	loadMCPClient(t, h, client.ID)
}

// editMCPClientRow changes an MCP client's stored row with edit, through the store's own update,
// and loads it into the handler's live store.
func editMCPClientRow(t *testing.T, h *MCPHandler, id string, edit func(*configstoreTables.TableMCPClient)) {
	t.Helper()
	ctx := context.Background()
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, id)
	require.NoError(t, err)
	edit(row)
	require.NoError(t, h.store.ConfigStore.UpdateMCPClientConfig(ctx, id, row))
	loadMCPClient(t, h, id)
}

func doMCPRequest(t *testing.T, handler func(*fasthttp.RequestCtx), method, body, id string, authBypassed bool) (int, string) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.Header.SetContentType("application/json")
	req.SetBodyString(body)
	ctx := initCtx(&req)
	if id != "" {
		ctx.SetUserValue("id", id)
	}
	if authBypassed {
		ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	}
	handler(ctx)
	return ctx.Response.StatusCode(), string(ctx.Response.Body())
}

func decodePreview(t *testing.T, body string) MCPOpenAPIPreviewResponse {
	t.Helper()
	var resp MCPOpenAPIPreviewResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp), body)
	return resp
}

func previewToolNames(resp MCPOpenAPIPreviewResponse) []string {
	names := make([]string, 0, len(resp.Tools))
	for _, tool := range resp.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestPreviewOpenAPISpec_InlineJSONAndYAML(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)

	body, err := json.Marshal(MCPOpenAPIPreviewRequest{Spec: petstoreSpecJSON})
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	resp := decodePreview(t, respBody)
	assert.Equal(t, "Petstore", resp.Title)
	assert.Equal(t, "3.0.3", resp.OpenAPIVersion)
	assert.Equal(t, "https://petstore.example.com/v1", resp.BaseURL)
	assert.Equal(t, []string{"listPets", "createPet", "getPetById"}, previewToolNames(resp))
	require.Len(t, resp.Unsupported, 1)
	assert.Equal(t, "uploadPetPhoto", resp.Unsupported[0].OperationID)
	require.Len(t, resp.SecuritySchemes, 1)
	assert.True(t, resp.SecuritySchemes[0].Supported)
	assert.Empty(t, resp.Spec, "an inline spec is not echoed back")
	assert.Equal(t, 3, resp.ToolCount)
	assert.NotEmpty(t, resp.SpecHash)

	body, err = json.Marshal(MCPOpenAPIPreviewRequest{Spec: petstoreSpecYAML, BaseURL: "https://override.example.com/"})
	require.NoError(t, err)
	status, respBody = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	resp = decodePreview(t, respBody)
	assert.Equal(t, "Petstore YAML", resp.Title)
	assert.Equal(t, "https://override.example.com", resp.BaseURL, "a base_url override is previewed as given")
}

func TestPreviewOpenAPISpec_SpecURL(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(petstoreSpecJSON))
	}))
	t.Cleanup(specServer.Close)

	body, _ := json.Marshal(MCPOpenAPIPreviewRequest{SpecURL: specServer.URL + "/openapi.json"})
	status, respBody := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	resp := decodePreview(t, respBody)
	assert.Equal(t, []string{"listPets", "createPet", "getPetById"}, previewToolNames(resp))
	assert.JSONEq(t, petstoreSpecJSON, resp.Spec, "a fetched spec is echoed so the UI can store it inline")

	// An unauthenticated (auth-bypassed) caller may not point spec_url at loopback.
	status, respBody = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", true)
	assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
	assert.Contains(t, respBody, "loopback")
}

// redirectingSpecServer serves a document with a relative server at
// /v2/openapi.json and redirects /openapi.json to it.
func redirectingSpecServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" {
			http.Redirect(w, r, "/v2/openapi.json", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"openapi":"3.0.0","info":{"title":"Moved","version":"1"},"servers":[{"url":"./api"}],
"paths":{"/a":{"get":{"operationId":"getA","responses":{"200":{"description":"ok"}}}}}}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestOpenAPISpecURL_RedirectResolvesAgainstTheDocument: a spec_url that
// redirects resolves relative servers against the document's final URL, in the
// preview and on create, and create keeps that URL as spec_url so later
// connects resolve the same way.
func TestOpenAPISpecURL_RedirectResolvesAgainstTheDocument(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	specServer := redirectingSpecServer(t)

	body, _ := json.Marshal(MCPOpenAPIPreviewRequest{SpecURL: specServer.URL + "/openapi.json"})
	status, respBody := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Equal(t, specServer.URL+"/v2/api", decodePreview(t, respBody).BaseURL)
	var echoed struct {
		Spec    string `json:"spec"`
		SpecURL string `json:"spec_url"`
	}
	require.NoError(t, json.Unmarshal([]byte(respBody), &echoed))
	assert.Equal(t, specServer.URL+"/v2/openapi.json", echoed.SpecURL, "the preview names the document's final URL so the UI saves it with the fetched text")

	// The UI saves the fetched text with that URL: create resolves the
	// document's relative server where the preview showed it.
	body, _ = json.Marshal(map[string]any{
		"name": "moved_inline", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"*"},
		"openapi_config":   map[string]any{"spec": echoed.Spec, "spec_url": echoed.SpecURL},
	})
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	require.NotNil(t, mgr.added[0].OpenAPIConfig)
	assert.Equal(t, specServer.URL+"/v2/openapi.json", *mgr.added[0].OpenAPIConfig.SpecURL)
	mgr.added = nil

	body, _ = json.Marshal(map[string]any{
		"name": "moved", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"*"},
		"openapi_config":   map[string]any{"spec_url": specServer.URL + "/openapi.json"},
	})
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	oc := mgr.added[0].OpenAPIConfig
	require.NotNil(t, oc)
	assert.Equal(t, specServer.URL+"/v2/openapi.json", *oc.SpecURL, "the document's final URL is what relative servers resolve against")
}

func TestPreviewOpenAPISpec_Errors(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)

	status, body := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, `{}`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Contains(t, body, "spec or spec_url is required")

	status, body = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, `{"spec": "{\"openapi\":\"3.0.0\",\"info\":{\"title\":\"x\",\"version\":\"1\"},\"paths\":{}}"}`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Contains(t, body, "no operations")

	status, body = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, `{"spec": "{\"title\": \"nope\"}"}`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Contains(t, body, "not an OpenAPI document")

	status, body = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, `{"spec": "just text"}`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
	assert.Contains(t, body, "top level must be a mapping")

	huge, _ := json.Marshal(MCPOpenAPIPreviewRequest{Spec: "{" + strings.Repeat(" ", openapimcp.MaxSpecBytes) + "}"})
	status, body = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(huge), "", false)
	assert.Equal(t, fasthttp.StatusRequestEntityTooLarge, status, body)

	status, _ = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, `not json`, "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status)
}

// client_config.mcp_openapi_max_spec_mb is read on every request: lowering it refuses a spec the
// default admits, on preview and on create, and 0 restores the default.
func TestOpenAPISpec_ConfiguredMaxSpecSize(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	// Padded inside the object: the handlers trim surrounding whitespace before measuring.
	padded := "{" + strings.Repeat(" ", 1<<20) + strings.TrimPrefix(strings.TrimSpace(petstoreSpecJSON), "{")
	preview, _ := json.Marshal(MCPOpenAPIPreviewRequest{Spec: padded})
	create, _ := json.Marshal(map[string]any{
		"name": "petstore_sized", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"*"},
		"openapi_config":   map[string]any{"spec": padded},
	})

	libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.MCPOpenAPIMaxSpecMB = 1 })
	status, body := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(preview), "", false)
	assert.Equal(t, fasthttp.StatusRequestEntityTooLarge, status, body)
	assert.Contains(t, body, fmt.Sprintf("exceeds %d bytes", 1<<20))
	status, body = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(create), "", false)
	assert.Equal(t, fasthttp.StatusRequestEntityTooLarge, status, body)
	assert.Empty(t, mgr.added)

	libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.MCPOpenAPIMaxSpecMB = 0 })
	status, body = doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(preview), "", false)
	assert.Equal(t, fasthttp.StatusOK, status, body)
	status, body = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(create), "", false)
	assert.Equal(t, fasthttp.StatusOK, status, body)
	assert.Len(t, mgr.added, 1)
}

func TestAddMCPClient_OpenAPI_CreatesClientFromSpec(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	payload := map[string]any{
		"name":             "petstore",
		"connection_type":  "openapi",
		"auth_type":        "headers",
		"headers":          map[string]string{"X-Tenant": "acme"},
		"tools_to_execute": []string{"listPets", "getPetById"},
		"openapi_config": map[string]any{
			"spec":                 petstoreSpecJSON,
			"base_url":             "https://petstore.example.com/v1/",
			"security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "k-123"}},
		},
	}
	body, _ := json.Marshal(payload)
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)

	require.Len(t, mgr.added, 1)
	cfg := mgr.added[0]
	assert.Equal(t, schemas.MCPConnectionTypeOpenAPI, cfg.ConnectionType)
	assert.Nil(t, cfg.ConnectionString)
	require.NotNil(t, cfg.OpenAPIConfig)
	assert.JSONEq(t, petstoreSpecJSON, cfg.OpenAPIConfig.Spec)
	assert.Equal(t, "https://petstore.example.com/v1", *cfg.OpenAPIConfig.BaseURL, "base_url is trimmed")
	assert.Equal(t, "k-123", cfg.OpenAPIConfig.SecurityCredentials["ApiKeyAuth"].Value.GetValue())
	assert.Equal(t, "Petstore", cfg.OpenAPIConfig.SpecTitle)
	assert.Equal(t, "3.0.3", cfg.OpenAPIConfig.OpenAPIVersion)
	assert.Equal(t, 3, cfg.OpenAPIConfig.OperationCount)
	assert.NotEmpty(t, cfg.OpenAPIConfig.SpecHash)
	assert.Equal(t, schemas.WhiteList{"listPets", "getPetById"}, cfg.ToolsToExecute)

	stored, err := h.store.ConfigStore.GetMCPClientByName(context.Background(), "petstore")
	require.NoError(t, err)
	require.NotNil(t, stored.OpenAPIConfig)
	assert.JSONEq(t, petstoreSpecJSON, stored.OpenAPIConfig.Spec, "the row carries the document")
}

// TestAddMCPClient_OpenAPI_AWSSigV4: an OpenAPI client may sign its upstream API
// calls with aws_sigv4 (API Gateway with IAM auth); the block reaches the manager.
func TestAddMCPClient_OpenAPI_AWSSigV4(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	payload := map[string]any{
		"name":             "iam_api",
		"connection_type":  "openapi",
		"auth_type":        "aws_sigv4",
		"aws_sigv4":        map[string]string{"region": "us-east-1", "service": "execute-api"},
		"tools_to_execute": []string{"*"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://abc123.execute-api.us-east-1.amazonaws.com/prod"},
	}
	body, _ := json.Marshal(payload)
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	require.NotNil(t, mgr.added[0].AWSSigV4)
	assert.Equal(t, "execute-api", mgr.added[0].AWSSigV4.Service)
}

func TestAddMCPClient_OpenAPI_SpecURLIsInlinedOnCreate(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(petstoreSpecYAML))
	}))
	t.Cleanup(specServer.Close)

	body, _ := json.Marshal(map[string]any{
		"name": "petstore_url", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"*"},
		"openapi_config":   map[string]any{"spec_url": specServer.URL + "/openapi.yaml"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	oc := mgr.added[0].OpenAPIConfig
	require.NotNil(t, oc)
	assert.Equal(t, petstoreSpecYAML, oc.Spec, "the fetched document is stored inline")
	assert.Equal(t, specServer.URL+"/openapi.yaml", *oc.SpecURL, "spec_url is kept as provenance")
	assert.Equal(t, "Petstore YAML", oc.SpecTitle)
}

func TestAddMCPClient_OpenAPI_PerUserHeadersSkipsUpstreamVerification(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	body, _ := json.Marshal(map[string]any{
		"name": "petstore_pu", "connection_type": "openapi", "auth_type": "per_user_headers",
		"per_user_header_keys": []string{"X-User-Token", "X-User-Token"},
		"tools_to_execute":     []string{"*"},
		"openapi_config":       map[string]any{"spec": petstoreSpecJSON},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "duplicate")

	body, _ = json.Marshal(map[string]any{
		"name": "petstore_pu", "connection_type": "openapi", "auth_type": "per_user_headers",
		"per_user_header_keys": []string{"X-User-Token"},
		"tools_to_execute":     []string{"*"},
		"openapi_config":       map[string]any{"spec": petstoreSpecJSON},
	})
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1, "no VerifyHeadersConnection round-trip: the client is added directly")
	assert.Equal(t, []string{"x-user-token"}, mgr.added[0].PerUserHeaderKeys, "keys are canonicalized")
}

func TestAddMCPClient_OpenAPI_Rejections(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	post := func(payload map[string]any, bypass bool) (int, string) {
		body, _ := json.Marshal(payload)
		return doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", bypass)
	}
	base := func(mutate func(m map[string]any)) map[string]any {
		m := map[string]any{
			"name": "petstore", "connection_type": "openapi", "auth_type": "none",
			"tools_to_execute": []string{"*"},
			"openapi_config":   map[string]any{"spec": petstoreSpecJSON},
		}
		mutate(m)
		return m
	}
	for _, tc := range []struct {
		name    string
		payload map[string]any
		bypass  bool
		status  int
		want    string
	}{
		{"oauth auth refused", base(func(m map[string]any) { m["auth_type"] = "oauth" }), false, fasthttp.StatusBadRequest, "not supported for connection_type 'openapi'"},
		{"per_user_headers storing a credential for a per-user header refused", base(func(m map[string]any) {
			m["auth_type"] = "per_user_headers"
			m["per_user_header_keys"] = []string{"x-api-key"}
			m["openapi_config"] = map[string]any{"spec": petstoreSpecJSON, "security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "k-admin"}}}
		}), false, fasthttp.StatusBadRequest, "security_credentials.ApiKeyAuth cannot be stored"},
		{"token exchange refused", base(func(m map[string]any) { m["auth_type"] = "token_exchange" }), false, fasthttp.StatusBadRequest, "not supported for connection_type 'openapi'"},
		{"missing openapi_config", base(func(m map[string]any) { delete(m, "openapi_config") }), false, fasthttp.StatusBadRequest, "openapi_config is required"},
		{"connection_string set", base(func(m map[string]any) { m["connection_string"] = "https://mcp.example.com" }), false, fasthttp.StatusBadRequest, "connection_string must not be set"},
		{"spec_file over the API", base(func(m map[string]any) { m["openapi_config"] = map[string]any{"spec_file": "x.yaml"} }), false, fasthttp.StatusBadRequest, "spec_file is only supported in config.json"},
		{"invalid spec", base(func(m map[string]any) { m["openapi_config"] = map[string]any{"spec": `{"title":"nope"}`} }), false, fasthttp.StatusBadRequest, "not an OpenAPI document"},
		{"unknown tool", base(func(m map[string]any) { m["tools_to_execute"] = []string{"listPets", "fetchPets"} }), false, fasthttp.StatusBadRequest, "no tool named fetchPets"},
		{"unknown auto-execute tool", base(func(m map[string]any) { m["tools_to_auto_execute"] = []string{"nope"} }), false, fasthttp.StatusBadRequest, "no tool named nope"},
		{"private base_url when unauthenticated", base(func(m map[string]any) {
			m["openapi_config"] = map[string]any{"spec": petstoreSpecJSON, "base_url": "http://127.0.0.1:1"}
		}), true, fasthttp.StatusForbidden, "loopback"},
		{"only unsupported operations", base(func(m map[string]any) {
			m["openapi_config"] = map[string]any{"spec": `{"openapi":"3.0.0","info":{"title":"x","version":"1"},"servers":[{"url":"https://a.example.com"}],"paths":{"/u":{"post":{"requestBody":{"content":{"multipart/form-data":{}}},"responses":{"200":{"description":"ok"}}}}}}`}
		}), false, fasthttp.StatusBadRequest, "No operation in the spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := post(tc.payload, tc.bypass)
			assert.Equal(t, tc.status, status, body)
			assert.Contains(t, body, tc.want)
		})
	}
	assert.Empty(t, mgr.added, "no rejected request reached the runtime")
}

func TestUpdateMCPClient_OpenAPI_ReplacesSpecAndValidatesTools(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config": map[string]any{
			"spec":                 petstoreSpecJSON,
			"security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "k-123"}},
		},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	existing := mgr.added[0]

	// Unknown tool against the stored spec.
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets","nope"]}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "no tool named nope")

	// Replace the spec with a smaller one and keep the masked credential.
	redacted := h.store.RedactMCPClientConfig(existing)
	maskedKey := redacted.OpenAPIConfig.SecurityCredentials["ApiKeyAuth"].Value.GetValue()
	require.NotEqual(t, "k-123", maskedKey)
	updateBody, _ := json.Marshal(map[string]any{
		"tools_to_execute": []string{"listPets"},
		"openapi_config": map[string]any{
			"spec":                 petstoreSpecYAML,
			"security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": maskedKey}},
		},
	})
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, string(updateBody), existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.updated, 1)
	updated := mgr.updated[0].OpenAPIConfig
	require.NotNil(t, updated)
	assert.Equal(t, petstoreSpecYAML, updated.Spec)
	assert.Equal(t, "Petstore YAML", updated.SpecTitle)
	assert.Equal(t, 1, updated.OperationCount)
	assert.Equal(t, "k-123", updated.SecurityCredentials["ApiKeyAuth"].Value.GetValue(), "a masked credential keeps the stored secret")

	stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), existing.ID)
	require.NoError(t, err)
	assert.Equal(t, petstoreSpecYAML, stored.OpenAPIConfig.Spec)

	// An update without openapi_config leaves the stored one alone, and memory follows it.
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"petstore_renamed"}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.updated, 2)
	require.NotNil(t, mgr.updated[1].OpenAPIConfig)
	assert.Equal(t, petstoreSpecYAML, mgr.updated[1].OpenAPIConfig.Spec)

	// openapi_config on a non-openapi client is refused.
	httpClient := &schemas.MCPClientConfig{ID: "http-1", Name: "remote", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://mcp.example.com"), AuthType: schemas.MCPAuthTypeNone}
	storeMCPClient(t, h, httpClient)
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"spec":"x"}}`, "http-1", false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "connection_type 'openapi'")
}

// TestUpdateMCPClient_OpenAPI_StoredSpecFileIsNotARequestField: a client loaded
// from config.json keeps spec_file as provenance next to the inlined document.
// Only a spec_file sent in the request is refused; the stored one must not
// block every edit.
func TestUpdateMCPClient_OpenAPI_StoredSpecFileIsNotARequestField(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore_file", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]
	editMCPClientRow(t, h, existing.ID, func(row *configstoreTables.TableMCPClient) {
		row.OpenAPIConfig.SpecFile = strPtr("specs/petstore.json") // as prepareOpenAPIClientFromFile leaves it
	})

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets","getPetById"]}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusOK, status, respBody)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"include_deprecated":true}}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusOK, status, "an openapi_config edit on a file-loaded client: %s", respBody)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"spec_file":"other.json"}}`, existing.ID, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "spec_file is only supported in config.json")
}

// TestUpdateMCPClient_OpenAPI_ToolOnlyEditLeavesLiveConfigAlone: validating a
// tool-only edit must not write into the live openapi_config, even when it
// fails. For a spec_url-only client (config.json) the document is fetched to
// validate against, and after a successful save the runtime is asked to
// rebuild so it serves that same document.
func TestUpdateMCPClient_OpenAPI_ToolOnlyEditLeavesLiveConfigAlone(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(petstoreSpecJSON))
	}))
	t.Cleanup(specServer.Close)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore_remote", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec_url": specServer.URL + "/openapi.json", "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]
	// A config.json spec_url client: fetched at connect, never inlined.
	editMCPClientRow(t, h, existing.ID, func(row *configstoreTables.TableMCPClient) {
		row.OpenAPIConfig.Spec = ""
		row.OpenAPIConfig.SpecTitle = ""
	})
	liveOpenAPIConfig := func() schemas.MCPOpenAPIConfig { return *findMCPClientConfig(h.store, existing.ID).OpenAPIConfig }
	live := liveOpenAPIConfig()

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets","nope"]}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Equal(t, live, liveOpenAPIConfig(), "a rejected edit leaves the live block untouched")

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets","getPetById"]}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Equal(t, live, liveOpenAPIConfig(), "validation does not inline the fetched spec into the live block")
	assert.Equal(t, []string{existing.ID}, mgr.refreshed, "the runtime rebuilds from the document the allow-list was checked against")

	// A client being disabled has no live server to rebuild; enabling it later
	// connects from the document fresh.
	mgr.refreshed = nil
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"disabled":true,"tools_to_execute":["listPets"]}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Empty(t, mgr.refreshed, "a disabled client is not rebuilt")
	assert.NotContains(t, respBody, "partial_success")

	// An inline-spec client has nothing newer to rebuild from.
	mgr.refreshed = nil
	editMCPClientRow(t, h, existing.ID, func(row *configstoreTables.TableMCPClient) { row.OpenAPIConfig.Spec = petstoreSpecJSON })
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets"]}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Empty(t, mgr.refreshed)
}

// TestUpdateMCPClient_InvalidVKConfigsApplyNothing pins that an update whose vk_configs is invalid is
// refused before anything is applied. vk_configs was checked only after the client itself had been
// updated, so the 400 came back with the rest of the request (here a rename) already saved and live.
func TestUpdateMCPClient_InvalidVKConfigsApplyNothing(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config":   map[string]any{"spec": petstoreSpecJSON, "base_url": "https://petstore.example.com/v1/"},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]

	for name, vkConfigs := range map[string]string{
		"an empty virtual_key_id":     `[{"virtual_key_id":"","tools_to_execute":["*"]}]`,
		"a duplicate virtual_key_id":  `[{"virtual_key_id":"vk-1","tools_to_execute":["*"]},{"virtual_key_id":"vk-1","tools_to_execute":["*"]}]`,
		"an invalid tools_to_execute": `[{"virtual_key_id":"vk-1","tools_to_execute":["*","x"]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"petstore_renamed","vk_configs":`+vkConfigs+`}`, existing.ID, false)
			require.Equal(t, fasthttp.StatusBadRequest, status, respBody)
			assert.Empty(t, mgr.updated, "the runtime client is not touched")
			assert.Equal(t, "petstore", existing.Name, "the live config keeps its name")
			stored, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), existing.ID)
			require.NoError(t, err)
			assert.Equal(t, "petstore", stored.Name, "the stored row keeps its name")
		})
	}
}

// TestAddMCPClient_OpenAPI_OperationServersNeedNoBaseURL: a spec whose every
// operation declares an absolute server is served without a base URL; for an
// unauthenticated caller each of those servers passes the public-target gate.
func TestAddMCPClient_OpenAPI_OperationServersNeedNoBaseURL(t *testing.T) {
	spec := func(server string) string {
		return `{"openapi":"3.0.0","info":{"title":"ops","version":"1"},"paths":{"/a":{"servers":[{"url":"` + server + `"}],"get":{"operationId":"getA","responses":{"200":{"description":"ok"}}}}}}`
	}
	h, mgr := newOpenAPITestHandler(t)
	body, _ := json.Marshal(map[string]any{
		"name": "opservers", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"getA"},
		"openapi_config":   map[string]any{"spec": spec("https://a.example.com/svc")},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)

	private, _ := json.Marshal(map[string]any{
		"name": "opservers_private", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"getA"},
		"openapi_config":   map[string]any{"spec": spec("http://127.0.0.1:9/svc")},
	})
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(private), "", true)
	assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
}

// TestAddMCPClient_OpenAPI_PerUserHeadersKeepsOtherSchemeCredentials: a
// per_user_headers openapi client may store a credential for a scheme callers
// do not supply, alongside its per-user headers.
func TestAddMCPClient_OpenAPI_PerUserHeadersKeepsOtherSchemeCredentials(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	body, _ := json.Marshal(map[string]any{
		"name": "petstore_mixed", "connection_type": "openapi", "auth_type": "per_user_headers",
		"per_user_header_keys": []string{"x-user-token"},
		"tools_to_execute":     []string{"*"},
		"openapi_config":       map[string]any{"spec": petstoreSpecJSON, "security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "k-admin"}}},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	assert.Contains(t, mgr.added[0].OpenAPIConfig.SecurityCredentials, "ApiKeyAuth")
}

// TestUpdateMCPClient_OpenAPI_PerUserHeaderCredentialConflict: an update that
// would leave a per_user_headers openapi client storing a credential for a
// header its callers supply is refused, whether it adds the credential or adds
// the header to per_user_header_keys; clearing the credentials with {} is
// accepted.
func TestUpdateMCPClient_OpenAPI_PerUserHeaderCredentialConflict(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	create := func(name string, keys []string, creds map[string]any) *schemas.MCPClientConfig {
		oc := map[string]any{"spec": petstoreSpecJSON}
		if creds != nil {
			oc["security_credentials"] = creds
		}
		body, _ := json.Marshal(map[string]any{
			"name": name, "connection_type": "openapi", "auth_type": "per_user_headers",
			"per_user_header_keys": keys, "tools_to_execute": []string{"*"}, "openapi_config": oc,
		})
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		client := mgr.added[len(mgr.added)-1]
		return client
	}
	stored := map[string]any{"ApiKeyAuth": map[string]string{"value": "k-admin"}}

	perUserAPIKey := create("petstore_per_user_key", []string{"x-api-key"}, nil)
	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"security_credentials":{"ApiKeyAuth":{"value":"k-admin"}}}}`, perUserAPIKey.ID, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "security_credentials.ApiKeyAuth cannot be stored")
	assert.Empty(t, mgr.updated, "a refused update does not reach the runtime")
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"security_credentials":{}}}`, perUserAPIKey.ID, false)
	assert.Equal(t, fasthttp.StatusOK, status, respBody)

	storedAPIKey := create("petstore_stored_key", []string{"x-user-token"}, stored)
	updatedBefore := len(mgr.updated)
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"per_user_header_keys":["x-user-token","x-api-key"]}`, storedAPIKey.ID, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "security_credentials.ApiKeyAuth cannot be stored")
	assert.Len(t, mgr.updated, updatedBefore, "a refused update does not reach the runtime")
}

// createPerUserHeadersOpenAPIClient registers an openapi client that collects
// a per-user header and returns its stored config.
func createPerUserHeadersOpenAPIClient(t *testing.T, h *MCPHandler, mgr *openAPIRecordingManager) *schemas.MCPClientConfig {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"name": "petstore_peruser", "connection_type": "openapi", "auth_type": "per_user_headers",
		"per_user_header_keys": []string{"x-user-token"},
		"tools_to_execute":     []string{"*"},
		"openapi_config":       map[string]any{"spec": petstoreSpecJSON},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, mgr.added, 1)
	return mgr.added[0]
}

// TestFlowSubmit_OpenAPIPerUserHeadersSavesWithoutMCPHandshake: an openapi
// client has no remote MCP server to verify against, so a user's header
// submission is saved once the required keys are present instead of failing
// the handshake for want of a connection URL.
func TestFlowSubmit_OpenAPIPerUserHeadersSavesWithoutMCPHandshake(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	h.store.MCPHeadersProvider = newTestHeadersProvider(t, h.store.ConfigStore, &mockLogger{})
	client := createPerUserHeadersOpenAPIClient(t, h, mgr)

	now := time.Now()
	flow := &configstoreTables.TableMCPPerUserHeaderFlow{
		ID: "flow-openapi-1", MCPClientID: client.ID, SessionID: "session-1", FlowMode: string(schemas.MCPAuthModeSession),
		Status: "pending", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, h.store.ConfigStore.CreateMCPPerUserHeaderFlow(context.Background(), flow))

	headersHandler, err := NewMCPPerUserHeadersHandler(mgr, h.store, nil)
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, headersHandler.flowSubmit, fasthttp.MethodPost, `{"headers":{"x-user-token":"abc"}}`, flow.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	cred, err := h.store.MCPHeadersProvider.GetCredentialByMode(context.Background(), schemas.MCPAuthModeSession, "session-1", client.ID)
	require.NoError(t, err)
	require.NotNil(t, cred)
	assert.Equal(t, "abc", cred.Headers["x-user-token"])
}

// TestFlowSubmit_ExpiredFlowIsGone: a header submission on a flow past its expiry answers 410 and
// saves no credential, so the user restarts from the API error link.
func TestFlowSubmit_ExpiredFlowIsGone(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	h.store.MCPHeadersProvider = newTestHeadersProvider(t, h.store.ConfigStore, &mockLogger{})
	client := createPerUserHeadersOpenAPIClient(t, h, mgr)

	expired := time.Now().Add(-time.Minute)
	flow := &configstoreTables.TableMCPPerUserHeaderFlow{
		ID: "flow-expired-1", MCPClientID: client.ID, SessionID: "session-1", FlowMode: string(schemas.MCPAuthModeSession),
		Status: "pending", ExpiresAt: expired, CreatedAt: expired.Add(-15 * time.Minute), UpdatedAt: expired,
	}
	require.NoError(t, h.store.ConfigStore.CreateMCPPerUserHeaderFlow(context.Background(), flow))

	headersHandler, err := NewMCPPerUserHeadersHandler(mgr, h.store, nil)
	require.NoError(t, err)
	status, respBody := doMCPRequest(t, headersHandler.flowSubmit, fasthttp.MethodPost, `{"headers":{"x-user-token":"abc"}}`, flow.ID, false)
	assert.Equal(t, fasthttp.StatusGone, status, respBody)
	assert.Contains(t, respBody, "Headers submission flow has expired; restart from the API error link")
	_, err = h.store.MCPHeadersProvider.GetCredentialByMode(context.Background(), schemas.MCPAuthModeSession, "session-1", client.ID)
	assert.ErrorContains(t, err, "credential not found", "nothing is saved for an expired flow")
}

// TestVerifyMCPClientHeaders_OpenAPIIsNotApplicable: admin header verification
// bootstraps tool discovery from a remote MCP server; an openapi client never
// needs it, and says so instead of failing with a connection-URL error.
func TestVerifyMCPClientHeaders_OpenAPIIsNotApplicable(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	client := createPerUserHeadersOpenAPIClient(t, h, mgr)
	status, respBody := doMCPRequest(t, h.verifyMCPClientHeaders, fasthttp.MethodPost, `{"user_headers":{"x-user-token":"abc"}}`, client.ID, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "openapi")
}

// TestPreviewOpenAPISpec_ClientNameMatchesCreateNaming: tool names are cut so
// "<client>-<tool>" fits 64 characters, so the preview must name tools with the
// client name create will use; otherwise a long operationId is cut differently
// and the selection the UI sends back is refused.
func TestPreviewOpenAPISpec_ClientNameMatchesCreateNaming(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	longID := strings.Repeat("listAllThePets", 5)[:60]
	spec := `{"openapi":"3.0.3","info":{"title":"Long","version":"1"},"servers":[{"url":"https://petstore.example.com/v1"}],"paths":{"/pets":{"get":{"operationId":"` + longID + `","responses":{"200":{"description":"ok"}}}}}}`
	body, _ := json.Marshal(map[string]any{"spec": spec, "client_name": "petstore"})
	status, respBody := doMCPRequest(t, h.previewOpenAPISpec, fasthttp.MethodPost, string(body), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	names := previewToolNames(decodePreview(t, respBody))
	require.Len(t, names, 1)
	assert.LessOrEqual(t, len("petstore")+1+len(names[0]), 64, "the previewed name fits next to the client prefix")

	h2, _ := newOpenAPITestHandler(t)
	create, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{names[0]},
		"openapi_config":   map[string]any{"spec": spec},
	})
	status, respBody = doMCPRequest(t, h2.addMCPClient, fasthttp.MethodPost, string(create), "", false)
	assert.Equal(t, fasthttp.StatusOK, status, "create accepts the previewed name: %s", respBody)
}

func TestGetMCPClientOpenAPISpec(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	libtest.MCPClients(t, h.store,
		&schemas.MCPClientConfig{ID: "oa-json", Name: "a", ConnectionType: schemas.MCPConnectionTypeOpenAPI, OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: petstoreSpecJSON}},
		&schemas.MCPClientConfig{ID: "oa-yaml", Name: "b", ConnectionType: schemas.MCPConnectionTypeOpenAPI, OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: petstoreSpecYAML}},
		&schemas.MCPClientConfig{ID: "oa-url", Name: "c", ConnectionType: schemas.MCPConnectionTypeOpenAPI, OpenAPIConfig: &schemas.MCPOpenAPIConfig{SpecURL: strPtr("https://x/openapi.json")}},
		&schemas.MCPClientConfig{ID: "http-1", Name: "d", ConnectionType: schemas.MCPConnectionTypeHTTP},
	)
	get := func(id string) (int, string, string) {
		var req fasthttp.Request
		req.Header.SetMethod(fasthttp.MethodGet)
		ctx := initCtx(&req)
		ctx.SetUserValue("id", id)
		h.getMCPClientOpenAPISpec(ctx)
		return ctx.Response.StatusCode(), string(ctx.Response.Header.ContentType()), string(ctx.Response.Body())
	}
	status, ct, body := get("oa-json")
	assert.Equal(t, fasthttp.StatusOK, status)
	assert.Contains(t, ct, "application/json")
	assert.JSONEq(t, petstoreSpecJSON, body)

	status, ct, body = get("oa-yaml")
	assert.Equal(t, fasthttp.StatusOK, status)
	assert.Contains(t, ct, "yaml")
	assert.Equal(t, petstoreSpecYAML, body)

	status, _, _ = get("oa-url")
	assert.Equal(t, fasthttp.StatusNotFound, status, "a spec_url-only client has no stored document")
	status, _, _ = get("http-1")
	assert.Equal(t, fasthttp.StatusNotFound, status)
	status, _, _ = get("missing")
	assert.Equal(t, fasthttp.StatusNotFound, status)
}

func TestMergeOpenAPIConfigUpdate(t *testing.T) {
	existing := &schemas.MCPOpenAPIConfig{
		Spec:    "spec-v1",
		SpecURL: strPtr("https://x/v1.json"),
		BaseURL: strPtr("https://api.example.com"),
		SecurityCredentials: map[string]schemas.MCPOpenAPICredential{
			"ApiKey": {Value: schemas.NewSecretVar("k-1")},
			"Basic":  {Username: schemas.NewSecretVar("u"), Password: schemas.NewSecretVar("p")},
		},
		IncludeDeprecated: true,
		MaxResponseBytes:  10,
	}

	kept := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{}, openAPIOptionFields{})
	assert.Equal(t, "spec-v1", kept.Spec, "omitted spec keeps the stored document")
	assert.Equal(t, existing.SecurityCredentials, kept.SecurityCredentials, "omitted credentials are kept")
	assert.Equal(t, "https://api.example.com", *kept.BaseURL)
	assert.True(t, kept.IncludeDeprecated, "an omitted include_deprecated keeps the stored value")
	assert.Equal(t, 10, kept.MaxResponseBytes, "an omitted max_response_bytes keeps the stored value")

	reset := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{}, openAPIOptionFields{includeDeprecated: true, maxResponseBytes: true})
	assert.False(t, reset.IncludeDeprecated, "an explicit false is written")
	assert.Zero(t, reset.MaxResponseBytes, "an explicit 0 is written")

	masked := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{
		Spec: "spec-v2",
		SecurityCredentials: map[string]schemas.MCPOpenAPICredential{
			"ApiKey": {Value: existing.SecurityCredentials["ApiKey"].Value.Redacted()},
			"Basic":  {Username: schemas.NewSecretVar("u2"), Password: schemas.NewSecretVar("")},
		},
	}, openAPIOptionFields{})
	assert.Equal(t, "spec-v2", masked.Spec)
	assert.Equal(t, "k-1", masked.SecurityCredentials["ApiKey"].Value.GetValue(), "masked value preserves the stored secret")
	assert.Equal(t, "u2", masked.SecurityCredentials["Basic"].Username.GetValue())
	assert.Equal(t, "p", masked.SecurityCredentials["Basic"].Password.GetValue(), "an empty value preserves the stored secret")
	assert.True(t, masked.IncludeDeprecated, "options the caller left out keep the stored value")

	dropped := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{SecurityCredentials: map[string]schemas.MCPOpenAPICredential{}}, openAPIOptionFields{})
	assert.Empty(t, dropped.SecurityCredentials, "an explicit empty map clears the credentials")

	newSource := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{SpecURL: strPtr("https://x/v2.json")}, openAPIOptionFields{})
	assert.Empty(t, newSource.Spec, "a new spec_url without an inline spec invalidates the stored document")
	assert.Equal(t, "https://x/v2.json", *newSource.SpecURL)

	cleared := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{BaseURL: strPtr("")}, openAPIOptionFields{})
	assert.Equal(t, "", *cleared.BaseURL, "an explicit empty base_url is passed through (prepare drops it to use the spec servers)")

	fresh := mergeOpenAPIConfigUpdate(nil, &schemas.MCPOpenAPIConfig{Spec: "s"}, openAPIOptionFields{})
	assert.Equal(t, "s", fresh.Spec)
}

func TestUnknownOpenAPITools(t *testing.T) {
	names := map[string]bool{"listPets": true, "createPet": true}
	assert.Empty(t, unknownOpenAPITools(schemas.WhiteList{"*"}, names))
	assert.Empty(t, unknownOpenAPITools(nil, names))
	assert.Equal(t, []string{"a", "zzz"}, unknownOpenAPITools(schemas.WhiteList{"zzz", "listPets", "a"}, names))
}

func TestOpenAPICredentialSecretReferences(t *testing.T) {
	env := secretVarFromJSON(t, `"env.BIFROST_TEST_UNSET_SECRET"`)
	plain := secretVarFromJSON(t, `"literal"`)
	refs := openAPICredentialSecretReferences(&schemas.MCPOpenAPIConfig{SecurityCredentials: map[string]schemas.MCPOpenAPICredential{
		"ApiKey": {Value: &env},
		"Basic":  {Username: &plain, Password: &env},
	}})
	assert.Equal(t, []string{"openapi_config.security_credentials.ApiKey.value", "openapi_config.security_credentials.Basic.password"}, refs)
	assert.Nil(t, openAPICredentialSecretReferences(nil))

	full := mcpClientSecretReferences(nil, nil, nil, nil, nil, nil, &schemas.MCPOpenAPIConfig{SecurityCredentials: map[string]schemas.MCPOpenAPICredential{"ApiKey": {Value: &env}}})
	assert.Equal(t, []string{"openapi_config.security_credentials.ApiKey.value"}, full)
}

func strPtr(s string) *string { return &s }

// TestGetMCPClients_OpenAPIConfigIsReturnedRedacted: the list carries an
// openapi client's openapi_config (options, metadata and masked credentials)
// so the edit sheet can show and round-trip it, without the document or the
// raw secrets.
func TestGetMCPClients_OpenAPIConfigIsReturnedRedacted(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	h.client = newVerificationRuntime(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none",
		"tools_to_execute": []string{"listPets"},
		"openapi_config": map[string]any{
			"spec":                 petstoreSpecJSON,
			"max_response_bytes":   2048,
			"security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "k-secret-123"}},
		},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)

	status, respBody = doMCPRequest(t, h.getMCPClients, fasthttp.MethodGet, "", "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	var list struct {
		Clients []MCPClientResponse `json:"clients"`
	}
	require.NoError(t, json.Unmarshal([]byte(respBody), &list), respBody)
	require.Len(t, list.Clients, 1)
	cfg := list.Clients[0].Config.OpenAPIConfig
	require.NotNil(t, cfg, "the list must carry openapi_config")
	assert.Equal(t, "Petstore", cfg.SpecTitle)
	assert.Equal(t, 3, cfg.OperationCount)
	assert.Equal(t, 2048, cfg.MaxResponseBytes)
	assert.Empty(t, cfg.Spec, "the document is left out of the list")
	require.Contains(t, cfg.SecurityCredentials, "ApiKeyAuth")
	assert.NotContains(t, respBody, "k-secret-123", "credentials are masked")
}

// TestAddMCPClient_OpenAPI_OperationServersAreTargetChecked: with dashboard
// auth bypassed, an operation's own server is checked like the top-level one
// whenever no base_url overrides it, since that is where its calls go.
func TestAddMCPClient_OpenAPI_OperationServersAreTargetChecked(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	mixed := `{"openapi":"3.0.3","info":{"title":"Mixed","version":"1"},"servers":[{"url":"https://8.8.8.8"}],"paths":{
"/a":{"get":{"operationId":"getA","responses":{"200":{"description":"ok"}}}},
"/b":{"servers":[{"url":"http://127.0.0.1:9"}],"get":{"operationId":"getB","responses":{"200":{"description":"ok"}}}}}}`
	body, _ := json.Marshal(map[string]any{
		"name": "mixed", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"getA"},
		"openapi_config": map[string]any{"spec": mixed},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", true)
	assert.Equal(t, fasthttp.StatusForbidden, status, respBody)

	// An explicit base_url overrides every operation server, so only it is checked.
	body, _ = json.Marshal(map[string]any{
		"name": "mixed_override", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"getA"},
		"openapi_config": map[string]any{"spec": mixed, "base_url": "https://8.8.8.8"},
	})
	status, respBody = doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", true)
	assert.Equal(t, fasthttp.StatusOK, status, respBody)
}

// TestUpdateMCPClient_OpenAPI_RenameRevalidatesToolNames: tool names are
// shortened to fit beside the client name, so a rename is checked against the
// tool names the new name produces.
func TestUpdateMCPClient_OpenAPI_RenameRevalidatesToolNames(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	longOp := strings.Repeat("a", 40)
	spec := `{"openapi":"3.0.3","info":{"title":"Long","version":"1"},"servers":[{"url":"https://api.example.com"}],"paths":{"/a":{"get":{"operationId":"` + longOp + `","responses":{"200":{"description":"ok"}}}},"/b":{"get":{"operationId":"short","responses":{"200":{"description":"ok"}}}}}}`
	createBody, _ := json.Marshal(map[string]any{
		"name": "p", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{longOp},
		"openapi_config": map[string]any{"spec": spec},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	id := mgr.added[0].ID

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"p_`+strings.Repeat("x", 30)+`"}`, id, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "no tool named "+longOp)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"`+strings.Repeat("n", 50)+`"}`, id, false)
	assert.Equal(t, fasthttp.StatusBadRequest, status, respBody)
	assert.Contains(t, respBody, "too long")

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"name":"q"}`, id, false)
	assert.Equal(t, fasthttp.StatusOK, status, respBody)
}

// TestUpdateMCPClient_OpenAPI_OmittedOptionsKeepStoredValues: changing one
// field of openapi_config leaves include_deprecated and max_response_bytes as
// stored; sending them explicitly (even false or 0) writes them.
func TestUpdateMCPClient_OpenAPI_OmittedOptionsKeepStoredValues(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"listPets"},
		"openapi_config": map[string]any{"spec": petstoreSpecJSON, "include_deprecated": true, "max_response_bytes": 10},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	id := mgr.added[0].ID

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"base_url":"https://other.example.com"}}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	got := mgr.updated[len(mgr.updated)-1].OpenAPIConfig
	assert.True(t, got.IncludeDeprecated)
	assert.Equal(t, 10, got.MaxResponseBytes)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"include_deprecated":false,"max_response_bytes":0}}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	got = mgr.updated[len(mgr.updated)-1].OpenAPIConfig
	assert.False(t, got.IncludeDeprecated)
	assert.Zero(t, got.MaxResponseBytes)
}

// TestUpdateMCPClient_OpenAPI_AuthBypassedDocumentChangeRequiresPublicTarget:
// an unauthenticated caller who changes where an OpenAPI client connects also
// turns on the public-target restriction, in the stored row and the runtime
// config, so a redirect or DNS change cannot later reach a private address.
// An authenticated edit leaves the flag as it was.
func TestUpdateMCPClient_OpenAPI_AuthBypassedDocumentChangeRequiresPublicTarget(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	createBody, _ := json.Marshal(map[string]any{
		"name": "petstore", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"listPets"},
		"openapi_config": map[string]any{"spec": petstoreSpecJSON},
	})
	status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	existing := mgr.added[0]
	require.False(t, existing.RequirePublicTarget)

	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"tools_to_execute":["listPets","createPet"]}`, existing.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.False(t, mgr.updated[len(mgr.updated)-1].RequirePublicTarget, "an authenticated edit leaves the flag alone")

	update, _ := json.Marshal(map[string]any{"openapi_config": map[string]any{"base_url": "https://8.8.8.8"}})
	status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, string(update), existing.ID, true)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.True(t, mgr.updated[len(mgr.updated)-1].RequirePublicTarget, "the runtime config gets the restriction")
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), existing.ID)
	require.NoError(t, err)
	assert.True(t, row.RequirePublicTarget, "the stored row gets the restriction")
}

// TestAddMCPClient_AuthBypassedCreateStoresRequirePublicTarget: a client registered by a caller
// who passed no credential check is stored with require_public_target set, and an admin's later
// edit cannot clear it; an admin's own create cannot set it.
func TestAddMCPClient_AuthBypassedCreateStoresRequirePublicTarget(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	ctx := context.Background()
	create := func(name string, authBypassed bool) string {
		body, _ := json.Marshal(map[string]any{
			"name": name, "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"listPets"},
			"require_public_target": true,
			"openapi_config":        map[string]any{"spec": petstoreSpecJSON, "base_url": "https://8.8.8.8"},
		})
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(body), "", authBypassed)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		return mgr.added[len(mgr.added)-1].ID
	}

	anon := create("petstore", true)
	assert.True(t, mgr.added[len(mgr.added)-1].RequirePublicTarget, "the runtime config gets the restriction")
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, anon)
	require.NoError(t, err)
	assert.True(t, row.RequirePublicTarget, "the stored row gets the restriction")

	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"require_public_target":false}`, anon, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	row, err = h.store.ConfigStore.GetMCPClientByID(ctx, anon)
	require.NoError(t, err)
	assert.True(t, row.RequirePublicTarget, "an admin edit does not clear it")

	admin := create("petstore_admin", false)
	row, err = h.store.ConfigStore.GetMCPClientByID(ctx, admin)
	require.NoError(t, err)
	assert.False(t, row.RequirePublicTarget, "an admin create cannot set it")
}

// TestUpdateMCPClient_OpenAPI_AuthBypassedRetargetCannotReuseStoredSecrets:
// with dashboard auth off, a caller who changes where an OpenAPI client
// connects must not inherit the secrets stored for the old target: stored
// security credentials, stored static headers, or a per-user-headers client's
// callers' tokens. Replacing the credentials, or an authenticated edit, is fine.
func TestUpdateMCPClient_OpenAPI_AuthBypassedRetargetCannotReuseStoredSecrets(t *testing.T) {
	retarget := `{"openapi_config":{"base_url":"https://8.8.8.8"}}`
	// A public literal server, so the unauthenticated re-check of the current
	// target needs no DNS.
	spec := strings.Replace(petstoreSpecJSON, "https://petstore.example.com/v1", "https://8.8.4.4/v1", 1)
	setup := func(t *testing.T, extra map[string]any) (*MCPHandler, string) {
		h, mgr := newOpenAPITestHandler(t)
		body := map[string]any{"name": "petstore", "connection_type": "openapi", "auth_type": "none", "tools_to_execute": []string{"listPets"},
			"openapi_config": map[string]any{"spec": spec, "security_credentials": map[string]any{"ApiKeyAuth": map[string]string{"value": "stored-secret"}}}}
		for k, v := range extra {
			body[k] = v
		}
		createBody, _ := json.Marshal(body)
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		return h, mgr.added[0].ID
	}

	t.Run("stored credentials", func(t *testing.T) {
		h, id := setup(t, nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, id, true)
		assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
	})
	t.Run("stored headers", func(t *testing.T) {
		h, id := setup(t, map[string]any{"auth_type": "headers", "headers": map[string]string{"X-Tenant-Key": "stored-header"},
			"openapi_config": map[string]any{"spec": spec}})
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, id, true)
		assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
	})
	t.Run("per-user headers", func(t *testing.T) {
		h, id := setup(t, map[string]any{"auth_type": "per_user_headers", "per_user_header_keys": []string{"X-User-Token"},
			"openapi_config": map[string]any{"spec": spec}})
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, id, true)
		assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
	})
	t.Run("aws_sigv4", func(t *testing.T) {
		// Created by an admin; nothing is stored but the identity it signs with.
		h, mgr := newOpenAPITestHandler(t)
		createBody, _ := json.Marshal(map[string]any{"name": "petstore", "connection_type": "openapi", "auth_type": "aws_sigv4", "tools_to_execute": []string{"listPets"},
			"aws_sigv4": map[string]any{"region": "us-east-1", "service": "execute-api"}, "openapi_config": map[string]any{"spec": spec}})
		status, respBody := doMCPRequest(t, h.addMCPClient, fasthttp.MethodPost, string(createBody), "", false)
		require.Equal(t, fasthttp.StatusOK, status, respBody)
		loadMCPClient(t, h, mgr.added[0].ID)
		status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, mgr.added[0].ID, true)
		assert.Equal(t, fasthttp.StatusForbidden, status, respBody)
		assert.Contains(t, respBody, "signed with Bifrost's own AWS identity")
		status, respBody = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, mgr.added[0].ID, false)
		assert.Equal(t, fasthttp.StatusOK, status, "an authenticated admin may retarget it: "+respBody)
	})
	t.Run("credentials replaced", func(t *testing.T) {
		h, id := setup(t, nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"base_url":"https://8.8.8.8","security_credentials":{}}}`, id, true)
		assert.Equal(t, fasthttp.StatusOK, status, respBody)
	})
	t.Run("authenticated", func(t *testing.T) {
		h, id := setup(t, nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, retarget, id, false)
		assert.Equal(t, fasthttp.StatusOK, status, respBody)
	})
	t.Run("no target change", func(t *testing.T) {
		h, id := setup(t, nil)
		status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"openapi_config":{"include_deprecated":true}}`, id, true)
		assert.Equal(t, fasthttp.StatusOK, status, respBody)
	})
}

// TestMergeOpenAPIConfigUpdate_MaskedSpecURLKeepsStored: a spec_url sent back
// in its masked read form (the edit sheet round-trips it) keeps the stored
// URL and its document, like a masked credential keeps the stored secret.
func TestMergeOpenAPIConfigUpdate_MaskedSpecURLKeepsStored(t *testing.T) {
	stored := "https://specs.example.com/petstore.json?token=abc123"
	existing := &schemas.MCPOpenAPIConfig{Spec: "stored document", SpecURL: &stored}
	masked := lib.RedactURLCredentials(stored)
	require.NotEqual(t, stored, masked)
	merged := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{SpecURL: &masked}, openAPIOptionFields{})
	assert.Equal(t, stored, *merged.SpecURL)
	assert.Equal(t, "stored document", merged.Spec, "the stored document is kept")
}

// TestMergeOpenAPIConfigUpdate_MaskedBaseURLKeepsStored: a base_url sent back
// in its masked read form keeps the stored URL; a real change is applied.
func TestMergeOpenAPIConfigUpdate_MaskedBaseURLKeepsStored(t *testing.T) {
	stored := "https://api.example.com/v1?api_key=secret-key"
	existing := &schemas.MCPOpenAPIConfig{Spec: "doc", BaseURL: &stored}
	masked := lib.RedactURLCredentials(stored)
	require.NotEqual(t, stored, masked)
	merged := mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{BaseURL: &masked}, openAPIOptionFields{})
	assert.Equal(t, stored, *merged.BaseURL)
	other := "https://other.example.com"
	merged = mergeOpenAPIConfigUpdate(existing, &schemas.MCPOpenAPIConfig{BaseURL: &other}, openAPIOptionFields{})
	assert.Equal(t, other, *merged.BaseURL)
}

// TestFetchOpenAPISpecForCallerDerivesFromRequestContext: the download's
// context is derived from the request's, so a server shutdown (which closes
// the RequestCtx's Done) cancels it, and it still carries the size-scaled
// deadline.
func TestFetchOpenAPISpecForCallerDerivesFromRequestContext(t *testing.T) {
	private := newAuthenticatedSpecClient
	t.Cleanup(func() { newAuthenticatedSpecClient = private })
	type markerKey struct{}
	var sawMarker any
	var deadline time.Duration
	newAuthenticatedSpecClient = func(timeout time.Duration) *http.Client {
		return &http.Client{Timeout: timeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sawMarker = r.Context().Value(markerKey{})
			if d, ok := r.Context().Deadline(); ok {
				deadline = time.Until(d)
			}
			return nil, errors.New("not dialed in tests")
		})}
	}
	ctx := initCtx(&fasthttp.Request{})
	ctx.SetUserValue(markerKey{}, "request")
	_, _, _, err := fetchOpenAPISpecForCaller(ctx, "https://1.1.1.1/openapi.json", 64<<20)
	require.Error(t, err)
	assert.Equal(t, "request", sawMarker, "the fetch context must be derived from the request context")
	assert.Greater(t, deadline, 15*time.Second, "the size-scaled deadline still applies")
	assert.LessOrEqual(t, deadline, 30*time.Second)
}

// validatingOpenAPIManager checks a client before a write as the runtime does: a configuration the
// runtime refuses to build is refused before anything is written.
type validatingOpenAPIManager struct {
	*openAPIRecordingManager
	checked []*schemas.MCPClientConfig
}

// VerifyMCPClient records the client it was asked to check and refuses a configuration the runtime
// would refuse to build.
func (m *validatingOpenAPIManager) VerifyMCPClient(_ context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	m.checked = append(m.checked, config)
	return nil, mcp.ValidateClientConfig(config)
}

// TestUpdateMCPClient_OpenAPI_EnableChecksTheStoredDocument checks that enabling a disabled OpenAPI
// client with a request that leaves openapi_config out checks the client with the document it
// stores, so the enable is accepted and the client runs enabled.
func TestUpdateMCPClient_OpenAPI_EnableChecksTheStoredDocument(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	storeMCPClient(t, h, &schemas.MCPClientConfig{
		ID: "client-petstore", Name: "petstore", ConnectionType: schemas.MCPConnectionTypeOpenAPI, AuthType: schemas.MCPAuthTypeNone,
		OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: petstoreSpecJSON}, ToolsToExecute: schemas.WhiteList{"listPets"}, Disabled: true,
	})
	validating := &validatingOpenAPIManager{openAPIRecordingManager: mgr}
	h.manager = withEvictions(validating, &evictionLog{})

	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"disabled":false}`, "client-petstore", false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	require.Len(t, validating.checked, 1, "the enable is checked before the write")
	require.NotNil(t, validating.checked[0].OpenAPIConfig, "with the document the client stores")
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), "client-petstore")
	require.NoError(t, err)
	assert.False(t, row.Disabled, "the client is enabled")
}
