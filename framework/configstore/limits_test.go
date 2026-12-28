package configstore

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// onEachLimitStore runs test on a SQLite store and on a migrated PostgreSQL one,
// which is skipped when no server answers.
func onEachLimitStore(t *testing.T, test func(t *testing.T, s *RDBConfigStore)) {
	t.Run("sqlite", func(t *testing.T) { test(t, setupRDBTestStore(t)) })
	t.Run("postgres", func(t *testing.T) { test(t, setupPostgresDeadlockStore(t)) })
}

// saveLimits saves the limits of owner "p1" in a transaction of its own and returns its windows by period.
func saveLimits(t *testing.T, s *RDBConfigStore, resetUsage bool, limits ...PlacedLimit) map[string]tables.TableLimitWindow {
	t.Helper()
	for i := range limits {
		limits[i].ResetUsage = resetUsage
	}
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		return s.SaveOwnerLimits(context.Background(), tx, "access_profile", "p1", limits)
	}))
	return windowsByPeriod(t, s)
}

// windowsByPeriod reads every stored window, by its period.
func windowsByPeriod(t *testing.T, s *RDBConfigStore) map[string]tables.TableLimitWindow {
	t.Helper()
	var rows []tables.TableLimitWindow
	require.NoError(t, s.DB().Find(&rows).Error)
	out := make(map[string]tables.TableLimitWindow, len(rows))
	for _, r := range rows {
		out[r.ResetPeriod] = r
	}
	return out
}

// costWindow is a window capping cost, named by id when it is not empty.
func costWindow(id, reset string, cost float64) tables.LimitWindowConfig {
	return tables.LimitWindowConfig{ID: id, Reset: reset, Cost: &cost}
}

// everyModel is a limit for every provider and model with these windows.
func everyModel(windows ...tables.LimitWindowConfig) PlacedLimit {
	return PlacedLimit{Model: tables.ModelConfigAllModels, Config: tables.LimitConfig{Windows: windows}}
}

// TestSavingALimitKeepsTheWindowsThatStay checks a save finds a stored window by its ID or its period and
// keeps its ID, creation time and last reset, so usage and overrides stay on it, whatever else changed.
func TestSavingALimitKeepsTheWindowsThatStay(t *testing.T) {
	onEachLimitStore(t, testSavingALimitKeepsTheWindowsThatStay)
}

// testSavingALimitKeepsTheWindowsThatStay is TestSavingALimitKeepsTheWindowsThatStay on one store.
func testSavingALimitKeepsTheWindowsThatStay(t *testing.T, s *RDBConfigStore) {
	first := saveLimits(t, s, false, everyModel(costWindow("", "1d", 10), costWindow("", "1M", 100)))
	day, month := first["1d"], first["1M"]
	require.NotEmpty(t, day.ID)

	t.Run("by period, a new cap", func(t *testing.T) {
		got := saveLimits(t, s, false, everyModel(costWindow("", "1d", 20), costWindow("", "1M", 100)))
		require.Equal(t, day.ID, got["1d"].ID)
		require.Equal(t, 20.0, *got["1d"].MaxCost)
		require.True(t, day.CreatedAt.Equal(got["1d"].CreatedAt))
		require.Nil(t, day.UsageResetAt, "a new window was never reset")
		require.Nil(t, got["1d"].UsageResetAt)
	})
	t.Run("by ID, two windows trading periods", func(t *testing.T) {
		got := saveLimits(t, s, false, everyModel(costWindow(day.ID, "1M", 20), costWindow(month.ID, "1d", 100)))
		require.Len(t, got, 2)
		require.Equal(t, day.ID, got["1M"].ID)
		require.Equal(t, month.ID, got["1d"].ID)
	})
	t.Run("a period left by a named window is a new window", func(t *testing.T) {
		got := saveLimits(t, s, false, everyModel(costWindow(day.ID, "1w", 20), costWindow("", "1M", 5)))
		require.Len(t, got, 2)
		require.Equal(t, day.ID, got["1w"].ID)
		require.NotContains(t, []string{day.ID, month.ID}, got["1M"].ID)
	})
	t.Run("reset usage marks every kept window", func(t *testing.T) {
		before := windowsByPeriod(t, s)["1w"]
		got := saveLimits(t, s, true, everyModel(costWindow("", "1w", 20)))
		require.Equal(t, before.ID, got["1w"].ID)
		require.NotNil(t, got["1w"].UsageResetAt)
		time.Sleep(2 * time.Millisecond)
		kept := saveLimits(t, s, false, everyModel(costWindow("", "1w", 30)))
		require.True(t, got["1w"].UsageResetAt.Equal(*kept["1w"].UsageResetAt), "a save that resets nothing keeps the last reset")
		again := saveLimits(t, s, true, everyModel(costWindow("", "1w", 20)))
		require.True(t, again["1w"].UsageResetAt.After(*got["1w"].UsageResetAt))
	})
}

// TestSavingALimitTradesPeriodsOfWindowsWithLongIDs checks two windows whose IDs share a long start can
// trade periods.
func TestSavingALimitTradesPeriodsOfWindowsWithLongIDs(t *testing.T) {
	onEachLimitStore(t, testSavingALimitTradesPeriodsOfWindowsWithLongIDs)
}

// testSavingALimitTradesPeriodsOfWindowsWithLongIDs is TestSavingALimitTradesPeriodsOfWindowsWithLongIDs on one store.
func testSavingALimitTradesPeriodsOfWindowsWithLongIDs(t *testing.T, s *RDBConfigStore) {
	saveLimits(t, s, false, everyModel(costWindow("", "1d", 10), costWindow("", "1M", 100)))
	prefix := strings.Repeat("a", 60)
	for period, suffix := range map[string]string{"1d": "-day", "1M": "-month"} {
		require.NoError(t, s.DB().Model(&tables.TableLimitWindow{}).Where("reset_period = ?", period).UpdateColumn("id", prefix+suffix).Error)
	}
	got := saveLimits(t, s, false, everyModel(costWindow(prefix+"-day", "1M", 10), costWindow(prefix+"-month", "1d", 100)))
	require.Equal(t, prefix+"-day", got["1M"].ID)
	require.Equal(t, prefix+"-month", got["1d"].ID)
}

// TestSavingACalendarSwitchWritesItOnTheWindows checks the save that turns calendar alignment on writes when, and the
// reset period each kept window had until then, whatever period the save gives it; a window the save adds has none,
// later saves leave both as they are, and turning alignment off clears them.
func TestSavingACalendarSwitchWritesItOnTheWindows(t *testing.T) {
	onEachLimitStore(t, testSavingACalendarSwitchWritesItOnTheWindows)
}

// testSavingACalendarSwitchWritesItOnTheWindows is TestSavingACalendarSwitchWritesItOnTheWindows on one store.
func testSavingACalendarSwitchWritesItOnTheWindows(t *testing.T, s *RDBConfigStore) {
	save := func(aligned, resetUsage bool, windows ...tables.LimitWindowConfig) map[string]tables.TableLimitWindow {
		return saveLimits(t, s, resetUsage, PlacedLimit{Model: tables.ModelConfigAllModels, Config: tables.LimitConfig{CalendarAligned: aligned, Windows: windows}})
	}
	made := save(false, false, costWindow("", "1M", 10), costWindow("", "1h", 1))
	month, hour := made["1M"].ID, made["1h"].ID
	require.Nil(t, made["1M"].CalendarAlignedAt)

	before := time.Now().Add(-time.Second)
	on := save(true, false, costWindow(month, "1d", 10), costWindow(hour, "1h", 1), costWindow("", "1w", 30))
	require.Equal(t, month, on["1d"].ID)
	require.Equal(t, "1M", *on["1d"].AlignedFromPeriod)
	require.Equal(t, "1h", *on["1h"].AlignedFromPeriod)
	require.WithinRange(t, *on["1d"].CalendarAlignedAt, before, time.Now().Add(time.Second))
	require.Nil(t, on["1w"].CalendarAlignedAt, "a new window has no period to carry over")
	require.Nil(t, on["1w"].AlignedFromPeriod)

	kept := save(true, true, costWindow(month, "1Y", 20))
	require.Equal(t, "1M", *kept["1Y"].AlignedFromPeriod)
	require.WithinDuration(t, *on["1d"].CalendarAlignedAt, *kept["1Y"].CalendarAlignedAt, 0)

	off := save(false, false, costWindow(month, "1Y", 20))
	require.Nil(t, off["1Y"].CalendarAlignedAt)
	require.Nil(t, off["1Y"].AlignedFromPeriod)
	again := save(true, false, costWindow(month, "1Y", 20))
	require.Equal(t, "1Y", *again["1Y"].AlignedFromPeriod)
	require.False(t, again["1Y"].CalendarAlignedAt.Before(*on["1d"].CalendarAlignedAt))
	created := save(true, false, costWindow(month, "1Y", 20), costWindow("", "1d", 5))
	require.Nil(t, created["1d"].CalendarAlignedAt)
}

// TestSavingAnOwnersLimitsReplacesOnlyThatOwners checks places left out lose their limit, a place with no
// window has none, and another owner's limits stay.
func TestSavingAnOwnersLimitsReplacesOnlyThatOwners(t *testing.T) {
	onEachLimitStore(t, testSavingAnOwnersLimitsReplacesOnlyThatOwners)
}

// testSavingAnOwnersLimitsReplacesOnlyThatOwners is TestSavingAnOwnersLimitsReplacesOnlyThatOwners on one store.
func testSavingAnOwnersLimitsReplacesOnlyThatOwners(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	openai := "openai"
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		return s.SaveOwnerLimits(ctx, tx, "access_profile", "p2", []PlacedLimit{everyModel(costWindow("", "1h", 1))})
	}))
	saveLimits(t, s, false, everyModel(costWindow("", "1d", 10)),
		PlacedLimit{Provider: &openai, Model: "gpt-4o", Config: tables.LimitConfig{CalendarAligned: true, Windows: []tables.LimitWindowConfig{costWindow("", "1M", 5)}}})
	places := func(owner string) []string {
		var rows []tables.TableLimit
		require.NoError(t, s.DB().Where("scope_id = ?", owner).Order("model").Find(&rows).Error)
		out := make([]string, len(rows))
		for i := range rows {
			out[i] = rows[i].Model
		}
		return out
	}
	require.Equal(t, []string{"*", "gpt-4o"}, places("p1"))
	got := saveLimits(t, s, false, everyModel(), PlacedLimit{Provider: &openai, Model: "gpt-4o", Config: tables.LimitConfig{Windows: []tables.LimitWindowConfig{costWindow("", "1M", 5)}}})
	require.Equal(t, []string{"gpt-4o"}, places("p1"))
	require.Contains(t, got, "1h", "another owner's window stays")
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error { return s.DeleteOwnerLimits(ctx, tx, "access_profile", "p1") }))
	require.Empty(t, places("p1"))
	require.Equal(t, []string{"*"}, places("p2"))
}

// TestSavingALimitRefusesWhatItCannotHold checks another limit's window, two limits at one place and a
// window with no cap are refused and change nothing.
func TestSavingALimitRefusesWhatItCannotHold(t *testing.T) {
	onEachLimitStore(t, testSavingALimitRefusesWhatItCannotHold)
}

// testSavingALimitRefusesWhatItCannotHold is TestSavingALimitRefusesWhatItCannotHold on one store.
func testSavingALimitRefusesWhatItCannotHold(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	before := saveLimits(t, s, false, everyModel(costWindow("", "1d", 10)))
	save := func(limits ...PlacedLimit) error {
		return s.DB().Transaction(func(tx *gorm.DB) error {
			return s.SaveOwnerLimits(ctx, tx, "access_profile", "p1", limits)
		})
	}
	require.ErrorIs(t, save(everyModel(costWindow("someone-elses", "1d", 1))), ErrLimitWindowNotFound)
	require.Error(t, save(everyModel(costWindow("", "1d", 1)), everyModel(costWindow("", "1M", 1))))
	require.Error(t, save(everyModel(tables.LimitWindowConfig{Reset: "1d"})))
	require.Equal(t, before["1d"].ID, windowsByPeriod(t, s)["1d"].ID)
	require.Equal(t, 10.0, *windowsByPeriod(t, s)["1d"].MaxCost)
}

// TestLimitOverridesBelongToOneConsumer checks an override is stored and removed for one consumer, a second
// grant replaces the first, a new cap keeps every override and a change of period ends them all, and what
// the window cannot apply is refused.
func TestLimitOverridesBelongToOneConsumer(t *testing.T) {
	onEachLimitStore(t, testLimitOverridesBelongToOneConsumer)
}

// testLimitOverridesBelongToOneConsumer is TestLimitOverridesBelongToOneConsumer on one store.
func testLimitOverridesBelongToOneConsumer(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	w := saveLimits(t, s, false, everyModel(costWindow("", "1d", 10)))["1d"]
	now := time.Now().UTC().Truncate(time.Microsecond)
	grant := func(consumer string, amount float64, mode tables.BudgetOverrideMode, periods int) error {
		return s.DB().Transaction(func(tx *gorm.DB) error {
			return s.SaveLimitOverride(ctx, tx, &tables.TableLimitOverride{WindowID: w.ID, ConsumerType: "seat",
				ConsumerID: consumer, Amount: amount, Mode: mode, CyclesTotal: periods, AnchorReset: &now})
		})
	}
	amounts := func() map[string]float64 {
		var rows []tables.TableLimitOverride
		require.NoError(t, s.DB().Find(&rows).Error)
		out := map[string]float64{}
		for _, r := range rows {
			out[r.ConsumerID] = r.Amount
		}
		return out
	}
	require.NoError(t, grant("1", 5, tables.BudgetOverrideModeCycles, 2))
	require.NoError(t, grant("1", 7, tables.BudgetOverrideModeCycles, 3))
	require.NoError(t, grant("2", 9, tables.BudgetOverrideModeForever, 0))
	require.NoError(t, grant("3", 4, tables.BudgetOverrideModeForever, 0))
	require.Equal(t, map[string]float64{"1": 7, "2": 9, "3": 4}, amounts())
	require.Error(t, grant("1", 0, tables.BudgetOverrideModeForever, 0))
	require.Error(t, grant("1", 1, tables.BudgetOverrideModeCycles, 0))
	require.Error(t, grant("1", 1, "", 0))

	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		return s.DeleteLimitOverride(ctx, tx, w.ID, "seat", "3")
	}))
	saveLimits(t, s, false, everyModel(costWindow("", "1d", 99)))
	require.Equal(t, map[string]float64{"1": 7, "2": 9}, amounts(), "a new cap keeps every override")
	saveLimits(t, s, false, everyModel(costWindow(w.ID, "never", 99)))
	require.Empty(t, amounts(), "a new period ends every override")
	require.ErrorIs(t, grant("1", 1, tables.BudgetOverrideModeCycles, 2), tables.ErrCyclesOverrideOnNeverBudget)
	require.NoError(t, grant("2", 9, tables.BudgetOverrideModeForever, 0))
	saveLimits(t, s, false)
	require.Empty(t, amounts(), "a removed window takes its overrides")
	require.ErrorIs(t, grant("1", 1, tables.BudgetOverrideModeForever, 0), ErrNotFound)
}

// saveOneLimit saves one limit of the global scope in a transaction of its own and returns its ID.
func saveOneLimit(t *testing.T, s *RDBConfigStore, limitID string, l PlacedLimit) string {
	t.Helper()
	id := ""
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) (err error) {
		id, err = s.SaveLimit(context.Background(), tx, "global", "", limitID, l)
		return err
	}))
	return id
}

// limitAt is a limit for one provider and model with these windows.
func limitAt(provider, model string, windows ...tables.LimitWindowConfig) PlacedLimit {
	return PlacedLimit{Provider: &provider, Model: model, Config: tables.LimitConfig{Windows: windows}}
}

// windowsOf returns the stored windows of one limit, by their period.
func windowsOf(t *testing.T, s *RDBConfigStore, limitID string) map[string]tables.TableLimitWindow {
	t.Helper()
	out := windowsByPeriod(t, s)
	for period, w := range out {
		if w.LimitID != limitID {
			delete(out, period)
		}
	}
	return out
}

// TestSavingOneLimitLeavesTheOwnersOthers checks a limit saved on its own is made, edited, moved to another place
// and deleted without touching the owner's others, that it keeps its ID and windows, and that an owner
// reaches only its own limits.
func TestSavingOneLimitLeavesTheOwnersOthers(t *testing.T) {
	onEachLimitStore(t, testSavingOneLimitLeavesTheOwnersOthers)
}

// testSavingOneLimitLeavesTheOwnersOthers is TestSavingOneLimitLeavesTheOwnersOthers on one store.
func testSavingOneLimitLeavesTheOwnersOthers(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	rows := func() map[string]tables.TableLimit {
		var stored []tables.TableLimit
		require.NoError(t, s.DB().Find(&stored).Error)
		out := make(map[string]tables.TableLimit, len(stored))
		for _, l := range stored {
			out[l.ID] = l
		}
		return out
	}
	other := saveOneLimit(t, s, "", everyModel(costWindow("", "1h", 1)))
	id := saveOneLimit(t, s, "", limitAt("openai", "", costWindow("", "1d", 10), costWindow("", "1w", 40)))
	require.Len(t, rows(), 2)
	untouched, made := rows()[other], rows()[id]
	require.Equal(t, "global", made.Scope)
	require.Nil(t, made.ScopeID)
	require.Equal(t, tables.ModelConfigAllModels, made.Model, "no model stands for every model")
	day := windowsOf(t, s, id)["1d"]

	require.Equal(t, id, saveOneLimit(t, s, id, limitAt("azure", "gpt-4o", costWindow("", "1d", 20))))
	moved := rows()[id]
	require.Equal(t, "azure", *moved.Provider)
	require.Equal(t, "gpt-4o", moved.Model)
	require.True(t, made.CreatedAt.Equal(moved.CreatedAt))
	require.Len(t, windowsOf(t, s, id), 1)
	require.Equal(t, day.ID, windowsOf(t, s, id)["1d"].ID)
	require.Equal(t, 20.0, *windowsOf(t, s, id)["1d"].MaxCost)

	save := func(scope, scopeID, limitID string, l PlacedLimit) error {
		return s.DB().Transaction(func(tx *gorm.DB) error {
			_, err := s.SaveLimit(ctx, tx, scope, scopeID, limitID, l)
			return err
		})
	}
	require.ErrorIs(t, save("global", "", "nobodys", everyModel(costWindow("", "1d", 1))), ErrNotFound)
	require.ErrorIs(t, save("virtual_key", "k1", id, everyModel(costWindow("", "1d", 1))), ErrNotFound, "another owner's limit")
	require.ErrorIs(t, save("virtual_key", "k1", id, everyModel()), ErrNotFound, "another owner's limit is not deleted")
	require.ErrorIs(t, save("global", "", id, everyModel(costWindow("", "1d", 1))), ErrLimitPlaceTaken, "a move onto another limit")
	require.ErrorIs(t, save("global", "", id, limitAt("azure", "gpt-4o", costWindow("nobodys", "1d", 1))), ErrLimitWindowNotFound)
	require.Error(t, save("global", "", id, limitAt("azure", "gpt-4o", tables.LimitWindowConfig{Reset: "1d"})), "a window without a cap")
	require.Equal(t, moved, rows()[id], "a refused save changes nothing")

	require.Empty(t, saveOneLimit(t, s, id, limitAt("azure", "gpt-4o")), "no window left")
	require.Empty(t, saveOneLimit(t, s, "", limitAt("azure", "gpt-4o")), "nothing to make")
	require.Equal(t, map[string]tables.TableLimit{other: untouched}, rows())
	require.Contains(t, windowsOf(t, s, other), "1h")
}

// TestTwoCreatesOfOnePlaceLeaveOneLimit checks the database refuses the second of two limits made at one place,
// with an error that says the place is taken, also when neither create could see the other.
func TestTwoCreatesOfOnePlaceLeaveOneLimit(t *testing.T) {
	onEachLimitStore(t, testTwoCreatesOfOnePlaceLeaveOneLimit)
}

// testTwoCreatesOfOnePlaceLeaveOneLimit is TestTwoCreatesOfOnePlaceLeaveOneLimit on one store. SQLite runs one
// write at a time, so only PostgreSQL has both transactions open at once.
func testTwoCreatesOfOnePlaceLeaveOneLimit(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	create := func(tx *gorm.DB, cost float64) error {
		_, err := s.SaveLimit(ctx, tx, "global", "", "", limitAt("openai", "gpt-4o", costWindow("", "1d", cost)))
		return err
	}
	second := make(chan error, 1)
	if s.DB().Dialector.Name() == "postgres" {
		require.NoError(t, s.DB().Transaction(func(first *gorm.DB) error {
			if err := create(first, 1); err != nil {
				return err
			}
			go func() { second <- s.DB().Transaction(func(tx *gorm.DB) error { return create(tx, 2) }) }()
			select {
			case err := <-second:
				t.Errorf("the second create did not wait for the first: %v", err)
				second <- err
			case <-time.After(200 * time.Millisecond):
			}
			return nil
		}))
	} else {
		require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error { return create(tx, 1) }))
		second <- s.DB().Transaction(func(tx *gorm.DB) error { return create(tx, 2) })
	}
	err := <-second
	require.ErrorIs(t, err, ErrLimitPlaceTaken)
	require.ErrorIs(t, err, ErrAlreadyExists)
	var limits []tables.TableLimit
	require.NoError(t, s.DB().Find(&limits).Error)
	require.Len(t, limits, 1)
	windows := windowsByPeriod(t, s)
	require.Len(t, windows, 1)
	require.Equal(t, 1.0, *windows["1d"].MaxCost)
}

// TestAUsageResetReachesOneLimit checks a save clears the usage of the limits that ask for it and of no other
// limit of the owner, whether the owner's limits are saved together or one alone.
func TestAUsageResetReachesOneLimit(t *testing.T) {
	onEachLimitStore(t, testAUsageResetReachesOneLimit)
}

// testAUsageResetReachesOneLimit is TestAUsageResetReachesOneLimit on one store.
func testAUsageResetReachesOneLimit(t *testing.T, s *RDBConfigStore) {
	all, openai := everyModel(costWindow("", "1d", 10)), limitAt("openai", "", costWindow("", "1w", 10), costWindow("", "1M", 10))
	save := func(limits ...PlacedLimit) map[string]tables.TableLimitWindow {
		require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
			return s.SaveOwnerLimits(context.Background(), tx, "virtual_key", "k1", limits)
		}))
		return windowsByPeriod(t, s)
	}
	save(all, openai)
	openai.ResetUsage = true
	got := save(all, openai)
	require.Nil(t, got["1d"].UsageResetAt)
	require.NotNil(t, got["1w"].UsageResetAt)
	require.NotNil(t, got["1M"].UsageResetAt)

	global, azure := saveOneLimit(t, s, "", everyModel(costWindow("", "1h", 1))), limitAt("azure", "", costWindow("", "2h", 1))
	id := saveOneLimit(t, s, "", azure)
	azure.ResetUsage = true
	saveOneLimit(t, s, id, azure)
	require.NotNil(t, windowsOf(t, s, id)["2h"].UsageResetAt)
	require.Nil(t, windowsOf(t, s, global)["1h"].UsageResetAt)
}

// TestANewWindowTakesTheCostOfTheClosestShorterOne checks which cost a window a save adds starts with, and that the
// counter holding it is saved in the window's first period.
func TestANewWindowTakesTheCostOfTheClosestShorterOne(t *testing.T) {
	onEachLimitStore(t, testANewWindowTakesTheCostOfTheClosestShorterOne)
}

// testANewWindowTakesTheCostOfTheClosestShorterOne is TestANewWindowTakesTheCostOfTheClosestShorterOne on one store.
func testANewWindowTakesTheCostOfTheClosestShorterOne(t *testing.T, s *RDBConfigStore) {
	tokens := int64(100)
	// Every case starts from an hour of $1, a day of $4, a week of $9 and two hours that cap tokens only and
	// counted $50, all with 7 tokens and 3 requests.
	start := []tables.LimitWindowConfig{costWindow("hour", "1h", 5), costWindow("day", "1d", 10), costWindow("week", "1w", 40), {ID: "tokens", Reset: "2h", Tokens: &tokens}}
	used := map[string]float64{"hour": 1, "day": 4, "week": 9, "tokens": 50}
	for _, tc := range []struct {
		name  string
		save  PlacedLimit
		clear string // the window whose usage was reset after its counter was saved
		want  map[string]float64
	}{
		{name: "the longest of the shorter ones", save: everyModel(append(slices.Clone(start), costWindow("", "1M", 100))...), want: map[string]float64{"1M": 9}},
		{name: "a period that never ends", save: everyModel(append(slices.Clone(start), costWindow("", "never", 100))...), want: map[string]float64{"never": 9}},
		{name: "one the save removes", save: everyModel(costWindow("", "1M", 100)), want: map[string]float64{"1M": 9}},
		{name: "two new ones, each its own and not each other's", save: everyModel(costWindow("", "2d", 20), costWindow("", "1M", 100)), want: map[string]float64{"2d": 4, "1M": 9}},
		{name: "a window counts with the period it had", save: everyModel(costWindow("day", "1Y", 10), costWindow("", "2d", 20)), want: map[string]float64{"2d": 4}},
		{name: "a window that caps no cost gives none", save: everyModel(costWindow("", "3h", 5)), want: map[string]float64{"3h": 1}},
		{name: "none is shorter", save: everyModel(costWindow("", "1m", 1)), want: map[string]float64{"1m": 0}},
		{name: "a new window that caps no cost takes none", save: everyModel(tables.LimitWindowConfig{Reset: "1M", Tokens: &tokens}, start[3]), want: map[string]float64{"1M": 0}},
		{name: "usage that was reset is gone", save: everyModel(costWindow("", "1M", 100)), clear: "week", want: map[string]float64{"1M": 0}},
		{name: "a save that resets usage", save: PlacedLimit{ResetUsage: true, Config: tables.LimitConfig{Windows: []tables.LimitWindowConfig{costWindow("", "1M", 100)}}}, want: map[string]float64{"1M": 0}},
		{name: "a calendar limit", save: PlacedLimit{Config: tables.LimitConfig{CalendarAligned: true, Windows: []tables.LimitWindowConfig{costWindow("", "1M", 100)}}}, want: map[string]float64{"1M": 9}},
		{name: "a calendar limit's hours stay rolling", save: PlacedLimit{Config: tables.LimitConfig{CalendarAligned: true, Windows: []tables.LimitWindowConfig{costWindow("", "3h", 100)}}}, want: map[string]float64{"3h": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := s.DB()
			limit := tables.TableLimit{ID: "l", Scope: "global", Model: tables.ModelConfigAllModels, CreatedAt: time.Now(), UpdatedAt: time.Now()}
			require.NoError(t, db.Create(&limit).Error)
			cleared := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
			for _, w := range start {
				row := tables.TableLimitWindow{ID: w.ID, LimitID: "l", ResetPeriod: w.Reset, MaxCost: w.Cost, MaxTokens: w.Tokens, CreatedAt: cleared}
				if w.ID == tc.clear {
					row.UsageResetAt = new(cleared.Add(time.Minute))
				}
				require.NoError(t, db.Create(&row).Error)
				require.NoError(t, db.Create([]tables.TableLimitCounter{
					{WindowID: w.ID, Cost: used[w.ID], Tokens: 7, Requests: 3, WindowStart: &cleared, UsageResetAt: &cleared, V2BudgetID: new("b-" + w.ID), V2RateLimitID: new("rl-" + w.ID)},
					{WindowID: w.ID, ConsumerType: "consumer", ConsumerID: "a", Cost: 77},
				}).Error)
			}
			starts := func(l PlacedLimit) map[string]float64 {
				l.Model = ""
				saveOneLimit(t, s, "l", l)
				got := map[string]float64{}
				for period, w := range windowsOf(t, s, "l") {
					if used[w.ID] != 0 {
						continue
					}
					var counters []tables.TableLimitCounter
					require.NoError(t, db.Where("window_id = ?", w.ID).Find(&counters).Error)
					got[period] = 0
					if len(counters) == 0 {
						continue
					}
					require.Len(t, counters, 1)
					c := counters[0]
					begins := w.CreatedAt
					if l.Config.CalendarAligned && tables.IsCalendarAlignableDuration(period) {
						begins = tables.GetCalendarPeriodStart(period, w.CreatedAt, time.January)
					}
					require.Empty(t, c.ConsumerType+c.ConsumerID)
					require.Zero(t, c.Tokens+c.Requests, "only cost is taken over")
					require.WithinDuration(t, begins, *c.WindowStart, 0)
					if c.Cost == 0 {
						require.Nil(t, c.UsageResetAt, "nothing was cleared in the first period")
					} else {
						require.NotNil(t, c.UsageResetAt)
						require.WithinDuration(t, cleared, *c.UsageResetAt, 0, "since when the cost counts")
						require.Equal(t, used[strings.TrimPrefix(*c.V2BudgetID, "b-")], c.Cost, "the budget the older requests name")
					}
					require.Nil(t, c.V2RateLimitID)
					got[period] = c.Cost
				}
				return got
			}
			t.Cleanup(func() {
				require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error { return s.DeleteOwnerLimits(context.Background(), tx, "global", "") }))
				require.NoError(t, db.Where("1 = 1").Delete(&tables.TableLimitCounter{}).Error)
			})
			tc.save.NewWindowTakesShorterCost = true
			require.Equal(t, tc.want, starts(tc.save))
		})
	}
	t.Run("not asked for", func(t *testing.T) {
		id := saveOneLimit(t, s, "", everyModel(costWindow("", "1d", 10)))
		day := windowsOf(t, s, id)["1d"].ID
		require.NoError(t, s.DB().Create(&tables.TableLimitCounter{WindowID: day, Cost: 4}).Error)
		saveOneLimit(t, s, id, everyModel(costWindow("", "1d", 10), costWindow("", "1M", 100)))
		var counters []tables.TableLimitCounter
		require.NoError(t, s.DB().Find(&counters).Error)
		require.Len(t, counters, 1)
		require.Equal(t, day, counters[0].WindowID)
	})
}

// TestAMovedCapTakesItsUsageAlong checks a token or request cap that moves to a window the save adds keeps what the
// owner used of it, each kind alone, and when it does not.
func TestAMovedCapTakesItsUsageAlong(t *testing.T) {
	onEachLimitStore(t, testAMovedCapTakesItsUsageAlong)
}

// testAMovedCapTakesItsUsageAlong is TestAMovedCapTakesItsUsageAlong on one store.
func testAMovedCapTakesItsUsageAlong(t *testing.T, s *RDBConfigStore) {
	n := int64(1000)
	window := func(id, reset string, cost, tokens, requests bool) tables.LimitWindowConfig {
		w := tables.LimitWindowConfig{ID: id, Reset: reset}
		if cost {
			w.Cost = new(10.0)
		}
		if tokens {
			w.Tokens = &n
		}
		if requests {
			w.Requests = &n
		}
		return w
	}
	const c, k, r = true, true, true
	type windows = []tables.LimitWindowConfig
	type used struct {
		cost             float64
		tokens, requests int64
	}
	for _, tc := range []struct {
		name              string
		before            windows
		opened            time.Duration // how long ago the period of every window before the save began
		save              windows
		reset, cleared    bool
		calendar, aligned bool // the limit's calendar alignment before the save and after
		want              map[string]used
	}{
		{name: "tokens leave a cost cap behind", before: windows{window("a", "1d", c, k, false)}, save: windows{window("a", "1d", c, false, false), window("", "1M", false, k, false)}, want: map[string]used{"1M": {tokens: 20}}},
		{name: "requests move, tokens stay", before: windows{window("a", "1d", false, k, r)}, save: windows{window("a", "1d", false, k, false), window("", "1w", false, false, r)}, want: map[string]used{"1w": {requests: 3}}},
		{name: "the whole window moves without its ID", before: windows{window("a", "1d", false, k, r)}, save: windows{window("", "1w", false, k, r)}, want: map[string]used{"1w": {tokens: 20, requests: 3}}},
		{name: "two windows move into one, with a new cost cap", before: windows{window("a", "1d", c, k, false), window("b", "1h", false, false, r)}, save: windows{window("", "1M", c, k, r)}, want: map[string]used{"1M": {cost: 4, tokens: 20, requests: 3}}},
		{name: "to a shorter period that holds the old one's start", before: windows{window("a", "1M", c, k, false)}, opened: time.Hour, save: windows{window("a", "1M", c, false, false), window("", "1d", false, k, false)}, want: map[string]used{"1d": {tokens: 20}}},
		{name: "to a shorter period the old one began before", before: windows{window("a", "1M", c, k, false)}, opened: 50 * time.Hour, save: windows{window("a", "1M", c, false, false), window("", "1d", false, k, false)}, want: map[string]used{"1d": {}}},
		{name: "to a shorter calendar period the old one began before", calendar: true, aligned: true, before: windows{window("a", "1Y", c, k, false)}, opened: 24 * time.Hour, save: windows{window("a", "1Y", c, false, false), window("", "1d", false, k, false)}, want: map[string]used{"1d": {}}},
		{name: "with a switch to the calendar", aligned: true, before: windows{window("a", "1w", c, k, false)}, opened: 50 * time.Hour, save: windows{window("a", "1w", c, false, false), window("", "1d", false, k, false)}, want: map[string]used{"1d": {tokens: 20}}},
		{name: "to an hour, with a switch to the calendar", aligned: true, before: windows{window("a", "1w", c, k, false)}, opened: 50 * time.Hour, save: windows{window("a", "1w", c, false, false), window("", "1h", false, k, false)}, want: map[string]used{"1h": {}}},
		{name: "several token caps before", before: windows{window("a", "1d", false, k, false), window("b", "1h", false, k, false)}, save: windows{window("", "1M", false, k, false)}, want: map[string]used{"1M": {}}},
		{name: "several token caps after", before: windows{window("a", "1d", false, k, false)}, save: windows{window("", "1w", false, k, false), window("", "1M", false, k, false)}, want: map[string]used{"1w": {}, "1M": {}}},
		{name: "a save that resets usage", reset: true, before: windows{window("a", "1d", c, k, false)}, save: windows{window("a", "1d", c, false, false), window("", "1M", false, k, false)}, want: map[string]used{"1M": {}}},
		{name: "usage that was reset is gone", cleared: true, before: windows{window("a", "1d", c, k, false)}, save: windows{window("a", "1d", c, false, false), window("", "1M", false, k, false)}, want: map[string]used{"1M": {}}},
		{name: "to a window that was there", before: windows{window("a", "1d", false, k, false), window("b", "1M", c, false, false)}, save: windows{window("b", "1M", c, k, false)}, want: map[string]used{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := s.DB()
			t.Cleanup(func() {
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return s.DeleteOwnerLimits(context.Background(), tx, "global", "") }))
				require.NoError(t, db.Where("1 = 1").Delete(&tables.TableLimitCounter{}).Error)
			})
			now := time.Now().UTC().Truncate(time.Microsecond)
			opened := now.Add(-tc.opened)
			require.NoError(t, db.Create(&tables.TableLimit{ID: "l", Scope: "global", Model: tables.ModelConfigAllModels, CalendarAligned: tc.calendar, CreatedAt: opened, UpdatedAt: now}).Error)
			held := map[string]bool{}
			for _, w := range tc.before {
				held[w.ID] = true
				row := tables.TableLimitWindow{ID: w.ID, LimitID: "l", ResetPeriod: w.Reset, MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests, CreatedAt: opened}
				if tc.cleared {
					row.UsageResetAt = &now
				}
				require.NoError(t, db.Create(&row).Error)
				require.NoError(t, db.Create([]tables.TableLimitCounter{
					{WindowID: w.ID, Cost: 4, Tokens: 20, Requests: 3, WindowStart: &opened, V2BudgetID: new("b"), V2RateLimitID: new("rl")},
					{WindowID: w.ID, ConsumerType: "consumer", ConsumerID: "a", Tokens: 77, WindowStart: &opened},
				}).Error)
			}
			saveOneLimit(t, s, "l", PlacedLimit{ResetUsage: tc.reset, NewWindowTakesShorterCost: true, Config: tables.LimitConfig{CalendarAligned: tc.aligned, Windows: tc.save}})
			got := map[string]used{}
			for period, w := range windowsOf(t, s, "l") {
				var counters []tables.TableLimitCounter
				require.NoError(t, db.Where("window_id = ?", w.ID).Order("consumer_id").Find(&counters).Error)
				if held[w.ID] {
					require.Len(t, counters, 2)
					require.Equal(t, int64(20), counters[0].Tokens, "a window that was there keeps its own count")
					require.Equal(t, int64(77), counters[1].Tokens, "another consumer's count")
					continue
				}
				got[period] = used{}
				if len(counters) == 0 {
					continue
				}
				require.Len(t, counters, 1)
				got[period] = used{counters[0].Cost, counters[0].Tokens, counters[0].Requests}
				if got[period] != (used{}) {
					require.NotNil(t, counters[0].UsageResetAt)
					require.WithinDuration(t, opened, *counters[0].UsageResetAt, 0, "since when it counts")
					require.Equal(t, "rl", *counters[0].V2RateLimitID, "the rate limit the older requests name")
					require.Equal(t, got[period].cost != 0, counters[0].V2BudgetID != nil)
				}
				if !tc.aligned {
					require.WithinDuration(t, w.CreatedAt, *counters[0].WindowStart, 0, "the new window's own period")
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestACapMovedToAStoredWindowTakesTheHigherCount checks a token or request cap that moves to a window the limit has
// takes the owner's usage of its kind along when the window counted less, as one whose counter was made for another
// kind of cap alone has, and leaves the window's period and its other counts as they are, unless the save makes that
// period shorter and it is over: the usage then counts in the current one, alone.
func TestACapMovedToAStoredWindowTakesTheHigherCount(t *testing.T) {
	onEachLimitStore(t, testACapMovedToAStoredWindowTakesTheHigherCount)
}

// testACapMovedToAStoredWindowTakesTheHigherCount is TestACapMovedToAStoredWindowTakesTheHigherCount on one store.
func testACapMovedToAStoredWindowTakesTheHigherCount(t *testing.T, s *RDBConfigStore) {
	n, db, now := int64(1000), s.DB(), time.Now().UTC().Truncate(time.Microsecond)
	dayBegan, made := now.Add(-3*time.Hour), now.Add(-51*time.Hour)
	for _, tc := range []struct {
		name          string
		was           string                    // the day window's period before the save, a day when empty
		held          *tables.TableLimitCounter // the owner's counter of the day window before the save
		want          tables.TableLimitCounter
		wantDayStarts time.Time
	}{
		{name: "it counted requests only", held: &tables.TableLimitCounter{Cost: 2, Requests: 3, WindowStart: &dayBegan, UsageResetAt: &dayBegan, V2BudgetID: new("b")}, want: tables.TableLimitCounter{Cost: 2, Tokens: 20, Requests: 3, UsageResetAt: &dayBegan, V2BudgetID: new("b")}, wantDayStarts: dayBegan},
		{name: "it counted more", held: &tables.TableLimitCounter{Tokens: 50, Requests: 3, WindowStart: &dayBegan}, want: tables.TableLimitCounter{Tokens: 50, Requests: 3}, wantDayStarts: dayBegan},
		{name: "it counted nothing", want: tables.TableLimitCounter{Tokens: 20}, wantDayStarts: made.Add(48 * time.Hour)},
		{name: "its period is made shorter and is over", was: "1M", held: &tables.TableLimitCounter{Cost: 2, Tokens: 50, Requests: 7, WindowStart: &made, V2BudgetID: new("b")}, want: tables.TableLimitCounter{Tokens: 20, UsageResetAt: &dayBegan, V2BudgetID: new("b")}, wantDayStarts: dayBegan},
		{name: "its period is made shorter and goes on", was: "1M", held: &tables.TableLimitCounter{Cost: 2, Requests: 7, WindowStart: &dayBegan, UsageResetAt: &dayBegan, V2BudgetID: new("b")}, want: tables.TableLimitCounter{Cost: 2, Tokens: 20, Requests: 7, UsageResetAt: &dayBegan, V2BudgetID: new("b")}, wantDayStarts: dayBegan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return s.DeleteOwnerLimits(context.Background(), tx, "global", "") }))
				require.NoError(t, db.Where("1 = 1").Delete(&tables.TableLimitCounter{}).Error)
			})
			require.NoError(t, db.Create(&tables.TableLimit{ID: "l", Scope: "global", Model: tables.ModelConfigAllModels, CreatedAt: made, UpdatedAt: now}).Error)
			require.NoError(t, db.Create([]tables.TableLimitWindow{
				{ID: "hour", LimitID: "l", ResetPeriod: "1h", MaxTokens: &n, CreatedAt: made},
				{ID: "day", LimitID: "l", ResetPeriod: cmp.Or(tc.was, "1d"), MaxRequests: &n, CreatedAt: made},
			}).Error)
			require.NoError(t, db.Create(&tables.TableLimitCounter{WindowID: "hour", Tokens: 20, WindowStart: &now}).Error)
			if tc.held != nil {
				held := *tc.held
				held.WindowID = "day"
				require.NoError(t, db.Create(&held).Error)
			}
			saveOneLimit(t, s, "l", PlacedLimit{Config: tables.LimitConfig{Windows: []tables.LimitWindowConfig{{ID: "day", Reset: "1d", Tokens: &n, Requests: &n}}}})
			var got tables.TableLimitCounter
			require.NoError(t, db.First(&got, "window_id = ?", "day").Error)
			require.Equal(t, []any{tc.want.Cost, tc.want.Tokens, tc.want.Requests}, []any{got.Cost, got.Tokens, got.Requests})
			require.WithinDuration(t, tc.wantDayStarts, *got.WindowStart, 0)
			if tc.want.UsageResetAt != nil {
				require.NotNil(t, got.UsageResetAt)
				require.WithinDuration(t, *tc.want.UsageResetAt, *got.UsageResetAt, 0, "it was cleared when it was")
				require.Equal(t, tc.want.V2BudgetID, got.V2BudgetID)
			}
		})
	}
}

// TestARaiseEndsWithItsCostCap checks a save that takes the cost cap off a window it keeps for a token cap ends every
// consumer's raise of it, so a cost cap set there later is not raised.
func TestARaiseEndsWithItsCostCap(t *testing.T) {
	onEachLimitStore(t, testARaiseEndsWithItsCostCap)
}

// testARaiseEndsWithItsCostCap is TestARaiseEndsWithItsCostCap on one store.
func testARaiseEndsWithItsCostCap(t *testing.T, s *RDBConfigStore) {
	n, ctx := int64(1000), context.Background()
	id := saveOneLimit(t, s, "", everyModel(tables.LimitWindowConfig{Reset: "1d", Cost: new(10.0), Tokens: &n}))
	window := windowsOf(t, s, id)["1d"].ID
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		return errors.Join(s.SaveLimitOverride(ctx, tx, &tables.TableLimitOverride{WindowID: window, Amount: 100, Mode: tables.BudgetOverrideModeForever}),
			s.SaveLimitOverride(ctx, tx, &tables.TableLimitOverride{WindowID: window, ConsumerType: "consumer", ConsumerID: "a", Amount: 50, Mode: tables.BudgetOverrideModeForever}))
	}))
	raises := func() (n int64) {
		require.NoError(t, s.DB().Model(&tables.TableLimitOverride{}).Where("window_id = ?", window).Count(&n).Error)
		return n
	}
	saveOneLimit(t, s, id, everyModel(tables.LimitWindowConfig{ID: window, Reset: "1d", Cost: new(20.0)}))
	require.EqualValues(t, 2, raises(), "another cap keeps them")
	saveOneLimit(t, s, id, everyModel(tables.LimitWindowConfig{ID: window, Reset: "1d", Tokens: &n}))
	require.Zero(t, raises())
}

// TestASaveMakesLimitsUnderTheIDsItsCallerChose checks a limit and its windows are made under given IDs only when the
// save says so, that an ID somebody has is refused and changes nothing of theirs, and that a window made again
// under its old ID starts without the usage it had.
func TestASaveMakesLimitsUnderTheIDsItsCallerChose(t *testing.T) {
	onEachLimitStore(t, testASaveMakesLimitsUnderTheIDsItsCallerChose)
}

// testASaveMakesLimitsUnderTheIDsItsCallerChose is TestASaveMakesLimitsUnderTheIDsItsCallerChose on one store.
func testASaveMakesLimitsUnderTheIDsItsCallerChose(t *testing.T, s *RDBConfigStore) {
	ctx := context.Background()
	chosen := func(id string, l PlacedLimit) PlacedLimit {
		l.NewID, l.NewWindowsTakeTheirIDs = id, true
		return l
	}
	try := func(owner string, l PlacedLimit) error {
		return s.DB().Transaction(func(tx *gorm.DB) error {
			return s.SaveOwnerLimits(ctx, tx, "virtual_key", owner, []PlacedLimit{l})
		})
	}
	require.Equal(t, "mc-1", saveOneLimit(t, s, "", chosen("mc-1", everyModel(costWindow("b-1", "1d", 10), costWindow("", "1w", 20)))))
	mine := windowsOf(t, s, "mc-1")
	require.Equal(t, "b-1", mine["1d"].ID)
	require.NotEmpty(t, mine["1w"].ID)
	require.Nil(t, mine["1d"].UsageResetAt)

	plain := everyModel(costWindow("b-2", "1d", 1))
	require.ErrorIs(t, try("k1", plain), ErrLimitWindowNotFound, "not asked for")
	for name, l := range map[string]PlacedLimit{
		"the limit's ID": chosen("mc-1", everyModel(costWindow("b-2", "1d", 1))),
		"a window's ID":  chosen("mc-2", everyModel(costWindow("b-1", "1d", 1))),
	} {
		err := try("k1", l)
		require.ErrorIs(t, err, ErrLimitIDTaken, name)
		require.ErrorIs(t, err, ErrAlreadyExists, name)
		require.NotErrorIs(t, err, ErrLimitPlaceTaken, name)
	}
	err := s.DB().Transaction(func(tx *gorm.DB) error {
		_, err := s.SaveLimit(ctx, tx, "global", "", "", chosen("mc-3", everyModel(costWindow("b-3", "1d", 1))))
		return err
	})
	require.ErrorIs(t, err, ErrLimitPlaceTaken, "a taken place is not a taken ID")
	require.Equal(t, mine, windowsOf(t, s, "mc-1"))
	var limits int64
	require.NoError(t, s.DB().Model(&tables.TableLimit{}).Count(&limits).Error)
	require.Equal(t, int64(1), limits)

	// The save adds and removes windows of a limit that is there.
	require.Equal(t, "mc-1", saveOneLimit(t, s, "mc-1", chosen("ignored", everyModel(costWindow("b-4", "1d", 10)))))
	require.Equal(t, "b-4", windowsOf(t, s, "mc-1")["1d"].ID)

	require.NoError(t, s.DB().Create([]tables.TableLimitCounter{{WindowID: "b-1", Cost: 9}, {WindowID: "b-4", Cost: 5, WindowStart: new(time.Now().UTC())}}).Error)
	again := chosen("", everyModel(costWindow("b-4", "1d", 10), costWindow("b-1", "1M", 20)))
	saveOneLimit(t, s, "mc-1", again)
	require.NotNil(t, windowsOf(t, s, "mc-1")["1M"].UsageResetAt, "what is left of the old window is cleared on every node")
	saveOneLimit(t, s, "mc-1", chosen("", everyModel(costWindow("b-4", "1d", 10))))
	again.NewWindowTakesShorterCost = true
	saveOneLimit(t, s, "mc-1", again)
	var counter tables.TableLimitCounter
	require.NoError(t, s.DB().Where("window_id = ?", "b-1").Take(&counter).Error)
	require.Equal(t, 5.0, counter.Cost)
	require.WithinDuration(t, *windowsOf(t, s, "mc-1")["1M"].UsageResetAt, *counter.UsageResetAt, 0, "so the reset does not clear it")
}
