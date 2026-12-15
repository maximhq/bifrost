package governance

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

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

// TestDumpBatchSQLSkipsUnchangedRowsOnPostgres pins the IS DISTINCT FROM guard:
// re-sending identical values (a full sweep, or a peer that already wrote them)
// must not create a new row version, while a changed value still lands.
func TestDumpBatchSQLSkipsUnchangedRowsOnPostgres(t *testing.T) {
	ctx := context.Background()
	db := openDumpGuardPostgres(t)
	gs := &LocalGovernanceStore{logger: NewMockLogger()}
	now := time.Now().UTC().Truncate(time.Microsecond)

	rl := buildRateLimitWithUsage("pg-rl", 1_000_000, 5, 1_000, 1)
	rl.TokenLastReset, rl.RequestLastReset = now, now
	require.NoError(t, db.Create(rl).Error)
	b := buildBudgetWithUsage("pg-b", 1000, 10, "24h")
	b.LastReset, b.CreatedAt, b.UpdatedAt = now, now, now
	require.NoError(t, db.Create(b).Error)

	rlRow := rateLimitDumpRow{ID: rl.ID, TokenCurrentUsage: 9, TokenLastReset: now, RequestCurrentUsage: 2, RequestLastReset: now}
	bRow := budgetDumpRow{ID: b.ID, CurrentUsage: 12.5, LastReset: now}

	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{rlRow}))
	require.NoError(t, gs.writeBudgetBatch(ctx, db, []budgetDumpRow{bRow}, "<="))
	rlVersion := rowVersion(t, db, "governance_rate_limits", rl.ID)
	bVersion := rowVersion(t, db, "governance_budgets", b.ID)

	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{rlRow}))
	require.NoError(t, gs.writeBudgetBatch(ctx, db, []budgetDumpRow{bRow}, "<="))
	require.Equal(t, rlVersion, rowVersion(t, db, "governance_rate_limits", rl.ID), "identical rate limit values must not write a new row version")
	require.Equal(t, bVersion, rowVersion(t, db, "governance_budgets", b.ID), "identical budget values must not write a new row version")

	rlRow.TokenCurrentUsage = 10
	bRow.CurrentUsage = 13
	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{rlRow}))
	require.NoError(t, gs.writeBudgetBatch(ctx, db, []budgetDumpRow{bRow}, "<="))
	require.NotEqual(t, rlVersion, rowVersion(t, db, "governance_rate_limits", rl.ID))
	require.NotEqual(t, bVersion, rowVersion(t, db, "governance_budgets", b.ID))

	var gotRL configstoreTables.TableRateLimit
	require.NoError(t, db.First(&gotRL, "id = ?", rl.ID).Error)
	require.Equal(t, int64(10), gotRL.TokenCurrentUsage)
	require.Equal(t, int64(2), gotRL.RequestCurrentUsage)
	var gotB configstoreTables.TableBudget
	require.NoError(t, db.First(&gotB, "id = ?", b.ID).Error)
	require.Equal(t, 13.0, gotB.CurrentUsage)
	require.True(t, gotB.LastReset.Equal(now))

	// A newer persisted boundary still blocks a stale usage write (unchanged guard).
	stale := budgetDumpRow{ID: b.ID, CurrentUsage: 99, LastReset: now.Add(-time.Hour)}
	require.NoError(t, gs.writeBudgetBatch(ctx, db, []budgetDumpRow{stale}, "<="))
	require.NoError(t, db.First(&gotB, "id = ?", b.ID).Error)
	require.Equal(t, 13.0, gotB.CurrentUsage)

	// The same holds for each rate-limit counter, and a stale-only row is not
	// written at all.
	rlVersion = rowVersion(t, db, "governance_rate_limits", rl.ID)
	staleRL := rlRow
	staleRL.TokenCurrentUsage, staleRL.TokenLastReset = 99, now.Add(-time.Hour)
	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{staleRL}))
	require.Equal(t, rlVersion, rowVersion(t, db, "governance_rate_limits", rl.ID), "a stale token pair alone must not write the row")
	staleRL = rlRow
	staleRL.RequestCurrentUsage, staleRL.RequestLastReset = 99, now.Add(-time.Hour)
	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{staleRL}))
	require.Equal(t, rlVersion, rowVersion(t, db, "governance_rate_limits", rl.ID), "a stale request pair alone must not write the row")
	require.NoError(t, db.First(&gotRL, "id = ?", rl.ID).Error)
	require.Equal(t, int64(10), gotRL.TokenCurrentUsage)
	require.Equal(t, int64(2), gotRL.RequestCurrentUsage)
	require.True(t, gotRL.TokenLastReset.Equal(now))
	require.True(t, gotRL.RequestLastReset.Equal(now))

	// A stale pair blocks only itself: the other counter's change still lands.
	staleRL = rlRow
	staleRL.TokenCurrentUsage, staleRL.TokenLastReset = 99, now.Add(-time.Hour)
	staleRL.RequestCurrentUsage = 7
	require.NoError(t, gs.dumpRateLimitBatch(ctx, db, []rateLimitDumpRow{staleRL}))
	require.NoError(t, db.First(&gotRL, "id = ?", rl.ID).Error)
	require.Equal(t, int64(10), gotRL.TokenCurrentUsage)
	require.True(t, gotRL.TokenLastReset.Equal(now))
	require.Equal(t, int64(7), gotRL.RequestCurrentUsage, "a stale token boundary dropped the request write")
	require.True(t, gotRL.RequestLastReset.Equal(now))
}

// TestDumpBatchesDoNotDeadlockWithStartupSyncOnPostgres races the dump's batched writes against a
// transaction shaped like the startup config sync, which writes budget and rate limit rows one statement
// at a time in id order. Rows are inserted in reverse id order, so the dump's hash join reaches them
// backwards; without the dump locking its batch in id order first, the two deadlock (40P01).
func TestDumpBatchesDoNotDeadlockWithStartupSyncOnPostgres(t *testing.T) {
	ctx := context.Background()
	db := openDumpGuardPostgres(t)
	gs := &LocalGovernanceStore{logger: NewMockLogger()}
	const rows = 200
	ids := make([]string, rows)
	for i := range ids {
		ids[i] = fmt.Sprintf("race-%05d", i)
	}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for i := rows - 1; i >= 0; i-- {
		b := buildBudgetWithUsage(ids[i], 1000, 1, "24h")
		b.LastReset, b.CreatedAt, b.UpdatedAt = base, base, base
		require.NoError(t, db.Create(b).Error)
		rl := buildRateLimitWithUsage(ids[i], 1_000_000, 1, 1_000, 1)
		rl.TokenLastReset, rl.RequestLastReset = base, base
		require.NoError(t, db.Create(rl).Error)
	}
	// With statistics, as in production, the dump's update is a hash join over a seq scan.
	require.NoError(t, db.Exec("ANALYZE governance_budgets, governance_rate_limits").Error)

	syncWrite := func(table string) error {
		return db.Transaction(func(tx *gorm.DB) error {
			for _, id := range ids {
				var locked []string
				if err := tx.Raw("SELECT id FROM "+table+" WHERE id = ? FOR UPDATE", id).Scan(&locked).Error; err != nil {
					return err
				}
				if err := tx.Exec("UPDATE "+table+" SET updated_at = now() WHERE id = ?", id).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}

	for iter := 0; iter < 10; iter++ {
		next := base.Add(time.Duration(iter+1) * time.Second)
		budgetBatch := make([]budgetDumpRow, rows)
		rateLimitBatch := make([]rateLimitDumpRow, rows)
		boundaryBatch := make([]rateLimitBoundaryRow, rows)
		for i, id := range ids {
			budgetBatch[i] = budgetDumpRow{ID: id, CurrentUsage: float64(iter + 2), LastReset: next}
			rateLimitBatch[i] = rateLimitDumpRow{ID: id, TokenCurrentUsage: int64(iter + 2), TokenLastReset: next, RequestCurrentUsage: 1, RequestLastReset: next}
			boundaryBatch[i] = rateLimitBoundaryRow{ID: id, Boundary: next.Add(time.Millisecond)}
		}
		errs := make(chan error, 5)
		start := make(chan struct{})
		run := func(fn func() error) {
			go func() {
				<-start
				errs <- fn()
			}()
		}
		run(func() error { return syncWrite("governance_budgets") })
		run(func() error { return syncWrite("governance_rate_limits") })
		run(func() error {
			return db.Transaction(func(tx *gorm.DB) error { return gs.writeBudgetBatch(ctx, tx, budgetBatch, "<=") })
		})
		run(func() error {
			return db.Transaction(func(tx *gorm.DB) error { return gs.dumpRateLimitBatch(ctx, tx, rateLimitBatch) })
		})
		run(func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return gs.resetRateLimitDimensionBatch(ctx, tx, "request_current_usage", "request_last_reset", boundaryBatch)
			})
		})
		close(start)
		for range 5 {
			err := <-errs
			require.False(t, err != nil && isDumpDeadlock(err), "iteration %d deadlocked: %v", iter, err)
			require.NoError(t, err, "iteration %d", iter)
		}
	}
}
