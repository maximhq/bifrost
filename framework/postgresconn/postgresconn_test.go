package postgresconn

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	gormlogger "gorm.io/gorm/logger"
)

func TestValidatePasswordCommandAllowsEmptyPassword(t *testing.T) {
	cfg := validConfig()
	cfg.Password = schemas.NewSecretVar("")
	cfg.PasswordCommand = &PasswordCommandConfig{Command: "printf", Args: []string{"secret"}}

	require.NoError(t, Validate(cfg, true))
}

func TestValidatePasswordAndPasswordCommandAreExclusive(t *testing.T) {
	cfg := validConfig()
	cfg.PasswordCommand = &PasswordCommandConfig{Command: "printf", Args: []string{"secret"}}

	require.ErrorContains(t, Validate(cfg, true), "mutually exclusive")
}

func TestValidateRequiresStaticPasswordWhenConfigured(t *testing.T) {
	cfg := validConfig()
	cfg.Password = schemas.NewSecretVar("")

	require.ErrorContains(t, Validate(cfg, true), "postgres password is required")
}

func TestValidateRejectsInvalidConnMaxLifetime(t *testing.T) {
	cfg := validConfig()
	cfg.ConnMaxLifetime = "sometimes"

	require.ErrorContains(t, Validate(cfg, true), "invalid postgres conn_max_lifetime")
}

func TestValidateRejectsNonPositiveConnMaxLifetime(t *testing.T) {
	cfg := validConfig()
	cfg.ConnMaxLifetime = "0s"

	require.ErrorContains(t, Validate(cfg, true), "postgres conn_max_lifetime must be positive")
}

func TestBuildDSNQuotesValuesForPasswordCommandParsing(t *testing.T) {
	cfg := validConfig()
	cfg.Host = schemas.NewSecretVar("127.0.0.1")
	cfg.User = schemas.NewSecretVar("service-account@example-project.iam")
	cfg.Password = schemas.NewSecretVar("")
	cfg.PasswordCommand = &PasswordCommandConfig{Command: "printf", Args: []string{"unused-iam-auth"}}

	pgxConfig, err := pgx.ParseConfig(BuildDSN(cfg))

	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", pgxConfig.Host)
	require.Equal(t, "service-account@example-project.iam", pgxConfig.User)
	require.Equal(t, "", pgxConfig.Password)
	require.Equal(t, "bifrost", pgxConfig.Database)
}

func TestBuildDSNQuotesSpecialCharacters(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*Config)
		validate func(*testing.T, *pgx.ConnConfig)
	}{
		{
			name: "single quote",
			mutate: func(cfg *Config) {
				cfg.User = schemas.NewSecretVar("service'account")
			},
			validate: func(t *testing.T, pgxConfig *pgx.ConnConfig) {
				require.Equal(t, "service'account", pgxConfig.User)
			},
		},
		{
			name: "backslash",
			mutate: func(cfg *Config) {
				cfg.Host = schemas.NewSecretVar(`C:\postgres\socket`)
			},
			validate: func(t *testing.T, pgxConfig *pgx.ConnConfig) {
				require.Equal(t, `C:\postgres\socket`, pgxConfig.Host)
			},
		},
		{
			name: "backslash and single quote",
			mutate: func(cfg *Config) {
				cfg.DBName = schemas.NewSecretVar(`bifrost\tenant's`)
			},
			validate: func(t *testing.T, pgxConfig *pgx.ConnConfig) {
				require.Equal(t, `bifrost\tenant's`, pgxConfig.Database)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(cfg)

			pgxConfig, err := pgx.ParseConfig(BuildDSN(cfg))

			require.NoError(t, err)
			tt.validate(t, pgxConfig)
		})
	}
}

// silentPostgres listens on a local port, accepts every connection and never
// replies, like a hung proxy or a half-dead instance. It returns a config
// pointing at it.
func silentPostgres(t *testing.T) *Config {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return &Config{
		Host:     schemas.NewSecretVar("127.0.0.1"),
		Port:     schemas.NewSecretVar(port),
		User:     schemas.NewSecretVar("bifrost"),
		Password: schemas.NewSecretVar("bifrost"),
		DBName:   schemas.NewSecretVar("bifrost"),
		SSLMode:  schemas.NewSecretVar("disable"),
	}
}

// openWithin runs Open and fails the test if it has not returned within limit.
func openWithin(t *testing.T, ctx context.Context, dsn string, cfg *Config, limit time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		db, err := Open(ctx, dsn, cfg, gormlogger.Discard)
		if db != nil {
			Close(db, nil)
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("Open did not return within %s against a server that never answers the handshake", limit)
		return nil
	}
}

// TestOpenHonorsContextWhenHandshakeStalls covers both Open paths: the runtime
// DSN goes through the pgx connector (session timeouts apply), the migration
// DSN through gorm's own DSN open. Both used to hang in gorm's automatic ping.
func TestOpenHonorsContextWhenHandshakeStalls(t *testing.T) {
	for name, dsnOf := range map[string]func(*Config) string{
		"runtime":   BuildDSN,
		"migration": func(c *Config) string { return MigrationDSN(BuildDSN(c)) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := silentPostgres(t)
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			err := openWithin(t, ctx, dsnOf(cfg), cfg, 3*time.Second)
			require.Error(t, err)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

// TestOpenTimesOutWithoutCallerDeadline checks the connect check has its own
// bound when the caller's ctx has none.
func TestOpenTimesOutWithoutCallerDeadline(t *testing.T) {
	previous := connectCheckTimeout
	connectCheckTimeout = 200 * time.Millisecond
	t.Cleanup(func() { connectCheckTimeout = previous })

	cfg := silentPostgres(t)
	err := openWithin(t, context.Background(), BuildDSN(cfg), cfg, 3*time.Second)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "within 200ms")
}

func TestCloseNilDBDoesNotPanic(t *testing.T) {
	require.NotPanics(t, func() {
		Close(nil, nil)
	})
}

func TestRunPasswordCommand(t *testing.T) {
	password, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "printf",
		Args:    []string{"secret\n"},
	})

	require.NoError(t, err)
	require.Equal(t, "secret", password)
}

func TestRunPasswordCommandRequiresConfig(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), nil)

	require.ErrorContains(t, err, "postgres password_command config is required")
}

func TestRunPasswordCommandRequiresCommand(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: " ",
	})

	require.ErrorContains(t, err, "postgres password_command.command is required")
}

func TestRunPasswordCommandRejectsCommandWithInlineArgs(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "printf secret",
	})

	require.ErrorContains(t, err, "single executable")
}

func TestRunPasswordCommandRejectsShellInterpreter(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "sh",
		Args:    []string{"-c", "printf secret"},
	})

	require.ErrorContains(t, err, "must not invoke a shell interpreter")
}

func TestRunPasswordCommandRejectsEmptyOutput(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "printf",
		Args:    []string{""},
	})

	require.ErrorContains(t, err, "empty stdout")
}

func TestRunPasswordCommandIncludesStderr(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "ls",
		Args:    []string{"/definitely/not/a/real/postgres/password/file"},
	})

	require.ErrorContains(t, err, "exit status")
	require.ErrorContains(t, err, "definitely/not/a/real/postgres/password/file")
}

func TestRunPasswordCommandTimeout(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "sleep",
		Args:    []string{"1"},
		Timeout: "1ms",
	})

	require.ErrorContains(t, err, "timed out")
}

func TestRunPasswordCommandStartErrorIsNotTimeout(t *testing.T) {
	_, err := RunPasswordCommand(context.Background(), &PasswordCommandConfig{
		Command: "/definitely/not/a/real/postgres/password/command",
		Timeout: "1ns",
	})

	require.ErrorContains(t, err, "failed to start")
	require.NotContains(t, err.Error(), "timed out")
}

func validConfig() *Config {
	return &Config{
		Host:     schemas.NewSecretVar("localhost"),
		Port:     schemas.NewSecretVar("5432"),
		User:     schemas.NewSecretVar("bifrost"),
		Password: schemas.NewSecretVar("password"),
		DBName:   schemas.NewSecretVar("bifrost"),
		SSLMode:  schemas.NewSecretVar("disable"),
	}
}
