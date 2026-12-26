package configstore

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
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

// The owner's own raise is set and cleared on the cost cap as a budget, which keeps its cap, usage and period, and belongs
// to nobody else. One for a number of periods counts from the start of the period open now, on the grid the limit is on.
func TestAnOwnersRaiseIsSetOnItsCostCap(t *testing.T) {
	onEachLimitStore(t, testAnOwnersRaiseIsSetOnItsCostCap)
}

// testAnOwnersRaiseIsSetOnItsCostCap is TestAnOwnersRaiseIsSetOnItsCostCap on one store.
func testAnOwnersRaiseIsSetOnItsCostCap(t *testing.T, s *RDBConfigStore) {
	ctx, tokens, now := context.Background(), int64(500), time.Now().UTC().Truncate(time.Microsecond)
	for _, aligned := range []bool{false, true} {
		limit := everyModel(costWindow("", "1d", 100), tables.LimitWindowConfig{Reset: "1h", Tokens: &tokens})
		limit.Config.CalendarAligned = aligned
		windows := saveLimits(t, s, false, limit)
		day := windows["1d"]
		created, start := now.Add(-50*time.Hour), now.Add(-2*time.Hour)
		if aligned {
			start = tables.GetCalendarPeriodStart("1d", now, tables.QuarterStartNotApplicable)
		}
		require.NoError(t, s.DB().Model(&day).UpdateColumn("created_at", created).Error)
		require.NoError(t, s.DB().Create(&tables.TableLimitCounter{WindowID: day.ID, Cost: 40, WindowStart: &start}).Error)

		saved, err := s.UpdateOwnerOverride(ctx, day.ID, func(b *tables.TableBudget) error {
			require.Equal(t, []float64{100, 40}, []float64{b.MaxLimit, b.CurrentUsage})
			return b.SetOverride(25, tables.BudgetOverrideModeCycles, 4)
		})
		require.NoError(t, err)
		require.Equal(t, []any{100.0, 40.0, 25.0, 4, 4}, []any{saved.MaxLimit, saved.CurrentUsage, saved.OverrideAmount, saved.OverrideCyclesRemaining, saved.OverrideCyclesTotal})
		require.WithinDuration(t, start, *saved.OverrideAnchorReset, 0, "aligned %v", aligned)
		var row tables.TableLimitOverride
		require.NoError(t, s.DB().Where("window_id = ?", day.ID).First(&row).Error)
		require.Equal(t, []any{"", "", 25.0, 4}, []any{row.ConsumerType, row.ConsumerID, row.Amount, row.CyclesTotal})

		refusal := errors.New("no")
		_, err = s.UpdateOwnerOverride(ctx, day.ID, func(b *tables.TableBudget) error {
			require.Equal(t, 25.0, b.OverrideAmount, "the raise it has")
			b.ClearOverride()
			return refusal
		})
		require.ErrorIs(t, err, refusal)
		require.NoError(t, s.DB().Where("window_id = ?", day.ID).First(&tables.TableLimitOverride{}).Error, "a refused change saves nothing")

		saved, err = s.UpdateOwnerOverride(ctx, day.ID, func(b *tables.TableBudget) error { b.ClearOverride(); return nil })
		require.NoError(t, err)
		require.False(t, saved.HasActiveOverride())
		require.ErrorIs(t, s.DB().Where("window_id = ?", day.ID).First(&tables.TableLimitOverride{}).Error, gorm.ErrRecordNotFound)

		raise := func(b *tables.TableBudget) error { return b.SetOverride(1, tables.BudgetOverrideModeForever, 0) }
		for _, id := range []string{windows["1h"].ID, "gone"} {
			_, err = s.UpdateOwnerOverride(ctx, id, raise)
			require.ErrorIs(t, err, ErrNotFound)
		}
		saveLimits(t, s, false)
	}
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

// saveModelConfig saves a global model config as a limit in a transaction of its own.
func saveModelConfig(t *testing.T, s *RDBConfigStore, mc *tables.TableModelConfig, edit ModelConfigLimitEdit, create bool) *tables.TableModelConfig {
	t.Helper()
	var saved *tables.TableModelConfig
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) (err error) {
		saved, err = SaveModelConfigLimit(context.Background(), s, tx, mc, edit, create)
		return err
	}))
	return saved
}

// TestAModelConfigStoredAsALimit checks a global model config is saved to and read from the limit tables with the budgets
// and rate limit it was given, by every read there is, and writes none of the tables that held them before.
func TestAModelConfigStoredAsALimit(t *testing.T) {
	onEachLimitStore(t, testAModelConfigStoredAsALimit)
}

// testAModelConfigStoredAsALimit is TestAModelConfigStoredAsALimit on one store.
func testAModelConfigStoredAsALimit(t *testing.T, s *RDBConfigStore) {
	ctx, openai, day := context.Background(), "openai", "1d"
	tokens := int64(5000)
	budgets := func(b ...tables.TableBudget) *[]tables.TableBudget { return &b }
	mc := &tables.TableModelConfig{ID: "mc-1", ModelName: "*", Provider: &openai}
	saved := saveModelConfig(t, s, mc, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{
		Budgets:   budgets(tables.TableBudget{MaxLimit: 10, ResetDuration: "1d"}, tables.TableBudget{MaxLimit: 100, ResetDuration: "1w"}),
		RateLimit: &tables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &day},
	}}, true)
	require.Equal(t, "mc-1", saved.ID)
	require.Equal(t, "global", saved.Scope)
	require.Len(t, saved.Budgets, 2)
	require.Equal(t, []string{"1d", "1w"}, []string{saved.Budgets[0].ResetDuration, saved.Budgets[1].ResetDuration}, "in the order given")
	require.Equal(t, "mc-1", *saved.Budgets[0].ModelConfigID)
	require.Equal(t, "mc-1", *saved.RateLimitID)

	dayID, weekID := saved.Budgets[0].ID, saved.Budgets[1].ID
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	require.NoError(t, s.DB().Create(&[]tables.TableLimitCounter{
		{WindowID: dayID, Cost: 4, Tokens: 300, Requests: 2, WindowStart: &start}, {WindowID: weekID, Cost: 6, WindowStart: &start},
		{WindowID: dayID, ConsumerType: "x", ConsumerID: "1", Cost: 99, WindowStart: &start},
	}).Error)

	byID, err := s.GetModelConfigByID(ctx, "mc-1")
	require.NoError(t, err)
	require.Equal(t, []any{4.0, 6.0, int64(300)}, []any{byID.Budgets[0].CurrentUsage, byID.Budgets[1].CurrentUsage, byID.RateLimit.TokenCurrentUsage})
	byPlace, err := s.GetModelConfig(ctx, "global", nil, "*", &openai)
	require.NoError(t, err)
	require.Equal(t, byID, byPlace)
	_, err = s.GetModelConfig(ctx, "global", nil, "*", nil)
	require.ErrorIs(t, err, ErrNotFound)
	for name, read := range map[string]func() ([]tables.TableModelConfig, error){
		"all":      func() ([]tables.TableModelConfig, error) { return s.GetModelConfigs(ctx) },
		"provider": func() ([]tables.TableModelConfig, error) { return s.GetProviderGovernanceModelConfigs(ctx) },
		"page": func() ([]tables.TableModelConfig, error) {
			page, total, err := s.GetModelConfigsPaginated(ctx, ModelConfigsQueryParams{Provider: "openai", Scopes: []string{"global"}, Search: "*"})
			require.EqualValues(t, 1, total)
			return page, err
		},
	} {
		got, err := read()
		require.NoError(t, err, name)
		require.Equal(t, []tables.TableModelConfig{*byID}, got, name)
	}
	listed, err := s.GetBudgets(ctx)
	require.NoError(t, err)
	require.Equal(t, byID.Budgets, listed)
	rates, err := s.GetRateLimits(ctx)
	require.NoError(t, err)
	require.Equal(t, []tables.TableRateLimit{*byID.RateLimit}, rates)

	t.Run("a reset clears the windows that cap cost alone", func(t *testing.T) {
		requests, hour := int64(50), "1h"
		saveModelConfig(t, s, byID, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{RateLimit: &tables.TableRateLimit{
			TokenMaxLimit: &tokens, TokenResetDuration: &day, RequestMaxLimit: &requests, RequestResetDuration: &hour}}}, false)
		hourly := windowsOf(t, s, "mc-1")["1h"]
		require.NoError(t, s.DB().Save(&tables.TableLimitCounter{WindowID: hourly.ID, Requests: 9, WindowStart: &start}).Error)
		got := saveModelConfig(t, s, byID, ModelConfigLimitEdit{ResetUsage: true, V2LimitEdit: tables.V2LimitEdit{
			Budgets: budgets(tables.TableBudget{ID: dayID, MaxLimit: 20, ResetDuration: "1d"}, tables.TableBudget{MaxLimit: 500, ResetDuration: "1M"})}}, false)
		require.Equal(t, []any{dayID, 20.0, 0.0, 0.0}, []any{got.Budgets[0].ID, got.Budgets[0].MaxLimit, got.Budgets[0].CurrentUsage, got.Budgets[1].CurrentUsage})
		require.Zero(t, got.RateLimit.TokenCurrentUsage, "the tokens of a day share its window with the cost")
		require.EqualValues(t, 9, got.RateLimit.RequestCurrentUsage)
	})
	t.Run("one without a cap is gone", func(t *testing.T) {
		require.Nil(t, saveModelConfig(t, s, byID, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(), RateLimit: &tables.TableRateLimit{}}}, false))
		_, err := s.GetModelConfigByID(ctx, "mc-1")
		require.ErrorIs(t, err, ErrNotFound)
		require.ErrorIs(t, s.DB().Transaction(func(tx *gorm.DB) error {
			_, err := SaveModelConfigLimit(ctx, s, tx, byID, ModelConfigLimitEdit{}, false)
			return err
		}), ErrNotFound)
	})
	t.Run("deleted", func(t *testing.T) {
		saveModelConfig(t, s, mc, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(tables.TableBudget{MaxLimit: 1, ResetDuration: "1d"})}}, true)
		require.NoError(t, s.DeleteModelConfig(ctx, "mc-1"))
		require.ErrorIs(t, s.DeleteModelConfig(ctx, "mc-1"), ErrNotFound)
		require.Empty(t, windowsOf(t, s, "mc-1"))
	})
	for _, model := range []any{&tables.TableModelConfig{}, &tables.TableBudget{}, &tables.TableRateLimit{}} {
		var rows int64
		require.NoError(t, s.DB().Model(model).Count(&rows).Error)
		require.Zero(t, rows, "%T", model)
	}
}

// TestAPeriodThatEndedReadsAsUnused checks the usage last saved is shown for as long as its period lasts: once the next one
// has begun it reads as none, whether or not a node has saved the new period.
func TestAPeriodThatEndedReadsAsUnused(t *testing.T) {
	onEachLimitStore(t, testAPeriodThatEndedReadsAsUnused)
}

// testAPeriodThatEndedReadsAsUnused is TestAPeriodThatEndedReadsAsUnused on one store.
func testAPeriodThatEndedReadsAsUnused(t *testing.T, s *RDBConfigStore) {
	ctx, now := context.Background(), time.Now().UTC().Truncate(time.Second)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	made := now.Add(-50 * time.Hour)
	for _, tc := range []struct {
		name, period string
		calendar     bool
		began        time.Time
		used         float64
		start        time.Time
	}{
		{"a day, now", "1d", false, made.Add(48 * time.Hour), 4, made.Add(48 * time.Hour)},
		{"a day, ended", "1d", false, made.Add(24 * time.Hour), 0, made.Add(48 * time.Hour)},
		{"a day longer than the one it began in", "1w", false, made.Add(48 * time.Hour), 4, made.Add(48 * time.Hour)},
		{"never", "never", false, made, 4, made},
		{"a calendar day, now", "1d", true, today, 4, today},
		{"a calendar day, ended", "1d", true, today.Add(-24 * time.Hour), 0, today},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := &tables.TableModelConfig{ID: "mc", ModelName: "*", CalendarAligned: tc.calendar}
			saved := saveModelConfig(t, s, mc, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: &[]tables.TableBudget{{MaxLimit: 10, ResetDuration: tc.period}}}}, true)
			window := saved.Budgets[0].ID
			require.NoError(t, s.DB().Model(&tables.TableLimitWindow{}).Where("id = ?", window).UpdateColumn("created_at", made).Error)
			require.NoError(t, s.DB().Create(&tables.TableLimitCounter{WindowID: window, Cost: 4, WindowStart: &tc.began, UsageResetAt: &tc.began}).Error)
			got, err := s.GetModelConfigByID(ctx, "mc")
			require.NoError(t, err)
			require.Equal(t, tc.used, got.Budgets[0].CurrentUsage)
			require.WithinDuration(t, tc.start, got.Budgets[0].LastReset, 0)
			require.NoError(t, s.DeleteModelConfig(ctx, "mc"))
		})
	}
}

// TestAVirtualKeysLimits checks every read of model configs gives a virtual key's limits, its own and those on a provider
// and a model, to the callers that may see the key, that the key's calendar switch reaches all of them, and that they go
// with the key while another key's stay.
func TestAVirtualKeysLimits(t *testing.T) {
	onEachLimitStore(t, testAVirtualKeysLimits)
}

// testAVirtualKeysLimits is TestAVirtualKeysLimits on one store.
func testAVirtualKeysLimits(t *testing.T, s *RDBConfigStore) {
	ctx, scope, openai := context.Background(), tables.ModelConfigScopeVirtualKey, "openai"
	limit := func(id, key, model string, provider *string) *tables.TableModelConfig {
		return &tables.TableModelConfig{ID: id, Scope: scope, ScopeID: &key, ModelName: model, Provider: provider}
	}
	daily := ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: &[]tables.TableBudget{{MaxLimit: 10, ResetDuration: "1d"}}}}
	require.ErrorIs(t, s.DB().Transaction(func(tx *gorm.DB) error {
		_, err := SaveModelConfigLimit(ctx, s, tx, limit("gone", "gone", "*", nil), daily, true)
		return err
	}), ErrNotFound, "a key that is not there gets none")
	for _, id := range []string{"ci", "app"} {
		require.NoError(t, s.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}))
		saveModelConfig(t, s, limit(id+"-own", id, "*", nil), daily, true)
	}
	saveModelConfig(t, s, limit("ci-openai", "ci", "*", &openai), daily, true)
	saveModelConfig(t, s, limit("ci-model", "ci", "gpt-4o", &openai), daily, true)

	ids := func(configs []tables.TableModelConfig, err error) []string {
		require.NoError(t, err)
		var out []string
		for i := range configs {
			require.Len(t, configs[i].Budgets, 1)
			out = append(out, configs[i].ID)
		}
		slices.Sort(out)
		return out
	}
	ofCI, all := []string{"ci-model", "ci-openai", "ci-own"}, []string{"app-own", "ci-model", "ci-openai", "ci-own"}
	require.Equal(t, ofCI, ids(s.GetModelConfigsByScopeAndScopeIDs(ctx, scope, []string{"ci", "ci", "gone"})))
	require.Equal(t, all, ids(s.GetModelConfigs(ctx)))
	page := func(ctx context.Context, params ModelConfigsQueryParams) []string {
		configs, total, err := s.GetModelConfigsPaginated(ctx, params)
		require.EqualValues(t, len(configs), total)
		return ids(configs, err)
	}
	require.Equal(t, ofCI, page(ctx, ModelConfigsQueryParams{Scope: scope, ScopeID: "ci"}))
	require.Empty(t, page(ctx, ModelConfigsQueryParams{Scopes: []string{"global"}}))
	seesApp := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB {
		return db.Where("governance_model_configs.scope = ? AND governance_model_configs.scope_id = ?", scope, "app")
	})
	require.Equal(t, []string{"app-own"}, page(seesApp, ModelConfigsQueryParams{}))
	at, err := s.GetModelConfig(ctx, scope, schemas.Ptr("ci"), "gpt-4o", &openai)
	require.NoError(t, err)
	require.Equal(t, "ci-model", at.ID)

	aligned := func() []string {
		var on []string
		require.NoError(t, s.DB().Model(&tables.TableLimit{}).Where("calendar_aligned").Order("id").Pluck("id", &on).Error)
		return on
	}
	for _, on := range []bool{true, false} {
		require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error { return SwitchOwnerLimitsCalendar(ctx, tx, scope, "ci", on) }))
		if on {
			require.Equal(t, ofCI, aligned())
		} else {
			require.Empty(t, aligned())
		}
	}

	require.NoError(t, s.DeleteVirtualKey(ctx, "ci"))
	require.Equal(t, []string{"app-own"}, ids(s.GetModelConfigs(ctx)))
	var windows int64
	require.NoError(t, s.DB().Model(&tables.TableLimitWindow{}).Count(&windows).Error)
	require.EqualValues(t, 1, windows)
}

// TestPagesOfModelConfigsHoldLimitsAndRowsOnce checks the pages of the model config list give every config of either
// table once, newest first, and count them all.
func TestPagesOfModelConfigsHoldLimitsAndRowsOnce(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		ctx, now := context.Background(), time.Now().UTC().Truncate(time.Second)
		var want []string
		for i := range 7 {
			id, model, at := "config-"+strconv.Itoa(i), "model-"+strconv.Itoa(i), now.Add(-time.Duration(i/2)*time.Minute)
			if i%2 == 0 {
				saveModelConfig(t, s, &tables.TableModelConfig{ID: id, ModelName: model}, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: &[]tables.TableBudget{{MaxLimit: 1, ResetDuration: "1d"}}}}, true)
				require.NoError(t, s.DB().Model(&tables.TableLimit{}).Where("id = ?", id).UpdateColumn("created_at", at).Error)
			} else {
				project := "p"
				require.NoError(t, s.DB().Create(&tables.TableModelConfig{ID: id, ModelName: model, Scope: "project", ScopeID: &project, CreatedAt: at}).Error)
			}
			want = append(want, id)
		}
		// Two of one time come by ID, the higher first.
		want[0], want[1], want[2], want[3], want[4], want[5] = want[1], want[0], want[3], want[2], want[5], want[4]
		var got []string
		for offset := 0; offset < 9; offset += 3 {
			page, total, err := s.GetModelConfigsPaginated(ctx, ModelConfigsQueryParams{Limit: 3, Offset: offset})
			require.NoError(t, err)
			require.EqualValues(t, 7, total)
			for _, mc := range page {
				got = append(got, mc.ID)
			}
		}
		require.Equal(t, want, got)
		page, total, err := s.GetModelConfigsPaginated(ctx, ModelConfigsQueryParams{Scope: "project", ScopeID: "p"})
		require.NoError(t, err)
		require.EqualValues(t, 3, total)
		require.Len(t, page, 3)
	})
}

// TestARegisteredOwnersKeptRowsAreInNoList checks an owner a build adds with RegisterLimitOwner: its limit is one with
// windows, the budgets and the rate limit its rows still name are read by no list, and an owner that takes one of their
// IDs gets it empty. The rate limit is in the lists until the build made the limit from it.
func TestARegisteredOwnersKeptRowsAreInNoList(t *testing.T) {
	const clubs = "clubs"
	owners, kept := slices.Clone(limitOwners), registeredKeptLimits
	t.Cleanup(func() { limitOwners, registeredKeptLimits = owners, kept })
	require.False(t, OwnerLimitIsStored("club"))
	require.False(t, ShownAsBudgets("club"))
	RegisterLimitOwner("club", "business_unit_id")
	RegisterLimitOwner("club", "business_unit_id")
	require.Len(t, limitOwners, len(owners)+1, "an owner is registered once")
	RegisterKeptLimits(KeptLimits{Migration: "convert_clubs", RateLimits: []string{clubs}})
	require.True(t, OwnerLimitIsStored("club"))
	require.True(t, ShownAsBudgets("club"))

	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		lists := func() (budgets, rates []string) {
			bs, err := store.GetBudgets(ctx)
			require.NoError(t, err)
			for _, b := range bs {
				budgets = append(budgets, b.ID)
			}
			rs, err := store.GetRateLimits(ctx)
			require.NoError(t, err)
			for _, r := range rs {
				rates = append(rates, r.ID)
			}
			return budgets, rates
		}
		s.budget("b-alone", "1d", 1, 0, time.Hour)
		s.budget("b-club", "1d", 5, 2, time.Hour)
		require.NoError(t, db.Table("governance_budgets").Where("id = ?", "b-club").Update("business_unit_id", "chess").Error)
		s.rate("r-alone", "1d", 0, "", 0, time.Hour)
		s.rate("r-club", "1d", 30, "", 0, time.Hour)
		budgets, rates := lists()
		require.Equal(t, []string{"b-alone"}, budgets)
		require.ElementsMatch(t, []string{"r-alone", "r-club"}, rates, "no club names a rate limit whose limit was made yet")

		type club struct {
			ID          string `gorm:"primaryKey;type:varchar(255)"`
			RateLimitID *string
		}
		require.NoError(t, db.AutoMigrate(&club{}))
		t.Cleanup(func() { _ = db.Migrator().DropTable(clubs) })
		require.NoError(t, db.Create(&club{ID: "chess", RateLimitID: new("r-club")}).Error)
		require.NoError(t, RunSingleMigration(ctx, nil, raw, testMigrationLogger, &migrator.Migration{ID: "convert_clubs", Migrate: func(*gorm.DB) error { return nil }}))
		require.NoError(t, FollowKeptLimits(ctx, raw))
		budgets, rates = lists()
		require.Equal(t, []string{"b-alone"}, budgets)
		require.Equal(t, []string{"r-alone"}, rates)

		// The limit of an owner a build adds is shown with budgets that name that owner.
		limit := &tables.TableLimit{ID: "l-club", Scope: "club", ScopeID: new("chess"), Model: "*"}
		require.NoError(t, db.Create(limit).Error)
		require.NoError(t, db.Omit("Limit").Create(&tables.TableLimitWindow{ID: "w-club", LimitID: limit.ID, ResetPeriod: "1d", MaxCost: new(5.0)}).Error)
		shown, err := ShownOwnerLimits(ctx, raw, "club", []string{"chess", "go"})
		require.NoError(t, err)
		require.Len(t, shown, 1)
		require.Len(t, shown["chess"].Budgets, 1)
		require.Equal(t, []any{"w-club", new("chess")}, []any{shown["chess"].Budgets[0].ID, shown["chess"].Budgets[0].BusinessUnitID})

		require.NoError(t, ReleaseKeptLimits(ctx, raw, []string{"b-club"}, []string{"r-club"}))
		budgets, rates = lists()
		require.ElementsMatch(t, []string{"b-alone", "b-club", "w-club"}, budgets, "the limit is in the lists as what shows it")
		require.ElementsMatch(t, []string{"r-alone", "r-club"}, rates)
		released, err := store.GetBudget(ctx, "b-club")
		require.NoError(t, err)
		require.Zero(t, released.CurrentUsage)
		require.Nil(t, released.BusinessUnitID)
	})
}

// TestAPageOfModelConfigsReadsOnlyItsLimits checks Postgres reads a page of the model config list in the order of an
// index, and no limit but the page's, for a caller whose visibility is restricted too, and one owner's by the index of
// their place.
func TestAPageOfModelConfigsReadsOnlyItsLimits(t *testing.T) {
	s, limits, now := setupPostgresDeadlockStore(t), make([]tables.TableLimit, 5000), time.Now().UTC()
	for i := range limits {
		limits[i] = tables.TableLimit{ID: "l-" + strconv.Itoa(i), Scope: "global", Model: "model-" + strconv.Itoa(i), CreatedAt: now.Add(time.Duration(i) * time.Second)}
	}
	require.NoError(t, s.DB().CreateInBatches(limits, 1000).Error)
	restricted := queryscope.WithQueryScope(context.Background(), func(q *gorm.DB) *gorm.DB {
		return q.Where("governance_model_configs.scope <> ?", "project")
	})
	pageOf := func(ctx context.Context, params ModelConfigsQueryParams) (pages, counts []string) {
		for _, plan := range postgresPlans(t, s.DB(), func(db *gorm.DB) error {
			traced := &RDBConfigStore{logger: testMigrationLogger}
			traced.db.Store(db)
			_, _, err := traced.GetModelConfigsPaginated(ctx, params)
			return err
		}) {
			if strings.Contains(plan, "UNION ALL") {
				pages = append(pages, plan)
			} else if strings.Contains(plan, "count(*)") {
				counts = append(counts, plan)
			}
		}
		require.Len(t, pages, 1)
		require.Len(t, counts, 2)
		return pages, counts
	}
	for _, ctx := range []context.Context{context.Background(), restricted} {
		pages, counts := pageOf(ctx, ModelConfigsQueryParams{Limit: 25})
		require.Contains(t, pages[0], "Index Scan Backward using idx_limits_created_at_id on governance_limits")
		require.Equal(t, 1, strings.Count(pages[0], "on governance_limits"), pages[0])
		require.Equal(t, 1, strings.Count(strings.Join(counts, "\n"), "on governance_limits"), counts)
	}
	pages, _ := pageOf(restricted, ModelConfigsQueryParams{Scope: "global", ScopeID: "nobody"})
	require.Contains(t, pages[0], "idx_limit_place")
	require.Contains(t, pages[0], "'nobody'::text", pages[0])
}

// TestTheRowsOfAPageOfKeysAreLookedUp checks Postgres finds what a page of keys has by its indexes, at the upgrade and at a
// start with a config.json, and reads neither the budgets nor the limits of every other key for it.
func TestTheRowsOfAPageOfKeysAreLookedUp(t *testing.T) {
	s, now, cost, rows := setupPostgresDeadlockStore(t), time.Now().UTC(), 1.0, 5000
	keys, configs, budgets := make([]tables.TableVirtualKey, rows), make([]tables.TableVirtualKeyProviderConfig, rows), make([]tables.TableBudget, rows)
	limits, windows, made := make([]tables.TableLimit, rows), make([]tables.TableLimitWindow, rows), make([]tables.TableLimitV2Row, rows)
	for i := range rows {
		id, number := strconv.Itoa(i), uint(i+1)
		key := "key-" + id
		keys[i] = tables.TableVirtualKey{ID: key, Name: key, Value: *schemas.NewSecretVar("sk-bf-" + id)}
		configs[i] = tables.TableVirtualKeyProviderConfig{ID: number, VirtualKeyID: key, Provider: "openai"}
		budgets[i] = tables.TableBudget{ID: "b-" + id, MaxLimit: cost, ResetDuration: "1d", LastReset: now, ProviderConfigID: &number}
		limits[i] = tables.TableLimit{ID: "l-" + id, Scope: "virtual_key", ScopeID: &key, Model: "*"}
		windows[i] = tables.TableLimitWindow{ID: "w-" + id, LimitID: "l-" + id, ResetPeriod: "1d", MaxCost: &cost}
		made[i] = tables.TableLimitV2Row{Kind: tables.V2KindBudget, V2ID: "b-" + id, LimitID: "l-" + id, Link: tables.V2LinkVirtualKeyProvider}
	}
	db := s.DB().Omit(clause.Associations)
	for _, all := range []any{keys, configs, budgets, limits, windows, made} {
		require.NoError(t, db.CreateInBatches(all, 1000).Error)
	}
	for _, plan := range postgresPlans(t, s.DB(), func(db *gorm.DB) error {
		holders, err := keyHolders(db, []string{"key-1", "key-2", "none"})
		require.Len(t, holders, 2)
		owners, ownersErr := LimitScopeIDsOf(context.Background(), db, tables.ModelConfigScopeVirtualKey, []string{"l-1", "w-2", "b-3", "none"})
		require.ElementsMatch(t, []string{"key-1", "key-2", "key-3"}, owners)
		return errors.Join(err, ownersErr)
	}) {
		require.NotContains(t, plan, "Seq Scan", plan)
	}
}

// TestTheLimitsOfOwnersAreLookedUp checks Postgres finds the limits that a page of teams or customers shows, and those of the teams or customers a caller
// may see, by the index of a limit's place, and does not read the limits of all others for it.
func TestTheLimitsOfOwnersAreLookedUp(t *testing.T) {
	s, cost, rows := setupPostgresDeadlockStore(t), 1.0, 5000
	scopes := []string{tables.LimitScopeTeam, tables.LimitScopeCustomer}
	db := s.DB().Omit(clause.Associations).Session(&gorm.Session{})
	for _, scope := range scopes {
		limits, windows := make([]tables.TableLimit, rows), make([]tables.TableLimitWindow, rows)
		for i := range rows {
			owner := scope + "-" + strconv.Itoa(i)
			limits[i] = tables.TableLimit{ID: "l-" + owner, Scope: scope, ScopeID: &owner, Model: "*"}
			windows[i] = tables.TableLimitWindow{ID: "w-" + owner, LimitID: "l-" + owner, ResetPeriod: "1d", MaxCost: &cost}
		}
		require.NoError(t, db.CreateInBatches(limits, 1000).Error)
		require.NoError(t, db.CreateInBatches(windows, 1000).Error)
	}
	require.NoError(t, db.Create(&tables.TableTeam{ID: "team-1", Name: "team-1"}).Error)
	require.NoError(t, db.Create(&tables.TableCustomer{ID: "customer-1", Name: "customer-1"}).Error)
	for _, plan := range postgresPlans(t, s.DB(), func(db *gorm.DB) error {
		ctx := context.Background()
		teams := []tables.TableTeam{{ID: "team-1"}, {ID: "team-2"}}
		err := ShowTeamLimits(ctx, db, teams)
		require.Len(t, teams[1].Budgets, 1)
		customers := []tables.TableCustomer{{ID: "customer-1"}, {ID: "customer-2"}}
		err = errors.Join(err, ShowCustomerLimits(ctx, db, customers))
		require.Len(t, customers[1].Budgets, 1)
		for scope, visible := range map[string]*gorm.DB{tables.LimitScopeTeam: db.Model(&tables.TableTeam{}), tables.LimitScopeCustomer: db.Model(&tables.TableCustomer{})} {
			budgets, seen := BudgetsOfOwners(ctx, db, scope, visible.Select("id"))
			require.Len(t, budgets, 1)
			_, limited := RateLimitsOfOwners(ctx, db, scope, visible.Session(&gorm.Session{}).Select("id"))
			err = errors.Join(err, seen, limited)
		}
		return err
	}) {
		require.NotContains(t, plan, "Seq Scan on governance_limits", plan)
	}
}

// TestModelConfigsOfARegisteredScopeAreLimits checks the model configs of a scope a build registers are saved to and read
// from the limit tables under their owner, and that a caller who may see one owner's reads only that owner's, in the
// page, its total, by ID and in the lists of budgets and rate limits narrowed to them.
func TestModelConfigsOfARegisteredScopeAreLimits(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		tables.RegisterModelConfigScope("person")
		registered := limitModelConfigScopes
		t.Cleanup(func() { limitModelConfigScopes = registered })
		RegisterLimitModelConfigScope("person")
		RegisterLimitModelConfigScope("person")
		require.Equal(t, append(slices.Clone(registered), "person"), limitModelConfigScopes, "once")

		ctx, openai, day, tokens := context.Background(), "openai", "1d", int64(10)
		edit := ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: &[]tables.TableBudget{{MaxLimit: 1, ResetDuration: "1d"}},
			RateLimit: &tables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &day}}}
		alice, bob := "alice", "bob"
		saveModelConfig(t, s, &tables.TableModelConfig{ID: "mc-global", ModelName: "*", Provider: &openai}, edit, true)
		saveModelConfig(t, s, &tables.TableModelConfig{ID: "mc-bob", ModelName: "*", Provider: &openai, Scope: "person", ScopeID: &bob}, edit, true)
		saved := saveModelConfig(t, s, &tables.TableModelConfig{ID: "mc-alice", ModelName: "*", Provider: &openai, Scope: "person", ScopeID: &alice}, edit, true)
		require.Equal(t, []string{"person", "alice"}, []string{saved.Scope, *saved.ScopeID})
		// The row one of them was made from stays in the model config table and is not read.
		require.NoError(t, s.DB().Create(&tables.TableModelConfig{ID: "mc-alice", ModelName: "kept", Scope: "person", ScopeID: &alice}).Error)

		saved = saveModelConfig(t, s, saved, ModelConfigLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: &[]tables.TableBudget{{ID: saved.Budgets[0].ID, MaxLimit: 7, ResetDuration: "1d"}}}}, false)
		require.Equal(t, 7.0, saved.Budgets[0].MaxLimit)
		require.NotNil(t, saved.RateLimit, "what the edit leaves out stays")
		for owner, id := range map[*string]string{&alice: "mc-alice", &bob: "mc-bob", nil: "mc-global"} {
			scope := "person"
			if owner == nil {
				scope = "global"
			}
			got, err := s.GetModelConfig(ctx, scope, owner, "*", &openai)
			require.NoError(t, err)
			require.Equal(t, id, got.ID)
		}
		ofProviders, err := s.GetProviderGovernanceModelConfigs(ctx)
		require.NoError(t, err)
		require.Len(t, ofProviders, 1, "a provider's own limit is global")

		asAlice := queryscope.WithQueryScope(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("governance_model_configs.scope = 'global' OR governance_model_configs.scope_id = ?", "alice")
		})
		page, total, err := s.GetModelConfigsPaginated(asAlice, ModelConfigsQueryParams{})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		ids := []string{page[0].ID, page[1].ID}
		require.ElementsMatch(t, []string{"mc-global", "mc-alice"}, ids)
		_, err = s.GetModelConfigByID(asAlice, "mc-bob")
		require.ErrorIs(t, err, ErrNotFound)
		_, err = s.GetModelConfigByID(asAlice, "mc-alice")
		require.NoError(t, err)
		budgets, err := BudgetsOfLimits(asAlice, s.DB(), VisibleLimits(asAlice))
		require.NoError(t, err)
		rateLimits, err := RateLimitsOfLimits(asAlice, s.DB(), VisibleLimits(asAlice))
		require.NoError(t, err)
		require.Len(t, budgets, 2)
		require.Len(t, rateLimits, 2)
		all, total, err := s.GetModelConfigsPaginated(ctx, ModelConfigsQueryParams{Scope: "person"})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, all, 2)

		require.NoError(t, s.DeleteModelConfig(ctx, "mc-alice"))
		require.ErrorIs(t, s.DeleteModelConfig(ctx, "mc-alice"), ErrNotFound, "the kept row is no model config")
		var kept int64
		require.NoError(t, s.DB().Model(&tables.TableModelConfig{}).Where("id = ?", "mc-alice").Count(&kept).Error)
		require.EqualValues(t, 1, kept)
	})
}

// listedRows returns the IDs of the model configs, budgets and rate limits that store lists.
func listedRows(t *testing.T, store *RDBConfigStore) (configs, budgets, rates []string) {
	t.Helper()
	cs, err := store.GetModelConfigs(t.Context())
	require.NoError(t, err)
	for _, c := range cs {
		configs = append(configs, c.ID)
	}
	bs, err := store.GetBudgets(t.Context())
	require.NoError(t, err)
	for _, b := range bs {
		budgets = append(budgets, b.ID)
	}
	rs, err := store.GetRateLimits(t.Context())
	require.NoError(t, err)
	for _, r := range rs {
		rates = append(rates, r.ID)
	}
	return configs, budgets, rates
}

// TestAnOwnersOwnLimitIsNoModelConfig checks a scope a build adds with RegisterModelConfigOwner: what one of its owners
// allows on a model is a model config, in every read and to a delete, and what it allows as a whole or on a provider is
// none and only among the owner's own budgets and rate limits. A restricted caller reads the configs of the owners it may
// see. Everything an owner allows is read at once with OwnerLimitUses.
func TestAnOwnersOwnLimitIsNoModelConfig(t *testing.T) {
	scopes, owners := LimitModelConfigScopes(), modelConfigOwners()
	t.Cleanup(func() { limitModelConfigScopes, modelConfigOwnerTables = scopes, owners })
	require.False(t, ModelConfigsAreLimits("club"))
	tables.RegisterModelConfigScope("club")
	RegisterModelConfigOwner("club", "clubs")
	RegisterModelConfigOwner("club", "clubs")
	require.Equal(t, append(slices.Clone(scopes), "club"), LimitModelConfigScopes(), "a scope is registered once")
	require.True(t, LimitIsModelConfig("club", "gpt-4o"))
	require.False(t, LimitIsModelConfig("club", tables.ModelConfigAllModels))
	require.True(t, LimitIsModelConfig(tables.ModelConfigScopeGlobal, tables.ModelConfigAllModels))
	require.False(t, LimitIsModelConfig("nobody", "gpt-4o"), "a scope no build registered")

	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		ctx, db, now := t.Context(), s.DB(), time.Now().UTC().Truncate(time.Second)
		require.NoError(t, db.Create(&tables.TableProvider{Name: "openai"}).Error)
		limit := func(id, scope, owner, provider, model string) {
			t.Helper()
			row := &tables.TableLimit{ID: id, Scope: scope, Model: model, CreatedAt: now}
			if owner != "" {
				row.ScopeID = &owner
			}
			if provider != "" {
				row.Provider = &provider
			}
			require.NoError(t, db.Create(row).Error)
			require.NoError(t, db.Create(&tables.TableLimitWindow{ID: "w-" + id, LimitID: id, ResetPeriod: "1d", MaxCost: new(5.0), MaxTokens: new(int64(50)), CreatedAt: now}).Error)
		}
		limit("chess", "club", "chess", "", "*")
		limit("chess-openai", "club", "chess", "openai", "*")
		limit("chess-gpt", "club", "chess", "openai", "gpt-4o")
		limit("go-gpt", "club", "go", "", "gpt-4o")
		limit("global", tables.ModelConfigScopeGlobal, "", "", "*")
		// A row such a scope had before is what a limit was made from.
		require.NoError(t, db.Create(&tables.TableModelConfig{ID: "kept", ModelName: "o1", Scope: "club", ScopeID: new("chess")}).Error)
		require.NoError(t, db.Create(&tables.TableLimitCounter{WindowID: "w-chess", Cost: 2, Tokens: 20, WindowStart: &now}).Error)

		ids := func(configs []tables.TableModelConfig, err error) (out []string) {
			t.Helper()
			require.NoError(t, err)
			for _, mc := range configs {
				out = append(out, mc.ID)
			}
			slices.Sort(out)
			return out
		}
		page := func(ctx context.Context, params ModelConfigsQueryParams) []string {
			t.Helper()
			configs, total, err := s.GetModelConfigsPaginated(ctx, params)
			require.Len(t, configs, int(total))
			return ids(configs, err)
		}
		shown := []string{"chess-gpt", "global", "go-gpt"}
		require.Equal(t, shown, ids(s.GetModelConfigs(ctx)))
		require.Equal(t, shown, page(ctx, ModelConfigsQueryParams{}))
		require.Equal(t, []string{"chess-gpt"}, page(ctx, ModelConfigsQueryParams{Scope: "club", ScopeID: "chess"}))
		found, err := s.GetModelConfig(ctx, "club", new("go"), "gpt-4o", nil)
		require.NoError(t, err)
		require.Equal(t, "go-gpt", found.ID)
		for _, own := range []string{"chess", "chess-openai", "kept"} {
			_, err := s.GetModelConfigByID(ctx, own)
			require.ErrorIs(t, err, ErrNotFound, own)
			require.ErrorIs(t, s.DeleteModelConfig(ctx, own), ErrNotFound, own)
		}
		for _, provider := range []*string{nil, new("openai")} {
			_, err := s.GetModelConfig(ctx, "club", new("chess"), "*", provider)
			require.ErrorIs(t, err, ErrNotFound)
		}

		ofGo := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB { return db.Where("governance_model_configs.scope_id = ?", "go") })
		require.Equal(t, []string{"go-gpt"}, page(ofGo, ModelConfigsQueryParams{}))
		_, err = s.GetModelConfigByID(ofGo, "go-gpt")
		require.NoError(t, err)
		_, err = s.GetModelConfigByID(ofGo, "chess-gpt")
		require.ErrorIs(t, err, ErrNotFound)

		budgets, err := BudgetsOfOwners(ctx, db, "club", nil)
		require.NoError(t, err)
		rateLimits, err := RateLimitsOfOwners(ctx, db, "club", nil)
		require.NoError(t, err)
		require.Len(t, budgets, 2)
		require.Len(t, rateLimits, 2)
		require.ElementsMatch(t, []string{"w-chess", "w-chess-openai"}, []string{budgets[0].ID, budgets[1].ID})

		uses, err := OwnerLimitUses(ctx, db, "club", []string{"chess"})
		require.NoError(t, err)
		require.Len(t, uses, 3)
		require.Equal(t, []string{"chess", "chess-gpt", "chess-openai"}, []string{uses[0].ID, uses[1].ID, uses[2].ID})
		require.Equal(t, []any{2.0, int64(20)}, []any{uses[0].Windows[0].Cost, uses[0].Windows[0].Tokens})
		require.Zero(t, uses[1].Windows[0].Cost)

		require.NoError(t, s.DeleteModelConfig(ctx, "chess-gpt"))
		require.Equal(t, []string{"global", "go-gpt"}, ids(s.GetModelConfigs(ctx)))
	})
}

// TestKeptRowsAreInNoList checks the rows limits were made from are in no list of model configs, budgets or rate limits,
// also once the limit is deleted, while a row nobody ever held still is, and one that a project's model config holds beside a
// row no limit was made from.
func TestKeptRowsAreInNoList(t *testing.T) {
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-shared", "1d", 0, "", 0, time.Hour)
		s.rate("r-openai", "1h", 0, "", 0, time.Minute)
		s.rate("r-alone", "1d", 0, "", 0, time.Hour)
		s.budget("b-openai", "1d", 1, 0, time.Hour)
		s.budget("b-alone", "1d", 1, 0, time.Hour)
		require.NoError(t, db.Table("config_providers").Create(map[string]any{"name": "openai", "budget_id": "b-openai", "rate_limit_id": "r-openai", "created_at": s.now, "updated_at": s.now}).Error)
		s.config("mc-model", "global", "", "", "gpt-4o", withRate("r-shared"))
		s.budget("b-model", "1d", 5, 2, time.Hour, ofConfig("mc-model"))
		s.config("mc-project", "project", "bot", "", "*")
		s.budget("b-project", "1d", 1, 0, time.Hour, ofConfig("mc-project"))
		s.rate("r-key", "1d", 0, "", 0, time.Hour)
		require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{"id": "ci", "name": "ci", "value": "sk-ci", "value_hash": "ci", "rate_limit_id": "r-key", "created_at": s.now, "updated_at": s.now}).Error)
		require.NoError(t, db.Table("governance_virtual_key_provider_configs").Create(map[string]any{"id": 1, "virtual_key_id": "ci", "provider": "openai"}).Error)
		s.budget("b-key", "1d", 1, 0, time.Hour, ofKey("ci"))
		s.budget("b-key-openai", "1d", 1, 0, time.Hour, ofKeyProvider(1))
		s.config("mc-key", "virtual_key", "ci", "", "gpt-4o")
		s.budget("b-key-model", "1d", 1, 0, time.Hour, ofConfig("mc-key"))
		for id, name := range map[string]string{"r-ml": "ml", "r-ops": "ops"} {
			s.rate(id, "1h", 11, "", 0, time.Minute)
			s.config("mc-"+name, "project", name, "", "*", withRate(id))
		}
		require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{"id": "cd", "name": "cd", "value": "sk-cd", "value_hash": "cd", "created_at": s.now, "updated_at": s.now}).Error)
		require.NoError(t, db.Table("governance_virtual_key_provider_configs").Create(map[string]any{"id": 2, "virtual_key_id": "cd", "provider": "gone", "rate_limit_id": "r-ml"}).Error)
		s.config("mc-gone-key", "virtual_key", "gone", "", "*", withRate("r-ops"))
		require.NoError(t, convertBoth(ctx, raw, testMigrationLogger))

		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		lists := func() (configs, budgets, rates []string) { return listedRows(t, store) }
		openai := tables.LimitPlace{Scope: "global", Provider: "openai", Model: "*"}.DerivedLimitID()
		key := tables.LimitPlace{Scope: "virtual_key", ScopeID: "ci", Model: "*"}.DerivedLimitID()
		keyOpenAI := tables.LimitPlace{Scope: "virtual_key", ScopeID: "ci", Provider: "openai", Model: "*"}.DerivedLimitID()
		configs, budgets, rates := lists()
		require.ElementsMatch(t, []string{openai, "mc-model", "mc-project", "mc-ml", "mc-ops", key, keyOpenAI, "mc-key"}, configs)
		require.ElementsMatch(t, []string{"b-openai", "b-model", "b-alone", "b-project", "b-key", "b-key-openai", "b-key-model"}, budgets)
		require.ElementsMatch(t, []string{openai, "mc-model", "r-alone", key, "r-ml", "r-ops"}, rates)
		vk, err := store.GetVirtualKey(ctx, "ci")
		require.NoError(t, err)
		require.Empty(t, vk.Budgets)
		require.Nil(t, vk.RateLimitID)
		require.Empty(t, vk.ProviderConfigs[0].Budgets)
		require.NoError(t, store.DeleteVirtualKey(ctx, "ci"))
		var left []string
		require.NoError(t, db.Table("governance_budgets").Where("id LIKE ?", "b-key%").Pluck("id", &left).Error)
		require.Empty(t, left, "the rows go with the key")
		require.NoError(t, db.Table("governance_model_configs").Where("scope_id = ?", "ci").Pluck("id", &left).Error)
		require.Empty(t, left)

		require.NoError(t, store.DeleteModelConfig(ctx, "mc-model"))
		require.NoError(t, store.DeleteModelConfig(ctx, openai))
		require.ErrorIs(t, store.DeleteModelConfig(ctx, "mc-model"), ErrNotFound)
		_, err = store.GetModelConfigByID(ctx, "mc-model")
		require.ErrorIs(t, err, ErrNotFound)
		configs, budgets, rates = lists()
		require.ElementsMatch(t, []string{"mc-project", "mc-ml", "mc-ops"}, configs)
		require.ElementsMatch(t, []string{"b-alone", "b-project"}, budgets)
		require.ElementsMatch(t, []string{"r-alone", "r-ml", "r-ops"}, rates)
	})
}

// club, clubBudget, clubRoom and clubPass are the tables of a build whose clubs held budgets and rate limits before their limits had
// windows.
type (
	club struct {
		ID string `gorm:"primaryKey;type:varchar(255)"`
	}
	clubBudget struct {
		ClubID   string `gorm:"primaryKey;type:varchar(255)"`
		BudgetID string `gorm:"primaryKey;type:varchar(255);index"`
	}
	clubRoom struct {
		ID          string  `gorm:"primaryKey;type:varchar(255)"`
		BudgetID    *string `gorm:"type:varchar(255);index"`
		RateLimitID *string `gorm:"type:varchar(255);index"`
	}
	clubPass struct {
		ClubID      string `gorm:"primaryKey;type:varchar(255)"`
		RateLimitID string `gorm:"primaryKey;type:varchar(255);index"`
	}
)

// keepClubRows registers the rows of clubs as those the step convert_clubs made limits from.
func keepClubRows(t *testing.T) {
	t.Helper()
	registered := registeredKeptLimits
	t.Cleanup(func() { registeredKeptLimits = registered })
	RegisterKeptLimits(KeptLimits{Migration: "convert_clubs", Budgets: []string{"club_rooms"}, BudgetLinks: []string{"club_budgets"}, RateLimits: []string{"club_rooms"},
		RateLimitLinks: []string{"club_passes"}, ModelConfigScopes: []string{"club"}})
}

// TestRowsABuildKeepsAreInNoList checks the rows a build names with RegisterKeptLimits: a pool opened before the build's
// step ran lists them, also when the build has not made its tables yet, and one opened after it leaves out the budgets,
// the rate limits and the model configs, but not a budget another owner has as its own. An owner that takes the ID of one
// gets it back empty, and the kept row that named it no longer does.
func TestRowsABuildKeepsAreInNoList(t *testing.T) {
	keepClubRows(t)
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		require.NoError(t, FollowKeptLimits(ctx, raw))
		requireLists := func(when string, configs, budgets, rates []string) {
			t.Helper()
			c, b, r := listedRows(t, store)
			require.ElementsMatch(t, configs, c, when)
			require.ElementsMatch(t, budgets, b, when)
			require.ElementsMatch(t, rates, r, when)
		}
		s.budget("b-alone", "1d", 1, 0, time.Hour)
		s.budget("b-club", "1d", 5, 2, time.Hour)
		s.budget("b-room", "1d", 5, 2, time.Hour)
		s.rate("r-alone", "1d", 30, "", 0, time.Hour)
		s.rate("r-room", "1d", 30, "", 0, time.Hour)
		s.rate("r-pass", "1d", 30, "", 0, time.Hour)
		s.rate("r-config", "1d", 30, "", 0, time.Hour)
		s.config("mc-club", "club", "chess", "gone", "gpt-4o", withRate("r-config"))
		s.budget("b-config", "1d", 5, 2, time.Hour, ofConfig("mc-club"))
		s.config("mc-project", "project", "bot", "", "*")
		s.budget("b-project", "1d", 5, 2, time.Hour, ofConfig("mc-project"))
		budgets, rates := []string{"b-alone", "b-club", "b-room", "b-project", "b-config"}, []string{"r-alone", "r-room", "r-pass", "r-config"}
		requireLists("without the tables", []string{"mc-club", "mc-project"}, budgets, rates)

		require.NoError(t, db.AutoMigrate(&club{}, &clubBudget{}, &clubRoom{}, &clubPass{}))
		require.NoError(t, db.Create(&club{ID: "chess"}).Error)
		require.NoError(t, db.Create([]clubBudget{{"chess", "b-club"}, {"chess", "b-project"}}).Error)
		require.NoError(t, db.Create(&clubRoom{ID: "hall", BudgetID: new("b-room"), RateLimitID: new("r-room")}).Error)
		require.NoError(t, db.Create(&clubPass{ClubID: "chess", RateLimitID: "r-pass"}).Error)
		require.NoError(t, FollowKeptLimits(ctx, raw))
		requireLists("before the step", []string{"mc-club", "mc-project"}, budgets, rates)

		require.NoError(t, RunSingleMigration(ctx, nil, raw, testMigrationLogger, &migrator.Migration{ID: "convert_clubs", Migrate: func(*gorm.DB) error { return nil }}))
		require.NoError(t, FollowKeptLimits(ctx, raw))
		requireLists("after the step", []string{"mc-project"}, []string{"b-alone", "b-project"}, []string{"r-alone"})
		require.ErrorIs(t, store.DeleteModelConfig(ctx, "mc-club"), ErrNotFound)

		require.NoError(t, ReleaseKeptLimits(ctx, raw, []string{"b-club", "b-room", "b-config"}, []string{"r-room", "r-pass", "r-config"}))
		requireLists("once released", []string{"mc-project"}, budgets, rates)
		for _, id := range []string{"b-club", "b-room", "b-config"} {
			released, err := store.GetBudget(ctx, id)
			require.NoError(t, err)
			require.Zero(t, released.CurrentUsage, id)
			require.Nil(t, released.ModelConfigID, id)
		}
		var links, rooms []string
		require.NoError(t, db.Table("club_budgets").Pluck("budget_id", &links).Error)
		require.Equal(t, []string{"b-project"}, links)
		require.NoError(t, db.Table("club_rooms").Where("budget_id IS NULL AND rate_limit_id IS NULL").Pluck("id", &rooms).Error)
		require.Equal(t, []string{"hall"}, rooms)
		var passes int64
		require.NoError(t, db.Table("club_passes").Count(&passes).Error)
		require.Zero(t, passes)
	})
}

// statementRecorder is a gorm logger that keeps every statement it traces, with its values inlined.
type statementRecorder struct {
	logger.Interface
	statements []string
}

// LogMode keeps the recorder whatever level is asked for.
func (r *statementRecorder) LogMode(logger.LogLevel) logger.Interface { return r }

// Trace keeps the statement.
func (r *statementRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	statement, _ := fc()
	r.statements = append(r.statements, statement)
}

// postgresPlans runs fn and returns the plan Postgres has for each of its statements when a query has little memory, so
// that a few thousand rows are planned as far more would be.
func postgresPlans(t *testing.T, db *gorm.DB, fn func(db *gorm.DB) error) []string {
	t.Helper()
	require.NoError(t, db.Exec("ANALYZE").Error)
	recorder := &statementRecorder{Interface: logger.Default.LogMode(logger.Silent)}
	require.NoError(t, fn(db.Session(&gorm.Session{Logger: recorder})))
	var plans []string
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL work_mem = '64kB'").Error; err != nil {
			return err
		}
		for _, statement := range recorder.statements {
			// A setting of fn's has no plan, and the statements after it have the plan it gives them.
			if strings.HasPrefix(statement, "SET LOCAL ") {
				if err := tx.Exec(statement).Error; err != nil {
					return err
				}
				continue
			}
			var lines []string
			if err := tx.Raw("EXPLAIN " + statement).Scan(&lines).Error; err != nil {
				return err
			}
			plans = append(plans, statement+"\n"+strings.Join(lines, "\n"))
		}
		return nil
	}))
	require.NotEmpty(t, plans)
	return plans
}

// listReadPerRow matches a plan that goes through the whole list of an IN or NOT IN for each row it tests, which Postgres
// does once it expects the list not to fit in its memory for one query.
var listReadPerRow = regexp.MustCompile(`SubPlan \d+\s+->\s+Materialize`)

// TestLeavingOutKeptRowsReadsThemOnce checks Postgres leaves out the budgets and rate limits limits were made from, and
// gives them back, without going through all kept rows for each row it reads, however many there are, those a build
// registered included.
func TestLeavingOutKeptRowsReadsThemOnce(t *testing.T) {
	keepClubRows(t)
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		if raw.Name() != "postgres" {
			t.Skip("reads the plans of Postgres")
		}
		const kept = 5000
		now, day := time.Now().UTC(), "1d"
		budgets, rates, configs := make([]tables.TableBudget, kept), make([]tables.TableRateLimit, kept), make([]tables.TableModelConfig, kept)
		for i := range kept {
			id := strconv.Itoa(i)
			configs[i] = tables.TableModelConfig{ID: "mc-" + id, Scope: "global", ModelName: "model-" + id, RateLimitID: notEmpty("r-" + id), CreatedAt: now, UpdatedAt: now}
			budgets[i] = tables.TableBudget{ID: "b-" + id, MaxLimit: 1, ResetDuration: day, LastReset: now, ModelConfigID: &configs[i].ID, CreatedAt: now, UpdatedAt: now}
			rates[i] = tables.TableRateLimit{ID: "r-" + id, TokenMaxLimit: schemas.Ptr(int64(1)), TokenResetDuration: &day, TokenLastReset: now, RequestLastReset: now, CreatedAt: now, UpdatedAt: now}
		}
		require.NoError(t, db.CreateInBatches(rates, 1000).Error)
		require.NoError(t, db.CreateInBatches(configs, 1000).Error)
		require.NoError(t, db.CreateInBatches(budgets, 1000).Error)
		clubBudgets, clubRooms := make([]clubBudget, kept), make([]clubRoom, kept)
		for i := range kept {
			id := strconv.Itoa(kept + i)
			budgets[i].ID, budgets[i].ModelConfigID, rates[i].ID = "b-"+id, nil, "r-"+id
			clubBudgets[i], clubRooms[i] = clubBudget{"chess", budgets[i].ID}, clubRoom{ID: id, RateLimitID: &rates[i].ID}
		}
		require.NoError(t, db.AutoMigrate(&clubBudget{}, &clubRoom{}, &clubPass{}))
		require.NoError(t, db.CreateInBatches(rates, 1000).Error)
		require.NoError(t, db.CreateInBatches(budgets, 1000).Error)
		require.NoError(t, db.CreateInBatches(clubBudgets, 1000).Error)
		require.NoError(t, db.CreateInBatches(clubRooms, 1000).Error)
		require.NoError(t, RunSingleMigration(t.Context(), nil, raw, testMigrationLogger, &migrator.Migration{ID: "convert_clubs", Migrate: func(*gorm.DB) error { return nil }}))
		require.NoError(t, FollowKeptLimits(t.Context(), raw))
		for _, plan := range postgresPlans(t, raw, func(db *gorm.DB) error {
			var b []tables.TableBudget
			var r []tables.TableRateLimit
			err := errors.Join(WithoutKeptBudgets(db).Find(&b).Error, WithoutKeptRateLimits(db).Find(&r).Error,
				ReleaseKeptLimits(t.Context(), db, []string{"b-1", "b-2"}, []string{"r-1", "r-2"}))
			require.Empty(t, b)
			require.Empty(t, r)
			return err
		}) {
			require.NotRegexp(t, listReadPerRow, plan)
		}
	})
}

// TestATeamAndACustomerLoseARateLimitTheyShareWithAModel checks a team and a customer read without a rate limit that is
// a model's limit with windows now, by every read, keep one of their own, and leave the shared row where it is.
func TestATeamAndACustomerLoseARateLimitTheyShareWithAModel(t *testing.T) {
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-shared", "1d", 0, "", 0, time.Hour)
		s.rate("r-team", "1d", 0, "", 0, time.Hour)
		s.rate("r-customer", "1d", 0, "", 0, time.Hour)
		s.config("mc-model", "global", "", "", "gpt-4o", withRate("r-shared"))
		for table, own := range map[string]string{"governance_teams": "r-team", "governance_customers": "r-customer"} {
			for id, rate := range map[string]string{"shares": "r-shared", "own": own} {
				require.NoError(t, db.Table(table).Create(map[string]any{"id": id, "name": id, "rate_limit_id": rate, "created_at": s.now, "updated_at": s.now}).Error)
			}
		}
		require.NoError(t, ConvertV2Limits(ctx, raw, testMigrationLogger, "test_shared", "global", ""))
		require.NoError(t, ConvertV2Limits(ctx, raw, testMigrationLogger, "test_shared_teams", tables.LimitScopeTeam, "governance_teams"))
		require.NoError(t, ConvertV2Limits(ctx, raw, testMigrationLogger, "test_shared_customers", tables.LimitScopeCustomer, "governance_customers"))
		ofTeam, ofCustomer := ownerLimitID(tables.LimitScopeTeam, "own"), ownerLimitID(tables.LimitScopeCustomer, "own")

		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		check := func(read, id, own string, rateLimitID *string, rateLimit *tables.TableRateLimit) {
			if id == "shares" {
				require.Nil(t, rateLimitID, read)
				require.Nil(t, rateLimit, read)
				return
			}
			require.NotNil(t, rateLimitID, read)
			require.Equal(t, own, *rateLimitID, read)
			require.NotNil(t, rateLimit, read)
		}
		teams, err := store.GetTeams(ctx, "")
		require.NoError(t, err)
		require.Len(t, teams, 2)
		for i := range teams {
			check("the list of teams", teams[i].ID, ofTeam, teams[i].RateLimitID, teams[i].RateLimit)
		}
		customers, err := store.GetCustomers(ctx)
		require.NoError(t, err)
		require.Len(t, customers, 2)
		for i := range customers {
			check("the list of customers", customers[i].ID, ofCustomer, customers[i].RateLimitID, customers[i].RateLimit)
		}
		for _, id := range []string{"shares", "own"} {
			team, err := store.GetTeam(ctx, id)
			require.NoError(t, err)
			check("one team", id, ofTeam, team.RateLimitID, team.RateLimit)
			customer, err := store.GetCustomer(ctx, id)
			require.NoError(t, err)
			check("one customer", id, ofCustomer, customer.RateLimitID, customer.RateLimit)
		}

		require.NoError(t, store.DeleteTeam(ctx, "shares"))
		require.NoError(t, store.DeleteCustomer(ctx, "shares"))
		var kept int64
		require.NoError(t, db.Table("governance_rate_limits").Where("id = ?", "r-shared").Count(&kept).Error)
		require.EqualValues(t, 1, kept)
	})
}

// ownerLimitID is the ID the limit of a team or a customer is derived to have.
func ownerLimitID(scope, id string) string {
	return tables.LimitPlace{Scope: scope, ScopeID: id, Model: tables.ModelConfigAllModels}.DerivedLimitID()
}

// saveTeam writes a team and its limit in a transaction of its own, as its routes do, and returns the team read back.
func saveTeam(t *testing.T, s *RDBConfigStore, team *tables.TableTeam, edit OwnerLimitEdit, create bool) *tables.TableTeam {
	t.Helper()
	ctx, write := context.Background(), s.UpdateTeam
	if create {
		write = s.CreateTeam
	}
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		if err := write(ctx, team, tx); err != nil {
			return err
		}
		edit.CalendarAligned = &team.CalendarAligned
		return SaveOwnerV2Limit(ctx, s, tx, tables.LimitScopeTeam, team.ID, edit)
	}))
	saved, err := s.GetTeam(ctx, team.ID)
	require.NoError(t, err)
	return saved
}

// saveCustomer does for a customer what saveTeam does for a team. A new longer period takes the usage of a shorter one, as
// the customer routes ask.
func saveCustomer(t *testing.T, s *RDBConfigStore, customer *tables.TableCustomer, edit OwnerLimitEdit, create bool) *tables.TableCustomer {
	t.Helper()
	ctx, write := context.Background(), s.UpdateCustomer
	if create {
		write = s.CreateCustomer
	}
	require.NoError(t, s.DB().Transaction(func(tx *gorm.DB) error {
		if err := write(ctx, customer, tx); err != nil {
			return err
		}
		edit.CalendarAligned, edit.NewWindowTakesShorterCost = &customer.CalendarAligned, true
		return SaveOwnerV2Limit(ctx, s, tx, tables.LimitScopeCustomer, customer.ID, edit)
	}))
	saved, err := s.GetCustomer(ctx, customer.ID)
	require.NoError(t, err)
	return saved
}

// TestATeamsLimitIsStoredAsALimit checks a team's budgets and rate limit are saved to and read from the limit tables with
// what they were given, by every read there is, and that no write leaves a row in the tables that held them before.
func TestATeamsLimitIsStoredAsALimit(t *testing.T) {
	onEachLimitStore(t, testATeamsLimitIsStoredAsALimit)
}

// testATeamsLimitIsStoredAsALimit is TestATeamsLimitIsStoredAsALimit on one store.
func testATeamsLimitIsStoredAsALimit(t *testing.T, s *RDBConfigStore) {
	ctx, day, tokens := context.Background(), "1d", int64(5000)
	budgets := func(b ...tables.TableBudget) *[]tables.TableBudget { return &b }
	require.NoError(t, s.CreateCustomer(ctx, &tables.TableCustomer{ID: "acme", Name: "acme"}))
	row := &tables.TableTeam{ID: "ml", Name: "ml", SourceID: schemas.Ptr("directory-ml"), CustomerID: schemas.Ptr("acme")}
	team := saveTeam(t, s, row, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{
		Budgets:   budgets(tables.TableBudget{MaxLimit: 10, ResetDuration: "1d"}, tables.TableBudget{MaxLimit: 100, ResetDuration: "1w"}),
		RateLimit: &tables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &day},
	}}, true)
	require.Len(t, team.Budgets, 2)
	require.Equal(t, []string{"1d", "1w"}, []string{team.Budgets[0].ResetDuration, team.Budgets[1].ResetDuration}, "in the order given")
	require.Equal(t, []any{"ml", (*string)(nil)}, []any{*team.Budgets[0].TeamID, team.Budgets[0].ModelConfigID}, "each names its team")
	require.Equal(t, []any{*team.RateLimitID, tokens}, []any{team.RateLimit.ID, *team.RateLimit.TokenMaxLimit})

	dayID, weekID := team.Budgets[0].ID, team.Budgets[1].ID
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	require.NoError(t, s.DB().Create(&[]tables.TableLimitCounter{
		{WindowID: dayID, Cost: 4, Tokens: 300, Requests: 2, WindowStart: &start}, {WindowID: weekID, Cost: 6, WindowStart: &start},
	}).Error)
	require.NoError(t, s.CreateTeam(ctx, &tables.TableTeam{ID: "web", Name: "web"}))
	team, err := s.GetTeam(ctx, "ml")
	require.NoError(t, err)
	require.Equal(t, []any{4.0, 6.0, int64(300)}, []any{team.Budgets[0].CurrentUsage, team.Budgets[1].CurrentUsage, team.RateLimit.TokenCurrentUsage})
	first := func(teams []tables.TableTeam, err error) (*tables.TableTeam, error) {
		for i := range teams {
			if teams[i].ID == "ml" {
				return &teams[i], err
			}
			require.Empty(t, teams[i].Budgets, "the limit is the other team's")
			require.Nil(t, teams[i].RateLimitID)
		}
		return nil, err
	}
	for name, read := range map[string]func() (*tables.TableTeam, error){
		"by name":      func() (*tables.TableTeam, error) { return s.GetTeamByName(ctx, "ml", "") },
		"by source":    func() (*tables.TableTeam, error) { return s.GetTeamBySourceID(ctx, "directory-ml") },
		"all":          func() (*tables.TableTeam, error) { return first(s.GetTeams(ctx, "")) },
		"a customer's": func() (*tables.TableTeam, error) { return first(s.GetTeams(ctx, "acme")) },
		"page": func() (*tables.TableTeam, error) {
			page, total, err := s.GetTeamsPaginated(ctx, TeamsQueryParams{})
			require.EqualValues(t, 2, total)
			return first(page, err)
		},
	} {
		got, err := read()
		require.NoError(t, err, name)
		require.NotNil(t, got, name)
		require.Equal(t, []any{team.Budgets, team.RateLimitID, team.RateLimit}, []any{got.Budgets, got.RateLimitID, got.RateLimit}, name)
	}
	nested := func(name string, c *tables.TableCustomer, err error) {
		require.NoError(t, err, name)
		require.Len(t, c.Teams, 1, name)
		require.Equal(t, []any{team.Budgets, team.RateLimitID, (*tables.TableRateLimit)(nil)}, []any{c.Teams[0].Budgets, c.Teams[0].RateLimitID, c.Teams[0].RateLimit}, name)
	}
	customer, err := s.GetCustomer(ctx, "acme")
	nested("one customer", customer, err)
	customers, err := s.GetCustomers(ctx)
	nested("all customers", &customers[0], err)

	listed, err := s.GetBudgets(ctx)
	require.NoError(t, err)
	require.Equal(t, team.Budgets, listed)
	rates, err := s.GetRateLimits(ctx)
	require.NoError(t, err)
	require.Equal(t, []tables.TableRateLimit{*team.RateLimit}, rates)
	whole, err := s.GetGovernanceConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, []any{team.Budgets, rates}, []any{whole.Budgets, whole.RateLimits})

	t.Run("a write of the row alone leaves the limit", func(t *testing.T) {
		renamed := *team
		renamed.Name, renamed.Budgets, renamed.RateLimit, renamed.RateLimitID = "ml renamed", nil, nil, nil
		require.NoError(t, s.UpdateTeam(ctx, &renamed))
		got, err := s.GetTeam(ctx, "ml")
		require.NoError(t, err)
		require.Equal(t, []any{"ml renamed", team.Budgets, team.RateLimit}, []any{got.Name, got.Budgets, got.RateLimit})
	})
	t.Run("a new period starts at zero", func(t *testing.T) {
		got := saveTeam(t, s, team, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(
			tables.TableBudget{ID: dayID, MaxLimit: 20, ResetDuration: "1d"}, tables.TableBudget{MaxLimit: 500, ResetDuration: "1M"})}}, false)
		require.Equal(t, []any{dayID, 20.0, 4.0, 0.0}, []any{got.Budgets[0].ID, got.Budgets[0].MaxLimit, got.Budgets[0].CurrentUsage, got.Budgets[1].CurrentUsage})
		require.EqualValues(t, tokens, *got.RateLimit.TokenMaxLimit, "the caps no edit names stay")
	})
	t.Run("the calendar switch is kept with and without a cap", func(t *testing.T) {
		aligned := *team
		aligned.CalendarAligned = true
		got := saveTeam(t, s, &aligned, OwnerLimitEdit{}, false)
		require.Equal(t, []bool{true, true, true}, []bool{got.CalendarAligned, got.Budgets[0].IsCalendarAligned, got.RateLimit.IsCalendarAligned}, "a switch reaches the limit")
		got = saveTeam(t, s, &aligned, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(), RateLimit: &tables.TableRateLimit{}}}, false)
		require.Equal(t, []any{true, 0, (*tables.TableRateLimit)(nil)}, []any{got.CalendarAligned, len(got.Budgets), got.RateLimit}, "it stays without a limit")
		got = saveTeam(t, s, got, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(tables.TableBudget{MaxLimit: 1, ResetDuration: "1M"})}}, false)
		require.True(t, got.Budgets[0].IsCalendarAligned, "and a new limit takes it")
	})
	t.Run("deleted with its limit", func(t *testing.T) {
		require.NoError(t, s.DeleteTeam(ctx, "ml"))
		for _, model := range []any{&tables.TableLimit{}, &tables.TableLimitWindow{}, &tables.TableBudget{}, &tables.TableRateLimit{}} {
			var rows int64
			require.NoError(t, s.DB().Model(model).Count(&rows).Error)
			require.Zero(t, rows, "%T", model)
		}
	})
}

// TestTwoSavesOfOneOwnerLeaveOneLimit checks two saves that each give a team, or a customer, without a limit its first one
// leave a single limit.
func TestTwoSavesOfOneOwnerLeaveOneLimit(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		ctx := context.Background()
		require.NoError(t, s.CreateTeam(ctx, &tables.TableTeam{ID: "ml", Name: "ml"}))
		require.NoError(t, s.CreateCustomer(ctx, &tables.TableCustomer{ID: "ml", Name: "ml"}))
		for scope, update := range map[string]func(tx *gorm.DB) error{
			tables.LimitScopeTeam:     func(tx *gorm.DB) error { return s.UpdateTeam(ctx, &tables.TableTeam{ID: "ml", Name: "ml"}, tx) },
			tables.LimitScopeCustomer: func(tx *gorm.DB) error { return s.UpdateCustomer(ctx, &tables.TableCustomer{ID: "ml", Name: "ml"}, tx) },
		} {
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				save := func() {
					errs[i] = s.DB().Transaction(func(tx *gorm.DB) error {
						if err := update(tx); err != nil {
							return err
						}
						return SaveOwnerV2Limit(ctx, s, tx, scope, "ml", OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{
							Budgets: &[]tables.TableBudget{{MaxLimit: float64(i + 1), ResetDuration: "1M"}}}})
					})
				}
				if s.DB().Dialector.Name() == "postgres" {
					wg.Go(save)
				} else {
					save() // SQLite runs one write at a time
				}
			}
			wg.Wait()
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			limits, err := s.GetOwnerLimits(ctx, s.DB(), scope, "ml")
			require.NoError(t, err)
			require.Len(t, limits, 1, scope)
			budgets, err := BudgetsOfOwners(ctx, s.DB(), scope, nil)
			require.NoError(t, err)
			require.Len(t, budgets, 1, scope)
		}
	})
}

// TestWhatATeamsLimitWasMadeFromIsInNoRead checks a converted team shows its limit and not the rows it was made from, that
// a delete of the team leaves its old budgets where they are and in no list, and that a row nobody holds still is in one.
func TestWhatATeamsLimitWasMadeFromIsInNoRead(t *testing.T) {
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-ml", "1d", 7, "", 0, time.Hour)
		s.rate("r-alone", "1d", 0, "", 0, time.Hour)
		s.create(&tables.TableTeam{ID: "ml", Name: "ml", RateLimitID: schemas.Ptr("r-ml"), CreatedAt: s.now, UpdatedAt: s.now})
		s.budget("b-ml", "1M", 100, 80, time.Hour, ofTeam("ml"))
		s.budget("b-alone", "1d", 1, 0, time.Hour)
		forgetMigration(t, db, "convert_team_limits")
		forgetMigration(t, db, "drop_team_limit_keys")
		require.NoError(t, migrationConvertTeamLimits(ctx, raw, testMigrationLogger))
		require.NoError(t, migrationDropTeamLimitKeys(ctx, raw, testMigrationLogger))
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-ml").UpdateColumn("max_limit", 1).Error)

		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		lists := func() (ids []string) {
			budgets, err := store.GetBudgets(ctx)
			require.NoError(t, err)
			for _, b := range budgets {
				ids = append(ids, b.ID)
			}
			rates, err := store.GetRateLimits(ctx)
			require.NoError(t, err)
			for _, r := range rates {
				ids = append(ids, r.ID)
			}
			return ids
		}
		team, err := store.GetTeam(ctx, "ml")
		require.NoError(t, err)
		require.Len(t, team.Budgets, 1)
		require.Equal(t, []any{"b-ml", 100.0, 80.0}, []any{team.Budgets[0].ID, team.Budgets[0].MaxLimit, team.Budgets[0].CurrentUsage})
		require.Equal(t, []any{ownerLimitID(tables.LimitScopeTeam, "ml"), int64(7)}, []any{*team.RateLimitID, team.RateLimit.TokenCurrentUsage})
		require.ElementsMatch(t, []string{"b-ml", "b-alone", "r-alone", ownerLimitID(tables.LimitScopeTeam, "ml")}, lists())

		require.NoError(t, store.DeleteTeam(ctx, "ml"))
		require.ElementsMatch(t, []string{"b-alone", "r-alone"}, lists())
		limits, err := store.GetOwnerLimits(ctx, raw, tables.LimitScopeTeam, "ml")
		require.NoError(t, err)
		require.Empty(t, limits)
		var kept int64
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-ml").Count(&kept).Error)
		require.EqualValues(t, 1, kept)
	})
}

// TestWhatACustomersLimitWasMadeFromIsInNoRead checks for a customer what TestWhatATeamsLimitWasMadeFromIsInNoRead checks for
// a team: it shows its limit and not the rows it was made from, a delete leaves its old budgets where they are and in no list, and a row nobody holds still is in one.
func TestWhatACustomersLimitWasMadeFromIsInNoRead(t *testing.T) {
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		ctx, s := t.Context(), v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-ml", "1d", 7, "", 0, time.Hour)
		s.rate("r-alone", "1d", 0, "", 0, time.Hour)
		s.create(&tables.TableCustomer{ID: "ml", Name: "ml", RateLimitID: schemas.Ptr("r-ml"), CreatedAt: s.now, UpdatedAt: s.now})
		s.budget("b-ml", "1M", 100, 80, time.Hour, ofCustomer("ml"))
		s.budget("b-alone", "1d", 1, 0, time.Hour)
		forgetMigration(t, db, "convert_customer_limits")
		forgetMigration(t, db, "drop_customer_limit_keys")
		require.NoError(t, migrationConvertCustomerLimits(ctx, raw, testMigrationLogger))
		require.NoError(t, migrationDropCustomerLimitKeys(ctx, raw, testMigrationLogger))
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-ml").UpdateColumn("max_limit", 1).Error)

		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		lists := func() (ids []string) {
			budgets, err := store.GetBudgets(ctx)
			require.NoError(t, err)
			for _, b := range budgets {
				ids = append(ids, b.ID)
			}
			rates, err := store.GetRateLimits(ctx)
			require.NoError(t, err)
			for _, r := range rates {
				ids = append(ids, r.ID)
			}
			return ids
		}
		customer, err := store.GetCustomer(ctx, "ml")
		require.NoError(t, err)
		require.Len(t, customer.Budgets, 1)
		require.Equal(t, []any{"b-ml", 100.0, 80.0}, []any{customer.Budgets[0].ID, customer.Budgets[0].MaxLimit, customer.Budgets[0].CurrentUsage})
		require.Equal(t, []any{ownerLimitID(tables.LimitScopeCustomer, "ml"), int64(7)}, []any{*customer.RateLimitID, customer.RateLimit.TokenCurrentUsage})
		require.ElementsMatch(t, []string{"b-ml", "b-alone", "r-alone", ownerLimitID(tables.LimitScopeCustomer, "ml")}, lists())

		require.NoError(t, store.DeleteCustomer(ctx, "ml"))
		require.ElementsMatch(t, []string{"b-alone", "r-alone"}, lists())
		limits, err := store.GetOwnerLimits(ctx, raw, tables.LimitScopeCustomer, "ml")
		require.NoError(t, err)
		require.Empty(t, limits)
		var kept int64
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-ml").Count(&kept).Error)
		require.EqualValues(t, 1, kept)
	})
}

// TestAKeysAnswerShowsTheTeamsOfItsCustomer checks the answer of a key of a customer shows what the customer's teams are
// held to, for one key and for two of the same customer.
func TestAKeysAnswerShowsTheTeamsOfItsCustomer(t *testing.T) {
	onEachLimitStore(t, func(t *testing.T, s *RDBConfigStore) {
		ctx, day, tokens, acme := context.Background(), "1d", int64(5000), "acme"
		require.NoError(t, s.CreateCustomer(ctx, &tables.TableCustomer{ID: acme, Name: acme}))
		team := saveTeam(t, s, &tables.TableTeam{ID: "ml", Name: "ml", CustomerID: &acme}, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{
			Budgets: &[]tables.TableBudget{{MaxLimit: 10, ResetDuration: "1M"}}, RateLimit: &tables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &day},
		}}, true)
		ids := []string{"vk-1", "vk-2"}
		for _, id := range ids {
			require.NoError(t, s.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), CustomerID: &acme}))
		}
		check := func(key *tables.TableVirtualKey) {
			require.NotNil(t, key.Customer)
			require.Len(t, key.Customer.Teams, 1)
			require.Equal(t, []any{team.Budgets, team.RateLimitID}, []any{key.Customer.Teams[0].Budgets, key.Customer.Teams[0].RateLimitID}, key.ID)
		}
		one, err := s.GetVirtualKey(ctx, "vk-1")
		require.NoError(t, err)
		check(one)
		both, err := s.GetVirtualKeysByIDs(ctx, ids)
		require.NoError(t, err)
		require.Len(t, both, 2)
		for i := range both {
			check(&both[i])
		}
	})
}

// TestACustomersLimitIsStoredAsALimit checks a customer's budgets and rate limit are saved to and read from the limit tables
// by every read there is, beside those of a team of the customer, and that no write leaves a row in the tables that held them
// before.
func TestACustomersLimitIsStoredAsALimit(t *testing.T) {
	onEachLimitStore(t, testACustomersLimitIsStoredAsALimit)
}

// testACustomersLimitIsStoredAsALimit is TestACustomersLimitIsStoredAsALimit on one store.
func testACustomersLimitIsStoredAsALimit(t *testing.T, s *RDBConfigStore) {
	ctx, day, tokens, acme := context.Background(), "1d", int64(5000), "acme"
	budgets := func(b ...tables.TableBudget) *[]tables.TableBudget { return &b }
	customer := saveCustomer(t, s, &tables.TableCustomer{ID: acme, Name: acme}, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{
		Budgets:   budgets(tables.TableBudget{MaxLimit: 10, ResetDuration: "1d"}),
		RateLimit: &tables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &day},
	}}, true)
	require.Len(t, customer.Budgets, 1)
	require.Equal(t, []any{acme, (*string)(nil), (*string)(nil)}, []any{*customer.Budgets[0].CustomerID, customer.Budgets[0].TeamID, customer.Budgets[0].ModelConfigID}, "it names its customer")
	require.Equal(t, []any{*customer.RateLimitID, tokens}, []any{customer.RateLimit.ID, *customer.RateLimit.TokenMaxLimit})
	dayID, start := customer.Budgets[0].ID, time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	require.NoError(t, s.DB().Create(&tables.TableLimitCounter{WindowID: dayID, Cost: 4, Tokens: 300, Requests: 2, WindowStart: &start}).Error)
	team := saveTeam(t, s, &tables.TableTeam{ID: "ml", Name: "ml", CustomerID: &acme}, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(tables.TableBudget{MaxLimit: 3, ResetDuration: "1w"})}}, true)
	require.NoError(t, s.CreateCustomer(ctx, &tables.TableCustomer{ID: "other", Name: "other"}))

	customer, err := s.GetCustomer(ctx, acme)
	require.NoError(t, err)
	require.Equal(t, []any{4.0, int64(300)}, []any{customer.Budgets[0].CurrentUsage, customer.RateLimit.TokenCurrentUsage})
	find := func(customers []tables.TableCustomer, err error) (*tables.TableCustomer, error) {
		require.Len(t, customers, 2)
		for i := range customers {
			if customers[i].ID != acme {
				require.Empty(t, customers[i].Budgets, "the limit is the other customer's")
				require.Nil(t, customers[i].RateLimitID)
			}
		}
		return &customers[slices.IndexFunc(customers, func(c tables.TableCustomer) bool { return c.ID == acme })], err
	}
	for name, read := range map[string]func() (*tables.TableCustomer, error){
		"all": func() (*tables.TableCustomer, error) { return find(s.GetCustomers(ctx)) },
		"page": func() (*tables.TableCustomer, error) {
			page, _, err := s.GetCustomersPaginated(ctx, CustomersQueryParams{})
			return find(page, err)
		},
		"one": func() (*tables.TableCustomer, error) { return s.GetCustomer(ctx, acme) },
	} {
		got, err := read()
		require.NoError(t, err, name)
		require.Equal(t, []any{customer.Budgets, customer.RateLimitID, customer.RateLimit}, []any{got.Budgets, got.RateLimitID, got.RateLimit}, name)
		if name == "page" {
			require.Empty(t, got.Teams, "a page only counts them")
			continue
		}
		require.Len(t, got.Teams, 1, name)
		require.Equal(t, team.Budgets, got.Teams[0].Budgets, "%s: its team keeps a limit of its own", name)
	}
	listed, err := s.GetBudgets(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, append(slices.Clone(customer.Budgets), team.Budgets...), listed)
	rates, err := s.GetRateLimits(ctx)
	require.NoError(t, err)
	require.Equal(t, []tables.TableRateLimit{*customer.RateLimit}, rates)
	whole, err := s.GetGovernanceConfig(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, listed, whole.Budgets)
	require.Equal(t, rates, whole.RateLimits)

	t.Run("a longer period starts at the shorter one's cost", func(t *testing.T) {
		got := saveCustomer(t, s, customer, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(
			tables.TableBudget{ID: dayID, MaxLimit: 20, ResetDuration: "1d"}, tables.TableBudget{MaxLimit: 500, ResetDuration: "1M"})}}, false)
		require.Equal(t, []any{dayID, 20.0, 4.0, 4.0}, []any{got.Budgets[0].ID, got.Budgets[0].MaxLimit, got.Budgets[0].CurrentUsage, got.Budgets[1].CurrentUsage})
		require.EqualValues(t, tokens, *got.RateLimit.TokenMaxLimit, "the caps no edit names stay")
	})
	t.Run("the calendar switch is kept with and without a cap", func(t *testing.T) {
		aligned := *customer
		aligned.CalendarAligned = true
		got := saveCustomer(t, s, &aligned, OwnerLimitEdit{}, false)
		require.Equal(t, []bool{true, true, true}, []bool{got.CalendarAligned, got.Budgets[0].IsCalendarAligned, got.RateLimit.IsCalendarAligned})
		got = saveCustomer(t, s, &aligned, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(), RateLimit: &tables.TableRateLimit{}}}, false)
		require.Equal(t, []any{true, 0, (*tables.TableRateLimit)(nil)}, []any{got.CalendarAligned, len(got.Budgets), got.RateLimit})
		got = saveCustomer(t, s, got, OwnerLimitEdit{V2LimitEdit: tables.V2LimitEdit{Budgets: budgets(tables.TableBudget{MaxLimit: 1, ResetDuration: "1M"})}}, false)
		require.True(t, got.Budgets[0].IsCalendarAligned)
	})
	t.Run("deleted with its limit", func(t *testing.T) {
		require.NoError(t, s.DeleteCustomer(ctx, acme))
		limits, err := s.GetOwnerLimits(ctx, s.DB(), tables.LimitScopeCustomer, acme)
		require.NoError(t, err)
		require.Empty(t, limits)
		kept, err := s.GetTeam(ctx, "ml")
		require.NoError(t, err)
		require.Equal(t, []any{(*string)(nil), team.Budgets}, []any{kept.CustomerID, kept.Budgets}, "its team stays, with its limit")
		for _, model := range []any{&tables.TableBudget{}, &tables.TableRateLimit{}} {
			var rows int64
			require.NoError(t, s.DB().Model(model).Count(&rows).Error)
			require.Zero(t, rows, "%T", model)
		}
	})
}
