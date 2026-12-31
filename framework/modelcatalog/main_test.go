package modelcatalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet/datasheettest"
	"github.com/maximhq/bifrost/framework/modelcatalog/keyconfig"
	"github.com/maximhq/bifrost/framework/modelcatalog/live"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPricingSyncDisabled(t *testing.T) {
	ctx := t.Context()
	logger := bifrost.NewNoOpLogger()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })

	var pricing, params, library atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pricing":
			pricing.Add(1)
			_, _ = w.Write([]byte(`{"gpt-4o":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025}}`))
		case "/params":
			params.Add(1)
			_, _ = w.Write([]byte(`{"gpt-4o":{"provider":"openai","mode":"chat","model_parameters":[{"id":"temperature"}]}}`))
		case "/library":
			library.Add(1)
			_, _ = w.Write([]byte(`{"servers":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &Config{
		PricingURL: new(srv.URL + "/pricing"), ModelParametersURL: new(srv.URL + "/params"),
		MCPLibraryURL: new(srv.URL + "/library"), MCPLibrarySyncInterval: new(int64(0)),
		PricingSyncInterval: new(int64(0)),
	}
	start := func(store configstore.ConfigStore) *ModelCatalog {
		t.Helper()
		live := livestoretest.New(t)
		if store != nil {
			require.NoError(t, live.LoadAll(ctx, store.DB()))
		}
		mc, err := Init(ctx, cfg, store, live, logger)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mc.Cleanup() })
		return mc
	}
	checkFetches := func(want int32) {
		t.Helper()
		require.Equal(t, want, pricing.Load(), "pricing fetches")
		require.Equal(t, want, params.Load(), "model parameter fetches")
	}

	// An empty store starts without a download. A manual sync seeds both tables.
	mc := start(cs)
	checkFetches(0)
	require.Nil(t, mc.syncTicker)
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())
	require.NoError(t, mc.ForceReloadPricing(ctx))
	checkFetches(1)
	require.NoError(t, mc.Cleanup())

	// A restart serves the saved rows without launching either background fetch.
	mc = start(cs)
	require.Nil(t, mc.syncTicker)
	mc.wg.Wait()
	require.True(t, mc.hasPricingData())
	require.Contains(t, mc.GetSupportedParameters("gpt-4o"), "temperature")
	checkFetches(1)

	// An unrelated settings change can enable the shared worker for MCP alone.
	cfg.MCPLibrarySyncInterval = new(int64(3600))
	require.NoError(t, mc.UpdateSyncConfig(ctx, cfg))
	require.NotNil(t, mc.syncTicker)
	require.NoError(t, mc.ForceReloadPricing(ctx))
	checkFetches(2)
	mc.datasheet.MarkSynced(time.Time{})
	mc.syncTick(ctx)
	require.EqualValues(t, 1, library.Load())
	checkFetches(2)
	require.NoError(t, mc.Cleanup())

	// Without a database the opt-out also covers the direct in-memory fetches.
	mc = start(nil)
	checkFetches(2)
	require.Nil(t, mc.syncTicker)
	for _, seconds := range []int64{-1, MinimumPricingSyncIntervalSec - 1} {
		cfg.PricingSyncInterval = &seconds
		require.ErrorContains(t, mc.UpdateSyncConfig(ctx, cfg), "pricing_sync_interval")
		require.Zero(t, mc.datasheet.SyncInterval())
		require.Nil(t, mc.syncTicker)
		checkFetches(2)
	}
	cfg.PricingSyncInterval = nil
	require.NoError(t, mc.UpdateSyncConfig(ctx, cfg))
	require.Equal(t, DefaultSyncInterval, mc.datasheet.SyncInterval())
	require.NotNil(t, mc.syncTicker)
	checkFetches(3)
	cfg.PricingSyncInterval = new(int64(1 << 55)) // Converts to a zero duration if unchecked.
	require.Error(t, mc.UpdateSyncConfig(ctx, cfg))
	require.Equal(t, DefaultSyncInterval, mc.datasheet.SyncInterval())
	require.NotNil(t, mc.syncTicker)
	cfg.PricingSyncInterval = new(int64(0))
	require.NoError(t, mc.UpdateSyncConfig(ctx, cfg))
	require.Nil(t, mc.syncTicker)
	checkFetches(3)
}

func TestPricingSyncIntervalBounds(t *testing.T) {
	for _, seconds := range []int64{-1, 1, MinimumPricingSyncIntervalSec - 1, MaximumPricingSyncIntervalSec + 1, 1 << 55} {
		cfg := &Config{
			PricingSyncInterval: &seconds,
			PricingURL:          new("file:///missing-pricing"), ModelParametersURL: new("file:///missing-parameters"),
		}
		mc, err := Init(t.Context(), cfg, nil, livestoretest.New(t), bifrost.NewNoOpLogger())
		if mc != nil {
			t.Cleanup(func() { _ = mc.Cleanup() })
		}
		require.ErrorContains(t, err, "pricing_sync_interval", "seconds=%d", seconds)
	}
	for _, seconds := range []int64{0, MinimumPricingSyncIntervalSec, MaximumPricingSyncIntervalSec} {
		interval, err := resolvePricingSyncInterval(&Config{PricingSyncInterval: &seconds})
		require.NoError(t, err)
		require.Equal(t, time.Duration(seconds)*time.Second, interval)
	}
	for _, cfg := range []*Config{nil, {}} {
		interval, err := resolvePricingSyncInterval(cfg)
		require.NoError(t, err)
		require.Equal(t, DefaultSyncInterval, interval)
	}
}

func TestStartupSyncTracksOnlyCompleteUpdates(t *testing.T) {
	dir := t.TempDir()
	pricing := filepath.Join(dir, "pricing.json")
	require.NoError(t, os.WriteFile(pricing, []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025}}`), 0o600))
	params := filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(params, []byte("{}"), 0o600))

	cfg := &Config{PricingURL: new("file://" + pricing), ModelParametersURL: new("file://" + params)}
	memory, err := Init(t.Context(), cfg, nil, livestoretest.New(t), bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = memory.Cleanup() })
	require.True(t, memory.hasPricingData())
	require.True(t, memory.datasheet.LastSyncedAt().IsZero())
	require.False(t, memory.datasheet.SyncDue(time.Now()))
	require.NoError(t, memory.Cleanup())

	cs, err := configstore.NewConfigStore(t.Context(), &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })

	mc := initDatasheetOverrideCatalog(t, cs, dir)
	require.True(t, mc.hasPricingData())
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())
	require.False(t, mc.datasheet.SyncDue(time.Now()))
	var notifications atomic.Int32
	hook := func(context.Context) { notifications.Add(1) }
	mc.SetAfterSyncHook(hook)
	mc.SetAfterSyncHook(hook)
	require.EqualValues(t, 1, notifications.Load(), "deliver a pricing-only startup write once to the late hook")
	require.NoError(t, mc.Cleanup())

	// On restart the stored prices refresh in the background while the
	// first parameters download blocks startup.
	require.NoError(t, os.WriteFile(params, []byte(`{"gpt-4o":{"max_output_tokens":16384}}`), 0o600))
	mc = initDatasheetOverrideCatalog(t, cs, dir)
	mc.SetAfterSyncHook(hook)
	require.Eventually(t, func() bool { return !mc.datasheet.LastSyncedAt().IsZero() }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return notifications.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, mc.Cleanup())

	require.NoError(t, os.WriteFile(pricing, []byte("{}"), 0o600))
	mc = initDatasheetOverrideCatalog(t, cs, dir)
	mc.SetAfterSyncHook(hook)
	require.Eventually(t, func() bool { return notifications.Load() == 3 }, 5*time.Second, 10*time.Millisecond, "parameters alone notify peers")
	require.NoError(t, mc.Cleanup())

	require.NoError(t, os.WriteFile(params, []byte("{}"), 0o600))
	mc = initDatasheetOverrideCatalog(t, cs, dir)
	mc.SetAfterSyncHook(hook)
	require.Eventually(t, func() bool { return !mc.datasheet.SyncDue(time.Now()) }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, mc.Cleanup())
	require.EqualValues(t, 3, notifications.Load(), "keeping both stored feeds needs no broadcast")
}

// pausedPricingStore holds one database snapshot before the read returns.
type pausedPricingStore struct {
	configstore.ConfigStore
	pause   atomic.Bool
	read    chan context.Context
	release chan struct{}
}

func (s *pausedPricingStore) GetModelPrices(ctx context.Context) ([]tables.TableModelPricing, error) {
	rows, err := s.ConfigStore.GetModelPrices(ctx)
	if err == nil && s.pause.Swap(false) {
		s.read <- ctx
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return rows, err
}

func newPausedPricingCatalog(t *testing.T, cfg *Config) (*ModelCatalog, *pausedPricingStore) {
	t.Helper()
	logger := bifrost.NewNoOpLogger()
	cs, err := configstore.NewConfigStore(t.Context(), &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })
	store := &pausedPricingStore{ConfigStore: cs, read: make(chan context.Context, 1), release: make(chan struct{})}
	live := livestoretest.New(t)
	require.NoError(t, live.LoadAll(t.Context(), cs.DB()))
	mc, err := Init(t.Context(), cfg, store, live, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Cleanup() })
	t.Cleanup(func() { close(store.release) })
	store.pause.Store(true)
	return mc, store
}

func triggerPendingPricingReload(t *testing.T, mc *ModelCatalog) {
	t.Helper()
	mc.syncMu.RLock()
	timer := mc.pricingReloadTimer
	mc.syncMu.RUnlock()
	require.NotNil(t, timer)
	require.True(t, timer.Reset(0))
}

func TestCleanupCancelsActivePricingReload(t *testing.T) {
	cfg := &Config{PricingSyncInterval: new(int64(0)), MCPLibrarySyncInterval: new(int64(0))}
	mc, store := newPausedPricingCatalog(t, cfg)
	mc.schedulePricingReload()
	triggerPendingPricingReload(t, mc)
	var readCtx context.Context
	select {
	case readCtx = <-store.read:
	case <-time.After(5 * time.Second):
		t.Fatal("the timer did not start a pricing read")
	}
	require.NoError(t, mc.UpdateSyncConfig(t.Context(), cfg))
	require.NoError(t, readCtx.Err(), "replacing the download schedule must not cancel a local read")
	done := make(chan error, 1)
	go func() { done <- mc.Cleanup() }()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.ErrorIs(t, readCtx.Err(), context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not cancel the active pricing read")
	}
}

func TestCleanupCancelsQueuedPricingReload(t *testing.T) {
	cfg := &Config{PricingSyncInterval: new(int64(0)), MCPLibrarySyncInterval: new(int64(0))}
	mc, store := newPausedPricingCatalog(t, cfg)
	// Hold an independent snapshot until after the background retry exits.
	ctx, cancel := context.WithCancel(t.Context())
	held := make(chan error, 1)
	go func() { held <- mc.ReloadPricing(ctx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-held, context.Canceled)
	}()
	select {
	case <-store.read:
	case <-time.After(5 * time.Second):
		t.Fatal("the independent read did not take its snapshot")
	}
	mc.schedulePricingReload()
	triggerPendingPricingReload(t, mc)
	require.Eventually(t, func() bool {
		mc.syncMu.RLock()
		defer mc.syncMu.RUnlock()
		return mc.pricingReloadTimer == nil
	}, 5*time.Second, time.Millisecond, "timer callback did not claim the pending read")
	done := make(chan error, 1)
	go func() { done <- mc.Cleanup() }()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.NoError(t, ctx.Err())
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup waited for an unrelated pricing read")
	}
}

func TestPendingReloadCannotOverwriteForcedPrices(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
	}, bifrost.NewNoOpLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })
	store := &pausedPricingStore{ConfigStore: cs, read: make(chan context.Context, 1), release: make(chan struct{})}
	price := filepath.Join(dir, "pricing.json")
	require.NoError(t, os.WriteFile(price, []byte(`{"old":{"provider":"openai","mode":"chat","input_cost_per_token":0.01}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"old":{"max_output_tokens":100}}`), 0o600))
	mc := initDatasheetOverrideCatalog(t, store, dir)
	store.pause.Store(true)
	mc.schedulePricingReload()
	ticked := make(chan struct{})
	go func() { mc.syncTick(ctx); close(ticked) }()
	select {
	case <-store.read:
	case <-ctx.Done():
		t.Fatal("pending read did not take its snapshot")
	}
	require.NoError(t, os.WriteFile(price, []byte(`{"fresh":{"provider":"openai","mode":"chat","input_cost_per_token":0.02}}`), 0o600))
	forced := make(chan error, 1)
	go func() { forced <- mc.ForceReloadPricing(ctx) }()
	require.Eventually(t, func() bool {
		rows, err := cs.GetModelPrices(ctx)
		return err == nil && len(rows) == 2
	}, 5*time.Second, 10*time.Millisecond, "the newer prices must commit while the old snapshot is paused")
	select {
	case err := <-forced:
		close(store.release)
		<-ticked
		t.Fatalf("force sync published ahead of the paused read: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(store.release)
	<-ticked
	require.NoError(t, <-forced)
	require.NotNil(t, mc.GetPricingEntryForModel("fresh", "openai"))
}

type failingPricingReloadStore struct {
	configstore.ConfigStore
	fail   atomic.Bool
	reads  atomic.Int32
	writes atomic.Int32
}

func (s *failingPricingReloadStore) UpsertModelPricesBatch(ctx context.Context, rows []tables.TableModelPricing, tx ...*gorm.DB) error {
	s.writes.Add(1)
	return s.ConfigStore.UpsertModelPricesBatch(ctx, rows, tx...)
}

func (s *failingPricingReloadStore) GetModelPrices(ctx context.Context) ([]tables.TableModelPricing, error) {
	// Always allow startup to read the existing prices before the first fetch.
	if s.reads.Add(1) > 1 && s.fail.Load() {
		return nil, errors.New("pricing read unavailable")
	}
	return s.ConfigStore.GetModelPrices(ctx)
}

func TestManualPricingReloadRetriesAfterCommit(t *testing.T) {
	for _, retry := range []string{"timer", "tick", "force"} {
		t.Run(retry, func(t *testing.T) {
			ctx := t.Context()
			logger := bifrost.NewNoOpLogger()
			cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
				Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
				Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
			}, logger)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cs.Close(context.Background()) })
			store := &failingPricingReloadStore{ConfigStore: cs}
			var fetches, hooks atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fetches.Add(1) > 2 {
					_, _ = w.Write([]byte(`{}`))
				} else if r.URL.Path == "/pricing" {
					_, _ = w.Write([]byte(`{"committed-model":{"provider":"openai","mode":"completion","input_cost_per_token":0.0000025}}`))
				} else {
					_, _ = w.Write([]byte(`{"committed-model":{"provider":"openai","mode":"chat","max_output_tokens":16384}}`))
				}
			}))
			t.Cleanup(srv.Close)
			live := livestoretest.New(t)
			require.NoError(t, live.LoadAll(ctx, cs.DB()))
			mc, err := Init(ctx, &Config{
				PricingURL: new(srv.URL + "/pricing"), ModelParametersURL: new(srv.URL + "/params"),
				PricingSyncInterval: new(int64(0)), MCPLibrarySyncInterval: new(int64(0)),
			}, store, live, logger)
			require.NoError(t, err)
			t.Cleanup(func() { _ = mc.Cleanup() })
			require.Nil(t, mc.syncTicker)
			mc.SetAfterSyncHook(func(context.Context) { hooks.Add(1) })
			store.fail.Store(true)
			var partial *PartialSyncError
			require.ErrorAs(t, mc.ForceReloadPricingWithCommit(ctx, func(bool, bool) {}), &partial)
			require.True(t, partial.ReloadFailed)
			require.Nil(t, mc.GetPricingEntryForModel("committed-model", "openai"))
			require.True(t, mc.IsRequestTypeSupported("committed-model", schemas.OpenAI, schemas.ChatCompletionRequest))
			require.False(t, mc.IsRequestTypeSupported("committed-model", schemas.OpenAI, schemas.TextCompletionRequest))
			require.EqualValues(t, 2, fetches.Load())

			before := store.reads.Load()
			store.fail.Store(false)
			switch retry {
			case "timer":
				// Advance just the pending read. Both feed schedulers are off.
				triggerPendingPricingReload(t, mc)
				require.Eventually(t, func() bool {
					return mc.GetPricingEntryForModel("committed-model", "openai") != nil
				}, 5*time.Second, 10*time.Millisecond)
				require.EqualValues(t, 2, fetches.Load())
			case "tick":
				mc.SetShouldSyncGate(func(context.Context) bool { return false })
				mc.syncTick(ctx)
				require.EqualValues(t, 2, fetches.Load())
			case "force":
				// Both feeds are now empty. Report the failed downloads even
				// though the previous write can be applied from the database.
				require.ErrorContains(t, mc.ForceReloadPricing(ctx), "no records")
				require.EqualValues(t, 4, fetches.Load())
			}
			require.NotNil(t, mc.GetPricingEntryForModel("committed-model", "openai"))
			require.True(t, mc.IsRequestTypeSupported("committed-model", schemas.OpenAI, schemas.TextCompletionRequest))
			mc.syncTick(ctx)
			require.Equal(t, before+1, store.reads.Load())
			require.EqualValues(t, 1, store.writes.Load())
			require.EqualValues(t, 1, hooks.Load())
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
		})
	}
}

func TestAutomaticPricingReloadRetriesAfterCommit(t *testing.T) {
	for _, startup := range []bool{false, true} {
		name := "periodic"
		if startup {
			name = "background startup"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writePrice := func(model string) {
				t.Helper()
				row := `{"` + model + `":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025}}`
				require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(row), 0o600))
			}
			writePrice("old-model")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"old-model":{"max_output_tokens":16384}}`), 0o600))
			cs, err := configstore.NewConfigStore(t.Context(), &configstore.Config{
				Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
				Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
			}, bifrost.NewNoOpLogger())
			require.NoError(t, err)
			t.Cleanup(func() { _ = cs.Close(context.Background()) })
			store := &failingPricingReloadStore{ConfigStore: cs}
			mc := initDatasheetOverrideCatalog(t, store, dir)
			writePrice("committed-model")
			if startup {
				require.NoError(t, mc.Cleanup())
				store = &failingPricingReloadStore{ConfigStore: cs}
				store.fail.Store(true)
				mc = initDatasheetOverrideCatalog(t, store, dir)
				require.Eventually(t, func() bool { return !mc.datasheet.SyncDue(time.Now()) }, 10*time.Second, 10*time.Millisecond)
			} else {
				store.fail.Store(true)
				mc.datasheet.MarkSynced(time.Time{})
				mc.syncTick(t.Context())
			}
			require.NotNil(t, mc.GetPricingEntryForModel("old-model", "openai"))
			require.Nil(t, mc.GetPricingEntryForModel("committed-model", "openai"))
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())

			// Retry only the local read, even if it takes more than one tick.
			writePrice("later-model")
			var hooks atomic.Int32
			mc.SetAfterSyncHook(func(context.Context) { hooks.Add(1) })
			require.Eventually(t, func() bool { return hooks.Load() == 1 }, time.Second, 10*time.Millisecond, "the startup commit reaches the late hook even if its reload failed")
			hooks.Store(0)
			before := store.reads.Load()
			mc.syncTick(t.Context())
			require.Equal(t, before+1, store.reads.Load())
			store.fail.Store(false)
			mc.syncTick(t.Context())
			require.NotNil(t, mc.GetPricingEntryForModel("committed-model", "openai"))
			require.Nil(t, mc.GetPricingEntryForModel("later-model", "openai"))
			mc.syncTick(t.Context())
			require.Equal(t, before+2, store.reads.Load(), "stop retrying once the committed rows are visible")
			require.Zero(t, hooks.Load())
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
		})
	}
}

// newSyncTestCatalog builds a catalog whose pricing and model-parameters URLs
// point at local files, with no config store. A lock manager without a store
// grants every lock, so syncTick runs without a database.
func newSyncTestCatalog(t *testing.T, gateOpen bool) (*ModelCatalog, *int) {
	t.Helper()
	dir := t.TempDir()
	pricingPath := filepath.Join(dir, "pricing.json")
	paramsPath := filepath.Join(dir, "params.json")
	require.NoError(t, os.WriteFile(pricingPath, []byte(`{"gpt-4o":{"provider":"openai","mode":"chat","input_cost_per_token":0.0000025,"output_cost_per_token":0.00001}}`), 0o600))
	require.NoError(t, os.WriteFile(paramsPath, []byte(`{"gpt-4o":{"supports_reasoning":false}}`), 0o600))

	logger := bifrost.NewNoOpLogger()
	ds := datasheetForTest(t, nil, logger, datasheet.Config{
		URL:                "file://" + pricingPath,
		ModelParametersURL: "file://" + paramsPath,
		SyncInterval:       time.Hour,
	})
	mc := catalogWithDatasheetForTest(t, ds)
	mc.logger = logger
	mc.distributedLockManager = configstore.NewDistributedLockManager(nil, logger)

	hookCalls := 0
	mc.SetShouldSyncGate(func(context.Context) bool { return gateOpen })
	mc.SetAfterSyncHook(func(context.Context) { hookCalls++ })
	return mc, &hookCalls
}

type pausedModelParamsStore struct {
	configstore.ConfigStore
	paused  chan struct{}
	release chan struct{}
	once    sync.Once
}

type observedLockStore struct {
	configstore.ConfigStore
	tried chan bool
	once  sync.Once
}

// TryAcquireLock records when the second gateway attempts to enter the shared critical section.
func (s *observedLockStore) TryAcquireLock(ctx context.Context, lock *tables.TableDistributedLock) (bool, error) {
	acquired, err := s.ConfigStore.TryAcquireLock(ctx, lock)
	s.once.Do(func() { s.tried <- acquired })
	return acquired, err
}

// GetModelParameters pauses after taking a database snapshot to expose overlapping syncs.
func (s *pausedModelParamsStore) GetModelParameters(ctx context.Context) ([]tables.TableModelParameters, error) {
	rows, err := s.ConfigStore.GetModelParameters(ctx)
	if err != nil {
		return nil, err
	}
	s.once.Do(func() { close(s.paused) })
	select {
	case <-s.release:
		return rows, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestRunParamsSyncSerializesSharedDatabaseSnapshot verifies gateways cannot publish overlapping snapshots.
func TestRunParamsSyncSerializesSharedDatabaseSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	logger := bifrost.NewNoOpLogger()
	cfg := &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "shared.db")}}
	openStore := func() configstore.ConfigStore {
		cs, err := configstore.NewConfigStore(ctx, cfg, logger)
		require.NoError(t, err)
		t.Cleanup(func() { _ = cs.Close(context.Background()) })
		return cs
	}
	csA, csB := openStore(), openStore()
	paused := &pausedModelParamsStore{ConfigStore: csA, paused: make(chan struct{}), release: make(chan struct{})}

	newCatalog := func(cs configstore.ConfigStore, model string) (*ModelCatalog, *datasheet.Store) {
		path := filepath.Join(t.TempDir(), model+".json")
		require.NoError(t, os.WriteFile(path, []byte(`{"custom-anthropic/`+model+`":{"provider":"custom-anthropic","max_output_tokens":32000}}`), 0o600))
		ds := datasheetForTest(t, cs, logger, datasheet.Config{ModelParametersURL: "file://" + path})
		mc := catalogWithDatasheetForTest(t, ds)
		mc.configStore = cs
		mc.logger = logger
		mc.distributedLockManager = configstore.NewDistributedLockManager(cs, logger)
		return mc, ds
	}
	first, _ := newCatalog(paused, "first")
	second, secondDatasheet := newCatalog(csB, "second")
	secondLockStore := &observedLockStore{ConfigStore: csB, tried: make(chan bool, 1)}
	second.distributedLockManager = configstore.NewDistributedLockManager(secondLockStore, logger)
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := first.runParamsSync(ctx, first.datasheet.BeginSync(), datasheet.AutomaticSync, nil)
		firstDone <- err
	}()
	select {
	case <-paused.paused:
	case <-ctx.Done():
		t.Fatal("first gateway did not pause after reading its snapshot")
	}
	go func() {
		_, err := second.runParamsSync(ctx, second.datasheet.BeginSync(), datasheet.AutomaticSync, nil)
		secondDone <- err
	}()
	select {
	case acquired := <-secondLockStore.tried:
		if acquired {
			t.Fatal("second gateway acquired the shared lock while the first still held it")
		}
	case <-ctx.Done():
		t.Fatal("second gateway did not try to acquire the shared lock")
	}
	select {
	case err := <-secondDone:
		t.Fatalf("second gateway bypassed the shared lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(paused.release)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)

	for _, model := range []string{"first", "second"} {
		caps, err := secondDatasheet.LoadModelCapabilities(ctx, "custom-anthropic", model)
		require.NoError(t, err)
		if caps == nil || caps.MaxOutputTokens == nil || *caps.MaxOutputTokens != 32000 {
			t.Fatalf("last published snapshot lost %s: %+v", model, caps)
		}
	}
}

// In cluster mode the gate is "am I the leader". A pod whose gate rejects the
// sync wrote nothing, so it must not broadcast a reload: with every pod doing
// so, one hourly cycle cost N*(N-1) full catalog reads. It must not mark itself
// synced either, so a pod that becomes leader picks up the overdue sync on its
// next tick instead of waiting a full interval.
func TestSyncTickGateClosedSkipsHookAndMarkSynced(t *testing.T) {
	mc, hookCalls := newSyncTestCatalog(t, false)

	mc.syncTick(context.Background())

	require.Equal(t, 0, *hookCalls, "after-sync hook fired on a pod whose sync was gated off")
	require.True(t, mc.datasheet.LastSyncedAt().IsZero(), "gated-off pod marked itself synced")
}

// The leader path: a sync that ran broadcasts exactly once and marks the pod synced.
func TestSyncTickGateOpenFiresHookOnce(t *testing.T) {
	mc, hookCalls := newSyncTestCatalog(t, true)

	mc.syncTick(context.Background())

	require.Equal(t, 1, *hookCalls)
	require.False(t, mc.datasheet.LastSyncedAt().IsZero(), "leader did not mark itself synced")
}

func TestSyncTickPartialUpdateRespectsInterval(t *testing.T) {
	for _, empty := range []string{"pricing", "parameters"} {
		t.Run(empty+" empty", func(t *testing.T) {
			mc, hooks := newSyncTestCatalog(t, true)
			url := mc.datasheet.URL()
			if empty == "parameters" {
				url = mc.datasheet.ModelParametersURL()
			}
			require.NoError(t, os.WriteFile(strings.TrimPrefix(url, "file://"), []byte("{}"), 0o600))

			mc.syncTick(t.Context())
			require.Equal(t, 1, *hooks, "peers must reload the feed that wrote rows")
			mc.syncTick(t.Context())
			require.Equal(t, 1, *hooks, "the healthy feed must wait for the configured interval")
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
			require.False(t, mc.datasheet.SyncDue(time.Now().Add(5*time.Minute)))
			require.True(t, mc.datasheet.SyncDue(time.Now().Add(time.Hour)))
		})
	}
}

type failingFeedStore struct {
	configstore.ConfigStore
	pricingAttempts    atomic.Int32
	paramsAttempts     atomic.Int32
	failPricingAttempt int32
	failParamsAttempt  int32
}

func (s *failingFeedStore) UpsertModelPricesBatch(ctx context.Context, prices []tables.TableModelPricing, tx ...*gorm.DB) error {
	if s.pricingAttempts.Add(1) == s.failPricingAttempt {
		return errors.New("pricing batch write failed")
	}
	return s.ConfigStore.UpsertModelPricesBatch(ctx, prices, tx...)
}

func (s *failingFeedStore) UpsertModelParametersBatch(ctx context.Context, params []tables.TableModelParameters, tx ...*gorm.DB) error {
	if s.paramsAttempts.Add(1) == s.failParamsAttempt {
		return errors.New("parameters batch write failed")
	}
	return s.ConfigStore.UpsertModelParametersBatch(ctx, params, tx...)
}

func TestSyncTickRetriesOnlyFailedFeed(t *testing.T) {
	for _, feed := range []string{"pricing", "parameters"} {
		for _, source := range []string{"startup", "periodic", "settings"} {
			t.Run(source+"/"+feed, func(t *testing.T) {
				ctx := t.Context()
				dir := t.TempDir()
				cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
					Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
					Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
				}, bifrost.NewNoOpLogger())
				require.NoError(t, err)
				t.Cleanup(func() { _ = cs.Close(context.Background()) })
				require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"model":{"provider":"openai","mode":"chat","input_cost_per_token":0.00001}}`), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "params.json"), []byte(`{"model":{"max_output_tokens":16384}}`), 0o600))
				store := &failingFeedStore{ConfigStore: cs}
				if feed == "pricing" {
					store.failPricingAttempt = 1
				} else {
					store.failParamsAttempt = 1
				}
				if source == "startup" {
					require.NoError(t, initDatasheetOverrideCatalog(t, cs, dir).Cleanup())
				}
				cfg := &Config{
					PricingURL:             new("file://" + filepath.Join(dir, "pricing.json")),
					ModelParametersURL:     new("file://" + filepath.Join(dir, "params.json")),
					MCPLibrarySyncInterval: new(int64(0)),
					PricingSyncInterval:    new(int64(0)),
				}
				if source == "startup" {
					cfg.PricingSyncInterval = new(int64(86400))
				}
				live := livestoretest.New(t)
				require.NoError(t, live.LoadAll(ctx, store.DB()))
				mc, err := Init(ctx, cfg, store, live, bifrost.NewNoOpLogger())
				require.NoError(t, err)
				t.Cleanup(func() { _ = mc.Cleanup() })
				var hooks atomic.Int32
				mc.SetAfterSyncHook(func(context.Context) { hooks.Add(1) })
				switch source {
				case "periodic":
					mc.datasheet.UpdateSyncConfig(datasheet.Config{
						URL: *cfg.PricingURL, ModelParametersURL: *cfg.ModelParametersURL, SyncInterval: 24 * time.Hour,
					})
					mc.syncTick(ctx)
				case "settings":
					mc.datasheet.MarkSynced(time.Now())
					cfg.PricingSyncInterval = new(int64(86400))
					require.ErrorContains(t, mc.UpdateSyncConfig(ctx, cfg), "batch write failed")
				}
				require.Eventually(t, func() bool { return hooks.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
				require.EqualValues(t, 1, store.pricingAttempts.Load())
				require.EqualValues(t, 1, store.paramsAttempts.Load())
				mc.syncTick(ctx)
				require.EqualValues(t, 2, hooks.Load(), "the failed feed must retry on the next tick")
				mc.syncTick(ctx)
				require.EqualValues(t, 2, hooks.Load())
				if feed == "pricing" {
					require.EqualValues(t, 2, store.pricingAttempts.Load())
					require.EqualValues(t, 1, store.paramsAttempts.Load())
				} else {
					require.EqualValues(t, 1, store.pricingAttempts.Load())
					require.EqualValues(t, 2, store.paramsAttempts.Load())
				}
				require.False(t, mc.datasheet.SyncDue(time.Now().Add(5*time.Minute)))
			})
		}
	}
}

// Pause after the pricing write has committed and released its startup lock,
// before the catalog records the result of the two startup feeds.
type pausedStartupStore struct {
	*failingFeedStore
	paused  chan struct{}
	release chan struct{}
}

func (s *pausedStartupStore) ReleaseLock(ctx context.Context, key, holder string) (bool, error) {
	released, err := s.ConfigStore.ReleaseLock(ctx, key, holder)
	if key == "model_catalog_pricing_startup_sync" {
		close(s.paused)
		<-s.release
	}
	return released, err
}

func TestStartupSyncCannotDelayRetryAfterSettingsChange(t *testing.T) {
	for _, startup := range []string{"partial", "full"} {
		t.Run(startup, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
				Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
				Config: &configstore.SQLiteConfig{Path: filepath.Join(dir, "config.db")},
			}, bifrost.NewNoOpLogger())
			require.NoError(t, err)
			t.Cleanup(func() { _ = cs.Close(context.Background()) })

			// Seed only pricing so the next startup waits for parameters and
			// returns while the pricing refresh is still in the background.
			paramsPath := filepath.Join(dir, "params.json")
			price := []byte(`{"model":{"provider":"openai","mode":"chat","input_cost_per_token":0.00001}}`)
			params := []byte(`{"model":{"max_output_tokens":16384}}`)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "pricing.json"), price, 0o600))
			require.NoError(t, os.WriteFile(paramsPath, []byte("{}"), 0o600))
			require.NoError(t, initDatasheetOverrideCatalog(t, cs, dir).Cleanup())
			if startup == "full" {
				require.NoError(t, os.WriteFile(paramsPath, params, 0o600))
			}
			store := &pausedStartupStore{
				failingFeedStore: &failingFeedStore{ConfigStore: cs, failPricingAttempt: 2},
				paused:           make(chan struct{}),
				release:          make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(store.release) })
			defer release()
			mc := initDatasheetOverrideCatalog(t, store, dir)
			select {
			case <-store.paused:
			case <-time.After(5 * time.Second):
				t.Fatal("startup pricing write did not complete")
			}

			require.NoError(t, os.WriteFile(paramsPath, params, 0o600))
			next := filepath.Join(dir, "replacement.json")
			require.NoError(t, os.WriteFile(next, price, 0o600))
			err = mc.UpdateSyncConfig(ctx, &Config{
				PricingURL: new("file://" + next), ModelParametersURL: new("file://" + paramsPath),
				PricingSyncInterval: new(int64(3600)), MCPLibrarySyncInterval: new(int64(0)),
			})
			require.ErrorContains(t, err, "pricing batch write failed")
			require.True(t, mc.datasheet.SyncDue(time.Now()))
			var hooks atomic.Int32
			mc.SetAfterSyncHook(func(context.Context) { hooks.Add(1) })
			release()
			require.Eventually(t, func() bool { return hooks.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
			pricingDue, paramsDue := mc.datasheet.DueFeeds(time.Now())
			require.True(t, pricingDue, "the failed replacement must remain due")
			require.False(t, paramsDue)
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
			paramsWrites := store.paramsAttempts.Load()
			mc.syncTick(ctx)
			require.EqualValues(t, 3, store.pricingAttempts.Load())
			require.Equal(t, paramsWrites, store.paramsAttempts.Load())
			require.False(t, mc.datasheet.SyncDue(time.Now()))
		})
	}
}

func TestSyncTickOnlyNotifiesForFreshRows(t *testing.T) {
	mc, hooks := newSyncTestCatalog(t, true)
	// An empty parameter feed keeps the old rows without failing an automatic sync.
	require.NoError(t, os.WriteFile(strings.TrimPrefix(mc.datasheet.ModelParametersURL(), "file://"), []byte("{}"), 0o600))
	mc.syncTick(t.Context())
	require.Equal(t, 1, *hooks, "only pricing was updated")
	require.NotNil(t, mc.GetPricingEntryForModel("gpt-4o", "openai"))
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())

	require.NoError(t, os.WriteFile(strings.TrimPrefix(mc.datasheet.URL(), "file://"), []byte("{}"), 0o600))
	mc.datasheet.BeginSync().MarkAttempted(time.Now().Add(-time.Hour), true, true)
	mc.syncTick(t.Context())
	require.Equal(t, 1, *hooks, "neither feed provided an update")
	require.False(t, mc.datasheet.SyncDue(time.Now()))
	require.NotNil(t, mc.GetPricingEntryForModel("gpt-4o", "openai"))
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())
}

// Leadership can move after syncTick's pre-lock gate check, so one of the two
// runs may sync while the other is skipped. Peers must still reload what was
// written, but the node must not count the cycle as synced: a half-skipped
// cycle stays overdue and the next tick on the leader retries it.
func TestSyncTickGateFlipMidSyncFiresHookButDoesNotMarkSynced(t *testing.T) {
	mc, hookCalls := newSyncTestCatalog(t, true)
	// Call 1 is the pre-lock check; of the two in-run checks, which run on
	// separate goroutines, exactly one is allowed through.
	var gateCalls atomic.Int32
	mc.SetShouldSyncGate(func(context.Context) bool { return gateCalls.Add(1) <= 2 })

	mc.syncTick(context.Background())

	require.Equal(t, int32(3), gateCalls.Load())
	require.Equal(t, 1, *hookCalls, "peers must reload the half that was written")
	require.True(t, mc.datasheet.LastSyncedAt().IsZero(), "half-skipped cycle marked the node synced")

	mc.SetShouldSyncGate(func(context.Context) bool { return true })
	mc.syncTick(t.Context())
	require.Equal(t, 2, *hookCalls, "the new leader must retry the skipped feed immediately")
	require.False(t, mc.datasheet.LastSyncedAt().IsZero())
}

func TestForceReloadPricingGateClosedSkipsHook(t *testing.T) {
	mc, hookCalls := newSyncTestCatalog(t, false)

	require.Error(t, mc.ForceReloadPricing(context.Background()))

	require.Equal(t, 0, *hookCalls, "after-sync hook fired on a force reload whose sync was gated off")
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())
}

func TestForceReloadPricingRejectsReplacedSources(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			logger := bifrost.NewNoOpLogger()
			live := livestoretest.New(t)
			var cs configstore.ConfigStore
			if backend == "sqlite" {
				var err error
				cs, err = configstore.NewConfigStore(ctx, &configstore.Config{
					Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
					Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
				}, logger)
				require.NoError(t, err)
				t.Cleanup(func() { _ = cs.Close(context.Background()) })
				require.NoError(t, live.LoadAll(ctx, cs.DB()))
			}
			started := make(chan struct{}, 2)
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/old/") {
					started <- struct{}{}
					<-resume
				}
				if strings.HasSuffix(r.URL.Path, "/pricing") {
					_, _ = w.Write([]byte(`{"model":{"provider":"openai","mode":"chat","input_cost_per_token":0.00001}}`))
				} else {
					_, _ = w.Write([]byte(`{"model":{"model_parameters":[{"id":"temperature"}]}}`))
				}
			}))
			t.Cleanup(srv.Close)
			cfg := &Config{
				PricingURL: new(srv.URL + "/old/pricing"), ModelParametersURL: new(srv.URL + "/old/params"),
				PricingSyncInterval: new(int64(0)), MCPLibrarySyncInterval: new(int64(0)),
			}
			mc, err := Init(ctx, cfg, cs, live, logger)
			require.NoError(t, err)
			t.Cleanup(func() { _ = mc.Cleanup() })
			var commits, hooks atomic.Int32
			mc.SetAfterSyncHook(func(context.Context) { hooks.Add(1) })
			done := make(chan error, 1)
			go func() {
				done <- mc.ForceReloadPricingWithCommit(ctx, func(bool, bool) { commits.Add(1) })
			}()
			for range 2 {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("manual downloads did not start")
				}
			}
			cfg.PricingURL = new(srv.URL + "/new/pricing")
			cfg.ModelParametersURL = new(srv.URL + "/new/params")
			require.NoError(t, mc.UpdateSyncConfig(ctx, cfg))
			release()
			err = <-done
			require.Zero(t, commits.Load(), "replaced feeds must not commit")
			require.ErrorContains(t, err, "sync settings changed")
			require.Zero(t, hooks.Load())
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
			require.Nil(t, mc.GetPricingEntryForModel("model", "openai"))
			require.Empty(t, mc.GetSupportedParameters("model"))
			if cs != nil {
				prices, err := cs.GetModelPrices(ctx)
				require.NoError(t, err)
				require.Empty(t, prices)
				params, err := cs.GetModelParameters(ctx)
				require.NoError(t, err)
				require.Empty(t, params)
			}
			require.NoError(t, mc.ForceReloadPricing(ctx))
			require.NotNil(t, mc.GetPricingEntryForModel("model", "openai"))
			require.Contains(t, mc.GetSupportedParameters("model"), "temperature")
			require.EqualValues(t, 1, hooks.Load())
		})
	}
}

func TestForceReloadPricingReportsCommitsDuringParallelFetches(t *testing.T) {
	for _, first := range []string{"/pricing", "/params"} {
		t.Run(first[1:], func(t *testing.T) {
			ctx := t.Context()
			logger := bifrost.NewNoOpLogger()
			cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
				Enabled: true, Type: configstore.ConfigStoreTypeSQLite,
				Config: &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
			}, logger)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cs.Close(context.Background()) })

			// Neither response can finish until both downloads start. The slower
			// response also waits for the first write to reach the caller.
			bothStarted := make(chan struct{})
			firstReported := make(chan struct{})
			var requests atomic.Int32
			var timedOut atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 2 {
					close(bothStarted)
				}
				ready := bothStarted
				if r.URL.Path != first {
					ready = firstReported
				}
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					timedOut.Store(true)
				}
				if r.URL.Path == "/pricing" {
					_, _ = w.Write([]byte(`{"model":{"provider":"openai","mode":"chat","input_cost_per_token":0.00001}}`))
				} else {
					_, _ = w.Write([]byte(`{"model":{"max_output_tokens":16384}}`))
				}
			}))
			t.Cleanup(srv.Close)
			live := livestoretest.New(t)
			require.NoError(t, live.LoadAll(ctx, cs.DB()))
			mc, err := Init(ctx, &Config{
				PricingURL: new(srv.URL + "/pricing"), ModelParametersURL: new(srv.URL + "/params"),
				PricingSyncInterval: new(int64(0)), MCPLibrarySyncInterval: new(int64(0)),
			}, cs, live, logger)
			require.NoError(t, err)
			t.Cleanup(func() { _ = mc.Cleanup() })
			var commits [][2]bool
			err = mc.ForceReloadPricingWithCommit(ctx, func(pricing, params bool) {
				commits = append(commits, [2]bool{pricing, params})
				if len(commits) == 1 {
					close(firstReported)
				}
			})
			require.NoError(t, err)
			require.False(t, timedOut.Load(), "the second fetch and the first commit must not wait for each other")
			require.EqualValues(t, 2, requests.Load())
			require.Equal(t, [][2]bool{{first == "/pricing", first == "/params"}, {true, true}}, commits)
		})
	}
}

func TestForceReloadPricingRejectsEmptyFeeds(t *testing.T) {
	mc, hooks := newSyncTestCatalog(t, true)
	for _, url := range []string{mc.datasheet.URL(), mc.datasheet.ModelParametersURL()} {
		require.NoError(t, os.WriteFile(strings.TrimPrefix(url, "file://"), []byte("{}"), 0o600))
	}
	require.Error(t, mc.ForceReloadPricing(t.Context()))
	require.Zero(t, *hooks)
	require.True(t, mc.datasheet.LastSyncedAt().IsZero())
}

func TestForceReloadPricingPartialSuccessNotifiesPeers(t *testing.T) {
	for _, feed := range []string{"pricing", "parameters"} {
		t.Run(feed+" empty", func(t *testing.T) {
			mc, hooks := newSyncTestCatalog(t, true)
			url := mc.datasheet.URL()
			if feed == "parameters" {
				url = mc.datasheet.ModelParametersURL()
			}
			require.NoError(t, os.WriteFile(strings.TrimPrefix(url, "file://"), []byte("{}"), 0o600))
			var partial *PartialSyncError
			require.ErrorAs(t, mc.ForceReloadPricing(t.Context()), &partial)
			require.Equal(t, feed != "pricing", partial.PricingUpdated)
			require.Equal(t, feed != "parameters", partial.ModelParametersUpdated)
			require.False(t, partial.ReloadFailed)
			require.Equal(t, 1, *hooks)
			require.True(t, mc.datasheet.LastSyncedAt().IsZero())
			require.True(t, mc.datasheet.SyncDue(time.Now()), "a failed manual sync leaves the automatic schedule alone")
		})
	}
}

func TestForceReloadPricingGateOpenFiresHookOnce(t *testing.T) {
	mc, hookCalls := newSyncTestCatalog(t, true)

	require.NoError(t, mc.ForceReloadPricing(context.Background()))

	mc.syncTick(context.Background())
	require.Equal(t, 1, *hookCalls)
}

// stateStoresForTest returns a live-models store and a key config store over a new live store
// closed when the test ends.
func stateStoresForTest(t testing.TB) (*live.Store, *keyconfig.Store) {
	t.Helper()
	store, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	liveModels, err := live.New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	keyconf, err := keyconfig.New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	return liveModels, keyconf
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *ModelCatalog {
	t.Helper()
	catalog, err := NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *ModelCatalog {
	t.Helper()
	catalog, err := NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// TestCleanupIsSafeToCallTwice pins that a second Cleanup is a no-op: test
// helpers register Cleanup at test end while tests and Config.Close may call it
// on the same catalog first.
func TestCleanupIsSafeToCallTwice(t *testing.T) {
	catalog, err := NewTestCatalog(nil)
	require.NoError(t, err)
	catalog.schedulePricingReload()
	timer := catalog.pricingReloadTimer
	require.NotNil(t, timer)
	catalog.schedulePricingReload()
	require.Same(t, timer, catalog.pricingReloadTimer)
	require.NoError(t, catalog.Cleanup())
	require.False(t, timer.Stop(), "cleanup stops the pending read")
	catalog.schedulePricingReload()
	require.Nil(t, catalog.pricingReloadTimer, "a late failure cannot start a read after cleanup")
	require.NotPanics(t, func() { require.NoError(t, catalog.Cleanup()) })
}

// datasheetForTest returns a datasheet over a new live store closed when the test ends.
var datasheetForTest = datasheettest.New

// testDatasheet returns a test datasheet over a live store of its own, closed when the test ends.
func testDatasheet(t testing.TB, baseModelIndex map[string]string) *datasheet.Store {
	t.Helper()
	ds, err := datasheet.NewTestStore(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ds.Close)
	return ds
}
