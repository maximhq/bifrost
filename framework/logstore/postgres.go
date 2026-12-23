package logstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"github.com/maximhq/bifrost/framework/storehooks"

	"gorm.io/gorm"
)

type PostgresConfig struct {
	postgresconn.Config
	// MatViewRefreshInterval controls how often the materialized views backing
	// /api/logs/stats and the dashboard histograms are refreshed. Accepts any
	// Go duration string ("30s", "5m", "1h"). Empty / unset uses the default
	// (defaultMatViewRefreshInterval). Raise this when refresh CPU cost is
	// material on the database instance — the matview path already has
	// activity-gated short-circuiting (see matViewRefreshGate), so the longer
	// interval mostly affects how quickly idle clusters notice the rolling
	// 30-day filter window has aged. Set "off" (or any non-positive duration)
	// to disable materialized-view maintenance entirely: views are neither
	// created nor refreshed and dashboard queries use the raw tables.
	MatViewRefreshInterval string `json:"matview_refresh_interval,omitempty"`

	// MatViewRefreshTimeout bounds a single refresh pass. A refresh holds a pooled
	// connection and a session-scoped advisory lock across every view; if it never
	// finishes, every replica's pg_try_advisory_lock fails from then on and the
	// views go permanently stale while still being served. Empty / unset derives a
	// budget from MatViewRefreshInterval.
	MatViewRefreshTimeout string `json:"matview_refresh_timeout,omitempty"`

	// MigrationMatViewCancelAfter is how long schema migrations wait for an
	// in-flight materialized-view refresh pass (from any replica, of any version)
	// before cancelling its REFRESH statements. Migrations pause refreshes for
	// their whole run; a long pass on a large logs table otherwise blocks their
	// CREATE INDEX CONCURRENTLY and ALTER TABLE logs statements. Accepts a Go
	// duration string; empty uses 60s; "off" never cancels and only waits.
	MigrationMatViewCancelAfter string `json:"migration_matview_cancel_after,omitempty"`

	// MatViewRefreshTempFileLimit caps the temp files one materialized-view
	// statement may write (Postgres temp_file_limit, for example "20GB"). A
	// refresh over a very large logs table can spill tens of GB, and a full disk
	// fails every query on the server. The statement that hits the cap fails and
	// the view keeps its previous contents. Empty leaves the server setting
	// alone. The database role needs superuser or
	// GRANT SET ON PARAMETER temp_file_limit; without it the cap is skipped with
	// a warning.
	MatViewRefreshTempFileLimit string `json:"matview_refresh_temp_file_limit,omitempty"`
}

// toPostgresConnConfig returns the shared connection config embedded in config,
// including the runtime session timeouts, or nil when config is nil.
func toPostgresConnConfig(config *PostgresConfig) *postgresconn.Config {
	if config == nil {
		return nil
	}
	return &config.Config
}

// defaultMatViewRefreshInterval is used when MatViewRefreshInterval is unset
// or unparseable.
const defaultMatViewRefreshInterval = time.Minute

// minMatViewRefreshInterval is a floor to prevent pathological configs that
// would refresh more often than the refresh itself takes — anything below
// this is clamped up. The activity-gate skip would mostly absorb the damage,
// but the floor stops misconfig from becoming a foot-gun.
const minMatViewRefreshInterval = 5 * time.Second

// matview refresh timeout bounds. A tick that outlives its budget is cancelled so
// the pooled connection and the session advisory lock are released; the next tick
// retries from scratch.
const (
	minMatViewRefreshTimeout = 30 * time.Second
	// maxMatViewRefreshTimeout leaves room for a full refresh over a large logs
	// table, which rescans the whole table and can legitimately take longer than
	// half an hour. A pass that cannot finish inside its budget never refreshes
	// the views at all, so a cap below the real refresh time freezes dashboards.
	maxMatViewRefreshTimeout = 4 * time.Hour
	// matViewRefreshTimeoutFloor is the lower bound used when deriving a default
	// from the refresh interval.
	matViewRefreshTimeoutFloor = 5 * time.Minute
	// matViewRefreshTimeoutIntervalFactor scales the interval into a default budget;
	// a refresh is expected to finish well inside a few ticks.
	matViewRefreshTimeoutIntervalFactor = 5
)

// resolveMatViewRefreshTimeout parses the configured per-tick refresh timeout.
// When unset it derives a budget from the refresh interval rather than picking a
// fixed number, so a deliberately slow refresh cadence gets a proportionate one.
func resolveMatViewRefreshTimeout(raw string, interval time.Duration, logger schemas.Logger) time.Duration {
	derived := func() time.Duration {
		d := interval * matViewRefreshTimeoutIntervalFactor
		if d < matViewRefreshTimeoutFloor {
			d = matViewRefreshTimeoutFloor
		}
		if d > maxMatViewRefreshTimeout {
			d = maxMatViewRefreshTimeout
		}
		return d
	}

	if raw == "" {
		return derived()
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		fallback := derived()
		logger.Warn(fmt.Sprintf("logstore: invalid matview_refresh_timeout %q (%s); using %s", raw, err, fallback))
		return fallback
	}
	if d < minMatViewRefreshTimeout {
		logger.Warn(fmt.Sprintf("logstore: matview_refresh_timeout %s is below floor %s; clamping to %s", d, minMatViewRefreshTimeout, minMatViewRefreshTimeout))
		return minMatViewRefreshTimeout
	}
	if d > maxMatViewRefreshTimeout {
		logger.Warn(fmt.Sprintf("logstore: matview_refresh_timeout %s is above cap %s; clamping to %s", d, maxMatViewRefreshTimeout, maxMatViewRefreshTimeout))
		return maxMatViewRefreshTimeout
	}
	logger.Info(fmt.Sprintf("logstore: matview refresh timeout set to %s", d))
	return d
}

// resolveMatViewTempFileLimit validates the configured temp_file_limit for
// matview sessions. An invalid value logs a warning and returns "" (no cap), so
// a typo cannot make every refresh fail.
func resolveMatViewTempFileLimit(raw string, logger schemas.Logger) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !postgresconn.ValidTempFileLimit(raw) {
		logger.Warn(fmt.Sprintf("logstore: invalid matview_refresh_temp_file_limit %q (want -1 or a size up to 2047GB, such as \"10GB\"); leaving temp_file_limit unchanged", raw))
		return ""
	}
	logger.Info(fmt.Sprintf("logstore: matview temp_file_limit set to %s", raw))
	return raw
}

// resolveMatViewRefreshInterval parses the configured duration string with
// fallback + clamp. Logs a warning on a bad string so misconfig is noticed.
// Returns 0 when maintenance is disabled ("off" or a non-positive duration).
func resolveMatViewRefreshInterval(raw string, logger schemas.Logger) time.Duration {
	if raw == "" {
		return defaultMatViewRefreshInterval
	}
	if raw == "off" {
		logger.Info("logstore: matview maintenance disabled via config")
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		logger.Warn(fmt.Sprintf("logstore: invalid matview_refresh_interval %q (%s); using default %s", raw, err, defaultMatViewRefreshInterval))
		return defaultMatViewRefreshInterval
	}
	if d <= 0 {
		logger.Info("logstore: matview maintenance disabled via config")
		return 0
	}
	if d < minMatViewRefreshInterval {
		logger.Warn(fmt.Sprintf("logstore: matview_refresh_interval %s is below floor %s; clamping to %s", d, minMatViewRefreshInterval, minMatViewRefreshInterval))
		return minMatViewRefreshInterval
	}
	logger.Info(fmt.Sprintf("logstore: matview refresh interval set to %s", d))
	return d
}

// newPostgresLogStore creates a new Postgres log store.
//
// Uses a two-pool lifecycle to avoid SQLSTATE 0A000 ("cached plan must not
// change result type"): a throwaway pool runs the version check and schema
// migrations and is closed immediately, then a fresh runtime pool is opened
// for query traffic and the async index / matview builders. The runtime
// pool's connections never see pre-migration schema, so their cached
// prepared-plans stay valid for the life of the process.
func newPostgresLogStore(ctx context.Context, config *PostgresConfig, logger schemas.Logger) (LogStore, error) {
	pgConfig := toPostgresConnConfig(config)
	if err := postgresconn.Validate(pgConfig, true); err != nil {
		return nil, err
	}
	dsn := postgresconn.WithApplicationName(postgresconn.BuildDSN(pgConfig), string(storehooks.RoleLogs))

	// Migration-only DSN. Forces pgx into simple-query protocol on the throwaway
	// migration pool so no statement plan is ever cached server-side; that makes
	// SQLSTATE 0A000 ("cached plan must not change result type") structurally
	// impossible when a migration mixes DDL with subsequent SELECTs against the
	// same table. Runtime pool keeps the default cache-statement mode.
	migrationDSN := postgresconn.MigrationDSN(dsn)

	openPool := func(connDSN string) (*gorm.DB, error) {
		return postgresconn.Open(ctx, connDSN, pgConfig, newGormLogger(logger))
	}

	// closePoolStrict returns the close error so callers can abort startup
	// when the throwaway migration pool doesn't tear down cleanly — a half-
	// closed pool weakens the guarantee that no cached plans survive DDL.
	closePool := func(db *gorm.DB) error {
		if db == nil {
			return nil
		}
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}

	logger.Debug("logstore: postgres target host=%s port=%s db=%s sslmode=%s",
		config.Host.GetValue(), config.Port.GetValue(), config.DBName.GetValue(), config.SSLMode.GetValue())

	// Throwaway pool for the version gate and schema migrations. Closing it
	// before the runtime pool opens guarantees no cached plan survives DDL.
	logger.Info("logstore: opening migration connection pool (if this step hangs, the database host/port is likely unreachable)")
	mDb, err := openPool(migrationDSN)
	if err != nil {
		logger.Error("logstore: failed to open migration connection pool: %v", err)
		return nil, err
	}
	// Pin the throwaway pool small: migrations are serial DDL, and an untuned pool
	// inherits database/sql's unlimited MaxOpenConns.
	if err := postgresconn.ApplyMigrationPoolTuning(mDb); err != nil {
		logger.Error("logstore: failed to tune migration connection pool: %v", err)
		_ = closePool(mDb)
		return nil, err
	}

	// Postgres version gate: refuse to start below 16 (matviews, partitioning,
	// and some JSON operators we rely on depend on 16+).
	logger.Info("logstore: checking postgres server version (requires 16+)")
	var pgVersionNum int
	if err := mDb.Raw("SELECT current_setting('server_version_num')::int").Scan(&pgVersionNum).Error; err != nil {
		logger.Error("logstore: failed to read postgres server version: %v", err)
		_ = closePool(mDb)
		return nil, err
	}
	if pgVersionNum < 160000 {
		logger.Error("logstore: postgres server_version_num=%d is below the required minimum of 160000 (Postgres 16)", pgVersionNum)
		_ = closePool(mDb)
		return nil, fmt.Errorf("postgres version is lower than 16, please upgrade to 16 or higher")
	}
	logger.Info("logstore: postgres server_version_num=%d; running schema migrations (may block on a cross-node advisory lock if another pod is migrating)", pgVersionNum)

	pauseOpts := MatViewPauseOptions{CancelAfter: resolveMigrationMatViewCancelAfter(config.MigrationMatViewCancelAfter, logger)}
	retry := postgresconn.MigrationLockRetryOptions(&config.Config, logger)
	if err := triggerMigrationsWithOptions(ctx, mDb, logger, pauseOpts, retry); err != nil {
		logger.Error("logstore: schema migrations failed: %v", err)
		_ = closePool(mDb)
		return nil, err
	}
	logger.Info("logstore: schema migrations complete; closing migration pool")
	if err := closePool(mDb); err != nil {
		return nil, fmt.Errorf("close migration db connection: %w", err)
	}

	// Runtime pool. Opens against post-migration schema.
	logger.Info("logstore: opening runtime connection pool")
	db, err := openPool(dsn)
	if err != nil {
		logger.Error("logstore: failed to open runtime connection pool: %v", err)
		return nil, err
	}

	if err := postgresconn.ApplyPoolTuning(db, pgConfig, logger); err != nil {
		closePool(db)
		return nil, err
	}
	logger.Info("logstore: runtime connection pool ready")
	registerPGTextSafetyCallbacks(db)
	storehooks.PoolOpened(storehooks.RoleLogs, db)
	refreshInterval := resolveMatViewRefreshInterval(config.MatViewRefreshInterval, logger)
	d := &RDBLogStore{db: db, logger: logger, matViewMaintenanceDisabled: refreshInterval <= 0}
	// Set before the store is shared: refreshMatViewsOnce reads it from other goroutines without a lock.
	if refreshInterval > 0 {
		d.matViewRefreshTimeout = resolveMatViewRefreshTimeout(config.MatViewRefreshTimeout, refreshInterval, logger)
	}
	d.maintenanceCtx, d.maintenanceCancel = context.WithCancel(context.Background())
	d.matViewLimits = matViewSessionLimits{
		tempFileLimit:     resolveMatViewTempFileLimit(config.MatViewRefreshTempFileLimit, logger),
		logger:            logger,
		deniedWarned:      &d.matViewTempLimitWarned,
		clientCheckWarned: &d.matViewClientCheckWarned,
	}

	// Run all index builds sequentially in a single goroutine to prevent
	// deadlocks from concurrent CREATE INDEX CONCURRENTLY on the same table.
	// Each function is idempotent and acquires its own advisory lock for
	// cross-node serialization. Running in a goroutine avoids blocking pod startup.
	go buildBackgroundIndexes(context.Background(), db, logger)

	// Create materialized views and start periodic refresh for dashboard queries.
	// Everything here runs on the store's maintenance context, so Close cancels
	// an in-flight create or refresh instead of leaving it running on the server.
	maintenanceCtx := d.maintenanceCtx
	d.goMaintenance(func() {
		if db.Dialector.Name() != "postgres" || refreshInterval <= 0 {
			return
		}
		if err := ensureMatViewsLimited(maintenanceCtx, db, d.matViewLimits); err != nil {
			logger.Warn(fmt.Sprintf("logstore: matview creation failed: %s (dashboard queries will use raw tables)", err))
			return
		}
		refreshTimeout := d.matViewRefreshTimeout

		// The initial refresh gets the same budget as a periodic tick; on a large
		// logs table it can be slow, and it must not hold the advisory lock forever.
		initialCtx, cancelInitial := context.WithTimeout(maintenanceCtx, refreshTimeout)
		// Spaced like a periodic tick: during a rolling restart every new process
		// runs this, and a view another replica refreshed moments ago is skipped.
		err := refreshMatViewsLimited(initialCtx, db, refreshInterval, d.matViewLimits)
		cancelInitial()
		if err != nil {
			logger.Warn(fmt.Sprintf("logstore: initial matview refresh failed: %s", err))
		} else {
			logger.Info("logstore: materialized views are ready")
			// Signal that matviews are ready for query use. Until this point,
			// canUseMatView() returns false so all queries use raw tables.
			d.matViewsReady.Store(true)
		}
		if maintenanceCtx.Err() != nil {
			return // Close ran during startup maintenance
		}
		stop := startMatViewRefresher(maintenanceCtx, db, refreshInterval, refreshTimeout, logger, &d.matViewsReady, d.matViewLimits)
		<-maintenanceCtx.Done()
		stop()
	})

	return d, nil
}

// buildBackgroundIndexes runs every post-startup index build and one-time data
// job sequentially on one dedicated connection, holding the cross-node index
// advisory lock. Sequential because concurrent CREATE INDEX CONCURRENTLY on the
// same table can deadlock; in a goroutine (see newPostgresLogStore) so pod
// startup does not wait. Each step is idempotent.
func buildBackgroundIndexes(ctx context.Context, db *gorm.DB, logger schemas.Logger) {
	if db.Dialector.Name() != "postgres" {
		return
	}
	// Acquire advisory lock to serialize GIN index builds across cluster nodes.
	lock, err := acquireIndexLock(ctx, db, logger)
	if err != nil {
		// Lock is taken by another node, so we will skip the index build
		return
	}
	defer lock.release(ctx)

	// The runtime pool carries a short statement_timeout to protect interactive
	// queries. Every job below runs on this dedicated connection and legitimately
	// takes longer (CREATE INDEX CONCURRENTLY on a large table, the one-time
	// backfills), so the timeout is lifted here and restored before the
	// connection goes back to the pool (the deferred restore runs before release).
	if restore, err := postgresconn.DisableStatementTimeout(ctx, lock.conn); err != nil {
		logger.Warn(fmt.Sprintf("logstore: could not lift statement_timeout for background index builds: %s", err))
	} else {
		defer func() {
			if err := postgresconn.RestoreStatementTimeoutOrDiscard(ctx, lock.conn, restore, matViewUnlockTimeout); err != nil {
				logger.Warn(fmt.Sprintf("logstore: %s (connection discarded)", err))
			}
		}()
	}

	if err := ensureMetadataGINIndex(ctx, lock.conn); err != nil {
		logger.Warn(fmt.Sprintf("logstore: metadata GIN index build failed: %s (queries will still work without the index)", err))
	} else {
		logger.Info("logstore: metadata GIN index is ready")
	}

	if err := ensureOwnerTimestampIndexes(ctx, lock.conn, logger); err != nil {
		logger.Warn(fmt.Sprintf("logstore: owner/timestamp index build failed: %s (owner-filtered lists will still work without the index)", err))
	} else {
		logger.Info("logstore: owner/timestamp indexes are ready")
	}

	if err := ensureMultiTeamBusinessUnitGINIndexes(ctx, lock.conn); err != nil {
		logger.Warn(fmt.Sprintf("logstore: team/business-unit GIN index build failed: %s (filtering will still work without the index)", err))
	} else {
		logger.Info("logstore: team/business-unit GIN indexes are ready")
	}

	if err := ensureDashboardEnhancements(ctx, lock.conn); err != nil {
		logger.Warn(fmt.Sprintf("logstore: dashboard enhancements failed: %s (dashboard will still work with partial data)", err))
	} else {
		logger.Info("logstore: dashboard enhancements completed")
	}

	if err := ensurePerformanceIndexes(ctx, lock.conn, logger); err != nil {
		logger.Warn(fmt.Sprintf("logstore: performance index build failed: %s (queries will still work without the indexes)", err))
	} else {
		logger.Info("logstore: performance indexes are ready")
	}
}
