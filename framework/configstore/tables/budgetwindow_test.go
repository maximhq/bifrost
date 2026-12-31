package tables

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// utcDate builds a UTC instant for the calendar-period tables below.
func utcDate(year int, month time.Month, day, hour int) time.Time {
	return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
}

func BenchmarkWindowStartCalendarDurations(b *testing.B) {
	for _, duration := range []string{"1d", "7d", "1w", "2w", "1M", "3M"} {
		b.Run(duration, func(b *testing.B) {
			created := utcDate(2026, time.March, 10, 0)
			budget := TableBudget{ResetDuration: duration, CreatedAt: created, LastReset: created, IsCalendarAligned: true}
			now := created.Add(36 * time.Hour)
			b.ReportAllocs()
			for b.Loop() {
				budget.WindowStart(now)
			}
		})
	}
}

// TestCountCalendarPeriods verifies the override-cycle counter counts exactly the
// boundaries GetCalendarPeriodStart produces.
//
// The two must agree or a finite override on a calendar-aligned budget drifts away
// from the cadence the budget actually resets on: WindowsSinceAnchor uses this to
// decide how many granted windows have closed, while the reset path uses
// GetCalendarPeriodStart to decide when a window closes.
func TestCountCalendarPeriods(t *testing.T) {
	tests := []struct {
		name     string
		duration string
		from     time.Time
		to       time.Time
		want     int
	}{
		{name: "same day is zero", duration: "1d", from: utcDate(2026, time.March, 10, 1), to: utcDate(2026, time.March, 10, 23), want: 0},
		{name: "one day boundary", duration: "1d", from: utcDate(2026, time.March, 10, 23), to: utcDate(2026, time.March, 11, 1), want: 1},
		{name: "three day boundaries", duration: "1d", from: utcDate(2026, time.March, 10, 0), to: utcDate(2026, time.March, 13, 0), want: 3},
		{name: "day across month end", duration: "1d", from: utcDate(2026, time.March, 31, 12), to: utcDate(2026, time.April, 2, 1), want: 2},
		{name: "day across year end", duration: "1d", from: utcDate(2025, time.December, 31, 12), to: utcDate(2026, time.January, 1, 1), want: 1},

		// Weeks are counted from Monday, matching GetCalendarPeriodStart's snap.
		{name: "same week is zero", duration: "1w", from: utcDate(2026, time.March, 10, 0), to: utcDate(2026, time.March, 14, 0), want: 0},
		{name: "one week boundary", duration: "1w", from: utcDate(2026, time.March, 10, 0), to: utcDate(2026, time.March, 17, 0), want: 1},

		{name: "same month is zero", duration: "1M", from: utcDate(2026, time.March, 1, 0), to: utcDate(2026, time.March, 31, 23), want: 0},
		{name: "one month boundary", duration: "1M", from: utcDate(2026, time.March, 31, 23), to: utcDate(2026, time.April, 1, 0), want: 1},
		{name: "months across year end", duration: "1M", from: utcDate(2025, time.November, 15, 0), to: utcDate(2026, time.February, 3, 0), want: 3},

		{name: "same year is zero", duration: "1Y", from: utcDate(2026, time.January, 1, 0), to: utcDate(2026, time.December, 31, 23), want: 0},
		{name: "one year boundary", duration: "1Y", from: utcDate(2025, time.December, 31, 23), to: utcDate(2026, time.January, 1, 0), want: 1},

		// Not calendar suffixes, so there is no calendar boundary to count.
		{name: "hours are not a calendar period", duration: "1h", from: utcDate(2026, time.March, 10, 1), to: utcDate(2026, time.March, 12, 1), want: 0},
		{name: "reversed range is zero", duration: "1d", from: utcDate(2026, time.March, 12, 0), to: utcDate(2026, time.March, 10, 0), want: 0},
		{name: "empty duration is zero", duration: "", from: utcDate(2026, time.March, 10, 0), to: utcDate(2026, time.March, 12, 0), want: 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.want, CountCalendarPeriods(testCase.duration, testCase.from, testCase.to, QuarterStartNotApplicable))
		})
	}
}

// Multi-unit calendar settings must follow the rolling duration for both resets
// and finite override cycle accounting.
func TestCalendarAlignedMultipliersUseRollingWindows(t *testing.T) {
	created := utcDate(2026, time.March, 10, 0)
	for _, duration := range []string{"7d", "2w", "3M", "2Q", "2Y"} {
		t.Run(duration, func(t *testing.T) {
			span, err := ParseDuration(duration)
			require.NoError(t, err)
			budget := TableBudget{ResetDuration: duration, CreatedAt: created, LastReset: created, IsCalendarAligned: true}
			assert.False(t, IsCalendarAlignableDuration(duration))
			assert.Equal(t, created, budget.WindowStart(created.Add(span-time.Second)))
			assert.Equal(t, created.Add(span), budget.WindowStart(created.Add(span)))
			assert.Equal(t, 0, CountCalendarPeriods(duration, created, created.Add(span), time.January))
			budget.OverrideAnchorReset = &created
			budget.LastReset = created.Add(2 * span)
			assert.Equal(t, 2, budget.WindowsSinceAnchor())
		})
	}
}

// TestRollingWindowStart verifies the rolling lattice is a pure function of
// (anchor, duration, now) and always lands on a lattice point.
func TestRollingWindowStart(t *testing.T) {
	anchor := utcDate(2026, time.March, 10, 0)
	hour := time.Hour

	assert.True(t, RollingWindowStart(anchor, hour, anchor).Equal(anchor), "now at the anchor stays on the anchor")
	assert.True(t, RollingWindowStart(anchor, hour, anchor.Add(59*time.Minute)).Equal(anchor), "inside the first window stays on the anchor")
	assert.True(t, RollingWindowStart(anchor, hour, anchor.Add(hour)).Equal(anchor.Add(hour)), "exactly on a boundary lands on it")
	assert.True(t, RollingWindowStart(anchor, hour, anchor.Add(90*time.Minute)).Equal(anchor.Add(hour)), "mid second window snaps back")

	// A long gap collapses to the current lattice point in one step rather than
	// requiring one call per elapsed window.
	assert.True(t, RollingWindowStart(anchor, hour, anchor.Add(240*hour+17*time.Minute)).Equal(anchor.Add(240*hour)),
		"a ten day gap lands on the current window boundary")

	// Clock skew and misconfiguration must never produce a target before the anchor
	// or a perpetually-due target.
	assert.True(t, RollingWindowStart(anchor, hour, anchor.Add(-time.Hour)).Equal(anchor), "now before the anchor clamps to the anchor")
	assert.True(t, RollingWindowStart(anchor, 0, anchor.Add(time.Hour)).Equal(anchor), "zero duration returns the anchor")
	assert.True(t, RollingWindowStart(anchor, -time.Hour, anchor.Add(time.Hour)).Equal(anchor), "negative duration returns the anchor")
}

// TestWindowStartCalendarAlignedSubDayUsesRollingLattice pins the case that was
// silently broken: a calendar-aligned budget whose duration is shorter than a day.
//
// IsCalendarAlignableDuration only accepts d/w/M/Y, so a calendar-aligned "1h" budget
// falls through to the rolling branch. Before the lattice that branch stamped each
// node's own clock, so these budgets diverged across a cluster exactly like plain
// rolling ones, despite the operator having asked for alignment.
func TestWindowStartCalendarAlignedSubDayUsesRollingLattice(t *testing.T) {
	created := utcDate(2026, time.March, 10, 0)
	budget := &TableBudget{
		ResetDuration:     "1h",
		CreatedAt:         created,
		LastReset:         created,
		IsCalendarAligned: true,
	}

	// Two different observation instants inside the same window must agree, which is
	// what makes two nodes with out-of-phase tickers agree.
	first := budget.WindowStart(created.Add(90 * time.Minute))
	second := budget.WindowStart(created.Add(119 * time.Minute))
	assert.True(t, first.Equal(second), "two instants in one window must give the same boundary: %s vs %s", first, second)
	assert.True(t, first.Equal(created.Add(time.Hour)), "boundary must be a lattice point past CreatedAt, got %s", first)
}

// TestWindowStartCalendarAlignedDayUsesCalendarBoundary verifies a calendar-aligned
// budget with a calendar-scale duration snaps to midnight UTC rather than to the
// CreatedAt lattice, which is what the flag is for.
func TestWindowStartCalendarAlignedDayUsesCalendarBoundary(t *testing.T) {
	// Deliberately created mid-afternoon so the CreatedAt lattice and the calendar
	// boundary cannot coincide by accident.
	created := utcDate(2026, time.March, 10, 15)
	budget := &TableBudget{
		ResetDuration:     "1d",
		CreatedAt:         created,
		LastReset:         created,
		IsCalendarAligned: true,
	}

	now := utcDate(2026, time.March, 12, 9)
	got := budget.WindowStart(now)
	assert.True(t, got.Equal(utcDate(2026, time.March, 12, 0)),
		"calendar-aligned daily budget should snap to midnight UTC, got %s", got)
}

// TestCalendarAlignedOverrideSpansExactlyGrantedPeriods verifies a finite override on
// a calendar-aligned budget expires after exactly the granted number of calendar
// periods, using the calendar counter rather than rolling arithmetic.
func TestCalendarAlignedOverrideSpansExactlyGrantedPeriods(t *testing.T) {
	// Granted mid-afternoon; the anchor is the calendar period start, as
	// UpdateBudgetOverride computes it via WindowStart.
	grantDay := utcDate(2026, time.March, 10, 0)
	budget := &TableBudget{
		MaxLimit:          100,
		ResetDuration:     "1d",
		CreatedAt:         utcDate(2026, time.March, 1, 15),
		LastReset:         grantDay,
		IsCalendarAligned: true,
	}
	require.NoError(t, budget.SetOverrideAt(25, BudgetOverrideModeCycles, 3, grantDay))
	require.Equal(t, 3, budget.OverrideCyclesRemaining)
	require.Equal(t, 125.0, budget.EffectiveMaxLimit())

	// Each midnight closes one granted period.
	for day, wantRemaining := range map[int]int{11: 2, 12: 1} {
		budget.LastReset = utcDate(2026, time.March, day, 0)
		budget.RefreshOverrideCyclesRemaining()
		assert.Equal(t, wantRemaining, budget.OverrideCyclesRemaining, "after midnight on March %d", day)
		assert.True(t, budget.HasActiveOverride(), "override should still be active on March %d", day)
	}

	// The third midnight exhausts the grant.
	budget.LastReset = utcDate(2026, time.March, 13, 0)
	budget.RefreshOverrideCyclesRemaining()
	assert.False(t, budget.HasActiveOverride(), "a 3 period grant must be spent after 3 midnights")
	assert.Equal(t, 100.0, budget.EffectiveMaxLimit())
}

// TestCalendarAlignedOverrideSurvivesConfigReload verifies a config reload replaying
// the persisted grant cannot hand back a spent period on a calendar-aligned budget.
func TestCalendarAlignedOverrideSurvivesConfigReload(t *testing.T) {
	grantDay := utcDate(2026, time.March, 10, 0)
	budget := &TableBudget{
		MaxLimit:          100,
		ResetDuration:     "1d",
		CreatedAt:         utcDate(2026, time.March, 1, 15),
		LastReset:         grantDay,
		IsCalendarAligned: true,
	}
	require.NoError(t, budget.SetOverrideAt(25, BudgetOverrideModeCycles, 3, grantDay))

	// Snapshot as the database holds it at grant time.
	pristine := *budget

	budget.LastReset = utcDate(2026, time.March, 12, 0)
	budget.RefreshOverrideCyclesRemaining()
	require.Equal(t, 1, budget.OverrideCyclesRemaining, "two midnights closed, so one period should remain")

	// The reload replays the pristine grant onto the advanced boundary, exactly as
	// a reload of the row does: grant from the row, LastReset preserved, then derive.
	reloaded := pristine
	reloaded.LastReset = budget.LastReset
	reloaded.RefreshOverrideCyclesRemaining()
	assert.Equal(t, 1, reloaded.OverrideCyclesRemaining,
		"reload resurrected a spent calendar period: %d remaining, want 1", reloaded.OverrideCyclesRemaining)
}

// TestCalendarAlignedOverrideToleratesWireJitter verifies a sub-microsecond shift in
// either boundary cannot change the calendar period count.
//
// This is not a theoretical concern. A grant anchor and a LastReset are both period
// starts, so each sits exactly on midnight, and a JSON round trip shifts a nanosecond
// timestamp by a few hundred nanoseconds. A negative shift drops the value into the
// previous day, which changed the count by a whole period: on a daily budget the
// override expired a day early. The calendar path needs the same tolerance the rolling
// path does, for exactly the same edge-of-truncation reason.
func TestCalendarAlignedOverrideToleratesWireJitter(t *testing.T) {
	grantDay := utcDate(2026, time.March, 10, 0)
	resetDay := utcDate(2026, time.March, 12, 0)
	jitters := []time.Duration{-500 * time.Nanosecond, -1 * time.Nanosecond, 0, time.Nanosecond, 500 * time.Nanosecond}

	for _, anchorJitter := range jitters {
		for _, resetJitter := range jitters {
			shiftedAnchor := grantDay.Add(anchorJitter)
			budget := &TableBudget{
				MaxLimit:            100,
				ResetDuration:       "1d",
				CreatedAt:           utcDate(2026, time.March, 1, 15),
				LastReset:           resetDay.Add(resetJitter),
				IsCalendarAligned:   true,
				OverrideAmount:      25,
				OverrideMode:        BudgetOverrideModeCycles,
				OverrideCyclesTotal: 3,
				OverrideAnchorReset: &shiftedAnchor,
			}
			budget.RefreshOverrideCyclesRemaining()
			assert.Equal(t, 1, budget.OverrideCyclesRemaining,
				"anchor %s / reset %s jitter changed the calendar period count", anchorJitter, resetJitter)
		}
	}
}

// TestIsCalendarAlignableDurationIncludesQuarter verifies a quarter has a
// calendar boundary, alongside the day/week/month/year windows.
func TestIsCalendarAlignableDurationIncludesQuarter(t *testing.T) {
	assert.True(t, IsCalendarAlignableDuration("1Q"))
	assert.False(t, IsCalendarAlignableDuration("2Q"))
	assert.False(t, IsCalendarAlignableDuration("1q"))
	assert.False(t, IsCalendarAlignableDuration("1h"))
	assert.False(t, IsCalendarAlignableDuration("30m"))
}

// TestGetCalendarPeriodStartQuarter walks every month of the year against three
// fiscal starts and asserts the snapped boundary.
//
// A quarter is not a new kind of boundary, only a different choice of which
// month-start to land on, so every result must be the 1st at midnight UTC -
// exactly what the monthly case guarantees.
//
// The January, April and October rows are deliberately identical, not a
// copy-paste slip. Quarter boundaries repeat every three months, so a start
// month only changes them modulo 3: January, April, July and October all snap
// to Jan/Apr/Jul/Oct. The common fiscal years - April in the UK and India,
// October for the US federal year, July in Australia - therefore reset on the
// same dates as calendar quarters and differ only in which quarter is labelled
// Q1. February is included because it is one of the eight start months that
// genuinely move the boundaries.
func TestGetCalendarPeriodStartQuarter(t *testing.T) {
	testCases := []struct {
		quarterStart time.Month
		// wantMonth[i] is the quarter-start month for a probe date in month i+1.
		wantMonth [12]time.Month
	}{
		{
			// Calendar quarters: Jan-Mar, Apr-Jun, Jul-Sep, Oct-Dec.
			quarterStart: time.January,
			wantMonth: [12]time.Month{
				time.January, time.January, time.January,
				time.April, time.April, time.April,
				time.July, time.July, time.July,
				time.October, time.October, time.October,
			},
		},
		{
			// April fiscal year: Apr-Jun, Jul-Sep, Oct-Dec, Jan-Mar.
			quarterStart: time.April,
			wantMonth: [12]time.Month{
				time.January, time.January, time.January,
				time.April, time.April, time.April,
				time.July, time.July, time.July,
				time.October, time.October, time.October,
			},
		},
		{
			// US federal fiscal year: Oct-Dec, Jan-Mar, Apr-Jun, Jul-Sep.
			quarterStart: time.October,
			wantMonth: [12]time.Month{
				time.January, time.January, time.January,
				time.April, time.April, time.April,
				time.July, time.July, time.July,
				time.October, time.October, time.October,
			},
		},
		{
			// A start month that is not itself on a calendar-quarter boundary
			// shifts every boundary by one month: Feb-Apr, May-Jul, Aug-Oct, Nov-Jan.
			quarterStart: time.February,
			wantMonth: [12]time.Month{
				time.November, time.February, time.February,
				time.February, time.May, time.May,
				time.May, time.August, time.August,
				time.August, time.November, time.November,
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.quarterStart.String(), func(t *testing.T) {
			for month := 1; month <= 12; month++ {
				// Probe mid-month so the result cannot accidentally match the input.
				probe := time.Date(2026, time.Month(month), 17, 13, 45, 30, 500, time.UTC)
				got := GetCalendarPeriodStart("1Q", probe, testCase.quarterStart)

				assert.Equal(t, testCase.wantMonth[month-1], got.Month(),
					"probe %s with quarter start %s", probe.Format("2006-01"), testCase.quarterStart)
				assert.Equal(t, 1, got.Day(), "a quarter boundary is always the 1st")
				assert.Equal(t, 0, got.Hour())
				assert.Equal(t, 0, got.Minute())
				assert.Equal(t, 0, got.Second())
				assert.Equal(t, 0, got.Nanosecond())
				assert.Equal(t, time.UTC, got.Location())
				assert.False(t, got.After(probe), "the period start cannot be in the future")
			}
		})
	}
}

// TestGetCalendarPeriodStartQuarterWrapsAcrossTheYear pins the year boundary.
//
// Under an April fiscal start the final quarter is Jan-Mar of the *following*
// calendar year, so the snapped boundary has to move back into January of the
// probe's own year rather than forward into the next one. This is the case an
// implementation built on "months since January" gets wrong.
func TestGetCalendarPeriodStartQuarterWrapsAcrossTheYear(t *testing.T) {
	// February 2027 under an April start belongs to the Jan-Mar 2027 quarter.
	feb2027 := time.Date(2027, time.February, 10, 0, 0, 0, 0, time.UTC)
	assert.Equal(t,
		time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC),
		GetCalendarPeriodStart("1Q", feb2027, time.April))

	// December 2026 under an April start belongs to the Oct-Dec 2026 quarter.
	dec2026 := time.Date(2026, time.December, 31, 23, 59, 59, 0, time.UTC)
	assert.Equal(t,
		time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC),
		GetCalendarPeriodStart("1Q", dec2026, time.April))

	// January 2026 under a November start belongs to the Nov 2025 - Jan 2026 quarter,
	// so the boundary is in the previous calendar year.
	jan2026 := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	assert.Equal(t,
		time.Date(2025, time.November, 1, 0, 0, 0, 0, time.UTC),
		GetCalendarPeriodStart("1Q", jan2026, time.November))
}

func TestGetCalendarPeriodStartMultiUnitDoesNotSnap(t *testing.T) {
	probe := time.Date(2026, time.May, 20, 12, 30, 0, 0, time.UTC)
	for _, duration := range []string{"7d", "2w", "3M", "2Q", "2Y"} {
		assert.Equal(t, probe, GetCalendarPeriodStart(duration, probe, time.January), duration)
	}
}

// TestCountCalendarPeriodsQuarter verifies the override-cycle counter counts
// quarter boundaries.
func TestCountCalendarPeriodsQuarter(t *testing.T) {
	testCases := []struct {
		name         string
		quarterStart time.Month
		from, to     time.Time
		want         int
	}{
		{
			name:         "same quarter crosses nothing",
			quarterStart: time.January,
			from:         time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.March, 31, 23, 0, 0, 0, time.UTC),
			want:         0,
		},
		{
			name:         "one boundary",
			quarterStart: time.January,
			from:         time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
			want:         1,
		},
		{
			name:         "a full year is four quarters",
			quarterStart: time.January,
			from:         time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC),
			want:         4,
		},
		{
			// Feb-Apr / May-Jul / Aug-Oct / Nov-Jan: Mar 1 to Apr 1 stays inside
			// Feb-Apr, where a January start would have crossed into Apr-Jun.
			name:         "february start moves the boundary off the calendar quarter",
			quarterStart: time.February,
			from:         time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
			want:         0,
		},
		{
			// The same interval under a January start does cross a boundary,
			// which is what makes the case above meaningful rather than incidental.
			name:         "january start crosses where february start does not",
			quarterStart: time.January,
			from:         time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
			want:         1,
		},
		{
			// Under a February start the Nov-Jan quarter spans the new year, so
			// December to December crosses nothing despite the calendar rollover
			// being one day away.
			name:         "quarter spanning the new year does not cross in december",
			quarterStart: time.February,
			from:         time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC),
			want:         0,
		},
		{
			name:         "to before from counts nothing",
			quarterStart: time.January,
			from:         time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC),
			to:           time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
			want:         0,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.want,
				CountCalendarPeriods("1Q", testCase.from, testCase.to, testCase.quarterStart))
		})
	}
}

// TestCountCalendarPeriodsQuarterAgreesWithGetCalendarPeriodStart is the
// invariant that keeps finite overrides honest.
//
// A budget's override consumption is derived by counting periods, while its
// resets are driven by snapping to period starts. If the two disagree by even
// one, a finite override expires a whole quarter early or lives a quarter too
// long. Rather than restate the arithmetic, this walks four years a day at a
// time and asserts the count equals the number of distinct boundaries actually
// produced.
func TestCountCalendarPeriodsQuarterAgreesWithGetCalendarPeriodStart(t *testing.T) {
	for _, quarterStart := range []time.Month{time.January, time.February, time.April, time.October, time.December} {
		t.Run(quarterStart.String(), func(t *testing.T) {
			from := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			previous := GetCalendarPeriodStart("1Q", from, quarterStart)
			boundaries := 0

			for day := 1; day <= 4*365; day++ {
				to := from.AddDate(0, 0, day)
				current := GetCalendarPeriodStart("1Q", to, quarterStart)
				if !current.Equal(previous) {
					boundaries++
					previous = current
				}
				require.Equal(t, boundaries, CountCalendarPeriods("1Q", from, to, quarterStart),
					"day %d (%s)", day, to.Format("2006-01-02"))
			}
		})
	}
}

// TestWindowStartCalendarAlignedQuarterUsesBudgetQuarterStart verifies the
// budget's own quarter definition drives its window, not a global default.
func TestWindowStartCalendarAlignedQuarterUsesBudgetQuarterStart(t *testing.T) {
	now := time.Date(2026, time.May, 15, 8, 0, 0, 0, time.UTC)

	januaryBudget := &TableBudget{
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		CreatedAt:         time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
	}
	assert.Equal(t,
		time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
		januaryBudget.WindowStart(now))

	aprilBudget := &TableBudget{
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		CreatedAt:         time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
		ResetConfig:       &BudgetResetConfig{QuarterStartMonth: int(time.April)},
	}
	assert.Equal(t,
		time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
		aprilBudget.WindowStart(now))

	// February start puts 15 May inside the May-Jul quarter, which is where the
	// two definitions visibly diverge.
	februaryBudget := &TableBudget{
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		CreatedAt:         time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
		ResetConfig:       &BudgetResetConfig{QuarterStartMonth: int(time.February)},
	}
	assert.Equal(t,
		time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
		februaryBudget.WindowStart(now))
}

// TestWindowStartRollingQuarterUsesCreatedAtLattice verifies a quarterly budget
// that is not calendar-aligned keeps the existing rolling behaviour: a 90-day
// lattice anchored on CreatedAt, ignoring the quarter definition entirely.
func TestWindowStartRollingQuarterUsesCreatedAtLattice(t *testing.T) {
	createdAt := time.Date(2026, time.January, 17, 9, 30, 0, 0, time.UTC)
	budget := &TableBudget{
		ResetDuration: "1Q",
		CreatedAt:     createdAt,
		ResetConfig:   &BudgetResetConfig{QuarterStartMonth: int(time.April)},
	}

	// Two days in: still inside the first window.
	assert.Equal(t, createdAt, budget.WindowStart(createdAt.AddDate(0, 0, 2)))

	// 91 days in: exactly one 90-day window has closed.
	assert.Equal(t, createdAt.Add(90*24*time.Hour), budget.WindowStart(createdAt.AddDate(0, 0, 91)))

	// The boundary is a lattice point, never the calendar quarter start.
	assert.NotEqual(t, 1, budget.WindowStart(createdAt.AddDate(0, 0, 91)).Day())
}

// TestWindowsSinceAnchorQuarterSpansGrantedQuarters verifies a finite override on
// a calendar-aligned quarterly budget is consumed one quarter at a time, using
// the budget's own fiscal start.
func TestWindowsSinceAnchorQuarterSpansGrantedQuarters(t *testing.T) {
	// April fiscal start: boundaries at Apr 1, Jul 1, Oct 1, Jan 1.
	anchor := time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)
	budget := &TableBudget{
		MaxLimit:          100,
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		LastReset:         anchor,
		ResetConfig:       &BudgetResetConfig{QuarterStartMonth: int(time.April)},
	}
	require.NoError(t, budget.SetOverrideAt(50, BudgetOverrideModeCycles, 2, anchor))
	require.Equal(t, 2, budget.OverrideCyclesRemaining)

	// One quarter closes.
	budget.LastReset = time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, 1, budget.WindowsSinceAnchor())
	budget.RefreshOverrideCyclesRemaining()
	assert.Equal(t, 1, budget.OverrideCyclesRemaining)
	assert.Equal(t, 150.0, budget.EffectiveMaxLimit())

	// The second quarter closes and the grant is spent.
	budget.LastReset = time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, 2, budget.WindowsSinceAnchor())
	budget.RefreshOverrideCyclesRemaining()
	assert.Equal(t, 0, budget.OverrideCyclesRemaining)
	assert.Equal(t, 100.0, budget.EffectiveMaxLimit())
}

// TestQuarterlyBudgetResetIsNotPerpetuallyDue is the regression guard for the
// ordering hazard that split this work across two branches.
//
// Marking "Q" calendar-alignable without teaching GetCalendarPeriodStart about
// it sends WindowStart into its default branch, which returns now. Because now
// is always after LastReset, the reset path would find the budget due on every
// single ticker tick and zero its usage continuously. The assertion is simply
// that a freshly reset budget is not immediately due again.
func TestQuarterlyBudgetResetIsNotPerpetuallyDue(t *testing.T) {
	now := time.Date(2026, time.May, 15, 8, 0, 0, 0, time.UTC)

	for _, quarterStart := range []time.Month{time.January, time.April, time.October} {
		budget := &TableBudget{
			ResetDuration:     "1Q",
			IsCalendarAligned: true,
			CreatedAt:         time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
			ResetConfig:       &BudgetResetConfig{QuarterStartMonth: int(quarterStart)},
		}
		// Simulate the reset path having just run.
		budget.LastReset = budget.WindowStart(now)

		assert.False(t, budget.WindowStart(now).After(budget.LastReset),
			fmt.Sprintf("quarter start %s: budget is due again immediately after resetting", quarterStart))

		// Still not due an hour later, well inside the quarter.
		later := now.Add(time.Hour)
		assert.False(t, budget.WindowStart(later).After(budget.LastReset),
			fmt.Sprintf("quarter start %s: budget became due an hour into its quarter", quarterStart))
	}
}

// TestAdoptCalendarAlignmentPreservesTheOpenWindow pins the switch-over contract:
// turning calendar alignment on must not cost the owner its accumulated usage.
//
// Without adoption, a window opened before the current boundary is already due
// the moment the flag flips, because budgetResetTarget resets whenever
// WindowStart(now) is after LastReset. Adoption moves LastReset forward onto the
// boundary instead, which the forward-only guard permits, so the window becomes
// current rather than overdue and its usage survives to the next real boundary.
func TestAdoptCalendarAlignmentPreservesTheOpenWindow(t *testing.T) {
	now := time.Date(2026, time.February, 5, 12, 0, 0, 0, time.UTC)
	monthStart := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)

	newBudget := func(duration string, lastReset time.Time) *TableBudget {
		return &TableBudget{
			ID:                "adopt-budget",
			MaxLimit:          100,
			CurrentUsage:      42,
			ResetDuration:     duration,
			IsCalendarAligned: true,
			CreatedAt:         lastReset,
			LastReset:         lastReset,
		}
	}

	t.Run("a window opened before the boundary is adopted onto it", func(t *testing.T) {
		budget := newBudget("1M", time.Date(2026, time.January, 10, 9, 0, 0, 0, time.UTC))

		assert.True(t, budget.AdoptCalendarAlignment(now), "the window moved, so adoption reports a change")
		assert.True(t, budget.LastReset.Equal(monthStart), "the window is re-anchored on the boundary it now follows")
		assert.Equal(t, 42.0, budget.CurrentUsage, "adoption must never spend the operator's usage")
		assert.False(t, budget.WindowStart(now).After(budget.LastReset),
			"and the budget must no longer read as due, which is the whole point")
	})

	t.Run("a window opened after the boundary is left alone", func(t *testing.T) {
		lastReset := time.Date(2026, time.February, 3, 9, 0, 0, 0, time.UTC)
		budget := newBudget("1M", lastReset)

		assert.False(t, budget.AdoptCalendarAlignment(now), "nothing to move")
		assert.True(t, budget.LastReset.Equal(lastReset), "an already-current window keeps its own start")
	})

	t.Run("the boundary is never moved backwards", func(t *testing.T) {
		lastReset := time.Date(2026, time.February, 20, 9, 0, 0, 0, time.UTC)
		budget := newBudget("1M", lastReset)

		assert.False(t, budget.AdoptCalendarAlignment(now))
		assert.True(t, budget.LastReset.Equal(lastReset),
			"rewinding would re-open a window the cluster already agreed was spent")
	})

	t.Run("a sub-day window is not adopted", func(t *testing.T) {
		lastReset := time.Date(2026, time.February, 5, 9, 30, 0, 0, time.UTC)
		budget := newBudget("1h", lastReset)

		assert.False(t, budget.AdoptCalendarAlignment(now),
			"an hourly window has no calendar boundary, so alignment leaves it rolling")
		assert.True(t, budget.LastReset.Equal(lastReset))
	})

	t.Run("an unaligned budget is not adopted", func(t *testing.T) {
		lastReset := time.Date(2026, time.January, 10, 9, 0, 0, 0, time.UTC)
		budget := newBudget("1M", lastReset)
		budget.IsCalendarAligned = false

		assert.False(t, budget.AdoptCalendarAlignment(now),
			"adoption belongs to the switch-over, not to every config write")
		assert.True(t, budget.LastReset.Equal(lastReset))
	})

	t.Run("a quarterly budget adopts its fiscal boundary", func(t *testing.T) {
		budget := newBudget("1Q", time.Date(2025, time.December, 10, 9, 0, 0, 0, time.UTC))
		budget.ResetConfig = &BudgetResetConfig{QuarterStartMonth: int(time.February)}

		assert.True(t, budget.AdoptCalendarAlignment(now))
		assert.True(t, budget.LastReset.Equal(time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)),
			"a February fiscal year opens Q1 on Feb 1, not on the calendar quarter")
	})
}

// TestAdoptCalendarAlignmentOnRateLimits mirrors the budget contract for the two
// counters a rate limit carries.
//
// Token and request counters keep independent durations and independent
// LastReset values, so adoption is decided per counter. rateLimitResetTarget
// applies the same "boundary after last reset" rule as budgets, which means the
// same switch-over would otherwise clear a counter the operator was still using.
func TestAdoptCalendarAlignmentOnRateLimits(t *testing.T) {
	now := time.Date(2026, time.February, 5, 12, 0, 0, 0, time.UTC)
	monthStart := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	dayStart := time.Date(2026, time.February, 5, 0, 0, 0, 0, time.UTC)
	stale := time.Date(2026, time.January, 10, 9, 0, 0, 0, time.UTC)

	newRateLimit := func(tokenDuration, requestDuration string) *TableRateLimit {
		return &TableRateLimit{
			ID:                   "adopt-rate-limit",
			TokenResetDuration:   &tokenDuration,
			TokenCurrentUsage:    900,
			TokenLastReset:       stale,
			RequestResetDuration: &requestDuration,
			RequestCurrentUsage:  17,
			RequestLastReset:     stale,
			IsCalendarAligned:    true,
		}
	}

	t.Run("each counter adopts its own boundary", func(t *testing.T) {
		rl := newRateLimit("1M", "1d")

		assert.True(t, rl.AdoptCalendarAlignment(now), "both counters moved")
		assert.True(t, rl.TokenLastReset.Equal(monthStart), "the monthly counter adopts the month boundary")
		assert.True(t, rl.RequestLastReset.Equal(dayStart), "the daily counter adopts midnight, not the month boundary")
		assert.Equal(t, int64(900), rl.TokenCurrentUsage, "adoption must not clear a counter")
		assert.Equal(t, int64(17), rl.RequestCurrentUsage)
	})

	t.Run("a sub-day counter is left rolling while its sibling adopts", func(t *testing.T) {
		rl := newRateLimit("1M", "1h")

		assert.True(t, rl.AdoptCalendarAlignment(now), "the monthly counter still moves")
		assert.True(t, rl.TokenLastReset.Equal(monthStart))
		assert.True(t, rl.RequestLastReset.Equal(stale),
			"an hourly counter has no calendar boundary, so it keeps its rolling anchor")
	})

	t.Run("an unaligned rate limit is not adopted", func(t *testing.T) {
		rl := newRateLimit("1M", "1d")
		rl.IsCalendarAligned = false

		assert.False(t, rl.AdoptCalendarAlignment(now))
		assert.True(t, rl.TokenLastReset.Equal(stale))
		assert.True(t, rl.RequestLastReset.Equal(stale))
	})

	t.Run("counters with no duration are skipped", func(t *testing.T) {
		rl := &TableRateLimit{ID: "no-durations", IsCalendarAligned: true, TokenLastReset: stale, RequestLastReset: stale}

		assert.False(t, rl.AdoptCalendarAlignment(now))
		assert.True(t, rl.TokenLastReset.Equal(stale))
	})
}

// TestNextResetAt verifies the next reset is the boundary that closes the window
// containing now, and that it is exactly the boundary WindowStart reports once
// that window has closed, so the quota response and the reset path agree.
func TestNextResetAt(t *testing.T) {
	now := utcDate(2026, time.November, 15, 10) // a Sunday
	longAgo := utcDate(2020, time.January, 1, 0)
	at := func(t time.Time) *time.Time { return &t }
	tests := []struct {
		name         string
		duration     string
		aligned      bool
		anchor       time.Time
		lastReset    time.Time
		quarterStart time.Month
		now          time.Time
		want         *time.Time
	}{
		{name: "day", duration: "1d", aligned: true, now: now, want: at(utcDate(2026, time.November, 16, 0))},
		{name: "day at the boundary moves to the next one", duration: "1d", aligned: true, now: utcDate(2026, time.November, 15, 0), want: at(utcDate(2026, time.November, 16, 0))},
		{name: "week from a Sunday", duration: "1w", aligned: true, now: now, want: at(utcDate(2026, time.November, 16, 0))},
		{name: "week from a Monday", duration: "1w", aligned: true, now: utcDate(2026, time.November, 16, 10), want: at(utcDate(2026, time.November, 23, 0))},
		{name: "month", duration: "1M", aligned: true, lastReset: longAgo, now: now, want: at(utcDate(2026, time.December, 1, 0))},
		{name: "month across the year end", duration: "1M", aligned: true, now: utcDate(2026, time.December, 31, 23), want: at(utcDate(2027, time.January, 1, 0))},
		{name: "calendar quarter", duration: "1Q", aligned: true, quarterStart: time.January, now: now, want: at(utcDate(2027, time.January, 1, 0))},
		{name: "fiscal quarter starting in February", duration: "1Q", aligned: true, quarterStart: time.February, now: now, want: at(utcDate(2027, time.February, 1, 0))},
		{name: "year", duration: "1Y", aligned: true, now: now, want: at(utcDate(2027, time.January, 1, 0))},
		{name: "rolling day", duration: "1d", anchor: utcDate(2026, time.November, 10, 6), now: now, want: at(utcDate(2026, time.November, 16, 6))},
		{name: "multi-unit duration stays rolling when aligned", duration: "7d", aligned: true, anchor: utcDate(2026, time.November, 1, 0), now: now, want: at(utcDate(2026, time.November, 22, 0))},
		{name: "rolling month is 30 days", duration: "1M", anchor: utcDate(2026, time.October, 1, 0), now: now, want: at(utcDate(2026, time.November, 30, 0))},
		{name: "Go duration", duration: "1h30m", anchor: utcDate(2026, time.November, 15, 0), now: now, want: at(time.Date(2026, time.November, 15, 10, 30, 0, 0, time.UTC))},
		{name: "last reset far in the past anchors when created_at is zero", duration: "1h", lastReset: longAgo, now: now, want: at(utcDate(2026, time.November, 15, 11))},
		{name: "empty duration", duration: "", anchor: longAgo, now: now},
		{name: "unparseable duration", duration: "soon", anchor: longAgo, now: now},
		{name: "zero duration", duration: "0h", anchor: longAgo, now: now},
		{name: "no anchor", duration: "1h", now: now},
		{name: "never", duration: "never", anchor: longAgo, lastReset: longAgo, now: now},
		{name: "never ignores calendar alignment", duration: "never", aligned: true, anchor: longAgo, now: now},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NextResetAt(tt.duration, tt.aligned, tt.anchor, tt.lastReset, tt.now, tt.quarterStart)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.True(t, got.Equal(*tt.want), "got %v, want %v", *got, *tt.want)
			assert.True(t, got.After(tt.now))

			budget := TableBudget{ResetDuration: tt.duration, IsCalendarAligned: tt.aligned, CreatedAt: tt.anchor, LastReset: tt.lastReset}
			if IsQuarterlyDuration(tt.duration) {
				budget.ResetConfig = &BudgetResetConfig{QuarterStartMonth: int(tt.quarterStart)}
			}
			require.NotNil(t, budget.NextReset(tt.now))
			assert.True(t, budget.NextReset(tt.now).Equal(*got))
			assert.True(t, budget.WindowStart(*got).Equal(*got), "the reset path opens a window at the next reset")
			assert.True(t, budget.WindowStart(got.Add(-time.Nanosecond)).Before(*got), "and not before it")
		})
	}
}

// TestRollingResetDue pins that a row's creation is not a reset boundary: the database stamps
// CreatedAt just after the caller set the opening LastReset, and that window must stay open until
// the next lattice point. Creation does close a window that ended a full duration before it.
func TestRollingResetDue(t *testing.T) {
	hour := time.Hour
	created := utcDate(2026, time.March, 10, 0)
	opened := created.Add(-3 * time.Millisecond)

	due := func(lastReset, now time.Time) bool {
		return RollingResetDue(created, lastReset, RollingWindowStart(created, hour, now), hour)
	}
	assert.False(t, due(opened, created.Add(time.Minute)), "a new row's first window stays open")
	assert.False(t, due(opened, created.Add(59*time.Minute)), "until its first lattice point")
	assert.True(t, due(opened, created.Add(hour)), "the first lattice point resets it")
	assert.False(t, due(created.Add(hour), created.Add(90*time.Minute)), "a reset onto the lattice stays put")
	assert.True(t, due(created.Add(-2*hour), created.Add(time.Minute)), "a window that ended before creation resets at creation")
	assert.True(t, due(created.Add(-hour), created.Add(time.Minute)), "exactly one window before creation has ended")
	assert.False(t, RollingResetDue(created, created, created, hour), "a target equal to the last reset is never due")
}

// TestRollingWindowEnded: a budget's window has ended once its rolling schedule, anchored at its creation,
// passes a boundary after the last reset, whatever its alignment flag says. A window still open, one whose
// creation time is ahead of this clock, and one that never resets have not ended.
func TestRollingWindowEnded(t *testing.T) {
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	nov16 := time.Date(2026, time.November, 16, 0, 0, 0, 0, time.UTC)
	nov20 := time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
	dec1 := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name               string
		duration           string
		created, lastReset time.Time
		want               bool
	}{
		{name: "a rolling month closed Dec 16", duration: "1M", created: nov16, lastReset: nov16, want: true},
		{name: "a rolling month open to Dec 20", duration: "1M", created: nov20, lastReset: nov20},
		{name: "the last reset is the rolling boundary", duration: "1d", created: nov20, lastReset: now.Truncate(24 * time.Hour)},
		{name: "a creation stamped just after the opening reset is not a boundary", duration: "1M", created: nov20.Add(time.Second), lastReset: nov20},
		{name: "a creation time ahead of this clock is not a window that ran out", duration: "1M", created: now.Add(time.Hour), lastReset: nov20},
		{name: "a creation time a window after the last reset but ahead of this clock", duration: "1M", created: nov20.Add(30 * 24 * time.Hour), lastReset: nov20},
		{name: "without a creation time the last reset is the anchor, open", duration: "1M", lastReset: dec1},
		{name: "without a creation time the last reset is the anchor, ended", duration: "1w", lastReset: dec1, want: true},
		{name: "a sub-day window", duration: "1h", created: nov16, lastReset: now.Add(-2 * time.Hour), want: true},
		{name: "a window that never resets", duration: ResetDurationNever, created: nov16},
		{name: "an unparseable duration", duration: "soon", created: nov16, lastReset: nov16},
		{name: "a non-positive duration", duration: "0h", created: nov16, lastReset: nov16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, aligned := range []bool{false, true} {
				budget := &TableBudget{ID: "b", ResetDuration: tc.duration, IsCalendarAligned: aligned, CreatedAt: tc.created, LastReset: tc.lastReset}
				assert.Equal(t, tc.want, budget.RollingWindowEnded(now), "aligned=%v", aligned)
			}
		})
	}
	assert.False(t, (*TableBudget)(nil).RollingWindowEnded(now))
}

// TestRollingWindowsEnded: a rate limit's token and request windows end apart, each on its own duration and
// last reset, and a counter without a duration has no window to end.
func TestRollingWindowsEnded(t *testing.T) {
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	monthEnded := time.Date(2026, time.November, 16, 0, 0, 0, 0, time.UTC)
	monthOpen := time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
	month, week, day := "1M", "1w", "1d"
	cases := []struct {
		name                           string
		tokenDuration, requestDuration *string
		tokenReset, requestReset       time.Time
		wantToken, wantRequest         bool
	}{
		{name: "token ended", tokenDuration: &month, tokenReset: monthEnded, requestDuration: &week, requestReset: time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC), wantToken: true},
		{name: "request ended", tokenDuration: &month, tokenReset: monthOpen, requestDuration: &day, requestReset: time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC), wantRequest: true},
		{name: "both ended", tokenDuration: &month, tokenReset: monthEnded, requestDuration: &day, requestReset: monthEnded, wantToken: true, wantRequest: true},
		{name: "neither ended", tokenDuration: &month, tokenReset: monthOpen, requestDuration: &day, requestReset: now.Add(-time.Hour)},
		{name: "no durations", tokenReset: monthEnded, requestReset: monthEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rl := &TableRateLimit{ID: "rl", TokenResetDuration: tc.tokenDuration, TokenLastReset: tc.tokenReset,
				RequestResetDuration: tc.requestDuration, RequestLastReset: tc.requestReset}
			token, request := rl.RollingWindowsEnded(now)
			assert.Equal(t, tc.wantToken, token, "token")
			assert.Equal(t, tc.wantRequest, request, "request")
		})
	}
	token, request := (*TableRateLimit)(nil).RollingWindowsEnded(now)
	assert.False(t, token || request)
}
