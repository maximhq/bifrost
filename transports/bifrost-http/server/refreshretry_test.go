package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// readFailures fails reads of a database: the next few, or every one while it is set to fail
// them all.
type readFailures struct {
	left atomic.Int32 // reads still to fail; below zero, every read fails
}

// install registers the failures on db's query callbacks.
func (f *readFailures) install(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:read_failures", func(tx *gorm.DB) {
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
			_, err := server.ReloadVirtualKey(ctx, "vk-1")
			require.NoError(t, err)
			require.Equal(t, []uint{def.ID}, assignedVirtualMCPs(t, server, gs, "vk-1"))

			require.NoError(t, store.DetachVirtualMCPFromVirtualKey(ctx, def.ID, "vk-1"))
			reads := &readFailures{}
			reads.install(t, store.DB())
			reads.left.Store(tc.failures)
			err = server.ReloadVirtualMCPAssignment(ctx, "vk-1", def.ID, false)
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

	row, err := server.ReloadVirtualKey(ctx, "vk-1")
	require.NoError(t, err, "the row is read again until it is visible")
	require.Equal(t, "vk-1", row.ID)
	require.Equal(t, int32(2), store.reads.Load(), "one read found no row, the next read it")
	_, ok := gs.GetVirtualKeyByID(ctx, "vk-1")
	require.True(t, ok, "the key is in memory")
}
