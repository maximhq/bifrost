package lib

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// datasheetOverrideTestConfig boots a catalog on sqlite with a local
// datasheet listing gpt-4o at a 128000 context window.
func datasheetOverrideTestConfig(t *testing.T, withStore bool) *Config {
	t.Helper()
	dir := t.TempDir()
	var cs configstore.ConfigStore
	if withStore {
		cs = datasheetOverrideTestStore(t, dir)
	}
	return datasheetOverrideTestReplica(t, dir, cs)
}

// datasheetOverrideTestStore opens a sqlite config store in dir.
func datasheetOverrideTestStore(t *testing.T, dir string) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	return cs
}

// datasheetOverrideTestReplica boots one replica's catalog on cs.
func datasheetOverrideTestReplica(t *testing.T, dir string, cs configstore.ConfigStore) *Config {
	t.Helper()
	SetLogger(&testLogger{})
	ctx := context.Background()
	pricingPath := filepath.Join(dir, "pricing.json")
	paramsPath := filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(pricingPath, []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","context_length":128000,"input_cost_per_token":0.0000025}}`), 0o600))
	require.NoError(t, os.WriteFile(paramsPath, []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","max_output_tokens":16384}}`), 0o600))
	pricingURL, paramsURL := "file://"+pricingPath, "file://"+paramsPath
	disabled := int64(0)
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	if cs != nil {
		require.NoError(t, live.LoadAll(ctx, cs.DB()))
	}
	mc, err := modelcatalog.Init(ctx, &modelcatalog.Config{PricingURL: &pricingURL, ModelParametersURL: &paramsURL, MCPLibrarySyncInterval: &disabled}, cs, live, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Cleanup() })
	return &Config{ConfigStore: cs, ModelCatalog: mc}
}

func gpt4oContextLength(config *Config) int {
	return *config.ModelCatalog.GetModelCapabilityEntryForModel("gpt-4o", schemas.OpenAI).ContextLength
}

// heldDatasheetOverride returns the override config's catalog holds for the exact target, or nil
// when it holds none.
func heldDatasheetOverride(t *testing.T, config *Config, provider, model, mode string) *tables.TableDatasheetOverride {
	t.Helper()
	entry, err := config.ModelCatalog.GetDatasheetEntry(context.Background(), provider, model, mode)
	require.NoError(t, err)
	if entry == nil {
		return nil
	}
	for i := range entry.Overrides {
		o := &entry.Overrides[i]
		if strings.EqualFold(o.Provider, provider) && strings.EqualFold(o.Model, model) && strings.EqualFold(o.Mode, mode) {
			return o
		}
	}
	return nil
}

func parseDatasheetConfig(t *testing.T, body string) *ConfigData {
	t.Helper()
	var cd ConfigData
	require.NoError(t, json.Unmarshal([]byte(body), &cd))
	return &cd
}

func TestGenerateDatasheetOverrideHash(t *testing.T) {
	a := DatasheetOverrideFileConfig{Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: json.RawMessage(`{"a":1,"b":2}`)}
	b := a
	b.PricingPatch = json.RawMessage(`{ "b": 2, "a": 1 }`)
	c := a
	c.PricingPatch = json.RawMessage(`{"a":1,"b":3}`)
	hashA, err := generateDatasheetOverrideHash(a.row())
	require.NoError(t, err)
	hashB, err := generateDatasheetOverrideHash(b.row())
	require.NoError(t, err)
	hashC, err := generateDatasheetOverrideHash(c.row())
	require.NoError(t, err)
	assert.Equal(t, hashA, hashB, "key order and whitespace are not a change")
	assert.NotEqual(t, hashA, hashC)
}

// config.json entries apply at boot; a UI edit of the same target stands while
// the file entry is unchanged, and a changed file entry wins again.
func TestLoadDatasheetOverridesFromFile_HashGatedWithStore(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, true)
	file := parseDatasheetConfig(t, `{"datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`)

	loadDatasheetOverridesFromFile(ctx, config, file)
	assert.Equal(t, 64000, gpt4oContextLength(config))

	// A UI edit carries no config hash, so the save keeps the stored one.
	uiEdit := tables.TableDatasheetOverride{Provider: "openai", Model: "gpt-4o", Mode: "chat", PricingPatch: json.RawMessage(`{"context_length":32000}`)}
	require.NoError(t, config.ModelCatalog.SaveDatasheetOverride(ctx, &uiEdit))

	loadDatasheetOverridesFromFile(ctx, config, file)
	assert.Equal(t, 32000, gpt4oContextLength(config), "an unchanged file entry does not clobber the UI edit")

	changed := parseDatasheetConfig(t, `{"datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":100000}}]}`)
	loadDatasheetOverridesFromFile(ctx, config, changed)
	assert.Equal(t, 100000, gpt4oContextLength(config), "a changed file entry wins")
	rows, err := config.ConfigStore.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	assert.Len(t, rows, 1)
}

// A replica serves an override a peer saved after its catalog loaded.
func TestLoadDatasheetOverridesFromFile_ReplicaServesAnOverrideAPeerSavedFirst(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cs := datasheetOverrideTestStore(t, dir)
	file := `{"datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`

	replica := datasheetOverrideTestReplica(t, dir, cs)
	peer := datasheetOverrideTestReplica(t, dir, cs)
	loadDatasheetOverridesFromFile(ctx, peer, parseDatasheetConfig(t, file))
	require.Equal(t, 64000, gpt4oContextLength(peer))

	loadDatasheetOverridesFromFile(ctx, replica, parseDatasheetConfig(t, file))
	assert.Equal(t, 64000, gpt4oContextLength(replica), "the override the peer saved is served")
	rows, err := cs.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	held := heldDatasheetOverride(t, replica, "openai", "gpt-4o", "chat")
	require.NotNil(t, held)
	assert.Equal(t, rows[0].ID, held.ID)
}

// A replica stops serving an override a peer pruned after its catalog loaded.
func TestLoadDatasheetOverridesFromFile_ReplicaDropsAnOverrideAPeerPruned(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cs := datasheetOverrideTestStore(t, dir)
	seed := datasheetOverrideTestReplica(t, dir, cs)
	loadDatasheetOverridesFromFile(ctx, seed, parseDatasheetConfig(t,
		`{"datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`))

	replica := datasheetOverrideTestReplica(t, dir, cs)
	peer := datasheetOverrideTestReplica(t, dir, cs)
	require.Equal(t, 64000, gpt4oContextLength(replica))
	file := `{"source_of_truth":"config.json","datasheet_overrides":[]}`
	loadDatasheetOverridesFromFile(ctx, peer, parseDatasheetConfig(t, file))
	require.Equal(t, 128000, gpt4oContextLength(peer))

	loadDatasheetOverridesFromFile(ctx, replica, parseDatasheetConfig(t, file))
	assert.Equal(t, 128000, gpt4oContextLength(replica), "the override the peer pruned is no longer served")
	assert.Nil(t, heldDatasheetOverride(t, replica, "openai", "gpt-4o", "chat"))
}

// In config.json source-of-truth mode, a present datasheet_overrides section
// removes stored overrides it no longer lists; an omitted section and split
// mode keep them.
func TestLoadDatasheetOverridesFromFile_SourceOfTruthPrunes(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, true)
	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t,
		`{"datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`))
	require.Equal(t, 64000, gpt4oContextLength(config))

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"datasheet_overrides":[]}`))
	assert.Equal(t, 64000, gpt4oContextLength(config), "split mode keeps stored overrides")

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"source_of_truth":"config.json"}`))
	assert.Equal(t, 64000, gpt4oContextLength(config), "config.json mode without the section keeps stored overrides")

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"source_of_truth":"config.json","datasheet_overrides":null}`))
	assert.Equal(t, 64000, gpt4oContextLength(config), "config.json mode with a null section keeps stored overrides")

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"source_of_truth":"config.json","datasheet_overrides":[]}`))
	assert.Equal(t, 128000, gpt4oContextLength(config), "config.json mode removes overrides the file dropped")
}

// A file entry that names a stored override's target with different casing is
// that override: the load updates it and the config.json prune keeps it.
func TestLoadDatasheetOverridesFromFile_CaseVariantTargetIsNotPruned(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, true)
	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t,
		`{"source_of_truth":"config.json","datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`))
	require.Equal(t, 64000, gpt4oContextLength(config))

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t,
		`{"source_of_truth":"config.json","datasheet_overrides":[{"provider":"OpenAI","model":"GPT-4o","mode":"Chat","pricing_patch":{"context_length":32000}}]}`))
	assert.Equal(t, 32000, gpt4oContextLength(config), "the case variant updates the stored override and is not pruned")
	rows, err := config.ConfigStore.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	assert.Len(t, rows, 1)
}

// In config.json source-of-truth mode, a file entry that fails validation is
// skipped but still counts as listed, so its stored override is not pruned.
func TestLoadDatasheetOverridesFromFile_InvalidEntryIsNotPruned(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, true)
	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t,
		`{"source_of_truth":"config.json","datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}}]}`))
	require.Equal(t, 64000, gpt4oContextLength(config))

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t,
		`{"source_of_truth":"config.json","datasheet_overrides":[{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_lenght":64000}}]}`))
	assert.Equal(t, 64000, gpt4oContextLength(config), "a typo in the file must not erase the saved override")
}

// Two file entries for one target: the first wins, on every load.
func TestLoadDatasheetOverridesFromFile_DuplicateTargetFirstWins(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, true)
	file := parseDatasheetConfig(t, `{"datasheet_overrides":[
		{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}},
		{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":32000}}
	]}`)
	for load := 1; load <= 2; load++ {
		loadDatasheetOverridesFromFile(ctx, config, file)
		assert.Equal(t, 64000, gpt4oContextLength(config), "load %d", load)
	}
}

// Without a config store the entries apply in memory; invalid ones are skipped.
func TestLoadDatasheetOverridesFromFile_NoStore(t *testing.T) {
	ctx := context.Background()
	config := datasheetOverrideTestConfig(t, false)
	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"datasheet_overrides":[
		{"provider":"openai","model":"gpt-4o","mode":"chat","pricing_patch":{"context_length":64000}},
		{"provider":"openai","model":"bad","pricing_patch":{"not_a_field":1}}
	]}`))
	assert.Equal(t, 64000, gpt4oContextLength(config))
	_, installed := config.ModelCatalog.ListDatasheetEntries(modelcatalog.DatasheetEntryQuery{Search: "bad", OverriddenOnly: true})
	assert.Zero(t, installed, "the invalid entry is not installed")

	loadDatasheetOverridesFromFile(ctx, config, parseDatasheetConfig(t, `{"source_of_truth":"config.json","datasheet_overrides":[]}`))
	assert.Equal(t, 128000, gpt4oContextLength(config), "an explicit empty list clears the in-memory set")
}
