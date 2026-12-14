package mcp_headers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// testCredential is a cached active credential with the given row ID and headers.
func testCredential(id string, headers map[string]string) cachedHeaderCredential {
	return cachedHeaderCredential{
		credentialID: id,
		credential: &schemas.MCPHeadersUserCredential{
			ID:      id,
			Headers: headers,
			Status:  schemas.MCPHeadersUserCredentialStatusActive,
		},
	}
}

// credentialRequest is a read of the credential stored for identity's user-mode binding on
// client-a.
func credentialRequest(identity string) headerCredentialRequest {
	return headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: identity, mcpClientID: "client-a"}
}

// credentialsByIdentity is a credential cache loader answering each request with the credential
// credentials holds for its identity.
func credentialsByIdentity(credentials map[string]cachedHeaderCredential) func(context.Context, headerCredentialRequest) (cachedHeaderCredential, error) {
	return func(_ context.Context, req headerCredentialRequest) (cachedHeaderCredential, error) {
		return credentials[req.identity], nil
	}
}

// credentialPerBinding is a credential cache loader answering each request with a credential whose
// row ID is the request's key, so every binding holds a credential of its own.
func credentialPerBinding(_ context.Context, req headerCredentialRequest) (cachedHeaderCredential, error) {
	return testCredential(req.key(), nil), nil
}

// TestHeaderCredentialCache_HitAndMiss checks a miss, a load through the cache's loader, and a hit
// on what was loaded.
func TestHeaderCredentialCache_HitAndMiss(t *testing.T) {
	c := newTestCredentialCache(t, credentialsByIdentity(map[string]cachedHeaderCredential{
		"u1": testCredential("c1", map[string]string{"X-Api-Key": "v1"}),
	}))

	_, ok := c.cache.Peek(credentialRequest("u1").key())
	assert.False(t, ok, "empty cache must miss")

	v, err := c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)
	assert.Equal(t, "c1", v.credentialID)

	got, ok := c.cache.Peek(credentialRequest("u1").key())
	require.True(t, ok, "loaded key must hit")
	assert.Equal(t, "c1", got.credentialID)
	assert.Equal(t, "v1", got.credential.Headers["X-Api-Key"])

	_, ok = c.cache.Peek(credentialRequest("u2").key())
	assert.False(t, ok, "unrelated key must miss")
}

// TestHeaderCredentialCache_EvictExactKey checks Evict drops one binding's credential.
func TestHeaderCredentialCache_EvictExactKey(t *testing.T) {
	c := newTestCredentialCache(t, credentialsByIdentity(map[string]cachedHeaderCredential{"u1": testCredential("c1", nil)}))
	_, err := c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)

	c.Evict(credentialRequest("u1").key())
	_, ok := c.cache.Peek(credentialRequest("u1").key())
	assert.False(t, ok)
	assert.Equal(t, 0, c.Len())

	// Evicting an absent key is a no-op, not a panic.
	c.Evict("never-set")
}

// TestHeaderCredentialCache_EvictByCredentialID checks EvictByCredentialID drops the binding holding
// the row and leaves the rest.
func TestHeaderCredentialCache_EvictByCredentialID(t *testing.T) {
	c := newTestCredentialCache(t, credentialsByIdentity(map[string]cachedHeaderCredential{
		"u1": testCredential("c1", nil),
		"u2": testCredential("c2", nil),
	}))
	_, err := c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)
	_, err = c.Get(context.Background(), credentialRequest("u2"))
	require.NoError(t, err)

	c.EvictByCredentialID("c1")
	_, ok := c.cache.Peek(credentialRequest("u1").key())
	assert.False(t, ok, "entry holding the evicted credential ID must be gone")
	_, ok = c.cache.Peek(credentialRequest("u2").key())
	assert.True(t, ok, "unrelated entry must survive")

	// Unknown credential IDs are a no-op.
	c.EvictByCredentialID("unknown")
	assert.Equal(t, 1, c.Len())
}

// TestHeaderCredentialCache_EvictByMCPClient checks EvictByMCPClient drops the client's credentials
// in every mode, admin included, and keeps another client's.
func TestHeaderCredentialCache_EvictByMCPClient(t *testing.T) {
	c := newTestCredentialCache(t, credentialPerBinding)
	reqA1 := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "u1", mcpClientID: "client-a"}
	reqA2 := headerCredentialRequest{mode: schemas.MCPAuthModeVK, identity: "vk1", mcpClientID: "client-a"}
	// Admin-mode entries carry an empty identity component and must be
	// swept with the rest of the client's entries.
	reqA3 := headerCredentialRequest{mode: schemas.MCPAuthModeAdmin, mcpClientID: "client-a"}
	reqB := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "u1", mcpClientID: "client-b"}
	for _, req := range []headerCredentialRequest{reqA1, reqA2, reqA3, reqB} {
		_, err := c.Get(context.Background(), req)
		require.NoError(t, err)
	}

	c.EvictByMCPClient("client-a")
	_, ok := c.cache.Peek(reqA1.key())
	assert.False(t, ok, "user-mode entry for the client must be gone")
	_, ok = c.cache.Peek(reqA2.key())
	assert.False(t, ok, "vk-mode entry for the client must be gone")
	_, ok = c.cache.Peek(reqA3.key())
	assert.False(t, ok, "admin-mode entry for the client must be gone")
	_, ok = c.cache.Peek(reqB.key())
	assert.True(t, ok, "entry for another client must survive")
	assert.Equal(t, 1, c.Len())

	// Empty client ID and unknown client IDs are no-ops.
	c.EvictByMCPClient("")
	c.EvictByMCPClient("client-x")
	assert.Equal(t, 1, c.Len())
}

// TestHeaderCredentialCache_CallerLabelDropsAVirtualKeysCredentials checks that the virtual key's
// caller label reaches its credentials on every client and nothing filed under another caller or mode.
func TestHeaderCredentialCache_CallerLabelDropsAVirtualKeysCredentials(t *testing.T) {
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	c, err := newHeaderCredentialCache(live, credentialPerBinding)
	require.NoError(t, err)
	reqVK1A := headerCredentialRequest{mode: schemas.MCPAuthModeVK, identity: "vk1", mcpClientID: "client-a"}
	reqVK1B := headerCredentialRequest{mode: schemas.MCPAuthModeVK, identity: "vk1", mcpClientID: "client-b"}
	reqVK2 := headerCredentialRequest{mode: schemas.MCPAuthModeVK, identity: "vk2", mcpClientID: "client-a"}
	// A user-mode identity that happens to equal the VK ID must survive:
	// the label is scoped to vk-mode entries only.
	reqUser := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "vk1", mcpClientID: "client-a"}
	for _, req := range []headerCredentialRequest{reqVK1A, reqVK1B, reqVK2, reqUser} {
		_, err := c.Get(context.Background(), req)
		require.NoError(t, err)
	}

	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeVK, "vk1"))
	_, ok := c.cache.Peek(reqVK1A.key())
	assert.False(t, ok)
	_, ok = c.cache.Peek(reqVK1B.key())
	assert.False(t, ok, "the VK's entries must be evicted across clients")
	_, ok = c.cache.Peek(reqVK2.key())
	assert.True(t, ok, "another VK's entry must survive")
	_, ok = c.cache.Peek(reqUser.key())
	assert.True(t, ok, "a user-mode identity equal to the VK ID must survive")

	// An unknown VK's label is a no-op.
	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeVK, "vk-x"))
	assert.Equal(t, 2, c.Len())
}

// TestHeaderCredentialCache_CallerLabelDropsAUsersCredentials checks that the user's caller label
// reaches the user's credentials on every client and nothing filed under another caller or mode.
func TestHeaderCredentialCache_CallerLabelDropsAUsersCredentials(t *testing.T) {
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	c, err := newHeaderCredentialCache(live, credentialPerBinding)
	require.NoError(t, err)
	reqU1A := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "u1", mcpClientID: "client-a"}
	reqU1B := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "u1", mcpClientID: "client-b"}
	reqU2 := headerCredentialRequest{mode: schemas.MCPAuthModeUser, identity: "u2", mcpClientID: "client-a"}
	// A vk-mode identity that happens to equal the user ID must survive:
	// the label is scoped to user-mode entries only.
	reqVK := headerCredentialRequest{mode: schemas.MCPAuthModeVK, identity: "u1", mcpClientID: "client-a"}
	for _, req := range []headerCredentialRequest{reqU1A, reqU1B, reqU2, reqVK} {
		_, err := c.Get(context.Background(), req)
		require.NoError(t, err)
	}

	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeUser, "u1"))
	_, ok := c.cache.Peek(reqU1A.key())
	assert.False(t, ok)
	_, ok = c.cache.Peek(reqU1B.key())
	assert.False(t, ok, "the user's entries must be evicted across clients")
	_, ok = c.cache.Peek(reqU2.key())
	assert.True(t, ok, "another user's entry must survive")
	_, ok = c.cache.Peek(reqVK.key())
	assert.True(t, ok, "a vk-mode identity equal to the user ID must survive")

	// An unknown user's label is a no-op.
	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeUser, "u-x"))
	assert.Equal(t, 2, c.Len())
}

// TestHeaderCredentialCache_InflightDedup checks concurrent misses for one binding share one load.
func TestHeaderCredentialCache_InflightDedup(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	started := make(chan struct{})
	c := newTestCredentialCache(t, func(context.Context, headerCredentialRequest) (cachedHeaderCredential, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return testCredential("c1", map[string]string{"X-Api-Key": "shared"}), nil
		}
		return testCredential("c-other", nil), nil
	})

	var wg sync.WaitGroup
	results := make([]cachedHeaderCredential, 2)
	loadErrs := make([]error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		v, err := c.Get(context.Background(), credentialRequest("u1"))
		results[0], loadErrs[0] = v, err
	}()
	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		// This caller's miss must not run the loader: the leader is already in flight.
		v, err := c.Get(context.Background(), credentialRequest("u1"))
		results[1], loadErrs[1] = v, err
	}()

	// Give the second goroutine a moment to register as a waiter, then let
	// the leader finish.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	// require, not assert, calls t.FailNow(), which per the testing
	// package's own contract must only be called from the goroutine running
	// the test — hence collecting errors above and asserting them here.
	require.NoError(t, loadErrs[0])
	require.NoError(t, loadErrs[1])

	assert.Equal(t, int64(1), calls.Load(), "concurrent misses for one key must run the loader once")
	assert.Equal(t, "c1", results[0].credentialID)
	assert.Equal(t, "c1", results[1].credentialID, "waiter must share the leader's result")
}

// TestHeaderCredentialCache_ErrorSharedNotCached checks a load's error reaches every waiter and is
// not cached, so the next miss loads again.
func TestHeaderCredentialCache_ErrorSharedNotCached(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	started := make(chan struct{})
	loadErr := errors.New("db unavailable")
	c := newTestCredentialCache(t, func(context.Context, headerCredentialRequest) (cachedHeaderCredential, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return cachedHeaderCredential{}, loadErr
		}
		return testCredential("c1", nil), nil
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[0] = c.Get(context.Background(), credentialRequest("u1"))
	}()
	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[1] = c.Get(context.Background(), credentialRequest("u1"))
	}()

	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int64(1), calls.Load(), "waiter must share the leader's error, not re-run the loader")
	assert.ErrorIs(t, errs[0], loadErr)
	assert.ErrorIs(t, errs[1], loadErr, "error must be shared with waiters")
	assert.Equal(t, 0, c.Len(), "errors must never be cached")

	// A later miss runs the loader again: the failure was not cached.
	_, err := c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)
	assert.Equal(t, int64(2), calls.Load())
	got, ok := c.cache.Peek(credentialRequest("u1").key())
	require.True(t, ok)
	assert.Equal(t, "c1", got.credentialID)
}

// TestHeaderCredentialCache_GenerationGuardDiscardsStaleLoad checks a load racing an eviction
// returns its credential but does not hold it.
func TestHeaderCredentialCache_GenerationGuardDiscardsStaleLoad(t *testing.T) {
	inLoad := make(chan struct{})
	release := make(chan struct{})
	c := newTestCredentialCache(t, func(context.Context, headerCredentialRequest) (cachedHeaderCredential, error) {
		close(inLoad)
		<-release
		return testCredential("c-stale", nil), nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		v, err := c.Get(context.Background(), credentialRequest("u1"))
		// The caller still receives the value it read; only the cache
		// install is discarded. assert, not require: require.NoError calls
		// t.FailNow(), which per the testing package's own contract must
		// only be called from the goroutine running the test.
		assert.NoError(t, err)
		assert.Equal(t, "c-stale", v.credentialID)
	}()

	<-inLoad
	// An eviction lands while the load is mid-read: whatever the load read
	// is now suspect and must not be installed.
	c.Evict(credentialRequest("u1").key())
	close(release)
	<-done

	_, ok := c.cache.Peek(credentialRequest("u1").key())
	assert.False(t, ok, "a load that raced an eviction must not install its result")
	assert.Equal(t, 0, c.Len())
}

// TestHeaderCredentialCache_UpsertRebindsCredentialIDIndex checks a binding reloaded onto a new row
// is evicted by the new row ID and not the old one.
func TestHeaderCredentialCache_UpsertRebindsCredentialIDIndex(t *testing.T) {
	credentials := map[string]cachedHeaderCredential{"u1": testCredential("c-old", nil)}
	c := newTestCredentialCache(t, credentialsByIdentity(credentials))
	_, err := c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)

	// Same key, new backing row (the binding resubmitted onto a fresh row):
	// the index must follow the new row ID and drop the old one.
	credentials["u1"] = testCredential("c-new", nil)
	c.Evict(credentialRequest("u1").key())
	_, err = c.Get(context.Background(), credentialRequest("u1"))
	require.NoError(t, err)

	c.EvictByCredentialID("c-old")
	_, ok := c.cache.Peek(credentialRequest("u1").key())
	assert.True(t, ok, "stale credential-ID mapping must not evict the rebound entry")

	c.EvictByCredentialID("c-new")
	_, ok = c.cache.Peek(credentialRequest("u1").key())
	assert.False(t, ok, "current credential-ID mapping must evict the entry")
}

// ---------- Integration through GetCredentialByMode ----------

// UpsertMCPPerUserHeaderCredential mirrors the real store's binding-keyed
// upsert semantics on the test double: an existing row for the same MCP
// client is reused and the passed row's ID is rewritten to it, exactly the
// contract the provider's post-upsert eviction relies on.
func (s *testConfigStore) UpsertMCPPerUserHeaderCredential(_ context.Context, cred *tables.TableMCPPerUserHeaderCredential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.credentials[cred.MCPClientID]; ok {
		cred.ID = existing.ID
		cred.CreatedAt = existing.CreatedAt
	} else if cred.ID == "" {
		cred.ID = uuid.NewString()
	}
	s.credentials[cred.MCPClientID] = bifrost.Ptr(*cred)
	return nil
}

func (s *testConfigStore) DeleteMCPPerUserHeaderCredential(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for clientID, row := range s.credentials {
		if row.ID == id {
			delete(s.credentials, clientID)
		}
	}
	return nil
}

// seedHeaderCredential inserts a session-mode credential row into the double.
func seedHeaderCredential(store *testConfigStore, id, mcpClientID, status, headersJSON string) {
	now := time.Now()
	store.mu.Lock()
	defer store.mu.Unlock()
	store.credentials[mcpClientID] = &tables.TableMCPPerUserHeaderCredential{
		ID:          id,
		MCPClientID: mcpClientID,
		AuthMode:    "session",
		SessionID:   "sess-1",
		Status:      status,
		HeadersJSON: headersJSON,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func lookupCalls(store *testConfigStore) int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.credentialLookupCalls
}

func TestGetCredentialByMode_AdminIdentityNormalizedToOneCacheEntry(t *testing.T) {
	store := newTestConfigStore()
	now := time.Now()
	store.mu.Lock()
	store.credentials["mcp-1"] = &tables.TableMCPPerUserHeaderCredential{
		ID: "cred-admin", MCPClientID: "mcp-1", AuthMode: "admin",
		Status: "active", HeadersJSON: `{"X-Api-Key":"v1"}`,
		CreatedAt: now, UpdatedAt: now,
	}
	store.mu.Unlock()
	provider := newTestProvider(t, store)
	ctx := context.Background()

	// The store lookup ignores identity for admin mode, so lookups with and
	// without a stray identity must share one cache entry; otherwise the
	// byID index could only evict one of the aliases.
	_, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "stray", "mcp-1")
	require.NoError(t, err)
	_, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, 1, lookupCalls(store), "admin lookups must share one cache entry regardless of identity")

	provider.EvictCredentialByID("cred-admin")
	_, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "stray", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, 2, lookupCalls(store), "byID eviction must invalidate the admin entry for every identity spelling")
}

func TestGetCredentialByMode_SecondCallServedFromCache(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"v1"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	cred, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "v1", cred.Headers["X-Api-Key"])
	assert.Equal(t, 1, lookupCalls(store))

	cred, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "v1", cred.Headers["X-Api-Key"])
	assert.Equal(t, 1, lookupCalls(store), "second call must be served from cache, not the store")
}

func TestGetCredentialByMode_CachedHitReturnsIsolatedCopy(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"v1"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	first, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	// A caller scribbling on its copy must never leak into the cache.
	first.Headers["X-Api-Key"] = "mutated"
	first.Status = schemas.MCPHeadersUserCredentialStatusOrphaned

	second, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "v1", second.Headers["X-Api-Key"], "cached value must be isolated from caller mutation")
	assert.Equal(t, schemas.MCPHeadersUserCredentialStatusActive, second.Status)
}

func TestGetCredentialByMode_UpsertEvictsSoNextReadSeesNewValues(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"old"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	cred, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	require.Equal(t, "old", cred.Headers["X-Api-Key"])

	sessionID := "sess-1"
	require.NoError(t, provider.UpsertCredential(ctx, &schemas.MCPHeadersUserCredential{
		MCPClientID: "mcp-1",
		AuthMode:    schemas.MCPAuthModeSession,
		SessionID:   &sessionID,
		Headers:     map[string]string{"X-Api-Key": "new"},
		Status:      schemas.MCPHeadersUserCredentialStatusActive,
	}))

	cred, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "new", cred.Headers["X-Api-Key"], "upsert must evict so the next read serves the new values")
	assert.Equal(t, 2, lookupCalls(store), "post-upsert read must come from the store")
}

func TestGetCredentialByMode_DeleteEvictsSoNextReadIsNotFound(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"v1"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	_, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)

	require.NoError(t, provider.DeleteCredential(ctx, "cred-1"))

	_, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.Error(t, err)
	assert.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound, "post-delete lookup must see the delete, not the cached credential")
}

func TestGetCredentialByMode_EvictByIDAfterDirectStoreDelete(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"v1"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	_, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)

	// Delete the row directly through the store (as the sessions revoke
	// handler does) and evict by ID (as its cache callback does).
	store.mu.Lock()
	delete(store.credentials, "mcp-1")
	store.mu.Unlock()
	provider.EvictCredentialByID("cred-1")

	_, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.Error(t, err)
	assert.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound)
}

func TestGetCredentialByMode_NeedsUpdateRowIsCachedWithStatus(t *testing.T) {
	store := newTestConfigStore()
	seedHeaderCredential(store, "cred-1", "mcp-1", "needs_update", `{"X-Api-Key":"stale"}`)
	provider := newTestProvider(t, store)
	ctx := context.Background()

	cred, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, schemas.MCPHeadersUserCredentialStatusNeedsUpdate, cred.Status)

	cred, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, schemas.MCPHeadersUserCredentialStatusNeedsUpdate, cred.Status, "the cached copy must carry the row's status through")
	assert.Equal(t, "stale", cred.Headers["X-Api-Key"])
	assert.Equal(t, 1, lookupCalls(store), "needs_update rows are cacheable like active rows")
}

func TestGetCredentialByMode_NegativeNotCached(t *testing.T) {
	store := newTestConfigStore()
	provider := newTestProvider(t, store)
	ctx := context.Background()

	_, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.Error(t, err)
	assert.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound)

	// The user completes a submission flow: a fresh row appears. No eviction
	// happens (there is nothing to evict) and the very next call must see it.
	seedHeaderCredential(store, "cred-1", "mcp-1", "active", `{"X-Api-Key":"fresh"}`)

	cred, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, "fresh", cred.Headers["X-Api-Key"], "a failed lookup must never be cached")
}

func TestGetCredentialByMode_EvictByMCPClientCoversAdminMode(t *testing.T) {
	store := newTestConfigStore()
	now := time.Now()
	store.mu.Lock()
	store.credentials["mcp-1"] = &tables.TableMCPPerUserHeaderCredential{
		ID:          "cred-admin",
		MCPClientID: "mcp-1",
		AuthMode:    "admin",
		Status:      "active",
		HeadersJSON: `{"X-Api-Key":"admin-v1"}`,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	store.mu.Unlock()
	provider := newTestProvider(t, store)
	ctx := context.Background()

	_, err := provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "", "mcp-1")
	require.NoError(t, err)
	require.Equal(t, 1, lookupCalls(store))

	provider.EvictCredentialsByMCPClient("mcp-1")

	_, err = provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "", "mcp-1")
	require.NoError(t, err)
	assert.Equal(t, 2, lookupCalls(store), "client-scoped eviction must also drop the admin-mode binding")
}

// newTestCredentialCache returns a credential cache in a live store of its own, closed when the test
// ends, whose misses load answers.
func newTestCredentialCache(t *testing.T, load func(context.Context, headerCredentialRequest) (cachedHeaderCredential, error)) *headerCredentialCache {
	t.Helper()
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	c, err := newHeaderCredentialCache(live, load)
	require.NoError(t, err)
	return c
}

// clientCredentialStore answers credential lookups from a read-only map keyed by MCP client ID, so a
// benchmark's misses cost the cache and the load around the lookup, not the test store's lock.
type clientCredentialStore struct {
	*testConfigStore
	byClient map[string]*tables.TableMCPPerUserHeaderCredential
}

// GetMCPPerUserHeaderCredentialByMode returns a copy of the client's credential, nil when it has
// none.
func (s *clientCredentialStore) GetMCPPerUserHeaderCredentialByMode(_ context.Context, _ schemas.MCPAuthMode, _, mcpClientID string) (*tables.TableMCPPerUserHeaderCredential, error) {
	row, ok := s.byClient[mcpClientID]
	if !ok {
		return nil, nil
	}
	return bifrost.Ptr(*row), nil
}

// BenchmarkGetCredentialByMode measures the per-request credential read over 300 cached session
// bindings, one per MCP client: a hit, hits from every core at once, and concurrent misses, each
// of which evicts its own binding and reloads it through the cache's fill.
func BenchmarkGetCredentialByMode(b *testing.B) {
	const clients = 300
	now := time.Now()
	store := &clientCredentialStore{testConfigStore: newTestConfigStore(), byClient: make(map[string]*tables.TableMCPPerUserHeaderCredential, clients)}
	clientIDs := make([]string, clients)
	for i := range clientIDs {
		clientIDs[i] = fmt.Sprintf("mcp-%03d", i)
		store.byClient[clientIDs[i]] = &tables.TableMCPPerUserHeaderCredential{
			ID: fmt.Sprintf("cred-%03d", i), MCPClientID: clientIDs[i], AuthMode: "session", SessionID: "sess-1",
			Status: "active", HeadersJSON: `{"X-Api-Key":"v1","X-Tenant":"acme"}`, CreatedAt: now, UpdatedAt: now,
		}
	}
	live, err := livestore.New()
	require.NoError(b, err)
	b.Cleanup(live.Close)
	p, err := NewProvider(store, live, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(b, err)
	ctx := context.Background()
	read := func(i int) error {
		_, err := p.GetCredentialByMode(ctx, schemas.MCPAuthModeSession, "sess-1", clientIDs[i%clients])
		return err
	}
	for i := range clientIDs {
		require.NoError(b, read(i))
	}

	b.Run("hit", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			if err := read(i); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
	b.Run("hit-parallel", func(b *testing.B) {
		b.ReportAllocs()
		var next atomic.Int64
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if err := read(int(next.Add(1))); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
	b.Run("miss-parallel", func(b *testing.B) {
		b.ReportAllocs()
		var next atomic.Int64
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				i := int(next.Add(1)) % clients
				p.EvictCredential(schemas.MCPAuthModeSession, "sess-1", clientIDs[i])
				if err := read(i); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
