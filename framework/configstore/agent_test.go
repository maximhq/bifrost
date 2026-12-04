package configstore

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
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

// The caller header lists round-trip through create and update, an explicit
// empty allowlist stays empty, and rows without the columns set read as the
// defaults.
func TestAgentCallerHeaderListsPersistence(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	reg := &schemas.AgentRegistration{Name: "caller-headers", AgentCardURL: "https://cards.example.com", Enabled: true, AllowedCallerHeaders: schemas.WhiteList{"x-tenant", "regex:^x-trace-.*$"}, DeniedCallerHeaders: schemas.BlackList{"authorization"}}
	require.NoError(t, store.CreateAgentRegistration(ctx, reg))
	got, err := store.GetAgentRegistration(ctx, reg.Name)
	require.NoError(t, err)
	require.Equal(t, reg.AllowedCallerHeaders, got.AllowedCallerHeaders)
	require.Equal(t, reg.DeniedCallerHeaders, got.DeniedCallerHeaders)

	got.AllowedCallerHeaders = schemas.WhiteList{}
	got.DeniedCallerHeaders = nil
	require.NoError(t, store.UpdateAgentRegistration(ctx, got))
	reloaded, err := store.GetAgentRegistration(ctx, reg.Name)
	require.NoError(t, err)
	require.NotNil(t, reloaded.AllowedCallerHeaders)
	require.Empty(t, reloaded.AllowedCallerHeaders, "an explicit empty allowlist is not read back as the default")
	require.Empty(t, reloaded.DeniedCallerHeaders)

	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "legacy", AgentCardURL: "https://cards.example.com"}))
	legacy, err := store.GetAgentRegistration(ctx, "legacy")
	require.NoError(t, err)
	require.Equal(t, schemas.WhiteList{"*"}, legacy.AllowedCallerHeaders, "a NULL allowlist reads as the default")
	require.Empty(t, legacy.DeniedCallerHeaders)
}

// The default caller header lists leave the hash unchanged, so an upgrade does
// not re-sync config.json agents; any other list changes it.
func TestAgentCallerHeaderListsHash(t *testing.T) {
	reg := &schemas.AgentRegistration{Name: "hash-lists", AgentCardURL: "https://cards.example.com"}
	legacy, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	reg.AllowedCallerHeaders = schemas.WhiteList{"*"}
	defaults, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.Equal(t, legacy, defaults)

	hashes := map[string]bool{legacy: true}
	for _, lists := range []struct {
		allowed schemas.WhiteList
		denied  schemas.BlackList
	}{
		{allowed: schemas.WhiteList{}},
		{allowed: schemas.WhiteList{"a,b"}},
		{allowed: schemas.WhiteList{"a", "b"}},
		{allowed: schemas.WhiteList{"*"}, denied: schemas.BlackList{"a"}},
	} {
		reg.AllowedCallerHeaders, reg.DeniedCallerHeaders = lists.allowed, lists.denied
		hash, err := GenerateAgentRegistrationHash(reg)
		require.NoError(t, err)
		require.False(t, hashes[hash], "lists %v / %v hash like another configuration", lists.allowed, lists.denied)
		hashes[hash] = true
	}
}

// An identity-provider client ID round-trips, stores NULL when empty, and is
// held by one agent at a time: another agent linking it is refused with the
// holder's name, while the holder can save it again and clear it.
func TestAgentIdPClientIDPersistenceAndConflicts(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	holder := &schemas.AgentRegistration{Name: "holder", AgentCardURL: "https://cards.example.com", Enabled: true, IdPClientID: "client-a"}
	require.NoError(t, store.CreateAgentRegistration(ctx, holder))
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "unlinked", AgentCardURL: "https://cards.example.com"}))
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "unlinked-too", AgentCardURL: "https://cards.example.com"}))

	got, err := store.GetAgentRegistration(ctx, "holder")
	require.NoError(t, err)
	require.Equal(t, "client-a", got.IdPClientID)
	unlinked, err := store.GetAgentRegistration(ctx, "unlinked")
	require.NoError(t, err)
	require.Empty(t, unlinked.IdPClientID)
	var nulls int64
	require.NoError(t, store.DB().Model(&tables.TableAgentRegistration{}).Where("idp_client_id IS NULL").Count(&nulls).Error)
	require.EqualValues(t, 2, nulls, "an empty client ID is stored as NULL, so unlinked agents do not collide")

	var inUse *ErrAgentIdPClientIDInUse
	err = store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "taker", AgentCardURL: "https://cards.example.com", IdPClientID: "client-a"})
	require.ErrorAs(t, err, &inUse)
	require.Equal(t, ErrAgentIdPClientIDInUse{ClientID: "client-a", AgentName: "holder"}, *inUse)
	require.EqualError(t, err, `client ID "client-a" is already linked to agent "holder"`)
	_, err = store.GetAgentRegistration(ctx, "taker")
	require.ErrorIs(t, err, ErrNotFound, "a refused create writes nothing")

	unlinked.IdPClientID = "client-a"
	err = store.UpdateAgentRegistration(ctx, unlinked)
	require.ErrorAs(t, err, &inUse)
	require.Equal(t, "holder", inUse.AgentName)

	require.NoError(t, store.UpdateAgentRegistration(ctx, got), "the holder saves its own client ID again")
	got.IdPClientID = ""
	require.NoError(t, store.UpdateAgentRegistration(ctx, got))
	cleared, err := store.GetAgentRegistration(ctx, "holder")
	require.NoError(t, err)
	require.Empty(t, cleared.IdPClientID)
	require.NoError(t, store.UpdateAgentRegistration(ctx, unlinked), "a cleared client ID can be linked by another agent")
	relinked, err := store.GetAgentRegistration(ctx, "unlinked")
	require.NoError(t, err)
	require.Equal(t, "client-a", relinked.IdPClientID)
}

// A write the unique index refuses, as when another writer linked the client
// after the check, reads as ErrAgentIdPClientIDInUse naming the holder.
func TestAgentIdPClientIDUniqueIndexViolationNamesTheHolder(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "holder", AgentCardURL: "https://cards.example.com", IdPClientID: "client-a"}))
	taker := &schemas.AgentRegistration{Name: "taker", AgentCardURL: "https://cards.example.com", IdPClientID: "client-a"}
	row := registrationToTable(taker)
	writeErr := store.DB().Create(&row).Error
	require.Error(t, writeErr)

	err := store.nameAgentIdPClientIDHolder(ctx, agentIdPClientIDWriteError(writeErr, taker))
	var inUse *ErrAgentIdPClientIDInUse
	require.ErrorAs(t, err, &inUse)
	require.Equal(t, ErrAgentIdPClientIDInUse{ClientID: "client-a", AgentName: "holder"}, *inUse)

	duplicateName := registrationToTable(&schemas.AgentRegistration{Name: "holder", AgentCardURL: "https://cards.example.com", IdPClientID: "client-b"})
	nameErr := store.DB().Create(&duplicateName).Error
	require.Error(t, nameErr)
	require.Equal(t, nameErr, agentIdPClientIDWriteError(nameErr, taker), "another unique violation is left as it is")
}

// A registration without a client ID keeps its hash, so an upgrade does not
// re-sync config.json agents; setting or changing one changes it.
func TestAgentIdPClientIDHash(t *testing.T) {
	reg := &schemas.AgentRegistration{Name: "hash-client", AgentCardURL: "https://cards.example.com"}
	unlinked, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	reg.IdPClientID = "client-a"
	first, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	reg.IdPClientID = "client-b"
	second, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.NotEqual(t, unlinked, first)
	require.NotEqual(t, first, second)
	reg.IdPClientID = ""
	again, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.Equal(t, unlinked, again)
}

// fillSecrets gives every SecretVar reachable from v a distinct value named
// after prefix, allocating the structs that hold them, and returns the values
// in walk order.
func fillSecrets(v reflect.Value, prefix string, values *[]string) {
	secretType := reflect.TypeOf(schemas.SecretVar{})
	next := func() string {
		value := fmt.Sprintf("%s-%d", prefix, len(*values))
		*values = append(*values, value)
		return value
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.Type().Elem() == secretType {
			v.Set(reflect.ValueOf(schemas.NewSecretVar(next())))
			return
		}
		if v.Type().Elem().Kind() != reflect.Struct {
			return
		}
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		fillSecrets(v.Elem(), prefix, values)
	case reflect.Struct:
		if v.Type() == secretType {
			v.Set(reflect.ValueOf(*schemas.NewSecretVar(next())))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillSecrets(v.Field(i), prefix, values)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillSecrets(v.Index(0), prefix, values)
	case reflect.Map:
		if v.Type().Elem() == secretType {
			v.Set(reflect.MakeMap(v.Type()))
			v.SetMapIndex(reflect.ValueOf("X-"+next()), reflect.ValueOf(*schemas.NewSecretVar((*values)[len(*values)-1])))
		}
	}
}

// secretValues returns the value of every SecretVar reachable from v, in the
// order fillSecrets walks them.
func secretValues(v reflect.Value) []string {
	secretType := reflect.TypeOf(schemas.SecretVar{})
	var values []string
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		if v.Type().Elem() == secretType {
			return []string{v.Interface().(*schemas.SecretVar).GetValue()}
		}
		return secretValues(v.Elem())
	case reflect.Struct:
		if v.Type() == secretType {
			secret := v.Interface().(schemas.SecretVar)
			return []string{secret.GetValue()}
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				values = append(values, secretValues(v.Field(i))...)
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			values = append(values, secretValues(v.Index(i))...)
		}
	case reflect.Map:
		if v.Type().Elem() == secretType {
			for _, key := range v.MapKeys() {
				secret := v.MapIndex(key).Interface().(schemas.SecretVar)
				values = append(values, secret.GetValue())
			}
		}
	}
	return values
}

// Every SecretVar an upstream auth can hold, including any added later, is
// deep-copied by the store, fully masked in management reads and audit, and
// encrypted at rest.
func TestEveryUpstreamAuthSecretIsClonedMaskedAndEncrypted(t *testing.T) {
	var secrets []string
	auth := &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange}
	fillSecrets(reflect.ValueOf(auth).Elem(), "secret", &secrets)
	require.NotNil(t, auth.TokenExchange, "the walk reaches the token_exchange block")
	require.NotNil(t, auth.PerUserOAuth, "the walk reaches the per_user_oauth block")
	require.Len(t, secrets, 13)
	require.Equal(t, secrets, secretValues(reflect.ValueOf(auth)))

	clone := cloneUpstreamAuth(auth)
	require.Equal(t, secrets, secretValues(reflect.ValueOf(clone)))
	var changed []string
	fillSecrets(reflect.ValueOf(clone).Elem(), "changed", &changed)
	require.Equal(t, secrets, secretValues(reflect.ValueOf(auth)), "changing the clone leaves the original")

	for _, value := range secretValues(reflect.ValueOf(auth.Redacted())) {
		require.Equal(t, "<REDACTED>", value)
	}

	ctx := context.Background()
	store := setupRDBTestStore(t)
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "every-secret", AgentCardURL: "https://example.com", Enabled: true, RuntimeAuth: auth, CreatedAt: now, UpdatedAt: now}))
	var raw struct {
		RuntimeAuth      string
		EncryptionStatus string
	}
	require.NoError(t, store.DB().Table("config_agent_registrations").Select("runtime_auth", "encryption_status").Where("name = ?", "every-secret").Scan(&raw).Error)
	require.Equal(t, tables.EncryptionStatusEncrypted, raw.EncryptionStatus)
	for _, secret := range secrets {
		require.NotContains(t, raw.RuntimeAuth, `"`+secret+`"`, "stored encrypted")
	}
	got, err := store.GetAgentRegistration(ctx, "every-secret")
	require.NoError(t, err)
	require.ElementsMatch(t, secrets, secretValues(reflect.ValueOf(got.RuntimeAuth)))
	require.Equal(t, auth.TokenExchange.Audience, got.RuntimeAuth.TokenExchange.Audience)
}

// An env or vault secret is stored as its reference alone, with encryption on or
// off, on create and on update, and a read resolves the reference again.
func TestUpstreamAuthSecretReferencesAreStoredWithoutTheirValue(t *testing.T) {
	secrets := map[string]string{
		"AGENT_REF_HEADER":          "resolved-header-value",
		"AGENT_REF_CLIENT_ID":       "resolved-exchange-client",
		"AGENT_REF_CLIENT_SECRET":   "resolved-exchange-secret",
		"AGENT_REF_RESOURCE_SECRET": "resolved-resource-secret",
		"AGENT_REF_OAUTH_SECRET":    "resolved-oauth-secret",
	}
	for name, value := range secrets {
		t.Setenv(name, value)
	}
	t.Setenv("AGENT_REF_USER_CLIENT", "resolved-user-client")
	t.Setenv("AGENT_REF_USER_SECRET", "resolved-user-secret")
	registration := func(name string) *schemas.AgentRegistration {
		now := time.Now().UTC()
		return &schemas.AgentRegistration{
			Name: name, AgentCardURL: "https://example.com", Enabled: true, CreatedAt: now, UpdatedAt: now,
			DiscoveryAuth: &schemas.UpstreamAuth{
				Type: schemas.MCPAuthTypeOauth,
				OAuth: &schemas.UpstreamOAuthConfig{
					TokenURL: "https://oauth.example/token", ClientID: schemas.NewSecretVar("literal-client"), ClientSecret: schemas.NewSecretVar("env.AGENT_REF_OAUTH_SECRET"),
				},
			},
			RuntimeAuth: &schemas.UpstreamAuth{
				Type:    schemas.MCPAuthTypeTokenExchange,
				Headers: map[string]schemas.SecretVar{"X-Agent-Key": *schemas.NewSecretVar("env.AGENT_REF_HEADER")},
				TokenExchange: &schemas.TokenExchangeConfig{
					Audience:             "api://agent",
					ClientID:             schemas.NewSecretVar("env.AGENT_REF_CLIENT_ID"),
					ClientSecret:         schemas.NewSecretVar("env.AGENT_REF_CLIENT_SECRET"),
					ResourceClientSecret: schemas.NewSecretVar("env.AGENT_REF_RESOURCE_SECRET"),
				},
			},
		}
	}
	for _, encrypted := range []bool{true, false} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) {
			if !encrypted {
				encrypt.Init("", bifrost.NewDefaultLogger(schemas.LogLevelInfo))
				t.Cleanup(func() { encrypt.Init(testEncryptionKey, bifrost.NewDefaultLogger(schemas.LogLevelInfo)) })
			}
			ctx := context.Background()
			store := setupRDBTestStore(t)
			reg := registration("secret-refs")
			require.NoError(t, store.CreateAgentRegistration(ctx, reg))
			require.Equal(t, "resolved-exchange-client", reg.RuntimeAuth.TokenExchange.ClientID.GetValue(), "the caller's registration keeps its resolved values")
			check := func(step string) {
				var raw struct {
					DiscoveryAuth string
					RuntimeAuth   string
				}
				require.NoError(t, store.DB().Table("config_agent_registrations").Select("discovery_auth", "runtime_auth").Where("name = ?", "secret-refs").Scan(&raw).Error)
				for name, value := range secrets {
					require.NotContains(t, raw.DiscoveryAuth+raw.RuntimeAuth, value, "%s: the resolved value of env.%s is not stored", step, name)
					require.Contains(t, raw.DiscoveryAuth+raw.RuntimeAuth, `"env.`+name+`"`, "%s: the reference is stored", step)
				}
				got, err := store.GetAgentRegistration(ctx, "secret-refs")
				require.NoError(t, err)
				header := got.RuntimeAuth.Headers["X-Agent-Key"]
				require.Equal(t, "resolved-header-value", header.GetValue(), step)
				require.Equal(t, "resolved-exchange-client", got.RuntimeAuth.TokenExchange.ClientID.GetValue(), step)
				require.Equal(t, "resolved-exchange-secret", got.RuntimeAuth.TokenExchange.ClientSecret.GetValue(), step)
				require.Equal(t, "resolved-resource-secret", got.RuntimeAuth.TokenExchange.ResourceClientSecret.GetValue(), step)
				require.Equal(t, "resolved-oauth-secret", got.DiscoveryAuth.OAuth.ClientSecret.GetValue(), step)
				require.Equal(t, "literal-client", got.DiscoveryAuth.OAuth.ClientID.GetValue(), step)
			}
			check("create")
			require.NoError(t, store.UpdateAgentRegistration(ctx, registration("secret-refs")))
			check("update")

			now := time.Now().UTC()
			perUser := func() *schemas.AgentRegistration {
				return &schemas.AgentRegistration{
					Name: "per-user-refs", AgentCardURL: "https://example.com", Enabled: true, CreatedAt: now, UpdatedAt: now,
					RuntimeAuth: &schemas.UpstreamAuth{
						Type:         schemas.MCPAuthTypePerUserOauth,
						PerUserOAuth: &schemas.AgentPerUserOAuth{ClientID: schemas.NewSecretVar("env.AGENT_REF_USER_CLIENT"), ClientSecret: schemas.NewSecretVar("env.AGENT_REF_USER_SECRET")},
					},
				}
			}
			for _, step := range []string{"create", "update"} {
				if step == "create" {
					require.NoError(t, store.CreateAgentRegistration(ctx, perUser()))
				} else {
					require.NoError(t, store.UpdateAgentRegistration(ctx, perUser()))
				}
				var raw string
				require.NoError(t, store.DB().Table("config_agent_registrations").Select("runtime_auth").Where("name = ?", "per-user-refs").Scan(&raw).Error)
				require.NotContains(t, raw, "resolved-user-client", step)
				require.NotContains(t, raw, "resolved-user-secret", step)
				require.Contains(t, raw, `"env.AGENT_REF_USER_CLIENT"`, step)
				require.Contains(t, raw, `"env.AGENT_REF_USER_SECRET"`, step)
				got, err := store.GetAgentRegistration(ctx, "per-user-refs")
				require.NoError(t, err)
				require.Equal(t, "resolved-user-client", got.RuntimeAuth.PerUserOAuth.ClientID.GetValue(), step)
				require.Equal(t, "resolved-user-secret", got.RuntimeAuth.PerUserOAuth.ClientSecret.GetValue(), step)
			}
		})
	}
}

// A registration without token_exchange hashes as before; adding the block or
// changing any of its fields changes the hash.
func TestAgentTokenExchangeHash(t *testing.T) {
	reg := &schemas.AgentRegistration{
		Name: "hash-exchange", AgentCardURL: "https://cards.example.com", Enabled: true,
		RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeOauth, OAuth: &schemas.UpstreamOAuthConfig{TokenURL: "https://auth.example/token", ClientID: schemas.NewSecretVar("client"), ClientSecret: schemas.NewSecretVar("secret")}},
	}
	existing, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.Equal(t, "3a00e86abe95ccffe74f6f09110a842e9ab0dba221965f048b33c69d1254967d", existing, "the hash of an agent without token_exchange is unchanged")

	reg.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{Audience: "api://agent", ClientID: schemas.NewSecretVar("exchange-app")}}
	hashes := map[string]bool{existing: true}
	for name, edit := range map[string]func(*schemas.TokenExchangeConfig){
		"block":                    func(*schemas.TokenExchangeConfig) {},
		"audience":                 func(c *schemas.TokenExchangeConfig) { c.Audience = "api://other" },
		"client_id":                func(c *schemas.TokenExchangeConfig) { c.ClientID = schemas.NewSecretVar("other-app") },
		"client_secret":            func(c *schemas.TokenExchangeConfig) { c.ClientSecret = schemas.NewSecretVar("secret") },
		"use_idp_credentials":      func(c *schemas.TokenExchangeConfig) { c.UseIdPCredentials = true },
		"scopes":                   func(c *schemas.TokenExchangeConfig) { c.Scopes = []string{"read"} },
		"authorization_server_url": func(c *schemas.TokenExchangeConfig) { c.AuthorizationServerURL = schemas.Ptr("https://as.example") },
		"profile":                  func(c *schemas.TokenExchangeConfig) { c.Profile = schemas.TokenExchangeProfileIDJAG },
		"resource":                 func(c *schemas.TokenExchangeConfig) { c.Resource = "urn:agent" },
		"resource_token_endpoint": func(c *schemas.TokenExchangeConfig) {
			c.ResourceTokenEndpoint = schemas.Ptr("https://as.example/token")
		},
		"resource_client_id":          func(c *schemas.TokenExchangeConfig) { c.ResourceClientID = schemas.NewSecretVar("resource-app") },
		"resource_client_secret":      func(c *schemas.TokenExchangeConfig) { c.ResourceClientSecret = schemas.NewSecretVar("resource-secret") },
		"resource_private_key":        func(c *schemas.TokenExchangeConfig) { c.ResourcePrivateKey = schemas.NewSecretVar("key") },
		"resource_key_id":             func(c *schemas.TokenExchangeConfig) { c.ResourceKeyID = "kid" },
		"resource_signing_algorithm":  func(c *schemas.TokenExchangeConfig) { c.ResourceSigningAlgorithm = "ES256" },
		"resource_assertion_audience": func(c *schemas.TokenExchangeConfig) { c.ResourceAssertionAudience = "https://as.example" },
		"resource_client_auth_method": func(c *schemas.TokenExchangeConfig) { c.ResourceClientAuthMethod = "client_secret_post" },
	} {
		original := reg.RuntimeAuth.TokenExchange
		reg.RuntimeAuth.TokenExchange = original.Clone()
		edit(reg.RuntimeAuth.TokenExchange)
		hash, err := GenerateAgentRegistrationHash(reg)
		require.NoError(t, err)
		require.False(t, hashes[hash], "%s hashes like another configuration", name)
		hashes[hash] = true
		reg.RuntimeAuth.TokenExchange = original
	}
}

// A registration without per_user_oauth keeps its pinned hash; adding the
// block or changing any of its fields changes the hash.
func TestAgentPerUserOAuthHash(t *testing.T) {
	reg := &schemas.AgentRegistration{
		Name: "hash-exchange", AgentCardURL: "https://cards.example.com", Enabled: true,
		RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeOauth, OAuth: &schemas.UpstreamOAuthConfig{TokenURL: "https://auth.example/token", ClientID: schemas.NewSecretVar("client"), ClientSecret: schemas.NewSecretVar("secret")}},
	}
	existing, err := GenerateAgentRegistrationHash(reg)
	require.NoError(t, err)
	require.Equal(t, "3a00e86abe95ccffe74f6f09110a842e9ab0dba221965f048b33c69d1254967d", existing, "the hash of an agent without per_user_oauth is unchanged")

	reg.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: &schemas.AgentPerUserOAuth{}}
	hashes := map[string]bool{existing: true}
	for name, edit := range map[string]func(*schemas.AgentPerUserOAuth){
		"block":                             func(*schemas.AgentPerUserOAuth) {},
		"client_id":                         func(c *schemas.AgentPerUserOAuth) { c.ClientID = schemas.NewSecretVar("app") },
		"client_secret":                     func(c *schemas.AgentPerUserOAuth) { c.ClientSecret = schemas.NewSecretVar("secret") },
		"authorize_url":                     func(c *schemas.AgentPerUserOAuth) { c.AuthorizeURL = "https://as.example/authorize" },
		"token_url":                         func(c *schemas.AgentPerUserOAuth) { c.TokenURL = "https://as.example/token" },
		"registration_url":                  func(c *schemas.AgentPerUserOAuth) { c.RegistrationURL = "https://as.example/register" },
		"scopes":                            func(c *schemas.AgentPerUserOAuth) { c.Scopes = []string{"read"} },
		"resource":                          func(c *schemas.AgentPerUserOAuth) { c.Resource = "https://agent.example" },
		"use_client_metadata_document":      func(c *schemas.AgentPerUserOAuth) { c.UseClientMetadataDocument = true },
		"authorization_server_metadata_url": func(c *schemas.AgentPerUserOAuth) { c.AuthorizationServerMetadataURL = "https://as.example/metadata" },
	} {
		original := reg.RuntimeAuth.PerUserOAuth
		reg.RuntimeAuth.PerUserOAuth = original.Clone()
		edit(reg.RuntimeAuth.PerUserOAuth)
		hash, err := GenerateAgentRegistrationHash(reg)
		require.NoError(t, err)
		require.False(t, hashes[hash], "%s hashes like another configuration", name)
		hashes[hash] = true
		reg.RuntimeAuth.PerUserOAuth = original
	}
}

// seedAgentOauthState stores, for agent "tasks" and for an MCP client of the
// same name, a prepared client, a pending sign-in, and an active credential for
// a user and for a virtual key.
func seedAgentOauthState(t *testing.T, store *RDBConfigStore) {
	t.Helper()
	ctx := context.Background()
	user, vk := "user-1", "vk-1"
	expires := time.Now().Add(time.Hour)
	for _, upstream := range []schemas.UpstreamRef{schemas.AgentRef("tasks"), schemas.MCPClientRef("tasks")} {
		configID := "mcp-config"
		if upstream.Kind == schemas.UpstreamKindAgent {
			configID = tables.AgentOAuthConfigID("tasks")
		}
		require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{ID: configID, RedirectURI: "https://gateway/api/oauth/callback", Status: "authorized"}))
		for mode, owner := range map[schemas.MCPAuthMode]*string{schemas.MCPAuthModeUser: &user, schemas.MCPAuthModeVK: &vk} {
			id := string(upstream.Kind) + "-" + string(mode)
			token := &tables.TableMCPOauthToken{ID: id, AuthMode: string(mode), Status: "active", AccessToken: "access-" + id, TokenType: "Bearer", OauthConfigID: configID}
			flow := &tables.TableMCPOauthFlow{ID: id, State: "state-" + id, RedirectURI: "https://gateway/api/oauth/callback", CodeVerifier: "verifier", FlowMode: string(mode), Status: "pending", ExpiresAt: expires, OauthConfigID: configID}
			if mode == schemas.MCPAuthModeUser {
				token.UserID, flow.UserID = owner, owner
			} else {
				token.VirtualKeyID, flow.VirtualKeyID = owner, owner
			}
			token.SetUpstream(upstream)
			flow.SetUpstream(upstream)
			require.NoError(t, store.CreateOauthToken(ctx, token))
			require.NoError(t, store.CreateOauthUserSession(ctx, flow))
		}
	}
}

// agentOauthState reads what seedAgentOauthState wrote: whether each prepared
// client and flow exists, and each credential's status ("" once deleted).
func agentOauthState(t *testing.T, store *RDBConfigStore) map[string]string {
	t.Helper()
	ctx := context.Background()
	state := map[string]string{}
	for _, id := range []string{tables.AgentOAuthConfigID("tasks"), "mcp-config"} {
		config, err := store.GetOauthConfigByID(ctx, id)
		require.NoError(t, err)
		state["config "+id] = strconv.FormatBool(config != nil)
	}
	for _, id := range []string{"agent-user", "agent-vk", "mcp_client-user", "mcp_client-vk"} {
		token, err := store.GetOauthTokenByID(ctx, id)
		require.NoError(t, err)
		state["token "+id] = ""
		if token != nil {
			state["token "+id] = token.Status
			require.Equal(t, schemas.UpstreamRef{Kind: schemas.UpstreamKind(strings.Split(id, "-")[0]), ID: "tasks"}, token.Upstream(), "a credential keeps its upstream")
		}
		flow, err := store.GetOauthUserSessionByID(ctx, id)
		require.NoError(t, err)
		state["flow "+id] = strconv.FormatBool(flow != nil)
	}
	return state
}

// A registration write clears the agent's per-user OAuth state in its own
// transaction: changing a per_user_oauth input keeps the credentials, marked
// needs_reauth, while moving off per_user_oauth, to another card URL, or
// deleting the agent deletes them. Sign-ins and the prepared client go either
// way, an unchanged block or an agent that never used per_user_oauth keeps
// everything, creating an agent clears what one of the same name left, and an
// MCP client of the same name is never touched.
func TestAgentRegistrationWritesClearAgentOauthState(t *testing.T) {
	untouched := map[string]string{
		"config agent:tasks": "true", "config mcp-config": "true",
		"token agent-user": "active", "token agent-vk": "active", "token mcp_client-user": "active", "token mcp_client-vk": "active",
		"flow agent-user": "true", "flow agent-vk": "true", "flow mcp_client-user": "true", "flow mcp_client-vk": "true",
	}
	cleared := func(tokenStatus string) map[string]string {
		state := maps.Clone(untouched)
		state["config agent:tasks"] = "false"
		state["token agent-user"], state["token agent-vk"] = tokenStatus, tokenStatus
		state["flow agent-user"], state["flow agent-vk"] = "false", "false"
		return state
	}
	perUserOAuth := func(scopes ...string) *schemas.UpstreamAuth {
		return &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: &schemas.AgentPerUserOAuth{ClientID: schemas.NewSecretVar("app"), Scopes: scopes}}
	}
	for _, test := range []struct {
		name    string
		created *schemas.UpstreamAuth
		write   func(*RDBConfigStore, *schemas.AgentRegistration) error
		want    map[string]string
	}{
		{"unchanged block", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = perUserOAuth("read")
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, untouched},
		{"missing block read as empty", &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth}, func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: &schemas.AgentPerUserOAuth{}}
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, untouched},
		{"reordered scopes", perUserOAuth("read", "write"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = perUserOAuth("write", "read")
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, untouched},
		{"changed input", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = perUserOAuth("read", "write")
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, cleared("needs_reauth")},
		{"moved to another card URL", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.AgentCardURL, reg.RuntimeAuth = "https://other.example/card", perUserOAuth("read")
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, cleared("")},
		{"never per_user_oauth", &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeNone}, func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = perUserOAuth("read")
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, untouched},
		{"created again after a delete", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			if err := store.DB().Delete(&tables.TableAgentRegistration{}, "name = ?", reg.Name).Error; err != nil {
				return err
			}
			return store.CreateAgentRegistration(context.Background(), reg)
		}, cleared("")},
		{"switched to another type", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			reg.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"X-Key": *schemas.NewSecretVar("v")}}
			return store.UpdateAgentRegistration(context.Background(), reg)
		}, cleared("")},
		{"agent deleted", perUserOAuth("read"), func(store *RDBConfigStore, reg *schemas.AgentRegistration) error {
			return store.DeleteAgentRegistration(context.Background(), reg.Name)
		}, cleared("")},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := setupRDBTestStore(t)
			now := time.Now().UTC()
			reg := &schemas.AgentRegistration{Name: "tasks", AgentCardURL: "https://agent.example/card", Enabled: true, RuntimeAuth: test.created, CreatedAt: now, UpdatedAt: now}
			require.NoError(t, store.CreateAgentRegistration(context.Background(), reg))
			seedAgentOauthState(t, store)
			require.Equal(t, untouched, agentOauthState(t, store))

			require.NoError(t, test.write(store, reg))
			require.Equal(t, test.want, agentOauthState(t, store))
		})
	}
}

// Clearing an agent's OAuth state removes its prepared client's secret from
// the vault along with the row.
func TestAgentOauthClientSecretLeavesTheVault(t *testing.T) {
	ctx := context.Background()
	stored, removed := stubVaultHooks(t)
	store := setupRDBTestStore(t)
	RegisterVaultCallbacks(store.DB())
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "tasks", AgentCardURL: "https://agent.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now,
		RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: &schemas.AgentPerUserOAuth{}}}))
	require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{ID: tables.AgentOAuthConfigID("tasks"), ClientSecret: schemas.NewSecretVar("registered-secret"),
		RedirectURI: "https://gateway/api/oauth/callback", Status: "authorized"}))
	var secretPath string
	for path, value := range stored {
		if value == "registered-secret" {
			secretPath = path
		}
	}
	require.NotEmpty(t, secretPath, "fixture check: the client secret went to the vault")

	// An update that fails after clearing the state rolls the client back, so its secret stays.
	settings := &schemas.AgentPerUserOAuth{Scopes: []string{"other"}}
	err := store.UpdateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "tasks", AgentCardURL: "https://agent.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now,
		RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: settings}, VirtualKeyIDs: []string{"no-such-key"}})
	require.Error(t, err)
	client, err := store.GetOauthConfigByID(ctx, tables.AgentOAuthConfigID("tasks"))
	require.NoError(t, err)
	require.NotNil(t, client, "fixture check: the failed update rolled the client back")
	require.NotContains(t, *removed, secretPath, "a rolled-back clear keeps the secret")

	// A client stored again under the same ID owns the vault path, so a late cleanup leaves it.
	store.removeAgentClientSecrets(ctx, "tasks", []tables.TableOauthConfig{*client})
	require.NotContains(t, *removed, secretPath, "a stored client keeps its secret")

	require.NoError(t, store.DeleteAgentRegistration(ctx, "tasks"))
	require.Contains(t, *removed, secretPath)
	require.ErrorIs(t, store.DeleteAgentRegistration(ctx, "tasks"), ErrNotFound)
}

// CreateAgentOauthClient stores a prepared client only while the agent has
// the card URL and per_user_oauth settings it was prepared from.
func TestCreateAgentOauthClientChecksTheRegistration(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	now := time.Now().UTC()
	settings := &schemas.AgentPerUserOAuth{ClientID: schemas.NewSecretVar("app"), Scopes: []string{"read"}}
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "tasks", AgentCardURL: "https://agent.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now,
		RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: settings}}))
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "plain", AgentCardURL: "https://agent.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now}))
	client := func(name string) *tables.TableOauthConfig {
		return &tables.TableOauthConfig{ID: tables.AgentOAuthConfigID(name), RedirectURI: "https://gateway/api/oauth/callback", Status: "authorized"}
	}
	for _, test := range []struct {
		name, agent, cardURL string
		settings             *schemas.AgentPerUserOAuth
	}{
		{"other settings", "tasks", "https://agent.example/card", &schemas.AgentPerUserOAuth{ClientID: schemas.NewSecretVar("app"), Scopes: []string{"write"}}},
		{"other card URL", "tasks", "https://other.example/card", settings},
		{"not per_user_oauth", "plain", "https://agent.example/card", nil},
		{"no agent", "missing", "https://agent.example/card", settings},
	} {
		require.ErrorIs(t, store.CreateAgentOauthClient(ctx, test.agent, test.cardURL, test.settings, client(test.agent)), ErrAgentSettingsChanged, test.name)
		stored, err := store.GetOauthConfigByID(ctx, tables.AgentOAuthConfigID(test.agent))
		require.NoError(t, err)
		require.Nil(t, stored, test.name)
	}
	require.NoError(t, store.CreateAgentOauthClient(ctx, "tasks", "https://agent.example/card", settings.Clone(), client("tasks")))
	stored, err := store.GetOauthConfigByID(ctx, tables.AgentOAuthConfigID("tasks"))
	require.NoError(t, err)
	require.NotNil(t, stored)
}

// Re-registering a per_user_oauth agent's client deletes the client and its
// pending sign-ins and asks every caller to sign in again, leaving an MCP
// client of the same name alone; an agent without per_user_oauth, or none,
// answers ErrNotFound and changes nothing.
func TestResetAgentOauthClient(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	now := time.Now().UTC()
	register := func(name string, auth *schemas.UpstreamAuth) {
		require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: name, AgentCardURL: "https://agent.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now, RuntimeAuth: auth}))
	}
	register("plain", nil)
	register("tasks", &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth})
	seedAgentOauthState(t, store)

	require.ErrorIs(t, store.ResetAgentOauthClient(ctx, "plain"), ErrNotFound)
	require.ErrorIs(t, store.ResetAgentOauthClient(ctx, "missing"), ErrNotFound)
	require.NoError(t, store.ResetAgentOauthClient(ctx, "tasks"))
	require.Equal(t, map[string]string{
		"config agent:tasks": "false", "config mcp-config": "true",
		"token agent-user": "needs_reauth", "token agent-vk": "needs_reauth", "flow agent-user": "false", "flow agent-vk": "false",
		"token mcp_client-user": "active", "token mcp_client-vk": "active", "flow mcp_client-user": "true", "flow mcp_client-vk": "true",
	}, agentOauthState(t, store))
	token, err := store.GetOauthTokenByID(ctx, "agent-user")
	require.NoError(t, err)
	require.Equal(t, "an administrator re-registered the agent's OAuth client", token.StatusReason)
}

// Agent connections list only agent rows, by agent, owner and status; a
// pending sign-in is listed only for a binding without a connection.
func TestListAgentOauthConnections(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	seedAgentOauthState(t, store)
	newcomer := "user-2"
	require.NoError(t, store.CreateOauthUserSession(ctx, func() *tables.TableMCPOauthFlow {
		flow := &tables.TableMCPOauthFlow{ID: "notes-user-2", State: "state-notes", RedirectURI: "https://gateway/api/oauth/callback", CodeVerifier: "verifier", FlowMode: "user", UserID: &newcomer, Status: "pending", ExpiresAt: time.Now().Add(time.Hour), OauthConfigID: tables.AgentOAuthConfigID("notes")}
		flow.SetUpstream(schemas.AgentRef("notes"))
		return flow
	}()))
	ids := func(filter AgentOauthConnectionsFilter) ([]string, []string) {
		tokens, flows, err := store.ListAgentOauthConnections(ctx, filter)
		require.NoError(t, err)
		var tokenIDs, flowIDs []string
		for _, token := range tokens {
			tokenIDs = append(tokenIDs, token.ID)
		}
		for _, flow := range flows {
			flowIDs = append(flowIDs, flow.ID)
		}
		slices.Sort(tokenIDs)
		return tokenIDs, flowIDs
	}
	for _, test := range []struct {
		name          string
		filter        AgentOauthConnectionsFilter
		tokens, flows []string
	}{
		{"everything", AgentOauthConnectionsFilter{}, []string{"agent-user", "agent-vk"}, []string{"notes-user-2"}},
		{"one agent", AgentOauthConnectionsFilter{AgentNames: []string{"tasks"}}, []string{"agent-user", "agent-vk"}, nil},
		{"one user", AgentOauthConnectionsFilter{UserIDs: []string{"user-1"}}, []string{"agent-user"}, nil},
		{"one virtual key", AgentOauthConnectionsFilter{VirtualKeyIDs: []string{"vk-1"}}, []string{"agent-vk"}, nil},
		{"virtual keys", AgentOauthConnectionsFilter{AuthModes: []string{"vk"}}, []string{"agent-vk"}, nil},
		{"active only", AgentOauthConnectionsFilter{Statuses: []string{"active"}}, []string{"agent-user", "agent-vk"}, nil},
		{"pending only", AgentOauthConnectionsFilter{Statuses: []string{"pending"}}, nil, []string{"notes-user-2"}},
	} {
		tokens, flows := ids(test.filter)
		require.Equal(t, test.tokens, tokens, test.name)
		require.Equal(t, test.flows, flows, test.name)
	}
}
