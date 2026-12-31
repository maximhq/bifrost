package modelcatalog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// initDatasheetOverrideCatalog boots a catalog on a shared sqlite store, with a
// live store of its own loaded from it, local datasheet files and MCP library
// sync disabled.
func initDatasheetOverrideCatalog(t *testing.T, cs configstore.ConfigStore, dir string) *ModelCatalog {
	t.Helper()
	pricingURL := "file://" + filepath.Join(dir, "pricing.json")
	paramsURL := "file://" + filepath.Join(dir, "params.json")
	disabled := int64(0)
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	require.NoError(t, live.LoadAll(context.Background(), cs.DB()))
	mc, err := Init(context.Background(), &Config{
		PricingURL:             &pricingURL,
		ModelParametersURL:     &paramsURL,
		MCPLibrarySyncInterval: &disabled,
	}, cs, live, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Cleanup() })
	return mc
}

// A saved override applies on the node that wrote it, fires the peer reload
// hook, survives a forced re-sync, and reaches a peer through ReloadFromDB.
func TestSaveDatasheetOverride_AppliesSurvivesSyncAndReachesPeers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","context_length":128000,"input_cost_per_token":0.0000025,"output_cost_per_token":0.00001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","max_output_tokens":16384}}`), 0o600))
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })

	leader := initDatasheetOverrideCatalog(t, cs, dir)
	peer := initDatasheetOverrideCatalog(t, cs, dir)
	hookCalls := 0
	leader.SetAfterSyncHook(func(context.Context) { hookCalls++ })
	require.Equal(t, 1, hookCalls, "startup refreshed the shared database")
	hookCalls = 0

	row := &configstoreTables.TableDatasheetOverride{
		Provider:     "openai",
		Model:        "gpt-4o",
		Mode:         "chat",
		PricingPatch: json.RawMessage(`{"context_length":64000}`),
		ParamsPatch:  json.RawMessage(`{"max_output_tokens":4096}`),
	}
	require.NoError(t, leader.SaveDatasheetOverride(ctx, row))
	require.NotEmpty(t, row.ID)
	assert.Equal(t, 1, hookCalls)
	assert.JSONEq(t, `{"pricing":{"context_length":128000},"params":{"max_output_tokens":16384}}`, string(row.Baseline))

	assert.Equal(t, 64000, *leader.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength)
	assert.Equal(t, 4096, *leader.GetModelCapabilities(schemas.OpenAI, "gpt-4o").MaxOutputTokens)

	require.NoError(t, leader.ForceReloadPricing(ctx))
	assert.Equal(t, 64000, *leader.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength, "a forced sync keeps the override")
	assert.Equal(t, 4096, *leader.GetModelCapabilities(schemas.OpenAI, "gpt-4o").MaxOutputTokens)

	assert.Equal(t, 128000, *peer.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength, "peer has not reloaded yet")
	require.NoError(t, peer.ReloadFromDB(ctx))
	assert.Equal(t, 64000, *peer.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength)

	require.NoError(t, leader.DeleteDatasheetOverride(ctx, row.ID))
	assert.Equal(t, 128000, *leader.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength)
	assert.Equal(t, 16384, *leader.GetModelCapabilities(schemas.OpenAI, "gpt-4o").MaxOutputTokens)
	assert.Equal(t, 3, hookCalls, "save, forced sync and delete each ask peers to reload")
}

func TestSaveDatasheetOverride_RejectsInvalidPatch(t *testing.T) {
	err := ValidateDatasheetOverride(&configstoreTables.TableDatasheetOverride{
		Provider: "openai", Model: "gpt-4o", PricingPatch: json.RawMessage(`{"not_a_field":1}`),
	})
	require.ErrorContains(t, err, `unknown field "not_a_field"`)
}

// Saving a spelling that differs only by case updates the target's existing
// override (same ID, one stored row) rather than adding a second one that
// would fight it; deleting it restores the upstream value.
func TestSaveDatasheetOverride_CaseVariantUpdatesTheSameOverride(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","context_length":128000,"input_cost_per_token":0.0000025,"output_cost_per_token":0.00001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","max_output_tokens":16384}}`), 0o600))
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	mc := initDatasheetOverrideCatalog(t, cs, dir)

	first := &configstoreTables.TableDatasheetOverride{Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: json.RawMessage(`{"context_length":64000}`)}
	require.NoError(t, mc.SaveDatasheetOverride(ctx, first))
	variant := &configstoreTables.TableDatasheetOverride{Provider: "OpenAI", Model: "GPT-4o", Mode: "Chat", PricingPatch: json.RawMessage(`{"context_length":32000}`)}
	require.NoError(t, mc.SaveDatasheetOverride(ctx, variant))
	assert.Equal(t, first.ID, variant.ID, "the case variant reuses the target's override")

	stored, err := cs.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, stored, 1, "one stored row per target")
	assert.Equal(t, 32000, *mc.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength)

	require.NoError(t, mc.DeleteDatasheetOverride(ctx, variant.ID))
	assert.Equal(t, 128000, *mc.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength, "deleting restores upstream, not another spelling's override")
}

// A pricing patch for a provider that shares another override's pricing row is
// rejected before anything is stored.
func TestSaveDatasheetOverride_FoldedPricingCollisionStoresNothing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"m":{"provider":"bedrock","mode":"chat","input_cost_per_token":0.000001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600))
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	mc := initDatasheetOverrideCatalog(t, cs, dir)

	require.NoError(t, mc.SaveDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{Provider: "bedrock", Model: "m", Mode: "chat", PricingPatch: json.RawMessage(`{"input_cost_per_token":0.000005}`)}))
	err = mc.SaveDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{Provider: "bedrock_mantle", Model: "m", Mode: "chat", PricingPatch: json.RawMessage(`{"input_cost_per_token":0.000006}`)})
	require.Error(t, err)
	stored, err := cs.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	assert.Len(t, stored, 1, "the rejected override is not stored")
}

// The pricing claim is enforced by the shared store: a peer whose in-memory set
// has not seen the leader's save still cannot store a second pricing patch for
// the folded row.
func TestSaveDatasheetOverride_PricingClaimHeldAcrossInstances(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"m":{"provider":"bedrock","mode":"chat","input_cost_per_token":0.000001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600))
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	leader := initDatasheetOverrideCatalog(t, cs, dir)
	peer := initDatasheetOverrideCatalog(t, cs, dir)

	require.NoError(t, leader.SaveDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{Provider: "bedrock", Model: "m", Mode: "chat", PricingPatch: json.RawMessage(`{"input_cost_per_token":0.000005}`)}))
	err = peer.SaveDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{Provider: "bedrock_mantle", Model: "m", Mode: "chat", PricingPatch: json.RawMessage(`{"input_cost_per_token":0.000006}`)})
	require.ErrorIs(t, err, configstore.ErrDatasheetPricingClaimTaken, "the store rejects the peer's colliding save")
	stored, err := cs.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	assert.Len(t, stored, 1, "the rejected override is not stored")
	_, applied := peer.ListDatasheetEntries(DatasheetEntryQuery{OverriddenOnly: true})
	assert.Zero(t, applied, "nor applied in memory")
}

// A stored row whose provider is spelled with capitals (written before
// providers were lowercased) is updated in place by a save, and the save's
// baseline is still read from the canonical pricing row.
func TestSaveDatasheetOverride_StoredMixedCaseProviderKeepsBaseline(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gemini-x":{"provider":"vertex","mode":"chat","context_length":128000,"input_cost_per_token":0.000001}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{}`), 0o600))
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	require.NoError(t, cs.UpsertDatasheetOverride(ctx, &configstoreTables.TableDatasheetOverride{
		ID: "legacy", Provider: "Vertex_AI", Model: "gemini-x", Mode: "chat", PricingPatch: json.RawMessage(`{"context_length":64000}`),
	}))
	mc := initDatasheetOverrideCatalog(t, cs, dir)

	row := &configstoreTables.TableDatasheetOverride{Provider: "vertex_ai", Model: "gemini-x", Mode: "chat", PricingPatch: json.RawMessage(`{"context_length":32000}`)}
	require.NoError(t, mc.SaveDatasheetOverride(ctx, row))
	assert.Equal(t, "legacy", row.ID, "the stored row is updated in place")
	assert.JSONEq(t, `{"pricing":{"context_length":128000}}`, string(row.Baseline), "the baseline is read from the vertex row")
	stored, err := cs.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	assert.Len(t, stored, 1)
}
