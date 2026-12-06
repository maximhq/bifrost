package modelsdevpricing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

const (
	overrideIDPrefix = "modelsdev|"
	lockKey          = "modelsdev_pricing_sync"
)

// Catalog is the subset of the model catalog this plugin needs. The concrete
// *modelcatalog.ModelCatalog satisfies it; the narrow shape keeps sync tests
// independent of a live catalog and its background workers.
type Catalog interface {
	ConfiguredProviders() []schemas.ModelProvider
	GetModelsForProvider(provider schemas.ModelProvider) []string
	GetPricingEntryForModel(model string, provider schemas.ModelProvider) *datasheet.Entry
	SaveDatasheetOverride(ctx context.Context, row *configstoreTables.TableDatasheetOverride) error
	DeleteDatasheetOverride(ctx context.Context, id string) error
}

// OverrideStore reads the stored datasheet overrides before a sync.
type OverrideStore interface {
	GetDatasheetOverrides(ctx context.Context) ([]configstoreTables.TableDatasheetOverride, error)
}

func targetKey(row configstoreTables.TableDatasheetOverride) string {
	return strings.ToLower(row.Provider + "|" + row.Model + "|" + row.Mode)
}

// overrideID is deterministic so the plugin can tell its own rows apart from
// user edits. Very long targets are shortened with a hash to fit varchar(255).
func overrideID(provider, model, mode string) string {
	id := overrideIDPrefix + provider + "|" + model + "|" + mode
	if len(id) <= 255 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return overrideIDPrefix + hex.EncodeToString(sum[:16])
}

// waitForCatalog gives the gateway time to seed per-key live models. Plugin
// Init runs before SeedModelCatalog, so an immediate boot sync would see no
// enabled models. The wait ends as soon as any configured provider has one.
func (p *Plugin) waitForCatalog(ctx context.Context) {
	delay := p.cfg.initialDelay()
	if delay <= 0 {
		return
	}
	deadline := time.NewTimer(delay)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		for _, provider := range p.catalog.ConfiguredProviders() {
			if len(p.catalog.GetModelsForProvider(provider)) > 0 {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

// run drives the boot sync, the on-demand syncs Trigger asks for, and the
// periodic refresh. Errors are logged and never fatal: a catalog outage must
// not take down the gateway.
func (p *Plugin) run(ctx context.Context) {
	p.waitForCatalog(ctx)
	p.syncOnce(ctx)
	ticker := time.NewTicker(p.cfg.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.syncOnce(ctx)
		case <-p.trigger:
			p.syncOnce(ctx)
		}
	}
}

func (p *Plugin) syncOnce(ctx context.Context) {
	if p.lockManager != nil {
		held, release, err := p.lockManager.Acquire(ctx, lockKey)
		if err != nil {
			p.logger.Warn("models.dev pricing sync: could not acquire lock: %v", err)
			return
		}
		defer release()
		ctx = held
	}

	payload, err := p.fetch(ctx, p.cfg.URL)
	if err != nil {
		p.logger.Warn("models.dev pricing sync: fetch failed: %v", err)
		return
	}
	desired, err := p.desiredOverrides(payload)
	if err != nil {
		p.logger.Warn("models.dev pricing sync: conversion failed: %v", err)
		return
	}
	stored, err := p.store.GetDatasheetOverrides(ctx)
	if err != nil {
		p.logger.Warn("models.dev pricing sync: could not read stored overrides: %v", err)
		return
	}
	created, updated, deleted, failures := p.applyOverrides(ctx, desired, stored)
	p.logger.Info("models.dev pricing sync: %d created, %d updated, %d removed, %d failed (%d targets)", created, updated, deleted, failures, len(desired))
}

// desiredOverrides builds one entry override per (provider, model, mode) the
// gateway can actually serve and models.dev has a text price for.
func (p *Plugin) desiredOverrides(payload modelsDevPayload) (map[string]configstoreTables.TableDatasheetOverride, error) {
	desired := make(map[string]configstoreTables.TableDatasheetOverride)
	modes := make([]string, 0, len(p.cfg.Modes))
	for _, mode := range p.cfg.Modes {
		if datasheet.IsPricingLookupMode(mode) {
			modes = append(modes, mode)
		}
	}
	if len(modes) == 0 {
		return desired, fmt.Errorf("no valid pricing modes configured")
	}

	for _, provider := range p.catalog.ConfiguredProviders() {
		providerID, ok := modelsDevProviderID(provider)
		if !ok {
			continue
		}
		devProvider, ok := payload[providerID]
		if !ok || len(devProvider.Models) == 0 {
			continue
		}
		for _, model := range p.catalog.GetModelsForProvider(provider) {
			_, devModel, found := findModel(providerID, devProvider, model)
			if !found || !isTextModel(devModel) {
				continue
			}
			patch := pricingPatch(devModel)
			if len(patch) == 0 {
				continue
			}
			raw, err := marshalPatch(patch)
			if err != nil {
				return nil, err
			}
			isCustom := p.catalog.GetPricingEntryForModel(model, provider) == nil
			for _, mode := range modes {
				row := configstoreTables.TableDatasheetOverride{
					ID:           overrideID(string(provider), model, mode),
					Provider:     string(provider),
					Model:        model,
					Mode:         mode,
					IsCustom:     isCustom,
					PricingPatch: raw,
				}
				desired[targetKey(row)] = row
			}
		}
	}
	return desired, nil
}

// applyOverrides writes desired rows, overwriting a user-owned row on the same
// target (the configured policy), and prunes only rows this plugin owns.
func (p *Plugin) applyOverrides(ctx context.Context, desired map[string]configstoreTables.TableDatasheetOverride, stored []configstoreTables.TableDatasheetOverride) (created, updated, deleted, failures int) {
	byTarget := make(map[string]configstoreTables.TableDatasheetOverride, len(stored))
	for _, row := range stored {
		byTarget[targetKey(row)] = row
	}

	for target, row := range desired {
		existing, found := byTarget[target]
		if found {
			if existing.ID == row.ID && bytes.Equal(existing.PricingPatch, row.PricingPatch) {
				continue
			}
			if existing.ID != row.ID {
				// Delete first so the replacement keeps our deterministic ID,
				// which is how later syncs recognise ownership.
				if err := p.catalog.DeleteDatasheetOverride(ctx, existing.ID); err != nil {
					p.logger.Warn("models.dev pricing sync: could not replace override %s: %v", target, err)
					failures++
					continue
				}
			}
		}
		if err := p.catalog.SaveDatasheetOverride(ctx, &row); err != nil {
			if errors.Is(err, configstore.ErrDatasheetPricingClaimTaken) {
				p.logger.Warn("models.dev pricing sync: target %s is claimed by another datasheet entry: %v", target, err)
			} else {
				p.logger.Warn("models.dev pricing sync: could not save override %s: %v", target, err)
			}
			failures++
			continue
		}
		if found {
			updated++
		} else {
			created++
		}
	}

	for target, row := range byTarget {
		if !strings.HasPrefix(row.ID, overrideIDPrefix) {
			continue
		}
		if _, ok := desired[target]; ok {
			continue
		}
		if err := p.catalog.DeleteDatasheetOverride(ctx, row.ID); err != nil {
			p.logger.Warn("models.dev pricing sync: could not remove stale override %s: %v", target, err)
			failures++
			continue
		}
		deleted++
	}
	return created, updated, deleted, failures
}
