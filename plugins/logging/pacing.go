package logging

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/maximhq/bifrost/framework/logstore"
)

// Limits of the writer's recovery from transient store failures.
const (
	// writeRowRetention is the longest a row is kept from its admission: before
	// every attempt the writer drops the rows that would be older than this.
	writeRowRetention = 10 * time.Minute
	// writeStoreCallLimit caps one store call; an expired call is a failed
	// attempt and its rows stay outstanding.
	writeStoreCallLimit = 60 * time.Second
	// writeBackoffMin is the first pause after a transient failure.
	writeBackoffMin = 250 * time.Millisecond
	// writeBackoffMax is the longest pause; the pause doubles up to it.
	writeBackoffMax = 30 * time.Second
	// writeBackoffJitter is the fraction each pause varies by, either way.
	writeBackoffJitter = 0.2
)

// writerClock is the time source of admission times and recovery pauses.
type writerClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error // returns ctx.Err() when ctx ends first
}

// realWriterClock is the wall clock.
type realWriterClock struct{}

// Now returns the current time.
func (realWriterClock) Now() time.Time { return time.Now() }

// Sleep waits d, or until ctx ends.
func (realWriterClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// setWriterClock replaces the writer's clock; nil restores the real one. It is
// meant to be called before the plugin is used.
func (p *LoggerPlugin) setWriterClock(c writerClock) {
	p.clock = c
}

// writerNow returns the writer clock's time.
func (p *LoggerPlugin) writerNow() time.Time {
	if p.clock != nil {
		return p.clock.Now()
	}
	return time.Now()
}

// writerSleep waits d on the writer clock, or until ctx ends.
func (p *LoggerPlugin) writerSleep(ctx context.Context, d time.Duration) error {
	if p.clock != nil {
		return p.clock.Sleep(ctx, d)
	}
	return realWriterClock{}.Sleep(ctx, d)
}

// writePacer is the writer-wide backoff. It persists across batches while the
// store keeps failing transiently and resets on the first store call that
// persists a row. Only the goroutine running processBatch touches it (the
// writer, then the drain after the writer has exited).
type writePacer struct {
	step        time.Duration // current backoff step; 0 while the store is healthy
	nextAllowed time.Time     // earliest time of the next store attempt
}

// failed records a transient failure at now: the step doubles (from
// writeBackoffMin, up to writeBackoffMax) and the next attempt is allowed one
// jittered step later.
func (w *writePacer) failed(now time.Time) {
	if w.step == 0 {
		w.step = writeBackoffMin
	} else {
		w.step = min(2*w.step, writeBackoffMax)
	}
	jitter := 1 + writeBackoffJitter*(2*rand.Float64()-1)
	w.nextAllowed = now.Add(time.Duration(float64(w.step) * jitter))
}

// succeeded resets the backoff after a store call persisted a row.
func (w *writePacer) succeeded() {
	w.step = 0
	w.nextAllowed = time.Time{}
}

// pacedWrite writes rows (entries carries them, parallel slices) and, while
// the store fails transiently, retries the outstanding rows whole, paced by
// the writer-wide backoff: at most one attempt per backoff step whatever the
// ingress rate, and the first write of a batch also waits for the next allowed
// time. After every wait it checks cancellation and the migration lock again,
// and right before every attempt it drops, as dropped by age, the rows older
// than writeRowRetention by the writer clock, so no row is sent later than its
// retention plus one store call and none is dropped before its retention ends. Each store call runs under
// writeStoreCallLimit; an expired call is a failed attempt and its rows stay
// outstanding. A resumed write first waits out another node's migration lock.
// It returns the outstanding rows and their entries (rows dropped by age are
// settled and counted by dropAged), and the error that ended it: nil once written (or nothing is left), the
// parent's error when ctx ended (the rows go back to the drain), or an error
// that is not transient (a row-level error, a Postgres statement timeout) for
// the caller's split or per-row recovery.
func pacedWrite[T any](p *LoggerPlugin, ctx context.Context, kind string, rows []T, entries []*writeQueueEntry, write func(context.Context, []T) error) (left []T, leftEntries []*writeQueueEntry, err error) {
	for attempt := 0; ; attempt++ {
		waited := false
		if wait := p.pacer.nextAllowed.Sub(p.writerNow()); wait > 0 {
			if err := p.writerSleep(ctx, wait); err != nil {
				return rows, entries, err
			}
			waited = true
		}
		// After a wait or a failure, time, cancellation and the migration
		// lock are checked again before the attempt.
		if attempt > 0 || waited {
			p.awaitMigrationWindow(ctx)
			if err := ctx.Err(); err != nil {
				return rows, entries, err
			}
		}
		rows, entries = dropAged(p, rows, entries, p.writerNow())
		if len(rows) == 0 {
			return nil, nil, nil
		}
		callCtx, cancel := context.WithTimeout(ctx, writeStoreCallLimit)
		err = write(callCtx, rows)
		expiredCall := errors.Is(err, context.DeadlineExceeded) || callCtx.Err() == context.DeadlineExceeded
		cancel()
		switch {
		case err == nil:
			p.pacer.succeeded()
			return nil, nil, nil
		case ctx.Err() != nil:
			return rows, entries, ctx.Err()
		case !expiredCall && (!logstore.IsTransientWriteError(err) || logstore.IsPostgresStatementTimeoutError(err)):
			return rows, entries, err
		}
		p.pacer.failed(p.writerNow())
		p.logger.Warn("batch insert of %d %s entries failed transiently (attempt %d), retrying whole batch in about %s: %v", len(rows), kind, attempt+1, p.pacer.step, err)
	}
}

// dropAged removes from rows (and the parallel entries) the rows admitted
// more than writeRowRetention before at, and the rows whose entries are
// already settled (a relay update a store call confirmed) or cleared. Each
// expired entry is settled when its expiry is decided, counted once as
// dropped by age and in dropped_requests, so nothing later counts it again,
// and its payload is released (dropPayload). It compacts the slices in place
// and clears the slots it vacates, so no copy keeps a removed row reachable,
// and returns the rest. It allocates nothing.
func dropAged[T any](p *LoggerPlugin, rows []T, entries []*writeQueueEntry, at time.Time) (keptRows []T, keptEntries []*writeQueueEntry) {
	cutoff := at.Add(-writeRowRetention)
	var aged int64
	n := 0
	for i, entry := range entries {
		switch {
		case entry == nil || entry.settled.Load():
		case entry.admittedAt.Before(cutoff):
			if p.settle(entry) {
				aged++
				entry.dropPayload()
			}
		default:
			rows[n], entries[n] = rows[i], entry
			n++
		}
	}
	if n == len(entries) {
		return rows, entries
	}
	clear(rows[n:])
	clear(entries[n:])
	if aged > 0 {
		p.droppedRequests.Add(aged) // the total first: a reader never sees the subset above it
		p.admissionStats.droppedByAge.Add(aged)
		now := time.Now().UnixNano()
		if last := p.admissionStats.lastAgeWarn.Load(); now-last >= int64(refusalWarnInterval) && p.admissionStats.lastAgeWarn.CompareAndSwap(last, now) {
			p.logger.Warn("dropping %d log rows kept longer than %s while the store kept failing; further age drops are counted", aged, writeRowRetention)
		}
	}
	return rows[:n], entries[:n]
}
