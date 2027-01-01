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
		ID: "tok-active", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	tok2 := &tables.TableMCPOauthToken{
		ID: "tok-orphan", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", UserID: &uid, AuthMode: "user",
		Status: "orphaned", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	tok3 := &tables.TableMCPOauthToken{
		ID: "tok-reauth", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", SessionID: "sess-xyz", AuthMode: "session",
		Status: "needs_reauth", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(tok1).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(tok2).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(tok3).Error)

	// Pending OAuth flow
	sess := &tables.TableMCPOauthFlow{
		ID: "sess-pending", State: "state-sess-pending", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "user", Status: "pending", UserID: &uid,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(sess).Error)

	// Header credential
	cred := &tables.TableMCPPerUserHeaderCredential{
		ID: "cred-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", HeadersJSON: "{}",
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(cred).Error)

	// Pending header flow
	hf := &tables.TableMCPPerUserHeaderFlow{
		ID: "hf-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", FlowMode: "user", Status: "pending",
		UserID: &uid, ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(hf).Error)
}

func TestListOauthUserTokens_NoFilters(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	got, err := store.ListOauthUserTokens(context.Background(), MCPSessionsFilterParams{})
	require.NoError(t, err)
	require.Len(t, got, 3)
}

// TestListSessions_ListOneKindOfTargetAtATime pins that each of the four sessions lists returns
// MCP client rows only unless asked for another kind, so a relay's rows never reach the MCP
// sessions list, and that a relay listing returns only the relay's rows, by name or by a search on
// it, none carrying the MCP client whose client_id equals the relay's name.
func TestListSessions_ListOneKindOfTargetAtATime(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	vkID := "vk-alpha"
	relay := schemas.CredentialTargetRelay
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPOauthToken{
		ID: "tok-relay", TargetKind: relay, TargetID: "github-prod", VirtualKeyID: &vkID, AuthMode: "vk",
		Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-1",
	}).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPOauthFlow{
		ID: "flow-relay", State: "state-flow-relay", TargetKind: relay, TargetID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "vk", Status: "pending", VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPPerUserHeaderCredential{
		ID: "cred-relay", TargetKind: relay, TargetID: "github-prod", SessionID: "sess-relay", AuthMode: "session",
		Status: "active", HeadersJSON: "{}",
	}).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPPerUserHeaderFlow{
		ID: "hf-relay", TargetKind: relay, TargetID: "github-prod", FlowMode: "vk", Status: "pending",
		VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}).Error)

	relayOnly := MCPSessionsFilterParams{TargetKind: relay}
	for _, params := range []MCPSessionsFilterParams{{}, relayOnly, {TargetKind: relay, TargetIDs: []string{"github-prod"}}, {TargetKind: relay, Search: "hub-pr"}} {
		wantKind := params.TargetKind
		if wantKind == "" {
			wantKind = schemas.CredentialTargetMCPClient
		}
		check := func(id string, kind schemas.CredentialTargetKind, client *tables.TableMCPClient) {
			t.Helper()
			require.Equal(t, wantKind, kind, "row %s is of another kind than the list asked for", id)
			if kind == relay {
				require.Nil(t, client, "relay row %s must not carry an MCP client", id)
				return
			}
			require.NotNil(t, client, "MCP row %s must carry its MCP client", id)
		}
		wantTokens := 3
		if wantKind == relay {
			wantTokens = 1
		}
		tokens, err := store.ListOauthUserTokens(ctx, params)
		require.NoError(t, err)
		require.Len(t, tokens, wantTokens)
		for _, r := range tokens {
			check(r.ID, r.TargetKind, r.MCPClient)
		}
		flows, err := store.ListPendingOauthUserSessions(ctx, params)
		require.NoError(t, err)
		require.Len(t, flows, 1)
		for _, r := range flows {
			check(r.ID, r.TargetKind, r.MCPClient)
		}
		creds, err := store.ListMCPPerUserHeaderCredentials(ctx, params)
		require.NoError(t, err)
		require.Len(t, creds, 1)
		for _, r := range creds {
			check(r.ID, r.TargetKind, r.MCPClient)
		}
		headerFlows, err := store.ListPendingMCPPerUserHeaderFlows(ctx, params)
		require.NoError(t, err)
		require.Len(t, headerFlows, 1)
		for _, r := range headerFlows {
			check(r.ID, r.TargetKind, r.MCPClient)
		}
	}
	tokens, err := store.ListOauthUserTokens(ctx, MCPSessionsFilterParams{TargetKind: relay, TargetIDs: []string{"other-relay"}})
	require.NoError(t, err)
	require.Empty(t, tokens, "a relay name filter lists no other relay's rows")
	headerFlow, err := store.GetMCPPerUserHeaderFlowByID(ctx, "hf-relay")
	require.NoError(t, err)
	require.Nil(t, headerFlow.MCPClient, "a relay header flow read by ID must not carry an MCP client")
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
		ID: "sess-admin", State: "state-sess-admin", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(context.Background()).Create(adminFlow).Error)

	got, err = store.GetOauthUserSessionByID(context.Background(), "sess-admin")
	require.NoError(t, err)
	require.Nil(t, got, "admin-mode flow must not be returned by a per-user-facing ID lookup")
}

// TestGetOauthUserSessionByModeIdentityAndTarget_PrefersPending: with a claiming row and
// pending rows on one binding, the lookup returns a pending row, and the latest-expiring one.
func TestGetOauthUserSessionByModeIdentityAndTarget_PrefersPending(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPClient{ClientID: "mcp-1", Name: "MCP One", EndpointSlug: "mcp-1", ConnectionType: "stdio"}).Error)

	uid := "user-1"
	now := time.Now()
	// IDs sort claiming first, so an unordered First would return it.
	for _, flow := range []*tables.TableMCPOauthFlow{
		{ID: "flow-a-claiming", State: "state-a", Status: "claiming", ExpiresAt: now.Add(3 * time.Hour)},
		{ID: "flow-b-pending-old", State: "state-b", Status: "pending", ExpiresAt: now.Add(time.Hour)},
		{ID: "flow-c-pending-new", State: "state-c", Status: "pending", ExpiresAt: now.Add(2 * time.Hour)},
	} {
		flow.TargetKind, flow.TargetID = schemas.CredentialTargetMCPClient, "mcp-1"
		flow.OauthConfigID, flow.FlowMode, flow.UserID = "cfg-1", "user", &uid
		require.NoError(t, store.CreateOauthUserSession(ctx, flow))
	}

	got, err := store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-c-pending-new", got.ID)

	require.NoError(t, store.DB().WithContext(ctx).Where("status = ?", "pending").Delete(&tables.TableMCPOauthFlow{}).Error)
	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got, "a claiming row is still returned when it is the only one")
	require.Equal(t, "flow-a-claiming", got.ID)
}

// TestGetOauthUserSessionByModeIdentityAndTarget_AdminMode covers the
// admin branch added alongside MCPAuthModeAdmin: unlike the per-identity
// modes, an admin-mode flow has no identity column at all, so the lookup is
// scoped by (flow_mode='admin', mcp_client_id) alone. It also pins that the
// pre-existing per-identity modes (user/vk/session) keep their original
// behavior — still rejecting an empty identity, still resolving their own
// rows by identity.
func TestGetOauthUserSessionByModeIdentityAndTarget_AdminMode(t *testing.T) {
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
		ID: "flow-admin-1", State: "state-flow-admin-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	adminFlow2 := &tables.TableMCPOauthFlow{
		ID: "flow-admin-2", State: "state-flow-admin-2", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "mcp-2", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	userFlow := &tables.TableMCPOauthFlow{
		ID: "flow-user-1", State: "state-flow-user-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "user", Status: "pending", UserID: &uid, ExpiresAt: time.Now().Add(time.Hour),
	}
	vkFlow := &tables.TableMCPOauthFlow{
		ID: "flow-vk-1", State: "state-flow-vk-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "vk", Status: "pending", VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}
	sessionFlow := &tables.TableMCPOauthFlow{
		ID: "flow-session-1", State: "state-flow-session-1", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "mcp-1", OauthConfigID: "cfg-1",
		FlowMode: "session", Status: "pending", SessionID: "sess-tok-1", ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(adminFlow1).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(adminFlow2).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(userFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(vkFlow).Error)
	require.NoError(t, store.DB().WithContext(ctx).Create(sessionFlow).Error)

	// Admin mode is found with an empty identity — admin rows have none.
	got, err := store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-admin-1", got.ID)

	// A different mcp_client_id's admin row is a distinct binding — resolves
	// to its own row, not mcp-1's.
	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientCredentialTarget("mcp-2"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-admin-2", got.ID)

	// A client with no admin row of its own must not fall through to another
	// client's admin row.
	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeAdmin, "", schemas.MCPClientCredentialTarget("mcp-3"))
	require.NoError(t, err)
	require.Nil(t, got)

	// Per-identity modes still require a non-empty identity (unaffected by
	// the admin branch's identity-optional carve-out).
	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, "", schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "user mode must still require non-empty identity")

	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeVK, "", schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "vk mode must still require non-empty identity")

	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeSession, "", schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.Nil(t, got, "session mode must still require non-empty identity")

	// Per-identity modes still resolve their own rows correctly by identity.
	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-user-1", got.ID)

	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeVK, vkID, schemas.MCPClientCredentialTarget("mcp-1"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "flow-vk-1", got.ID)

	got, err = store.GetOauthUserSessionByModeIdentityAndTarget(ctx, schemas.MCPAuthModeSession, "sess-tok-1", schemas.MCPClientCredentialTarget("mcp-1"))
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
		ID: "flow-admin-x", State: "state-flow-admin-x", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "admin", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}
	vkID := "vk-alpha"
	vkFlow := &tables.TableMCPOauthFlow{
		ID: "flow-vk-x", State: "state-flow-vk-x", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", OauthConfigID: "cfg-1",
		FlowMode: "vk", Status: "pending", VirtualKeyID: &vkID, ExpiresAt: time.Now().Add(time.Hour),
	}
	sessionFlow := &tables.TableMCPOauthFlow{
		ID: "flow-session-x", State: "state-flow-session-x", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", OauthConfigID: "cfg-1",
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
		ID: "cred-admin", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", AuthMode: "admin",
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
		return &tables.TableMCPOauthToken{ID: "tok-new", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", UserID: &uid, AuthMode: "user", Status: "active", AccessToken: "fresh", TokenType: "Bearer", OauthConfigID: "cfg-1"}
	}
	storedToken := func(t *testing.T, store *RDBConfigStore) tables.TableMCPOauthToken {
		t.Helper()
		var row tables.TableMCPOauthToken
		require.NoError(t, store.DB().Where("auth_mode = ? AND user_id = ? AND target_kind = ? AND target_id = ?", "user", uid, schemas.CredentialTargetMCPClient, "github-prod").First(&row).Error)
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
		require.NoError(t, store.DeleteOauthUserSessionsByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("github-prod")))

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
		return &tables.TableMCPPerUserHeaderCredential{TargetKind: schemas.CredentialTargetMCPClient, TargetID: "github-prod", UserID: &uid, AuthMode: "user", Status: "active", HeadersJSON: headers}
	}

	t.Run("pending flow, then a second submit of it", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)

		require.NoError(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"first"}`)))
		require.ErrorIs(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"second"}`)), ErrNotFound)

		got, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("github-prod"))
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, `{"x-api-key":"first"}`, got.HeadersJSON)
	})

	t.Run("flow deleted by a revoke during verification", func(t *testing.T) {
		store := setupMCPSessionsTestStore(t)
		seedMCPSessionsFixture(t, store)
		require.NoError(t, store.DeleteMCPPerUserHeaderFlowsByModeIdentityAndTarget(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("github-prod")))

		require.ErrorIs(t, store.CompleteMCPPerUserHeaderFlow(ctx, "hf-1", cred(`{"x-api-key":"first"}`)), ErrNotFound)

		got, err := store.GetMCPPerUserHeaderCredentialByMode(ctx, schemas.MCPAuthModeUser, uid, schemas.MCPClientCredentialTarget("github-prod"))
		require.NoError(t, err)
		require.Nil(t, got)
	})
}
