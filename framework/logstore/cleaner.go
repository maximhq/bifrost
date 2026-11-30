package logstore

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	cleanupInterval = 24 * time.Hour
	// postgresCleanupInterval is shorter because only the replica holding a table's retention lock does any work.
	postgresCleanupInterval = time.Hour
	defaultRetentionDays    = 365

	// defaultMemorySnapshotRetentionDays is how long memory snapshots are kept
	// when CleanerConfig.MemorySnapshotRetentionDays is below 1.
	defaultMemorySnapshotRetentionDays = 7

	// batchSize is how many expired rows one retention statement deletes. At
	// ~5.6M expired rows per day, 100-row batches under a 30-minute cap could
	// never catch up; 5000 keeps each statement short (one index range walk,
	// a bounded WAL burst) while finishing a day of expiry in about a thousand
	// statements.
	batchSize = 5000

	// cleanupRunCeiling bounds one retention pass. The pass normally runs until
	// no expired rows remain; the ceiling only stops a pathological backlog
	// (for example after retention was shortened) from holding a connection
	// indefinitely. The next run continues where this one stopped.
	cleanupRunCeiling = 6 * time.Hour

	// cleanupLogsShareNum/cleanupLogsShareDen is the share of a pass's remaining
	// time the logs table may use when other tables are cleaned too; the rest is
	// reserved so a logs backlog cannot starve retention on mcp_tool_logs or on
	// Warp's topic tables.
	cleanupLogsShareNum = 5
	cleanupLogsShareDen = 6

	// reclaimStepPages is how many freed pages one incremental_vacuum step
	// returns to the OS. Steps are separate statements so writers can run
	// between them.
	reclaimStepPages = 2000

	// cleanupProgressEvery is how many batches pass between Debug progress lines.
	cleanupProgressEvery = 100

	// cleanupGrowAfter is how many batches in a row must succeed before a shrunk batch size doubles again.
	cleanupGrowAfter = 20
)

// LogRetentionManager defines the interface for managing log retention and deletion
type LogRetentionManager interface {
	DeleteLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
}

// MCPToolLogRetentionManager is implemented by stores that can also expire
// mcp_tool_logs rows. It is a separate, optional interface so wrappers that
// only implement LogRetentionManager keep compiling; the cleaner applies MCP
// retention when the manager it was given implements this too.
type MCPToolLogRetentionManager interface {
	DeleteMCPToolLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
}

// RelayLogRetentionManager is implemented by stores that can expire
// relay_logs rows. Optional for the same reason MCPToolLogRetentionManager is.
type RelayLogRetentionManager interface {
	DeleteRelayLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
}

// WarpTopicRetentionManager is implemented by stores that keep Warp's topic
// rows. Optional for the same reason MCPToolLogRetentionManager is. Both tables
// hold rows about individual logs, and expire on the log's own created time so
// neither outlives the log it describes.
type WarpTopicRetentionManager interface {
	DeleteWarpTopicAssignmentsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
	DeleteWarpTopicUnmatchedBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
}

// MemorySnapshotRetentionManager is implemented by stores that keep memory
// snapshots. Optional for the same reason MCPToolLogRetentionManager is.
// Snapshots expire on their own retention (CleanerConfig.MemorySnapshotRetentionDays),
// not the logs'.
type MemorySnapshotRetentionManager interface {
	DeleteMemorySnapshotsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
}

// SpaceReclaimer is implemented by stores whose engine keeps deleted pages in
// the file until told to release them (SQLite). Optional for the same reason
// MCPToolLogRetentionManager is. The cleaner calls it after a retention pass.
type SpaceReclaimer interface {
	// ReclaimSpace returns up to maxPages freed pages to the filesystem per
	// step, repeating until nothing is left to free or ctx ends. It returns
	// the number of pages released and is a no-op where the engine does not
	// need it.
	ReclaimSpace(ctx context.Context, maxPages int) (int64, error)
}

// RetentionScheduler is how the cleaner reads a store's retention interval; every LogStore implements it.
type RetentionScheduler interface {
	RetentionInterval() time.Duration
}

// CleanerConfig holds configuration for the log cleaner
type CleanerConfig struct {
	RetentionDays int
	// MemorySnapshotRetentionDays is how many days memory snapshots are kept,
	// whatever RetentionDays is; below 1 it is
	// defaultMemorySnapshotRetentionDays.
	MemorySnapshotRetentionDays int
}

// LogsCleaner manages the cleanup of old logs
type LogsCleaner struct {
	manager     LogRetentionManager
	config      CleanerConfig
	logger      schemas.Logger
	stopCleanup chan struct{}
	mu          sync.Mutex
	// batchSizes keeps each table's batch size after a statement timeout shrank it, so later passes start there.
	batchSizes map[string]int
}

// NewLogsCleaner creates a new LogsCleaner instance
func NewLogsCleaner(manager LogRetentionManager, config CleanerConfig, logger schemas.Logger) *LogsCleaner {
	return &LogsCleaner{
		manager: manager,
		config:  config,
		logger:  logger,
	}
}

// RetentionDays is the retention period the next cleanup pass will use.
func (c *LogsCleaner) RetentionDays() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config.RetentionDays
}

// UpdateRetentionDays updates the retention period used by subsequent cleanup
// passes. A pass already in progress keeps its cutoff for both log tables.
func (c *LogsCleaner) UpdateRetentionDays(retentionDays int) {
	c.mu.Lock()
	c.config.RetentionDays = retentionDays
	c.mu.Unlock()
}

// UpdateMemorySnapshotRetentionDays updates how many days memory snapshots are
// kept, from the next cleanup pass on. A pass already in progress keeps its
// cutoff.
func (c *LogsCleaner) UpdateMemorySnapshotRetentionDays(retentionDays int) {
	c.mu.Lock()
	c.config.MemorySnapshotRetentionDays = retentionDays
	c.mu.Unlock()
}

// StartCleanupRoutine starts a goroutine that periodically cleans up old logs
func (c *LogsCleaner) StartCleanupRoutine() {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Return early if already running
	if c.stopCleanup != nil {
		c.logger.Debug("log cleanup routine already running")
		return
	}

	c.stopCleanup = make(chan struct{})
	stopCh := c.stopCleanup

	go func() {
		// At the beginning, we will cleanup the logs
		c.runCleanupPass(stopCh)
		// Calculate initial delay with jitter
		timer := time.NewTimer(c.nextRunDuration())
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				// Run cleanup
				c.runCleanupPass(stopCh)

				// Reset timer with new jitter for next run
				timer.Reset(c.nextRunDuration())

			case <-stopCh:
				c.logger.Info("log cleanup routine stopped")
				return
			}
		}
	}()
	c.logger.Info("log cleanup routine started")
}

// StopCleanupRoutine gracefully stops the cleanup goroutine
func (c *LogsCleaner) StopCleanupRoutine() {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Return early if already stopped
	if c.stopCleanup == nil {
		c.logger.Debug("log cleanup routine already stopped")
		return
	}

	close(c.stopCleanup)
	c.stopCleanup = nil
}

// runCleanupPass runs one retention pass bounded by cleanupRunCeiling. Closing
// stopCh cancels the pass between batches so StopCleanupRoutine does not wait
// for a long backlog to drain.
func (c *LogsCleaner) runCleanupPass(stopCh <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupRunCeiling)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-done:
		}
	}()
	c.cleanupOldLogs(ctx)
}

// cleanupOldLogs deletes logs, and MCP tool logs, relay logs and Warp topic rows
// when the manager supports them, older than the retention period, and memory
// snapshots older than their own retention. Each table is drained in batches
// until no expired rows remain or ctx ends.
func (c *LogsCleaner) cleanupOldLogs(ctx context.Context) {
	c.mu.Lock()
	retentionDays := c.config.RetentionDays
	snapshotRetentionDays := c.config.MemorySnapshotRetentionDays
	c.mu.Unlock()
	if retentionDays < 1 {
		retentionDays = defaultRetentionDays
	}
	if snapshotRetentionDays < 1 {
		snapshotRetentionDays = defaultMemorySnapshotRetentionDays
	}

	// Calculate cutoff time
	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -retentionDays)
	c.logger.Info("starting log cleanup: deleting logs older than %s (retention: %d days)", cutoff.Format(time.RFC3339), retentionDays)
	// Reclaim runs even when this pass deleted nothing: an earlier pass may have
	// stopped at its time ceiling or on an error with freed pages still waiting,
	// and with an empty freelist the call returns without taking the write lock.
	defer c.reclaimSpace(ctx)

	// The tables after logs share what logs left. Each may use an equal part of
	// the time remaining when it starts, so an endless backlog on one cannot
	// starve the ones after it; time a table does not use passes to the rest,
	// and the last may use all that remains. Warp's topic rows and the memory
	// snapshots go last: they are narrow and indexed on the cutoff column. Every
	// table but the memory snapshots expires on the logs cutoff.
	type expiringTable struct {
		label       string
		cutoff      time.Time
		deleteBatch func(context.Context, time.Time, int) (int64, error)
	}
	var rest []expiringTable
	if mcp, ok := c.manager.(MCPToolLogRetentionManager); ok {
		rest = append(rest, expiringTable{"MCP tool logs", cutoff, mcp.DeleteMCPToolLogsBatch})
	}
	if endpoints, ok := c.manager.(RelayLogRetentionManager); ok {
		rest = append(rest, expiringTable{"relay logs", cutoff, endpoints.DeleteRelayLogsBatch})
	}
	if topics, ok := c.manager.(WarpTopicRetentionManager); ok {
		rest = append(rest,
			expiringTable{"Warp topic assignments", cutoff, topics.DeleteWarpTopicAssignmentsBatch},
			expiringTable{"Warp unmatched requests", cutoff, topics.DeleteWarpTopicUnmatchedBatch})
	}
	if snapshots, ok := c.manager.(MemorySnapshotRetentionManager); ok {
		rest = append(rest, expiringTable{"memory snapshots", now.AddDate(0, 0, -snapshotRetentionDays), snapshots.DeleteMemorySnapshotsBatch})
	}

	// A logs backlog can outlast the whole pass, and a logs delete can fail on
	// every run. Neither may starve the tables after it of retention, so logs get
	// their own sub-deadline that leaves a reserved share of the pass for the
	// rest, and the rest run whatever the logs outcome, unless the pass itself
	// has ended (stopped or past its deadline).
	logsCtx, cancelLogs := ctx, context.CancelFunc(func() {})
	if deadline, ok := ctx.Deadline(); ok && len(rest) > 0 {
		logsBudget := time.Until(deadline) * cleanupLogsShareNum / cleanupLogsShareDen
		logsCtx, cancelLogs = context.WithTimeout(ctx, logsBudget)
	}
	c.drainExpired(logsCtx, "logs", cutoff, c.manager.DeleteLogsBatch)
	cancelLogs()

	for index, table := range rest {
		if ctx.Err() != nil {
			return
		}
		tableCtx, cancelTable := ctx, context.CancelFunc(func() {})
		if deadline, ok := ctx.Deadline(); ok && index < len(rest)-1 {
			tableCtx, cancelTable = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(rest)-index))
		}
		c.drainExpired(tableCtx, table.label, table.cutoff, table.deleteBatch)
		cancelTable()
	}
}

// reclaimSpace hands pages freed by the retention pass back to the filesystem
// when the store supports it. A failure is logged and never fails the pass.
func (c *LogsCleaner) reclaimSpace(ctx context.Context) {
	reclaimer, ok := c.manager.(SpaceReclaimer)
	if !ok || ctx.Err() != nil {
		return
	}
	pages, err := reclaimer.ReclaimSpace(ctx, reclaimStepPages)
	if err != nil {
		c.logger.Warn("log store space reclaim failed after %d pages: %v", pages, err)
		return
	}
	if pages > 0 {
		c.logger.Info("log store space reclaim released %d pages", pages)
	}
}

// drainExpired calls deleteBatch until it deletes nothing, another replica holds the table, or ctx ends.
// It returns false when the table stopped early (cancellation or an error).
func (c *LogsCleaner) drainExpired(ctx context.Context, label string, cutoff time.Time, deleteBatch func(context.Context, time.Time, int) (int64, error)) bool {
	totalDeleted := int64(0)
	batchCount := 0
	size := c.batchSizeFor(label)
	streak := 0

	for {
		// Check if context is cancelled
		select {
		case <-ctx.Done():
			c.logger.Warn("%s cleanup stopped after %d rows in %d batches: %v", label, totalDeleted, batchCount, ctx.Err())
			return false
		default:
		}

		// A DELETE queued ahead of another node's pending ALTER TABLE stalls that
		// node's migration; hold off between batches until the lock is released.
		if !c.waitForMigrationWindow(ctx) {
			c.logger.Warn("%s cleanup stopped after %d rows in %d batches: %v", label, totalDeleted, batchCount, ctx.Err())
			return false
		}

		deleted, err := deleteBatch(ctx, cutoff, size)
		if errors.Is(err, ErrRetentionBusy) {
			c.logger.Debug("%s cleanup yielded to another replica after %d rows in %d batches", label, totalDeleted, batchCount)
			return true
		}
		// A timed-out batch rolls back whole and the next pass picks the same rows, so retry those rows in a smaller batch.
		if err != nil && ctx.Err() == nil && size > 1 && IsPostgresStatementTimeoutError(err) {
			size = max(size/2, 1)
			streak = 0
			c.setBatchSize(label, size)
			c.logger.Warn("%s cleanup batch hit the statement timeout; retrying with %d rows per batch", label, size)
			continue
		}
		if err != nil {
			c.logger.Error("failed to delete old %s: %v", label, err)
			return false
		}

		if deleted == 0 {
			// No more logs to delete
			break
		}

		totalDeleted += deleted
		batchCount++
		if batchCount%cleanupProgressEvery == 0 {
			c.logger.Debug("%s cleanup progress: %d rows deleted in %d batches", label, totalDeleted, batchCount)
		}

		// A short batch can mean another session took some of the picked rows, so only an empty batch ends the drain.
		// ClickHouse deletes the whole expired range in one statement and returns a count above batchSize (#7098).
		if deleted > int64(size) {
			break
		}

		if size < batchSize {
			if streak++; streak >= cleanupGrowAfter {
				size = min(size*2, batchSize)
				streak = 0
				c.setBatchSize(label, size)
			}
		}
	}

	if totalDeleted > 0 {
		c.logger.Info("%s cleanup completed: deleted %d rows in %d batches", label, totalDeleted, batchCount)
	} else {
		c.logger.Debug("%s cleanup completed: nothing older than the cutoff", label)
	}
	return true
}

// batchSizeFor is label's batch size: batchSize unless a statement timeout shrank it.
func (c *LogsCleaner) batchSizeFor(label string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if size, ok := c.batchSizes[label]; ok {
		return size
	}
	return batchSize
}

// setBatchSize records label's batch size, so later passes start from it.
func (c *LogsCleaner) setBatchSize(label string, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.batchSizes == nil {
		c.batchSizes = make(map[string]int)
	}
	c.batchSizes[label] = size
}

// cleanupMigrationPollInterval is how often a paused retention pass re-checks
// the migration lock.
var cleanupMigrationPollInterval = time.Second

// waitForMigrationWindow blocks while the manager reports a migration in
// progress, polling every cleanupMigrationPollInterval. It returns false only
// when ctx ends first, so the pass deadline still bounds the wait. A manager
// without a MaintenanceGate never pauses.
func (c *LogsCleaner) waitForMigrationWindow(ctx context.Context) bool {
	if !MigrationInProgressFor(ctx, c.manager) {
		return true
	}
	c.logger.Info("log cleanup paused: migration lock is held by another node")
	timer := time.NewTimer(cleanupMigrationPollInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
		if !MigrationInProgressFor(ctx, c.manager) {
			c.logger.Info("log cleanup resumed: migration lock released")
			return true
		}
		timer.Reset(cleanupMigrationPollInterval)
	}
}

// nextRunDuration is the store's retention interval plus a jitter of 1/96 to 1/48 of it (15-30 minutes on a day).
func (c *LogsCleaner) nextRunDuration() time.Duration {
	interval := cleanupInterval
	if scheduler, ok := c.manager.(RetentionScheduler); ok && scheduler.RetentionInterval() > 0 {
		interval = scheduler.RetentionInterval()
	}
	return calculateNextRunDuration(interval)
}

// calculateNextRunDuration returns interval plus a random jitter between interval/96 and interval/48.
func calculateNextRunDuration(interval time.Duration) time.Duration {
	minJitter := interval / 96
	return interval + minJitter + time.Duration(rand.Int63n(int64(minJitter)+1))
}
