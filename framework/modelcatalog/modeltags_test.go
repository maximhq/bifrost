package modelcatalog

import (
	"context"
	"path/filepath"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// taggedCatalog builds a catalog that follows a live store loaded from a sqlite config store with
// one provider ("openai"), as one from Init does, and returns it with the config store.
func taggedCatalog(t *testing.T) (*ModelCatalog, configstore.ConfigStore) {
	t.Helper()
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	require.NoError(t, cs.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	store, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(store.Close)
	require.NoError(t, store.LoadAll(ctx, cs.DB()))
	mc := catalogForTest(t, nil)
	mc.store = store
	mc.configStore = cs
	return mc, cs
}

// TestModelTagsFollowTheLiveStore covers the tags read from the live store: nothing before a
// write is followed, a refresh brings a tag write in whole, a replace and a clear are followed, a
// reader gets a copy, and the filter reads the record in place.
func TestModelTagsFollowTheLiveStore(t *testing.T) {
	ctx := context.Background()
	mc, cs := taggedCatalog(t)
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"))

	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", []string{"prod", "approved-for-pii"}))
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"), "a committed write is not in memory until it is followed")
	require.NoError(t, mc.RefreshModelTags(ctx))
	assert.Equal(t, []string{"approved-for-pii", "prod"}, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"))
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-4o"))
	assert.Nil(t, mc.GetModelTags(schemas.Anthropic, "gpt-5.1"))

	got := mc.GetModelTags(schemas.OpenAI, "gpt-5.1")
	got[0] = "mutated"
	assert.Equal(t, "approved-for-pii", mc.GetModelTags(schemas.OpenAI, "gpt-5.1")[0], "callers must get a copy")

	assert.True(t, mc.ModelHasAllTags(schemas.OpenAI, "gpt-5.1", []string{"prod"}))
	assert.True(t, mc.ModelHasAllTags(schemas.OpenAI, "gpt-5.1", []string{"prod", "approved-for-pii"}))
	assert.False(t, mc.ModelHasAllTags(schemas.OpenAI, "gpt-5.1", []string{"prod", "staging"}))
	assert.False(t, mc.ModelHasAllTags(schemas.OpenAI, "gpt-4o", []string{"prod"}), "an untagged model has none of them")
	assert.True(t, mc.ModelHasAllTags(schemas.OpenAI, "gpt-4o", nil), "no tags wanted matches every model")

	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", []string{"staging"}))
	require.NoError(t, mc.RefreshModelTags(ctx))
	assert.Equal(t, []string{"staging"}, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"), "a refresh replaces the tags as a whole")

	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", nil))
	require.NoError(t, mc.RefreshModelTags(ctx))
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"), "cleared tags leave no record")
}

// TestModelTagsGoWithTheirProvider checks that deleting a provider takes its model tags out of
// memory with its record, so a provider created later under the same name starts untagged.
func TestModelTagsGoWithTheirProvider(t *testing.T) {
	ctx := context.Background()
	mc, cs := taggedCatalog(t)
	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", []string{"prod"}))
	require.NoError(t, mc.RefreshModelTags(ctx))
	require.Equal(t, []string{"prod"}, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"))

	require.NoError(t, cs.DeleteProvider(ctx, schemas.OpenAI))
	require.NoError(t, mc.store.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindProvider, ID: "openai", Remove: true}}))
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"), "the provider's removal removes its model tag records")
}

// TestModelTagsWithoutAStoreAreNoOps covers the catalogs with nothing to read tags from.
func TestModelTagsWithoutAStoreAreNoOps(t *testing.T) {
	ctx := context.Background()
	var nilCatalog *ModelCatalog
	assert.Nil(t, nilCatalog.GetModelTags(schemas.OpenAI, "gpt-5.1"))
	assert.True(t, nilCatalog.ModelHasAllTags(schemas.OpenAI, "gpt-5.1", nil))
	assert.False(t, nilCatalog.ModelHasAllTags(schemas.OpenAI, "gpt-5.1", []string{"prod"}))
	require.NoError(t, nilCatalog.RefreshModelTags(ctx))

	mc := catalogForTest(t, nil)
	require.NoError(t, mc.RefreshModelTags(ctx), "without a config store there are no tags to refresh")
	assert.Nil(t, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"))
}

// TestReloadFromDBRefreshesModelTags checks that a peer's reload, which runs ReloadFromDB, brings
// in the tags another node wrote, and that the tags are refreshed even when the pricing reload
// fails first: neither failure hides the other.
func TestReloadFromDBRefreshesModelTags(t *testing.T) {
	ctx := context.Background()
	mc, cs := taggedCatalog(t)
	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", []string{"prod"}))
	_ = mc.ReloadFromDB(ctx) // the pricing reload may fail here; the tags must be refreshed anyway
	assert.Equal(t, []string{"prod"}, mc.GetModelTags(schemas.OpenAI, "gpt-5.1"))
}
