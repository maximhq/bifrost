package server

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/stretchr/testify/require"
)

// callerFixture is a server holding the virtual key vk-1 (value sk-bf-app) and the MCP client mcp-1,
// with the caches a caller's entries live in.
type callerFixture struct {
	server *BifrostHTTPServer
	client *schemas.MCPClientConfig
	// probe is a table indexed by caller, standing for every table that holds something for a caller
	// (the verified gateway tokens, the logs filter data).
	probe *livestore.Table[string, string]
	// shared is the prefixed copy of the discovery vk-1 shares with another caller, once seeded.
	shared *schemas.MCPDiscovery
}

// newCallerFixture builds the fixture on a governed server.
func newCallerFixture(t *testing.T) *callerFixture {
	t.Helper()
	server, _ := governedServer(t)
	cfg := server.Config
	ctx := context.Background()
	var err error
	cfg.OAuthProvider, err = oauth2.NewOAuth2Provider(cfg.ConfigStore, cfg.LiveStore, noopTestLogger{})
	require.NoError(t, err)
	cfg.MCPHeadersProvider, err = mcp_headers.NewProvider(cfg.ConfigStore, cfg.LiveStore, noopTestLogger{})
	require.NoError(t, err)
	cfg.MCPPerUserDiscoveryStore, err = mcpdiscovery.NewPerUserStore(cfg.ConfigStore, cfg.LiveStore, noopTestLogger{})
	require.NoError(t, err)
	storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
	_, err = server.ReloadVirtualKey(ctx, "vk-1")
	require.NoError(t, err)
	client := &schemas.MCPClientConfig{
		ID: "mcp-1", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp"), PerUserDiscovery: schemas.Ptr(true),
	}
	require.NoError(t, cfg.ConfigStore.CreateMCPClientConfig(ctx, client, nil))
	require.NoError(t, cfg.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindMCPClient, ID: client.ID}}))
	probe, err := cfg.LiveStore.NewTable[string, string](ctx, "caller_probe", livestore.WithLabels(func(_ string, label string) []string { return []string{label} }))
	require.NoError(t, err)
	return &callerFixture{server: server, client: client, probe: probe}
}

// callerContext is the request context of a caller, as the per-user stores resolve it.
func callerContext(mode schemas.MCPAuthMode, identity string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if mode == schemas.MCPAuthModeVK {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, identity)
	} else {
		ctx.SetValue(schemas.BifrostContextKeyUserID, identity)
	}
	return ctx
}

// identityColumns sets a stored row's virtual key or user column for a caller.
func identityColumns(mode schemas.MCPAuthMode, identity string) (vk, user *string) {
	if mode == schemas.MCPAuthModeVK {
		return &identity, nil
	}
	return nil, &identity
}

// callerStore is one cache that holds something for a caller: seed puts an entry for the caller in
// it and leaves the database without it, so only the cache still serves it; gone reports whether the
// cache dropped it, so the next lookup reads the database.
type callerStore struct {
	name string
	seed func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string)
	gone func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) bool
}

// callerStores are the caches TestCallerKeyedCachesFollowEveryRemoval covers, by name.
var callerStores = map[string]callerStore{
	"OAuth tokens": {
		seed: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) {
			ctx := context.Background()
			vk, user := identityColumns(mode, identity)
			row := &configstoreTables.TableMCPOauthToken{
				ID: "token-" + identity, AuthMode: string(mode), MCPClientID: f.client.ID, OauthConfigID: "oauth-1",
				VirtualKeyID: vk, UserID: user, Status: "active", AccessToken: "upstream-access", TokenType: "bearer", Scopes: "[]",
			}
			db := f.server.Config.ConfigStore.DB()
			require.NoError(t, db.Create(row).Error)
			access, err := f.server.Config.OAuthProvider.GetUserAccessTokenByMode(ctx, mode, identity, f.client.ID)
			require.NoError(t, err)
			require.Equal(t, "upstream-access", access)
			require.NoError(t, db.Delete(row).Error)
		},
		gone: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) bool {
			_, err := f.server.Config.OAuthProvider.GetUserAccessTokenByMode(context.Background(), mode, identity, f.client.ID)
			return err != nil
		},
	},
	"header credentials": {
		seed: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) {
			ctx := context.Background()
			vk, user := identityColumns(mode, identity)
			now := time.Now()
			row := &configstoreTables.TableMCPPerUserHeaderCredential{
				ID: "credential-" + identity, AuthMode: string(mode), MCPClientID: f.client.ID, VirtualKeyID: vk, UserID: user,
				Status: "active", HeadersJSON: `{"X-Api-Key":"secret"}`, CreatedAt: now, UpdatedAt: now,
			}
			db := f.server.Config.ConfigStore.DB()
			require.NoError(t, db.Create(row).Error)
			_, err := f.server.Config.MCPHeadersProvider.GetCredentialByMode(ctx, mode, identity, f.client.ID)
			require.NoError(t, err)
			require.NoError(t, db.Delete(row).Error)
		},
		gone: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) bool {
			_, err := f.server.Config.MCPHeadersProvider.GetCredentialByMode(context.Background(), mode, identity, f.client.ID)
			return err != nil
		},
	},
	"per-user discoveries": {
		seed: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) {
			store := f.server.Config.MCPPerUserDiscoveryStore
			require.NoError(t, store.SetDiscovery(callerContext(mode, identity), f.client, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}))
			require.NotNil(t, store.GetDiscovery(callerContext(mode, identity), f.client))
			require.NoError(t, f.server.Config.ConfigStore.DeleteMCPPerUserDiscovery(context.Background(), mode, identity, f.client.ID))
		},
		gone: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) bool {
			return f.server.Config.MCPPerUserDiscoveryStore.GetDiscovery(callerContext(mode, identity), f.client) == nil
		},
	},
	"prefixed discoveries": {
		seed: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) {
			store := f.server.Config.MCPPerUserDiscoveryStore
			discovery := &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{
				"notes-search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "notes-search"}},
			}}
			require.NoError(t, store.SetDiscovery(callerContext(mode, identity), f.client, discovery))
			require.NoError(t, store.SetDiscovery(callerContext(schemas.MCPAuthModeUser, "bystander"), f.client, discovery))
			f.shared = store.GetDiscovery(callerContext(schemas.MCPAuthModeUser, "bystander"), f.client)
			require.Same(t, f.shared, store.GetDiscovery(callerContext(mode, identity), f.client), "both callers are served one copy")
		},
		gone: func(t *testing.T, f *callerFixture, _ schemas.MCPAuthMode, _ string) bool {
			return f.server.Config.MCPPerUserDiscoveryStore.GetDiscovery(callerContext(schemas.MCPAuthModeUser, "bystander"), f.client) != f.shared
		},
	},
	"tables indexed by caller": {
		seed: func(t *testing.T, f *callerFixture, mode schemas.MCPAuthMode, identity string) {
			f.probe.Put("entry", registry.CallerLabel(mode, identity))
		},
		gone: func(t *testing.T, f *callerFixture, _ schemas.MCPAuthMode, _ string) bool {
			_, held := f.probe.Get("entry")
			return !held
		},
	},
}

// withoutGovernance unloads the governance plugin, so the manager call fails after its write.
func withoutGovernance(server *BifrostHTTPServer) {
	none := []schemas.BasePlugin{}
	server.Config.BasePlugins.Store(&none)
}

// TestCallerKeyedCachesFollowEveryRemoval checks, for every path that removes a caller or changes what
// it may reach and every cache that holds something for that caller, that the cache drops its entry
// once the path ends, so the next lookup reads the database: on success and on every failure after
// the write committed, since the eviction is deferred.
func TestCallerKeyedCachesFollowEveryRemoval(t *testing.T) {
	vkStores := []string{"OAuth tokens", "header credentials", "per-user discoveries", "tables indexed by caller"}
	for _, path := range []struct {
		name     string
		mode     schemas.MCPAuthMode
		identity string
		stores   []string
		// run commits the path's write and makes its manager call; wantErr says whether that call fails.
		run     func(t *testing.T, f *callerFixture) error
		wantErr bool
	}{
		{
			name: "virtual key delete", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: append([]string{"prefixed discoveries"}, vkStores...),
			run: func(t *testing.T, f *callerFixture) error {
				require.NoError(t, f.server.Config.ConfigStore.DeleteVirtualKey(context.Background(), "vk-1"))
				return f.server.RemoveVirtualKey(context.Background(), "vk-1")
			},
		},
		{
			name: "virtual key delete without the governance plugin", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: append([]string{"prefixed discoveries"}, vkStores...), wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				require.NoError(t, f.server.Config.ConfigStore.DeleteVirtualKey(context.Background(), "vk-1"))
				withoutGovernance(f.server)
				return f.server.RemoveVirtualKey(context.Background(), "vk-1")
			},
		},
		{
			name: "virtual key update", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores,
			run: func(t *testing.T, f *callerFixture) error {
				_, err := f.server.ReloadVirtualKey(context.Background(), "vk-1")
				return err
			},
		},
		{
			// The key's per-user discoveries are records, which a failed read keeps.
			name: "virtual key update whose row read fails", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: []string{"OAuth tokens", "header credentials", "tables indexed by caller"}, wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				reads := &readFailures{}
				reads.install(t, f.server.Config.ConfigStore.DB())
				reads.left.Store(1)
				_, err := f.server.ReloadVirtualKey(shortDeadline(t), "vk-1")
				reads.left.Store(0)
				return err
			},
		},
		{
			name: "virtual key update without the governance plugin", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores, wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				withoutGovernance(f.server)
				_, err := f.server.ReloadVirtualKey(context.Background(), "vk-1")
				return err
			},
		},
		{
			name: "virtual key rotation", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores,
			run: func(t *testing.T, f *callerFixture) error {
				ctx := context.Background()
				vk, err := f.server.Config.ConfigStore.GetVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
				expires := time.Now().Add(time.Hour)
				vk.PreviousValue, vk.PreviousValueExpiresAt = vk.Value, &expires
				vk.Value = *schemas.NewSecretVar("sk-bf-rotated")
				require.NoError(t, f.server.Config.ConfigStore.UpdateVirtualKey(ctx, vk))
				_, err = f.server.ReloadVirtualKey(ctx, "vk-1")
				return err
			},
		},
		{
			name: "virtual key batch update", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores,
			run: func(t *testing.T, f *callerFixture) error {
				return f.server.ReloadVirtualKeys(context.Background(), []string{"vk-1"})
			},
		},
		{
			name: "virtual MCP attach", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores,
			run: func(t *testing.T, f *callerFixture) error {
				return f.server.ReloadVirtualMCPAssignment(context.Background(), "vk-1", 4, true)
			},
		},
		{
			name: "virtual MCP detach", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores,
			run: func(t *testing.T, f *callerFixture) error {
				return f.server.ReloadVirtualMCPAssignment(context.Background(), "vk-1", 4, false)
			},
		},
		{
			// The key's per-user discoveries are records, which a failed read keeps.
			name: "virtual MCP detach whose key read fails", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: []string{"OAuth tokens", "header credentials", "tables indexed by caller"}, wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				reads := &readFailures{}
				reads.install(t, f.server.Config.ConfigStore.DB())
				reads.left.Store(1)
				err := f.server.ReloadVirtualMCPAssignment(shortDeadline(t), "vk-1", 4, false)
				reads.left.Store(0)
				return err
			},
		},
		{
			name: "virtual key batch update without the governance plugin", mode: schemas.MCPAuthModeVK, identity: "vk-1", stores: vkStores, wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				withoutGovernance(f.server)
				return f.server.ReloadVirtualKeys(context.Background(), []string{"vk-1"})
			},
		},
		{
			// The callers' per-user discoveries are records that leave with the client's record, not caches.
			name: "MCP client delete whose runtime removal fails", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: []string{"OAuth tokens", "header credentials"}, wantErr: true,
			run: func(t *testing.T, f *callerFixture) error {
				return f.server.RemoveMCPClient(context.Background(), "mcp-1")
			},
		},
		{
			name: "caller eviction of a virtual key", mode: schemas.MCPAuthModeVK, identity: "vk-1",
			stores: []string{"OAuth tokens", "header credentials", "per-user discoveries", "tables indexed by caller"},
			run: func(t *testing.T, f *callerFixture) error {
				f.server.EvictCallerCaches(context.Background(), schemas.MCPAuthModeVK, "vk-1")
				return nil
			},
		},
		{
			name: "caller eviction of a user", mode: schemas.MCPAuthModeUser, identity: "alice",
			stores: []string{"OAuth tokens", "header credentials", "per-user discoveries", "tables indexed by caller"},
			run: func(t *testing.T, f *callerFixture) error {
				f.server.EvictCallerCaches(context.Background(), schemas.MCPAuthModeUser, "alice")
				return nil
			},
		},
	} {
		for _, name := range path.stores {
			store, ok := callerStores[name]
			require.True(t, ok, "unknown store %q", name)
			t.Run(path.name+"/"+name, func(t *testing.T) {
				f := newCallerFixture(t)
				store.seed(t, f, path.mode, path.identity)
				require.False(t, store.gone(t, f, path.mode, path.identity), "the cache serves the seeded entry")

				err := path.run(t, f)
				if path.wantErr {
					require.Error(t, err, "the manager call fails after the write")
				} else {
					require.NoError(t, err)
				}
				require.True(t, store.gone(t, f, path.mode, path.identity), "the cache dropped the caller's entry")
			})
		}
	}
}

// TestAFailedKeyReloadKeepsItsDiscoveries checks that a key reload whose read fails reads the key's
// per-user discoveries no more than it reads the key: they stay as memory holds them.
func TestAFailedKeyReloadKeepsItsDiscoveries(t *testing.T) {
	for name, reload := range map[string]func(f *callerFixture, ctx context.Context) error{
		"one key": func(f *callerFixture, ctx context.Context) error {
			_, err := f.server.ReloadVirtualKey(ctx, "vk-1")
			return err
		},
		"a batch": func(f *callerFixture, ctx context.Context) error {
			return f.server.ReloadVirtualKeys(ctx, []string{"vk-1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCallerFixture(t)
			discoveries := callerStores["per-user discoveries"]
			discoveries.seed(t, f, schemas.MCPAuthModeVK, "vk-1")
			reads := &readFailures{}
			reads.install(t, f.server.Config.ConfigStore.DB())
			reads.left.Store(1)
			err := reload(f, shortDeadline(t))
			reads.left.Store(0)
			require.Error(t, err)
			require.False(t, discoveries.gone(t, f, schemas.MCPAuthModeVK, "vk-1"))
		})
	}
}
