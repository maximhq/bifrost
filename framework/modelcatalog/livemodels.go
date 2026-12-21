package modelcatalog

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog/live"
)

// missingLiveModelsOnlyKey marks a context made by WithMissingLiveModelsOnly.
type missingLiveModelsOnlyKey struct{}

// WithMissingLiveModelsOnly limits discovery under the returned context to scopes without both of their
// listings saved.
func WithMissingLiveModelsOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, missingLiveModelsOnlyKey{}, true)
}

// SetAfterLiveModelsSyncHook supplies a scoped notification that listings or discovery statuses in the
// database can be reloaded. It is not proof of a fresh upstream fetch, or that a listing is saved.
func (mc *ModelCatalog) SetAfterLiveModelsSyncHook(fn func(context.Context, schemas.ModelProvider, string)) {
	mc.syncMu.Lock()
	mc.afterLiveSyncHook = fn
	mc.syncMu.Unlock()
}

// NotifyLiveModelsSynced runs the notification after the caller has applied discovery statuses.
// Call only after a commit, a stored status or a usable DB fallback, never for a memory-only result or
// a skipped pass.
func (mc *ModelCatalog) NotifyLiveModelsSynced(ctx context.Context, provider schemas.ModelProvider, keyID string) {
	mc.syncMu.RLock()
	hook := mc.afterLiveSyncHook
	mc.syncMu.RUnlock()
	if hook != nil {
		hook(ctx, provider, keyID)
	}
}

// HasLiveModelPersistence reports whether this catalog can share durable listings.
func (mc *ModelCatalog) HasLiveModelPersistence() bool {
	_, ok := mc.configStore.(configstore.LiveModelListingStore)
	return ok
}

// ReloadLiveModelsFromDB applies a provider or key snapshot belonging to configured, enabled keys.
// keys are the provider's keys; config carries its settings only. Capture generation before the
// configuration snapshot. Data writes retry, but a changed configuration discards the reload;
// failed reads/decodes also keep the existing cache. Only listings whose source matches are applied,
// and an entry with no matching listing is kept: removal is the invalidations' job, so a source change
// whose discovery has not succeeded yet keeps its last-known-good listing on every node.
func (mc *ModelCatalog) ReloadLiveModelsFromDB(ctx context.Context, provider schemas.ModelProvider, config *configstore.ProviderConfig, keys []schemas.Key, generation uint64, keyIDs ...string) error {
	store, ok := mc.configStore.(configstore.LiveModelListingStore)
	if !ok || config == nil {
		return nil
	}
	var keyID *string
	if len(keyIDs) > 0 {
		keyID = &keyIDs[0]
	}
	hashes := make(map[string]string)
	keyless := config.CustomProviderConfig != nil && config.CustomProviderConfig.IsKeyLess
	if keyless {
		hash, err := configstore.LiveModelSourceHash(provider, config, schemas.Key{})
		if err != nil {
			return err
		}
		hashes[""] = hash
	} else {
		for _, key := range keys {
			if keyID != nil && key.ID != *keyID {
				continue
			}
			if key.Enabled != nil && !*key.Enabled {
				continue
			}
			hash, err := configstore.LiveModelSourceHash(provider, config, key)
			if err != nil {
				return err
			}
			hashes[key.ID] = hash
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		version := mc.live.Version(provider)
		listings, err := store.GetLiveModelListings(ctx, provider, keyID)
		if err != nil {
			return err
		}
		if mc.live.Generation(provider) != generation {
			return nil // The supplied configuration is stale; keep the newer local cache.
		}
		entries := make(map[live.Key]live.Entry, len(listings))
		for _, listing := range listings {
			if hash, configured := hashes[listing.KeyID]; !configured || hash != listing.SourceHash {
				continue
			}
			entry, err := decodeLiveListing(provider, listing)
			if err != nil {
				return err
			}
			entries[live.Key{Provider: provider, KeyID: listing.KeyID, Unfiltered: listing.Unfiltered}] = entry
		}
		if mc.live.PutIfCurrent(provider, entries, version) {
			return nil
		}
	}
	return nil // A newer local write wins; the next notification or scheduled reload retries.
}

// decodeLiveListing reads a saved listing, returning configstore.ErrConfigUnreadable for a row this version cannot read.
func decodeLiveListing(provider schemas.ModelProvider, listing tables.TableLiveModelListing) (live.Entry, error) {
	var entry live.Entry
	err := sonic.UnmarshalString(listing.Data, &entry)
	if err == nil && entry.Models == nil {
		err = errors.New("no models field")
	}
	if err != nil {
		return live.Entry{}, fmt.Errorf("%w: live models for %s key %s (unfiltered=%t): %w",
			configstore.ErrConfigUnreadable, provider, listing.KeyID, listing.Unfiltered, err)
	}
	return entry, nil
}

// SyncLiveModelsForKey preserves independent filtered/unfiltered success and last-known-good data.
// An incomplete listing is never saved; it is served from memory while no complete one is held, and so is
// a complete one that could not be saved. When the lease cannot be taken, the saved listings are loaded.
// fetch owns provider-specific request construction; all DB work uses the parent, not its fetch deadline.
// The returned bool means peers can reload usable DB data, not necessarily that upstream discovery succeeded.
func (mc *ModelCatalog) SyncLiveModelsForKey(ctx context.Context, expected configstore.LiveModelSource,
	fetch func(context.Context, bool) (*schemas.BifrostListModelsResponse, *schemas.BifrostError),
) ([]schemas.KeyStatus, bool, error) {
	if !mc.ShouldSync(ctx) {
		return nil, false, nil
	}
	gen := mc.live.Generation(expected.Provider)
	store, persistent := mc.configStore.(configstore.LiveModelListingStore)
	// loadSaved serves the scope's saved listings and reports how many it applied.
	loadSaved := func() (applied int, err error) {
		listings, err := store.GetLiveModelListings(ctx, expected.Provider, &expected.KeyID)
		for _, listing := range listings {
			if listing.SourceHash != expected.Hash {
				continue
			}
			entry, decodeErr := decodeLiveListing(expected.Provider, listing)
			if decodeErr != nil {
				err = errors.Join(err, decodeErr)
				continue
			}
			if mc.live.UpsertIfCurrent(expected.Provider, expected.KeyID, listing.Unfiltered, entry.Models, entry.Created, gen) {
				applied++
			}
		}
		return applied, err
	}
	if persistent {
		missingOnly := ctx.Value(missingLiveModelsOnlyKey{}) != nil
		if missingOnly {
			if applied, err := loadSaved(); err != nil || applied == 2 {
				return nil, false, err
			}
		}
		// One lease covers both modes. Prefix the provider length so scope names cannot collide.
		held, release, err := mc.distributedLockManager.Acquire(ctx,
			fmt.Sprintf("live_models:%d:%s:%s", len(expected.Provider), expected.Provider, expected.KeyID))
		if err != nil {
			_, loadErr := loadSaved()
			return nil, false, errors.Join(err, loadErr)
		}
		defer release()
		ctx = held
		source, err := store.GetLiveModelSource(ctx, expected.Provider, expected.KeyID)
		if errors.Is(err, configstore.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if source.Hash != expected.Hash || source.ProviderHash != expected.ProviderHash {
			return nil, false, nil
		}
		expected = *source
		if missingOnly {
			// Another process may have saved them while this one waited for the lease.
			if applied, err := loadSaved(); err != nil || applied == 2 {
				return nil, false, err
			}
		}
		// Checked once the lease and the source are in hand, right before the provider is called.
		if !mc.ShouldSync(ctx) {
			return nil, false, nil
		}
	}
	type result struct {
		statuses    []schemas.KeyStatus
		dbAvailable bool
		failed      bool
		unsaved     *live.Entry // a listing not in the database, served when no complete one is held
		err         error
	}
	var results [2]result
	var wg sync.WaitGroup
	for mode := range results {
		wg.Add(1)
		go func(mode int) {
			defer wg.Done()
			unfiltered := mode == 1
			resp, bfErr := fetch(ctx, unfiltered)
			if ctx.Err() != nil {
				results[mode].err = ctx.Err()
				return
			}
			if mc.live.Generation(expected.Provider) != gen || !mc.ShouldSync(ctx) {
				return
			}
			if bfErr != nil {
				results[mode].failed = true
				if !unfiltered {
					results[mode].statuses = bfErr.ExtraFields.KeyStatuses
				}
				return
			}
			if resp == nil {
				return
			}
			if resp.IsPartial || resp.NextPageToken != "" || (resp.HasMore != nil && *resp.HasMore) {
				results[mode].failed = true
				models, created := extractModelIDs(resp, expected.Provider)
				results[mode].unsaved = &live.Entry{Models: models, Created: created}
				if mc.logger != nil {
					mc.logger.Warn("incomplete list-models for provider %s key %s (unfiltered=%t); not saved, and served only while no complete listing is held", expected.Provider, expected.KeyID, unfiltered)
				}
				if !unfiltered {
					results[mode].statuses = []schemas.KeyStatus{{Provider: expected.Provider, KeyID: expected.KeyID,
						Status: schemas.KeyStatusListModelsFailed, Error: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "provider returned an incomplete model listing"}}}}
				}
				return
			}
			for _, status := range resp.KeyStatuses {
				if status.Status != schemas.KeyStatusSuccess {
					results[mode].failed = true
					if !unfiltered {
						results[mode].statuses = resp.KeyStatuses
					}
					return
				}
			}
			models, created := extractModelIDs(resp, expected.Provider)
			if persistent {
				data, err := providerUtils.MarshalSorted(live.Entry{Models: models, Created: created})
				if err != nil {
					results[mode].err = err
					return
				}
				if !mc.ShouldSync(ctx) {
					return
				}
				stored, err := store.UpsertLiveModelListing(ctx, expected, unfiltered, string(data))
				if err != nil {
					results[mode].err = err
					results[mode].unsaved = &live.Entry{Models: models, Created: created}
					return
				}
				if !stored {
					return
				}
				results[mode].dbAvailable = true
			}
			if mc.live.UpsertIfCurrent(expected.Provider, expected.KeyID, unfiltered, models, created, gen) && !unfiltered {
				results[mode].statuses = resp.KeyStatuses
			}
		}(mode)
	}
	wg.Wait()
	dbAvailable := results[0].dbAvailable || results[1].dbAvailable
	err := errors.Join(results[0].err, results[1].err)
	if persistent && (results[0].failed || results[1].failed) && mc.live.Generation(expected.Provider) == gen {
		applied, loadErr := loadSaved()
		err = errors.Join(err, loadErr)
		dbAvailable = dbAvailable || applied > 0
	}
	// After the saved listings, so a complete one is already held where there is one.
	for mode, result := range results {
		if result.unsaved != nil {
			mc.live.UpsertPartialIfCurrent(expected.Provider, expected.KeyID, mode == 1, result.unsaved.Models, result.unsaved.Created, gen)
		}
	}
	return results[0].statuses, dbAvailable, err
}
