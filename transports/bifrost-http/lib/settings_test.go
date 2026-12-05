package lib

import (
	"context"
	"errors"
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
// complexity settings. A Config with no live store reads the same defaults.
func TestSettingsAccessorsReturnTheDefaultsWithoutARecord(t *testing.T) {
	for name, c := range map[string]*Config{"empty live store": settingsStore(t, &bootConfig{}), "no live store": {}} {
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

// TestSettingsAccessorsReadTheBootSettingsUntilTheLoad checks that before the live store holds a
// record, as in LoadConfig's early steps, the accessors return the settings LoadConfig is
// assembling, and that the loaded record wins once there is one.
func TestSettingsAccessorsReadTheBootSettingsUntilTheLoad(t *testing.T) {
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	boot := &bootConfig{client: &configstore.ClientConfig{LogRetentionDays: 9}, proxy: &configstoreTables.GlobalProxyConfig{URL: "http://boot-proxy:3128"}}
	c := &Config{boot: boot}
	require.NoError(t, c.AttachLiveStore(live))

	assert.Same(t, boot.client, c.ClientSettings(), "attached but not loaded: the boot settings")
	assert.Same(t, boot.proxy, c.GlobalProxyConfig())

	loaded := &configstore.ClientConfig{LogRetentionDays: 30}
	require.NoError(t, live.LoadRecords(context.Background(), []livestore.Record{livestore.Rec(live.Singletons.ClientSettings.Collection, loaded)}))
	assert.Same(t, loaded, c.ClientSettings(), "the loaded record wins over the boot settings")
	assert.Same(t, boot.proxy, c.GlobalProxyConfig(), "a kind the load left without a record still reads the boot settings until they are dropped")
}

// TestSettingsRecordsFollowAWrite checks that refreshing a settings kind after its rows are written
// brings the new values into the record and the accessor, that the header matcher is rebuilt from
// the refreshed client settings, that a missing client row keeps the previous record and reports
// it, and that the framework settings follow their row.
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
	require.NoError(t, c.ConfigStore.DB().Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&configstoreTables.TableClientConfig{}).Error)
	err := c.RefreshClientSettings(ctx)
	_, missing := errors.AsType[*livestore.MissingError](err)
	require.True(t, missing, "a missing client row is reported: %v", err)
	assert.Same(t, before, c.ClientSettings(), "a missing client row keeps the previous record")

	pricingURL := "https://pricing.example.com/datasheet.json"
	require.NoError(t, c.ConfigStore.UpdateFrameworkConfig(ctx, &configstoreTables.TableFrameworkConfig{PricingURL: &pricingURL}))
	require.NoError(t, c.RefreshFrameworkSettings(ctx))
	assert.Equal(t, pricingURL, *c.FrameworkSettings().Pricing.PricingURL)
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
