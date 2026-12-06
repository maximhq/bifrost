// Package store owns the edition's config-store reads and writes for circuit
// breaker policies. It uses the OSS ConfigStore.DB() seam rather than adding
// feature methods to the OSS interface.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/twsl/bifrost/twsl/tables"
	"github.com/twsl/bifrost/twsl/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const circuitBreakerConfigRowID = 1

// Get reads the single stored policy document. A gateway with no row yet
// returns an empty config; a row this version cannot read is unreadable.
func Get(ctx context.Context, s configstore.ConfigStore) (*types.CircuitBreakerConfig, error) {
	var row tables.TableCircuitBreakerConfig
	if err := s.DB().WithContext(ctx).First(&row, "id = ?", circuitBreakerConfigRowID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &types.CircuitBreakerConfig{}, nil
		}
		return nil, err
	}
	cfg := &types.CircuitBreakerConfig{}
	if row.PoliciesJSON != "" {
		if err := json.Unmarshal([]byte(row.PoliciesJSON), cfg); err != nil {
			return nil, fmt.Errorf("%w: circuit breaker config: %w", types.ErrConfigUnreadable, err)
		}
	}
	if err := types.ValidateCircuitBreakerConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Set replaces the stored policy document in one upsert.
func Set(ctx context.Context, s configstore.ConfigStore, cfg *types.CircuitBreakerConfig) error {
	if err := types.ValidateCircuitBreakerConfig(cfg); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("failed to marshal circuit breaker config: %w", err)
	}
	row := tables.TableCircuitBreakerConfig{
		ID:           circuitBreakerConfigRowID,
		PoliciesJSON: string(data),
		UpdatedAt:    time.Now().UTC(),
	}
	return s.DB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		UpdateAll: true,
	}).Create(&row).Error
}
