package governance

import (
	"context"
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

// rowPeriod is when the period of a budget or a rate limit's side holding at began, and whether that is a later one than
// the one the row counts: a calendar period of an aligned owner's limit begins on its boundary, any other a whole number
// of lengths after the row's creation, and a limit that never resets has one period.
func rowPeriod(period string, aligned bool, created, last, at time.Time) (time.Time, bool) {
	length := configstoreTables.ResetLength(period)
	if length <= 0 {
		return last, false
	}
	if aligned && configstoreTables.IsCalendarAlignableDuration(period) {
		began := configstoreTables.GetCalendarPeriodStart(period, at, time.January)
		return began, began.After(last)
	}
	began := configstoreTables.RollingWindowStart(created, length, at)
	return began, configstoreTables.RollingResetDue(created, last, began, length)
}

// TestConvertedLimitsAnswerAsTheirBudgetsAndRateLimitsDid converts budgets and rate limits of every period kind, age,
// last reset, usage and raised cap, and checks each window against the rows it came from: the next request gets the
// decision the rows' caps, usage and periods give, the window reads the usage and period the row would have at any later time, and what a
// reset sweep leaves answers the same again.
func TestConvertedLimitsAnswerAsTheirBudgetsAndRateLimitsDid(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	type conversionCase struct {
		id, period         string
		aligned, cost, use bool // cost is a budget, use a rate limit on tokens and requests
		budget             configstoreTables.TableBudget
		rateLimit          configstoreTables.TableRateLimit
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
								tc := conversionCase{id: id, period: period, aligned: aligned, cost: sides.cost, use: sides.use}
								mc := configstoreTables.TableModelConfig{ID: id, Scope: "global", ModelName: id, CalendarAligned: aligned, CreatedAt: created, UpdatedAt: now}
								if sides.cost {
									b := configstoreTables.TableBudget{ID: id, ModelConfigID: &id, MaxLimit: 10, ResetDuration: period, CurrentUsage: []float64{4, 10, 12}[spent], CreatedAt: created, LastReset: last, UpdatedAt: now}
									if mode > 0 {
										b.OverrideMode, b.OverrideAmount = override, 5
									}
									if override == configstoreTables.BudgetOverrideModeCycles {
										b.OverrideCyclesRemaining, b.OverrideCyclesTotal, b.OverrideAnchorReset = 1, 2, &last
									}
									budgets, tc.budget = append(budgets, b), b
								}
								if sides.use {
									tokensLast, requestsLast := last, last
									if sides.cost { // one of them can be over while another runs
										tokensLast, requestsLast = lasts[(l+1)%4], lasts[(l+2)%4]
									}
									tc.rateLimit = configstoreTables.TableRateLimit{ID: id, CreatedAt: created, UpdatedAt: now,
										TokenMaxLimit: schemas.Ptr(int64(100)), TokenResetDuration: &period, TokenCurrentUsage: []int64{40, 100, 120}[spent], TokenLastReset: tokensLast,
										RequestMaxLimit: schemas.Ptr(int64(5)), RequestResetDuration: &period, RequestCurrentUsage: []int64{2, 2, 5}[spent], RequestLastReset: requestsLast}
									rateLimits = append(rateLimits, tc.rateLimit)
									mc.RateLimitID = &id
								}
								cases, configs = append(cases, tc), append(configs, mc)
							}
						}
					}
				}
			}
		}
	}
	store, _ := convertedStore(t, rateLimits, configs, budgets)

	// requireDecision checks that a request is answered as the rows say: a side whose period is over holds nobody back.
	requireDecision := func(tc conversionCase, held []schemas.Limit, when string) Decision {
		t.Helper()
		spent := func(use bool, last time.Time, reached bool) bool {
			created := tc.rateLimit.CreatedAt
			if tc.cost {
				created = tc.budget.CreatedAt
			}
			_, over := rowPeriod(tc.period, tc.aligned, created, last, now)
			return use && !over && reached
		}
		tokens := spent(tc.use, tc.rateLimit.TokenLastReset, tc.rateLimit.TokenCurrentUsage >= 100)
		requests := spent(tc.use, tc.rateLimit.RequestLastReset, tc.rateLimit.RequestCurrentUsage >= 5)
		want := DecisionAllow
		switch {
		case tokens && requests:
			want = DecisionRateLimited
		case tokens:
			want = DecisionTokenLimited
		case requests:
			want = DecisionRequestLimited
		case spent(tc.cost, tc.budget.LastReset, tc.budget.CurrentUsage >= tc.budget.EffectiveMaxLimit()):
			want = DecisionBudgetExceeded
		}
		got, err := store.CheckLimits(ctx, held, nil)
		require.Equal(t, want, got, "%s, %s", tc.id, when)
		require.Equal(t, want != DecisionAllow, err != nil, "%s, %s", tc.id, when)
		return got
	}
	refused := 0
	for _, tc := range cases {
		windowID, created := tc.id, tc.budget.CreatedAt
		last, want := tc.budget.LastReset, CounterUsage{Cost: tc.budget.CurrentUsage}
		if !tc.cost {
			windowID, created = configstoreTables.DerivedWindowID(tc.id, tc.period), tc.rateLimit.CreatedAt
			last, want = tc.rateLimit.TokenLastReset, CounterUsage{Tokens: tc.rateLimit.TokenCurrentUsage, Requests: tc.rateLimit.RequestCurrentUsage}
		}
		limit, w, ok := store.limitOfWindow(windowID)
		require.True(t, ok, tc.id)
		require.Len(t, limit.Windows, 1, tc.id)
		st := counterOf(t, store, w.ID, schemas.LimitRef{})
		if requireDecision(tc, []schemas.Limit{{ID: tc.id, OwnerKind: "model config", OwnerName: "m"}}, "on the next request") != DecisionAllow {
			refused++
		}
		for _, later := range []time.Duration{0, 30 * time.Minute, 5 * time.Hour, 26 * time.Hour, 8 * 24 * time.Hour, 33 * 24 * time.Hour, 100 * 24 * time.Hour, 400 * 24 * time.Hour} {
			at := now.Add(later)
			start, over := periodOver(limit, w, &st, at)
			usage, want := st.TotalUsage, want
			if over {
				usage = CounterUsage{}
			} else {
				start = st.Start
			}
			if tc.cost && tc.use {
				usage.Tokens, usage.Requests = 0, 0 // the budget is asked here
			}
			if began, due := rowPeriod(tc.period, tc.aligned, created, last, at); due {
				want = CounterUsage{}
				require.True(t, timeOfNanos(start).Equal(began), "%s, %s later: the new period's start", tc.id, later)
			}
			require.Equal(t, want, usage, "%s, %s later: usage", tc.id, later)
		}
	}
	require.Greater(t, refused, 100, "some of the limits are spent")

	store.ResetExpiredCounters()
	for _, tc := range cases {
		requireDecision(tc, []schemas.Limit{{ID: tc.id, OwnerKind: "model config", OwnerName: "m"}}, "after a reset sweep")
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
	plugin := &GovernancePlugin{store: store, tracker: NewUsageTracker(ctx, store, nil, NewMockLogger()), logger: NewMockLogger()}
	for range 2 {
		require.NoError(t, plugin.ReportUsage(ctx, report))
		require.NoError(t, plugin.ReportRelayUsage(ctx, jobaccounting.RelayUsageReport{RequestID: "relay", Cost: 2, LimitRefs: relay.LimitRefs}))
	}
	require.Equal(t, CounterUsage{Cost: 6, Tokens: 60, Requests: 1}, counterOf(t, store, "b", schemas.LimitRef{}).TotalUsage)
	var budget configstoreTables.TableBudget
	var rateLimit configstoreTables.TableRateLimit
	require.NoError(t, db.First(&budget, "id = ?", "b").Error)
	require.NoError(t, db.First(&rateLimit, "id = ?", "r").Error)
	require.Equal(t, []any{1.0, int64(10), int64(0)}, []any{budget.CurrentUsage, rateLimit.TokenCurrentUsage, rateLimit.RequestCurrentUsage}, "the kept rows count nothing")
}
