package entitycutover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// quietLogger keeps the cutover's own reporting out of the test output.
var quietLogger = bifrost.NewDefaultLogger(schemas.LogLevelError)

// createdAt is when the seeded rows were made, in the past so a copied time is told from a new one.
var createdAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// openStore opens a migrated config store that is closed when the test ends.
func openStore(t *testing.T, config *configstore.Config) configstore.ConfigStore {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), config, quietLogger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// sqliteConfig names a SQLite config database file.
func sqliteConfig(path string) *configstore.Config {
	return &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: path}}
}

// openLegacyDB opens a migrated SQLite database whose cutover has not run.
func openLegacyDB(t *testing.T) *gorm.DB {
	t.Helper()
	return openStore(t, sqliteConfig(filepath.Join(t.TempDir(), "config.db"))).DB()
}

// postgresConfig points at a fresh Postgres database dropped when the test ends, or skips the test when
// no server is reachable.
func postgresConfig(t *testing.T) *configstore.Config {
	t.Helper()
	env := func(key, fallback string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return fallback
	}
	pgConfig := func(db string) *configstore.PostgresConfig {
		return &configstore.PostgresConfig{
			Host:     schemas.NewSecretVar(env("BIFROST_TEST_PG_HOST", "localhost")),
			Port:     schemas.NewSecretVar(env("BIFROST_TEST_PG_PORT", "5432")),
			User:     schemas.NewSecretVar(env("BIFROST_TEST_PG_USER", "bifrost")),
			Password: schemas.NewSecretVar(env("BIFROST_TEST_PG_PASSWORD", "bifrost_password")),
			DBName:   schemas.NewSecretVar(db),
			SSLMode:  schemas.NewSecretVar("disable"),
		}
	}
	adminConfig := pgConfig(env("BIFROST_TEST_PG_DB", "bifrost"))
	admin, err := postgresconn.Open(postgresconn.BuildDSN(adminConfig)+" connect_timeout=2", adminConfig, gormlogger.Discard)
	if err == nil {
		err = admin.Exec("SELECT 1").Error
	}
	if err != nil {
		t.Skipf("local Postgres unavailable: %v", err)
	}
	dbName := fmt.Sprintf("entity_cutover_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)").Error
		postgresconn.Close(admin, nil)
	})
	return &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypePostgres, Config: pgConfig(dbName)}
}

// insertLegacy writes a row of a retired table as it is, without the hooks that rebuild its JSON columns.
func insertLegacy(t *testing.T, db *gorm.DB, row any) {
	t.Helper()
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(row).Error)
}

// exec runs one statement.
func exec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	require.NoError(t, db.Exec(sql, args...).Error)
}

// seedLimits creates standalone budgets named b-* and rate limits named rl-*.
func seedLimits(t *testing.T, db *gorm.DB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if strings.HasPrefix(id, "rl-") {
			require.NoError(t, db.Create(&tables.TableRateLimit{ID: id, TokenMaxLimit: new(int64(1000)), TokenResetDuration: new("1h"), TokenCurrentUsage: 7}).Error)
			continue
		}
		require.NoError(t, db.Create(&tables.TableBudget{ID: id, MaxLimit: 10, ResetDuration: "1M", LastReset: createdAt, CurrentUsage: 7}).Error)
	}
}

// seedKey creates a virtual key that names its owner by one of the retired columns, or by none.
func seedKey(t *testing.T, db *gorm.DB, id, column, ownerID string) {
	t.Helper()
	require.NoError(t, db.Create(&tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: new(true)}).Error)
	if column != "" {
		exec(t, db, "UPDATE governance_virtual_keys SET "+column+" = ? WHERE id = ?", ownerID, id)
	}
}

// ownerOf reads a row's owner pair as "type:id", or "" when it has none.
func ownerOf(t *testing.T, db *gorm.DB, table, id string) string {
	t.Helper()
	var row struct{ OwnerType, OwnerID *string }
	require.NoError(t, db.Table(table).Select("owner_type, owner_id").Where("id = ?", id).Take(&row).Error, "%s %s", table, id)
	if row.OwnerType == nil || row.OwnerID == nil {
		return ""
	}
	return *row.OwnerType + ":" + *row.OwnerID
}

// record reads one stored record.
func record(t *testing.T, db *gorm.DB, entityType, id string) tables.TableEntity {
	t.Helper()
	var e tables.TableEntity
	require.NoError(t, db.Where("entity_type = ? AND id = ?", entityType, id).Take(&e).Error, "%s %s", entityType, id)
	return e
}

// links lists the stored links as "child in parent", with a trailing star on a primary one.
func links(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []tables.TableEntityLink
	require.NoError(t, db.Order("child_id, parent_id").Find(&rows).Error)
	out := []string{}
	for _, l := range rows {
		s := l.ChildType + ":" + l.ChildID + " in " + l.ParentType + ":" + l.ParentID
		if l.IsPrimary {
			s += "*"
		}
		out = append(out, s)
	}
	return out
}

// count counts a table's rows.
func count(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Table(table).Count(&n).Error)
	return n
}

// seedOrganization writes two customers and three teams with their limits and keys in the retired shape.
func seedOrganization(t *testing.T, db *gorm.DB) {
	t.Helper()
	seedLimits(t, db, "rl-acme", "rl-payments", "b-payments", "b-acme")
	insertLegacy(t, db, &tables.LegacyCustomer{ID: "acme", Name: "Acme", RateLimitID: new("rl-acme"), CalendarAligned: true, ConfigHash: "hash-acme", CreatedAt: createdAt, UpdatedAt: createdAt})
	insertLegacy(t, db, &tables.LegacyCustomer{ID: "globex", Name: "Globex", CreatedAt: createdAt, UpdatedAt: createdAt})
	insertLegacy(t, db, &tables.LegacyTeam{ID: "payments", Name: "Payments", CustomerID: new("acme"), RateLimitID: new("rl-payments"),
		Profile: new(`{"region":"eu"}`), Config: new(`{"tier":1}`), Claims: new(`{"dept":"pay"}`),
		CalendarAligned: true, DisableContentLogging: new(true), ConfigHash: "hash-payments", CreatedAt: createdAt, UpdatedAt: createdAt.Add(time.Hour)})
	insertLegacy(t, db, &tables.LegacyTeam{ID: "search", Name: "Search", DisableContentLogging: new(false), CreatedAt: createdAt, UpdatedAt: createdAt})
	insertLegacy(t, db, &tables.LegacyTeam{ID: "ops", Name: "Ops", CreatedAt: createdAt, UpdatedAt: createdAt})
	exec(t, db, "UPDATE governance_budgets SET team_id = 'payments' WHERE id = 'b-payments'")
	exec(t, db, "UPDATE governance_budgets SET customer_id = 'acme' WHERE id = 'b-acme'")
	seedKey(t, db, "vk-team", "team_id", "payments")
	seedKey(t, db, "vk-customer", "customer_id", "acme")
}

// TestRunCopiesTeamsAndCustomers checks that every column of a team and a customer reaches its record and
// that a team's customer becomes its primary parent.
func TestRunCopiesTeamsAndCustomers(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)

	report, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.True(t, report.Applied)
	assert.Equal(t, 5, report.Entities)
	assert.Equal(t, 1, report.Links)

	payments := record(t, db, tables.EntityTypeTeam, "payments")
	assert.Equal(t, "Payments", payments.Name)
	assert.Equal(t, map[string]any{"region": "eu"}, payments.ParsedProfile)
	assert.Equal(t, map[string]any{"tier": float64(1)}, payments.ParsedConfig)
	assert.Equal(t, map[string]any{"dept": "pay"}, payments.ParsedClaims)
	assert.True(t, payments.CalendarAligned)
	assert.Equal(t, new(true), payments.DisableContentLogging)
	assert.Equal(t, "hash-payments", payments.ConfigHash)
	assert.True(t, createdAt.Equal(payments.CreatedAt), "created_at is copied, got %s", payments.CreatedAt)
	assert.True(t, createdAt.Add(time.Hour).Equal(payments.UpdatedAt), "updated_at is copied, got %s", payments.UpdatedAt)

	assert.Equal(t, new(false), record(t, db, tables.EntityTypeTeam, "search").DisableContentLogging)
	assert.Nil(t, record(t, db, tables.EntityTypeTeam, "ops").DisableContentLogging, "a team that inherits keeps inheriting")

	acme := record(t, db, tables.EntityTypeCustomer, "acme")
	assert.Equal(t, "Acme", acme.Name)
	assert.True(t, acme.CalendarAligned)
	assert.Equal(t, "hash-acme", acme.ConfigHash)

	assert.Equal(t, []string{"team:payments in customer:acme*"}, links(t, db))
}

// TestRunGivesEveryHolderItsLimits checks the owner of each budget, rate limit and key for every kind of
// holder, and that usage is untouched and unheld rows stay without an owner.
func TestRunGivesEveryHolderItsLimits(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)
	seedLimits(t, db, "rl-key", "rl-pc", "rl-mc", "rl-provider", "rl-free", "b-unit", "b-key", "b-pc", "b-mc", "b-free")
	seedKey(t, db, "vk-unit", "business_unit_id", "emea")
	seedKey(t, db, "vk-free", "", "")
	pc := tables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-team", Provider: "openai"}
	require.NoError(t, db.Create(&pc).Error)
	require.NoError(t, db.Create(&tables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: "global"}).Error)
	require.NoError(t, db.Create(&tables.TableProvider{Name: "openai"}).Error)
	exec(t, db, "UPDATE governance_virtual_keys SET rate_limit_id = 'rl-key' WHERE id = 'vk-team'")
	exec(t, db, "UPDATE governance_virtual_key_provider_configs SET rate_limit_id = 'rl-pc' WHERE id = ?", pc.ID)
	exec(t, db, "UPDATE governance_model_configs SET rate_limit_id = 'rl-mc' WHERE id = 'mc-1'")
	exec(t, db, "UPDATE config_providers SET rate_limit_id = 'rl-provider' WHERE name = 'openai'")
	exec(t, db, "UPDATE governance_budgets SET business_unit_id = 'emea' WHERE id = 'b-unit'")
	exec(t, db, "UPDATE governance_budgets SET virtual_key_id = 'vk-team' WHERE id = 'b-key'")
	exec(t, db, "UPDATE governance_budgets SET provider_config_id = ? WHERE id = 'b-pc'", pc.ID)
	exec(t, db, "UPDATE governance_budgets SET model_config_id = 'mc-1' WHERE id = 'b-mc'")

	_, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)

	pcID := fmt.Sprint(pc.ID)
	for _, tc := range []struct{ table, id, want string }{
		{"governance_virtual_keys", "vk-team", "team:payments"},
		{"governance_virtual_keys", "vk-customer", "customer:acme"},
		{"governance_virtual_keys", "vk-unit", "business_unit:emea"},
		{"governance_virtual_keys", "vk-free", ""},
		{"governance_budgets", "b-payments", "team:payments"},
		{"governance_budgets", "b-acme", "customer:acme"},
		{"governance_budgets", "b-unit", "business_unit:emea"},
		{"governance_budgets", "b-key", "virtual_key:vk-team"},
		{"governance_budgets", "b-pc", "provider_config:" + pcID},
		{"governance_budgets", "b-mc", "model_config:mc-1"},
		{"governance_budgets", "b-free", ""},
		{"governance_rate_limits", "rl-payments", "team:payments"},
		{"governance_rate_limits", "rl-acme", "customer:acme"},
		{"governance_rate_limits", "rl-key", "virtual_key:vk-team"},
		{"governance_rate_limits", "rl-pc", "provider_config:" + pcID},
		{"governance_rate_limits", "rl-mc", "model_config:mc-1"},
		{"governance_rate_limits", "rl-provider", "provider:openai"},
		{"governance_rate_limits", "rl-free", ""},
	} {
		assert.Equal(t, tc.want, ownerOf(t, db, tc.table, tc.id), "%s %s", tc.table, tc.id)
	}
	var budget tables.TableBudget
	require.NoError(t, db.Take(&budget, "id = ?", "b-payments").Error)
	assert.EqualValues(t, 7, budget.CurrentUsage, "the budget keeps its spend")
}

// TestRunLeavesRateLimitsFreeToDelete checks that the retired rows no longer point at their rate limits,
// so deleting a copied record's limit is not refused by their foreign key.
func TestRunLeavesRateLimitsFreeToDelete(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)
	_, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	for _, table := range []string{"governance_teams", "governance_customers"} {
		var held int64
		require.NoError(t, db.Table(table).Where("rate_limit_id IS NOT NULL").Count(&held).Error)
		assert.Zero(t, held, table)
	}
	require.NoError(t, db.Delete(&tables.TableRateLimit{}, "id IN ?", []string{"rl-acme", "rl-payments"}).Error)
}

// TestRunCopiesASharedRateLimit checks that of two teams naming one rate limit the older keeps it and
// the other gets a copy with the same limit and usage, and that the report says so.
func TestRunCopiesASharedRateLimit(t *testing.T) {
	db := openLegacyDB(t)
	seedLimits(t, db, "rl-shared")
	insertLegacy(t, db, &tables.LegacyTeam{ID: "a-newer", Name: "Newer", RateLimitID: new("rl-shared"), CreatedAt: createdAt.Add(time.Hour), UpdatedAt: createdAt})
	insertLegacy(t, db, &tables.LegacyTeam{ID: "b-older", Name: "Older", RateLimitID: new("rl-shared"), CreatedAt: createdAt, UpdatedAt: createdAt})

	report, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Equal(t, "team:b-older", ownerOf(t, db, "governance_rate_limits", "rl-shared"))
	require.Len(t, report.Findings, 1)
	assert.Equal(t, "shared_governance_rate_limits", report.Findings[0].Code)
	var limits []tables.TableRateLimit
	require.NoError(t, db.Where("owner_type = ? AND owner_id = ?", tables.EntityTypeTeam, "a-newer").Find(&limits).Error)
	require.Len(t, limits, 1, "the other team is still limited")
	assert.Equal(t, tables.RateLimitCopyID("rl-shared", tables.EntityTypeTeam, "a-newer"), limits[0].ID)
	assert.EqualValues(t, 1000, *limits[0].TokenMaxLimit)
	assert.EqualValues(t, 7, limits[0].TokenCurrentUsage)
}

// TestRunKeepsARecordLimitedWhenAKeyHoldsItsRateLimit checks that a team keeps a limit when an older
// virtual key names the same rate limit.
func TestRunKeepsARecordLimitedWhenAKeyHoldsItsRateLimit(t *testing.T) {
	db := openLegacyDB(t)
	seedLimits(t, db, "rl-shared")
	seedKey(t, db, "vk-older", "", "")
	exec(t, db, "UPDATE governance_virtual_keys SET rate_limit_id = 'rl-shared', created_at = ? WHERE id = 'vk-older'", createdAt.Add(-time.Hour))
	insertLegacy(t, db, &tables.LegacyTeam{ID: "payments", Name: "Payments", RateLimitID: new("rl-shared"), CreatedAt: createdAt, UpdatedAt: createdAt})

	_, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Equal(t, "virtual_key:vk-older", ownerOf(t, db, "governance_rate_limits", "rl-shared"))
	assert.Equal(t, "team:payments", ownerOf(t, db, "governance_rate_limits", tables.RateLimitCopyID("rl-shared", tables.EntityTypeTeam, "payments")))
}

// TestRunKeepsAnOwnerAlreadySet checks that a key, budget or rate limit that names its owner keeps it
// whatever its retired column says.
func TestRunKeepsAnOwnerAlreadySet(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)
	for table, id := range map[string]string{"governance_virtual_keys": "vk-team", "governance_budgets": "b-payments", "governance_rate_limits": "rl-payments"} {
		exec(t, db, "UPDATE "+table+" SET owner_type = 'team', owner_id = 'search' WHERE id = ?", id)
	}

	_, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Equal(t, "team:search", ownerOf(t, db, "governance_virtual_keys", "vk-team"))
	assert.Equal(t, "team:search", ownerOf(t, db, "governance_budgets", "b-payments"))
	assert.Equal(t, "team:search", ownerOf(t, db, "governance_rate_limits", "rl-payments"))
	assert.Equal(t, "customer:acme", ownerOf(t, db, "governance_budgets", "b-acme"), "rows without an owner still get one")
}

// TestRunAppliesOnce checks that a second run leaves later edits alone, though the retired tables still
// say what they said.
func TestRunAppliesOnce(t *testing.T) {
	ctx := context.Background()
	db := openLegacyDB(t)
	seedOrganization(t, db)
	_, err := Run(ctx, db, quietLogger, Core{})
	require.NoError(t, err)

	exec(t, db, "UPDATE governance_entities SET name = 'Billing' WHERE id = 'payments'")
	exec(t, db, "UPDATE governance_budgets SET owner_id = 'search' WHERE id = 'b-payments'")
	exec(t, db, "DELETE FROM governance_entity_links")
	exec(t, db, "DELETE FROM governance_entities WHERE id = 'ops'")

	report, err := Run(ctx, db, quietLogger, Core{})
	require.NoError(t, err)
	assert.True(t, report.Applied)
	assert.Zero(t, report.Entities)
	assert.Equal(t, "Billing", record(t, db, tables.EntityTypeTeam, "payments").Name)
	assert.Equal(t, "team:search", ownerOf(t, db, "governance_budgets", "b-payments"))
	assert.Empty(t, links(t, db))
	assert.EqualValues(t, 4, count(t, db, "governance_entities"), "a deleted team does not come back")
}

// TestRunKeepsAStoredRecordAndItsPrimaryLink checks that a stored record is not written again and that
// its stored primary parent stays primary beside the one the retired column names.
func TestRunKeepsAStoredRecordAndItsPrimaryLink(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)
	require.NoError(t, db.Create(&tables.TableEntity{EntityType: tables.EntityTypeTeam, ID: "payments", Name: "Billing"}).Error)
	require.NoError(t, db.Create(&tables.TableEntity{EntityType: tables.EntityTypeCustomer, ID: "globex", Name: "Globex Corp"}).Error)
	require.NoError(t, db.Create(&tables.TableEntityLink{ChildType: tables.EntityTypeTeam, ChildID: "payments",
		ParentType: tables.EntityTypeCustomer, ParentID: "globex", IsPrimary: true, Source: tables.EntityLinkSourceManual}).Error)

	report, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Equal(t, 3, report.Entities, "only the records not stored yet are written")
	assert.Equal(t, "Billing", record(t, db, tables.EntityTypeTeam, "payments").Name)
	assert.Equal(t, "Globex Corp", record(t, db, tables.EntityTypeCustomer, "globex").Name)
	assert.Equal(t, []string{"team:payments in customer:acme", "team:payments in customer:globex*"}, links(t, db))
}

// TestRunKeepsAStoredLink checks that a team already linked to the customer its column names keeps that one
// link.
func TestRunKeepsAStoredLink(t *testing.T) {
	db := openLegacyDB(t)
	seedOrganization(t, db)
	require.NoError(t, db.Create(&tables.TableEntity{EntityType: tables.EntityTypeTeam, ID: "payments", Name: "Payments"}).Error)
	require.NoError(t, db.Create(&tables.TableEntityLink{ChildType: tables.EntityTypeTeam, ChildID: "payments",
		ParentType: tables.EntityTypeCustomer, ParentID: "acme", IsPrimary: true, Source: tables.EntityLinkSourceManual}).Error)

	report, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Zero(t, report.Links)
	assert.Equal(t, []string{"team:payments in customer:acme*"}, links(t, db))
}

// TestRunTrimsSourceIDs checks that a source id is stored trimmed, that a blank one is stored as none and
// that one as long as the column allows is kept whole.
func TestRunTrimsSourceIDs(t *testing.T) {
	db := openLegacyDB(t)
	long := strings.Repeat("x", 255)
	for id, source := range map[string]string{"padded": "  okta-pay\t", "blank": "   ", "long": long} {
		insertLegacy(t, db, &tables.LegacyTeam{ID: id, Name: id, SourceID: &source, CreatedAt: createdAt, UpdatedAt: createdAt})
	}

	_, err := Run(context.Background(), db, quietLogger, Core{})
	require.NoError(t, err)
	assert.Equal(t, new("okta-pay"), record(t, db, tables.EntityTypeTeam, "padded").SourceID)
	assert.Nil(t, record(t, db, tables.EntityTypeTeam, "blank").SourceID)
	assert.Equal(t, &long, record(t, db, tables.EntityTypeTeam, "long").SourceID)
}

// TestRunStopsOnSourceIDsThatDifferOnlyInPadding checks that two teams that would get the same source id
// once trimmed are reported by the check, and that nothing is written.
func TestRunStopsOnSourceIDsThatDifferOnlyInPadding(t *testing.T) {
	db := openLegacyDB(t)
	insertLegacy(t, db, &tables.LegacyTeam{ID: "one", Name: "One", SourceID: new("okta-pay"), CreatedAt: createdAt, UpdatedAt: createdAt})
	insertLegacy(t, db, &tables.LegacyTeam{ID: "two", Name: "Two", SourceID: new("okta-pay "), CreatedAt: createdAt, UpdatedAt: createdAt})

	report, err := Run(context.Background(), db, quietLogger, Core{})
	require.ErrorIs(t, err, ErrStopped)
	require.Len(t, report.Findings, 1)
	assert.Equal(t, "duplicate_source_id", report.Findings[0].Code)
	assert.Zero(t, count(t, db, "governance_entities"))
}

// TestRunOnAFreshInstall checks that a database that never held a team or customer is marked as copied,
// so rows are never taken from the retired tables later.
func TestRunOnAFreshInstall(t *testing.T) {
	ctx := context.Background()
	db := openLegacyDB(t)
	report, err := Run(ctx, db, quietLogger, Core{})
	require.NoError(t, err)
	assert.True(t, report.Applied)
	assert.Zero(t, report.Entities+report.Links+report.Owners)
	assert.Empty(t, report.Findings)
	done, err := Done(ctx, db)
	require.NoError(t, err)
	assert.True(t, done)
}

// brokenContributor stops the check, or fails once the plan's rows are written.
type brokenContributor struct{ stop bool }

// errBroken is the failure brokenContributor returns.
var errBroken = errors.New("broken contributor")

// Name names the contributor in reports.
func (brokenContributor) Name() string { return "broken" }

// Plan adds nothing.
func (brokenContributor) Plan(context.Context, *gorm.DB, *Plan) error { return nil }

// Verify stops the cutover when asked to.
func (b brokenContributor) Verify(_ context.Context, _ *gorm.DB, plan *Plan) error {
	if b.stop {
		plan.Add(SeverityStop, "broken", "stopped")
	}
	return nil
}

// Apply always fails.
func (brokenContributor) Apply(context.Context, *gorm.DB, *Plan) error { return errBroken }

// TestFailedRunWritesNothingAndRetries checks that a run its check stops, or that fails after writing its
// rows, leaves the database as it was, and that the next run completes.
func TestFailedRunWritesNothingAndRetries(t *testing.T) {
	for name, tc := range map[string]struct {
		contributor brokenContributor
		want        error
	}{
		"stopped by the check":    {brokenContributor{stop: true}, ErrStopped},
		"failed after the writes": {brokenContributor{}, errBroken},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := openLegacyDB(t)
			seedOrganization(t, db)

			report, err := Run(ctx, db, quietLogger, Core{}, tc.contributor)
			require.ErrorIs(t, err, tc.want)
			assert.False(t, report.Applied)
			assert.Zero(t, count(t, db, "governance_entities"))
			assert.Zero(t, count(t, db, "governance_entity_links"))
			assert.Empty(t, ownerOf(t, db, "governance_budgets", "b-payments"))
			assert.Empty(t, ownerOf(t, db, "governance_virtual_keys", "vk-team"))
			done, err := Done(ctx, db)
			require.NoError(t, err)
			assert.False(t, done)

			report, err = Run(ctx, db, quietLogger, Core{})
			require.NoError(t, err)
			assert.True(t, report.Applied)
			assert.EqualValues(t, 5, count(t, db, "governance_entities"))
			assert.Equal(t, "team:payments", ownerOf(t, db, "governance_budgets", "b-payments"))
		})
	}
}

// TestPreflightWritesNothing checks that a preflight reports what a run would write and writes none of it.
func TestPreflightWritesNothing(t *testing.T) {
	ctx := context.Background()
	db := openLegacyDB(t)
	seedOrganization(t, db)
	report, err := Preflight(ctx, db, Core{})
	require.NoError(t, err)
	assert.False(t, report.Applied)
	assert.Equal(t, 5, report.Entities)
	assert.Zero(t, count(t, db, "governance_entities"))
	done, err := Done(ctx, db)
	require.NoError(t, err)
	assert.False(t, done)
}

// requireOneCopyFromTwoServers starts the cutover from two servers at once and checks that both succeed
// and the organization is copied once.
func requireOneCopyFromTwoServers(t *testing.T, config *configstore.Config) {
	t.Helper()
	first, second := openStore(t, config).DB(), openStore(t, config).DB()
	seedOrganization(t, first)

	type result struct {
		report *Report
		err    error
	}
	start, results := make(chan struct{}), make(chan result, 2)
	for _, db := range []*gorm.DB{first, second} {
		go func() {
			<-start
			report, err := Run(context.Background(), db, quietLogger, Core{})
			results <- result{report, err}
		}()
	}
	close(start)
	copied := 0
	for range 2 {
		r := <-results
		require.NoError(t, r.err)
		require.NotNil(t, r.report)
		assert.True(t, r.report.Applied)
		if r.report.Entities > 0 {
			copied++
		}
	}
	assert.Equal(t, 1, copied, "one server copies and the other finds it done")
	assert.EqualValues(t, 5, count(t, first, "governance_entities"))
	assert.EqualValues(t, 1, count(t, first, "governance_entity_links"))
}

// TestTwoServersCopyOnce_SQLite covers two processes sharing a database file, which have no lock to wait on.
func TestTwoServersCopyOnce_SQLite(t *testing.T) {
	requireOneCopyFromTwoServers(t, sqliteConfig(filepath.Join(t.TempDir(), "config.db")))
}

// TestTwoServersCopyOnce_Postgres covers two servers sharing a Postgres database.
func TestTwoServersCopyOnce_Postgres(t *testing.T) {
	requireOneCopyFromTwoServers(t, postgresConfig(t))
}

// TestRunWaitsForTheMigrationLock_Postgres checks that the cutover does not start while another server
// holds the migration lock, and runs once it is released.
func TestRunWaitsForTheMigrationLock_Postgres(t *testing.T) {
	ctx := context.Background()
	config := postgresConfig(t)
	holder, waiter := openStore(t, config).DB(), openStore(t, config).DB()
	seedOrganization(t, holder)

	finished := make(chan error, 1)
	require.NoError(t, configstore.WithMigrationLock(ctx, holder, quietLogger, func() error {
		go func() {
			_, err := Run(ctx, waiter, quietLogger, Core{})
			finished <- err
		}()
		select {
		case err := <-finished:
			t.Errorf("the cutover ran while the lock was held (err %v)", err)
		case <-time.After(2 * time.Second):
		}
		assert.Zero(t, count(t, holder, "governance_entities"))
		return nil
	}))
	require.NoError(t, <-finished)
	assert.EqualValues(t, 5, count(t, holder, "governance_entities"))
}
