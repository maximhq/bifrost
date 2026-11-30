package governance

import (
	"context"
	"sync"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// mockInMemoryStore is a test implementation of inMemoryProviders that serves
// provider configs from a static map. Used by tests that need alias resolution
// without a real config store.
type mockInMemoryStore struct {
	configuredProviders map[schemas.ModelProvider]configstore.ProviderConfig
}

func (m *mockInMemoryStore) GetConfiguredProvider(provider schemas.ModelProvider) (configstore.ProviderConfig, bool) {
	cfg, ok := m.configuredProviders[provider]
	return cfg, ok
}

// providerLookupCountingStore wraps mockInMemoryStore and counts GetConfiguredProvider calls,
// so tests can assert that alias resolution only looks up the provider config once per attempt.
type providerLookupCountingStore struct {
	mockInMemoryStore
	single int
}

func (s *providerLookupCountingStore) GetConfiguredProvider(provider schemas.ModelProvider) (configstore.ProviderConfig, bool) {
	s.single++
	return s.mockInMemoryStore.GetConfiguredProvider(provider)
}

// newGovernanceStore bridges main's 6-param NewLocalGovernanceStore signature to dev's 5-param
// version by creating an internal live store seeded from cfg. When cfg is nil but cs is non-nil
// the live store is seeded from cs.GetGovernanceConfig.
func newGovernanceStore(ctx context.Context, logger schemas.Logger, cs configstore.ConfigStore, cfg *configstore.GovernanceConfig, catalog *modelcatalog.ModelCatalog, _ any) (*LocalGovernanceStore, error) {
	live, err := livestore.New()
	if err != nil {
		return nil, err
	}
	if cfg == nil && cs != nil {
		cfg, err = cs.GetGovernanceConfig(ctx)
		if err != nil {
			return nil, err
		}
	}
	var recs []livestore.Record
	if cfg != nil {
		fileRecs := registry.FromConfig(registry.FileInput{Governance: cfg})
		recs = live.Collections.FileRecords(fileRecs)
	}
	if loadErr := live.LoadRecords(ctx, recs); loadErr != nil {
		return nil, loadErr
	}
	return NewLocalGovernanceStore(ctx, logger, cs, live, catalog)
}

// loadVirtualKeyByValue finds a seeded virtual key by its API key value using the live store index.
func loadVirtualKeyByValue(store *LocalGovernanceStore, ctx context.Context, value string) (*configstoreTables.TableVirtualKey, bool) {
	k, ok := store.live.Collections.VirtualKeys.GetBy(registry.VirtualKeyByValue, value)
	if !ok {
		return nil, false
	}
	return store.virtualKeyView(ctx, k), true
}

// budgetResetGen returns the LimitState.ResetGen for a budget (0 if no state has been seeded).
func budgetResetGen(store *LocalGovernanceStore, id string) uint64 {
	st, _ := store.BudgetState(id)
	return st.ResetGen
}

// rateLimitResetGen returns the LimitState.ResetGen for a rate limit (0 if no state has been seeded).
func rateLimitResetGen(store *LocalGovernanceStore, id string) uint64 {
	st, _ := store.RateLimitState(id)
	return st.ResetGen
}

// patchCached is a CAS-with-transform helper for sync.Map: if the current value at key matches
// expected (pointer equality), it applies fn to the current value and stores the result.
// This simulates what budget resets do: they read the team, another goroutine edits it, and the
// reset only applies its own change if the team hasn't been replaced in the interim.
func patchCached(m *sync.Map, key string, expected any, fn func(cur *configstoreTables.TableTeam) *configstoreTables.TableTeam) {
	cur, ok := m.Load(key)
	if !ok || cur != expected {
		return
	}
	team := cur.(*configstoreTables.TableTeam)
	m.CompareAndSwap(key, expected, fn(team))
}
