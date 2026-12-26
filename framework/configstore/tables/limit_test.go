package tables

import (
	"crypto/md5"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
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

// TestV2RowsOfOnePlaceMakeOneLimit checks the windows, IDs and switches of the limit that the budgets and rate limits
// at one place make: one window per period with the lowest cap of each kind.
func TestV2RowsOfOnePlaceMakeOneLimit(t *testing.T) {
	budget := func(id, period string, cap float64) TableBudget {
		return TableBudget{ID: id, MaxLimit: cap, ResetDuration: period}
	}
	tokens := func(period string, cap int64) *TableRateLimit {
		return &TableRateLimit{ID: "r", TokenMaxLimit: &cap, TokenResetDuration: &period}
	}
	april := &BudgetResetConfig{QuarterStartMonth: 4}
	for _, c := range []struct {
		name    string
		sources []V2LimitSource
		want    LimitConfig
	}{
		{"no rows", nil, LimitConfig{}},
		{"a row without caps", []V2LimitSource{{RateLimit: &TableRateLimit{ID: "r"}}}, LimitConfig{}},
		{"budgets of one period, the lower cap on the first ID", []V2LimitSource{{Budgets: []TableBudget{budget("b", "1d", 4), budget("a", "1d", 10)}}},
			LimitConfig{Windows: []LimitWindowConfig{{ID: "a", Reset: "1d", Cost: bifrost.Ptr(4.0)}}}},
		{"a rate limit on the budget's period and one on another", []V2LimitSource{{Budgets: []TableBudget{budget("b", "1d", 4)}, RateLimit: &TableRateLimit{
			TokenMaxLimit: bifrost.Ptr(int64(5)), TokenResetDuration: bifrost.Ptr("1d"), RequestMaxLimit: bifrost.Ptr(int64(2)), RequestResetDuration: bifrost.Ptr("1h")}}},
			LimitConfig{Windows: []LimitWindowConfig{{ID: "b", Reset: "1d", Cost: bifrost.Ptr(4.0), Tokens: bifrost.Ptr(int64(5))}, {Reset: "1h", Requests: bifrost.Ptr(int64(2))}}}},
		{"the first source's ID over a lower one", []V2LimitSource{{Budgets: []TableBudget{budget("z", "1d", 4)}}, {Budgets: []TableBudget{budget("a", "1d", 3)}}},
			LimitConfig{Windows: []LimitWindowConfig{{ID: "z", Reset: "1d", Cost: bifrost.Ptr(3.0)}}}},
		{"the lower of two rate limits", []V2LimitSource{{RateLimit: tokens("1h", 9)}, {RateLimit: tokens("1h", 3)}},
			LimitConfig{Windows: []LimitWindowConfig{{Reset: "1h", Tokens: bifrost.Ptr(int64(3))}}}},
		{"the first source's calendar", []V2LimitSource{{Budgets: []TableBudget{budget("a", "1d", 1)}}, {CalendarAligned: true}},
			LimitConfig{Windows: []LimitWindowConfig{{ID: "a", Reset: "1d", Cost: bifrost.Ptr(1.0)}}}},
		{"cached reads left out by any", []V2LimitSource{{CalendarAligned: true, Budgets: []TableBudget{budget("a", "1d", 1)}}, {RateLimit: &TableRateLimit{ExcludeCachedReadTokens: true}}},
			LimitConfig{CalendarAligned: true, ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{{ID: "a", Reset: "1d", Cost: bifrost.Ptr(1.0)}}}},
		{"the first budget's quarter, set or not", []V2LimitSource{{Budgets: []TableBudget{budget("a", "1Q", 1), {ID: "b", MaxLimit: 2, ResetDuration: "1Q", ResetConfig: april}}}},
			LimitConfig{Windows: []LimitWindowConfig{{ID: "a", Reset: "1Q", Cost: bifrost.Ptr(1.0)}}}},
		{"no period", []V2LimitSource{{RateLimit: &TableRateLimit{TokenMaxLimit: bifrost.Ptr(int64(0))}}},
			LimitConfig{Windows: []LimitWindowConfig{{Reset: ResetDurationNever, Tokens: bifrost.Ptr(int64(0))}}}},
	} {
		t.Run(c.name, func(t *testing.T) { assert.Equal(t, c.want, LimitFromV2(c.sources...)) })
	}

	held := []TableBudget{budget("b", "1d", 4), budget("a", "1d", 10)}
	*LimitFromV2(V2LimitSource{Budgets: held}).Windows[0].Cost = 1
	assert.Equal(t, []TableBudget{budget("b", "1d", 4), budget("a", "1d", 10)}, held, "the rows are neither sorted nor shared")
}

// TestPlacesOfV2LimitsHaveAnOrderAndAnID checks which place keeps a rate limit that several name, and the ID of a
// limit no model config names. The IDs are what Postgres gives for md5(text)::uuid::text.
func TestPlacesOfV2LimitsHaveAnOrderAndAnID(t *testing.T) {
	inOrder := []LimitPlace{
		{ModelConfigScopeGlobal, "", "", "*"}, {ModelConfigScopeGlobal, "", "openai", "*"}, {ModelConfigScopeGlobal, "", "openai", "gpt-4o"},
		{ModelConfigScopeVirtualKey, "a", "openai", "*"}, {ModelConfigScopeVirtualKey, "b", "", "*"},
		{LimitScopeTeam, "a", "", "*"}, {LimitScopeCustomer, "a", "", "*"}, {"another", "a", "", "*"},
	}
	for i := range inOrder {
		for j := range inOrder {
			assert.Equal(t, i < j, inOrder[i].Compare(inOrder[j]) < 0, "%v and %v", inOrder[i], inOrder[j])
		}
	}
	for text, place := range map[string]LimitPlace{
		"provider/openai":      {ModelConfigScopeGlobal, "", "openai", "*"},
		"virtual_key/k":        {ModelConfigScopeVirtualKey, "k", "", "*"},
		"virtual_key/k/openai": {ModelConfigScopeVirtualKey, "k", "openai", "*"},
		"team/k":               {LimitScopeTeam, "k", "", "*"},
		"customer/k":           {LimitScopeCustomer, "k", "", "*"},
	} {
		assert.Equal(t, uuid.UUID(md5.Sum([]byte(text))).String(), place.DerivedLimitID(), text)
	}
}

// TestARateLimitShowsTheUseOfAUnitItDoesNotCap checks a rate limit that caps only tokens, or only requests, still shows
// what was used of the other in the same period, with no cap and no period of its own for it.
func TestARateLimitShowsTheUseOfAUnitItDoesNotCap(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	tokenCap, requestCap := int64(2000), int64(10)
	window := func(period string, tokens, requests *int64) LimitWindowUse {
		return LimitWindowUse{TableLimitWindow: TableLimitWindow{ID: "w-" + period, ResetPeriod: period, MaxTokens: tokens, MaxRequests: requests},
			Tokens: 420, Requests: 3, Start: start, ClearedAt: start.UnixNano()}
	}
	for name, w := range map[string]LimitWindowUse{"tokens": window("1d", &tokenCap, nil), "requests": window("1d", nil, &requestCap)} {
		t.Run("caps "+name, func(t *testing.T) {
			r := V2FromLimit(&TableLimit{ID: "l"}, []LimitWindowUse{w}).RateLimit
			require.NotNil(t, r)
			require.Equal(t, []int64{420, 3}, []int64{r.TokenCurrentUsage, r.RequestCurrentUsage})
			require.Equal(t, []time.Time{start, start}, []time.Time{r.TokenLastReset, r.RequestLastReset})
			require.Equal(t, w.MaxTokens, r.TokenMaxLimit)
			require.Equal(t, w.MaxRequests, r.RequestMaxLimit)
			require.Equal(t, w.MaxTokens == nil, r.TokenResetDuration == nil)
			require.Equal(t, w.MaxRequests == nil, r.RequestResetDuration == nil)
		})
	}
}

// TestALimitShownAsBudgetsAndARateLimit checks V2FromLimit gives a budget per window that caps cost, with its usage
// and raised cap, and one rate limit under the limit's ID, and that LimitFromV2 makes the same limit of them.
func TestALimitShownAsBudgetsAndARateLimit(t *testing.T) {
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	ten, hundred, tokens, requests := 10.0, 100.0, int64(5000), int64(50)
	quarter := &BudgetResetConfig{QuarterStartMonth: 4}
	limit := &TableLimit{ID: "l", CalendarAligned: true, ExcludeCachedReadTokens: true, CreatedAt: now, UpdatedAt: now.Add(time.Hour)}
	windows := []LimitWindowUse{
		{TableLimitWindow: TableLimitWindow{ID: "day", ResetPeriod: "1d", MaxCost: &ten, MaxTokens: &tokens, CreatedAt: now}, Cost: 4, Tokens: 900, Requests: 7, Start: now, ClearedAt: 5,
			Override: &TableLimitOverride{Amount: 3, Mode: BudgetOverrideModeCycles, CyclesTotal: 4, AnchorReset: ptr(now.AddDate(0, 0, -1))}},
		{TableLimitWindow: TableLimitWindow{ID: "quarter", ResetPeriod: "1Q", ResetConfig: quarter, MaxCost: &hundred, CreatedAt: now}, Cost: 40, Start: now},
		{TableLimitWindow: TableLimitWindow{ID: "hour", ResetPeriod: "1h", MaxRequests: &requests, CreatedAt: now}, Requests: 2, Start: now, ClearedAt: 6},
	}
	shown := V2FromLimit(limit, windows)
	require.True(t, shown.CalendarAligned)
	require.Len(t, shown.Budgets, 2)
	day, last := shown.Budgets[0], shown.Budgets[1]
	require.Equal(t, []any{"day", 10.0, "1d", 4.0, now, int64(5), true, now}, []any{day.ID, day.MaxLimit, day.ResetDuration, day.CurrentUsage, day.LastReset, day.UsageResetEpoch, day.IsCalendarAligned, day.CreatedAt})
	require.Equal(t, []any{3.0, BudgetOverrideModeCycles, 4, 3}, []any{day.OverrideAmount, day.OverrideMode, day.OverrideCyclesTotal, day.OverrideCyclesRemaining}, "one of four days is over")
	require.Equal(t, []any{"quarter", quarter, 40.0}, []any{last.ID, last.ResetConfig, last.CurrentUsage})
	r := shown.RateLimit
	require.Equal(t, []any{"l", tokens, "1d", int64(900), int64(5), requests, "1h", int64(2), int64(6), true}, []any{r.ID, *r.TokenMaxLimit, *r.TokenResetDuration,
		r.TokenCurrentUsage, r.TokenUsageResetEpoch, *r.RequestMaxLimit, *r.RequestResetDuration, r.RequestCurrentUsage, r.RequestUsageResetEpoch, r.ExcludeCachedReadTokens})

	require.Equal(t, LimitConfig{CalendarAligned: true, ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
		{ID: "day", Reset: "1d", Cost: &ten, Tokens: &tokens}, {ID: "quarter", Reset: "1Q", ResetConfig: quarter, Cost: &hundred}, {Reset: "1h", Requests: &requests},
	}}, LimitFromV2(shown))

	windows[0].Override.AnchorReset = ptr(now.AddDate(0, 0, -4))
	require.Empty(t, V2FromLimit(limit, windows).Budgets[0].OverrideMode, "a raised cap whose days are over is not shown")
	require.Nil(t, V2FromLimit(limit, windows[1:2]).RateLimit, "no token or request cap is no rate limit")
}

// ptr is a pointer to v.
func ptr[T any](v T) *T { return &v }

// TestAnEditOfALimitKeepsWhatItLeavesOut checks an edit in budgets and a rate limit changes only the parts it names, and
// keeps token and request windows that a rate limit cannot show.
func TestAnEditOfALimitKeepsWhatItLeavesOut(t *testing.T) {
	ten, twenty, few, many, requests := 10.0, 20.0, int64(100), int64(9000), int64(50)
	hour, day, week := "1h", "1d", "1w"
	stored := LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
		{ID: "d", Reset: "1d", Cost: &ten, Tokens: &many}, {ID: "h", Reset: "1h", Tokens: &few, Requests: &requests},
	}}
	for name, tc := range map[string]struct {
		edit V2LimitEdit
		want LimitConfig
	}{
		"nothing": {V2LimitEdit{}, LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1d", Cost: &ten, Tokens: &many}, {Reset: "1h", Tokens: &few, Requests: &requests}}}},
		"the calendar": {V2LimitEdit{CalendarAligned: ptr(true)}, LimitConfig{CalendarAligned: true, ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1d", Cost: &ten, Tokens: &many}, {Reset: "1h", Tokens: &few, Requests: &requests}}}},
		"a budget moved to another period": {V2LimitEdit{Budgets: &[]TableBudget{{ID: "d", MaxLimit: 20, ResetDuration: "1M"}}}, LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1M", Cost: &twenty}, {Reset: "1d", Tokens: &many}, {Reset: "1h", Tokens: &few, Requests: &requests}}}},
		"no budget": {V2LimitEdit{Budgets: &[]TableBudget{}}, LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{
			{Reset: "1d", Tokens: &many}, {Reset: "1h", Tokens: &few, Requests: &requests}}}},
		"a rate limit": {V2LimitEdit{RateLimit: &TableRateLimit{TokenMaxLimit: &few, TokenResetDuration: &day}}, LimitConfig{Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1d", Cost: &ten, Tokens: &few}}}},
		"a rate limit that says nothing of cached reads": {V2LimitEdit{RateLimit: &TableRateLimit{RequestMaxLimit: &requests, RequestResetDuration: &hour, KeepStoredExcludeCachedReadTokens: true}},
			LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{{ID: "d", Reset: "1d", Cost: &ten}, {Reset: "1h", Requests: &requests}}}},
		"the token cap the rate limit shows": {V2LimitEdit{RateLimit: &TableRateLimit{TokenMaxLimit: &requests, TokenResetDuration: &hour}}, LimitConfig{Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1d", Cost: &ten, Tokens: &many}, {Reset: "1h", Tokens: &requests}}}},
		"the token cap the rate limit shows, on another period": {V2LimitEdit{RateLimit: &TableRateLimit{TokenMaxLimit: &few, TokenResetDuration: &week}}, LimitConfig{Windows: []LimitWindowConfig{
			{ID: "d", Reset: "1d", Cost: &ten, Tokens: &many}, {Reset: "1w", Tokens: &few}}}},
		"no rate limit": {V2LimitEdit{RateLimit: &TableRateLimit{KeepStoredExcludeCachedReadTokens: true}}, LimitConfig{Windows: []LimitWindowConfig{{ID: "d", Reset: "1d", Cost: &ten}}}},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, tc.want, stored.EditV2(tc.edit)) })
	}

	// Without a token or request cap there is no rate limit whose way with cached reads a new one could keep.
	budget := LimitConfig{ExcludeCachedReadTokens: true, Windows: []LimitWindowConfig{{ID: "d", Reset: "1d", Cost: &ten}}}
	require.Equal(t, LimitConfig{Windows: []LimitWindowConfig{{ID: "d", Reset: "1d", Cost: &ten}, {Reset: "1h", Tokens: &few}}},
		budget.EditV2(V2LimitEdit{RateLimit: &TableRateLimit{TokenMaxLimit: &few, TokenResetDuration: &hour, KeepStoredExcludeCachedReadTokens: true}}))
}

// TestLowestCapsKeepsOneCapPerUnitAndPeriod checks that of several caps of one unit on one period the lowest stays, with its
// own usage and raise, that equal ones leave the most used, and that the rows given stay as they are.
func TestLowestCapsKeepsOneCapPerUnitAndPeriod(t *testing.T) {
	budget := func(id, period string, limit, used, raise float64) TableBudget {
		return TableBudget{ID: id, ResetDuration: period, MaxLimit: limit, CurrentUsage: used, OverrideAmount: raise}
	}
	rate := func(id string, tokens, requests int64) *TableRateLimit {
		return &TableRateLimit{ID: id, TokenMaxLimit: &tokens, TokenResetDuration: bifrost.Ptr("1h"), RequestMaxLimit: &requests, RequestResetDuration: bifrost.Ptr("1h")}
	}
	given := []V2LimitSource{
		{CalendarAligned: true, Budgets: []TableBudget{budget("a", "1M", 100, 95, 50), budget("b", "1d", 5, 1, 0), budget("c", "", 7, 0, 0)}, RateLimit: rate("r1", 10, 900)},
		{Budgets: []TableBudget{budget("d", "1M", 40, 10, 3), budget("e", "1d", 5, 2, 0), budget("f", ResetDurationNever, 6, 0, 0)}, RateLimit: rate("r2", 20, 300)},
	}
	kept := LowestCaps(time.Now(), given...)
	require.Len(t, kept, 2)
	require.True(t, kept[0].CalendarAligned)
	require.Empty(t, kept[0].Budgets)
	require.Equal(t, given[1].Budgets, kept[1].Budgets)
	require.Equal(t, []any{int64(10), (*int64)(nil)}, []any{*kept[0].RateLimit.TokenMaxLimit, kept[0].RateLimit.RequestMaxLimit})
	require.Equal(t, []any{(*int64)(nil), int64(300)}, []any{kept[1].RateLimit.TokenMaxLimit, *kept[1].RateLimit.RequestMaxLimit})
	require.Len(t, given[0].Budgets, 3)
	require.NotNil(t, given[0].RateLimit.RequestMaxLimit)
}

// TestOfEqualCapsTheOneWhosePeriodRunsStays checks that, of two equal caps on one period, the one whose period is over goes
// however much was used of it, wherever it stands among the sources, on the calendar and off it.
func TestOfEqualCapsTheOneWhosePeriodRunsStays(t *testing.T) {
	now := time.Date(2026, time.March, 10, 12, 0, 0, 0, time.UTC)
	day, cap := "1d", int64(10)
	source := func(id string, aligned bool, used float64, last time.Time) V2LimitSource {
		return V2LimitSource{CalendarAligned: aligned, Budgets: []TableBudget{{ID: id, ResetDuration: day, MaxLimit: 10, CurrentUsage: used, LastReset: last, CreatedAt: last}},
			RateLimit: &TableRateLimit{ID: id, CreatedAt: last, TokenMaxLimit: &cap, TokenResetDuration: &day, TokenCurrentUsage: int64(used), TokenLastReset: last,
				RequestMaxLimit: &cap, RequestResetDuration: &day, RequestCurrentUsage: int64(used), RequestLastReset: last}}
	}
	for _, aligned := range []bool{false, true} {
		ended, running := source("ended", aligned, 9, now.Add(-48*time.Hour)), source("running", aligned, 4, now.Add(-time.Hour))
		for _, given := range [][]V2LimitSource{{ended, running}, {running, ended}} {
			var kept []string
			for _, s := range LowestCaps(now, given...) {
				for _, b := range s.Budgets {
					kept = append(kept, b.ID)
				}
				if s.RateLimit.TokenMaxLimit != nil {
					kept = append(kept, s.RateLimit.ID)
				}
				if s.RateLimit.RequestMaxLimit != nil {
					kept = append(kept, s.RateLimit.ID)
				}
			}
			require.Equal(t, []string{"running", "running", "running"}, kept)
		}
	}
}
