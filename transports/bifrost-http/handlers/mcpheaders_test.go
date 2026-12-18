package handlers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestHeadersCredentialRevoke_DropsItsDiscovery revokes a caller's header
// credential and their discovery with it, on every node.
func TestHeadersCredentialRevoke_DropsItsDiscovery(t *testing.T) {
	cfg, store := newSignInConfig(t)
	client := headersNotesClient()
	createSignInClient(t, store, client, true)
	cred := &tables.TableMCPPerUserHeaderCredential{TargetKind: schemas.CredentialTargetMCPClient, TargetID: client.ID, AuthMode: "user", UserID: schemas.Ptr("alice"), Status: "active", HeadersJSON: `{"x-api-key":"k"}`}
	require.NoError(t, store.UpsertMCPPerUserHeaderCredential(context.Background(), cred))
	seedDiscovery(t, store, schemas.MCPAuthModeUser, "alice", client.ID)
	log := &evictionLog{}

	require.Equal(t, fasthttp.StatusNoContent, callRevoke(NewMCPPerUserHeadersHandler(&signInMCPManager{}, log, cfg, nil).revoke, cred.ID))

	assert.Nil(t, storedDiscovery(store, schemas.MCPAuthModeUser, "alice", client.ID))
	assert.Contains(t, log.logged(), "discovery user/alice/"+client.ID, "every node drops its cached copy")
}

// TestHeadersCredentialRevoke_LeavesOthersCredentialsToCallersTheServerAllows revokes a user's
// header credential: the user always may, anyone else only when the server lets them act on
// others' credentials. A refused revoke answers 403 and keeps the credential.
func TestHeadersCredentialRevoke_LeavesOthersCredentialsToCallersTheServerAllows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller string
		others bool
		want   int
	}{
		{"by its user, kept to their own", "alice", false, fasthttp.StatusNoContent},
		{"by another user, kept to their own", "bob", false, fasthttp.StatusForbidden},
		{"by another user, allowed others'", "bob", true, fasthttp.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store := newSignInConfig(t)
			client := headersNotesClient()
			createSignInClient(t, store, client, true)
			cred := &tables.TableMCPPerUserHeaderCredential{TargetKind: schemas.CredentialTargetMCPClient, TargetID: client.ID, AuthMode: "user", UserID: schemas.Ptr("alice"), Status: "active", HeadersJSON: `{"x-api-key":"k"}`}
			require.NoError(t, store.UpsertMCPPerUserHeaderCredential(context.Background(), cred))
			policy := credentialsPolicy{others: tc.others}

			status := callRevokeAs(NewMCPPerUserHeadersHandler(policy, &evictionLog{}, cfg, nil).revoke, cred.ID, tc.caller)

			require.Equal(t, tc.want, status)
			kept, err := store.GetMCPPerUserHeaderCredentialByID(context.Background(), cred.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want == fasthttp.StatusForbidden, kept != nil, "a refused revoke keeps the credential")
		})
	}
}

// TestFlowSubmit_AcceptsAKeyStoredWithMixedCase: a client whose key was stored
// as "Authorization" still accepts the value submitted for it, and saves it
// under the lowercase key the resolver reads.
func TestFlowSubmit_AcceptsAKeyStoredWithMixedCase(t *testing.T) {
	h, mgr := newOpenAPITestHandler(t)
	h.store.MCPHeadersProvider = mcp_headers.NewProvider(h.store.ConfigStore, &mockLogger{})
	client := createPerUserHeadersOpenAPIClient(t, h, mgr)
	require.NoError(t, h.store.ConfigStore.DB().Table("config_mcp_clients").Where("client_id = ?", client.ID).Update("per_user_header_keys_json", `["Authorization"]`).Error)

	now := time.Now()
	flow := &tables.TableMCPPerUserHeaderFlow{
		ID: "flow-mixed-case-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: client.ID, SessionID: "session-1", FlowMode: string(schemas.MCPAuthModeSession),
		Status: "pending", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, h.store.ConfigStore.CreateMCPPerUserHeaderFlow(context.Background(), flow))

	headersHandler := NewMCPPerUserHeadersHandler(mgr, nil, h.store, nil)
	status, respBody := doMCPRequest(t, headersHandler.flowDetail, fasthttp.MethodGet, "", flow.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	assert.Contains(t, respBody, `"required_header_keys":["authorization"]`)

	status, respBody = doMCPRequest(t, headersHandler.flowSubmit, fasthttp.MethodPut, `{"headers":{"Authorization":"Bearer abc"}}`, flow.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, respBody)
	cred, err := h.store.MCPHeadersProvider.GetCredentialByMode(context.Background(), schemas.MCPAuthModeSession, "session-1", schemas.MCPClientCredentialTarget(client.ID))
	require.NoError(t, err)
	require.NotNil(t, cred)
	assert.Equal(t, "Bearer abc", cred.Headers["authorization"])
}

// TestFlowSubmit_ServesARelaysFlow: the submission page serves a flow for a per_user_headers
// relay, naming the relay and the headers it declares, and stores the submitted values for the
// relay under the flow's identity, with no MCP verification. A flow whose relay is gone is not found.
func TestFlowSubmit_ServesARelaysFlow(t *testing.T) {
	cfg, store := newSignInConfig(t)
	cfg.MCPHeadersProvider = mcp_headers.NewProvider(store, &mockLogger{})
	ctx := context.Background()
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "crm", BaseURL: "https://crm.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"X-User-Key"}}}, ""))
	active := true
	require.NoError(t, store.DB().Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-relay-one"), IsActive: &active}).Error)
	now := time.Now()
	flow := &tables.TableMCPPerUserHeaderFlow{
		ID: "flow-relay-1", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", VirtualKeyID: schemas.Ptr("vk-1"), FlowMode: string(schemas.MCPAuthModeVK),
		Status: "pending", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, store.CreateMCPPerUserHeaderFlow(ctx, flow))
	h := NewMCPPerUserHeadersHandler(&signInMCPManager{}, &evictionLog{}, cfg, nil)

	status, body := doMCPRequest(t, h.flowDetail, fasthttp.MethodGet, "", flow.ID, false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	assert.Contains(t, body, `"required_header_keys":["x-user-key"]`)
	assert.Contains(t, body, `"relay":{"name":"crm"}`)
	assert.NotContains(t, body, `"mcp_client"`)

	status, body = doMCPRequest(t, h.flowSubmit, fasthttp.MethodPut, `{"headers":{"X-Other":"x"}}`, flow.ID, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, body)
	assert.Contains(t, body, "missing values for required keys: x-user-key")

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPut)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"headers":{"X-User-Key":"alice-key"}}`)
	submit := initCtx(&req)
	submit.SetUserValue("id", flow.ID)
	h.flowSubmit(submit)
	require.Equal(t, fasthttp.StatusOK, submit.Response.StatusCode(), string(submit.Response.Body()))
	changes, _ := submit.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	require.Len(t, changes, 1)
	assert.Equal(t, "mcp_header_credential.submitted", changes[0].EventName)
	assert.Equal(t, "crm", changes[0].TargetName)
	var after map[string]any
	require.NoError(t, json.Unmarshal(changes[0].After, &after))
	assert.Equal(t, map[string]any{"relay_name": "crm", "auth_mode": "vk", "virtual_key_id": "vk-1", "header_keys": []any{"x-user-key"}}, after,
		"the audit row names the relay and the header names, never a value")
	cred, err := cfg.MCPHeadersProvider.GetCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.RelayCredentialTarget("crm"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"x-user-key": "alice-key"}, cred.Headers)
	_, err = cfg.MCPHeadersProvider.GetCredentialByMode(ctx, schemas.MCPAuthModeVK, "vk-1", schemas.MCPClientCredentialTarget("crm"))
	assert.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound, "an MCP client with the relay's name holds nothing")

	orphan := &tables.TableMCPPerUserHeaderFlow{
		ID: "flow-relay-2", TargetKind: schemas.CredentialTargetRelay, TargetID: "gone", VirtualKeyID: schemas.Ptr("vk-1"), FlowMode: string(schemas.MCPAuthModeVK),
		Status: "pending", ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, store.CreateMCPPerUserHeaderFlow(ctx, orphan))
	status, body = doMCPRequest(t, h.flowDetail, fasthttp.MethodGet, "", orphan.ID, false)
	assert.Equal(t, fasthttp.StatusNotFound, status, body)
}
