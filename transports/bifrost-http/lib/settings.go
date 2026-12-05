package lib

import (
	"context"
	"fmt"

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
// store's client settings record, read without a lock. Before the live store has loaded (the
// early steps of LoadConfig, or a Config built by hand with its boot settings) it returns the
// settings LoadConfig is assembling, and with neither, DefaultClientConfig. It never returns nil.
// The value is shared by every reader and must not be changed; a write saves the row and
// refreshes the record.
func (c *Config) ClientSettings() *configstore.ClientConfig {
	if c.LiveStore != nil {
		if rec := c.LiveStore.Singletons.ClientSettings.Get(); rec != nil {
			return rec
		}
	}
	if c.boot != nil && c.boot.client != nil {
		return c.boot.client
	}
	return &defaultClientSettings
}

// FrameworkSettings returns the framework settings in effect: the pricing, model parameter, MCP
// library and OpenAPI sources and their sync intervals, from the live store's framework settings
// record (or, before it has loaded, the settings LoadConfig is assembling), with the defaults for
// what it leaves unset. It builds a new value on each call, so it is for admin paths and
// background workers, not the request path.
func (c *Config) FrameworkSettings() *framework.FrameworkConfig {
	var rec *configstoreTables.TableFrameworkConfig
	if c.LiveStore != nil {
		rec = c.LiveStore.Singletons.FrameworkSettings.Get()
	}
	if rec == nil && c.boot != nil {
		rec = c.boot.framework
	}
	return &framework.FrameworkConfig{Pricing: pricingSettings(rec)}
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
	}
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
// proxy settings record, read without a lock, or before it has loaded the proxy LoadConfig is
// assembling. The value is shared and must not be changed.
func (c *Config) GlobalProxyConfig() *configstoreTables.GlobalProxyConfig {
	if c.LiveStore != nil {
		if rec := c.LiveStore.Singletons.ProxySettings.Get(); rec != nil {
			return rec
		}
	}
	if c.boot != nil {
		return c.boot.proxy
	}
	return nil
}

// AuthSettings returns the dashboard auth settings, nil when no admin credentials are stored: the
// live store's auth settings record, or before it has loaded the auth settings LoadConfig is
// assembling. The value is shared and must not be changed.
func (c *Config) AuthSettings() *configstore.AuthConfig {
	if c.LiveStore != nil {
		if rec := c.LiveStore.Singletons.AuthSettings.Get(); rec != nil {
			return rec
		}
	}
	if c.boot != nil && c.boot.governance != nil {
		return c.boot.governance.AuthConfig
	}
	return nil
}

// ComplexitySettings returns the complexity analyzer settings, nil when none are stored, so the
// analyzer runs on its built-in defaults: the live store's complexity settings record, or before
// it has loaded the settings LoadConfig is assembling. The value is shared and must not be changed.
func (c *Config) ComplexitySettings() *configstore.ComplexityAnalyzerConfig {
	if c.LiveStore != nil {
		if rec := c.LiveStore.Singletons.ComplexitySettings.Get(); rec != nil {
			return rec
		}
	}
	if c.boot != nil && c.boot.governance != nil {
		return c.boot.governance.ComplexityAnalyzerConfig
	}
	return nil
}

// settingsRef names the one record of a settings kind.
func settingsRef(kind livestore.Kind) livestore.Ref {
	return livestore.Ref{Kind: kind, ID: livestore.SettingsID}
}

// RefreshClientSettings re-reads the client settings record from the database. A row that is
// missing keeps the previous record and fails with a *livestore.MissingError: the client settings
// row is written at boot and never deleted, so a missing one is a failed read, not a removal.
func (c *Config) RefreshClientSettings(ctx context.Context) error {
	return c.refreshSettings(ctx, livestore.KindClientSettings, livestore.RetryMissing(0, 0))
}

// RefreshFrameworkSettings re-reads the framework settings record from the database. As for the
// client settings, a missing row keeps the previous record and fails.
func (c *Config) RefreshFrameworkSettings(ctx context.Context) error {
	return c.refreshSettings(ctx, livestore.KindFrameworkSettings, livestore.RetryMissing(0, 0))
}

// RefreshGlobalProxySettings re-reads the global proxy settings record from the database; with no
// proxy stored the record is removed, so the gateway runs without one.
func (c *Config) RefreshGlobalProxySettings(ctx context.Context) error {
	return c.refreshSettings(ctx, livestore.KindProxySettings)
}

// RefreshAuthSettings re-reads the auth settings record from the database; with no credentials
// stored the record is removed.
func (c *Config) RefreshAuthSettings(ctx context.Context) error {
	return c.refreshSettings(ctx, livestore.KindAuthSettings)
}

// RefreshComplexitySettings re-reads the complexity analyzer settings record from the database;
// with nothing stored the record is removed.
func (c *Config) RefreshComplexitySettings(ctx context.Context) error {
	return c.refreshSettings(ctx, livestore.KindComplexitySettings)
}

// refreshSettings re-reads the record of a settings kind with opts. A Config without a live store
// has nothing to refresh, which is an error.
func (c *Config) refreshSettings(ctx context.Context, kind livestore.Kind, opts ...livestore.RefreshOption) error {
	if c.LiveStore == nil {
		return fmt.Errorf("refresh %s: %w", kind, livestore.ErrNoLiveStore)
	}
	return c.LiveStore.Refresh(ctx, []livestore.Ref{settingsRef(kind)}, opts...)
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
