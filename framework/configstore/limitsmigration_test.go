package configstore

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// limitConversionPGSchema keeps these tests apart from the package's other Postgres tests.
const limitConversionPGSchema = "configstore_limitconversion_test"

// eachMigratedDB runs fn on a new SQLite database and, when the test Postgres is reachable, in a schema of its own,
// both at the current schema and enforcing foreign keys. db writes rows as they are given.
func eachMigratedDB(t *testing.T, fn func(t *testing.T, raw, db *gorm.DB)) {
	open := func(t *testing.T, dialector gorm.Dialector) *gorm.DB {
		db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Skipf("not reachable: %v", err)
		}
		pool, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		return db
	}
	run := func(t *testing.T, raw *gorm.DB) {
		require.NoError(t, triggerMigrations(t.Context(), raw, testMigrationLogger))
		fn(t, raw, raw.Omit(clause.Associations).Session(&gorm.Session{SkipHooks: true}))
	}
	t.Run("sqlite", func(t *testing.T) {
		run(t, open(t, sqlite.Open(filepath.Join(t.TempDir(), "limits.db")+"?_foreign_keys=1")))
	})
	t.Run("postgres", func(t *testing.T) {
		db := open(t, postgres.Open(strings.Replace(postgresDSN, "search_path="+pgTestSchema, "search_path="+limitConversionPGSchema, 1)))
		require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+limitConversionPGSchema+" CASCADE").Error)
		require.NoError(t, db.Exec("CREATE SCHEMA "+limitConversionPGSchema).Error)
		t.Cleanup(func() { _ = db.Exec("DROP SCHEMA IF EXISTS " + limitConversionPGSchema + " CASCADE").Error })
		run(t, db)
	})
}

// v2Tables are the tables a conversion reads and must leave as they are.
var v2Tables = []string{"governance_budgets", "governance_rate_limits", "governance_model_configs", "config_providers",
	"governance_virtual_keys", "governance_virtual_key_provider_configs", "governance_teams", "governance_customers"}

// limitTables are the tables a conversion writes.
var limitTables = []string{"governance_limits", "governance_limit_windows", "governance_limit_counters", "governance_limit_overrides", "governance_limit_v2_rows"}

// contentOf is every column of every row of the tables, as the database returns it.
func contentOf(t *testing.T, db *gorm.DB, names []string) map[string][]map[string]any {
	t.Helper()
	out := make(map[string][]map[string]any)
	for _, name := range names {
		order := map[string]string{"governance_limit_counters": "window_id", "governance_limit_overrides": "window_id", "governance_limit_v2_rows": "kind, v2_id"}[name]
		if order == "" {
			order = "id"
		}
		var rows []map[string]any
		require.NoError(t, db.Table(name).Order(order).Find(&rows).Error)
		out[name] = rows
	}
	return out
}

// formattingLogger keeps every warning and info line, formatted.
type formattingLogger struct {
	schemas.Logger
	mu    sync.Mutex
	lines []string
}

// newFormattingLogger returns a logger with no lines.
func newFormattingLogger() *formattingLogger { return &formattingLogger{Logger: newMockLogger()} }

// Info keeps the line.
func (l *formattingLogger) Info(msg string, args ...any) { l.keep(msg, args...) }

// Warn keeps the line.
func (l *formattingLogger) Warn(msg string, args ...any) { l.keep("warn: "+msg, args...) }

// keep formats and stores a line.
func (l *formattingLogger) keep(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(msg, args...))
}

// with returns the lines that contain text.
func (l *formattingLogger) with(text string) []string {
	var out []string
	for _, line := range l.lines {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// v2Seed writes v2 rows for a test.
type v2Seed struct {
	t   *testing.T
	db  *gorm.DB
	now time.Time
}

// ago is d before the seed's now.
func (s v2Seed) ago(d time.Duration) time.Time { return s.now.Add(-d) }

// create inserts rows.
func (s v2Seed) create(rows ...any) {
	s.t.Helper()
	for _, row := range rows {
		require.NoError(s.t, s.db.Create(row).Error)
	}
}

// config inserts a model config; provider and scopeID may be empty.
func (s v2Seed) config(id, scope, scopeID, provider, model string, edit ...func(*tables.TableModelConfig)) {
	s.t.Helper()
	mc := &tables.TableModelConfig{ID: id, Scope: scope, ScopeID: notEmpty(scopeID), Provider: notEmpty(provider), ModelName: model, CreatedAt: s.ago(30 * 24 * time.Hour), UpdatedAt: s.now}
	for _, fn := range edit {
		fn(mc)
	}
	s.create(mc)
}

// budget inserts a budget made and last reset age ago.
func (s v2Seed) budget(id, period string, limit, used float64, age time.Duration, edit ...func(*tables.TableBudget)) {
	s.t.Helper()
	b := &tables.TableBudget{ID: id, MaxLimit: limit, ResetDuration: period, CurrentUsage: used, CreatedAt: s.ago(age), LastReset: s.ago(age), UpdatedAt: s.now}
	for _, fn := range edit {
		fn(b)
	}
	s.create(b)
}

// rate inserts a rate limit made and last reset age ago, with 1000 tokens per tokenPeriod and 50 requests per
// requestPeriod; an empty period leaves that side out.
func (s v2Seed) rate(id, tokenPeriod string, tokens int64, requestPeriod string, requests int64, age time.Duration, edit ...func(*tables.TableRateLimit)) {
	s.t.Helper()
	at := s.ago(age)
	r := &tables.TableRateLimit{ID: id, TokenCurrentUsage: tokens, RequestCurrentUsage: requests, TokenLastReset: at, RequestLastReset: at, CreatedAt: at, UpdatedAt: s.now}
	if tokenPeriod != "" {
		r.TokenMaxLimit, r.TokenResetDuration = schemas.Ptr(int64(1000)), &tokenPeriod
	}
	if requestPeriod != "" {
		r.RequestMaxLimit, r.RequestResetDuration = schemas.Ptr(int64(50)), &requestPeriod
	}
	for _, fn := range edit {
		fn(r)
	}
	s.create(r)
}

// ofConfig makes a budget a model config's.
func ofConfig(id string) func(*tables.TableBudget) {
	return func(b *tables.TableBudget) { b.ModelConfigID = &id }
}

// ofKey makes a budget a virtual key's own.
func ofKey(id string) func(*tables.TableBudget) {
	return func(b *tables.TableBudget) { b.VirtualKeyID = &id }
}

// ofKeyProvider makes a budget a key's provider config's.
func ofKeyProvider(id uint) func(*tables.TableBudget) {
	return func(b *tables.TableBudget) { b.ProviderConfigID = &id }
}

// withRate gives a model config its rate limit.
func withRate(id string) func(*tables.TableModelConfig) {
	return func(mc *tables.TableModelConfig) { mc.RateLimitID = &id }
}

// onCalendar aligns a model config to the calendar.
func onCalendar(mc *tables.TableModelConfig) { mc.CalendarAligned = true }

// convertedPlace is a limit as a test reads it back: its row, its windows by period and their counters and overrides.
type convertedPlace struct {
	tables.TableLimit
	windows   map[string]tables.TableLimitWindow
	counters  map[string]tables.TableLimitCounter
	overrides map[string]tables.TableLimitOverride
}

// limitAtPlace reads the limit at a place, nil when there is none.
func limitAtPlace(t *testing.T, db *gorm.DB, scope, scopeID, provider, model string) *convertedPlace {
	t.Helper()
	var limits []tables.TableLimit
	require.NoError(t, db.Where("scope = ? AND COALESCE(scope_id, '') = ? AND COALESCE(provider, '') = ? AND model = ?", scope, scopeID, provider, model).Find(&limits).Error)
	if len(limits) == 0 {
		return nil
	}
	out := &convertedPlace{TableLimit: limits[0], windows: map[string]tables.TableLimitWindow{}, counters: map[string]tables.TableLimitCounter{}, overrides: map[string]tables.TableLimitOverride{}}
	var windows []tables.TableLimitWindow
	require.NoError(t, db.Where("limit_id = ?", limits[0].ID).Find(&windows).Error)
	for _, w := range windows {
		out.windows[w.ResetPeriod] = w
		var counters []tables.TableLimitCounter
		require.NoError(t, db.Where("window_id = ?", w.ID).Find(&counters).Error)
		require.Len(t, counters, 1, "one counter, the owner's, on window %s", w.ID)
		require.Equal(t, []any{"", ""}, []any{counters[0].ConsumerType, counters[0].ConsumerID})
		require.Nil(t, counters[0].PeriodsFrom, "an owner's periods are its window's")
		require.NotNil(t, counters[0].UsageResetAt)
		require.False(t, counters[0].UsageResetAt.Before(*counters[0].WindowStart), "its usage counts from the period's start or a reset inside it")
		out.counters[w.ResetPeriod] = counters[0]
		var overrides []tables.TableLimitOverride
		require.NoError(t, db.Where("window_id = ?", w.ID).Find(&overrides).Error)
		for _, o := range overrides {
			out.overrides[w.ResetPeriod] = o
		}
	}
	return out
}

// requireWindow checks the window of a period: its ID, caps (nil for none), usage, when its period began and which
// v2 rows its counter names.
func (p *convertedPlace) requireWindow(t *testing.T, period, id string, maxCost, maxTokens, maxRequests any, usage [3]float64, start time.Time, v2Budget, v2RateLimit string) {
	t.Helper()
	require.NotNil(t, p, "no limit")
	w, ok := p.windows[period]
	require.True(t, ok, "no window for %s", period)
	value := func(cap any) any {
		switch v := cap.(type) {
		case *float64:
			if v != nil {
				return *v
			}
		case *int64:
			if v != nil {
				return int(*v)
			}
		}
		return nil
	}
	require.Equal(t, []any{id, maxCost, maxTokens, maxRequests}, []any{w.ID, value(w.MaxCost), value(w.MaxTokens), value(w.MaxRequests)})
	c := p.counters[period]
	require.Equal(t, usage, [3]float64{c.Cost, float64(c.Tokens), float64(c.Requests)}, "usage")
	require.WithinDuration(t, start, *c.WindowStart, 0, "the period's start")
	require.Equal(t, []string{v2Budget, v2RateLimit}, []string{derefStr(c.V2BudgetID), derefStr(c.V2RateLimitID)}, "the rows it came from")
}

// v2RowsOf reads the v2 rows of a kind by their IDs.
func v2RowsOf(t *testing.T, db *gorm.DB, kind string) map[string]tables.TableLimitV2Row {
	t.Helper()
	var rows []tables.TableLimitV2Row
	require.NoError(t, db.Where("kind = ?", kind).Find(&rows).Error)
	out := make(map[string]tables.TableLimitV2Row, len(rows))
	for _, r := range rows {
		out[r.V2ID] = r
	}
	return out
}

// forgetMigration removes a migration's record, so its next run starts over.
func forgetMigration(t *testing.T, db *gorm.DB, id string) {
	t.Helper()
	require.NoError(t, db.Table("migrations").Where("id = ?", id).Delete(map[string]any{}).Error)
}

// convertBoth converts the global scope and then the virtual keys'.
func convertBoth(ctx context.Context, db *gorm.DB, log schemas.Logger) error {
	if err := ConvertV2Limits(ctx, db, log, "test_convert_global", tables.ModelConfigScopeGlobal, ""); err != nil {
		return err
	}
	return ConvertV2Limits(ctx, db, log, "test_convert_keys", tables.ModelConfigScopeVirtualKey, "governance_virtual_keys")
}

// TestConvertV2Limits converts one place per way v2 can hold the limits of a provider, a model or a virtual key, and
// per conflict between them, with pages smaller than the data.
func TestConvertV2Limits(t *testing.T) {
	page := v2LimitsPage
	v2LimitsPage = 2
	t.Cleanup(func() { v2LimitsPage = page })
	const hour, day = time.Hour, 24 * time.Hour
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		s := v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		month := tables.GetCalendarPeriodStart("1M", s.now, time.January)
		require.NoError(t, db.Exec("CREATE TABLE test_people (id VARCHAR(255) PRIMARY KEY)").Error)
		require.NoError(t, db.Table("test_people").Create(map[string]any{"id": "ann"}).Error)
		provider := func(name, budget, rate string) {
			t.Helper()
			require.NoError(t, db.Table("config_providers").Create(map[string]any{"name": name, "budget_id": notEmpty(budget), "rate_limit_id": notEmpty(rate), "created_at": s.now, "updated_at": s.now}).Error)
		}
		key := func(id, rate string, aligned bool) {
			t.Helper()
			require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{"id": id, "name": id, "value": "sk-" + id, "value_hash": id, "rate_limit_id": notEmpty(rate), "calendar_aligned": aligned, "created_at": s.now, "updated_at": s.now}).Error)
		}
		keyProvider := func(id uint, key, provider, rate string) {
			t.Helper()
			require.NoError(t, db.Table("governance_virtual_key_provider_configs").Create(map[string]any{"id": id, "virtual_key_id": key, "provider": provider, "rate_limit_id": notEmpty(rate)}).Error)
		}

		// The design's example: $10 a day, 50 requests an hour and 1000 tokens a day, made apart.
		s.rate("r-ci", "1d", 300, "1h", 7, 5*hour, func(r *tables.TableRateLimit) {
			r.ConfigHash, r.ExcludeCachedReadTokens, r.RequestLastReset = "rate-hash", true, s.ago(0)
		})
		key("ci", "", false)
		s.config("mc-ci", "virtual_key", "ci", "", "*", withRate("r-ci"), func(mc *tables.TableModelConfig) { mc.ConfigHash = "config-hash" })
		s.budget("b-ci", "1d", 10, 4, 2*day+9*hour, ofConfig("mc-ci"), func(b *tables.TableBudget) {
			b.LastReset, b.ConfigHash = s.ago(2*hour), "budget-hash" // reset by hand
			b.OverrideAmount, b.OverrideMode, b.OverrideCyclesRemaining, b.OverrideCyclesTotal, b.OverrideAnchorReset = 5, tables.BudgetOverrideModeCycles, 2, 3, schemas.Ptr(s.ago(9*hour))
		})
		// Two budgets, a quarter that starts in February, on the calendar.
		s.config("mc-gpt", "global", "", "", "gpt", onCalendar)
		s.budget("b-month", "1M", 100, 40, 40*day, ofConfig("mc-gpt"), func(b *tables.TableBudget) { b.LastReset = month })
		s.budget("b-quarter", "1Q", 250, 60, 400*day, ofConfig("mc-gpt"), func(b *tables.TableBudget) {
			b.ResetConfigJSON, b.LastReset = `{"quarter_start_month":2}`, tables.GetCalendarPeriodStart("1Q", s.now, time.February)
		})
		// One period over while the other runs, both ways, and both over.
		s.rate("r-half", "1d", 200, "", 0, 30*hour, func(r *tables.TableRateLimit) { r.TokenLastReset = s.ago(6 * hour) })
		s.config("mc-half", "global", "", "", "half", withRate("r-half"))
		s.budget("b-half", "1d", 10, 9, 50*hour, ofConfig("mc-half"), func(b *tables.TableBudget) { b.LastReset = s.ago(26 * hour) })
		s.rate("r-other-half", "1d", 999, "", 0, 26*hour)
		s.config("mc-other-half", "global", "", "", "other-half", withRate("r-other-half"))
		s.budget("b-other-half", "1d", 10, 9, 3*hour, ofConfig("mc-other-half"))
		s.rate("r-over", "1d", 999, "", 0, 29*hour)
		s.config("mc-over", "global", "", "", "over", withRate("r-over"))
		s.budget("b-over", "1d", 10, 9, 27*hour, ofConfig("mc-over"))
		// Limits on a provider's row, beside a global model config and alone.
		s.budget("b-openai", "1d", 5, 3, 3*hour)
		s.rate("r-openai", "1d", 20, "1h", 2, 30*time.Minute)
		s.budget("b-alone", "1d", 5, 1, 3*hour)
		provider("openai", "b-openai", "r-openai")
		provider("anthropic", "b-alone", "")
		s.config("mc-openai", "global", "", "openai", "*", onCalendar)
		s.budget("b-openai-model", "1d", 8, 2, 3*hour, ofConfig("mc-openai"), func(b *tables.TableBudget) {
			b.LastReset = tables.GetCalendarPeriodStart("1d", s.now, time.January)
			b.OverrideAmount, b.OverrideMode, b.UpdatedAt = 1, tables.BudgetOverrideModeForever, s.ago(hour)
		})
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-openai").Updates(map[string]any{"override_amount": 2, "override_mode": "forever", "updated_at": s.now}).Error)
		// Rows left on a key and its provider configs.
		s.rate("r-stray", "", 0, "1h", 5, 20*time.Minute)
		key("stray", "r-stray", true)
		keyProvider(7, "stray", "openai", "")
		s.budget("b-stray", "1M", 7, 6, 40*day, ofKey("stray"), func(b *tables.TableBudget) { b.LastReset = month })
		s.budget("b-stray-openai", "1h", 3, 2, 10*time.Minute, ofKeyProvider(7))
		s.config("mc-stray-openai", "virtual_key", "stray", "openai", "*")
		s.budget("b-stray-model", "1h", 9, 1, 20*time.Minute, ofConfig("mc-stray-openai"))
		s.rate("r-stray-nobody", "1h", 11, "", 0, 10*time.Minute)
		keyProvider(8, "stray", "nobody", "r-stray-nobody")
		// A rate limit three owners name, and one its key and a provider config of it name.
		s.rate("r-shared", "1h", 11, "", 0, 10*time.Minute)
		s.create(&tables.TableTeam{ID: "ml", Name: "ml", RateLimitID: schemas.Ptr("r-shared"), CreatedAt: s.now, UpdatedAt: s.now})
		key("shared-a", "", false)
		key("shared-b", "", false)
		s.config("z-shared", "virtual_key", "shared-a", "", "*", withRate("r-shared"))
		s.config("a-shared", "virtual_key", "shared-b", "", "*", withRate("r-shared"))
		s.config("mc-gone-shared", "virtual_key", "a-gone", "", "*", withRate("r-shared"))
		// A budget a model config and another provider name.
		s.config("mc-taken", "global", "", "", "taken")
		s.budget("b-taken", "1d", 4, 1, hour, ofConfig("mc-taken"))
		provider("groq", "b-taken", "")
		// Nothing to convert: no cap, an owner or provider that is gone, one shadowed by another at its place.
		s.config("mc-empty", "global", "", "", "empty", func(mc *tables.TableModelConfig) { mc.ConfigHash = "empty-hash" })
		s.config("mc-gone-provider", "global", "", "nobody", "*")
		s.budget("b-gone-provider", "1d", 4, 1, hour, ofConfig("mc-gone-provider"))
		s.budget("b-gone-key", "1d", 4, 1, hour, ofConfig("mc-gone-shared"))
		s.config("mc-twice-1", "global", "", "", "twice")
		s.budget("b-twice-1", "1d", 1, 1, hour, ofConfig("mc-twice-1"))
		s.config("mc-twice-2", "global", "", "", "twice")
		s.rate("r-twice", "1h", 6, "", 0, 10*time.Minute)
		require.NoError(t, db.Model(&tables.TableModelConfig{}).Where("id = ?", "mc-twice-1").UpdateColumn("rate_limit_id", "r-twice").Error)
		s.config("mc-uses-twice", "global", "", "", "uses-twice", withRate("r-twice"))
		s.budget("b-twice-2", "1d", 2, 1, hour, ofConfig("mc-twice-2"))
		s.budget("b-nobody", "1d", 4, 1, hour)
		// Values a save refuses.
		s.rate("r-raw", "", 12, "", 0, hour, func(r *tables.TableRateLimit) { r.TokenMaxLimit = schemas.Ptr(int64(15)) })
		s.config("mc-raw", "global", "", "", "raw", withRate("r-raw"))
		s.budget("b-zero", "1d", 0, 0, hour, ofConfig("mc-raw"))
		s.budget("b-odd", "soon", 4, 3, hour, ofConfig("mc-raw"))
		s.budget("b-bad-quarter", "1Q", 4, 1, hour, ofConfig("mc-raw"), func(b *tables.TableBudget) { b.ResetConfigJSON = "{" })
		// Scopes this converts for another caller, or not at all.
		s.config("mc-ann", "user", "ann", "", "*")
		s.budget("b-ann", "1d", 2, 1, hour, ofConfig("mc-ann"))
		s.config("mc-bob", "user", "bob", "", "*")
		s.budget("b-bob", "1d", 2, 1, hour, ofConfig("mc-bob"))
		s.config("mc-profile", "access_profile", "1", "", "*")
		s.budget("b-profile", "1d", 2, 1, hour, ofConfig("mc-profile"))
		s.config("mc-attached", "entity_access_profile", "1", "", "*")
		s.budget("b-attached", "1d", 2, 1, hour, ofConfig("mc-attached"))
		s.config("mc-project", "project", "bot", "", "*")
		s.budget("b-project", "1d", 2, 1, hour, ofConfig("mc-project"))

		before := contentOf(t, db, v2Tables)
		log := newFormattingLogger()
		require.NoError(t, convertBoth(t.Context(), raw, log))
		require.NoError(t, ConvertV2Limits(t.Context(), raw, log, "test_convert_people", "user", "test_people"))
		require.Equal(t, before, contentOf(t, db, v2Tables), "v2's rows are as they were")

		ci := limitAtPlace(t, db, "virtual_key", "ci", "", "*")
		ci.requireWindow(t, "1d", "b-ci", 10.0, 1000, nil, [3]float64{4, 300, 0}, s.ago(9*hour), "b-ci", "r-ci")
		require.WithinDuration(t, s.ago(2*hour), *ci.counters["1d"].UsageResetAt, 0, "the reset by hand")
		ci.requireWindow(t, "1h", tables.DerivedWindowID("mc-ci", "1h"), nil, nil, 50, [3]float64{0, 0, 7}, s.ago(0), "", "r-ci")
		require.Equal(t, "mc-ci", ci.ID)
		require.WithinDuration(t, s.ago(30*day), ci.CreatedAt, 0, "a list of limits keeps the order of the model configs")
		require.True(t, ci.UpdatedAt.After(s.now), "the time of the conversion")
		require.True(t, ci.ExcludeCachedReadTokens)
		require.WithinDuration(t, s.ago(2*day+9*hour), ci.windows["1d"].CreatedAt, 0)
		require.WithinDuration(t, s.ago(5*hour), ci.windows["1h"].CreatedAt, 0)
		raised := ci.overrides["1d"]
		require.WithinDuration(t, s.ago(9*hour), *raised.AnchorReset, 0)
		require.Equal(t, []any{5.0, tables.BudgetOverrideModeCycles, 2, 3}, []any{raised.Amount, raised.Mode, raised.CyclesRemaining, raised.CyclesTotal})

		gpt := limitAtPlace(t, db, "global", "", "", "gpt")
		require.True(t, gpt.CalendarAligned)
		require.Nil(t, gpt.ScopeID)
		gpt.requireWindow(t, "1M", "b-month", 100.0, nil, nil, [3]float64{40, 0, 0}, month, "b-month", "")
		gpt.requireWindow(t, "1Q", "b-quarter", 250.0, nil, nil, [3]float64{60, 0, 0}, tables.GetCalendarPeriodStart("1Q", s.now, time.February), "b-quarter", "")
		require.Equal(t, &tables.BudgetResetConfig{QuarterStartMonth: 2}, gpt.windows["1Q"].ResetConfig)

		limitAtPlace(t, db, "global", "", "", "half").requireWindow(t, "1d", "b-half", 10.0, 1000, nil, [3]float64{0, 200, 0}, s.ago(2*hour), "b-half", "r-half")
		limitAtPlace(t, db, "global", "", "", "other-half").requireWindow(t, "1d", "b-other-half", 10.0, 1000, nil, [3]float64{9, 0, 0}, s.ago(3*hour), "b-other-half", "r-other-half")
		limitAtPlace(t, db, "global", "", "", "over").requireWindow(t, "1d", "b-over", 10.0, 1000, nil, [3]float64{9, 999, 0}, s.ago(27*hour), "b-over", "r-over")

		openai := limitAtPlace(t, db, "global", "", "openai", "*")
		require.Equal(t, []any{"mc-openai", true}, []any{openai.ID, openai.CalendarAligned}, "the model config's ID and calendar")
		openai.requireWindow(t, "1d", "b-openai-model", 5.0, 1000, nil, [3]float64{3, 20, 0}, tables.GetCalendarPeriodStart("1d", s.now, time.January), "b-openai", "r-openai")
		require.Equal(t, 2.0, openai.overrides["1d"].Amount, "the raised cap updated last")
		alone := limitAtPlace(t, db, "global", "", "anthropic", "*")
		alone.requireWindow(t, "1d", "b-alone", 5.0, nil, nil, [3]float64{1, 0, 0}, s.ago(3*hour), "b-alone", "")
		require.False(t, alone.CalendarAligned)

		stray := limitAtPlace(t, db, "virtual_key", "stray", "", "*")
		require.True(t, stray.CalendarAligned, "the key's calendar")
		stray.requireWindow(t, "1M", "b-stray", 7.0, nil, nil, [3]float64{6, 0, 0}, month, "b-stray", "")
		stray.requireWindow(t, "1h", tables.DerivedWindowID(stray.ID, "1h"), nil, nil, 50, [3]float64{0, 0, 5}, s.ago(20*time.Minute), "", "r-stray")
		limitAtPlace(t, db, "virtual_key", "stray", "openai", "*").requireWindow(t, "1h", "b-stray-model", 3.0, nil, nil, [3]float64{2, 0, 0}, s.ago(20*time.Minute), "b-stray-openai", "")

		require.Len(t, log.with("warn: [configstore] the limits on provider config 8 of virtual key stray are not converted: provider nobody is gone"), 1)

		limitAtPlace(t, db, "virtual_key", "shared-a", "", "*").requireWindow(t, "1h", tables.DerivedWindowID("z-shared", "1h"), nil, 1000, nil, [3]float64{0, 11, 0}, s.ago(10*time.Minute), "", "r-shared")
		require.Nil(t, limitAtPlace(t, db, "virtual_key", "shared-b", "", "*"), "its only cap stays with the first owner")
		shared := log.with("rate limit r-shared")
		require.Len(t, shared, 1, "one warning")
		require.Contains(t, shared[0], "virtual_key shared-a keeps it; no rate limit from it for virtual_key shared-b, team ml")
		limitAtPlace(t, db, "global", "", "", "taken").requireWindow(t, "1d", "b-taken", 4.0, nil, nil, [3]float64{1, 0, 0}, s.ago(hour), "b-taken", "")
		require.Nil(t, limitAtPlace(t, db, "global", "", "groq", "*"))
		unconfigured := log.with("model config mc-gone-provider")
		require.Len(t, unconfigured, 1, "the limit left out is named, with its provider")
		require.Contains(t, unconfigured[0], "provider nobody is not configured")
		require.Len(t, log.with("budget b-taken is named by more than one owner"), 1)

		for _, place := range [][4]string{{"global", "", "", "empty"}, {"global", "", "nobody", "*"}, {"virtual_key", "a-gone", "", "*"}, {"user", "bob", "", "*"},
			{"access_profile", "1", "", "*"}, {"entity_access_profile", "1", "", "*"}, {"project", "bot", "", "*"}} {
			require.Nil(t, limitAtPlace(t, db, place[0], place[1], place[2], place[3]), "%v", place)
		}
		limitAtPlace(t, db, "global", "", "", "twice").requireWindow(t, "1d", "b-twice-2", 2.0, nil, nil, [3]float64{1, 0, 0}, s.ago(hour), "b-twice-2", "")
		limitAtPlace(t, db, "global", "", "", "uses-twice").requireWindow(t, "1h", tables.DerivedWindowID("mc-uses-twice", "1h"), nil, 1000, nil, [3]float64{0, 6, 0}, s.ago(10*time.Minute), "", "r-twice")
		limitAtPlace(t, db, "user", "ann", "", "*").requireWindow(t, "1d", "b-ann", 2.0, nil, nil, [3]float64{1, 0, 0}, s.ago(hour), "b-ann", "")

		odd := limitAtPlace(t, db, "global", "", "", "raw")
		odd.requireWindow(t, "1d", "b-zero", 0.0, nil, nil, [3]float64{0, 0, 0}, s.ago(hour), "b-zero", "")
		odd.requireWindow(t, "soon", "b-odd", 4.0, nil, nil, [3]float64{3, 0, 0}, s.ago(hour), "b-odd", "")
		odd.requireWindow(t, "never", tables.DerivedWindowID("mc-raw", "never"), nil, 15, nil, [3]float64{0, 12, 0}, s.ago(hour), "", "r-raw")
		require.Nil(t, odd.windows["1Q"].ResetConfig)

		require.Len(t, log.with("test_convert_global: 10 limits with 15 windows and 1 raised caps. Not converted: 1 model configs without a cap, 1 whose owner or provider is gone, 1 shadowed by another. 2 windows"), 1, "%v", log.with("test_convert_global:"))
		require.Len(t, log.with("test_convert_keys: 4 limits with 6 windows and 1 raised caps. Not converted: 1 model configs without a cap, 1 whose owner"), 1, "%v", log.with("test_convert_keys:"))
		require.Len(t, log.with("1 budgets name no owner"), 1)
		require.Len(t, log.with("outside its model configs"), 5, "every row left on an owner is named")

		rates := v2RowsOf(t, db, "rate_limit")
		require.Len(t, rates, 9)
		require.WithinDuration(t, s.ago(5*hour), *rates["r-ci"].CreatedAt, 0)
		require.Equal(t, []string{"mc-ci", "b-ci", ci.windows["1h"].ID, "mc", "rate-hash"},
			[]string{rates["r-ci"].LimitID, *rates["r-ci"].TokenWindowID, *rates["r-ci"].RequestWindowID, rates["r-ci"].Link, *rates["r-ci"].ConfigHash})
		require.Equal(t, []string{"config_provider", "virtual_key"}, []string{rates["r-openai"].Link, rates["r-stray"].Link})
		links := make(map[string]string)
		for id, r := range v2RowsOf(t, db, "budget") {
			links[id] = r.Link + ">" + *r.WindowID + ">" + derefStr(r.ConfigHash)
		}
		require.Equal(t, map[string]string{"b-ci": "mc>b-ci>budget-hash", "b-openai": "config_provider>b-openai-model>", "b-openai-model": "mc>b-openai-model>", "b-alone": "config_provider>b-alone>",
			"b-stray": "virtual_key>b-stray>", "b-stray-openai": "virtual_key_provider>b-stray-model>", "b-stray-model": "mc>b-stray-model>"}, links, "a budget its window does not bring back whole, and each of two that share one")
		configs := v2RowsOf(t, db, "model_config")
		require.Len(t, configs, 1)
		require.Equal(t, "config-hash", *configs["mc-ci"].ConfigHash)

		after := contentOf(t, db, limitTables)
		require.NoError(t, convertBoth(t.Context(), raw, log))
		forgetMigration(t, db, "test_convert_global")
		forgetMigration(t, db, "test_convert_keys")
		require.NoError(t, convertBoth(t.Context(), raw, log))
		require.Equal(t, after, contentOf(t, db, limitTables), "a second run changes nothing")
	})
}

// TestConvertV2LimitsRefusesProfileScopes checks that the scopes of access profiles, which are converted from other
// tables, and a scope without its owners' table, are refused before anything is written.
func TestConvertV2LimitsRefusesProfileScopes(t *testing.T) {
	for _, tc := range [][2]string{{"access_profile", "x"}, {"entity_access_profile", "x"}, {"virtual_key", ""}, {"global", "x"}} {
		require.Error(t, ConvertV2Limits(t.Context(), nil, testMigrationLogger, "test_refused", tc[0], tc[1]), "%v", tc)
	}
}

// TestAFailedConversionLeavesNothing fails the conversion after its first page and checks that it left no row, and
// that the next start converts everything.
func TestAFailedConversionLeavesNothing(t *testing.T) {
	page := v2LimitsPage
	v2LimitsPage = 1
	t.Cleanup(func() { v2LimitsPage = page })
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		s := v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.config("mc-1", "global", "", "", "one")
		s.budget("b-1", "1d", 1, 1, time.Hour, ofConfig("mc-1"))
		s.config("mc-2", "global", "", "", "two")
		s.budget("b-2", "1d", 1, 1, time.Hour, ofConfig("mc-2"))
		s.create(&tables.TableLimit{ID: "mc-2", Scope: "team", ScopeID: schemas.Ptr("x"), Model: "*"})
		before := contentOf(t, db, limitTables)
		require.Error(t, ConvertV2Limits(t.Context(), raw, testMigrationLogger, "test_convert_global", "global", ""))
		require.Equal(t, before, contentOf(t, db, limitTables))
		require.NoError(t, db.Where("id = ?", "mc-2").Delete(&tables.TableLimit{}).Error)
		require.NoError(t, ConvertV2Limits(t.Context(), raw, testMigrationLogger, "test_convert_global", "global", ""))
		require.NotNil(t, limitAtPlace(t, db, "global", "", "", "one"))
		require.NotNil(t, limitAtPlace(t, db, "global", "", "", "two"))
	})
}

// TestConvertedLimitsTakeOverProviderJobs checks that an unsettled job names the limits its budgets and rate limits
// became, each once, and no longer the rows, which would be charged as well; that what it names of an owner not
// converted stays; and that a settled job is left alone.
func TestConvertedLimitsTakeOverProviderJobs(t *testing.T) {
	page := v2LimitsPage
	v2LimitsPage = 1
	t.Cleanup(func() { v2LimitsPage = page })
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		s := v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-1", "1d", 0, "1h", 0, time.Hour)
		s.config("mc-1", "global", "", "", "one", withRate("r-1"))
		s.budget("b-1", "1d", 1, 0, time.Hour, ofConfig("mc-1"))
		s.budget("b-2", "1M", 1, 0, time.Hour, ofConfig("mc-1"))
		s.budget("b-provider", "1d", 1, 0, time.Hour)
		require.NoError(t, db.Table("config_providers").Create(map[string]any{"name": "openai", "budget_id": "b-provider", "created_at": s.now, "updated_at": s.now}).Error)
		s.config("mc-openai", "global", "", "openai", "*")
		s.budget("b-openai", "1d", 1, 0, time.Hour, ofConfig("mc-openai"))
		require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{"id": "ci", "name": "ci", "value": "sk", "value_hash": "ci", "created_at": s.now, "updated_at": s.now}).Error)
		s.config("mc-ci", "virtual_key", "ci", "", "*")
		s.budget("b-ci", "1d", 1, 0, time.Hour, ofConfig("mc-ci"))
		job := func(id, status, budgets, rates string, refs ...schemas.LimitRef) {
			s.create(&tables.TableProviderJob{ID: id, JobID: id, Kind: "batch", Provider: "openai", AccountingStatus: status, BudgetIDs: notEmpty(budgets), RateLimitIDs: notEmpty(rates), LimitRefs: refs, CreatedAt: s.now, UpdatedAt: s.now})
		}
		kept := schemas.LimitRef{ID: "profile", ConsumerType: "assignment", ConsumerID: "7"}
		job("all", "pending", `["b-1","b-2","b-provider","b-ci","b-team"]`, `["r-1","r-team"]`, kept)
		job("global-only", "pending", `["b-1"]`, `["r-1"]`)
		job("none", "pending", `["b-team"]`, "")
		job("odd", "pending", "b-1", "")
		job("settled", tables.ProviderJobAccountingStatusAccounted, `["b-1"]`, `["r-1"]`)
		require.NoError(t, convertBoth(t.Context(), raw, testMigrationLogger))
		for _, want := range []struct {
			id, budgets, rates string
			refs               schemas.LimitRefs
		}{
			{"all", `["b-team"]`, `["r-team"]`, schemas.LimitRefs{kept, {ID: "mc-1"}, {ID: "mc-openai"}, {ID: "mc-ci"}}},
			{"global-only", "", "", schemas.LimitRefs{{ID: "mc-1"}}},
			{"none", `["b-team"]`, "", nil},
			{"odd", "b-1", "", nil},
			{"settled", `["b-1"]`, `["r-1"]`, nil},
		} {
			var got tables.TableProviderJob
			require.NoError(t, db.Where("id = ?", want.id).First(&got).Error)
			require.Equal(t, []string{want.budgets, want.rates}, []string{derefStr(got.BudgetIDs), derefStr(got.RateLimitIDs)}, want.id)
			require.Equal(t, want.refs, got.LimitRefs, want.id)
		}
	})
}

// TestKeptV2LimitsRefuseNoDelete drops the foreign keys of converted limits and checks that no row, column or index
// went with them, that a key and a provider can be deleted beside their kept rows, and that a project's model config
// still takes its budgets and rate limit along.
func TestKeptV2LimitsRefuseNoDelete(t *testing.T) {
	eachMigratedDB(t, func(t *testing.T, raw, db *gorm.DB) {
		s := v2Seed{t: t, db: db, now: time.Now().UTC().Truncate(time.Second)}
		s.rate("r-key", "1d", 0, "", 0, time.Hour)
		s.rate("r-openai", "1d", 0, "", 0, time.Hour)
		s.rate("r-project", "1d", 0, "", 0, time.Hour)
		s.budget("b-openai", "1d", 1, 0, time.Hour)
		require.NoError(t, db.Table("config_providers").Create(map[string]any{"name": "openai", "budget_id": "b-openai", "rate_limit_id": "r-openai", "created_at": s.now, "updated_at": s.now}).Error)
		require.NoError(t, db.Table("governance_virtual_keys").Create(map[string]any{"id": "ci", "name": "ci", "value": "sk", "value_hash": "ci", "rate_limit_id": "r-key", "created_at": s.now, "updated_at": s.now}).Error)
		require.NoError(t, db.Table("governance_virtual_key_provider_configs").Create(map[string]any{"id": 1, "virtual_key_id": "ci", "provider": "openai"}).Error)
		s.budget("b-key", "1d", 1, 0, time.Hour, ofKey("ci"))
		s.budget("b-key-openai", "1d", 1, 0, time.Hour, ofKeyProvider(1))
		s.config("mc-project", "project", "bot", "", "*", withRate("r-project"))
		s.budget("b-project", "1d", 1, 0, time.Hour, ofConfig("mc-project"))
		indexes := func() []string {
			var out []string
			q := db.Table("pg_indexes").Where("schemaname = ?", limitConversionPGSchema).Order("indexname")
			column := "indexdef"
			if db.Dialector.Name() == "sqlite" {
				q, column = db.Table("sqlite_master").Where("type = 'index' AND sql IS NOT NULL").Order("name"), "sql"
			}
			require.NoError(t, q.Pluck(column, &out).Error)
			return out
		}
		before, indexed := contentOf(t, db, v2Tables), indexes()
		for range 2 {
			require.NoError(t, dropV2LimitKeys(t.Context(), raw, testMigrationLogger, "test_keys_global", "global"))
			require.NoError(t, dropV2LimitKeys(t.Context(), raw, testMigrationLogger, "test_keys_keys", "virtual_key"))
			require.Equal(t, before, contentOf(t, db, v2Tables))
			require.Equal(t, indexed, indexes())
			forgetMigration(t, db, "test_keys_global")
			forgetMigration(t, db, "test_keys_keys")
		}
		if db.Dialector.Name() == "sqlite" {
			var enforced bool
			require.NoError(t, raw.Raw("PRAGMA foreign_keys").Scan(&enforced).Error)
			require.True(t, enforced, "foreign keys are enforced again")
			var broken []map[string]any
			require.NoError(t, raw.Raw("PRAGMA foreign_key_check").Scan(&broken).Error)
			require.Empty(t, broken)
		}
		// Neither the rows an owner names nor the ones naming it are in the way of a delete, and none goes with it.
		require.NoError(t, db.Table("governance_rate_limits").Where("id = ?", "r-openai").Delete(map[string]any{}).Error)
		require.NoError(t, db.Table("governance_virtual_key_provider_configs").Where("id = ?", 1).Delete(map[string]any{}).Error)
		require.NoError(t, db.Table("governance_virtual_keys").Where("id = ?", "ci").Delete(map[string]any{}).Error)
		require.NoError(t, db.Table("config_providers").Where("name = ?", "openai").Delete(map[string]any{}).Error)
		var kept int64
		require.NoError(t, db.Model(&tables.TableBudget{}).Count(&kept).Error)
		require.EqualValues(t, 4, kept)

		store := &RDBConfigStore{logger: testMigrationLogger}
		store.db.Store(raw)
		require.NoError(t, store.DeleteModelConfig(t.Context(), "mc-project"))
		var left int64
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-project").Count(&left).Error)
		require.Zero(t, left)
		require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("id = ?", "r-project").Count(&left).Error)
		require.Zero(t, left)
	})
}
