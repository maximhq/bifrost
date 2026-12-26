package governance

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// convertedStore writes rows, converts the global model configs among them and returns a store that starts on the
// result.
func convertedStore(t *testing.T, rows ...any) (*LocalGovernanceStore, *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	configStore, err := newTestConfigStore(t)
	require.NoError(t, err)
	db := configStore.DB().Session(&gorm.Session{SkipHooks: true})
	for _, row := range rows {
		require.NoError(t, db.CreateInBatches(row, 200).Error)
	}
	require.NoError(t, configstore.ConvertV2Limits(ctx, configStore.DB(), NewMockLogger(), "test_convert_global", "global", ""))
	return storeOver(t, configStore), db
}

// storeOver returns a governance store that starts on what configStore holds.
func storeOver(t *testing.T, configStore configstore.ConfigStore) *LocalGovernanceStore {
	t.Helper()
	h, err := openLiveHarness(t, configStore, nil, nil)
	require.NoError(t, err)
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), h.configStore, h.live, nil)
	require.NoError(t, err)
	t.Cleanup(store.Close)
	return store
}

// TestConvertedLimitsAnswerAsTheirBudgetsAndRateLimitsDid converts budgets and rate limits of every period kind, age,
// last reset, usage and raised cap, and checks each window against the rows it came from: the next request gets the
// same decision and words, the window reads the usage and period the row would have at any later time, and what a
// reset sweep leaves answers the same again.
func TestConvertedLimitsAnswerAsTheirBudgetsAndRateLimitsDid(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	type conversionCase struct {
		id, period         string
		aligned, cost, use bool // cost is a budget, use a rate limit on tokens and requests
	}
	var cases []conversionCase
	var configs []configstoreTables.TableModelConfig
	var budgets []configstoreTables.TableBudget
	var rateLimits []configstoreTables.TableRateLimit
	for _, period := range []string{"1h", "7h", "1d", "7d", "1w", "1M", "1Q", "1Y", "never"} {
		for _, aligned := range []bool{false, true} {
			for _, age := range []time.Duration{10 * time.Minute, 40*24*time.Hour + 7*time.Hour, 500*24*time.Hour + 3*time.Hour} {
				created := now.Add(-age)
				length := configstoreTables.ResetLength(period)
				current := created
				if length > 0 {
					current = configstoreTables.RollingWindowStart(created, length, now)
				}
				if aligned && configstoreTables.IsCalendarAlignableDuration(period) {
					current = configstoreTables.GetCalendarPeriodStart(period, now, time.January)
				}
				lasts := []time.Time{created, current, current.Add(-time.Hour), now.Add(-time.Minute)}
				for l, last := range lasts {
					for spent := range 3 { // under the caps, on them, and over them within what a raised cap adds
						for mode, override := range []configstoreTables.BudgetOverrideMode{configstoreTables.BudgetOverrideModeNone, configstoreTables.BudgetOverrideModeForever, configstoreTables.BudgetOverrideModeCycles} {
							for _, sides := range []conversionCase{{cost: true}, {use: true}, {cost: true, use: true}} {
								if !sides.cost && mode > 0 {
									continue
								}
								id := fmt.Sprintf("%s-%t-%s-last%d-spent%d-raised%d-%t%t", period, aligned, age, l, spent, mode, sides.cost, sides.use)
								cases = append(cases, conversionCase{id: id, period: period, aligned: aligned, cost: sides.cost, use: sides.use})
								mc := configstoreTables.TableModelConfig{ID: id, Scope: "global", ModelName: id, CalendarAligned: aligned, CreatedAt: created, UpdatedAt: now}
								if sides.cost {
									b := configstoreTables.TableBudget{ID: id, ModelConfigID: &id, MaxLimit: 10, ResetDuration: period, CurrentUsage: []float64{4, 10, 12}[spent], CreatedAt: created, LastReset: last, UpdatedAt: now}
									if mode > 0 {
										b.OverrideMode, b.OverrideAmount = override, 5
									}
									if override == configstoreTables.BudgetOverrideModeCycles {
										b.OverrideCyclesRemaining, b.OverrideCyclesTotal, b.OverrideAnchorReset = 1, 2, &last
									}
									budgets = append(budgets, b)
								}
								if sides.use {
									tokensLast, requestsLast := last, last
									if sides.cost { // one of them can be over while another runs
										tokensLast, requestsLast = lasts[(l+1)%4], lasts[(l+2)%4]
									}
									rateLimits = append(rateLimits, configstoreTables.TableRateLimit{ID: id, CreatedAt: created, UpdatedAt: now,
										TokenMaxLimit: schemas.Ptr(int64(100)), TokenResetDuration: &period, TokenCurrentUsage: []int64{40, 100, 120}[spent], TokenLastReset: tokensLast,
										RequestMaxLimit: schemas.Ptr(int64(5)), RequestResetDuration: &period, RequestCurrentUsage: []int64{2, 2, 5}[spent], RequestLastReset: requestsLast})
									mc.RateLimitID = &id
								}
								configs = append(configs, mc)
							}
						}
					}
				}
			}
		}
	}
	converted, db := convertedStore(t, rateLimits, configs, budgets)
	// Given to a user, the rows hold somebody again, so one store holds both forms of each limit.
	require.NoError(t, db.Model(&configstoreTables.TableModelConfig{}).Where("scope = ?", "global").UpdateColumns(map[string]any{"scope": userScope, "scope_id": "user"}).Error)
	store := storeOver(t, converted.configStore)

	// requireSame checks that a request is answered the same by both engines.
	requireSame := func(tc conversionCase, held []schemas.Limit, when string) {
		t.Helper()
		want, wantErr := store.CheckRateLimits(ctx, held, nil, nil)
		if want == DecisionAllow {
			want, wantErr = store.CheckBudgets(ctx, held, nil)
		}
		got, gotErr := store.CheckLimits(ctx, held, nil)
		require.Equal(t, want, got, "%s, %s", tc.id, when)
		require.Equal(t, wantErr, gotErr, "%s, %s", tc.id, when)
	}
	refused := 0
	for _, tc := range cases {
		held := []schemas.Limit{{ID: tc.id, OwnerKind: "model config", OwnerName: "m"}}
		windowID := tc.id
		if !tc.cost {
			windowID = configstoreTables.DerivedWindowID(tc.id, tc.period)
		}
		limit, w, ok := store.limitOfWindow(windowID)
		require.True(t, ok, tc.id)
		require.Len(t, limit.Windows, 1, tc.id)
		st := counterOf(t, store, w.ID, schemas.LimitRef{})
		if d, _ := store.CheckLimits(ctx, held, nil); d != DecisionAllow {
			refused++
		}
		requireSame(tc, held, "on the next request")
		for _, later := range []time.Duration{0, 30 * time.Minute, 5 * time.Hour, 26 * time.Hour, 8 * 24 * time.Hour, 33 * 24 * time.Hour, 100 * 24 * time.Hour, 400 * 24 * time.Hour} {
			at := now.Add(later)
			start, over := periodOver(limit, w, &st, at)
			usage := st.TotalUsage
			if over {
				usage = CounterUsage{}
			} else {
				start = st.Start
			}
			var due bool
			var target time.Time
			var want CounterUsage
			if tc.cost {
				settings, state, ok := store.budgetAt(tc.id)
				require.True(t, ok)
				budget := budgetView(settings, state)
				want.Cost = budget.CurrentUsage
				if reset := store.budgetResetTarget(&budget, at); reset != nil {
					due, target = true, *reset
				}
			} else {
				settings, state, ok := store.rateLimitAt(tc.id)
				require.True(t, ok)
				rate := rateLimitView(settings, state)
				want.Tokens, want.Requests = rate.TokenCurrentUsage, rate.RequestCurrentUsage
				target, due = store.rateLimitResetDue(rate.TokenResetDuration, rate.IsCalendarAligned, rate.CreatedAt, rate.TokenLastReset, at, false)
			}
			if tc.cost && tc.use {
				usage.Tokens, usage.Requests = 0, 0 // the budget is asked here
			}
			if due {
				want = CounterUsage{}
				require.True(t, timeOfNanos(start, time.UTC).Equal(target), "%s, %s later: the new period's start", tc.id, later)
			}
			require.Equal(t, want, usage, "%s, %s later: usage", tc.id, later)
		}
	}
	require.Greater(t, refused, 100, "some of the limits are spent")

	store.ResetExpiredBudgetsInMemory(ctx, false)
	store.ResetExpiredRateLimitsInMemory(ctx, false)
	store.ResetExpiredCounters()
	for _, tc := range cases {
		requireSame(tc, []schemas.Limit{{ID: tc.id, OwnerKind: "model config", OwnerName: "m"}}, "after a reset sweep")
	}
}

// TestAJobSettledAfterItsLimitsWereConvertedChargesThemOnce checks that a provider's job and a relay's, started against
// a budget and a rate limit, each charge the limit they became, once however often they settle, and neither of the rows.
func TestAJobSettledAfterItsLimitsWereConvertedChargesThemOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	id, day := "mc", "1d"
	store, db := convertedStore(t,
		&configstoreTables.TableRateLimit{ID: "r", TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: &day, TokenCurrentUsage: 10, CreatedAt: now, TokenLastReset: now, RequestLastReset: now, UpdatedAt: now},
		&configstoreTables.TableModelConfig{ID: id, Scope: "global", ModelName: "m", RateLimitID: schemas.Ptr("r"), CreatedAt: now, UpdatedAt: now},
		&configstoreTables.TableBudget{ID: "b", ModelConfigID: &id, MaxLimit: 10, ResetDuration: day, CurrentUsage: 1, CreatedAt: now, LastReset: now, UpdatedAt: now},
		&configstoreTables.TableProviderJob{ID: "job", JobID: "job", Kind: "batch", Provider: "openai", AccountingStatus: "pending", BudgetIDs: schemas.Ptr(`["b"]`), RateLimitIDs: schemas.Ptr(`["r"]`), CreatedAt: now, UpdatedAt: now},
		&configstoreTables.TableProviderJob{ID: "relay", JobID: "relay", Kind: configstoreTables.ProviderJobKindRelay, Provider: "relay", AccountingStatus: "pending", BudgetIDs: schemas.Ptr(`["b"]`), RateLimitIDs: schemas.Ptr(`["r"]`), CreatedAt: now, UpdatedAt: now},
	)
	var job, relay configstoreTables.TableProviderJob
	require.NoError(t, db.Where("id = ?", "job").First(&job).Error)
	require.NoError(t, db.Where("id = ?", "relay").First(&relay).Error)
	report := jobaccounting.UsageReport{RequestID: "job", Provider: schemas.OpenAI, Cost: 3, TokensUsed: 50, LimitRefs: job.LimitRefs}
	for column, ids := range map[*string]*[]string{job.BudgetIDs: &report.BudgetIDs, job.RateLimitIDs: &report.RateLimitIDs} {
		if column != nil {
			require.NoError(t, json.Unmarshal([]byte(*column), ids))
		}
	}
	plugin := &GovernancePlugin{store: store, tracker: NewUsageTracker(ctx, store, nil, nil, NewMockLogger()), logger: NewMockLogger()}
	for range 2 {
		require.NoError(t, plugin.ReportUsage(ctx, report))
		require.NoError(t, plugin.ReportRelayUsage(ctx, jobaccounting.RelayUsageReport{RequestID: "relay", Cost: 2, LimitRefs: relay.LimitRefs}))
	}
	require.Equal(t, CounterUsage{Cost: 6, Tokens: 60, Requests: 1}, counterOf(t, store, "b", schemas.LimitRef{}).TotalUsage)
	require.Nil(t, store.LoadBudget(ctx, "b"), "the kept budget holds nobody")
	require.Nil(t, store.LoadRateLimit(ctx, "r"), "the kept rate limit holds nobody")
}
