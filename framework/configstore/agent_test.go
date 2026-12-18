package configstore

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

func TestAgentRegistrationHashPreservesFieldBoundaries(t *testing.T) {
	first := &schemas.AgentRegistration{
		Name:         "fixture",
		AgentCardURL: "https://example.com/tenant:b",
	}
	second := &schemas.AgentRegistration{
		Name:         "fixture",
		AgentCardURL: "https://example.com/",
	}

	firstHash, err := GenerateAgentRegistrationHash(first)
	require.NoError(t, err)
	secondHash, err := GenerateAgentRegistrationHash(second)
	require.NoError(t, err)
	require.NotEqual(t, firstHash, secondHash)
}

func TestAgentRegistrationPersistenceAndReload(t *testing.T) {
	t.Setenv("AGENT_DISCOVERY_TOKEN", "resolved-discovery-secret")
	ctx := context.Background()
	store := setupRDBTestStore(t)
	for _, id := range []string{"vk-2", "vk-1"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: "Key " + id, Value: *schemas.NewSecretVar("value-" + id), IsActive: schemas.Ptr(true)}))
	}
	reg := &schemas.AgentRegistration{
		Name:                                   "fixture",
		AgentCardURL:                           "https://example.com",
		Enabled:                                true,
		ForwardAcceptedCredential:              true,
		ForwardAcceptedCredentialOverridesAuth: true,
		DiscoveryAuth: &schemas.UpstreamAuth{
			Type:    schemas.MCPAuthTypeHeaders,
			Headers: map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("env.AGENT_DISCOVERY_TOKEN")},
		},
		RuntimeAuth: &schemas.UpstreamAuth{
			Type: schemas.MCPAuthTypeOauth,
			OAuth: &schemas.UpstreamOAuthConfig{
				TokenURL:     "https://oauth.example/token",
				ClientID:     schemas.NewSecretVar("runtime-client"),
				ClientSecret: schemas.NewSecretVar("runtime-secret"),
				Scopes:       []string{"agent.read"},
			},
		},
		VirtualKeyIDs: []string{"vk-2", "vk-1"},
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}
	require.NoError(t, store.CreateAgentRegistration(ctx, reg))
	discoveryHeaderBeforeSave := reg.DiscoveryAuth.Headers["Authorization"]
	require.Equal(t, "resolved-discovery-secret", discoveryHeaderBeforeSave.GetValue())
	require.Equal(t, "runtime-client", reg.RuntimeAuth.OAuth.ClientID.GetValue())
	require.Equal(t, "runtime-secret", reg.RuntimeAuth.OAuth.ClientSecret.GetValue())
	require.Equal(t, []string{"agent.read"}, reg.RuntimeAuth.OAuth.Scopes)
	require.NotEmpty(t, reg.ID, "the store gives the registration an ID")
	got, err := store.GetAgentRegistration(ctx, reg.ID)
	require.NoError(t, err)
	require.Equal(t, reg.ID, got.ID)
	require.Equal(t, []string{"vk-1", "vk-2"}, got.VirtualKeyIDs)
	require.True(t, got.ForwardAcceptedCredential)
	require.True(t, got.ForwardAcceptedCredentialOverridesAuth)
	require.True(t, got.Redacted().ForwardAcceptedCredential)
	require.True(t, got.Redacted().ForwardAcceptedCredentialOverridesAuth)
	listed, err := store.ListAgentRegistrations(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"vk-1", "vk-2"}, listed[0].VirtualKeyIDs)
	require.Equal(t, "runtime-secret", got.RuntimeAuth.OAuth.ClientSecret.GetValue())
	view := got.Redacted()
	discoveryHeader := view.DiscoveryAuth.Headers["Authorization"]
	require.Equal(t, schemas.MCPAuthTypeHeaders, view.DiscoveryAuth.Type)
	require.Equal(t, schemas.SecretTypeEnv, discoveryHeader.Type())
	require.Equal(t, "env.AGENT_DISCOVERY_TOKEN", discoveryHeader.GetRawRef())
	require.Equal(t, "<REDACTED>", discoveryHeader.GetValue())
	require.Equal(t, schemas.MCPAuthTypeOauth, view.RuntimeAuth.Type)
	require.Equal(t, "<REDACTED>", view.RuntimeAuth.OAuth.ClientID.GetValue())
	require.Equal(t, "<REDACTED>", view.RuntimeAuth.OAuth.ClientSecret.GetValue())
	viewJSON, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(viewJSON), "runtime-secret")
	require.NotContains(t, string(viewJSON), "resolved-discovery-secret")
	require.Contains(t, string(viewJSON), `"ref":"env.AGENT_DISCOVERY_TOKEN"`)
	require.NotContains(t, string(viewJSON), "auth_configured")
	duplicate := *reg
	duplicate.Name = "duplicate-grants"
	duplicate.VirtualKeyIDs = []string{"vk-1", "vk-1"}
	require.EqualError(t, store.CreateAgentRegistration(ctx, &duplicate), "duplicate virtual key ID: vk-1")
	ids, err := store.GetAgentIDsByName(ctx, []string{duplicate.Name})
	require.NoError(t, err)
	require.Empty(t, ids, "a refused create stores nothing")
	require.NoError(t, store.DeleteAgentRegistration(ctx, reg.ID))
	_, err = store.GetAgentRegistration(ctx, reg.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestAgentRegistrationCreateAnswersATakenNameAsAgentExists checks a create whose name is taken
// fails with ErrAgentExists naming it, both when the check finds the name and when another create
// takes it after the check, which the database's unique name refuses, rather than with a bare error.
func TestAgentRegistrationCreateAnswersATakenNameAsAgentExists(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	registration := func() *schemas.AgentRegistration {
		return &schemas.AgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true}
	}
	require.NoError(t, store.CreateAgentRegistration(ctx, registration()))
	err := store.CreateAgentRegistration(ctx, registration())
	require.ErrorIs(t, err, ErrAgentExists, "the check finds the name")
	require.EqualError(t, err, "agent already exists: planner")

	// Stands in for another create of the same name committing right after this one counted it.
	raced := false
	rival := tables.TableAgentRegistration{Name: "racer", AgentCardURL: "https://racer.example/card", Enabled: true}
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_take_name_after_count", func(tx *gorm.DB) {
		if _, counted := tx.Statement.Dest.(*int64); counted && !raced && tx.Statement.Table == rival.TableName() {
			raced = true
			require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Create(&rival).Error)
		}
	}))
	racer := registration()
	racer.Name = "racer"
	err = store.CreateAgentRegistration(ctx, racer)
	require.True(t, raced, "the rival create ran between the check and the insert")
	require.ErrorIs(t, err, ErrAgentExists, "the database refuses the name")
}

// TestAgentRegistrationRenameKeepsItsIDAndGrants checks that an update naming a different name
// renames the agent under the same ID, keeping its grants, its push configurations and its
// creation time, that a rename to a name another agent has fails with ErrAgentExists, and that an
// update of an ID with no agent fails with ErrNotFound.
func TestAgentRegistrationRenameKeepsItsIDAndGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-1", Name: "Key 1", Value: *schemas.NewSecretVar("value-vk-1"), IsActive: schemas.Ptr(true)}))
	created := time.Now().UTC().Add(-time.Hour)
	planner := &schemas.AgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true, VirtualKeyIDs: []string{"vk-1"}, CreatedAt: created, UpdatedAt: created}
	require.NoError(t, store.CreateAgentRegistration(ctx, planner))
	other := &schemas.AgentRegistration{Name: "writer", AgentCardURL: "https://writer.example/card", Enabled: true}
	require.NoError(t, store.CreateAgentRegistration(ctx, other))
	require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{AgentID: planner.ID, TaskID: "task-1", ConfigID: "cfg-1", URL: "https://client.example/callback", IngressTokenHash: "hash-1"}))

	renamed := *planner
	renamed.Name = "strategist"
	renamed.UpdatedAt = time.Now().UTC()
	require.NoError(t, store.UpdateAgentRegistration(ctx, &renamed))
	got, err := store.GetAgentRegistration(ctx, planner.ID)
	require.NoError(t, err)
	require.Equal(t, "strategist", got.Name)
	require.Equal(t, []string{"vk-1"}, got.VirtualKeyIDs, "the renamed agent keeps its grants")
	require.Equal(t, created, got.CreatedAt)
	pushed, err := store.GetAgentPushConfig(ctx, planner.ID, "task-1", "cfg-1")
	require.NoError(t, err)
	require.NotNil(t, pushed, "the renamed agent keeps its push configurations")
	ids, err := store.GetAgentIDsByName(ctx, []string{"planner", "strategist"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"strategist": planner.ID}, ids, "only the new name resolves")

	taken := renamed
	taken.Name = "writer"
	err = store.UpdateAgentRegistration(ctx, &taken)
	require.ErrorIs(t, err, ErrAgentExists)
	require.EqualError(t, err, "agent already exists: writer")
	got, err = store.GetAgentRegistration(ctx, planner.ID)
	require.NoError(t, err)
	require.Equal(t, "strategist", got.Name, "a refused rename leaves the name")

	missing := renamed
	missing.ID = "no-such-agent"
	require.ErrorIs(t, store.UpdateAgentRegistration(ctx, &missing), ErrNotFound)
}

// TestAgentRegisteredAgainUnderADeletedNameIsANewAgent checks that an agent created under the name
// of a deleted agent gets a new ID and none of the deleted agent's grants or push configurations.
func TestAgentRegisteredAgainUnderADeletedNameIsANewAgent(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-1", Name: "Key 1", Value: *schemas.NewSecretVar("value-vk-1"), IsActive: schemas.Ptr(true)}))
	first := &schemas.AgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true, VirtualKeyIDs: []string{"vk-1"}}
	require.NoError(t, store.CreateAgentRegistration(ctx, first))
	require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{AgentID: first.ID, TaskID: "task-1", ConfigID: "cfg-1", URL: "https://client.example/callback", IngressTokenHash: "hash-1"}))
	require.NoError(t, store.DeleteAgentRegistration(ctx, first.ID))

	second := &schemas.AgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true}
	require.NoError(t, store.CreateAgentRegistration(ctx, second))
	require.NotEqual(t, first.ID, second.ID, "the new agent has an ID of its own")
	got, err := store.GetAgentRegistration(ctx, second.ID)
	require.NoError(t, err)
	require.Empty(t, got.VirtualKeyIDs, "the new agent holds none of the deleted agent's grants")
	configs, err := store.ListAgentPushConfigs(ctx, second.ID, "task-1")
	require.NoError(t, err)
	require.Empty(t, configs, "the new agent holds none of the deleted agent's push configurations")
	_, err = store.GetAgentRegistration(ctx, first.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestUpdateAgentRegistrationEncryptsUpdatedCredentials(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	now := time.Now().UTC()
	original := &schemas.AgentRegistration{
		Name:         "encrypted-update",
		AgentCardURL: "https://example.com",
		Enabled:      true,
		RuntimeAuth: &schemas.UpstreamAuth{
			Type: schemas.MCPAuthTypeHeaders,
			Headers: map[string]schemas.SecretVar{
				"Authorization": *schemas.NewSecretVar("old-secret"),
			},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, store.CreateAgentRegistration(ctx, original))

	updatedAt := now.Add(time.Minute)
	require.NoError(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{
		ID:           original.ID,
		Name:         "encrypted-update",
		AgentCardURL: "https://example.com",
		Enabled:      true,
		RuntimeAuth: &schemas.UpstreamAuth{
			Type: schemas.MCPAuthTypeHeaders,
			Headers: map[string]schemas.SecretVar{
				"Authorization": *schemas.NewSecretVar("updated-secret"),
			},
		},
		CreatedAt: now,
		UpdatedAt: updatedAt,
	}))

	var raw struct {
		RuntimeAuth      string
		EncryptionStatus string
	}
	require.NoError(t, store.DB().Table("config_agent_registrations").Select("runtime_auth", "encryption_status").Where("name = ?", "encrypted-update").Scan(&raw).Error)
	require.Equal(t, tables.EncryptionStatusEncrypted, raw.EncryptionStatus)
	require.NotContains(t, raw.RuntimeAuth, "updated-secret")

	got, err := store.GetAgentRegistration(ctx, original.ID)
	require.NoError(t, err)
	authorization := got.RuntimeAuth.Headers["Authorization"]
	require.Equal(t, "updated-secret", authorization.GetValue())
}

func TestUpdateAgentRegistrationReplacesMutableFieldsAndGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	for _, id := range []string{"old", "new-1", "new-2"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: "Key " + id, Value: *schemas.NewSecretVar("value-" + id), IsActive: schemas.Ptr(true)}))
	}
	created := time.Now().UTC().Add(-time.Hour)
	fixture := &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://old.example", Enabled: true, ForwardAcceptedCredential: true, VirtualKeyIDs: []string{"old"}, CreatedAt: created, UpdatedAt: created}
	require.NoError(t, store.CreateAgentRegistration(ctx, fixture))
	updated := time.Now().UTC()
	require.NoError(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{ID: fixture.ID, Name: "fixture", AgentCardURL: "https://new.example", Enabled: false, VirtualKeyIDs: []string{"new-1", "new-2"}, CreatedAt: updated, UpdatedAt: updated}))
	got, err := store.GetAgentRegistration(ctx, fixture.ID)
	require.NoError(t, err)
	require.Equal(t, "https://new.example", got.AgentCardURL)
	require.False(t, got.Enabled)
	require.False(t, got.ForwardAcceptedCredential)
	require.False(t, got.ForwardAcceptedCredentialOverridesAuth)
	require.Equal(t, []string{"new-1", "new-2"}, got.VirtualKeyIDs)
	require.Equal(t, created, got.CreatedAt)
	failed := *got
	failed.AgentCardURL = "https://must-not-persist.example"
	failed.VirtualKeyIDs = []string{"new-1", "new-1"}
	require.EqualError(t, store.UpdateAgentRegistration(ctx, &failed), "duplicate virtual key ID: new-1")
	failed.VirtualKeyIDs = []string{"missing"}
	require.ErrorContains(t, store.UpdateAgentRegistration(ctx, &failed), "virtual key IDs were not found: missing")
	preserved, err := store.GetAgentRegistration(ctx, fixture.ID)
	require.NoError(t, err)
	require.Equal(t, "https://new.example", preserved.AgentCardURL)
	require.Equal(t, []string{"new-1", "new-2"}, preserved.VirtualKeyIDs)
	require.ErrorIs(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{ID: "missing", Name: "missing"}), ErrNotFound)
}

// grantIDs extracts the agent IDs from a virtual key's serialized agent grants.
// The preload does not impose an ordering, so IDs are sorted here to keep
// assertions deterministic while comparing set membership.
func grantIDs(vk *tables.TableVirtualKey) []string {
	ids := make([]string, 0, len(vk.AgentGrants))
	for _, grant := range vk.AgentGrants {
		ids = append(ids, grant.AgentID)
	}
	sort.Strings(ids)
	return ids
}

// agentGrants builds a virtual key's agent grant rows, one per agent ID.
func agentGrants(ids ...string) []tables.TableVirtualKeyAgentGrant {
	grants := make([]tables.TableVirtualKeyAgentGrant, 0, len(ids))
	for _, id := range ids {
		grants = append(grants, tables.TableVirtualKeyAgentGrant{AgentID: id})
	}
	return grants
}

func TestReplaceVirtualKeyAgentGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	vk := &tables.TableVirtualKey{ID: "vk-agent-grants", Name: "Agent Grants", Value: *schemas.NewSecretVar("vk-agent-grants-value"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	ids := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		reg := &schemas.AgentRegistration{Name: name, AgentCardURL: "https://example.com/" + name, Enabled: true, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
		require.NoError(t, store.CreateAgentRegistration(ctx, reg))
		ids[name] = reg.ID
	}
	both := []string{ids["alpha"], ids["beta"]}
	sort.Strings(both)

	require.NoError(t, store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, agentGrants(ids["beta"], ids["alpha"])))
	stored, err := store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Equal(t, both, grantIDs(stored))
	alpha, err := store.GetAgentRegistration(ctx, ids["alpha"])
	require.NoError(t, err)
	require.Equal(t, []string{vk.ID}, alpha.VirtualKeyIDs)

	for _, test := range []struct {
		name   string
		grants []tables.TableVirtualKeyAgentGrant
		text   string
	}{
		{name: "empty", grants: agentGrants(""), text: "agent_id cannot be empty"},
		{name: "named only", grants: []tables.TableVirtualKeyAgentGrant{{AgentName: "alpha"}}, text: "agent_id cannot be empty"},
		{name: "duplicate", grants: agentGrants(ids["alpha"], ids["alpha"]), text: "duplicate agent_id: " + ids["alpha"]},
		{name: "unknown", grants: agentGrants("missing"), text: "agents were not found: missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, test.grants)
			require.ErrorIs(t, err, ErrInvalidAgentGrant)
			require.ErrorContains(t, err, test.text)
		})
	}
	stored, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Equal(t, both, grantIDs(stored), "failed replacement must preserve existing grants")

	require.NoError(t, store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, []tables.TableVirtualKeyAgentGrant{}))
	stored, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Empty(t, grantIDs(stored))
}

func TestDeleteVirtualKeyCleansUpAgentGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	vk := &tables.TableVirtualKey{ID: "vk-agent-delete", Name: "Agent Delete", Value: *schemas.NewSecretVar("vk-agent-delete-value"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://example.com", Enabled: true, VirtualKeyIDs: []string{vk.ID}, CreatedAt: now, UpdatedAt: now}))

	require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID))
	var count int64
	require.NoError(t, store.DB().Model(&tables.TableVirtualKeyAgentGrant{}).Where("virtual_key_id = ?", vk.ID).Count(&count).Error)
	require.Zero(t, count)
}

// TestAgentDestinationPolicyPersistence verifies reload and replacement of both destination policies.
func TestAgentDestinationPolicyPersistence(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	reg := &schemas.AgentRegistration{Name: "destination-policy", AgentCardURL: "https://cards.example.com", Enabled: true, CredentialOrigins: []string{"https://runtime.example.com:9000"}, RequirePublicTarget: true}
	require.NoError(t, store.CreateAgentRegistration(ctx, reg))
	got, err := store.GetAgentRegistration(ctx, reg.ID)
	require.NoError(t, err)
	require.Equal(t, reg.CredentialOrigins, got.CredentialOrigins)
	require.True(t, got.RequirePublicTarget)
	view := got.Redacted()
	view.CredentialOrigins[0] = "https://other.example.com"
	require.Equal(t, reg.CredentialOrigins, got.CredentialOrigins)
	got.CredentialOrigins = []string{}
	got.RequirePublicTarget = false
	require.NoError(t, store.UpdateAgentRegistration(ctx, got))
	reloaded, err := store.GetAgentRegistration(ctx, reg.ID)
	require.NoError(t, err)
	require.Empty(t, reloaded.CredentialOrigins)
	require.False(t, reloaded.RequirePublicTarget)
}

// TestAgentDestinationPolicyHash detects destination changes without depending on origin ordering.
func TestAgentDestinationPolicyHash(t *testing.T) {
	reg := &schemas.AgentRegistration{Name: "hash-policy", CredentialOrigins: []string{"https://a.example.com", "https://b.example.com"}}
	initial, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	reg.CredentialOrigins[0], reg.CredentialOrigins[1] = reg.CredentialOrigins[1], reg.CredentialOrigins[0]
	reordered, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.Equal(t, initial, reordered)
	reg.RequirePublicTarget = true
	restricted, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.NotEqual(t, initial, restricted)
	reg.RequirePublicTarget = false
	reg.CredentialOrigins = []string{"https://c.example.com"}
	changed, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.NotEqual(t, initial, changed)
}

// TestAgentRegistrationReadsHonorQueryScope checks that registration reads apply a
// query scope from ctx, so the enterprise DAC wrapper can hide agents outside the
// caller's scope. The scope narrows registration rows only: a visible agent still
// comes back with all of its grants. A ctx without a scope reads every agent.
func TestAgentRegistrationReadsHonorQueryScope(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	vk := &tables.TableVirtualKey{ID: "vk-agent-scope", Name: "Agent Scope", Value: *schemas.NewSecretVar("vk-agent-scope-value"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	now := time.Now().UTC()
	hidden := &schemas.AgentRegistration{Name: "hidden", AgentCardURL: "https://example.com/hidden", Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, store.CreateAgentRegistration(ctx, hidden))
	visible := &schemas.AgentRegistration{Name: "visible", AgentCardURL: "https://example.com/visible", Enabled: true, AllowByDefault: true, VirtualKeyIDs: []string{vk.ID}, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, store.CreateAgentRegistration(ctx, visible))

	scoped := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
		return db.Where("config_agent_registrations.allow_by_default = ?", true)
	})

	registrations, err := store.ListAgentRegistrations(scoped)
	require.NoError(t, err)
	require.Len(t, registrations, 1)
	require.Equal(t, "visible", registrations[0].Name)
	require.Equal(t, []string{vk.ID}, registrations[0].VirtualKeyIDs, "the scope narrows agents, not their grants")

	got, err := store.GetAgentRegistration(scoped, visible.ID)
	require.NoError(t, err)
	require.Equal(t, []string{vk.ID}, got.VirtualKeyIDs)
	_, err = store.GetAgentRegistration(scoped, hidden.ID)
	require.ErrorIs(t, err, ErrNotFound)

	registrations, err = store.ListAgentRegistrations(ctx)
	require.NoError(t, err)
	require.Len(t, registrations, 2, "an unscoped read sees every agent")
}

// TestADisabledAgentRegistrationIsStoredDisabled checks that a registration created with enabled
// false is stored disabled, so the runtime that reads the row does not serve it.
func TestADisabledAgentRegistrationIsStoredDisabled(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	off := &schemas.AgentRegistration{Name: "off", AgentCardURL: "https://example.com", Enabled: false}
	require.NoError(t, store.CreateAgentRegistration(ctx, off))
	got, err := store.GetAgentRegistration(ctx, off.ID)
	require.NoError(t, err)
	require.False(t, got.Enabled, "a disabled create is stored disabled")
	on := &schemas.AgentRegistration{Name: "on", AgentCardURL: "https://example.com", Enabled: true}
	require.NoError(t, store.CreateAgentRegistration(ctx, on))
	got, err = store.GetAgentRegistration(ctx, on.ID)
	require.NoError(t, err)
	require.True(t, got.Enabled, "an enabled create is stored enabled")
}

// preIDAgent is a config_agent_registrations row as released before agents had an ID: the name is
// the primary key. The columns agents_keyed_by_id must carry over are enough of it.
type preIDAgent struct {
	Name           string    `gorm:"primaryKey;type:varchar(255)"`
	AgentCardURL   string    `gorm:"type:text;not null"`
	Enabled        bool      `gorm:"not null;default:true"`
	AllowByDefault bool      `gorm:"column:allow_by_default;not null;default:false"`
	CreatedAt      time.Time `gorm:"index;not null"`
	UpdatedAt      time.Time `gorm:"index;not null"`
}

// TableName is the agent registrations table.
func (preIDAgent) TableName() string { return "config_agent_registrations" }

// preIDAgentGrant is a governance_virtual_key_agent_grants row as released before agents had an
// ID, naming its agent by name, held to that agent.
type preIDAgentGrant struct {
	VirtualKeyID string    `gorm:"primaryKey;type:varchar(255);not null"`
	AgentName    string    `gorm:"primaryKey;type:varchar(255);not null;index"`
	CreatedAt    time.Time `gorm:"not null"`

	AgentRegistration *preIDAgent `gorm:"foreignKey:AgentName;references:Name;constraint:OnDelete:CASCADE"`
}

// TableName is the virtual key agent grants table.
func (preIDAgentGrant) TableName() string { return "governance_virtual_key_agent_grants" }

// preIDAgentPushConfig is a config_agent_push_configs row as released before agents had an ID,
// keyed by its agent's name, its task and its config ID.
type preIDAgentPushConfig struct {
	AgentName        string    `gorm:"primaryKey;type:varchar(255);not null"`
	TaskID           string    `gorm:"primaryKey;type:varchar(255);not null"`
	ConfigID         string    `gorm:"primaryKey;type:varchar(255);not null"`
	URL              string    `gorm:"type:text;not null"`
	IngressTokenHash string    `gorm:"type:varchar(64);not null"`
	CreatedAt        time.Time `gorm:"not null"`
	UpdatedAt        time.Time `gorm:"not null"`

	AgentRegistration *preIDAgent `gorm:"foreignKey:AgentName;references:Name;constraint:OnDelete:CASCADE"`
}

// TableName is the push configurations table.
func (preIDAgentPushConfig) TableName() string { return "config_agent_push_configs" }

// preIDAgentPushDelivery is a config_agent_push_deliveries row as released before agents had an ID,
// naming its agent by name.
type preIDAgentPushDelivery struct {
	ID            string    `gorm:"primaryKey;type:varchar(64)"`
	AgentName     string    `gorm:"type:varchar(255);not null;index"`
	TaskID        string    `gorm:"type:varchar(255);not null"`
	ConfigID      string    `gorm:"type:varchar(255);not null"`
	Payload       string    `gorm:"type:text;not null"`
	Status        string    `gorm:"type:varchar(16);not null"`
	NextAttemptAt time.Time `gorm:"not null"`
	CreatedAt     time.Time `gorm:"not null"`
	UpdatedAt     time.Time `gorm:"not null"`

	AgentRegistration *preIDAgent `gorm:"foreignKey:AgentName;references:Name;constraint:OnDelete:CASCADE"`
}

// TableName is the push deliveries table.
func (preIDAgentPushDelivery) TableName() string { return "config_agent_push_deliveries" }

// agentOwnerColumn is a column another build adds to config_agent_registrations, with its index,
// which the agent model does not declare.
type agentOwnerColumn struct {
	Owner *string `gorm:"column:owner;type:varchar(255);index:idx_config_agent_registrations_owner"`
}

// TableName is the agent registrations table.
func (agentOwnerColumn) TableName() string { return "config_agent_registrations" }

// agentMigrationBackends are the databases TestMigrationAgentsKeyedByID runs on: a SQLite file
// opened with foreign keys on, as the store opens it, and Postgres when one is reachable.
func agentMigrationBackends(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.db")
	db, err := gorm.Open(sqlite.Open(path+"?_foreign_keys=1"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	backends := map[string]*gorm.DB{"sqlite": db}
	if pg := trySetupPostgresSchemaStore(t, "agents_keyed_by_id_test"); pg != nil {
		backends["postgres"] = pg.DB()
	}
	return backends
}

// TestMigrationAgentsKeyedByID checks agents_keyed_by_id on agent tables as released, keyed by the
// agent's name: every agent gets its own ID, which becomes the primary key while the name stays
// unique; a column another build added to the agent table keeps its values and its index; its
// virtual key grants, push configurations and push deliveries move onto the ID and no longer hold
// the name; a row naming an agent with no registration is dropped; the foreign keys hold the grants
// to their agent and their key and the push configurations and deliveries to their agent, so
// deleting the agent deletes them; and a second run changes nothing.
func TestMigrationAgentsKeyedByID(t *testing.T) {
	for name, db := range agentMigrationBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			require.NoError(t, db.AutoMigrate(&tables.TableCustomer{}, &tables.TableTeam{}, &tables.TableBudget{}, &tables.TableRateLimit{},
				&tables.TableProvider{}, &tables.TableKey{}, &tables.TableMCPClient{}, &tables.TableVirtualKey{}))
			require.NoError(t, db.AutoMigrate(&preIDAgent{}, &preIDAgentGrant{}, &preIDAgentPushConfig{}, &preIDAgentPushDelivery{}))
			now := time.Now().UTC()
			for _, agent := range []string{"planner", "writer"} {
				require.NoError(t, db.Create(&preIDAgent{Name: agent, AgentCardURL: "https://" + agent + ".example/card", Enabled: true, AllowByDefault: agent == "writer", CreatedAt: now, UpdatedAt: now}).Error)
			}
			require.NoError(t, db.Migrator().AddColumn(&agentOwnerColumn{}, "Owner"))
			require.NoError(t, db.Migrator().CreateIndex(&agentOwnerColumn{}, "idx_config_agent_registrations_owner"))
			require.NoError(t, db.Table("config_agent_registrations").Where("name = ?", "planner").Update("owner", "user-7").Error)
			require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true)}).Error)
			for _, agent := range []string{"planner", "writer"} {
				require.NoError(t, db.Omit(clause.Associations).Create(&preIDAgentGrant{VirtualKeyID: "vk-1", AgentName: agent, CreatedAt: now}).Error)
			}
			require.NoError(t, db.Omit(clause.Associations).Create(&preIDAgentPushConfig{AgentName: "planner", TaskID: "task-1", ConfigID: "cfg-1", URL: "https://client.example/callback", IngressTokenHash: "hash-1", CreatedAt: now, UpdatedAt: now}).Error)
			require.NoError(t, db.Omit(clause.Associations).Create(&preIDAgentPushDelivery{ID: "delivery-1", AgentName: "planner", TaskID: "task-1", ConfigID: "cfg-1", Payload: "{}", Status: schemas.AgentPushDeliveryStatusPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now}).Error)
			if name == "sqlite" {
				// A delivery naming an agent with no registration, as a write with foreign keys off
				// leaves it.
				require.NoError(t, withoutSQLiteForeignKeys(db, func() error {
					return db.Omit(clause.Associations).Create(&preIDAgentPushDelivery{ID: "delivery-gone", AgentName: "gone", TaskID: "task-1", ConfigID: "cfg-1", Payload: "{}", Status: schemas.AgentPushDeliveryStatusPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now}).Error
				}))
			}

			require.NoError(t, migrationAgentsKeyedByID(ctx, db, testMigrationLogger))
			// The store reads through connections opened after its migrations, whose prepared
			// statements never saw the old tables; the reads below do the same.
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxIdleConns(0)
			pool.SetMaxIdleConns(2)
			var agents []tables.TableAgentRegistration
			require.NoError(t, db.Order("name").Find(&agents).Error)
			require.Len(t, agents, 2)
			ids := map[string]string{}
			for _, a := range agents {
				_, err := uuid.Parse(a.ID)
				require.NoError(t, err, "%s gets a UUID", a.Name)
				ids[a.Name] = a.ID
			}
			require.NotEqual(t, ids["planner"], ids["writer"], "each agent gets its own ID")
			var owners []struct {
				Name  string
				Owner *string
			}
			require.NoError(t, db.Table("config_agent_registrations").Select("name, owner").Order("name").Scan(&owners).Error)
			require.Len(t, owners, 2)
			require.NotNil(t, owners[0].Owner, "a column another build added keeps its values")
			require.Equal(t, "user-7", *owners[0].Owner)
			require.Nil(t, owners[1].Owner)
			require.True(t, db.Migrator().HasIndex(&agentOwnerColumn{}, "idx_config_agent_registrations_owner"), "and its index")
			types, err := db.Migrator().ColumnTypes(&tables.TableAgentRegistration{})
			require.NoError(t, err)
			for _, ct := range types {
				pk, _ := ct.PrimaryKey()
				require.Equal(t, ct.Name() == "id", pk, "%s is the primary key only when it is the ID", ct.Name())
			}

			store := &RDBConfigStore{}
			store.db.Store(db)
			writer, err := store.GetAgentRegistration(ctx, ids["writer"])
			require.NoError(t, err)
			require.Equal(t, "writer", writer.Name)
			require.True(t, writer.AllowByDefault, "the agent keeps its settings")
			require.Equal(t, []string{"vk-1"}, writer.VirtualKeyIDs, "the grant moves onto the agent's ID")

			var grants []tables.TableVirtualKeyAgentGrant
			require.NoError(t, db.Order("agent_id").Find(&grants).Error)
			grantedIDs := make([]string, 0, len(grants))
			for _, g := range grants {
				grantedIDs = append(grantedIDs, g.AgentID)
			}
			want := []string{ids["planner"], ids["writer"]}
			sort.Strings(want)
			require.Equal(t, want, grantedIDs)
			require.False(t, db.Migrator().HasColumn(&tables.TableVirtualKeyAgentGrant{}, "agent_name"), "grants no longer hold the agent's name")

			config, err := store.GetAgentPushConfig(ctx, ids["planner"], "task-1", "cfg-1")
			require.NoError(t, err)
			require.NotNil(t, config, "the push configuration moves onto the agent's ID")
			require.False(t, db.Migrator().HasColumn(&tables.TableAgentPushConfig{}, "agent_name"), "push configurations no longer hold the agent's name")
			var deliveries []tables.TableAgentPushDelivery
			require.NoError(t, db.Find(&deliveries).Error)
			require.Len(t, deliveries, 1, "a delivery naming no agent is dropped")
			require.Equal(t, ids["planner"], deliveries[0].AgentID, "the delivery names the agent by ID")
			require.Equal(t, "delivery-1", deliveries[0].ID, "a queued delivery keeps its ID")
			require.False(t, db.Migrator().HasColumn(&tables.TableAgentPushDelivery{}, "agent_name"), "push deliveries no longer hold the agent's name")

			m := db.Migrator()
			require.True(t, m.HasConstraint(&tables.TableVirtualKeyAgentGrant{}, "AgentRegistration"), "grants are held to their agent")
			require.True(t, m.HasConstraint(&tables.TableVirtualKey{}, "AgentGrants"), "grants are held to their key")
			require.True(t, m.HasConstraint(&tables.TableAgentPushConfig{}, "AgentRegistration"), "push configurations are held to their agent")
			require.True(t, m.HasConstraint(&tables.TableAgentPushDelivery{}, "AgentRegistration"), "push deliveries are held to their agent")
			require.True(t, m.HasIndex(&tables.TableAgentRegistration{}, "idx_config_agent_registrations_name"), "names stay unique")

			require.NoError(t, store.DeleteAgentRegistration(ctx, ids["planner"]))
			var left int64
			require.NoError(t, db.Model(&tables.TableAgentPushConfig{}).Count(&left).Error)
			require.Zero(t, left, "deleting the agent deletes its push configurations")
			require.NoError(t, db.Model(&tables.TableAgentPushDelivery{}).Count(&left).Error)
			require.Zero(t, left, "deleting the agent deletes its push deliveries")

			require.NoError(t, migrationAgentsKeyedByID(ctx, db, testMigrationLogger))
			var again []tables.TableAgentRegistration
			require.NoError(t, db.Order("name").Find(&again).Error)
			require.Len(t, again, 1)
			require.Equal(t, ids["writer"], again[0].ID, "a second run keeps the agent's ID")
		})
	}
}
