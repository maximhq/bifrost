package registry

import (
	"context"
	"errors"
	"slices"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// SettingsID is the primary key of the one record a settings kind holds. Each settings kind is
// stored as one value (a row, or a fixed set of rows read together), so its collection holds at
// most one record, always under this ID. Its records are the config store's own value types,
// shared: readers never change them.
const SettingsID = "settings"

// SettingsRead reads a settings kind's one value from the database, nil when nothing is stored.
type SettingsRead[T any] func(ctx context.Context, db *gorm.DB) (*T, error)

// SettingsRecordID is a settings record's primary key, SettingsID whatever the record holds.
func SettingsRecordID[T any](*T) string { return SettingsID }

// SettingsPage returns the Page read of a settings kind, the read the store loads with: its one
// record on the first page, when read finds one, and nothing after it. A value read reports as
// configstore.ErrConfigUnreadable loads as none, so the gateway starts without it.
func SettingsPage[T any](read SettingsRead[T]) func(ctx context.Context, db *gorm.DB, after string, limit int) ([]*T, string, error) {
	return func(ctx context.Context, db *gorm.DB, after string, _ int) ([]*T, string, error) {
		if after != "" {
			return nil, "", nil
		}
		rec, err := read(ctx, db)
		if errors.Is(err, configstore.ErrConfigUnreadable) {
			return nil, "", nil
		}
		if err != nil || rec == nil {
			return nil, "", err
		}
		return []*T{rec}, "", nil
	}
}

// SettingsByID returns the ByID read of a settings kind: its one record when ids names SettingsID
// and read finds one, so a refresh that finds nothing stored removes the record. A read that fails,
// an unreadable value included, fails the refresh, which keeps the record it has.
func SettingsByID[T any](read SettingsRead[T]) func(ctx context.Context, db *gorm.DB, ids []string) ([]*T, error) {
	return func(ctx context.Context, db *gorm.DB, ids []string) ([]*T, error) {
		if !slices.Contains(ids, SettingsID) {
			return nil, nil
		}
		rec, err := read(ctx, db)
		if err != nil || rec == nil {
			return nil, err
		}
		return []*T{rec}, nil
	}
}

// ReadClientSettings reads the client settings, the client configuration row with the MCP
// settings among its columns. A row that does not decode fails the read, as it fails the config
// store's read.
func ReadClientSettings(ctx context.Context, db *gorm.DB) (*configstore.ClientConfig, error) {
	return configstore.ReadClientConfig(ctx, db)
}

// ReadFrameworkSettings reads the framework settings row: the pricing, model parameter, MCP
// library and OpenAPI sources and their sync intervals.
func ReadFrameworkSettings(ctx context.Context, db *gorm.DB) (*tables.TableFrameworkConfig, error) {
	return configstore.ReadFrameworkConfig(ctx, db)
}

// ReadProxySettings reads the global proxy settings.
func ReadProxySettings(ctx context.Context, db *gorm.DB) (*tables.GlobalProxyConfig, error) {
	return configstore.ReadProxyConfig(ctx, db)
}

// ReadAuthSettings reads the dashboard auth settings, built from their three rows; nil when no
// username or password is stored.
func ReadAuthSettings(ctx context.Context, db *gorm.DB) (*configstore.AuthConfig, error) {
	return configstore.ReadAuthConfig(ctx, db)
}

// ReadComplexitySettings reads the complexity analyzer settings, built from the analyzer and
// semantic rows.
func ReadComplexitySettings(ctx context.Context, db *gorm.DB) (*configstore.ComplexityAnalyzerConfig, error) {
	return configstore.ReadComplexityAnalyzerConfig(ctx, db)
}
