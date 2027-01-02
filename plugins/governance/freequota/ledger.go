package freequota

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"
	"net/url"
	"os"
	"time"
)

// Reservations are committed before inference, independently of asynchronous logs.
type ledger struct {
	db     *sql.DB
	config Config
	now    func() time.Time
	file   os.FileInfo
}
type lease struct {
	ledger *ledger
	id     string
}

func openLedger(c Config, now func() time.Time) (*ledger, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	created := false
	info, err := os.Lstat(c.DatabasePath)
	if errors.Is(err, os.ErrNotExist) {
		if !now().Before(c.StartAtUTC) {
			return nil, fmt.Errorf("free-only ledger missing after activation; reconcile usage before reinitializing")
		}
		f, e := os.OpenFile(c.DatabasePath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, e
		}
		info, e = f.Stat()
		_ = f.Close()
		if e != nil {
			return nil, e
		}
		created = true
	} else if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("free-only ledger must be a regular file")
	}
	u := url.URL{Scheme: "file", Path: c.DatabasePath}
	q := u.Query()
	q.Set("mode", "rw")
	q.Set("_busy_timeout", "5000")
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "FULL")
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	l := &ledger{db: db, config: c, now: now, file: info}
	b, err := json.Marshal(c)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	identity := fmt.Sprintf("%x", sha256.Sum256(b))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !created {
		// A first initialization that rolled back leaves a schema-less file. SQLite
		// commits the schema and meta row atomically, so an empty schema proves no
		// ledger state was ever committed and the file can be initialized again.
		var objects int
		if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&objects); err != nil {
			_ = db.Close()
			return nil, err
		}
		if objects == 0 {
			if !now().Before(c.StartAtUTC) {
				_ = db.Close()
				return nil, fmt.Errorf("free-only ledger uninitialized after activation; reconcile usage before reinitializing")
			}
			created = true
		}
	}
	if created {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			_ = db.Close()
			return nil, e
		}
		_, e = tx.ExecContext(ctx, `CREATE TABLE meta (id INTEGER PRIMARY KEY CHECK(id=1), identity TEXT NOT NULL, blocked INTEGER NOT NULL DEFAULT 0, last_day INTEGER NOT NULL);
CREATE TABLE days (day INTEGER NOT NULL,pool TEXT NOT NULL,charged INTEGER NOT NULL CHECK(charged>=0),PRIMARY KEY(day,pool));
CREATE TABLE leases (id TEXT PRIMARY KEY,pool TEXT NOT NULL,day INTEGER NOT NULL,reserved INTEGER NOT NULL CHECK(reserved>0),actual INTEGER);
CREATE INDEX leases_pending ON leases(pool,day) WHERE actual IS NULL;`)
		if e == nil {
			_, e = tx.ExecContext(ctx, "INSERT INTO meta(id,identity,last_day) VALUES(1,?,?)", identity, utcDay(c.StartAtUTC))
		}
		if e != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, e
		}
		if e = tx.Commit(); e != nil {
			_ = db.Close()
			return nil, e
		}
	}
	var stored string
	if err = db.QueryRowContext(ctx, "SELECT identity FROM meta WHERE id=1").Scan(&stored); err != nil {
		_ = db.Close()
		return nil, err
	}
	if stored != identity {
		_ = db.Close()
		return nil, fmt.Errorf("free-only ledger policy differs; explicit reconciliation required")
	}
	return l, nil
}
func utcDay(t time.Time) int64 { return t.UTC().Unix() / 86400 }
func (l *ledger) Close() error { return l.db.Close() }
func (l *ledger) checkFile() error {
	info, err := os.Lstat(l.config.DatabasePath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, l.file) {
		return fmt.Errorf("free-only ledger was replaced")
	}
	return nil
}
func (l *ledger) reserve(ctx context.Context, pool string, n int64) (*lease, error) {
	if err := l.checkFile(); err != nil {
		return nil, err
	}
	now := l.now()
	if now.Before(l.config.StartAtUTC) {
		return nil, fmt.Errorf("free-only allowance has not activated yet")
	}
	limit := l.config.SmallDailyTokens
	if pool == "large" {
		limit = l.config.LargeDailyTokens
	} else if pool != "small" {
		return nil, fmt.Errorf("unknown quota pool")
	}
	if n <= 0 || n > limit {
		return nil, fmt.Errorf("request reservation exceeds daily free allowance")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	day := utcDay(now)
	var blocked int
	var lastDay int64
	if err = tx.QueryRowContext(ctx, "SELECT blocked,last_day FROM meta WHERE id=1").Scan(&blocked, &lastDay); err != nil {
		return nil, err
	}
	if blocked != 0 || day < lastDay {
		return nil, fmt.Errorf("free-only accounting blocked or clock moved backwards")
	}
	var charged, carry int64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(charged),0) FROM days WHERE day=? AND pool=?", day, pool).Scan(&charged); err != nil {
		return nil, err
	}
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(reserved),0) FROM leases WHERE pool=? AND day<? AND actual IS NULL", pool, day).Scan(&carry); err != nil {
		return nil, err
	}
	if charged > limit || carry > limit-charged || n > limit-charged-carry {
		return nil, fmt.Errorf("daily free allowance exhausted")
	}
	id := uuid.NewString()
	if _, err = tx.ExecContext(ctx, "INSERT INTO days(day,pool,charged) VALUES(?,?,?) ON CONFLICT(day,pool) DO UPDATE SET charged=charged+excluded.charged", day, pool, n); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO leases(id,pool,day,reserved) VALUES(?,?,?,?)", id, pool, day, n); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE meta SET last_day=? WHERE id=1", day); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &lease{ledger: l, id: id}, nil
}

func (a *lease) Settle(input, output int64) error {
	l := a.ledger
	if err := l.checkFile(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pool string
	var day, reserved int64
	var actual sql.NullInt64
	if err = tx.QueryRowContext(ctx, "SELECT pool,day,reserved,actual FROM leases WHERE id=?", a.id).Scan(&pool, &day, &reserved, &actual); err != nil {
		return err
	}
	poison := func() error {
		if _, e := tx.ExecContext(ctx, "UPDATE meta SET blocked=1 WHERE id=1"); e != nil {
			return e
		}
		if e := tx.Commit(); e != nil {
			return e
		}
		return fmt.Errorf("free-only usage contradicts its reservation; accounting blocked")
	}
	if input < 0 || output < 0 || input > reserved || output > reserved-input {
		return poison()
	}
	total := input + output
	if total == 0 {
		return fmt.Errorf("zero or missing usage does not release a reservation")
	}
	if actual.Valid {
		if actual.Int64 == total {
			return nil
		}
		return poison()
	}
	var lastDay int64
	if err = tx.QueryRowContext(ctx, "SELECT last_day FROM meta WHERE id=1").Scan(&lastDay); err != nil {
		return err
	}
	today := utcDay(l.now())
	if today < day {
		return poison()
	}
	// A clock behind the persisted day must not shorten the charged span: the
	// request may have been processed on any day the ledger has already observed.
	today = max(today, lastDay)
	if _, err = tx.ExecContext(ctx, "UPDATE days SET charged=charged-?+? WHERE day=? AND pool=?", reserved, total, day, pool); err != nil {
		return err
	}
	// Conservatively charge every possible UTC day between dispatch and receipt.
	// Pending reservations already held capacity on these days, so settlement can
	// only reduce, never unexpectedly spend, capacity available to new requests.
	for d := day + 1; d <= today; d++ {
		if _, err = tx.ExecContext(ctx, "INSERT INTO days(day,pool,charged) VALUES(?,?,?) ON CONFLICT(day,pool) DO UPDATE SET charged=charged+excluded.charged", d, pool, total); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE leases SET actual=? WHERE id=?", total, a.id); err != nil {
		return err
	}
	// Settlement may be the first operation to observe a new UTC day.
	if _, err = tx.ExecContext(ctx, "UPDATE meta SET last_day=MAX(last_day,?) WHERE id=1", today); err != nil {
		return err
	}
	return tx.Commit()
}
