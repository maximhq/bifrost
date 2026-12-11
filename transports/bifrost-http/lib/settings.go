package lib

import (
	"context"
	"reflect"

	"github.com/maximhq/bifrost/framework"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// defaultClientSettings is what ClientSettings returns when no client settings are loaded. It is
// shared by every such reader and must not be changed.
var defaultClientSettings = DefaultClientConfig

// ClientSettings returns the client settings in effect, the MCP settings among them: the live
// store's client settings record, read without a lock, or DefaultClientConfig when the store holds
// none. While LoadConfig runs, before the live store loads, it returns the settings LoadConfig is
// assembling instead. It never returns nil. The value is shared by every reader and must not be
// changed; a write saves the row and the manager re-reads the record. A Config built without
// LoadConfig needs a live store, as every reader of the store does.
func (c *Config) ClientSettings() *configstore.ClientConfig {
	if c.boot != nil {
		if c.boot.client != nil {
			return c.boot.client
		}
		return &defaultClientSettings
	}
	if rec := c.LiveStore.Singletons.ClientSettings.Get(); rec != nil {
		return rec
	}
	return &defaultClientSettings
}

// FrameworkSettings returns the framework settings in effect: the pricing, model parameter, MCP
// library and OpenAPI sources and their sync intervals, from the live store's framework settings
// record (or, while LoadConfig runs before the store loads, the settings it is assembling), with the
// defaults for what it leaves unset. It builds a new value on each call, so it is for admin paths
// and background workers, not the request path.
func (c *Config) FrameworkSettings() *framework.FrameworkConfig {
	var rec *configstoreTables.TableFrameworkConfig
	if c.boot != nil {
		rec = c.boot.framework
	} else {
		rec = c.LiveStore.Singletons.FrameworkSettings.Get()
	}
	return &framework.FrameworkConfig{Pricing: pricingSettings(rec)}
}

// RunsFrameworkSettings reports whether the framework settings in effect are the ones rec stores.
func (c *Config) RunsFrameworkSettings(rec *configstoreTables.TableFrameworkConfig) bool {
	return reflect.DeepEqual(c.FrameworkSettings().Pricing, pricingSettings(rec))
}

// pricingSettings builds the pricing configuration rec stores, with the defaults for each source
// and interval rec leaves unset; a nil rec gives the defaults.
func pricingSettings(rec *configstoreTables.TableFrameworkConfig) *modelcatalog.Config {
	if rec == nil {
		rec = &configstoreTables.TableFrameworkConfig{}
	}
	return &modelcatalog.Config{
		PricingURL:             stringOr(rec.PricingURL, modelcatalog.DefaultPricingURL),
		PricingSyncInterval:    int64Or(rec.PricingSyncInterval, int64(modelcatalog.DefaultSyncInterval.Seconds())),
		ModelParametersURL:     stringOr(rec.ModelParametersURL, modelcatalog.DefaultModelParametersURL),
		MCPLibraryURL:          stringOr(rec.MCPLibraryURL, modelcatalog.DefaultMCPLibraryURL),
		MCPLibrarySyncInterval: int64Or(rec.MCPLibrarySyncInterval, int64(modelcatalog.DefaultSyncInterval.Seconds())),
		LiveModelsSyncInterval: int64Or(rec.LiveModelsSyncInterval, int64(modelcatalog.DefaultLiveModelsSyncInterval.Seconds())),
		OpenAPIURL:             nonEmptyOpenAPIURL(rec.OpenAPIURL),

		ArtificialAnalysisAPIKey:     rec.ArtificialAnalysisAPIKey,
		CapabilityScoresSyncInterval: rec.CapabilityScoresSyncInterval,

		// A mark holds only while its URL comes from rec: the built-in default is never public-only.
		PricingURLPublicOnly:         rec.PricingURLPublicOnly && isSet(rec.PricingURL),
		ModelParametersURLPublicOnly: rec.ModelParametersURLPublicOnly && isSet(rec.ModelParametersURL),
		MCPLibraryURLPublicOnly:      rec.MCPLibraryURLPublicOnly && isSet(rec.MCPLibraryURL),
	}
}

// isSet reports whether v holds a non-empty value.
func isSet(v *string) bool {
	return v != nil && *v != ""
}

// stringOr returns v, or a pointer to fallback when v is nil or empty.
func stringOr(v *string, fallback string) *string {
	if v == nil || *v == "" {
		return &fallback
	}
	return v
}

// int64Or returns v, or a pointer to fallback when v is nil.
func int64Or(v *int64, fallback int64) *int64 {
	if v == nil {
		return &fallback
	}
	return v
}

// GlobalProxyConfig returns the global proxy settings, nil when none is set: the live store's
// proxy settings record, read without a lock, or while LoadConfig runs before the store loads the
// proxy it is assembling. The value is shared and must not be changed.
func (c *Config) GlobalProxyConfig() *configstoreTables.GlobalProxyConfig {
	if c.boot != nil {
		return c.boot.proxy
	}
	return c.LiveStore.Singletons.ProxySettings.Get()
}

// AuthSettings returns the dashboard auth settings, nil when no admin credentials are stored: the
// live store's auth settings record, or while LoadConfig runs before the store loads the auth
// settings it is assembling. The value is shared and must not be changed.
func (c *Config) AuthSettings() *configstore.AuthConfig {
	if c.boot != nil {
		if c.boot.governance == nil {
			return nil
		}
		return c.boot.governance.AuthConfig
	}
	return c.LiveStore.Singletons.AuthSettings.Get()
}

// ComplexitySettings returns the complexity analyzer settings, nil when none are stored, so the
// analyzer runs on its built-in defaults: the live store's complexity settings record, or while
// LoadConfig runs before the store loads the settings it is assembling. The routing plugin starts
// from it and is handed it again after every save. The value is shared and must not be changed.
func (c *Config) ComplexitySettings() *configstore.ComplexityAnalyzerConfig {
	if c.boot != nil {
		if c.boot.governance == nil {
			return nil
		}
		return c.boot.governance.ComplexityAnalyzerConfig
	}
	return c.LiveStore.Singletons.ComplexitySettings.Get()
}

// settingsRef names the one record of a settings kind.
func settingsRef(kind livestore.Kind) livestore.Ref {
	return livestore.Ref{Kind: kind, ID: livestore.SettingsID}
}

// RefreshClientSettings re-reads the client settings record after its row was written, through
// RefreshLiveStore with RefreshRetry unless opts are given. A read that still fails keeps the
// previous record and returns a *SavedNotAppliedError, and so does a missing row: the client
// settings row is written at boot and never deleted, so a missing one is a failed read, not a
// removal (livestore.KeepMissing).
func (c *Config) RefreshClientSettings(ctx context.Context, opts ...livestore.RefreshOption) error {
	return c.refreshSettings(ctx, livestore.KindClientSettings, keepMissingRow(opts))
}

// RefreshFrameworkSettings re-reads the framework settings record after its row was written, as
// RefreshClientSettings does. As for the client settings, a missing row keeps the previous record
// and fails.
func (c *Config) RefreshFrameworkSettings(ctx context.Context, opts ...livestore.RefreshOption) error {
	return c.refreshSettings(ctx, livestore.KindFrameworkSettings, keepMissingRow(opts))
}

// RefreshGlobalProxySettings re-reads the global proxy settings record after its row was written,
// as RefreshClientSettings does; with no proxy stored the record is removed, so the gateway runs
// without one.
func (c *Config) RefreshGlobalProxySettings(ctx context.Context, opts ...livestore.RefreshOption) error {
	return c.refreshSettings(ctx, livestore.KindProxySettings, opts)
}

// RefreshAuthSettings re-reads the auth settings record after its rows were written, as
// RefreshClientSettings does; with no credentials stored the record is removed.
func (c *Config) RefreshAuthSettings(ctx context.Context, opts ...livestore.RefreshOption) error {
	return c.refreshSettings(ctx, livestore.KindAuthSettings, opts)
}

// RefreshComplexitySettings re-reads the complexity analyzer settings record after its rows were
// written, as RefreshClientSettings does; with nothing stored the record is removed.
func (c *Config) RefreshComplexitySettings(ctx context.Context, opts ...livestore.RefreshOption) error {
	return c.refreshSettings(ctx, livestore.KindComplexitySettings, opts)
}

// keepMissingRow returns opts, RefreshRetry when there are none, with livestore.KeepMissing, for a
// refresh that keeps the record of a row it does not find. The retries the options give still run
// before the row is reported missing.
func keepMissingRow(opts []livestore.RefreshOption) []livestore.RefreshOption {
	if len(opts) == 0 {
		opts = RefreshRetry()
	}
	return append([]livestore.RefreshOption{livestore.KeepMissing()}, opts...)
}

// refreshSettings re-reads the record of a settings kind through RefreshLiveStore with opts.
func (c *Config) refreshSettings(ctx context.Context, kind livestore.Kind, opts []livestore.RefreshOption) error {
	return RefreshLiveStore(ctx, c.LiveStore, []livestore.Ref{settingsRef(kind)}, opts...)
}

// settingsRecords returns the settings records a gateway without a config store loads: each
// settings kind LoadConfig assembled from config.json and the defaults. A kind with nothing
// assembled has no record, so its accessor returns its defaults.
func (b *bootConfig) settingsRecords(live *livestore.Store) []livestore.Record {
	settings := live.Singletons
	var recs []livestore.Record
	if b.client != nil {
		recs = append(recs, livestore.Rec(settings.ClientSettings.Collection, b.client))
	}
	if b.framework != nil {
		recs = append(recs, livestore.Rec(settings.FrameworkSettings.Collection, b.framework))
	}
	if b.proxy != nil {
		recs = append(recs, livestore.Rec(settings.ProxySettings.Collection, b.proxy))
	}
	if b.governance != nil && b.governance.AuthConfig != nil {
		recs = append(recs, livestore.Rec(settings.AuthSettings.Collection, b.governance.AuthConfig))
	}
	if b.governance != nil && b.governance.ComplexityAnalyzerConfig != nil {
		recs = append(recs, livestore.Rec(settings.ComplexitySettings.Collection, b.governance.ComplexityAnalyzerConfig))
	}
	return recs
}

// followClientSettings keeps the views derived from the client settings current: the compiled
// header matcher is rebuilt from the record's header filter whenever the record changes, on the
// node that saved it and on every node that re-reads it.
func (c *Config) followClientSettings(live *livestore.Store) {
	live.Singletons.ClientSettings.Subscribe(func(_ context.Context, changes []livestore.Change[configstore.ClientConfig]) {
		for _, ch := range changes {
			var filter *configstoreTables.GlobalHeaderFilterConfig
			if ch.New != nil {
				filter = ch.New.HeaderFilterConfig
			}
			c.SetHeaderMatcher(NewHeaderMatcher(filter))
		}
	})
}
