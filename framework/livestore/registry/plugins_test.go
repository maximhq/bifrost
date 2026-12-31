package registry

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestPluginsPageAndByName checks that plugin pages walk every plugin in name order whatever order
// they were created in, that a record carries the plugin as the config store reads it, config,
// path and placement included, and that a name with no row is left out.
func TestPluginsPageAndByName(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for _, name := range []string{"gamma", "alpha", "beta"} {
		require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{Name: name, Enabled: true, Config: map[string]any{"api_key": "sk-" + name}}))
	}

	var names []string
	after := ""
	for {
		rows, next, err := PluginsPage(ctx, store.DB(), after, 2)
		require.NoError(t, err)
		for _, p := range rows {
			names = append(names, PluginName(p))
		}
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, []string{"alpha", "beta", "gamma"}, names)

	rows, err := PluginsByName(ctx, store.DB(), []string{"beta", "gone"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	stored, err := store.GetPlugin(ctx, "beta")
	require.NoError(t, err)
	require.Equal(t, &Plugin{Name: stored.Name, Enabled: stored.Enabled, Path: stored.Path, Config: stored.Config, Placement: stored.Placement, Order: stored.Order, Position: int64(stored.ID)}, rows[0],
		"the record is the plugin the config store reads")
	require.Equal(t, map[string]any{"api_key": "sk-beta"}, rows[0].Config)
}

// TestAPluginStoredUnreadableFailsEveryReadOfIt checks that a plugin whose stored config does not
// decode fails every page and by-name read that reaches it with configstore.ErrConfigUnreadable
// naming it, while a read that reaches no such plugin loads.
func TestAPluginStoredUnreadableFailsEveryReadOfIt(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{Name: name, Enabled: true, Config: map[string]any{"setting": name}}))
	}
	require.NoError(t, store.DB().Model(&tables.TablePlugin{}).Where("name = ?", "beta").UpdateColumn("config_json", "not json").Error)

	_, _, err := PluginsPage(ctx, store.DB(), "", 10)
	requireUnreadable(t, err, "beta")
	_, err = PluginsByName(ctx, store.DB(), []string{"alpha", "beta"})
	requireUnreadable(t, err, "beta")

	rows, err := PluginsByName(ctx, store.DB(), []string{"alpha", "gamma"})
	require.NoError(t, err, "a read that reaches no unreadable plugin loads")
	require.Len(t, rows, 2)
}

// TestPluginFromConfigKeepsWhatItsRowStores checks that config.json's entry becomes the record its
// row would, at its place in config.json: semaphore_size, inject_timeout and version, which no row
// stores, are left out.
func TestPluginFromConfigKeepsWhatItsRowStores(t *testing.T) {
	path := "/plugins/custom.so"
	placement := schemas.PluginPlacementPreBuiltin
	order := 3
	size := 8
	timeout := "2s"
	version := int16(2)
	got := PluginFromConfig(&schemas.PluginConfig{
		Name: "custom", Enabled: true, Path: &path, Config: map[string]any{"a": "b"}, Placement: &placement, Order: &order,
		SemaphoreSize: &size, InjectTimeout: &timeout, Version: &version,
	}, 2)
	require.Equal(t, &Plugin{Name: "custom", Enabled: true, Path: &path, Config: map[string]any{"a": "b"}, Placement: &placement, Order: &order, Position: 2}, got)
}
