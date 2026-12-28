package governance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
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
// at a time after locking them all in id order. Rows are inserted in reverse id order, so the dump's hash join reaches them
// backwards; without the dump locking its batch in id order first, the two deadlock (40P01).
func TestDumpBatchesDoNotDeadlockWithStartupSyncOnPostgres(t *testing.T) {
	// Cancelled on failure, so a stuck transaction ends and cleanup can finish.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	db := openDumpGuardPostgres(t).WithContext(ctx)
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

	// The sync takes its first row lock (the lowest id), signals, and waits for release. The dumps start
	// only after both syncs hold that lock, and the syncs are released only once every dump is blocked on
	// a lock, so the two always overlap: a dump that locks out of id order holds rows the sync still needs
	// and deadlocks on every run, while one that locks in id order holds nothing yet and simply waits.
	syncWrite := func(table string, holding chan<- struct{}, release <-chan struct{}) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if _, err := configstore.LockRowsInIDOrder(ctx, tx, table, ids[:1], configstore.LockForUpdate, nil); err != nil {
				return err
			}
			holding <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if _, err := configstore.LockRowsInIDOrder(ctx, tx, table, ids, configstore.LockForUpdate, nil); err != nil {
				return err
			}
			for _, id := range ids {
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
		holding := make(chan struct{}, 2)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseSyncs := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseSyncs)
		for _, table := range []string{"governance_budgets", "governance_rate_limits"} {
			go func() { errs <- syncWrite(table, holding, release) }()
		}
		for range 2 {
			select {
			case <-holding:
			case err := <-errs:
				require.NoError(t, err, "iteration %d: a sync failed before taking its first lock", iter)
			case <-time.After(10 * time.Second):
				t.Fatalf("iteration %d: the syncs did not take their first lock", iter)
			}
		}

		pids := make(chan int, 3)
		dump := func(fn func(tx *gorm.DB) error) {
			go func() {
				errs <- db.Transaction(func(tx *gorm.DB) error {
					var pid int
					if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
						return err
					}
					pids <- pid
					return fn(tx)
				}, &sql.TxOptions{Isolation: sql.LevelReadCommitted}) // a dump that waited must not fail with 40001 under a stricter server default
			}()
		}
		dump(func(tx *gorm.DB) error { return gs.writeBudgetBatch(ctx, tx, budgetBatch, "<=") })
		dump(func(tx *gorm.DB) error { return gs.dumpRateLimitBatch(ctx, tx, rateLimitBatch) })
		dump(func(tx *gorm.DB) error {
			return gs.resetRateLimitDimensionBatch(ctx, tx, "request_current_usage", "request_last_reset", boundaryBatch)
		})
		dumpPIDs := make([]int, 0, 3)
		for range 3 {
			select {
			case pid := <-pids:
				dumpPIDs = append(dumpPIDs, pid)
			case err := <-errs:
				// A dump that ends here never waited on the sync's locks, whatever its result.
				t.Fatalf("iteration %d: a dump finished before the overlap check (result: %v)", iter, err)
			case <-time.After(10 * time.Second):
				t.Fatalf("iteration %d: the dumps did not start", iter)
			}
		}
		require.Eventually(t, func() bool {
			var waiting int64
			err := db.Raw("SELECT count(*) FROM pg_stat_activity WHERE pid IN ? AND wait_event_type = 'Lock'", dumpPIDs).Scan(&waiting).Error
			return err == nil && waiting == int64(len(dumpPIDs))
		}, 10*time.Second, 5*time.Millisecond, "iteration %d: the dumps never blocked on the syncs' locks", iter)
		releaseSyncs()

		for range 5 {
			var err error
			select {
			case err = <-errs:
			case <-time.After(30 * time.Second):
				t.Fatalf("iteration %d: the syncs and dumps did not finish", iter)
			}
			require.False(t, err != nil && isDumpDeadlock(err), "iteration %d deadlocked: %v", iter, err)
			require.NoError(t, err, "iteration %d", iter)
		}
	}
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

// TestDumpBatchesLeaveIdleRowsUntouchedOnPostgres: neither a dump batch's lock pass nor its UPDATE
// matches a row whose values are unchanged, so that row keeps its row version and is never locked, while
// a changed row in the same batch is still written.
func TestDumpBatchesLeaveIdleRowsUntouchedOnPostgres(t *testing.T) {
	ctx := context.Background()
	db := openDumpGuardPostgres(t)
	gs := &LocalGovernanceStore{logger: NewMockLogger()}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, id := range []string{"idle", "busy"} {
		rl := buildRateLimitWithUsage(id, 1_000_000, 5, 1_000, 1)
		rl.TokenLastReset, rl.RequestLastReset = now, now
		require.NoError(t, db.Create(rl).Error)
		b := buildBudgetWithUsage(id, 1000, 10, "24h")
		b.LastReset, b.CreatedAt, b.UpdatedAt = now, now, now
		require.NoError(t, db.Create(b).Error)
	}
	idleRL := rateLimitDumpRow{ID: "idle", TokenCurrentUsage: 5, TokenLastReset: now, RequestCurrentUsage: 1, RequestLastReset: now}
	busyRL := rateLimitDumpRow{ID: "busy", TokenCurrentUsage: 6, TokenLastReset: now, RequestCurrentUsage: 1, RequestLastReset: now}
	idleB := budgetDumpRow{ID: "idle", CurrentUsage: 10, LastReset: now}
	busyB := budgetDumpRow{ID: "busy", CurrentUsage: 11, LastReset: now}
	versions := map[string]string{}
	for _, table := range []string{"governance_rate_limits", "governance_budgets"} {
		versions[table] = rowVersion(t, db, table, "idle")
		require.Equal(t, "0", rowLocker(t, db, table, "idle"))
	}

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := gs.dumpRateLimitBatch(ctx, tx, []rateLimitDumpRow{idleRL, busyRL}); err != nil {
			return err
		}
		if err := gs.writeBudgetBatch(ctx, tx, []budgetDumpRow{idleB, busyB}, "<="); err != nil {
			return err
		}
		// The persisted boundary is not older than this one, so the reset changes nothing either.
		return gs.resetRateLimitDimensionBatch(ctx, tx, "request_current_usage", "request_last_reset",
			[]rateLimitBoundaryRow{{ID: "idle", Boundary: now}})
	}))

	for _, table := range []string{"governance_rate_limits", "governance_budgets"} {
		require.Equal(t, versions[table], rowVersion(t, db, table, "idle"), "%s: the idle row got a new row version", table)
		require.Equal(t, "0", rowLocker(t, db, table, "idle"), "%s: the dump locked a row it did not change", table)
	}
	var gotRL configstoreTables.TableRateLimit
	require.NoError(t, db.First(&gotRL, "id = ?", "busy").Error)
	require.Equal(t, int64(6), gotRL.TokenCurrentUsage)
	var gotB configstoreTables.TableBudget
	require.NoError(t, db.First(&gotB, "id = ?", "busy").Error)
	require.Equal(t, 11.0, gotB.CurrentUsage)
}

// TestDumpBatchWritesRowChangedAfterItsLockOnPostgres: a row that matched nothing when the batch took
// its locks, but that another writer changed before the batch UPDATE, is still written by that UPDATE,
// so the final dump at shutdown cannot leave stale usage behind.
func TestDumpBatchWritesRowChangedAfterItsLockOnPostgres(t *testing.T) {
	ctx := context.Background()
	db := openDumpGuardPostgres(t)
	gs := &LocalGovernanceStore{logger: NewMockLogger()}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rl := buildRateLimitWithUsage("late-rl", 1_000_000, 5, 1_000, 1)
	rl.TokenLastReset, rl.RequestLastReset = now, now
	require.NoError(t, db.Create(rl).Error)
	b := buildBudgetWithUsage("late-b", 1000, 10, "24h")
	b.LastReset, b.CreatedAt, b.UpdatedAt = now, now, now
	require.NoError(t, db.Create(b).Error)

	// Right after the lock pass, which sees the rows unchanged and locks nothing, another connection
	// commits new usage that the batch UPDATE must overwrite.
	var otherWrites []string
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:late_writer", func(tx *gorm.DB) {
		if !strings.Contains(tx.Statement.SQL.String(), "FOR NO KEY UPDATE") {
			return
		}
		table := "governance_budgets"
		update := "UPDATE governance_budgets SET current_usage = 3 WHERE id = 'late-b'"
		if strings.Contains(tx.Statement.SQL.String(), "governance_rate_limits") {
			table = "governance_rate_limits"
			update = "UPDATE governance_rate_limits SET token_current_usage = 3 WHERE id = 'late-rl'"
		}
		if err := db.Exec(update).Error; err != nil {
			tx.AddError(err)
			return
		}
		otherWrites = append(otherWrites, table)
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove("test:late_writer") })

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := gs.dumpRateLimitBatch(ctx, tx, []rateLimitDumpRow{{ID: "late-rl", TokenCurrentUsage: 5, TokenLastReset: now, RequestCurrentUsage: 1, RequestLastReset: now}}); err != nil {
			return err
		}
		return gs.writeBudgetBatch(ctx, tx, []budgetDumpRow{{ID: "late-b", CurrentUsage: 10, LastReset: now}}, "<=")
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})) // the late commit must be visible, whatever the server default
	require.ElementsMatch(t, []string{"governance_rate_limits", "governance_budgets"}, otherWrites, "the other writer did not run after each lock pass")

	var gotRL configstoreTables.TableRateLimit
	require.NoError(t, db.First(&gotRL, "id = ?", "late-rl").Error)
	require.Equal(t, int64(5), gotRL.TokenCurrentUsage, "the batch skipped a rate limit that changed after its lock pass")
	var gotB configstoreTables.TableBudget
	require.NoError(t, db.First(&gotB, "id = ?", "late-b").Error)
	require.Equal(t, 10.0, gotB.CurrentUsage, "the batch skipped a budget that changed after its lock pass")
}

// TestDumpBatchLockLeavesForeignKeyChecksUnblockedOnPostgres: while a dump batch holds its row locks, a
// write that references the rows by foreign key (FOR KEY SHARE) goes through. FOR UPDATE would block it,
// stalling an API write behind the dump's transaction.
func TestDumpBatchLockLeavesForeignKeyChecksUnblockedOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	db := openDumpGuardPostgres(t).WithContext(ctx)
	gs := &LocalGovernanceStore{logger: NewMockLogger()}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rl := buildRateLimitWithUsage("fk-rl", 1_000_000, 5, 1_000, 1)
	rl.TokenLastReset, rl.RequestLastReset = now, now
	require.NoError(t, db.Create(rl).Error)
	b := buildBudgetWithUsage("fk-b", 1000, 10, "24h")
	b.LastReset, b.CreatedAt, b.UpdatedAt = now, now, now
	require.NoError(t, db.Create(b).Error)
	require.NoError(t, db.Exec("CREATE TABLE fk_probe (rate_limit_id varchar(255) REFERENCES governance_rate_limits(id))").Error)

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- db.Transaction(func(tx *gorm.DB) error {
			if err := gs.dumpRateLimitBatch(ctx, tx, []rateLimitDumpRow{{ID: "fk-rl", TokenCurrentUsage: 9, TokenLastReset: now, RequestCurrentUsage: 1, RequestLastReset: now}}); err != nil {
				return err
			}
			if err := gs.writeBudgetBatch(ctx, tx, []budgetDumpRow{{ID: "fk-b", CurrentUsage: 12, LastReset: now}}, "<="); err != nil {
				return err
			}
			close(locked)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	var releaseOnce sync.Once
	releaseTx := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseTx)
	select {
	case <-locked:
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("the dump transaction ended before it held its locks")
	case <-time.After(10 * time.Second):
		t.Fatal("the dump transaction did not take its locks")
	}

	probe := func(fn func(tx *gorm.DB) error) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL lock_timeout = '1s'").Error; err != nil {
				return err
			}
			return fn(tx)
		})
	}
	require.NoError(t, probe(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO fk_probe (rate_limit_id) VALUES (?)", "fk-rl").Error
	}), "an FK insert referencing the rate limit waited on the dump")
	require.NoError(t, probe(func(tx *gorm.DB) error {
		var ids []string
		return tx.Raw("SELECT id FROM governance_budgets WHERE id = ? FOR KEY SHARE", "fk-b").Scan(&ids).Error
	}), "a FOR KEY SHARE read of the budget waited on the dump")
	releaseTx()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the dump transaction did not finish")
	}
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
