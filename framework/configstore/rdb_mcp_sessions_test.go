package configstore

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// setupMCPSessionsTestStore extends setupRDBTestStore with the two
// per-user-headers tables. The shared setup intentionally leaves these
// off to keep unrelated tests fast.
func setupMCPSessionsTestStore(t *testing.T) *RDBConfigStore {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(
		&tables.TableMCPPerUserHeaderCredential{},
		&tables.TableMCPPerUserHeaderFlow{},
	))
	return store
}

// seedMCPSessionsFixture creates one MCP client, one VK, and one row in
// each of the four sessions tables — wired together so search/filter
// tests have a meaningful joined dataset.
func seedMCPSessionsFixture(t *testing.T, store *RDBConfigStore) {
	t.Helper()
	ctx := context.Background()
	// MCP client
	mcp := &tables.TableMCPClient{
		ClientID:       "github-prod",
		Name:           "GitHub (Prod)",
		ConnectionType: "stdio",
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(mcp).Error)

	// Virtual key
	vk := &tables.TableVirtualKey{
		ID:    "vk-alpha",
		Name:  "Alpha VK",
		Value: *schemas.NewSecretVar("sk-bf-alpha"),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(vk).Error)

	// OAuth token rows — one active vk-mode, one orphaned user-mode, one needs_reauth session-mode
	vkID := "vk-alpha"
	uid := "user-42"
	tok1 := &tables.TableMCPOauthToken{
		ID: "tok-active", MCPClientID: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	tok2 := &tables.TableMCPOauthToken{
		ID: "tok-orphan", MCPClientID: "github-prod", UserID: &uid, AuthMode: "user",
		Status: "orphaned", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	tok3 := &tables.TableMCPOauthToken{
		ID: "tok-reauth", MCPClientID: "github-prod", SessionID: "sess-xyz", AuthMode: "session",
		Status: "needs_reauth", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(tok1).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(tok2).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(tok3).Error)

	// Pending OAuth flow
	sess := &tables.TableMCPOauthFlow{
		ID: "sess-pending", State: "state-sess-pending", MCPClientID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "user", Status: "pending", UserID: &uid,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(sess).Error)

	// Header credential
	cred := &tables.TableMCPPerUserHeaderCredential{
		ID: "cred-1", MCPClientID: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", HeadersJSON: "{}",
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(cred).Error)

	// Pending header flow
	hf := &tables.TableMCPPerUserHeaderFlow{
		ID: "hf-1", MCPClientID: "github-prod", FlowMode: "user", Status: "pending",
		UserID: &uid, ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(hf).Error)

	seedAgentOauthRows(t, store, uid, vkID)
}

// seedAgentOauthRows adds an active agent credential for the user and for the
// VK, and a pending agent sign-in for the user, so every MCP sessions query
// runs with agent rows present and must leave them out.
func seedAgentOauthRows(t *testing.T, store *RDBConfigStore, userID, vkID string) {
	t.Helper()
	db := store.DB()
	require.NoError(t, db.Create(&tables.TableMCPOauthToken{
		ID: "agent-tok-user", UpstreamKind: schemas.UpstreamKindAgent, AgentName: "github-prod", UserID: &userID, AuthMode: "user",
		Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "agent:github-prod",
	}).Error)
	require.NoError(t, db.Create(&tables.TableMCPOauthToken{
		ID: "agent-tok-vk", UpstreamKind: schemas.UpstreamKindAgent, AgentName: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "agent:github-prod",
	}).Error)
	require.NoError(t, db.Create(&tables.TableMCPOauthFlow{
		ID: "agent-flow-user", State: "state-agent-flow-user", UpstreamKind: schemas.UpstreamKindAgent, AgentName: "github-prod",
		OauthConfigID: "agent:github-prod", FlowMode: "user", Status: "pending", UserID: &userID, ExpiresAt: time.Now().Add(time.Hour),
	}).Error)
	vkFlowOwner := vkID
	require.NoError(t, db.Create(&tables.TableMCPOauthFlow{
		ID: "agent-flow-vk", State: "state-agent-flow-vk", UpstreamKind: schemas.UpstreamKindAgent, AgentName: "github-prod",
		OauthConfigID: "agent:github-prod", FlowMode: "vk", Status: "pending", VirtualKeyID: &vkFlowOwner, ExpiresAt: time.Now().Add(time.Hour),
	}).Error)
}

// TestMCPScansLeaveAgentOauthRowsAlone pins that the reconciles a VK or MCP
// client change runs never orphan or delete an agent credential or sign-in:
// those follow the agent's grants, not the VK's MCP allowlist. The agent is
// named like the MCP client to show the kind, not the name, keeps them apart.
func TestMCPScansLeaveAgentOauthRowsAlone(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()

	require.NoError(t, store.ReconcileOauthAfterVKChange(ctx, "vk-alpha"))
	require.NoError(t, store.ReconcileOauthAfterMCPChange(ctx, "github-prod"))

	mcpVK, err := store.GetOauthTokenByID(ctx, "tok-active")
	require.NoError(t, err)
	require.Equal(t, "orphaned", mcpVK.Status, "the VK grants no MCP client, so its MCP credential is orphaned")
	for _, id := range []string{"agent-tok-user", "agent-tok-vk"} {
		tok, err := store.GetOauthTokenByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "active", tok.Status, id)
	}
	for _, id := range []string{"agent-flow-user", "agent-flow-vk"} {
		flow, err := store.GetOauthUserSessionByID(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, flow, id)
	}

	// The background refresh worker serves MCP credentials only: agent
	// credentials refresh when a call needs them. tok-active is linked to its
	// MCP client by client ID, which the worker's query accepts.
	past := time.Now().Add(-time.Minute)
	require.NoError(t, store.DB().Model(&tables.TableMCPOauthToken{}).Where("1 = 1").Update("expires_at", past).Error)
	require.NoError(t, store.DB().Model(&tables.TableMCPOauthToken{}).Where("id = ?", "tok-active").Updates(map[string]any{"status": "active", "oauth_config_id": ""}).Error)
	expiring, err := store.GetExpiringOauthTokens(ctx, time.Now(), []string{"user", "vk"})
	require.NoError(t, err)
	ids := make([]string, 0, len(expiring))
	for _, tok := range expiring {
		ids = append(ids, tok.ID)
	}
	require.Equal(t, []string{"tok-active"}, ids)
}

// TestOauthBindingLookupsAreScopedByUpstream pins that an MCP client and an
// agent with the same ID never resolve to each other's token or flow, and that
// CreateOauthToken upserts each binding's own row.
func TestOauthBindingLookupsAreScopedByUpstream(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	uid := "user-42"
	mcpRef, agentRef := schemas.MCPClientRef("github-prod"), schemas.AgentRef("github-prod")

	tok, err := store.GetOauthUserTokenByMode(ctx, schemas.MCPAuthModeUser, uid, agentRef)
	require.NoError(t, err)
	require.Equal(t, "agent-tok-user", tok.ID)
	tok, err = store.GetOauthUserTokenByMode(ctx, schemas.MCPAuthModeUser, uid, mcpRef)
	require.NoError(t, err)
	require.Nil(t, tok, "the user's MCP credential is orphaned, and the agent's must not stand in for it")

	flow, err := store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, agentRef)
	require.NoError(t, err)
	require.Equal(t, "agent-flow-user", flow.ID)
	flow, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, mcpRef)
	require.NoError(t, err)
	require.Equal(t, "sess-pending", flow.ID)

	require.NoError(t, store.CreateOauthToken(ctx, &tables.TableMCPOauthToken{
		UpstreamKind: schemas.UpstreamKindAgent, AgentName: "github-prod", UserID: &uid, AuthMode: "user",
		Status: "active", AccessToken: "fresh", TokenType: "Bearer", OauthConfigID: "agent:github-prod",
	}))
	tok, err = store.GetOauthUserTokenByMode(ctx, schemas.MCPAuthModeUser, uid, agentRef)
	require.NoError(t, err)
	require.Equal(t, "agent-tok-user", tok.ID, "the agent credential is replaced in place")
	require.Equal(t, "fresh", tok.AccessToken)
	mcpUser, err := store.GetOauthTokenByID(ctx, "tok-orphan")
	require.NoError(t, err)
	require.Equal(t, "x", mcpUser.AccessToken, "the MCP credential is untouched")

	require.NoError(t, store.DeleteOauthUserSessionsByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, agentRef))
	gone, err := store.GetOauthUserSessionByID(ctx, "agent-flow-user")
	require.NoError(t, err)
	require.Nil(t, gone)
	kept, err := store.GetOauthUserSessionByID(ctx, "sess-pending")
	require.NoError(t, err)
	require.NotNil(t, kept)
}

// TestDeleteOauthUserTokenDeletesItsOwnersSignIns pins that deleting a
// credential deletes its owner's sign-ins at the same upstream with it, and
// no other sign-in.
func TestDeleteOauthUserTokenDeletesItsOwnersSignIns(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()

	loaded, err := store.GetOauthUserTokenByID(ctx, "agent-tok-user")
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.NoError(t, store.DeleteOauthUserToken(ctx, loaded))
	tok, err := store.GetOauthUserTokenByID(ctx, "agent-tok-user")
	require.NoError(t, err)
	require.Nil(t, tok)
	gone, err := store.GetOauthUserSessionByID(ctx, "agent-flow-user")
	require.NoError(t, err)
	require.Nil(t, gone, "the owner's sign-in at the agent goes with the credential")
	kept, err := store.GetOauthUserSessionByID(ctx, "sess-pending")
	require.NoError(t, err)
	require.NotNil(t, kept, "the same user's sign-in at the MCP client stays")

	// A sign-in started after the credential was already deleted still goes with a revoke of it.
	uid := *loaded.UserID
	require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "agent-flow-after", State: "state-after", UpstreamKind: schemas.UpstreamKindAgent, AgentName: loaded.AgentName,
		OauthConfigID: "cfg", FlowMode: "user", UserID: &uid, Status: "pending", ExpiresAt: time.Now().Add(time.Minute),
	}))
	require.NoError(t, store.DeleteOauthUserToken(ctx, loaded))
	after, err := store.GetOauthUserSessionByID(ctx, "agent-flow-after")
	require.NoError(t, err)
	require.Nil(t, after, "the owner's sign-in goes even when the credential is already gone")
	kept, err = store.GetOauthUserSessionByID(ctx, "sess-pending")
	require.NoError(t, err)
	require.NotNil(t, kept, "the same user's sign-in at the MCP client still stays")
}

// TestOauthRowsNormalizeUpstreamKind pins the BeforeSave rule: a row written
// without a kind is an MCP row, and a row whose columns contradict its kind is
// refused.
func TestOauthRowsNormalizeUpstreamKind(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	ctx := context.Background()
	uid := "user-1"

	mcpTok := &tables.TableMCPOauthToken{ID: "mcp-tok", MCPClientID: "mcp-1", UserID: &uid, AuthMode: "user", Status: "active", AccessToken: "x", OauthConfigID: "cfg"}
	require.NoError(t, store.CreateOauthToken(ctx, mcpTok))
	require.Equal(t, schemas.UpstreamKindMCPClient, mcpTok.UpstreamKind)
	stored, err := store.GetOauthTokenByID(ctx, mcpTok.ID)
	require.NoError(t, err)
	require.Equal(t, schemas.UpstreamKindMCPClient, stored.UpstreamKind)
	require.NoError(t, store.CreateOauthToken(ctx, &tables.TableMCPOauthToken{ID: "mcp-tok-2", MCPClientID: "mcp-1", UserID: &uid, AuthMode: "user", Status: "active", AccessToken: "y", OauthConfigID: "cfg"}),
		"an MCP upsert built without a kind replaces the MCP row")
	replaced, err := store.GetOauthTokenByID(ctx, "mcp-tok")
	require.NoError(t, err)
	require.Equal(t, "y", replaced.AccessToken)

	for name, tok := range map[string]*tables.TableMCPOauthToken{
		"agent naming an MCP client": {UpstreamKind: schemas.UpstreamKindAgent, AgentName: "a", MCPClientID: "mcp-1", UserID: &uid, AuthMode: "user", AccessToken: "x"},
		"agent without a name":       {UpstreamKind: schemas.UpstreamKindAgent, UserID: &uid, AuthMode: "user", AccessToken: "x"},
		"MCP row naming an agent":    {MCPClientID: "mcp-2", AgentName: "a", UserID: &uid, AuthMode: "user", AccessToken: "x"},
		"unknown kind":               {UpstreamKind: "tool", MCPClientID: "mcp-3", UserID: &uid, AuthMode: "user", AccessToken: "x"},
	} {
		require.ErrorContains(t, store.CreateOauthToken(ctx, tok), "invalid oauth token row", name)
	}
	require.ErrorContains(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "f", State: "s", UpstreamKind: schemas.UpstreamKindAgent, OauthConfigID: "cfg", FlowMode: "user", UserID: &uid, ExpiresAt: time.Now(),
	}), "invalid oauth flow row", "an agent sign-in names its agent")
}

func TestListOauthUserTokens_NoFilters(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 3)
}

func TestListOauthUserTokens_FilterByStatus(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Statuses: []string{"orphaned", "needs_reauth"},
	})
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, r := range got {
		require.NotEqual(t, "active", r.Status)
	}
}

func TestListOauthUserTokens_FilterByAuthMode(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		AuthModes: []string{"vk"},
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "tok-active", got[0].ID)
}

func TestListOauthUserTokens_FilterByMCPClient(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		MCPClientIDs: []string{"github-prod"},
	})
	require.NoError(t, err)
	require.Len(t, got, 3)
	got, err = store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		MCPClientIDs: []string{"slack-dev"},
	})
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestListOauthUserTokens_SearchMatchesMCPClientName(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Search: "GitHub",
	})
	require.NoError(t, err)
	require.Len(t, got, 3, "all three tokens have github mcp client; search by name should match all")
}

func TestListOauthUserTokens_SearchMatchesVKName(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Search: "Alpha VK",
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "tok-active", got[0].ID, "only vk-mode token has a virtual_key_id; vk-name search should match only it")
}

func TestListOauthUserTokens_SearchMatchesUserID(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Search: "user-42",
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "tok-orphan", got[0].ID)
}

func TestListOauthUserTokens_MatchedUserIDsBroadensSearch(t *testing.T) {
	// Search string "Alice" doesn't match any column on the row, but
	// MatchedUserIDs surfaces tok-orphan because its user_id ("user-42")
	// is in the supplied set — mirrors the caller-resolved-from-directory
	// case.
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Search:         "Alice",
		MatchedUserIDs: []string{"user-42"},
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "tok-orphan", got[0].ID)
}

func TestListOauthUserTokens_MatchedUserIDsIgnoredWhenSearchEmpty(t *testing.T) {
	// Empty Search means the search WHERE branch never runs, so
	// MatchedUserIDs has no effect — the filter returns all rows.
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		MatchedUserIDs: []string{"user-42"},
	})
	require.NoError(t, err)
	require.Len(t, got, 3) // all seeded tokens
}

func TestListOauthUserTokens_SearchMatchesSessionID(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		Search: "sess-xyz",
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "tok-reauth", got[0].ID)
}

func TestListOauthUserTokens_PreloadsMCPClientAndVK(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{
		AuthModes: []string{"vk"},
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].MCPClient, "MCPClient preload should populate")
	require.Equal(t, "GitHub (Prod)", got[0].MCPClient.Name)
	require.NotNil(t, got[0].VirtualKey, "VirtualKey preload should populate")
	require.Equal(t, "Alpha VK", got[0].VirtualKey.Name)
}

func TestListPendingOauthUserSessions_OnlyReturnsPending(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListPendingOauthUserSessions(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "sess-pending", got[0].ID)
}

func TestListPendingOauthUserSessions_FlowModeFilter(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListPendingOauthUserSessions(context.Background(), MCPSessionsFilterParams{
		AuthModes: []string{"vk"},
	})
	require.NoError(t, err)
	require.Empty(t, got, "fixture's only session is user-mode; vk filter should match none")
}

func TestGetOauthUserSessionByID_ExcludesAdminMode(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)

	// The fixture's own user-mode flow is still reachable by ID.
	got, err := store.GetOauthUserSessionByID(context.Background(), "sess-pending")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "sess-pending", got.ID)

	// An admin-mode flow (the shared client's or a bootstrap-test's one-time
	// setup flow) must never be reachable through this per-user-facing
	// lookup, even by exact ID — this is the same auth_mode discipline
	// GetOauthUserTokenByID already applies on the token side.
	adminFlow := &tables.TableMCPOauthFlow{
		ID: "sess-admin", State: "state-sess-admin", MCPClientID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(context.Background()).Create(adminFlow).Error)

	got, err = store.GetOauthUserSessionByID(context.Background(), "sess-admin")
	require.NoError(t, err)
	require.Nil(t, got, "admin-mode flow must not be returned by a per-user-facing ID lookup")
}

// A binding holds a second flow row once a start finds its row claimed by a
// callback in flight; the lookup then returns the pending row, and among
// pending rows the newest.
func TestGetOauthUserSessionByModeIdentityAndUpstream_PrefersThePendingRow(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPClient{ClientID: "mcp-1", Name: "MCP One", EndpointSlug: "mcp-1", ConnectionType: "stdio"}).Error)
	uid := "user-1"
	now := time.Now()
	flow := func(id, status string, createdAt time.Time) *tables.TableMCPOauthFlow {
		return &tables.TableMCPOauthFlow{
			ID: id, State: "state-" + id, MCPClientID: "mcp-1", OauthConfigID: "cfg-1", FlowMode: "user", Status: status,
			UserID: &uid, ExpiresAt: now.Add(time.Hour), CreatedAt: createdAt,
		}
	}
	lookup := func() string {
		t.Helper()
		got, err := store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientRef("mcp-1"))
		require.NoError(t, err)
		require.NotNil(t, got)
		return got.ID
	}

	require.NoError(t, store.DB().WithContext(ctx).Create(flow("flow-a-claiming", "claiming", now)).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(flow("flow-b-pending", "pending", now.Add(-time.Minute))).Error)
	require.Equal(t, "flow-b-pending", lookup(), "the pending row, not the newer claimed one")

	require.NoError(t, store.DB().WithContext(ctx).Create(flow("flow-c-pending", "pending", now.Add(time.Minute))).Error)
	require.Equal(t, "flow-c-pending", lookup(), "the newest pending row")
}

// TestGetOauthUserSessionByModeIdentityAndUpstream_AdminMode covers the
// admin branch added alongside MCPAuthModeAdmin: unlike the per-identity
// modes, an admin-mode flow has no identity column at all, so the lookup is
// scoped by (flow_mode='admin', mcp_client_id) alone. It also pins that the
// pre-existing per-identity modes (user/vk/session) keep their original
// behavior — still rejecting an empty identity, still resolving their own
// rows by identity.
func TestGetOauthUserSessionByModeIdentityAndUpstream_AdminMode(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	ctx := context.Background()

	client1 := &tables.TableMCPClient{ClientID: "mcp-1", Name: "MCP One", EndpointSlug: "mcp-1", ConnectionType: "stdio"}
	client2 := &tables.TableMCPClient{ClientID: "mcp-2", Name: "MCP Two", EndpointSlug: "mcp-2", ConnectionType: "stdio"}
	client3 := &tables.TableMCPClient{ClientID: "mcp-3", Name: "MCP Three", EndpointSlug: "mcp-3", ConnectionType: "stdio"}
	require.NoError(t, store.DB().WithContext(ctx).Create(client1).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(client2).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(client3).Error)

	uid := "user-1"
	vkID := "vk-1"
	adminFlow1 := &tables.TableMCPOauthFlow{
		ID: "flow-admin-1", State: "state-flow-admin-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	adminFlow2 := &tables.TableMCPOauthFlow{
		ID: "flow-admin-2", State: "state-flow-admin-2", MCPClientID: "mcp-2", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	userFlow := &tables.TableMCPOauthFlow{
		ID: "flow-user-1", State: "state-flow-user-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "user", Status: "pending", UserID: &uid, ExpiresAt: time.Now().Add(time.Hour),
	}
	vkFlow := &tables.TableMCPOauthFlow{
		ID: "flow-vk-1", State: "state-flow-vk-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "vk", Status: "pending", VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}
	sessionFlow := &tables.TableMCPOauthFlow{
		ID: "flow-session-1", State: "state-flow-session-1", MCPClientID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "session", Status: "pending", SessionID: "sess-tok-1", ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(adminFlow1).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(adminFlow2).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(userFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(vkFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(sessionFlow).Error)

	// Admin mode is found with an empty identity — admin rows have none.
	got, err := store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-admin-1", got.ID)

	// A different mcp_client_id's admin row is a distinct binding — resolves
	// to its own row, not mcp-1's.
	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientRef("mcp-2"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-admin-2", got.ID)

	// A client with no admin row of its own must not fall through to another
	// client's admin row.
	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientRef("mcp-3"))
	require.NoError(t, err)
	require.Nil(t, got)

	// Per-identity modes still require a non-empty identity (unaffected by
	// the admin branch's identity-optional carve-out).
	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, "", schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "user mode must still require non-empty identity")

	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeVK, "", schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "vk mode must still require non-empty identity")

	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeSession, "", schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "session mode must still require non-empty identity")

	// Per-identity modes still resolve their own rows correctly by identity.
	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-user-1", got.ID)

	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeVK, vkID, schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-vk-1", got.ID)

	got, err = store.GetOauthUserSessionByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeSession, "sess-tok-1", schemas.MCPClientRef("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-session-1", got.ID)
}

// TestGetOauthFlowByID covers GetOauthUserSessionByID's admin-mode
// counterpart, pinning the security boundary it exists for: a
// caller-supplied ID must only ever resolve a flow_mode='admin' row through
// this method, never a per-identity row, even when the ID is an exact match.
func TestGetOauthFlowByID(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()

	adminFlow := &tables.TableMCPOauthFlow{
		ID: "flow-admin-x", State: "state-flow-admin-x", MCPClientID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	vkID := "vk-alpha"
	vkFlow := &tables.TableMCPOauthFlow{
		ID: "flow-vk-x", State: "state-flow-vk-x", MCPClientID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "vk", Status: "pending", VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}
	sessionFlow := &tables.TableMCPOauthFlow{
		ID: "flow-session-x", State: "state-flow-session-x", MCPClientID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "session", Status: "pending", SessionID: "sess-tok-x", ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(adminFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(vkFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(sessionFlow).Error)

	// Finds a flow_mode='admin' row by ID.
	got, err := store.GetOauthFlowByID(ctx, "flow-admin-x")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-admin-x", got.ID)

	// Returns nil for flow_mode='user'/'vk'/'session' rows even with the
	// correct ID — the security boundary this whole method exists for.
	for _, id := range []string{"sess-pending" /* user-mode, from the shared fixture */, "flow-vk-x", "flow-session-x"} {
		got, err := store.GetOauthFlowByID(ctx, id)
		require.NoError(t, err)
		require.Nil(t, got, "non-admin flow %q must not be returned by the admin-only ID lookup", id)
	}

	// Nonexistent ID.
	got, err = store.GetOauthFlowByID(ctx, "does-not-exist")
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestListMCPPerUserHeaderCredentials_NoFilters(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListMCPPerUserHeaderCredentials(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "cred-1", got[0].ID)
}

// TestListMCPPerUserHeaderCredentials_ExcludesAdminMode pins that the
// retained admin discovery credential (auth_mode='admin') never leaks into
// the per-identity sessions list, mirroring ListOauthUserTokens'
// auth_mode='shared' exclusion on the token table.
func TestListMCPPerUserHeaderCredentials_ExcludesAdminMode(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	require.NoError(t, store.DB().Create(&tables.TableMCPPerUserHeaderCredential{
		ID: "cred-admin", MCPClientID: "github-prod", AuthMode: "admin",
		Status: "active", HeadersJSON: "{}",
	}).Error)

	got, err := store.ListMCPPerUserHeaderCredentials(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "cred-1", got[0].ID, "only the per-identity row must be listed; the admin row must be excluded")
}

func TestListPendingMCPPerUserHeaderFlows_NoFilters(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListPendingMCPPerUserHeaderFlows(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "hf-1", got[0].ID)
}

// TestCompleteOauthUserSession stores a sign-in's token only in the write that
// consumes its claimed flow row: once the row is gone (a revoke deleted it
// during the code exchange) or was never claimed, nothing is stored.
func TestCompleteOauthUserSession(t *testing.T) {
	ctx := context.Background()
	uid := "user-42"
	newToken := func() *tables.TableMCPOauthToken {
		return &tables.TableMCPOauthToken{ID: "tok-new", MCPClientID: "github-prod", UserID: &uid, AuthMode: "user", Status: "active", AccessToken: "fresh", TokenType: "Bearer", OauthConfigID: "cfg-1"}
	}
	storedToken := func(t *testing.T, store *RDBConfigStore) tables.TableMCPOauthToken {
		t.Helper()
		var row tables.TableMCPOauthToken
		require.NoError(t, store.DB().Where("auth_mode = ? AND user_id = ? AND mcp_client_id = ?", "user", uid, "github-prod").First(&row).Error)
		return row
	}

	t.Run("claimed flow", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)
		flow, err := store.ClaimOauthUserSessionByState(ctx, "state-sess-pending")
		require.NoError(t, err)
		require.NotNil(t, flow)

		require.NoError(t, store.CompleteOauthUserSession(ctx, flow.ID, newToken()))

		row := storedToken(t, store)
		require.Equal(t, "active", row.Status)
		require.Equal(t, "fresh", row.AccessToken)
		var flows int64
		require.NoError(t, store.DB().Model(&tables.TableMCPOauthFlow{}).Where("id = ?", flow.ID).Count(&flows).Error)
		require.Zero(t, flows, "the flow row is consumed by the same write")
	})

	t.Run("flow deleted by a revoke during the exchange", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)
		flow, err := store.ClaimOauthUserSessionByState(ctx, "state-sess-pending")
		require.NoError(t, err)
		require.NoError(t, store.DeleteOauthUserSessionsByModeIdentityAndUpstream(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientRef("github-prod")))

		require.ErrorIs(t, store.CompleteOauthUserSession(ctx, flow.ID, newToken()), ErrNotFound)
		require.Equal(t, "orphaned", storedToken(t, store).Status, "the existing row is left as it was")
	})

	t.Run("flow never claimed", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)

		require.ErrorIs(t, store.CompleteOauthUserSession(ctx, "sess-pending", newToken()), ErrNotFound)
		require.Equal(t, "orphaned", storedToken(t, store).Status)
	})
}

// TestCompleteMCPPerUserHeaderFlow stores submitted headers only in the write
// that consumes the submission flow row: a flow a revoke deleted stores
// nothing, and of two submits of one flow only the first stores its values.
func TestCompleteMCPPerUserHeaderFlow(t *testing.T) {
	ctx := context.Background()
	uid := "user-42"
	cred := func(headers string) *tables.TableMCPPerUserHeaderCredential {
		return &tables.TableMCPPerUserHeaderCredential{MCPClientID: "github-prod", UserID: &uid, AuthMode: "user", Status: "active", HeadersJSON: headers}
	}

	t.Run("pending flow, then a second submit of it", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)

		require.NoError(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"first"}`)))
		require.ErrorIs(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"second"}`)), ErrNotFound)

		got, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeUser, uid, "github-prod")
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, `{"x-api-key":"first"}`, got.HeadersJSON)
	})

	t.Run("flow deleted by a revoke during verification", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)
		require.NoError(t, store.DeleteMCPPerUserHeaderFlowsByModeIdentityAndMCPClient(ctx, schemas.MCPAuthModeUser, uid, "github-prod"))

		require.ErrorIs(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"first"}`)), ErrNotFound)

		got, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeUser, uid, "github-prod")
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

// TestRenewOAuthFlowAttemptWritesOnlyAPendingAttempt pins that a renewal
// writes the attempt's fields, its verifier encrypted as a save encrypts it,
// keeps the browser binding, and applies only while the flow is pending with
// the state it was read with.
func TestRenewOAuthFlowAttemptWritesOnlyAPendingAttempt(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	bound, err := store.RecordOAuthFlowBrowserBinding(ctx, "sess-pending", "state-sess-pending", "browser-1")
	require.NoError(t, err)
	require.True(t, bound)
	attempt := &tables.TableMCPOauthFlow{OauthConfigID: "cfg-1", State: "state-renewed", RedirectURI: "https://gw.example/api/oauth/callback", CodeVerifier: "verifier-renewed", ExpiresAt: time.Now().Add(time.Hour)}

	stale, err := store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-other", attempt)
	require.NoError(t, err)
	require.False(t, stale, "a flow renewed meanwhile is not renewed again")

	renewed, err := store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt)
	require.NoError(t, err)
	require.True(t, renewed)
	flow, err := store.GetOauthUserSessionByID(ctx, "sess-pending")
	require.NoError(t, err)
	require.Equal(t, "state-renewed", flow.State)
	require.Equal(t, "verifier-renewed", flow.CodeVerifier)
	require.Equal(t, "browser-1", flow.BrowserBindingHash)
	var stored string
	require.NoError(t, store.DB().Model(&tables.TableMCPOauthFlow{}).Where("id = ?", "sess-pending").Pluck("code_verifier", &stored).Error)
	require.NotEqual(t, "verifier-renewed", stored, "the verifier is encrypted at rest")
}

// TestRenewOAuthFlowAttemptKeepingStateWithNoOriginKeepsTheStoredOrigin pins
// that a renewal keeping the attempt's state and naming no origin leaves the
// stored origin, while a renewal with a new state writes its own, even empty.
func TestRenewOAuthFlowAttemptKeepingStateWithNoOriginKeepsTheStoredOrigin(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	origin := func() string {
		flow, err := store.GetOauthUserSessionByID(ctx, "sess-pending")
		require.NoError(t, err)
		return flow.Origin
	}
	attempt := func(state, origin string) *tables.TableMCPOauthFlow {
		return &tables.TableMCPOauthFlow{OauthConfigID: "cfg-1", State: state, RedirectURI: "https://gw.example/api/oauth/callback", CodeVerifier: "verifier", ExpiresAt: time.Now().Add(time.Hour), Origin: origin}
	}

	renewed, err := store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt("state-sess-pending", "home"))
	require.NoError(t, err)
	require.True(t, renewed)
	require.Equal(t, "home", origin())

	renewed, err = store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt("state-sess-pending", ""))
	require.NoError(t, err)
	require.True(t, renewed)
	require.Equal(t, "home", origin(), "a kept attempt naming no origin keeps the stored one")

	renewed, err = store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt("state-fresh", ""))
	require.NoError(t, err)
	require.True(t, renewed)
	require.Empty(t, origin(), "a new attempt starts where its caller is")
}

// TestRenewOAuthFlowAttemptKeepingAnExpiredAttemptDoesNotApply pins that a
// renewal keeping the attempt's state is refused once the stored attempt has
// expired, while a renewal with a new state still applies.
func TestRenewOAuthFlowAttemptKeepingAnExpiredAttemptDoesNotApply(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	require.NoError(t, store.DB().Model(&tables.TableMCPOauthFlow{}).Where("id = ?", "sess-pending").Update("expires_at", time.Now().Add(-time.Minute)).Error)
	attempt := func(state string) *tables.TableMCPOauthFlow {
		return &tables.TableMCPOauthFlow{OauthConfigID: "cfg-1", State: state, RedirectURI: "https://gw.example/api/oauth/callback", CodeVerifier: "verifier", ExpiresAt: time.Now().Add(time.Hour)}
	}

	kept, err := store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt("state-sess-pending"))
	require.NoError(t, err)
	require.False(t, kept, "an expired attempt is not kept")

	renewed, err := store.RenewOAuthFlowAttempt(ctx, "sess-pending", "state-sess-pending", attempt("state-fresh"))
	require.NoError(t, err)
	require.True(t, renewed, "a fresh attempt replaces the expired one")
}
