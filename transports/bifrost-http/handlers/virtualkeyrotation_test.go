package handlers

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// rotationTestGovernanceManager is a governance manager whose virtual key reload
// fails with reloadErr when one is set, which is all RotateVirtualKey needs here.
type rotationTestGovernanceManager struct {
	pricingOverrideTestGovernanceManager
	reloadErr error // when set, the reload fails with it
}

func (m rotationTestGovernanceManager) ReloadVirtualKey(context.Context, string, ...livestore.RefreshOption) error {
	return m.reloadErr
}

func newRotationTestStore(t *testing.T) *configstore.RDBConfigStore {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, testLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(context.Background()) })
	rdb, ok := store.(*configstore.RDBConfigStore)
	require.True(t, ok, "sqlite config store is the RDB implementation")
	return rdb
}

func seedRotationRefreshToken(t *testing.T, store *configstore.RDBConfigStore, id, bfMode, bfSub string) {
	t.Helper()
	require.NoError(t, store.DB().Create(&configstoreTables.TableOAuth2RefreshToken{
		ID:        id,
		TokenHash: "hash-" + id,
		FamilyID:  "family-" + id,
		ClientID:  "client",
		BfMode:    bfMode,
		BfSub:     bfSub,
		Scope:     "mcp",
		Resource:  "https://bifrost.test/mcp",
		CreatedAt: time.Now(),
	}).Error)
}

// TestRotateVirtualKeyRevokesItsOAuthGrants: a vk-mode MCP OAuth grant is bound
// to the key's row id, so it is only as retired as the rotation makes it. Rotating
// the value revokes every grant that key minted; grants of other keys and of
// other identity modes are untouched.
func TestRotateVirtualKeyRevokesItsOAuthGrants(t *testing.T) {
	store := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	for _, id := range []string{"vk-rotated", "vk-other"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
			ID:       id,
			Name:     id,
			Value:    *schemas.NewSecretVar("sk-bf-" + id),
			IsActive: &active,
		}))
	}
	seedRotationRefreshToken(t, store, "grant-1", string(schemas.MCPAuthModeVK), "vk-rotated")
	seedRotationRefreshToken(t, store, "grant-2", string(schemas.MCPAuthModeVK), "vk-rotated")
	seedRotationRefreshToken(t, store, "grant-other-key", string(schemas.MCPAuthModeVK), "vk-other")
	seedRotationRefreshToken(t, store, "grant-user", string(schemas.MCPAuthModeUser), "vk-rotated")

	// A consented, not yet exchanged authorization code for the rotated key.
	require.NoError(t, store.DB().Create(&configstoreTables.TableOAuth2AuthorizeRequest{
		ID: "ar-rotated", ClientID: "client", RedirectURI: "http://127.0.0.1/cb", State: "s", Scope: "mcp",
		Resource: "https://bifrost.test/mcp", CodeChallenge: "ch", CodeChallengeMethod: "S256",
		Status: configstoreTables.OAuth2AuthorizeRequestStatusConsented, CodeHash: schemas.Ptr("code-rotated"),
		BfMode: string(schemas.MCPAuthModeVK), BfSub: "vk-rotated",
		ExpiresAt: time.Now().Add(time.Minute), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}).Error)

	rotator, err := NewVirtualKeyRotator(store, pricingOverrideTestGovernanceManager{}, livestoretest.Loaded(t))
	require.NoError(t, err)
	rotated, err := rotator.RotateVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)

	// The pending code cannot be exchanged for a fresh grant under the new value.
	err = store.ConsumeOAuth2AuthorizeRequest(ctx, "ar-rotated", &configstoreTables.TableOAuth2RefreshToken{
		ID: "grant-late", TokenHash: "hash-grant-late", FamilyID: "ar-rotated", ClientID: "client",
		BfMode: string(schemas.MCPAuthModeVK), BfSub: "vk-rotated", Scope: "mcp", Resource: "https://bifrost.test/mcp", CreatedAt: time.Now(),
	})
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	assert.NotEqual(t, "sk-bf-vk-rotated", rotated.Value.GetValue(), "the value is rotated as before")

	// Both of the rotated key's grants are revoked...
	_, err = store.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-1")
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	_, err = store.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-2")
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	// ...and the rows are kept as revoked rather than deleted, so replay detection still works.
	revoked, err := store.GetOAuth2RefreshTokenByHashAny(ctx, "hash-grant-1")
	require.NoError(t, err)
	assert.NotNil(t, revoked.RevokedAt)

	// Another key's grant and a user-mode grant survive.
	_, err = store.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-other-key")
	require.NoError(t, err)
	_, err = store.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-user")
	require.NoError(t, err)
}

// TestRotateVirtualKeyLeavesKeyUntouchedWhenGrantRevocationFails: grant revocation
// runs before the key value is persisted, so a store failure there leaves the key,
// the database and in-memory governance exactly as they were.
func TestRotateVirtualKeyLeavesKeyUntouchedWhenGrantRevocationFails(t *testing.T) {
	SetLogger(&mockLogger{})
	active := true
	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "Production", Value: *schemas.NewSecretVar("sk-bf-old"), IsActive: &active},
		},
		revokeErr: errors.New("grants table unavailable"),
	}
	manager := &mockRotateGovernanceManager{}

	rotator, err := NewVirtualKeyRotator(store, manager, livestoretest.Loaded(t))
	require.NoError(t, err)
	_, err = rotator.RotateVirtualKey(context.Background(), "vk-1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "grants table unavailable")
	assert.Equal(t, 0, store.updates, "the key value must not be persisted when its grants could not be revoked")
	assert.Equal(t, "sk-bf-old", store.virtualKeys["vk-1"].Value.GetValue())
}

// failingUpdateStore is a real SQLite config store whose virtual-key update fails, standing in for
// any write error that lands after grant revocation has already run.
type failingUpdateStore struct {
	*configstore.RDBConfigStore
}

func (s failingUpdateStore) RotateVirtualKeyValue(context.Context, string, string, time.Duration, ...*gorm.DB) (*configstoreTables.TableVirtualKey, error) {
	return nil, errors.New("virtual key write failed")
}

// TestRotateVirtualKeyRollsBackGrantRevocationWhenKeyUpdateFails: revoking the key's grants and
// storing its new value commit together. If the key cannot be stored, the grants are not revoked
// either, so the database never holds the old key with its grants gone.
func TestRotateVirtualKeyRollsBackGrantRevocationWhenKeyUpdateFails(t *testing.T) {
	rdb := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	require.NoError(t, rdb.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-rotated", Name: "vk-rotated", Value: *schemas.NewSecretVar("sk-bf-vk-rotated"), IsActive: &active,
	}))
	seedRotationRefreshToken(t, rdb, "grant-1", string(schemas.MCPAuthModeVK), "vk-rotated")

	store := failingUpdateStore{rdb}
	rotator, err := NewVirtualKeyRotator(store, pricingOverrideTestGovernanceManager{}, livestoretest.Loaded(t))
	require.NoError(t, err)
	_, err = rotator.RotateVirtualKey(ctx, "vk-rotated")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "virtual key write failed")
	_, err = rdb.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-1")
	assert.NoError(t, err, "the grant must survive a rotation that did not store the new key")
	stored, err := rdb.GetVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)
	assert.Equal(t, "sk-bf-vk-rotated", stored.Value.GetValue())
}

// writeAfterReadStore is a real SQLite config store that runs afterRead once, right after
// the rotator has read the key and before it writes: the window in which another admin
// request can commit.
type writeAfterReadStore struct {
	*configstore.RDBConfigStore
	afterRead     func()
	reads         int
	failReadBacks int // how many reads after the first fail with a passing error; -1 fails them all for good
}

func (s *writeAfterReadStore) GetVirtualKey(ctx context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	s.reads++
	if s.reads > 1 && s.failReadBacks < 0 {
		// A row this version cannot read: reading again cannot change that, so the read back
		// gives up at once, with no deadline on the test to make it.
		return nil, fmt.Errorf("read back failed: %w", configstore.ErrConfigUnreadable)
	}
	if s.reads > 1 && s.reads-1 <= s.failReadBacks {
		return nil, errors.New("read back failed")
	}
	vk, err := s.RDBConfigStore.GetVirtualKey(ctx, id)
	if hook := s.afterRead; hook != nil {
		s.afterRead = nil
		hook()
	}
	return vk, err
}

// TestRotateVirtualKeyKeepsAConcurrentDeactivation: an admin switches the key off after
// the rotation has read it and before the rotation writes. Rotation owns the value and the
// grace-period fields only, so the key is still inactive afterwards (and keeps the other
// fields that update changed), and the value is rotated all the same.
func TestRotateVirtualKeyKeepsAConcurrentDeactivation(t *testing.T) {
	rdb := newRotationTestStore(t)
	ctx := context.Background()
	require.NoError(t, rdb.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-rotated", Name: "vk-rotated", Description: "before", Value: *schemas.NewSecretVar("sk-bf-vk-rotated"), IsActive: schemas.Ptr(true),
	}))

	store := &writeAfterReadStore{RDBConfigStore: rdb}
	store.afterRead = func() {
		// What PUT /api/governance/virtual-keys/{id} does with {"is_active": false}.
		vk, err := rdb.GetVirtualKey(ctx, "vk-rotated")
		require.NoError(t, err)
		vk.IsActive = schemas.Ptr(false)
		vk.Description = "switched off"
		require.NoError(t, rdb.UpdateVirtualKey(ctx, vk))
	}

	rotator, err := NewVirtualKeyRotator(store, rotationTestGovernanceManager{}, livestoretest.Loaded(t))
	require.NoError(t, err)
	rotated, err := rotator.RotateVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)
	require.Nil(t, store.afterRead, "the deactivation ran inside the rotation")

	stored, err := rdb.GetVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)
	assert.False(t, stored.IsActiveValue(), "rotation must not switch the key back on")
	assert.Equal(t, "switched off", stored.Description, "rotation must not write back fields it did not change")
	assert.NotEqual(t, "sk-bf-vk-rotated", stored.Value.GetValue(), "the value is rotated")
	assert.Equal(t, rotated.Value.GetValue(), stored.Value.GetValue())
	require.NotNil(t, stored.RotatedAt)
	assert.False(t, rotated.IsActiveValue(), "the rotation answers with the key as stored")
}

// TestRotateVirtualKeyAnswersWithTheStoredRowWhenTheReloadFails: the same concurrent
// update, followed by a failed in-memory reload. The answer is then built without the
// manager: the key read again from the store after the commit, so it carries the other
// request's changes and the relations as stored. That read is retried, so one that fails
// once still answers from the store. When it cannot succeed, the answer is the row the
// rotation stored with the relations of the first read. All three carry the same columns
// here; they differ only in where the relations come from.
func TestRotateVirtualKeyAnswersWithTheStoredRowWhenTheReloadFails(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failReadBacks int // how many reads after the first fail; -1 is all of them
		wantReads     int
	}{
		{name: "read back after the commit", wantReads: 2},
		{name: "a read back that fails once is retried", failReadBacks: 1, wantReads: 3},
		{name: "the read back cannot succeed", failReadBacks: -1, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) { rotateWithAFailedReload(t, tc.failReadBacks, tc.wantReads) })
	}
}

func rotateWithAFailedReload(t *testing.T, failReadBacks, wantReads int) {
	rdb := newRotationTestStore(t)
	ctx := context.Background()
	for _, name := range []string{"whole-relay", "scoped-relay"} {
		require.NoError(t, rdb.DB().Create(&configstoreTables.TableRelay{Name: name, ConfigJSON: "{}"}).Error)
	}
	require.NoError(t, rdb.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-rotated", Name: "vk-rotated", Description: "before", Value: *schemas.NewSecretVar("sk-bf-vk-rotated"), IsActive: schemas.Ptr(true),
		RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{
			{VirtualKeyID: "vk-rotated", RelayName: "whole-relay", Routes: schemas.WhiteList{"*"}},
			{VirtualKeyID: "vk-rotated", RelayName: "scoped-relay", Routes: schemas.WhiteList{"00000000-0000-4000-8000-000000000001"}},
		},
	}))
	require.NoError(t, rdb.CreateVirtualKeyProviderConfig(ctx, &configstoreTables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-rotated", Provider: "openai",
	}))
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)

	store := &writeAfterReadStore{RDBConfigStore: rdb, failReadBacks: failReadBacks}
	store.afterRead = func() {
		vk, err := rdb.GetVirtualKey(ctx, "vk-rotated")
		require.NoError(t, err)
		vk.IsActive = schemas.Ptr(false)
		vk.Description = "switched off"
		vk.ExpiresAt = &expiry
		require.NoError(t, rdb.UpdateVirtualKey(ctx, vk))
	}

	manager := rotationTestGovernanceManager{reloadErr: errors.New("reload failed")}
	rotator, err := NewVirtualKeyRotator(store, manager, livestoretest.Loaded(t))
	require.NoError(t, err)
	rotated, err := rotator.RotateVirtualKey(ctx, "vk-rotated")
	require.True(t, lib.IsSavedNotApplied(err), "the rotation is saved and the reload failure is reported: %v", err)
	require.NotNil(t, rotated)

	stored, err := rdb.GetVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)
	assert.Equal(t, stored.Value.GetValue(), rotated.Value.GetValue(), "the answer carries the new value in plain text")
	assert.NotEqual(t, "sk-bf-vk-rotated", rotated.Value.GetValue())
	assert.False(t, rotated.IsActiveValue())
	assert.Equal(t, "switched off", rotated.Description)
	require.NotNil(t, rotated.ExpiresAt)
	assert.True(t, expiry.Equal(*rotated.ExpiresAt), "expires_at = %v, want %v", rotated.ExpiresAt, expiry)
	assert.Equal(t, stored.RotatedAt, rotated.RotatedAt)
	assert.False(t, rotated.PreviousValue.IsSet(), "no cooldown is configured, so no retired value is carried")
	require.Equal(t, wantReads, store.reads, "the rotation read the key before the write and again after the commit")
	require.Len(t, rotated.ProviderConfigs, 1, "the answer carries the key's relations")
	assert.Equal(t, "openai", rotated.ProviderConfigs[0].Provider)
	assert.Equal(t, stored.RelayConfigs, rotated.RelayConfigs, "fallback preserves whole and route-scoped relay grants")
	wire, err := sonic.Marshal(rotated)
	require.NoError(t, err)
	var response struct {
		RelayConfigs []configstoreTables.TableVirtualKeyRelayGrant `json:"relay_configs"`
		RelayGrants  []configstoreTables.TableVirtualKeyRelayGrant `json:"relay_grants"`
	}
	require.NoError(t, sonic.Unmarshal(wire, &response))
	assert.Len(t, response.RelayConfigs, 2)
	require.Len(t, response.RelayGrants, 1)
	assert.Equal(t, "whole-relay", response.RelayGrants[0].RelayName)
}

func TestRotatedKeyWithRelationsKeepsOnlyMatchingOwners(t *testing.T) {
	read := &configstoreTables.TableVirtualKey{
		Team:         &configstoreTables.TableTeam{ID: "old"},
		Customer:     &configstoreTables.TableCustomer{ID: "old"},
		BusinessUnit: &configstoreTables.VirtualKeyBusinessUnit{ID: "old"},
		RateLimit:    &configstoreTables.TableRateLimit{ID: "old"},
	}
	for _, tc := range []struct {
		name string
		id   *string
		keep bool
	}{
		{name: "same owner", id: schemas.Ptr("old"), keep: true},
		{name: "changed owner", id: schemas.Ptr("new")},
		{name: "removed owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotated := &configstoreTables.TableVirtualKey{
				ID: "vk-rotated", Value: *schemas.NewSecretVar("sk-bf-new"),
				TeamID: tc.id, CustomerID: tc.id, BusinessUnitID: tc.id, RateLimitID: tc.id,
			}
			got := rotatedKeyWithRelations(rotated, read)
			assert.Equal(t, "sk-bf-new", got.Value.GetValue())
			assert.Equal(t, tc.id, got.TeamID)
			assert.Equal(t, tc.id, got.CustomerID)
			assert.Equal(t, tc.id, got.BusinessUnitID)
			assert.Equal(t, tc.id, got.RateLimitID)
			if tc.keep {
				assert.Same(t, read.Team, got.Team)
				assert.Same(t, read.Customer, got.Customer)
				assert.Same(t, read.BusinessUnit, got.BusinessUnit)
				assert.Same(t, read.RateLimit, got.RateLimit)
			} else {
				assert.Nil(t, got.Team)
				assert.Nil(t, got.Customer)
				assert.Nil(t, got.BusinessUnit)
				assert.Nil(t, got.RateLimit)
			}
			assert.Nil(t, rotated.Team, "the stored row is not mutated")
		})
	}
}

// TestVKRotationCooldownReadsTheClientSettingsRecord checks that the rotation cooldown is the
// client settings record's value, read on each call, and never read from the config store, whose
// test double has no client settings to read.
func TestVKRotationCooldownReadsTheClientSettingsRecord(t *testing.T) {
	cfg := libtest.WithSettings(t, libtest.Config(t, nil, nil), libtest.Settings{Client: &configstore.ClientConfig{VKRotationCooldown: schemas.Duration(5 * time.Minute)}})
	rotator, err := NewVirtualKeyRotator(&mockRotateConfigStore{}, nil, cfg.LiveStore)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, rotator.VKRotationCooldown(context.Background()))

	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) { cc.VKRotationCooldown = schemas.Duration(time.Minute) })
	assert.Equal(t, time.Minute, rotator.VKRotationCooldown(context.Background()), "a settings change applies to the next rotation")
}

// rotateAfterLookupStore returns a virtual key from GetVirtualKeyByValue and then rotates that key
// before handing it back, once. It puts a rotation between the consent page's key check and its
// consent write, the window a rotation and a consent for the same key can race in.
type rotateAfterLookupStore struct {
	configstore.ConfigStore
	rotate  func(ctx context.Context, id string) error
	rotated bool
}

// GetVirtualKeyByValue reads the key, rotates it the first time, and returns the row as read.
func (s *rotateAfterLookupStore) GetVirtualKeyByValue(ctx context.Context, value string) (*configstoreTables.TableVirtualKey, error) {
	vk, err := s.ConfigStore.GetVirtualKeyByValue(ctx, value)
	if err != nil || s.rotated {
		return vk, err
	}
	s.rotated = true
	if rotateErr := s.rotate(ctx, vk.ID); rotateErr != nil {
		return nil, rotateErr
	}
	return vk, nil
}

// ConsentOAuth2AuthorizeRequestForVirtualKey forwards to the wrapped store, so the wrapper keeps
// the store's value-checked consent write and only moves the rotation into the lookup.
func (s *rotateAfterLookupStore) ConsentOAuth2AuthorizeRequestForVirtualKey(ctx context.Context, req *configstoreTables.TableOAuth2AuthorizeRequest, value string) error {
	return s.ConfigStore.(virtualKeyConsentRecorder).ConsentOAuth2AuthorizeRequestForVirtualKey(ctx, req, value)
}

// plainConsentStore hides every method the ConfigStore interface does not list, including the
// value-checked consent write, like a store built without it.
type plainConsentStore struct {
	configstore.ConfigStore
}

// TestConsentOnAStoreWithoutTheValueCheckKeepsThePlainWrite pins that a store without the
// value-checked consent write keeps today's path: the consent is recorded with a code.
func TestConsentOnAStoreWithoutTheValueCheckKeepsThePlainWrite(t *testing.T) {
	store := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-plain"), IsActive: &active,
	}))
	seedPendingConsentFlow(t, store, "ar-plain")
	var plain configstore.ConfigStore = plainConsentStore{ConfigStore: store}
	_, hasCheck := plain.(virtualKeyConsentRecorder)
	require.False(t, hasCheck)

	resp := submitVKConsent(t, plain, "ar-plain", "sk-bf-plain")
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	flow, err := store.GetOAuth2AuthorizeRequestByID(ctx, "ar-plain")
	require.NoError(t, err)
	assert.Equal(t, configstoreTables.OAuth2AuthorizeRequestStatusConsented, flow.Status)
}

// seedPendingConsentFlow stores a pending authorization request the consent page can approve.
func seedPendingConsentFlow(t *testing.T, store *configstore.RDBConfigStore, id string) {
	t.Helper()
	require.NoError(t, store.DB().Create(&configstoreTables.TableOAuth2AuthorizeRequest{
		ID: id, ClientID: "client", RedirectURI: "http://127.0.0.1/cb", State: "s", Scope: "mcp",
		Resource: "https://bifrost.test/mcp", CodeChallenge: "ch", CodeChallengeMethod: "S256",
		Status:    configstoreTables.OAuth2AuthorizeRequestStatusPending,
		ExpiresAt: time.Now().Add(time.Minute), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}).Error)
}

// submitVKConsent approves flowID on store's consent page with the virtual key value.
func submitVKConsent(t *testing.T, store configstore.ConfigStore, flowID, value string) *fasthttp.RequestCtx {
	t.Helper()
	SetLogger(&mockLogger{})
	handler, err := NewOAuth2ConsentHandler(newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeBoth, false), nil, nil)
	require.NoError(t, err)
	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPut)
	req.SetBody([]byte(`{"mode":"vk","value":"` + value + `"}`))
	ctx := initCtx(&req)
	ctx.SetUserValue("id", flowID)
	handler.flowSubmit(ctx)
	return ctx
}

// TestConsentDuringRotationIsNotRecorded: a consent checks the key's value, then writes the
// consent. When the key is rotated between the two, the consent was given with a value the key no
// longer has, and the rotation has already revoked the key's grants and codes. The write must be
// refused, so no authorization code exists that could later be exchanged for a grant under the
// rotated key.
func TestConsentDuringRotationIsNotRecorded(t *testing.T) {
	store := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-before"), IsActive: &active,
	}))
	seedPendingConsentFlow(t, store, "ar-race")
	rotator, err := NewVirtualKeyRotator(store, rotationTestGovernanceManager{}, livestoretest.Loaded(t))
	require.NoError(t, err)
	racing := &rotateAfterLookupStore{ConfigStore: store, rotate: func(ctx context.Context, id string) error {
		_, err := rotator.RotateVirtualKey(ctx, id)
		return err
	}}

	resp := submitVKConsent(t, racing, "ar-race", "sk-bf-before")
	require.True(t, racing.rotated, "the rotation ran between the key check and the consent write")

	assert.Equal(t, fasthttp.StatusBadRequest, resp.Response.StatusCode(), "a consent given with the key's previous value must not be recorded: %s", resp.Response.Body())
	assert.Contains(t, string(resp.Response.Body()), "this virtual key value has been rotated")
	flow, err := store.GetOAuth2AuthorizeRequestByID(ctx, "ar-race")
	require.NoError(t, err)
	assert.NotEqual(t, configstoreTables.OAuth2AuthorizeRequestStatusConsented, flow.Status, "the flow must not be consented for the rotated key")
	err = store.ConsumeOAuth2AuthorizeRequest(ctx, "ar-race", &configstoreTables.TableOAuth2RefreshToken{
		ID: "grant-race", TokenHash: "hash-grant-race", FamilyID: "ar-race", ClientID: "client",
		BfMode: string(schemas.MCPAuthModeVK), BfSub: "vk-1", Scope: "mcp", Resource: "https://bifrost.test/mcp", CreatedAt: time.Now(),
	})
	assert.ErrorIs(t, err, configstore.ErrNotFound, "no code from this consent may be exchanged for a grant")
}

// TestConsentWithTheCurrentValueIsRecorded pins today's path with no rotation in between: the
// consent is recorded with the key's row id and a code, and the page answers 200 with a redirect.
func TestConsentWithTheCurrentValueIsRecorded(t *testing.T) {
	store := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-current"), IsActive: &active,
	}))
	seedPendingConsentFlow(t, store, "ar-current")

	resp := submitVKConsent(t, store, "ar-current", "sk-bf-current")
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	assert.Contains(t, string(resp.Response.Body()), "redirect_url")
	flow, err := store.GetOAuth2AuthorizeRequestByID(ctx, "ar-current")
	require.NoError(t, err)
	assert.Equal(t, configstoreTables.OAuth2AuthorizeRequestStatusConsented, flow.Status)
	assert.Equal(t, string(schemas.MCPAuthModeVK), flow.BfMode)
	assert.Equal(t, "vk-1", flow.BfSub)
	require.NotNil(t, flow.CodeHash)
}

// TestConsentAfterRotationWithTheOldValueIsRefused pins today's answer when the rotation finished
// before the consent page checked the key: the previous value still resolves during the cooldown,
// and the page refuses it with 400 and leaves the flow pending.
func TestConsentAfterRotationWithTheOldValueIsRefused(t *testing.T) {
	store := newRotationTestStore(t)
	ctx := context.Background()
	active := true
	require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-old"), IsActive: &active,
	}))
	seedPendingConsentFlow(t, store, "ar-old")
	rotator, err := NewVirtualKeyRotator(store, rotationTestGovernanceManager{}, livestoretest.Loaded(t))
	require.NoError(t, err)
	_, err = rotator.RotateVirtualKey(ctx, "vk-1")
	require.NoError(t, err)

	resp := submitVKConsent(t, store, "ar-old", "sk-bf-old")
	assert.Equal(t, fasthttp.StatusBadRequest, resp.Response.StatusCode(), string(resp.Response.Body()))
	flow, err := store.GetOAuth2AuthorizeRequestByID(ctx, "ar-old")
	require.NoError(t, err)
	assert.Equal(t, configstoreTables.OAuth2AuthorizeRequestStatusPending, flow.Status)
}
