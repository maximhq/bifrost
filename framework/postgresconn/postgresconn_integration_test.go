package postgresconn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// newPasswordCommandTestConfig builds a config whose password command appends a
// line to a counter file on each run. MaxIdleConns is forced to 0 by the callers so
// every query opens a fresh physical connection, which is when BeforeConnect fires.
func newPasswordCommandTestConfig(t *testing.T, cacheTTL string) (*Config, string) {
	t.Helper()

	password := getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_PASSWORD", "bifrost_password")
	dir := t.TempDir()
	counterPath := filepath.Join(dir, "password-command-count")
	scriptPath := filepath.Join(dir, "password-command.sh")
	script := fmt.Sprintf("#!/bin/sh\nprintf 'called\\n' >> %q\nprintf %%s %q\n", counterPath, password)
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o700))

	return &Config{
		Host:            schemas.NewSecretVar(getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_HOST", "localhost")),
		Port:            schemas.NewSecretVar(getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_PORT", "5432")),
		User:            schemas.NewSecretVar(getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_USER", "bifrost")),
		DBName:          schemas.NewSecretVar(getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_DB", "bifrost")),
		SSLMode:         schemas.NewSecretVar(getenvDefault("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST_SSLMODE", "disable")),
		PasswordCommand: &PasswordCommandConfig{Command: scriptPath, Timeout: "5s", CacheTTL: cacheTTL},
	}, counterPath
}

func passwordCommandRuns(t *testing.T, counterPath string) int {
	t.Helper()
	raw, err := os.ReadFile(counterPath)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "called")
}

// TestPasswordCommandOpensRealPostgresConnections verifies password_command auth
// works end to end against a real server, and that the resolved password is cached.
//
// This previously asserted the command ran at least once per new physical
// connection. That is the behaviour the cache deliberately removes: BeforeConnect
// fires for every physical connection, so under pool churn the old behaviour forked
// a subprocess per connection — expensive, and pure waste for the common case of a
// short-lived IAM token that stays valid for minutes.
func TestPasswordCommandOpensRealPostgresConnections(t *testing.T) {
	if os.Getenv("BIFROST_POSTGRES_PASSWORD_COMMAND_TEST") != "1" {
		t.Skip("set BIFROST_POSTGRES_PASSWORD_COMMAND_TEST=1 to run against local Postgres")
	}

	t.Run("password is cached across new physical connections", func(t *testing.T) {
		cfg, counterPath := newPasswordCommandTestConfig(t, "")

		require.NoError(t, Validate(cfg, true))
		db, err := Open(BuildDSN(cfg), cfg, gormlogger.Default)
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		defer sqlDB.Close()

		// No idle connections: every query below opens a fresh physical connection.
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(0)

		for range 4 {
			require.NoError(t, db.Exec("SELECT 1").Error)
			time.Sleep(10 * time.Millisecond)
		}

		require.Equal(t, 1, passwordCommandRuns(t, counterPath),
			"the password command should run once and be reused for the default TTL")
	})

	t.Run("expired cache resolves again", func(t *testing.T) {
		// A TTL shorter than the gap between queries forces a re-resolve, which is
		// what lets rotating credentials keep working.
		cfg, counterPath := newPasswordCommandTestConfig(t, "50ms")

		require.NoError(t, Validate(cfg, true))
		db, err := Open(BuildDSN(cfg), cfg, gormlogger.Default)
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		defer sqlDB.Close()

		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(0)

		require.NoError(t, db.Exec("SELECT 1").Error)
		time.Sleep(150 * time.Millisecond)
		require.NoError(t, db.Exec("SELECT 1").Error)

		require.GreaterOrEqual(t, passwordCommandRuns(t, counterPath), 2,
			"a cache entry past its TTL must be refreshed")
	})
}

func getenvDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// fakeVault serves vault references from a cached copy that lags its backend until refreshed.
type fakeVault struct {
	mu        sync.Mutex
	backend   map[string]string
	cached    map[string]string
	refreshes int
	down      bool
}

// installFakeVault wires a fakeVault holding secrets as the process-wide vault for the test.
func installFakeVault(t *testing.T, secrets map[string]string) *fakeVault {
	t.Helper()
	v := &fakeVault{backend: map[string]string{}, cached: map[string]string{}}
	v.rotate(secrets)
	v.sweep()
	prevResolve, prevRefresh := schemas.VaultResolveHook, schemas.VaultRefreshHook
	schemas.VaultResolveHook = func(_ context.Context, value *string) error {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.down {
			return errors.New("vault unreachable")
		}
		*value = v.cached[*value]
		return nil
	}
	schemas.VaultRefreshHook = func(context.Context, ...string) error {
		v.mu.Lock()
		v.refreshes++
		down := v.down
		v.mu.Unlock()
		if down {
			return errors.New("vault unreachable")
		}
		v.sweep()
		return nil
	}
	t.Cleanup(func() { schemas.VaultResolveHook, schemas.VaultRefreshHook = prevResolve, prevRefresh })
	return v
}

// rotate changes secrets in the backend only.
func (v *fakeVault) rotate(secrets map[string]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for ref, value := range secrets {
		v.backend[ref] = value
	}
}

// sweep copies the backend into the cache, as a background refresh does.
func (v *fakeVault) sweep() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for ref, value := range v.backend {
		v.cached[ref] = value
	}
}

// setDown makes every vault call fail, or work again.
func (v *fakeVault) setDown(down bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.down = down
}

// refreshCount returns how many times the backend was asked for fresh values.
func (v *fakeVault) refreshCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.refreshes
}

// TestVaultCredentialsRotateOnRealPostgres checks that a pool whose login comes from the vault
// follows a rotation without being reopened.
func TestVaultCredentialsRotateOnRealPostgres(t *testing.T) {
	const userRef, passwordRef = "vault.db#username", "vault.db#password"
	adminCfg := localPostgresConfig()
	admin := openLocalPostgres(t, BuildDSN(adminCfg), adminCfg)

	newRole := func(t *testing.T, password string) string {
		t.Helper()
		role := fmt.Sprintf("bf_rot_%d", time.Now().UnixNano())
		if err := admin.Exec(fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", role, password)).Error; err != nil {
			t.Skipf("cannot create a role: %v", err)
		}
		t.Cleanup(func() { _ = admin.Exec("DROP ROLE IF EXISTS " + role).Error })
		return role
	}
	setPassword := func(t *testing.T, role, password string) {
		t.Helper()
		require.NoError(t, admin.Exec(fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", role, password)).Error)
	}
	// open returns a one-connection pool; maxIdle 0 makes every query log in again.
	open := func(t *testing.T, maxIdle int) *gorm.DB {
		t.Helper()
		cfg := localPostgresConfig()
		cfg.User, cfg.Password = schemas.NewSecretVar(userRef), schemas.NewSecretVar(passwordRef)
		db, err := Open(BuildDSN(cfg), cfg, gormlogger.Discard)
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { _ = sqlDB.Close() })
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(maxIdle)
		require.NoError(t, db.Exec("SELECT 1").Error)
		return db
	}

	t.Run("a refused login fetches the new password", func(t *testing.T) {
		role := newRole(t, "one")
		vault := installFakeVault(t, map[string]string{userRef: role, passwordRef: "one"})
		db := open(t, 0)
		vault.rotate(map[string]string{passwordRef: "two"})
		setPassword(t, role, "two")
		require.NoError(t, db.Exec("SELECT 1").Error)
	})

	t.Run("the last working password is used while the server still wants it", func(t *testing.T) {
		role := newRole(t, "one")
		vault := installFakeVault(t, map[string]string{userRef: role, passwordRef: "one"})
		db := open(t, 0)
		vault.rotate(map[string]string{passwordRef: "two"})
		vault.sweep()
		for range 30 {
			require.NoError(t, db.Exec("SELECT 1").Error)
			time.Sleep(100 * time.Millisecond)
		}
		setPassword(t, role, "two")
		require.NoError(t, db.Exec("SELECT 1").Error)
	})

	t.Run("a pooled connection moves to the new user", func(t *testing.T) {
		first, second := newRole(t, "one"), newRole(t, "two")
		vault := installFakeVault(t, map[string]string{userRef: first, passwordRef: "one"})
		db := open(t, 1)
		vault.rotate(map[string]string{userRef: second, passwordRef: "two"})
		vault.sweep()
		require.Eventually(t, func() bool {
			var user string
			return db.Raw("SELECT current_user").Scan(&user).Error == nil && user == second
		}, 15*time.Second, 100*time.Millisecond)
	})

	t.Run("an unreachable vault leaves the pool working", func(t *testing.T) {
		role := newRole(t, "one")
		vault := installFakeVault(t, map[string]string{userRef: role, passwordRef: "one"})
		db := open(t, 0)
		vault.setDown(true)
		for range 30 {
			require.NoError(t, db.Exec("SELECT 1").Error)
			time.Sleep(100 * time.Millisecond)
		}
	})

	t.Run("a password nobody accepts is reported without hammering the vault", func(t *testing.T) {
		role := newRole(t, "one")
		vault := installFakeVault(t, map[string]string{userRef: role, passwordRef: "one"})
		db := open(t, 0)
		setPassword(t, role, "unknown")
		for range 20 {
			var pgErr *pgconn.PgError
			require.ErrorAs(t, db.Exec("SELECT 1").Error, &pgErr)
			require.Equal(t, "28P01", pgErr.Code)
		}
		require.Equal(t, 1, vault.refreshCount())
	})
}
