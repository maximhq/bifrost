package configstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// onEachLimitStore runs test on a SQLite store with the limit tables and on a migrated PostgreSQL one,
// which is skipped when no server answers.
func onEachLimitStore(t *testing.T, test func(t *testing.T, s *RDBConfigStore)) {
	t.Run("sqlite", func(t *testing.T) {
		s := setupRDBTestStore(t)
		require.NoError(t, s.DB().AutoMigrate(&tables.TableLimit{}, &tables.TableLimitWindow{}, &tables.TableLimitOverride{}))
		test(t, s)
	})
	t.Run("postgres", func(t *testing.T) { test(t, setupPostgresDeadlockStore(t)) })
}

// saveLimits saves the limits of owner "p1" in a transaction of its own and returns its windows by period.
func saveLimits(t *testing.T, s *RDBConfigStore, resetUsage bool, limits ...PlacedLimit) map[string]tables.TableLimitWindow {
	t.Helper()
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		return s.SaveOwnerLimits(context.Background(), tx, "access_profile", "p1", limits, resetUsage)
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
		return s.SaveOwnerLimits(ctx, tx, "access_profile", "p2", []PlacedLimit{everyModel(costWindow("", "1h", 1))}, false)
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
			return s.SaveOwnerLimits(ctx, tx, "access_profile", "p1", limits, false)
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
