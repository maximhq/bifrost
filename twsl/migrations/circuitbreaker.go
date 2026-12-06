// Package migrations registers edition-only config-store migration steps.
package migrations

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/twsl/bifrost/twsl/tables"
	"gorm.io/gorm"
)

// RegisterCircuitBreakerTable creates the single-row policy document table.
// It is called from the edition's plugin factory during boot, using the OSS
// RunSingleMigration seam.
func RegisterCircuitBreakerTable(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	const name = "twsl_circuit_breaker_config"
	return configstore.RunSingleMigration(ctx, nil, db, logger, &migrator.Migration{
		ID: name,
		Migrate: func(tx *gorm.DB) error {
			return tx.WithContext(ctx).AutoMigrate(&tables.TableCircuitBreakerConfig{})
		},
	})
}
