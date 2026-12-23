package handlers

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// rotationTestGovernanceManager reloads the rotated key straight from the
// store, which is all RotateVirtualKey needs from the manager here.
type rotationTestGovernanceManager struct {
	pricingOverrideTestGovernanceManager
	store configstore.ConfigStore
}

func (m rotationTestGovernanceManager) ReloadVirtualKey(ctx context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	return m.store.GetVirtualKey(ctx, id)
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

	rotator := NewVirtualKeyRotator(store, rotationTestGovernanceManager{store: store})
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
	manager := &mockRotateGovernanceManager{store: store}

	_, err := NewVirtualKeyRotator(store, manager).RotateVirtualKey(context.Background(), "vk-1")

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

func (s failingUpdateStore) UpdateVirtualKey(context.Context, *configstoreTables.TableVirtualKey, ...*gorm.DB) error {
	return errors.New("virtual key write failed")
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
	_, err := NewVirtualKeyRotator(store, rotationTestGovernanceManager{store: rdb}).RotateVirtualKey(ctx, "vk-rotated")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "virtual key write failed")
	_, err = rdb.GetOAuth2RefreshTokenByHash(ctx, "hash-grant-1")
	assert.NoError(t, err, "the grant must survive a rotation that did not store the new key")
	stored, err := rdb.GetVirtualKey(ctx, "vk-rotated")
	require.NoError(t, err)
	assert.Equal(t, "sk-bf-vk-rotated", stored.Value.GetValue())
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
func (s *rotateAfterLookupStore) ConsentOAuth2AuthorizeRequestForVirtualKey(ctx context.Context, req *configstoreTables.TableOAuth2AuthorizeRequest, valueHash string) error {
	return s.ConfigStore.(virtualKeyConsentRecorder).ConsentOAuth2AuthorizeRequestForVirtualKey(ctx, req, valueHash)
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

	resp := submitVKConsent(plain, "ar-plain", "sk-bf-plain")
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
func submitVKConsent(store configstore.ConfigStore, flowID, value string) *fasthttp.RequestCtx {
	SetLogger(&mockLogger{})
	handler := NewOAuth2ConsentHandler(newTestOAuth2Config(store, configstoreTables.MCPServerAuthModeBoth, false), nil, nil)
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
	rotator := NewVirtualKeyRotator(store, rotationTestGovernanceManager{store: store})
	racing := &rotateAfterLookupStore{ConfigStore: store, rotate: func(ctx context.Context, id string) error {
		_, err := rotator.RotateVirtualKey(ctx, id)
		return err
	}}

	resp := submitVKConsent(racing, "ar-race", "sk-bf-before")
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

	resp := submitVKConsent(store, "ar-current", "sk-bf-current")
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
	_, err := NewVirtualKeyRotator(store, rotationTestGovernanceManager{store: store}).RotateVirtualKey(ctx, "vk-1")
	require.NoError(t, err)

	resp := submitVKConsent(store, "ar-old", "sk-bf-old")
	assert.Equal(t, fasthttp.StatusBadRequest, resp.Response.StatusCode(), string(resp.Response.Body()))
	flow, err := store.GetOAuth2AuthorizeRequestByID(ctx, "ar-old")
	require.NoError(t, err)
	assert.Equal(t, configstoreTables.OAuth2AuthorizeRequestStatusPending, flow.Status)
}
