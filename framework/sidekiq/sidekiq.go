package sidekiq

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// Store is the narrow subset of configstore the runner needs.
type Store interface {
	CreateSidekiqJob(ctx context.Context, job *tables.TableSidekiqJob) error
	GetSidekiqJob(ctx context.Context, id string) (*tables.TableSidekiqJob, error)
	// ClaimSidekiqJob atomically claims a job for runnerID; returns true only for the winner.
	ClaimSidekiqJob(ctx context.Context, id, runnerID string, staleBefore time.Time) (bool, error)
	// ClaimPartitionedSidekiqJob claims a partitioning-keyed job only when it is next in
	// line for its key (no other same-key job running, no older same-key job pending).
	ClaimPartitionedSidekiqJob(ctx context.Context, id, runnerID string, staleBefore time.Time, partitioningKey string, createdAt time.Time) (bool, error)
	// HeartbeatSidekiqJob bumps updated_at for a job still owned by runnerID; returns false on lost ownership.
	HeartbeatSidekiqJob(ctx context.Context, id, runnerID string) (bool, error)
	UpdateSidekiqJobProgress(ctx context.Context, id, runnerID, metadata string) error
	CompleteSidekiqJob(ctx context.Context, id, runnerID, metadata string) error
	FailSidekiqJob(ctx context.Context, id, runnerID, metadata, lastErr string) error
	// CancelSidekiqJob flips a pending or running job to cancelled. Returns true only
	// when this call performed the transition (false = unknown or already terminal).
	CancelSidekiqJob(ctx context.Context, id string) (bool, error)
	// FinalizeCancelledSidekiqJob stores the last metadata snapshot of a cancelled job
	// so its partial progress survives.
	FinalizeCancelledSidekiqJob(ctx context.Context, id, runnerID, metadata string) error
	// ListClaimableSidekiqJobs returns pending jobs and running jobs whose heartbeat is older than staleBefore.
	ListClaimableSidekiqJobs(ctx context.Context, staleBefore time.Time) ([]tables.TableSidekiqJob, error)
	// DeleteTerminalSidekiqJobs deletes up to limit finished jobs of kind last updated before the cutoff.
	DeleteTerminalSidekiqJobs(ctx context.Context, kind string, before time.Time, limit int) (int64, error)
}

// ProgressFunc persists a checkpoint and bumps the heartbeat. Handlers call it after each unit of work.
type ProgressFunc func(metadata string) error

// HandlerFunc processes one job. Receives the job row (read Metadata for the resume cursor) and a
// progress callback. Returns final metadata and an error. Nil error completes the job; non-nil fails it.
// The context is cancelled if this node loses ownership or on shutdown.
type HandlerFunc func(ctx context.Context, job tables.TableSidekiqJob, progress ProgressFunc) (finalMetadata string, err error)

// JobSummary is the kind-independent view of a job's progress, derived from its opaque metadata.
type JobSummary struct {
	Done    int64
	Total   int64
	Message string
}

// SummarizeFunc extracts a JobSummary from a job's metadata JSON. It must tolerate malformed input.
type SummarizeFunc func(metadata string) JobSummary

const (
	DispatchInterval  = 30 * time.Second
	HeartbeatInterval = 1 * time.Minute
	StaleAfter        = 15 * time.Minute
	// MaxAttempts caps re-claims before a job is permanently failed, preventing poison-job loops.
	MaxAttempts = 5
	// RetentionSweepInterval is how often the dispatcher deletes finished jobs
	// past their kind's retention.
	RetentionSweepInterval = time.Hour
	// retentionDeleteBatch bounds each retention delete so a large backlog never
	// holds one long lock on the job table.
	retentionDeleteBatch = 1000
)

// Runner owns the handler registry and job goroutine lifecycle.
type Runner struct {
	store    Store
	logger   schemas.Logger
	handlers map[string]HandlerFunc
	// summarizers holds the optional per-kind progress extractors, guarded by mu.
	summarizers map[string]SummarizeFunc
	quiet       map[string]struct{} // kinds whose completed jobs are left out of listings, guarded by mu
	// retention maps a kind to how long its finished jobs are kept, guarded by mu.
	retention map[string]time.Duration
	// lastSweep is when the dispatcher last ran the retention sweep; only its goroutine touches it.
	lastSweep time.Time
	sweeping  atomic.Bool // set while a retention sweep goroutine runs
	mu        sync.RWMutex

	// runnerID fences job mutations to the node that claimed the job.
	// Empty string disables the stale window so crashed jobs are immediately re-claimable.
	runnerID   string
	staleAfter atomic.Int64 // nanoseconds

	heartbeatInterval time.Duration

	// inflight tracks job IDs being processed on this node to prevent duplicate goroutines.
	inflightMu sync.Mutex
	inflight   map[string]struct{}

	// jobCancels maps a claimed job's ID to the cancel func of its handler context.
	// Cancel uses it to stop a job running on this node the moment the request lands,
	// instead of waiting up to a heartbeat interval for the status change to be noticed.
	// Entries exist only between claim and handler return.
	jobCancelsMu sync.Mutex
	jobCancels   map[string]context.CancelFunc

	// hold, when it reports true, keeps this node from claiming jobs: they stay pending and the next
	// dispatch tick tries again. Set once before any job is enqueued or the dispatcher starts.
	hold func() bool

	baseCtx context.Context
	cancel  context.CancelFunc
	sem     chan struct{}
	wg      sync.WaitGroup
}

// New creates a Runner. maxConcurrent bounds simultaneous job goroutines (<=0 defaults to 4).
// Pass the node ID as runnerID in cluster mode. Pass "" to make any running job immediately
// re-claimable on restart (no stale window).
func New(store Store, logger schemas.Logger, maxConcurrent int, runnerID string) *Runner {
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		store:             store,
		logger:            logger,
		handlers:          make(map[string]HandlerFunc),
		summarizers:       make(map[string]SummarizeFunc),
		quiet:             make(map[string]struct{}),
		retention:         make(map[string]time.Duration),
		runnerID:          runnerID,
		heartbeatInterval: HeartbeatInterval,
		inflight:          make(map[string]struct{}),
		jobCancels:        make(map[string]context.CancelFunc),
		baseCtx:           ctx,
		cancel:            cancel,
		sem:               make(chan struct{}, maxConcurrent),
	}
	if runnerID == "" {
		r.staleAfter.Store(0)
	} else {
		r.staleAfter.Store(int64(StaleAfter))
	}
	return r
}

// SetHold makes the runner leave jobs pending while held reports true. A job that already runs is not
// stopped. Call before any Enqueue or EnqueuePartitioned call and before StartDispatcher, since
// neither the write here nor the read in execute takes a lock.
func (r *Runner) SetHold(held func() bool) {
	r.hold = held
}

// Register binds a handler to a job kind. Call before enqueuing.
func (r *Runner) Register(kind string, fn HandlerFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[kind] = fn
}

// RegisterSummarizer binds a progress extractor to a job kind so generic views can show
// done/total without knowing the kind's metadata shape. Kinds without one report no progress.
func (r *Runner) RegisterSummarizer(kind string, fn SummarizeFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summarizers[kind] = fn
}

// RegisterQuietOnSuccess marks a kind as routine: a job of it that completed is
// left out of job listings, while one waiting, running, failed or cancelled is
// still shown. For work queued on a timer, which would otherwise fill a
// listing with runs nobody has to act on.
func (r *Runner) RegisterQuietOnSuccess(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.quiet[kind] = struct{}{}
}

// RegisterRetention keeps finished (completed, failed or cancelled) jobs of a
// kind for keep, after which the dispatcher deletes them. For work queued on
// a timer, whose rows would otherwise grow without bound. Kinds without a
// retention keep their jobs forever; keep <= 0 removes a registered one.
func (r *Runner) RegisterRetention(kind string, keep time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if keep <= 0 {
		delete(r.retention, kind)
		return
	}
	r.retention[kind] = keep
}

// sweepRetentionIfDue starts SweepRetention in its own goroutine at most once
// per RetentionSweepInterval, so a large backlog never delays the next
// dispatcher scan. A sweep still running skips the start, and the next tick
// retries. It returns a channel closed when the started sweep ends, or nil if
// none started. Only the dispatcher goroutine calls it.
func (r *Runner) sweepRetentionIfDue(ctx context.Context, now time.Time) <-chan struct{} {
	if !r.lastSweep.IsZero() && now.Sub(r.lastSweep) < RetentionSweepInterval {
		return nil
	}
	if !r.sweeping.CompareAndSwap(false, true) {
		return nil
	}
	r.lastSweep = now
	done := make(chan struct{})
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		defer r.sweeping.Store(false)
		r.SweepRetention(ctx, now)
	}()
	return done
}

// SweepRetention deletes, for every kind with a retention, the finished jobs
// last updated more than its retention before now, in bounded batches.
// Deleting is idempotent, so every node may sweep without coordination.
// Errors are logged and the kind is retried on the next sweep.
func (r *Runner) SweepRetention(ctx context.Context, now time.Time) {
	r.mu.RLock()
	kinds := make(map[string]time.Duration, len(r.retention))
	for kind, keep := range r.retention {
		kinds[kind] = keep
	}
	r.mu.RUnlock()
	for kind, keep := range kinds {
		before := now.Add(-keep)
		var total int64
		for ctx.Err() == nil {
			n, err := r.store.DeleteTerminalSidekiqJobs(ctx, kind, before, retentionDeleteBatch)
			if err != nil {
				r.logger.Warn("sidekiq: retention sweep for kind %s failed: %v", kind, err)
				break
			}
			total += n
			if n < retentionDeleteBatch {
				break
			}
		}
		if total > 0 {
			r.logger.Debug("sidekiq: deleted %d finished %s jobs older than %s", total, kind, keep)
		}
	}
}

// Retention returns how long finished jobs of kind are kept and whether the
// kind has a retention registered with RegisterRetention.
func (r *Runner) Retention(kind string) (time.Duration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	keep, ok := r.retention[kind]
	return keep, ok
}

// QuietOnSuccessKinds returns the kinds registered with RegisterQuietOnSuccess,
// sorted.
func (r *Runner) QuietOnSuccessKinds() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	kinds := make([]string, 0, len(r.quiet))
	for kind := range r.quiet {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// Summarize returns the progress of a job of the given kind and whether the kind has a summarizer.
func (r *Runner) Summarize(kind, metadata string) (JobSummary, bool) {
	r.mu.RLock()
	fn, ok := r.summarizers[kind]
	r.mu.RUnlock()
	if !ok {
		return JobSummary{}, false
	}
	return fn(metadata), true
}

func (r *Runner) handlerFor(kind string) (HandlerFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fn, ok := r.handlers[kind]
	return fn, ok
}

// Enqueue persists a new pending job and starts it as soon as a concurrency slot is free.
// Returns once the DB row is committed so the caller can respond immediately.
func (r *Runner) Enqueue(ctx context.Context, id, kind, metadata, createdBy string) error {
	return r.EnqueuePartitioned(ctx, id, kind, "", metadata, createdBy)
}

// EnqueuePartitioned is Enqueue for a job that must run serially within partitioningKey:
// jobs sharing a non-empty key run one-at-a-time in FIFO (created_at) order across
// the cluster (see ClaimPartitionedSidekiqJob). An empty key behaves exactly like
// Enqueue. The eager spawn is safe either way — a not-yet-runnable partitioned job
// simply fails to claim and is picked up later by the dispatcher.
func (r *Runner) EnqueuePartitioned(ctx context.Context, id, kind, partitioningKey, metadata, createdBy string) error {
	if _, ok := r.handlerFor(kind); !ok {
		return fmt.Errorf("sidekiq: no handler registered for kind %q", kind)
	}
	job := &tables.TableSidekiqJob{
		ID:              id,
		Kind:            kind,
		Status:          tables.SidekiqStatusPending,
		Metadata:        metadata,
		PartitioningKey: partitioningKey,
	}
	if createdBy != "" {
		job.CreatedByUserID = &createdBy
	}
	if err := r.store.CreateSidekiqJob(ctx, job); err != nil {
		return err
	}
	r.spawn(*job)
	return nil
}

// Cancel stops a pending or running job. It flips the durable row to cancelled
// first — so the dispatcher will not re-claim it and the reaper will not fail it,
// whatever happens next — and then cancels the handler's context if the job
// happens to be running on this node, which stops the work within one checkpoint
// instead of one heartbeat.
//
// A job owned by another node is stopped by that node's next heartbeat, which is
// fenced on status = running and therefore reads the cancellation as lost
// ownership. Cancelling an unknown or already-terminal job is a no-op: it returns
// false with no error, since the caller's intent ("this job should not be
// running") already holds.
func (r *Runner) Cancel(ctx context.Context, id string) (bool, error) {
	cancelled, err := r.store.CancelSidekiqJob(ctx, id)
	if err != nil {
		return false, err
	}
	// Signal the local handler even when the row was already terminal: another node
	// may have cancelled it while this node still runs the goroutine.
	r.cancelLocal(id)
	return cancelled, nil
}

// cancelLocal cancels the handler context of a job running on this node, if any.
func (r *Runner) cancelLocal(id string) {
	r.jobCancelsMu.Lock()
	cancel, ok := r.jobCancels[id]
	r.jobCancelsMu.Unlock()
	if ok {
		cancel()
	}
}

func (r *Runner) registerJobCancel(id string, cancel context.CancelFunc) (unregister func()) {
	r.jobCancelsMu.Lock()
	r.jobCancels[id] = cancel
	r.jobCancelsMu.Unlock()
	return func() {
		r.jobCancelsMu.Lock()
		delete(r.jobCancels, id)
		r.jobCancelsMu.Unlock()
	}
}

// isCancelled re-reads the job row to distinguish a cancellation from the other
// reasons a handler context dies (node shutdown, lost ownership). It is only
// consulted on the error path of a context-cancelled handler, so the extra read
// costs nothing in the normal case.
func (r *Runner) isCancelled(id string) bool {
	job, err := r.store.GetSidekiqJob(r.baseCtx, id)
	if err != nil || job == nil {
		return false
	}
	return job.Status == tables.SidekiqStatusCancelled
}

func (r *Runner) staleBefore() time.Time {
	return time.Now().Add(-time.Duration(r.staleAfter.Load()))
}

func (r *Runner) tryMarkInflight(id string) bool {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if _, ok := r.inflight[id]; ok {
		return false
	}
	r.inflight[id] = struct{}{}
	return true
}

func (r *Runner) clearInflight(id string) {
	r.inflightMu.Lock()
	delete(r.inflight, id)
	r.inflightMu.Unlock()
}

// spawn runs a job in its own goroutine, blocking until a concurrency slot is free.
// Used by Enqueue so an explicitly triggered job starts as soon as possible.
func (r *Runner) spawn(job tables.TableSidekiqJob) {
	if !r.tryMarkInflight(job.ID) {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.clearInflight(job.ID)
		select {
		case r.sem <- struct{}{}:
		case <-r.baseCtx.Done():
			return
		}
		defer func() { <-r.sem }()
		r.execute(job)
	}()
}

// execute claims the job and runs its handler. Uses a non-blocking claim so multiple nodes
// racing for the same job are safe: only the winner (RowsAffected == 1) proceeds.
// Panics are recovered and recorded as failures.
func (r *Runner) execute(job tables.TableSidekiqJob) {
	fn, ok := r.handlerFor(job.Kind)
	if !ok {
		r.logger.Warn("sidekiq: no handler for kind %s, skipping job %s", job.Kind, job.ID)
		return
	}

	if r.hold != nil && r.hold() {
		return
	}

	jobCtx, cancel := context.WithCancel(r.baseCtx)
	defer cancel()

	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("sidekiq: job %s (%s) panicked: %v", job.ID, job.Kind, rec)
			if err := r.store.FailSidekiqJob(r.baseCtx, job.ID, r.runnerID, "", fmt.Sprintf("panic: %v", rec)); err != nil {
				r.logger.Error("sidekiq: failed to mark panicked job %s failed: %v", job.ID, err)
			}
		}
	}()

	var claimed bool
	var err error
	if job.PartitioningKey != "" {
		// Partitioned jobs claim only when next in line for their key; a blocked one
		// stays pending and is retried on a later dispatch tick.
		claimed, err = r.store.ClaimPartitionedSidekiqJob(r.baseCtx, job.ID, r.runnerID, r.staleBefore(), job.PartitioningKey, job.CreatedAt)
	} else {
		claimed, err = r.store.ClaimSidekiqJob(r.baseCtx, job.ID, r.runnerID, r.staleBefore())
	}
	if err != nil {
		r.logger.Error("sidekiq: failed to claim job %s: %v", job.ID, err)
		return
	}
	if !claimed {
		return
	}

	// Re-fetch so the handler sees the latest metadata/cursor, not the snapshot from dispatch time.
	fresh, err := r.store.GetSidekiqJob(r.baseCtx, job.ID)
	if err != nil {
		r.logger.Error("sidekiq: failed to fetch job %s after claim: %v", job.ID, err)
		return
	}
	if fresh == nil {
		r.logger.Error("sidekiq: job %s vanished after claim", job.ID)
		return
	}
	job = *fresh

	if job.Attempts >= MaxAttempts {
		r.logger.Warn("sidekiq: job %s (%s) exceeded max attempts (%d)", job.ID, job.Kind, MaxAttempts)
		if ferr := r.store.FailSidekiqJob(r.baseCtx, job.ID, r.runnerID, job.Metadata, fmt.Sprintf("exceeded max attempts (%d)", MaxAttempts)); ferr != nil {
			r.logger.Error("sidekiq: failed to fail exhausted job %s: %v", job.ID, ferr)
		}
		return
	}

	// Expose the handler's cancel func so an in-process Cancel stops this job at once.
	// Registered after the claim (only the owner can be asked to stop) and removed as
	// soon as the handler returns.
	unregisterCancel := r.registerJobCancel(job.ID, cancel)
	defer unregisterCancel()
	// A cancel that landed between the claim and the registration above would have
	// found no cancel func; re-check the row so the job does not run on regardless.
	if r.isCancelled(job.ID) {
		cancel()
	}

	stopHeartbeat := r.startHeartbeat(jobCtx, cancel, job.ID)
	defer stopHeartbeat()

	progress := func(metadata string) error {
		return r.store.UpdateSidekiqJobProgress(r.baseCtx, job.ID, r.runnerID, metadata)
	}

	finalMetadata, err := fn(jobCtx, job, progress)
	if err != nil {
		// A cancelled job unwinds through this path too: the handler sees its context
		// die and returns ctx.Err(), or its next checkpoint fails because the row is no
		// longer running. Neither is a failure — the status is already cancelled, so
		// only the partial progress needs persisting.
		if jobCtx.Err() != nil && r.isCancelled(job.ID) {
			r.logger.Info("sidekiq: job %s (%s) cancelled", job.ID, job.Kind)
			if cerr := r.store.FinalizeCancelledSidekiqJob(r.baseCtx, job.ID, r.runnerID, finalMetadata); cerr != nil {
				r.logger.Error("sidekiq: failed to store final progress for cancelled job %s: %v", job.ID, cerr)
			}
			return
		}
		r.logger.Error("sidekiq: job %s (%s) failed: %v", job.ID, job.Kind, err)
		if ferr := r.store.FailSidekiqJob(r.baseCtx, job.ID, r.runnerID, finalMetadata, err.Error()); ferr != nil {
			// Same race as the complete path: a cancel can land while the handler is
			// returning an unrelated error, in which case the fail is correctly rejected
			// (the row is no longer running). Honor the cancellation and persist progress.
			if r.isCancelled(job.ID) {
				r.logger.Info("sidekiq: job %s (%s) cancelled as it was failing", job.ID, job.Kind)
				if cerr := r.store.FinalizeCancelledSidekiqJob(r.baseCtx, job.ID, r.runnerID, finalMetadata); cerr != nil {
					r.logger.Error("sidekiq: failed to store final progress for cancelled job %s: %v", job.ID, cerr)
				}
				return
			}
			r.logger.Error("sidekiq: failed to mark job %s failed: %v", job.ID, ferr)
		}
		return
	}
	if cerr := r.store.CompleteSidekiqJob(r.baseCtx, job.ID, r.runnerID, finalMetadata); cerr != nil {
		// A cancel can land while the handler is finishing its last unit of work, in
		// which case the complete is correctly rejected (the row is no longer running).
		// Honor the cancellation rather than reporting a spurious failure.
		if r.isCancelled(job.ID) {
			r.logger.Info("sidekiq: job %s (%s) cancelled as it was completing", job.ID, job.Kind)
			if ferr := r.store.FinalizeCancelledSidekiqJob(r.baseCtx, job.ID, r.runnerID, finalMetadata); ferr != nil {
				r.logger.Error("sidekiq: failed to store final progress for cancelled job %s: %v", job.ID, ferr)
			}
			return
		}
		r.logger.Error("sidekiq: failed to mark job %s completed: %v", job.ID, cerr)
	}
}

// startHeartbeat periodically bumps updated_at so the job isn't judged stale.
// Cancels jobCtx if ownership is lost (job reaped and re-claimed elsewhere).
func (r *Runner) startHeartbeat(jobCtx context.Context, cancel context.CancelFunc, id string) (stop func()) {
	ticker := time.NewTicker(r.heartbeatInterval)
	done := make(chan struct{})
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				ok, err := r.store.HeartbeatSidekiqJob(r.baseCtx, id, r.runnerID)
				if err != nil {
					r.logger.Error("sidekiq: heartbeat for job %s failed: %v", id, err)
					continue
				}
				if !ok {
					r.logger.Warn("sidekiq: lost ownership of job %s, cancelling", id)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// StartDispatcher scans for claimable jobs on an interval. Uses non-blocking semaphore
// acquisition so it never spawns more goroutines than available concurrency slots —
// remaining jobs are left for the next tick. Runs one scan immediately on start.
func (r *Runner) StartDispatcher(interval, staleAfter time.Duration) (stop func()) {
	if interval <= 0 {
		interval = DispatchInterval
	}
	if staleAfter <= 0 {
		staleAfter = StaleAfter
	}
	r.staleAfter.Store(int64(staleAfter))
	ticker := time.NewTicker(interval)
	done := make(chan struct{})
	// sweepCtx ends an in-flight retention sweep when the dispatcher stops or the runner shuts down.
	sweepCtx, cancelSweep := context.WithCancel(r.baseCtx)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer ticker.Stop()
		defer cancelSweep()
		r.dispatchOnce()
		r.sweepRetentionIfDue(sweepCtx, time.Now())
		for {
			select {
			case <-done:
				return
			case <-r.baseCtx.Done():
				return
			case <-ticker.C:
				r.dispatchOnce()
				r.sweepRetentionIfDue(sweepCtx, time.Now())
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// dispatchOnce lists claimable jobs and spawns goroutines only for slots that are
// immediately available. Stops as soon as the semaphore is full so 1000 pending
// jobs never produce 1000 parked goroutines — the remainder are picked up next tick.
func (r *Runner) dispatchOnce() {
	jobs, err := r.store.ListClaimableSidekiqJobs(r.baseCtx, r.staleBefore())
	if err != nil {
		r.logger.Error("sidekiq: dispatcher failed to list claimable jobs: %v", err)
		return
	}
	for _, job := range jobs {
		if _, ok := r.handlerFor(job.Kind); !ok {
			r.logger.Warn("sidekiq: skipping job %s, no handler for kind %s", job.ID, job.Kind)
			continue
		}
		if !r.tryMarkInflight(job.ID) {
			continue
		}
		select {
		case r.sem <- struct{}{}:
		default:
			// Semaphore full; release inflight and stop — next tick picks up the rest.
			r.clearInflight(job.ID)
			return
		}
		job := job
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer r.clearInflight(job.ID)
			defer func() { <-r.sem }()
			r.execute(job)
		}()
	}
}

// Shutdown cancels the background context and waits for in-flight goroutines to return.
func (r *Runner) Shutdown() {
	r.cancel()
	r.wg.Wait()
}

// IsDuplicateJobError reports whether err is a primary-key collision on the job
// row, i.e. another node enqueued the same deterministic job ID first. Producers
// that derive the ID from the work itself (an archive window, a scheduled
// rotation) treat this as "someone else owns it", not as a failure. Matching on
// message text is the only option: the store surfaces the driver's error
// verbatim and defines no sentinel for it.
func IsDuplicateJobError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "unique index") ||
		strings.Contains(msg, "unique_violation") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicated key")
}
