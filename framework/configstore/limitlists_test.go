package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// storedWindow is a window as a test writes it: with the counter and the raised cap of its limit's owner, nil for none, and
// the config hash of the budget it shows, empty for none.
type storedWindow struct {
	tables.TableLimitWindow
	counter *tables.TableLimitCounter
	raise   *tables.TableLimitOverride
	hash    string
}

// storeLimit writes limit with its windows, named after it, and the config hash of its rate limit, empty for none.
func storeLimit(t *testing.T, db *gorm.DB, limit tables.TableLimit, rateHash string, windows ...storedWindow) {
	t.Helper()
	db = db.Omit(clause.Associations).Session(&gorm.Session{})
	require.NoError(t, db.Create(&limit).Error)
	if rateHash != "" {
		require.NoError(t, db.Create(&tables.TableLimitV2Row{Kind: tables.V2KindRateLimit, V2ID: "rate of " + limit.ID, LimitID: limit.ID, Link: tables.V2LinkModelConfig, ConfigHash: &rateHash}).Error)
	}
	for i, w := range windows {
		w.ID, w.LimitID = fmt.Sprintf("%s-w%d", limit.ID, i), limit.ID
		if w.CreatedAt.IsZero() {
			w.CreatedAt = limit.CreatedAt
		}
		require.NoError(t, db.Create(&w.TableLimitWindow).Error)
		if w.counter != nil {
			counter := *w.counter
			counter.WindowID = w.ID
			require.NoError(t, db.Create(&counter).Error)
			// Another consumer's counter is no owner's usage.
			require.NoError(t, db.Create(&tables.TableLimitCounter{WindowID: w.ID, ConsumerType: "assignment", ConsumerID: "7", Cost: 99, Tokens: 99, Requests: 99, WindowStart: counter.WindowStart}).Error)
		}
		if w.raise != nil {
			raise := *w.raise
			raise.WindowID = w.ID
			require.NoError(t, db.Create(&raise).Error)
			require.NoError(t, db.Create(&tables.TableLimitOverride{WindowID: w.ID, ConsumerType: "assignment", ConsumerID: "7", Amount: 99, Mode: tables.BudgetOverrideModeForever}).Error)
		}
		if w.hash != "" {
			require.NoError(t, db.Create(&tables.TableLimitV2Row{Kind: tables.V2KindBudget, V2ID: "budget of " + w.ID, LimitID: limit.ID, WindowID: &w.ID, Link: tables.V2LinkModelConfig, ConfigHash: &w.hash}).Error)
		}
	}
}

// everyKindOfLimit is what a limit can have that the two lists show: which caps on which periods, and what was used of them.
func everyKindOfLimit(now time.Time) map[string][]storedWindow {
	at := func(ago time.Duration) *time.Time { t := now.Add(-ago); return &t }
	capped := func(period string, cost float64, tokens, requests int64) tables.TableLimitWindow {
		w := tables.TableLimitWindow{ResetPeriod: period}
		if cost > 0 {
			w.MaxCost = &cost
		}
		if tokens > 0 {
			w.MaxTokens = &tokens
		}
		if requests > 0 {
			w.MaxRequests = &requests
		}
		return w
	}
	used := func(start *time.Time) *tables.TableLimitCounter {
		return &tables.TableLimitCounter{Cost: 1.25, Tokens: 40, Requests: 4, WindowStart: start, UsageResetAt: start}
	}
	quarter := capped("1Q", 30, 0, 0)
	quarter.ResetConfig = &tables.BudgetResetConfig{QuarterStartMonth: 4}
	cleared := capped("1M", 8, 800, 0)
	cleared.UsageResetAt = at(time.Hour)
	carried := capped("1M", 9, 900, 90)
	carried.CalendarAlignedAt, carried.AlignedFromPeriod = at(2*time.Hour), new("1M")
	later := capped("1M", 60, 0, 0)
	later.CreatedAt = now.Add(-time.Minute)
	return map[string][]storedWindow{
		"cost":                 {{TableLimitWindow: capped("1M", 10, 0, 0), counter: used(at(time.Hour)), hash: "hash of a budget"}},
		"tokens":               {{TableLimitWindow: capped("1d", 0, 100, 0), counter: used(at(time.Hour))}},
		"requests":             {{TableLimitWindow: capped("1d", 0, 0, 50), counter: used(at(time.Hour))}},
		"both on one period":   {{TableLimitWindow: capped("1M", 10, 1000, 100), counter: used(at(time.Hour)), hash: "hash of a shared period"}},
		"each on its own":      {{TableLimitWindow: capped("1M", 10, 0, 0)}, {TableLimitWindow: capped("1w", 0, 500, 0), counter: used(at(time.Hour))}, {TableLimitWindow: capped("1d", 0, 0, 50)}},
		"many periods":         {{TableLimitWindow: later}, {TableLimitWindow: capped("1w", 20, 300, 0), counter: used(at(time.Hour))}, {TableLimitWindow: capped("24h", 5, 200, 0)}, {TableLimitWindow: capped("1d", 5, 100, 9)}},
		"a raise for good":     {{TableLimitWindow: capped("1M", 10, 0, 0), counter: used(at(time.Hour)), raise: &tables.TableLimitOverride{Amount: 5, Mode: tables.BudgetOverrideModeForever}}},
		"a raise for a period": {{TableLimitWindow: capped("1M", 10, 100, 0), counter: used(at(time.Hour)), raise: &tables.TableLimitOverride{Amount: 5, Mode: tables.BudgetOverrideModeCycles, CyclesTotal: 3, CyclesRemaining: 3, AnchorReset: at(time.Hour)}}},
		"an ended period":      {{TableLimitWindow: capped("1w", 10, 100, 10), counter: used(at(30 * 24 * time.Hour))}},
		"counted from a date":  {{TableLimitWindow: capped("1w", 10, 100, 10), counter: &tables.TableLimitCounter{Cost: 2, Tokens: 20, Requests: 2, WindowStart: at(5 * time.Hour), PeriodsFrom: at(5 * time.Hour)}}},
		"cleared usage":        {{TableLimitWindow: cleared, counter: used(at(2 * time.Hour))}},
		"a fiscal quarter":     {{TableLimitWindow: quarter, counter: used(at(time.Minute))}},
		"a carried period":     {{TableLimitWindow: carried, counter: used(at(3 * time.Hour))}},
		"never":                {{TableLimitWindow: capped("never", 10, 100, 10), counter: used(at(50 * 24 * time.Hour))}},
	}
}

// listsOfWholeLimits builds the two lists from the limits as every other read shows them, a limit read whole and with
// both its halves: the rows without a limit first, then the limits listed as model configs, those of teams and those of
// customers, each kind by ID and all in the order they were made.
func listsOfWholeLimits(t *testing.T, s *RDBConfigStore, visible func(*gorm.DB) *gorm.DB) (budgets []tables.TableBudget, rateLimits []tables.TableRateLimit) {
	t.Helper()
	db := s.DB().WithContext(t.Context())
	require.NoError(t, WithoutKeptBudgets(db).Find(&budgets).Error)
	require.NoError(t, WithoutKeptRateLimits(db).Find(&rateLimits).Error)
	shown, err := ModelConfigsFromLimits(t.Context(), s.DB(), visible)
	require.NoError(t, err)
	for _, scope := range []string{tables.LimitScopeTeam, tables.LimitScopeCustomer} {
		ofOwners, err := shownLimits(db, db.Where("scope = ?", scope))
		require.NoError(t, err)
		for i := range ofOwners {
			nameBudgetOwner(&ofOwners[i])
		}
		shown = append(shown, ofOwners...)
	}
	for i := range shown {
		budgets = append(budgets, shown[i].Budgets...)
		if shown[i].RateLimit != nil {
			rateLimits = append(rateLimits, *shown[i].RateLimit)
		}
	}
	slices.SortStableFunc(budgets, func(a, b tables.TableBudget) int { return a.CreatedAt.Compare(b.CreatedAt) })
	slices.SortStableFunc(rateLimits, func(a, b tables.TableRateLimit) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return budgets, rateLimits
}

// asJSON is v as an API answers it.
func asJSON(t *testing.T, v any) string {
	t.Helper()
	text, err := json.MarshalIndent(v, "", " ")
	require.NoError(t, err)
	return string(text)
}

// TestTheLimitListsShowEveryLimitAsItsOwnerDoes checks the lists of all budgets and of all rate limits answer, to the byte
// and in order, what the limits read whole show, for an owner of every kind and a limit of every kind, among them rows
// that are no limit's.
func TestTheLimitListsShowEveryLimitAsItsOwnerDoes(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		registered := limitModelConfigScopes
		t.Cleanup(func() { limitModelConfigScopes = registered })
		RegisterLimitModelConfigScope("person")
		now := time.Now().UTC().Truncate(time.Second)
		kinds := everyKindOfLimit(now)
		names := make([]string, 0, len(kinds))
		for name := range kinds {
			names = append(names, name)
		}
		slices.Sort(names)
		owners := []tables.TableLimit{{Scope: "global"}, {Scope: "global", Provider: new("openai")}, {Scope: "virtual_key", ScopeID: new("ci")}, {Scope: "virtual_key", ScopeID: new("ci"), Provider: new("openai")},
			{Scope: "person", ScopeID: new("alice")}, {Scope: tables.LimitScopeTeam}, {Scope: tables.LimitScopeCustomer}}
		for o, owner := range owners {
			for k, name := range names {
				limit := owner
				limit.ID, limit.Model = fmt.Sprintf("%x-%s-%d", (k*7+o*3)%16, limit.Scope, o*100+k), "model of "+name
				if OwnerLimitIsStored(limit.Scope) {
					limit.ScopeID, limit.Model = new(name), tables.ModelConfigAllModels
				}
				limit.CalendarAligned, limit.ExcludeCachedReadTokens = k%3 == 0 || name == "a carried period", k%2 == 0
				// Some were made at one instant, as an upgrade can leave them, and some before one with a lower ID.
				limit.CreatedAt = now.Add(-time.Duration(k/4) * 24 * time.Hour)
				limit.UpdatedAt = now.Add(-time.Duration(k) * time.Minute)
				hash := ""
				if k%2 == 1 {
					hash = "hash of the rate limit of " + name
				}
				storeLimit(t, s.DB(), limit, hash, kinds[name]...)
			}
		}
		// Two budgets or two rate limits can have become one, which is still shown once.
		var made []tables.TableLimitV2Row
		require.NoError(t, s.DB().Find(&made).Error)
		require.NotEmpty(t, made)
		for i := range made {
			if made[i].V2ID = "another " + made[i].V2ID; i%2 == 0 {
				made[i].ConfigHash = nil
			}
		}
		require.NoError(t, s.DB().Omit(clause.Associations).Create(&made).Error)
		rows := s.DB().Session(&gorm.Session{SkipHooks: true})
		for i, id := range []string{"b-1", "b-2"} {
			at := now.Add(-time.Duration(i) * 24 * time.Hour)
			require.NoError(t, rows.Create(&tables.TableBudget{ID: id, MaxLimit: 3, ResetDuration: "1d", LastReset: at, CreatedAt: at, UpdatedAt: at}).Error)
			require.NoError(t, rows.Create(&tables.TableRateLimit{ID: id, TokenMaxLimit: schemas.Ptr(int64(3)), TokenResetDuration: new("1d"), TokenLastReset: at, RequestLastReset: at, CreatedAt: at, UpdatedAt: at}).Error)
		}

		wantBudgets, wantRateLimits := listsOfWholeLimits(t, s, nil)
		budgets, err := s.GetBudgets(t.Context())
		require.NoError(t, err)
		require.Equal(t, asJSON(t, wantBudgets), asJSON(t, budgets))
		require.Greater(t, len(budgets), 12*len(owners))
		rateLimits, err := s.GetRateLimits(t.Context())
		require.NoError(t, err)
		require.Equal(t, asJSON(t, wantRateLimits), asJSON(t, rateLimits))
		require.Greater(t, len(rateLimits), 10*len(owners))
	})
}

// rowCounter is a gorm logger that keeps how many rows each statement read, with the statement.
type rowCounter struct {
	logger.Interface
	read map[string]int64
}

// LogMode keeps the counter whatever level is asked for.
func (r *rowCounter) LogMode(logger.LogLevel) logger.Interface { return r }

// Trace counts the rows of the statement.
func (r *rowCounter) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	statement, rows := fc()
	r.read[statement] += rows
}

// TestALimitListReadsOnlyWhatItShows checks no statement of the list of budgets reads a row of a limit or a window that
// has no budget, and none of the list of rate limits one without a rate limit.
func TestALimitListReadsOnlyWhatItShows(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		now := time.Now().UTC()
		used := &tables.TableLimitCounter{Cost: 1, Tokens: 1, Requests: 1, WindowStart: &now}
		cost := storedWindow{TableLimitWindow: tables.TableLimitWindow{ResetPeriod: "1M", MaxCost: new(1.0)}, counter: used, hash: "b"}
		tokens := storedWindow{TableLimitWindow: tables.TableLimitWindow{ResetPeriod: "1d", MaxTokens: new(int64(1))}, counter: used}
		requests := storedWindow{TableLimitWindow: tables.TableLimitWindow{ResetPeriod: "1h", MaxRequests: new(int64(1))}, counter: used}
		for _, scope := range []string{"virtual_key", tables.LimitScopeTeam, tables.LimitScopeCustomer} {
			// Three budgets, and five rate limits of six windows.
			for i, windows := range [][]storedWindow{{cost}, {cost}, {cost, tokens, requests}, {tokens}, {tokens}, {requests}, {requests}} {
				hash := ""
				if len(windows) > 1 || windows[0].MaxCost == nil {
					hash = "r"
				}
				id := fmt.Sprintf("%s-%d", scope, i)
				storeLimit(t, s.DB(), tables.TableLimit{ID: id, Scope: scope, ScopeID: &id, Model: "*", CreatedAt: now, UpdatedAt: now}, hash, windows...)
			}
		}
		stored := s.DB()
		for _, list := range []struct {
			name        string
			shows, most int64
			read        func() (int, error)
		}{
			{"budgets", 9, 3, func() (int, error) { rows, err := s.GetBudgets(t.Context()); return len(rows), err }},
			{"rate limits", 15, 6, func() (int, error) { rows, err := s.GetRateLimits(t.Context()); return len(rows), err }},
		} {
			rows := &rowCounter{Interface: logger.Default.LogMode(logger.Silent), read: map[string]int64{}}
			s.db.Store(stored.Session(&gorm.Session{Logger: rows}))
			shown, err := list.read()
			s.db.Store(stored)
			require.NoError(t, err)
			require.EqualValues(t, list.shows, shown, list.name)
			require.NotEmpty(t, rows.read)
			for statement, read := range rows.read {
				require.LessOrEqual(t, read, list.most, "%s: %s", list.name, statement)
			}
		}
	})
}

// TestALimitListIsReadWithoutWorkers checks Postgres takes no parallel workers for a list even where they cost it nothing,
// has its own setting again for whoever uses the connection next, and does not compare each window with every config hash.
func TestALimitListIsReadWithoutWorkers(t *testing.T) {
	s, rows := setupPostgresDeadlockStore(t), 5000
	limits, windows, made := make([]tables.TableLimit, rows), make([]tables.TableLimitWindow, 0, 2*rows), make([]tables.TableLimitV2Row, 0, 2*rows)
	for i := range rows {
		id := fmt.Sprintf("l-%d", i)
		limits[i] = tables.TableLimit{ID: id, Scope: "virtual_key", ScopeID: &id, Model: "*"}
		windows = append(windows, tables.TableLimitWindow{ID: id + "-cost", LimitID: id, ResetPeriod: "1M", MaxCost: new(1.0)}, tables.TableLimitWindow{ID: id + "-tokens", LimitID: id, ResetPeriod: "1d", MaxTokens: new(int64(1))})
		made = append(made, tables.TableLimitV2Row{Kind: tables.V2KindBudget, V2ID: id, LimitID: id, WindowID: new(id + "-cost"), Link: tables.V2LinkModelConfig}, tables.TableLimitV2Row{Kind: tables.V2KindRateLimit, V2ID: id, LimitID: id, Link: tables.V2LinkModelConfig})
	}
	db := s.DB().Omit(clause.Associations).Session(&gorm.Session{})
	require.NoError(t, db.CreateInBatches(limits, 1000).Error)
	require.NoError(t, db.CreateInBatches(windows, 1000).Error)
	require.NoError(t, db.CreateInBatches(made, 1000).Error)
	require.NoError(t, s.DB().Connection(func(db *gorm.DB) error {
		db = db.Session(&gorm.Session{})
		for _, cost := range []string{"parallel_setup_cost", "parallel_tuple_cost", "min_parallel_table_scan_size", "min_parallel_index_scan_size"} {
			require.NoError(t, db.Exec("SET "+cost+" = 0").Error)
		}
		plans := postgresPlans(t, db, func(db *gorm.DB) error {
			budgets, err := BudgetsOfLimits(t.Context(), db)
			require.Len(t, budgets, rows)
			rateLimits, readErr := RateLimitsOfLimits(t.Context(), db)
			require.Len(t, rateLimits, rows)
			return errors.Join(err, readErr)
		})
		require.Len(t, plans, 2)
		for _, plan := range plans {
			require.NotContains(t, plan, "Gather")
			require.NotRegexp(t, `Join Filter: .*\bh\.`, plan)
			// After the list the same statement takes workers.
			statement, _, _ := strings.Cut(plan, "\n")
			var lines []string
			require.NoError(t, db.Raw("EXPLAIN "+statement).Scan(&lines).Error)
			require.Contains(t, strings.Join(lines, "\n"), "Gather")
		}
		return nil
	}))
}

// TestTheLimitListsOfACallerShowOnlyWhatItSees checks both lists of the limits listed as model configs leave out the
// limits a caller's scope does, and show the others as they are.
func TestTheLimitListsOfACallerShowOnlyWhatItSees(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		now := time.Now().UTC().Truncate(time.Second)
		for i, name := range []string{"each on its own", "both on one period", "cost", "tokens"} {
			for _, key := range []string{"ci", "cd"} {
				storeLimit(t, s.DB(), tables.TableLimit{ID: key + "-" + name, Scope: "virtual_key", ScopeID: &key, Model: name, CreatedAt: now.Add(-time.Duration(i) * time.Hour), UpdatedAt: now}, "", everyKindOfLimit(now)[name]...)
			}
		}
		asCI := queryscope.WithQueryScope(t.Context(), func(q *gorm.DB) *gorm.DB {
			return q.Where("governance_model_configs.scope = 'virtual_key' AND governance_model_configs.scope_id = ?", "ci")
		})
		wantBudgets, wantRateLimits := listsOfWholeLimits(t, s, VisibleLimits(asCI))
		budgets, err := BudgetsOfLimits(asCI, s.DB(), VisibleLimits(asCI))
		require.NoError(t, err)
		rateLimits, err := RateLimitsOfLimits(asCI, s.DB(), VisibleLimits(asCI))
		require.NoError(t, err)
		require.Len(t, budgets, 3)
		require.Len(t, rateLimits, 3)
		require.Equal(t, asJSON(t, wantBudgets), asJSON(t, budgets))
		require.Equal(t, asJSON(t, wantRateLimits), asJSON(t, rateLimits))
	})
}
