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

// followTagStore makes mc follow a live store loaded from a new sqlite config store holding one
// provider ("openai"), as a catalog from Init does, and returns the config store.
func followTagStore(t *testing.T, mc *ModelCatalog) configstore.ConfigStore {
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
	mc.store = store
	mc.configStore = cs
	return cs
}

// taggedCatalog builds a catalog following a live store with one provider ("openai"), and returns
// it with the config store.
func taggedCatalog(t *testing.T) (*ModelCatalog, configstore.ConfigStore) {
	t.Helper()
	mc := catalogForTest(t, nil)
	return mc, followTagStore(t, mc)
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

// TestApplyModelTags pins the lookup by ID then alias, replacement of upstream tags, and the
// nil-catalog behavior.
func TestApplyModelTags(t *testing.T) {
	ctx := context.Background()
	mc, cs := taggedCatalog(t)
	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1", []string{"prod"}))
	require.NoError(t, cs.SetModelTags(ctx, "openai", "gpt-5.1-2026-01-01", []string{"pinned"}))
	require.NoError(t, mc.RefreshModelTags(ctx))

	byID := &schemas.Model{ID: "openai/gpt-5.1", Tags: []string{"from-upstream"}}
	mc.ApplyModelTags(byID)
	assert.Equal(t, []string{"prod"}, byID.Tags, "gateway tags replace whatever the field held")

	alias := "gpt-5.1-2026-01-01"
	byAlias := &schemas.Model{ID: "openai/my-deployment", Alias: &alias}
	mc.ApplyModelTags(byAlias)
	assert.Equal(t, []string{"pinned"}, byAlias.Tags, "the alias is the fallback lookup")

	untagged := &schemas.Model{ID: "openai/o3", Tags: []string{"from-upstream"}}
	mc.ApplyModelTags(untagged)
	assert.Nil(t, untagged.Tags)

	var nilCatalog *ModelCatalog
	cleared := &schemas.Model{ID: "openai/gpt-5.1", Tags: []string{"from-upstream"}}
	nilCatalog.ApplyModelTags(cleared)
	assert.Nil(t, cleared.Tags, "without a catalog a model carries no tags")
	nilCatalog.ApplyModelTags(nil)

	assert.True(t, mc.HasModelTags())
	assert.False(t, nilCatalog.HasModelTags())
	assert.False(t, catalogForTest(t, nil).HasModelTags(), "a catalog with no tags has none")
	assert.Equal(t, []string{"pinned"}, mc.ModelTagsFor(schemas.OpenAI, "my-deployment", &alias), "ModelTagsFor falls back to the alias")
}
