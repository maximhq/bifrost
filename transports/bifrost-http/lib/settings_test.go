package lib

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// settingsStore returns a Config whose live store, loaded without a database, holds the boot
// settings b sets as records.
func settingsStore(t testing.TB, b *bootConfig) *Config {
	t.Helper()
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	c := &Config{}
	require.NoError(t, c.AttachLiveStore(live))
	require.NoError(t, live.LoadRecords(context.Background(), b.settingsRecords(live)))
	return c
}

// TestSettingsAccessorsReadTheLiveStoreRecords checks that each accessor returns its kind's record
// once the live store holds one, the very value the store holds.
func TestSettingsAccessorsReadTheLiveStoreRecords(t *testing.T) {
	client := &configstore.ClientConfig{LogRetentionDays: 4, EnforceVKObjectOwnership: false}
	pricingURL := "https://pricing.example.com/datasheet.json"
	proxy := &configstoreTables.GlobalProxyConfig{Enabled: true, URL: "http://proxy.example:3128"}
	auth := &configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("hash"), IsEnabled: true}
	complexity := &configstore.ComplexityAnalyzerConfig{Classifier: "keywords"}
	c := settingsStore(t, &bootConfig{
		client: client, framework: &configstoreTables.TableFrameworkConfig{PricingURL: &pricingURL}, proxy: proxy,
		governance: &configstore.GovernanceConfig{AuthConfig: auth, ComplexityAnalyzerConfig: complexity},
	})

	assert.Same(t, client, c.ClientSettings())
	assert.False(t, c.ShouldEnforceVKObjectOwnership(), "the record's setting wins over the default")
	assert.Same(t, proxy, c.GlobalProxyConfig())
	assert.Same(t, auth, c.AuthSettings())
	assert.Same(t, complexity, c.ComplexitySettings())
	pricing := c.FrameworkSettings().Pricing
	assert.Equal(t, pricingURL, *pricing.PricingURL)
	assert.Equal(t, modelcatalog.DefaultModelParametersURL, *pricing.ModelParametersURL, "a source the record leaves unset reads its default")
}

// TestSettingsAccessorsReturnTheDefaultsWithoutARecord checks that a kind with no record reads its
// package default: DefaultClientConfig's values, the framework defaults, and no proxy, auth or
// complexity settings.
func TestSettingsAccessorsReturnTheDefaultsWithoutARecord(t *testing.T) {
	for name, c := range map[string]*Config{"empty live store": settingsStore(t, &bootConfig{})} {
		client := c.ClientSettings()
		require.NotNil(t, client, name)
		assert.Equal(t, DefaultClientConfig.EnforceAuthOnInference, client.EnforceAuthOnInference, name)
		assert.Equal(t, DefaultClientConfig.MaxRequestBodySizeMB, client.MaxRequestBodySizeMB, name)
		assert.True(t, c.ShouldEnforceVKObjectOwnership(), name)
		assert.Nil(t, c.GlobalProxyConfig(), name)
		assert.Nil(t, c.AuthSettings(), name)
		assert.Nil(t, c.ComplexitySettings(), name)
		pricing := c.FrameworkSettings().Pricing
		assert.Equal(t, modelcatalog.DefaultPricingURL, *pricing.PricingURL, name)
		assert.Equal(t, int64(modelcatalog.DefaultLiveModelsSyncInterval.Seconds()), *pricing.LiveModelsSyncInterval, name)
	}
}

// TestSettingsAccessorsReadTheBootSettingsUntilTheLoad checks that while LoadConfig runs, before
// its live store is attached and while it is not loaded yet, the accessors return the settings
// LoadConfig is assembling, and that once the store is loaded and the boot struct dropped they
// read the records, a kind with none reading its default.
func TestSettingsAccessorsReadTheBootSettingsUntilTheLoad(t *testing.T) {
	boot := &bootConfig{client: &configstore.ClientConfig{LogRetentionDays: 9}, proxy: &configstoreTables.GlobalProxyConfig{URL: "http://boot-proxy:3128"}}
	c := &Config{boot: boot}
	assert.Same(t, boot.client, c.ClientSettings(), "no live store yet: the boot settings")

	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	require.NoError(t, c.AttachLiveStore(live))
	assert.Same(t, boot.client, c.ClientSettings(), "attached but not loaded: the boot settings")
	assert.Same(t, boot.proxy, c.GlobalProxyConfig())

	loaded := &configstore.ClientConfig{LogRetentionDays: 30}
	require.NoError(t, live.LoadRecords(context.Background(), []livestore.Record{livestore.Rec(live.Singletons.ClientSettings.Collection, loaded)}))
	c.boot = nil
	assert.Same(t, loaded, c.ClientSettings(), "loaded: the record")
	assert.Nil(t, c.GlobalProxyConfig(), "a kind the load left without a record reads its default")
}

// TestSettingsRecordsFollowAWrite checks that refreshing a settings kind after its rows are written
// brings the new values into the record and the accessor, that the header matcher is rebuilt from
// the refreshed client settings, that a read that keeps failing leaves the previous record and
// reports a saved-but-not-applied error, and that the framework settings follow their row.
func TestSettingsRecordsFollowAWrite(t *testing.T) {
	ctx := context.Background()
	c := providerStore(t, nil, nil)
	require.NoError(t, c.ConfigStore.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 1}))
	require.NoError(t, c.RefreshClientSettings(ctx))
	require.Equal(t, 1, c.ClientSettings().LogRetentionDays)
	require.True(t, c.GetHeaderMatcher().ShouldAllow("x-tenant"), "no filter: every header passes")

	require.NoError(t, c.ConfigStore.UpdateClientConfig(ctx, &configstore.ClientConfig{
		LogRetentionDays:   2,
		HeaderFilterConfig: &configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-tenant"}},
	}))
	require.NoError(t, c.RefreshClientSettings(ctx))
	assert.Equal(t, 2, c.ClientSettings().LogRetentionDays)
	assert.False(t, c.GetHeaderMatcher().ShouldAllow("x-tenant"), "the matcher follows the refreshed header filter")

	before := c.ClientSettings()
	reads := &failingReads{}
	reads.install(t, c.ConfigStore.DB(), "config_client")
	require.NoError(t, c.ConfigStore.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 3}))
	reads.on.Store(true)
	err := c.RefreshClientSettings(ctx, livestore.RetryErrors(1, 0))
	reads.on.Store(false)
	require.True(t, IsSavedNotApplied(err), "a read that keeps failing is saved but not applied: %v", err)
	assert.Same(t, before, c.ClientSettings(), "a failed read keeps the previous record")
	assert.False(t, c.GetHeaderMatcher().ShouldAllow("x-tenant"), "and the matcher built from it")

	pricingURL := "https://pricing.example.com/datasheet.json"
	require.NoError(t, c.ConfigStore.UpdateFrameworkConfig(ctx, &configstoreTables.TableFrameworkConfig{PricingURL: &pricingURL}))
	require.NoError(t, c.RefreshFrameworkSettings(ctx))
	assert.Equal(t, pricingURL, *c.FrameworkSettings().Pricing.PricingURL)
}

// TestAMissingSettingsRowKeepsTheRecord checks the client and framework settings, whose rows are
// written at boot and never deleted: a refresh that finds no row keeps the previous record and
// reports a saved-but-not-applied error.
func TestAMissingSettingsRowKeepsTheRecord(t *testing.T) {
	ctx := context.Background()
	c := providerStore(t, nil, nil)
	pricingURL := "https://pricing.example.com/datasheet.json"
	require.NoError(t, c.ConfigStore.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 2}))
	require.NoError(t, c.ConfigStore.UpdateFrameworkConfig(ctx, &configstoreTables.TableFrameworkConfig{PricingURL: &pricingURL}))
	for _, tc := range []struct {
		kind    string
		table   any
		refresh func(context.Context, ...livestore.RefreshOption) error
		record  func() any
	}{
		{"client", &configstoreTables.TableClientConfig{}, c.RefreshClientSettings, func() any { return c.LiveStore.Singletons.ClientSettings.Get() }},
		{"framework", &configstoreTables.TableFrameworkConfig{}, c.RefreshFrameworkSettings, func() any { return c.LiveStore.Singletons.FrameworkSettings.Get() }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			require.NoError(t, tc.refresh(ctx))
			before := tc.record()
			require.NotNil(t, before)
			require.NoError(t, c.ConfigStore.DB().Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(tc.table).Error)
			err := tc.refresh(ctx)
			assert.True(t, IsSavedNotApplied(err), "a missing row is reported: %v", err)
			assert.Same(t, before, tc.record(), "a missing row keeps the previous record")
		})
	}
}

// BenchmarkSettingsRead compares a request-path read of one client setting through ClientSettings
// with today's alternatives: a plain field read of a settings pointer (what lib.Config held before),
// the same read under Config.Mu's read lock (what the locked readers did), and a lookup in the
// client settings collection, which the accessor avoids by reading the store's singleton.
// Each runs serially and in parallel; none may allocate.
func BenchmarkSettingsRead(b *testing.B) {
	client := &configstore.ClientConfig{EnforceAuthOnInference: true}
	c := settingsStore(b, &bootConfig{client: client})
	holder := struct{ Client *configstore.ClientConfig }{Client: client}
	reads := map[string]func() bool{
		"field": func() bool { return holder.Client.EnforceAuthOnInference },
		"field_under_mu": func() bool {
			c.Mu.RLock()
			defer c.Mu.RUnlock()
			return holder.Client.EnforceAuthOnInference
		},
		"collection_get": func() bool {
			rec, _ := c.LiveStore.Singletons.ClientSettings.Collection.Get(livestore.SettingsID)
			return rec.EnforceAuthOnInference
		},
		"accessor": func() bool { return c.ClientSettings().EnforceAuthOnInference },
	}
	for _, name := range []string{"field", "field_under_mu", "collection_get", "accessor"} {
		read := reads[name]
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var sink bool
			for b.Loop() {
				sink = read()
			}
			_ = sink
		})
		b.Run(name+"_parallel", func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				var sink bool
				for pb.Next() {
					sink = read()
				}
				_ = sink
			})
		})
	}
}

// TestFrameworkSettingsCarryThePublicOnlyMarks checks that the framework settings carry each
// catalog URL's public-only mark from the record, so the sync fetches an API-saved URL under the
// public-address rule it was accepted under. A mark holds only while its URL comes from the
// record: a source the record leaves unset reads the built-in default, which is never public-only.
func TestFrameworkSettingsCarryThePublicOnlyMarks(t *testing.T) {
	saved := "https://catalog.example.com/datasheet.json"
	c := settingsStore(t, &bootConfig{framework: &configstoreTables.TableFrameworkConfig{
		PricingURL: &saved, PricingURLPublicOnly: true,
		ModelParametersURL: &saved, ModelParametersURLPublicOnly: false,
		MCPLibraryURLPublicOnly: true,
	}})

	pricing := c.FrameworkSettings().Pricing
	assert.True(t, pricing.PricingURLPublicOnly, "an API-saved URL keeps its mark")
	assert.False(t, pricing.ModelParametersURLPublicOnly, "an unmarked URL stays unmarked")
	assert.Equal(t, modelcatalog.DefaultMCPLibraryURL, *pricing.MCPLibraryURL)
	assert.False(t, pricing.MCPLibraryURLPublicOnly, "the built-in default is never public-only")
}
