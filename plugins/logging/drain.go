package logging

import (
	"context"
	"errors"
	"time"

	"github.com/maximhq/bifrost/framework/logstore"
)

// releaseUsageClaim ends a parked row's hold on its request's usage claim. It is safe to call more than once.
func releaseUsageClaim(row *logstore.Log) {
	if row == nil || row.UsageClaim == nil {
		return
	}
	claim := row.UsageClaim
	row.UsageClaim = nil
	claim.Unpark()
}

// dropParkedInjectRows drops the LLM and relay rows parked for Inject in containers created at or before
// cutoff, and releases their usage claims, since the rows will never reach the writer queue. Each row is
// counted as dropped before its claim is released, so a usage sync that sees the claim gone finds the drop in
// its flush count (see FlushWrites). The stale sweep
// drops containers past their TTL; Cleanup drops every container, since nothing drains them after shutdown.
func (p *LoggerPlugin) dropParkedInjectRows(cutoff time.Time) {
	p.pendingLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*pendingInjectEntries); ok {
			// Only the path that removes the container owns its rows; Inject may have taken it already.
			if !pending.createdAt.After(cutoff) && p.pendingLogsToInject.CompareAndDelete(key, pending) {
				pending.mu.Lock()
				// A producer that loaded this container before the delete sees drained and writes its row
				// directly, instead of parking a claim nobody releases.
				pending.drained = true
				for _, entry := range pending.entries {
					p.countDrop()
					releaseUsageClaim(entry)
				}
				pending.mu.Unlock()
			}
		}
		return true
	})
	p.pendingRelayLogsToInject.Range(func(key, value any) bool {
		if pending, ok := value.(*pendingRelayInjectEntries); ok {
			if !pending.createdAt.After(cutoff) && p.pendingRelayLogsToInject.CompareAndDelete(key, pending) {
				pending.mu.Lock()
				// As above: a late producer writes its row directly instead of parking it here.
				pending.drained = true
				for _, item := range pending.entries {
					p.countDrop()
					item.claim.Unpark()
				}
				pending.mu.Unlock()
			}
		}
		return true
	})
}

// FlushWrites returns once every entry queued before the call has been handled by the batch writer: written
// to the log store, or dropped. A governance usage sync calls it after a freeze drained the tickets, when every
// charged request has queued its row. It queues a marker (writeQueueEntry.flushed) behind them; the batch
// writer flushes as soon as it holds the marker, instead of waiting for its interval, and closes the marker's
// channel once that batch is written.
//
// dropped is how many rows the plugin dropped, after the writer's retries or from a full queue, since the
// count the previous FlushWrites returned. Those are the rows that may be missing from what the caller is about
// to read, so a caller that gets a nonzero count reads logs without their usage and should say so and run
// again. The writer stamps each marker with the plugin's drop total, and only a returned count moves the
// reported total, so a flush that fails, or whose caller gave up, leaves its drops to the next one. The count
// can also hold drops of rows queued after this call but dropped before the marker was answered, so it errs
// high, never low, as long as one caller flushes at a time. FlushWrites fails when the plugin shuts
// down first, since Cleanup's drain does not answer the marker, and when the batch writer has stopped, as it
// does once the context given to Init ends.
func (p *LoggerPlugin) FlushWrites(ctx context.Context) (dropped int64, err error) {
	if p.closed.Load() {
		return 0, errLoggingPluginClosed
	}
	defer func() {
		// Cleanup can close writeQueue between the check above and the send, as sendLogToQueue also allows for.
		if recover() != nil {
			dropped, err = 0, errLoggingPluginClosed
		}
	}()
	marker := &writeQueueEntry{flushed: make(chan struct{})}
	select {
	case p.writeQueue <- marker:
	case <-p.done:
		return 0, errLoggingPluginClosed
	case <-p.batchWriterDone:
		return 0, errLoggingPluginClosed
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case <-marker.flushed:
		return max(marker.drops-p.reportedDrops.Swap(marker.drops), 0), nil
	case <-p.done:
		return 0, errLoggingPluginClosed
	case <-p.batchWriterDone:
		return 0, errLoggingPluginClosed
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// errLoggingPluginClosed is what FlushWrites returns once Cleanup has begun or the batch writer has stopped.
var errLoggingPluginClosed = errors.New("logging plugin is closed")
