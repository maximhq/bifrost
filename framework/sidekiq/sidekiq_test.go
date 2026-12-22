package sidekiq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jobState is the fake's in-memory model of one row.
type jobState struct {
	kind      string
	status    string
	owner     string
	metadata  string
	attempts  int
	updatedAt time.Time
}

// fakeStore is an in-memory Store for exercising the runner without a database. It
// models the atomic claim and owner fencing so multi-owner behaviour can be tested.
type fakeStore struct {
	mu         sync.Mutex
	jobs       map[string]*jobState
	created    []tables.TableSidekiqJob
	running    map[string]int // successful claim count per id
	progress   map[string]string
	completed  map[string]string
	failedMeta map[string]string
	failedErr  map[string]string
	// cancelledMeta records the final progress snapshot stored for a cancelled job.
	cancelledMeta map[string]string
	terminal      chan string
	// deleteHook, when set, runs before each DeleteTerminalSidekiqJobs call without the lock held;
	// call is 1-based across the store's lifetime, and a non-nil error fails that call.
	deleteHook  func(ctx context.Context, call int, kind string) error
	deleteCalls int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		jobs:          map[string]*jobState{},
		running:       map[string]int{},
		progress:      map[string]string{},
		completed:     map[string]string{},
		failedMeta:    map[string]string{},
		failedErr:     map[string]string{},
		cancelledMeta: map[string]string{},
		terminal:      make(chan string, 16),
	}
}

// seed inserts a job directly, bypassing Create (used to simulate rows left by a
// previous process). staleAge sets how long ago the last heartbeat was.
func (f *fakeStore) seed(id, kind, status string, staleAge time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[id] = &jobState{kind: kind, status: status, metadata: "{}", updatedAt: time.Now().Add(-staleAge)}
}

func (f *fakeStore) CreateSidekiqJob(_ context.Context, job *tables.TableSidekiqJob) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, *job)
	f.jobs[job.ID] = &jobState{kind: job.Kind, status: tables.SidekiqStatusPending, metadata: job.Metadata, updatedAt: time.Now()}
	return nil
}

func (f *fakeStore) GetSidekiqJob(_ context.Context, id string) (*tables.TableSidekiqJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return nil, nil
	}
	return &tables.TableSidekiqJob{ID: id, Kind: j.kind, Status: j.status, RunnerID: j.owner, Metadata: j.metadata, Attempts: j.attempts}, nil
}

func (f *fakeStore) ClaimSidekiqJob(_ context.Context, id, runnerID string, staleBefore time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return false, nil
	}
	claimable := j.status == tables.SidekiqStatusPending ||
		(j.status == tables.SidekiqStatusRunning && j.updatedAt.Before(staleBefore))
	if !claimable {
		return false, nil
	}
	j.status = tables.SidekiqStatusRunning
	j.owner = runnerID
	j.attempts++
	j.updatedAt = time.Now()
	f.running[id]++
	return true, nil
}

// ClaimPartitionedSidekiqJob: the fake ignores the partitioning guards (no runner
// test here exercises them) and behaves like ClaimSidekiqJob. The FIFO/exclusion
// logic is covered against the real store in configstore/sidekiq_test.go.
func (f *fakeStore) ClaimPartitionedSidekiqJob(ctx context.Context, id, runnerID string, staleBefore time.Time, _ string, _ time.Time) (bool, error) {
	return f.ClaimSidekiqJob(ctx, id, runnerID, staleBefore)
}

func (f *fakeStore) HeartbeatSidekiqJob(_ context.Context, id, runnerID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok || j.owner != runnerID || j.status != tables.SidekiqStatusRunning {
		return false, nil
	}
	j.updatedAt = time.Now()
	return true, nil
}

func (f *fakeStore) UpdateSidekiqJobProgress(_ context.Context, id, runnerID, metadata string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok || j.owner != runnerID {
		return errors.New("not owned by caller")
	}
	j.metadata = metadata
	j.updatedAt = time.Now()
	f.progress[id] = metadata
	return nil
}

func (f *fakeStore) CompleteSidekiqJob(_ context.Context, id, runnerID, metadata string) error {
	f.mu.Lock()
	j, ok := f.jobs[id]
	if !ok || j.owner != runnerID || j.status != tables.SidekiqStatusRunning {
		f.mu.Unlock()
		return errors.New("not owned by caller or no longer running")
	}
	j.status = tables.SidekiqStatusCompleted
	j.metadata = metadata
	f.completed[id] = metadata
	f.mu.Unlock()
	f.terminal <- id
	return nil
}

func (f *fakeStore) FailSidekiqJob(_ context.Context, id, runnerID, metadata, lastErr string) error {
	f.mu.Lock()
	j, ok := f.jobs[id]
	if !ok || j.owner != runnerID || j.status != tables.SidekiqStatusRunning {
		f.mu.Unlock()
		return errors.New("not owned by caller or no longer running")
	}
	j.status = tables.SidekiqStatusFailed
	if metadata != "" {
		j.metadata = metadata
	}
	f.failedMeta[id] = metadata
	f.failedErr[id] = lastErr
	f.mu.Unlock()
	f.terminal <- id
	return nil
}

func (f *fakeStore) CancelSidekiqJob(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok || tables.IsSidekiqTerminalStatus(j.status) {
		return false, nil
	}
	j.status = tables.SidekiqStatusCancelled
	j.updatedAt = time.Now()
	return true, nil
}

func (f *fakeStore) FinalizeCancelledSidekiqJob(_ context.Context, id, runnerID, metadata string) error {
	f.mu.Lock()
	j, ok := f.jobs[id]
	if !ok || j.status != tables.SidekiqStatusCancelled {
		f.mu.Unlock()
		return errors.New("not owned by caller or not cancelled")
	}
	// The real store fences the UPDATE on runner_id and treats a zero-row result
	// as success, so a stale runner writing to a re-claimed job is a silent no-op
	// rather than an error. Mirror that here instead of reporting a failure.
	if j.owner != runnerID {
		f.mu.Unlock()
		return nil
	}
	if metadata != "" {
		j.metadata = metadata
	}
	f.cancelledMeta[id] = metadata
	f.mu.Unlock()
	f.terminal <- id
	return nil
}

func (f *fakeStore) ListClaimableSidekiqJobs(_ context.Context, staleBefore time.Time) ([]tables.TableSidekiqJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tables.TableSidekiqJob
	for id, j := range f.jobs {
		if j.status == tables.SidekiqStatusPending ||
			(j.status == tables.SidekiqStatusRunning && j.updatedAt.Before(staleBefore)) {
			out = append(out, tables.TableSidekiqJob{ID: id, Kind: j.kind, Status: j.status, Metadata: j.metadata, Attempts: j.attempts})
		}
	}
	return out, nil
}

// DeleteTerminalSidekiqJobs deletes up to limit finished jobs of kind updated before the cutoff.
func (f *fakeStore) DeleteTerminalSidekiqJobs(ctx context.Context, kind string, before time.Time, limit int) (int64, error) {
	f.mu.Lock()
	f.deleteCalls++
	call, hook := f.deleteCalls, f.deleteHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, call, kind); err != nil {
			return 0, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, j := range f.jobs {
		if n >= int64(limit) {
			break
		}
		if j.kind == kind && tables.IsSidekiqTerminalStatus(j.status) && j.updatedAt.Before(before) {
			delete(f.jobs, id)
			n++
		}
	}
	return n, nil
}

// waitTerminal blocks until a job reaches a terminal state or the test times out.
func waitTerminal(t *testing.T, f *fakeStore) string {
	t.Helper()
	select {
	case id := <-f.terminal:
		return id
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job to reach a terminal state")
		return ""
	}
}

func testRunner(store Store) *Runner {
	return New(store, bifrost.NewDefaultLogger(schemas.LogLevelError), 4, "")
}

// testRunnerWithID builds a runner that identifies itself. An empty runner ID
// makes New set staleAfter to 0, so every running job reads as instantly stale
// and is immediately reclaimable — fine for a lone runner recovering its own
// leftovers, wrong for any test where two runners contend.
func testRunnerWithID(store Store, runnerID string) *Runner {
	return New(store, bifrost.NewDefaultLogger(schemas.LogLevelError), 4, runnerID)
}

// Kinds marked quiet are reported sorted and once, however often marked.
func TestQuietOnSuccessKinds(t *testing.T) {
	r := testRunner(newFakeStore())
	defer r.Shutdown()
	require.Empty(t, r.QuietOnSuccessKinds())
	r.RegisterQuietOnSuccess("upkeep")
	r.RegisterQuietOnSuccess("cleanup")
	r.RegisterQuietOnSuccess("upkeep")
	require.Equal(t, []string{"cleanup", "upkeep"}, r.QuietOnSuccessKinds())
}

func TestEnqueueRunsHandlerAndCompletes(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, progress ProgressFunc) (string, error) {
		_ = progress("checkpoint")
		return "final", nil
	})

	if err := r.Enqueue(context.Background(), "job1", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := waitTerminal(t, store)
	if id != "job1" {
		t.Fatalf("terminal id = %q, want job1", id)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.running["job1"] != 1 {
		t.Errorf("claimed %d times, want 1", store.running["job1"])
	}
	if store.progress["job1"] != "checkpoint" {
		t.Errorf("progress = %q, want checkpoint", store.progress["job1"])
	}
	if store.completed["job1"] != "final" {
		t.Errorf("completed metadata = %q, want final", store.completed["job1"])
	}
}

// A held runner leaves an enqueued job pending and runs it once the hold lifts.
func TestHoldKeepsJobsPending(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	defer r.Shutdown()
	var held atomic.Bool
	held.Store(true)
	r.SetHold(held.Load)
	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "done", nil
	})

	require.NoError(t, r.Enqueue(context.Background(), "job1", "k", "{}", ""))
	// Wait for the eager attempt to finish and release its inflight marker, so the checks below see its
	// outcome and the dispatch after the hold lifts cannot skip job1.
	r.wg.Wait()
	select {
	case id := <-store.terminal:
		t.Fatalf("job %s ran while held", id)
	default:
	}
	store.mu.Lock()
	require.Equal(t, tables.SidekiqStatusPending, store.jobs["job1"].status)
	store.mu.Unlock()

	held.Store(false)
	r.dispatchOnce()
	require.Equal(t, "job1", waitTerminal(t, store))
}

func TestHandlerErrorMarksFailed(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "partial", errors.New("boom")
	})

	if err := r.Enqueue(context.Background(), "job2", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitTerminal(t, store)

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.failedErr["job2"] != "boom" {
		t.Errorf("failed err = %q, want boom", store.failedErr["job2"])
	}
	if store.failedMeta["job2"] != "partial" {
		t.Errorf("failed metadata = %q, want partial", store.failedMeta["job2"])
	}
}

func TestHandlerPanicRecovered(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		panic("kaboom")
	})

	if err := r.Enqueue(context.Background(), "job3", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitTerminal(t, store)

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.failedErr["job3"] == "" {
		t.Errorf("expected a failure recorded for a panicking handler")
	}
}

// A cancel must stop the handler, land the job on "cancelled" rather than "failed",
// and keep the progress it had committed.
func TestCancelStopsRunningJobAndKeepsProgress(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	started := make(chan struct{})
	r.Register("k", func(ctx context.Context, _ tables.TableSidekiqJob, progress ProgressFunc) (string, error) {
		_ = progress("checkpoint")
		close(started)
		<-ctx.Done()
		return "partial", ctx.Err()
	})

	if err := r.Enqueue(context.Background(), "job5", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-started

	cancelled, err := r.Cancel(context.Background(), "job5")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !cancelled {
		t.Fatal("Cancel reported no transition for a running job")
	}
	waitTerminal(t, store)

	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.jobs["job5"].status; got != tables.SidekiqStatusCancelled {
		t.Errorf("status = %q, want cancelled", got)
	}
	if store.cancelledMeta["job5"] != "partial" {
		t.Errorf("cancelled metadata = %q, want partial", store.cancelledMeta["job5"])
	}
	if _, failed := store.failedErr["job5"]; failed {
		t.Error("a cancelled job must not also be recorded as failed")
	}
}

// Cancelling a job that already finished is a no-op, not an error: a click racing
// the final batch must not rewrite a completed job or surface a failure.
func TestCancelCompletedJobIsNoop(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "final", nil
	})

	if err := r.Enqueue(context.Background(), "job6", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitTerminal(t, store)

	cancelled, err := r.Cancel(context.Background(), "job6")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if cancelled {
		t.Error("Cancel reported a transition for an already-completed job")
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.jobs["job6"].status; got != tables.SidekiqStatusCompleted {
		t.Errorf("status = %q, want completed", got)
	}
}

// A cancelled job must never be picked back up by the dispatcher.
func TestCancelledJobIsNotClaimable(t *testing.T) {
	store := newFakeStore()
	store.seed("job7", "k", tables.SidekiqStatusCancelled, time.Hour)

	jobs, err := store.ListClaimableSidekiqJobs(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("ListClaimableSidekiqJobs: %v", err)
	}
	for _, j := range jobs {
		if j.ID == "job7" {
			t.Fatal("a cancelled job must not be claimable")
		}
	}
}

func TestEnqueueUnknownKindErrors(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	if err := r.Enqueue(context.Background(), "job4", "missing", "{}", ""); err == nil {
		t.Fatal("expected error enqueuing an unregistered kind")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.created) != 0 {
		t.Errorf("no job should be created for an unknown kind, got %d", len(store.created))
	}
}

// TestDispatcherRunsClaimableJobs verifies both a pending job and a stale running
// job (orphaned by a dead owner) are picked up and run.
func TestDispatcherRunsClaimableJobs(t *testing.T) {
	store := newFakeStore()
	store.seed("r1", "k", tables.SidekiqStatusRunning, 30*time.Minute) // stale, orphaned
	store.seed("r2", "k", tables.SidekiqStatusPending, 0)              // fresh pending
	r := testRunner(store)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "done", nil
	})

	r.dispatchOnce()

	got := map[string]bool{}
	got[waitTerminal(t, store)] = true
	got[waitTerminal(t, store)] = true
	if !got["r1"] || !got["r2"] {
		t.Errorf("expected both r1 and r2 to be dispatched, got %v", got)
	}
}

// TestClaimIsExclusiveAcrossOwners verifies only one owner wins a claim while the
// job is running with a fresh heartbeat.
func TestClaimIsExclusiveAcrossOwners(t *testing.T) {
	store := newFakeStore()
	store.seed("j", "k", tables.SidekiqStatusPending, 0)
	staleBefore := time.Now().Add(-StaleAfter)

	ok1, err := store.ClaimSidekiqJob(context.Background(), "j", "runner-A", staleBefore)
	if err != nil || !ok1 {
		t.Fatalf("first claim should win: ok=%v err=%v", ok1, err)
	}
	ok2, err := store.ClaimSidekiqJob(context.Background(), "j", "runner-B", staleBefore)
	if err != nil || ok2 {
		t.Fatalf("second claim should lose while job is running fresh: ok=%v err=%v", ok2, err)
	}
}

// TestRunnerRaceSingleWinner runs two runners (distinct owners) against one shared
// store and one pending job; exactly one must run it.
func TestRunnerRaceSingleWinner(t *testing.T) {
	store := newFakeStore()
	store.seed("race", "k", tables.SidekiqStatusPending, 0)
	handler := func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "done", nil
	}
	// Distinct runner IDs, as the doc comment above requires. With the empty ID
	// testRunner uses, staleAfter is 0, so the loser reads the winner's
	// microseconds-old claim as stale and re-claims it — the job then runs twice
	// and the original owner cannot complete it. That is the documented behaviour
	// of an unidentified runner, not a claim bug, but it makes this test racy.
	r1, r2 := testRunnerWithID(store, "runner-A"), testRunnerWithID(store, "runner-B")
	r1.Register("k", handler)
	r2.Register("k", handler)

	go r1.dispatchOnce()
	go r2.dispatchOnce()

	waitTerminal(t, store)

	// No second terminal should arrive.
	select {
	case id := <-store.terminal:
		t.Fatalf("job %s reached a terminal state twice; not a single winner", id)
	case <-time.After(200 * time.Millisecond):
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.running["race"] != 1 {
		t.Errorf("job claimed %d times, want exactly 1 winner", store.running["race"])
	}
}

// TestMaxAttemptsExhaustedFailsWithoutRunningHandler verifies that a job whose
// pre-claim attempt count has already reached MaxAttempts is failed permanently and
// its handler is never invoked. This guards the poison-job boundary in execute().
func TestMaxAttemptsExhaustedFailsWithoutRunningHandler(t *testing.T) {
	store := newFakeStore()
	store.seed("poison", "k", tables.SidekiqStatusPending, 0)
	// Simulate a job that has already been claimed MaxAttempts times.
	store.mu.Lock()
	store.jobs["poison"].attempts = MaxAttempts
	store.mu.Unlock()

	r := testRunner(store)
	handlerCalled := make(chan struct{}, 1)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		handlerCalled <- struct{}{}
		return "done", nil
	})

	r.dispatchOnce()

	if id := waitTerminal(t, store); id != "poison" {
		t.Fatalf("terminal id = %q, want poison", id)
	}
	select {
	case <-handlerCalled:
		t.Fatal("handler must not run for a job that has exhausted its attempts")
	default:
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.jobs["poison"].status != tables.SidekiqStatusFailed {
		t.Errorf("status = %q, want failed", store.jobs["poison"].status)
	}
	if _, ok := store.failedErr["poison"]; !ok {
		t.Error("expected a failure to be recorded for the exhausted job")
	}
	if _, ok := store.completed["poison"]; ok {
		t.Error("exhausted job must not be completed")
	}
}

// TestCompleteDoesNotOverwriteReapedFailure verifies the status guard on the
// terminal writes: once the reaper has flipped a running job to failed, a late
// CompleteSidekiqJob from its former owner must not resurrect it to completed.
func TestCompleteDoesNotOverwriteReapedFailure(t *testing.T) {
	store := newFakeStore()
	store.seed("stale", "k", tables.SidekiqStatusPending, 0)
	staleBefore := time.Now().Add(-StaleAfter)

	// Owner claims the job (status -> running).
	if ok, err := store.ClaimSidekiqJob(context.Background(), "stale", "runner-A", staleBefore); err != nil || !ok {
		t.Fatalf("claim should win: ok=%v err=%v", ok, err)
	}
	// Reaper fails the job out from under the still-running owner.
	store.mu.Lock()
	store.jobs["stale"].status = tables.SidekiqStatusFailed
	store.mu.Unlock()

	// The former owner finishing late must not overwrite the failed state.
	if err := store.CompleteSidekiqJob(context.Background(), "stale", "runner-A", "final"); err == nil {
		t.Fatal("CompleteSidekiqJob should fail once the job is no longer running")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.jobs["stale"].status != tables.SidekiqStatusFailed {
		t.Errorf("status = %q, want failed (must not be resurrected)", store.jobs["stale"].status)
	}
}

// TestHeartbeatCancelsOnLostOwnership verifies the owning runner cancels its
// in-flight handler when it discovers the job was re-claimed elsewhere.
func TestHeartbeatCancelsOnLostOwnership(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)
	r.heartbeatInterval = 5 * time.Millisecond // beat frequently for the test

	started := make(chan struct{})
	cancelled := make(chan struct{})
	r.Register("k", func(ctx context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		close(started)
		<-ctx.Done() // block until the heartbeat cancels us
		close(cancelled)
		return "", ctx.Err()
	})

	if err := r.Enqueue(context.Background(), "hb", "k", "{}", ""); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-started

	// Steal ownership out from under the runner; the next heartbeat sees the mismatch.
	store.mu.Lock()
	store.jobs["hb"].owner = "someone-else"
	store.mu.Unlock()

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler was not cancelled after losing ownership")
	}
}

// TestConcurrencySemaphoreBound verifies that at most maxConcurrent handlers run at
// the same time. Extra jobs wait behind the semaphore and run once a slot frees.
func TestConcurrencySemaphoreBound(t *testing.T) {
	const maxConcurrent = 2
	store := newFakeStore()
	r := New(store, testRunner(store).logger, maxConcurrent, "")

	// Gate that keeps the first batch of handlers running until we release them.
	gate := make(chan struct{})
	var inFlight sync.WaitGroup

	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		inFlight.Done() // signal that we entered the handler
		<-gate          // block until the test releases us
		return "", nil
	})

	// Enqueue maxConcurrent jobs and wait until all are inside the handler.
	inFlight.Add(maxConcurrent)
	for i := range maxConcurrent {
		require.NoError(t, r.Enqueue(context.Background(), fmt.Sprintf("job-%d", i), "k", "{}", ""))
	}
	inFlight.Wait() // both slots are now busy

	// Enqueue a third job — it should not start while the semaphore is full.
	require.NoError(t, r.Enqueue(context.Background(), "job-extra", "k", "{}", ""))
	// Give it a moment to (not) run.
	time.Sleep(50 * time.Millisecond)

	store.mu.Lock()
	extraStatus := store.jobs["job-extra"].status
	store.mu.Unlock()
	assert.Equal(t, tables.SidekiqStatusPending, extraStatus, "extra job must still be pending while semaphore is full")

	// Release the first batch; the extra job should now run.
	close(gate)
	waitTerminal(t, store)
	waitTerminal(t, store)
	waitTerminal(t, store)
}

// TestInflightDedupPreventsDoubleSpawn verifies that repeated dispatchOnce calls while
// the semaphore is full do not double-claim a job once a slot eventually frees.
func TestInflightDedupPreventsDoubleSpawn(t *testing.T) {
	const maxConcurrent = 1
	store := newFakeStore()
	r := New(store, testRunner(store).logger, maxConcurrent, "")

	gate := make(chan struct{})

	store.seed("blocker", "k", tables.SidekiqStatusPending, 0)
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		if job.ID == "blocker" {
			<-gate
		}
		return "", nil
	})
	r.dispatchOnce() // claims the sole slot with "blocker"
	time.Sleep(20 * time.Millisecond)

	// Seed waiter while semaphore is full; repeated ticks must not cause a double-claim later.
	store.seed("waiter", "k", tables.SidekiqStatusPending, 0)
	r.dispatchOnce() // semaphore full — skips waiter
	r.dispatchOnce() // still full
	r.dispatchOnce() // still full

	// Release blocker and wait for its slot to free before dispatching again.
	close(gate)
	waitTerminal(t, store)            // blocker done
	time.Sleep(10 * time.Millisecond) // let deferred semaphore release run

	r.dispatchOnce()       // slot is now free — picks up waiter
	waitTerminal(t, store) // waiter done

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.running["waiter"] != 1 {
		t.Errorf("waiter claimed %d time(s), want exactly 1", store.running["waiter"])
	}
}

// TestDispatcherSkipsUnknownKind verifies that a job whose kind has no registered
// handler is skipped by the dispatcher without claiming or failing it.
func TestDispatcherSkipsUnknownKind(t *testing.T) {
	store := newFakeStore()
	store.seed("j", "unregistered", tables.SidekiqStatusPending, 0)
	r := testRunner(store)
	// No handler registered for "unregistered".
	r.dispatchOnce()
	time.Sleep(50 * time.Millisecond)

	store.mu.Lock()
	defer store.mu.Unlock()
	assert.Equal(t, tables.SidekiqStatusPending, store.jobs["j"].status, "job with no handler stays pending")
	if _, ok := store.completed["j"]; ok {
		t.Error("job with no handler must not be completed")
	}
	if _, ok := store.failedErr["j"]; ok {
		t.Error("job with no handler must not be failed")
	}
}

// TestResumePicksUpCheckpointCursor verifies the dispatcher-driven recovery flow:
// a job left running-but-stale (simulating a dead node) is re-claimed and its
// handler receives the metadata cursor from the last progress checkpoint.
func TestResumePicksUpCheckpointCursor(t *testing.T) {
	store := newFakeStore()
	// Seed a stale running job with a progress cursor in its metadata.
	store.seed("resume-job", "k", tables.SidekiqStatusRunning, 30*time.Minute)
	store.mu.Lock()
	store.jobs["resume-job"].metadata = `{"cursor":42}`
	store.mu.Unlock()

	r := testRunner(store)
	var gotCursor string
	r.Register("k", func(_ context.Context, job tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		gotCursor = job.Metadata
		return job.Metadata, nil
	})
	r.dispatchOnce()

	id := waitTerminal(t, store)
	assert.Equal(t, "resume-job", id)
	assert.Equal(t, `{"cursor":42}`, gotCursor, "handler must receive the checkpoint cursor")
}

// TestShutdownDrainsInFlight verifies that Shutdown waits for in-flight handlers to
// return rather than orphaning goroutines.
func TestShutdownDrainsInFlight(t *testing.T) {
	store := newFakeStore()
	r := testRunner(store)

	started := make(chan struct{})
	finished := make(chan struct{})
	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		close(started)
		time.Sleep(50 * time.Millisecond)
		close(finished)
		return "", nil
	})

	require.NoError(t, r.Enqueue(context.Background(), "j", "k", "{}", ""))
	<-started

	done := make(chan struct{})
	go func() {
		r.Shutdown()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after in-flight handler finished")
	}
	select {
	case <-finished:
	default:
		t.Error("Shutdown returned before the handler finished")
	}
}

// TestDispatcherQueuesOverflowOnSubsequentTicks verifies that when there are more
// pending jobs than concurrency slots, the dispatcher picks up only what fits now
// and leaves the rest for the next tick — without spawning a goroutine per job.
func TestDispatcherQueuesOverflowOnSubsequentTicks(t *testing.T) {
	const (
		maxConcurrent = 2
		totalJobs     = 6
	)
	store := newFakeStore()
	r := New(store, testRunner(store).logger, maxConcurrent, "node-1")

	for i := range totalJobs {
		store.seed(fmt.Sprintf("job-%d", i), "k", tables.SidekiqStatusPending, 0)
	}

	gate := make(chan struct{})
	started := make(chan struct{}, totalJobs)

	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		started <- struct{}{}
		<-gate
		return "", nil
	})

	stop := r.StartDispatcher(30*time.Millisecond, StaleAfter)
	defer stop()

	// Wait for the first batch (maxConcurrent) to enter their handlers.
	for range maxConcurrent {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first batch to start")
		}
	}

	// Semaphore is full — remaining jobs must still be pending.
	store.mu.Lock()
	pendingCount := 0
	for i := range totalJobs {
		if store.jobs[fmt.Sprintf("job-%d", i)].status == tables.SidekiqStatusPending {
			pendingCount++
		}
	}
	store.mu.Unlock()
	require.Equal(t, totalJobs-maxConcurrent, pendingCount, "overflow jobs must remain pending while semaphore is full")

	// Release all handlers; the dispatcher picks up the remaining jobs in subsequent ticks.
	close(gate)
	for range totalJobs {
		waitTerminal(t, store)
	}

	// Every job must have been claimed exactly once.
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range totalJobs {
		id := fmt.Sprintf("job-%d", i)
		assert.Equal(t, 1, store.running[id], "job %s must be claimed exactly once", id)
	}
}

func TestSummarizerRegistry(t *testing.T) {
	r := testRunner(newFakeStore())
	r.RegisterSummarizer("counted", func(metadata string) JobSummary {
		return JobSummary{Done: 3, Total: 10, Message: metadata}
	})

	got, ok := r.Summarize("counted", "hello")
	require.True(t, ok)
	assert.Equal(t, JobSummary{Done: 3, Total: 10, Message: "hello"}, got)

	got, ok = r.Summarize("no-summarizer", "{}")
	assert.False(t, ok, "kinds without a summarizer report no progress")
	assert.Equal(t, JobSummary{}, got)
}

// TestSweepRetention pins that only finished jobs of a kind with a retention,
// older than it, are deleted; pending and running jobs, recent finished jobs
// and kinds without a retention are kept; a backlog over one batch is fully
// removed; and the dispatcher sweeps at most once per interval.
func TestSweepRetention(t *testing.T) {
	store := newFakeStore()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	add := func(id, kind, status string, at time.Time) {
		store.jobs[id] = &jobState{kind: kind, status: status, updatedAt: at}
	}
	for i := 0; i < retentionDeleteBatch+5; i++ {
		add(fmt.Sprintf("old-%d", i), "timer", tables.SidekiqStatusCompleted, old)
	}
	add("old-failed", "timer", tables.SidekiqStatusFailed, old)
	add("old-cancelled", "timer", tables.SidekiqStatusCancelled, old)
	add("old-pending", "timer", tables.SidekiqStatusPending, old)
	add("old-running", "timer", tables.SidekiqStatusRunning, old)
	add("recent", "timer", tables.SidekiqStatusCompleted, now.Add(-time.Hour))
	add("other-kind", "manual", tables.SidekiqStatusCompleted, old)

	r := New(store, bifrost.NewDefaultLogger(schemas.LogLevelError), 1, "")
	r.RegisterRetention("timer", 24*time.Hour)
	r.SweepRetention(context.Background(), now)

	var left []string
	for id := range store.jobs {
		left = append(left, id)
	}
	assert.ElementsMatch(t, []string{"old-pending", "old-running", "other-kind", "recent"}, left)

	ctx := context.Background()
	add("again-1", "timer", tables.SidekiqStatusCompleted, old)
	waitSweep(t, r.sweepRetentionIfDue(ctx, now))
	assert.NotContains(t, store.jobs, "again-1", "the first scheduled sweep runs at once")
	add("again-2", "timer", tables.SidekiqStatusCompleted, old)
	assert.Nil(t, r.sweepRetentionIfDue(ctx, now.Add(5*time.Minute)), "a dispatcher tick within the interval does not sweep again")
	assert.Contains(t, store.jobs, "again-2")
	waitSweep(t, r.sweepRetentionIfDue(ctx, now.Add(RetentionSweepInterval)))
	assert.NotContains(t, store.jobs, "again-2", "the next interval sweeps again")

	keep, ok := r.Retention("timer")
	assert.True(t, ok)
	assert.Equal(t, 24*time.Hour, keep)
	_, ok = r.Retention("manual")
	assert.False(t, ok, "a kind never registered has no retention")

	r.RegisterRetention("timer", 0)
	_, ok = r.Retention("timer")
	assert.False(t, ok, "keep <= 0 removes the retention")
	add("again-3", "timer", tables.SidekiqStatusCompleted, old)
	r.SweepRetention(context.Background(), now)
	assert.Contains(t, store.jobs, "again-3", "a removed retention keeps jobs forever")
}

// waitSweep blocks until a sweep started by sweepRetentionIfDue ends.
func waitSweep(t *testing.T, done <-chan struct{}) {
	t.Helper()
	require.NotNil(t, done, "expected a retention sweep to start")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the retention sweep to end")
	}
}

// countKind returns how many jobs of kind the fake store holds.
func countKind(f *fakeStore, kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, j := range f.jobs {
		if j.kind == kind {
			n++
		}
	}
	return n
}

// TestSweepRetentionDoesNotBlockDispatch pins that a slow retention sweep runs
// off the dispatcher goroutine: the dispatcher still claims and runs a pending
// job while the sweep is stuck, and a second due sweep does not overlap it.
func TestSweepRetentionDoesNotBlockDispatch(t *testing.T) {
	store := newFakeStore()
	old := time.Now().Add(-48 * time.Hour)
	store.jobs["old"] = &jobState{kind: "timer", status: tables.SidekiqStatusCompleted, updatedAt: old}
	entered, gate := make(chan struct{}), make(chan struct{})
	store.deleteHook = func(_ context.Context, call int, _ string) error {
		if call == 1 {
			close(entered)
			<-gate
		}
		return nil
	}

	r := testRunner(store)
	r.RegisterRetention("timer", 24*time.Hour)
	r.Register("k", func(_ context.Context, _ tables.TableSidekiqJob, _ ProgressFunc) (string, error) {
		return "done", nil
	})
	now := time.Now()
	done := r.sweepRetentionIfDue(context.Background(), now)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the sweep to start deleting")
	}

	assert.Nil(t, r.sweepRetentionIfDue(context.Background(), now.Add(RetentionSweepInterval)),
		"a due sweep must not start while the previous one still runs")
	store.seed("pending", "k", tables.SidekiqStatusPending, 0)
	r.dispatchOnce()
	assert.Equal(t, "pending", waitTerminal(t, store), "dispatch must not wait for the retention sweep")

	close(gate)
	waitSweep(t, done)
	assert.NotContains(t, store.jobs, "old")
	waitSweep(t, r.sweepRetentionIfDue(context.Background(), now.Add(RetentionSweepInterval)))
}

// TestSweepRetentionPartialFailure pins that a failed batch keeps the rows
// already deleted, stops only that kind, lets the other kinds run, and leaves
// the remainder for the next sweep.
func TestSweepRetentionPartialFailure(t *testing.T) {
	store := newFakeStore()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for i := 0; i < retentionDeleteBatch+5; i++ {
		store.jobs[fmt.Sprintf("timer-%d", i)] = &jobState{kind: "timer", status: tables.SidekiqStatusCompleted, updatedAt: old}
	}
	for i := 0; i < 3; i++ {
		store.jobs[fmt.Sprintf("report-%d", i)] = &jobState{kind: "report", status: tables.SidekiqStatusFailed, updatedAt: old}
	}
	timerCalls := 0
	store.deleteHook = func(_ context.Context, _ int, kind string) error {
		if kind != "timer" {
			return nil
		}
		timerCalls++
		if timerCalls == 2 {
			return errors.New("db unavailable")
		}
		return nil
	}

	r := testRunner(store)
	r.RegisterRetention("timer", 24*time.Hour)
	r.RegisterRetention("report", 24*time.Hour)
	r.SweepRetention(context.Background(), now)

	assert.Equal(t, 2, timerCalls, "the failed batch stops that kind's loop")
	assert.Equal(t, 5, countKind(store, "timer"), "the batch deleted before the failure stays deleted")
	assert.Zero(t, countKind(store, "report"), "a failing kind does not stop the other kinds")

	store.mu.Lock()
	store.deleteHook = nil
	store.mu.Unlock()
	r.SweepRetention(context.Background(), now)
	assert.Zero(t, countKind(store, "timer"), "the next sweep removes the remainder")
}

// TestSweepRetentionStopsOnCancel pins that cancelling the sweep context stops
// the batch loop: no further batch is requested after cancellation.
func TestSweepRetentionStopsOnCancel(t *testing.T) {
	store := newFakeStore()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for i := 0; i < 2*retentionDeleteBatch+5; i++ {
		store.jobs[fmt.Sprintf("timer-%d", i)] = &jobState{kind: "timer", status: tables.SidekiqStatusCompleted, updatedAt: old}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.deleteHook = func(_ context.Context, call int, _ string) error {
		if call == 1 {
			cancel()
		}
		return nil
	}

	r := testRunner(store)
	r.RegisterRetention("timer", 24*time.Hour)
	r.SweepRetention(ctx, now)

	store.mu.Lock()
	calls := store.deleteCalls
	store.mu.Unlock()
	assert.Equal(t, 1, calls, "no batch is requested after cancellation")
	assert.Equal(t, retentionDeleteBatch+5, countKind(store, "timer"))
}
