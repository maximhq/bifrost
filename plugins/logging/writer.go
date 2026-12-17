package logging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

const (
	// pendingLogTTL is the maximum idle gap (time since the last chunk/activity)
	// a pending log entry can sit in memory before cleanup reclaims it. It is an
	// idle timeout, not a total-lifetime cap: actively-streaming requests refresh
	// their LastActivity on every chunk (see PostLLMHook), so a long-running stream
	// is never evicted mid-flight. Matches the 30-minute window used by
	// cleanupOldProcessingLogs so the two reapers agree on what "stale" means.
	pendingLogTTL = 15 * time.Minute
	// cleanupDrainTimeout caps how long Cleanup spends draining the write queue
	// itself. Matches the outer server shutdown budget at server.go:1596 so the
	// logging plugin can fully drain in the worst case; remaining entries beyond
	// the deadline are dropped so the process is never wedged on a slow store.
	cleanupDrainTimeout = 30 * time.Second
	// drainWriteAttempts is how many times Cleanup's drain sends a batch whose
	// failure was transient (connection lost, statement timeout, server
	// shutting down) before counting it as dropped: the drain has its own short
	// deadline, so it keeps this short policy instead of the writer's paced
	// recovery (pacedWrite). The per-row fallback is skipped for these: it
	// cannot succeed either and only multiplies the failed statements by the
	// batch size.
	drainWriteAttempts = 3
	// drainWriteBackoff is the drain's pause before its second attempt; it
	// doubles on each further attempt, so three attempts wait 250ms + 500ms.
	drainWriteBackoff = 250 * time.Millisecond
	// realtimeRequeueAttempts is how many times a transcript correction whose
	// turn is not written yet is tried, going back to the queue in between,
	// before it is dropped.
	realtimeRequeueAttempts = 3
	// maxInitialBatchCapacity caps the batch slice the writer allocates up front,
	// so a large max_batch_size does not reserve its whole slice at boot.
	maxInitialBatchCapacity = 1024
)

var (
	// maintenancePollInterval is how often a paused batchWriter re-checks the
	// logstore migration lock (see awaitMigrationWindow). A var so tests can
	// shrink it.
	maintenancePollInterval = time.Second
	// maintenanceMaxPause caps one pause. A lock that outlives it (a very long
	// backfill step, or a crashed migrator whose session a proxy keeps alive)
	// must not stall log writes forever, so after the cap the writer flushes
	// anyway, which is exactly what it did before the gate existed.
	maintenanceMaxPause = 2 * time.Minute
)

// PendingLogData holds PreLLMHook input data until PostLLMHook fires.
// Stored in pendingLogs sync.Map keyed by requestID.
type PendingLogData struct {
	RequestID          string
	ParentRequestID    string
	Timestamp          time.Time
	FallbackIndex      int
	Status             string
	RoutingEnginesUsed []string
	InitialData        *InitialLogData
	CreatedAt          time.Time // For cleanup of stale entries
	// LastActivity is the unix-nano timestamp of the most recent PostLLMHook
	// activity (e.g. each streaming chunk). cleanupStalePendingLogs evicts on
	// idle time using this value, so long-running streams that keep producing
	// chunks are not reaped before they finish. Atomic because the cleanup
	// goroutine reads it concurrently with per-chunk PostLLMHook writes.
	LastActivity atomic.Int64
	// Live is set for a GPT Live session's row: what its units have folded into it so far.
	Live             *liveSessionState
	ProvisionalInput bool           // Input captured before the virtual key's or project's content decision was known
	ContentPolicy    *contentPolicy // Content policy resolved in PreLLMHook; nil means the global policy
	EvictionAttempts int            // Sweeps that could not queue this entry's partial row
	EvictedPartial   bool           // PostLLMHook stub for an already-evicted request; reconciles by UPDATE
}

// pendingInjectEntries wraps a slice of log entries so it can be used with sync.Map.
// The mutex protects concurrent appends to the entries slice within the same traceID.
type pendingInjectEntries struct {
	mu        sync.Mutex
	entries   []*logstore.Log
	windows   []rowWindow // parallel to entries: each row's attempt window, if measured
	createdAt time.Time
	// drained is set by Inject under mu once entries has been handed to the write
	// queue. A storeOrEnqueueEntry that appends after that point would be writing
	// into a slice nobody reads again; it writes directly instead.
	drained bool
}

// rowWindow is a parked row's attempt window; ok is false when none was measured.
type rowWindow struct {
	window schemas.AttemptWindow
	ok     bool
}

// pendingAgentInjectEntries is the Agent analogue of pendingInjectEntries: request
// rows parked by PostA2AHook until Inject backfills authoritative latency
// numbers from the completed trace.
type pendingAgentInjectEntries struct {
	mu        sync.Mutex
	entries   []*logstore.AgentLog
	createdAt time.Time
	// drained is set by injectAgentEntries under mu once entries has been handed
	// to the write queue; a late park writes directly instead.
	drained bool
}

// pendingRelayInjectEntries is the Relay analogue of pendingAgentInjectEntries: the row parked by
// PostRelayHook until Inject backfills upstream, overhead and the breakdown from the completed trace.
type pendingRelayInjectEntries struct {
	mu        sync.Mutex
	entries   []relayInjectEntry
	createdAt time.Time
	drained   bool
}

// relayLogUpdate reconciles a relay row persisted as processing at eviction: the output columns
// PostRelayHook set, keyed by database name, applied through store.UpdateRelayLog after the
// batch's inserts, as a log update reconciles an evicted LLM partial.
type relayLogUpdate struct {
	id      string
	updates map[string]any
}

// writeQueueEntry is an entry pushed to the batch write queue.
// Exactly one insert, partial update, transcript correction, MCP log or agent log is set.
type writeQueueEntry struct {
	realtimeInput     *realtimeInputUpdate
	log               *logstore.Log
	logUpdate         *logstore.Log
	mcpLog            *logstore.MCPToolLog
	agentLog          *logstore.AgentLog
	endpointLog       *logstore.RelayLog
	endpointLogUpdate *relayLogUpdate
	callback          func(entry *logstore.Log)
	mcpCallback       func(entry *logstore.MCPToolLog)
	charge            int         // bytes the entry keeps alive, computed once when it is admitted (chargeWriteQueueEntry)
	reconcileOnly     bool        // an agent row a store call confirmed, handed to the drain for its reconciliation only
	stripped          string      // names of the fields cleared at admission because they could not be sized; counted once it is queued
	strippedCounted   bool        // the row is already counted as unsizable (countStripped)
	capacityStripped  bool        // a parked row already stripped and counted for capacity (stripForCapacity)
	oversizeStripped  string      // the content reserveOrStrip cleared from a row larger than the byte limit
	allowance         int         // bytes reserved for a parked row's verdict growth beyond its charge (verdictGrowthAllowance)
	admittedAt        time.Time   // writer-clock time of admission; the row's retention runs from it
	settled           atomic.Bool // set once the entry ended (written, dropped, swept); its charge is released then
}

// dropPayload releases what the entry carries once it settled without being
// written (dropped by age), so the writer's remaining references to the entry
// keep none of its payload.
func (e *writeQueueEntry) dropPayload() {
	e.realtimeInput, e.log, e.logUpdate, e.mcpLog, e.agentLog = nil, nil, nil, nil, nil
	e.endpointLog, e.endpointLogUpdate, e.callback, e.mcpCallback = nil, nil, nil, nil
}

// batchWriter is the single writer goroutine that drains the write queue
// and processes entries in batched transactions.
func (p *LoggerPlugin) batchWriter() {
	defer p.wg.Done()

	writerConfig := p.writerConfig
	batchInterval, err := time.ParseDuration(writerConfig.BatchInterval)
	if err != nil {
		batchInterval = 5 * time.Second
	}

	batch := make([]*writeQueueEntry, 0, min(writerConfig.MaxBatchSize, maxInitialBatchCapacity))
	batchByteTarget := p.batchByteTarget()
	batchBytes := 0
	timer := time.NewTimer(batchInterval)
	timer.Stop()
	timerRunning := false

	// carry holds entries a flush could not write because batchCtx ended
	// mid-write. They are handed to Cleanup with the unflushed batch so the
	// drain, which has its own deadline, writes them instead of losing them.
	var carry []*writeQueueEntry

	flush := func() {
		if timerRunning {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerRunning = false
		}
		// Hold the batch while another node runs schema migrations. The queue
		// keeps buffering behind us (and drops when full, as always); nothing is
		// written until the lock clears, the pause cap passes, or Cleanup cancels.
		p.awaitMigrationWindow(p.batchCtx)
		if p.batchCtx.Err() != nil {
			// Cancelled during the pause: leave the batch intact so the caller's
			// handoff hands it to Cleanup's drain instead of writing it here.
			return
		}
		carry = append(carry, p.safeProcessBatch(p.batchCtx, batch)...)
		clear(batch)
		batch = batch[:0]
		batchBytes = 0
	}

	// handoff parks everything this goroutine still owns in recoveredBatch
	// and signals Cleanup, which owns the drain budget from this point on.
	handoff := func() {
		p.recoveredBatch = append(carry, batch...)
		close(p.batchWriterDone)
	}

	// add puts entry in the batch. A non-empty batch the entry would carry
	// past the byte target is flushed first, so a batch stays under the target
	// unless one row alone is larger; a batch the entry fills is flushed after.
	// It reports whether a flush ran, and false in ok when batchCtx ended,
	// with the entry kept for the handoff.
	add := func(entry *writeQueueEntry) (flushed, ok bool) {
		size := estimateWriteQueueEntrySize(entry)
		if len(batch) > 0 && batchBytes+size > batchByteTarget {
			flush()
			flushed = true
		}
		batch = append(batch, entry)
		batchBytes += size
		if p.batchCtx.Err() != nil {
			return flushed, false
		}
		if len(batch) >= writerConfig.MaxBatchSize || batchBytes >= batchByteTarget {
			flush()
			return true, p.batchCtx.Err() == nil
		}
		return flushed, true
	}

	for {
		select {
		case entry, ok := <-p.writeQueue:
			if !ok {
				// Channel closed - flush remaining batch and exit. Nobody drains
				// after this point, so anything the flush could not write is lost.
				p.dropEntries(p.safeProcessBatch(p.batchCtx, batch))
				return
			}
			if _, ok := add(entry); !ok {
				// Cancelled during the flush: do not race the Done case below
				// against a still-busy queue, hand off now.
				handoff()
				return
			}
			if len(batch) > 0 && !timerRunning {
				timer.Reset(batchInterval)
				timerRunning = true
			}

		case <-p.writerWake:
			// A producer was refused at the byte limit: flush what is held now
			// instead of waiting for the batch to fill or the timer to fire.
			// What is already queued joins the batch first, without blocking,
			// until a flush runs, so the flush writes a full batch rather than
			// the few rows taken before the wake. A flush the fill ran leaves the
			// row that closed it (by bytes) to start the next batch, which waits
			// for the timer or more rows instead of being written alone.
			p.takeWake()
			filled := false
		fill:
			for {
				select {
				case entry, ok := <-p.writeQueue:
					if !ok {
						p.dropEntries(p.safeProcessBatch(p.batchCtx, batch))
						return
					}
					flushed, live := add(entry)
					if !live {
						handoff()
						return
					}
					if flushed {
						filled = true
						break fill
					}
				default:
					break fill
				}
			}
			if filled {
				if len(batch) > 0 && !timerRunning {
					timer.Reset(batchInterval)
					timerRunning = true
				}
			} else if len(batch) > 0 {
				flush()
				if p.batchCtx.Err() != nil {
					handoff()
					return
				}
			}

		case <-timer.C:
			timerRunning = false
			if len(batch) > 0 {
				flush()
				if p.batchCtx.Err() != nil {
					handoff()
					return
				}
			}

		case <-p.batchCtx.Done():
			// Cleanup is taking over: hand the local batch back via
			// recoveredBatch, signal exit, and return without touching the
			// store. Cleanup owns the drain budget from this point on.
			handoff()
			return
		}
	}
}

// migrationInProgress reports whether the store says another node holds the
// logstore migration lock. A store without a MaintenanceGate never pauses.
func (p *LoggerPlugin) migrationInProgress(ctx context.Context) bool {
	return logstore.MigrationInProgressFor(ctx, p.store)
}

// awaitMigrationWindow blocks the batchWriter while a migration is in progress.
// Every statement this process sends to the logs table during that window queues
// behind the migrator's pending ALTER TABLE, and once the ALTER is queued every
// later statement from every node queues behind it: the migration takes longer
// and the pool drains. Holding the batch keeps this node out of that queue so the
// DDL completes in milliseconds. It polls every maintenancePollInterval, gives up
// after maintenanceMaxPause (and then stays given up, via maintenanceCapSpent,
// until the lock is seen released), and returns at once when ctx ends so
// Cleanup's handoff is never delayed. While paused, writerPaused is set so the enqueue
// paths can attribute their drops to the migration window.
func (p *LoggerPlugin) awaitMigrationWindow(ctx context.Context) {
	if !p.migrationInProgress(ctx) {
		if p.maintenanceCapSpent.Swap(false) {
			p.logger.Info("logstore migration lock released; log writes are no longer being forced past the pause cap")
		}
		return
	}
	if p.maintenanceCapSpent.Load() {
		// This migration window already cost its maximum pause. Pausing again for
		// every batch would throttle the writer to one batch per cap while the
		// lock stays held, so keep writing until the lock is seen released.
		return
	}
	p.writerPaused.Store(true)
	defer p.writerPaused.Store(false)
	started := time.Now()
	dropsBefore := p.droppedDuringMaintenance.Load()
	p.logger.Warn("logstore migration lock is held by another node; pausing log writes (queue capacity %d, max pause %s)",
		p.writerConfig.WriteQueueCapacity, maintenanceMaxPause)
	timer := time.NewTimer(maintenancePollInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !p.migrationInProgress(ctx) {
			p.logger.Info("logstore migration lock released; resuming log writes after %s (%d entries dropped during the pause)",
				time.Since(started).Round(time.Millisecond), p.droppedDuringMaintenance.Load()-dropsBefore)
			return
		}
		if time.Since(started) >= maintenanceMaxPause {
			p.maintenanceCapSpent.Store(true)
			p.logger.Warn("logstore migration lock still held after %s; resuming log writes anyway until it clears (%d entries dropped during the pause)",
				maintenanceMaxPause, p.droppedDuringMaintenance.Load()-dropsBefore)
			return
		}
		timer.Reset(maintenancePollInterval)
	}
}

// countDrop records one entry dropped at enqueue time, attributing it to the
// migration window as well when the writer is paused for one.
func (p *LoggerPlugin) countDrop() {
	p.droppedRequests.Add(1)
	if p.writerPaused.Load() {
		p.droppedDuringMaintenance.Add(1)
	}
}

// safeProcessBatch wraps processBatch with panic recovery so a single
// bad entry cannot kill the batchWriter goroutine. ctx bounds every store call,
// retry and split inside processBatch: batchWriter passes p.batchCtx so Cleanup
// stops them promptly, drainPending passes its own deadline context. It returns
// the entries processBatch could not write because ctx ended; a recovered panic
// returns none: the entries of the batch still owned are settled and counted as
// dropped, each once.
func (p *LoggerPlugin) safeProcessBatch(ctx context.Context, batch []*writeQueueEntry) (unwritten []*writeQueueEntry) {
	defer func() {
		if r := recover(); r != nil {
			p.logger.Error("panic in batch writer processBatch (recovered, %d entries in the batch): %v", len(batch), r)
			p.dropEntries(batch)
			unwritten = nil
		}
	}()
	return p.processBatch(ctx, batch)
}

// retryTransientBatch is the drain's short policy: it runs write and, while it
// fails with a transient error (see logstore.IsTransientWriteError), retries
// the whole batch up to drainWriteAttempts times with doubling backoff. It returns the last error;
// the caller decides what a persistent failure means for the rows. A Postgres
// statement timeout is returned at once without retrying, because the same
// statement under the same statement_timeout will time out again and the caller
// recovers by splitting instead. Any non-transient error is also returned at once so
// the caller can isolate the offending row. The wait runs on the writer clock
// and aborts when ctx is done; no attempt starts once ctx has ended.
func (p *LoggerPlugin) retryTransientBatch(ctx context.Context, size int, kind string, write func() error) error {
	backoff := drainWriteBackoff
	var err error
	for attempt := 1; attempt <= drainWriteAttempts; attempt++ {
		err = write()
		if err == nil || !logstore.IsTransientWriteError(err) || logstore.IsPostgresStatementTimeoutError(err) {
			return err
		}
		if attempt == drainWriteAttempts {
			break
		}
		p.logger.Warn("batch insert of %d %s entries failed transiently (attempt %d/%d), retrying whole batch in %s: %v", size, kind, attempt, drainWriteAttempts, backoff, err)
		// A wait that returns as ctx ends sends nothing more: the wait and
		// the cancellation can be ready together.
		if p.writerSleep(ctx, backoff) != nil || ctx.Err() != nil {
			p.logger.Warn("batch insert of %d %s entries abandoned, batch writer context done: %v", size, kind, err)
			return err
		}
		backoff *= 2
	}
	p.logger.Warn("batch insert of %d %s entries failed after %d attempts: %v", size, kind, drainWriteAttempts, err)
	return err
}

// writeWithRecovery writes entries as one batch and recovers from failure by
// error class. ctx is the context every store call runs under, so Cleanup's
// cancel or the drain deadline interrupts a blocked write instead of waiting on
// it. Entries that could not be written because ctx ended are reported
// interrupted, not dropped: the caller hands them to whoever owns the next
// context (the drain after batchWriter is cancelled), and re-inserting them is
// idempotent.
//
//   - Postgres statement timeout (SQLSTATE 57014): the batch is split in half and each
//     half written the same way, down to single rows, so a batch that is too
//     large for statement_timeout still lands; a single row that times out is
//     dropped.
//   - any other transient error (connection lost, server shutting down, lock
//     timeout, SQLite busy/locked, ClickHouse overload): the writer retries the
//     outstanding rows whole under its paced recovery (pacedWrite) until they
//     are written or age out; the drain retries them whole drainWriteAttempts
//     times (retryTransientBatch) and then drops them. Per-row retries cannot
//     succeed against the same outage, and on SQLite each one would wait out
//     busy_timeout on the same writer lock.
//   - anything else: the existing per-row fallback, perRow, isolates the bad
//     row so one poisoned entry does not drop its neighbours. perRow reports
//     the row's outcome: persisted, dropped (and counted), or interrupted
//     because ctx ended before the row was settled.
//
// done receives the outcome of each queue entry when the store call that
// decided it returns (persisted, dropped, or interrupted and to be handed
// back), with the rows those entries carry, so the caller settles entries as
// they end and runs callbacks and follow-up work only for the rows a store
// call confirmed. Outcomes belong to queue entries, not rows: one row carried
// by two entries settles both. A row dropped after an ambiguous failure may
// still exist in the database. Rows dropped by age are settled and counted
// where their expiry is decided (dropAged).
//
// rows and queued (the entries that carry them) are parallel slices.
func writeWithRecovery[T any](p *LoggerPlugin, ctx context.Context, kind string, rows []T, queued []*writeQueueEntry, write func(context.Context, []T) error, perRow func(context.Context, T) rowOutcome, done func([]T, []*writeQueueEntry, rowOutcome)) {
	if len(rows) == 0 {
		return
	}
	allRows, allQueued := rows, queued
	var err error
	if p.draining.Load() {
		// The drain checks age before each of its attempts too.
		err = p.retryTransientBatch(ctx, len(rows), kind, func() error {
			rows, queued = dropAged(p, rows, queued, p.writerNow())
			if len(rows) == 0 {
				return nil
			}
			return write(ctx, rows)
		})
	} else {
		rows, queued, err = pacedWrite(p, ctx, kind, rows, queued, write)
	}
	if err != nil {
		// Recover only the rows still outstanding: a store call may have
		// confirmed some of them (relay updates are confirmed one by one), and
		// some may have aged out.
		rows, queued = dropAged(p, rows, queued, p.writerNow())
		if len(rows) == 0 {
			return
		}
	}
	switch {
	case err == nil:
		// Written, or every row aged out: the entries still owned were persisted.
		done(allRows, allQueued, rowPersisted)
	case ctx.Err() != nil:
		// The write was interrupted, not refused: hand the rows back whole.
		p.logger.Warn("batch insert of %d %s entries interrupted (%v), handing them back for the drain", len(rows), kind, ctx.Err())
		done(rows, queued, rowInterrupted)
	case logstore.IsPostgresStatementTimeoutError(err):
		if len(rows) == 1 {
			p.logger.Warn("batch insert of %d %s entries timed out and cannot be split further, dropping: %v", len(rows), kind, err)
			done(rows, queued, rowDropped)
			return
		}
		mid := len(rows) / 2
		p.logger.Warn("batch insert of %d %s entries hit statement_timeout, splitting into %d + %d: %v", len(rows), kind, mid, len(rows)-mid, err)
		for _, half := range [][2]int{{0, mid}, {mid, len(rows)}} {
			writeWithRecovery(p, ctx, kind, rows[half[0]:half[1]], queued[half[0]:half[1]], write, perRow, done)
		}
	case logstore.IsTransientWriteError(err):
		p.logger.Warn("batch insert of %d %s entries dropped after transient store failure (per-row retry cannot help): %v", len(rows), kind, err)
		done(rows, queued, rowDropped)
	default:
		p.logger.Warn("batch insert failed for %d %s entries, falling back to individual inserts: %v", len(rows), kind, err)
		for i := range rows {
			if ctx.Err() != nil {
				done(rows[i:], queued[i:], rowInterrupted)
				return
			}
			done(rows[i:i+1], queued[i:i+1], writeRow(p, ctx, kind, rows[i:i+1], queued[i:i+1], write, perRow))
		}
	}
}

// writeRow writes one row of a batch that failed with a row-level error,
// through the same path as a batch: paced, capped and age-checked
// (pacedWrite) in the writer, retried drainWriteAttempts times with an age
// check before each attempt in the drain. A transient failure is retried,
// never a reason to drop the row in the writer, and a written row resets the
// backoff. Only an error that is not transient hands the row to perRow, the
// last resort, which isolates it (and may strip its payload) under
// writeStoreCallLimit. The row's age is checked again right before perRow and
// before its stripped salvage (lastResortAged), so a row that aged out during
// the call before is dropped by age once and nothing more is sent for it. A transient failure there, or the call cap expiring,
// sends the row back through the same recovery; the drain waits
// drainWriteBackoff before the next round, doubled each round, and gives up
// after drainWriteAttempts rounds.
func writeRow[T any](p *LoggerPlugin, ctx context.Context, kind string, row []T, queued []*writeQueueEntry, write func(context.Context, []T) error, perRow func(context.Context, T) rowOutcome) rowOutcome {
	entry, target := queued[0], row[0]
	// A row given up on after a failed call may have aged out during it: it
	// is dropped by age then (dropAged settles and counts it), otherwise the
	// caller counts a generic drop.
	dropped := func() rowOutcome {
		dropAged(p, row, queued, p.writerNow())
		return rowDropped
	}
	for round := 1; ; round++ {
		var err error
		if p.draining.Load() {
			err = p.retryTransientBatch(ctx, 1, kind, func() error {
				row, queued = dropAged(p, row, queued, p.writerNow())
				if len(row) == 0 {
					return nil
				}
				return write(ctx, row)
			})
		} else {
			row, queued, err = pacedWrite(p, ctx, kind, row, queued, write)
		}
		switch {
		case entry.settled.Load():
			return rowDropped // aged out: settled and counted by dropAged
		case err == nil:
			return rowPersisted
		case ctx.Err() != nil:
			return rowInterrupted
		case logstore.IsTransientWriteError(err) && !logstore.IsPostgresStatementTimeoutError(err):
			p.logger.Warn("individual insert of a %s entry dropped after transient store failures: %v", kind, err)
			return dropped()
		}
		// The row may have aged out during the call that failed.
		if row, queued = dropAged(p, row, queued, p.writerNow()); entry.settled.Load() {
			return rowDropped
		}
		outcome := func() rowOutcome {
			// Cleared and cancelled on every exit, a panic in perRow
			// included, so the writer keeps no reference to the entry and
			// no capped context once the call ends.
			callCtx, cancel := context.WithTimeout(ctx, writeStoreCallLimit)
			defer cancel()
			p.lastResort = entry
			defer func() { p.lastResort = nil }()
			return perRow(callCtx, target)
		}()
		switch {
		case outcome == rowPersisted:
			p.pacer.succeeded()
			return outcome
		case outcome == rowDropped:
			return dropped()
		case outcome != rowRetry:
			return outcome
		case ctx.Err() != nil:
			return rowInterrupted
		case p.draining.Load() && round >= drainWriteAttempts:
			p.logger.Warn("individual insert of a %s entry kept failing transiently in the drain, dropping it", kind)
			return dropped()
		}
		p.pacer.failed(p.writerNow())
		// The drain spaces its rounds as retryTransientBatch spaces its
		// attempts; a wait the drain's context ends leaves the row owned, also
		// when the wait returned as the context ended.
		if p.draining.Load() && (p.writerSleep(ctx, drainWriteBackoff<<(round-1)) != nil || ctx.Err() != nil) {
			return rowInterrupted
		}
	}
}

// rowSettler ends one kind's queue entries as their outcomes become known,
// each when its store call returns, so a later call that panics finds the
// confirmed and dropped ones already settled. Entries of persisted rows are
// ended (endEntry, running their callback) or, with keep, collected in
// persisted for the caller to end; entries of dropped rows are settled with no
// callback and counted once each in dropped_requests; entries of interrupted
// rows are added to held and stay owned. An outcome for an entry already
// settled or held is ignored. Once an entry of a subset is settled, every
// reference the writer keeps to it and its row (the batch, the kind's lists
// and the slices of the call that reported it) is cleared, so its memory can
// be collected while the rest of the kind is still being written.
type rowSettler[T comparable] struct {
	p         *LoggerPlugin
	entries   []*writeQueueEntry // parallel to rows
	rows      []T
	batch     []*writeQueueEntry
	held      map[*writeQueueEntry]struct{}
	keep      bool
	persisted []*writeQueueEntry
	position  map[*writeQueueEntry]int // entry to position in entries, built on the first outcome for a subset
	cursor    int                      // batch position after the last entry cleared from it
}

// done applies outcome to queued, the entries carrying rows.
func (k *rowSettler[T]) done(rows []T, queued []*writeQueueEntry, outcome rowOutcome) {
	whole := len(queued) == len(k.entries) && len(queued) > 0 && &queued[0] == &k.entries[0]
	var lost int64
	for i, entry := range queued {
		if entry == nil {
			continue // cleared once settled
		}
		if _, held := k.held[entry]; held {
			continue
		}
		switch {
		case entry.settled.Load():
			// Ended by another path (dropped by age before its last resort):
			// only its slot is left to clear.
		case outcome == rowPersisted:
			if k.keep {
				k.persisted = append(k.persisted, entry)
			} else {
				k.p.endEntry(entry)
			}
		case outcome == rowDropped:
			if k.p.settle(entry) {
				lost++
			}
		default:
			k.held[entry] = struct{}{}
		}
		if !whole && entry.settled.Load() {
			var zero T
			rows[i], queued[i] = zero, nil
			k.forget(entry)
		}
	}
	if lost > 0 {
		k.p.droppedRequests.Add(lost)
	}
}

// doneRow applies outcome to the entry carrying row, for a write that
// confirms rows one at a time.
func (k *rowSettler[T]) doneRow(row T, outcome rowOutcome) {
	for i, r := range k.rows {
		if r == row && k.entries[i] != nil {
			k.done(k.rows[i:i+1], k.entries[i:i+1], outcome)
			return
		}
	}
}

// forget clears the kind's lists and the batch of a settled entry.
func (k *rowSettler[T]) forget(entry *writeQueueEntry) {
	if k.position == nil {
		k.position = make(map[*writeQueueEntry]int, len(k.entries))
		for i, e := range k.entries {
			k.position[e] = i
		}
	}
	if i, ok := k.position[entry]; ok {
		// dropAged compacts the lists in place, so the entry may have moved:
		// clear the slot only if it still holds it (done cleared its new one).
		if k.entries[i] == entry {
			var zero T
			k.rows[i], k.entries[i] = zero, nil
		}
		delete(k.position, entry)
	}
	for n := 0; n < len(k.batch); n++ {
		j := (k.cursor + n) % len(k.batch)
		if k.batch[j] == entry {
			k.batch[j], k.cursor = nil, j+1
			return
		}
	}
}

// rowOutcome is how one row's write ended.
type rowOutcome int

const (
	rowPersisted   rowOutcome = iota // a store call confirmed the row
	rowDropped                       // the row was dropped and counted
	rowInterrupted                   // ctx ended before the row was settled; it is handed back
	rowRetry                         // a last-resort write failed transiently or ran out of time; the row goes back through recovery
)

// individualOutcome classifies the result of a last-resort single-row call:
// nil is persisted; a transient error, or a call whose context ended (its
// cap or the parent's), is retried; anything else is final.
func individualOutcome(ctx context.Context, err error) rowOutcome {
	switch {
	case err == nil:
		return rowPersisted
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded),
		logstore.IsTransientWriteError(err) && !logstore.IsPostgresStatementTimeoutError(err):
		return rowRetry
	}
	return rowDropped
}

// lastResortAged drops the entry writeRow is writing through its per-row
// fallback by age when it outlived its retention (dropAged), and reports
// whether that entry is settled, so the fallback sends nothing more for it.
func (p *LoggerPlugin) lastResortAged() bool {
	entry := p.lastResort
	if entry == nil {
		return false
	}
	one := [1]*writeQueueEntry{entry}
	dropAged(p, one[:], one[:], p.writerNow())
	return entry.settled.Load()
}

// insertLogIndividually is the per-row fallback for a log entry whose batch
// failed with a row-level error. It isolates the bad entry instead of losing
// the whole batch, and as a last resort strips the parsed payload fields (one
// of them failed serialization) and keeps the scalar row: a log without
// content beats a silently dropped request. A transient failure or an ended
// call, before or after stripping, is reported rowRetry (individualOutcome):
// the caller sends the row, stripped if it was, back through recovery.
func (p *LoggerPlugin) insertLogIndividually(ctx context.Context, log *logstore.Log) rowOutcome {
	err := p.store.BatchCreateIfNotExists(ctx, []*logstore.Log{log})
	if outcome := individualOutcome(ctx, err); outcome != rowDropped {
		return outcome
	}
	if p.lastResortAged() {
		return rowDropped // settled and counted by dropAged
	}
	p.logger.Warn("individual insert failed for log %s, retrying without payload fields: %v", log.ID, err)
	stripUnserializablePayloads(log)
	if p.lastResortAged() {
		return rowDropped // aged while the salvage was prepared: settled and counted by dropAged
	}
	err = p.store.BatchCreateIfNotExists(ctx, []*logstore.Log{log})
	outcome := individualOutcome(ctx, err)
	if outcome == rowDropped {
		p.logger.Warn("payload-stripped insert failed for log %s: %v", log.ID, err)
	}
	return outcome
}

// insertMCPLogIndividually is the per-row fallback for an MCP tool log entry;
// see individualOutcome for what it reports.
func (p *LoggerPlugin) insertMCPLogIndividually(ctx context.Context, log *logstore.MCPToolLog) rowOutcome {
	err := p.store.BatchCreateMCPToolLogsIfNotExists(ctx, []*logstore.MCPToolLog{log})
	return p.individualResult(ctx, err, "MCP tool log", log.ID)
}

// insertAgentLogIndividually is the per-row fallback for an Agent log entry;
// see individualOutcome for what it reports.
func (p *LoggerPlugin) insertAgentLogIndividually(ctx context.Context, log *logstore.AgentLog) rowOutcome {
	_, err := p.store.BatchCreateAgentLogsIfNotExists(ctx, []*logstore.AgentLog{log})
	return p.individualResult(ctx, err, "Agent log", log.ID)
}

// insertEndpointLogIndividually is the per-row fallback for a Relay Logs
// entry; see individualOutcome for what it reports.
func (p *LoggerPlugin) insertEndpointLogIndividually(ctx context.Context, log *logstore.RelayLog) rowOutcome {
	_, err := p.store.BatchCreateRelayLogsIfNotExists(ctx, []*logstore.RelayLog{log})
	return p.individualResult(ctx, err, "relay log", log.ID)
}

// updateEndpointLogIndividually is the per-row fallback for a relay reconcile whose batch failed.
// A row the processing-row flush already reaped is nothing to retry.
func (p *LoggerPlugin) updateEndpointLogIndividually(ctx context.Context, update *relayLogUpdate, wrote *bool) rowOutcome {
	err := p.store.UpdateRelayLog(ctx, update.id, update.updates)
	if err == nil {
		*wrote = true
	}
	if errors.Is(err, logstore.ErrNotFound) {
		err = nil
	}
	return p.individualResult(ctx, err, "relay log update", update.id)
}

// updateLogIndividually is the per-row fallback for a partial log update whose
// batch failed with a row-level error; see individualOutcome for what it
// reports.
func (p *LoggerPlugin) updateLogIndividually(ctx context.Context, log *logstore.Log) rowOutcome {
	err := p.store.BatchUpdate(ctx, []*logstore.Log{log})
	return p.individualResult(ctx, err, "log update", log.ID)
}

// individualResult classifies a last-resort call (individualOutcome) and
// logs a final failure; the settler counts the dropped row.
func (p *LoggerPlugin) individualResult(ctx context.Context, err error, kind, id string) rowOutcome {
	outcome := individualOutcome(ctx, err)
	if outcome == rowDropped {
		p.logger.Warn("individual write failed for %s %s: %v", kind, id, err)
	}
	return outcome
}

// reconcileAgentRows reconciles the agent rows of entries in one call capped
// at writeStoreCallLimit, unless ctx already ended, and reports whether the
// call completed. A failure while ctx is live is logged; the rows are stored
// either way.
func (p *LoggerPlugin) reconcileAgentRows(ctx context.Context, entries []*writeQueueEntry) bool {
	if ctx.Err() != nil {
		return false
	}
	rows := make([]*logstore.AgentLog, len(entries))
	for i, entry := range entries {
		rows[i] = entry.agentLog
	}
	reconcileCtx, cancel := context.WithTimeout(ctx, writeStoreCallLimit)
	defer cancel() // also when the store panics
	err := p.store.ReconcileAgentCorrelation(reconcileCtx, rows)
	if err != nil && ctx.Err() == nil {
		p.logger.Warn("Agent correlation reconciliation failed for %d logs: %v", len(rows), err)
	}
	return err == nil
}

// correctionCallLimit caps one correction call: writeStoreCallLimit, kept in
// a variable so a test can expire a call without waiting for it.
var correctionCallLimit = writeStoreCallLimit

// correctionCallCapped reports whether a correction's failed call ran out its
// cap while the batch was live: its own context expired (callErr, read before
// its cancel), whatever error the driver returned for it, or the server's
// statement_timeout ended it first.
func correctionCallCapped(batchCtx context.Context, callErr, err error) bool {
	if err == nil || batchCtx.Err() != nil {
		return false
	}
	return errors.Is(callErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || logstore.IsPostgresStatementTimeoutError(err)
}

// processBatch writes a batch of log entries, chunked by the store, and
// recovers from failures per writeWithRecovery. ctx bounds the store calls,
// retries and splitting. It returns the entries that were not written because
// ctx ended; their callbacks are not run, since nothing was persisted for them.
func (p *LoggerPlugin) processBatch(ctx context.Context, batch []*writeQueueEntry) []*writeQueueEntry {
	if len(batch) == 0 {
		return nil
	}

	// Collect all log entries, separating inserts from partial updates. Each
	// row list has a parallel list of the entries that carry its rows.
	logs, logEntries := make([]*logstore.Log, 0, len(batch)), make([]*writeQueueEntry, 0, len(batch))
	var logUpdates []*logstore.Log
	var updateEntries, mcpEntries, agentEntries, endpointEntries, endpointUpdateEntries []*writeQueueEntry
	var mcpRows []*logstore.MCPToolLog
	var agentLogs []*logstore.AgentLog
	var endpointLogs []*logstore.RelayLog
	var endpointLogUpdates []*relayLogUpdate
	var reconcileOnly []*writeQueueEntry // agent rows already stored, handed back for their reconciliation
	for _, entry := range batch {
		switch {
		case entry.log != nil:
			p.applyParsedPassthrough(entry.log)
			omitBinaryBodies(entry.log)
			logs, logEntries = append(logs, entry.log), append(logEntries, entry)
		case entry.logUpdate != nil:
			p.applyParsedPassthrough(entry.logUpdate)
			omitBinaryBodies(entry.logUpdate)
			logUpdates, updateEntries = append(logUpdates, entry.logUpdate), append(updateEntries, entry)
		case entry.mcpLog != nil:
			mcpRows, mcpEntries = append(mcpRows, entry.mcpLog), append(mcpEntries, entry)
		case entry.agentLog != nil && entry.reconcileOnly:
			reconcileOnly = append(reconcileOnly, entry)
		case entry.agentLog != nil:
			agentLogs, agentEntries = append(agentLogs, entry.agentLog), append(agentEntries, entry)
		case entry.endpointLog != nil:
			endpointLogs, endpointEntries = append(endpointLogs, entry.endpointLog), append(endpointEntries, entry)
		case entry.endpointLogUpdate != nil:
			endpointLogUpdates, endpointUpdateEntries = append(endpointLogUpdates, entry.endpointLogUpdate), append(endpointUpdateEntries, entry)
		}
	}

	// held collects the entries whose rows were not written because ctx ended;
	// they stay owned and are handed back. Every other entry of a kind ends as
	// soon as that kind's write ends (written, or dropped and counted where it
	// was dropped): its callback goes to the callback worker (endEntry), which
	// runs callbacks in write order without blocking the writer, and a panic in
	// a later write settles only the entries still owned.
	held := make(map[*writeQueueEntry]struct{})
	// An entry built without admission (none in production) gets its
	// retention from now.
	for _, entry := range batch {
		if entry.admittedAt.IsZero() {
			entry.admittedAt = p.writerNow()
		}
	}
	logDone := &rowSettler[*logstore.Log]{p: p, entries: logEntries, rows: logs, batch: batch, held: held}
	writeWithRecovery(p, ctx, "log", logs, logEntries, func(ctx context.Context, chunk []*logstore.Log) error {
		return p.store.BatchCreateIfNotExists(ctx, chunk)
	}, p.insertLogIndividually, logDone.done)
	clear(logs)
	forgetSettled(batch, logEntries)
	mcpDone := &rowSettler[*logstore.MCPToolLog]{p: p, entries: mcpEntries, rows: mcpRows, batch: batch, held: held}
	writeWithRecovery(p, ctx, "MCP tool log", mcpRows, mcpEntries, func(ctx context.Context, chunk []*logstore.MCPToolLog) error {
		return p.store.BatchCreateMCPToolLogsIfNotExists(ctx, chunk)
	}, p.insertMCPLogIndividually, mcpDone.done)
	clear(mcpRows)
	forgetSettled(batch, mcpEntries)
	// Persisted agent rows stay owned and charged until their reconciliation
	// below has read them; the deferred end also runs if a later step panics,
	// since the rows were written.
	agentDone := &rowSettler[*logstore.AgentLog]{p: p, entries: agentEntries, rows: agentLogs, batch: batch, held: held, keep: true}
	defer func() {
		for _, entry := range agentDone.persisted {
			p.endEntry(entry)
		}
	}()
	writeWithRecovery(p, ctx, "Agent log", agentLogs, agentEntries, func(ctx context.Context, chunk []*logstore.AgentLog) error {
		_, err := p.store.BatchCreateAgentLogsIfNotExists(ctx, chunk)
		return err
	}, p.insertAgentLogIndividually, agentDone.done)
	// Persisted agent rows stay in agentDone.persisted for reconciliation;
	// dropped ones leave the batch now, as the earlier kinds' do.
	clear(agentLogs)
	forgetSettled(batch, agentEntries)
	endpointDone := &rowSettler[*logstore.RelayLog]{p: p, entries: endpointEntries, rows: endpointLogs, batch: batch, held: held}
	writeWithRecovery(p, ctx, "relay log", endpointLogs, endpointEntries, func(ctx context.Context, chunk []*logstore.RelayLog) error {
		_, err := p.store.BatchCreateRelayLogsIfNotExists(ctx, chunk)
		return err
	}, p.insertEndpointLogIndividually, endpointDone.done)
	clear(endpointLogs)
	forgetSettled(batch, endpointEntries)
	// Updates run after the inserts so a partial-row insert and its reconciling
	// update landing in the same batch resolve correctly: the row exists by the
	// time the update runs. The queue is FIFO and the insert is always enqueued
	// first (at eviction), so it is never in a later batch than its update.
	updateDone := &rowSettler[*logstore.Log]{p: p, entries: updateEntries, rows: logUpdates, batch: batch, held: held}
	writeWithRecovery(p, ctx, "log update", logUpdates, updateEntries, func(ctx context.Context, chunk []*logstore.Log) error {
		return p.store.BatchUpdate(ctx, chunk)
	}, p.updateLogIndividually, updateDone.done)
	clear(logUpdates)
	forgetSettled(batch, updateEntries)
	// Relay reconciles run after the relay inserts for the same reason. A row the processing-row
	// flush already reaped is skipped, not retried. They are applied one by one, and each one a
	// store call confirmed is settled at once and cleared from the lists the write is using
	// (doneRow): a retry, split or per-row fallback resumes with the updates still outstanding,
	// and only those are handed back.
	endpointUpdateDone := &rowSettler[*relayLogUpdate]{p: p, entries: endpointUpdateEntries, rows: endpointLogUpdates, batch: batch, held: held}
	// paced is the backoff as the most recent failure left it, taken before
	// each store call, so a reset that wrote nothing returns to it: before the
	// next call (a per-row write resets on any call that returns, a missing
	// row included) and after the last.
	paced, wroteUpdate := p.pacer, false
	notePaced := func() {
		if !wroteUpdate && p.pacer.step == 0 && paced.step != 0 {
			p.pacer = paced
		}
		if p.pacer.step != 0 {
			paced = p.pacer
			wroteUpdate = false // only a write after this failure undoes its step
		}
	}
	writeWithRecovery(p, ctx, "relay log update", endpointLogUpdates, endpointUpdateEntries, func(ctx context.Context, chunk []*relayLogUpdate) error {
		notePaced()
		for _, update := range chunk {
			if update == nil {
				continue // confirmed by an earlier call and cleared
			}
			err := p.store.UpdateRelayLog(ctx, update.id, update.updates)
			if err != nil && !errors.Is(err, logstore.ErrNotFound) {
				return err
			}
			if err == nil {
				wroteUpdate = true
				p.pacer.succeeded() // a confirmed write resets the backoff; a reaped row wrote nothing
			}
			endpointUpdateDone.doneRow(update, rowPersisted)
		}
		return nil
	}, func(ctx context.Context, update *relayLogUpdate) rowOutcome {
		notePaced()
		return p.updateEndpointLogIndividually(ctx, update, &wroteUpdate)
	}, endpointUpdateDone.done)
	// Updates that all found their rows gone wrote nothing: the reset a
	// successful call gives does not stand.
	if !wroteUpdate && p.pacer.step == 0 && paced.step != 0 {
		p.pacer = paced
	}
	clear(endpointLogUpdates)
	forgetSettled(batch, endpointUpdateEntries)
	// Reconciliation runs before the transcript corrections, so a correction
	// call that stalls cannot cost the stored agent rows their attempt. It reads the agent rows back, so it runs for the rows a store
	// call confirmed, also when others were handed back, capped at
	// writeStoreCallLimit. When ctx ended, before the call or during it, the
	// confirmed rows go to the drain as reconciliation work only
	// (reconcileOnly): they are not inserted again, not aged out and not
	// counted as lost, and keep their charge until that work ends, under the
	// one shutdown deadline. The rows inserted here and the rows handed back
	// for their reconciliation only are reconciled in separate calls, so a
	// failure on one group cannot skip the other.
	var reconciledRows []*writeQueueEntry
	for _, group := range [][]*writeQueueEntry{agentDone.persisted, reconcileOnly} {
		if len(group) == 0 {
			continue
		}
		// Handed back only when the call was skipped or cut short: a
		// reconciliation that completed is not run again by the drain.
		if !p.reconcileAgentRows(ctx, group) && ctx.Err() != nil {
			for _, entry := range group {
				entry.reconcileOnly = true
				held[entry] = struct{}{}
			}
			continue
		}
		reconciledRows = append(reconciledRows, group...)
	}
	// The reconciled rows end now, before the corrections: a correction call
	// that stalls must not keep finished rows charged against the queue, nor
	// their memory reachable from the batch. Rows handed back for their
	// reconciliation stay in the batch for the drain.
	agentDone.persisted = reconciledRows
	for _, entry := range reconciledRows {
		p.endEntry(entry)
	}
	agentDone.persisted = nil
	forgetSettled(batch, reconciledRows)

	capped := false // a correction's call in this batch ran out writeStoreCallLimit
	for i, entry := range batch {
		if entry == nil || entry.realtimeInput == nil {
			continue
		}
		// A correction is best effort and must not hold the writer: one
		// attempt per batch under the call cap, after an age check, and sent
		// to the back of the queue (the drain's own list while it runs)
		// between attempts, at most realtimeRequeueAttempts in all. Once one
		// call of the batch ran out its cap, the others are sent back without
		// a call, so a store that does not answer holds the writer for one
		// capped call per batch. Its failures leave the writer-wide backoff
		// alone; a cancelled batch hands it to the drain.
		if kept, _ := dropAged(p, batch[i:i+1], batch[i:i+1], p.writerNow()); len(kept) == 0 {
			continue // aged out: settled and counted by dropAged
		}
		if ctx.Err() != nil {
			held[entry] = struct{}{} // the batch ended: the drain takes it, whatever the queue holds
			continue
		}
		// A correction whose backoff has not passed goes back without a
		// call, as one a capped call skipped; ordinary writes go on.
		if capped || (!p.draining.Load() && p.writerNow().Before(entry.realtimeInput.notBefore)) {
			if queued, owned := p.requeue(ctx, entry); queued {
				batch[i] = nil
			} else if owned {
				held[entry] = struct{}{} // refused after the batch ended: the drain takes it
			}
			continue
		}
		// Cancelled on every exit, a panic in the store included.
		err, callErr := func() (err, callErr error) {
			callCtx, cancel := context.WithTimeout(ctx, correctionCallLimit)
			defer cancel()
			err = p.writeRealtimeInputUpdate(callCtx, entry.realtimeInput)
			return err, callCtx.Err() // before cancel: whether the cap itself ended the call
		}()
		capped = correctionCallCapped(ctx, callErr, err)
		if err != nil && ctx.Err() != nil {
			// The call shutdown cut short was an attempt: the drain gets the
			// correction only while it has attempts left.
			if entry.realtimeInput.attempts++; entry.realtimeInput.attempts < realtimeRequeueAttempts {
				held[entry] = struct{}{}
				continue
			}
			p.logger.Warn("failed to update realtime transcript for log %s: its last attempt was cut short by shutdown: %v", entry.realtimeInput.connectionID, err)
			p.countDrop()
			p.settle(entry)
			continue
		}
		if err != nil {
			// Trace injection may enqueue the original turn after its transcript.
			// The requeued entry keeps its charge (requeue), with no waiter.
			entry.realtimeInput.attempts++
			// A capped call (its own cap or the server's statement_timeout)
			// is retried like a transient failure.
			retry := errors.Is(err, logstore.ErrNotFound) || capped ||
				(logstore.IsTransientWriteError(err) && !logstore.IsPostgresStatementTimeoutError(err))
			// The drain takes a requeued correction in its next chunk at once,
			// so a transient failure there first waits drainWriteBackoff,
			// doubled per attempt, as a drain write does; the wait ends with
			// ctx, and the drain then takes the correction.
			if retry && entry.realtimeInput.attempts < realtimeRequeueAttempts && p.draining.Load() && !capped && !errors.Is(err, logstore.ErrNotFound) &&
				p.writerSleep(ctx, drainWriteBackoff<<(entry.realtimeInput.attempts-1)) != nil {
				held[entry] = struct{}{}
				continue
			}
			if retry && entry.realtimeInput.attempts < realtimeRequeueAttempts {
				// In the writer the next call waits the same backoff, without
				// holding the batches in between.
				if !capped && !errors.Is(err, logstore.ErrNotFound) {
					entry.realtimeInput.notBefore = p.writerNow().Add(drainWriteBackoff << (entry.realtimeInput.attempts - 1))
				}
				if queued, owned := p.requeue(ctx, entry); queued {
					batch[i] = nil // the queue owns it now: a panic later in this batch must not settle it
				} else if owned {
					held[entry] = struct{}{} // refused after the batch ended: the drain takes it
				}
				continue
			}
			p.logger.Warn("failed to update realtime transcript for log %s: %v", entry.realtimeInput.connectionID, err)
			p.countDrop()
		}
		p.settle(entry)
	}

	// Hand back the entries not written because ctx ended, in batch order;
	// persisted parts of an entry are re-inserted as no-ops by conflict-safe
	// insertion, and stored agent rows are only reconciled.
	if len(held) == 0 {
		return nil
	}
	unwritten := make([]*writeQueueEntry, 0, len(held))
	for _, entry := range batch {
		if _, ok := held[entry]; ok {
			unwritten = append(unwritten, entry)
		}
	}
	return unwritten
}

// forgetSettled drops the batch's references to its settled entries and
// clears entries, one kind's list, so the rows of a kind that ended can be
// collected while later kinds of the batch are still being written. The
// caller's batch shares the backing array and loses them too.
func forgetSettled(batch, entries []*writeQueueEntry) {
	clear(entries)
	for i, entry := range batch {
		if entry != nil && entry.settled.Load() {
			batch[i] = nil
		}
	}
}

// cleanupStalePendingLogs removes stale in-memory pending log state.
// Before a stale LLM entry is dropped, its input is persisted as a partial
// "processing" row so a request that finishes late can still be reconciled
// onto it (see the evicted-partial path in PostLLMHook) instead of losing its
// log entirely. Pending MCP entries are converted into terminal error rows and
// queued for persistence, because PreMCPHook does not write a processing row
// to the database.
func (p *LoggerPlugin) cleanupStalePendingLogs() {
	cutoff := time.Now().Add(-pendingLogTTL)
	p.pendingLogsEntries.Range(func(key, value any) bool {
		if pending, ok := value.(*PendingLogData); ok {
			// Evict on idle time: use the last chunk/activity timestamp, falling
			// back to CreatedAt for entries that never saw a PostLLMHook (e.g. a
			// request abandoned before its first chunk). This keeps actively
			// streaming requests alive past the TTL while still reaping dead ones.
			lastActive := pending.CreatedAt
			if nanos := pending.LastActivity.Load(); nanos > 0 {
				lastActive = time.Unix(0, nanos)
			}
			if lastActive.Before(cutoff) {
				// persistEvictedPartial claims the entry itself; a claim that fails
				// means PostLLMHook took it first and will write the full row.
				p.persistEvictedPartial(key, pending)
			}
		}
		return true
	})
	p.pendingLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*pendingInjectEntries); ok {
			if pending.createdAt.Before(cutoff) {
				p.pendingLogsToInject.Delete(key)
			}
		}
		return true
	})
	p.pendingMCPLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*logstore.MCPToolLog); ok {
			if pending.CreatedAt.Before(cutoff) {
				stalePending, ok := p.claimStaleMCPEntry(key)
				if !ok {
					return true
				}

				p.mu.Lock()
				callback := p.mcpToolLogCallback
				p.mu.Unlock()
				p.enqueueMCPToolLogEntry(buildStaleMCPToolLogEntry(stalePending), callback)
			}
		}
		return true
	})
	// Relay entries are evicted on idle time like LLM entries: core/relay refreshes lastActivity
	// on every forwarded stream chunk, so a live stream is never reaped, and an abandoned call's
	// request side is persisted as a processing row for a late finish to reconcile onto.
	p.pendingEndpointLogs.Range(func(key, value any) bool {
		pending, ok := value.(*pendingRelayLog)
		if !ok {
			return true
		}
		lastActive := pending.entry.Timestamp
		if nanos := pending.lastActivity.Load(); nanos > 0 {
			if active := time.Unix(0, nanos); active.After(lastActive) {
				lastActive = active
			}
		}
		if lastActive.Before(cutoff) {
			p.persistEvictedRelayPartial(key, pending)
		}
		return true
	})
	p.evictedRelayPartials.Range(func(key, value any) bool {
		if marker, ok := value.(evictedRelayPartial); ok && marker.at.Before(cutoff) {
			p.evictedRelayPartials.Delete(key)
		}
		return true
	})
	p.pendingAgentLogs.Range(func(key, value any) bool {
		if pending, ok := value.(*logstore.AgentLog); ok && pending.Timestamp.Before(cutoff) {
			p.pendingAgentLogs.Delete(key)
		}
		return true
	})
	p.pendingAgentLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*pendingAgentInjectEntries); ok {
			if pending.createdAt.Before(cutoff) {
				p.pendingAgentLogsToInject.Delete(key)
			}
		}
		return true
	})
	p.pendingRelayLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*pendingRelayInjectEntries); ok {
			if pending.createdAt.Before(cutoff) {
				p.pendingRelayLogsToInject.Delete(key)
			}
		}
		return true
	})
	// Drop evicted-partial markers whose request never finished. A later finish
	// still finds the row through the DB probe while flushStaleProcessingLogs
	// has not reaped it yet.
	p.evictedPartials.Range(func(key, value any) bool {
		if ts, ok := value.(time.Time); ok && ts.Before(cutoff) {
			p.evictedPartials.Delete(key)
		}
		return true
	})
}

// maxEvictionAttempts caps how many sweeps may try to queue a stale entry's
// partial row. A failed attempt keeps the entry in memory so its input is not
// lost to a momentarily full write queue; past the cap it is dropped and
// counted, so a queue that stays full cannot pin evicted entries forever.
const maxEvictionAttempts = 3

// pendingClaimShards is the number of locks pendingClaimLock stripes request
// IDs over. Only eviction and terminal PostLLMHook calls take these locks, so
// contention is negligible; the stripe count just bounds memory.
const pendingClaimShards = 64

// pendingClaimLock returns the lock that serializes who takes a request's
// pending entry: the stale sweep (which then queues a partial row and a
// marker) or the terminal PostLLMHook (which then reads the marker). Without
// it the two can interleave so that the partial row lands after the completed
// insert, or the marker is read before the partial is queued.
func (p *LoggerPlugin) pendingClaimLock(requestID string) *sync.Mutex {
	// FNV-1a inlined: hash/fnv's hasher escapes through its interface and costs an allocation on
	// every terminal hook, LLM and relay alike.
	h := uint32(2166136261)
	for i := 0; i < len(requestID); i++ {
		h ^= uint32(requestID[i])
		h *= 16777619
	}
	return &p.pendingClaimLocks[h%pendingClaimShards]
}

// persistEvictedPartial claims a stale pending entry and, when the claim
// succeeds, queues a partial "processing" row for it and records the eviction
// so a late finish can reconcile onto the row with an UPDATE. The claim is a
// LoadAndDelete under the request's claim lock: if PostLLMHook took the entry
// first nothing is written, since the completion will insert the full row.
// The marker is set only when the partial insert was actually queued. When the
// write queue is full the entry is put back and EvictionAttempts counts the
// failure, so the next sweep retries and a completion can still take the entry
// and write the full row; past maxEvictionAttempts the entry is dropped and
// counted. Content follows the policy resolved for the request in PreLLMHook
// (ContentPolicy; the global policy when none was recorded), because eviction
// has no request context. Input captured provisionally, before the virtual
// key's or project's decision was known, is never kept: PostLLMHook's final-policy drop
// cannot run for it. CreatedAt is reset to now so flushStaleProcessingLogs
// gives the row a fresh window; Timestamp keeps the original request time. No
// callback: PreLLMHook already announced the processing entry to subscribers.
func (p *LoggerPlugin) persistEvictedPartial(key any, pending *PendingLogData) {
	id, ok := key.(string)
	if !ok {
		p.pendingLogsEntries.Delete(key)
		return
	}
	lock := p.pendingClaimLock(id)
	lock.Lock()
	defer lock.Unlock()
	if _, claimed := p.pendingLogsEntries.LoadAndDelete(key); !claimed {
		return
	}
	if pending.Live != nil {
		// A GPT Live session's units are folded in by postLiveUnit, which runs before
		// the reconcile path, so a partial row could never be reconciled; it would
		// only sit in "processing" until the stale-row reaper removes it.
		return
	}
	// Every captured input kind, not just chat history: a late speech, image or
	// video completion has nothing else to recover its input from.
	partial := buildCompleteLogEntryFromPending(pending)
	// Request metadata (logging headers, isAsyncRequest) has no other source: the
	// reconcile writes none, so the partial row must carry it.
	partial.MetadataParsed = pending.InitialData.Metadata
	if s := pending.InitialData.Safeguards; s != nil {
		safeguards := *s
		safeguards.Await = nil // A partial row is written now, not held for verdicts.
		partial.SafeguardsParsed = &safeguards
	}
	partial.Status = logStatusProcessing
	partial.CreatedAt = time.Now().UTC()
	policy := p.resolveContentPolicy(nil)
	if pending.ContentPolicy != nil {
		policy = *pending.ContentPolicy
	}
	if pending.ProvisionalInput || !policy.storeContent {
		dropCapturedInput(partial)
	}
	partial.ContentHidden = !policy.visible()
	if row, outcome := p.tryAdmitLogEntry(partial, nil); outcome != admitQueued {
		// Nothing persisted: keep the entry so its input survives. The next sweep
		// retries the insert, or a completion takes the entry and writes the full
		// row. Still under the claim lock, so no terminal PostLLMHook can observe
		// the gap between the claim above and this store.
		pending.EvictionAttempts++
		if pending.EvictionAttempts < maxEvictionAttempts {
			p.pendingLogsEntries.Store(key, pending)
			return
		}
		p.countRefusal(outcome, row, "evicted log entry", id)
		return
	}
	// Queued before the marker is visible, so a finish that sees the marker
	// enqueues its update behind the insert; processBatch also applies inserts
	// before updates within a batch.
	p.evictedPartials.Store(id, time.Now())
}

// claimStaleMCPEntry takes a pending MCP entry away from PostMCPHook for the stale-entry reaper.
// It reports false when the entry is already gone, which means PostMCPHook claimed it first.
func (p *LoggerPlugin) claimStaleMCPEntry(key any) (*logstore.MCPToolLog, bool) {
	actual, loaded := p.pendingMCPLogsToInject.LoadAndDelete(key)
	if !loaded {
		// PostMCPHook claimed it first and still needs the held arguments.
		return nil, false
	}
	// Arguments held back for an unresolved key or project go with the entry: a stale entry never
	// learns its final content decision, so it never gets them.
	p.provisionalMCPArguments.Delete(key)
	entry, ok := actual.(*logstore.MCPToolLog)
	if !ok || entry == nil {
		return nil, false
	}
	return entry, true
}

// enqueueLogEntry pushes a complete log entry to the write queue.
// If the queue is full, the entry is dropped to prevent Postgres slowness
// from cascading into request handling goroutines.
func (p *LoggerPlugin) enqueueLogEntry(entry *logstore.Log, callback func(entry *logstore.Log)) {
	if p.closed.Load() {
		return
	}
	// A row under gateway safeguard review waits for its verdicts. It is held with the
	// guardrail rows so Cleanup writes it if review is still running at shutdown.
	if s := entry.SafeguardsParsed; s != nil && s.Await != nil {
		subscribe := s.Await
		s.Await = nil
		row, outcome := p.parkRow(entry, callback)
		if outcome != admitQueued {
			p.countRefusal(outcome, row, "log entry", entry.ID)
			return
		}
		key := p.holdRow(row)
		subscribe(func(outcomes map[string]string) {
			row := p.claimHeldRow(key)
			if row == nil {
				return // Cleanup already wrote the row.
			}
			entry := row.log
			if outcomes != nil {
				entry.SafeguardsParsed = addSafeguardOutcomes(entry.SafeguardsParsed, outcomes)
			}
			// Claimed above, so it is written here even if shutdown starts meanwhile.
			if deferred := entry.DeferredGuardrail; deferred != nil {
				entry.DeferredGuardrail = nil
				if !p.regrowHeldRow(row) { // charged for the outcomes before it waits again
					p.dropUnsizableHeldRow(row)
					return
				}
				p.holdForDeferredGuardrail(deferred, row)
				return
			}
			p.writeHeldRow(row)
		})
		return
	}
	// A row whose output-monitor guardrail result is still pending is written
	// once that result lands (holdForDeferredGuardrail). The result is taken off
	// the row here, so the row passes straight through when it comes back.
	if deferred := entry.DeferredGuardrail; deferred != nil {
		entry.DeferredGuardrail = nil
		row, outcome := p.parkRow(entry, callback)
		if outcome != admitQueued {
			p.countRefusal(outcome, row, "log entry", entry.ID)
			return
		}
		p.holdForDeferredGuardrail(deferred, row)
		return
	}
	if row, outcome := p.tryAdmitLogEntry(entry, callback); outcome != admitQueued {
		p.countRefusal(outcome, row, "log entry", entry.ID)
	}
}

// holdForDeferredGuardrail parks a completed row until its output-monitor
// guardrail result lands, then writes it once with that result: the same
// detections and redacted content an enforced rule would have recorded, and the
// evaluation's plugin log lines after the request's own. No
// goroutine waits; the guardrails plugin runs the callback when its background
// evaluation finishes, which it always does within its own timeout. Cleanup
// writes rows still held at shutdown as they were built. row is already parked
// (parkRow): it keeps its reservation while held.
func (p *LoggerPlugin) holdForDeferredGuardrail(deferred *schemas.DeferredGuardrailResult, row *writeQueueEntry) {
	key := p.holdRow(row)
	deferred.OnComplete(func(metadata *schemas.BifrostGuardrailMetadata, redaction schemas.RedactionData, pluginLogs []schemas.PluginLogEntry) {
		row := p.claimHeldRow(key)
		if row == nil {
			return // Cleanup already wrote the row.
		}
		entry := row.log
		entry.GuardrailDebugParsed = metadata
		entry.PluginLogs = appendPluginLogs(entry.PluginLogs, pluginLogs)
		// Same rule as attachLogRedactionData: hidden content carries no
		// mappings, and neither does a row stripped of its content for
		// capacity, whose mappings would hold the original values alone.
		if !entry.ContentHidden && !row.capacityStripped && redaction.HasReplacements() {
			entry.RedactionData = &redaction
		}
		p.writeHeldRow(row)
	})
}

// holdRow parks row in heldGuardrailRows under a key of its own, so rows that
// share a log ID never replace each other, and returns that key. A verdict's
// callback keeps only the key, not the row. The row is published first and
// sealed checked after: if Cleanup sealed meanwhile, its final sweep may have
// run before the row was stored, so the row is claimed back and settled and
// counted as dropped, once whichever of the two claims it.
func (p *LoggerPlugin) holdRow(row *writeQueueEntry) uint64 {
	key := p.heldRowSeq.Add(1)
	p.heldGuardrailRows.Store(key, row)
	if p.sealed.Load() {
		if late := p.claimHeldRow(key); late != nil && p.settle(late) {
			p.countDrop()
		}
	}
	return key
}

// claimHeldRow takes the row parked under key, or returns nil when Cleanup
// or the row's other verdict already took it.
func (p *LoggerPlugin) claimHeldRow(key uint64) *writeQueueEntry {
	value, held := p.heldGuardrailRows.LoadAndDelete(key)
	if !held {
		return nil
	}
	return value.(*writeQueueEntry)
}

// releaseHeldGuardrailRows writes every row still waiting on an output-monitor
// result as it was built, so shutdown loses only the late result, never the row.
func (p *LoggerPlugin) releaseHeldGuardrailRows() {
	for _, row := range p.takeHeldRows() {
		p.writeHeldRow(row)
	}
}

// takeHeldRows claims every row still waiting on a verdict and returns them,
// each keeping its charge; a verdict that lands later finds its row gone.
// Cleanup's drain writes them.
func (p *LoggerPlugin) takeHeldRows() []*writeQueueEntry {
	var rows []*writeQueueEntry
	p.heldGuardrailRows.Range(func(key, _ any) bool {
		if value, held := p.heldGuardrailRows.LoadAndDelete(key); held {
			row := value.(*writeQueueEntry)
			if !p.regrowHeldRow(row) { // charged for what its verdicts added
				p.dropUnsizableHeldRow(row)
				return true
			}
			p.releaseAllowance(row)
			rows = append(rows, row)
		}
		return true
	})
	return rows
}

// dropUnsizableHeldRow settles a parked row still unsizable after its
// regrowth stripped what it could, and counts it as an unsizable refusal.
func (p *LoggerPlugin) dropUnsizableHeldRow(row *writeQueueEntry) {
	if p.settle(row) {
		p.countRefusal(admitUnsizable, row, "log entry", row.log.ID)
	}
}

// writeHeldRow queues a parked row, keeping its reservation. It skips the
// closed check: the row was accepted before shutdown, and Cleanup drains the
// queue after releasing held rows; only sealing refuses it. A refused row (a
// full queue, sealing, or a send racing the final channel close) is settled
// and counted as dropped.
func (p *LoggerPlugin) writeHeldRow(row *writeQueueEntry) {
	if !p.regrowHeldRow(row) {
		p.dropUnsizableHeldRow(row)
		return
	}
	p.releaseAllowance(row)
	outcome := p.admit(row, admitHeld)
	if outcome == admitQueued {
		return
	}
	if p.settle(row) {
		if outcome == admitClosed {
			outcome = admitSendFailed // sealed: a lost row, counted without a warning
		}
		p.countRefusal(outcome, row, "log entry", row.log.ID)
	}
}

// tryEnqueueLogEntry pushes a log entry to the write queue without blocking and
// reports whether it was queued. It neither counts nor logs a failure, so a
// caller that keeps the entry for a retry does not inflate droppedRequests.
func (p *LoggerPlugin) tryEnqueueLogEntry(entry *logstore.Log, callback func(entry *logstore.Log)) (queued bool) {
	_, outcome := p.tryAdmitLogEntry(entry, callback)
	return outcome == admitQueued
}

// tryAdmitLogEntry is tryEnqueueLogEntry returning the queue entry and the
// outcome, so a caller that ends up losing the row counts it in its class
// (countRefusal).
func (p *LoggerPlugin) tryAdmitLogEntry(entry *logstore.Log, callback func(entry *logstore.Log)) (*writeQueueEntry, admitOutcome) {
	row := &writeQueueEntry{log: entry, callback: callback}
	return row, p.admit(row, admitNew)
}

// EnqueueLogEntry pushes a complete log entry through the logging plugin's
// normal async write queue.
func (p *LoggerPlugin) EnqueueLogEntry(entry *logstore.Log) {
	p.enqueueLogEntry(entry, p.makePostWriteCallback(nil))
}

// enqueueLogUpdate pushes a partial log update (ID plus the non-zero output
// fields) to the write queue. The batch writer applies it through
// store.BatchUpdate after the batch's inserts, so it reconciles an existing row
// (the partial persisted at eviction) instead of inserting. A full queue drops
// the update, matching enqueueLogEntry's backpressure.
func (p *LoggerPlugin) enqueueLogUpdate(entry *logstore.Log, callback func(entry *logstore.Log)) {
	if p.closed.Load() {
		return
	}
	row := &writeQueueEntry{logUpdate: entry, callback: callback}
	p.countRefusal(p.admit(row, admitNew), row, "log update", entry.ID)
}

// EnqueueMCPToolLogEntry pushes a completed MCP log through the normal async write queue.
func (p *LoggerPlugin) EnqueueMCPToolLogEntry(entry *logstore.MCPToolLog) {
	p.mu.Lock()
	callback := p.mcpToolLogCallback
	p.mu.Unlock()
	p.enqueueMCPToolLogEntry(entry, callback)
}

// enqueueMCPToolLogEntry pushes a complete MCP tool log entry to the write queue.
// If the queue is full, the entry is dropped to prevent store slowness from
// cascading into request handling goroutines.
func (p *LoggerPlugin) enqueueMCPToolLogEntry(entry *logstore.MCPToolLog, callback func(entry *logstore.MCPToolLog)) {
	if p.closed.Load() {
		return
	}
	row := &writeQueueEntry{mcpLog: entry, mcpCallback: callback}
	p.countRefusal(p.admit(row, admitNew), row, "MCP tool log", entry.ID)
}

// enqueueAgentLogEntry pushes an agent log row to the write queue; a refusal is counted.
func (p *LoggerPlugin) enqueueAgentLogEntry(entry *logstore.AgentLog) {
	if entry == nil || p.closed.Load() {
		return
	}
	row := &writeQueueEntry{agentLog: entry}
	p.countRefusal(p.admit(row, admitNew), row, "A2A log", entry.ID)
}

// enqueueEndpointLogEntry pushes a relay log row to the write queue; a refusal is counted.
func (p *LoggerPlugin) enqueueEndpointLogEntry(entry *logstore.RelayLog) {
	if entry == nil || p.closed.Load() {
		return
	}
	row := &writeQueueEntry{endpointLog: entry}
	p.countRefusal(p.admit(row, admitNew), row, "relay log", entry.ID)
}

// tryEnqueueEndpointLogEntry pushes a relay row to the write queue without blocking and reports
// whether it was queued, neither counting nor logging a failure, so an eviction that keeps the
// entry for a retry does not inflate droppedRequests (see tryEnqueueLogEntry).
func (p *LoggerPlugin) tryEnqueueEndpointLogEntry(entry *logstore.RelayLog) (queued bool) {
	_, outcome := p.tryAdmitEndpointLogEntry(entry)
	return outcome == admitQueued
}

// tryAdmitEndpointLogEntry is tryEnqueueEndpointLogEntry returning the queue
// entry and the outcome, for a caller that counts the row's loss in its class.
func (p *LoggerPlugin) tryAdmitEndpointLogEntry(entry *logstore.RelayLog) (*writeQueueEntry, admitOutcome) {
	row := &writeQueueEntry{endpointLog: entry}
	if entry == nil {
		return row, admitClosed
	}
	return row, p.admit(row, admitNew)
}

// enqueueEndpointLogUpdate pushes a relay reconcile to the write queue. A full queue drops it,
// matching enqueueLogUpdate's backpressure.
func (p *LoggerPlugin) enqueueEndpointLogUpdate(update *relayLogUpdate) {
	if update == nil || p.closed.Load() {
		return
	}
	row := &writeQueueEntry{endpointLogUpdate: update}
	p.countRefusal(p.admit(row, admitNew), row, "relay log update", update.id)
}

// estimateWriteQueueEntrySize returns the bytes entry is charged: the charge
// cached when it was queued, or the charge computed now for an entry built
// without one. Batches are cut by these bytes (MaxBatchBytes).
func estimateWriteQueueEntrySize(entry *writeQueueEntry) int {
	if entry == nil {
		return 0
	}
	if entry.charge > 0 {
		return entry.charge
	}
	charge, _ := chargeWriteQueueEntry(entry)
	return charge
}

// estimateSerializedEntrySize returns the estimated serialized payload size of
// an entry kind the charge does not walk yet: realtime corrections, agent rows,
// relay rows and relay updates.
func estimateSerializedEntrySize(entry *writeQueueEntry) int {
	if entry == nil {
		return 0
	}
	if entry.realtimeInput != nil {
		return len(entry.realtimeInput.raw) + len(entry.realtimeInput.connectionID) + len(entry.realtimeInput.itemID) + len(entry.realtimeInput.transcript)
	}
	if entry.agentLog != nil {
		size := len(entry.agentLog.PluginLogs) + len(entry.agentLog.ErrorDetails) + 512
		if entry.agentLog.RawRequest != nil {
			size += len(*entry.agentLog.RawRequest)
		}
		if entry.agentLog.RawResponse != nil {
			size += len(*entry.agentLog.RawResponse)
		}
		if entry.agentLog.RequestBody != nil {
			size += len(*entry.agentLog.RequestBody)
		}
		if entry.agentLog.ResponseBody != nil {
			size += len(*entry.agentLog.ResponseBody)
		}
		if entry.agentLog.EventBody != nil {
			size += len(*entry.agentLog.EventBody)
		}
		return size
	}
	if entry.endpointLogUpdate != nil {
		size := len(entry.endpointLogUpdate.id) + 256
		for k, v := range entry.endpointLogUpdate.updates {
			size += len(k) + 8
			switch value := v.(type) {
			case string:
				size += len(value)
			case *string:
				if value != nil {
					size += len(*value)
				}
			}
		}
		return size
	}
	if entry.endpointLog != nil {
		size := len(entry.endpointLog.PluginLogs) + len(entry.endpointLog.ErrorDetails) + 512
		for k, v := range entry.endpointLog.MetadataParsed {
			size += len(k) + len(fmt.Sprint(v)) + 6
		}
		for _, body := range []*string{entry.endpointLog.RequestBody, entry.endpointLog.ResponseBody} {
			if body != nil {
				size += len(*body)
			}
		}
		// The matched request headers are still a map here (the store serializes them on write), so
		// they are sized as such; the serialized column is nil until then.
		for k, v := range entry.endpointLog.RequestHeadersParsed {
			size += len(k) + len(v) + 6
		}
		return size
	}
	return 0
}

// buildStaleMCPToolLogEntry converts a pending MCP processing row into a
// terminal error entry suitable for the batch writer.
func buildStaleMCPToolLogEntry(pending *logstore.MCPToolLog) *logstore.MCPToolLog {
	entry := *pending
	entry.Status = "error"
	entry.Result = ""
	entry.ResultParsed = nil
	entry.ErrorDetails = ""
	entry.ErrorDetailsParsed = &schemas.BifrostError{
		IsBifrostError: true,
		Error: &schemas.ErrorField{
			Message: "MCP tool execution did not complete before pending log TTL",
		},
	}
	return &entry
}

// buildInitialLogEntry constructs a logstore.Log from PendingLogData (input)
// without writing to the database. Used for the UI callback in PreLLMHook.
func buildInitialLogEntry(pending *PendingLogData) *logstore.Log {
	entry := &logstore.Log{
		ID:                          pending.RequestID,
		Timestamp:                   pending.Timestamp,
		Object:                      pending.InitialData.Object,
		Provider:                    pending.InitialData.Provider,
		Model:                       pending.InitialData.Model,
		FallbackIndex:               pending.FallbackIndex,
		Status:                      "processing",
		Stream:                      false,
		CreatedAt:                   pending.Timestamp,
		InputHistoryParsed:          pending.InitialData.InputHistory,
		ResponsesInputHistoryParsed: pending.InitialData.ResponsesInputHistory,
		EmbeddingInputParsed:        pending.InitialData.EmbeddingInput,
		ParamsParsed:                pending.InitialData.Params,
		ToolsParsed:                 pending.InitialData.Tools,
		MetadataParsed:              pending.InitialData.Metadata,
		PassthroughRequestBody:      pending.InitialData.PassthroughRequestBody,
	}
	if pending.ParentRequestID != "" {
		entry.ParentRequestID = &pending.ParentRequestID
	}
	if len(pending.RoutingEnginesUsed) > 0 {
		entry.RoutingEnginesUsed = pending.RoutingEnginesUsed
	}
	applyUserAgent(entry, pending.InitialData.UserAgent)
	entry.ClientIP = optionalString(pending.InitialData.ClientIP)
	applyApp(entry, pending.InitialData.App)
	applyAgentCorrelationID(entry, pending.InitialData.AgentCorrelationID)
	return entry
}

// buildCompleteLogEntryFromPending constructs a logstore.Log with both input (from PendingLogData)
// and output fields fully populated. The caller provides a function to apply output-specific fields.
func buildCompleteLogEntryFromPending(pending *PendingLogData) *logstore.Log {
	entry := &logstore.Log{
		ID:            pending.RequestID,
		Timestamp:     pending.Timestamp,
		Object:        pending.InitialData.Object,
		Provider:      pending.InitialData.Provider,
		Model:         pending.InitialData.Model,
		FallbackIndex: pending.FallbackIndex,
		Status:        "success",
		CreatedAt:     pending.Timestamp,
		// Set parsed fields for serialization via GORM hooks
		InputHistoryParsed:          pending.InitialData.InputHistory,
		ResponsesInputHistoryParsed: pending.InitialData.ResponsesInputHistory,
		EmbeddingInputParsed:        pending.InitialData.EmbeddingInput,
		ParamsParsed:                pending.InitialData.Params,
		ToolsParsed:                 pending.InitialData.Tools,
		SpeechInputParsed:           pending.InitialData.SpeechInput,
		TranscriptionInputParsed:    pending.InitialData.TranscriptionInput,
		OCRInputParsed:              pending.InitialData.OCRInput,
		ImageGenerationInputParsed:  pending.InitialData.ImageGenerationInput,
		ImageEditInputParsed:        pending.InitialData.ImageEditInput,
		ImageVariationInputParsed:   pending.InitialData.ImageVariationInput,
		VideoGenerationInputParsed:  pending.InitialData.VideoGenerationInput,
		VideoEditInputParsed:        pending.InitialData.VideoEditInput,
		PassthroughRequestBody:      pending.InitialData.PassthroughRequestBody,
	}
	if pending.ParentRequestID != "" {
		entry.ParentRequestID = &pending.ParentRequestID
	}
	if len(pending.RoutingEnginesUsed) > 0 {
		entry.RoutingEnginesUsed = pending.RoutingEnginesUsed
	}
	applyUserAgent(entry, pending.InitialData.UserAgent)
	entry.ClientIP = optionalString(pending.InitialData.ClientIP)
	applyApp(entry, pending.InitialData.App)
	applyAgentCorrelationID(entry, pending.InitialData.AgentCorrelationID)
	return entry
}

func applyAgentCorrelationID(entry *logstore.Log, agentCorrelationID string) {
	if agentCorrelationID != "" {
		agentCorrelationID = clampString(agentCorrelationID, maxPersistedAgentCorrelationIDLen)
		entry.AgentCorrelationID = &agentCorrelationID
	}
}

// User-Agent and App map to fixed-width DB columns (varchar(512) / varchar(128)).
// User-Agent is an untrusted, unbounded client header, so clamp both before
// persisting to avoid an insert that fails (and silently drops the log) when a
// client sends an oversized header.
const (
	maxPersistedUserAgentLen          = 512
	maxPersistedAppLen                = 128
	maxPersistedAgentCorrelationIDLen = 255
	maxPersistedMCPToolNameLen        = 255 // mcp_tool_logs.tool_name; a resource read's URI is unbounded
	maxPersistedClientIPLen           = 45  // client_ip; longest IPv6 text form
	maxPersistedUserEmailLen          = 255 // user_email
)

// clampString truncates s to at most max bytes. The columns are sized in
// characters but ASCII User-Agent headers make bytes a safe lower bound. A raw
// byte-slice truncation can split a multi-byte UTF-8 rune, so ToValidUTF8
// strips the dangling partial rune to keep the result valid UTF-8 for the
// varchar insert.
func clampString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}

func applyUserAgent(entry *logstore.Log, userAgent string) {
	if userAgent == "" {
		return
	}
	entry.UserAgent = new(clampString(userAgent, maxPersistedUserAgentLen))
	if entry.App == nil {
		if app := schemas.DetectAppFromUserAgent(userAgent); app != "" {
			entry.App = new(clampString(app, maxPersistedAppLen))
		}
	}
}

func applyApp(entry *logstore.Log, app string) {
	if app == "" {
		return
	}
	entry.App = new(clampString(app, maxPersistedAppLen))
}

// applyModelAlias sets entry.Model to resolvedModel (falling back to requestedModel if empty)
// and entry.Alias to requestedModel when the two differ (i.e. an alias mapping was applied).
// The values kept are copied: they can point into a decoded request or response
// body, which the queued row must not keep alive. The names are compared first,
// so only what the row keeps is copied.
func applyModelAlias(entry *logstore.Log, requestedModel, resolvedModel string) {
	if resolvedModel != "" && resolvedModel != requestedModel {
		entry.Model = strings.Clone(resolvedModel)
		alias := strings.Clone(requestedModel)
		entry.Alias = &alias
	} else {
		// No alias mapping; keep whichever value is non-empty as the model.
		if resolvedModel != "" {
			entry.Model = strings.Clone(resolvedModel)
		} else if requestedModel != "" {
			entry.Model = strings.Clone(requestedModel)
		}
		entry.Alias = nil
	}
}

// applyResolvedAliasInfo copies the canonical model name and model family from the
// resolved key alias onto the entry when the alias config defines them. Both fields
// stay nil when no alias matched or the alias doesn't configure them.
func applyResolvedAliasInfo(entry *logstore.Log, resolvedAlias *schemas.ResolvedKeyAlias) {
	if resolvedAlias == nil {
		return
	}
	if resolvedAlias.ModelName != nil && *resolvedAlias.ModelName != "" {
		name := *resolvedAlias.ModelName
		entry.CanonicalModelName = &name
	}
	if resolvedAlias.ModelFamily != nil && *resolvedAlias.ModelFamily != "" {
		family := string(*resolvedAlias.ModelFamily)
		entry.AliasModelFamily = &family
	}
}

// applyServedModel records the model the provider named on the response body when
// it differs from the one the caller addressed, copied so the row does not keep
// the decoded response body alive.
func applyServedModel(entry *logstore.Log, result *schemas.BifrostResponse) {
	if entry == nil {
		return
	}
	// A passthrough that named no model (an Interactions poll) is recorded under the model or agent
	// the upstream reports running, so its records can be filtered and priced by it.
	if entry.Model == "" && result != nil && result.PassthroughResponse != nil && result.PassthroughResponse.ServedModel != "" {
		entry.Model = strings.Clone(result.PassthroughResponse.ServedModel)
		return
	}
	served := result.ServedModel()
	if served == "" || served == entry.Model {
		return
	}
	served = strings.Clone(served)
	entry.ServedModel = &served
}

// applyUserEmail records the governance-stamped user email on an LLM row when the context carries one.
func applyUserEmail(ctx *schemas.BifrostContext, entry *logstore.Log) {
	if email, _ := ctx.Value(schemas.BifrostContextKeyUserEmail).(string); email != "" {
		entry.UserEmail = new(clampString(email, maxPersistedUserEmailLen))
	}
}

// applyModelRoutingFields records the model router that took the request,
// when one did. It is called where the complexity fields are, so intermediate
// stream chunks skip the lookups. A name is published with its id, so it is
// read only when the id is set, and a request no router took costs one lookup
// and no allocation.
func applyModelRoutingFields(ctx context.Context, entry *logstore.Log) {
	if routerID, _ := ctx.Value(schemas.BifrostContextKeyModelRouterID).(string); routerID != "" {
		routerName, _ := ctx.Value(schemas.BifrostContextKeyModelRouterName).(string)
		entry.ModelRouterID, entry.ModelRouterName = schemas.Ptr(routerID), schemas.Ptr(routerName)
	}
}

// applyOutputFieldsToEntry sets common output fields on a log entry.
func applyOutputFieldsToEntry(
	entry *logstore.Log,
	selectedKeyID, selectedKeyName string,
	virtualKeyID, virtualKeyName string,
	routingRuleID, routingRuleName string,
	selectedPromptID, selectedPromptName, selectedPromptVersion string,
	teamID, teamName string,
	customerID, customerName string,
	userID, userName string,
	businessUnitID, businessUnitName string,
	projectID, projectName string,
	numberOfRetries int,
	latency int64,
	upstreamLatency, overheadLatency *int64,
	attemptTrail []schemas.KeyAttemptRecord,
) {
	entry.SelectedKeyID = selectedKeyID
	entry.SelectedKeyName = selectedKeyName
	if virtualKeyID != "" {
		entry.VirtualKeyID = &virtualKeyID
	}
	if virtualKeyName != "" {
		entry.VirtualKeyName = &virtualKeyName
	}
	if routingRuleID != "" {
		entry.RoutingRuleID = &routingRuleID
	}
	if routingRuleName != "" {
		entry.RoutingRuleName = &routingRuleName
	}
	if selectedPromptID != "" {
		entry.SelectedPromptID = &selectedPromptID
	}
	if selectedPromptName != "" {
		entry.SelectedPromptName = &selectedPromptName
	}
	if selectedPromptVersion != "" {
		entry.SelectedPromptVersion = &selectedPromptVersion
	}
	if teamID != "" {
		entry.TeamID = &teamID
	}
	if teamName != "" {
		entry.TeamName = &teamName
	}
	if customerID != "" {
		entry.CustomerID = &customerID
	}
	if customerName != "" {
		entry.CustomerName = &customerName
	}
	if userID != "" {
		entry.UserID = &userID
	}
	if userName != "" {
		entry.UserName = &userName
	}
	if businessUnitID != "" {
		entry.BusinessUnitID = &businessUnitID
	}
	if businessUnitName != "" {
		entry.BusinessUnitName = &businessUnitName
	}
	if projectID != "" {
		entry.ProjectID = &projectID
	}
	if projectName != "" {
		entry.ProjectName = &projectName
	}
	if numberOfRetries != 0 {
		entry.NumberOfRetries = numberOfRetries
	}
	if latency != 0 {
		latF := float64(latency)
		entry.Latency = &latF
	}
	setUpstreamOverheadLatency(entry, upstreamLatency, overheadLatency)
	if len(attemptTrail) > 0 {
		// A copy, so the fail reason, which can point into a provider error body, is replaced without changing the shared trail.
		trail := make([]schemas.KeyAttemptRecord, len(attemptTrail))
		for i, a := range attemptTrail {
			a.FailReason = ownedString(a.FailReason, nil) // key IDs and names come from configuration
			trail[i] = a
		}
		entry.AttemptTrailParsed = trail
	}
}

// setUpstreamOverheadLatency copies upstream/overhead onto the entry. nil stays nil,
// so an absent measurement is never persisted as zero.
func setUpstreamOverheadLatency(entry *logstore.Log, upstreamLatency, overheadLatency *int64) {
	if upstreamLatency != nil {
		upF := float64(*upstreamLatency)
		entry.UpstreamLatency = &upF
	}
	if overheadLatency != nil {
		ovF := float64(*overheadLatency)
		entry.OverheadLatency = &ovF
	}
}

// applyUpstreamOverheadToEntry copies upstream/overhead from a response's ExtraFields
// onto the entry. Used by the streaming path.
func applyUpstreamOverheadToEntry(entry *logstore.Log, ef *schemas.BifrostResponseExtraFields) {
	if ef == nil {
		return
	}
	setUpstreamOverheadLatency(entry, ef.UpstreamLatency, ef.OverheadLatency)
}

// omitBinaryBodies replaces the body columns of log that hold binary data with
// a size placeholder. Bodies are copied into the entry as raw bytes (audio
// passthrough responses, multipart uploads, Bedrock event streams), and their
// NUL bytes and invalid UTF-8 are rejected by Postgres TEXT, failing the whole
// batch INSERT; even where a store accepts them they render as garbage.
func omitBinaryBodies(log *logstore.Log) {
	log.RawRequest = omitBinaryBody(log.RawRequest)
	log.RawResponse = omitBinaryBody(log.RawResponse)
	log.PassthroughRequestBody = omitBinaryBody(log.PassthroughRequestBody)
	log.PassthroughResponseBody = omitBinaryBody(log.PassthroughResponseBody)
}

// omitBinaryBody returns s when it is text and a "<binary content omitted: N
// bytes>" placeholder otherwise. A partial UTF-8 sequence at the very end is a
// preview cut by byte count, not binary data, so it is dropped and the text
// kept.
func omitBinaryBody(s string) string {
	if s == "" {
		return s
	}
	text := s
	for i := len(text) - 1; i >= 0 && i >= len(text)-utf8.UTFMax; i-- {
		if utf8.RuneStart(text[i]) {
			if !utf8.FullRuneInString(text[i:]) {
				text = text[:i]
			}
			break
		}
	}
	if strings.IndexByte(text, 0) < 0 && utf8.ValidString(text) {
		return text
	}
	return fmt.Sprintf("<binary content omitted: %d bytes>", len(s))
}
