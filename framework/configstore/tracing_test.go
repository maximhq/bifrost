package configstore

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupTracingTestStore extends the base test store with the tracing tables.
func setupTracingTestStore(t *testing.T) *RDBConfigStore {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableTraceProject{}), "migrate tracing tables")
	return store
}

// TestTraceProjectCRUD pins tracing projects: names are unique, a project is found by id and by
// name, and its name, description and retention round-trip.
func TestTraceProjectCRUD(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)

	project := &tables.TableTraceProject{Name: "checkout-agent", Description: "agent", RetentionDays: new(30)}
	require.NoError(t, store.CreateTraceProject(ctx, project))
	require.NotEmpty(t, project.ID, "the store assigns the id")
	assert.ErrorIs(t, store.CreateTraceProject(ctx, &tables.TableTraceProject{Name: "checkout-agent"}), ErrTraceProjectExists)

	byName, err := store.GetTraceProjectByName(ctx, "checkout-agent")
	require.NoError(t, err)
	assert.Equal(t, project.ID, byName.ID)
	assert.Equal(t, 30, *byName.RetentionDays)
	assert.Equal(t, "agent", byName.Description)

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

// A database migrated by a build that kept per-project settings still has their columns
// (masking_json, forward_json, evaluators_json). Projects are created, read and updated there, and
// the old columns keep what they held.
func TestTraceProjectsWorkOnADatabaseWithTheOldSettingsColumns(t *testing.T) {
	ctx := context.Background()
	store := setupTracingTestStore(t)
	db := store.DB()
	for _, column := range []string{"masking_json", "forward_json", "evaluators_json"} {
		require.NoError(t, db.Exec("ALTER TABLE trace_projects ADD COLUMN "+column+" text").Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO trace_projects (id, name, evaluators_json, created_at, updated_at) VALUES ('old', 'old-project', '[{"evaluator_id":"e1"}]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`).Error)

	project := &tables.TableTraceProject{Name: "new-project"}
	require.NoError(t, store.CreateTraceProject(ctx, project))
	got, err := store.GetTraceProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, "new-project", got.Name)

	old, err := store.GetTraceProject(ctx, "old")
	require.NoError(t, err)
	old.Description = "kept"
	require.NoError(t, store.UpdateTraceProject(ctx, old))
	var evaluators string
	require.NoError(t, db.Raw("SELECT evaluators_json FROM trace_projects WHERE id = 'old'").Scan(&evaluators).Error)
	assert.Equal(t, `[{"evaluator_id":"e1"}]`, evaluators)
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
