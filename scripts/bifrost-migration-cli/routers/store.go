package routers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	// A SQLite driver that needs no cgo, registered as "sqlite": release builds set CGO_ENABLED=0.
	_ "modernc.org/sqlite"
)

// storeSource says where a config store is and how to open it.
type storeSource struct {
	label    string                      // for the report; never holds a password
	sqlite   string                      // a SQLite file, or
	postgres string                      // a Postgres DSN or URL
	pgConfig *configstore.PostgresConfig // config.json's settings for it, when it came from there
}

// findStore finds the config store to read, and reports false when the file is converted alone:
// with --file-only, or for a config.json whose gateway runs without a config store.
func findStore(opts Options, decl *declared, input string) (storeSource, bool, error) {
	if opts.FileOnly {
		return storeSource{}, false, nil
	}
	if opts.ConfigDB != "" {
		source, err := storeFromFlag(opts.ConfigDB)
		return source, err == nil, err
	}
	if opts.ValuesPath != "" {
		return storeSource{}, false, errors.New("a Helm release keeps its routing rules in its config store, inside the cluster: pass --config-db with a copy of its SQLite store or a postgres:// URL to its database (kubectl port-forward), or --file-only when its store keeps nothing between restarts. " +
			"Copy the SQLite store with its write-ahead log in one go, since recent changes can still be in the log: " +
			"kubectl exec <pod> -- tar -C /app/data -cf - config.db config.db-wal config.db-shm | tar -xf - (a file the pod does not have is skipped), then pass --config-db ./config.db")
	}
	if decl.storeDisabled {
		return storeSource{}, false, nil
	}
	dir := filepath.Dir(input)
	if decl.store == nil {
		path := filepath.Join(dir, "config.db")
		if _, err := os.Stat(path); err != nil {
			return storeSource{}, false, fmt.Errorf("%s has no config_store section, so the gateway keeps its config store in config.db next to it, and %s cannot be read (%v): pass --config-db with the database the gateway uses, or --file-only when it keeps nothing between restarts", input, path, err)
		}
		return storeSource{label: "sqlite " + path, sqlite: path}, true, nil
	}
	switch cfg := decl.store.Config.(type) {
	case *configstore.SQLiteConfig:
		for _, path := range []string{cfg.Path, filepath.Join(dir, cfg.Path)} {
			if filepath.IsAbs(cfg.Path) && path != cfg.Path {
				continue
			}
			if _, err := os.Stat(path); err == nil {
				return storeSource{label: "sqlite " + path, sqlite: path}, true, nil
			}
		}
		return storeSource{}, false, fmt.Errorf("config_store names the SQLite file %s, which cannot be found from here or next to %s: pass --config-db with its path, or --file-only when the store keeps nothing between restarts", cfg.Path, input)
	case *configstore.PostgresConfig:
		label := fmt.Sprintf("postgres %s:%s/%s", cfg.Host.GetValue(), cfg.Port.GetValue(), cfg.DBName.GetValue())
		return storeSource{label: label, postgres: postgresconn.BuildDSN(cfg), pgConfig: cfg}, true, nil
	default:
		return storeSource{}, false, fmt.Errorf("config_store has type %q, which this tool cannot read: pass --config-db", decl.store.Type)
	}
}

// postgresKeywordDSN matches a key=value Postgres connection string, whichever keys it sets.
var postgresKeywordDSN = regexp.MustCompile(`(^|\s)[a-z_]+\s*=`)

// storeFromFlag reads --config-db: a postgres:// URL, a key=value Postgres connection string, or a
// SQLite file. The value can hold a password, so an error never repeats it.
func storeFromFlag(value string) (storeSource, error) {
	if strings.HasPrefix(value, "postgres://") || strings.HasPrefix(value, "postgresql://") {
		label := "postgres"
		if u, err := url.Parse(value); err == nil {
			label = "postgres " + u.Host + u.Path
		}
		return storeSource{label: label, postgres: value}, nil
	}
	if postgresKeywordDSN.MatchString(value) {
		return storeSource{label: "postgres (from --config-db)", postgres: value}, nil
	}
	if info, err := os.Stat(value); err != nil || info.IsDir() {
		return storeSource{}, errors.New("--config-db names no SQLite file that can be read here, and is not a postgres:// URL or a key=value connection string")
	}
	return storeSource{label: "sqlite " + value, sqlite: value}, nil
}

// errReadOnly ends the transaction the store is read in, so it rolls back.
var errReadOnly = errors.New("read-only")

// readStore opens source, reads what the migration needs in one read-only transaction that is
// rolled back, and closes it.
func readStore(ctx context.Context, source storeSource) (*stored, error) {
	silent := gormlogger.Default.LogMode(gormlogger.Silent)
	var db *gorm.DB
	var err error
	switch {
	case source.sqlite != "":
		db, err = gorm.Open(sqlite.New(sqlite.Config{DriverName: "sqlite", DSN: readOnlySQLiteDSN(source.sqlite)}), &gorm.Config{Logger: silent})
	case source.pgConfig != nil:
		db, err = postgresconn.Open(source.postgres, source.pgConfig, silent)
	default:
		db, err = gorm.Open(postgres.Open(source.postgres), &gorm.Config{Logger: silent})
	}
	if err != nil {
		return nil, fmt.Errorf("open the config store (%s): %w", source.label, err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	var st *stored
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if source.sqlite == "" {
			// One snapshot for every read, so a gateway upgrading the store meanwhile is seen
			// either wholly or not at all.
			if err := tx.Exec("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY").Error; err != nil {
				return err
			}
		}
		var err error
		if st, err = readStored(ctx, tx); err != nil {
			return err
		}
		return errReadOnly
	})
	if err != nil && !errors.Is(err, errReadOnly) {
		return nil, fmt.Errorf("read the config store (%s): %w", source.label, err)
	}
	return st, nil
}

// readOnlySQLiteDSN opens path read-only: the file is opened with mode=ro and every statement on it
// is refused a write.
func readOnlySQLiteDSN(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	return u.String()
}

// readStored reads what the migration needs from a config store. Before
// routing_rules_to_model_routers has run, the routers are the ones it will make
// (configstore.PlanRoutingRulesMigration, the code the migration runs). After, they are the ones it
// made, as they are now.
func readStored(ctx context.Context, tx *gorm.DB) (*stored, error) {
	st := &stored{}
	pending, err := migrator.PendingIDs(ctx, tx, nil, []string{configstore.RoutingRulesMigrationName})
	if err != nil {
		return nil, fmt.Errorf("read the migrations the store has run: %w", err)
	}
	st.migrated = len(pending) == 0
	logger := bifrost.NewDefaultLogger(schemas.LogLevelWarn)
	if !st.migrated {
		migration, err := configstore.PlanRoutingRulesMigration(ctx, tx, logger, configstore.RoutingRulesMigrationName)
		if err != nil {
			return nil, fmt.Errorf("plan the routers the upgrade makes: %w (upgrading the gateway first and running this again reads the routers it made instead)", err)
		}
		if migration != nil {
			st.rules, st.routers, st.leftOut, st.notes = migration.Rules, migration.Routers, migration.LeftOut, migration.Notes
			st.moved = make(map[string]int, len(migration.Moved))
			for _, change := range migration.Moved {
				st.moved[change.RouterID] = change.Routing.Priority
			}
		}
		if st.all, err = readRouterRouting(tx); err != nil {
			return nil, err
		}
	} else {
		if tx.Migrator().HasTable(&tables.TableRoutingRule{}) {
			if err := tx.Preload("Targets").Order("id").Find(&st.rules).Error; err != nil {
				return nil, fmt.Errorf("read routing rules: %w", err)
			}
		}
		routers, unreadable, err := configstore.ReadModelRouters(ctx, tx, func(db *gorm.DB) *gorm.DB {
			return db.Where("meta IS NOT NULL").Order("id")
		})
		if err != nil {
			return nil, fmt.Errorf("read model routers: %w", err)
		}
		for id, err := range unreadable {
			st.lines = append(st.lines, fmt.Sprintf("WARN router %q cannot be read by this version and is left out: %v", id, err))
		}
		for _, router := range routers {
			if router.Meta != nil && len(router.Meta.RoutingRuleIDs) > 0 {
				st.routers = append(st.routers, router)
			}
		}
		if st.all, err = readRouterRouting(tx); err != nil {
			return nil, err
		}
	}
	sortRouters(st.routers)
	// A key named by provider_key_name is written with its name. A store from a release whose key
	// table lacks one of these columns has no names to give, and its routers keep the key ids.
	if mg := tx.Migrator(); mg.HasTable(&tables.TableKey{}) && mg.HasColumn(&tables.TableKey{}, "provider") && mg.HasColumn(&tables.TableKey{}, "name") && mg.HasColumn(&tables.TableKey{}, "key_id") {
		if err := tx.Table(tables.TableKey{}.TableName()).Select("provider", "name", "key_id").Scan(&st.keys).Error; err != nil {
			return nil, fmt.Errorf("read provider keys: %w", err)
		}
	}
	return st, nil
}

// readRouterRouting reads every router's id and routing, and nothing else, so a store a release
// before this one wrote, which lacks columns added since, is read too.
func readRouterRouting(tx *gorm.DB) ([]configstore.ModelRouter, error) {
	if !tx.Migrator().HasTable(&tables.TableModelRouter{}) {
		return nil, nil
	}
	var rows []struct {
		ID       string
		Enabled  bool
		Scope    string
		ScopeID  *string
		Priority int
	}
	if err := tx.Table(tables.TableModelRouter{}.TableName()).Select("id", "enabled", "scope", "scope_id", "priority").Order("id").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read model routers: %w", err)
	}
	routers := make([]configstore.ModelRouter, 0, len(rows))
	for _, row := range rows {
		routers = append(routers, configstore.ModelRouter{ID: row.ID, Routing: &configstore.ModelRouterRouting{Enabled: row.Enabled, Scope: row.Scope, ScopeID: row.ScopeID, Priority: row.Priority}})
	}
	return routers, nil
}
