package governance

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// pgEnvOr reads a Postgres test setting, falling back to the local dev default.
func pgEnvOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// openDumpGuardPostgres opens local Postgres in a throwaway schema holding just
// the budget and rate limit tables, or skips when no server is reachable.
func openDumpGuardPostgres(t *testing.T) *gorm.DB {
	t.Helper()
	cfg := &postgresconn.Config{
		Host:     schemas.NewSecretVar(pgEnvOr("BIFROST_TEST_PG_HOST", "localhost")),
		Port:     schemas.NewSecretVar(pgEnvOr("BIFROST_TEST_PG_PORT", "5432")),
		User:     schemas.NewSecretVar(pgEnvOr("BIFROST_TEST_PG_USER", "bifrost")),
		Password: schemas.NewSecretVar(pgEnvOr("BIFROST_TEST_PG_PASSWORD", "bifrost_password")),
		DBName:   schemas.NewSecretVar(pgEnvOr("BIFROST_TEST_PG_DB", "bifrost")),
		SSLMode:  schemas.NewSecretVar("disable"),
	}
	schema := fmt.Sprintf("dumpguard_%d", time.Now().UnixNano())
	admin, err := postgresconn.Open(postgresconn.BuildDSN(cfg)+" connect_timeout=2", cfg, gormlogger.Discard)
	if err == nil {
		err = admin.Exec("SELECT 1").Error
	}
	if err != nil {
		t.Skipf("local Postgres unavailable: %v", err)
	}
	require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error
		postgresconn.Close(admin, nil)
	})
	db, err := postgresconn.Open(postgresconn.BuildDSN(cfg)+" search_path="+schema, cfg, gormlogger.Discard)
	require.NoError(t, err)
	t.Cleanup(func() { postgresconn.Close(db, nil) })
	require.NoError(t, db.AutoMigrate(&configstoreTables.TableRateLimit{}, &configstoreTables.TableBudget{}))
	return db
}

// rowVersion returns a row's xmin, which changes whenever an UPDATE writes a
// new version of the row, even with identical values.
func rowVersion(t *testing.T, db *gorm.DB, table, id string) string {
	t.Helper()
	var xmin string
	require.NoError(t, db.Raw("SELECT xmin::text FROM "+table+" WHERE id = ?", id).Scan(&xmin).Error)
	require.NotEmpty(t, xmin)
	return xmin
}

// rowLocker returns a row's xmax, which a row lock or an UPDATE sets and which stays 0 on a row no
// transaction has locked since it was inserted.
func rowLocker(t *testing.T, db *gorm.DB, table, id string) string {
	t.Helper()
	var xmax string
	require.NoError(t, db.Raw("SELECT xmax::text FROM "+table+" WHERE id = ?", id).Scan(&xmax).Error)
	require.NotEmpty(t, xmax)
	return xmax
}

// TestIsDumpDeadlockMatchesOnlyPostgresDeadlock: only 40P01 counts as a deadlock the dump may skip. A
// serialization failure (40001) must surface, since the final dump at shutdown has no next tick, and
// text that merely mentions a code, such as a row id containing 1213, is not a deadlock.
func TestIsDumpDeadlockMatchesOnlyPostgresDeadlock(t *testing.T) {
	require.True(t, isDumpDeadlock(&pgconn.PgError{Code: "40P01"}))
	require.True(t, isDumpDeadlock(fmt.Errorf("failed to dump 3 budgets: %w", &pgconn.PgError{Code: "40P01"})))
	require.True(t, isDumpDeadlock(fmt.Errorf("failed to dump 3 rate limits: %w", errors.New("ERROR: deadlock detected (SQLSTATE 40P01)"))))
	require.False(t, isDumpDeadlock(&pgconn.PgError{Code: "40001"}))
	require.False(t, isDumpDeadlock(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "40001"})))
	require.False(t, isDumpDeadlock(errors.New("ERROR: could not serialize access (SQLSTATE 40001)")))
	require.False(t, isDumpDeadlock(&pgconn.PgError{Code: "1213"}))
	require.False(t, isDumpDeadlock(errors.New("failed to dump rate limit rl-1213-a: disk full")))
	require.False(t, isDumpDeadlock(errors.New("failed to dump budget 40P01-budget: connection reset")))
	require.False(t, isDumpDeadlock(nil))
}

// A save reads back the rows of its own counters and no others, also while Postgres has no statistics about the table:
// those come some time after many counters were made.
func TestASaveReadsOnlyTheRowsOfItsCounters(t *testing.T) {
	db := openDumpGuardPostgres(t)
	require.NoError(t, db.AutoMigrate(&configstoreTables.TableLimitCounter{}))
	require.NoError(t, db.Exec("ALTER TABLE governance_limit_counters SET (autovacuum_enabled = false)").Error)
	rows := make([]configstoreTables.TableLimitCounter, 20000)
	for i := range rows {
		rows[i] = configstoreTables.TableLimitCounter{WindowID: "w", ConsumerType: "consumer", ConsumerID: fmt.Sprintf("consumer-%05d", i)}
	}
	require.NoError(t, db.CreateInBatches(rows, 2000).Error)
	batch := rows[1000 : 1000+dumpBatchSize]
	var saved []configstoreTables.TableLimitCounter
	require.NoError(t, savedCountersOf(db, batch).Find(&saved).Error)
	require.Len(t, saved, len(batch))

	query := db.ToSQL(func(tx *gorm.DB) *gorm.DB { return savedCountersOf(tx, batch).Find(&saved) })
	var plan []string
	require.NoError(t, db.Raw("EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+query).Scan(&plan).Error)
	for _, line := range plan {
		require.NotContains(t, line, "Rows Removed by Filter")
		require.NotContains(t, line, "Seq Scan")
	}
}
