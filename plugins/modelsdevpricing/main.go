// Package modelsdevpricing implements a background Bifrost plugin that creates
// datasheet entry overrides from https://models.dev/api.json for the models
// each configured provider can actually serve. Overrides replace the upstream
// base price and survive every datasheet sync; user edits on the same target
// are replaced on the next successful sync.
package modelsdevpricing

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
)

// PluginName is the identifier used in plugins[].name and the plugin status API.
const PluginName = "models-dev-pricing"

// Plugin owns the background sync loop. It implements no-op LLM hooks so core
// registers it and calls Cleanup on shutdown; a BasePlugin-only plugin would
// never be cleaned up and would leak its goroutine.
type Plugin struct {
	cfg         Config
	logger      schemas.Logger
	catalog     Catalog
	store       OverrideStore
	lockManager *configstore.DistributedLockManager
	fetch       func(context.Context, string) (modelsDevPayload, error)

	// trigger asks the background worker to sync now. Capacity 1 coalesces a
	// burst of model changes into one pending sync.
	trigger chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Init builds the plugin and starts its background sync. The config store and
// catalog are required: overrides are persisted through the catalog and read
// back from the store for change detection.
func Init(ctx context.Context, cfg *Config, logger schemas.Logger, catalog Catalog, store configstore.ConfigStore) (*Plugin, error) {
	if logger == nil {
		return nil, fmt.Errorf("models-dev-pricing: logger is required")
	}
	if catalog == nil {
		return nil, fmt.Errorf("models-dev-pricing: model catalog is required")
	}
	if store == nil {
		return nil, fmt.Errorf("models-dev-pricing: config store is required")
	}
	resolved := Config{}
	if cfg != nil {
		resolved = cfg.resolved()
	} else {
		resolved = Config{}.resolved()
	}

	pluginCtx, cancel := context.WithCancel(ctx)
	p := &Plugin{
		cfg:         resolved,
		logger:      logger,
		catalog:     catalog,
		store:       store,
		lockManager: configstore.NewDistributedLockManager(store, logger, configstore.WithDefaultTTL(5*time.Minute)),
		fetch:       fetchCatalog,
		trigger:     make(chan struct{}, 1),
		ctx:         pluginCtx,
		cancel:      cancel,
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.run(pluginCtx)
	}()
	return p, nil
}

// GetName implements schemas.BasePlugin.
func (p *Plugin) GetName() string { return PluginName }

// Trigger asks the background worker to sync as soon as the sync in flight, if
// any, finishes. It never blocks, so the request that added a key or refreshed
// the models returns without waiting for the models.dev fetch, and repeated
// calls before the worker picks the signal up collapse into one sync.
func (p *Plugin) Trigger() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// PreRequestHook is a no-op. It exists so core registers the plugin and calls
// Cleanup on shutdown; no per-request work happens here.
func (p *Plugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}

// PreLLMHook is a no-op, see PreRequestHook.
func (p *Plugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// PostLLMHook is a no-op, see PreRequestHook.
func (p *Plugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// Cleanup stops the background worker.
func (p *Plugin) Cleanup() error {
	p.cancel()
	p.wg.Wait()
	return nil
}
