package logstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The usage sync follows the logs with a cursor. Rows are read by insert order, never by timestamp: a row's
// timestamp is when its request started, and the batched log writer can insert it later than rows with newer
// timestamps, so a timestamp cut can miss it. Every log table the sync reads has its own insert-order number,
// inc_number, so a cut holds one number per table.
//
// GetUsageCut takes a cut N per table, the newest insert-order number handed out so far, and WaitUsageCut
// waits until every writer that could still commit a number at or below a cut has finished. After that every
// row with a number at or below its table's cut is committed and visible, and no lower number can appear.
// ReadUsageRows then reads the rows above the previous cut up to the new one (see usagecursor.go).
//
// On ClickHouse inc_number is a snowflake id the server generates when it builds an insert block: the server's
// clock in milliseconds in the high bits, so it grows with time but is far from dense. The cut is a snowflake
// the server generates now. An insert that took a number at or below it was running when the cut was taken,
// so WaitUsageCut waits for the inserts running on that server then to finish. That is exact for one server.
// An insert on another replica, or a part a replica has not fetched yet, can still show up below a cut later;
// UsageTotals.SweepLate reads each cut's last ClickHouseLateWindow, widened by ClickHouseMaxClockSkew for
// servers whose clocks differ, again once that window has passed and
// returns the rows that appeared meanwhile (see usagelate.go).
//
// On PostgreSQL every range is a range scan of the btree on (inc_number, timestamp, id) of its table
// (idx_logs_inc_number and its siblings, see usageIndexes), and the rows with no number are read by walking
// the NULL part of the same index. Without the index the same reads scan the whole table, so CheckUsageIndexes
// refuses the sync until the indexes are valid and on those columns.

// ErrUsageCutUnsupported says the usage sync cannot read this log store: it reads PostgreSQL and ClickHouse.
// SQLite is refused, because it can hand a deleted row's number to a new row, and a row numbered below the
// cursor is never read.
var ErrUsageCutUnsupported = errors.New("syncing usage from logs needs PostgreSQL or ClickHouse as the log database. This gateway stores its logs in a database that is not supported, such as SQLite")

// AllowSQLiteUsageReads lets CheckUsageIndexes and GetUsageCut accept SQLite. Tests that run the sync over a SQLite log store
// set it; nothing else should.
var AllowSQLiteUsageReads = false

// UsageCut is an insert-order boundary of a split read, and the writers that had to finish before it was safe
// to read up to it.
//
// Seq holds the cut of each table: every row of the table numbered at or below it belongs to the reads up to
// this cut. Sparse says the numbers are not one per row (ClickHouse snowflakes), so the distance between two
// numbers says nothing about how many rows lie between them.
type UsageCut struct {
	Seq     map[string]int64 // per table name
	Sparse  bool             // numbers are snowflakes, not one per row
	writers []string
}

const processingStatus = "processing"

// ErrUsageIndexNotReady says an index the usage sync reads through is missing or still being built.
var ErrUsageIndexNotReady = errors.New("the log database is still building the indexes this sync reads through, which can take a while after an upgrade. Try again in a few minutes")

// usageIndexes is the btree on (inc_number, timestamp, id) of each table the sync reads. They are built in the
// background after the migration that adds the columns (see performanceIndexes).
var usageIndexes = map[string]string{
	"logs":          "idx_logs_inc_number",
	"mcp_tool_logs": "idx_mcp_logs_inc_number",
	"relay_logs":    "idx_relay_logs_inc_number",
}

// ErrUsageSequenceCached says an inc_number sequence the sync reads has a cache above 1. With a cache, a
// session takes a block of numbers at once and hands them out later, so a number below the sequence's
// last_value can still appear in a row committed after the cut, and a range read would miss it.
var ErrUsageSequenceCached = errors.New("the log database hands out row numbers in blocks, so the sync could miss log entries. Ask your database admin to set CACHE 1 on the inc_number sequence of each log table, restart every gateway and any other writer of the log database, and try again")

// ErrUsageSequenceMissing says a PostgreSQL log table's inc_number column has no sequence it owns, which the
// cut reads to find where the logs end. Migrations add it when a gateway on this version starts, and a restart
// retries a step a busy table made give up. A sequence dropped after that has to be recreated, and one
// detached has to be owned again, and either has to continue above every number already handed out,
// rolled-back ones included, or new rows would reuse numbers a cursor has already read past. The repair in the
// message covers both: it creates the sequence only if it is gone and never moves it back. Rows written while
// the default was gone have no number, and the next sync's ReadUnnumberedUsageRows reads them by time with the
// rows from before the numbering, so the repair leaves them as they are.
var ErrUsageSequenceMissing = errors.New("a log table is missing the sequence that numbers its rows, so the sync cannot tell where the logs end. To fix it: (1) Restart one gateway. Its startup migrations add the sequence if they did not finish before, which a busy table can cause. If it is still missing, ask your database admin to do the rest. (2) Stop every gateway and any other process that writes to the log database, and run no usage sync until step 6. (3) Pick the sequence, with <schema> as the schema <table> is in. Read the column default with SELECT column_default FROM information_schema.columns WHERE table_schema = '<schema>' AND table_name = '<table>' AND column_name = 'inc_number'. If it names a sequence that still exists, is in <schema>, and no other column owns (SELECT refobjid::regclass FROM pg_depend WHERE objid = '<that sequence>'::regclass AND deptype IN ('a', 'i') returns no row), use it, since it may have been renamed. A sequence another column owns belongs to that table, so leave it alone. Otherwise use <table>_inc_number_seq, or, if a sequence by that name exists and another column owns it, a name no relation in <schema> uses. <sequence> below is the one you picked. (4) Connect as the owner of <table> and run SET search_path TO <schema>, so the sequence is created in the table's schema with the table's owner, which OWNED BY requires. If <sequence> already exists under another role, have a superuser run ALTER SEQUENCE <sequence> OWNER TO <the table owner> first. (5) Run CREATE SEQUENCE IF NOT EXISTS <sequence>; ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE CACHE 1 INCREMENT BY 1 NO CYCLE OWNED BY <table>.inc_number; SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>; ALTER SEQUENCE <sequence> MINVALUE 1 START WITH 1; ALTER TABLE <table> ALTER COLUMN inc_number SET DEFAULT nextval('<sequence>'); This keeps a sequence that still exists but lost its owner, and creates one only if it is gone. MINVALUE 1 comes after the setval, which PostgreSQL requires while a kept sequence is below it. The rows written while the table had no working default have no number, and the new sync reads them by time along with the rows from before the numbering, so they need no repair. A recreated sequence has none of the old one's grants, so if the gateways or the usage sync connect as a role other than the table owner, grant each such role only what it needs: GRANT USAGE ON SEQUENCE <sequence> TO <writer role> for a role that writes logs, and GRANT SELECT ON SEQUENCE <sequence> TO <sync role> for the role the usage sync connects as (both when one role does both), and nothing to any other role. (6) Start the gateways and run a new sync. The setval moves the sequence to the current time in microseconds, or to the table's highest number or where it already is if either is higher. That normally puts new numbers above any number handed out or any saved cursor reached, and the sync reads across the jump in one step. Only use it when you are sure it is above every number the sequence ever handed out and every number a saved usage sync cursor reached. If you are not sure of either, for example because a dropped sequence had been moved above the current time by hand or the database clock went back, set it above the highest value it was ever given instead, and if that value is unknown, discard the saved usage sync state and run a full sync from scratch")

// ErrUsageSequenceNotDefault says a PostgreSQL log table's inc_number owns its sequence, which the cut reads,
// but its default does not take numbers from it. The writers leave inc_number out, so new rows get no number,
// or one from another sequence, and the sync misses them. The owned sequence still holds the highest number it
// handed out, so the repair continues from it, numbers the rows written without a number since, as the
// ErrUsageSequenceMissing repair does, and leaves any other sequence the default names alone. It wraps
// ErrUsageSequenceMissing, so a caller that handles that one handles this one too.
var ErrUsageSequenceNotDefault error = &refinedError{parent: ErrUsageSequenceMissing, msg: "a log table's row numbers do not come from the sequence the sync reads, so the sync could miss log entries. Ask your database admin to fix the default, with <table> and <sequence> as this error names them: (1) Stop every gateway and any other process that writes to the log database, and run no usage sync until step 3. (2) Connected as the owner of <table>, run ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE; SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>; ALTER TABLE <table> ALTER COLUMN inc_number SET DEFAULT nextval('<sequence>'); The rows written while the table had no working default have no number, and the new sync reads them by time along with the rows from before the numbering, so they need no repair. If a role other than the table owner writes logs, run GRANT USAGE ON SEQUENCE <sequence> TO <writer role>, since it may only have had access to the sequence the old default named. (3) Start the gateways and run a new sync. Leave any other sequence the old default named as it is: it may belong to another table"}

// ErrUsageSequenceNotAscending says an inc_number sequence cycles, counts down, or can start at zero or below,
// so it can hand a new row a number below a cut the sync has read past, or below the 0 a new sync starts from,
// and the read would miss the row. Bifrost's migrations never create one; it takes a sequence made or altered
// by hand.
var ErrUsageSequenceNotAscending = errors.New("a log table's sequence can number new rows below rows already written, so the sync could miss log entries. Ask your database admin to fix it, with <table> and <sequence> as this error names them: (1) Stop every gateway and any other process that writes to the log database, and run no usage sync until step 3. (2) Run ALTER SEQUENCE <sequence> AS bigint NO MAXVALUE INCREMENT BY 1 NO CYCLE; SELECT setval('<sequence>', GREATEST(last_value, (SELECT COALESCE(max(inc_number), 0) FROM <table>), (extract(epoch FROM now()) * 1000000)::bigint)) FROM <sequence>; ALTER SEQUENCE <sequence> MINVALUE 1 START WITH 1; UPDATE <table> SET inc_number = nextval('<sequence>') WHERE inc_number <= 0; The setval moves the sequence back above every number in the table, which a wrapped or descending sequence may have fallen below, and comes before MINVALUE 1, which PostgreSQL refuses while the sequence is below it. The UPDATE gives rows numbered zero or below, which a sync never reads, new numbers above it. It can take a while on a big table, and the gateways stay stopped until it finishes. (3) Start the gateways and run a new sync. If the sequence may have been above the current time in microseconds before it went back, set it above the highest value it was ever given instead, and if that value is unknown, discard the saved usage sync state and run a full sync from scratch")

// ErrUsageSequenceNotReadable says the role Bifrost connects as may take numbers from an inc_number sequence but
// not read it, which the cut does to find where the logs end.
var ErrUsageSequenceNotReadable = errors.New("the database role Bifrost connects as cannot read a log table's sequence, so the sync cannot tell where the logs end. Ask your database admin to run GRANT SELECT ON SEQUENCE <sequence> TO <role>, with <sequence> and <role> as this error names them, and try again")

// refinedError is a sentinel with its own message that errors.Is also matches against a broader parent.
type refinedError struct {
	parent error
	msg    string
}

// Error returns the refined error's own message, not the parent's.
func (e *refinedError) Error() string { return e.msg }

// Unwrap returns the parent, so errors.Is matches it too.
func (e *refinedError) Unwrap() error { return e.parent }

// CheckUsageIndexes implements UsageCutReader. On PostgreSQL it looks every index of usageIndexes up in the
// catalog, on the table the search path resolves, and fails unless each exists, is valid, and is a whole-table
// btree on (inc_number, timestamp, id): a concurrent build that is running, or one that failed, leaves it
// missing or invalid, and one on other columns serves neither the numbered nor the unnumbered read.
// It also refuses a sequence the cut cannot rely on (see checkUsageSequenceCache). On ClickHouse it waits for
// the minmax indexes on inc_number (see checkClickHouseUsageIndexes). Every other
// store, SQLite included, is refused with ErrUsageCutUnsupported, unless AllowSQLiteUsageReads lets a test
// through on SQLite.
func (s *RDBLogStore) CheckUsageIndexes(ctx context.Context) error {
	switch s.db.Dialector.Name() {
	case "postgres":
	case "clickhouse":
		return s.checkClickHouseUsageIndexes(ctx)
	case "sqlite":
		if AllowSQLiteUsageReads {
			return nil
		}
		return ErrUsageCutUnsupported
	default:
		return ErrUsageCutUnsupported
	}
	var notReady, wrong []string
	for _, source := range usageSources {
		name := usageIndexes[source.table]
		var found int64
		var ready, onIncNumber bool
		// The table resolves through the search path, as the sequence and lock lookups do. Only a whole-table
		// btree serves a range read: a hash index answers equality alone, and a partial one leaves rows out.
		err := s.db.WithContext(ctx).Raw(`SELECT count(*), COALESCE(bool_and(pi.indisvalid AND pi.indisready), false),
	COALESCE(bool_and(`+pgIndexColumnsSQL+` = ? AND `+pgUsageIndexShapeSQL+`), false)
FROM pg_index pi
JOIN pg_class ic ON ic.oid = pi.indexrelid
JOIN pg_am am ON am.oid = ic.relam
WHERE pi.indrelid = to_regclass(?) AND ic.relname = ?`, usageIndexColumns, source.table, name).Row().Scan(&found, &ready, &onIncNumber)
		if err != nil {
			return fmt.Errorf("could not check that the log database is ready (index %s). Try again: %w", name, err)
		}
		// An index of that name that is not a whole-table btree on these columns cannot serve the reads.
		if found > 0 && !onIncNumber {
			wrong = append(wrong, name)
		} else if !ready {
			notReady = append(notReady, name)
		}
	}
	if err := usageIndexError(notReady, wrong, "a btree index on (inc_number, timestamp, id) over the whole table"); err != nil {
		return err
	}
	for _, source := range usageSources {
		if err := s.checkUsageSequenceCache(ctx, source.table); err != nil {
			return err
		}
	}
	return nil
}

// checkUsageSequenceCache returns ErrUsageSequenceMissing when table's inc_number has no sequence of its own,
// ErrUsageSequenceNotReadable when the connected role cannot read that sequence, ErrUsageSequenceNotDefault when
// its default does not take numbers from it, ErrUsageSequenceCached when it caches more than one number per
// session, and ErrUsageSequenceNotAscending when it cycles, does not count up, or is behind the table's numbers. It runs once, from
// CheckUsageIndexes at the start of a sync, not on every cut. An UNLOGGED sequence is not supported: a crash
// resets it, and it hands out numbers below a cut again. Bifrost's migrations never create one.
func (s *RDBLogStore) checkUsageSequenceCache(ctx context.Context, table string) error {
	var sequence string
	if err := s.db.WithContext(ctx).Raw("SELECT COALESCE(pg_get_serial_sequence(?, 'inc_number'), '')", table).Scan(&sequence).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if sequence == "" {
		return fmt.Errorf("%w (table %s)", ErrUsageSequenceMissing, table)
	}
	// The repairs below name the table; schema-qualified, a DBA's session cannot resolve it to another schema.
	var qualified string
	if err := s.db.WithContext(ctx).Raw("SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass(?)", table).Scan(&qualified).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	// nextval needs only USAGE, so a writer can number rows with a sequence the cut cannot read.
	var readable struct {
		Readable bool
		Role     string
	}
	if err := s.db.WithContext(ctx).Raw("SELECT has_sequence_privilege(?, 'SELECT') AS readable, current_user AS role", sequence).Scan(&readable).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if !readable.Readable {
		return fmt.Errorf("%w (table %s, sequence %s, role %s)", ErrUsageSequenceNotReadable, table, sequence, readable.Role)
	}
	// A nextval default records a dependency on its sequence, which ties the default to the owned sequence
	// whatever name either goes by.
	var fromSequence bool
	if err := s.db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_attrdef d
JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
JOIN pg_depend dep ON dep.classid = 'pg_attrdef'::regclass AND dep.objid = d.oid AND dep.refclassid = 'pg_class'::regclass AND dep.refobjid = to_regclass(?)
WHERE d.adrelid = to_regclass(?) AND a.attname = 'inc_number' AND pg_get_expr(d.adbin, d.adrelid) LIKE 'nextval(%')`, sequence, table).Scan(&fromSequence).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if !fromSequence {
		return fmt.Errorf("%w (table %s, sequence %s)", ErrUsageSequenceNotDefault, qualified, sequence)
	}
	var cache int64
	if err := s.db.WithContext(ctx).Raw("SELECT COALESCE(max(seqcache), 1) FROM pg_sequence WHERE seqrelid = to_regclass(?)", sequence).Scan(&cache).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if cache > 1 {
		return fmt.Errorf("%w (table %s has CACHE %d)", ErrUsageSequenceCached, table, cache)
	}
	var ascending bool
	if err := s.db.WithContext(ctx).Raw("SELECT COALESCE(bool_and(NOT seqcycle AND seqincrement > 0 AND seqmin > 0 AND seqstart > 0), true) FROM pg_sequence WHERE seqrelid = to_regclass(?)", sequence).Scan(&ascending).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if !ascending {
		return fmt.Errorf("%w (table %s, sequence %s)", ErrUsageSequenceNotAscending, qualified, sequence)
	}
	// A sequence restarted below the table's numbers gives a cut below rows already written, and hands their
	// numbers out again. The table's highest number is read first: a row committed by then took its number
	// before the sequence is read, so a sequence that is not behind is never reported as behind.
	var highest int64
	if err := s.db.WithContext(ctx).Raw(fmt.Sprintf("SELECT COALESCE(max(inc_number), 0) FROM %s", table)).Scan(&highest).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	var position struct {
		LastValue int64
		IsCalled  bool
	}
	// The sequence name comes from the catalog, already quoted where it needs to be.
	if err := s.db.WithContext(ctx).Raw("SELECT last_value, is_called FROM " + sequence).Scan(&position).Error; err != nil {
		return fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	handedOut := position.LastValue
	if !position.IsCalled {
		handedOut--
	}
	if handedOut < highest {
		return fmt.Errorf("%w (table %s, sequence %s is at %d, below the table's highest number %d)", ErrUsageSequenceNotAscending, qualified, sequence, handedOut, highest)
	}
	return nil
}

// GetUsageCut implements UsageCutReader. On PostgreSQL the cut of a table is the last value of the sequence
// behind its inc_number, and the writers are the transactions holding a row-exclusive lock on any of the
// tables: a writer takes that lock before it takes a number, so any transaction that took a number at or below
// a cut is listed. This assumes only Bifrost writes the log tables, and Bifrost never uses two-phase commit:
// a prepared transaction's locks have no backend (pg_locks.pid is NULL), so a row an outside client inserted
// and prepared would not hold the cut, and committing it after the read would leave it uncounted. On
// ClickHouse the cut is a snowflake generated now, and the writers are the inserts
// running on the server. On SQLite, which only tests reach through AllowSQLiteUsageReads, the row id is the
// insert-order number, and the single writer needs no waiting.
func (s *RDBLogStore) GetUsageCut(ctx context.Context) (*UsageCut, error) {
	cut := &UsageCut{Seq: make(map[string]int64, len(usageSources))}
	switch s.db.Dialector.Name() {
	case "postgres":
		for _, source := range usageSources {
			var sequence string
			if err := s.db.WithContext(ctx).Raw("SELECT COALESCE(pg_get_serial_sequence(?, 'inc_number'), '')", source.table).Scan(&sequence).Error; err != nil {
				return nil, err
			}
			if sequence == "" {
				return nil, fmt.Errorf("%w (table %s)", ErrUsageSequenceMissing, source.table)
			}
			// A sequence restarted below the table's numbers after CheckUsageIndexes ran gives a cut below rows
			// already written, and a read up to it would leave them out. The highest number is read first, for
			// the reason checkUsageSequenceCache gives, and the inc_number index answers it from its last entry.
			var highest int64
			if err := s.db.WithContext(ctx).Raw(fmt.Sprintf("SELECT COALESCE(max(inc_number), 0) FROM %s", source.table)).Scan(&highest).Error; err != nil {
				return nil, err
			}
			var last struct {
				LastValue int64
				IsCalled  bool
			}
			// The sequence name comes from the catalog, already quoted where it needs to be.
			if err := s.db.WithContext(ctx).Raw("SELECT last_value, is_called FROM " + sequence).Scan(&last).Error; err != nil {
				return nil, err
			}
			// A sequence not called since it was created or restarted hands out last_value next, so every number
			// already in the table is below it. The readiness check holds it to INCREMENT BY 1 and MINVALUE 1.
			if last.IsCalled {
				cut.Seq[source.table] = last.LastValue
			} else {
				cut.Seq[source.table] = last.LastValue - 1
			}
			if cut.Seq[source.table] < highest {
				// The repair names the table; schema-qualified, as checkUsageSequenceCache gives it, a DBA's
				// session cannot resolve it to another schema. Looked up only here, so a normal cut costs nothing.
				var qualified string
				if err := s.db.WithContext(ctx).Raw("SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass(?)", source.table).Scan(&qualified).Error; err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("%w (table %s, sequence %s is at %d, below the table's highest number %d)", ErrUsageSequenceNotAscending, qualified, sequence, cut.Seq[source.table], highest)
			}
		}
		if err := s.db.WithContext(ctx).Raw(`SELECT DISTINCT virtualtransaction FROM pg_locks
WHERE `+usageTablesLocked()+` AND mode = 'RowExclusiveLock' AND granted AND pid <> pg_backend_pid()`).Pluck("virtualtransaction", &cut.writers).Error; err != nil {
			return nil, err
		}
		return cut, nil
	case "clickhouse":
		// The snowflake comes first: an insert that took a number at or below it is already running when the
		// running inserts are listed next, or it has finished and its rows are committed.
		var seq int64
		if err := s.db.WithContext(ctx).Raw("SELECT toInt64(generateSnowflakeID())").Scan(&seq).Error; err != nil {
			return nil, err
		}
		for _, source := range usageSources {
			cut.Seq[source.table] = seq
		}
		cut.Sparse = true
		// Only inserts into a usage table of this database can add rows below the cut. An insert into another
		// table, however long it runs, is not waited for. system.processes names no target table, so the
		// query text is matched; a target without a database is in the database the insert ran in.
		pattern := clickHouseUsageInsert()
		if err := s.db.WithContext(ctx).Raw(`SELECT query_id FROM system.processes
WHERE query_kind = 'Insert' AND match(query, ?) AND if(extract(query, ?) = '', current_database, extract(query, ?)) = currentDatabase()`, pattern, pattern, pattern).Pluck("query_id", &cut.writers).Error; err != nil {
			return nil, err
		}
		return cut, nil
	case "sqlite":
		// Refused here too, not only in CheckUsageIndexes, so a caller that skips the check cannot read past a
		// number SQLite hands out again.
		if !AllowSQLiteUsageReads {
			return nil, ErrUsageCutUnsupported
		}
		for _, source := range usageSources {
			var seq int64
			if err := s.db.WithContext(ctx).Raw("SELECT COALESCE(MAX(rowid), 0) FROM " + source.table).Scan(&seq).Error; err != nil {
				return nil, err
			}
			cut.Seq[source.table] = seq
		}
		return cut, nil
	default:
		return nil, ErrUsageCutUnsupported
	}
}

// clickHouseUsageInsert is the RE2 pattern for the text of an insert into one of the usage tables. It allows
// leading comments, the optional TABLE keyword and quoted names, and needs the table name to end there, so
// logs matches and logs_archive does not. Only the keywords ignore case: ClickHouse table names are case
// sensitive, so Logs is another table. Its one group is the database the target names, empty when the
// target has none.
func clickHouseUsageInsert() string {
	tables := make([]string, len(usageSources))
	for i, source := range usageSources {
		tables[i] = source.table
	}
	return "(?s)^(?:\\s|/\\*.*?\\*/|--[^\\n]*\\n)*(?i:insert)\\s+(?i:into)\\s+(?:(?i:table)\\s+)?(?:[`\"]?([^`\".\\s]+)[`\"]?\\s*\\.\\s*)?[`\"]?(?:" + strings.Join(tables, "|") + ")[`\"]?(?:\\s|\\(|$)"
}

// usageTablesLocked is the pg_locks condition that picks the locks on the tables the sync reads. pg_locks
// covers every database of the server, and a relation OID is only unique within one, so the condition also
// names the current database.
func usageTablesLocked() string {
	relations := make([]string, len(usageSources))
	for i, source := range usageSources {
		relations[i] = "'" + source.table + "'::regclass"
	}
	return "database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND relation IN (" + strings.Join(relations, ", ") + ")"
}

// WaitUsageCut implements UsageCutReader.
func (s *RDBLogStore) WaitUsageCut(ctx context.Context, cut *UsageCut) error {
	if s.db.Dialector.Name() == "clickhouse" {
		return s.waitClickHouseCut(ctx, cut)
	}
	if s.db.Dialector.Name() != "postgres" || len(cut.writers) == 0 {
		return nil
	}
	for {
		var running int64
		// The array goes to the driver as one parameter; gorm would expand a slice behind a ? into a list.
		if err := s.db.Statement.ConnPool.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks
WHERE `+usageTablesLocked()+` AND mode = 'RowExclusiveLock' AND granted AND virtualtransaction = ANY($1::text[])`, cut.writers).Scan(&running); err != nil {
			return err
		}
		if running == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// waitClickHouseCut waits until the inserts listed by GetUsageCut have left system.processes, which a
// synchronous insert does once its parts are committed.
//
// Known gap: on replicated ClickHouse behind a load balancer, the wait can run on a different replica from the
// capture, so inserts still running on the capturing replica are covered only by the late sweep within
// ClickHouseLateWindow plus ClickHouseMaxClockSkew.
func (s *RDBLogStore) waitClickHouseCut(ctx context.Context, cut *UsageCut) error {
	for len(cut.writers) > 0 {
		var running int64
		if err := s.db.WithContext(ctx).Raw("SELECT count() FROM system.processes WHERE query_id IN ?", cut.writers).Scan(&running).Error; err != nil {
			return err
		}
		if running == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// clickHouseUsageIndexes is the minmax index on inc_number of each table the sync reads on ClickHouse.
var clickHouseUsageIndexes = map[string]string{
	"logs":          "idx_logs_inc_number",
	"mcp_tool_logs": "idx_mcp_logs_inc_number",
	"relay_logs":    "idx_relay_logs_inc_number",
}

// checkClickHouseUsageIndexes returns ErrUsageIndexNotReady while a minmax index on inc_number is missing or
// its MATERIALIZE INDEX backfill still runs: until then the parts written before the index are read whole.
func (s *RDBLogStore) checkClickHouseUsageIndexes(ctx context.Context) error {
	var notReady, wrong []string
	for _, source := range usageSources {
		name := clickHouseUsageIndexes[source.table]
		var index struct {
			Found       int64
			OnIncNumber int64
		}
		var pending int64
		if err := s.db.WithContext(ctx).Raw("SELECT count() AS found, countIf(type = 'minmax' AND expr = 'inc_number') AS on_inc_number FROM system.data_skipping_indices WHERE database = currentDatabase() AND table = ? AND name = ?", source.table, name).Scan(&index).Error; err != nil {
			return fmt.Errorf("could not check that the log database is ready (index %s). Try again: %w", name, err)
		}
		if err := s.db.WithContext(ctx).Raw("SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = ? AND NOT is_done AND position(command, ?) > 0", source.table, name).Scan(&pending).Error; err != nil {
			return fmt.Errorf("could not check that the log database is ready (index %s). Try again: %w", name, err)
		}
		switch {
		case index.Found > 0 && index.OnIncNumber == 0:
			wrong = append(wrong, name)
		case index.Found == 0 || pending > 0:
			notReady = append(notReady, name)
		}
		settled, err := s.clickHouseUnnumberedSettled(ctx, source.table)
		if err != nil {
			return err
		}
		if !settled {
			notReady = append(notReady, source.table+" rows from before the upgrade")
		}
	}
	return usageIndexError(notReady, wrong, "a minmax skip index on inc_number")
}

// clickHouseNumberedFrom finds the moment in the default clickhouseAddIncNumber gives inc_number, from which
// rows are numbered.
var clickHouseNumberedFrom = regexp.MustCompile(`toDateTime64\('([^']+)'`)

// clickHouseUnnumberedSettled reports whether every row of table with no number is readable. Those rows have a
// ver from before the moment clickhouseAddIncNumber put in the column default, and the legacy read pages
// through them by (timestamp, id) once, so one that a replica showed only after the read passed its key would
// be missed. A row is readable within ClickHouseLateWindow plus ClickHouseMaxClockSkew of its insert, the time
// the late sweep allows too, so once that has passed since the moment, none can still appear. A table created
// with inc_number, whose default names no moment, has no such rows.
func (s *RDBLogStore) clickHouseUnnumberedSettled(ctx context.Context, table string) (bool, error) {
	var defaults []string
	if err := s.db.WithContext(ctx).Raw("SELECT default_expression FROM system.columns WHERE database = currentDatabase() AND table = ? AND name = 'inc_number'", table).Scan(&defaults).Error; err != nil {
		return false, fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	if len(defaults) == 0 {
		return true, nil
	}
	match := clickHouseNumberedFrom.FindStringSubmatch(defaults[0])
	if match == nil {
		return true, nil
	}
	var settled bool
	if err := s.db.WithContext(ctx).Raw("SELECT now64(9, 'UTC') >= toDateTime64(?, 9, 'UTC') + toIntervalMillisecond(?)",
		match[1], (ClickHouseLateWindow + ClickHouseMaxClockSkew).Milliseconds()).Scan(&settled).Error; err != nil {
		return false, fmt.Errorf("could not check that the log database is ready (table %s). Try again: %w", table, err)
	}
	return settled, nil
}

// usageIndexError is ErrUsageIndexNotReady naming the indexes still building and the ones that exist under the
// expected name but are not the index want describes, or nil when there are none. An index of the second kind
// never becomes ready by waiting, so its message says to drop it.
func usageIndexError(notReady, wrong []string, want string) error {
	if len(wrong) > 0 {
		return fmt.Errorf("%w (not %s: %s. Drop it and restart a gateway, which builds it again)", ErrUsageIndexNotReady, want, strings.Join(wrong, ", "))
	}
	if len(notReady) > 0 {
		return fmt.Errorf("%w (still building: %s)", ErrUsageIndexNotReady, strings.Join(notReady, ", "))
	}
	return nil
}
