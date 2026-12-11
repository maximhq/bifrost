package logstore

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/storehooks"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// SQLiteConfig represents the configuration for a SQLite database.
type SQLiteConfig struct {
	Path string `json:"path"`
}

// sqliteBusyTimeoutMs is how long a connection waits for a lock before failing.
const sqliteBusyTimeoutMs = 60000

// sqliteJournalSizeLimit is the size logs.db-wal is cut back to after a checkpoint resets it.
const sqliteJournalSizeLimit = 64 << 20

// sqliteDSN is the connection string every pooled connection opens with.
// Anything set here runs on each new connection, so it must be cheap and must
// not need a write lock; one-time database settings belong in
// initSQLiteAutoVacuum instead. go-sqlite3 ignores DSN keys it does not know,
// so a pragma it has no key for goes in sqliteConnectHook.
func sqliteDSN(path string, busyTimeoutMs int) string {
	return fmt.Sprintf("%s?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=10000&_busy_timeout=%d&_wal_autocheckpoint=1000&_foreign_keys=1", path, busyTimeoutMs)
}

// initSQLiteAutoVacuum makes sure logs.db runs with auto_vacuum=INCREMENTAL so
// freed pages can go back to the OS through ReclaimSpace. It runs once, on a
// dedicated connection, before migrations. An empty file only needs the pragma.
// An existing file in the default NONE mode is converted with a one-off VACUUM,
// which rewrites the file and needs free disk space about the size of the
// database; if that fails the file keeps its mode and the next start retries. A
// file already in FULL or INCREMENTAL mode is left alone. Cancelling ctx stops
// the VACUUM and returns the context error.
func initSQLiteAutoVacuum(ctx context.Context, path string, logger schemas.Logger) error {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return err
	}
	db = db.WithContext(ctx)
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)

	var pages int64
	if err := db.Raw("PRAGMA page_count").Scan(&pages).Error; err != nil {
		return err
	}
	if pages == 0 {
		// The pragma alone writes the header of the empty file, so the mode is
		// stored without creating anything that an interrupted start could
		// leave behind.
		return db.Exec("PRAGMA auto_vacuum = INCREMENTAL").Error
	}
	var mode int
	if err := db.Raw("PRAGMA auto_vacuum").Scan(&mode).Error; err != nil {
		return err
	}
	if mode != 0 {
		return nil
	}
	logger.Info("migrating logs.db to auto_vacuum=incremental with a one-off VACUUM (%d pages); this can take a while on a large database and needs free disk space about its size", pages)
	start := time.Now()
	if err := db.Exec("PRAGMA auto_vacuum = INCREMENTAL").Error; err != nil {
		return err
	}
	if err := db.Exec("VACUUM").Error; err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		logger.Warn("logs.db auto_vacuum migration failed, will retry on next start: %v", err)
		return nil
	}
	logger.Info("logs.db auto_vacuum migration finished in %s", time.Since(start).Round(time.Millisecond))
	return nil
}

// newSqliteLogStore creates a new SQLite log store.
func newSqliteLogStore(ctx context.Context, config *SQLiteConfig, logger schemas.Logger) (*RDBLogStore, error) {
	// The driver reads everything after a "?" in the path as connection options, so a path
	// containing one would open a different file from the one named here.
	if strings.Contains(config.Path, "?") {
		return nil, fmt.Errorf("sqlite path %q must not contain \"?\"", config.Path)
	}
	// A path written as a SQLite URI ("file:name.db") is two different files: the one created
	// below would be literally "file:name.db", while the driver opens "name.db" and creates it
	// with its own default mode. The database must be the file made owner-only here.
	if len(config.Path) >= 5 && strings.EqualFold(config.Path[:5], "file:") {
		return nil, fmt.Errorf("sqlite path %q must be a plain filesystem path, not a file: URI", config.Path)
	}
	if _, err := os.Stat(config.Path); os.IsNotExist(err) {
		// Create the DB file readable and writable by the process owner only: it
		// holds credentials and request data. SQLite gives its -wal and -shm files
		// the mode of the database file. An existing file keeps its mode.
		f, err := os.OpenFile(config.Path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		_ = f.Close()
	}
	if err := initSQLiteAutoVacuum(ctx, config.Path, logger); err != nil {
		return nil, fmt.Errorf("failed to initialise sqlite auto_vacuum: %w", err)
	}
	dsn := sqliteDSN(config.Path, sqliteBusyTimeoutMs)
	logger.Debug("opening DB with dsn: %s", dsn)
	db, err := gorm.Open(openSQLitePool(dsn), &gorm.Config{
		Logger: newGormLogger(logger),
	})

	if err != nil {
		return nil, err
	}
	logger.Debug("db opened for logstore")
	storehooks.PoolOpened(storehooks.RoleLogs, db)

	s := &RDBLogStore{db: db, logger: logger}
	// Run migrations
	if err := triggerMigrations(ctx, db, logger); err != nil {
		return nil, err
	}

	return s, nil
}
