package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// readFailures fails reads of a database: the next few, or every one while it is set to fail
// them all.
type readFailures struct {
	left  atomic.Int32 // reads still to fail; below zero, every read fails
	table string       // when set, only reads of this table fail
}

// install registers the failures on db's query callbacks.
func (f *readFailures) install(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:read_failures", func(tx *gorm.DB) {
		if f.table != "" && tx.Statement.Table != f.table {
			return
		}
		for {
			left := f.left.Load()
			if left == 0 {
				return
			}
			if left < 0 || f.left.CompareAndSwap(left, left-1) {
				break
			}
		}
		_ = tx.AddError(errors.New("sql: database is closed"))
	}))
}

// TestVirtualMCPDetachRetriesTheKeyRead checks that the key refresh after a Virtual MCP detach
// retries a failed read, so a read failing once still drops the detached Virtual MCP from the
// key, and that when every retry fails the refresh returns the error, which the route answers
// with a 500, and the key keeps its previous record.
func TestVirtualMCPDetachRetriesTheKeyRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
	}{
		{name: "a read failing once is retried", failures: 1},
		{name: "reads failing past the retries keep the previous record", failures: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, gs := governedServer(t)
			ctx := context.Background()
			store := server.Config.ConfigStore
			storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
			def := &configstoreTables.TableVirtualMCP{Name: "research", Enabled: true}
			require.NoError(t, store.CreateVirtualMCP(ctx, def))
			require.NoError(t, server.ReloadVirtualMCP(ctx, def.ID))
			require.NoError(t, store.AttachVirtualMCPToVirtualKey(ctx, def.ID, "vk-1"))
			err := server.ReloadVirtualKey(ctx, "vk-1")
			require.NoError(t, err)
			require.Equal(t, []uint{def.ID}, assignedVirtualMCPs(t, server, gs, "vk-1"))

			require.NoError(t, store.DetachVirtualMCPFromVirtualKey(ctx, def.ID, "vk-1"))
			reads := &readFailures{}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			err = server.RemoveVirtualMCPAssignment(ctx, "vk-1", def.ID)
			reads.left.Store(0)
			if tc.failures > 0 {
				require.NoError(t, err, "the retry reads the key")
				require.Empty(t, assignedVirtualMCPs(t, server, gs, "vk-1"), "the detached Virtual MCP is no longer granted")
				return
			}
			require.Error(t, err, "the failed refresh is returned for the route to answer")
			require.Equal(t, []uint{def.ID}, assignedVirtualMCPs(t, server, gs, "vk-1"), "the key keeps its previous record")
		})
	}
}

// TestVirtualMCPDefinitionReloadRetriesItsRead checks that the refresh after a Virtual MCP
// definition update retries a failed read, so a read failing once still brings the updated
// definition into memory, and that when every retry fails the refresh returns a saved but not
// loaded error, which the route answers with its 500, and memory keeps the previous definition.
func TestVirtualMCPDefinitionReloadRetriesItsRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
	}{
		{name: "a read failing once is retried", failures: 1},
		{name: "reads failing past the retries keep the previous record", failures: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := governedServer(t)
			ctx := context.Background()
			store := server.Config.ConfigStore
			def := &configstoreTables.TableVirtualMCP{Name: "research", Enabled: true}
			require.NoError(t, store.CreateVirtualMCP(ctx, def))
			require.NoError(t, server.ReloadVirtualMCP(ctx, def.ID))

			def.Name = "research-v2"
			require.NoError(t, store.UpdateVirtualMCP(ctx, def))
			reads := &readFailures{}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			err := server.ReloadVirtualMCP(ctx, def.ID)
			reads.left.Store(0)
			live, ok := server.Config.LiveStore.Collections.VirtualMCPs.Get(registry.VirtualMCPKey(def.ID))
			require.True(t, ok, "the definition stays in memory")
			if tc.failures > 0 {
				require.NoError(t, err, "the retry reads the definition")
				require.Equal(t, "research-v2", live.Name, "the updated definition is in memory")
				return
			}
			require.True(t, lib.IsSavedNotApplied(err), "the failed refresh is saved but not loaded, for the route to answer: %v", err)
			require.Equal(t, "research", live.Name, "memory keeps the previous definition")
		})
	}
}

// TestFeatureFlagReloadRetriesItsRead checks that the reload after a feature flag toggle retries a
// failed read, so a read failing once still brings the toggle into memory, and that when every
// retry fails the reload returns a saved but not loaded error, which the route answers with its
// 500, and memory keeps the flag's previous value.
func TestFeatureFlagReloadRetriesItsRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
	}{
		{name: "a read failing once is retried", failures: 1},
		{name: "reads failing past the retries keep the previous value", failures: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := governedServer(t)
			ctx := context.Background()
			store := server.Config.ConfigStore
			require.NoError(t, store.UpsertFeatureFlag(ctx, "reload.retry", false, 1))
			require.NoError(t, server.ReloadFeatureFlag(ctx, "reload.retry"))

			require.NoError(t, store.UpsertFeatureFlag(ctx, "reload.retry", true, 2))
			reads := &readFailures{}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			err := server.ReloadFeatureFlag(ctx, "reload.retry")
			reads.left.Store(0)
			live, ok := server.Config.LiveStore.Collections.FeatureFlags.Get("reload.retry")
			require.True(t, ok, "the flag stays in memory")
			if tc.failures > 0 {
				require.NoError(t, err, "the retry reads the flag")
				require.True(t, live.Enabled, "the toggle is in memory")
				return
			}
			require.True(t, lib.IsSavedNotApplied(err), "the failed reload is saved but not loaded, for the route to answer: %v", err)
			require.False(t, live.Enabled, "memory keeps the previous value")
		})
	}
}

// TestVirtualKeyReloadRetriesItsModelConfigRead checks that the read of a key's scoped model configs,
// which a key reload makes after the key's own read and before its refresh, retries a failed read,
// so a read failing once still brings the edited key into memory, and that when every retry fails
// the reload returns a saved but not loaded error and memory keeps the previous record.
func TestVirtualKeyReloadRetriesItsModelConfigRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
	}{
		{name: "a read failing once is retried", failures: 1},
		{name: "reads failing past the retries keep the previous record", failures: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := governedServer(t)
			ctx := context.Background()
			store := server.Config.ConfigStore
			storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
			require.NoError(t, store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: schemas.Ptr("vk-1")}))
			err := server.ReloadVirtualKey(ctx, "vk-1")
			require.NoError(t, err)
			before, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
			require.True(t, ok)
			row, err := store.GetVirtualKey(ctx, "vk-1")
			require.NoError(t, err)
			row.Name = "app-v2"
			require.NoError(t, store.UpdateVirtualKey(ctx, row))

			reads := &readFailures{table: configstoreTables.TableModelConfig{}.TableName()}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			readCtx := ctx
			if tc.failures < 0 {
				readCtx = shortDeadline(t)
			}
			err = server.ReloadVirtualKey(readCtx, "vk-1")
			reads.left.Store(0)

			after, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
			require.True(t, ok)
			if tc.failures > 0 {
				require.NoError(t, err, "the retry reads the model configs")
				require.Equal(t, "app-v2", after.Name, "memory holds the edited key")
				return
			}
			require.Error(t, err)
			require.True(t, lib.IsSavedNotApplied(err), "the error says the write is saved: %v", err)
			require.Same(t, before, after, "memory keeps the previous record")
		})
	}
}

// notVisibleYetStore is a config store whose first reads of a virtual key find no row, as a read
// that runs before the write is visible to it does.
type notVisibleYetStore struct {
	configstore.ConfigStore
	missing atomic.Int32 // reads still to find no row
	reads   atomic.Int32
}

// GetVirtualKey finds no row while missing is above zero, then reads the store.
func (s *notVisibleYetStore) GetVirtualKey(ctx context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	s.reads.Add(1)
	if s.missing.Add(-1) >= 0 {
		return nil, configstore.ErrNotFound
	}
	return s.ConfigStore.GetVirtualKey(ctx, id)
}

// TestReloadVirtualKeyWaitsForARowNotVisibleYet checks that a virtual key reload whose first read
// of the row finds none reads it again, and brings the key into memory once the row is visible.
func TestReloadVirtualKeyWaitsForARowNotVisibleYet(t *testing.T) {
	server, gs := governedServer(t)
	ctx := context.Background()
	storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
	store := &notVisibleYetStore{ConfigStore: server.Config.ConfigStore}
	store.missing.Store(1)
	server.Config.ConfigStore = store

	require.NoError(t, server.ReloadVirtualKey(ctx, "vk-1"), "the row is read again until it is visible")
	require.Equal(t, int32(2), store.reads.Load(), "one read found no row, the next read it")
	_, ok := gs.GetVirtualKeyByID(ctx, "vk-1")
	require.True(t, ok, "the key is in memory")
}

// TestDeleteRemovalsStandWhenTheRereadOfARecordNamingThemFails checks the removals that follow a committed delete
// against a database that cannot be read once the delete commits: the deleted record leaves memory,
// since its removal reads nothing, the record naming it, which the live store re-reads through its
// link, keeps its previous record, and the error says the delete was saved but not loaded.
func TestDeleteRemovalsStandWhenTheRereadOfARecordNamingThemFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		// seed writes the row and a key holding it, and loads both into memory.
		seed func(t *testing.T, server *BifrostHTTPServer)
		// remove commits the delete and makes memory follow it with the reads failing.
		remove func(t *testing.T, server *BifrostHTTPServer, reads *readFailures) error
		// held reports whether memory still holds the deleted record.
		held func(server *BifrostHTTPServer) bool
		// stale reports whether the record naming the deleted one still names it.
		stale func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore) bool
	}{
		{
			name: "team",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				require.NoError(t, server.Config.ConfigStore.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeTeam, ID: "team-1", Name: "Platform", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
				err := server.ReloadEntity(ctx, configstoreTables.EntityTypeTeam, "team-1")
				require.NoError(t, err)
				require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true), OwnerType: schemas.Ptr(configstoreTables.EntityTypeTeam), OwnerID: schemas.Ptr("team-1")}))
				err = server.ReloadVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
			},
			remove: func(t *testing.T, server *BifrostHTTPServer, reads *readFailures) error {
				require.NoError(t, server.Config.ConfigStore.DeleteEntity(context.Background(), configstoreTables.EntityTypeTeam, "team-1"))
				reads.left.Store(-1)
				return server.RemoveEntity(shortDeadline(t), configstoreTables.EntityTypeTeam, "team-1")
			},
			held: func(server *BifrostHTTPServer) bool {
				_, ok := server.Config.LiveStore.Collections.Entities.Get(registry.EntityKey(configstoreTables.EntityTypeTeam, "team-1"))
				return ok
			},
			stale: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore) bool {
				vk, ok := gs.GetVirtualKeyByID(context.Background(), "vk-1")
				require.True(t, ok)
				return vk.OwnerID == "team-1"
			},
		},
		{
			name: "virtual MCP",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
				def := &configstoreTables.TableVirtualMCP{ID: 3, Name: "research", Enabled: true}
				require.NoError(t, server.Config.ConfigStore.CreateVirtualMCP(ctx, def))
				require.NoError(t, server.ReloadVirtualMCP(ctx, def.ID))
				require.NoError(t, server.Config.ConfigStore.AttachVirtualMCPToVirtualKey(ctx, def.ID, "vk-1"))
				err := server.ReloadVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
			},
			remove: func(t *testing.T, server *BifrostHTTPServer, reads *readFailures) error {
				require.NoError(t, server.Config.ConfigStore.DeleteVirtualMCP(context.Background(), 3))
				reads.left.Store(-1)
				return server.RemoveVirtualMCP(shortDeadline(t), 3)
			},
			held: func(server *BifrostHTTPServer) bool {
				_, ok := server.Config.LiveStore.Collections.VirtualMCPs.Get(registry.VirtualMCPKey(3))
				return ok
			},
			stale: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore) bool {
				return len(assignedVirtualMCPs(t, server, gs, "vk-1")) == 1
			},
		},
		{
			name: "provider",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				libtest.SetProvider(t, server.Config, schemas.OpenAI, configstore.ProviderConfig{}, nil)
				storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
				require.NoError(t, server.Config.ConfigStore.CreateVirtualKeyProviderConfig(ctx, &configstoreTables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-1", Provider: "openai"}))
				require.NoError(t, server.Config.ConfigStore.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-openai", ModelName: "gpt-4o", Provider: schemas.Ptr("openai")}))
				err := server.ReloadModelConfig(ctx, "mc-openai")
				require.NoError(t, err)
				err = server.ReloadVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
				client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: lib.NewBaseAccount(server.Config), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
				require.NoError(t, err)
				t.Cleanup(client.Shutdown)
				server.Client = client
			},
			remove: func(t *testing.T, server *BifrostHTTPServer, reads *readFailures) error {
				require.NoError(t, server.Config.ConfigStore.DeleteProvider(context.Background(), schemas.OpenAI))
				reads.left.Store(-1)
				return server.RemoveProvider(shortDeadline(t), schemas.OpenAI)
			},
			held: func(server *BifrostHTTPServer) bool {
				_, provider := server.Config.LiveStore.Collections.Providers.Get("openai")
				_, modelConfig := server.Config.LiveStore.Collections.ModelConfigs.Get("mc-openai")
				return provider || modelConfig
			},
			stale: func(t *testing.T, server *BifrostHTTPServer, gs *governance.LocalGovernanceStore) bool {
				vk, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
				require.True(t, ok)
				return vk.Grants != nil && len(vk.Grants.Providers) == 1
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, gs := governedServer(t)
			tc.seed(t, server)
			require.True(t, tc.held(server), "memory holds the record before the delete")
			require.True(t, tc.stale(t, server, gs), "the record naming it names it before the delete")
			reads := &readFailures{}
			reads.install(t, server.Config.ConfigStore.DB())

			err := tc.remove(t, server, reads)
			reads.left.Store(0)

			require.Error(t, err)
			require.True(t, lib.IsSavedNotApplied(err), "the error says the delete is saved: %v", err)
			require.False(t, tc.held(server), "the removal stands whatever the re-read returned")
			require.True(t, tc.stale(t, server, gs), "the record naming it keeps its previous record")
		})
	}
}

// servedMCPTools serves the runtime's MCP tools to the hosted /mcp server and keeps the names of
// the last list it served, which is the list the hosted server installed.
type servedMCPTools struct {
	reloadVirtualKeyToolManager
	client *bifrost.Bifrost
	last   atomic.Pointer[[]string]
}

// GetAvailableMCPTools returns the runtime's tools and keeps their names.
func (s *servedMCPTools) GetAvailableMCPTools(ctx context.Context) []schemas.ChatTool {
	tools := s.client.GetAvailableMCPTools(schemas.NewBifrostContext(ctx, schemas.NoDeadline))
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	s.last.Store(&names)
	return tools
}

// names is the tool names the hosted server last installed.
func (s *servedMCPTools) names() []string {
	if names := s.last.Load(); names != nil {
		return *names
	}
	return nil
}

// TestMCPClientReloadRetriesItsRead checks that the refresh after an MCP client write retries a
// failed read of the client's row, so a read failing once still brings the edited client into
// memory, and that when every retry fails the reload returns a saved but not loaded error, which
// the route answers with its 500, and memory keeps the previous client.
func TestMCPClientReloadRetriesItsRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
	}{
		{name: "a read failing once is retried", failures: 1},
		{name: "reads failing past the retries keep the previous record", failures: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			upstream := mcpserver.NewMCPServer("docs", "1.0.0", mcpserver.WithToolCapabilities(true))
			upstream.AddTool(mcp.NewTool("search"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("found"), nil
			})
			ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(upstream))
			t.Cleanup(ts.Close)

			server, _ := governedServer(t)
			client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: lib.NewBaseAccount(server.Config), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
			require.NoError(t, err)
			t.Cleanup(client.Shutdown)
			server.Client = client
			server.Config.SetBifrostClient(client)
			store := server.Config.ConfigStore
			docs := &schemas.MCPClientConfig{
				ID: "docs-id", Name: "docs", Description: "first", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL), AuthType: schemas.MCPAuthTypeNone, ToolsToExecute: schemas.WhiteList{"*"},
			}
			require.NoError(t, store.CreateMCPClientConfig(ctx, docs, nil))
			require.NoError(t, server.ReloadMCPClient(ctx, docs.ID))
			row, err := store.GetMCPClientByID(ctx, docs.ID)
			require.NoError(t, err)
			row.Description = "second"
			require.NoError(t, store.UpdateMCPClientConfig(ctx, docs.ID, row))

			reads := &readFailures{table: configstoreTables.TableMCPClient{}.TableName()}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			err = server.ReloadMCPClient(ctx, docs.ID)
			reads.left.Store(0)
			live, ok := server.Config.LiveStore.Collections.MCPClients.Get(docs.ID)
			require.True(t, ok, "the client stays in memory")
			if tc.failures > 0 {
				require.NoError(t, err, "the retry reads the client")
				require.Equal(t, "second", live.Config.Description, "the edited client is in memory")
				return
			}
			require.True(t, lib.IsSavedNotApplied(err), "the failed refresh is saved but not loaded, for the route to answer: %v", err)
			require.Equal(t, "first", live.Config.Description, "memory keeps the previous client")
		})
	}
}

// TestRemovingAnMCPClientDropsItsToolsFromTheMCPServerWhenTheKeyRereadFails checks an MCP
// client delete whose re-read of the key granting the client fails once the delete commits: the
// runtime stops serving the client, and the hosted /mcp server drops the client's tools, whatever
// the re-read returned.
func TestRemovingAnMCPClientDropsItsToolsFromTheMCPServerWhenTheKeyRereadFails(t *testing.T) {
	ctx := context.Background()
	upstream := mcpserver.NewMCPServer("docs", "1.0.0", mcpserver.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("search"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("found"), nil
	})
	ts := httptest.NewServer(mcpserver.NewStreamableHTTPServer(upstream))
	t.Cleanup(ts.Close)

	server, _ := governedServer(t)
	client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: lib.NewBaseAccount(server.Config), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	server.Client = client
	server.Config.SetBifrostClient(client)
	docs := &schemas.MCPClientConfig{
		ID: "docs-id", Name: "docs", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL), AuthType: schemas.MCPAuthTypeNone, ToolsToExecute: schemas.WhiteList{"*"},
	}
	require.NoError(t, server.Config.ConfigStore.CreateMCPClientConfig(ctx, docs, nil))
	require.NoError(t, server.Config.ReloadMCPClient(ctx, docs.ID))
	storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
	row, err := server.Config.ConfigStore.GetMCPClientByID(ctx, docs.ID)
	require.NoError(t, err)
	require.NoError(t, server.Config.ConfigStore.DB().Create(&configstoreTables.TableVirtualKeyMCPConfig{VirtualKeyID: "vk-1", MCPClientID: row.ID}).Error)
	err = server.ReloadVirtualKey(ctx, "vk-1")
	require.NoError(t, err)
	vk, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	require.Equal(t, []string{docs.ID}, registry.GrantedMCPClients(vk.Grants), "fixture check: the key in memory grants the client")
	tools := &servedMCPTools{client: client}
	mcpHandler, err := handlers.NewMCPServerHandler(ctx, server.Config, tools, nil, nil)
	require.NoError(t, err)
	server.MCPServerHandler = mcpHandler
	require.Contains(t, tools.names(), "docs-search", "fixture check: the hosted server lists the client's tool")

	require.NoError(t, server.Config.ConfigStore.DeleteMCPClientConfig(ctx, docs.ID))
	reads := &readFailures{}
	reads.install(t, server.Config.ConfigStore.DB())
	reads.left.Store(-1)
	err = server.RemoveMCPClient(shortDeadline(t), docs.ID)
	reads.left.Store(0)

	require.True(t, lib.IsSavedNotApplied(err), "the error says the delete is saved: %v", err)
	require.NotContains(t, tools.names(), "docs-search", "the hosted server drops the deleted client's tools")
}

// shortDeadline is a context whose deadline ends a refresh's retries within the test.
func shortDeadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

// TestServerRefreshesWithoutALiveStoreAreSavedButNotLoaded checks that a reload or a removal
// following a committed write reports the write as saved but not loaded when there is no live
// store, as it does when the store's re-read fails.
func TestServerRefreshesWithoutALiveStoreAreSavedButNotLoaded(t *testing.T) {
	server := &BifrostHTTPServer{Config: &lib.Config{}}
	ctx := context.Background()
	for name, err := range map[string]error{
		"a reload":  server.refreshRow(ctx, livestore.KindEntity, registry.EntityKey(configstoreTables.EntityTypeTeam, "team-1")),
		"a removal": server.removeRecord(ctx, livestore.KindEntity, registry.EntityKey(configstoreTables.EntityTypeTeam, "team-1")),
	} {
		require.Truef(t, lib.IsSavedNotApplied(err), "%s: %v", name, err)
		require.ErrorIs(t, err, livestore.ErrNoLiveStore, name)
	}
}

// preReadStore is a config store whose first reads through one getter find no row, as a read that
// runs before the write is visible to it does, or fail, as a read the database cannot answer does.
type preReadStore struct {
	configstore.ConfigStore
	method  string       // the getter whose reads find no row or fail
	missing atomic.Int32 // its reads still to find no row
	failing atomic.Int32 // its reads still to fail, once none is left to find no row
	reads   atomic.Int32 // its reads
}

// errPreReadFailed is the error a failing read returns.
var errPreReadFailed = errors.New("read failed")

// fault counts a read through method and returns what it finds instead of the row: no row, a
// failure, or nothing when the read goes through.
func (s *preReadStore) fault(method string) error {
	if method != s.method {
		return nil
	}
	s.reads.Add(1)
	if s.missing.Add(-1) >= 0 {
		return configstore.ErrNotFound
	}
	if s.failing.Add(-1) >= 0 {
		return errPreReadFailed
	}
	return nil
}

// GetVirtualKey finds no row or fails while the virtual key reads are set to.
func (s *preReadStore) GetVirtualKey(ctx context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	if err := s.fault("GetVirtualKey"); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetVirtualKey(ctx, id)
}

// GetModelConfigsByScopeAndScopeIDs finds no row or fails while the scoped model config reads are set to.
func (s *preReadStore) GetModelConfigsByScopeAndScopeIDs(ctx context.Context, scope string, ids []string, tx ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	if err := s.fault("GetModelConfigsByScopeAndScopeIDs"); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetModelConfigsByScopeAndScopeIDs(ctx, scope, ids, tx...)
}

// GetEntity finds no row or fails while the record reads are set to.
func (s *preReadStore) GetEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) (*configstoreTables.TableEntity, error) {
	if err := s.fault("GetEntity"); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetEntity(ctx, entityType, id, tx...)
}

// GetModelConfigByID finds no row or fails while the model config reads are set to.
func (s *preReadStore) GetModelConfigByID(ctx context.Context, id string) (*configstoreTables.TableModelConfig, error) {
	if err := s.fault("GetModelConfigByID"); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetModelConfigByID(ctx, id)
}

// TestReloadPreReadsFollowTheirOptions checks that every reload reading its row before its refresh
// reads it with the retry options it is given: options that wait for a missing row read it again
// until it is visible, and options that do not wait return the missing row at once as a saved but
// not loaded error, with memory keeping the previous record; a read that keeps failing is retried as
// many times as the options say and then returned the same way. Given no options every reload reads
// with lib.RefreshRetry, which waits for a missing row, so the cases pass options with short waits.
func TestReloadPreReadsFollowTheirOptions(t *testing.T) {
	keySeed := func(t *testing.T, server *BifrostHTTPServer) {
		storeTestVirtualKey(t, server, "vk-1", "app", "sk-bf-app")
		err := server.ReloadVirtualKey(context.Background(), "vk-1")
		require.NoError(t, err)
	}
	keyReload := func(server *BifrostHTTPServer, opts []livestore.RefreshOption) error {
		err := server.ReloadVirtualKey(context.Background(), "vk-1", opts...)
		return err
	}
	keyRecord := func(server *BifrostHTTPServer) any {
		vk, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
		require.True(t, ok)
		return vk
	}
	for _, tc := range []struct {
		name   string
		method string // the getter the reload reads its row through
		seed   func(t *testing.T, server *BifrostHTTPServer)
		reload func(server *BifrostHTTPServer, opts []livestore.RefreshOption) error
		record func(server *BifrostHTTPServer) any // the record memory holds
	}{
		{name: "virtual key", method: "GetVirtualKey", seed: keySeed, reload: keyReload, record: keyRecord},
		{name: "virtual key model configs", method: "GetModelConfigsByScopeAndScopeIDs", seed: keySeed, reload: keyReload, record: keyRecord},
		{
			name: "team", method: "GetEntity",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				require.NoError(t, server.Config.ConfigStore.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: "team", ID: "team-1", Name: "Platform", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
				err := server.ReloadEntity(ctx, "team", "team-1")
				require.NoError(t, err)
			},
			reload: func(server *BifrostHTTPServer, opts []livestore.RefreshOption) error {
				err := server.ReloadEntity(context.Background(), "team", "team-1", opts...)
				return err
			},
			record: func(server *BifrostHTTPServer) any {
				record, ok := server.Config.LiveStore.Collections.Entities.Get(registry.EntityKey("team", "team-1"))
				require.True(t, ok)
				return record
			},
		},
		{
			name: "customer", method: "GetEntity",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				require.NoError(t, server.Config.ConfigStore.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: "customer", ID: "cust-1", Name: "Acme", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
				err := server.ReloadEntity(ctx, "customer", "cust-1")
				require.NoError(t, err)
			},
			reload: func(server *BifrostHTTPServer, opts []livestore.RefreshOption) error {
				err := server.ReloadEntity(context.Background(), "customer", "cust-1", opts...)
				return err
			},
			record: func(server *BifrostHTTPServer) any {
				record, ok := server.Config.LiveStore.Collections.Entities.Get(registry.EntityKey("customer", "cust-1"))
				require.True(t, ok)
				return record
			},
		},
		{
			name: "model config", method: "GetModelConfigByID",
			seed: func(t *testing.T, server *BifrostHTTPServer) {
				ctx := context.Background()
				require.NoError(t, server.Config.ConfigStore.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Provider: schemas.Ptr("openai")}))
				err := server.ReloadModelConfig(ctx, "mc-1")
				require.NoError(t, err)
			},
			reload: func(server *BifrostHTTPServer, opts []livestore.RefreshOption) error {
				err := server.ReloadModelConfig(context.Background(), "mc-1", opts...)
				return err
			},
			record: func(server *BifrostHTTPServer) any {
				mc, ok := server.Config.LiveStore.Collections.ModelConfigs.Get("mc-1")
				require.True(t, ok)
				return mc
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("options that wait read the row again", func(t *testing.T) {
				server, _ := governedServer(t)
				tc.seed(t, server)
				store := &preReadStore{ConfigStore: server.Config.ConfigStore, method: tc.method}
				store.missing.Store(1)
				server.Config.ConfigStore = store

				require.NoError(t, tc.reload(server, []livestore.RefreshOption{livestore.RetryMissing(1, 0)}), "the row is read again once it is visible")
				require.Equal(t, int32(2), store.reads.Load(), "one read found no row, the next read it")
			})
			t.Run("options that do not wait return the missing row", func(t *testing.T) {
				server, _ := governedServer(t)
				tc.seed(t, server)
				before := tc.record(server)
				store := &preReadStore{ConfigStore: server.Config.ConfigStore, method: tc.method}
				store.missing.Store(1)
				server.Config.ConfigStore = store

				err := tc.reload(server, []livestore.RefreshOption{livestore.RetryErrors(1, 0)})
				require.Error(t, err)
				require.True(t, lib.IsSavedNotApplied(err), "the error says the write is saved: %v", err)
				require.Equal(t, int32(1), store.reads.Load(), "a missing row is not read again")
				require.Same(t, before, tc.record(server), "memory keeps the previous record")
			})
			t.Run("a read failing past its retries returns the failure", func(t *testing.T) {
				server, _ := governedServer(t)
				tc.seed(t, server)
				before := tc.record(server)
				store := &preReadStore{ConfigStore: server.Config.ConfigStore, method: tc.method}
				store.failing.Store(2)
				server.Config.ConfigStore = store

				err := tc.reload(server, []livestore.RefreshOption{livestore.RetryErrors(1, 0)})
				require.Error(t, err)
				require.True(t, lib.IsSavedNotApplied(err), "the error says the write is saved: %v", err)
				require.ErrorIs(t, err, errPreReadFailed)
				require.Equal(t, int32(2), store.reads.Load(), "the failed read is retried once, as the options say")
				require.Same(t, before, tc.record(server), "memory keeps the previous record")
			})
		})
	}
}
