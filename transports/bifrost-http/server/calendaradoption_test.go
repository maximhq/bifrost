package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
)

// calendarOwner is one kind of limit owner the calendar adoption test writes and reloads.
type calendarOwner struct {
	table  any
	create func(ctx context.Context, store configstore.ConfigStore, id string, rateLimitID *string) error
	reload func(ctx context.Context, server *BifrostHTTPServer, id string) error
	holds  func(budget *configstoreTables.TableBudget, id string)
}

// entityOwner is a calendarOwner for records of one entity type, whose limits name it by owner pair.
func entityOwner(entityType string) calendarOwner {
	return calendarOwner{
		table: &configstoreTables.TableEntity{},
		create: func(ctx context.Context, store configstore.ConfigStore, id string, rateLimitID *string) error {
			if err := store.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: entityType, ID: id, Name: id}); err != nil {
				return err
			}
			// The rate limit row exists already; the record claims it through the owner pair.
			return store.DB().Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *rateLimitID).
				UpdateColumns(map[string]any{"owner_type": entityType, "owner_id": id}).Error
		},
		reload: func(ctx context.Context, server *BifrostHTTPServer, id string) error {
			err := server.ReloadEntity(ctx, entityType, id)
			return err
		},
		holds: func(budget *configstoreTables.TableBudget, id string) {
			budget.OwnerType, budget.OwnerID = &entityType, &id
		},
	}
}

// TestOwnerReloadAdoptsCalendarBeforeItsLimitsArrive checks that a write switching an owner's
// calendar alignment on, a virtual key's tier included, has its limits' open windows moved before
// the refresh brings the limits in aligned: a subscriber that sees the aligned budget and rate limit
// ahead of governance already finds their windows on this week's boundary, so no sweep or charge
// in between reads them as overdue, and the usage is kept.
func TestOwnerReloadAdoptsCalendarBeforeItsLimitsArrive(t *testing.T) {
	handlers.SetLogger(noopTestLogger{})
	previousLogger := logger
	logger = noopTestLogger{}
	t.Cleanup(func() { logger = previousLogger })
	now := time.Now().UTC()
	// Weekly and just before Monday, so the window is still inside its rolling week on any day.
	weekStart := configstoreTables.GetCalendarPeriodStart("1w", now, configstoreTables.QuarterStartNotApplicable)
	opened := weekStart.Add(-min(time.Minute, weekStart.Add(7*24*time.Hour).Sub(now)/2)).Truncate(time.Second)
	week, limit := "1w", int64(100)

	owners := map[string]calendarOwner{
		"team":     entityOwner(configstoreTables.EntityTypeTeam),
		"customer": entityOwner(configstoreTables.EntityTypeCustomer),
		"virtual key": {
			table: &configstoreTables.TableVirtualKey{},
			create: func(ctx context.Context, store configstore.ConfigStore, id string, rateLimitID *string) error {
				return store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true), RateLimitID: rateLimitID})
			},
			reload: func(ctx context.Context, server *BifrostHTTPServer, id string) error {
				err := server.ReloadVirtualKey(ctx, id)
				return err
			},
			holds: func(budget *configstoreTables.TableBudget, id string) { budget.VirtualKeyID = &id },
		},
		"model config": {
			table: &configstoreTables.TableModelConfig{},
			create: func(ctx context.Context, store configstore.ConfigStore, id string, rateLimitID *string) error {
				return store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: id, ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal, RateLimitID: rateLimitID})
			},
			reload: func(ctx context.Context, server *BifrostHTTPServer, id string) error {
				err := server.ReloadModelConfig(ctx, id)
				return err
			},
			holds: func(budget *configstoreTables.TableBudget, id string) { budget.ModelConfigID = &id },
		},
		// A virtual key's tier is a key-scoped model config, here under the key's own ID, holding the
		// limits with its own flag; the key's reload brings it in.
		"virtual key tier": {
			table: &configstoreTables.TableModelConfig{},
			create: func(ctx context.Context, store configstore.ConfigStore, id string, rateLimitID *string) error {
				if err := store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}); err != nil {
					return err
				}
				return store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: id, ModelName: configstoreTables.ModelConfigAllModels, Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &id, RateLimitID: rateLimitID})
			},
			reload: func(ctx context.Context, server *BifrostHTTPServer, id string) error {
				err := server.ReloadVirtualKey(ctx, id)
				return err
			},
			holds: func(budget *configstoreTables.TableBudget, id string) { budget.ModelConfigID = &id },
		},
	}
	for name, o := range owners {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			config := libtest.WithSettings(t, libtest.Config(t, nil, nil), libtest.Settings{Client: &configstore.ClientConfig{}})
			// Registered before governance, so these run ahead of its own subscribers: what they
			// read is what a sweep or charge racing the refresh would read.
			var gs *governance.LocalGovernanceStore
			var budgetSeen, rateLimitSeen atomic.Pointer[time.Time]
			t.Cleanup(config.LiveStore.Collections.Budgets.Subscribe(func(ctx context.Context, changes []livestore.Change[registry.Budget]) {
				for _, c := range changes {
					if c.New != nil && c.New.IsCalendarAligned {
						if live := gs.LoadBudget(ctx, c.ID); live != nil {
							budgetSeen.Store(&live.LastReset)
						}
					}
				}
			}))
			t.Cleanup(config.LiveStore.Collections.RateLimits.Subscribe(func(ctx context.Context, changes []livestore.Change[registry.RateLimit]) {
				for _, c := range changes {
					if c.New != nil && c.New.IsCalendarAligned {
						if live := gs.LoadRateLimit(ctx, c.ID); live != nil {
							rateLimitSeen.Store(&live.TokenLastReset)
						}
					}
				}
			}))
			var err error
			gs, err = governance.NewLocalGovernanceStore(ctx, governance.NewMockLogger(), nil, config.LiveStore, nil)
			require.NoError(t, err)
			t.Cleanup(gs.Close)
			plugins := []schemas.BasePlugin{&reloadVirtualKeyPlugin{store: gs}}
			config.BasePlugins.Store(&plugins)
			server := &BifrostHTTPServer{Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline), Config: config}

			store := config.ConfigStore
			rateLimitID := "rate"
			require.NoError(t, store.CreateRateLimit(ctx, &configstoreTables.TableRateLimit{
				ID: rateLimitID, TokenMaxLimit: &limit, TokenResetDuration: &week, TokenCurrentUsage: 17, TokenLastReset: opened,
				RequestMaxLimit: &limit, RequestResetDuration: &week, RequestCurrentUsage: 19, RequestLastReset: opened, CreatedAt: opened,
			}))
			require.NoError(t, o.create(ctx, store, "owner", &rateLimitID))
			budget := &configstoreTables.TableBudget{ID: "budget", MaxLimit: 100, CurrentUsage: 7, ResetDuration: week, CreatedAt: opened, LastReset: opened}
			o.holds(budget, "owner")
			require.NoError(t, store.CreateBudget(ctx, budget))
			require.NoError(t, o.reload(ctx, server, "owner"))
			require.Nil(t, budgetSeen.Load(), "the owner is not aligned yet")

			require.NoError(t, store.DB().Model(o.table).Where("id = ?", "owner").UpdateColumn("calendar_aligned", true).Error)
			require.NoError(t, o.reload(ctx, server, "owner"))

			require.NotNil(t, budgetSeen.Load(), "the reload brought the budget in aligned")
			require.True(t, budgetSeen.Load().Equal(weekStart), "the budget's window was moved before it arrived aligned, not %s", budgetSeen.Load())
			require.NotNil(t, rateLimitSeen.Load(), "the reload brought the rate limit in aligned")
			require.True(t, rateLimitSeen.Load().Equal(weekStart), "the rate limit's window was moved before it arrived aligned, not %s", rateLimitSeen.Load())
			require.Empty(t, gs.ResetExpiredBudgetsInMemory(ctx, false, "budget"))
			require.Equal(t, 7.0, gs.LoadBudget(ctx, "budget").CurrentUsage)
			require.Equal(t, int64(17), gs.LoadRateLimit(ctx, rateLimitID).TokenCurrentUsage)
		})
	}
}
