package tables

import (
	"math"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// setupLimitTestDB returns an in-memory SQLite database holding the limit and window tables and one
// limit, "limit-1", for windows to belong to.
func setupLimitTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&TableLimit{}, &TableLimitWindow{}))
	require.NoError(t, db.Create(&TableLimit{ID: "limit-1", Scope: "virtual_key", ScopeID: bifrost.Ptr("vk-1")}).Error)
	return db
}

// TestLimitWindowRefusesAWindowItCannotEnforce checks that a write of a window row refuses a window
// the gateway could not enforce: a reset period that does not parse or is not longer than zero, no
// cap at all, a negative or non-finite cost cap, a token or request cap of zero or less, and a
// quarter definition on a period that has no quarters or with a month outside 1 to 12. The "never"
// period, a cap of zero dollars, each cap on its own and a quarter definition on a quarterly period
// are saved. An update is checked as a create is.
func TestLimitWindowRefusesAWindowItCannotEnforce(t *testing.T) {
	db := setupLimitTestDB(t)
	// window is a ten-cost window of limit-1 for period.
	window := func(id, period string) *TableLimitWindow {
		return &TableLimitWindow{ID: id, LimitID: "limit-1", ResetPeriod: period, MaxCost: bifrost.Ptr(10.0)}
	}
	refused := []struct {
		name   string
		window *TableLimitWindow
		says   string
	}{
		{"an empty period", window("w-empty", ""), "reset period"},
		{"a period that does not parse", window("w-typo", "1q"), "reset period"},
		{"a zero period", window("w-zero", "0d"), "reset period"},
		{"a negative period", window("w-negative", "-1h"), "reset period"},
		{"no cap", &TableLimitWindow{ID: "w-uncapped", LimitID: "limit-1", ResetPeriod: "1d"}, "cap"},
		{"a negative cost cap", &TableLimitWindow{ID: "w-cost", LimitID: "limit-1", ResetPeriod: "1d", MaxCost: bifrost.Ptr(-0.01)}, "cost cap"},
		{"a cost cap that is not a number", &TableLimitWindow{ID: "w-nan", LimitID: "limit-1", ResetPeriod: "1d", MaxCost: bifrost.Ptr(math.NaN())}, "cost cap"},
		{"an infinite cost cap", &TableLimitWindow{ID: "w-inf", LimitID: "limit-1", ResetPeriod: "1d", MaxCost: bifrost.Ptr(math.Inf(1))}, "cost cap"},
		{"a zero token cap", &TableLimitWindow{ID: "w-tokens", LimitID: "limit-1", ResetPeriod: "1h", MaxTokens: bifrost.Ptr(int64(0))}, "token cap"},
		{"a negative request cap", &TableLimitWindow{ID: "w-requests", LimitID: "limit-1", ResetPeriod: "1m", MaxRequests: bifrost.Ptr(int64(-1))}, "request cap"},
		{"a quarter definition on a monthly period", &TableLimitWindow{ID: "w-month", LimitID: "limit-1", ResetPeriod: "1M", MaxCost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 4}}, "reset_config"},
		{"a quarter definition on the never period", &TableLimitWindow{ID: "w-never-quarter", LimitID: "limit-1", ResetPeriod: ResetDurationNever, MaxCost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{}}, "reset_config"},
		{"a quarter that starts in month 13", &TableLimitWindow{ID: "w-month-13", LimitID: "limit-1", ResetPeriod: "1Q", MaxCost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 13}}, "quarter_start_month"},
		{"a quarter that starts in month -1", &TableLimitWindow{ID: "w-month-neg", LimitID: "limit-1", ResetPeriod: "1Q", MaxCost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: -1}}, "quarter_start_month"},
	}
	for _, c := range refused {
		err := db.Create(c.window).Error
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.says, c.name)
	}
	var stored int64
	require.NoError(t, db.Model(&TableLimitWindow{}).Count(&stored).Error)
	require.Zero(t, stored, "no refused window reaches the table")

	saved := []*TableLimitWindow{
		{ID: "w-never", LimitID: "limit-1", ResetPeriod: ResetDurationNever, MaxCost: bifrost.Ptr(100.0)},
		{ID: "w-free", LimitID: "limit-1", ResetPeriod: "1d", MaxCost: bifrost.Ptr(0.0)},
		{ID: "w-tokens-only", LimitID: "limit-1", ResetPeriod: "1h", MaxTokens: bifrost.Ptr(int64(20000))},
		{ID: "w-requests-only", LimitID: "limit-1", ResetPeriod: "1m", MaxRequests: bifrost.Ptr(int64(60))},
		{ID: "w-quarter", LimitID: "limit-1", ResetPeriod: "1Q", MaxCost: bifrost.Ptr(500.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: int(time.April)}},
		{ID: "w-quarter-unset", LimitID: "limit-1", ResetPeriod: "2Q", MaxCost: bifrost.Ptr(500.0), ResetConfig: &BudgetResetConfig{}},
	}
	for _, w := range saved {
		require.NoError(t, db.Create(w).Error, w.ID)
	}
	var quarter TableLimitWindow
	require.NoError(t, db.Where("id = ?", "w-quarter").First(&quarter).Error)
	require.NotNil(t, quarter.ResetConfig, "the quarter definition is read back")
	assert.Equal(t, int(time.April), quarter.ResetConfig.QuarterStartMonth)

	quarter.MaxCost = bifrost.Ptr(-1.0)
	err := db.Save(&quarter).Error
	require.Error(t, err, "an update is checked as a create is")
	assert.Contains(t, err.Error(), "cost cap")
	require.NoError(t, db.Where("id = ?", "w-quarter").First(&quarter).Error)
	assert.Equal(t, 500.0, *quarter.MaxCost, "a refused update leaves the row as it was")
}

// TestLimitConfigRefusesTwoWindowsOnOneIDOrPeriod checks that a limit body is refused when two of its
// windows carry one ID or one reset period, or when one window breaks a rule the window row holds,
// naming the window; windows with no ID (new windows) are never compared by ID. A nil body and a
// body with distinct windows pass.
func TestLimitConfigRefusesTwoWindowsOnOneIDOrPeriod(t *testing.T) {
	// cost is a body window with a ten-cost cap.
	cost := func(id, reset string) LimitWindowConfig {
		return LimitWindowConfig{ID: id, Reset: reset, Cost: bifrost.Ptr(10.0)}
	}
	refused := []struct {
		name   string
		config LimitConfig
		says   string
	}{
		{"two windows with one ID", LimitConfig{Windows: []LimitWindowConfig{cost("w-1", "1d"), cost("w-1", "1M")}}, `windows[1]: id "w-1"`},
		{"two windows with one period", LimitConfig{Windows: []LimitWindowConfig{cost("w-1", "1d"), cost("", "1h"), cost("w-3", "1d")}}, `windows[2]: reset period "1d"`},
		{"two new windows with one period", LimitConfig{Windows: []LimitWindowConfig{cost("", "1d"), cost("", "1d")}}, `windows[1]: reset period "1d"`},
		{"a window with no cap", LimitConfig{Windows: []LimitWindowConfig{cost("w-1", "1d"), {Reset: "1h"}}}, "windows[1]: "},
		{"a window whose period does not parse", LimitConfig{Windows: []LimitWindowConfig{cost("", "daily")}}, "windows[0]: "},
		{"a window with a zero request cap", LimitConfig{Windows: []LimitWindowConfig{{Reset: "1m", Requests: bifrost.Ptr(int64(0))}}}, "request cap"},
		{"a window with a quarter definition on a daily period", LimitConfig{Windows: []LimitWindowConfig{{Reset: "1d", Cost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 4}}}}, "reset_config"},
	}
	for _, c := range refused {
		err := c.config.Validate()
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.says, c.name)
	}

	accepted := LimitConfig{CalendarAligned: true, ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
		{ID: "w-1", Reset: "1m", Requests: bifrost.Ptr(int64(60))},
		{Reset: "1h", Tokens: bifrost.Ptr(int64(20000))},
		{Reset: "1d", Cost: bifrost.Ptr(10.0)},
		{ID: "b-2", Reset: "1Q", Cost: bifrost.Ptr(200.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 4}},
		{Reset: ResetDurationNever, Cost: bifrost.Ptr(1000.0)},
	}}
	require.NoError(t, accepted.Validate())
	var none *LimitConfig
	require.NoError(t, none.Validate(), "a nil limit body holds no window to refuse")
}

// TestDerivedWindowIDMatchesTheUpgrade checks that DerivedWindowID gives the ID Postgres gives for
// md5('w/' || limit_id || '/' || period)::uuid::text, so a window ID the gateway derives and one an
// SQL step derives are the same text. The expected values were read from Postgres 16.
func TestDerivedWindowIDMatchesTheUpgrade(t *testing.T) {
	assert.Equal(t, "9dafe4de-144f-9bd0-ad0a-745e673e69b9", DerivedWindowID("vk-limit-1", "1h"))
	assert.Equal(t, "32bf3518-6263-721d-9788-6664f0c973e3", DerivedWindowID("mc-a", "1d"))
	assert.NotEqual(t, DerivedWindowID("vk-limit-1", "1h"), DerivedWindowID("vk-limit-1", "1d"), "each period of a limit has its own ID")
}

// TestTwoLimitsOfOnePlaceMergeToTheLowerCaps checks that merging keeps a window per period of either limit, the lower
// of each cap, a cap only one has, the first one's window ID, and a switch either has on.
func TestTwoLimitsOfOnePlaceMergeToTheLowerCaps(t *testing.T) {
	first := LimitConfig{CalendarAligned: true, Windows: []LimitWindowConfig{
		{ID: "a", Reset: "1d", Cost: bifrost.Ptr(10.0), Tokens: bifrost.Ptr(int64(5))},
		{Reset: "1Q", Cost: bifrost.Ptr(1.0)},
	}}
	second := LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
		{ID: "b", Reset: "1d", Cost: bifrost.Ptr(4.0), Tokens: bifrost.Ptr(int64(9)), Requests: bifrost.Ptr(int64(2))},
		{ID: "q", Reset: "1Q", Cost: bifrost.Ptr(2.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 4}},
		{ID: "c", Reset: "1h", Requests: bifrost.Ptr(int64(1))},
	}}
	assert.Equal(t, LimitConfig{CalendarAligned: true, ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
		{ID: "a", Reset: "1d", Cost: bifrost.Ptr(4.0), Tokens: bifrost.Ptr(int64(5)), Requests: bifrost.Ptr(int64(2))},
		{ID: "q", Reset: "1Q", Cost: bifrost.Ptr(1.0), ResetConfig: &BudgetResetConfig{QuarterStartMonth: 4}},
		{ID: "c", Reset: "1h", Requests: bifrost.Ptr(int64(1))},
	}}, first.Merge(second))
	assert.Equal(t, 10.0, *first.Windows[0].Cost, "the merged limit is a new one")

	named := func(id, reset string) LimitConfig {
		return LimitConfig{Windows: []LimitWindowConfig{{ID: id, Reset: reset, Cost: bifrost.Ptr(1.0)}}}
	}
	merged := named("a", "1d").Merge(named("a", "1h"))
	require.NoError(t, merged.Validate())
	assert.Equal(t, []LimitWindowConfig{{ID: "a", Reset: "1d", Cost: bifrost.Ptr(1.0)}, {Reset: "1h", Cost: bifrost.Ptr(1.0)}}, merged.Windows, "an ID both use for different periods stays with the first")
	merged = named("a", "1d").Merge(named("", "1h")).Merge(named("a", "1h"))
	require.NoError(t, merged.Validate())
}

// TestFieldsThatSetLimitsBeforeWindowsAreRefused checks that each field a limit replaced is refused by name wherever it
// is set, null included, and that an object without one, or with one inside another object, passes.
func TestFieldsThatSetLimitsBeforeWindowsAreRefused(t *testing.T) {
	for _, field := range []string{"budgets", "budget", "rate_limit", "calendar_aligned", "budget_id", "rate_limit_id"} {
		err := RefuseV2LimitFields([]byte(`{"name":"p","`+field+`":null}`), "an access profile")
		var removed *RemovedLimitFieldError
		require.ErrorAs(t, err, &removed, field)
		assert.Contains(t, err.Error(), `"`+field+`" is no longer a field of an access profile`)
	}
	require.NoError(t, RefuseV2LimitFields([]byte(`{"name":"p","limit":{"calendar_aligned":true}}`), "an access profile"))
	require.Error(t, RefuseV2LimitFields([]byte(`[]`), "an access profile"), "what is not an object")
}

// TestACounterCountsSince checks since when a counter's usage counts, which is not always when its period began.
func TestACounterCountsSince(t *testing.T) {
	made := time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC)
	before, after, never := made.Add(-72*time.Hour), made.Add(48*time.Hour), time.Time{}
	for _, tc := range []struct {
		name                 string
		start, cleared, want time.Time
	}{
		{"a window made inside a calendar period", before, never, made},
		{"a window whose first period began with it", made, never, made},
		{"a later period", after, after, after},
		{"a later period of a window never cleared", after, never, after},
		{"usage taken over in a period that began with the window", made, before, before},
		{"usage taken over in a calendar period", before.Add(-time.Hour), before, before},
		{"usage that began before the calendar period it was put in", before.Add(time.Hour), before, before},
		{"a reset by hand", made, after, after},
		{"a period moved onto the calendar", after.Add(time.Hour), after, after.Add(time.Hour)},
	} {
		w := &TableLimitWindow{CreatedAt: made}
		require.True(t, tc.want.Equal(w.CountsSince(tc.start, tc.cleared)), "%s: %s", tc.name, w.CountsSince(tc.start, tc.cleared))
	}
}
