package routers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFindStore pins where the config store is looked for: --config-db first, then config.json's
// config_store section, then config.db next to config.json; never for --file-only or a gateway
// without a store, and never guessed for a values file.
func TestFindStore(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "config.json")
	writeFile(t, filepath.Join(dir, "config.db"), "")
	writeFile(t, filepath.Join(dir, "other.db"), "")

	source, ok, err := findStore(Options{ConfigPath: input}, &declared{}, input)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(dir, "config.db"), source.sqlite, "config.db next to config.json when it names no store")

	source, ok, err = findStore(Options{ConfigPath: input}, &declared{store: &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: "other.db"}}}, input)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(dir, "other.db"), source.sqlite, "a relative path is found next to config.json")

	_, ok, err = findStore(Options{ConfigPath: input}, &declared{storeDisabled: true}, input)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = findStore(Options{ConfigPath: input, FileOnly: true}, &declared{}, input)
	require.NoError(t, err)
	assert.False(t, ok)

	_, _, err = findStore(Options{ValuesPath: filepath.Join(dir, "values.yaml")}, &declared{}, filepath.Join(dir, "values.yaml"))
	require.ErrorContains(t, err, "--config-db")

	empty := t.TempDir()
	_, _, err = findStore(Options{ConfigPath: filepath.Join(empty, "config.json")}, &declared{}, filepath.Join(empty, "config.json"))
	require.ErrorContains(t, err, "--file-only")
	// A store config.json names but this machine does not have, as a container without a volume
	// leaves it, points at --file-only too.
	_, _, err = findStore(Options{ConfigPath: filepath.Join(empty, "config.json")},
		&declared{store: &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: "gone.db"}}}, filepath.Join(empty, "config.json"))
	require.ErrorContains(t, err, "pass --config-db with its path, or --file-only when the store keeps nothing between restarts")

	source, ok, err = findStore(Options{ConfigDB: "postgres://bifrost:secret@localhost:5432/bifrost?sslmode=disable"}, &declared{}, input)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "postgres localhost:5432/bifrost", source.label)
	assert.NotContains(t, source.label, "secret", "the report never shows a password")
}

// TestReadStoreWritesNothing pins that the store is opened so that it cannot be written: a write
// on the connection the command reads with is refused, and the file is left as it was.
func TestReadStoreWritesNothing(t *testing.T) {
	_, dbPath := newUpgradeFixture(t)
	before, err := os.ReadFile(dbPath)
	require.NoError(t, err)

	st, err := readStore(context.Background(), storeSource{label: "test", sqlite: dbPath})
	require.NoError(t, err)
	assert.False(t, st.migrated)
	assert.Len(t, st.rules, 4)

	db := openForWriting(t, readOnlySQLiteDSN(dbPath))
	require.Error(t, db.Exec("DELETE FROM routing_rules").Error, "the read-only connection refuses a write")
	after, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// TestStoreFromFlag pins how --config-db is read, and that an error never repeats the value, which
// can hold a password.
func TestStoreFromFlag(t *testing.T) {
	source, err := storeFromFlag("user=bifrost password=hunter2")
	require.NoError(t, err)
	assert.NotEmpty(t, source.postgres, "a key=value connection string is Postgres whichever keys it sets")
	assert.NotContains(t, source.label, "hunter2")

	_, err = storeFromFlag("/no/such/dir/hunter2.db")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "hunter2")
}
