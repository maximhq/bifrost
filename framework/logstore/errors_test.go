package logstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestIsTransientWriteError(t *testing.T) {
	transient := map[string]error{
		"context canceled":     context.Canceled,
		"context deadline":     fmt.Errorf("write logs: %w", context.DeadlineExceeded),
		"bad conn":             driver.ErrBadConn,
		"eof":                  io.EOF,
		"unexpected eof":       io.ErrUnexpectedEOF,
		"net op error":         &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		"pgx connect error":    &pgconn.ConnectError{},
		"connection exception": &pgconn.PgError{Code: "08006"},
		"deadlock detected":    &pgconn.PgError{Code: "40P01"},
		"too many connections": &pgconn.PgError{Code: "53300"},
		"admin shutdown":       &pgconn.PgError{Code: "57P01"},
		"statement timeout":    &pgconn.PgError{Code: "57014"},
		"system io error":      &pgconn.PgError{Code: "58030"},
		"wrapped pg error":     fmt.Errorf("batch: %w", &pgconn.PgError{Code: "08003"}),
		"lock not available":   &pgconn.PgError{Code: "55P03"},
	}
	for name, err := range transient {
		require.True(t, IsTransientWriteError(err), name)
	}

	rowLevel := map[string]error{
		"nil":                       nil,
		"plain":                     errors.New("something odd"),
		"pgx parameter limit":       errors.New("extended protocol limited to 65535 parameters"),
		"invalid byte sequence":     &pgconn.PgError{Code: "22021"},
		"string too long":           &pgconn.PgError{Code: "22001"},
		"not null violation":        &pgconn.PgError{Code: "23502"},
		"unique violation":          &pgconn.PgError{Code: "23505"},
		"undefined column":          &pgconn.PgError{Code: "42703"},
		"short code":                &pgconn.PgError{Code: "5"},
		"object in use":             &pgconn.PgError{Code: "55006"},
		"cant change runtime param": &pgconn.PgError{Code: "55P02"},
	}
	for name, err := range rowLevel {
		require.False(t, IsTransientWriteError(err), name)
	}
}

func TestIsPostgresStatementTimeoutError(t *testing.T) {
	require.True(t, IsPostgresStatementTimeoutError(&pgconn.PgError{Code: "57014"}))
	require.True(t, IsPostgresStatementTimeoutError(fmt.Errorf("batch: %w", &pgconn.PgError{Code: "57014"})))
	// Still transient: callers that do not split must at least not fan out per row.
	require.True(t, IsTransientWriteError(&pgconn.PgError{Code: "57014"}))

	require.False(t, IsPostgresStatementTimeoutError(nil))
	require.False(t, IsPostgresStatementTimeoutError(&pgconn.PgError{Code: "57P01"}))
	require.False(t, IsPostgresStatementTimeoutError(&pgconn.PgError{Code: "55P03"}))
	require.False(t, IsPostgresStatementTimeoutError(context.DeadlineExceeded))
	require.False(t, IsPostgresStatementTimeoutError(errors.New("57014")))
}

// chException builds the typed exception the ClickHouse driver returns for a
// server-side error with the given code, wrapped the way the GORM driver and
// the store wrap it before it reaches a caller.
func chException(code int32, name string) error {
	return fmt.Errorf("write logs: %w", &clickhouse.Exception{Code: code, Name: name, Message: name + " from server"})
}

// TestIsTransientWriteErrorClickHouseServerCodes pins the ClickHouse exception
// codes that describe the server or the connection rather than the rows being
// written: a query timeout, too many simultaneous queries, no free connection,
// a socket timeout, a network error and a read-only table. A batch that failed
// with one of them must be retried whole, never split into one insert per row.
func TestIsTransientWriteErrorClickHouseServerCodes(t *testing.T) {
	transient := []struct {
		code int32
		name string
	}{
		{159, "TIMEOUT_EXCEEDED"},
		{202, "TOO_MANY_SIMULTANEOUS_QUERIES"},
		{203, "NO_FREE_CONNECTION"},
		{209, "SOCKET_TIMEOUT"},
		{210, "NETWORK_ERROR"},
		{242, "TABLE_IS_READ_ONLY"},
	}
	for _, c := range transient {
		if !IsTransientWriteError(chException(c.code, c.name)) {
			t.Errorf("wrapped ClickHouse code %d %s must be transient", c.code, c.name)
		}
		if !IsTransientWriteError(&clickhouse.Exception{Code: c.code, Name: c.name}) {
			t.Errorf("unwrapped ClickHouse code %d %s must be transient", c.code, c.name)
		}
		// A ClickHouse timeout is not a Postgres statement timeout: the writer
		// must retry it whole rather than split it.
		require.False(t, IsPostgresStatementTimeoutError(chException(c.code, c.name)), "code %d is not a Postgres statement timeout", c.code)
	}
}

// TestIsTransientWriteErrorClickHouseRowLevelCodes guards the codes that stay
// row-level: data errors that a per-row retry can isolate (6 cannot parse text,
// 27 cannot parse input assertion, 53 type mismatch), and 319 (unknown status
// of an insert, which may have landed, so a whole-batch retry could duplicate
// it). These keep taking the row-isolating fallback.
func TestIsTransientWriteErrorClickHouseRowLevelCodes(t *testing.T) {
	rowLevel := map[int32]string{
		6:   "CANNOT_PARSE_TEXT",
		27:  "CANNOT_PARSE_INPUT_ASSERTION_FAILED",
		53:  "TYPE_MISMATCH",
		319: "UNKNOWN_STATUS_OF_INSERT",
	}
	for code, name := range rowLevel {
		require.False(t, IsTransientWriteError(chException(code, name)), "code %d %s must not be transient", code, name)
	}
}

// TestIsTransientWriteErrorClickHouseHTTPProtocol pins the same classification
// for a gateway that talks to ClickHouse over HTTP: the driver returns an
// *HTTPError that unwraps to the server's *Exception, so a timeout is still
// retried whole and a data error still takes the row-isolating fallback.
func TestIsTransientWriteErrorClickHouseHTTPProtocol(t *testing.T) {
	httpErr := func(code int32, name string) error {
		return fmt.Errorf("write logs: %w", &clickhouse.HTTPError{StatusCode: 500, Err: &clickhouse.Exception{Code: code, Name: name}})
	}
	require.True(t, IsTransientWriteError(httpErr(159, "TIMEOUT_EXCEEDED")), "an HTTP timeout exception is transient")
	require.True(t, IsTransientWriteError(httpErr(242, "TABLE_IS_READ_ONLY")), "an HTTP read-only table exception is transient")
	require.False(t, IsTransientWriteError(httpErr(53, "TYPE_MISMATCH")), "an HTTP data error is not transient")
	require.False(t, IsTransientWriteError(&clickhouse.HTTPError{StatusCode: 503, Err: errors.New("response body: \"busy\"")}),
		"an HTTP error without a server exception is not classified by its text")
}

// TestIsTransientWriteErrorClickHouseOverloadCodes: ClickHouse 252 (too many
// parts) and 241 (memory limit exceeded) describe the server's state, not a
// row, so they are transient: the writer paces a whole-batch retry instead of
// isolating rows, which would only add parts or memory pressure.
func TestIsTransientWriteErrorClickHouseOverloadCodes(t *testing.T) {
	for code, name := range map[int32]string{252: "TOO_MANY_PARTS", 241: "MEMORY_LIMIT_EXCEEDED"} {
		require.True(t, IsTransientWriteError(chException(code, name)), "wrapped ClickHouse code %d %s must be transient", code, name)
		require.True(t, IsTransientWriteError(&clickhouse.Exception{Code: code, Name: name}), "unwrapped ClickHouse code %d %s must be transient", code, name)
		require.False(t, IsPostgresStatementTimeoutError(chException(code, name)), "code %d is not a Postgres statement timeout", code)
	}
}
