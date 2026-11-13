package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTraceProjectsWithSavedMaskingRulesAreNamed pins the boot check for masking rules an earlier
// build saved: a database without the old column has none, and on one with it only the projects whose
// column holds rules are named, in name order.
func TestTraceProjectsWithSavedMaskingRulesAreNamed(t *testing.T) {
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, noopTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	db := store.DB()

	names, err := traceProjectsWithUnappliedMasking(ctx, db)
	require.NoError(t, err)
	assert.Empty(t, names, "a database without the old column has no saved rules")

	require.NoError(t, db.Exec("ALTER TABLE trace_projects ADD COLUMN masking_json text").Error)
	require.NoError(t, db.Exec(`INSERT INTO trace_projects (id, name, masking_json, created_at, updated_at) VALUES
		('a', 'zeta', '[{"name":"email","pattern":"@","replacement":"[at]"}]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		('b', 'alpha', '[{"name":"card","pattern":"\\d{16}","replacement":"[card]"}]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		('c', 'none', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		('d', 'empty', '[]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
		('e', 'blank', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`).Error)
	names, err = traceProjectsWithUnappliedMasking(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "zeta"}, names)
}
