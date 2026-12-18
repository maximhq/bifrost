package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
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
