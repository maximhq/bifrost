package server

import (
	"context"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// traceLegacyMaskingColumn is the trace_projects column an earlier build saved per-project masking
// rules in. Nothing reads it now; databases that build migrated still have it.
const traceLegacyMaskingColumn = "masking_json"

// warnUnappliedTraceMasking logs a warning naming each tracing project whose masking rules were saved
// by an earlier build: this build does not apply them, so the project's new spans are stored as
// received. A failed read is logged and boot goes on.
func warnUnappliedTraceMasking(ctx context.Context, store configstore.ConfigStore) {
	names, err := traceProjectsWithUnappliedMasking(ctx, store.DB())
	if err != nil {
		logger.Warn("tracing: could not check trace projects for saved masking rules: %v", err)
		return
	}
	for _, name := range names {
		logger.Warn("tracing: project %q has masking rules saved by an earlier version; this build does not apply them, so its new spans are stored unmasked", name)
	}
}

// traceProjectsWithUnappliedMasking returns, by name, the tracing projects whose legacy masking column
// holds rules. A database that never had the column has none.
func traceProjectsWithUnappliedMasking(ctx context.Context, db *gorm.DB) ([]string, error) {
	db = db.WithContext(ctx)
	if !db.Migrator().HasColumn(&tables.TableTraceProject{}, traceLegacyMaskingColumn) {
		return nil, nil
	}
	var names []string
	err := db.Model(&tables.TableTraceProject{}).
		Where(traceLegacyMaskingColumn+" IS NOT NULL").
		Where(traceLegacyMaskingColumn+" NOT IN ?", []string{"", "[]", "null"}).
		Order("name ASC").
		Pluck("name", &names).Error
	return names, err
}
