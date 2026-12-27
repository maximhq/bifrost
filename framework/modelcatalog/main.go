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
	"errors"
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
	capabilities *livestore.Cache[capabilityRequest, capabilityMemo]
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

	// Protected by syncMu. Startup can finish before a cluster installs its hook.
	shouldSyncGate             func(ctx context.Context) bool
	afterSyncHook              func(ctx context.Context)
	startupNotificationPending bool

	// Post-commit reads live until catalog shutdown, across changes to the
	// download schedule. Only the timer changes, under syncMu.
	pricingReloadCtx    context.Context
	cancelPricingReload context.CancelFunc
	pricingReloadTimer  *time.Timer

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
	if config == nil || config.PricingSyncInterval == nil {
		return DefaultSyncInterval, nil
	}
	seconds := *config.PricingSyncInterval
	if seconds != PricingSyncDisabled && seconds < MinimumPricingSyncIntervalSec {
		return 0, fmt.Errorf("pricing_sync_interval must be 0 or at least %d seconds", MinimumPricingSyncIntervalSec)
	}
	if seconds > MaximumPricingSyncIntervalSec {
		return 0, fmt.Errorf("pricing_sync_interval exceeds %d seconds", MaximumPricingSyncIntervalSec)
	}
	return time.Duration(seconds) * time.Second, nil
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
	mc.pricingReloadCtx, mc.cancelPricingReload = context.WithCancel(ctx)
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
			mc.stopSyncWorkers()
			// The caller keeps the live store, so stop following its overrides.
			mc.cancelOverrides()
		}
	}()

	logger.Info("initializing model catalog...")
	// Either startup fetch can finish in the background when stored rows
	// are available. The second attempt records the outcome of both feeds.
	startup := mc.datasheet.BeginSync()
	var startupMu sync.Mutex
	var finished, written int
	var startupFailed, pricingDone, paramsDone bool
	recordStartupSync := func(pricing bool, result feedSyncResult, err error) error {
		startupMu.Lock()
		finished++
		if pricing {
			pricingDone = result.waitForInterval(err)
		} else {
			paramsDone = result.waitForInterval(err)
		}
		if result.updated {
			written++
		}
		startupFailed = startupFailed || err != nil
		notify := finished == 2 && written > 0 && configStore != nil
		if finished == 2 {
			if written == 2 && !startupFailed {
				startup.MarkSynced(time.Now())
			} else {
				startup.MarkAttempted(time.Now(), pricingDone, paramsDone)
			}
		}
		startupMu.Unlock()
		if notify {
			mc.notifyAfterSync(syncCtx, true)
		}
		return err
	}
	startupParams := func(ctx context.Context) error {
		result, err := mc.runParamsSync(ctx, startup, datasheet.AutomaticSync, nil)
		return recordStartupSync(false, result, err)
	}
	if configStore != nil {
		startupPricing := func(ctx context.Context) error {
			var result feedSyncResult
			err := mc.withDistributedLock(ctx, "model_catalog_pricing_startup_sync", 10, func() error {
				var err error
				result, err = mc.runPricingSync(ctx, startup, datasheet.AutomaticSync, nil)
				return err
			})
			return recordStartupSync(true, result, err)
		}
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
					if err := startupPricing(syncCtx); err != nil {
						logger.Warn("background startup pricing sync failed: %v", err)
					} else {
						logger.Info("background startup pricing sync completed successfully")
					}
				}()
			} else {
				if err := startupPricing(ctx); err != nil {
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
					if err := startupParams(syncCtx); err != nil {
						logger.Warn("background startup model parameters sync failed: %v", err)
					} else {
						logger.Info("background startup model parameters sync completed successfully")
					}
				}()
			} else {
				if err := startupParams(ctx); err != nil {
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
		// Parameter indexing uses the pricing rows to backfill endpoint support.
		result, err := mc.runPricingSync(ctx, startup, datasheet.AutomaticSync, nil)
		if err := recordStartupSync(true, result, err); err != nil {
			return nil, fmt.Errorf("failed to load pricing data into memory: %w", err)
		}
		if err := startupParams(ctx); err != nil {
			return nil, fmt.Errorf("failed to load model parameters from URL: %w", err)
		}
	}
	mc.startSyncWorker(syncCtx, syncInterval, mcpLibrarySyncInterval)
	initSucceeded = true
	return mc, nil
}

func (mc *ModelCatalog) SetShouldSyncGate(fn func(ctx context.Context) bool) {
	mc.syncMu.Lock()
	mc.shouldSyncGate = fn
	mc.syncMu.Unlock()
}

// SetAfterSyncHook registers a callback invoked once when either feed commits
// on this node, even if a local reload fails. In enterprise this broadcasts a
// gossip message so other pods reload both tables from DB (ReloadFromDB).
// The first hook also receives one notification for any startup writes.
func (mc *ModelCatalog) SetAfterSyncHook(fn func(ctx context.Context)) {
	mc.syncMu.Lock()
	mc.afterSyncHook = fn
	pending := fn != nil && mc.startupNotificationPending
	if pending {
		mc.startupNotificationPending = false
	}
	mc.syncMu.Unlock()
	if pending {
		fn(context.Background())
	}
}

func (mc *ModelCatalog) notifyAfterSync(ctx context.Context, startup bool) {
	mc.syncMu.Lock()
	hook := mc.afterSyncHook
	if startup && hook == nil {
		mc.startupNotificationPending = true
	}
	mc.syncMu.Unlock()
	if hook != nil {
		hook(ctx)
	}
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
	return mc.reloadPricing(ctx, datasheet.AutomaticSync, false, nil)
}

// PartialSyncError identifies the writes that survived a failed datasheet sync.
// A pricing write can commit before its local cache or overrides fail to reload.
type PartialSyncError struct {
	PricingUpdated         bool
	ModelParametersUpdated bool
	ReloadFailed           bool
	Err                    error
}

func (e *PartialSyncError) Error() string { return e.Err.Error() }
func (e *PartialSyncError) Unwrap() error { return e.Err }

// ForceReloadPricing refreshes both datasheets even when automatic sync is
// disabled. A *PartialSyncError reports which updates were retained.
func (mc *ModelCatalog) ForceReloadPricing(ctx context.Context) error {
	return mc.ForceReloadPricingWithCommit(ctx, nil)
}

// PricingCommitFunc receives the cumulative set of committed feeds on the
// caller's goroutine, before each feed is applied to local memory.
type PricingCommitFunc func(pricingUpdated, modelParametersUpdated bool)

// ForceReloadPricingWithCommit reports each manual write as it commits.
func (mc *ModelCatalog) ForceReloadPricingWithCommit(ctx context.Context, onCommit PricingCommitFunc) error {
	if mc.takePricingReload() {
		mc.retryPricingReload(ctx)
	}
	return mc.reloadPricing(ctx, datasheet.ManualSync, false, onCommit)
}

// Settings changes and manual syncs refresh both feeds and pricing overrides.
// A periodic sync checks which feeds are still due after acquiring the lock.
func (mc *ModelCatalog) reloadPricing(ctx context.Context, mode datasheet.SyncMode, periodic bool, onCommit PricingCommitFunc) error {
	attempt := mc.datasheet.BeginSync()
	pricingDue, paramsDue := true, true
	if periodic {
		pricingDue, paramsDue = mc.datasheet.DueFeeds(time.Now())
	}
	var pricingErr, paramsErr error
	var pricing, params feedSyncResult
	syncPricing := func(committed func()) {
		pricing, pricingErr = mc.runPricingSync(ctx, attempt, mode, committed)
		if pricingErr != nil {
			pricingErr = fmt.Errorf("failed to sync pricing data: %w", pricingErr)
			return
		}
		if !periodic && mc.configStore != nil {
			if err := mc.store.RefreshKind(ctx, livestore.KindPricingOverride); err != nil {
				pricingErr = fmt.Errorf("failed to load pricing overrides: %w", err)
			}
		}
	}
	syncParams := func(committed func()) {
		params, paramsErr = mc.runParamsSync(ctx, attempt, mode, committed)
		if paramsErr != nil {
			paramsErr = fmt.Errorf("failed to sync model parameters: %w", paramsErr)
		}
	}
	if onCommit != nil {
		syncWithCommits(syncPricing, syncParams, onCommit)
	} else {
		var wg sync.WaitGroup
		if pricingDue {
			wg.Go(func() { syncPricing(nil) })
		}
		if paramsDue {
			wg.Go(func() { syncParams(nil) })
		}
		wg.Wait()
	}

	// The two writes commit independently. Peers reload both tables in one
	// pass, even when only one feed wrote rows or a local reload failed.
	updated := pricing.updated || params.updated
	if updated {
		mc.notifyAfterSync(ctx, false)
	}

	err := errors.Join(pricingErr, paramsErr)
	if err == nil && pricing.updated && params.updated {
		attempt.MarkSynced(time.Now())
	} else if mode == datasheet.AutomaticSync {
		// Leave the cycle due if the gate closed while this node was syncing.
		if (!pricingDue || pricing.attempted || pricingErr != nil) && (!paramsDue || params.attempted || paramsErr != nil) {
			attempt.MarkAttempted(time.Now(), pricing.waitForInterval(pricingErr), params.waitForInterval(paramsErr))
		}
	} else if mode == datasheet.ManualSync && err == nil {
		err = fmt.Errorf("manual datasheet sync was skipped on this node")
	}
	if err != nil && updated {
		return &PartialSyncError{
			PricingUpdated:         pricing.updated,
			ModelParametersUpdated: params.updated,
			ReloadFailed:           pricing.updated && pricingErr != nil,
			Err:                    err,
		}
	}
	return err
}

// syncWithCommits keeps both downloads in flight while the caller records
// each commit. A worker waits for its acknowledgement before reloading.
func syncWithCommits(syncPricing, syncParams func(func()), onCommit PricingCommitFunc) {
	commits := make(chan bool)
	recorded := make(chan struct{})
	done := make(chan struct{})
	run := func(syncFeed func(func()), pricing bool) {
		syncFeed(func() {
			commits <- pricing
			<-recorded
		})
		done <- struct{}{}
	}
	go run(syncPricing, true)
	go run(syncParams, false)
	var pricing, params bool
	for remaining := 2; remaining > 0; {
		select {
		case isPricing := <-commits:
			pricing = pricing || isPricing
			params = params || !isPricing
			onCommit(pricing, params)
			recorded <- struct{}{}
		case <-done:
			remaining--
		}
	}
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
		mc.stopSyncWorkers()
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

// schedulePricingReload coalesces failed reads. A committed batch belongs to
// this node even after a change of leader or download schedule.
func (mc *ModelCatalog) schedulePricingReload() {
	mc.syncMu.Lock()
	defer mc.syncMu.Unlock()
	if mc.pricingReloadTimer != nil || mc.pricingReloadCtx.Err() != nil {
		return
	}
	mc.pricingReloadTimer = time.AfterFunc(syncWorkerTickerPeriod, func() {
		mc.syncMu.Lock()
		if mc.pricingReloadTimer == nil {
			mc.syncMu.Unlock()
			return
		}
		mc.pricingReloadTimer = nil
		mc.wg.Add(1)
		mc.syncMu.Unlock()
		defer mc.wg.Done()
		ctx, cancel := context.WithTimeout(mc.pricingReloadCtx, DefaultPricingTimeout)
		defer cancel()
		mc.retryPricingReload(ctx)
	})
}

// takePricingReload lets a manual request or a scheduler tick claim the read.
// Once the timer has fired, its callback owns that read.
func (mc *ModelCatalog) takePricingReload() bool {
	mc.syncMu.Lock()
	defer mc.syncMu.Unlock()
	if mc.pricingReloadTimer == nil || !mc.pricingReloadTimer.Stop() {
		return false
	}
	mc.pricingReloadTimer = nil
	return true
}

func (mc *ModelCatalog) retryPricingReload(ctx context.Context) {
	if err := mc.ReloadPricing(ctx); err != nil && mc.pricingReloadCtx.Err() == nil {
		mc.schedulePricingReload()
		mc.logger.Error("failed to reload committed pricing data: %v", err)
	}
}

func (mc *ModelCatalog) stopSyncWorkers() {
	if mc.cancelPricingReload != nil {
		mc.cancelPricingReload()
	}
	if mc.syncCancel != nil {
		mc.syncCancel()
	}
	if mc.syncTicker != nil {
		mc.syncTicker.Stop()
	}
	// Prevent a timer callback from adding work once shutdown starts waiting.
	mc.syncMu.Lock()
	close(mc.done)
	if mc.pricingReloadTimer != nil {
		mc.pricingReloadTimer.Stop()
		mc.pricingReloadTimer = nil
	}
	mc.syncMu.Unlock()
	mc.wg.Wait()
}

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
	pricingDue := mc.datasheet.SyncDue(time.Now())
	reloadPending := mc.takePricingReload()
	mcpLibraryDue := mc.isMCPLibrarySyncDue()
	if !pricingDue && !reloadPending && !mcpLibraryDue {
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
	// N-1. Leaving the schedule untouched means a node that later becomes leader
	// finds the sync overdue and runs it on its next tick.
	if pricingDue && !mc.syncGateOpen(ctx) {
		mc.logger.Debug("model catalog pricing sync skipped by sync gate")
		pricingDue = false
	}
	var outerWg sync.WaitGroup
	if pricingDue || reloadPending {
		outerWg.Add(1)
		go func() {
			defer outerWg.Done()
			// Reading committed rows is local to this node. It needs no
			// leadership, new download, write or peer notification.
			if reloadPending {
				mc.retryPricingReload(ctx)
			}
			if !pricingDue {
				return
			}
			if err := mc.withDistributedLock(ctx, "model_catalog_pricing_sync", 10, func() error {
				return mc.reloadPricing(ctx, datasheet.AutomaticSync, true, nil)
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
	mc.syncMu.RLock()
	gate := mc.shouldSyncGate
	mc.syncMu.RUnlock()
	return gate == nil || gate(ctx)
}

// A feed can run and retain its stored rows. A closed gate skips the attempt.
type feedSyncResult struct {
	attempted bool
	updated   bool
}

// A committed batch may still need a local reload. Only errors before a
// commit need a new download on the next tick.
func (r feedSyncResult) waitForInterval(err error) bool {
	return r.updated || (r.attempted && err == nil)
}

// runPricingSync checks the gate before fetching fresh prices.
func (mc *ModelCatalog) runPricingSync(ctx context.Context, attempt datasheet.SyncAttempt, mode datasheet.SyncMode, committed func()) (feedSyncResult, error) {
	if !mc.syncGateOpen(ctx) {
		return feedSyncResult{}, nil
	}
	updated, err := attempt.SyncPricing(ctx, mode, committed)
	if updated && err != nil {
		mc.schedulePricingReload()
	}
	return feedSyncResult{attempted: true, updated: updated}, err
}

// runParamsSync serializes the DB snapshot, upsert and cache publication across
// gateways. After waiting for the lock, check that this node still owns the sync.
func (mc *ModelCatalog) runParamsSync(ctx context.Context, attempt datasheet.SyncAttempt, mode datasheet.SyncMode, committed func()) (feedSyncResult, error) {
	if !mc.syncGateOpen(ctx) {
		mc.logger.Debug("model parameters sync cancelled by custom gate")
		return feedSyncResult{}, nil
	}
	if mc.configStore != nil {
		heldCtx, release, err := mc.distributedLockManager.AcquireWithRetry(ctx, "model_catalog_params_sync", 10)
		if err != nil {
			return feedSyncResult{}, fmt.Errorf("failed to acquire model parameters sync lock: %w", err)
		}
		defer release()
		if !mc.syncGateOpen(heldCtx) {
			return feedSyncResult{}, nil
		}
		ctx = heldCtx
	}
	updated, err := attempt.SyncModelParameters(ctx, mode, committed)
	return feedSyncResult{attempted: true, updated: updated}, err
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
	mc.pricingReloadCtx, mc.cancelPricingReload = context.WithCancel(context.Background())
	return mc, nil
}
