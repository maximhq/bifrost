package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// With logging off the job lookup still goes in, as it reads only the config store, so a job
// started earlier keeps free status checks; nothing settles until logs are back.
func TestRelayJobLookupWithLoggingOff(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	s := &BifrostHTTPServer{Config: &lib.Config{ConfigStore: cs}, relays: relay.NewManager(nil, nil)}
	s.startEndpointJobSweeper(nil)
	require.True(t, s.relays.HasJobLookup(), "status checks can still be confirmed")
	require.Nil(t, s.endpointSweeperCancel, "and no sweeper runs without a log store")
}

// At boot the relays come up before the tracer, and a job settled with no tracer never reports its
// cost. So the sweeper waits for the tracer, and starts once Bootstrap has built it.
func TestRelaySweeperWaitsForTheTracer(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	ls, err := logstore.NewLogStore(ctx, &logstore.Config{
		Enabled: true, Type: logstore.LogStoreTypeSQLite,
		Config: &logstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ls.Close(ctx) })
	config := &lib.Config{ConfigStore: cs, LogsStore: ls}
	plugins := []schemas.BasePlugin{&logging.LoggerPlugin{}}
	config.BasePlugins.Store(&plugins)
	s := &BifrostHTTPServer{Config: config, relays: relay.NewManager(nil, nil)}

	s.startEndpointJobSweeper(nil)
	require.True(t, s.relays.HasJobLookup(), "status checks are confirmed from the start")
	require.Nil(t, s.endpointSweeperCancel, "no sweeper before the tracer exists")

	s.TracingMiddleware = handlers.NewTracingMiddleware(tracing.NewTracer(tracing.NewTraceStore(time.Minute, noopTestLogger{}), nil, noopTestLogger{}))
	s.startEndpointJobSweeper(nil)
	require.NotNil(t, s.endpointSweeperCancel, "the sweeper starts once the tracer is there")
	s.endpointSweeperCancel()
}

// failingAfterRelayWrites hands the config store to the relay runtime and, once armed, makes
// database reads fail when the runtime has done its own reads for the next write: after a create's
// read-back, and after an update's write. Only the re-read that brings the written relay into
// memory then meets the failures.
type failingAfterRelayWrites struct {
	configstore.ConfigStore
	reads *readFailures
	// armed makes the next create or update start the failures.
	armed bool
	// failures is how many reads fail once armed; below zero, every read fails.
	failures int32
	// created is set between an armed create's write and its read-back.
	created bool
}

// CreateRelay writes the relay and, when armed, marks the next read-back as the create's last read.
func (s *failingAfterRelayWrites) CreateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error {
	err := s.ConfigStore.CreateRelay(ctx, cfg, configHash)
	s.created = s.armed && err == nil
	return err
}

// GetRelay reads the relay, and starts the failures once it was an armed create's read-back.
func (s *failingAfterRelayWrites) GetRelay(ctx context.Context, name string) (*schemas.RelayConfig, error) {
	cfg, err := s.ConfigStore.GetRelay(ctx, name)
	if s.created {
		s.created, s.armed = false, false
		s.reads.left.Store(s.failures)
	}
	return cfg, err
}

// UpdateRelay writes the relay and, when armed, starts the failures.
func (s *failingAfterRelayWrites) UpdateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error {
	err := s.ConfigStore.UpdateRelay(ctx, cfg, configHash)
	if s.armed && err == nil {
		s.armed = false
		s.reads.left.Store(s.failures)
	}
	return err
}

// relayServer returns a governed server whose relay runtime writes through failingAfterRelayWrites,
// with the read failures installed and off, and that store.
func relayServer(t *testing.T) (*BifrostHTTPServer, *failingAfterRelayWrites) {
	t.Helper()
	server, _ := governedServer(t)
	reads := &readFailures{}
	reads.install(t, server.Config.ConfigStore.DB())
	store := &failingAfterRelayWrites{ConfigStore: server.Config.ConfigStore, reads: reads}
	server.relays = relay.NewManager(store, logger)
	return server, store
}

// testRelay is a bearer relay named name with a credential, a description and two routes, POST
// /search and POST /extract, sent without IDs.
func testRelay(name, description string) *schemas.RelayConfig {
	return &schemas.RelayConfig{
		Name: name, Description: description, BaseURL: "https://" + name + ".example.com",
		Auth:       schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-" + name)},
		Routes:     []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}, {Method: "POST", Path: "/extract"}},
	}
}

// liveRelay returns the relay record the server's live store holds under name.
func liveRelay(server *BifrostHTTPServer, name string) (*registry.Relay, bool) {
	return server.Config.LiveStore.Collections.Relays.Get(name)
}

// TestRelayWritesBringTheRelayIntoTheLiveStore checks that a relay create and update re-read the
// written row into the live store, keyed by name, as the config store reads it, and that a delete
// removes the record.
func TestRelayWritesBringTheRelayIntoTheLiveStore(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()

	_, err := server.CreateRelay(ctx, testRelay("search", "first"))
	require.NoError(t, err)
	record, ok := liveRelay(server, "search")
	require.True(t, ok, "a created relay is in the live store")
	stored, err := server.Config.ConfigStore.GetRelay(ctx, "search")
	require.NoError(t, err)
	require.Equal(t, *stored, record.Config, "the record is the stored relay")
	require.Len(t, record.Config.Routes, 2, "the record holds the relay's routes")
	require.Equal(t, "sk-search", record.Config.Credential.Value.GetValue())

	_, err = server.UpdateRelay(ctx, "search", testRelay("search", "edited"))
	require.NoError(t, err)
	record, ok = liveRelay(server, "search")
	require.True(t, ok)
	require.Equal(t, "edited", record.Config.Description, "an updated relay replaces its record")

	err = server.DeleteRelay(ctx, "search")
	require.NoError(t, err)
	_, ok = liveRelay(server, "search")
	require.False(t, ok, "a deleted relay leaves the live store")
}

// TestRelayWriteRetriesAFailedReread checks that a relay create and update whose re-read into the
// live store fails once read it again and succeed, with the written relay in its record.
func TestRelayWriteRetriesAFailedReread(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		server, store := relayServer(t)
		store.armed, store.failures = true, 1
		_, err := server.CreateRelay(context.Background(), testRelay("search", "first"))
		require.NoError(t, err, "the retry reads the created relay")
		require.Zero(t, store.reads.left.Load(), "the first re-read failed")
		record, ok := liveRelay(server, "search")
		require.True(t, ok, "the created relay is in the live store")
		require.Equal(t, "first", record.Config.Description)
	})
	t.Run("update", func(t *testing.T) {
		server, store := relayServer(t)
		_, err := server.CreateRelay(context.Background(), testRelay("search", "first"))
		require.NoError(t, err)
		store.armed, store.failures = true, 1
		_, err = server.UpdateRelay(context.Background(), "search", testRelay("search", "edited"))
		require.NoError(t, err, "the retry reads the updated relay")
		require.Zero(t, store.reads.left.Load(), "the first re-read failed")
		record, ok := liveRelay(server, "search")
		require.True(t, ok)
		require.Equal(t, "edited", record.Config.Description, "the record is the updated relay")
	})
}

// TestRelayWriteKeepsTheRowWhenItsRereadFails checks a relay create and update whose re-read into
// the live store fails every time: the error says the write is saved but not loaded, the row is
// kept, the record keeps its previous state (none after a create), and a created relay is still
// served by the runtime.
func TestRelayWriteKeepsTheRowWhenItsRereadFails(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		server, store := relayServer(t)
		store.armed, store.failures = true, -1
		stored, err := server.CreateRelay(shortDeadline(t), testRelay("search", "first"))
		store.reads.left.Store(0)
		require.Error(t, err)
		require.True(t, lib.IsSavedNotApplied(err), "the error says the create is saved: %v", err)
		require.NotNil(t, stored, "the stored relay is returned with the error")
		_, ok := liveRelay(server, "search")
		require.False(t, ok, "the live store holds no record of the relay")
		row, err := server.Config.ConfigStore.GetRelay(context.Background(), "search")
		require.NoError(t, err, "the created row is kept")
		require.Equal(t, "first", row.Description)
		require.Contains(t, server.relays.Names(), "search", "the runtime serves the created relay")
	})
	t.Run("update", func(t *testing.T) {
		server, store := relayServer(t)
		_, err := server.CreateRelay(context.Background(), testRelay("search", "first"))
		require.NoError(t, err)
		store.armed, store.failures = true, -1
		updated, err := server.UpdateRelay(shortDeadline(t), "search", testRelay("search", "edited"))
		store.reads.left.Store(0)
		require.Error(t, err)
		require.True(t, lib.IsSavedNotApplied(err), "the error says the update is saved: %v", err)
		require.NotNil(t, updated, "the updated relay is returned with the error")
		record, ok := liveRelay(server, "search")
		require.True(t, ok)
		require.Equal(t, "first", record.Config.Description, "the record keeps its previous state")
		row, err := server.Config.ConfigStore.GetRelay(context.Background(), "search")
		require.NoError(t, err)
		require.Equal(t, "edited", row.Description, "the updated row is kept")
	})
}

// TestRelayDeleteRemovesTheRecordWithoutReadingIt checks that a relay delete drops the relay's
// record by name with every read failing once the row is deleted: with no holder it reads nothing
// and succeeds, and with a key holding a grant of the relay the record still leaves while the
// key's failed re-read is returned as saved but not loaded and the key keeps its previous record.
func TestRelayDeleteRemovesTheRecordWithoutReadingIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		granted bool
	}{
		{name: "no holder"},
		{name: "a key holds a grant", granted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store := relayServer(t)
			ctx := context.Background()
			_, err := server.CreateRelay(ctx, testRelay("search", "first"))
			require.NoError(t, err)
			if tc.granted {
				require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
					ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
					RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-1", RelayName: "search"}},
				}))
				_, err = server.ReloadVirtualKey(ctx, "vk-1")
				require.NoError(t, err)
			}
			_, ok := liveRelay(server, "search")
			require.True(t, ok, "memory holds the relay before the delete")
			require.NoError(t, server.Config.ConfigStore.DB().Callback().Delete().After("gorm:after_delete").Register("test:fail_reads_after_relay_delete", func(tx *gorm.DB) {
				if tx.Statement.Table == (configstoreTables.TableRelay{}).TableName() {
					store.reads.left.Store(-1)
				}
			}))

			err = server.DeleteRelay(shortDeadline(t), "search")
			store.reads.left.Store(0)

			_, ok = liveRelay(server, "search")
			require.False(t, ok, "the record leaves memory without a read")
			_, getErr := server.Config.ConfigStore.GetRelay(ctx, "search")
			require.Error(t, getErr, "the row is deleted")
			if !tc.granted {
				require.NoError(t, err, "removing the record reads nothing")
				return
			}
			require.Error(t, err)
			require.True(t, lib.IsSavedNotApplied(err), "the error says the delete is saved: %v", err)
			key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get("vk-1")
			require.True(t, ok)
			require.Equal(t, []string{"search"}, registry.GrantedRelays(key.Grants), "the key keeps its previous record")
		})
	}
}

// TestRelayEditThatDropsARouteRereadsTheKeysGrantedIt checks that an edit removing a route, whose
// write prunes the route from the grants naming it, brings those keys in line in memory: a key
// granted only that route loses its grant of the relay, as the database does, and a key granted
// every route keeps its grant. An edit that sends every route back by ID changes neither key.
func TestRelayEditThatDropsARouteRereadsTheKeysGrantedIt(t *testing.T) {
	server, _ := relayServer(t)
	ctx := context.Background()
	created, err := server.CreateRelay(ctx, testRelay("search", "first"))
	require.NoError(t, err)
	require.Len(t, created.Routes, 2)
	search, extract := created.Routes[0], created.Routes[1]
	for id, routes := range map[string]schemas.WhiteList{"vk-route": {extract.ID}, "vk-every": {"*"}} {
		require.NoError(t, server.Config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
			ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true),
			RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: id, RelayName: "search", Routes: routes}},
		}))
		_, err = server.ReloadVirtualKey(ctx, id)
		require.NoError(t, err)
	}
	grants := func(id string) []schemas.RelayPermit {
		key, ok := server.Config.LiveStore.Collections.VirtualKeys.Get(id)
		require.True(t, ok, "memory holds %s", id)
		return key.Grants.Relays
	}
	every := []schemas.RelayPermit{{Relay: "search", Routes: schemas.WhiteList{"*"}}}

	keep := testRelay("search", "kept")
	keep.Routes = []schemas.RelayRouteConfig{search, extract}
	_, err = server.UpdateRelay(ctx, "search", keep)
	require.NoError(t, err)
	require.Equal(t, []schemas.RelayPermit{{Relay: "search", Routes: schemas.WhiteList{extract.ID}}}, grants("vk-route"), "an edit that keeps every route keeps the grant")
	require.Equal(t, every, grants("vk-every"))

	drop := testRelay("search", "dropped")
	drop.Routes = []schemas.RelayRouteConfig{search}
	_, err = server.UpdateRelay(ctx, "search", drop)
	require.NoError(t, err)
	require.Empty(t, grants("vk-route"), "the key granted only the dropped route loses its grant, as its row does")
	require.Equal(t, every, grants("vk-every"), "a key granted every route keeps its grant")
}
