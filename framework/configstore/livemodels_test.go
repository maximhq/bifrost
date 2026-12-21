package configstore

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/stretchr/testify/require"
)

// liveListingTestStore reuses the database fixtures and runs the production listing migration.
func liveListingTestStore(t *testing.T, backend string) *RDBConfigStore {
	t.Helper()
	var store *RDBConfigStore
	if backend == "Postgres" {
		store = setupPostgresDeadlockStore(t)
	} else {
		store = setupRDBTestStore(t)
		pool, err := store.DB().DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1) // The fixture's :memory: database belongs to one connection.
		require.NoError(t, store.DB().Exec("PRAGMA foreign_keys = ON").Error)
	}
	pool, err := store.DB().DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, migrationAddLiveModelListings(t.Context(), store.DB(), testMigrationLogger))
	return store
}

// liveListingTestKey supplies an enabled wildcard key with stable fixture credentials.
func liveListingTestKey(id string) schemas.Key {
	return schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("credential-" + id),
		Models: schemas.WhiteList{"*"}, Enabled: schemas.Ptr(true)}
}

// putLiveListing seeds through the conditional production write rather than bypassing source checks.
func putLiveListing(t *testing.T, store *RDBConfigStore, source *LiveModelSource, unfiltered bool, data string) {
	t.Helper()
	stored, err := store.UpsertLiveModelListing(t.Context(), *source, unfiltered, data)
	require.NoError(t, err)
	require.True(t, stored)
}

// TestMigrationAddLiveModelListingsBoundsLockWait pins that creating the table fails fast on postgres while a
// writer holds a table its foreign keys reference, and succeeds once the writer is done.
func TestMigrationAddLiveModelListingsBoundsLockWait(t *testing.T) {
	db := liveListingTestStore(t, "Postgres").DB()
	require.NoError(t, db.Migrator().DropTable(&tables.TableLiveModelListing{}))
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = 'add_live_model_listings'").Error)

	writer := db.Begin()
	require.NoError(t, writer.Error)
	defer writer.Rollback()
	// An open write's ROW EXCLUSIVE lock conflicts with the lock adding a foreign key needs.
	require.NoError(t, writer.Exec("LOCK TABLE config_providers IN ROW EXCLUSIVE MODE").Error)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	err := migrationAddLiveModelListings(ctx, db, testMigrationLogger)
	require.True(t, postgresconn.IsLockNotAvailableError(err), "expected lock_not_available, got: %v", err)

	require.NoError(t, writer.Rollback().Error)
	require.NoError(t, migrationAddLiveModelListings(t.Context(), db, testMigrationLogger))
	require.True(t, db.Migrator().HasTable(&tables.TableLiveModelListing{}))
}

// TestLiveModelListingsPersistence pins mode/key/provider isolation and the migration on both SQL backends.
func TestLiveModelListingsPersistence(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			store := liveListingTestStore(t, backend)
			ctx := t.Context()
			require.NoError(t, migrationAddLiveModelListings(ctx, store.DB(), testMigrationLogger), "migration is idempotent")
			key1, key2, other := liveListingTestKey("one"), liveListingTestKey("two"), liveListingTestKey("other")
			addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{key1, key2}})
			addLiveProvider(t, store, schemas.Anthropic, ProviderConfig{Keys: []schemas.Key{other}})
			one, err := store.GetLiveModelSource(ctx, schemas.OpenAI, key1.ID)
			require.NoError(t, err)
			two, err := store.GetLiveModelSource(ctx, schemas.OpenAI, key2.ID)
			require.NoError(t, err)
			foreign, err := store.GetLiveModelSource(ctx, schemas.Anthropic, other.ID)
			require.NoError(t, err)
			putLiveListing(t, store, one, false, `{"Models":["allowed"],"Created":{"allowed":1700000000}}`)
			putLiveListing(t, store, one, true, `{"Models":["allowed","raw-only"]}`)
			putLiveListing(t, store, two, false, `{"Models":["second-key"]}`)
			putLiveListing(t, store, foreign, false, `{"Models":["other-provider"]}`)
			putLiveListing(t, store, one, false, `{"Models":["replacement"]}`)
			rows, err := store.GetLiveModelListings(ctx, schemas.OpenAI, &key1.ID)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			data := map[bool]string{}
			for _, row := range rows {
				data[row.Unfiltered] = row.Data
			}
			require.JSONEq(t, `{"Models":["replacement"]}`, data[false])
			require.JSONEq(t, `{"Models":["allowed","raw-only"]}`, data[true])
			rows, err = store.GetLiveModelListings(ctx, schemas.OpenAI, nil)
			require.NoError(t, err)
			require.Len(t, rows, 3)
			rows, err = store.GetLiveModelListings(ctx, schemas.Anthropic, nil)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.JSONEq(t, `{"Models":["other-provider"]}`, rows[0].Data)
		})
	}
}

// TestLiveModelProviderHashProxyStorage matches proxy hashes before and after the persistence round-trip.
func TestLiveModelProviderHashProxyStorage(t *testing.T) {
	t.Setenv("LIVE_MODEL_TEST_PROXY_URL", "http://proxy.example:8080")
	for _, tc := range []struct {
		name  string
		proxy *schemas.ProxyConfig
	}{
		{"no proxy", nil},
		{"no URL", &schemas.ProxyConfig{Type: schemas.EnvProxy}},
		{"empty URL", &schemas.ProxyConfig{Type: schemas.EnvProxy, URL: schemas.NewSecretVar("")}},
		{"empty optional fields", &schemas.ProxyConfig{Type: schemas.EnvProxy, URL: schemas.NewSecretVar(""),
			Username: schemas.NewSecretVar(""), Password: schemas.NewSecretVar(""), CACertPEM: schemas.NewSecretVar("")}},
		{"configured proxy", &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://proxy.example:8080"),
			Username: schemas.NewSecretVar("user"), Password: schemas.NewSecretVar("synthetic-password"), CACertPEM: schemas.NewSecretVar("synthetic-ca")}},
		{"environment reference", &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("env.LIVE_MODEL_TEST_PROXY_URL")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := ProviderConfig{ProxyConfig: tc.proxy}
			before, err := json.Marshal(tc.proxy)
			require.NoError(t, err)
			hash, err := LiveModelProviderHash(&config)
			require.NoError(t, err)
			data, err := tc.proxy.MarshalForStorage()
			require.NoError(t, err)
			var storedProxy *schemas.ProxyConfig
			require.NoError(t, json.Unmarshal(data, &storedProxy))
			storedHash, err := LiveModelProviderHash(&ProviderConfig{ProxyConfig: storedProxy})
			require.NoError(t, err)
			require.Equal(t, hash, storedHash)
			after, err := json.Marshal(tc.proxy)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after), "hashing must not mutate shared configuration")
		})
	}
}

// TestLiveModelProviderHashChanges keeps real provider and proxy edits in the stale-write fence.
func TestLiveModelProviderHashChanges(t *testing.T) {
	config := ProviderConfig{
		NetworkConfig:        &schemas.NetworkConfig{BaseURL: "https://provider.example"},
		ProxyConfig:          &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://proxy.example:8080")},
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI},
		OpenAIConfig:         &schemas.OpenAIConfig{},
	}
	hash, err := LiveModelProviderHash(&config)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		change func(*ProviderConfig)
	}{
		{"network", func(c *ProviderConfig) { c.NetworkConfig = &schemas.NetworkConfig{BaseURL: "https://other.example"} }},
		{"custom provider", func(c *ProviderConfig) {
			c.CustomProviderConfig = &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic}
		}},
		{"OpenAI", func(c *ProviderConfig) { c.OpenAIConfig = &schemas.OpenAIConfig{DisableStore: true} }},
		{"proxy URL", func(c *ProviderConfig) { c.ProxyConfig.URL = schemas.NewSecretVar("http://other-proxy.example:8080") }},
		{"proxy type", func(c *ProviderConfig) { c.ProxyConfig.Type = schemas.Socks5Proxy }},
		{"proxy username", func(c *ProviderConfig) { c.ProxyConfig.Username = schemas.NewSecretVar("user") }},
		{"proxy password", func(c *ProviderConfig) { c.ProxyConfig.Password = schemas.NewSecretVar("synthetic-password") }},
		{"proxy CA", func(c *ProviderConfig) { c.ProxyConfig.CACertPEM = schemas.NewSecretVar("synthetic-ca") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := config
			proxy := *config.ProxyConfig
			changed.ProxyConfig = &proxy
			tc.change(&changed)
			changedHash, err := LiveModelProviderHash(&changed)
			require.NoError(t, err)
			require.NotEqual(t, hash, changedHash)
		})
	}
}

// TestLiveModelSourceEndpointDefaults matches file-loaded keys to SQL defaults without ignoring an enabled preference.
func TestLiveModelSourceEndpointDefaults(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			store := liveListingTestStore(t, "SQLite")
			key := liveListingTestKey("key")
			if enabled {
				key.UseAnthropicEndpoints = schemas.Ptr(true)
				key.UseOpenAIEndpoints = schemas.Ptr(true)
			}
			config := ProviderConfig{Keys: []schemas.Key{key}}
			addLiveProvider(t, store, schemas.OpenAI, config)
			source, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
			require.NoError(t, err)
			fileHash, err := LiveModelSourceHash(schemas.OpenAI, &config, key)
			require.NoError(t, err)
			require.Equal(t, fileHash, source.Hash, "SQL's explicit false defaults must match unset file preferences")
			key.UseAnthropicEndpoints = schemas.Ptr(!enabled)
			key.UseOpenAIEndpoints = schemas.Ptr(!enabled)
			changed, err := LiveModelSourceHash(schemas.OpenAI, &config, key)
			require.NoError(t, err)
			require.NotEqual(t, fileHash, changed, "a real endpoint preference change must still invalidate provenance")
		})
	}
}

// TestLiveModelSourceAzureScopes matches Azure scope defaults across SQL without mutating shared configuration.
func TestLiveModelSourceAzureScopes(t *testing.T) {
	store := liveListingTestStore(t, "SQLite")
	key := liveListingTestKey("azure-key")
	key.AzureKeyConfig = &schemas.AzureKeyConfig{
		Endpoint: *schemas.NewSecretVar("https://azure.example"),
		Scopes:   []string{},
	}
	config := ProviderConfig{Keys: []schemas.Key{key}}
	addLiveProvider(t, store, schemas.Azure, config)
	source, err := store.GetLiveModelSource(t.Context(), schemas.Azure, key.ID)
	require.NoError(t, err)
	fileHash, err := LiveModelSourceHash(schemas.Azure, &config, key)
	require.NoError(t, err)
	require.Equal(t, source.Hash, fileHash, "empty scopes must match SQL's nil default")
	require.NotNil(t, key.AzureKeyConfig.Scopes, "hashing must not mutate the caller's shared config")
	nilScopes := *key.AzureKeyConfig
	nilScopes.Scopes = nil
	key.AzureKeyConfig = &nilScopes
	nilHash, err := LiveModelSourceHash(schemas.Azure, &config, key)
	require.NoError(t, err)
	require.Equal(t, fileHash, nilHash)
	key.AzureKeyConfig.Scopes = []string{"https://custom.example/.default"}
	changedHash, err := LiveModelSourceHash(schemas.Azure, &config, key)
	require.NoError(t, err)
	require.NotEqual(t, fileHash, changedHash, "explicit scopes remain part of discovery provenance")
}

// TestLiveModelSourceHashIgnoresInferenceOnlyKeyFields keeps a listing when an edit changes only how the key serves inference.
func TestLiveModelSourceHashIgnoresInferenceOnlyKeyFields(t *testing.T) {
	key := liveListingTestKey("inference-only")
	base, err := LiveModelSourceHash(schemas.OpenAI, &ProviderConfig{}, key)
	require.NoError(t, err)
	tier := schemas.BifrostServiceTierFlex
	for name, edit := range map[string]func(*schemas.Key){
		"disable content logging": func(k *schemas.Key) { k.DisableContentLogging = schemas.Ptr(true) },
		"service tier":            func(k *schemas.Key) { k.ServiceTier = &tier },
	} {
		edited := key
		edit(&edited)
		hash, err := LiveModelSourceHash(schemas.OpenAI, &ProviderConfig{}, edited)
		require.NoError(t, err)
		require.Equal(t, base, hash, name)
	}
}

// TestLiveModelSourceHashFollowsOAuthCredentials changes the source when the secret behind an unchanged
// reference rotates, as it does for a plain key, and matches the hash of the stored key.
func TestLiveModelSourceHashFollowsOAuthCredentials(t *testing.T) {
	fields := []string{"TOKEN_URL", "CLIENT_ID", "CLIENT_SECRET", "PRIVATE_KEY"}
	oauthKey := func() schemas.Key {
		key := liveListingTestKey("oauth")
		key.Value = *schemas.NewSecretVar("")
		key.OAuthKeyConfig = &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar("env.LIVE_OAUTH_TOKEN_URL"),
			ClientID:     schemas.NewSecretVar("env.LIVE_OAUTH_CLIENT_ID"),
			ClientSecret: schemas.NewSecretVar("env.LIVE_OAUTH_CLIENT_SECRET"),
			PrivateKey:   schemas.NewSecretVar("env.LIVE_OAUTH_PRIVATE_KEY"),
		}
		return key
	}
	for _, field := range fields {
		t.Setenv("LIVE_OAUTH_"+field, "https://issuer.example/"+field)
	}
	key := oauthKey()
	base, err := LiveModelSourceHash(schemas.OpenAI, &ProviderConfig{}, key)
	require.NoError(t, err)
	store := liveListingTestStore(t, "SQLite")
	addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{key}})
	source, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
	require.NoError(t, err)
	require.Equal(t, base, source.Hash)
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			t.Setenv("LIVE_OAUTH_"+field, "https://issuer.example/rotated")
			rotated, err := LiveModelSourceHash(schemas.OpenAI, &ProviderConfig{}, oauthKey())
			require.NoError(t, err)
			require.NotEqual(t, base, rotated)
		})
	}
}

// TestLiveModelSourceKeylessListPath ties a keyless listing to the list-models path it was fetched from,
// as stored and as configured, while a keyed listing keeps its identity across path edits.
func TestLiveModelSourceKeylessListPath(t *testing.T) {
	withPath := func(keyless bool, path string) *ProviderConfig {
		return &ProviderConfig{
			NetworkConfig: &schemas.NetworkConfig{BaseURL: "https://models.example"},
			CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: keyless,
				RequestPathOverrides: map[schemas.RequestType]string{schemas.ListModelsRequest: path}},
		}
	}
	key := liveListingTestKey("path-key")
	for _, keyless := range []bool{true, false} {
		a, err := LiveModelSourceHash("custom", withPath(keyless, "/catalog-a"), key)
		require.NoError(t, err)
		b, err := LiveModelSourceHash("custom", withPath(keyless, "/catalog-b"), key)
		require.NoError(t, err)
		require.Equal(t, keyless, a != b, "keyless=%t", keyless)
	}
	store := liveListingTestStore(t, "SQLite")
	config := withPath(true, "/catalog-a")
	require.NoError(t, store.AddProvider(t.Context(), "custom", *config))
	source, err := store.GetLiveModelSource(t.Context(), "custom", "")
	require.NoError(t, err)
	want, err := LiveModelSourceHash("custom", config, schemas.Key{})
	require.NoError(t, err)
	require.Equal(t, want, source.Hash, "the stored path must hash as the configured one")
}

// TestLiveModelListingSourceChanges rejects obsolete work while preserving status and URL-edit fallback semantics.
func TestLiveModelListingSourceChanges(t *testing.T) {
	cases := []struct {
		name               string
		mutate             func(context.Context, *RDBConfigStore, schemas.Key) error
		canCommit, canLoad bool
	}{
		{"credential", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			key.Value = *schemas.NewSecretVar("new-credential")
			return s.UpdateProviderKey(ctx, schemas.OpenAI, key.ID, key)
		}, false, false},
		{"allowlist", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			key.Models = schemas.WhiteList{"different-model"}
			return s.UpdateProviderKey(ctx, schemas.OpenAI, key.ID, key)
		}, false, false},
		{"blacklist", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			key.BlacklistedModels = schemas.BlackList{"old-model"}
			return s.UpdateProviderKey(ctx, schemas.OpenAI, key.ID, key)
		}, false, false},
		{"aliases", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			key.Aliases = schemas.KeyAliases{"alias": {ModelID: "new-target"}}
			return s.UpdateProviderKey(ctx, schemas.OpenAI, key.ID, key)
		}, false, false},
		{"disabled", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			key.Enabled = schemas.Ptr(false)
			return s.UpdateProviderKey(ctx, schemas.OpenAI, key.ID, key)
		}, false, false},
		{"deleted and recreated with same key ID", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			if err := s.DeleteProviderKey(ctx, schemas.OpenAI, key.ID); err != nil {
				return err
			}
			return s.CreateProviderKey(ctx, schemas.OpenAI, key)
		}, false, false},
		{"provider URL", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			return s.UpdateProvider(ctx, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{key},
				NetworkConfig: &schemas.NetworkConfig{BaseURL: "https://new-upstream.example"}})
		}, false, true},
		{"status only", func(ctx context.Context, s *RDBConfigStore, key schemas.Key) error {
			return s.UpdateStatus(ctx, schemas.OpenAI, key.ID, string(schemas.KeyStatusListModelsFailed), "timeout")
		}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := liveListingTestStore(t, "SQLite")
			key := liveListingTestKey("key")
			addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{key}})
			source, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
			require.NoError(t, err)
			putLiveListing(t, store, source, false, `{"Models":["old-model"]}`)
			require.NoError(t, tc.mutate(t.Context(), store, key))
			rows, err := store.GetLiveModelListings(t.Context(), schemas.OpenAI, &key.ID)
			require.NoError(t, err)
			require.Equal(t, tc.canLoad, len(rows) == 1)
			stored, err := store.UpsertLiveModelListing(t.Context(), *source, false, `{"Models":["new-model"]}`)
			require.NoError(t, err)
			require.Equal(t, tc.canCommit, stored)
		})
	}
}

// TestLiveModelListingsDeletion verifies provider and key cascades on both SQL backends.
func TestLiveModelListingsDeletion(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			store := liveListingTestStore(t, backend)
			one, two := liveListingTestKey("one"), liveListingTestKey("two")
			addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{one, two}})
			for _, key := range []schemas.Key{one, two} {
				source, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
				require.NoError(t, err)
				putLiveListing(t, store, source, false, `{"Models":["model"]}`)
				putLiveListing(t, store, source, true, `{"Models":["model"]}`)
			}
			require.NoError(t, store.DeleteProviderKey(t.Context(), schemas.OpenAI, one.ID))
			var count int64
			require.NoError(t, store.DB().Model(&tables.TableLiveModelListing{}).Count(&count).Error)
			require.EqualValues(t, 2, count)
			require.NoError(t, store.DeleteProvider(t.Context(), schemas.OpenAI))
			require.NoError(t, store.DB().Model(&tables.TableLiveModelListing{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

// TestLiveModelListingsIgnoreSupersededMode loads only the mode refreshed since a credential change.
func TestLiveModelListingsIgnoreSupersededMode(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			store := liveListingTestStore(t, backend)
			key := liveListingTestKey("key")
			addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{key}})
			old, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
			require.NoError(t, err)
			putLiveListing(t, store, old, false, `{"Models":["old"]}`)
			putLiveListing(t, store, old, true, `{"Models":["old-raw"]}`)
			key.Value = *schemas.NewSecretVar("new-credential")
			require.NoError(t, store.UpdateProviderKey(t.Context(), schemas.OpenAI, key.ID, key))
			current, err := store.GetLiveModelSource(t.Context(), schemas.OpenAI, key.ID)
			require.NoError(t, err)
			putLiveListing(t, store, current, false, `{"Models":["new"]}`)
			stored, err := store.UpsertLiveModelListing(t.Context(), *old, false, `{"Models":["obsolete"]}`)
			require.NoError(t, err)
			require.False(t, stored)
			rows, err := store.GetLiveModelListings(t.Context(), schemas.OpenAI, nil)
			require.NoError(t, err)
			require.Len(t, rows, 1, "the raw mode still holds the old credential's listing")
			require.JSONEq(t, `{"Models":["new"]}`, rows[0].Data)
		})
	}
}

// TestLiveModelListingKeylessScope permits only the configured sentinel, regardless of residual keys.
func TestLiveModelListingKeylessScope(t *testing.T) {
	store := liveListingTestStore(t, "SQLite")
	key := liveListingTestKey("residual")
	key.Enabled = schemas.Ptr(false)
	const provider schemas.ModelProvider = "keyless"
	addLiveProvider(t, store, provider, ProviderConfig{Keys: []schemas.Key{key},
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: true}})
	source, err := store.GetLiveModelSource(t.Context(), provider, "")
	require.NoError(t, err)
	require.Nil(t, source.TableKeyID)
	putLiveListing(t, store, source, false, `{"Models":["keyless-model"]}`)
	_, err = store.GetLiveModelSource(t.Context(), provider, key.ID)
	require.ErrorIs(t, err, ErrNotFound)
	addLiveProvider(t, store, schemas.OpenAI, ProviderConfig{Keys: []schemas.Key{liveListingTestKey("keyed")}})
	_, err = store.GetLiveModelSource(t.Context(), schemas.OpenAI, "")
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, store.DeleteProvider(t.Context(), provider))
	var count int64
	require.NoError(t, store.DB().Model(&tables.TableLiveModelListing{}).Count(&count).Error)
	require.Zero(t, count, "keyless listings belong to their provider even without a key row")
}

// addLiveProvider writes the provider row and then each key row, as provider and key writes are separate.
func addLiveProvider(t *testing.T, store ConfigStore, provider schemas.ModelProvider, config ProviderConfig) {
	t.Helper()
	require.NoError(t, store.AddProvider(t.Context(), provider, config))
	for _, key := range config.Keys {
		require.NoError(t, store.CreateProviderKey(t.Context(), provider, key))
	}
}
