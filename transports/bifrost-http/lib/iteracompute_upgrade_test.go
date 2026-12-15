package lib

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeIteraComputeUpgradeConfig(t *testing.T, dir, sourceOfTruth, providersJSON string) {
	t.Helper()
	sot := ""
	if sourceOfTruth != "" {
		sot = `"source_of_truth":` + fmt.Sprintf("%q", sourceOfTruth) + `,`
	}
	raw := `{` + sot + `
		"client": {"initial_pool_size": 10, "allowed_origins": ["*"]},
		"config_store": {"enabled": true, "type": "sqlite", "config": {"path": ` + fmt.Sprintf("%q", filepath.Join(dir, "config.db")) + `}},
		"providers": ` + providersJSON + `
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(raw), 0o644))
}

func seedLegacyCustomIteraCompute(t *testing.T, ctx context.Context, store configstore.ConfigStore, keys []schemas.Key) {
	t.Helper()
	legacyCfg := configstore.ProviderConfig{
		NetworkConfig: &schemas.NetworkConfig{
			BaseURL: "https://api.iteracompute.com/v1",
		},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
		},
	}
	hash, err := legacyCfg.GenerateConfigHash(string(schemas.IteraCompute))
	require.NoError(t, err)
	legacyCfg.ConfigHash = hash

	require.NoError(t, store.UpdateProvidersConfig(
		ctx,
		map[schemas.ModelProvider]configstore.ProviderConfig{schemas.IteraCompute: legacyCfg},
		map[schemas.ModelProvider][]schemas.Key{schemas.IteraCompute: keys},
	))
}

func keyValuesByName(keys []schemas.Key) map[string]string {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k.Name] = k.Value.GetValue()
	}
	return out
}

// TestIteraComputeUpgrade_FileReconciliationSplitMode verifies the documented split-mode
// config.json upgrade path for a pre-existing custom "iteracompute" provider:
//  1. Leaving custom_provider_config in config.json fails validation and does not overwrite the stored row.
//  2. Removing custom_provider_config converts the stored provider in place; on that hash-mismatch
//     boot, config.json replaces rotated values for keys declared in config.json while DB-only keys
//     remain stored in SQLite and active in LiveStore.
//  3. Restarting with the same config.json matches the stored hash and keeps both file and DB-only keys.
func TestIteraComputeUpgrade_FileReconciliationSplitMode(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := t.TempDir()

	// Initialize an empty SQLite config store, then seed pre-upgrade custom "iteracompute" state.
	writeIteraComputeUpgradeConfig(t, dir, "split", `{}`)
	bootstrap, err := LoadConfig(ctx, dir)
	require.NoError(t, err)

	seedLegacyCustomIteraCompute(t, ctx, bootstrap.ConfigStore, []schemas.Key{
		{
			ID:     "ic-key-file",
			Name:   "iteracompute-key-1",
			Value:  *schemas.NewSecretVar("sk-db-rotated-value"),
			Models: []string{"*"},
			Weight: 1.0,
		},
		{
			ID:     "ic-key-db-only",
			Name:   "iteracompute-db-only",
			Value:  *schemas.NewSecretVar("sk-db-only-value"),
			Models: []string{"*"},
			Weight: 1.0,
		},
	})
	bootstrap.Close(ctx)

	// Step 1: Unchanged custom provider entry in config.json is rejected by ValidateCustomProvider
	// in split mode, leaving the previously stored custom config untouched.
	writeIteraComputeUpgradeConfig(t, dir, "split", `{
		"iteracompute": {
			"network_config": {"base_url": "https://api.iteracompute.com/v1"},
			"custom_provider_config": {"base_provider_type": "openai"},
			"keys": [{"id": "ic-key-file", "name": "iteracompute-key-1", "value": "sk-file-original", "models": ["*"], "weight": 1.0}]
		}
	}`)
	stillCustom, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	storedCustom, err := stillCustom.ConfigStore.GetProviderConfig(ctx, schemas.IteraCompute)
	require.NoError(t, err)
	require.NotNil(t, storedCustom.CustomProviderConfig, "rejected file entry must not silently alter stored custom provider")
	stillCustom.Close(ctx)

	// Step 2: Remove custom_provider_config and drop /v1 from base_url.
	convertedJSON := `{
		"iteracompute": {
			"network_config": {"base_url": "https://api.iteracompute.com"},
			"keys": [{"id": "ic-key-file", "name": "iteracompute-key-1", "value": "sk-file-updated", "models": ["*"], "weight": 1.0}]
		}
	}`
	writeIteraComputeUpgradeConfig(t, dir, "split", convertedJSON)
	firstBoot, err := LoadConfig(ctx, dir)
	require.NoError(t, err)

	storedAfterBoot1, err := firstBoot.ConfigStore.GetProviderConfig(ctx, schemas.IteraCompute)
	require.NoError(t, err)
	assert.Nil(t, storedAfterBoot1.CustomProviderConfig, "provider should be converted to built-in iteracompute")
	require.NotNil(t, storedAfterBoot1.NetworkConfig)
	assert.Equal(t, "https://api.iteracompute.com", storedAfterBoot1.NetworkConfig.BaseURL)

	// On the hash-mismatch boot, keys declared in config.json replace database-rotated values,
	// while DB-only keys remain stored in SQLite and loaded into LiveStore.
	boot1Keys := keyValuesByName(firstBoot.GetProviderKeys(schemas.IteraCompute))
	assert.Equal(t, map[string]string{
		"iteracompute-key-1":   "sk-file-updated",
		"iteracompute-db-only": "sk-db-only-value",
	}, boot1Keys)

	dbKeysAfterBoot1, err := StoredProviderKeys(ctx, firstBoot.ConfigStore, map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.IteraCompute: *storedAfterBoot1,
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"iteracompute-key-1":   "sk-file-updated",
		"iteracompute-db-only": "sk-db-only-value",
	}, keyValuesByName(dbKeysAfterBoot1[schemas.IteraCompute]), "DB-only key must remain stored in SQLite")
	firstBoot.Close(ctx)

	// Step 3: Next startup with the same config.json matches the stored hash and keeps both keys.
	secondBoot, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	defer secondBoot.Close(ctx)

	storedAfterBoot2, err := secondBoot.ConfigStore.GetProviderConfig(ctx, schemas.IteraCompute)
	require.NoError(t, err)
	assert.Nil(t, storedAfterBoot2.CustomProviderConfig)
	assert.Equal(t, map[string]string{
		"iteracompute-key-1":   "sk-file-updated",
		"iteracompute-db-only": "sk-db-only-value",
	}, keyValuesByName(secondBoot.GetProviderKeys(schemas.IteraCompute)), "both file and DB-only keys must persist across restart")
}

// TestIteraComputeUpgrade_SourceOfTruthConfigJSON verifies restart behavior under
// source_of_truth: "config.json": an outdated config.json carrying custom_provider_config
// overwrites a converted DB row on startup, while an updated config.json preserves the
// built-in provider and its declared keys across restarts.
func TestIteraComputeUpgrade_SourceOfTruthConfigJSON(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	dir := t.TempDir()

	writeIteraComputeUpgradeConfig(t, dir, "split", `{}`)
	bootstrap, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	// Seed an already-converted built-in iteracompute provider (as after PUT /api/providers/iteracompute).
	require.NoError(t, bootstrap.ConfigStore.UpdateProvidersConfig(
		ctx,
		map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.IteraCompute: {
				NetworkConfig: &schemas.NetworkConfig{BaseURL: ""},
			},
		},
		map[schemas.ModelProvider][]schemas.Key{
			schemas.IteraCompute: {
				{
					ID:     "ic-key-1",
					Name:   "iteracompute-key-1",
					Value:  *schemas.NewSecretVar("sk-live-key"),
					Models: []string{"*"},
					Weight: 1.0,
				},
			},
		},
	))
	bootstrap.Close(ctx)

	// Restarting under source_of_truth=config.json with stale custom_provider_config overwrites the DB row.
	writeIteraComputeUpgradeConfig(t, dir, "config.json", `{
		"iteracompute": {
			"network_config": {"base_url": "https://api.iteracompute.com/v1"},
			"custom_provider_config": {"base_provider_type": "openai"},
			"keys": [{"id": "ic-key-1", "name": "iteracompute-key-1", "value": "sk-live-key", "models": ["*"], "weight": 1.0}]
		}
	}`)
	staleBoot, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	staleStored, err := staleBoot.ConfigStore.GetProviderConfig(ctx, schemas.IteraCompute)
	require.NoError(t, err)
	require.NotNil(t, staleStored.CustomProviderConfig, "stale authoritative config.json overwrites DB conversion on startup")
	staleBoot.Close(ctx)

	// Updating config.json to remove custom_provider_config and omit/normalize base_url converges cleanly.
	writeIteraComputeUpgradeConfig(t, dir, "config.json", `{
		"iteracompute": {
			"keys": [{"id": "ic-key-1", "name": "iteracompute-key-1", "value": "sk-live-key", "models": ["*"], "weight": 1.0}]
		}
	}`)
	cleanBoot, err := LoadConfig(ctx, dir)
	require.NoError(t, err)
	defer cleanBoot.Close(ctx)

	cleanStored, err := cleanBoot.ConfigStore.GetProviderConfig(ctx, schemas.IteraCompute)
	require.NoError(t, err)
	assert.Nil(t, cleanStored.CustomProviderConfig)
	assert.Equal(t, map[string]string{"iteracompute-key-1": "sk-live-key"}, keyValuesByName(cleanBoot.GetProviderKeys(schemas.IteraCompute)))
}
