package configstore

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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
	got, err := store.GetAgentRegistration(ctx, reg.Name)
	require.NoError(t, err)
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
	_, err = store.GetAgentRegistration(ctx, duplicate.Name)
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, store.DeleteAgentRegistration(ctx, reg.Name))
	_, err = store.GetAgentRegistration(ctx, reg.Name)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestAgentRegistrationCreateAnswersATakenNameAsAlreadyExists checks a create whose name is taken
// fails with ErrAlreadyExists, both when the check finds the name and when another create takes it
// after the check, which the database's unique name refuses, rather than with a bare error.
func TestAgentRegistrationCreateAnswersATakenNameAsAlreadyExists(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	registration := func() *schemas.AgentRegistration {
		return &schemas.AgentRegistration{Name: "planner", AgentCardURL: "https://planner.example/card", Enabled: true}
	}
	require.NoError(t, store.CreateAgentRegistration(ctx, registration()))
	require.ErrorIs(t, store.CreateAgentRegistration(ctx, registration()), ErrAlreadyExists, "the check finds the name")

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
	err := store.CreateAgentRegistration(ctx, racer)
	require.True(t, raced, "the rival create ran between the check and the insert")
	require.ErrorIs(t, err, ErrAlreadyExists, "the database refuses the name")
}

func TestUpdateAgentRegistrationEncryptsUpdatedCredentials(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{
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
	}))

	updatedAt := now.Add(time.Minute)
	require.NoError(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{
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

	got, err := store.GetAgentRegistration(ctx, "encrypted-update")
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
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://old.example", Enabled: true, ForwardAcceptedCredential: true, VirtualKeyIDs: []string{"old"}, CreatedAt: created, UpdatedAt: created}))
	updated := time.Now().UTC()
	require.NoError(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://new.example", Enabled: false, VirtualKeyIDs: []string{"new-1", "new-2"}, CreatedAt: updated, UpdatedAt: updated}))
	got, err := store.GetAgentRegistration(ctx, "fixture")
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
	preserved, err := store.GetAgentRegistration(ctx, "fixture")
	require.NoError(t, err)
	require.Equal(t, "https://new.example", preserved.AgentCardURL)
	require.Equal(t, []string{"new-1", "new-2"}, preserved.VirtualKeyIDs)
	require.ErrorIs(t, store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "missing"}), ErrNotFound)
}

// grantNames extracts the agent names from a virtual key's serialized agent grants.
// The preload does not impose an ordering, so names are sorted here to keep
// assertions deterministic while comparing set membership.
func grantNames(vk *tables.TableVirtualKey) []string {
	names := make([]string, 0, len(vk.AgentGrants))
	for _, grant := range vk.AgentGrants {
		names = append(names, grant.AgentName)
	}
	sort.Strings(names)
	return names
}

func TestReplaceVirtualKeyAgentGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	vk := &tables.TableVirtualKey{ID: "vk-agent-grants", Name: "Agent Grants", Value: *schemas.NewSecretVar("vk-agent-grants-value"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	for _, name := range []string{"alpha", "beta"} {
		require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: name, AgentCardURL: "https://example.com/" + name, Enabled: true, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}))
	}

	require.NoError(t, store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, []string{"beta", "alpha"}))
	stored, err := store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "beta"}, grantNames(stored))
	alpha, err := store.GetAgentRegistration(ctx, "alpha")
	require.NoError(t, err)
	require.Equal(t, []string{vk.ID}, alpha.VirtualKeyIDs)

	for _, test := range []struct {
		name  string
		names []string
		text  string
	}{
		{name: "empty", names: []string{""}, text: "agent name cannot be empty"},
		{name: "duplicate", names: []string{"alpha", "alpha"}, text: "duplicate agent name: alpha"},
		{name: "unknown", names: []string{"missing"}, text: "agent names were not found: missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, test.names)
			require.ErrorIs(t, err, ErrInvalidAgentGrant)
			require.ErrorContains(t, err, test.text)
		})
	}
	stored, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "beta"}, grantNames(stored), "failed replacement must preserve existing grants")

	require.NoError(t, store.ReplaceVirtualKeyAgentGrants(ctx, vk.ID, []string{}))
	stored, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.Empty(t, grantNames(stored))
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
	got, err := store.GetAgentRegistration(ctx, reg.Name)
	require.NoError(t, err)
	require.Equal(t, reg.CredentialOrigins, got.CredentialOrigins)
	require.True(t, got.RequirePublicTarget)
	view := got.Redacted()
	view.CredentialOrigins[0] = "https://other.example.com"
	require.Equal(t, reg.CredentialOrigins, got.CredentialOrigins)
	got.CredentialOrigins = []string{}
	got.RequirePublicTarget = false
	require.NoError(t, store.UpdateAgentRegistration(ctx, got))
	reloaded, err := store.GetAgentRegistration(ctx, reg.Name)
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
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "hidden", AgentCardURL: "https://example.com/hidden", Enabled: true, CreatedAt: now, UpdatedAt: now}))
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "visible", AgentCardURL: "https://example.com/visible", Enabled: true, AllowByDefault: true, VirtualKeyIDs: []string{vk.ID}, CreatedAt: now, UpdatedAt: now}))

	scoped := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
		return db.Where("config_agent_registrations.allow_by_default = ?", true)
	})

	registrations, err := store.ListAgentRegistrations(scoped)
	require.NoError(t, err)
	require.Len(t, registrations, 1)
	require.Equal(t, "visible", registrations[0].Name)
	require.Equal(t, []string{vk.ID}, registrations[0].VirtualKeyIDs, "the scope narrows agents, not their grants")

	got, err := store.GetAgentRegistration(scoped, "visible")
	require.NoError(t, err)
	require.Equal(t, []string{vk.ID}, got.VirtualKeyIDs)
	_, err = store.GetAgentRegistration(scoped, "hidden")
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
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "off", AgentCardURL: "https://example.com", Enabled: false}))
	got, err := store.GetAgentRegistration(ctx, "off")
	require.NoError(t, err)
	require.False(t, got.Enabled, "a disabled create is stored disabled")
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "on", AgentCardURL: "https://example.com", Enabled: true}))
	got, err = store.GetAgentRegistration(ctx, "on")
	require.NoError(t, err)
	require.True(t, got.Enabled, "an enabled create is stored enabled")
}

// TestAgentAWSSigV4Persistence stores a signed agent: the settings are encrypted, read
// back intact with their references, are masked in the API view, and count as a change.
func TestAgentAWSSigV4Persistence(t *testing.T) {
	const externalID = "agent-external-secret"
	t.Setenv("AGENT_SIGV4_ROLE", "arn:aws:iam::123456789012:role/agent")
	ctx := context.Background()
	store := setupRDBTestStore(t)
	newRegistration := func() *schemas.AgentRegistration {
		return &schemas.AgentRegistration{
			Name: "signed", AgentCardURL: "https://example.com/card?qualifier=prod", Enabled: true,
			RuntimeAuth: &schemas.UpstreamAuth{
				Type: schemas.MCPAuthTypeAWSSigV4,
				AWSSigV4: &schemas.AWSSigV4Config{
					Region:      schemas.NewSecretVar("us-west-2"),
					Service:     "lambda",
					RoleARN:     schemas.NewSecretVar("env.AGENT_SIGV4_ROLE"),
					ExternalID:  schemas.NewSecretVar(externalID),
					SessionName: schemas.NewSecretVar("agent-session"),
				},
			},
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
	}
	reg := newRegistration()
	require.NoError(t, store.CreateAgentRegistration(ctx, reg))
	require.Equal(t, externalID, reg.RuntimeAuth.AWSSigV4.ExternalID.GetValue(), "saving must not encrypt the caller's copy")

	var raw struct{ RuntimeAuth string }
	require.NoError(t, store.DB().Table("config_agent_registrations").Select("runtime_auth").Where("name = ?", "signed").Scan(&raw).Error)
	require.Contains(t, raw.RuntimeAuth, "aws_sigv4")
	for _, secret := range []string{externalID, "us-west-2", "agent-session"} {
		require.NotContains(t, raw.RuntimeAuth, secret)
	}

	got, err := store.GetAgentRegistration(ctx, "signed")
	require.NoError(t, err)
	require.True(t, newRegistration().RuntimeAuth.AWSSigV4.Equal(got.RuntimeAuth.AWSSigV4))
	view := got.Redacted().RuntimeAuth.AWSSigV4
	require.Equal(t, "us-west-2", view.Region.GetValue())
	require.Equal(t, "env.AGENT_SIGV4_ROLE", view.RoleARN.GetRawRef())
	require.NotContains(t, view.RoleARN.GetValue(), "123456789012")
	require.NotContains(t, view.ExternalID.GetValue(), externalID)

	base, err := GenerateAgentRegistrationHash(newRegistration())
	require.NoError(t, err)
	for name, change := range map[string]func(*schemas.AWSSigV4Config){
		"region":       func(c *schemas.AWSSigV4Config) { c.Region = schemas.NewSecretVar("us-east-1") },
		"service":      func(c *schemas.AWSSigV4Config) { c.Service = "" },
		"role":         func(c *schemas.AWSSigV4Config) { c.RoleARN = nil },
		"external id":  func(c *schemas.AWSSigV4Config) { c.ExternalID = nil },
		"session name": func(c *schemas.AWSSigV4Config) { c.SessionName = schemas.NewSecretVar("agents") },
	} {
		changed := newRegistration()
		change(changed.RuntimeAuth.AWSSigV4)
		hash, err := GenerateAgentRegistrationHash(changed)
		require.NoError(t, err)
		require.NotEqual(t, base, hash, name)
	}
}

// TestAgentRegistrationHashIsStable pins the hash of an agent without SigV4. If it
// moved, an upgrade would reapply config.json over agents edited in the dashboard.
func TestAgentRegistrationHashIsStable(t *testing.T) {
	hash, err := GenerateAgentRegistrationHash(&schemas.AgentRegistration{
		Name: "fixture", AgentCardURL: "https://example.com/card", Enabled: true,
		RuntimeAuth: &schemas.UpstreamAuth{
			Type:    schemas.MCPAuthTypeHeaders,
			Headers: map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("token")},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "1df99fb597ffd21221cc273853e36e05771cac3392eee8db1251e2626e783d26", hash)
}
