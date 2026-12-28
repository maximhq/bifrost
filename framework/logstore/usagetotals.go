package logstore

import (
	"context"
	"fmt"
	"maps"
	"math"
	"sync/atomic"
	"time"
)

// UsageKind is the kind of counter a usage sync rebuilds. A rate limit has two independent windows, so its
// token window and its request window are two counters.
type UsageKind uint8

const (
	// UsageBudget is a budget's spend.
	UsageBudget UsageKind = iota
	// UsageRateLimitTokens is a rate limit's token window.
	UsageRateLimitTokens
	// UsageRateLimitRequests is a rate limit's request window.
	UsageRateLimitRequests
)

// UsageCounter names one counter the totals follow and the start of its current window. A row counts for a
// counter only when its timestamp is not older than Since. ExcludeCachedReads is set for the token window of a
// rate limit that leaves prompt cache reads out: a row adds its tokens less its cached reads to it.
type UsageCounter struct {
	Kind               UsageKind
	ID                 string
	Since              time.Time
	ExcludeCachedReads bool
}

// usageTotal is the running total of one counter.
type usageTotal struct {
	// since is the window start as Unix nanoseconds, or unboundedSince for a window with no start.
	since int64
	value float64
	// excludeCachedReads is UsageCounter.ExcludeCachedReads.
	excludeCachedReads bool
}

// UsageTotals follows the logs for a fixed set of counters and keeps what the logs say each of them is.
//
// It is the coordinator's log cursor. The first CatchUp reads the rows a migration left without a number, in
// pages of UsageChunkSpan rows (see readUnnumbered). CatchUp then moves it to a new cut: it reads, table by
// table, every row numbered above the previous cut up to the new one, in chunks of UsageChunkSpan numbers, and
// adds each row to the counters it names. A row still processing is remembered by id and read again on every later
// CatchUp until it is final, because the request that owns it updates it in place and so its number stays
// below the cut. Between CatchUps the totals do not move, so a batch of counters can be read from them at
// the moment a CatchUp ended.
//
// Memory is one map entry per counter (see BenchmarkUsageTotalsMemory), built once for a run and dropped
// with the value. Retire takes a counter out once its batch is committed.
//
// When paced, CatchUp rests after each chunk for as long as the chunk's query took, so the read never keeps
// one database backend busy all the time; the owner sets it between CatchUps. The rows passed are counted
// atomically because the coordinator's status refresher reads them while a CatchUp is still running. The
// late-row sweep of sparse cuts (see usagelate.go) keeps the windows queued to be read again, the rows read in
// them by id with their numbers, each table's latest window floor, and the window start and cut of each
// retired counter, so usage found late can still be charged to it.
type UsageTotals struct {
	reader     UsageCutReader
	floor      int64                           // oldest window start as usageTotal stores it, math.MaxInt64 with no counter
	since      time.Time                       // oldest window start of the counters; zero when one is unbounded
	totals     [3]map[string]usageTotal        // per kind, keyed by counter ID
	started    bool                            // the unnumbered rows of every table were read
	legacy     map[string]UsageRowKey          // per table, the key the unnumbered rows were read up to
	legacyRead map[string]bool                 // per table, whether its unnumbered rows were all read
	sparse     bool                            // the store's cuts are sparse, so retired counters are kept for the late sweep
	after      map[string]int64                // number each table was read up to
	processing map[string]map[string]time.Time // per table, ids of rows still processing when read; see settleProcessing
	unnumbered map[string]map[string]bool      // per table, ids read processing and unnumbered, and whether counted; see add
	paced      bool                            // rest after each chunk (see above)
	rows       atomic.Int64                    // insert-order numbers passed, counted or not

	sweeps    []lateSweep                  // late-sweep windows still to read
	seen      map[string]map[string]int64  // per table, rows the sweeps may read again, with their numbers
	lateFloor map[string]int64             // per table, the latest sweep window floor
	retired   [3]map[string]retiredCounter // per kind, each retired counter
	windows   usageWindows                 // counters of limits with windows (see Follow)
	settled   []LateUsage                  // charges for retired counters from rows that settled late; see lateSettled
}

// retiredCounter is what the late sweep needs of a counter that is no longer followed: its window start, the
// number each table was read up to when it was retired, which its batch's value covers, and whether it leaves
// cached reads out.
type retiredCounter struct {
	since              int64
	cut                map[string]int64
	excludeCachedReads bool
}

// unboundedSince is the stored window start of a counter whose Since is zero: every row is in its window.
const unboundedSince = math.MinInt64

// windowStart turns a stored window start back into the counter's Since, zero for an unbounded window.
func windowStart(since int64) time.Time {
	if since == unboundedSince {
		return time.Time{}
	}
	return time.Unix(0, since)
}

// NewUsageTotals returns totals for counters, read through reader. A counter listed twice keeps its last window.
// A counter with a zero Since has no window start, and then the reads are not bounded by time at all.
func NewUsageTotals(reader UsageCutReader, counters []UsageCounter) *UsageTotals {
	t := &UsageTotals{
		reader:     reader,
		floor:      math.MaxInt64,
		after:      make(map[string]int64, len(usageSources)),
		legacy:     make(map[string]UsageRowKey, len(usageSources)),
		legacyRead: make(map[string]bool, len(usageSources)),
		processing: make(map[string]map[string]time.Time, len(usageSources)),
		unnumbered: make(map[string]map[string]bool, len(usageSources)),
		seen:       make(map[string]map[string]int64, len(usageSources)),
		lateFloor:  make(map[string]int64, len(usageSources)),
	}
	for kind := range t.totals {
		t.totals[kind] = make(map[string]usageTotal)
		t.retired[kind] = make(map[string]retiredCounter)
	}
	for _, counter := range counters {
		t.totals[counter.Kind][counter.ID] = usageTotal{since: sinceNanos(counter.Since), excludeCachedReads: counter.ExcludeCachedReads}
	}
	// The read floor comes from the windows the counters ended up with, after a later entry replaced an
	// earlier one. A zero since reads every row, which an unbounded counter needs.
	for kind := range t.totals {
		for _, total := range t.totals[kind] {
			t.lowerFloor(windowStart(total.since))
		}
	}
	return t
}

// paceNow is the clock a paced CatchUp times its chunk queries with. Tests replace it to give each query a
// known duration.
var paceNow = time.Now

// paceWait rests for d, or until ctx ends. Tests replace it to see the rests a paced CatchUp takes.
var paceWait = func(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// SetPaced turns the pacing of CatchUp on or off. It must not be called while a CatchUp runs. A read that
// sits in a freeze stays unpaced, since the freeze has to be short.
func (t *UsageTotals) SetPaced(paced bool) { t.paced = paced }

// UsageProgress says what a CatchUp read.
type UsageProgress struct {
	// Cut is the insert-order number each table was read up to, which a cut below an earlier one does not lower.
	Cut map[string]int64
}

// CatchUp moves the cursor to a new cut and adds every row up to it. It returns once no row at or below
// the cut is unread. A cut is taken before the rows are read and its writers are waited for, so no row
// with a lower number can still appear.
func (t *UsageTotals) CatchUp(ctx context.Context) (*UsageProgress, error) {
	progress := &UsageProgress{}
	if !t.started {
		for _, table := range UsageTables() {
			if err := t.readUnnumbered(ctx, table); err != nil {
				return nil, err
			}
		}
		t.started = true
	}
	cut, err := t.reader.GetUsageCut(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not find where the logs end: %w", err)
	}
	t.sparse = cut.Sparse
	if err := t.reader.WaitUsageCut(ctx, cut); err != nil {
		return nil, fmt.Errorf("log writes that were in progress did not finish: %w", err)
	}
	for _, table := range UsageTables() {
		if err := t.readUpTo(ctx, table, cut); err != nil {
			return nil, err
		}
		if err := t.settleProcessing(ctx, table); err != nil {
			return nil, err
		}
	}
	// The cursors, not the cut: a cut below where a table was already read leaves its cursor where it was.
	progress.Cut = make(map[string]int64, len(UsageTables()))
	for _, table := range UsageTables() {
		progress.Cut[table] = t.after[table]
	}
	return progress, nil
}

// readUnnumbered reads the rows of table that have no insert-order number, a page at a time, and adds each
// page as it is read. A table can hold millions of them, so only one page is held at once. The key of the last
// row added is kept, so a CatchUp retried after a failed read goes on from there and counts no row twice.
func (t *UsageTotals) readUnnumbered(ctx context.Context, table string) error {
	for !t.legacyRead[table] {
		queryStart := paceNow()
		rows, err := t.reader.ReadUnnumberedUsageRows(ctx, table, t.since, t.legacy[table])
		if err != nil {
			return err
		}
		if t.paced {
			paceWait(ctx, paceNow().Sub(queryStart))
		}
		t.add(table, rows)
		t.rows.Add(int64(len(rows)))
		for _, row := range rows {
			if row.Processing {
				if t.unnumbered[table] == nil {
					t.unnumbered[table] = make(map[string]bool)
				}
				t.unnumbered[table][row.ID] = false
			}
		}
		if len(rows) > 0 {
			last := rows[len(rows)-1]
			t.legacy[table] = UsageRowKey{Timestamp: last.Timestamp, ID: last.ID}
		}
		if int64(len(rows)) < UsageChunkSpan {
			t.legacyRead[table] = true
		}
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
	}
	return nil
}

// readUpTo reads table from the cursor up to cut. On a sparse cut it queues the part of the cut's last window
// it got through for the late sweep, whether or not the read finished.
func (t *UsageTotals) readUpTo(ctx context.Context, table string, cut *UsageCut) error {
	if cut.Sparse && cut.Seq[table] > 0 {
		defer func() { t.noteSparseCut(table, cut.Seq[table], t.after[table]) }()
	}
	for t.after[table] < cut.Seq[table] {
		queryStart := paceNow()
		rows, reached, err := t.reader.ReadUsageRows(ctx, table, t.after[table], cut.Seq[table], t.since)
		if err != nil {
			return err
		}
		if t.paced {
			paceWait(ctx, paceNow().Sub(queryStart))
		}
		t.add(table, rows)
		passed := reached - t.after[table]
		if cut.Sparse {
			passed = int64(len(rows))
			t.noteSeen(table, rows, seenFloor(cut.Seq[table]))
		}
		t.rows.Add(passed)
		t.after[table] = reached
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
	}
	return nil
}

// settleProcessing reads the rows of table that were processing when read, and adds the ones that are final now.
//
// A row the read does not return was deleted, such as by the log cleaner, or sits on a ClickHouse replica that
// has not received it yet. The two look the same, so the id stays pending, with the time it was first missing,
// until it has been missing for longer than ClickHouseLateWindow plus ClickHouseMaxClockSkew, the time the
// late sweep also allows a row to become readable. Then it counts nothing.
func (t *UsageTotals) settleProcessing(ctx context.Context, table string) error {
	pending := t.processing[table]
	if len(pending) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	rows, err := t.reader.ReadUsageRowsByID(ctx, table, ids)
	if err != nil {
		return err
	}
	t.lateSettled(table, rows)
	for _, row := range rows {
		delete(pending, row.ID)
	}
	now := time.Now()
	for id, missingSince := range pending {
		if missingSince.IsZero() {
			pending[id] = now
		} else if now.Sub(missingSince) > ClickHouseLateWindow+ClickHouseMaxClockSkew {
			delete(pending, id)
		}
	}
	if len(pending) == 0 {
		delete(t.processing, table)
	}
	t.add(table, rows)
	return nil
}

// lateSettled queues, for SweepLate to return, what rows that were set aside while processing and are final
// now owe the counters already retired. A read replica can still show a row processing after its request
// completed and charged the counter live, and then the counter's batch installed a value without that usage.
// Such a row's request ended before the counter's cut, which retiredUsage checks; a row whose request ended
// after the cut is a request that charged the counter itself after the thaw. A row read
// processing and unnumbered is left out: add charges the retired counters for it (see add). The caller passes
// rows it read by id or in a sweep, before it takes them out of the processing set.
func (t *UsageTotals) lateSettled(table string, rows []UsageRow) {
	pending := t.processing[table]
	var settled []UsageRow
	for _, row := range rows {
		if row.Processing {
			continue
		}
		if _, ok := pending[row.ID]; !ok {
			continue
		}
		if _, ok := t.unnumbered[table][row.ID]; ok {
			continue
		}
		settled = append(settled, row)
	}
	t.settled = append(t.settled, t.retiredUsage(settled)...)
}

// add adds final rows to their counters and sets processing rows aside. A final row whose id is set aside is
// no longer pending: an unnumbered ClickHouse row takes a new number when it completes, so a numbered read or
// a sweep can count it before settleProcessing reads it by id. The other way round, settleProcessing can count
// it first and a later read find it again at its new number, so a row read processing and unnumbered counts
// at its first final sighting only. That sighting also queues, for SweepLate, what the row owes the counters
// already retired: they stopped taking rows, so each of them missed it, unless its request ended after the
// counter's cut and charged it live (see retiredUsage). A counter retired after this sighting includes the row,
// so no later sighting charges it again. SweepLate and lateSettled leave these rows to add for that reason.
func (t *UsageTotals) add(table string, rows []UsageRow) {
	for _, row := range rows {
		if row.Processing {
			if t.processing[table] == nil {
				t.processing[table] = make(map[string]time.Time)
			}
			t.processing[table][row.ID] = time.Time{}
			continue
		}
		if counted, ok := t.unnumbered[table][row.ID]; ok {
			if counted {
				delete(t.unnumbered[table], row.ID)
				continue
			}
			t.unnumbered[table][row.ID] = true
			t.settled = append(t.settled, t.retiredUsage([]UsageRow{row})...)
		}
		if pending := t.processing[table]; pending != nil {
			delete(pending, row.ID)
			if len(pending) == 0 {
				delete(t.processing, table)
			}
		}
		if row.Cost != 0 {
			t.addTo(UsageBudget, row.BudgetIDs, &row)
		}
		if row.Tokens != 0 {
			t.addTo(UsageRateLimitTokens, row.RateLimitIDs, &row)
		}
		if row.Requests != 0 {
			t.addTo(UsageRateLimitRequests, row.RateLimitIDs, &row)
		}
		t.addToWindows(&row)
	}
}

// addTo adds a row to each named counter of a kind whose window the row falls in.
func (t *UsageTotals) addTo(kind UsageKind, ids []string, row *UsageRow) {
	counters, stamp := t.totals[kind], row.Timestamp.UnixNano()
	for _, id := range ids {
		if total, ok := counters[id]; ok && stamp >= total.since {
			total.value += row.valueFor(kind, total.excludeCachedReads)
			counters[id] = total
		}
	}
}

// Lag is how many rows have been numbered since the last CatchUp, across the tables: how far the cursor is
// behind the head of the logs. Gaps in the numbering make it an upper bound. Sparse numbers say nothing about
// the rows between them, so Lag is 0 there: one CatchUp reads up to the head, and the catch-up inside each
// batch's freeze reads the rest.
func (t *UsageTotals) Lag(ctx context.Context) (int64, error) {
	head, err := t.reader.GetUsageCut(ctx)
	if err != nil {
		return 0, err
	}
	if head.Sparse {
		return 0, nil
	}
	var lag int64
	for _, table := range UsageTables() {
		lag += max(head.Seq[table]-t.after[table], 0)
	}
	return lag, nil
}

// ExpectedRows is how many rows the first CatchUp is about to pass on a store with sparse numbers, where Lag
// cannot tell: the rows of every table that name a counter, from the oldest window start. sparse says the
// store's numbers are sparse. On a store with dense numbers, and once a CatchUp has run, rows is 0: Lag tells
// there. The count is for showing progress, so rows logged after it are not in it.
func (t *UsageTotals) ExpectedRows(ctx context.Context) (rows int64, sparse bool, err error) {
	head, err := t.reader.GetUsageCut(ctx)
	if err != nil {
		return 0, false, err
	}
	if !head.Sparse || t.started {
		return 0, head.Sparse, nil
	}
	for _, table := range UsageTables() {
		count, err := t.reader.CountUsageRows(ctx, table, t.since)
		if err != nil {
			return 0, true, err
		}
		rows += count
	}
	return rows, true, nil
}

// Value returns what the logs say a counter is for its window, and whether the counter is followed.
func (t *UsageTotals) Value(kind UsageKind, id string) (value float64, since time.Time, ok bool) {
	total, ok := t.totals[kind][id]
	return total.value, windowStart(total.since), ok
}

// Retire stops following a counter, so rows read from now on do not count for it and its entry is freed.
// On a store with sparse cuts it remembers the counter's window start, so a row the late sweep finds can still
// be charged to it, and the number each table was read up to, the cut its batch's value covers. A store with
// dense cuts never queues a sweep, so nothing is kept. The caller retires a counter right after the CatchUp
// whose value it installed, with no CatchUp in between.
func (t *UsageTotals) Retire(kind UsageKind, id string) {
	if total, ok := t.totals[kind][id]; ok && t.sparse {
		t.retired[kind][id] = retiredCounter{since: total.since, cut: maps.Clone(t.after), excludeCachedReads: total.excludeCachedReads}
	}
	delete(t.totals[kind], id)
}

// Rows is how many log rows the cursor has passed in all, including those of a CatchUp still running. It
// counts every row of the ranges read, not only the ones that name a counter.
func (t *UsageTotals) Rows() int64 { return t.rows.Load() }
