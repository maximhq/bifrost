package configstore

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupTracingTestStore extends the base test store with the tracing tables.
func setupTracingTestStore(t *testing.T) *RDBConfigStore {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableTraceProject{}, &tables.TableTracingKey{}), "migrate tracing tables")
	return store
}

// TestTraceProjectCRUD pins tracing projects: names are unique, a project is found by id and by
// name, and its settings round-trip.
func TestTraceProjectCRUD(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)

	project := &tables.TableTraceProject{Name: "checkout-agent", RetentionDays: new(30), MaskingRules: []tables.TraceMaskingRule{{Name: "emails", Pattern: `[\w.]+@[\w.]+`, Replacement: "[email]"}}}
	require.NoError(t, store.CreateTraceProject(ctx, project))
	require.NotEmpty(t, project.ID, "the store assigns the id")
	assert.ErrorIs(t, store.CreateTraceProject(ctx, &tables.TableTraceProject{Name: "checkout-agent"}), ErrTraceProjectExists)

	byName, err := store.GetTraceProjectByName(ctx, "checkout-agent")
	require.NoError(t, err)
	assert.Equal(t, project.ID, byName.ID)
	assert.Equal(t, 30, *byName.RetentionDays)
	require.Len(t, byName.MaskingRules, 1)
	assert.Equal(t, "[email]", byName.MaskingRules[0].Replacement)

	byName.Description = "prod"
	byName.RetentionDays = nil
	require.NoError(t, store.UpdateTraceProject(ctx, byName))
	byID, err := store.GetTraceProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, "prod", byID.Description)
	assert.Nil(t, byID.RetentionDays, "a cleared retention falls back to the global setting")

	projects, err := store.ListTraceProjects(ctx)
	require.NoError(t, err)
	assert.Len(t, projects, 1)

	require.NoError(t, store.DeleteTraceProject(ctx, project.ID))
	_, err = store.GetTraceProject(ctx, project.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, store.DeleteTraceProject(ctx, project.ID), ErrNotFound)
}

// TestTracingKeyCRUD pins tracing keys: only the hash of the key is stored, a key is found by that
// hash, and its bindings round-trip.
func TestTracingKeyCRUD(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)

	value, err := tables.NewTracingKeyValue()
	require.NoError(t, err)
	key := &tables.TableTracingKey{Name: "ci", ProjectIDs: []string{"p1", "p2"}, DefaultProjectID: "p1", VirtualKeyIDs: []string{"vk1"}, LogContent: true, Enabled: true}
	key.SetValue(value)
	require.NoError(t, store.CreateTracingKey(ctx, key))
	assert.NotContains(t, key.KeyHash, value)
	assert.Equal(t, tables.HashTracingKey(value), key.KeyHash)
	assert.True(t, len(key.KeyPrefix) > 0 && len(key.KeyPrefix) < len(value), "only a short prefix is kept for display")

	found, err := store.GetTracingKeyByHash(ctx, tables.HashTracingKey(value))
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "p2"}, found.ProjectIDs)
	assert.Equal(t, []string{"vk1"}, found.VirtualKeyIDs)
	assert.True(t, found.AllowsProject("p2"))
	assert.False(t, found.AllowsProject("p3"))
	_, err = store.GetTracingKeyByHash(ctx, tables.HashTracingKey("bf-tr-other"))
	assert.ErrorIs(t, err, ErrNotFound)

	found.Enabled = false
	found.ProjectIDs = []string{"p1"}
	require.NoError(t, store.UpdateTracingKey(ctx, found))
	keys, err := store.ListTracingKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.False(t, keys[0].Enabled)
	assert.Equal(t, []string{"p1"}, keys[0].ProjectIDs)

	require.NoError(t, store.DeleteTracingKey(ctx, found.ID))
	assert.ErrorIs(t, store.DeleteTracingKey(ctx, found.ID), ErrNotFound)
}

// An update that loses a race with a delete reports ErrNotFound and does not bring the
// project back. GORM's Save inserts the row when its update matches nothing, which would
// resurrect a project deleted between the read and the write.
func TestUpdateTraceProjectDoesNotResurrectADeletedProject(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)
	project := &tables.TableTraceProject{Name: "deleted-meanwhile"}
	require.NoError(t, store.CreateTraceProject(ctx, project))

	// The row disappears right before GORM updates it, as if a delete committed between
	// the read and the write. Any insert after that is the resurrection.
	table := (tables.TableTraceProject{}).TableName()
	inserted := false
	update, create := "test:delete-before-update", "test:watch-insert"
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register(update, func(db *gorm.DB) {
		if db.Statement.Table == table {
			db.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM trace_projects WHERE id = ?", project.ID)
		}
	}))
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register(create, func(db *gorm.DB) {
		if db.Statement.Table == table {
			inserted = true
		}
	}))
	t.Cleanup(func() {
		_ = store.DB().Callback().Update().Remove(update)
		_ = store.DB().Callback().Create().Remove(create)
	})

	project.Description = "late edit"
	assert.ErrorIs(t, store.UpdateTraceProject(ctx, project), ErrNotFound)
	assert.False(t, inserted, "the update must not insert the deleted project again")
}

// A key's last use is written by every request that uses it, apart from its settings. An
// update of the settings keeps the last use stored when it writes, even one recorded after
// the caller read the key, and does not bring back a key deleted meanwhile.
func TestUpdateTracingKeyKeepsItsLastUseAndDoesNotResurrectIt(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)
	value, err := tables.NewTracingKeyValue()
	require.NoError(t, err)
	key := &tables.TableTracingKey{Name: "ci", ProjectIDs: []string{"p1"}, LogContent: true, Enabled: true}
	key.SetValue(value)
	require.NoError(t, store.CreateTracingKey(ctx, key))
	loaded, err := store.GetTracingKey(ctx, key.ID)
	require.NoError(t, err)

	table := (tables.TableTracingKey{}).TableName()
	used := time.Now().UTC().Truncate(time.Second)
	var deleteBefore bool
	inserted := false
	update, create := "test:touch-before-update", "test:watch-key-insert"
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register(update, func(db *gorm.DB) {
		if db.Statement.Table != table {
			return
		}
		if deleteBefore {
			db.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM tracing_keys WHERE id = ?", key.ID)
			return
		}
		// The key is used right before the update writes.
		db.Session(&gorm.Session{NewDB: true}).Exec("UPDATE tracing_keys SET last_used_at = ? WHERE id = ?", used, key.ID)
	}))
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register(create, func(db *gorm.DB) {
		if db.Statement.Table == table {
			inserted = true
		}
	}))
	t.Cleanup(func() {
		_ = store.DB().Callback().Update().Remove(update)
		_ = store.DB().Callback().Create().Remove(create)
	})

	loaded.Name = "renamed"
	require.NoError(t, store.UpdateTracingKey(ctx, loaded))
	stored, err := store.GetTracingKey(ctx, key.ID)
	require.NoError(t, err)
	assert.Equal(t, "renamed", stored.Name)
	require.NotNil(t, stored.LastUsedAt, "the update keeps the last use")
	assert.True(t, stored.LastUsedAt.Equal(used))

	deleteBefore = true
	loaded.Name = "late edit"
	assert.ErrorIs(t, store.UpdateTracingKey(ctx, loaded), ErrNotFound)
	assert.False(t, inserted, "the update must not insert the deleted key again")
}

// TestTraceProjectNameRaceReturnsErrTraceProjectExists pins that the unique-name violation a write
// hits when a rival row lands after the name check (injected by a callback here, not a second
// connection) is reported as
// ErrTraceProjectExists, for a create and for a rename, so callers can load the winning project.
func TestTraceProjectNameRaceReturnsErrTraceProjectExists(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)
	renamed := &tables.TableTraceProject{Name: "before-rename"}
	require.NoError(t, store.CreateTraceProject(ctx, renamed))

	// The racing row lands between the name check and the write.
	table := (tables.TableTraceProject{}).TableName()
	rivals := 0
	insertRival := func(db *gorm.DB) {
		if db.Statement.Table == table {
			// The rival's insert has to succeed, or the test would pass on any failure.
			res := db.Session(&gorm.Session{NewDB: true}).Exec("INSERT INTO trace_projects (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)", "rival-"+db.Statement.Context.Value(rivalKey{}).(string), "taken", time.Now(), time.Now())
			require.NoError(t, res.Error)
			rivals++
		}
	}
	create, update := "test:rival-before-create", "test:rival-before-update"
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register(create, insertRival))
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register(update, insertRival))
	t.Cleanup(func() {
		_ = store.DB().Callback().Create().Remove(create)
		_ = store.DB().Callback().Update().Remove(update)
	})

	err := store.CreateTraceProject(context.WithValue(ctx, rivalKey{}, "create"), &tables.TableTraceProject{Name: "taken"})
	assert.ErrorIs(t, err, ErrTraceProjectExists, "a create that loses the race reports the taken name: %v", err)
	assert.Equal(t, 1, rivals, "the rival row was inserted once for the create")

	require.NoError(t, store.DB().Exec("DELETE FROM trace_projects WHERE name = ?", "taken").Error)
	renamed.Name = "taken"
	err = store.UpdateTraceProject(context.WithValue(ctx, rivalKey{}, "update"), renamed)
	assert.ErrorIs(t, err, ErrTraceProjectExists, "a rename that loses the race reports the taken name: %v", err)
	assert.Equal(t, 2, rivals, "the rival row was inserted once more for the rename")
}

type rivalKey struct{}

// Grants for one key that run at the same time all stay: each adds its project to the key's
// current projects. A repeated grant adds nothing, and a missing key is ErrNotFound.
func TestGrantTracingKeyProjectKeepsEveryGrant(t *testing.T) {
	ctx := context.Background()
	// A file store, so each grant runs on its own connection.
	opened, err := newSqliteConfigStore(ctx, &SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	store := opened.(*RDBConfigStore)
	t.Cleanup(func() { _ = store.Close(ctx) })
	value, err := tables.NewTracingKeyValue()
	require.NoError(t, err)
	key := &tables.TableTracingKey{Name: "maker", ProjectIDs: []string{"p0"}, CanCreateProjects: true, Enabled: true}
	key.SetValue(value)
	require.NoError(t, store.CreateTracingKey(ctx, key))

	const grants = 8
	var wg sync.WaitGroup
	errs := make([]error, grants)
	for i := range grants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = store.GrantTracingKeyProject(ctx, key.ID, fmt.Sprintf("p%d", i+1))
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.NoError(t, store.GrantTracingKeyProject(ctx, key.ID, "p1"))
	stored, err := store.GetTracingKey(ctx, key.ID)
	require.NoError(t, err)
	want := []string{"p0"}
	for i := range grants {
		want = append(want, fmt.Sprintf("p%d", i+1))
	}
	assert.ElementsMatch(t, want, stored.ProjectIDs)
	assert.ErrorIs(t, store.GrantTracingKeyProject(ctx, "missing", "p1"), ErrNotFound)
}

// TestTracingProjectBackends runs tracing project CRUD, non-resurrection on concurrent delete,
// and unique-name conflict handling across SQLite and Postgres.
func TestTracingProjectBackends(t *testing.T) {
	backends := []evalQABackend{
		{name: "sqlite", setup: setupTracingTestStore},
		{
			name: "postgres",
			setup: func(t *testing.T) *RDBConfigStore {
				t.Helper()
				s := trySetupEvalQAPostgresStore(t, "evalsqa_tracing_projects", &tables.TableTraceProject{})
				if s == nil {
					t.Skip("Postgres not available")
				}
				return s
			},
		},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			ctx := context.Background()
			store := backend.setup(t)

			project := &tables.TableTraceProject{Name: "checkout-agent", Description: "agent", RetentionDays: new(30)}
			require.NoError(t, store.CreateTraceProject(ctx, project))
			require.NotEmpty(t, project.ID)
			assert.ErrorIs(t, store.CreateTraceProject(ctx, &tables.TableTraceProject{Name: "checkout-agent"}), ErrTraceProjectExists)

			byName, err := store.GetTraceProjectByName(ctx, "checkout-agent")
			require.NoError(t, err)
			assert.Equal(t, project.ID, byName.ID)
			assert.Equal(t, 30, *byName.RetentionDays)

			byName.Description = "prod"
			byName.RetentionDays = nil
			require.NoError(t, store.UpdateTraceProject(ctx, byName))
			byID, err := store.GetTraceProject(ctx, project.ID)
			require.NoError(t, err)
			assert.Equal(t, "prod", byID.Description)
			assert.Nil(t, byID.RetentionDays)

			// Update after concurrent delete does not resurrect the project.
			doomed := &tables.TableTraceProject{Name: "doomed-project"}
			require.NoError(t, store.CreateTraceProject(ctx, doomed))
			table := (tables.TableTraceProject{}).TableName()
			deleteHook := "test:pg-delete-before-update"
			watchInsert := "test:pg-watch-insert"
			inserted := false
			require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register(deleteHook, func(db *gorm.DB) {
				if db.Statement.Table == table {
					db.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM trace_projects WHERE id = ?", doomed.ID)
				}
			}))
			require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register(watchInsert, func(db *gorm.DB) {
				if db.Statement.Table == table {
					inserted = true
				}
			}))
			t.Cleanup(func() {
				_ = store.DB().Callback().Update().Remove(deleteHook)
				_ = store.DB().Callback().Create().Remove(watchInsert)
			})
			doomed.Description = "late"
			assert.ErrorIs(t, store.UpdateTraceProject(ctx, doomed), ErrNotFound)
			assert.False(t, inserted, "the update must not insert the deleted project again")
			require.NoError(t, store.DB().Callback().Update().Remove(deleteHook))
			require.NoError(t, store.DB().Callback().Create().Remove(watchInsert))

			// Delete and missing-delete.
			require.NoError(t, store.DeleteTraceProject(ctx, project.ID))
			assert.ErrorIs(t, store.DeleteTraceProject(ctx, project.ID), ErrNotFound)
		})
	}
}
