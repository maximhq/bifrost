package logstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrNotFound    = fmt.Errorf("log not found")
	ErrJobInternal = fmt.Errorf("internal job store error")
	// ErrInvalidWebhookReference marks a submit whose webhook endpoint
	// reference is unusable — a caller mistake, not a server failure.
	ErrInvalidWebhookReference = fmt.Errorf("invalid webhook endpoint reference")
	// ErrAsyncJobNotAdmitted marks a submit the executor's admission check
	// refused. Nothing was written for it; the wrapped error says why.
	ErrAsyncJobNotAdmitted = fmt.Errorf("async job not admitted")
	// ErrPartialLogDelete marks a log delete whose log rows are gone but whose
	// Warp topic rows could not be removed after them. Only ClickHouse returns
	// it: it has no transaction to roll the log delete back with.
	ErrPartialLogDelete = fmt.Errorf("logs deleted but their warp topic rows were not")
	// ErrRetentionBusy marks a retention batch skipped because another replica holds that table's retention lock.
	ErrRetentionBusy = fmt.Errorf("another replica is draining this table")
)

// postgresSQLStateError is the subset of *pgconn.PgError (and any other
// Postgres driver error carrying a SQLSTATE) the classifiers below need.
// Matching on the interface rather than the concrete pgx type lets callers in
// other modules build such an error without importing pgx.
type postgresSQLStateError interface {
	SQLState() string
}

// postgresSQLStateOf returns the five-character SQLSTATE carried by err, or ""
// for errors from other drivers (SQLite and ClickHouse errors carry numeric
// codes, not SQLSTATEs).
func postgresSQLStateOf(err error) string {
	var se postgresSQLStateError
	if errors.As(err, &se) {
		return se.SQLState()
	}
	return ""
}

// postgresSQLStateStatementTimeout is query_canceled: statement_timeout fired
// or the query was cancelled server-side. A smaller statement can fit the same
// budget.
const postgresSQLStateStatementTimeout = "57014"

// postgresSQLStateLockNotAvailable is lock_not_available: lock_timeout fired
// while waiting on a lock another session holds. Retrying later, once the lock
// is released, can succeed; retrying each row now only waits on the same lock.
const postgresSQLStateLockNotAvailable = "55P03"

// IsPostgresStatementTimeoutError reports whether err is PostgreSQL
// query_canceled (SQLSTATE 57014), which is what statement_timeout raises. It
// is Postgres-specific: SQLite has no statement timeout of this kind and
// ClickHouse signals one with its own exception code, so it reports false for
// those stores. It is also a transient error (IsTransientWriteError reports
// true), but it deserves its own recovery: the same statement will usually time
// out again, while a smaller write of the same rows may finish within the
// budget, so callers split the batch instead of retrying or dropping it whole.
func IsPostgresStatementTimeoutError(err error) bool {
	return postgresSQLStateOf(err) == postgresSQLStateStatementTimeout
}

// isPostgresTransientError reports whether err is a Postgres driver or server
// error that describes the connection or the server's state rather than the
// rows being written: a failed connect, a pgx-level timeout, lock_not_available,
// or a SQLSTATE in the connection, rollback, resource, operator-intervention or
// system-error classes. Errors from other drivers report false here.
func isPostgresTransientError(err error) bool {
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return true
	}
	if pgconn.Timeout(err) {
		return true
	}
	code := postgresSQLStateOf(err)
	if code == postgresSQLStateLockNotAvailable {
		// Only this member of class 55 (object_not_in_prerequisite_state) is
		// transient; the rest describe objects that will not change on retry.
		return true
	}
	if len(code) >= 2 {
		switch code[:2] {
		case "08", // connection exception
			"40", // transaction rollback (serialization failure, deadlock detected)
			"53", // insufficient resources (too many connections, out of memory, disk full)
			"57", // operator intervention (admin shutdown, cannot connect now, query cancelled)
			"58": // system error (I/O error)
			return true
		}
	}
	return false
}

// IsTransientWriteError reports whether a failed batch write failed for a
// reason that has nothing to do with the rows in it: the connection dropped,
// the server was unreachable or shutting down, the statement timed out or
// waited too long for a lock, or the context was cancelled. Retrying each row
// of the batch on its own cannot help with any of these; it only multiplies the
// failed statements by the batch size. Callers use it to decide between
// retrying the batch whole and the per-row fallback that isolates a single bad
// row.
//
// Coverage by store: the context, net.Error, driver.ErrBadConn and EOF checks
// apply to every SQL driver. The server-side classification (SQLSTATE classes,
// lock_timeout, pgx connect and timeout errors) is Postgres only, via
// isPostgresTransientError. SQLite's SQLITE_BUSY and SQLITE_LOCKED ("database
// is locked": another connection holds the single writer lock) are recognised
// via isSQLiteTransientError. ClickHouse server exceptions that describe the
// server or the connection (a query timeout, too many simultaneous queries, no
// free connection, a socket timeout, a network error, a read-only table) are
// recognised via isClickHouseTransientError; every other ClickHouse code takes
// the row-isolating fallback.
//
// Anything not recognised here (including data errors such as SQLSTATE class
// 22 and constraint violations in class 23, serialization failures from the
// JSON column types, and the pgx parameter-limit error) reports false, so the
// row-isolating fallback remains the default.
func IsTransientWriteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return isPostgresTransientError(err) || isSQLiteTransientError(err) || isClickHouseTransientError(err)
}

// ClickHouse server exception codes that describe the server or the
// connection rather than the rows of the statement.
const (
	chCodeTimeoutExceeded            int32 = 159
	chCodeTooManySimultaneousQueries int32 = 202
	chCodeNoFreeConnection           int32 = 203
	chCodeSocketTimeout              int32 = 209
	chCodeNetworkError               int32 = 210
	chCodeMemoryLimitExceeded        int32 = 241
	chCodeTableIsReadOnly            int32 = 242
	chCodeTooManyParts               int32 = 252
)

// isClickHouseTransientError reports whether err carries a ClickHouse server
// exception whose code says the statement failed because of the server or the
// connection: the query ran past its time limit, the server had too many
// queries or no free connection, a socket timed out, the network failed, the
// table is read only (a replica lost its Keeper session), the server ran out
// of the memory a query may use, or a partition has too many parts waiting
// for merges. Retrying the
// statement whole can succeed once the server recovers; splitting it into one
// statement per row cannot, and for too many parts each small insert adds
// another part. Data errors (cannot parse, type mismatch) and 319
// (the insert may have landed, so a whole retry could duplicate it) are not
// transient. The check uses the driver's typed exception only, never the error
// text.
func isClickHouseTransientError(err error) bool {
	var exc *clickhouse.Exception
	if !errors.As(err, &exc) {
		return false
	}
	switch exc.Code {
	case chCodeTimeoutExceeded, chCodeTooManySimultaneousQueries, chCodeNoFreeConnection,
		chCodeSocketTimeout, chCodeNetworkError, chCodeTableIsReadOnly,
		chCodeMemoryLimitExceeded, chCodeTooManyParts:
		return true
	}
	return false
}
