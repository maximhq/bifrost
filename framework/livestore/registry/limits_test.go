package registry

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// insert creates each row without touching its associations, failing the test on an error.
func insert(t *testing.T, db *gorm.DB, rows ...any) {
	t.Helper()
	for _, row := range rows {
		require.NoError(t, db.Omit(clause.Associations).Create(row).Error)
	}
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// budgetRow is a valid budget row with this ID and limit, holderless until the caller sets one.
func budgetRow(id string, maxLimit float64) *tables.TableBudget {
	return &tables.TableBudget{ID: id, MaxLimit: maxLimit, ResetDuration: "1d"}
}

// rateLimitRow is a valid rate limit row with this ID and request limit.
func rateLimitRow(id string, requests int64) *tables.TableRateLimit {
	return &tables.TableRateLimit{ID: id, RequestMaxLimit: ptr(requests), RequestResetDuration: ptr("1m")}
}

// limitHolders writes one holder of every kind, each holding a budget and a rate limit: a calendar-aligned
// team, a customer and a project's model config, a team that is not aligned, and the ones limits with windows were made
// from: a provider, a global model config, a key (directly and through a provider config) and another key. It also writes limits no holder here names: a
// budget held only by a business unit, a holderless budget and a rate limit nothing references.
// It returns the provider config's row ID.
func limitHolders(t *testing.T, db *gorm.DB) uint {
	t.Helper()
	insert(t, db,
		rateLimitRow("rl-key", 1), rateLimitRow("rl-pc", 2), rateLimitRow("rl-team", 3), rateLimitRow("rl-cust", 4),
		rateLimitRow("rl-mc", 5), rateLimitRow("rl-prov", 6), rateLimitRow("rl-global", 8), rateLimitRow("rl-orphan", 7),
		budgetRow("b-prov", 6), budgetRow("b-orphan", 7),
		&tables.TableCustomer{ID: "cust-a", Name: "Acme", RateLimitID: ptr("rl-cust"), CalendarAligned: true},
		&tables.TableTeam{ID: "team-a", Name: "Platform", RateLimitID: ptr("rl-team"), CalendarAligned: true},
		&tables.TableTeam{ID: "team-rolling", Name: "Rolling"},
		&tables.TableVirtualKey{ID: "vk-a", Name: "aligned", Value: *schemas.NewSecretVar("sk-a"), RateLimitID: ptr("rl-key"), CalendarAligned: true},
		&tables.TableVirtualKey{ID: "vk-b", Name: "rolling", Value: *schemas.NewSecretVar("sk-b")},
		&tables.TableModelConfig{ID: "mc-a", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeProject, ScopeID: ptr("project-a"), RateLimitID: ptr("rl-mc"), CalendarAligned: true},
		&tables.TableModelConfig{ID: "mc-global", ModelName: "gpt-4o", RateLimitID: ptr("rl-global")},
		&tables.TableProvider{Name: "openai", BudgetID: ptr("b-prov"), RateLimitID: ptr("rl-prov")},
	)
	pc := &tables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-a", Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, RateLimitID: ptr("rl-pc")}
	insert(t, db, pc)
	key, pcHeld, team, cust, mc, other, bu := budgetRow("b-key", 1), budgetRow("b-pc", 2), budgetRow("b-team", 3), budgetRow("b-cust", 4), budgetRow("b-mc", 5), budgetRow("b-key-b", 8), budgetRow("b-bu", 9)
	rolling := budgetRow("b-rolling", 11)
	rolling.TeamID = ptr("team-rolling")
	global := budgetRow("b-global", 10)
	global.ModelConfigID = ptr("mc-global")
	key.VirtualKeyID = ptr("vk-a")
	pcHeld.ProviderConfigID = ptr(pc.ID)
	team.TeamID = ptr("team-a")
	cust.CustomerID = ptr("cust-a")
	mc.ModelConfigID = ptr("mc-a")
	other.VirtualKeyID = ptr("vk-b")
	bu.BusinessUnitID = ptr("bu-1")
	insert(t, db, key, pcHeld, team, cust, mc, other, bu, global, rolling)
	return pc.ID
}

// budgetIDsOf lists the IDs of budget records in the order given.
func budgetIDsOf(rows []*Budget) []string {
	ids := make([]string, 0, len(rows))
	for _, b := range rows {
		ids = append(ids, BudgetID(b))
	}
	return ids
}

// rateLimitIDsOf lists the IDs of rate limit records in the order given.
func rateLimitIDsOf(rows []*RateLimit) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, RateLimitID(r))
	}
	return ids
}

// TestBudgetsFindHolderAndCalendarFlag checks that pages walk every budget row in ID order but those that limits
// with windows were made from, that each budget names its holder and takes its holder's calendar flag, that
// budgets no holder here names are loaded with no holder and the flag off, and what each child
// reader returns.
func TestBudgetsFindHolderAndCalendarFlag(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	limitHolders(t, db)

	var walked []*Budget
	after := ""
	for {
		rows, next, err := LimitReads{}.BudgetsPage(ctx, db, after, 2)
		require.NoError(t, err)
		walked = append(walked, rows...)
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, []string{"b-bu", "b-cust", "b-mc", "b-orphan", "b-rolling", "b-team"}, budgetIDsOf(walked),
		"in ID order, the business unit's and the holderless one included, without the ones on a global model config, a provider and the keys")

	byID := make(map[string]*Budget, len(walked))
	for _, b := range walked {
		byID[b.ID] = b
	}
	type holderOf struct {
		team, customer, modelConfig string
		calendar                    bool
	}
	want := map[string]holderOf{
		"b-team":    {team: "team-a", calendar: true},
		"b-rolling": {team: "team-rolling"},
		"b-cust":    {customer: "cust-a", calendar: true},
		"b-mc":      {modelConfig: "mc-a", calendar: true},
		"b-bu":      {},
		"b-orphan":  {},
	}
	for id, w := range want {
		b := byID[id]
		require.NotNil(t, b, id)
		got := holderOf{BudgetTeamID(b), BudgetCustomerID(b), BudgetModelConfigID(b), b.IsCalendarAligned}
		require.Equal(t, w, got, id)
	}
	rows, err := LimitReads{}.BudgetsByID(ctx, db, []string{"b-key", "b-team", "b-bu", "b-orphan", "missing"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"b-bu", "b-team", "b-orphan"}, budgetIDsOf(rows), "a missing budget and a key's are left out; unheld ones are read")

	rows, err = LimitReads{}.BudgetsByTeams(ctx, db, []string{"team-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"b-team"}, budgetIDsOf(rows))
	rows, err = LimitReads{}.BudgetsByCustomers(ctx, db, []string{"cust-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"b-cust"}, budgetIDsOf(rows))
	rows, err = LimitReads{}.BudgetsByModelConfigs(ctx, db, []string{"mc-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"b-mc"}, budgetIDsOf(rows))
	rows, err = LimitReads{}.BudgetsByTeams(ctx, db, []string{"missing"})
	require.NoError(t, err)
	require.Empty(t, rows)
}

// TestRateLimitsFindHolderAndCalendarFlag checks rate limits the way budgets are checked: pages
// walk every such rate limit row in ID order, each names its holder (found by the ID the holder names)
// with that holder's calendar flag, one nothing references is loaded with no holder and the flag
// off, and the child readers return each holder's.
func TestRateLimitsFindHolderAndCalendarFlag(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	limitHolders(t, db)

	var walked []*RateLimit
	after := ""
	for {
		rows, next, err := LimitReads{}.RateLimitsPage(ctx, db, after, 2)
		require.NoError(t, err)
		walked = append(walked, rows...)
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, []string{"rl-cust", "rl-mc", "rl-orphan", "rl-team"}, rateLimitIDsOf(walked),
		"in ID order, the unreferenced one included, without the ones on a global model config, a provider and a key")

	type holderOf struct {
		team, customer, modelConfig string
		calendar                    bool
	}
	want := map[string]holderOf{
		"rl-team":   {team: "team-a", calendar: true},
		"rl-cust":   {customer: "cust-a", calendar: true},
		"rl-mc":     {modelConfig: "mc-a", calendar: true},
		"rl-orphan": {},
	}
	for _, r := range walked {
		w := want[r.ID]
		got := holderOf{RateLimitTeamID(r), RateLimitCustomerID(r), RateLimitModelConfigID(r), r.IsCalendarAligned}
		require.Equal(t, w, got, r.ID)
	}

	rows, err := LimitReads{}.RateLimitsByID(ctx, db, []string{"rl-team", "rl-key", "rl-pc", "rl-orphan", "missing"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"rl-orphan", "rl-team"}, rateLimitIDsOf(rows), "a missing rate limit and a key's are left out; an unreferenced one is read")

	rows, err = LimitReads{}.RateLimitsByTeams(ctx, db, []string{"team-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"rl-team"}, rateLimitIDsOf(rows))
	rows, err = LimitReads{}.RateLimitsByCustomers(ctx, db, []string{"cust-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"rl-cust"}, rateLimitIDsOf(rows))
	rows, err = LimitReads{}.RateLimitsByModelConfigs(ctx, db, []string{"mc-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"rl-mc"}, rateLimitIDsOf(rows))
	rows, err = LimitReads{}.RateLimitsByTeams(ctx, db, []string{"team-rolling"})
	require.NoError(t, err)
	require.Empty(t, rows, "a team with no rate limit has none")
}

// limitWindowIDs maps each limit record's ID to its windows' IDs, in the order the record holds them.
func limitWindowIDs(recs []*Limit) map[string][]string {
	out := make(map[string][]string, len(recs))
	for _, l := range recs {
		ids := make([]string, 0, len(l.Windows))
		for _, w := range l.Windows {
			ids = append(ids, w.ID)
		}
		out[LimitID(l)] = ids
	}
	return out
}

// TestLimitsAreReadWithTheirWindows checks the limit loader: pages walk every limit in ID order
// across the cursor, each record holding its own windows in ID order and none of another limit's (a
// limit with no window holds none), each window holds its reset period's length, a read by ID
// leaves a missing ID out, a window deleted since the last read is gone from the limit's next read,
// and a window whose stored quarter definition does not decode fails the read.
func TestLimitsAreReadWithTheirWindows(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	insert(t, db,
		&tables.TableLimit{ID: "limit-a", Scope: "virtual_key", ScopeID: ptr("vk-a")},
		&tables.TableLimit{ID: "limit-b", Scope: "virtual_key", ScopeID: ptr("vk-a"), Provider: ptr("openai"), CalendarAligned: true},
		&tables.TableLimit{ID: "limit-c", Scope: "global"},
	)
	// The month was made first, and the others together. Written out of that order, so the order the record
	// holds comes from the read.
	made := time.Now().Add(-time.Hour)
	insert(t, db,
		&tables.TableLimitWindow{ID: "w-b-minute", LimitID: "limit-b", ResetPeriod: "1m", MaxRequests: ptr(int64(60))},
		&tables.TableLimitWindow{ID: "w-a-hour", LimitID: "limit-a", ResetPeriod: "1h", MaxTokens: ptr(int64(20000)), CreatedAt: made},
		&tables.TableLimitWindow{ID: "w-a-day", LimitID: "limit-a", ResetPeriod: "1d", MaxCost: ptr(10.0), CreatedAt: made},
		&tables.TableLimitWindow{ID: "w-a-month", LimitID: "limit-a", ResetPeriod: "1M", MaxCost: ptr(200.0), CreatedAt: made.Add(-time.Hour)},
	)

	// Only the owner's override belongs to the record; a consumer's does not.
	insert(t, db,
		&tables.TableLimitOverride{WindowID: "w-a-month", Amount: 25, Mode: tables.BudgetOverrideModeForever},
		&tables.TableLimitOverride{WindowID: "w-a-month", ConsumerType: "consumer", ConsumerID: "h", Amount: 50, Mode: tables.BudgetOverrideModeForever},
		&tables.TableLimitOverride{WindowID: "w-a-day", ConsumerType: "consumer", ConsumerID: "h", Amount: 50, Mode: tables.BudgetOverrideModeForever},
	)

	var walked []*Limit
	pages, after := 0, ""
	for {
		recs, next, err := LimitsPage(ctx, db, after, 2)
		require.NoError(t, err)
		require.LessOrEqual(t, len(recs), 2, "a page holds at most the limits asked for")
		walked = append(walked, recs...)
		pages++
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, 2, pages, "three limits read two at a time take two pages")
	require.Equal(t, map[string][]string{
		"limit-a": {"w-a-month", "w-a-day", "w-a-hour"},
		"limit-b": {"w-b-minute"},
		"limit-c": {},
	}, limitWindowIDs(walked), "every limit, each with its own windows, the oldest first and then in ID order")
	require.Equal(t, []string{"limit-a", "limit-b", "limit-c"}, []string{LimitID(walked[0]), LimitID(walked[1]), LimitID(walked[2])}, "limits in ID order")
	require.True(t, walked[1].CalendarAligned, "the limit's own columns are read")
	require.Equal(t, "openai", *walked[1].Provider)
	lengths := make(map[string]time.Duration)
	overrides := make(map[string]float64)
	for _, l := range walked {
		for _, w := range l.Windows {
			lengths[w.ID] = w.ParsedResetPeriod
			if w.Override != nil {
				overrides[w.ID] = w.Override.Amount
			}
		}
	}
	require.Equal(t, map[string]float64{"w-a-month": 25}, overrides, "a window holds its owner's override and no other")
	require.Equal(t, map[string]time.Duration{
		"w-a-day": 24 * time.Hour, "w-a-hour": time.Hour, "w-a-month": 30 * 24 * time.Hour, "w-b-minute": time.Minute,
	}, lengths, "each window holds its reset period's length, parsed as it was read")

	recs, err := LimitsByID(ctx, db, []string{"limit-b", "missing", "limit-a"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		"limit-a": {"w-a-month", "w-a-day", "w-a-hour"},
		"limit-b": {"w-b-minute"},
	}, limitWindowIDs(recs), "a missing limit is left out")

	require.NoError(t, db.Where("id = ?", "w-a-hour").Delete(&tables.TableLimitWindow{}).Error)
	recs, err = LimitsByID(ctx, db, []string{"limit-a"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"limit-a": {"w-a-month", "w-a-day"}}, limitWindowIDs(recs), "a deleted window is gone on the next read")

	recs, err = LimitsByID(ctx, db, nil)
	require.NoError(t, err)
	require.Empty(t, recs, "no ID reads no limit")

	require.NoError(t, db.Table("governance_limit_windows").Where("id = ?", "w-b-minute").UpdateColumn("reset_config", "{not json").Error)
	_, err = LimitsByID(ctx, db, []string{"limit-a", "limit-b"})
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "a window whose quarter definition does not decode fails the read")
	require.Contains(t, err.Error(), `"limit-b"`, "the error names the limit")
	_, _, err = LimitsPage(ctx, db, "", 10)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "and so does a page holding its limit")
	require.Contains(t, err.Error(), `"limit-b"`, "the error names the limit")
	recs, err = LimitsByID(ctx, db, []string{"limit-a", "limit-c"})
	require.NoError(t, err, "a read that reaches no unreadable window loads")
	require.Len(t, recs, 2)
}

// postgresAdminDSN reaches the local test Postgres the config store's own tests use
// (tests/docker-compose.yml).
const postgresAdminDSN = "host=localhost user=bifrost password=bifrost_password dbname=bifrost port=5432 sslmode=disable"

// TestAnOwnersLimitsAreFoundByTheirPlace checks the limits of an owner, which each of its writes reads again, are looked up
// by the index of a limit's place and not among all limits of the scope.
func TestAnOwnersLimitsAreFoundByTheirPlace(t *testing.T) {
	db, rec := newProviderDB(t, nil).DB(), &sqlRecorder{Interface: logger.Default.LogMode(logger.Silent)}
	insert(t, db, &tables.TableLimit{ID: "limit-a", Scope: "virtual_key", ScopeID: ptr("vk-a")}, &tables.TableLimit{ID: "limit-b", Scope: "virtual_key", ScopeID: ptr("vk-b")})
	recs, err := LimitsByScope(context.Background(), db.Session(&gorm.Session{Logger: rec}), "virtual_key", []string{"vk-a"})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "limit-a", recs[0].ID)
	var steps []struct{ Detail string }
	require.NoError(t, db.Raw("EXPLAIN QUERY PLAN "+rec.sqls[0]).Scan(&steps).Error)
	require.Contains(t, steps[0].Detail, "idx_limit_place (scope=? AND <expr>=?)", rec.sqls[0])
}

// newPostgresConfigStore migrates a config store into a new, empty database on the local test
// Postgres and drops the database when the test ends. It skips the test when Postgres is not
// reachable.
func newPostgresConfigStore(t *testing.T) configstore.ConfigStore {
	t.Helper()
	admin, err := gorm.Open(postgres.Open(postgresAdminDSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skipf("local test Postgres is not reachable: %v", err)
	}
	adminDB, err := admin.DB()
	require.NoError(t, err)
	name := fmt.Sprintf("livestore_registry_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = adminDB.Close()
	})
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypePostgres,
		Config: &configstore.PostgresConfig{
			Host:     schemas.NewSecretVar("localhost"),
			Port:     schemas.NewSecretVar("5432"),
			User:     schemas.NewSecretVar("bifrost"),
			Password: schemas.NewSecretVar("bifrost_password"),
			DBName:   schemas.NewSecretVar(name),
			SSLMode:  schemas.NewSecretVar("disable"),
		},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(ctx) })
	return store
}

// sqlRecorder is a gorm logger that keeps every statement it traces, with its values inlined.
type sqlRecorder struct {
	logger.Interface
	mu   sync.Mutex
	sqls []string
}

// LogMode keeps the recorder whatever level is asked for.
func (r *sqlRecorder) LogMode(logger.LogLevel) logger.Interface { return r }

// Trace records the statement.
func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.mu.Lock()
	r.sqls = append(r.sqls, sql)
	r.mu.Unlock()
}

// TestKeyLimitReadsUseIndexesOnPostgres checks that reading a key's limits uses the indexes on Postgres. Every key write
// re-reads them, so a query that scans the limit tables costs time in proportion to every limit stored. The key's own
// limit and the one on a provider are found among 20,000 of other keys, and a team's budget and rate limit among as many
// that keys left behind.
func TestKeyLimitReadsUseIndexesOnPostgres(t *testing.T) {
	ctx := context.Background()
	db := newPostgresConfigStore(t).DB()
	const others = 20000
	limits, windows := make([]*tables.TableLimit, 0, others), make([]*tables.TableLimitWindow, 0, others)
	budgets, rateLimits := make([]*tables.TableBudget, 0, others), make([]*tables.TableRateLimit, 0, others)
	for i := range others {
		id := fmt.Sprintf("free-%05d", i)
		limits = append(limits, &tables.TableLimit{ID: id, Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-" + id)})
		windows = append(windows, &tables.TableLimitWindow{ID: "w-" + id, LimitID: id, ResetPeriod: "1d", MaxCost: ptr(1.0)})
		kept := budgetRow(id, 1)
		kept.VirtualKeyID = ptr("vk-" + id)
		budgets, rateLimits = append(budgets, kept), append(rateLimits, rateLimitRow(id, 1))
	}
	require.NoError(t, db.Omit(clause.Associations).CreateInBatches(limits, 1000).Error)
	require.NoError(t, db.Omit(clause.Associations).CreateInBatches(windows, 1000).Error)
	require.NoError(t, db.Omit(clause.Associations).CreateInBatches(budgets, 1000).Error)
	require.NoError(t, db.Omit(clause.Associations).CreateInBatches(rateLimits, 1000).Error)
	teamBudget := budgetRow("b-team", 1)
	teamBudget.TeamID = ptr("team-a")
	insert(t, db,
		&tables.TableLimit{ID: "l-key", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-a")},
		&tables.TableLimit{ID: "l-pc", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ptr("vk-a"), Provider: ptr("openai")},
		&tables.TableLimitWindow{ID: "w-key", LimitID: "l-key", ResetPeriod: "1d", MaxCost: ptr(1.0)},
		&tables.TableLimitWindow{ID: "w-pc", LimitID: "l-pc", ResetPeriod: "1d", MaxCost: ptr(1.0)},
		rateLimitRow("rl-team", 1), &tables.TableTeam{ID: "team-a", Name: "a", RateLimitID: ptr("rl-team")}, teamBudget,
	)
	require.NoError(t, db.Exec("ANALYZE").Error)

	rec := &sqlRecorder{Interface: logger.Default.LogMode(logger.Silent)}
	traced := db.Session(&gorm.Session{Logger: rec})
	gotLimits, err := LimitsByScope(ctx, traced, tables.ModelConfigScopeVirtualKey, []string{"vk-a"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"l-key": {"w-key"}, "l-pc": {"w-pc"}}, limitWindowIDs(gotLimits))
	gotBudgets, err := LimitReads{}.BudgetsByTeams(ctx, traced, []string{"team-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"b-team"}, budgetIDsOf(gotBudgets))
	gotRateLimits, err := LimitReads{}.RateLimitsByTeams(ctx, traced, []string{"team-a"})
	require.NoError(t, err)
	require.Equal(t, []string{"rl-team"}, rateLimitIDsOf(gotRateLimits))

	require.NotEmpty(t, rec.sqls, "no read was traced")
	for _, sql := range rec.sqls {
		var plan []string
		require.NoError(t, db.Raw("EXPLAIN "+sql).Scan(&plan).Error)
		joined := strings.Join(plan, "\n")
		for _, table := range []string{"governance_limits", "governance_limit_windows", "governance_budgets", "governance_rate_limits"} {
			require.NotRegexp(t, "Seq Scan on "+table+"\\b", joined, sql)
		}
		if strings.Contains(sql, "governance_limits") {
			require.Regexp(t, "Index Cond: .*COALESCE\\(scope_id", joined, sql)
		}
	}
}

// TestNumericIDIsTheNumberZeroPaddedTo20Digits pins NumericID to the zero-padded decimal record IDs
// have always had, from zero to the largest uint, with one allocation per call.
func TestNumericIDIsTheNumberZeroPaddedTo20Digits(t *testing.T) {
	for _, id := range []uint{0, 1, 9, 10, 42, 1234567890, 1<<53 + 1, ^uint(0)} {
		require.Equal(t, fmt.Sprintf("%020d", id), NumericID(id))
	}
	require.LessOrEqual(t, testing.AllocsPerRun(100, func() { _ = NumericID(1234567890) }), float64(1))
}
