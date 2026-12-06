package rules

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
)

// MockLogger is a no-op logger that records what it was asked to log.
type MockLogger struct {
	mu       sync.Mutex
	logs     []string
	errors   []string
	debugs   []string
	infos    []string
	warnings []string
}

func NewMockLogger() *MockLogger {
	return &MockLogger{
		logs:     make([]string, 0),
		errors:   make([]string, 0),
		debugs:   make([]string, 0),
		infos:    make([]string, 0),
		warnings: make([]string, 0),
	}
}

func (ml *MockLogger) SetLevel(level schemas.LogLevel) {}

func (ml *MockLogger) SetOutputType(outputType schemas.LoggerOutputType) {}

func (ml *MockLogger) Error(format string, args ...interface{}) {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.errors = append(ml.errors, format)
}

func (ml *MockLogger) Warn(format string, args ...interface{}) {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.warnings = append(ml.warnings, format)
}

func (ml *MockLogger) Info(format string, args ...interface{}) {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.infos = append(ml.infos, format)
}

func (ml *MockLogger) Debug(format string, args ...interface{}) {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.debugs = append(ml.debugs, format)
}

func (ml *MockLogger) Fatal(format string, args ...interface{}) {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.errors = append(ml.errors, format)
}

func (ml *MockLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	ml.mu.Lock()
	defer ml.mu.Unlock()
	ml.logs = append(ml.logs, msg)
	return schemas.NoopLogEvent
}

// MockGovernanceStore serves canned virtual keys and usage status in place of the real
// governance store.
type MockGovernanceStore struct {
	VirtualKeys map[string]*configstoreTables.TableVirtualKey
	// Status is returned for every provider/model pair. A nil Status stands for a request
	// with no budgets or rate limits configured.
	Status *governance.BudgetAndRateLimitStatus
}

func NewMockGovernanceStore() *MockGovernanceStore {
	return &MockGovernanceStore{VirtualKeys: map[string]*configstoreTables.TableVirtualKey{}}
}

func (m *MockGovernanceStore) GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *governance.BudgetAndRateLimitStatus {
	return m.Status
}

// TestStores holds model routers for tests the way a gateway does: rows in a SQLite config store,
// brought into a live store by a refresh after each write. Close releases it.
type TestStores struct {
	live        *livestore.Store
	configStore configstore.ConfigStore
}

// NewTestStores opens a SQLite config store in dir and loads a live store from it, with no
// router at first.
func NewTestStores(ctx context.Context, dir string, logger schemas.Logger) (*TestStores, error) {
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, logger)
	if err != nil {
		return nil, err
	}
	if err := cs.UpdateClientConfig(ctx, &configstore.ClientConfig{RoutingChainMaxDepth: DefaultChainMaxDepth}); err != nil {
		cs.Close(ctx)
		return nil, err
	}
	live, err := livestore.New()
	if err != nil {
		cs.Close(ctx)
		return nil, err
	}
	if err := live.LoadAll(ctx, cs.DB()); err != nil {
		live.Close()
		cs.Close(ctx)
		return nil, err
	}
	return &TestStores{live: live, configStore: cs}, nil
}

// SetChainMaxDepth writes the client settings' routing chain max depth and refreshes them, as a
// settings save does, so the next routing walk reads it.
func (r *TestStores) SetChainMaxDepth(ctx context.Context, depth int) error {
	if err := r.configStore.UpdateClientConfig(ctx, &configstore.ClientConfig{RoutingChainMaxDepth: depth}); err != nil {
		return err
	}
	return r.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindClientSettings, ID: livestore.SettingsID}})
}

// SaveModelRouter saves router, its targets, its fallbacks and its routing through the config
// store, creating it or replacing what was saved, and refreshes it, as a save does. A router saved without routing
// keeps the routing it had, or the default a new router gets.
func (r *TestStores) SaveModelRouter(ctx context.Context, router *configstore.ModelRouter) error {
	saved := *router
	_, err := r.configStore.GetModelRouter(ctx, router.ID)
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		err = r.configStore.CreateModelRouter(ctx, &saved)
	case err == nil:
		err = r.configStore.UpdateModelRouter(ctx, &saved)
		if err == nil && router.Routing != nil {
			err = r.configStore.SetModelRouterRouting(ctx, router.ID, *router.Routing)
		}
	}
	if err != nil {
		return err
	}
	if err := r.configStore.SetModelRouterTargets(ctx, router.ID, router.Targets); err != nil {
		return err
	}
	if err := r.configStore.SetModelRouterFallbacks(ctx, router.ID, router.Fallbacks); err != nil {
		return err
	}
	return r.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindModelRouter, ID: router.ID}})
}

// SaveModelRouterTargets replaces a saved router's targets and refreshes it, as saving its targets
// does.
func (r *TestStores) SaveModelRouterTargets(ctx context.Context, id string, targets []configstoreTables.TableModelRouterTarget) error {
	if err := r.configStore.SetModelRouterTargets(ctx, id, targets); err != nil {
		return err
	}
	return r.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindModelRouter, ID: id}})
}

// ConfigStore returns the config store the model routers are saved in.
func (r *TestStores) ConfigStore() configstore.ConfigStore {
	return r.configStore
}

// Live returns the live store the model routers are served from.
func (r *TestStores) Live() *livestore.Store {
	return r.live
}

// Close releases the live store and the config store.
func (r *TestStores) Close() {
	r.live.Close()
	r.configStore.Close(context.Background())
}
