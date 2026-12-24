package logstore

import (
	"context"
	"time"
)

// ClickHouseLateWindow is how long a ClickHouse row may take to become readable after it took its number: an
// insert on another replica, or a part a replica has not fetched yet. The sync reads each cut's last window
// again once the window has passed, and the ghost reader leaves the newest window for a later scan. Neither
// runs on the request path, so a generous window costs nothing there. It is a variable so a test can shorten it.
var ClickHouseLateWindow = 30 * time.Second

// ClickHouseMaxClockSkew is how far the clocks of the ClickHouse servers that insert logs may be apart. A
// snowflake carries the clock of the server that generated it, so a row inserted on a server whose clock is
// behind takes a number that far below the cut. The late sweep reaches back by this much on top of
// ClickHouseLateWindow. Keep the servers' clocks within it, with NTP: a row numbered further back than both
// together is never read again. The margin also covers a cut that runs ahead of its server's clock: a server
// moves its snowflake clock one millisecond ahead for every 4096 numbers it makes in one millisecond, so even a
// 100,000-row insert block leads by about 25 ms. It is a variable so a test can set it to 0.
var ClickHouseMaxClockSkew = 5 * time.Second

// lateSweep is a range of numbers of one table that is read again once due, for rows that were not readable
// when the range was first read.
type lateSweep struct {
	table    string
	from, to int64
	due      time.Time
}

// LateUsage is usage from a row that became readable after its counter was retired: the caller charges it.
// Window names a counter of a limit with windows, whose usage is WindowUsage; Kind, ID and Value are unset then.
type LateUsage struct {
	Kind  UsageKind
	ID    string
	Since time.Time
	Value float64

	Window UsageWindowKey
	WindowUsage
}

// lateSpan is how far below a cut the late sweep reaches, ClickHouseLateWindow plus ClickHouseMaxClockSkew,
// in snowflake numbers: milliseconds in the bits above the low 22.
func lateSpan() int64 { return (ClickHouseLateWindow + ClickHouseMaxClockSkew).Milliseconds() << 22 }

// seenFloor is how far below a cut the rows read are remembered: the late sweep's floor, less
// ClickHouseMaxClockSkew more, since a later cut from a server whose clock is behind can be that much lower and
// queue a sweep that reaches back that far.
func seenFloor(cut int64) int64 {
	return lateSweepFloor(cut) - ClickHouseMaxClockSkew.Milliseconds()<<22
}

// lateSweepFloor is the exclusive floor of a window that reaches back lateSpan from cut. It sits just below
// the first millisecond the window covers, so every row numbered in that millisecond is above it, whatever its
// low 22 bits.
func lateSweepFloor(cut int64) int64 { return cut&^(1<<22-1) - lateSpan() - 1 }

// noteSparseCut queues the part of a sparse cut's last window that the read got through, up to reached, to be
// read again once the window has passed. The sweep waits ClickHouseLateWindow plus ClickHouseMaxClockSkew, the
// span its floor reaches back, so a row from a server whose clock differs has as long to show up. A read that failed partway still queues the part it passed: a retry
// starts at reached, so nothing else reads those numbers again.
func (t *UsageTotals) noteSparseCut(table string, cut, reached int64) {
	floor := lateSweepFloor(cut)
	t.lateFloor[table] = floor
	if reached <= floor {
		return
	}
	t.sweeps = append(t.sweeps, lateSweep{table: table, from: floor, to: reached, due: time.Now().Add(ClickHouseLateWindow + ClickHouseMaxClockSkew)})
}

// noteSeen remembers the rows numbered above floor, which a sweep of a window from floor could read again.
// Rows further back are never read again, so they are not held.
func (t *UsageTotals) noteSeen(table string, rows []UsageRow, floor int64) {
	if t.seen[table] == nil {
		t.seen[table] = make(map[string]int64)
	}
	for _, row := range rows {
		if row.Number > floor {
			t.seen[table][row.ID] = row.Number
		}
	}
}

// SweepLate reads again the windows queued by sparse cuts that are due, or all of them when wait is set,
// waiting until each is due. A row found now that was not read before was not readable then. Its usage is
// added to the counters still followed, which a later batch sets, and returned for the counters already
// retired, which the caller charges, since a retired counter moves on its own after its batch. A row still
// processing is set aside like one CatchUp reads: the next CatchUp's settling adds it to the counters still
// followed, and a retired counter is charged by the request itself when it finishes. It returns nothing for
// stores whose cuts are not sparse.
//
// A row is returned for a retired counter only if its request ended no later than the cut the counter was
// retired at. A late row's request ended, and its usage was in the logs, before that cut, so the counter's
// installed value missed it. A row whose request ended after the cut is usage the request charged on the
// counter itself: a request that had not taken its in-flight ticket before the cut waits for the counter's
// thaw, then charges it live and writes its final row, which keeps its number and may still fall in a sweep
// window. The end time is the row's timestamp plus its latency, which a later re-insert of the row, such as
// the hybrid store's has_object update, leaves as it was, while it moves the row's version past the cut. A row
// with no latency, such as an aggregate job row stamped when the job settled, ended at its timestamp. The end
// time comes from a different clock than the cut, so a request that ended within ClickHouseMaxClockSkew of the
// cut can be put on the wrong side.
//
// A row that was set aside while processing and is final now settles here or in a CatchUp. If its request
// ended no later than a retired counter's cut, its usage is returned for that counter too (see lateSettled).
// SweepLate returns those found by a CatchUp since the last call first. With wait set, the call is the run's
// last, so after the windows it also reads the rows still set aside by id, as a CatchUp would.
//
// On an error it still returns the charges it found before the error, and the caller must charge them: those
// rows are marked seen, so no later call returns them again. The windows not read yet stay queued, the one the
// error stopped from the chunk that failed, and a later call reads them.
func (t *UsageTotals) SweepLate(ctx context.Context, wait bool) ([]LateUsage, error) {
	late := t.settled
	t.settled = nil
	var keep []lateSweep
	for i, sweep := range t.sweeps {
		if wait {
			select {
			case <-ctx.Done():
				t.sweeps = append(keep, t.sweeps[i:]...)
				return late, context.Cause(ctx)
			case <-time.After(time.Until(sweep.due)):
			}
		} else if time.Now().Before(sweep.due) {
			keep = append(keep, sweep)
			continue
		}
		for after := sweep.from; after < sweep.to; {
			rows, reached, err := t.reader.ReadUsageRows(ctx, sweep.table, after, sweep.to, t.since)
			if err != nil {
				// The window resumes at the last chunk read, so a retry does not spend its time on the chunks
				// before it again.
				resume := sweep
				resume.from = after
				t.sweeps = append(append(keep, resume), t.sweeps[i+1:]...)
				return late, err
			}
			var found, settling []UsageRow
			for _, row := range rows {
				if _, ok := t.seen[sweep.table][row.ID]; ok {
					// A row read before and set aside while processing settles now if it is final.
					if _, pending := t.processing[sweep.table][row.ID]; pending && !row.Processing {
						settling = append(settling, row)
					}
					continue
				}
				found = append(found, row)
			}
			t.lateSettled(sweep.table, settling)
			t.add(sweep.table, settling)
			t.noteSeen(sweep.table, found, sweep.from)
			// A row read processing and unnumbered may already have been counted by settling it by id, and
			// only add knows whether it still counts, so add charges the retired counters for it, once.
			var missed []UsageRow
			for _, row := range found {
				if _, ok := t.unnumbered[sweep.table][row.ID]; !ok {
					missed = append(missed, row)
				}
			}
			// add sets a processing row aside for the next settling, as it does for the rows CatchUp reads.
			t.add(sweep.table, found)
			t.rows.Add(int64(len(found)))
			late = append(late, t.settled...)
			t.settled = nil
			late = append(late, t.retiredUsage(missed)...)
			after = reached
		}
	}
	t.sweeps = keep
	t.pruneSeen()
	// A row set aside while processing whose number is older than every window, from a request that started
	// long before the cut, is read by id only in a CatchUp. The final sweep has waited out the late window, so
	// the rows of requests that completed before the last cut are readable by now, and it reads them by id here.
	if wait && t.sparse {
		for _, table := range UsageTables() {
			err := t.settleProcessing(ctx, table)
			late = append(late, t.settled...)
			t.settled = nil
			if err != nil {
				return late, err
			}
		}
	}
	return late, nil
}

// Pending says whether windows are still queued for SweepLate, or charges from rows that settled late are
// waiting for it.
func (t *UsageTotals) Pending() bool { return len(t.sweeps) > 0 || len(t.settled) > 0 }

// retiredUsage is the usage of rows for counters that were retired, in each counter's window.
func (t *UsageTotals) retiredUsage(rows []UsageRow) []LateUsage {
	var out []LateUsage
	for _, row := range rows {
		if row.Processing {
			continue
		}
		stamp := row.Timestamp.UnixNano()
		charge := func(kind UsageKind, ids []string) {
			for _, id := range ids {
				retired, ok := t.retired[kind][id]
				if !ok || stamp < retired.since {
					continue
				}
				// A row whose request ended after the counter's cut was charged live (see SweepLate).
				if row.End != 0 && row.End > retired.cut[row.Table]>>22 {
					continue
				}
				out = append(out, LateUsage{Kind: kind, ID: id, Since: windowStart(retired.since), Value: row.valueFor(kind, retired.excludeCachedReads)})
			}
		}
		if row.Cost != 0 {
			charge(UsageBudget, row.BudgetIDs)
		}
		if row.Tokens != 0 {
			charge(UsageRateLimitTokens, row.RateLimitIDs)
		}
		if row.Requests != 0 {
			charge(UsageRateLimitRequests, row.RateLimitIDs)
		}
		out = append(out, t.windows.retired(&row)...)
	}
	return out
}

// pruneSeen forgets rows no queued or future sweep reads: a future sweep starts above its table's latest floor.
func (t *UsageTotals) pruneSeen() {
	for table, ids := range t.seen {
		// A later cut can be up to ClickHouseMaxClockSkew lower and sweep from that much further back, so the
		// rows of that span stay remembered.
		limit := t.lateFloor[table] - ClickHouseMaxClockSkew.Milliseconds()<<22
		for _, sweep := range t.sweeps {
			if sweep.table == table {
				limit = min(limit, sweep.from)
			}
		}
		for id, number := range ids {
			if number <= limit {
				delete(ids, id)
			}
		}
	}
}
