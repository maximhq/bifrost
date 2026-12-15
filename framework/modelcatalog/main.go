// Package modelcatalog composes three subpackages — datasheet (pricing +
// model parameters + capabilities), live (per-(provider, keyID) list-models
// cache), and keyconfig (per-provider allow/block/aliases derived from
// keys) — into the ModelCatalog facade that consumers (governance,
// telemetry, logging, server, etc.) use.
//
// The composer owns I/O orchestration: the hourly pricing sync ticker, the
// distributed lock used during sync, and the gossip after-sync hook.
// Subpackages perform no I/O directly — they expose Load/Sync methods the
// composer calls.
package modelcatalog

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/keyconfig"
	livemodels "github.com/maximhq/bifrost/framework/modelcatalog/live"
)

type ModelCatalog struct {
	configStore            configstore.ConfigStore
	distributedLockManager *configstore.DistributedLockManager
	logger                 schemas.Logger

	datasheet *datasheet.Store
	live      *livemodels.Store
	keyconf   *keyconfig.Store
	// ownedStore is the live store a test catalog made for itself; Cleanup
	// closes it. A catalog from Init uses the gateway's store and owns none.
	ownedStore *livestore.Store
	// store is the live store a catalog from Init follows for its pricing
	// overrides, and cancelOverrides stops following it.
	store           *livestore.Store
	cancelOverrides func()

	// capabilities caches datasheet capability records by (provider, model).
	// Flushed whenever a sync applies a new sheet.
	capabilities *livestore.Cache[capabilityMemo]
	// loadCapabilities fills a capability cache miss.
	loadCapabilities func(schemas.ModelProvider, string) (*schemas.ModelCapabilities, error)

	providersForModel *livestore.Table[string, []schemas.ModelProvider]
	modelsForProvider *livestore.Table[string, []string]
	// maxOutputTokens memoizes the datasheet output-token cap per provider+model.
	// 0 means "no cap known" and is cached too, so a model missing from the
	// sheet pays the full-table capability scan once per generation, not per request.
	maxOutputTokens *livestore.Table[string, int]

	// MCP library sync configuration (protected by syncMu)
	mcpLibraryURL string
	// mcpLibraryURLPublicOnly is true when mcpLibraryURL was saved through the
	// API: it is then fetched under the public-address rule it was accepted under.
	mcpLibraryURLPublicOnly bool
	mcpLibrarySyncInterval  time.Duration
	lastMCPLibrarySyncedAt  time.Time
	syncMu                  sync.RWMutex

	shouldSyncGate func(ctx context.Context) bool
	afterSyncHook  func(ctx context.Context)

	// Background sync orchestration. The ticker, distributed lock, and gossip
	// hook live at this level — datasheet.Store has no internal scheduler.
	syncTicker *time.Ticker
	syncCancel context.CancelFunc
	done       chan struct{}
	wg         sync.WaitGroup
	// cleanupOnce makes Cleanup idempotent; closing done twice would panic.
	cleanupOnce sync.Once
}

// resolvePricingSyncInterval checks the seconds before converting so only an
// explicit zero can turn off automatic updates.
func resolvePricingSyncInterval(config *Config) (time.Duration, error) {
	if config == nil || config.PricingSyncInterval == nil || *config.PricingSyncInterval < 0 {
		return DefaultSyncInterval, nil
	}
	if *config.PricingSyncInterval > MaximumPricingSyncIntervalSec {
		return 0, fmt.Errorf("pricing_sync_interval exceeds %d seconds", MaximumPricingSyncIntervalSec)
	}
	return time.Duration(*config.PricingSyncInterval) * time.Second, nil
}

// resolveMCPLibrarySyncInterval maps the configured MCP library sync interval
// onto a duration. MCPLibrarySyncDisabled (0) is an explicit opt-out and is
// returned as a zero duration, which every scheduling path below reads as
// "never sync in the background". Nil or a negative value falls back to the
// default cadence.
func resolveMCPLibrarySyncInterval(config *Config) time.Duration {
	if config == nil || config.MCPLibrarySyncInterval == nil {
		return DefaultSyncInterval
	}
	switch val := *config.MCPLibrarySyncInterval; {
	case val == MCPLibrarySyncDisabled:
		return 0
	case val < 0:
		return DefaultSyncInterval
	default:
		return time.Duration(val) * time.Second
	}
}

// catalogURLRules says, per catalog URL, whether it is fetched under the
// public-address rule (true) or the config.json rule (false).
type catalogURLRules struct {
	pricing, modelParameters, mcpLibrary bool
}

// resolveURLRules reads the public-only flags for the effective URLs. A flag
// applies only to the URL it was stored with: when the effective URL is the
// built-in default the flag is dropped.
func resolveURLRules(config *Config, pricingURL, modelParametersURL, mcpLibraryURL string) catalogURLRules {
	if config == nil {
		return catalogURLRules{}
	}
	return catalogURLRules{
		pricing:         config.PricingURLPublicOnly && pricingURL != DefaultPricingURL,
		modelParameters: config.ModelParametersURLPublicOnly && modelParametersURL != DefaultModelParametersURL,
		mcpLibrary:      config.MCPLibraryURLPublicOnly && mcpLibraryURL != DefaultMCPLibraryURL,
	}
}

// Init builds the model catalog over live, whose tables hold its memos, and loads pricing from
// configStore when there is one. A nil live store is an error.
func Init(ctx context.Context, config *Config, configStore configstore.ConfigStore, live *livestore.Store, logger schemas.Logger) (*ModelCatalog, error) {
	if live == nil {
		return nil, fmt.Errorf("model catalog: %w", livestore.ErrNoLiveStore)
	}
	pricingURL := DefaultPricingURL
	if config != nil && config.PricingURL != nil {
		pricingURL = *config.PricingURL
	}
	modelParametersURL := DefaultModelParametersURL
	if config != nil && config.ModelParametersURL != nil && *config.ModelParametersURL != "" {
		modelParametersURL = *config.ModelParametersURL
	}
	mcpLibraryURL := DefaultMCPLibraryURL
	if config != nil && config.MCPLibraryURL != nil && *config.MCPLibraryURL != "" {
		mcpLibraryURL = *config.MCPLibraryURL
	}
	urlRules := resolveURLRules(config, pricingURL, modelParametersURL, mcpLibraryURL)
	mcpLibrarySyncInterval := resolveMCPLibrarySyncInterval(config)
	syncInterval, err := resolvePricingSyncInterval(config)
	if err != nil {
		return nil, err
	}

	if syncInterval == 0 {
		logger.Info("automatic pricing and model parameters sync is disabled (pricing_sync_interval=0)")
	} else {
		logger.Info("pricing sync interval set to %v (scheduler checks every %v)", syncInterval, syncWorkerTickerPeriod)
	}

	mc := &ModelCatalog{
		mcpLibraryURL:           mcpLibraryURL,
		mcpLibraryURLPublicOnly: urlRules.mcpLibrary,
		mcpLibrarySyncInterval:  mcpLibrarySyncInterval,
		configStore:             configStore,
		logger:                  logger,
		distributedLockManager:  configstore.NewDistributedLockManager(configStore, logger, configstore.WithDefaultTTL(30*time.Second)),
		done:                    make(chan struct{}),
	}
	if mc.datasheet, err = datasheet.New(configStore, live, logger, datasheet.Config{
		URL:                          pricingURL,
		ModelParametersURL:           modelParametersURL,
		SyncInterval:                 syncInterval,
		URLPublicOnly:                urlRules.pricing,
		ModelParametersURLPublicOnly: urlRules.modelParameters,
	}); err != nil {
		return nil, fmt.Errorf("failed to create the datasheet: %w", err)
	}
	if mc.live, err = livemodels.New(live, logger); err != nil {
		return nil, fmt.Errorf("failed to create the live models store: %w", err)
	}
	if mc.keyconf, err = keyconfig.New(live, logger); err != nil {
		return nil, fmt.Errorf("failed to create the key config store: %w", err)
	}
	if err := mc.initCaches(live); err != nil {
		return nil, fmt.Errorf("failed to create the model catalog caches: %w", err)
	}
	mc.store = live
	mc.cancelOverrides = live.Collections.PricingOverrides.Subscribe(func(context.Context, []livestore.Change[registry.PricingOverride]) {
		mc.applyPricingOverrides()
	})
	mc.applyPricingOverrides()
	syncCtx, cancel := context.WithCancel(ctx)
	mc.syncCancel = cancel

	// Core providers reach capabilities through this hook — they cannot import
	// framework, and the catalog owns the datasheet. Every sync that applies a
	// new sheet drops the cache, so records never outlive their source by more
	// than one sync.
	mc.loadCapabilities = mc.datasheetCapabilityLoader
	providerUtils.SetCapabilityResolver(mc.GetModelCapabilities)
	mc.datasheet.SetOnModelParametersApplied(mc.capabilities.Flush)

	// If Init returns an error the caller never owns mc and will never call
	// Cleanup(), so cancel syncCtx to stop any background goroutines that
	// were already spawned before the failure.
	initSucceeded := false
	defer func() {
		if !initSucceeded {
			// The resolver installed above is process-global and closes over mc.
			// Left in place it would keep serving capability lookups from a
			// catalog the caller discarded — and the loader builds its own
			// context, so cancelling syncCtx does not stop it.
			providerUtils.SetCapabilityResolver(nil)
			mc.syncCancel()
			// The caller keeps the live store, so stop following its overrides.
			mc.cancelOverrides()
		}
	}()

	logger.Info("initializing model catalog...")
	if configStore != nil {
		var wg sync.WaitGroup
		var pricingErr, paramsErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := mc.datasheet.LoadFromDB(ctx); err != nil {
				pricingErr = fmt.Errorf("failed to load initial pricing data: %w", err)
				return
			}
			if syncInterval == 0 {
				return
			}
			if mc.hasPricingData() {
				logger.Info("existing pricing data found in database, syncing from URL in background")
				mc.wg.Add(1)
				go func() {
					defer mc.wg.Done()
					if err := mc.withDistributedLock(syncCtx, "model_catalog_pricing_startup_sync", 10, func() error {
						_, err := mc.runPricingSync(syncCtx, datasheet.AutomaticSync)
						return err
					}); err != nil {
						logger.Warn("background startup pricing sync failed: %v", err)
					} else {
						logger.Info("background startup pricing sync completed successfully")
					}
				}()
			} else {
				if err := mc.withDistributedLock(ctx, "model_catalog_pricing_startup_sync", 10, func() error {
					_, err := mc.runPricingSync(ctx, datasheet.AutomaticSync)
					return err
				}); err != nil {
					pricingErr = fmt.Errorf("failed to sync pricing data: %w", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			n, err := mc.datasheet.LoadModelParamsFromDB(ctx)
			if err != nil {
				paramsErr = fmt.Errorf("failed to load initial model parameters: %w", err)
				return
			}
			if syncInterval == 0 {
				return
			}
			if n > 0 {
				logger.Info("existing model parameters found in database (%d records), syncing from URL in background", n)
				mc.wg.Add(1)
				go func() {
					defer mc.wg.Done()
					if _, err := mc.runParamsSync(syncCtx, datasheet.AutomaticSync); err != nil {
						logger.Warn("background startup model parameters sync failed: %v", err)
					} else {
						logger.Info("background startup model parameters sync completed successfully")
					}
				}()
			} else {
				if _, err := mc.runParamsSync(ctx, datasheet.AutomaticSync); err != nil {
					paramsErr = fmt.Errorf("failed to sync model parameters data: %w", err)
				}
			}
		}()
		wg.Wait()
		if pricingErr != nil {
			return nil, pricingErr
		}
		if paramsErr != nil {
			return nil, paramsErr
		}
		// Datasheet overrides go on after the first load; every later load and
		// sync re-applies them on its own.
		if err := mc.datasheet.ReloadEntryOverrides(ctx); err != nil {
			return nil, err
		}

		// MCP library catalog follows the datasheet bootstrap pattern: if the DB
		// already has catalog rows, refresh from URL in the background; if it is
		// empty, block startup until the first remote sync lands so the library page
		// is populated immediately after boot. A disabled interval short-circuits
		// both paths.
		hasMCPLibraryData, err := mc.hasMCPLibraryData(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to load initial MCP library data: %w", err)
		}
		switch {
		case mcpLibrarySyncInterval == 0:
			// Explicitly disabled (air-gapped deployments with no local catalog
			// file). Skip the startup fetch entirely so boot does not wait on an
			// endpoint that is unreachable by design. Whatever is already in the
			// DB stays served, and a force-sync from the UI still works.
			logger.Info("MCP library sync is disabled (mcp_library_sync_interval=0), skipping startup sync")
		case hasMCPLibraryData:
			logger.Info("existing MCP library data found in database, syncing from URL in background")
			mc.wg.Add(1)
			go func() {
				defer mc.wg.Done()
				if err := mc.withDistributedLock(syncCtx, "model_catalog_mcp_library_startup_sync", 10, func() error {
					return mc.syncMCPLibrary(syncCtx)
				}); err != nil {
					mc.logger.Warn("background startup MCP library sync failed: %v", err)
				} else {
					mc.syncMu.Lock()
					mc.lastMCPLibrarySyncedAt = time.Now()
					mc.syncMu.Unlock()
				}
			}()
		default:
			// Empty DB: attempt a blocking sync so the library page is populated
			// immediately after boot. Unlike pricing, a failure here is non-fatal
			// — the background worker will retry on the next tick.
			if err := mc.withDistributedLock(ctx, "model_catalog_mcp_library_startup_sync", 10, func() error {
				return mc.syncMCPLibrary(ctx)
			}); err != nil {
				logger.Warn("initial MCP library sync failed (will retry in background): %v", err)
			} else {
				mc.syncMu.Lock()
				mc.lastMCPLibrarySyncedAt = time.Now()
				mc.syncMu.Unlock()
			}
		}
	} else if syncInterval != 0 {
		if err := mc.datasheet.LoadFromURLIntoMemory(ctx); err != nil {
			return nil, fmt.Errorf("failed to load pricing data into memory: %w", err)
		}
		if err := mc.datasheet.LoadModelParamsFromURLIntoMemory(ctx); err != nil {
			return nil, fmt.Errorf("failed to load model parameters from URL: %w", err)
		}
	}

	if syncInterval != 0 {
		mc.datasheet.MarkSynced(time.Now())
	}
	mc.startSyncWorker(syncCtx, syncInterval, mcpLibrarySyncInterval)
	initSucceeded = true
	return mc, nil
}

func (mc *ModelCatalog) SetShouldSyncGate(fn func(ctx context.Context) bool) {
	mc.shouldSyncGate = fn
}

// SetAfterSyncHook registers a callback invoked after a successful URL → DB
// pricing or model-parameters sync that actually ran on this node. A sync
// skipped by the shouldSyncGate never fires it. In enterprise this broadcasts
// a gossip message so other pods reload both tables from DB (ReloadFromDB).
func (mc *ModelCatalog) SetAfterSyncHook(fn func(ctx context.Context)) {
	mc.afterSyncHook = fn
}

// ReloadFromDB reloads datasheet overrides, pricing and model-parameters
// caches from the database. Gossip handler on non-leader pods.
func (mc *ModelCatalog) ReloadFromDB(ctx context.Context) error {
	// Overrides first: both loads below re-apply whatever set is installed.
	if err := mc.datasheet.LoadEntryOverridesFromStore(ctx); err != nil {
		return err
	}
	if err := mc.datasheet.LoadFromDB(ctx); err != nil {
		return err
	}
	_, err := mc.datasheet.LoadModelParamsFromDB(ctx)
	return err
}

// ReloadPricing re-reads the pricing table into the in-memory cache. The
// management API uses this after a batched write so the new attributes are
// observable immediately. The 24-hour ticker still owns refreshing pricing
// fields from the upstream datasheet; this just refreshes the cache.
func (mc *ModelCatalog) ReloadPricing(ctx context.Context) error {
	return mc.datasheet.LoadFromDB(ctx)
}

// UpdateSyncConfig applies the new sources and intervals and refreshes the
// datasheets immediately when automatic sync is enabled.
func (mc *ModelCatalog) UpdateSyncConfig(ctx context.Context, config *Config) error {
	syncInterval, err := resolvePricingSyncInterval(config)
	if err != nil {
		return err
	}
	if mc.syncCancel != nil {
		mc.syncCancel()
	}
	if mc.syncTicker != nil {
		mc.syncTicker.Stop()
	}

	pricingURL := DefaultPricingURL
	if config != nil && config.PricingURL != nil {
		pricingURL = *config.PricingURL
	}
	modelParametersURL := DefaultModelParametersURL
	if config != nil && config.ModelParametersURL != nil && *config.ModelParametersURL != "" {
		modelParametersURL = *config.ModelParametersURL
	}
	mcpLibraryURL := DefaultMCPLibraryURL
	if config != nil && config.MCPLibraryURL != nil && *config.MCPLibraryURL != "" {
		mcpLibraryURL = *config.MCPLibraryURL
	}
	urlRules := resolveURLRules(config, pricingURL, modelParametersURL, mcpLibraryURL)
	mcpLibrarySyncInterval := resolveMCPLibrarySyncInterval(config)
	mc.syncMu.Lock()
	mc.mcpLibraryURL = mcpLibraryURL
	mc.mcpLibraryURLPublicOnly = urlRules.mcpLibrary
	mc.mcpLibrarySyncInterval = mcpLibrarySyncInterval
	mc.syncMu.Unlock()

	mc.datasheet.UpdateSyncConfig(datasheet.Config{
		URL:                          pricingURL,
		ModelParametersURL:           modelParametersURL,
		SyncInterval:                 syncInterval,
		URLPublicOnly:                urlRules.pricing,
		ModelParametersURLPublicOnly: urlRules.modelParameters,
	})

	syncCtx, cancel := context.WithCancel(ctx)
	mc.syncCancel = cancel

	// The capability hooks are NOT re-registered here. Init already installed
	// them, this path keeps the same datasheet store and cache, and the writes
	// are unsynchronised — UpdateSyncConfig runs from the live config handler,
	// so they would race with requests reading loadCapabilities.
	mc.startSyncWorker(syncCtx, syncInterval, mcpLibrarySyncInterval)

	if syncInterval == 0 {
		return nil
	}
	return mc.reloadPricing(ctx, datasheet.AutomaticSync)
}

// ForceReloadPricing triggers an immediate URL→DB→memory sync for pricing
// and model parameters, even when automatic sync is disabled.
//
// Behavior change from pre-refactor: this no longer touches the live
// list-models cache. List-models refresh is now driven by key/provider
// edits, not by pricing reloads.
func (mc *ModelCatalog) ForceReloadPricing(ctx context.Context) error {
	return mc.reloadPricing(ctx, datasheet.ManualSync)
}

func (mc *ModelCatalog) reloadPricing(ctx context.Context, mode datasheet.SyncMode) error {
	// The URL fetch is bounded inside the datasheet; DB fallback and overrides reload need a live ctx.
	var wg sync.WaitGroup
	var pricingErr, paramsErr error
	var pricingRan, paramsRan bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		ran, err := mc.runPricingSync(ctx, mode)
		pricingRan = ran
		if err != nil {
			pricingErr = fmt.Errorf("failed to sync pricing data: %w", err)
			return
		}
		// Overrides are re-read from the database; without a config store there
		// is none, and the overrides config.json declared stay as they are.
		if mc.configStore == nil {
			return
		}
		if err := mc.store.RefreshKind(ctx, livestore.KindPricingOverride); err != nil {
			pricingErr = fmt.Errorf("failed to load pricing overrides: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		ran, err := mc.runParamsSync(ctx, mode)
		paramsRan = ran
		if err != nil {
			paramsErr = fmt.Errorf("failed to sync model parameters: %w", err)
		}
	}()

	wg.Wait()
	if pricingErr != nil {
		return pricingErr
	}
	if paramsErr != nil {
		return paramsErr
	}

	// Peers reload from the DB only when this node wrote to it.
	if (pricingRan || paramsRan) && mc.afterSyncHook != nil {
		mc.afterSyncHook(ctx)
	}

	// Only postpone the next pricing sync. The ticker also drives the MCP library.
	if pricingRan && paramsRan {
		mc.datasheet.MarkSynced(time.Now())
	} else if mode == datasheet.ManualSync {
		return fmt.Errorf("manual datasheet sync was skipped on this node")
	}
	return nil
}

// Cleanup stops the background sync, drops the capability resolver and closes
// the live store a test catalog owns. Only the first call does the teardown, so
// a test helper's registered Cleanup and an explicit call can both run.
func (mc *ModelCatalog) Cleanup() error {
	mc.cleanupOnce.Do(func() {
		// Drop the process-global resolver first: it closes over mc, and capability
		// lookups would otherwise keep running against a torn-down catalog. With no
		// resolver installed every gate falls back to name detection.
		providerUtils.SetCapabilityResolver(nil)
		if mc.syncCancel != nil {
			mc.syncCancel()
		}
		if mc.syncTicker != nil {
			mc.syncTicker.Stop()
		}
		close(mc.done)
		mc.wg.Wait()
		if mc.cancelOverrides != nil {
			mc.cancelOverrides()
		}
		mc.datasheet.Close()
		if mc.ownedStore != nil {
			mc.ownedStore.Close()
		}
	})
	return nil
}

// --- Sync ticker (orchestrates datasheet.Store sync methods) ---

func (mc *ModelCatalog) startSyncWorker(ctx context.Context, pricingInterval, libraryInterval time.Duration) {
	// The two syncs share a fixed ticker but have independent schedules.
	if pricingInterval == 0 && (mc.configStore == nil || libraryInterval == 0) {
		mc.syncTicker = nil
		return
	}
	ticker := time.NewTicker(syncWorkerTickerPeriod)
	mc.syncTicker = ticker
	mc.wg.Add(1)
	go mc.syncWorker(ctx, ticker)
}

// syncWorker receives its ticker from the caller rather than reading
// mc.syncTicker, which UpdateSyncConfig overwrites while an earlier worker
// may still be starting or draining after mc.syncCancel().
func (mc *ModelCatalog) syncWorker(ctx context.Context, ticker *time.Ticker) {
	defer mc.wg.Done()
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mc.syncTick(ctx)
		case <-mc.done:
			return
		}
	}
}

func (mc *ModelCatalog) syncTick(ctx context.Context) {
	interval := mc.datasheet.SyncInterval()
	pricingDue := interval > 0 && time.Since(mc.datasheet.LastSyncedAt()) >= interval
	mcpLibraryDue := mc.isMCPLibrarySyncDue()
	if !pricingDue && !mcpLibraryDue {
		return
	}
	mc.logger.Debug("starting model catalog background sync")

	// Pricing and MCP library use separate distributed locks so their
	// independent cadences don't block each other.
	//
	// A node whose gate rejects the pricing sync (a non-leader in cluster mode)
	// skips it before taking the lock and neither fires the after-sync hook nor
	// marks itself synced. Firing the hook there made every node broadcast a
	// reload each cycle, so N nodes cost N*(N-1) full catalog reads instead of
	// N-1. Leaving lastSyncedAt untouched means a node that later becomes leader
	// finds the sync overdue and runs it on its next tick.
	if pricingDue && !mc.syncGateOpen(ctx) {
		mc.logger.Debug("model catalog pricing sync skipped by sync gate")
		pricingDue = false
	}
	var outerWg sync.WaitGroup
	if pricingDue {
		outerWg.Add(1)
		go func() {
			defer outerWg.Done()
			if err := mc.withDistributedLock(ctx, "model_catalog_pricing_sync", 10, func() error {
				var wg sync.WaitGroup
				var pricingErr, paramsErr error
				var pricingRan, paramsRan bool
				wg.Add(2)
				go func() {
					defer wg.Done()
					ran, err := mc.runPricingSync(ctx, datasheet.AutomaticSync)
					pricingRan = ran
					if err != nil {
						mc.logger.Error("background pricing sync failed: %v", err)
						pricingErr = err
					}
				}()
				go func() {
					defer wg.Done()
					ran, err := mc.runParamsSync(ctx, datasheet.AutomaticSync)
					paramsRan = ran
					if err != nil {
						mc.logger.Error("background model parameters sync failed: %v", err)
						paramsErr = err
					}
				}()
				wg.Wait()
				// The gate is checked again inside each run, so leadership can
				// move between the check above and here. Peers reload when either
				// sync wrote to the DB, but the node counts as synced only when
				// both ran, so a half-skipped cycle stays overdue and is retried.
				if pricingErr == nil && paramsErr == nil {
					if (pricingRan || paramsRan) && mc.afterSyncHook != nil {
						mc.afterSyncHook(ctx)
					}
					if pricingRan && paramsRan {
						mc.datasheet.MarkSynced(time.Now())
					}
				}
				if pricingErr != nil {
					return pricingErr
				}
				return paramsErr
			}); err != nil {
				mc.logger.Error("failed to run pricing sync: %v", err)
			}
		}()
	}
	if mcpLibraryDue {
		outerWg.Add(1)
		go func() {
			defer outerWg.Done()
			if err := mc.withDistributedLock(ctx, "model_catalog_mcp_library_sync", 10, func() error {
				if err := mc.syncMCPLibrary(ctx); err != nil {
					mc.logger.Error("background MCP library sync failed: %v", err)
					return err
				}
				mc.syncMu.Lock()
				mc.lastMCPLibrarySyncedAt = time.Now()
				mc.syncMu.Unlock()
				return nil
			}); err != nil {
				mc.logger.Error("failed to run MCP library sync: %v", err)
			}
		}()
	}
	outerWg.Wait()
	mc.logger.Debug("model catalog background sync completed")
}

// syncGateOpen reports whether this node may run the URL → DB sync. With no
// gate installed (single node) it always may.
func (mc *ModelCatalog) syncGateOpen(ctx context.Context) bool {
	return mc.shouldSyncGate == nil || mc.shouldSyncGate(ctx)
}

// runPricingSync wraps the datasheet pricing sync with the gate check. ran is
// false when the gate skipped the sync, so callers can tell a skip from a
// sync that succeeded.
func (mc *ModelCatalog) runPricingSync(ctx context.Context, mode datasheet.SyncMode) (ran bool, err error) {
	if !mc.syncGateOpen(ctx) {
		return false, nil
	}
	return true, mc.datasheet.SyncPricing(ctx, mode)
}

// runParamsSync serializes the DB snapshot, upsert and cache publication across
// gateways. ran is false when the gate skips the sync, including after a lock
// wait, so callers do not publish a skipped update.
func (mc *ModelCatalog) runParamsSync(ctx context.Context, mode datasheet.SyncMode) (ran bool, err error) {
	if !mc.syncGateOpen(ctx) {
		mc.logger.Debug("model parameters sync cancelled by custom gate")
		return false, nil
	}
	if mc.configStore == nil {
		return true, mc.datasheet.SyncModelParameters(ctx, mode)
	}
	heldCtx, release, err := mc.distributedLockManager.AcquireWithRetry(ctx, "model_catalog_params_sync", 10)
	if err != nil {
		return false, fmt.Errorf("failed to acquire model parameters sync lock: %w", err)
	}
	defer release()
	if !mc.syncGateOpen(heldCtx) {
		return false, nil
	}
	return true, mc.datasheet.SyncModelParameters(heldCtx, mode)
}

// withDistributedLock acquires a named distributed lock and runs fn under
// it. retries=0 blocks until acquired; retries>0 uses LockWithRetry. The
// unlock uses a fresh context so cancelled work contexts don't leak the
// lock until TTL expiry.
func (mc *ModelCatalog) withDistributedLock(ctx context.Context, key string, retries int, fn func() error) error {
	lock, err := mc.distributedLockManager.NewLock(key)
	if err != nil {
		return fmt.Errorf("failed to create lock %q: %w", key, err)
	}
	if retries > 0 {
		if err := lock.LockWithRetry(ctx, retries); err != nil {
			return fmt.Errorf("failed to acquire lock %q: %w", key, err)
		}
	} else {
		if err := lock.Lock(ctx); err != nil {
			return fmt.Errorf("failed to acquire lock %q: %w", key, err)
		}
	}
	defer func() {
		if err := lock.Unlock(context.Background()); err != nil {
			mc.logger.Warn("failed to release distributed lock %q: %v", key, err)
		}
	}()
	return fn()
}

// hasPricingData reports whether the datasheet store currently has any
// pricing rows in memory. Used during Init to decide between blocking sync
// and background sync.
func (mc *ModelCatalog) hasPricingData() bool {
	return len(mc.datasheet.DatasheetProviders()) > 0
}

func (mc *ModelCatalog) hasMCPLibraryData(ctx context.Context) (bool, error) {
	if mc.configStore == nil {
		return false, nil
	}
	_, totalCount, err := mc.configStore.GetMCPLibraryPaginated(ctx, configstore.MCPLibraryQueryParams{Limit: 1})
	if err != nil {
		return false, err
	}
	return totalCount > 0, nil
}

func (mc *ModelCatalog) isMCPLibrarySyncDue() bool {
	if mc.configStore == nil {
		return false
	}
	mc.syncMu.RLock()
	lastSyncedAt := mc.lastMCPLibrarySyncedAt
	syncInterval := mc.mcpLibrarySyncInterval
	mc.syncMu.RUnlock()
	return mcpLibrarySyncDue(lastSyncedAt, syncInterval)
}

// mcpLibrarySyncDue decides whether the background worker should run a catalog
// sync. Split out from isMCPLibrarySyncDue so the scheduling rules are testable
// without a config store. A zero interval is the MCPLibrarySyncDisabled opt-out;
// a negative one is corrupted state that falls back to the default cadence.
func mcpLibrarySyncDue(lastSyncedAt time.Time, syncInterval time.Duration) bool {
	if syncInterval == 0 {
		return false
	}
	if syncInterval < 0 {
		syncInterval = DefaultSyncInterval
	}
	return lastSyncedAt.IsZero() || time.Since(lastSyncedAt) >= syncInterval
}

// knownProviders returns the union of providers seen by any store. Used by
// GetProvidersForModel (models.go) to enumerate candidates.
func (mc *ModelCatalog) knownProviders() []schemas.ModelProvider {
	seen := make(map[schemas.ModelProvider]struct{})
	out := make([]schemas.ModelProvider, 0)
	for _, p := range mc.datasheet.DatasheetProviders() {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range mc.live.Providers() {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range mc.keyconf.Providers() {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// NewTestCatalog constructs a minimal ModelCatalog for unit tests, over a live
// store of its own, with the same caches Init builds. Does not start background
// workers or hit external services.
func NewTestCatalog(baseModelIndex map[string]string) (*ModelCatalog, error) {
	ds, err := datasheet.NewTestStore(baseModelIndex)
	if err != nil {
		return nil, err
	}
	return newTestCatalog(ds)
}

// NewTestCatalogWithDatasheet wraps a caller-provided datasheet.Store (e.g. one
// loaded from a local testdata pricing file via datasheet.New(...) +
// LoadFromURLIntoMemory) in a ModelCatalog over a live store of its own, so
// tests in other packages can exercise real pricing/cost computation without
// reaching the network.
func NewTestCatalogWithDatasheet(ds *datasheet.Store) (*ModelCatalog, error) {
	return newTestCatalog(ds)
}

// newTestCatalog builds a test catalog over ds, keeping its key config and live
// models in a new live store the catalog owns and Cleanup closes.
func newTestCatalog(ds *datasheet.Store) (*ModelCatalog, error) {
	store, err := livestore.New()
	if err != nil {
		return nil, err
	}
	liveModels, err := livemodels.New(store, nil)
	if err != nil {
		store.Close()
		return nil, err
	}
	keyconf, err := keyconfig.New(store, nil)
	if err != nil {
		store.Close()
		return nil, err
	}
	mc := &ModelCatalog{
		datasheet:  ds,
		live:       liveModels,
		keyconf:    keyconf,
		ownedStore: store,
		done:       make(chan struct{}),
	}
	if err := mc.initCaches(store); err != nil {
		store.Close()
		return nil, err
	}
	return mc, nil
}
