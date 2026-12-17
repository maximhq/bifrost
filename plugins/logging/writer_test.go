package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/bytedance/sonic"
	"github.com/mattn/go-sqlite3"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/postgresconn"
)

// failingBatchStore wraps a real store and fails BatchCreateIfNotExists with a
// caller-chosen error, recording the row count of every attempt so a test can
// tell a whole-batch retry from a per-row fan-out.
type failingBatchStore struct {
	logstore.LogStore
	mu             sync.Mutex
	callSizes      []int
	agentCallSizes []int
	// ctxErrs records ctx.Err() as seen by each call, so a test can prove the
	// writer hands its recovery context (not the plugin's parent) to the store.
	ctxErrs      []error
	agentCtxErrs []error
	// fail decides whether a call of the given size fails and with what.
	fail      func(size int) error
	agentFail func(size int) error
}

func (s *failingBatchStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	s.callSizes = append(s.callSizes, len(entries))
	s.ctxErrs = append(s.ctxErrs, ctx.Err())
	s.mu.Unlock()
	if err := s.fail(len(entries)); err != nil {
		return err
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

func (s *failingBatchStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*logstore.AgentLog) ([]string, error) {
	s.mu.Lock()
	s.agentCallSizes = append(s.agentCallSizes, len(entries))
	s.agentCtxErrs = append(s.agentCtxErrs, ctx.Err())
	s.mu.Unlock()
	if s.agentFail != nil {
		if err := s.agentFail(len(entries)); err != nil {
			return nil, err
		}
	}
	return s.LogStore.BatchCreateAgentLogsIfNotExists(ctx, entries)
}

func (s *failingBatchStore) sizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.callSizes...)
}

func makeTestAgentLog(id string) *logstore.AgentLog {
	now := time.Now().UTC()
	return &logstore.AgentLog{
		ID:         id,
		Timestamp:  now,
		CreatedAt:  now,
		RecordKind: "request",
		Status:     "success",
		AgentName:  "fixture",
		RequestID:  id,
	}
}

// TestProcessBatchConnectionErrorDoesNotFanOutPerRow pins the writer's error
// handling when the whole-batch insert fails for a reason that is not specific
// to any row (here the database is unreachable): retrying each row as its own
// INSERT cannot succeed either. It only multiplies the failed statements by
// the batch size, which lets the write queue back up and the heap grow. Such a
// batch is retried whole, paced by the writer's backoff, until its rows age
// out (counted as dropped by age), never fanned out row by row.
func TestProcessBatchConnectionErrorDoesNotFanOutPerRow(t *testing.T) {
	connRefused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail:     func(int) error { return fmt.Errorf("write logs: %w", connRefused) },
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })
	clock := &fakeWriterClock{now: time.Unix(1_800_000_000, 0)}
	plugin.setWriterClock(clock)

	const N = 50
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("conn-%d", i))})
	}
	plugin.processBatch(context.Background(), batch)

	sizes := store.sizes()
	for _, size := range sizes {
		if size != N {
			t.Fatalf("connection-level batch failure fanned out to a %d-row insert; attempts were %v", size, sizes)
		}
	}
	if len(sizes) < 2 || len(sizes) > maxPacedAttempts() {
		t.Fatalf("expected paced whole-batch attempts until the rows aged out, got %d", len(sizes))
	}
	requireBackoffSteps(t, clock.pauses())
	if dropped, aged := plugin.droppedRequests.Load(), plugin.writerCounters().DroppedByAge; dropped != N || aged != N {
		t.Fatalf("expected %d rows dropped by age, got %d dropped, %d by age", N, dropped, aged)
	}
}

// TestProcessBatchSQLiteBusyRetriesWholeBatch pins the writer's handling of a
// contended SQLite writer lock. SQLITE_BUSY (or SQLITE_LOCKED) says nothing
// about the rows in the batch, so the batch must be retried whole with the
// backoff and land once the lock clears. Fanning out into per-row inserts
// instead turns one lock wait into one per row (each up to busy_timeout), which
// is what put the SQLite writer minutes behind under a parallel load.
func TestProcessBatchSQLiteBusyRetriesWholeBatch(t *testing.T) {
	for name, busyErr := range map[string]error{
		"busy":   sqlite3.Error{Code: sqlite3.ErrBusy},
		"locked": sqlite3.Error{Code: sqlite3.ErrLocked},
	} {
		t.Run(name, func(t *testing.T) {
			var attempts atomic.Int32
			store := &failingBatchStore{
				LogStore: newTestStore(t),
				fail: func(int) error {
					if attempts.Add(1) == 1 {
						return fmt.Errorf("write logs: %w", busyErr)
					}
					return nil
				},
			}
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			t.Cleanup(func() { _ = plugin.Cleanup() })

			const N = 20
			batch := make([]*writeQueueEntry, 0, N)
			for i := 0; i < N; i++ {
				batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("busy-%s-%d", name, i))})
			}
			if unwritten := plugin.processBatch(context.Background(), batch); len(unwritten) != 0 {
				t.Fatalf("expected every entry written, %d handed back", len(unwritten))
			}

			sizes := store.sizes()
			for _, size := range sizes {
				if size != N {
					t.Fatalf("SQLite %s fanned out to a %d-row insert; attempts were %v", name, size, sizes)
				}
			}
			if len(sizes) != 2 {
				t.Fatalf("expected one failed whole-batch attempt and one successful retry, got attempts %v", sizes)
			}
			if dropped := plugin.droppedRequests.Load(); dropped != 0 {
				t.Fatalf("expected 0 dropped requests, got %d", dropped)
			}
			for i := 0; i < N; i++ {
				if _, err := store.FindByID(context.Background(), fmt.Sprintf("busy-%s-%d", name, i)); err != nil {
					t.Fatalf("row %d missing after retry: %v", i, err)
				}
			}
		})
	}
}

// TestProcessBatchUnknownErrorStillFallsBackPerRow guards the existing
// behaviour for errors the writer cannot classify: a bad row in the batch is
// isolated by retrying each row alone, so one poisoned entry never drops the
// other N-1.
func TestProcessBatchUnknownErrorStillFallsBackPerRow(t *testing.T) {
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail: func(size int) error {
			if size > 1 {
				return errors.New("one row in this batch is unacceptable")
			}
			return nil
		},
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	const N = 20
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("row-%d", i))})
	}
	plugin.processBatch(context.Background(), batch)

	sizes := store.sizes()
	single := 0
	for _, size := range sizes {
		if size == 1 {
			single++
		}
	}
	if single != N {
		t.Fatalf("expected %d per-row fallback inserts, got %d (attempts %v)", N, single, sizes)
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", dropped)
	}
}

// clickHouseCodeErr returns the typed server exception the ClickHouse driver
// produces for code, wrapped the way the store wraps a failed batch insert.
func clickHouseCodeErr(code int32, name string) error {
	return fmt.Errorf("write logs: %w", &clickhouse.Exception{Code: code, Name: name, Message: name + " from server"})
}

// TestProcessBatchClickHouseTimeoutRetriesWholeBatch pins the writer's handling
// of a ClickHouse query timeout (code 159). The timeout describes the server,
// not any row, so the batch is retried whole under the writer's paced
// recovery, never split into single-row writes (each of which would wait on
// the same slow server), until its rows age out and are counted as dropped by
// age, one drop per row.
func TestProcessBatchClickHouseTimeoutRetriesWholeBatch(t *testing.T) {
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail:     func(int) error { return clickHouseCodeErr(159, "TIMEOUT_EXCEEDED") },
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })
	clock := &fakeWriterClock{now: time.Unix(1_800_000_000, 0)}
	plugin.setWriterClock(clock)

	const N = 40
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("ch-timeout-%d", i))})
	}
	if unwritten := plugin.processBatch(context.Background(), batch); len(unwritten) != 0 {
		t.Fatalf("a dropped batch must not be handed back, got %d entries", len(unwritten))
	}

	sizes := store.sizes()
	single := 0
	for _, size := range sizes {
		if size == 1 {
			single++
		}
	}
	if single != 0 {
		t.Fatalf("a ClickHouse timeout must not fall back to single-row writes; got %d single-row writes (attempts %v)", single, sizes)
	}
	// Every attempt after the first follows one pause, and the last pause ends
	// with the rows past their retention.
	if len(sizes) < 2 || len(sizes) != len(clock.pauses()) {
		t.Fatalf("expected paced whole-batch attempts, one per backoff step, got %d attempts and %d pauses", len(sizes), len(clock.pauses()))
	}
	requireBackoffSteps(t, clock.pauses())
	for _, size := range sizes {
		if size != N {
			t.Fatalf("every attempt must carry the whole batch of %d, got attempts %v", N, sizes)
		}
	}
	if dropped, aged := plugin.droppedRequests.Load(), plugin.writerCounters().DroppedByAge; dropped != N || aged != N {
		t.Fatalf("expected %d rows dropped by age, got %d dropped, %d by age", N, dropped, aged)
	}
}

// TestProcessBatchClickHouseRowLevelCodesStillIsolateRows guards the ClickHouse
// codes that stay row-level: a data error (6, 27, 53) or an insert of unknown
// status (319) still takes the per-row fallback, so a bad row is isolated and
// the good rows land.
func TestProcessBatchClickHouseRowLevelCodesStillIsolateRows(t *testing.T) {
	for _, c := range []struct {
		code int32
		name string
	}{
		{6, "CANNOT_PARSE_TEXT"},
		{27, "CANNOT_PARSE_INPUT_ASSERTION_FAILED"},
		{53, "TYPE_MISMATCH"},
		{319, "UNKNOWN_STATUS_OF_INSERT"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &failingBatchStore{
				LogStore: newTestStore(t),
				fail: func(size int) error {
					if size > 1 {
						return clickHouseCodeErr(c.code, c.name)
					}
					return nil
				},
			}
			plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			t.Cleanup(func() { _ = plugin.Cleanup() })

			const N = 10
			batch := make([]*writeQueueEntry, 0, N)
			for i := 0; i < N; i++ {
				batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("ch-row-%d-%d", c.code, i))})
			}
			plugin.processBatch(context.Background(), batch)

			sizes := store.sizes()
			if len(sizes) == 0 || sizes[0] != N {
				t.Fatalf("expected the first attempt to carry the whole batch, got attempts %v", sizes)
			}
			if len(sizes) != N+1 {
				t.Fatalf("expected one batch attempt and %d single-row writes, got attempts %v", N, sizes)
			}
			for _, size := range sizes[1:] {
				if size != 1 {
					t.Fatalf("expected single-row writes after the batch failed, got attempts %v", sizes)
				}
			}
			if dropped := plugin.droppedRequests.Load(); dropped != 0 {
				t.Fatalf("expected 0 dropped requests, got %d", dropped)
			}
		})
	}
}

// sqlStateErr is a driver-shaped error carrying a SQLSTATE, matching the
// SQLState() method on *pgconn.PgError without importing pgx here.
type sqlStateErr string

func (e sqlStateErr) Error() string    { return "SQLSTATE " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

// TestProcessBatchStatementTimeoutSplitsBatch pins the recovery for
// statement_timeout (SQLSTATE 57014): a batch too large for the budget is
// halved until the pieces fit, so every row lands and nothing is dropped, and
// the same oversized statement is not retried verbatim.
func TestProcessBatchStatementTimeoutSplitsBatch(t *testing.T) {
	const fits = 8
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail: func(size int) error {
			if size > fits {
				return fmt.Errorf("insert: %w", sqlStateErr("57014"))
			}
			return nil
		},
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	const N = 50
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("split-%d", i))})
	}
	plugin.processBatch(context.Background(), batch)

	sizes := store.sizes()
	oversized := 0
	for _, size := range sizes {
		if size == 1 {
			t.Fatalf("statement timeout must split, never fan out per row; attempts were %v", sizes)
		}
		if size > fits {
			oversized++
		}
	}
	// 50, 25, 25, 13, 12, 13, 12 time out (7 oversized statements, each sent once).
	if oversized != 7 {
		t.Fatalf("expected each oversized chunk to be sent once (7), got %d; attempts were %v", oversized, sizes)
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", dropped)
	}
	res, err := store.LogStore.SearchLogs(context.Background(), logstore.SearchFilters{}, logstore.PaginationOptions{Limit: N})
	if err != nil {
		t.Fatalf("SearchLogs() error = %v", err)
	}
	if res.Pagination.TotalCount != N {
		t.Fatalf("expected %d stored logs, got %d", N, res.Pagination.TotalCount)
	}
}

// TestProcessBatchStatementTimeoutSingleRowDropped pins the floor of the split:
// a row that times out on its own cannot be made smaller, so it is dropped and
// counted, with no whole-batch retries along the way.
func TestProcessBatchStatementTimeoutSingleRowDropped(t *testing.T) {
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail:     func(int) error { return sqlStateErr("57014") },
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	const N = 4
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("floor-%d", i))})
	}
	plugin.processBatch(context.Background(), batch)

	// 4 -> 2, 2 -> 1, 1, 1, 1: seven statements, each sent exactly once.
	if sizes := store.sizes(); len(sizes) != 7 {
		t.Fatalf("expected 7 attempts (no verbatim retries of a timed-out statement), got %d: %v", len(sizes), sizes)
	}
	if dropped := plugin.droppedRequests.Load(); dropped != N {
		t.Fatalf("expected %d dropped requests, got %d", N, dropped)
	}
}

// TestProcessBatchCancelledContextHandsBatchBack pins the shutdown path: the
// store call runs under the context processBatch was given (batchWriter passes
// batchCtx, so Cleanup's cancel reaches a blocked write), a transient failure
// under a done context is not retried, and the entries are returned for the
// drain instead of being dropped or having their callbacks run.
func TestProcessBatchCancelledContextHandsBatchBack(t *testing.T) {
	connRefused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail:     func(int) error { return connRefused },
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	const N = 10
	var callbacks atomic.Int32
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{
			log:      makeTestLog(fmt.Sprintf("cancel-%d", i)),
			callback: func(*logstore.Log) { callbacks.Add(1) },
		})
	}
	left := plugin.processBatch(ctx, batch)

	if sizes := store.sizes(); len(sizes) != 1 {
		t.Fatalf("expected a single attempt once the batch context is done, got %v", sizes)
	}
	store.mu.Lock()
	sawCancelled := len(store.ctxErrs) == 1 && store.ctxErrs[0] != nil
	store.mu.Unlock()
	if !sawCancelled {
		t.Fatalf("store must receive the writer's recovery context; it saw an active one")
	}
	if len(left) != N {
		t.Fatalf("expected all %d entries handed back for the drain, got %d", N, len(left))
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("interrupted entries must not count as dropped, got %d", dropped)
	}
	if callbacks.Load() != 0 {
		t.Fatalf("callbacks must not run for entries that were not persisted")
	}
}

func TestProcessBatchCancelledAgentContextHandsBatchBack(t *testing.T) {
	store := &failingBatchStore{
		LogStore:  newTestStore(t),
		agentFail: func(int) error { return context.Canceled },
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	const N = 10
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{agentLog: makeTestAgentLog(fmt.Sprintf("agent-cancel-%d", i))})
	}
	left := plugin.processBatch(ctx, batch)

	store.mu.Lock()
	callSizes := append([]int(nil), store.agentCallSizes...)
	ctxErrs := append([]error(nil), store.agentCtxErrs...)
	store.mu.Unlock()
	if len(callSizes) != 1 {
		t.Fatalf("expected a single Agent write attempt once the batch context is done, got %v", callSizes)
	}
	if len(ctxErrs) != 1 || ctxErrs[0] == nil {
		t.Fatalf("Agent store must receive the cancelled processBatch context")
	}
	if len(left) != N {
		t.Fatalf("expected all %d Agent entries handed back for the drain, got %d", N, len(left))
	}
	for i, entry := range left {
		if entry != batch[i] {
			t.Fatalf("handed-back Agent entry %d does not match the original queue entry", i)
		}
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("interrupted Agent entries must not count as dropped, got %d", dropped)
	}
}

// blockingOnceStore blocks its first batch write until the caller's context
// ends, then returns that context's error. Every later call writes normally.
// It stands in for a database that has stopped answering right as Cleanup
// begins, so the test can prove the flush is interrupted and its entries are
// carried into the drain rather than lost.
type blockingOnceStore struct {
	logstore.LogStore
	blocked atomic.Bool
}

func (s *blockingOnceStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if s.blocked.CompareAndSwap(false, true) {
		<-ctx.Done()
		return fmt.Errorf("write logs: %w", ctx.Err())
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

type blockingOnceAgentStore struct {
	logstore.LogStore
	started chan struct{}
	blocked atomic.Bool
}

func (s *blockingOnceAgentStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*logstore.AgentLog) ([]string, error) {
	if s.blocked.CompareAndSwap(false, true) {
		close(s.started)
		<-ctx.Done()
		return nil, fmt.Errorf("write Agent logs: %w", ctx.Err())
	}
	return s.LogStore.BatchCreateAgentLogsIfNotExists(ctx, entries)
}

func TestCleanupInterruptsBlockedAgentFlushAndDrainsIt(t *testing.T) {
	inner := newTestStore(t)
	store := &blockingOnceAgentStore{LogStore: inner, started: make(chan struct{})}
	const N = 5
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  N,
		BatchInterval: "10ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	for i := 0; i < N; i++ {
		plugin.enqueueAgentLogEntry(makeTestAgentLog(fmt.Sprintf("agent-blocked-%d", i)))
	}
	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("batch writer never reached the Agent store")
	}

	start := time.Now()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Cleanup took %s; a blocked Agent store write must be interrupted, not waited on", took)
	}

	for i := 0; i < N; i++ {
		id := fmt.Sprintf("agent-blocked-%d", i)
		if _, err := inner.FindAgentLog(context.Background(), id); err != nil {
			t.Fatalf("expected the drain to persist Agent log %s: %v", id, err)
		}
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped Agent requests, got %d", dropped)
	}
}

// TestCleanupInterruptsBlockedFlushAndDrainsIt is the end-to-end pin for the
// shutdown contract: a flush stuck in the store is cancelled by Cleanup within
// the batch writer's context, the unwritten entries travel through
// recoveredBatch into drainPending, and the drain persists every one of them.
func TestCleanupInterruptsBlockedFlushAndDrainsIt(t *testing.T) {
	inner := newTestStore(t)
	store := &blockingOnceStore{LogStore: inner}
	const N = 5
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  N,
		BatchInterval: "10ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	for i := 0; i < N; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("blocked-%d", i)), nil)
	}
	// Let the batch writer flush into the blocked store call.
	deadline := time.Now().Add(2 * time.Second)
	for !store.blocked.Load() {
		if time.Now().After(deadline) {
			t.Fatal("batch writer never reached the store")
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Cleanup took %s; a blocked store write must be interrupted, not waited on", took)
	}

	res, err := inner.SearchLogs(context.Background(), logstore.SearchFilters{}, logstore.PaginationOptions{Limit: N})
	if err != nil {
		t.Fatalf("SearchLogs() error = %v", err)
	}
	if res.Pagination.TotalCount != N {
		t.Fatalf("expected the drain to persist all %d interrupted entries, got %d", N, res.Pagination.TotalCount)
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", dropped)
	}
}

// gatedStore wraps a real store and lets a test toggle the logstore
// MaintenanceGate, standing in for another node holding the migration lock.
// It also counts batch inserts so a test can prove nothing reached the store.
type gatedStore struct {
	logstore.LogStore
	migrating atomic.Bool
	batches   atomic.Int64
}

func (s *gatedStore) MigrationInProgress(context.Context) bool { return s.migrating.Load() }

func (s *gatedStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.batches.Add(1)
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// shrinkMaintenanceTimers makes the pause loop fast enough for a unit test and
// restores the production values afterwards.
func shrinkMaintenanceTimers(t *testing.T, poll, maxPause time.Duration) {
	t.Helper()
	prevPoll, prevMax := maintenancePollInterval, maintenanceMaxPause
	maintenancePollInterval, maintenanceMaxPause = poll, maxPause
	t.Cleanup(func() { maintenancePollInterval, maintenanceMaxPause = prevPoll, prevMax })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForWithin(t, 3*time.Second, what, cond)
}

func waitForWithin(t *testing.T, budget time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func countLogs(t *testing.T, store logstore.LogStore) int64 {
	t.Helper()
	res, err := store.SearchLogs(context.Background(), logstore.SearchFilters{}, logstore.PaginationOptions{Limit: 100})
	if err != nil {
		t.Fatalf("SearchLogs() error = %v", err)
	}
	return res.Pagination.TotalCount
}

// TestBatchWriterPausesWhileMigrationLockHeld pins the gate: while another node
// holds the logstore migration lock the batch writer issues no inserts, the
// write queue is the only buffer (overflow drops as always, now also counted
// under droppedDuringMaintenance), and everything buffered lands once the lock
// is released.
func TestBatchWriterPausesWhileMigrationLockHeld(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	inner := newTestStore(t)
	store := &gatedStore{LogStore: inner}
	store.migrating.Store(true)
	const batch, capacity, overflow = 2, 3, 2
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:       batch,
		BatchInterval:      "10ms",
		WriteQueueCapacity: capacity,
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	for i := 0; i < batch; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("paused-batch-%d", i)), nil)
	}
	waitFor(t, "writer to pause on the held lock", plugin.writerPaused.Load)

	// The writer is not consuming: these fill the channel, then two more overflow.
	for i := 0; i < capacity+overflow; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("paused-queued-%d", i)), nil)
	}
	time.Sleep(50 * time.Millisecond)
	if got := store.batches.Load(); got != 0 {
		t.Fatalf("expected no inserts while the migration lock is held, got %d batch calls", got)
	}
	if got := plugin.droppedRequests.Load(); got != overflow {
		t.Fatalf("expected %d queue-full drops, got %d", overflow, got)
	}
	if got := plugin.droppedDuringMaintenance.Load(); got != overflow {
		t.Fatalf("expected the %d drops to be attributed to the migration window, got %d", overflow, got)
	}

	store.migrating.Store(false)
	waitFor(t, "buffered entries to be written after the lock cleared", func() bool {
		return countLogs(t, inner) == batch+capacity
	})
	waitFor(t, "writer to clear its paused flag", func() bool { return !plugin.writerPaused.Load() })
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if got := plugin.droppedRequests.Load(); got != overflow {
		t.Fatalf("resume must not drop anything further: expected %d, got %d", overflow, got)
	}
}

// TestBatchWriterForcedFlushAfterMaxPause pins the safety valve: a lock that is
// never released cannot stall writes forever; after maintenanceMaxPause the
// writer flushes exactly as it did before the gate existed.
func TestBatchWriterForcedFlushAfterMaxPause(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, 40*time.Millisecond)
	inner := newTestStore(t)
	store := &gatedStore{LogStore: inner}
	store.migrating.Store(true)
	const N = 2
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  N,
		BatchInterval: "10ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	for i := 0; i < N; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("forced-%d", i)), nil)
	}
	waitFor(t, "forced flush after the pause cap", func() bool { return countLogs(t, inner) == N })
	if plugin.droppedRequests.Load() != 0 {
		t.Fatalf("forced flush must not drop entries, got %d", plugin.droppedRequests.Load())
	}
}

// TestCleanupDuringMigrationPauseStillDrains pins shutdown behaviour: Cleanup
// interrupts a paused writer at once and its drain writes both the held batch
// and the queue without consulting the gate.
func TestCleanupDuringMigrationPauseStillDrains(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	inner := newTestStore(t)
	store := &gatedStore{LogStore: inner}
	store.migrating.Store(true)
	const batch, queued = 2, 3
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:       batch,
		BatchInterval:      "10ms",
		WriteQueueCapacity: queued,
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	for i := 0; i < batch; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("drain-batch-%d", i)), nil)
	}
	waitFor(t, "writer to pause on the held lock", plugin.writerPaused.Load)
	for i := 0; i < queued; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("drain-queued-%d", i)), nil)
	}

	start := time.Now()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Cleanup took %s; a paused writer must hand off immediately", took)
	}
	if got := countLogs(t, inner); got != batch+queued {
		t.Fatalf("expected the drain to persist all %d entries despite the held lock, got %d", batch+queued, got)
	}
	if plugin.droppedRequests.Load() != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", plugin.droppedRequests.Load())
	}
}

// TestBatchWriterGateFalseWritesAsUsual pins the non-regression invariant: a
// store whose gate reports no migration behaves exactly like a store without
// a gate at all.
func TestBatchWriterGateFalseWritesAsUsual(t *testing.T) {
	const N = 5
	for name, mk := range map[string]func(inner logstore.LogStore) logstore.LogStore{
		"no gate":    func(inner logstore.LogStore) logstore.LogStore { return &recordingStore{LogStore: inner} },
		"gate false": func(inner logstore.LogStore) logstore.LogStore { return &gatedStore{LogStore: inner} },
	} {
		t.Run(name, func(t *testing.T) {
			inner := newTestStore(t)
			plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
				MaxBatchSize:  N,
				BatchInterval: "10ms",
			}}, testLogger{}, mk(inner), nil, livestoretest.Loaded(t), nil, nil)
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			for i := 0; i < N; i++ {
				plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("plain-%d", i)), nil)
			}
			waitFor(t, "all entries to be written", func() bool { return countLogs(t, inner) == N })
			if err := plugin.Cleanup(); err != nil {
				t.Fatalf("Cleanup() error = %v", err)
			}
			if plugin.writerPaused.Load() || plugin.droppedDuringMaintenance.Load() != 0 || plugin.droppedRequests.Load() != 0 {
				t.Fatalf("no pause or drops expected: paused=%v maintenanceDrops=%d drops=%d",
					plugin.writerPaused.Load(), plugin.droppedDuringMaintenance.Load(), plugin.droppedRequests.Load())
			}
		})
	}
}

// TestBatchWriterKeepsWritingAfterPauseCapUntilLockClears pins the cap's reach:
// once maintenanceMaxPause has been spent on a migration window, later batches
// flush at once instead of each waiting out another cap, and the next window
// (after the lock has been seen released) pauses again.
func TestBatchWriterKeepsWritingAfterPauseCapUntilLockClears(t *testing.T) {
	const poll, maxPause = 10 * time.Millisecond, 200 * time.Millisecond
	shrinkMaintenanceTimers(t, poll, maxPause)
	inner := newTestStore(t)
	store := &gatedStore{LogStore: inner}
	store.migrating.Store(true)
	const batch = 2
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  batch,
		BatchInterval: "10ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })
	enqueue := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("%s-%d", prefix, i)), nil)
		}
	}

	enqueue("cap-first", batch)
	waitFor(t, "forced flush after the pause cap", func() bool { return countLogs(t, inner) == batch })

	const more = 3 * batch
	enqueue("cap-later", more)
	deadline := time.Now().Add(maxPause)
	for countLogs(t, inner) < batch+more {
		if time.Now().After(deadline) {
			t.Fatalf("after the pause cap, later batches must flush at once while the lock stays held: wrote %d of %d within %s",
				countLogs(t, inner)-batch, more, maxPause)
		}
		time.Sleep(poll)
	}

	store.migrating.Store(false)
	enqueue("cap-released", batch)
	waitFor(t, "writes after the lock cleared", func() bool { return countLogs(t, inner) == 2*batch+more })
	store.migrating.Store(true)
	enqueue("cap-again", batch)
	waitFor(t, "writer to pause for the next migration window", plugin.writerPaused.Load)
	if plugin.droppedRequests.Load() != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", plugin.droppedRequests.Load())
	}
}

// usageGatedStore is a gatedStore that also counts the deferred-usage lookups
// and updates so a test can tell whether the usage path touched the store.
type usageGatedStore struct {
	gatedStore
	present atomic.Bool
	lookups atomic.Int64
	updates atomic.Int64
}

func (s *usageGatedStore) IsLogEntryPresent(context.Context, string) (bool, error) {
	s.lookups.Add(1)
	return s.present.Load(), nil
}

func (s *usageGatedStore) Update(context.Context, string, any) error {
	s.updates.Add(1)
	return nil
}

// scheduleUsage runs scheduleDeferredUsageUpdate for requestID and delivers the
// trailing usage, so the worker goroutine moves on to the store.
func scheduleUsage(plugin *LoggerPlugin, requestID string) {
	ch := make(chan *schemas.BifrostLLMUsage, 1)
	ctx := schemas.NewBifrostContextWithValue(context.Background(), time.Time{},
		schemas.BifrostContextKeyDeferredUsage, (<-chan *schemas.BifrostLLMUsage)(ch))
	plugin.scheduleDeferredUsageUpdate(ctx, requestID, false)
	ch <- &schemas.BifrostLLMUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
	close(ch)
}

func newUsageGatedPlugin(t *testing.T) (*LoggerPlugin, *usageGatedStore) {
	t.Helper()
	store := &usageGatedStore{gatedStore: gatedStore{LogStore: newTestStore(t)}}
	store.present.Store(true)
	store.migrating.Store(true)
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  2,
		BatchInterval: "10ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })
	return plugin, store
}

// TestDeferredUsageWaitsForMigrationAndWriterResume pins the usage path's gate:
// while another node holds the migration lock no lookup or update is issued;
// once the lock clears the update still waits for our own paused batch writer
// to resume (it polls the lock on its own cadence, so the row it holds may not
// have landed yet); then the lookup and update run as usual.
func TestDeferredUsageWaitsForMigrationAndWriterResume(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	plugin, store := newUsageGatedPlugin(t)
	// Nothing is enqueued, so the batch writer never flushes and the paused flag
	// is the test's to drive.
	plugin.writerPaused.Store(true)

	scheduleUsage(plugin, "usage-gated")
	time.Sleep(50 * time.Millisecond)
	if l, u := store.lookups.Load(), store.updates.Load(); l != 0 || u != 0 {
		t.Fatalf("no store access expected while the migration lock is held: lookups=%d updates=%d", l, u)
	}

	store.migrating.Store(false)
	time.Sleep(50 * time.Millisecond)
	if l := store.lookups.Load(); l != 0 {
		t.Fatalf("lookup ran %d time(s) before the paused writer resumed; the row it holds cannot be present yet", l)
	}

	plugin.writerPaused.Store(false)
	waitFor(t, "deferred usage update after the writer resumed", func() bool { return store.updates.Load() == 1 })
	if l := store.lookups.Load(); l != 1 {
		t.Fatalf("expected exactly one presence lookup, got %d", l)
	}
	if d := plugin.droppedDeferredUsage.Load(); d != 0 {
		t.Fatalf("expected no dropped deferred usage, got %d", d)
	}
}

// TestDeferredUsageDroppedWhenMigrationOutlivesBudget pins the bound: a lock
// still held when the deferred-usage budget runs out drops the update, counts
// it, and never touches the store.
func TestDeferredUsageDroppedWhenMigrationOutlivesBudget(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	prev := deferredUsageDBTimeout
	deferredUsageDBTimeout = 100 * time.Millisecond
	t.Cleanup(func() { deferredUsageDBTimeout = prev })
	plugin, store := newUsageGatedPlugin(t)

	scheduleUsage(plugin, "usage-budget")
	waitFor(t, "the deferred usage update to be dropped", func() bool { return plugin.droppedDeferredUsage.Load() == 1 })
	if l, u := store.lookups.Load(), store.updates.Load(); l != 0 || u != 0 {
		t.Fatalf("a dropped update must not touch the store: lookups=%d updates=%d", l, u)
	}
}

// testPostgresConnConfig points at the Postgres from tests/docker-compose.yml.
func testPostgresConnConfig() *postgresconn.Config {
	return &postgresconn.Config{
		Host:     schemas.NewSecretVar("localhost"),
		Port:     schemas.NewSecretVar("5432"),
		User:     schemas.NewSecretVar("bifrost"),
		Password: schemas.NewSecretVar("bifrost_password"),
		DBName:   schemas.NewSecretVar("bifrost"),
		SSLMode:  schemas.NewSecretVar("disable"),
	}
}

// openTestPostgres returns a plain pool on the test Postgres for a test's own
// locking, counting and cleanup, or skips the test when it is unreachable.
func openTestPostgres(t *testing.T, cfg *postgresconn.Config) *sql.DB {
	t.Helper()
	db, err := postgresconn.Open(postgresconn.BuildDSN(cfg), cfg, nil)
	if err != nil {
		t.Skipf("Postgres not available, skipping test: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Skipf("Postgres not available, skipping test: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("Postgres not available, skipping test: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB
}

// newTestPostgresStore opens the logging plugin's log store against the test
// Postgres. Unlike the SQLite store this one carries the real migration-lock
// probe, so the gate under test is the production one.
func newTestPostgresStore(t *testing.T, cfg *postgresconn.Config) logstore.LogStore {
	t.Helper()
	store, err := logstore.NewLogStore(context.Background(), &logstore.Config{
		Enabled: true,
		Type:    logstore.LogStoreTypePostgres,
		Config:  &logstore.PostgresConfig{Config: *cfg},
	}, testLogger{})
	if err != nil {
		t.Fatalf("NewLogStore(postgres) error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store
}

// logstoreMigrationLockKey mirrors logstore's migrationAdvisoryLockKey. If the
// key ever changes this test stops seeing the writer pause and fails, which is
// the point: the gate must watch the key the migrator actually takes.
const logstoreMigrationLockKey int64 = 1000011

// holdMigrationLockLikeMigrator takes the logstore migration advisory lock on a
// dedicated session exactly as the migrator does (pg_try_advisory_lock on its
// own connection, held for the whole run) and returns that session plus a
// release func that unlocks and closes it.
//
// Advisory locks are scoped per database, not per schema, so the
// framework/logstore tests (which run the real migrator against the same
// `bifrost` database) can legitimately hold this key for a few seconds when
// both packages run at once. Like the migrator, the helper retries instead of
// treating a held lock as a failure, and only gives up after a deadline.
func holdMigrationLockLikeMigrator(t *testing.T, sqlDB *sql.DB) (*sql.Conn, func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn() error = %v", err)
	}
	const lockWait = 30 * time.Second
	deadline := time.Now().Add(lockWait)
	for {
		var got bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", logstoreMigrationLockKey).Scan(&got); err != nil {
			_ = conn.Close()
			t.Fatalf("pg_try_advisory_lock error = %v", err)
		}
		if got {
			break
		}
		if time.Now().After(deadline) {
			_ = conn.Close()
			t.Fatalf("migration lock %d still held by another session after %s", logstoreMigrationLockKey, lockWait)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", logstoreMigrationLockKey)
			_ = conn.Close()
		})
	}
	t.Cleanup(release)
	return conn, release
}

// TestBatchWriterGateUnderSteadyLoadPostgres is the end-to-end check of the gate
// against a real Postgres store with production timers. Logs arrive through the
// writer at 100/s for the whole run. Part way through, a migrator-style session
// takes the migration advisory lock and then the ACCESS EXCLUSIVE lock on logs
// that ALTER TABLE needs. The writer must pause within one probe TTL plus a
// flush, the table lock must be granted without waiting behind inserts, no row
// may land while the advisory lock is held, and every log must land with zero
// drops once it clears.
func TestBatchWriterGateUnderSteadyLoadPostgres(t *testing.T) {
	cfg := testPostgresConnConfig()
	aux := openTestPostgres(t, cfg)
	store := newTestPostgresStore(t, cfg)
	ctx := context.Background()

	prefix := fmt.Sprintf("gate-load-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = aux.ExecContext(ctx, "DELETE FROM logs WHERE id LIKE $1", prefix+"%")
	})
	written := func() int64 {
		var n int64
		if err := aux.QueryRowContext(ctx, "SELECT count(*) FROM logs WHERE id LIKE $1", prefix+"%").Scan(&n); err != nil {
			t.Fatalf("count error = %v", err)
		}
		return n
	}

	plugin, err := Init(ctx, &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize:  50,
		BatchInterval: "500ms",
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	// Producer: one log every 10ms (100 logs/s) until stopped.
	var enqueued atomic.Int64
	stop := make(chan struct{})
	producerDone := make(chan struct{})
	var stopOnce sync.Once
	stopProducer := func() {
		stopOnce.Do(func() { close(stop) })
		<-producerDone
	}
	t.Cleanup(stopProducer)
	go func() {
		defer close(producerDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("%s%d", prefix, i)), nil)
			enqueued.Add(1)
		}
	}()

	// Steady state first: the writer is landing rows under load.
	waitForWithin(t, 5*time.Second, "rows to land under steady load", func() bool { return written() >= 100 })

	// Another node starts a migration.
	conn, release := holdMigrationLockLikeMigrator(t, aux)
	lockedAt := time.Now()
	waitForWithin(t, 5*time.Second, "writer to pause once the migration lock is held", plugin.writerPaused.Load)
	t.Logf("writer paused %s after the migration lock was taken (probe TTL %s, batch interval 500ms)", time.Since(lockedAt).Round(time.Millisecond), time.Second)
	atPause := written()

	// The migrator's DDL needs ACCESS EXCLUSIVE on logs. With the writer paused
	// nothing is queued ahead of it, so it must be granted without waiting.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx error = %v", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; keeps conn.Close from hanging on a failed lock
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		t.Fatalf("SET LOCAL lock_timeout error = %v", err)
	}
	ddlStart := time.Now()
	if _, err := tx.ExecContext(ctx, "LOCK TABLE logs IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("ALTER-style lock on logs must not wait behind log inserts while the gate is engaged: %v", err)
	}
	t.Logf("ACCESS EXCLUSIVE lock on logs granted in %s", time.Since(ddlStart).Round(time.Millisecond))
	time.Sleep(1500 * time.Millisecond) // the "migration" runs while ~150 more logs arrive
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit error = %v", err)
	}

	// Advisory lock still held: nothing may have landed, and nothing was dropped
	// (the queue holds 10000; a few seconds at 100/s is nowhere near it).
	if got := written(); got != atPause {
		t.Fatalf("%d rows were written while the migration lock was held (had %d at pause)", got-atPause, atPause)
	}
	time.Sleep(time.Second)
	if got := written(); got != atPause {
		t.Fatalf("%d rows were written while the migration lock was still held (had %d at pause)", got-atPause, atPause)
	}
	if d := plugin.droppedRequests.Load(); d != 0 {
		t.Fatalf("expected no drops while buffering through the pause, got %d", d)
	}

	// Migration done: the lock clears, the writer resumes and the backlog lands.
	release()
	stopProducer()
	total := enqueued.Load()
	if total-atPause < 100 {
		t.Fatalf("expected at least 100 logs to arrive during the pause, got %d", total-atPause)
	}
	waitForWithin(t, 15*time.Second, "every log to land after the lock cleared", func() bool { return written() == total })
	waitFor(t, "writer to clear its paused flag", func() bool { return !plugin.writerPaused.Load() })
	if d, m := plugin.droppedRequests.Load(), plugin.droppedDuringMaintenance.Load(); d != 0 || m != 0 {
		t.Fatalf("expected zero drops end to end, got dropped=%d droppedDuringMaintenance=%d", d, m)
	}
	t.Logf("%d logs enqueued at 100/s, %d written before the pause, all %d landed after the lock cleared with 0 drops", total, atPause, total)
}

// evictablePending builds a pending entry whose idle clock is already past
// pendingLogTTL, so the next cleanupStalePendingLogs sweep evicts it.
func evictablePending(id, input string) *PendingLogData {
	stale := time.Now().Add(-pendingLogTTL - time.Minute)
	pending := &PendingLogData{
		RequestID: id,
		Timestamp: time.Now().Add(-2 * time.Hour),
		Status:    "processing",
		CreatedAt: stale,
		InitialData: &InitialLogData{
			Object:   "chat.completion",
			Provider: "openai",
			Model:    "gpt-4o",
			InputHistory: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &input},
			}},
		},
	}
	pending.LastActivity.Store(stale.UnixNano())
	return pending
}

// evictionChatResult is a successful non-streaming chat response with usage and
// an assistant message, used to finish an evicted request.
func evictionChatResult(output string) *schemas.BifrostResponse {
	finish := "stop"
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				Index:        0,
				FinishReason: &finish,
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
					Message: &schemas.ChatMessage{
						Role:    schemas.ChatMessageRoleAssistant,
						Content: &schemas.ChatMessageContent{ContentStr: &output},
					},
				},
			}},
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
				ResolvedModelUsed:      "gpt-4o",
			},
		},
	}
}

func evictionRequestCtx(id string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
	return ctx
}

// TestPersistEvictedPartialSkipsEntryAlreadyTaken: eviction must own the pending
// entry before persisting anything. When PostLLMHook has already taken the entry
// (the completion will insert the full row), eviction writes neither a partial
// row nor a marker, otherwise the partial could land first and the completed
// IfNotExists insert would no-op, leaving the row stuck in "processing".
func TestPersistEvictedPartialSkipsEntryAlreadyTaken(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	pending := evictablePending("req-taken", "input")
	plugin.pendingLogsEntries.Store("req-taken", pending)
	// PostLLMHook won the entry between the sweep's Range and the eviction.
	plugin.pendingLogsEntries.Delete("req-taken")

	plugin.persistEvictedPartial("req-taken", pending)
	if _, marked := plugin.evictedPartials.Load("req-taken"); marked {
		t.Fatal("expected no eviction marker for an entry PostLLMHook already took")
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, err := store.FindByID(context.Background(), "req-taken"); err == nil {
		t.Fatal("expected no partial row for an entry PostLLMHook already took")
	}
}

// TestConcurrentEvictionAndCompletionKeepsEveryLog races the stale sweep against
// terminal PostLLMHook calls for the same requests: whichever side wins each
// entry, every request must end as a single success row with its input.
func TestConcurrentEvictionAndCompletionKeepsEveryLog(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const n = 300
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("race-%d", i)
		plugin.pendingLogsEntries.Store(id, evictablePending(id, "input-"+id))
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		plugin.cleanupStalePendingLogs()
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("race-%d", i)
			if _, _, err := plugin.PostLLMHook(evictionRequestCtx(id), evictionChatResult("out"), nil); err != nil {
				t.Errorf("PostLLMHook(%s) error = %v", id, err)
			}
		}
	}()
	wg.Wait()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	for i := 0; i < n; i++ {
		id := fmt.Sprintf("race-%d", i)
		row, err := store.FindByID(context.Background(), id)
		if err != nil {
			t.Fatalf("FindByID(%s) error = %v (log lost)", id, err)
		}
		if row.Status != "success" {
			t.Fatalf("%s: expected success, got %q", id, row.Status)
		}
		if len(row.InputHistoryParsed) != 1 {
			t.Fatalf("%s: expected input preserved, got %d messages", id, len(row.InputHistoryParsed))
		}
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", dropped)
	}
}

// TestEvictionWithoutQueuedPartialKeepsPendingEntry: when the write queue is
// full the partial insert cannot be queued. The pending entry must stay in
// memory (no marker, nothing counted as dropped yet) so the next sweep retries
// the insert or a completion still writes the full row; otherwise the input
// would be gone with no copy anywhere.
func TestEvictionWithoutQueuedPartialKeepsPendingEntry(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), store: newTestStore(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
	plugin.writeQueue <- &writeQueueEntry{}

	pending := evictablePending("req-full", "input")
	plugin.pendingLogsEntries.Store("req-full", pending)
	plugin.persistEvictedPartial("req-full", pending)

	if _, marked := plugin.evictedPartials.Load("req-full"); marked {
		t.Fatal("expected no eviction marker when the partial insert was not queued")
	}
	if _, kept := plugin.pendingLogsEntries.Load("req-full"); !kept {
		t.Fatal("expected the pending entry kept for a retry when the partial insert was not queued")
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("expected nothing counted as dropped while a retry is pending, got %d", got)
	}

	// The queue drains; the next sweep persists the partial and records the marker.
	<-plugin.writeQueue
	plugin.persistEvictedPartial("req-full", pending)
	if _, marked := plugin.evictedPartials.Load("req-full"); !marked {
		t.Fatal("expected the retried eviction to record the marker")
	}
	if _, kept := plugin.pendingLogsEntries.Load("req-full"); kept {
		t.Fatal("expected the pending entry released once the partial was queued")
	}
	queued := <-plugin.writeQueue
	if queued.log == nil || queued.log.ID != "req-full" || len(queued.log.InputHistoryParsed) != 1 {
		t.Fatalf("expected the queued partial to carry the input, got %+v", queued.log)
	}
}

// TestEvictionGivesUpAfterRepeatedQueueFailures: retries are capped so a queue
// that stays full cannot pin evicted entries in memory forever; after the last
// attempt the entry is dropped and counted.
func TestEvictionGivesUpAfterRepeatedQueueFailures(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), store: newTestStore(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
	plugin.writeQueue <- &writeQueueEntry{}

	pending := evictablePending("req-stuck", "input")
	plugin.pendingLogsEntries.Store("req-stuck", pending)
	for i := 0; i < maxEvictionAttempts; i++ {
		plugin.persistEvictedPartial("req-stuck", pending)
	}

	if _, kept := plugin.pendingLogsEntries.Load("req-stuck"); kept {
		t.Fatalf("expected the entry dropped after %d failed attempts", maxEvictionAttempts)
	}
	if got := plugin.droppedRequests.Load(); got != 1 {
		t.Fatalf("expected exactly one drop counted when giving up, got %d", got)
	}
	if _, marked := plugin.evictedPartials.Load("req-stuck"); marked {
		t.Fatal("expected no marker for an entry that was never persisted")
	}
}

// defaultsLLMRow returns an LLM row with the payloads a typical request logs:
// input history, output, parameters, tools, metadata and the raw bodies.
func defaultsLLMRow(id string, at time.Time) *logstore.Log {
	text := strings.Repeat("x", 4<<10)
	temperature := 0.2
	description := "looks up the weather"
	return &logstore.Log{
		ID:        id,
		Timestamp: at,
		CreatedAt: at,
		Provider:  "test-provider",
		Model:     "test-model",
		Status:    "success",
		Object:    "chat.completion",
		InputHistoryParsed: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: &text}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}},
		},
		OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}},
		ParamsParsed:        &schemas.ChatParameters{Temperature: &temperature},
		ToolsParsed:         []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "weather", Description: &description}}},
		MetadataParsed:      map[string]interface{}{"team": "search", "attempt": float64(1)},
		RawRequest:          `{"model":"test-model","messages":[]}`,
		RawResponse:         `{"id":"resp-1","choices":[]}`,
	}
}

// defaultsMCPRow returns an MCP row with serialized arguments and result.
func defaultsMCPRow(id string, at time.Time) *logstore.MCPToolLog {
	return &logstore.MCPToolLog{
		ID:        id,
		RequestID: "req-" + id,
		Timestamp: at,
		CreatedAt: at,
		ToolName:  "weather",
		Status:    "success",
		Arguments: `{"city":"Paris"}`,
		Result:    `{"forecast":"` + strings.Repeat("y", 4<<10) + `"}`,
	}
}

// rowComparingStore checks each row the writer hands to the store against the
// row its test enqueued, before the store's own hooks can change it.
type rowComparingStore struct {
	logstore.LogStore
	mu      sync.Mutex
	llm     func(id string) *logstore.Log
	mcp     func(id string) *logstore.MCPToolLog
	written map[string]bool // ID to whether every submission of the row arrived equal to what was enqueued
	calls   map[string]int  // ID to how many times the row was submitted
}

// record notes one submission of id and whether it was equal.
func (s *rowComparingStore) record(id string, equal bool) {
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	if prev, seen := s.written[id]; seen {
		equal = equal && prev
	}
	s.written[id] = equal
	s.calls[id]++
}

// BatchCreateIfNotExists records whether each LLM row equals its enqueued row.
func (s *rowComparingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	for _, entry := range entries {
		s.record(entry.ID, reflect.DeepEqual(entry, s.llm(entry.ID)))
	}
	s.mu.Unlock()
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// BatchCreateMCPToolLogsIfNotExists records whether each MCP row equals its enqueued row.
func (s *rowComparingStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*logstore.MCPToolLog) error {
	s.mu.Lock()
	for _, entry := range entries {
		s.record(entry.ID, reflect.DeepEqual(entry, s.mcp(entry.ID)))
	}
	s.mu.Unlock()
	return s.LogStore.BatchCreateMCPToolLogsIfNotExists(ctx, entries)
}

// TestDefaultWriterStoresRowsAsEnqueued guards rows written at the default
// writer settings: LLM and MCP rows with typical payloads reach the store once,
// equal to what was enqueued, with nothing stripped or rewritten, and none is
// counted as dropped.
func TestDefaultWriterStoresRowsAsEnqueued(t *testing.T) {
	at := time.Now()
	store := &rowComparingStore{
		LogStore: newTestStore(t),
		llm:      func(id string) *logstore.Log { return defaultsLLMRow(id, at) },
		mcp:      func(id string) *logstore.MCPToolLog { return defaultsMCPRow(id, at) },
		written:  map[string]bool{},
	}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	ids := []string{"defaults-llm-1", "defaults-llm-2", "defaults-mcp-1", "defaults-mcp-2"}
	for _, id := range ids[:2] {
		plugin.enqueueLogEntry(defaultsLLMRow(id, at), nil)
	}
	for _, id := range ids[2:] {
		plugin.enqueueMCPToolLogEntry(defaultsMCPRow(id, at), nil)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.written) != len(ids) {
		t.Fatalf("store received %d rows %v, want %d", len(store.written), store.written, len(ids))
	}
	for _, id := range ids {
		if equal, ok := store.written[id]; !ok || !equal || store.calls[id] != 1 {
			t.Fatalf("row %s: written %v (%d submissions, want 1), equal to the enqueued row %v", id, ok, store.calls[id], equal)
		}
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("dropped_requests = %d, want 0", dropped)
	}
}

// TestEnqueueLogEntryAllocations bounds the heap allocations of enqueueing a
// typical row at the default writer settings with the queue far from its
// limits: the queue entry itself and nothing per payload value.
func TestEnqueueLogEntryAllocations(t *testing.T) {
	row := defaultsLLMRow("allocs", time.Now())
	p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writerConfig: (&logstore.WriterConfig{}).WithDefaults(), writeQueue: make(chan *writeQueueEntry, 1)}
	allocs := testing.AllocsPerRun(100, func() {
		p.enqueueLogEntry(row, nil)
		<-p.writeQueue
	})
	if allocs > 1 {
		t.Fatalf("enqueueLogEntry allocates %.0f times per row, want at most 1", allocs)
	}
}

// TestEvictionKeepsVirtualKeyHiddenPolicy: with retain_content_in_object_storage
// on, a virtual key that disables content logging still has its input captured
// (for hidden storage). Eviction must keep that decision instead of stamping the
// global, visible policy on the partial row.
func TestEvictionKeepsVirtualKeyHiddenPolicy(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.WithClientSettings(t, configstore.ClientConfig{RetainContentInObjectStorage: true}), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	plugin.objectStorageEnabled = true

	ctx := evictionRequestCtx("req-vk-hidden")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceDisableContentLogging, true)
	if _, _, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: strPtrLogging("secret prompt")}}},
			Params:   &schemas.ChatParameters{},
		},
	}); err != nil {
		t.Fatalf("PreLLMHook() error = %v", err)
	}
	pendingVal, ok := plugin.pendingLogsEntries.Load("req-vk-hidden")
	if !ok {
		t.Fatal("expected pending entry after PreLLMHook")
	}
	pending := pendingVal.(*PendingLogData)
	if len(pending.InitialData.InputHistory) != 1 {
		t.Fatalf("expected input captured for hidden storage, got %d messages", len(pending.InitialData.InputHistory))
	}
	stale := time.Now().Add(-pendingLogTTL - time.Minute)
	pending.CreatedAt = stale
	pending.LastActivity.Store(stale.UnixNano())

	plugin.cleanupStalePendingLogs()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-vk-hidden")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if !row.ContentHidden {
		t.Fatal("expected the partial row to keep the virtual key's hidden decision")
	}
	if len(row.InputHistoryParsed) != 1 {
		t.Fatalf("expected hidden input retained on the partial row, got %d messages", len(row.InputHistoryParsed))
	}
}

func strPtrLogging(s string) *string { return &s }

// chunkCountingTracer records streaming chunks handed to the accumulator and
// reports its trace as alive.
type chunkCountingTracer struct {
	schemas.NoOpTracer
	chunks atomic.Int64
}

func (c *chunkCountingTracer) ProcessStreamingChunk(_ *schemas.BifrostContext, _ string, _ bool, _ *schemas.BifrostResponse, _ *schemas.BifrostError) *schemas.StreamAccumulatorResult {
	c.chunks.Add(1)
	return nil
}

func (c *chunkCountingTracer) GetSpanHandleByID(_ string, _ *string) schemas.SpanHandle {
	return struct{}{}
}

// TestResumedStreamChunksAccumulateAfterEviction: once a stream's pending entry
// has been evicted, its later non-final chunks must still reach the accumulator
// (without probing the DB) so the final reconcile carries the resumed output.
func TestResumedStreamChunksAccumulateAfterEviction(t *testing.T) {
	spy := &fallbackSpyStore{LogStore: newTestStore(t)}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, spy, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	plugin.evictedPartials.Store("req-resumed", time.Now())

	tracer := &chunkCountingTracer{}
	chunk := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionStreamRequest, Provider: schemas.OpenAI},
		},
	}
	for i := 0; i < 3; i++ {
		ctx := evictionRequestCtx("req-resumed")
		ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
		ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-resumed")
		if _, _, err := plugin.PostLLMHook(ctx, chunk, nil); err != nil {
			t.Fatalf("PostLLMHook() chunk %d error = %v", i, err)
		}
	}
	if got := tracer.chunks.Load(); got != 3 {
		t.Fatalf("expected 3 resumed chunks accumulated after eviction, got %d", got)
	}
	if got := spy.presentCalls.Load(); got != 0 {
		t.Fatalf("expected no DB probe for non-final chunks, got %d", got)
	}
	if _, marked := plugin.evictedPartials.Load("req-resumed"); !marked {
		t.Fatal("expected the eviction marker kept until the terminal chunk")
	}
}

// blockingPresenceStore blocks IsLogEntryPresent until its context ends, like a
// store that has stopped answering.
type blockingPresenceStore struct {
	logstore.LogStore
}

func (s *blockingPresenceStore) IsLogEntryPresent(ctx context.Context, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// TestEvictedPartialProbeIsBounded: the DB probe on the terminal no-pending path
// runs synchronously inside the hook, so a store that never answers must not
// hold the response.
func TestEvictedPartialProbeIsBounded(t *testing.T) {
	prev := evictedPartialProbeTimeout
	evictedPartialProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { evictedPartialProbeTimeout = prev })

	plugin, err := Init(context.Background(), &Config{}, testLogger{}, &blockingPresenceStore{LogStore: newTestStore(t)}, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = plugin.PostLLMHook(evictionRequestCtx("req-slow-probe"), evictionChatResult("out"), nil)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("PostLLMHook blocked on the presence probe instead of bounding it")
	}
}

// TestEvictionPersistsMediaInputs: the partial row must carry every captured
// input kind, not only chat and embedding history, or a late completion of a
// speech/transcription/image/video request loses its input for good.
func TestEvictionPersistsMediaInputs(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	pending := evictablePending("req-speech", "")
	pending.InitialData.Object = "audio.speech"
	pending.InitialData.InputHistory = nil
	pending.InitialData.SpeechInput = &schemas.SpeechInput{Input: "read this aloud"}
	plugin.pendingLogsEntries.Store("req-speech", pending)

	plugin.cleanupStalePendingLogs()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-speech")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "processing" {
		t.Fatalf("expected processing partial, got %q", row.Status)
	}
	if row.SpeechInputParsed == nil || row.SpeechInputParsed.Input != "read this aloud" {
		t.Fatalf("expected speech input preserved on the partial row, got %+v", row.SpeechInputParsed)
	}
}

// seedProcessingRow inserts a partial "processing" row (input only) that mimics
// what cleanupStalePendingLogs persists before evicting an idle pending entry.
func seedProcessingRow(t *testing.T, store logstore.LogStore, id string, origTimestamp time.Time) {
	t.Helper()
	content := "hello from input"
	pending := &PendingLogData{
		RequestID: id,
		Timestamp: origTimestamp,
		InitialData: &InitialLogData{
			Object:   "chat.completion",
			Provider: "openai",
			Model:    "gpt-4o",
			InputHistory: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &content},
			}},
		},
	}
	partial := buildInitialLogEntry(pending)
	partial.CreatedAt = time.Now().UTC()
	if err := store.CreateIfNotExists(context.Background(), partial); err != nil {
		t.Fatalf("seed CreateIfNotExists() error = %v", err)
	}
}

// TestCleanupStalePendingPersistsPartialRow verifies the persist-before-evict
// half of the durability fallback: a stale LLM pending entry is written to the
// DB as a "processing" row (input preserved, CreatedAt reset to now, original
// Timestamp kept) before it is dropped from memory.
func TestCleanupStalePendingPersistsPartialRow(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	origTimestamp := time.Now().Add(-2 * time.Hour)
	stale := time.Now().Add(-pendingLogTTL - time.Minute)
	content := "input that must survive eviction"
	pending := &PendingLogData{
		RequestID: "req-evicted",
		Timestamp: origTimestamp,
		Status:    "processing",
		CreatedAt: stale,
		InitialData: &InitialLogData{
			Object:   "chat.completion",
			Provider: "openai",
			Model:    "gpt-4o",
			InputHistory: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: &content},
			}},
		},
	}
	pending.LastActivity.Store(stale.UnixNano())
	plugin.pendingLogsEntries.Store("req-evicted", pending)

	plugin.cleanupStalePendingLogs()

	if _, ok := plugin.pendingLogsEntries.Load("req-evicted"); ok {
		t.Fatal("expected stale pending entry to be removed from memory")
	}

	// Flush the async write queue.
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-evicted")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "processing" {
		t.Fatalf("expected status processing, got %q", row.Status)
	}
	if row.Provider != "openai" || row.Model != "gpt-4o" {
		t.Fatalf("expected input fields preserved, got provider=%q model=%q", row.Provider, row.Model)
	}
	if len(row.InputHistoryParsed) != 1 {
		t.Fatalf("expected input history preserved, got %d messages", len(row.InputHistoryParsed))
	}
	// Timestamp keeps the original request time; CreatedAt is reset to ~now so the
	// processing-row Flush window restarts.
	if !row.Timestamp.Equal(origTimestamp.UTC()) {
		t.Fatalf("expected original timestamp %v, got %v", origTimestamp.UTC(), row.Timestamp)
	}
	if row.CreatedAt.Before(time.Now().Add(-5 * time.Minute)) {
		t.Fatalf("expected CreatedAt reset to ~now, got %v", row.CreatedAt)
	}
}

// TestPostLLMHookReconcilesEvictedPartialRowSuccess verifies the finish half: a
// successful response whose in-memory pending was already evicted reconciles
// output onto the persisted partial row via UPDATE, preserving the input.
func TestPostLLMHookReconcilesEvictedPartialRowSuccess(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-reconcile-success"
	origTimestamp := time.Now().Add(-90 * time.Minute)
	seedProcessingRow(t, store, id, origTimestamp)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, id)

	finish := "stop"
	usage := &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	result := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{Index: 0, FinishReason: &finish}},
			Usage:   usage,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
				ResolvedModelUsed:      "gpt-4o",
			},
		},
	}

	if _, _, err := plugin.PostLLMHook(ctx, result, nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" {
		t.Fatalf("expected status success after reconcile, got %q", row.Status)
	}
	if row.TotalTokens != 15 {
		t.Fatalf("expected total tokens 15 from reconciled output, got %d", row.TotalTokens)
	}
	// Input from the partial row must be preserved (UPDATE writes non-zero output
	// fields only, leaving input columns intact).
	if len(row.InputHistoryParsed) != 1 {
		t.Fatalf("expected input history preserved through reconcile, got %d messages", len(row.InputHistoryParsed))
	}
}

// TestPostLLMHookReconcilesEvictedPartialRowError verifies the error variant of
// the reconcile path: a terminal error with no in-memory pending updates the
// persisted partial row to status=error with error details.
func TestPostLLMHookReconcilesEvictedPartialRowError(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-reconcile-error"
	seedProcessingRow(t, store, id, time.Now().Add(-90*time.Minute))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, id)

	statusCode := 500
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     &statusCode,
		Error:          &schemas.ErrorField{Message: "provider failed late"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ChatCompletionRequest,
			Provider:               schemas.OpenAI,
			OriginalModelRequested: "gpt-4o",
			ResolvedModelUsed:      "gpt-4o",
		},
	}

	if _, _, err := plugin.PostLLMHook(ctx, nil, bifrostErr); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "error" {
		t.Fatalf("expected status error after reconcile, got %q", row.Status)
	}
	if row.ErrorDetails == "" && row.ErrorDetailsParsed == nil {
		t.Fatal("expected error details persisted on reconciled row")
	}
	if len(row.InputHistoryParsed) != 1 {
		t.Fatalf("expected input history preserved through reconcile, got %d messages", len(row.InputHistoryParsed))
	}
}

// fallbackSpyStore counts the DB-fallback probe (IsLogEntryPresent) so we can
// assert the terminal-call guard prevents per-chunk DB hits.
type fallbackSpyStore struct {
	logstore.LogStore
	presentCalls atomic.Int64
}

func (s *fallbackSpyStore) IsLogEntryPresent(ctx context.Context, id string) (bool, error) {
	s.presentCalls.Add(1)
	// Report absent so the fallback falls through to existing behavior; this test
	// only cares about whether the probe is invoked.
	return false, nil
}

// TestPostLLMHookNoDBProbeOnNonFinalChunk verifies that a non-final streaming
// chunk with no in-memory pending does NOT probe the DB (avoiding the per-chunk
// hammering that caused the original warning storm), while a terminal call does.
func TestPostLLMHookNoDBProbeOnNonFinalChunk(t *testing.T) {
	spy := &fallbackSpyStore{LogStore: newTestStore(t)}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, spy, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	streamResult := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType: schemas.ChatCompletionStreamRequest,
				Provider:    schemas.OpenAI,
			},
		},
	}

	// Non-final chunk: no StreamEndIndicator set => IsFinalChunk == false.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-stream-nopending")
	if _, _, err := plugin.PostLLMHook(ctx, streamResult, nil); err != nil {
		t.Fatalf("PostLLMHook() non-final error = %v", err)
	}
	if got := spy.presentCalls.Load(); got != 0 {
		t.Fatalf("expected no DB probe on non-final chunk, got %d calls", got)
	}

	// Final chunk: StreamEndIndicator set => terminal call => DB probe runs.
	finalCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	finalCtx.SetValue(schemas.BifrostContextKeyRequestID, "req-stream-nopending")
	finalCtx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	if _, _, err := plugin.PostLLMHook(finalCtx, streamResult, nil); err != nil {
		t.Fatalf("PostLLMHook() final error = %v", err)
	}
	if got := spy.presentCalls.Load(); got != 1 {
		t.Fatalf("expected exactly one DB probe on the final chunk, got %d calls", got)
	}
}

// slowStore wraps a LogStore and injects latency into the batched write paths so
// inserts and updates back up in the writeQueue/batch — the worst case for the
// evict→persist→reconcile ordering guarantee.
type slowStore struct {
	logstore.LogStore
	delay time.Duration
}

func (s *slowStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	time.Sleep(s.delay)
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

func (s *slowStore) BatchUpdate(ctx context.Context, entries []*logstore.Log) error {
	time.Sleep(s.delay)
	return s.LogStore.BatchUpdate(ctx, entries)
}

// TestBulkEvictReconcileIntegritySQLite is the end-to-end stress test: a large
// batch of requests is evicted (bulk partial-row inserts) and then finished (bulk
// reconcile updates) against a deliberately slow store so the two write lanes back
// up and interleave. It asserts that EVERY request ends up with a single row whose
// input (from the partial) AND output (from the reconcile) are intact, the final
// status is correct, and nothing was dropped — proving the ordering guarantee holds
// under load on sqlite.
func TestBulkEvictReconcileIntegritySQLite(t *testing.T) {
	base := newTestStore(t)
	slow := &slowStore{LogStore: base, delay: 3 * time.Millisecond}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, slow, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const N = 800
	origTimestamp := time.Now().Add(-2 * time.Hour)
	stale := time.Now().Add(-pendingLogTTL - time.Minute)

	// Phase 1: seed N pending entries that are all past the idle TTL, then evict
	// them in one sweep — this bulk-enqueues N partial "processing" inserts.
	for i := 0; i < N; i++ {
		id := fmt.Sprintf("bulk-%d", i)
		content := "input-" + id
		pending := &PendingLogData{
			RequestID: id,
			Timestamp: origTimestamp,
			Status:    "processing",
			CreatedAt: stale,
			InitialData: &InitialLogData{
				Object:   "chat.completion",
				Provider: "openai",
				Model:    "gpt-4o",
				InputHistory: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: &content},
				}},
			},
		}
		pending.LastActivity.Store(stale.UnixNano())
		plugin.pendingLogsEntries.Store(id, pending)
	}
	plugin.cleanupStalePendingLogs()

	// Phase 2: finish all N requests with no in-memory pending (the entries were
	// just evicted) — this bulk-enqueues N reconcile updates while the inserts are
	// still draining through the slow store.
	finish := "stop"
	for i := 0; i < N; i++ {
		id := fmt.Sprintf("bulk-%d", i)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
		result := &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				Choices: []schemas.BifrostResponseChoice{{Index: 0, FinishReason: &finish}},
				Usage:   &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType:            schemas.ChatCompletionRequest,
					Provider:               schemas.OpenAI,
					OriginalModelRequested: "gpt-4o",
					ResolvedModelUsed:      "gpt-4o",
				},
			},
		}
		if _, _, err := plugin.PostLLMHook(ctx, result, nil); err != nil {
			t.Fatalf("PostLLMHook(%s) error = %v", id, err)
		}
	}

	// Phase 3: drain the queue fully.
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	// Phase 4: every request must have exactly one row with input + output intact.
	for i := 0; i < N; i++ {
		id := fmt.Sprintf("bulk-%d", i)
		row, err := base.FindByID(context.Background(), id)
		if err != nil {
			t.Fatalf("FindByID(%s) error = %v (log lost)", id, err)
		}
		if row.Status != "success" {
			t.Fatalf("%s: expected reconciled status success, got %q", id, row.Status)
		}
		if row.TotalTokens != 15 {
			t.Fatalf("%s: expected output tokens 15, got %d", id, row.TotalTokens)
		}
		if len(row.InputHistoryParsed) != 1 {
			t.Fatalf("%s: expected input preserved through reconcile, got %d messages", id, len(row.InputHistoryParsed))
		}
		if !row.Timestamp.Equal(origTimestamp.UTC()) {
			t.Fatalf("%s: expected original timestamp preserved, got %v", id, row.Timestamp)
		}
	}
	if dropped := plugin.droppedRequests.Load(); dropped != 0 {
		t.Fatalf("expected 0 dropped requests, got %d", dropped)
	}
}

// TestProcessBatchAppliesInsertsBeforeUpdates pins the ordering the reconcile
// path relies on: within one batch the partial-row insert runs before the
// update even when the update was queued first.
func TestProcessBatchAppliesInsertsBeforeUpdates(t *testing.T) {
	store := newTestStore(t)
	plugin := &LoggerPlugin{ctx: context.Background(), store: store, logger: testLogger{}}

	partial := buildInitialLogEntry(evictablePending("order-1", "input first"))
	partial.CreatedAt = time.Now().UTC()
	update := &logstore.Log{ID: "order-1", Status: "success", TotalTokens: 15}

	if left := plugin.processBatch(context.Background(), []*writeQueueEntry{{logUpdate: update}, {log: partial}}); len(left) != 0 {
		t.Fatalf("expected no unwritten entries, got %d", len(left))
	}

	row, err := store.FindByID(context.Background(), "order-1")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" || row.TotalTokens != 15 {
		t.Fatalf("expected update applied after insert, got status=%q tokens=%d", row.Status, row.TotalTokens)
	}
	if len(row.InputHistoryParsed) != 1 {
		t.Fatalf("expected input from the insert preserved, got %d messages", len(row.InputHistoryParsed))
	}
}

// TestReconcileLeavesPartialMetadataIntact guards the metadata column: the
// stub has no request metadata, and a load-balancer attempt on the finishing
// context must not replace what the partial row recorded.
func TestReconcileLeavesPartialMetadataIntact(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-meta"
	partial := buildInitialLogEntry(evictablePending(id, "input"))
	partial.CreatedAt = time.Now().UTC()
	partial.MetadataParsed = map[string]interface{}{"x": "y"}
	if err := store.CreateIfNotExists(context.Background(), partial); err != nil {
		t.Fatalf("seed error = %v", err)
	}

	ctx := evictionRequestCtx(id)
	ctx.SetValue(schemas.BifrostContextKeyLoadBalancerAttempt, map[string]string{schemas.LoadBalancerMetadataPrefix + "node": "a"})
	if _, _, err := plugin.PostLLMHook(ctx, evictionChatResult("late output"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" {
		t.Fatalf("expected reconciled status success, got %q", row.Status)
	}
	if got := row.MetadataParsed["x"]; got != "y" {
		t.Fatalf("expected partial metadata preserved, got %v", row.MetadataParsed)
	}
}

// TestReconcileKeepsInputContentSummary guards content_summary: an output-only
// update must not regenerate the row's summary from the output alone.
func TestReconcileKeepsInputContentSummary(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-summary"
	seedProcessingRow(t, store, id, time.Now().Add(-time.Hour))
	before, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if !strings.Contains(before.ContentSummary, "hello from input") {
		t.Fatalf("expected input-derived summary on the partial row, got %q", before.ContentSummary)
	}

	if _, _, err := plugin.PostLLMHook(evictionRequestCtx(id), evictionChatResult("late output"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	after, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if after.Status != "success" || after.OutputMessage == "" {
		t.Fatalf("expected reconciled output, got status=%q output=%q", after.Status, after.OutputMessage)
	}
	if after.ContentSummary != before.ContentSummary {
		t.Fatalf("expected content summary unchanged %q, got %q", before.ContentSummary, after.ContentSummary)
	}
}

// TestEvictionHonoursGlobalContentPolicy: with content logging disabled, the
// partial row persisted at eviction carries no input and is marked hidden.
func TestEvictionHonoursGlobalContentPolicy(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.WithClientSettings(t, configstore.ClientConfig{DisableContentLogging: true}), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	plugin.pendingLogsEntries.Store("req-hidden", evictablePending("req-hidden", "secret input"))
	plugin.cleanupStalePendingLogs()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-hidden")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "processing" {
		t.Fatalf("expected processing partial, got %q", row.Status)
	}
	if row.InputHistory != "" || len(row.InputHistoryParsed) != 0 {
		t.Fatalf("expected no input persisted under disabled content logging, got %q", row.InputHistory)
	}
	if !row.ContentHidden {
		t.Fatal("expected partial row marked content hidden")
	}
}

// TestEvictionDropsProvisionalInput: input captured before the virtual key's
// content decision was known is never persisted by eviction, even when the
// global policy allows content.
func TestEvictionDropsProvisionalInput(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	pending := evictablePending("req-provisional", "undecided input")
	pending.ProvisionalInput = true
	plugin.pendingLogsEntries.Store("req-provisional", pending)
	plugin.cleanupStalePendingLogs()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-provisional")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.InputHistory != "" || len(row.InputHistoryParsed) != 0 {
		t.Fatalf("expected provisional input dropped at eviction, got %q", row.InputHistory)
	}
	if row.ContentHidden {
		t.Fatal("expected row visible under the global policy")
	}
}

// TestReconcileCallbackReceivesFullRow: subscribers get the full row, not the
// output-only update entry.
func TestReconcileCallbackReceivesFullRow(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-callback"
	seedProcessingRow(t, store, id, time.Now().Add(-time.Hour))

	got := make(chan *logstore.Log, 1)
	unsubscribe := plugin.SubscribeLogCallback(func(_ context.Context, entry *logstore.Log) {
		select {
		case got <- entry:
		default:
		}
	})
	defer unsubscribe()

	if _, _, err := plugin.PostLLMHook(evictionRequestCtx(id), evictionChatResult("late output"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	select {
	case entry := <-got:
		if entry.ID != id || entry.Provider != "openai" || entry.Model != "gpt-4o" || entry.Timestamp.IsZero() {
			t.Fatalf("expected full row in callback, got id=%q provider=%q model=%q ts=%v", entry.ID, entry.Provider, entry.Model, entry.Timestamp)
		}
		if entry.Status != "success" || len(entry.InputHistoryParsed) != 1 {
			t.Fatalf("expected reconciled row with input, got status=%q messages=%d", entry.Status, len(entry.InputHistoryParsed))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the reconcile callback")
	}
}

// TestEvictedPartialMarkerExpires: stale markers are pruned, and a finish after
// that still reconciles through the DB probe while the row exists.
func TestEvictedPartialMarkerExpires(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	plugin.evictedPartials.Store("req-old", time.Now().Add(-pendingLogTTL-time.Minute))
	plugin.evictedPartials.Store("req-fresh", time.Now())
	plugin.cleanupStalePendingLogs()
	if _, ok := plugin.evictedPartials.Load("req-old"); ok {
		t.Fatal("expected stale marker pruned")
	}
	if _, ok := plugin.evictedPartials.Load("req-fresh"); !ok {
		t.Fatal("expected fresh marker kept")
	}

	seedProcessingRow(t, store, "req-old", time.Now().Add(-time.Hour))
	if _, _, err := plugin.PostLLMHook(evictionRequestCtx("req-old"), evictionChatResult("late output"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	row, err := store.FindByID(context.Background(), "req-old")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" {
		t.Fatalf("expected reconcile via DB probe after marker expiry, got %q", row.Status)
	}
}

// TestPersistCompletedEntryBypassesInject: with a live trace on the context the
// normal path parks entries for Inject; a reconcile must write directly, since
// Inject re-enqueues as an insert that would no-op against the partial row.
func TestPersistCompletedEntryBypassesInject(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	const id = "req-traced"
	seedProcessingRow(t, store, id, time.Now().Add(-time.Hour))

	ctx := evictionRequestCtx(id)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	if _, _, err := plugin.PostLLMHook(ctx, evictionChatResult("late output"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if _, parked := plugin.pendingLogsToInject.Load("trace-1"); parked {
		t.Fatal("expected reconcile to bypass the Inject parking slot")
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	row, err := store.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" || row.TotalTokens != 15 {
		t.Fatalf("expected output reconciled despite live trace, got status=%q tokens=%d", row.Status, row.TotalTokens)
	}
}

// TestEnqueueLogUpdateDropsWhenQueueFull: a full write queue drops the update
// and counts it, never blocking the request goroutine.
func TestEnqueueLogUpdateDropsWhenQueueFull(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
	plugin.writeQueue <- &writeQueueEntry{}

	plugin.enqueueLogUpdate(&logstore.Log{ID: "req-full"}, nil)

	if got := plugin.droppedRequests.Load(); got != 1 {
		t.Fatalf("expected 1 dropped request, got %d", got)
	}
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("expected queue untouched, got %d entries", len(plugin.writeQueue))
	}
}

// TestEvictionPersistsRequestMetadata: the partial row must carry the request
// metadata captured in PreLLMHook (logging headers, isAsyncRequest); the
// reconcile deliberately writes none, so eviction is its only source.
func TestEvictionPersistsRequestMetadata(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	pending := evictablePending("req-meta-evict", "input")
	pending.InitialData.Metadata = map[string]any{"x-team": "payments", "isAsyncRequest": true}
	plugin.pendingLogsEntries.Store("req-meta-evict", pending)
	plugin.cleanupStalePendingLogs()

	if _, _, err := plugin.PostLLMHook(evictionRequestCtx("req-meta-evict"), evictionChatResult("late"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-meta-evict")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" {
		t.Fatalf("expected reconciled status success, got %q", row.Status)
	}
	if got := row.MetadataParsed["x-team"]; got != "payments" {
		t.Fatalf("expected request metadata preserved through eviction and reconcile, got %v", row.MetadataParsed)
	}
	if got, _ := row.MetadataParsed["isAsyncRequest"].(bool); !got {
		t.Fatalf("expected isAsyncRequest preserved, got %v", row.MetadataParsed)
	}
}

// staleReadStore returns rows without their output, like a hybrid store whose
// stored object has not yet received the reconcile's merge upload.
type staleReadStore struct {
	logstore.LogStore
}

func (s *staleReadStore) FindByID(ctx context.Context, id string) (*logstore.Log, error) {
	row, err := s.LogStore.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	row.OutputMessage = ""
	row.OutputMessageParsed = nil
	return row, nil
}

// TestReconcileCallbackCarriesWrittenOutput: subscribers must see the completed
// response even when the re-read row's offloaded content lags behind the update.
func TestReconcileCallbackCarriesWrittenOutput(t *testing.T) {
	base := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, &staleReadStore{LogStore: base}, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	seedProcessingRow(t, base, "req-stale-cb", time.Now().Add(-time.Hour))

	got := make(chan *logstore.Log, 1)
	defer plugin.SubscribeLogCallback(func(_ context.Context, entry *logstore.Log) {
		select {
		case got <- entry:
		default:
		}
	})()

	if _, _, err := plugin.PostLLMHook(evictionRequestCtx("req-stale-cb"), evictionChatResult("the late answer"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	select {
	case entry := <-got:
		if !strings.Contains(entry.OutputMessage, "the late answer") {
			t.Fatalf("expected the written output on the notified row, got %q", entry.OutputMessage)
		}
		if entry.OutputMessageParsed == nil || entry.OutputMessageParsed.Content == nil || entry.OutputMessageParsed.Content.ContentStr == nil || *entry.OutputMessageParsed.Content.ContentStr != "the late answer" {
			t.Fatalf("expected parsed output on the notified row, got %+v", entry.OutputMessageParsed)
		}
		if len(entry.InputHistoryParsed) != 1 || entry.Provider != "openai" {
			t.Fatalf("expected the re-read input and identity kept, got %d messages provider=%q", len(entry.InputHistoryParsed), entry.Provider)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the reconcile callback")
	}
}

// TestReconcileAppliesFinalVisibility: the partial row is saved with the policy
// known at eviction (hidden here), and the virtual key's decision arriving at
// completion allows content. The reconcile must be able to write that final
// "visible" decision, not only flip a row to hidden.
func TestReconcileAppliesFinalVisibility(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.WithClientSettings(t, configstore.ClientConfig{DisableContentLogging: true}), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	pending := evictablePending("req-visible-late", "input")
	pending.ContentPolicy = &contentPolicy{storeContent: true, hidden: true}
	plugin.pendingLogsEntries.Store("req-visible-late", pending)
	plugin.cleanupStalePendingLogs()

	ctx := evictionRequestCtx("req-visible-late")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceDisableContentLogging, false)
	if _, _, err := plugin.PostLLMHook(ctx, evictionChatResult("allowed answer"), nil); err != nil {
		t.Fatalf("PostLLMHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	row, err := store.FindByID(context.Background(), "req-visible-late")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if row.Status != "success" {
		t.Fatalf("expected reconciled status success, got %q", row.Status)
	}
	if row.ContentHidden {
		t.Fatal("expected the completion's visible decision applied to the row")
	}
}

// TestProcessBatchOmitsBinaryBodies pins that body columns holding binary data
// (an audio passthrough response, a multipart upload, a Bedrock event stream)
// are stored as a size placeholder instead of raw bytes, and that a text
// preview cut inside a multi-byte character keeps its text with the partial
// character dropped. Raw NUL bytes and invalid UTF-8 are what Postgres rejects
// with SQLSTATE 22021, failing the whole batch INSERT.
func TestProcessBatchOmitsBinaryBodies(t *testing.T) {
	store := newTestStore(t)
	plugin := &LoggerPlugin{ctx: context.Background(), store: store, logger: testLogger{}}

	audio := "ID3\x03\x00\x00\x00\x00\xff\xfb\x90"
	multipart := "--b\r\nContent-Type: audio/wav\r\n\r\nRIFF\x24\x00\x00\x00WAVE\r\n--b--"
	cutPreview := `{"text":"caf` + "\xc3"
	eventStream := "\x00\x00\x00\x8a\x00\x00\x00\x52event"

	insert := &logstore.Log{ID: "binary-insert", Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC(), Provider: "openai", Model: "whisper-1", Status: "success", Object: "audio.transcription",
		RawRequest: multipart, RawResponse: cutPreview, PassthroughRequestBody: `{"ok":true}`, PassthroughResponseBody: audio}
	update := &logstore.Log{ID: "binary-insert", RawResponse: eventStream}

	if left := plugin.processBatch(context.Background(), []*writeQueueEntry{{log: insert}, {logUpdate: update}}); len(left) != 0 {
		t.Fatalf("expected no unwritten entries, got %d", len(left))
	}
	row, err := store.FindByID(context.Background(), "binary-insert")
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if want := fmt.Sprintf("<binary content omitted: %d bytes>", len(audio)); row.PassthroughResponseBody != want {
		t.Errorf("passthrough_response_body = %q, want %q", row.PassthroughResponseBody, want)
	}
	if want := fmt.Sprintf("<binary content omitted: %d bytes>", len(multipart)); row.RawRequest != want {
		t.Errorf("raw_request = %q, want %q", row.RawRequest, want)
	}
	if want := fmt.Sprintf("<binary content omitted: %d bytes>", len(eventStream)); row.RawResponse != want {
		t.Errorf("raw_response after update = %q, want %q", row.RawResponse, want)
	}
	if row.PassthroughRequestBody != `{"ok":true}` {
		t.Errorf("text passthrough_request_body changed: %q", row.PassthroughRequestBody)
	}
}

// TestOmitBinaryBody pins the text/binary decision.
func TestOmitBinaryBody(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"json", `{"a":"b"}`, `{"a":"b"}`},
		{"multibyte_text", "café ☕", "café ☕"},
		{"preview_cut_mid_rune", "caf\xc3", "caf"},
		{"preview_cut_mid_4byte_rune", "a\xf0\x9f\x98", "a"},
		{"nul_byte", "a\x00b", "<binary content omitted: 3 bytes>"},
		{"invalid_byte", "a\xffb", "<binary content omitted: 3 bytes>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := omitBinaryBody(c.in); got != c.want {
				t.Fatalf("omitBinaryBody(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// deferredGuardrailRow builds a row through storeOrEnqueueEntry for a request
// whose output-monitor guardrail result is still pending. The request already
// carries input-phase guardrail state, which the result must supersede.
func deferredGuardrailRow(t *testing.T, plugin *LoggerPlugin) (*logstore.Log, *schemas.DeferredGuardrailResult) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	deferred := schemas.NewDeferredGuardrailResult()
	ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		ReversibleMappings: schemas.RedactionMapsByPhase{Input: map[string]string{"[EMAIL_1]": "alex@example.com"}},
	})
	entry := &logstore.Log{
		ID:                   "req-monitor",
		GuardrailDebugParsed: &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{{Phase: "input"}}},
	}
	plugin.storeOrEnqueueEntry(ctx, entry, nil)
	return entry, deferred
}

// monitorGuardrailResult is a complete request guardrail state: the input
// detection and mapping plus what the output-monitor evaluation added.
func monitorGuardrailResult() (*schemas.BifrostGuardrailMetadata, schemas.RedactionData) {
	metadata := &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{{Phase: "input"}, {Phase: "output", RuleName: "monitor"}}}
	redaction := schemas.RedactionData{ReversibleMappings: schemas.RedactionMapsByPhase{
		Input:  map[string]string{"[EMAIL_1]": "alex@example.com"},
		Output: map[string]string{"[EMAIL_2]": "sam@example.com"},
	}}
	return metadata, redaction
}

// TestDeferredGuardrailRowWaitsForResult verifies a row with a pending
// output-monitor result reaches the writer only once the result lands, carrying
// the result's guardrail metadata and redaction data in place of what it was
// built with.
func TestDeferredGuardrailRowWaitsForResult(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
	_, deferred := deferredGuardrailRow(t, plugin)
	if len(plugin.writeQueue) != 0 {
		t.Fatal("row was written before its guardrail result landed")
	}

	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("expected the row to be written once after the result, got %d writes", len(plugin.writeQueue))
	}
	written := (<-plugin.writeQueue).log
	if written.DeferredGuardrail != nil {
		t.Fatal("written row still references the pending result")
	}
	if len(written.GuardrailDebugParsed.Detections) != 2 {
		t.Fatalf("expected input and output detections, got %+v", written.GuardrailDebugParsed.Detections)
	}
	if written.RedactionData == nil || written.RedactionData.ReversibleMappings.Output["[EMAIL_2]"] != "sam@example.com" ||
		written.RedactionData.ReversibleMappings.Input["[EMAIL_1]"] != "alex@example.com" {
		t.Fatalf("expected the result's input and output mappings, got %+v", written.RedactionData)
	}
}

// TestDeferredGuardrailRowAppendsMonitorPluginLogs verifies the evaluation's
// plugin log lines land on the row after the request's own, under the same
// plugin group, and that a row with no request plugin logs still gets them.
func TestDeferredGuardrailRowAppendsMonitorPluginLogs(t *testing.T) {
	monitorLogs := []schemas.PluginLogEntry{{PluginName: "guardrails", Level: schemas.LogLevelInfo, Message: "[output-monitor] completed", Timestamp: 2}}
	for name, requestLogs := range map[string][]schemas.PluginLogEntry{
		"with request logs": {{PluginName: "guardrails", Level: schemas.LogLevelInfo, Message: "[input] evaluated", Timestamp: 1}},
		"without":           nil,
	} {
		t.Run(name, func(t *testing.T) {
			plugin := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			deferred := schemas.NewDeferredGuardrailResult()
			ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
			plugin.storeOrEnqueueEntry(ctx, &logstore.Log{ID: "req-monitor-logs", PluginLogs: serializePluginLogs(requestLogs)}, nil)

			metadata, redaction := monitorGuardrailResult()
			deferred.Complete(metadata, redaction, monitorLogs)
			written := (<-plugin.writeQueue).log
			var grouped map[string][]schemas.PluginLogEntry
			if err := json.Unmarshal([]byte(written.PluginLogs), &grouped); err != nil {
				t.Fatalf("plugin logs are not valid JSON: %q", written.PluginLogs)
			}
			want := append(append([]schemas.PluginLogEntry{}, requestLogs...), monitorLogs...)
			if !reflect.DeepEqual(grouped["guardrails"], want) {
				t.Fatalf("expected request lines then monitor lines %+v, got %+v", want, grouped["guardrails"])
			}
		})
	}
}

// TestDeferredGuardrailRowWrittenDuringShutdown verifies a held row whose result
// lands after Cleanup has stopped new producers is still written, and that the
// shutdown release writes a still-held row even though the writer is closing.
func TestDeferredGuardrailRowWrittenDuringShutdown(t *testing.T) {
	t.Run("result lands while closing", func(t *testing.T) {
		plugin := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		_, deferred := deferredGuardrailRow(t, plugin)
		plugin.closed.Store(true)
		metadata, redaction := monitorGuardrailResult()
		deferred.Complete(metadata, redaction, nil)
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected the held row to be written after closing, got %d writes", len(plugin.writeQueue))
		}
	})
	t.Run("release while closing", func(t *testing.T) {
		plugin := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		deferredGuardrailRow(t, plugin)
		plugin.closed.Store(true)
		plugin.releaseHeldGuardrailRows()
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected the release to write the held row after closing, got %d writes", len(plugin.writeQueue))
		}
	})
}

// TestDeferredGuardrailHiddenRowGetsNoRedactionData verifies the result follows
// the row's content policy: a row whose content is hidden carries no mappings.
func TestDeferredGuardrailHiddenRowGetsNoRedactionData(t *testing.T) {
	plugin := &LoggerPlugin{logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2), live: livestoretest.WithClientSettings(t, configstore.ClientConfig{DisableContentLogging: true})}
	_, deferred := deferredGuardrailRow(t, plugin)

	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	written := (<-plugin.writeQueue).log
	if written.RedactionData != nil {
		t.Fatalf("hidden row must not carry redaction mappings, got %+v", written.RedactionData)
	}
	if len(written.GuardrailDebugParsed.Detections) != 2 {
		t.Fatalf("detections are recorded regardless of content policy, got %+v", written.GuardrailDebugParsed.Detections)
	}
}

// TestReleaseHeldGuardrailRowsWritesRowOnce verifies shutdown writes a held row
// as it was built and a result landing afterwards does not write it again.
func TestReleaseHeldGuardrailRowsWritesRowOnce(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
	entry, deferred := deferredGuardrailRow(t, plugin)

	plugin.releaseHeldGuardrailRows()
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("expected the held row to be written on release, got %d writes", len(plugin.writeQueue))
	}
	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("a result after release must not write the row again, got %d writes", len(plugin.writeQueue))
	}
	if written := (<-plugin.writeQueue).log; written != entry || len(written.GuardrailDebugParsed.Detections) != 1 {
		t.Fatalf("released row must be written as built, got %+v", written.GuardrailDebugParsed)
	}
}

// TestHeldRowsSharingAnIDAreEachWrittenOnce: two rows parked with the same log
// ID (a client can reuse its request ID) are each written once, whichever
// result lands first or whether shutdown releases one of them, and their
// charges are released in full.
func TestHeldRowsSharingAnIDAreEachWrittenOnce(t *testing.T) {
	park := func(p *LoggerPlugin) *schemas.DeferredGuardrailResult {
		deferred := schemas.NewDeferredGuardrailResult()
		row := makeTestLog("shared-id")
		row.InputHistory = bigText(8 << 10)
		row.DeferredGuardrail = deferred
		p.enqueueLogEntry(row, nil)
		return deferred
	}
	for _, order := range []string{"first then second", "second then first", "release then result"} {
		t.Run(order, func(t *testing.T) {
			p := &LoggerPlugin{live: livestoretest.Loaded(t), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 4)}
			a, b := park(p), park(p)
			switch order {
			case "first then second":
				a.Complete(nil, schemas.RedactionData{}, nil)
				b.Complete(nil, schemas.RedactionData{}, nil)
			case "second then first":
				b.Complete(nil, schemas.RedactionData{}, nil)
				a.Complete(nil, schemas.RedactionData{}, nil)
			case "release then result":
				a.Complete(nil, schemas.RedactionData{}, nil)
				p.releaseHeldGuardrailRows()
				b.Complete(nil, schemas.RedactionData{}, nil)
			}
			if len(p.writeQueue) != 2 {
				t.Fatalf("queued %d rows, want both", len(p.writeQueue))
			}
			for len(p.writeQueue) > 0 {
				p.settle(<-p.writeQueue)
			}
			if got := p.chargedBytes.Load(); got != 0 {
				t.Fatalf("%d charged bytes left after both rows settled", got)
			}
		})
	}
}

// relayPendingForEviction stores a stale pending relay entry the way PreRelayHook builds one.
func relayPendingForEviction(t *testing.T, plugin *LoggerPlugin, requestID string, idle time.Duration) *pendingRelayLog {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	ctx.SetValue(schemas.BifrostContextKeySessionID, "sess-1")
	ctx.SetValue(schemas.BifrostContextKeyParentRequestID, "parent-1")
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-bf-agent-correlation-id": "agent-1"})
	_, _, err := plugin.PreRelayHook(ctx, &schemas.BifrostRelayRequest{
		RelayName: "tavily", Method: "POST", Path: "/search", RawQuery: "q=private", RoutePath: "/search", Billable: true, Streams: true, Body: []byte(`{"query":"x"}`),
	})
	if err != nil {
		t.Fatalf("PreRelayHook() error = %v", err)
	}
	val, ok := plugin.pendingEndpointLogs.Load(requestID)
	if !ok {
		t.Fatal("expected a pending relay entry")
	}
	pending := val.(*pendingRelayLog)
	stale := time.Now().Add(-idle)
	pending.entry.Timestamp = stale
	pending.lastActivity.Store(stale.UnixNano())
	return pending
}

// TestCleanupStalePendingPersistsRelayPartialRow pins the relay half of the eviction: an idle
// pending relay entry is written as a processing row that keeps its request side, as an LLM
// entry is, instead of being dropped.
func TestCleanupStalePendingPersistsRelayPartialRow(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	pending := relayPendingForEviction(t, plugin, "relay-evicted", pendingLogTTL+time.Minute)

	plugin.cleanupStalePendingLogs()
	if _, ok := plugin.pendingEndpointLogs.Load("relay-evicted"); ok {
		t.Fatal("expected the stale pending relay entry to be taken")
	}
	if _, ok := plugin.evictedRelayPartials.Load("relay-evicted"); !ok {
		t.Fatal("expected an eviction marker for the request")
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	row, err := store.FindRelayLog(context.Background(), pending.entry.ID)
	if err != nil {
		t.Fatalf("FindRelayLog() error = %v", err)
	}
	if row.Status != "processing" {
		t.Fatalf("expected status processing, got %q", row.Status)
	}
	if row.RoutePath != "/search" || !row.Billable || row.Path != "/search?q=private" {
		t.Fatalf("expected the request side preserved, got route=%q billable=%v path=%q", row.RoutePath, row.Billable, row.Path)
	}
	if row.RequestBody == nil || *row.RequestBody != `{"query":"x"}` {
		t.Fatal("expected the captured request body preserved")
	}
	// The correlation is captured at the pre-hook, as an LLM partial row carries it.
	if row.SessionID == nil || *row.SessionID != "sess-1" || row.ParentRequestID == nil || *row.ParentRequestID != "parent-1" || row.AgentCorrelationID == nil || *row.AgentCorrelationID != "agent-1" {
		t.Fatalf("expected the correlation on the partial row, got session=%v parent=%v agent=%v", row.SessionID, row.ParentRequestID, row.AgentCorrelationID)
	}
	if row.CreatedAt.Before(time.Now().Add(-5 * time.Minute)) {
		t.Fatalf("expected CreatedAt reset to ~now so the flush window restarts, got %v", row.CreatedAt)
	}
}

// TestRelayStreamActivityKeepsPendingEntry pins that a stream still forwarding chunks is never
// reaped: core/relay refreshes the activity slot the sweep reads.
func TestRelayStreamActivityKeepsPendingEntry(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	pending := relayPendingForEviction(t, plugin, "relay-live", pendingLogTTL+time.Hour)
	pending.lastActivity.Store(time.Now().UnixNano()) // a chunk just went by
	plugin.cleanupStalePendingLogs()
	if _, ok := plugin.pendingEndpointLogs.Load("relay-live"); !ok {
		t.Fatal("a stream with recent activity must keep its pending entry")
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
}

// TestRelayEvictionWithoutQueuedPartialKeepsPendingEntry pins that a full write queue keeps the
// entry for the next sweep instead of losing it, as the LLM eviction does.
func TestRelayEvictionWithoutQueuedPartialKeepsPendingEntry(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry)}
	pending := relayPendingForEviction(t, plugin, "relay-full", pendingLogTTL+time.Minute)
	plugin.cleanupStalePendingLogs()
	val, ok := plugin.pendingEndpointLogs.Load("relay-full")
	if !ok {
		t.Fatal("expected the pending entry kept when nothing was persisted")
	}
	if val.(*pendingRelayLog) != pending || pending.evictionAttempts != 1 {
		t.Fatalf("expected the same entry with one attempt recorded, got attempts=%d", pending.evictionAttempts)
	}
	if _, marked := plugin.evictedRelayPartials.Load("relay-full"); marked {
		t.Fatal("no marker may exist for a partial that was not queued")
	}
}

// TestPostRelayHookReconcilesEvictedPartialRow pins the finish half: a reply whose pending entry
// was evicted updates the persisted processing row instead of inserting a bare second row, so the
// request side and the outcome end up on one row.
func TestPostRelayHookReconcilesEvictedPartialRow(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	pending := relayPendingForEviction(t, plugin, "relay-late", pendingLogTTL+time.Minute)
	plugin.cleanupStalePendingLogs()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "relay-late")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "prod")
	_, _, err = plugin.PostRelayHook(ctx, &schemas.BifrostRelayResponse{
		StatusCode: 200, Latency: 120, BytesOut: 42, Streamed: true, Body: []byte(`{"ok":true}`),
		Usage: &schemas.RelayUsage{Cost: 0.033, Units: schemas.Ptr(4.0), BilledUnits: schemas.Ptr(4.0)},
	}, nil)
	if err != nil {
		t.Fatalf("PostRelayHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	page, err := store.SearchRelayLogs(context.Background(), logstore.RelayLogFilters{RequestID: "relay-late"}, logstore.PaginationOptions{Limit: 10})
	if err != nil {
		t.Fatalf("SearchRelayLogs() error = %v", err)
	}
	if len(page.Logs) != 1 {
		t.Fatalf("expected one row for the request, got %d", len(page.Logs))
	}
	row := page.Logs[0]
	if row.ID != pending.entry.ID {
		t.Fatalf("expected the partial row reconciled, got a different row %s", row.ID)
	}
	if row.Status != "success" || row.StatusCode != 200 || row.Path != "/search?q=private" || row.RoutePath != "/search" {
		t.Fatalf("expected the outcome on the partial row with its request side intact, got status=%q code=%d path=%q route=%q", row.Status, row.StatusCode, row.Path, row.RoutePath)
	}
	if row.Cost == nil || *row.Cost != 0.033 || row.VirtualKeyID == nil || *row.VirtualKeyID != "vk-1" {
		t.Fatal("expected cost and attribution on the reconciled row")
	}
	if row.ResponseBody == nil || *row.ResponseBody != `{"ok":true}` || row.RequestBody == nil {
		t.Fatal("expected both bodies on the reconciled row")
	}
	if _, marked := plugin.evictedRelayPartials.Load("relay-late"); marked {
		t.Fatal("the marker is consumed by the finish")
	}
}

// TestInjectReconcilesEvictedRelayRow pins that a reconciled row parked for its trace is still
// written as an update once the trace ends, with the backfilled latency, never as a second row.
func TestInjectReconcilesEvictedRelayRow(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	pending := relayPendingForEviction(t, plugin, "relay-traced", pendingLogTTL+time.Minute)
	plugin.cleanupStalePendingLogs()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "relay-traced")
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-relay")
	_, _, err = plugin.PostRelayHook(ctx, &schemas.BifrostRelayResponse{StatusCode: 200, Latency: 120}, nil)
	if err != nil {
		t.Fatalf("PostRelayHook() error = %v", err)
	}
	if _, parked := plugin.pendingRelayLogsToInject.Load("trace-relay"); !parked {
		t.Fatal("expected the reconcile parked for the trace")
	}
	plugin.injectRelayEntries(&schemas.Trace{RootSpan: &schemas.Span{Attributes: map[string]any{
		schemas.AttrBifrostUpstreamDurationMs: 90.0, schemas.AttrBifrostOverheadDurationMs: 10.0,
	}}}, "trace-relay")
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	page, err := store.SearchRelayLogs(context.Background(), logstore.RelayLogFilters{RequestID: "relay-traced"}, logstore.PaginationOptions{Limit: 10})
	if err != nil {
		t.Fatalf("SearchRelayLogs() error = %v", err)
	}
	if len(page.Logs) != 1 || page.Logs[0].ID != pending.entry.ID {
		t.Fatalf("expected the partial row alone, got %d rows", len(page.Logs))
	}
	if page.Logs[0].UpstreamLatency == nil || *page.Logs[0].UpstreamLatency != 90 || page.Logs[0].Status != "success" {
		t.Fatalf("expected the trace's upstream figure on the reconciled row, got %+v", page.Logs[0])
	}
}

// TestPostRelayHookReconcilesEvictedPartialRowError pins the reply-less finish: an upstream failure
// after eviction reconciles onto the partial row and keeps what only the partial knew (streamed,
// route, relay name), as a one-shot row for the same call would carry them.
func TestPostRelayHookReconcilesEvictedPartialRowError(t *testing.T) {
	store := newTestStore(t)
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	pending := relayPendingForEviction(t, plugin, "relay-late-err", pendingLogTTL+time.Minute)
	plugin.cleanupStalePendingLogs()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "relay-late-err")
	_, _, err = plugin.PostRelayHook(ctx, nil, &schemas.BifrostError{StatusCode: schemas.Ptr(502), Error: &schemas.ErrorField{Message: "connection refused"}, ExtraFields: schemas.BifrostErrorExtraFields{Latency: 30}})
	if err != nil {
		t.Fatalf("PostRelayHook() error = %v", err)
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	row, err := store.FindRelayLog(context.Background(), pending.entry.ID)
	if err != nil {
		t.Fatalf("FindRelayLog() error = %v", err)
	}
	if row.Status != "error" || row.StatusCode != 502 {
		t.Fatalf("expected the error on the partial row, got status=%q code=%d", row.Status, row.StatusCode)
	}
	if !row.Streamed || row.RoutePath != "/search" || row.RelayName != "tavily" {
		t.Fatalf("expected streamed, route and relay kept from the partial, got streamed=%v route=%q relay=%q", row.Streamed, row.RoutePath, row.RelayName)
	}
	if row.ErrorDetailsParsed == nil || row.ErrorDetailsParsed.Error.Message != "connection refused" {
		t.Fatal("expected the error details on the reconciled row")
	}
}

// TestRelayEvictionRetryLeavesPendingEntryIntact pins that a sweep whose partial could not be
// queued does not damage the entry it keeps: a later finish still writes the captured body.
func TestRelayEvictionRetryLeavesPendingEntryIntact(t *testing.T) {
	plugin := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry)}
	pending := relayPendingForEviction(t, plugin, "relay-intact", pendingLogTTL+time.Minute)
	plugin.cleanupStalePendingLogs()
	if pending.entry.RequestBody == nil || pending.entry.Status != "processing" && pending.entry.Status != logStatusProcessing {
		t.Fatal("the pending entry must keep its captured body after a failed eviction")
	}
	if pending.entry.Path != "/search?q=private" {
		t.Fatalf("the pending entry's path must be untouched, got %q", pending.entry.Path)
	}
	if !pending.entry.CreatedAt.IsZero() {
		t.Fatal("CreatedAt must not be reset on the kept entry")
	}
}

// chargeOf returns the bytes the writer charges for entry, through
// estimateWriteQueueEntrySize, the size batching compares with max_batch_bytes.
func chargeOf(entry *writeQueueEntry) int {
	return estimateWriteQueueEntrySize(entry)
}

// bigText returns a string of n bytes that does not share a backing array
// with any other call.
func bigText(n int) string {
	return strings.Repeat("x", n)
}

// TestWriteQueueEntryChargeCoversParsedOnlyRows: a completed LLM row keeps its
// content in the parsed fields until the store serializes it, and an MCP row
// keeps its result in ResultParsed. The charge covers those bytes, twice (the
// serialized copy sits next to its parsed source during retries).
func TestWriteQueueEntryChargeCoversParsedOnlyRows(t *testing.T) {
	const payload = 256 << 10
	text := bigText(payload)

	t.Run("LLM input, tools and output", func(t *testing.T) {
		row := makeTestLog("charge-llm")
		row.InputHistoryParsed = []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}}
		out := bigText(payload)
		row.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &out}}
		desc := bigText(payload)
		row.ToolsParsed = []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "lookup", Description: &desc}}}
		if got, want := chargeOf(&writeQueueEntry{log: row}), 2*3*payload; got < want {
			t.Fatalf("charge for a parsed-only LLM row holding %d payload bytes = %d, want at least %d", 3*payload, got, want)
		}
		if got, want := chargeOf(&writeQueueEntry{logUpdate: row}), 2*3*payload; got < want {
			t.Fatalf("charge for the same row as a log update = %d, want at least %d", got, want)
		}
	})

	t.Run("MCP result and arguments", func(t *testing.T) {
		row := &logstore.MCPToolLog{ID: "charge-mcp", ToolName: "search"}
		row.ResultParsed = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		row.ArgumentsParsed = map[string]any{"query": bigText(payload)}
		if got, want := chargeOf(&writeQueueEntry{mcpLog: row}), 2*2*payload; got < want {
			t.Fatalf("charge for a parsed-only MCP row holding %d payload bytes = %d, want at least %d", 2*payload, got, want)
		}
	})
}

// TestWriteQueueEntryChargeCoversMediaAndEmbeddings: audio bytes, generated
// images and dense embedding vectors are charged by their size (a vector by its
// capacity times the element width).
func TestWriteQueueEntryChargeCoversMediaAndEmbeddings(t *testing.T) {
	t.Run("speech audio", func(t *testing.T) {
		row := makeTestLog("charge-audio")
		row.SpeechOutputParsed = &schemas.BifrostSpeechResponse{Audio: make([]byte, 1<<20)}
		if got, want := chargeOf(&writeQueueEntry{log: row}), 2<<20; got < want {
			t.Fatalf("charge for 1 MiB of audio = %d, want at least %d", got, want)
		}
	})
	t.Run("generated image", func(t *testing.T) {
		row := makeTestLog("charge-image")
		b64 := bigText(1 << 20)
		row.ImageGenerationOutputParsed = &schemas.BifrostImageGenerationResponse{Data: []schemas.ImageData{{B64JSON: b64}}}
		if got, want := chargeOf(&writeQueueEntry{log: row}), 2<<20; got < want {
			t.Fatalf("charge for a 1 MiB base64 image = %d, want at least %d", got, want)
		}
	})
	t.Run("dense embeddings", func(t *testing.T) {
		row := makeTestLog("charge-embedding")
		const dims, vectors = 3072, 32
		for i := 0; i < vectors; i++ {
			row.EmbeddingOutputParsed = append(row.EmbeddingOutputParsed, schemas.EmbeddingData{Index: i, Object: "embedding", Embedding: schemas.EmbeddingStruct{EmbeddingArray: make([]float64, dims)}})
		}
		if got, want := chargeOf(&writeQueueEntry{log: row}), 2*dims*vectors*8; got < want {
			t.Fatalf("charge for %d vectors of %d float64 = %d, want at least %d", vectors, dims, got, want)
		}
	})
}

// TestWriteQueueEntryChargeCoversUpdateMaps: a relay reconcile's update map is
// charged twice for the string values it holds, and an entry kind the typed
// walk does not cover (relay updates, agent rows) gets the 4 KiB floor.
func TestWriteQueueEntryChargeCoversUpdateMaps(t *testing.T) {
	const payload = 128 << 10
	details := bigText(payload)
	update := &relayLogUpdate{id: "charge-relay-update", updates: map[string]any{
		"response_body": bigText(payload),
		"error_details": &details,
	}}
	if got, want := chargeOf(&writeQueueEntry{endpointLogUpdate: update}), 2*2*payload; got < want {
		t.Fatalf("charge for a relay update holding %d payload bytes = %d, want at least %d", 2*payload, got, want)
	}
	if got := chargeOf(&writeQueueEntry{endpointLogUpdate: &relayLogUpdate{id: "small"}}); got < 4<<10 {
		t.Fatalf("charge for a small relay update = %d, want at least the 4 KiB floor", got)
	}
	if got := chargeOf(&writeQueueEntry{agentLog: makeTestAgentLog("small-agent")}); got < 4<<10 {
		t.Fatalf("charge for a small agent row = %d, want at least the 4 KiB floor", got)
	}
}

// TestWriteQueueEntryChargeCountsRepeatedReferences: the walk sums every
// reference it visits, so a message referenced several times is charged each
// time, so shared bytes are charged more than once rather than less.
func TestWriteQueueEntryChargeCountsRepeatedReferences(t *testing.T) {
	const payload, copies = 64 << 10, 10
	text := bigText(payload)
	message := schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}
	row := makeTestLog("charge-repeated")
	for i := 0; i < copies; i++ {
		row.InputHistoryParsed = append(row.InputHistoryParsed, message)
	}
	if got, want := chargeOf(&writeQueueEntry{log: row}), 2*copies*payload; got < want {
		t.Fatalf("charge for %d references to one %d-byte message = %d, want at least %d", copies, payload, got, want)
	}
}

// TestWriteQueueEntryChargeSizesLargeDynamicValues: a response_format schema
// with 1,000 properties and 200 tools exceed the walk's node budget and are
// sized by marshaling them once; the charge covers at least twice the
// marshaled bytes.
func TestWriteQueueEntryChargeSizesLargeDynamicValues(t *testing.T) {
	properties := make(map[string]any, 1000)
	for i := 0; i < 1000; i++ {
		properties[fmt.Sprintf("field_%04d", i)] = map[string]any{
			"type":        "string",
			"description": "a property of the response schema with a description",
			"enum":        []any{"alpha", "beta", "gamma"},
		}
	}
	var responseFormat any = map[string]any{
		"type":        "json_schema",
		"json_schema": map[string]any{"name": "large", "schema": map[string]any{"type": "object", "properties": properties}},
	}
	params := &schemas.ChatParameters{ResponseFormat: &responseFormat}
	tools := make([]schemas.ChatTool, 0, 200)
	for i := 0; i < 200; i++ {
		props := schemas.NewOrderedMap()
		for j := 0; j < 10; j++ {
			props.Set(fmt.Sprintf("arg_%d", j), map[string]any{"type": "string", "description": "an argument of the tool"})
		}
		desc := fmt.Sprintf("tool number %d with a description", i)
		tools = append(tools, schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
			Name: fmt.Sprintf("tool_%03d", i), Description: &desc,
			Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: props},
		}})
	}
	row := makeTestLog("charge-dynamic")
	row.ParamsParsed = params
	row.ToolsParsed = tools
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	if got, want := chargeOf(&writeQueueEntry{log: row}), 2*(len(paramsJSON)+len(toolsJSON)); got < want {
		t.Fatalf("charge for %d bytes of params and %d bytes of tools = %d, want at least %d", len(paramsJSON), len(toolsJSON), got, want)
	}
}

// TestWriteQueueEntryChargeIsTwicePayloadPlusOverhead: a row whose only payload
// is one serialized string is charged twice that payload plus a fixed
// overhead, no less and not much more.
func TestWriteQueueEntryChargeIsTwicePayloadPlusOverhead(t *testing.T) {
	const payload = 1 << 20
	row := makeTestLog("charge-exact")
	row.InputHistory = bigText(payload)
	got := chargeOf(&writeQueueEntry{log: row})
	if got < 2*payload || got > 2*payload+(64<<10) {
		t.Fatalf("charge for a %d-byte serialized payload = %d, want between %d and %d", payload, got, 2*payload, 2*payload+(64<<10))
	}
}

// retainedHeap returns the live heap after two collections.
func retainedHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// TestWriteQueueEntryChargeCoversRetainedHeap builds rows of many small values,
// whose struct headers, pointers and slice backing arrays outweigh their text,
// and checks that the heap they retain while queued stays within 1.5 times
// their charge.
func TestWriteQueueEntryChargeCoversRetainedHeap(t *testing.T) {
	shapes := []struct {
		name string
		rows int
		make func(i int) *logstore.Log
	}{
		{"row without payload", 2000, func(i int) *logstore.Log { return makeTestLog(fmt.Sprint(i)) }},
		{"200 chat messages of 20 bytes", 200, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			for j := 0; j < 200; j++ {
				s := fmt.Sprintf("message %012d", i*1000+j)
				l.InputHistoryParsed = append(l.InputHistoryParsed, schemas.ChatMessage{Role: "user", Content: &schemas.ChatMessageContent{ContentStr: &s}})
			}
			return l
		}},
		{"200 responses function calls", 200, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			for j := 0; j < 200; j++ {
				s, n, a := fmt.Sprintf("call_%012d", i*1000+j), "f", "{}"
				typ := schemas.ResponsesMessageType("function_call")
				l.ResponsesInputHistoryParsed = append(l.ResponsesInputHistoryParsed, schemas.ResponsesMessage{Type: &typ, ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: &s, Name: &n, Arguments: &a}})
			}
			return l
		}},
		{"10000 empty responses items", 20, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			l.ResponsesInputHistoryParsed = make([]schemas.ResponsesMessage, 10000)
			return l
		}},
		{"empty slice with large capacity", 20, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			l.InputHistoryParsed = make([]schemas.ChatMessage, 0, 10000)
			return l
		}},
		{"20 chat messages of 4 KiB", 100, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			for j := 0; j < 20; j++ {
				s := fmt.Sprint(i, j) + bigText(4<<10)
				l.InputHistoryParsed = append(l.InputHistoryParsed, schemas.ChatMessage{Role: "user", Content: &schemas.ChatMessageContent{ContentStr: &s}})
			}
			return l
		}},
		{"map parameters", 200, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			m := make(map[string]any, 200)
			for j := 0; j < 200; j++ {
				m[fmt.Sprintf("k%d-%d", i, j)] = float64(j)
			}
			l.ParamsParsed = m
			return l
		}},
		{"decoded metadata of 50000 small objects", 4, func(i int) *logstore.Log {
			return rowWithDecodedParams(t, i, `{"metadata":{"type":"x","v":`+jsonList(`{"a":1}`, 50000)+`}}`)
		}},
		{"decoded metadata of 100000 empty objects", 4, func(i int) *logstore.Log {
			return rowWithDecodedParams(t, i, `{"metadata":{"type":"x","v":`+jsonList(`{}`, 100000)+`}}`)
		}},
		{"decoded metadata of 1000 small objects", 40, func(i int) *logstore.Log {
			return rowWithDecodedParams(t, i, `{"metadata":{"v":`+jsonList(`{"a":1}`, 1000)+`}}`)
		}},
		{"decoded 60 tools of 6 properties", 40, func(i int) *logstore.Log {
			return rowWithDecodedParams(t, i, `{"tools":`+jsonTools(60, 6)+`}`)
		}},
		{"128 KiB parameter past the first budget", 40, func(i int) *logstore.Log {
			l := rowWithDecodedParams(t, i, `{"metadata":{"v":`+jsonList(`"m"`, 5000)+`}}`)
			l.ParamsParsed.(*schemas.ChatParameters).User = schemas.Ptr(fmt.Sprint(i) + bigText(128<<10))
			return l
		}},
		{"compact container of 10000 numbers", 40, func(i int) *logstore.Log {
			l := makeTestLog(fmt.Sprint(i))
			values := make([]any, 10000)
			for j := range values {
				values[j] = float64(i*100000 + j + 1000)
			}
			l.MetadataParsed = map[string]any{"v": values}
			return l
		}},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			before := retainedHeap()
			rows := make([]*writeQueueEntry, shape.rows)
			for i := range rows {
				rows[i] = &writeQueueEntry{log: shape.make(i)}
			}
			heap := int64(retainedHeap()) - int64(before)
			charge := 0
			for _, e := range rows {
				charge += chargeOf(e)
			}
			runtime.KeepAlive(rows)
			t.Logf("heap/row=%d charge/row=%d heap/charge=%.2f", heap/int64(shape.rows), charge/shape.rows, float64(heap)/float64(charge))
			if float64(heap) > 1.5*float64(charge) {
				t.Fatalf("rows retain %d bytes of heap, charged %d: more than 1.5 times the charge", heap, charge)
			}
		})
	}
}

// jsonList returns a JSON array of n copies of item.
func jsonList(item string, n int) string {
	return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
}

// jsonTools returns a JSON array of n function tools of props string
// properties each, as a client sends them.
func jsonTools(n, props int) string {
	ps := make([]string, props)
	for i := range ps {
		ps[i] = fmt.Sprintf(`"param_%d":{"type":"string","description":"The value number %d of this tool call, as text"}`, i, i)
	}
	ts := make([]string, n)
	for i := range ts {
		ts[i] = fmt.Sprintf(`{"type":"function","function":{"name":"tool_%d","description":"Runs the tool number %d and returns what it found as text.","parameters":{"type":"object","properties":{%s},"required":["param_0"]}}}`, i, i, strings.Join(ps, ","))
	}
	return "[" + strings.Join(ts, ",") + "]"
}

// rowWithDecodedParams returns a row whose ParamsParsed is body decoded into
// chat parameters with the decoder the HTTP handlers use, so its maps and
// boxed values have the layout a request gives them.
func rowWithDecodedParams(t *testing.T, i int, body string) *logstore.Log {
	t.Helper()
	params := &schemas.ChatParameters{}
	if err := sonic.Unmarshal([]byte(body), params); err != nil {
		t.Fatalf("decode parameters: %v", err)
	}
	l := makeTestLog(fmt.Sprint(i))
	l.ParamsParsed = params
	return l
}

// fillPayload sets every string reachable from v (exported fields, slices of
// length one, maps with one key, allocated pointers, interfaces holding a map)
// to a fresh string of size bytes, up to depth levels, and returns the bytes it
// placed. Functions, channels and the deferred guardrail result are skipped.
func fillPayload(v reflect.Value, size, depth int) int {
	if depth == 0 || !v.CanSet() {
		return 0
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(bigText(size))
		return size
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes(make([]byte, size))
			return size
		}
		s := reflect.MakeSlice(v.Type(), 1, 1)
		placed := fillPayload(s.Index(0), size, depth-1)
		if placed > 0 {
			v.Set(s)
		}
		return placed
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return 0
		}
		m := reflect.MakeMap(v.Type())
		elem := reflect.New(v.Type().Elem()).Elem()
		placed := fillPayload(elem, size, depth-1)
		if elem.Kind() == reflect.Interface || placed > 0 {
			if placed == 0 {
				elem.Set(reflect.ValueOf(bigText(size)))
				placed = size
			}
			m.SetMapIndex(reflect.ValueOf("k"), elem)
			v.Set(m)
		}
		return placed
	case reflect.Interface:
		if v.NumMethod() != 0 {
			return 0
		}
		v.Set(reflect.ValueOf(map[string]any{"k": bigText(size)}))
		return size
	case reflect.Pointer:
		if v.Type() == reflect.TypeOf((*schemas.DeferredGuardrailResult)(nil)) {
			return 0
		}
		p := reflect.New(v.Type().Elem())
		placed := fillPayload(p.Elem(), size, depth-1)
		if placed > 0 {
			v.Set(p)
		}
		return placed
	case reflect.Struct:
		placed := 0
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				placed += fillPayload(v.Field(i), size, depth-1)
			}
		}
		return placed
	}
	return 0
}

// requireEveryPayloadFieldCharged fills each exported field of a zero row of
// type T, one field at a time, and fails for every field whose bytes the charge
// does not cover twice.
func requireEveryPayloadFieldCharged[T any](t *testing.T, wrap func(*T) *writeQueueEntry) {
	t.Helper()
	const size = 2048
	var zero T
	base := chargeOf(wrap(&zero))
	typ := reflect.TypeOf(zero)
	var uncovered []string
	for i := 0; i < typ.NumField(); i++ {
		if !typ.Field(i).IsExported() {
			continue
		}
		var row T
		placed := fillPayload(reflect.ValueOf(&row).Elem().Field(i), size, 4)
		if placed == 0 {
			continue
		}
		if delta := chargeOf(wrap(&row)) - base; delta < 2*placed {
			uncovered = append(uncovered, fmt.Sprintf("%s (placed %d, charged %d)", typ.Field(i).Name, placed, delta))
		}
	}
	if len(uncovered) > 0 {
		t.Fatalf("%s fields whose payload the charge does not cover twice:\n  %s", typ.Name(), strings.Join(uncovered, "\n  "))
	}
}

// TestWriteQueueEntryChargeCoversEveryPayloadField fails when a payload field
// of Log or MCPToolLog is not charged, so a field added to either row type
// must be added to the charge in the same change.
func TestWriteQueueEntryChargeCoversEveryPayloadField(t *testing.T) {
	t.Run("Log", func(t *testing.T) {
		requireEveryPayloadFieldCharged(t, func(l *logstore.Log) *writeQueueEntry { return &writeQueueEntry{log: l} })
	})
	t.Run("MCPToolLog", func(t *testing.T) {
		requireEveryPayloadFieldCharged(t, func(l *logstore.MCPToolLog) *writeQueueEntry { return &writeQueueEntry{mcpLog: l} })
	})
}

// benchUnplannedStruct is a struct type the charge walk has no plan for.
type benchUnplannedStruct struct {
	Name     string
	Enum     []string
	Required bool
}

// BenchmarkWriteQueueEntryCharge measures the charge walk per entry kind and
// payload shape. Every shape must report 0 allocs/op: a dynamic value of
// 1,000 properties, and one just under the walk's ceiling of
// chargeDynamicNodes nodes, the most the walk visits in one value. Not gated.
func BenchmarkWriteQueueEntryCharge(b *testing.B) {
	text := bigText(16 << 10)
	llm := makeTestLog("bench-llm")
	for i := 0; i < 20; i++ {
		llm.InputHistoryParsed = append(llm.InputHistoryParsed, schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}})
	}
	llm.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
	mcp := &logstore.MCPToolLog{ID: "bench-mcp", Arguments: text, Result: text}
	dynamic := makeTestLog("bench-dynamic")
	properties := make(map[string]any, 1000)
	for i := 0; i < 1000; i++ {
		properties[fmt.Sprintf("f%d", i)] = map[string]any{"type": "string", "enum": []any{"a", "b", "c"}}
	}
	var rf any = map[string]any{"schema": map[string]any{"properties": properties}}
	dynamic.ParamsParsed = &schemas.ChatParameters{ResponseFormat: &rf}
	ceiling := makeTestLog("bench-ceiling")
	values := make([]any, (chargeDynamicNodes-8)/2) // two nodes each: the interface and its string
	for i := range values {
		values[i] = "v"
	}
	ceiling.MetadataParsed = map[string]any{"v": values}
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: ceiling}); !sizable {
		b.Fatal("the value at the ceiling must be sizable")
	}
	// A struct type with no charge plan, reached through an interface: every
	// element looks its type up (paramsPlanFor misses) and is walked field by
	// field.
	unplanned := makeTestLog("bench-unplanned")
	structs := make([]any, 1000)
	for i := range structs {
		structs[i] = &benchUnplannedStruct{Name: fmt.Sprintf("f%d", i), Enum: []string{"a", "b", "c"}, Required: i%2 == 0}
	}
	unplanned.MetadataParsed = map[string]any{"v": structs}
	for name, entry := range map[string]*writeQueueEntry{
		"typed LLM":                      {log: llm},
		"typed MCP":                      {mcpLog: mcp},
		"dynamic 1000 props":             {log: dynamic},
		"dynamic at ceiling":             {log: ceiling},
		"dynamic 1000 unplanned structs": {log: unplanned},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = chargeOf(entry)
			}
		})
	}
}

// BenchmarkEnqueueLogEntry measures the enqueue step an untraced row takes on
// the request goroutine: the closed check, the charge and the send, for a
// typical row (4 messages of 4 KiB plus a 4 KiB answer) and a large one (20
// messages of 16 KiB). The entry is taken off the queue and settled in the
// same loop, so the charged bytes return to zero and the byte limit never
// refuses a later iteration.
func BenchmarkEnqueueLogEntry(b *testing.B) {
	for name, shape := range map[string]struct{ messages, size int }{
		"typical 4x4KiB": {4, 4 << 10},
		"large 20x16KiB": {20, 16 << 10},
	} {
		b.Run(name, func(b *testing.B) {
			text := bigText(shape.size)
			row := makeTestLog("bench-enqueue")
			for i := 0; i < shape.messages; i++ {
				row.InputHistoryParsed = append(row.InputHistoryParsed, schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}})
			}
			row.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
			temperature := 0.2
			row.ParamsParsed = &schemas.ChatParameters{Temperature: &temperature}
			p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writerConfig: (&logstore.WriterConfig{}).WithDefaults(), writeQueue: make(chan *writeQueueEntry, 1)}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				p.enqueueLogEntry(row, nil)
				p.settle(queuedEntry(b, p))
			}
		})
		// A row whose parameters hold a value the walk cannot size: the
		// value is put back before every offer, so each one takes the strip
		// path (a walk per top-level field and a second charge).
		b.Run(name+" unsizable params", func(b *testing.B) {
			text := bigText(shape.size)
			row := makeTestLog("bench-enqueue-strip")
			for i := 0; i < shape.messages; i++ {
				row.InputHistoryParsed = append(row.InputHistoryParsed, schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}})
			}
			row.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
			params := map[string]any{"temperature": 0.2, "callback": func() {}}
			p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writerConfig: (&logstore.WriterConfig{}).WithDefaults(), writeQueue: make(chan *writeQueueEntry, 1)}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				row.ParamsParsed = params
				p.enqueueLogEntry(row, nil)
				p.settle(queuedEntry(b, p))
			}
		})
		// A queue at its count cap refuses every row: the refusal must not
		// pay for the charge walk.
		b.Run(name+" full queue", func(b *testing.B) {
			text := bigText(shape.size)
			row := makeTestLog("bench-enqueue-full")
			for i := 0; i < shape.messages; i++ {
				row.InputHistoryParsed = append(row.InputHistoryParsed, schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}})
			}
			p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writerConfig: (&logstore.WriterConfig{}).WithDefaults(), writeQueue: make(chan *writeQueueEntry, 1)}
			p.writeQueue <- &writeQueueEntry{log: makeTestLog("queued")}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				p.enqueueLogEntry(row, nil)
			}
		})
	}
}

// writeQueueProducer is one send site of the write queue, for the producer
// regression tests: send pushes one entry, counts says whether a refusal is
// counted as a drop (the tryEnqueue variants report instead), and reports says
// whether send returns whether it queued.
type writeQueueProducer struct {
	name    string
	send    func(p *LoggerPlugin) (queued, reported bool)
	counts  bool
	closing bool // still sends after closed: a row accepted before shutdown
}

// writeQueueProducers lists every send site of the write queue.
func writeQueueProducers() []writeQueueProducer {
	return []writeQueueProducer{
		{name: "log", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueLogEntry(makeTestLog("producer-log"), nil)
			return false, false
		}},
		{name: "log via tryEnqueue", send: func(p *LoggerPlugin) (bool, bool) {
			return p.tryEnqueueLogEntry(makeTestLog("producer-try"), nil), true
		}},
		{name: "log update", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueLogUpdate(&logstore.Log{ID: "producer-update"}, nil)
			return false, false
		}},
		{name: "MCP tool log", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: "producer-mcp"}, nil)
			return false, false
		}},
		{name: "agent log", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueAgentLogEntry(makeTestAgentLog("producer-agent"))
			return false, false
		}},
		{name: "relay log", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueEndpointLogEntry(&logstore.RelayLog{ID: "producer-relay"})
			return false, false
		}},
		{name: "relay log via tryEnqueue", send: func(p *LoggerPlugin) (bool, bool) {
			return p.tryEnqueueEndpointLogEntry(&logstore.RelayLog{ID: "producer-relay-try"}), true
		}},
		{name: "relay update", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueEndpointLogUpdate(&relayLogUpdate{id: "producer-relay-update"})
			return false, false
		}},
		{name: "realtime transcript", counts: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.enqueueRealtimeInputUpdate(&realtimeInputUpdate{connectionID: "producer-realtime"})
			return false, false
		}},
		{name: "held row release", counts: true, closing: true, send: func(p *LoggerPlugin) (bool, bool) {
			p.writeHeldRow(heldRow(p, makeTestLog("producer-held")))
			return false, false
		}},
	}
}

// TestWriteQueueProducersDropNewestAtTheCountCap pins admission at every send
// site: a full queue keeps the entry already queued and refuses
// the new one; the counting producers count it once (also as a maintenance
// drop while the writer is paused), and the tryEnqueue variants report it and
// count nothing, so a caller that retries does not inflate the total.
func TestWriteQueueProducersDropNewestAtTheCountCap(t *testing.T) {
	for _, producer := range writeQueueProducers() {
		for _, paused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paused=%v", producer.name, paused), func(t *testing.T) {
				plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
				oldest := &writeQueueEntry{log: makeTestLog("oldest")}
				plugin.writeQueue <- oldest
				plugin.writerPaused.Store(paused)

				queued, reported := producer.send(plugin)

				if reported && queued {
					t.Fatal("a full queue reported the entry as queued")
				}
				if len(plugin.writeQueue) != 1 || <-plugin.writeQueue != oldest {
					t.Fatal("a full queue must keep the entry already queued and refuse the new one")
				}
				wantDropped, wantMaintenance := int64(0), int64(0)
				if producer.counts {
					wantDropped = 1
					if paused {
						wantMaintenance = 1
					}
				}
				if got := plugin.droppedRequests.Load(); got != wantDropped {
					t.Fatalf("droppedRequests = %d, want %d", got, wantDropped)
				}
				if got := plugin.droppedDuringMaintenance.Load(); got != wantMaintenance {
					t.Fatalf("droppedDuringMaintenance = %d, want %d", got, wantMaintenance)
				}
			})
		}
	}
}

// TestWriteQueueProducersStoreACharge: every send site, the release of a held
// row included, queues its entry with the charge of what it holds, so
// batching reuses that charge instead of walking the entry again. The stored
// charge must equal a fresh charge of the same content.
func TestWriteQueueProducersStoreACharge(t *testing.T) {
	for _, producer := range writeQueueProducers() {
		t.Run(producer.name, func(t *testing.T) {
			plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
			producer.send(plugin)
			if len(plugin.writeQueue) != 1 {
				t.Fatal("the producer queued nothing")
			}
			entry := <-plugin.writeQueue
			fresh := &writeQueueEntry{
				realtimeInput: entry.realtimeInput, log: entry.log, logUpdate: entry.logUpdate, mcpLog: entry.mcpLog,
				agentLog: entry.agentLog, endpointLog: entry.endpointLog, endpointLogUpdate: entry.endpointLogUpdate,
			}
			if want, _ := chargeWriteQueueEntry(fresh); entry.charge <= 0 || entry.charge != want {
				t.Fatalf("queued with charge %d, want %d, the charge of what the entry holds", entry.charge, want)
			}
		})
	}
}

// TestAdmissionAtAFullQueueSkipsTheCharge: a new entry offered to a queue at
// its entry count cap is refused before it is charged, so producers refused
// under overload do not walk their rows.
func TestAdmissionAtAFullQueueSkipsTheCharge(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
	plugin.writeQueue <- &writeQueueEntry{log: makeTestLog("queued")}
	row := makeTestLog("refused-at-the-cap")
	row.InputHistory = bigText(64 << 10)
	entry := &writeQueueEntry{log: row}
	if outcome := plugin.admit(entry, admitNew); outcome != admitFull {
		t.Fatalf("outcome %v, want admitFull", outcome)
	}
	if entry.charge != 0 || plugin.chargedBytes.Load() != 0 {
		t.Fatalf("charge %d, charged bytes %d: a refusal at the count cap must not charge the entry", entry.charge, plugin.chargedBytes.Load())
	}
}

// TestWriteQueueProducersAfterClosed pins shutdown admission: once closed is
// set every producer refuses without counting, except the release of a row
// held before shutdown, which is still queued.
func TestWriteQueueProducersAfterClosed(t *testing.T) {
	for _, producer := range writeQueueProducers() {
		t.Run(producer.name, func(t *testing.T) {
			plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
			plugin.closed.Store(true)
			queued, reported := producer.send(plugin)
			if producer.closing {
				if len(plugin.writeQueue) != 1 {
					t.Fatal("a row held before shutdown must still be queued after closed")
				}
				return
			}
			if reported && queued {
				t.Fatal("a closed writer reported the entry as queued")
			}
			if len(plugin.writeQueue) != 0 {
				t.Fatal("a closed writer queued a new entry")
			}
			if got := plugin.droppedRequests.Load(); got != 0 {
				t.Fatalf("a refusal after closed is not counted, got %d", got)
			}
		})
	}
}

// TestWriteQueueProducersKeepFIFOOrder: accepted entries leave the queue in
// the order they were sent.
func TestWriteQueueProducersKeepFIFOOrder(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 8)}
	for i := 0; i < 8; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("fifo-%d", i)), nil)
	}
	for i := 0; i < 8; i++ {
		if got := (<-plugin.writeQueue).log.ID; got != fmt.Sprintf("fifo-%d", i) {
			t.Fatalf("entry %d left the queue as %s", i, got)
		}
	}
}

// TestSafeguardHeldRowWrittenAfterClosed: a row held for gateway safeguard
// verdicts is queued when its verdicts land after Cleanup set closed, since it
// was accepted before shutdown.
func TestSafeguardHeldRowWrittenAfterClosed(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
	var deliver func(map[string]string)
	row := makeTestLog("safeguard-held")
	row.SafeguardsParsed = &logstore.LogSafeguards{Requested: true, Await: func(cb func(map[string]string)) { deliver = cb }}
	plugin.enqueueLogEntry(row, nil)
	if len(plugin.writeQueue) != 0 || deliver == nil {
		t.Fatal("a row awaiting verdicts must be held, not queued")
	}
	plugin.closed.Store(true)
	deliver(map[string]string{"tool-1": "not_flagged"})
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("the held row must be queued after closed, got %d entries", len(plugin.writeQueue))
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("nothing is dropped, got %d", got)
	}
}

// TestAdmittedEntriesSettleOnce: with no byte limit set, every admitted entry
// still owns its charge until it ends: a write settles it, a recovered panic
// settles and counts only the entries still owned, and sealing sweeps and
// counts what is left in the channel and the parked-row map, then refuses
// every later offer.
func TestAdmittedEntriesSettleOnce(t *testing.T) {
	newPlugin := func(store logstore.LogStore) *LoggerPlugin {
		return &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writerConfig: (&logstore.WriterConfig{}).WithDefaults(), writeQueue: make(chan *writeQueueEntry, 16)}
	}
	take := func(p *LoggerPlugin) []*writeQueueEntry {
		var batch []*writeQueueEntry
		for len(p.writeQueue) > 0 {
			batch = append(batch, <-p.writeQueue)
		}
		return batch
	}
	t.Run("written", func(t *testing.T) {
		p := newPlugin(newTestStore(t))
		for i := 0; i < 3; i++ {
			p.enqueueLogEntry(makeTestLog(fmt.Sprintf("settle-written-%d", i)), nil)
		}
		p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: "settle-written-mcp", Result: "r"}, nil)
		if p.chargedBytes.Load() <= 0 {
			t.Fatal("admitted entries must own their charge")
		}
		batch := take(p)
		p.safeProcessBatch(context.Background(), batch)
		if got := p.chargedBytes.Load(); got != 0 {
			t.Fatalf("charged bytes after write = %d, want 0", got)
		}
		p.dropEntries(batch)
		if got := p.droppedRequests.Load(); got != 0 || p.chargedBytes.Load() != 0 {
			t.Fatalf("settled entries were counted (%d) or released again (%d)", got, p.chargedBytes.Load())
		}
	})
	t.Run("panic counts only owned entries", func(t *testing.T) {
		p := newPlugin(&panickingMCPInsertStore{LogStore: newTestStore(t)})
		p.enqueueLogEntry(makeTestLog("settle-panic-llm"), nil)
		p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: "settle-panic-mcp"}, nil)
		batch := take(p)
		p.settle(batch[0]) // an entry an earlier path already settled
		p.safeProcessBatch(context.Background(), batch)
		if got := p.droppedRequests.Load(); got != 1 {
			t.Fatalf("dropped_requests = %d, want only the entry still owned", got)
		}
		if got := p.chargedBytes.Load(); got != 0 {
			t.Fatalf("charged bytes after the panic = %d, want 0", got)
		}
	})
	t.Run("rows written before a panic are settled and announced", func(t *testing.T) {
		p := newPlugin(&panickingMCPInsertStore{LogStore: newTestStore(t)})
		var announced atomic.Int32
		for i := 0; i < 3; i++ {
			p.enqueueLogEntry(makeTestLog(fmt.Sprintf("settle-before-panic-%d", i)), func(*logstore.Log) { announced.Add(1) })
		}
		p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: "settle-before-panic-mcp", Result: "r"}, nil)
		p.safeProcessBatch(context.Background(), take(p))
		waitFor(t, "callbacks of the rows written before the panic", func() bool { return announced.Load() == 3 })
		if got := p.droppedRequests.Load(); got != 1 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped %d, charged %d; want only the MCP row lost and nothing charged", got, p.chargedBytes.Load())
		}
	})
	t.Run("seal sweeps and refuses", func(t *testing.T) {
		p := newPlugin(newTestStore(t))
		p.enqueueLogEntry(makeTestLog("settle-late-queued"), nil)
		p.heldGuardrailRows.Store("settle-late-held", heldRow(p, makeTestLog("settle-late-held")))
		p.closed.Store(true)
		p.sealAndSweep()
		if got := p.droppedRequests.Load(); got != 2 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped %d, charged %d; want the 2 late entries dropped and nothing charged", got, p.chargedBytes.Load())
		}
		p.writeHeldRow(heldRow(p, makeTestLog("settle-after-seal")))
		if len(p.writeQueue) != 0 || p.chargedBytes.Load() != 0 {
			t.Fatalf("a held row after sealing must be refused and settled, queued %d charged %d", len(p.writeQueue), p.chargedBytes.Load())
		}
	})
}

// TestSealWaitsForAPublicationInFlight: an offer that passed its sealed check
// before Cleanup set it is waited for before the final sweep, so the row it
// sends is swept, settled and counted instead of being left in the channel
// with its charge held. The offer is held between its check and its send by
// counting it in admitting by hand, as publish does.
func TestSealWaitsForAPublicationInFlight(t *testing.T) {
	p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 4)}
	entry := &writeQueueEntry{log: makeTestLog("seal-in-flight"), charge: 100}
	p.reserve(100)
	p.admitting.Add(1) // past the sealed check, not yet sent
	p.closed.Store(true)
	swept := make(chan struct{})
	go func() { defer close(swept); p.sealAndSweep() }()
	select {
	case <-swept:
		t.Fatal("the sweep ran before the publication in flight ended")
	case <-time.After(50 * time.Millisecond):
	}
	if p.send(entry) != admitQueued {
		t.Fatal("the send must succeed")
	}
	p.admitting.Add(-1)
	select {
	case <-swept:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not end after the publication in flight did")
	}
	if len(p.writeQueue) != 0 || p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 1 {
		t.Fatalf("queued %d, charged %d, dropped %d; want the late row swept and counted once", len(p.writeQueue), p.chargedBytes.Load(), p.droppedRequests.Load())
	}
	if p.publish(&writeQueueEntry{log: makeTestLog("seal-after")}) != admitClosed {
		t.Fatal("an offer after the seal must be refused")
	}
	if got := p.admitting.Load(); got != 0 {
		t.Fatalf("admitting = %d after a refused offer, want 0", got)
	}
}

// TestPublishRacingTheSealLosesNoRow: offers made through the real publish
// while Cleanup seals and sweeps either are refused (and release their
// charge) or are swept, settled and counted; none is left in the channel with
// its charge held. Many rounds race the offers against the seal.
func TestPublishRacingTheSealLosesNoRow(t *testing.T) {
	const rounds, producers = 5000, 4
	for round := 0; round < rounds; round++ {
		p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, producers)}
		var wg sync.WaitGroup
		var queued atomic.Int64
		start := make(chan struct{})
		for i := 0; i < producers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				entry := &writeQueueEntry{log: makeTestLog("publish-race"), charge: 10}
				p.reserve(10)
				<-start
				if p.publish(entry) == admitQueued {
					queued.Add(1)
				} else {
					p.release(10)
				}
			}()
		}
		close(start)
		p.closed.Store(true)
		p.sealAndSweep()
		wg.Wait()
		if left := len(p.writeQueue); left != 0 {
			t.Fatalf("round %d: %d rows left in the channel after the sweep", round, left)
		}
		if got := p.chargedBytes.Load(); got != 0 {
			t.Fatalf("round %d: %d charged bytes held after the sweep", round, got)
		}
		if got := p.droppedRequests.Load(); got != queued.Load() {
			t.Fatalf("round %d: dropped %d, want the %d rows queued before the sweep", round, got, queued.Load())
		}
	}
}

// TestRowParkedAfterTheFinalSweepIsSettled: a row parked after Cleanup's final
// sweep (a producer past the closed check, or a safeguard verdict re-parking
// the row it claimed for its guardrail result) is settled and counted as
// dropped at once, so its charge is not left held.
func TestRowParkedAfterTheFinalSweepIsSettled(t *testing.T) {
	t.Run("initial park", func(t *testing.T) {
		p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 4)}
		p.closed.Store(true)
		p.sealAndSweep()
		row, _ := p.parkRow(makeTestLog("park-after-sweep"), nil)
		p.holdForDeferredGuardrail(schemas.NewDeferredGuardrailResult(), row)
		if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 1 {
			t.Fatalf("charged %d, dropped %d; want the late park settled and counted once", p.chargedBytes.Load(), p.droppedRequests.Load())
		}
		held := 0
		p.heldGuardrailRows.Range(func(any, any) bool { held++; return true })
		if held != 0 {
			t.Fatalf("%d rows still parked", held)
		}
	})
	t.Run("second registration", func(t *testing.T) {
		p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 4)}
		var deliver func(map[string]string)
		row := makeTestLog("repark-after-sweep")
		row.SafeguardsParsed = &logstore.LogSafeguards{Requested: true, Await: func(cb func(map[string]string)) { deliver = cb }}
		row.DeferredGuardrail = schemas.NewDeferredGuardrailResult()
		p.enqueueLogEntry(row, nil)
		// The verdict's callback claims the row and re-parks it for the
		// guardrail result after the final sweep ran.
		p.closed.Store(true)
		p.sealed.Store(true)
		deliver(nil)
		if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 1 {
			t.Fatalf("charged %d, dropped %d; want the re-parked row settled and counted once", p.chargedBytes.Load(), p.droppedRequests.Load())
		}
	})
}

// heldRow parks row as a guardrail or safeguard hold would, without a callback.
func heldRow(p *LoggerPlugin, row *logstore.Log) *writeQueueEntry {
	entry, _ := p.parkRow(row, nil)
	return entry
}

// TestRequeueRefusedAfterTheBatchEndedKeepsTheEntry: a correction the full
// queue refuses once its batch's context has ended stays owned by the caller
// for the drain, neither settled nor counted; while the batch is live the
// refusal drops it as before.
func TestRequeueRefusedAfterTheBatchEndedKeepsTheEntry(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch ended %v", ended), func(t *testing.T) {
			p := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 1)}
			p.writeQueue <- &writeQueueEntry{log: makeTestLog("requeue-filler")}
			entry := &writeQueueEntry{realtimeInput: &realtimeInputUpdate{connectionID: "requeue-refused"}, charge: 100}
			p.reserve(100)
			ctx, cancel := context.WithCancel(context.Background())
			if ended {
				cancel()
			}
			defer cancel()
			queued, owned := p.requeue(ctx, entry)
			if queued {
				t.Fatal("a full queue must refuse the entry")
			}
			if owned != ended || entry.settled.Load() == ended {
				t.Fatalf("owned %v, settled %v; want the entry kept only when the batch ended", owned, entry.settled.Load())
			}
			if want := map[bool]int64{false: 1, true: 0}[ended]; p.droppedRequests.Load() != want {
				t.Fatalf("dropped_requests = %d, want %d", p.droppedRequests.Load(), want)
			}
		})
	}
}

// correctionLookupStore runs lookup for every correction lookup and counts them.
type correctionLookupStore struct {
	logstore.LogStore
	lookups atomic.Int32
	lookup  func(ctx context.Context) error
}

// SearchLogs counts the lookup and returns lookup's error.
func (s *correctionLookupStore) SearchLogs(ctx context.Context, _ logstore.SearchFilters, _ logstore.PaginationOptions) (*logstore.SearchResult, error) {
	s.lookups.Add(1)
	return nil, s.lookup(ctx)
}

// testCorrection returns a correction entry with attempts already made.
func testCorrection(id string, attempts int) *writeQueueEntry {
	return &writeQueueEntry{realtimeInput: &realtimeInputUpdate{sessionStartedAt: time.Now().Add(-time.Minute), connectionID: id, itemID: "item-1", transcript: "words", attempts: attempts}}
}

// TestCorrectionStatementTimeoutCapsTheBatch: a correction lookup the server
// cancels for its statement_timeout counts as a call that ran out its cap, so
// the batch's other corrections go back to the queue without a call.
func TestCorrectionStatementTimeoutCapsTheBatch(t *testing.T) {
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
		return fmt.Errorf("search: %w", sqlStateErr("57014"))
	}}
	p := limitedPlugin(t, store, 256<<20, 8)
	first, second, third := testCorrection("rt-timeout-1", 0), testCorrection("rt-timeout-2", 0), testCorrection("rt-timeout-3", 0)
	p.processBatch(context.Background(), []*writeQueueEntry{first, second, third})
	if got := store.lookups.Load(); got != 1 {
		t.Fatalf("%d lookups, want 1: after a statement timeout the other corrections are sent back without a call", got)
	}
	if got := len(p.writeQueue); got != 3 {
		t.Fatalf("%d corrections requeued, want all 3: the timed-out one is retried, the 2 not attempted go back", got)
	}
	// The one that made the call spent an attempt; the two sent back without
	// a call keep theirs.
	for _, want := range []struct {
		entry    *writeQueueEntry
		attempts int
	}{{first, 1}, {second, 0}, {third, 0}} {
		if got := <-p.writeQueue; got != want.entry || got.realtimeInput.attempts != want.attempts {
			t.Fatalf("requeued %s with %d attempts, want %s with %d", got.realtimeInput.connectionID, got.realtimeInput.attempts, want.entry.realtimeInput.connectionID, want.attempts)
		}
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatalf("dropped %d: a timed-out correction with attempts left is retried", p.droppedRequests.Load())
	}
}

// TestWriterSpacesTransientCorrectionRetries: in the writer a correction
// that failed transiently makes no further call before drainWriteBackoff,
// doubled per attempt, has passed; a batch before that sends it back without
// a call or an attempt spent, and ordinary writes go on meanwhile.
func TestWriterSpacesTransientCorrectionRetries(t *testing.T) {
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
		return fmt.Errorf("search: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}}
	p := limitedPlugin(t, store, 256<<20, 8)
	clock := &fakeWriterClock{now: time.Now()}
	p.clock = clock
	p.processBatch(context.Background(), []*writeQueueEntry{testCorrection("rt-spaced", 0)})
	batches := 0
	again := func(want int32, attempts int) {
		t.Helper()
		correction := queuedEntry(t, p) // fails at once if the correction was not sent back
		batches++
		p.processBatch(context.Background(), []*writeQueueEntry{correction, {log: makeTestLog(fmt.Sprintf("ordinary-%d", batches))}})
		if got := store.lookups.Load(); got != want || correction.realtimeInput.attempts != attempts {
			t.Fatalf("%d lookups with %d attempts, want %d with %d", got, correction.realtimeInput.attempts, want, attempts)
		}
	}
	again(1, 1) // within the backoff: sent back without a call
	clock.advance(drainWriteBackoff)
	again(2, 2)
	clock.advance(drainWriteBackoff) // the second step is twice as long
	again(2, 2)
	clock.advance(drainWriteBackoff)
	again(3, 3)
	if got := countLogs(t, store.LogStore); got != 4 {
		t.Fatalf("%d ordinary rows written, want all 4", got)
	}
}

// panickingLookupStore keeps the context of the correction lookup and panics.
type panickingLookupStore struct {
	logstore.LogStore
	ctx context.Context
}

// SearchLogs records ctx and panics.
func (s *panickingLookupStore) SearchLogs(ctx context.Context, _ logstore.SearchFilters, _ logstore.PaginationOptions) (*logstore.SearchResult, error) {
	s.ctx = ctx
	panic("store panicked")
}

// TestPanickingCorrectionCallCancelsItsContext: a correction call whose store
// panics still has its capped context cancelled.
func TestPanickingCorrectionCallCancelsItsContext(t *testing.T) {
	store := &panickingLookupStore{LogStore: newTestStore(t)}
	p := limitedPlugin(t, store, 256<<20, 4)
	p.safeProcessBatch(context.Background(), []*writeQueueEntry{testCorrection("rt-panic", 0)})
	if store.ctx == nil || store.ctx.Err() == nil {
		t.Fatal("the panicking call's context was left running")
	}
}

// TestDrainWaitsBeforeRetryingATransientCorrection: during the drain a
// correction that fails transiently waits drainWriteBackoff, doubled per
// attempt, before its next call, so a short outage does not spend every
// attempt at once.
func TestDrainWaitsBeforeRetryingATransientCorrection(t *testing.T) {
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
		return fmt.Errorf("search: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}}
	p := limitedPlugin(t, store, 256<<20, 8)
	clock := &fakeWriterClock{now: time.Now()}
	p.clock = clock
	p.recoveredBatch = []*writeQueueEntry{testCorrection("rt-transient", 0)}
	p.drainPending()
	if got := store.lookups.Load(); got != realtimeRequeueAttempts {
		t.Fatalf("%d lookups, want %d", got, realtimeRequeueAttempts)
	}
	want := []time.Duration{drainWriteBackoff, 2 * drainWriteBackoff}
	if !slices.Equal(clock.sleeps, want) {
		t.Fatalf("waits between attempts %v, want %v", clock.sleeps, want)
	}
	if p.droppedRequests.Load() != 1 {
		t.Fatalf("dropped %d, want 1 after the last attempt", p.droppedRequests.Load())
	}
}

// TestCorrectionDeadlineCapsTheBatchAndIsRetried: a correction lookup that
// runs out its cap is a capped call whatever error the driver returns for it,
// so the batch's other corrections go back without a call, and the one that
// made it is retried, not dropped.
func TestCorrectionDeadlineCapsTheBatchAndIsRetried(t *testing.T) {
	limit := correctionCallLimit
	correctionCallLimit = 20 * time.Millisecond
	t.Cleanup(func() { correctionCallLimit = limit })
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(ctx context.Context) error {
		<-ctx.Done() // the call runs out its cap
		return errors.New("read tcp 10.0.0.1:5432: connection reset by peer")
	}}
	p := limitedPlugin(t, store, 256<<20, 8)
	first, second, third := testCorrection("rt-deadline-1", 0), testCorrection("rt-deadline-2", 0), testCorrection("rt-deadline-3", 0)
	p.processBatch(context.Background(), []*writeQueueEntry{first, second, third})
	if got := store.lookups.Load(); got != 1 {
		t.Fatalf("%d lookups, want 1: after a capped call the other corrections are sent back without one", got)
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d, want the capped correction retried", got)
	}
	got := map[*writeQueueEntry]bool{}
	for len(p.writeQueue) > 0 {
		got[<-p.writeQueue] = true
	}
	if len(got) != 3 || !got[first] || !got[second] || !got[third] {
		t.Fatalf("requeued %d corrections, want all 3", len(got))
	}
	if first.realtimeInput.attempts != 1 || second.realtimeInput.attempts != 0 {
		t.Fatalf("attempts %d and %d, want 1 for the call made and 0 for one sent back", first.realtimeInput.attempts, second.realtimeInput.attempts)
	}
}

// TestInterruptedCorrectionCallCountsAsAnAttempt: a lookup that shutdown cuts
// short is an attempt. A correction with attempts left goes to the drain with
// that attempt counted; one whose interrupted call was its last is dropped
// and counted once, so no correction makes more than realtimeRequeueAttempts
// calls across the writer and the drain.
func TestInterruptedCorrectionCallCountsAsAnAttempt(t *testing.T) {
	for _, before := range []int{0, realtimeRequeueAttempts - 1} {
		t.Run(fmt.Sprintf("attempts before %d", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
				cancel() // shutdown ends the batch during the call
				return context.Canceled
			}}
			p := limitedPlugin(t, store, 256<<20, 8)
			logger := &warnRecordingLogger{}
			p.logger = logger
			entry := testCorrection("rt-interrupted", before)
			left := p.processBatch(ctx, []*writeQueueEntry{entry})
			warned := false
			for _, line := range logger.lines {
				warned = warned || strings.Contains(line, "rt-interrupted")
			}
			if got := entry.realtimeInput.attempts; got != before+1 {
				t.Fatalf("attempts = %d, want %d: the interrupted call counts", got, before+1)
			}
			last := before+1 >= realtimeRequeueAttempts
			if handed := len(left) == 1 && left[0] == entry; handed == last {
				t.Fatalf("handed to the drain %v, want %v", handed, !last)
			}
			if want := map[bool]int64{false: 0, true: 1}[last]; p.droppedRequests.Load() != want || entry.settled.Load() != last {
				t.Fatalf("dropped %d, settled %v; want %d, %v", p.droppedRequests.Load(), entry.settled.Load(), want, last)
			}
			if warned != last {
				t.Fatalf("warned %v, want a warning only when the interrupted call was the last attempt", warned)
			}
		})
	}
}

// reconcileCountingStore counts agent reconciliations; the first one cancels
// the batch's context and then succeeds.
type reconcileCountingStore struct {
	logstore.LogStore
	calls  atomic.Int32
	cancel func()
}

// ReconcileAgentCorrelation counts the call, cancels once and succeeds.
func (s *reconcileCountingStore) ReconcileAgentCorrelation(context.Context, []*logstore.AgentLog) error {
	s.calls.Add(1)
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	return nil
}

// TestCompletedReconciliationIsNotRunAgainByTheDrain: a reconciliation that
// completed is not handed to the drain even when shutdown ended the batch
// just as it returned, so it runs once across the handoff and the drain.
func TestCompletedReconciliationIsNotRunAgainByTheDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &reconcileCountingStore{LogStore: newTestStore(t), cancel: cancel}
	p := limitedPlugin(t, store, 256<<20, 4)
	left := p.processBatch(ctx, []*writeQueueEntry{{agentLog: makeTestAgentLog("reconciled-once")}})
	if len(left) != 0 {
		t.Fatalf("handed %d entries to the drain, want none: the reconciliation completed", len(left))
	}
	p.recoveredBatch = left
	p.drainPending()
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("%d reconciliations, want exactly one", got)
	}
}

// TestCorrectionCallCappedByItsOwnDeadline: a correction call whose capped
// context expired counts as capped whatever error the driver returned for it,
// a transport error included, and only while the batch is live.
func TestCorrectionCallCappedByItsOwnDeadline(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	driverErr := errors.New("read tcp 10.0.0.1:5432: connection reset by peer")
	if !correctionCallCapped(context.Background(), expired.Err(), driverErr) {
		t.Fatal("a call whose capped context expired must count as capped, whatever error the driver returned")
	}
	if correctionCallCapped(context.Background(), nil, driverErr) {
		t.Fatal("a driver error before the cap is not a capped call")
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if correctionCallCapped(ended, expired.Err(), driverErr) {
		t.Fatal("a call of a batch that ended is handed to the drain, not capped")
	}
	if !correctionCallCapped(context.Background(), nil, fmt.Errorf("search: %w", sqlStateErr("57014"))) {
		t.Fatal("a statement timeout caps the batch")
	}
}

// warnRecordingLogger records every warning.
type warnRecordingLogger struct {
	testLogger
	mu    sync.Mutex
	lines []string
}

// Warn records the formatted warning.
func (l *warnRecordingLogger) Warn(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// TestDrainDeadlineWarningSeparatesAbandonedReconciliations: when the drain's
// deadline passes, its warning counts the unwritten entries as lost writes and
// names the abandoned reconciliations of stored agent rows apart.
func TestDrainDeadlineWarningSeparatesAbandonedReconciliations(t *testing.T) {
	logger := &warnRecordingLogger{}
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	p.logger = logger
	p.recoveredBatch = []*writeQueueEntry{
		{agentLog: makeTestAgentLog("stored-agent"), reconcileOnly: true, charge: 100},
		{log: makeTestLog("unwritten-row"), charge: 200},
	}
	p.reserve(300)
	p.shutdownDeadline = time.Now().Add(-time.Second)
	p.drainPending()
	if got := p.chargedBytes.Load(); got != 0 {
		t.Fatalf("charged %d after the drain's deadline, want both entries released", got)
	}
	want := "dropped 1 unwritten log entries and abandoned the reconciliation of 1 stored agent rows"
	found := false
	for _, line := range logger.lines {
		found = found || strings.Contains(line, want)
	}
	if !found {
		t.Fatalf("warnings %q, want one saying %q", logger.lines, want)
	}
	if got := p.droppedRequests.Load(); got != 1 {
		t.Fatalf("dropped_requests = %d, want 1", got)
	}
}

// reconcileFailingStore fails any reconciliation that includes failID, as a
// store that stops at its first failed key would, and records the rows of
// every call that succeeded.
type reconcileFailingStore struct {
	logstore.LogStore
	failID     string
	reconciled []string
}

// ReconcileAgentCorrelation fails a call with failID and records the others.
func (s *reconcileFailingStore) ReconcileAgentCorrelation(_ context.Context, logs []*logstore.AgentLog) error {
	for _, l := range logs {
		if l.ID == s.failID {
			return errors.New("reconcile failed")
		}
	}
	for _, l := range logs {
		s.reconciled = append(s.reconciled, l.ID)
	}
	return nil
}

// TestReconcileOnlyRowsAreReconciledInTheirOwnCall: agent rows handed to the
// drain for their reconciliation only are reconciled in a call of their own,
// so a failure on the rows the drain inserts cannot skip them.
func TestReconcileOnlyRowsAreReconciledInTheirOwnCall(t *testing.T) {
	store := &reconcileFailingStore{LogStore: newTestStore(t), failID: "agent-inserted"}
	p := limitedPlugin(t, store, 256<<20, 4)
	stored := makeTestAgentLog("agent-stored")
	if _, err := store.LogStore.BatchCreateAgentLogsIfNotExists(context.Background(), []*logstore.AgentLog{stored}); err != nil {
		t.Fatal(err)
	}
	p.processBatch(context.Background(), []*writeQueueEntry{
		{agentLog: stored, reconcileOnly: true},
		{agentLog: makeTestAgentLog("agent-inserted")},
	})
	if got := strings.Join(store.reconciled, ","); got != "agent-stored" {
		t.Fatalf("reconciled %q, want the reconcile-only row reconciled despite the inserted row's failure", got)
	}
}

// reconcileUntilDeadlineStore blocks every reconciliation until its context
// ends, and counts the calls that started.
type reconcileUntilDeadlineStore struct {
	logstore.LogStore
	started atomic.Int32
}

// ReconcileAgentCorrelation waits for ctx to end and returns its error.
func (s *reconcileUntilDeadlineStore) ReconcileAgentCorrelation(ctx context.Context, _ []*logstore.AgentLog) error {
	s.started.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

// stalledCorrectionStore ends the batch on a correction lookup, as a lookup
// that stalls until shutdown does, and records the agent rows it reconciles.
type stalledCorrectionStore struct {
	logstore.LogStore
	reconciled []string
	cancel     context.CancelFunc
	lookups    int
}

// SearchLogs counts the lookup, cancels the batch and returns context.Canceled.
func (s *stalledCorrectionStore) SearchLogs(context.Context, logstore.SearchFilters, logstore.PaginationOptions) (*logstore.SearchResult, error) {
	s.lookups++
	s.cancel()
	return nil, context.Canceled
}

// ReconcileAgentCorrelation records the rows.
func (s *stalledCorrectionStore) ReconcileAgentCorrelation(_ context.Context, rows []*logstore.AgentLog) error {
	for _, row := range rows {
		s.reconciled = append(s.reconciled, row.ID)
	}
	return nil
}

// TestStoredAgentRowsAreReconciledBeforeCorrections: a batch's stored agent
// rows are reconciled before its transcript corrections run, so a correction
// lookup that stalls until the batch's deadline cannot cost them their
// reconciliation.
func TestStoredAgentRowsAreReconciledBeforeCorrections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &stalledCorrectionStore{LogStore: newTestStore(t), cancel: cancel}
	p := limitedPlugin(t, store, 256<<20, 4)
	stored := makeTestAgentLog("agent-before-correction")
	correction := testCorrection("rt-stalled", 0)
	left := p.processBatch(ctx, []*writeQueueEntry{correction, {agentLog: stored, reconcileOnly: true}})
	if got := strings.Join(store.reconciled, ","); got != "agent-before-correction" {
		t.Fatalf("reconciled %q, want the stored agent row reconciled before the stalled correction", got)
	}
	// The correction still ran after the reconciliation: one lookup, cut
	// short by the cancellation, and handed back with that attempt spent.
	if store.lookups != 1 || len(left) != 1 || left[0] != correction || correction.realtimeInput.attempts != 1 {
		t.Fatalf("%d lookups, handed back %d entries; want the correction looked up once and handed back with 1 attempt", store.lookups, len(left))
	}
}

// TestStoredAgentRowsAreReleasedBeforeCorrections: a batch's stored and
// reconciled agent rows release their charge before its transcript
// corrections run, so a correction call that stalls does not keep finished
// rows charged against the write queue.
func TestStoredAgentRowsAreReleasedBeforeCorrections(t *testing.T) {
	var p *LoggerPlugin
	chargedAtLookup := int64(-1)
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
		chargedAtLookup = p.chargedBytes.Load()
		return errors.New("lookup rejected by the store")
	}}
	p = limitedPlugin(t, store, 256<<20, 4)
	agent := &writeQueueEntry{agentLog: makeTestAgentLog("agent-released"), charge: 4096}
	p.reserve(4096)
	p.processBatch(context.Background(), []*writeQueueEntry{agent, testCorrection("rt-after-agent", 0)})
	if store.lookups.Load() != 1 {
		t.Fatalf("%d lookups, want the correction looked up once", store.lookups.Load())
	}
	if chargedAtLookup != 0 || !agent.settled.Load() {
		t.Fatalf("charged %d at the correction lookup (agent settled %v); want the stored agent row released first", chargedAtLookup, agent.settled.Load())
	}
}

// TestReleasedAgentRowsAreCollectableDuringCorrections: once a batch's
// stored agent rows are released, nothing in the writer keeps them while a
// correction lookup of the same batch is still running.
func TestReleasedAgentRowsAreCollectableDuringCorrections(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store := &correctionLookupStore{LogStore: newTestStore(t), lookup: func(context.Context) error {
		close(entered)
		<-release
		return errors.New("lookup rejected by the store")
	}}
	p := limitedPlugin(t, store, 256<<20, 4)
	row := makeTestAgentLog("agent-collectable")
	collected := make(chan struct{})
	runtime.SetFinalizer(row, func(*logstore.AgentLog) { close(collected) })
	batch := []*writeQueueEntry{{agentLog: row, charge: 4096}, testCorrection("rt-during-collect", 0)}
	p.reserve(4096)
	row = nil
	go func() {
		defer close(done)
		p.processBatch(context.Background(), batch)
	}()
	awaitEntered(t, entered, release, done)
	awaitCollected(t, "the released agent row", collected, release, done)
}

// TestDrainDeadlineDuringReconciliationReleasesTheRow: a reconciliation-only
// row whose reconciliation runs in the drain until the drain's deadline
// passes is released and not counted as a lost write, since the row is stored.
func TestDrainDeadlineDuringReconciliationReleasesTheRow(t *testing.T) {
	store := &reconcileUntilDeadlineStore{LogStore: newTestStore(t)}
	p := limitedPlugin(t, store, 256<<20, 4)
	p.recoveredBatch = []*writeQueueEntry{{agentLog: makeTestAgentLog("stored-reconcile"), reconcileOnly: true, charge: 100}}
	p.reserve(100)
	// The deadline leaves room for a paused test process to still enter the
	// reconciliation before it passes; the store then holds the call until it
	// does.
	p.shutdownDeadline = time.Now().Add(2 * time.Second)
	p.drainPending()
	if store.started.Load() != 1 {
		t.Fatalf("%d reconciliations started, want 1 before the deadline", store.started.Load())
	}
	if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("charged %d, dropped %d; want the row released and not counted as lost", p.chargedBytes.Load(), p.droppedRequests.Load())
	}
}

// panickingMCPInsertStore writes LLM rows and panics on any MCP insert.
type panickingMCPInsertStore struct{ logstore.LogStore }

// BatchCreateMCPToolLogsIfNotExists panics.
func (s *panickingMCPInsertStore) BatchCreateMCPToolLogsIfNotExists(context.Context, []*logstore.MCPToolLog) error {
	panic("store panicked")
}

// TestRealtimeTranscriptRequeuedUntilAttemptsRunOut: a transcript correction
// whose turn is not written yet goes back to the queue (the same entry, one
// more attempt) and is dropped and counted once after realtimeRequeueAttempts.
func TestRealtimeTranscriptRequeuedUntilAttemptsRunOut(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: newTestStore(t), writeQueue: make(chan *writeQueueEntry, 2)}
	update := &realtimeInputUpdate{sessionStartedAt: time.Now().Add(-time.Minute), connectionID: "rt-missing", itemID: "item-1", transcript: "hello"}
	entry := &writeQueueEntry{realtimeInput: update}
	for attempt := 1; attempt < realtimeRequeueAttempts; attempt++ {
		plugin.processBatch(context.Background(), []*writeQueueEntry{entry})
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("attempt %d: expected the correction requeued, got %d entries", attempt, len(plugin.writeQueue))
		}
		entry = <-plugin.writeQueue
		if entry.realtimeInput != update || update.attempts != attempt {
			t.Fatalf("attempt %d: requeued %+v with %d attempts", attempt, entry.realtimeInput, update.attempts)
		}
		if got := plugin.droppedRequests.Load(); got != 0 {
			t.Fatalf("a requeued correction is not a drop, got %d", got)
		}
	}
	plugin.processBatch(context.Background(), []*writeQueueEntry{entry})
	if len(plugin.writeQueue) != 0 {
		t.Fatal("the correction must not be requeued after its last attempt")
	}
	if got := plugin.droppedRequests.Load(); got != 1 {
		t.Fatalf("the correction is dropped and counted once, got %d", got)
	}
}

// TestCleanupDrainsHeldRowsPastAFullQueue: when the writer is stalled and the
// queue is at its entry cap, a row still waiting on its guardrail result at
// shutdown goes straight into the drain with its charge instead of being
// refused by the full queue.
func TestCleanupDrainsHeldRowsPastAFullQueue(t *testing.T) {
	inner := newTestStore(t)
	store := &blockingOnceStore{LogStore: inner}
	plugin, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{
		MaxBatchSize: 1, BatchInterval: "10ms", WriteQueueCapacity: 1,
	}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	plugin.enqueueLogEntry(makeTestLog("stalled-write"), nil)
	waitFor(t, "the writer blocked in the store", store.blocked.Load)
	plugin.enqueueLogEntry(makeTestLog("queued-behind"), nil)
	held := makeTestLog("held-at-shutdown")
	held.DeferredGuardrail = schemas.NewDeferredGuardrailResult()
	plugin.enqueueLogEntry(held, nil)
	if len(plugin.writeQueue) != cap(plugin.writeQueue) {
		t.Fatalf("queue holds %d of %d, want it full", len(plugin.writeQueue), cap(plugin.writeQueue))
	}
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if got := countLogs(t, inner); got != 3 {
		t.Fatalf("wrote %d rows, want the stalled, the queued and the held one", got)
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d, want 0", got)
	}
}

// TestDrainWritesCorrectionsRequeuedDuringIt: a transcript correction the
// drain sends back because its turn is not written yet is taken again by the
// drain, after the chunk that writes the turn.
func TestDrainWritesCorrectionsRequeuedDuringIt(t *testing.T) {
	store := newTestStore(t)
	p := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 8)}
	p.writerConfig = (&logstore.WriterConfig{MaxBatchSize: 1}).WithDefaults()
	turn := realtimeTranscriptFixture(t, p, "connection-drain", "turn-drain", false)
	started := time.Now().Add(-time.Hour)
	p.EnqueueRealtimeTranscript("connection-drain", started, "first", "drained words", "")
	correction := <-p.writeQueue
	p.recoveredBatch = []*writeQueueEntry{correction, {log: turn}}
	p.drainPending()
	got, err := store.FindByID(context.Background(), turn.ID)
	if err != nil || !strings.Contains(got.InputHistory, "drained words") {
		t.Fatalf("the correction requeued during the drain was not written (err %v)", err)
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatalf("dropped %d", p.droppedRequests.Load())
	}
}

// reconcilePanickingStore panics in agent reconciliation.
type reconcilePanickingStore struct{ logstore.LogStore }

// ReconcileAgentCorrelation panics.
func (reconcilePanickingStore) ReconcileAgentCorrelation(context.Context, []*logstore.AgentLog) error {
	panic("reconcile failed")
}

// lookupThenPanicStore finds no turn for the first correction lookup and
// panics on the next one.
type lookupThenPanicStore struct {
	logstore.LogStore
	calls int
}

// SearchLogs returns no turn, then panics.
func (s *lookupThenPanicStore) SearchLogs(context.Context, logstore.SearchFilters, logstore.PaginationOptions) (*logstore.SearchResult, error) {
	if s.calls++; s.calls > 1 {
		panic("store panicked")
	}
	return &logstore.SearchResult{}, nil
}

// TestRequeuedCorrectionLeavesItsBatch: a transcript correction sent back to
// the queue belongs to the queue, so a panic later in the same batch neither
// settles nor counts it.
func TestRequeuedCorrectionLeavesItsBatch(t *testing.T) {
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: &lookupThenPanicStore{LogStore: newTestStore(t)}, writeQueue: make(chan *writeQueueEntry, 2)}
	correction := &writeQueueEntry{realtimeInput: &realtimeInputUpdate{sessionStartedAt: time.Now().Add(-time.Minute), connectionID: "rt-requeue", itemID: "item-1", transcript: "hello"}, charge: 100}
	panicking := &writeQueueEntry{realtimeInput: &realtimeInputUpdate{sessionStartedAt: time.Now().Add(-time.Minute), connectionID: "rt-panic", itemID: "item-2", transcript: "hello"}, charge: 100}
	plugin.chargedBytes.Store(200)
	plugin.safeProcessBatch(context.Background(), []*writeQueueEntry{correction, panicking})
	if len(plugin.writeQueue) != 1 {
		t.Fatalf("expected the correction requeued, got %d entries", len(plugin.writeQueue))
	}
	if queued := <-plugin.writeQueue; queued != correction || queued.settled.Load() {
		t.Fatal("the requeued correction was settled by the panic of its old batch")
	}
	if got := plugin.droppedRequests.Load(); got != 1 {
		t.Fatalf("dropped %d, want only the correction whose lookup panicked", got)
	}
	if got := plugin.chargedBytes.Load(); got != 100 {
		t.Fatalf("charged %d, want the requeued correction's 100 still owned", got)
	}
}

// blockingMCPStore blocks MCP inserts until release is closed.
type blockingMCPStore struct {
	logstore.LogStore
	entered chan struct{}
	release chan struct{}
}

// BatchCreateMCPToolLogsIfNotExists signals entered, then waits for release.
func (s *blockingMCPStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*logstore.MCPToolLog) error {
	close(s.entered)
	<-s.release
	return s.LogStore.BatchCreateMCPToolLogsIfNotExists(ctx, entries)
}

// TestSettledRowsAreCollectableWhileTheBatchGoesOn: once a kind of a batch
// settles, the batch no longer keeps its rows alive, so their memory can be
// reused while a later kind is still being written.
func TestSettledRowsAreCollectableWhileTheBatchGoesOn(t *testing.T) {
	store := &blockingMCPStore{LogStore: newTestStore(t), entered: make(chan struct{}), release: make(chan struct{})}
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 2)}
	row := makeTestLog("collectable")
	row.InputHistory = bigText(4 << 20)
	ref := weak.Make(row) // nil once the row is collected, with no finalizer to wait for
	batch := []*writeQueueEntry{{log: row}, {mcpLog: &logstore.MCPToolLog{ID: "mcp-after", Timestamp: time.Now(), CreatedAt: time.Now()}}}
	row = nil
	done := make(chan struct{})
	go func() {
		defer close(done)
		plugin.processBatch(context.Background(), batch)
	}()
	<-store.entered
	runtime.GC()
	collected := ref.Value() == nil
	close(store.release)
	<-done
	if !collected {
		t.Fatal("the written LLM row is still reachable while the batch writes its MCP rows")
	}
}

// splitPanicStore times out a batch of more than one row, writes one-row
// calls, and panics on the call for panicID.
type splitPanicStore struct {
	logstore.LogStore
	panicID string
}

// BatchCreateIfNotExists times out on more than one row and panics on panicID.
func (s *splitPanicStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if len(entries) > 1 {
		return fmt.Errorf("insert: %w", sqlStateErr("57014"))
	}
	if entries[0].ID == s.panicID {
		panic("store failed")
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestRowsConfirmedBeforeAPanicAreNotLost: when a split batch writes its first
// half and a later store call panics, the confirmed row keeps its callback and
// is not counted as dropped; only the row the panic interrupted is.
func TestRowsConfirmedBeforeAPanicAreNotLost(t *testing.T) {
	store := &splitPanicStore{LogStore: newTestStore(t), panicID: "split-second"}
	p := limitedPlugin(t, store, 256<<20, 4)
	var announced atomic.Int32
	callback := func(*logstore.Log) { announced.Add(1) }
	p.enqueueLogEntry(makeTestLog("split-first"), callback)
	p.enqueueLogEntry(makeTestLog("split-second"), callback)
	p.safeProcessBatch(context.Background(), []*writeQueueEntry{<-p.writeQueue, <-p.writeQueue})
	waitFor(t, "the confirmed row's callback", func() bool { return announced.Load() == 1 })
	if got := p.droppedRequests.Load(); got != 1 {
		t.Fatalf("dropped %d, want only the row the panic interrupted", got)
	}
	waitFor(t, "every charge released", func() bool { return p.chargedBytes.Load() == 0 })
}

// interruptingRelayStore applies relay updates and cancels the batch on the
// update for cancelID.
type interruptingRelayStore struct {
	logstore.LogStore
	cancel   context.CancelFunc
	cancelID string
	mu       sync.Mutex
	applied  []string
}

// UpdateRelayLog records the update, or cancels the batch on cancelID.
func (s *interruptingRelayStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	if id == s.cancelID && s.cancel != nil {
		s.cancel()
		s.cancel = nil
		return ctx.Err()
	}
	s.mu.Lock()
	s.applied = append(s.applied, id)
	s.mu.Unlock()
	return nil
}

// TestConfirmedRelayUpdatesAreNotHandedBack: when the batch is cancelled in
// the middle of its relay updates, only the updates not confirmed go to the
// drain, so none is applied twice or counted as dropped.
func TestConfirmedRelayUpdatesAreNotHandedBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &interruptingRelayStore{LogStore: newTestStore(t), cancel: cancel, cancelID: "relay-b"}
	p := limitedPlugin(t, store, 256<<20, 4)
	a := &writeQueueEntry{endpointLogUpdate: &relayLogUpdate{id: "relay-a", updates: map[string]any{"status": "success"}}}
	b := &writeQueueEntry{endpointLogUpdate: &relayLogUpdate{id: "relay-b", updates: map[string]any{"status": "success"}}}
	left := p.processBatch(ctx, []*writeQueueEntry{a, b})
	if len(left) != 1 || left[0] != b {
		t.Fatalf("handed back %d entries, want only the unconfirmed update", len(left))
	}
	p.processBatch(context.Background(), left)
	if got := strings.Join(store.applied, ","); got != "relay-a,relay-b" {
		t.Fatalf("applied %s, want each update once", got)
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d, want 0", got)
	}
}

// agentInterruptStore rejects agent batches of more than one row, writes
// single rows, cancels the batch the first time it writes cancelID, and
// records reconciliations.
type agentInterruptStore struct {
	logstore.LogStore
	cancel      context.CancelFunc
	cancelID    string
	interrupted bool
	reconciled  []string
}

// BatchCreateAgentLogsIfNotExists rejects batches and writes single rows; the
// first write of cancelID cancels the batch instead, and later ones write it.
func (s *agentInterruptStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, logs []*logstore.AgentLog) ([]string, error) {
	if len(logs) > 1 {
		return nil, errors.New("row rejected")
	}
	if logs[0].ID == s.cancelID && !s.interrupted {
		s.interrupted = true
		s.cancel()
		return nil, ctx.Err()
	}
	return s.LogStore.BatchCreateAgentLogsIfNotExists(ctx, logs)
}

// ReconcileAgentCorrelation fails under a context that already ended or has
// no deadline, as a bounded reconciliation must have one; otherwise it
// reconciles through the underlying store and records the rows.
func (s *agentInterruptStore) ReconcileAgentCorrelation(ctx context.Context, logs []*logstore.AgentLog) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("reconciliation without a deadline")
	}
	if err := s.LogStore.ReconcileAgentCorrelation(ctx, logs); err != nil {
		return err
	}
	for _, l := range logs {
		s.reconciled = append(s.reconciled, l.ID)
	}
	return nil
}

// TestConfirmedAgentRowsAreReconciledWhenOthersAreHandedBack: agent rows
// written in a batch that ends with the writer's context go to the drain with
// the rows it interrupted, and the drain reconciles them under its own
// deadline; nothing reconciles under the ended context.
func TestConfirmedAgentRowsAreReconciledWhenOthersAreHandedBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &agentInterruptStore{LogStore: newTestStore(t), cancel: cancel, cancelID: "agent-b"}
	p := limitedPlugin(t, store, 256<<20, 4)
	now := time.Now()
	a := &writeQueueEntry{agentLog: &logstore.AgentLog{ID: "agent-a", Timestamp: now}, charge: 100}
	b := &writeQueueEntry{agentLog: &logstore.AgentLog{ID: "agent-b", Timestamp: now}, charge: 200}
	p.reserve(300)
	left := p.processBatch(ctx, []*writeQueueEntry{a, b})
	if len(left) != 2 || left[0] != a || left[1] != b {
		t.Fatalf("handed back %d entries, want the confirmed and the interrupted row", len(left))
	}
	if got := p.chargedBytes.Load(); got != 300 {
		t.Fatalf("charged %d at the handoff, want both rows' 300: neither has finished", got)
	}
	if len(store.reconciled) != 0 {
		t.Fatalf("reconciled %v under the ended context", store.reconciled)
	}
	p.recoveredBatch = left
	p.drainPending()
	sort.Strings(store.reconciled)
	if got := strings.Join(store.reconciled, ","); got != "agent-a,agent-b" {
		t.Fatalf("reconciled %q in the drain, want both rows", got)
	}
	for _, id := range []string{"agent-a", "agent-b"} {
		if _, err := store.FindAgentLog(context.Background(), id); err != nil {
			t.Fatalf("agent row %s is not stored after the drain: %v", id, err)
		}
	}
	if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("charged %d, dropped %d after the drain", p.chargedBytes.Load(), p.droppedRequests.Load())
	}
}

// TestDrainKeepsEveryCorrectionRequeuedInOneChunk: corrections the drain
// sends back stay with the drain, not the bounded queue, so more of them in
// one chunk than the queue has slots are all written once their turn is.
func TestDrainKeepsEveryCorrectionRequeuedInOneChunk(t *testing.T) {
	store := newTestStore(t)
	p := &LoggerPlugin{live: livestoretest.Loaded(t), ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 4)}
	p.writerConfig = (&logstore.WriterConfig{MaxBatchSize: 2}).WithDefaults()
	turn := realtimeTranscriptFixture(t, p, "connection-drain-many", "turn-drain-many", false)
	started := time.Now().Add(-time.Hour)
	var corrections []*writeQueueEntry
	for i, item := range []string{"first", "second"} {
		p.EnqueueRealtimeTranscript("connection-drain-many", started.Add(time.Duration(i)*time.Second), item, "words of "+item, "")
		corrections = append(corrections, <-p.writeQueue)
	}
	p.writeQueue = make(chan *writeQueueEntry, 1)
	p.recoveredBatch = append(corrections, &writeQueueEntry{log: turn})
	p.drainPending()
	got, err := store.FindByID(context.Background(), turn.ID)
	if err != nil {
		t.Fatalf("turn not written: %v", err)
	}
	for _, item := range []string{"first", "second"} {
		if !strings.Contains(got.InputHistory, "words of "+item) {
			t.Errorf("the correction for %s requeued during the drain was not written", item)
		}
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatalf("dropped %d", p.droppedRequests.Load())
	}
}

// rowRejectingStore wraps a store and rejects, with a row-level error, every
// LLM or agent batch that contains one of the rejected IDs, so the per-row
// fallback writes the other rows and drops the rejected ones. It records the
// agent rows passed to ReconcileAgentCorrelation.
type rowRejectingStore struct {
	logstore.LogStore
	reject     map[string]bool
	mu         sync.Mutex
	reconciled []string
}

// BatchCreateIfNotExists rejects a batch holding a rejected ID.
func (s *rowRejectingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	for _, e := range entries {
		if s.reject[e.ID] {
			return errors.New("row rejected by the store")
		}
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// BatchCreateAgentLogsIfNotExists rejects a batch holding a rejected ID.
func (s *rowRejectingStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*logstore.AgentLog) ([]string, error) {
	for _, e := range entries {
		if s.reject[e.ID] {
			return nil, errors.New("row rejected by the store")
		}
	}
	return s.LogStore.BatchCreateAgentLogsIfNotExists(ctx, entries)
}

// ReconcileAgentCorrelation records the rows it is asked to reconcile.
func (s *rowRejectingStore) ReconcileAgentCorrelation(ctx context.Context, logs []*logstore.AgentLog) error {
	s.mu.Lock()
	for _, l := range logs {
		s.reconciled = append(s.reconciled, l.ID)
	}
	s.mu.Unlock()
	return s.LogStore.ReconcileAgentCorrelation(ctx, logs)
}

// relayUpdateCountingStore counts UpdateRelayLog calls per row and fails the
// first call for failOnce with a transient error.
type relayUpdateCountingStore struct {
	logstore.LogStore
	mu       sync.Mutex
	calls    map[string]int
	failOnce string
}

// UpdateRelayLog counts the call and fails the first one for failOnce.
func (s *relayUpdateCountingStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[id]++
	if id == s.failOnce && s.calls[id] == 1 {
		return fmt.Errorf("update relay log: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})
	}
	return nil
}

// TestProcessBatchPostgresLockTimeoutRetriedWhole guards lock_not_available
// (SQLSTATE 55P03): the batch is retried whole and lands once the lock clears,
// never fanned out per row.
func TestProcessBatchPostgresLockTimeoutRetriedWhole(t *testing.T) {
	var calls atomic.Int32
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail: func(int) error {
			if calls.Add(1) <= 2 {
				return fmt.Errorf("write logs: %w", sqlStateErr("55P03"))
			}
			return nil
		},
	}
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
	const N = 10
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("lock-%d", i))})
	}
	plugin.processBatch(context.Background(), batch)
	if sizes := store.sizes(); !reflect.DeepEqual(sizes, []int{N, N, N}) {
		t.Fatalf("expected three whole-batch attempts, got %v", sizes)
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("expected no drop, got %d", got)
	}
}

// TestProcessBatchUnserializableParamsSalvagedPerRow guards the scalar-only
// salvage: a row whose parsed params cannot be serialized fails its batch, the
// per-row fallback writes its neighbours as they are and the row itself with
// the value that failed zeroed, and nothing is dropped.
func TestProcessBatchUnserializableParamsSalvagedPerRow(t *testing.T) {
	store := newTestStore(t)
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
	bad := makeTestLog("salvage-bad")
	bad.ParamsParsed = map[string]any{"stream": make(chan int)}
	plugin.processBatch(context.Background(), []*writeQueueEntry{
		{log: makeTestLog("salvage-good-1")}, {log: bad}, {log: makeTestLog("salvage-good-2")},
	})
	if got := countLogs(t, store); got != 3 {
		t.Fatalf("expected all 3 rows persisted, got %d", got)
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("a salvaged row is not a drop, got %d", got)
	}
	row, err := store.FindByID(context.Background(), "salvage-bad")
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if row.Params != "" && !json.Valid([]byte(row.Params)) {
		t.Fatalf("the salvaged row must carry serializable params only, got %q", row.Params)
	}
}

// TestDrainKeepsThreeAttempts: the shutdown drain has its own deadline and
// keeps the short policy, three whole-batch attempts, so Cleanup never waits
// on paced recovery.
func TestDrainKeepsThreeAttempts(t *testing.T) {
	connRefused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	store := &failingBatchStore{LogStore: newTestStore(t), fail: func(int) error { return fmt.Errorf("write logs: %w", connRefused) }}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	const N = 5
	for i := 0; i < N; i++ {
		plugin.enqueueLogEntry(makeTestLog(fmt.Sprintf("drain-%d", i)), nil)
	}
	started := time.Now()
	if err := plugin.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if sizes := store.sizes(); len(sizes) != 3 {
		t.Fatalf("expected the drain to make 3 attempts, got %v", sizes)
	}
	if got := plugin.droppedRequests.Load(); got != N {
		t.Fatalf("expected %d rows dropped by the drain, got %d", N, got)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the drain took %s; it must keep its short policy", elapsed)
	}
}

// TestWriteQueueEntryChargeCyclicValueIsUnsizable: a value that cannot be
// marshaled (a cycle) is reported unsizable, quickly and without a panic, and
// the rest of the row is still charged.
func TestWriteQueueEntryChargeCyclicValueIsUnsizable(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	row := makeTestLog("charge-cycle")
	row.InputHistory = bigText(64 << 10)
	row.ParamsParsed = cyclic
	started := time.Now()
	charge, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row})
	if sizable {
		t.Fatal("a cyclic value must be reported unsizable")
	}
	if charge < 2*(64<<10) {
		t.Fatalf("the rest of the row must still be charged, got %d", charge)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("sizing a cyclic value took %s; the walk budget must bound it", elapsed)
	}
	// A chain nested past the stack guard is unsizable too, as quickly.
	var deep any = "leaf"
	for i := 0; i < 2*chargeDepthGuard; i++ {
		deep = map[string]any{"c": deep}
	}
	row.ParamsParsed = deep
	started = time.Now()
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row}); sizable {
		t.Fatal("a value nested past the stack guard must be reported unsizable")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("stopping at the stack guard took %s", elapsed)
	}
}

// TestWriteQueueEntryChargeChannelsAndFunctionsAreUnsizable: a channel, a
// function, complex numbers or a map key JSON cannot encode inside a dynamic
// value cannot be serialized, so the row is not sizable, whether it sits in an
// MCP result or in LLM parameters. Maps keyed by integers stay sizable.
func TestWriteQueueEntryChargeChannelsAndFunctionsAreUnsizable(t *testing.T) {
	type pair struct{ a, b int }
	for name, result := range map[string]any{
		"channel":        map[string]any{"c": make(chan int, 1024)},
		"complex slice":  map[string]any{"c": []complex128{1, 2}},
		"complex value":  []any{complex(1, 2)},
		"struct map key": map[string]any{"m": map[pair]string{{1, 2}: "x"}},
		"float map key":  map[float64]string{1.5: "x"},
	} {
		mcp := &logstore.MCPToolLog{ID: "charge-chan", ResultParsed: result}
		if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{mcpLog: mcp}); sizable {
			t.Errorf("an MCP result holding a %s must be reported unsizable", name)
		}
	}
	mcp := &logstore.MCPToolLog{ID: "charge-int-keys", ResultParsed: map[int]string{1: "x"}}
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{mcpLog: mcp}); !sizable {
		t.Error("an MCP result keyed by integers must be sizable")
	}
	row := makeTestLog("charge-func")
	row.ParamsParsed = map[string]any{"f": func() {}}
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row}); sizable {
		t.Fatal("LLM parameters holding a function must be reported unsizable")
	}
}

// TestWriteQueueEntryChargeNodeBudgetStopsTheWalk: once a dynamic value runs
// out of nodes the walk stops, whatever container it is in, instead of
// visiting every remaining element. Map entries with a nil value spend a node
// too. The budget is set small here; the ceiling itself is
// TestWriteQueueEntryChargeStopsAtTheCeiling's.
func TestWriteQueueEntryChargeNodeBudgetStopsTheWalk(t *testing.T) {
	const wide, budget = 10_000, 4096
	strs := make(map[string]string, wide)
	lists := make(map[string][]string, wide)
	anys := make(map[string]any, wide)
	nils := make(map[string]any, wide)
	inner := make([]string, wide)
	seq := make([]any, wide)
	for i := 0; i < wide; i++ {
		k := fmt.Sprint(i)
		strs[k], lists[k], anys[k], nils[k], inner[i], seq[i] = k, []string{k}, k, nil, k, k
	}
	for name, value := range map[string]any{
		"string map": strs, "string list map": lists, "any map": anys, "nil valued map": nils,
		"inner string slice": map[string][]string{"k": inner}, "sequence": seq,
	} {
		w := chargeWalk{sizable: true, inDynamic: true, nodes: budget}
		w.anyValue(reflect.ValueOf(value), 0)
		if !w.exhausted {
			t.Errorf("%s: a value of %d elements must exhaust the budget of %d nodes", name, wide, budget)
		}
		if w.nodes < -1 {
			t.Errorf("%s: the walk went on for %d nodes past the budget", name, -w.nodes)
		}
	}
}

// TestWriteQueueEntryChargeLargeDynamicValuesAreSizable: a value of a few
// thousand nodes (a response_format schema of 1,000 properties) is walked to
// the end, so it is sizable and admitted.
func TestWriteQueueEntryChargeLargeDynamicValuesAreSizable(t *testing.T) {
	properties := make(map[string]any, 1000)
	for i := 0; i < 1000; i++ {
		properties[fmt.Sprintf("field_%04d", i)] = map[string]any{"type": "string", "enum": []any{"a", "b", "c"}}
	}
	var rf any = map[string]any{"json_schema": map[string]any{"schema": map[string]any{"properties": properties}}}
	row := makeTestLog("charge-dynamic-sizable")
	row.ParamsParsed = &schemas.ChatParameters{ResponseFormat: &rf}
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row}); !sizable {
		t.Fatal("a value of a few thousand nodes must be sized by the walk")
	}
}

// nestedToolSchema returns a JSON schema of levels nested object properties,
// each property wrapped in an anyOf with null when withAnyOf is set, as agent
// tool definitions commonly are.
func nestedToolSchema(levels int, withAnyOf bool) string {
	s := `{"type":"string"}`
	for i := 0; i < levels; i++ {
		if withAnyOf {
			s = `{"type":"object","properties":{"c":{"anyOf":[` + s + `,{"type":"null"}]}}}`
		} else {
			s = `{"type":"object","properties":{"c":` + s + `}}`
		}
	}
	return s
}

// TestWriteQueueEntryChargeSizesNestedToolSchemas: tool schemas nested as
// deep as real tool definitions go (ten object levels, with and without
// anyOf), decoded into chat and Responses parameters, are sized. The depth
// limit is only a stack guard; a cycle is ended by the node ceiling.
func TestWriteQueueEntryChargeSizesNestedToolSchemas(t *testing.T) {
	for _, withAnyOf := range []bool{false, true} {
		schema := nestedToolSchema(10, withAnyOf)
		var chat schemas.ChatParameters
		if err := sonic.Unmarshal([]byte(`{"temperature":0.2,"tools":[{"type":"function","function":{"name":"f","parameters":`+schema+`}}]}`), &chat); err != nil {
			t.Fatal(err)
		}
		var responses schemas.ResponsesParameters
		if err := sonic.Unmarshal([]byte(`{"temperature":0.2,"tools":[{"type":"function","name":"f","parameters":`+schema+`}]}`), &responses); err != nil {
			t.Fatal(err)
		}
		for name, params := range map[string]any{"chat": &chat, "responses": &responses} {
			row := makeTestLog("charge-nested-schema")
			row.ParamsParsed = params
			if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row}); !sizable {
				t.Errorf("%s parameters with a tool schema of 10 nested levels (anyOf %v) must be sizable", name, withAnyOf)
			}
		}
	}
}

// TestWriteQueueEntryChargeStopsAtTheCeiling: a dynamic value of more
// nodes than chargeDynamicNodes is not sized or encoded: the walk stops at the
// ceiling and the entry is unsizable.
func TestWriteQueueEntryChargeStopsAtTheCeiling(t *testing.T) {
	values := make([]any, chargeDynamicNodes)
	for i := range values {
		values[i] = "v"
	}
	row := makeTestLog("charge-ceiling")
	row.InputHistory = bigText(64 << 10)
	row.MetadataParsed = map[string]any{"v": values}
	started := time.Now()
	if _, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row}); sizable {
		t.Fatalf("a value of more than %d nodes must be unsizable", chargeDynamicNodes)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("stopping at the ceiling took %s", elapsed)
	}
}

// limitedPlugin returns a plugin without a running writer whose write queue
// holds capacity entries and whose writer owns at most limit charged bytes.
func limitedPlugin(t *testing.T, store logstore.LogStore, limit int64, capacity int) *LoggerPlugin {
	t.Helper()
	cfg := (&logstore.WriterConfig{WriteQueueMaxBytes: limit}).WithDefaults()
	return &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, live: livestoretest.Loaded(t), writerConfig: cfg, writeQueue: make(chan *writeQueueEntry, capacity)}
}

// queuedEntry takes the entry the test expects in p's queue, or fails at
// once instead of waiting on an empty queue.
func queuedEntry(tb testing.TB, p *LoggerPlugin) *writeQueueEntry {
	tb.Helper()
	select {
	case entry := <-p.writeQueue:
		return entry
	default:
		tb.Fatal("no entry queued")
		return nil
	}
}

// rowCharging returns an LLM row whose charge is about 2*payload and that
// charge.
func rowCharging(t *testing.T, id string, payload int) (*logstore.Log, int64) {
	t.Helper()
	row := makeTestLog(id)
	row.InputHistory = bigText(payload)
	charge, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: row})
	if !sizable {
		t.Fatalf("row %s must be sizable", id)
	}
	return row, int64(charge)
}

// drainAndWrite takes every queued entry and writes it through processBatch.
func drainAndWrite(p *LoggerPlugin) {
	var batch []*writeQueueEntry
	for len(p.writeQueue) > 0 {
		batch = append(batch, <-p.writeQueue)
	}
	p.safeProcessBatch(context.Background(), batch)
}

// TestAdmissionRefusesAtCapacityOnce: a row that does not fit under the limit
// is refused, counted once as a capacity refusal with its bytes and once in
// dropped_requests, and the rows already accepted stay queued.
func TestAdmissionRefusesAtCapacityOnce(t *testing.T) {
	first, charge := rowCharging(t, "cap-1", 300<<10)
	p := limitedPlugin(t, newTestStore(t), charge+charge/2, 16)
	p.enqueueLogEntry(first, nil)
	second, _ := rowCharging(t, "cap-2", 300<<10)
	p.enqueueLogEntry(second, nil)
	c := p.writerCounters()
	if len(p.writeQueue) != 1 || c.RefusedCapacity != 1 || c.RefusedCapacityBytes != charge || p.droppedRequests.Load() != 1 {
		t.Fatalf("queued %d, counters %+v, dropped %d; want 1 queued, one capacity refusal of %d bytes, 1 dropped", len(p.writeQueue), c, p.droppedRequests.Load(), charge)
	}
	if c.ChargedBytes != charge {
		t.Fatalf("charged bytes = %d, want the accepted row's %d", c.ChargedBytes, charge)
	}
	if !p.wakePending() {
		t.Fatal("a capacity refusal must wake the writer so it flushes what it holds")
	}
}

// TestOversizeParkedRowStillWaitsForItsGuardrail: a row larger than the limit
// that waits for safeguard outcomes and a pending guardrail result is
// stripped of its content at park, keeps the guardrail handle, and is queued
// only once that result lands, with its detections.
func TestOversizeParkedRowStillWaitsForItsGuardrail(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	var deliver func(map[string]string)
	row, _ := rowCharging(t, "oversize-guarded", 1<<20)
	row.SafeguardsParsed = &logstore.LogSafeguards{Requested: true, Await: func(cb func(map[string]string)) { deliver = cb }}
	deferred := schemas.NewDeferredGuardrailResult()
	row.DeferredGuardrail = deferred
	p.enqueueLogEntry(row, nil)
	if deliver == nil || len(p.writeQueue) != 0 || p.writerCounters().StrippedForCapacity != 1 {
		t.Fatalf("queued %d, counters %+v; want the row stripped and parked", len(p.writeQueue), p.writerCounters())
	}
	deliver(map[string]string{"tool-1": "not_flagged"})
	if len(p.writeQueue) != 0 {
		t.Fatal("the row was written before its guardrail result landed")
	}
	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	if len(p.writeQueue) != 1 {
		t.Fatalf("queued %d after the guardrail result, want the row", len(p.writeQueue))
	}
	if g := (<-p.writeQueue).log.GuardrailDebugParsed; g == nil || len(g.Detections) == 0 {
		t.Fatalf("the row lost its guardrail result: %+v", g)
	}
}

// TestOversizeStrippedRowTakesNoRedactionMappingsFromItsVerdict: a row
// stripped of its content at park because it was larger than the limit keeps
// waiting for its guardrail result, takes that result's metadata, and stores
// none of its redaction mappings, which hold the original values of content
// the row no longer has.
func TestOversizeStrippedRowTakesNoRedactionMappingsFromItsVerdict(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	row, _ := rowCharging(t, "oversize-monitored", 1<<20)
	deferred := schemas.NewDeferredGuardrailResult()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
	p.storeOrEnqueueEntry(ctx, row, nil)
	if len(p.writeQueue) != 0 || p.writerCounters().StrippedForCapacity != 1 {
		t.Fatalf("queued %d, counters %+v; want the row stripped and parked", len(p.writeQueue), p.writerCounters())
	}
	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	entry := queuedEntry(t, p)
	if entry.log.GuardrailDebugParsed == nil {
		t.Fatal("the stripped row must keep its guardrail result")
	}
	if entry.log.RedactionData != nil {
		t.Fatalf("the stripped row took the verdict's redaction mappings: %+v", entry.log.RedactionData)
	}
}

// TestAdmissionRefusesOversizeWithoutWake: an LLM row larger than the limit
// itself is stripped of its content and admitted, counted once in
// stripped_for_capacity; a relay row whose plugin log lines alone, which no
// strip clears, are larger than the limit is refused and counted as
// oversize; the healthy writer is woken by neither.
func TestAdmissionRefusesOversizeWithoutWake(t *testing.T) {
	row, charge := rowCharging(t, "oversize", 1<<20)
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 16)
	p.enqueueLogEntry(row, nil)
	c := p.writerCounters()
	if c.RefusedOversize != 0 || c.StrippedForCapacity != 1 || p.droppedRequests.Load() != 0 || len(p.writeQueue) != 1 || row.InputHistory != "" {
		t.Fatalf("counters %+v, dropped %d, queued %d; want the row of %d bytes stripped and queued", c, p.droppedRequests.Load(), len(p.writeQueue), charge)
	}
	if got := (<-p.writeQueue).charge; int64(got) != c.ChargedBytes || int64(got) >= charge {
		t.Fatalf("queued charge %d, charged %d; want the stripped row's charge", got, c.ChargedBytes)
	}
	mcp := &logstore.MCPToolLog{ID: "oversize-mcp", ToolName: "lookup", Status: "success", Result: bigText(int(minWriterQueueMaxBytes)), Arguments: "{}"}
	p.enqueueMCPToolLogEntry(mcp, nil)
	if c := p.writerCounters(); c.StrippedForCapacity != 2 || len(p.writeQueue) != 1 || mcp.Result != "" || mcp.Arguments != "" || mcp.ToolName != "lookup" {
		t.Fatalf("counters %+v, queued %d; want the MCP row stripped of its arguments and result and queued", c, len(p.writeQueue))
	}
	<-p.writeQueue
	relay := &logstore.RelayLog{ID: "oversize-relay", PluginLogs: bigText(int(minWriterQueueMaxBytes))}
	p.enqueueEndpointLogEntry(relay)
	if c := p.writerCounters(); c.RefusedOversize != 1 || p.droppedRequests.Load() != 1 {
		t.Fatalf("counters %+v, dropped %d; want the relay row refused as oversize", c, p.droppedRequests.Load())
	}
	if p.wakePending() {
		t.Fatal("an oversize row must not wake the writer")
	}
}

// TestAdmissionUnsizableRows: an LLM row or an MCP row with a value that
// cannot be sized is admitted without that value and counted as unsizable;
// neither is lost.
func TestAdmissionUnsizableRows(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
	row := makeTestLog("unsizable-llm")
	row.ParamsParsed = cyclic
	p.enqueueLogEntry(row, nil)
	if len(p.writeQueue) != 1 || p.writerCounters().RefusedUnsizable != 1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("LLM row: queued %d, counters %+v, dropped %d; want admitted and counted unsizable", len(p.writeQueue), p.writerCounters(), p.droppedRequests.Load())
	}
	mcp := &logstore.MCPToolLog{ID: "unsizable-mcp", ResultParsed: cyclic}
	p.enqueueMCPToolLogEntry(mcp, nil)
	if len(p.writeQueue) != 2 || mcp.ResultParsed != nil || p.writerCounters().RefusedUnsizable != 2 || p.droppedRequests.Load() != 0 {
		t.Fatalf("MCP row: queued %d, counters %+v, dropped %d; want admitted without its result and counted unsizable", len(p.writeQueue), p.writerCounters(), p.droppedRequests.Load())
	}
}

// TestHeldRowsTakenByTheDrainAreRecharged: a held row the shutdown drain takes
// is charged for what its verdicts added before it is written.
func TestHeldRowsTakenByTheDrainAreRecharged(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	row := makeTestLog("held-grown")
	row.DeferredGuardrail = schemas.NewDeferredGuardrailResult()
	p.enqueueLogEntry(row, nil)
	row.InputHistory = bigText(64 << 10) // content a verdict added while the row was held
	taken := p.takeHeldRows()
	if len(taken) != 1 {
		t.Fatalf("took %d held rows, want 1", len(taken))
	}
	if want := chargeOf(&writeQueueEntry{log: row}); taken[0].charge != want || p.chargedBytes.Load() != int64(want) {
		t.Fatalf("charge %d, reserved %d; want both %d", taken[0].charge, p.chargedBytes.Load(), want)
	}
}

// sizeRecordingStore records the number of rows of each insert call.
type sizeRecordingStore struct {
	logstore.LogStore
	mu    sync.Mutex
	sizes []int
}

// BatchCreateIfNotExists records the call's size and writes the rows.
func (s *sizeRecordingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	s.sizes = append(s.sizes, len(entries))
	s.mu.Unlock()
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// calls returns the sizes recorded so far.
func (s *sizeRecordingStore) calls() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.sizes...)
}

// runBatchWriter starts p's batch writer and returns a function that stops it.
func runBatchWriter(p *LoggerPlugin) (stop func()) {
	p.batchCtx, p.batchCancel = context.WithCancel(context.Background())
	p.batchWriterDone = make(chan struct{})
	p.wg.Add(1)
	go p.batchWriter()
	return func() {
		p.batchCancel()
		<-p.batchWriterDone
	}
}

// waitForCalls waits until store recorded rows rows, or fails.
func waitForCalls(t *testing.T, store *sizeRecordingStore, rows int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sizes, sum := store.calls(), 0
		for _, n := range sizes {
			sum += n
		}
		if sum >= rows {
			return sizes
		}
		if time.Now().After(deadline) {
			t.Fatalf("store wrote %d of %d rows: %v", sum, rows, sizes)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestBatchWriterTakesQueuedRowsOnAWake: a wake flushes a full batch of the
// rows already queued, not the few the writer took before it, so batches stay
// full while producers are refused at the byte limit. The rows and the wake
// are queued while the writer is held in a store call, so when it returns it
// finds both waiting; the batch holds fewer rows than MaxBatchSize and the
// timer is an hour away, so only the wake flushes it.
func TestBatchWriterTakesQueuedRowsOnAWake(t *testing.T) {
	const rows = 50
	store := &gatedSizeStore{sizeRecordingStore: sizeRecordingStore{LogStore: newTestStore(t)}, gate: make(chan struct{}), entered: make(chan struct{})}
	p := limitedPlugin(t, store, 256<<20, rows+1)
	p.writerConfig.MaxBatchSize = rows + 10
	p.writerConfig.BatchInterval = "1h"
	p.writerWake = make(chan struct{}, 1)
	p.enqueueLogEntry(makeTestLog("wake-first"), nil)
	p.wake()
	openGate := sync.OnceFunc(func() { close(store.gate) })
	stop := runBatchWriter(p)
	t.Cleanup(func() { openGate(); stop() })
	waitForSignal(t, store.entered, "the writer's first store call")
	for i := 0; i < rows; i++ {
		p.enqueueLogEntry(makeTestLog(fmt.Sprintf("wake-%d", i)), nil)
	}
	p.wake()
	openGate()
	sizes := waitForCalls(t, &store.sizeRecordingStore, 1+rows)
	if len(sizes) != 2 || sizes[1] != rows {
		t.Fatalf("store calls %v, want the first row alone and then one batch of the %d queued rows", sizes, rows)
	}
}

// waitForSignal waits until ch is closed, or fails after a few seconds.
func waitForSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// gatedSizeStore records each call's size like sizeRecordingStore, and holds
// the first call until gate is closed.
type gatedSizeStore struct {
	sizeRecordingStore
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

// BatchCreateIfNotExists holds the first call until the gate opens.
func (s *gatedSizeStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.entered)
		<-s.gate
	}
	return s.sizeRecordingStore.BatchCreateIfNotExists(ctx, entries)
}

// TestWakeKeepsTheRowThatClosedABatchByBytes: when a wake's fill closes a
// batch because the next row would cross the byte target, that row starts the
// next batch and waits for it to fill; it is not written alone.
func TestWakeKeepsTheRowThatClosedABatchByBytes(t *testing.T) {
	_, charge := rowCharging(t, "wake-bytes-probe", 16<<10)
	store := &gatedSizeStore{sizeRecordingStore: sizeRecordingStore{LogStore: newTestStore(t)}, gate: make(chan struct{}), entered: make(chan struct{})}
	p := limitedPlugin(t, store, 256<<20, 64)
	p.writerConfig.MaxBatchSize = 1000
	p.writerConfig.MaxBatchBytes = int(charge * 7 / 2) // three rows fit, the fourth crosses
	p.writerConfig.BatchInterval = "1h"
	p.writerWake = make(chan struct{}, 1)
	enqueue := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			row, _ := rowCharging(t, fmt.Sprintf("%s-%d", prefix, i), 16<<10)
			p.enqueueLogEntry(row, nil)
		}
	}
	enqueue("wake-bytes-first", 3)
	p.wake()
	openGate := sync.OnceFunc(func() { close(store.gate) })
	stop := runBatchWriter(p)
	t.Cleanup(func() { openGate(); stop() })
	waitForSignal(t, store.entered, "the writer's first store call") // the writer is busy with the first batch
	const backlog = 30
	enqueue("wake-bytes", backlog)
	p.wake()
	openGate()
	waitForCalls(t, &store.sizeRecordingStore, backlog)
	// Another wake flushes what is left, the row that closed the last batch
	// included, so every one of the 3+backlog rows must arrive in batches of
	// three; a lost crossing row leaves the total short.
	p.wake()
	sizes := waitForCalls(t, &store.sizeRecordingStore, 3+backlog)
	total := 0
	for i, n := range sizes {
		if n != 3 {
			t.Fatalf("flush %d wrote %d rows, want every batch closed at three rows by bytes: %v", i, n, sizes)
		}
		total += n
	}
	if total != 3+backlog {
		t.Fatalf("wrote %d rows, want %d: %v", total, 3+backlog, sizes)
	}
}

// TestWakeArmsTheTimerForTheRetainedRow: the row that crossed the byte target
// of a wake's fill starts the next batch, and the writer arms the batch timer
// for it, so it is written when the interval ends without another wake.
//
// When the gate opens, the queued rows and the pending wake are both ready
// and the writer's select picks one at random; the retained row reaches the
// wake's fill, where only the timer can write it, in about half of the
// schedules. The scenario is repeated, so a missing timer arm fails it with
// near certainty.
func TestWakeArmsTheTimerForTheRetainedRow(t *testing.T) {
	for round := 0; round < 20; round++ {
		t.Run(fmt.Sprintf("round %d", round), func(t *testing.T) { wakeTimerRound(t) })
	}
}

// wakeTimerRound runs one schedule of TestWakeArmsTheTimerForTheRetainedRow.
func wakeTimerRound(t *testing.T) {
	_, charge := rowCharging(t, "wake-timer-probe", 16<<10)
	store := &gatedSizeStore{sizeRecordingStore: sizeRecordingStore{LogStore: newTestStore(t)}, gate: make(chan struct{}), entered: make(chan struct{})}
	p := limitedPlugin(t, store, 256<<20, 64)
	p.writerConfig.MaxBatchSize = 1000
	p.writerConfig.MaxBatchBytes = int(charge * 7 / 2) // three rows fit, the fourth crosses
	p.writerConfig.BatchInterval = "50ms"
	p.writerWake = make(chan struct{}, 1)
	enqueue := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			row, _ := rowCharging(t, fmt.Sprintf("%s-%d", prefix, i), 16<<10)
			p.enqueueLogEntry(row, nil)
		}
	}
	enqueue("wake-timer-first", 3)
	p.wake()
	openGate := sync.OnceFunc(func() { close(store.gate) })
	stop := runBatchWriter(p)
	t.Cleanup(func() { openGate(); stop() })
	waitForSignal(t, store.entered, "the writer's first store call")
	enqueue("wake-timer", 4) // a full batch of three and the row that crosses
	p.wake()
	openGate()
	// Every row arrives with no second wake, the retained one by the timer;
	// the timer may fire before or after the wake's fill, so the order of the
	// batches is not fixed, only that none passes three rows.
	sizes := waitForCalls(t, &store.sizeRecordingStore, 3+4)
	total := 0
	for _, n := range sizes {
		if n > 3 {
			t.Fatalf("batches %v: a batch passed the byte target of three rows", sizes)
		}
		total += n
	}
	if total != 7 {
		t.Fatalf("batches %v, want all 7 rows written", sizes)
	}
}

// TestWakeIsSentAgainAfterTheWriterTakesIt: refusals coalesce into one waiting
// wake, and once the writer takes it the next refusal sends a new one.
func TestWakeIsSentAgainAfterTheWriterTakesIt(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	p.writerWake = make(chan struct{}, 1)
	p.wake()
	p.wake()
	if len(p.writerWake) != 1 {
		t.Fatalf("%d wakes waiting, want one", len(p.writerWake))
	}
	<-p.writerWake
	p.takeWake()
	p.wake()
	if len(p.writerWake) != 1 {
		t.Fatal("a refusal after the writer took the wake must send a new one")
	}
}

// TestBatchesStopBeforeTheByteTarget: a row that would carry a non-empty
// batch past the byte target starts the next batch, in the live writer and in
// the drain; a row larger than the target alone gets a batch of its own.
func TestBatchesStopBeforeTheByteTarget(t *testing.T) {
	row, charge := rowCharging(t, "target-probe", 64<<10)
	_ = row
	limit := 4 * (charge * 10 / 6) // the byte target is a quarter of the limit: each row is 0.6 of it
	t.Run("live", func(t *testing.T) {
		store := &sizeRecordingStore{LogStore: newTestStore(t)}
		p := limitedPlugin(t, store, limit, 16)
		p.writerConfig.BatchInterval = "5ms"
		for i := 0; i < 2; i++ {
			r, _ := rowCharging(t, fmt.Sprintf("target-live-%d", i), 64<<10)
			p.enqueueLogEntry(r, nil)
		}
		stop := runBatchWriter(p)
		t.Cleanup(stop)
		sizes := waitForCalls(t, store, 2)
		stop()
		if len(sizes) != 2 {
			t.Fatalf("store calls %v, want one row each", sizes)
		}
	})
	t.Run("drain", func(t *testing.T) {
		store := &sizeRecordingStore{LogStore: newTestStore(t)}
		p := limitedPlugin(t, store, limit, 16)
		for i := 0; i < 2; i++ {
			r, _ := rowCharging(t, fmt.Sprintf("target-drain-%d", i), 64<<10)
			p.enqueueLogEntry(r, nil)
		}
		p.drainPending()
		if sizes := store.calls(); len(sizes) != 2 {
			t.Fatalf("store calls %v, want one row each", sizes)
		}
	})
}

// TestHeldRowIsRechargedAfterItsFirstVerdict: a row waiting on safeguard
// verdicts and then on its guardrail result is charged for the outcomes its
// first verdict added while it waits for the second.
func TestHeldRowIsRechargedAfterItsFirstVerdict(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	var deliver func(map[string]string)
	row := makeTestLog("held-twice")
	row.SafeguardsParsed = &logstore.LogSafeguards{Requested: true, Await: func(cb func(map[string]string)) { deliver = cb }}
	row.DeferredGuardrail = schemas.NewDeferredGuardrailResult()
	p.enqueueLogEntry(row, nil)
	outcomes := make(map[string]string, 2000)
	for i := 0; i < 2000; i++ {
		outcomes[fmt.Sprintf("tool-use-%04d", i)] = "not_flagged"
	}
	deliver(outcomes)
	if len(p.writeQueue) != 0 {
		t.Fatal("the row must still wait for its guardrail result")
	}
	if want := int64(chargeOf(&writeQueueEntry{log: row})); p.chargedBytes.Load() != want {
		t.Fatalf("charged %d bytes while the second verdict is pending, want %d", p.chargedBytes.Load(), want)
	}
}

// decodedChatRequest decodes a chat body the way the HTTP handler does (the
// model and the messages in passes of their own, with the handlers' decoder)
// and returns the request the hooks see. Strings it holds may point into the
// decoder's copies of body.
func decodedChatRequest(t *testing.T, body []byte) *schemas.BifrostRequest {
	t.Helper()
	var head struct {
		Model string `json:"model"`
	}
	if err := sonic.Unmarshal(body, &head); err != nil {
		t.Fatalf("decode model: %v", err)
	}
	var messages struct {
		Messages []schemas.ChatMessage `json:"messages"`
	}
	if err := sonic.Unmarshal(body, &messages); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	provider, model := schemas.ParseModelString(head.Model, "")
	return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
		Provider: provider, Model: model, Input: messages.Messages, Params: &schemas.ChatParameters{},
	}}
}

// handlerResponsesRequest is decoded the way the HTTP handler decodes a
// Responses request: the parameters embedded by value next to the input and
// the routing fields, each filled by its own decode pass over the body.
type handlerResponsesRequest struct {
	Input []schemas.ResponsesMessage `json:"input"`
	Model string                     `json:"model"`
	schemas.ResponsesParameters
}

// decodedResponsesRequest decodes body as the handler does and returns the
// Bifrost request, whose parameters point into the decoded struct.
func decodedResponsesRequest(t *testing.T, body []byte) *schemas.BifrostRequest {
	t.Helper()
	req := &handlerResponsesRequest{}
	var input struct {
		Input []schemas.ResponsesMessage `json:"input"`
	}
	var head struct {
		Model string `json:"model"`
	}
	for _, target := range []any{&input, &head, &req.ResponsesParameters} {
		if err := sonic.Unmarshal(body, target); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	req.Input, req.Model = input.Input, head.Model
	req.ResponsesParameters.ExtraParams = map[string]any{}
	provider, model := schemas.ParseModelString(req.Model, "")
	return &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{
		Provider: provider, Model: model, Input: req.Input, Params: &req.ResponsesParameters,
	}}
}

// TestResponsesRowsDecodedLikeTheHandlerStayWithinTheirCharge: a Responses
// row with content, built from a request decoded as the handler decodes it
// (parameters embedded by value in the decoded struct), keeps no more heap
// than 1.5 times its charge: the row keeps a copy of the parameters, not a
// pointer into the decoded request.
func TestResponsesRowsDecodedLikeTheHandlerStayWithinTheirCharge(t *testing.T) {
	const rows, size = 200, 256 << 10
	p := limitedPlugin(t, newTestStore(t), 1<<30, rows)
	p.live = livestoretest.WithClientSettings(t, configstore.ClientConfig{})
	before := retainedHeap()
	for i := 0; i < rows; i++ {
		body := []byte(fmt.Sprintf(`{"model":"openai/gpt-4o","input":[{"role":"user","content":"%s"}]}`, strings.Repeat("x", size)))
		req := decodedResponsesRequest(t, body)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, fmt.Sprintf("decoded-responses-%d", i))
		if _, _, err := p.PreLLMHook(ctx, req); err != nil {
			t.Fatal(err)
		}
		code := 500
		bifrostErr := &schemas.BifrostError{StatusCode: &code, Error: &schemas.ErrorField{Message: "failed"}, ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType: schemas.ResponsesRequest, Provider: req.ResponsesRequest.Provider, OriginalModelRequested: req.ResponsesRequest.Model,
		}}
		if _, _, err := p.PostLLMHook(ctx, nil, bifrostErr); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.writeQueue) != rows {
		t.Fatalf("%d rows queued, want %d", len(p.writeQueue), rows)
	}
	heap, charge := int64(retainedHeap())-int64(before), p.chargedBytes.Load()
	t.Logf("heap/row=%d charge/row=%d heap/charge=%.2f", heap/rows, charge/rows, float64(heap)/float64(charge))
	if float64(heap) > 1.5*float64(charge) {
		t.Fatalf("rows retain %d bytes of heap, charged %d: more than 1.5 times the charge", heap, charge)
	}
	runtime.KeepAlive(p)
}

// TestRowsDecodedFromARequestStayWithinTheirCharge: a row built by the hooks
// from a request body decoded as the handler decodes it, and from a response
// body decoded as a provider decodes it, keeps no more heap than 1.5 times its
// charge while queued. With content logging off the row holds only
// identifiers (model, stop reason, speed, inference geography), and a short
// identifier must not keep either body alive.
func TestRowsDecodedFromARequestStayWithinTheirCharge(t *testing.T) {
	const rows, size = 200, 256 << 10
	for _, success := range []bool{false, true} {
		for _, contentOff := range []bool{true, false} {
			t.Run(fmt.Sprintf("success %v content logging off %v", success, contentOff), func(t *testing.T) {
				p := limitedPlugin(t, newTestStore(t), 1<<30, rows)
				p.live = livestoretest.WithClientSettings(t, configstore.ClientConfig{DisableContentLogging: contentOff})
				before := retainedHeap()
				for i := 0; i < rows; i++ {
					requestText := strings.Repeat("x", size)
					if success {
						requestText = "hi"
					}
					body := []byte(fmt.Sprintf(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"%s"}]}`, requestText))
					req := decodedChatRequest(t, body)
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					ctx.SetValue(schemas.BifrostContextKeyRequestID, fmt.Sprintf("decoded-%v-%v-%d", success, contentOff, i))
					if _, _, err := p.PreLLMHook(ctx, req); err != nil {
						t.Fatal(err)
					}
					if success {
						var resp schemas.BifrostChatResponse
						respBody := []byte(fmt.Sprintf(`{"id":"r","model":"gpt-4o-2024","speed":"fast","inference_geo":"us","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"%s"}}],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`, strings.Repeat("y", size)))
						if err := sonic.Unmarshal(respBody, &resp); err != nil {
							t.Fatal(err)
						}
						resp.ExtraFields.RequestType = schemas.ChatCompletionRequest
						resp.ExtraFields.Provider = req.ChatRequest.Provider
						resp.ExtraFields.OriginalModelRequested = req.ChatRequest.Model
						if _, _, err := p.PostLLMHook(ctx, &schemas.BifrostResponse{ChatResponse: &resp}, nil); err != nil {
							t.Fatal(err)
						}
					} else {
						code := 500
						bifrostErr := &schemas.BifrostError{StatusCode: &code, Error: &schemas.ErrorField{Message: "failed"}, ExtraFields: schemas.BifrostErrorExtraFields{
							RequestType: schemas.ChatCompletionRequest, Provider: req.ChatRequest.Provider, OriginalModelRequested: req.ChatRequest.Model,
						}}
						if _, _, err := p.PostLLMHook(ctx, nil, bifrostErr); err != nil {
							t.Fatal(err)
						}
					}
				}
				if len(p.writeQueue) != rows {
					t.Fatalf("%d rows queued, want %d", len(p.writeQueue), rows)
				}
				if success {
					row := (<-p.writeQueue).log
					if row.StopReason == nil || *row.StopReason != "stop" || row.Speed == nil || *row.Speed != "fast" || row.InferenceGeo == nil || *row.InferenceGeo != "us" {
						t.Fatalf("stop reason %v, speed %v, inference geo %v; want the response's", row.StopReason, row.Speed, row.InferenceGeo)
					}
					p.writeQueue <- &writeQueueEntry{log: row}
				}
				heap, charge := int64(retainedHeap())-int64(before), p.chargedBytes.Load()
				t.Logf("heap/row=%d charge/row=%d heap/charge=%.2f", heap/rows, charge/rows, float64(heap)/float64(charge))
				if (contentOff || success) && float64(heap) > 1.5*float64(charge) {
					t.Fatalf("rows retain %d bytes of heap, charged %d: more than 1.5 times the charge", heap, charge)
				}
				runtime.KeepAlive(p)
			})
		}
	}
}

// TestPreLLMHookCopiesTheProviderAndModel: the provider and model a pending
// row keeps do not share memory with the request that named them.
func TestPreLLMHookCopiesTheProviderAndModel(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 1<<30, 4)
	req := decodedChatRequest(t, []byte(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "pre-hook-copy")
	if _, _, err := p.PreLLMHook(ctx, req); err != nil {
		t.Fatal(err)
	}
	value, ok := p.pendingLogsEntries.Load("pre-hook-copy")
	if !ok {
		t.Fatal("no pending row")
	}
	data := value.(*PendingLogData).InitialData
	if data.Model != req.ChatRequest.Model || unsafe.StringData(data.Model) == unsafe.StringData(req.ChatRequest.Model) {
		t.Fatalf("model %q shares the request's memory", data.Model)
	}
	if data.Provider != string(req.ChatRequest.Provider) || unsafe.StringData(data.Provider) == unsafe.StringData(string(req.ChatRequest.Provider)) {
		t.Fatalf("provider %q shares the request's memory", data.Provider)
	}
}

// unsizableRow returns an LLM row whose parameters hold a cycle next to a
// large string, so the value can neither be sized nor stored.
func unsizableRow(id string) *logstore.Log {
	cyclic := map[string]any{"big": bigText(4 << 10)}
	cyclic["self"] = cyclic
	row := makeTestLog(id)
	row.ParamsParsed = cyclic
	return row
}

// TestAdmissionStripsUnsizableValues: an LLM row with a value that cannot be
// sized is queued or parked without that value, charged for what it still
// holds, and counted as unsizable once, when it is queued; refusals for
// capacity before that do not count it as unsizable.
func TestAdmissionStripsUnsizableValues(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
		p.enqueueLogEntry(unsizableRow("strip-queued"), nil)
		entry := queuedEntry(t, p)
		if entry.log.ParamsParsed != nil {
			t.Fatal("the queued row still holds the value that cannot be sized")
		}
		if want := chargeOf(&writeQueueEntry{log: entry.log}); entry.charge != want || p.chargedBytes.Load() != int64(want) {
			t.Fatalf("charge %d, reserved %d; want both %d", entry.charge, p.chargedBytes.Load(), want)
		}
		if got := p.writerCounters().RefusedUnsizable; got != 1 {
			t.Fatalf("refused_unsizable = %d, want 1", got)
		}
	})
	t.Run("parked", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
		entry, outcome := p.parkRow(unsizableRow("strip-parked"), nil)
		if outcome != admitQueued || entry.log.ParamsParsed != nil {
			t.Fatalf("parked outcome %v, params %v; want parked without the value", outcome, entry.log.ParamsParsed != nil)
		}
		if want := chargeOf(&writeQueueEntry{log: entry.log}); entry.charge != want || p.chargedBytes.Load() != int64(want+verdictGrowthAllowance) {
			t.Fatalf("charge %d, reserved %d; want %d and that plus the verdict allowance", entry.charge, p.chargedBytes.Load(), want)
		}
	})
	// A verdict can add a value that cannot be sized to a parked row after it
	// was charged: the row is stripped of it when it is recharged, as at
	// admission, on both release paths.
	for _, release := range []string{"verdict", "drain"} {
		t.Run("parked row grown unsizable/"+release, func(t *testing.T) {
			p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
			row := unsizableRow("strip-regrow-" + release) // stripped and counted once when parked
			entry, outcome := p.parkRow(row, nil)
			if outcome != admitQueued {
				t.Fatalf("parked outcome %v", outcome)
			}
			cyclic := map[string]any{"big": bigText(64 << 10)}
			cyclic["self"] = cyclic
			row.MetadataParsed = cyclic
			if release == "verdict" {
				p.writeHeldRow(entry)
				entry = queuedEntry(t, p)
			} else {
				p.holdRow(entry)
				taken := p.takeHeldRows()
				if len(taken) != 1 {
					t.Fatalf("took %d rows", len(taken))
				}
				entry = taken[0]
			}
			if entry.log.MetadataParsed != nil || entry.log.ParamsParsed != nil {
				t.Fatal("the released row still holds a value that cannot be sized")
			}
			want, sizable := chargeWriteQueueEntry(&writeQueueEntry{log: entry.log})
			if !sizable || entry.charge != want || p.chargedBytes.Load() != int64(want) {
				t.Fatalf("charge %d, reserved %d, sizable %v; want both %d", entry.charge, p.chargedBytes.Load(), sizable, want)
			}
			if got := p.writerCounters().RefusedUnsizable; got != 1 {
				t.Fatalf("refused_unsizable = %d, want the row counted once", got)
			}
		})
	}
	t.Run("counted once across capacity refusals", func(t *testing.T) {
		filler, charge := rowCharging(t, "strip-filler", 600<<10)
		p := limitedPlugin(t, newTestStore(t), charge+(1<<10), 16)
		p.enqueueLogEntry(filler, nil)
		entry := &writeQueueEntry{log: unsizableRow("strip-retry")}
		for i := 0; i < 3; i++ {
			if outcome := p.admit(entry, admitNew); outcome != admitCapacity {
				t.Fatalf("attempt %d: outcome %v, want a capacity refusal", i, outcome)
			}
		}
		if got := p.writerCounters().RefusedUnsizable; got != 0 {
			t.Fatalf("refused_unsizable = %d after capacity refusals, want 0", got)
		}
		p.settle(queuedEntry(t, p))
		if outcome := p.admit(entry, admitNew); outcome != admitQueued {
			t.Fatalf("outcome %v, want queued once room is free", outcome)
		}
		if got := p.writerCounters().RefusedUnsizable; got != 1 {
			t.Fatalf("refused_unsizable = %d, want 1", got)
		}
	})
	t.Run("counted once when finally lost", func(t *testing.T) {
		filler, charge := rowCharging(t, "strip-lost-filler", 600<<10)
		p := limitedPlugin(t, newTestStore(t), charge+(1<<10), 16)
		p.enqueueLogEntry(filler, nil)
		p.enqueueLogEntry(unsizableRow("strip-lost"), nil)
		c := p.writerCounters()
		if c.RefusedUnsizable != 1 || c.RefusedCapacity != 1 || p.droppedRequests.Load() != 1 {
			t.Fatalf("unsizable %d, capacity %d, dropped %d; want 1, 1, 1", c.RefusedUnsizable, c.RefusedCapacity, p.droppedRequests.Load())
		}
	})
	t.Run("counted once when an eviction gives up", func(t *testing.T) {
		filler, charge := rowCharging(t, "strip-evict-filler", 600<<10)
		p := limitedPlugin(t, newTestStore(t), charge+(1<<10), 16)
		p.enqueueLogEntry(filler, nil)
		pending := evictablePending("strip-evict", "input")
		cyclic := map[string]any{}
		cyclic["self"] = cyclic
		pending.InitialData.Params = cyclic
		p.pendingLogsEntries.Store("strip-evict", pending)
		for i := 0; i < maxEvictionAttempts; i++ {
			p.persistEvictedPartial("strip-evict", pending)
		}
		c := p.writerCounters()
		if c.RefusedUnsizable != 1 || c.RefusedCapacity != 1 || p.droppedRequests.Load() != 1 {
			t.Fatalf("unsizable %d, capacity %d, dropped %d; want 1, 1, 1", c.RefusedUnsizable, c.RefusedCapacity, p.droppedRequests.Load())
		}
	})
	t.Run("a value past the node ceiling", func(t *testing.T) {
		values := make([]any, chargeDynamicNodes)
		for i := range values {
			values[i] = "v"
		}
		row := makeTestLog("strip-ceiling")
		row.InputHistory = bigText(64 << 10)
		row.MetadataParsed = map[string]any{"v": values}
		p := limitedPlugin(t, newTestStore(t), 64<<20, 4)
		p.enqueueLogEntry(row, nil)
		entry := queuedEntry(t, p)
		if entry.log.MetadataParsed != nil || entry.log.InputHistory == "" {
			t.Fatal("the value past the ceiling must be stripped and the rest kept")
		}
		if got := p.writerCounters().RefusedUnsizable; got != 1 {
			t.Fatalf("refused_unsizable = %d, want 1", got)
		}
		if want := chargeOf(&writeQueueEntry{log: entry.log}); entry.charge != want || p.chargedBytes.Load() != int64(want) {
			t.Fatalf("charge %d, reserved %d; want both %d", entry.charge, p.chargedBytes.Load(), want)
		}
	})
	t.Run("an MCP row past the node ceiling", func(t *testing.T) {
		values := make([]any, chargeDynamicNodes)
		for i := range values {
			values[i] = 1.0
		}
		p := limitedPlugin(t, newTestStore(t), 64<<20, 4)
		p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: "strip-mcp", ToolName: "t", ArgumentsParsed: map[string]any{"q": "x"}, ResultParsed: values}, nil)
		if len(p.writeQueue) != 1 {
			t.Fatalf("the MCP row was refused (dropped %d); it must be queued without its result", p.droppedRequests.Load())
		}
		entry := <-p.writeQueue
		if entry.mcpLog.ResultParsed != nil || entry.mcpLog.ArgumentsParsed == nil || entry.mcpLog.ToolName != "t" {
			t.Fatal("only the value past the ceiling must be stripped")
		}
		if got := p.writerCounters().RefusedUnsizable; got != 1 || p.droppedRequests.Load() != 0 {
			t.Fatalf("refused_unsizable = %d, dropped %d; want 1, 0", got, p.droppedRequests.Load())
		}
		if want := chargeOf(&writeQueueEntry{mcpLog: entry.mcpLog}); entry.charge != want || p.chargedBytes.Load() != int64(want) {
			t.Fatalf("charge %d, reserved %d; want both %d", entry.charge, p.chargedBytes.Load(), want)
		}
	})
	t.Run("a log update past the node ceiling", func(t *testing.T) {
		values := make([]any, chargeDynamicNodes)
		for i := range values {
			values[i] = "v"
		}
		update := makeTestLog("strip-update")
		update.OutputMessage = "done"
		update.MetadataParsed = map[string]any{"v": values}
		p := limitedPlugin(t, newTestStore(t), 64<<20, 4)
		p.enqueueLogUpdate(update, nil)
		if len(p.writeQueue) != 1 {
			t.Fatalf("the log update was refused (dropped %d); it must be queued without the value", p.droppedRequests.Load())
		}
		entry := <-p.writeQueue
		if entry.logUpdate.MetadataParsed != nil || entry.logUpdate.OutputMessage != "done" {
			t.Fatal("only the value past the ceiling must be stripped")
		}
		if got := p.writerCounters().RefusedUnsizable; got != 1 || p.droppedRequests.Load() != 0 {
			t.Fatalf("refused_unsizable = %d, dropped %d; want 1, 0", got, p.droppedRequests.Load())
		}
	})
	t.Run("a stripped row warns once per interval, naming the field", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
		warnings := &warningLogger{}
		p.logger = warnings
		p.enqueueLogEntry(unsizableRow("strip-warn-1"), nil)
		p.enqueueLogEntry(unsizableRow("strip-warn-2"), nil)
		got := warnings.all()
		if len(got) != 1 || !strings.Contains(got[0], "ParamsParsed") || !strings.Contains(got[0], "strip-warn-1") {
			t.Fatalf("warnings = %q, want one naming ParamsParsed and the row", got)
		}
	})
}

// TestNestedToolSchemasAreStoredWithTheirParameters: chat and Responses
// requests whose tool schema nests object properties several levels deep
// (with and without anyOf) are admitted whole and stored with their
// parameters, read back from the store.
func TestNestedToolSchemasAreStoredWithTheirParameters(t *testing.T) {
	for _, withAnyOf := range []bool{false, true} {
		schema := nestedToolSchema(6, withAnyOf)
		bodies := map[string]string{
			"chat":      `{"temperature":0.2,"tools":[{"type":"function","function":{"name":"create_page","parameters":` + schema + `}}]}`,
			"responses": `{"temperature":0.2,"tools":[{"type":"function","name":"create_page","parameters":` + schema + `}]}`,
		}
		for name, body := range bodies {
			var params any
			if name == "chat" {
				params = &schemas.ChatParameters{}
			} else {
				params = &schemas.ResponsesParameters{}
			}
			if err := sonic.Unmarshal([]byte(body), params); err != nil {
				t.Fatal(err)
			}
			store := newTestStore(t)
			p := limitedPlugin(t, store, 256<<20, 16)
			id := fmt.Sprintf("nested-%s-%v", name, withAnyOf)
			row := makeTestLog(id)
			row.ParamsParsed = params
			p.enqueueLogEntry(row, nil)
			p.processBatch(context.Background(), p.takeQueued(nil))
			got, err := store.FindByID(context.Background(), id)
			if err != nil {
				t.Fatalf("%s (anyOf %v): %v", name, withAnyOf, err)
			}
			if !strings.Contains(got.Params, "create_page") || !strings.Contains(got.Params, `"temperature":0.2`) || strings.Count(got.Params, `"properties"`) != 6 {
				t.Fatalf("%s (anyOf %v): stored params %q, want the whole tool schema", name, withAnyOf, got.Params)
			}
			// The stored tool's parameters equal the input schema, every anyOf branch included.
			var stored struct {
				Tools []struct {
					Parameters any `json:"parameters"`
					Function   struct {
						Parameters any `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			var want any
			if err := json.Unmarshal([]byte(got.Params), &stored); err != nil || len(stored.Tools) != 1 || json.Unmarshal([]byte(schema), &want) != nil {
				t.Fatalf("%s (anyOf %v): stored params %q do not decode to one tool (%v)", name, withAnyOf, got.Params, err)
			}
			storedSchema := stored.Tools[0].Parameters // Responses keeps it on the tool
			if name == "chat" {
				storedSchema = stored.Tools[0].Function.Parameters
			}
			if !reflect.DeepEqual(storedSchema, want) {
				t.Fatalf("%s (anyOf %v): stored tool schema differs from the input: %q", name, withAnyOf, got.Params)
			}
			if c := p.writerCounters(); c.RefusedUnsizable != 0 {
				t.Fatalf("%s (anyOf %v): refused_unsizable = %d, want 0", name, withAnyOf, c.RefusedUnsizable)
			}
		}
	}
}

// TestAdmissionThroughTryEnqueueCountsTheLossOnce: the eviction path's
// tryEnqueue reports a capacity refusal without counting; the eviction counts
// one loss when it gives up, in dropped_requests and in the refusal counter.
func TestAdmissionThroughTryEnqueueCountsTheLossOnce(t *testing.T) {
	filler, charge := rowCharging(t, "evict-filler", 600<<10)
	p := limitedPlugin(t, newTestStore(t), charge+(64<<10), 16)
	warnings := &warningLogger{}
	p.logger = warnings
	p.enqueueLogEntry(filler, nil)
	for _, id := range []string{"evict-full", "evict-full-2"} {
		pending := evictablePending(id, bigText(300<<10))
		p.pendingLogsEntries.Store(id, pending)
		for i := 0; i < maxEvictionAttempts; i++ {
			p.persistEvictedPartial(id, pending)
		}
	}
	if got := p.droppedRequests.Load(); got != 2 {
		t.Fatalf("dropped_requests = %d, want 2", got)
	}
	if got := p.writerCounters().RefusedCapacity; got != 2 {
		t.Fatalf("capacity refusals counted = %d, want the two lost rows", got)
	}
	// Both losses fall in one warning interval: one warning, naming the byte limit.
	if got := warnings.all(); len(got) != 1 || !strings.Contains(got[0], "log writer holds its byte limit") {
		t.Fatalf("warnings = %q, want one capacity warning", got)
	}
}

// warningLogger records the warnings it is given.
type warningLogger struct {
	testLogger
	mu       sync.Mutex
	warnings []string
}

// Warn records the formatted warning.
func (l *warningLogger) Warn(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

// all returns the warnings recorded so far.
func (l *warningLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warnings...)
}

// TestAdmissionRollsBackAFailedSend: a reservation whose send fails (the count
// cap is full, or the channel was closed under the producer) is released.
func TestAdmissionRollsBackAFailedSend(t *testing.T) {
	t.Run("count cap", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 1)
		p.writeQueue <- &writeQueueEntry{log: makeTestLog("uncharged")}
		row, _ := rowCharging(t, "count-cap", 64<<10)
		p.enqueueLogEntry(row, nil)
		if got := p.writerCounters().ChargedBytes; got != 0 {
			t.Fatalf("charged bytes after a refused send = %d, want 0", got)
		}
	})
	t.Run("closed channel", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
		close(p.writeQueue)
		row, _ := rowCharging(t, "closed-chan", 64<<10)
		p.enqueueLogEntry(row, nil)
		if got := p.writerCounters().ChargedBytes; got != 0 {
			t.Fatalf("charged bytes after a send that panicked = %d, want 0", got)
		}
		if got := p.droppedRequests.Load(); got != 1 {
			t.Fatalf("dropped_requests = %d, want 1", got)
		}
	})
}

// TestChargeReturnsToZero: every end of an accepted entry releases its charge
// exactly once: written, dropped by the store, dropped by an expired drain,
// requeued (a transfer) and then dropped.
func TestChargeReturnsToZero(t *testing.T) {
	t.Run("written", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
		for i := 0; i < 5; i++ {
			row, _ := rowCharging(t, fmt.Sprintf("zero-written-%d", i), 32<<10)
			p.enqueueLogEntry(row, nil)
		}
		drainAndWrite(p)
		if got := p.writerCounters().ChargedBytes; got != 0 {
			t.Fatalf("charged bytes after write = %d", got)
		}
	})
	t.Run("dropped by the store", func(t *testing.T) {
		store := &rowRejectingStore{LogStore: newTestStore(t), reject: map[string]bool{"zero-bad": true}}
		p := limitedPlugin(t, store, 256<<20, 16)
		row, _ := rowCharging(t, "zero-bad", 32<<10)
		p.enqueueLogEntry(row, nil)
		drainAndWrite(p)
		if got := p.writerCounters().ChargedBytes; got != 0 || p.droppedRequests.Load() != 1 {
			t.Fatalf("charged bytes %d, dropped %d; want 0 and 1", got, p.droppedRequests.Load())
		}
	})
	t.Run("drain expired", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
		for i := 0; i < 3; i++ {
			row, _ := rowCharging(t, fmt.Sprintf("zero-drain-%d", i), 32<<10)
			p.enqueueLogEntry(row, nil)
		}
		p.shutdownDeadline = time.Now().Add(-time.Second) // the drain's deadline has already passed
		p.drainPending()
		if got := p.writerCounters().ChargedBytes; got != 0 || p.droppedRequests.Load() != 3 {
			t.Fatalf("charged bytes %d, dropped %d; want 0 and 3", got, p.droppedRequests.Load())
		}
	})
	t.Run("realtime requeue then drop", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
		p.enqueueRealtimeInputUpdate(&realtimeInputUpdate{sessionStartedAt: time.Now().Add(-time.Minute), connectionID: "zero-rt", itemID: "i", transcript: bigText(16 << 10)})
		charged := p.writerCounters().ChargedBytes
		for attempt := 1; attempt <= realtimeRequeueAttempts; attempt++ {
			drainAndWrite(p)
			if attempt < realtimeRequeueAttempts && p.writerCounters().ChargedBytes != charged {
				t.Fatalf("a requeue keeps the charge: attempt %d charged %d, want %d", attempt, p.writerCounters().ChargedBytes, charged)
			}
		}
		if got := p.writerCounters().ChargedBytes; got != 0 {
			t.Fatalf("charged bytes after the final drop = %d", got)
		}
	})
}

// panickingMCPStore writes LLM rows and panics on the MCP insert that follows.
type panickingMCPStore struct{ logstore.LogStore }

// BatchCreateMCPToolLogsIfNotExists panics.
func (s *panickingMCPStore) BatchCreateMCPToolLogsIfNotExists(context.Context, []*logstore.MCPToolLog) error {
	panic("store panicked")
}

// TestPanicAfterPartialWriteSettlesOnlyWhatIsOwned: a recovered panic after
// the LLM rows were written and their callbacks dispatched settles only the
// entries still owned: the MCP rows are counted lost once and every charge is
// released once.
func TestPanicAfterPartialWriteSettlesOnlyWhatIsOwned(t *testing.T) {
	p := limitedPlugin(t, &panickingMCPStore{LogStore: newTestStore(t)}, 256<<20, 16)
	var announced atomic.Int32
	for i := 0; i < 3; i++ {
		row, _ := rowCharging(t, fmt.Sprintf("panic-llm-%d", i), 16<<10)
		p.enqueueLogEntry(row, func(*logstore.Log) { announced.Add(1) })
	}
	for i := 0; i < 2; i++ {
		p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: fmt.Sprintf("panic-mcp-%d", i), Arguments: bigText(16 << 10)}, nil)
	}
	drainAndWrite(p)
	waitFor(t, "callbacks of the written rows", func() bool { return announced.Load() == 3 })
	waitFor(t, "every charge released", func() bool { return p.writerCounters().ChargedBytes == 0 })
	if got := p.droppedRequests.Load(); got != 2 {
		t.Fatalf("dropped_requests = %d, want only the 2 MCP rows", got)
	}
}

// TestParkedRowVerdictGrowthStaysWithinTheLimit: a small row parked for its
// guardrail result is still written when a large result lands at a full
// limit, but as its scalar row: the growth that does not fit is not charged
// past the limit, the row is counted once in stripped_for_capacity, and its
// charge is released with it.
func TestParkedRowVerdictGrowthStaysWithinTheLimit(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 16)
	entry, deferred := deferredGuardrailRow(t, p)
	parked := p.writerCounters().ChargedBytes
	filler, _ := rowCharging(t, "verdict-filler", int(minWriterQueueMaxBytes-parked)/2-(8<<10))
	p.enqueueLogEntry(filler, nil)
	metadata, redaction := monitorGuardrailResult()
	metadata.Detections = append(metadata.Detections, schemas.BifrostGuardrailDetection{Phase: "output", RuleName: bigText(512 << 10)})
	deferred.Complete(metadata, redaction, nil)
	if len(p.writeQueue) != 2 {
		t.Fatalf("the parked row must still be written at a full limit, queued %d", len(p.writeQueue))
	}
	c := p.writerCounters()
	if c.ChargedBytesHighWater > minWriterQueueMaxBytes {
		t.Fatalf("charged bytes reached %d, past the limit %d: growth that does not fit must not be reserved", c.ChargedBytesHighWater, minWriterQueueMaxBytes)
	}
	if c.StrippedForCapacity != 1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("stripped_for_capacity %d, dropped %d; want the row stripped once and kept", c.StrippedForCapacity, p.droppedRequests.Load())
	}
	if entry.GuardrailDebugParsed != nil {
		t.Fatal("the row must be stored without the content that did not fit")
	}
	drainAndWrite(p)
	if got := p.writerCounters().ChargedBytes; got != 0 {
		t.Fatalf("charged bytes after write = %d", got)
	}
}

// TestParkedRowsGrowingWhileTheStoreStallsStayWithinTheLimit: many small
// rows parked for verdicts, each gaining a large verdict while nothing is
// written, are all queued; growth is reserved while it fits, and the rows
// whose growth does not fit are kept as their scalar rows, so the charged
// bytes never pass the limit by more than one scalar row. Rows whose growth
// fit keep their content.
func TestParkedRowsGrowingWhileTheStoreStallsStayWithinTheLimit(t *testing.T) {
	const rows = 12
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, rows+1)
	type parkedRow struct {
		entry    *logstore.Log
		deferred *schemas.DeferredGuardrailResult
	}
	var parked []parkedRow
	for i := 0; i < rows; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		deferred := schemas.NewDeferredGuardrailResult()
		ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
		entry := &logstore.Log{ID: fmt.Sprintf("stall-parked-%d", i), GuardrailDebugParsed: &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{{Phase: "input"}}}}
		p.storeOrEnqueueEntry(ctx, entry, nil)
		parked = append(parked, parkedRow{entry, deferred})
	}
	if len(p.writeQueue) != 0 {
		t.Fatalf("the rows must be parked, queued %d", len(p.writeQueue))
	}
	for _, r := range parked {
		metadata, redaction := monitorGuardrailResult()
		metadata.Detections = append(metadata.Detections, schemas.BifrostGuardrailDetection{Phase: "output", RuleName: bigText(200 << 10)})
		r.deferred.Complete(metadata, redaction, testPluginLogs())
	}
	if len(p.writeQueue) != rows || p.droppedRequests.Load() != 0 {
		t.Fatalf("queued %d, dropped %d; every parked row must be written", len(p.writeQueue), p.droppedRequests.Load())
	}
	scalar, kept, stripped := 0, 0, 0
	for _, r := range parked {
		if r.entry.GuardrailDebugParsed == nil {
			stripped++
			scalar = max(scalar, chargeOf(&writeQueueEntry{log: r.entry}))
		} else {
			kept++
		}
	}
	c := p.writerCounters()
	if c.ChargedBytesHighWater > minWriterQueueMaxBytes {
		t.Fatalf("charged bytes reached %d, past the limit %d (scalar rows up to %d)", c.ChargedBytesHighWater, minWriterQueueMaxBytes, scalar)
	}
	if stripped == 0 || kept == 0 || c.StrippedForCapacity != int64(stripped) {
		t.Fatalf("kept %d, stripped %d, stripped_for_capacity %d; want growth kept while it fits and the rest stripped once each", kept, stripped, c.StrippedForCapacity)
	}
	drainAndWrite(p)
	if got := p.writerCounters().ChargedBytes; got != 0 {
		t.Fatalf("charged bytes after write = %d", got)
	}
}

// parkVerdictRow parks a row with the given ID for its guardrail result and
// returns the row and the deferred result that releases it.
func parkVerdictRow(p *LoggerPlugin, id string) (*logstore.Log, *schemas.DeferredGuardrailResult) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	deferred := schemas.NewDeferredGuardrailResult()
	ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
	entry := &logstore.Log{ID: id, GuardrailDebugParsed: &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{{Phase: "input"}}}}
	p.storeOrEnqueueEntry(ctx, entry, nil)
	return entry, deferred
}

// TestSmallVerdictsAtAFullLimitStayWithinIt: rows parked while there is room
// and released with small verdicts (each field well under 1 KiB) once the
// limit is full are stored as their scalar rows: what the verdicts added is
// not reserved past the limit, however small, and the rows are not dropped.
func TestSmallVerdictsAtAFullLimitStayWithinIt(t *testing.T) {
	const rows = 40
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, rows+2)
	parked := make([]*logstore.Log, rows)
	results := make([]*schemas.DeferredGuardrailResult, rows)
	for i := range parked {
		parked[i], results[i] = parkVerdictRow(p, fmt.Sprintf("small-verdict-%d", i))
	}
	// The filler leaves about 16 KiB, so the first verdicts fit and the rest do not.
	filler, _ := rowCharging(t, "small-verdict-filler", int(minWriterQueueMaxBytes-p.writerCounters().ChargedBytes)/2-(8<<10))
	p.enqueueLogEntry(filler, nil)
	if len(p.writeQueue) != 1 {
		t.Fatal("the filler must be admitted")
	}
	for _, deferred := range results {
		metadata, redaction := monitorGuardrailResult()
		metadata.Detections = append(metadata.Detections, schemas.BifrostGuardrailDetection{Phase: "output", RuleName: strings.Repeat("r", 300)})
		deferred.Complete(metadata, redaction, testPluginLogs())
	}
	if len(p.writeQueue) != rows+1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("queued %d, dropped %d; every parked row must be written", len(p.writeQueue), p.droppedRequests.Load())
	}
	scalar := 0
	for _, row := range parked {
		scalar = max(scalar, chargeOf(&writeQueueEntry{log: row}))
	}
	c := p.writerCounters()
	if c.ChargedBytesHighWater > minWriterQueueMaxBytes {
		t.Fatalf("charged bytes reached %d, past the limit %d (scalar rows up to %d)", c.ChargedBytesHighWater, minWriterQueueMaxBytes, scalar)
	}
	if c.StrippedForCapacity == 0 {
		t.Fatal("rows whose small growth did not fit must be stripped")
	}
	// The first verdict fits and keeps its content; a later one is stored
	// without it.
	monitor := false
	if g := parked[0].GuardrailDebugParsed; g != nil {
		for _, d := range g.Detections {
			monitor = monitor || d.RuleName == "monitor"
		}
	}
	if !monitor {
		t.Fatalf("the first verdict fits and must keep the output detection it added: %+v", parked[0].GuardrailDebugParsed)
	}
	stripped := 0
	for _, row := range parked[1:] {
		if row.GuardrailDebugParsed == nil {
			stripped++
		}
	}
	if stripped == 0 {
		t.Fatal("a later verdict that does not fit must be stripped")
	}
}

// TestCapacityStripKeepsTheRowIdentifiers: a row stripped for capacity keeps
// its ID however long the caller made it, and its other identifiers, so it can
// still be found by the request ID the caller received.
func TestCapacityStripKeepsTheRowIdentifiers(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	id := strings.Repeat("i", 2000)
	entry, deferred := parkVerdictRow(p, id)
	session := "session-" + strings.Repeat("s", 1500)
	entry.SessionID = &session
	filler, _ := rowCharging(t, "id-strip-filler", int(minWriterQueueMaxBytes-p.writerCounters().ChargedBytes)/2-(8<<10))
	p.enqueueLogEntry(filler, nil)
	if len(p.writeQueue) != 1 {
		t.Fatal("the filler must be admitted")
	}
	metadata, redaction := monitorGuardrailResult()
	metadata.Detections = append(metadata.Detections, schemas.BifrostGuardrailDetection{Phase: "output", RuleName: bigText(256 << 10)})
	deferred.Complete(metadata, redaction, nil)
	if p.writerCounters().StrippedForCapacity != 1 {
		t.Fatal("the row must be stripped for capacity")
	}
	if entry.ID != id || entry.SessionID == nil || *entry.SessionID != session {
		t.Fatal("the stripped row lost an identifier")
	}
	if entry.GuardrailDebugParsed != nil {
		t.Fatal("the stripped row must be stored without its verdict content")
	}
}

// testPluginLogs is one short plugin log line, as a guardrail evaluation adds
// to the row it releases.
func testPluginLogs() []schemas.PluginLogEntry {
	// Larger than verdictGrowthAllowance, so at a full limit it does not fit what the row reserved.
	return []schemas.PluginLogEntry{{PluginName: "guardrails", Level: schemas.LogLevelInfo, Message: strings.Repeat("m", 2*verdictGrowthAllowance), Timestamp: 1}}
}

// TestPluginLogVerdictsAtAFullLimitNeverPassIt: nearly empty rows parked
// while there is room, each released with only a plugin log line once the
// limit is full, never take the charged bytes past the limit: the line is a
// verdict's content and goes with the strip. The charge returns to zero.
func TestPluginLogVerdictsAtAFullLimitNeverPassIt(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 1000)
	var results []*schemas.DeferredGuardrailResult
	for i := 0; ; i++ {
		row, outcome := p.parkRow(&logstore.Log{ID: fmt.Sprintf("log-line-%d", i)}, nil)
		if outcome != admitQueued {
			break // refused: nothing was reserved for it
		}
		deferred := schemas.NewDeferredGuardrailResult()
		p.holdForDeferredGuardrail(deferred, row)
		results = append(results, deferred)
	}
	if len(results) < 100 {
		t.Fatalf("parked %d rows, want the limit filled with small rows", len(results))
	}
	for _, deferred := range results {
		deferred.Complete(nil, schemas.RedactionData{}, testPluginLogs())
	}
	c := p.writerCounters()
	if c.ChargedBytesHighWater > minWriterQueueMaxBytes {
		t.Fatalf("charged bytes reached %d, past the limit %d", c.ChargedBytesHighWater, minWriterQueueMaxBytes)
	}
	if c.StrippedForCapacity == 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("stripped %d, dropped %d; want the rows that did not fit stripped and none dropped", c.StrippedForCapacity, p.droppedRequests.Load())
	}
	drainAndWrite(p)
	if got := p.writerCounters().ChargedBytes; got != 0 {
		t.Fatalf("charged bytes after write = %d", got)
	}
}

// TestJudgeCallVerdictsAtAFullLimitNeverPassIt: rows without content parked
// until the limit is full, each released by a verdict with one or three judge
// calls, never take the charged bytes past the limit: each call keeps one
// pricing record, one fits what the row reserved when it was parked, and the
// records that do not fit are dropped and counted. Each queued row's charge
// equals a fresh walk, a kept record prices the same as its call, and the
// charge returns to zero once the rows are written.
func TestJudgeCallVerdictsAtAFullLimitNeverPassIt(t *testing.T) {
	for _, tc := range []struct{ calls, models int }{{1, 1}, {3, 1}, {3, 3}} {
		t.Run(fmt.Sprintf("%d judge calls %d models", tc.calls, tc.models), func(t *testing.T) {
			p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 2000)
			p.pricingManager = newTestPricingManager(t)
			var results []*schemas.DeferredGuardrailResult
			for i := 0; ; i++ {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				deferred := schemas.NewDeferredGuardrailResult()
				ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
				before := p.droppedRequests.Load()
				p.storeOrEnqueueEntry(ctx, &logstore.Log{ID: fmt.Sprintf("judge-%d", i)}, nil)
				if p.droppedRequests.Load() != before {
					break // refused at the full limit: nothing was reserved for it
				}
				results = append(results, deferred)
			}
			if len(results) < 100 {
				t.Fatalf("parked %d rows, want the limit filled with small rows", len(results))
			}
			refused := p.droppedRequests.Load() // the row that found the limit full
			verdict := &schemas.BifrostGuardrailMetadata{Detections: []schemas.BifrostGuardrailDetection{{Phase: "output", RuleName: "pii"}}}
			for c := 0; c < tc.calls; c++ {
				verdict.JudgeCalls = append(verdict.JudgeCalls, schemas.BifrostGuardrailJudgeCall{Phase: "output", RuleName: "pii", Reason: "judge reasoning",
					JudgeProvider: "openai", JudgeModel: []string{"gpt-4o-mini", "gpt-4o", "gpt-4.1-mini"}[c%tc.models], JudgeRequestType: schemas.ChatCompletionRequest, PromptTokens: 100, CompletionTokens: 5, TotalTokens: 105,
					PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 10}, CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{}})
			}
			for _, deferred := range results {
				deferred.Complete(verdict, schemas.RedactionData{}, nil)
			}
			c := p.writerCounters()
			if c.ChargedBytesHighWater > minWriterQueueMaxBytes {
				t.Fatalf("charged bytes reached %d, past the limit %d (%.0f%%)", c.ChargedBytesHighWater, minWriterQueueMaxBytes, 100*(float64(c.ChargedBytesHighWater)/float64(minWriterQueueMaxBytes)-1))
			}
			if p.droppedRequests.Load() != refused {
				t.Fatalf("dropped %d; want every parked row kept", p.droppedRequests.Load()-refused)
			}
			queued := p.takeQueued(nil)
			if len(queued) != len(results) {
				t.Fatalf("queued %d of %d parked rows: every parked row must reach the queue", len(queued), len(results))
			}
			var total int64
			for _, entry := range queued {
				if want, _ := chargeWriteQueueEntry(&writeQueueEntry{log: entry.log}); entry.charge != want {
					t.Fatalf("row %s recorded %d, a fresh walk charges %d", entry.log.ID, entry.charge, want)
				}
				total += int64(entry.charge)
			}
			if got := p.chargedBytes.Load(); got != total {
				t.Fatalf("charged %d, the queued rows hold %d", got, total)
			}
			want := p.pricingManager.CalculateGuardrailCost(verdict, nil)
			for _, entry := range queued {
				if tc.calls > 1 {
					// Three judge records do not fit one row's allowance at a full
					// limit: the records that do not fit are dropped and counted.
					if g := entry.log.GuardrailDebugParsed; g != nil && len(g.JudgeCalls) >= tc.calls {
						t.Fatalf("row %s kept %d judge records at a full limit", entry.log.ID, len(g.JudgeCalls))
					}
					continue
				}
				if got := p.pricingManager.CalculateGuardrailCost(entry.log.GuardrailDebugParsed, nil); got != want || want == 0 {
					t.Fatalf("row %s prices its judge calls at %v, the verdict at %v", entry.log.ID, got, want)
				}
			}
			if tc.calls > 1 && c.StrippedForCapacity == 0 {
				t.Fatal("rows that dropped judge records must be counted in stripped_for_capacity")
			}
			p.safeProcessBatch(context.Background(), queued)
			if got := p.chargedBytes.Load(); got != 0 {
				t.Fatalf("charged bytes after write = %d", got)
			}
		})
	}
}

// TestStrippedParkedRowKeepsAtMostItsAllowance: a parked row stripped for
// capacity while it waits for another verdict keeps at most
// verdictGrowthAllowance reserved past its new charge, so the bytes its strip
// freed are released for other rows at once.
func TestStrippedParkedRowKeepsAtMostItsAllowance(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 8)
	var deliver func(map[string]string)
	row := makeTestLog("shrinking")
	row.InputHistory = bigText(200 << 10)
	row.SafeguardsParsed = &logstore.LogSafeguards{Requested: true, Await: func(cb func(map[string]string)) { deliver = cb }}
	row.DeferredGuardrail = schemas.NewDeferredGuardrailResult()
	p.enqueueLogEntry(row, nil)
	filler, _ := rowCharging(t, "shrinking-filler", int(minWriterQueueMaxBytes-p.chargedBytes.Load())/2-(8<<10))
	p.enqueueLogEntry(filler, nil)
	if len(p.writeQueue) != 1 || deliver == nil {
		t.Fatalf("queued %d, parked %v, counters %+v: the row must be parked and the filler queued", len(p.writeQueue), deliver != nil, p.writerCounters())
	}
	deliver(map[string]string{"tool-1": bigText(64 << 10)}) // growth that does not fit: the row is stripped and waits again
	if row.InputHistory != "" || p.writerCounters().StrippedForCapacity != 1 {
		t.Fatal("the parked row must be stripped for capacity")
	}
	held := p.chargedBytes.Load() - int64((<-p.writeQueue).charge)
	if spare := held - int64(chargeOf(&writeQueueEntry{log: row})); spare < 0 || spare > verdictGrowthAllowance {
		t.Fatalf("the stripped row holds %d bytes past its charge, want at most %d", spare, verdictGrowthAllowance)
	}
}

// TestGuardrailPricingOnlyKeepsEachJudgeCall: every judge call keeps its own
// pricing record (provider, model, request type, tokens), so per-call tiers
// and per-request fees reprice as they did; calls with no judge model are
// dropped and no judge text is kept; the verdict is left unchanged.
func TestGuardrailPricingOnlyKeepsEachJudgeCall(t *testing.T) {
	details := &schemas.ChatPromptTokensDetails{CachedReadTokens: 4}
	g := &schemas.BifrostGuardrailMetadata{JudgeCalls: []schemas.BifrostGuardrailJudgeCall{
		{JudgeProvider: "openai", JudgeModel: "a", PromptTokens: 10, TotalTokens: 10, PromptTokensDetails: details, Reason: "text"},
		{JudgeProvider: "openai", JudgeModel: "b", PromptTokens: 1, TotalTokens: 1},
		{JudgeProvider: "openai", JudgeModel: "a", PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
		{RuleName: "external service"}, // no judge model: prices to zero
	}}
	got := guardrailPricingOnly(g)
	if got == nil || len(got.JudgeCalls) != 3 {
		t.Fatalf("kept %+v, want one record per judge call with a model", got)
	}
	for i, want := range []schemas.BifrostGuardrailJudgeCall{
		{JudgeProvider: "openai", JudgeModel: "a", PromptTokens: 10, TotalTokens: 10, PromptTokensDetails: details},
		{JudgeProvider: "openai", JudgeModel: "b", PromptTokens: 1, TotalTokens: 1},
		{JudgeProvider: "openai", JudgeModel: "a", PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	} {
		if !reflect.DeepEqual(got.JudgeCalls[i], want) {
			t.Fatalf("record %d = %+v, want %+v", i, got.JudgeCalls[i], want)
		}
	}
	if g.JudgeCalls[0].Reason != "text" || len(g.JudgeCalls) != 4 {
		t.Fatal("the verdict's metadata was changed")
	}
}

// TestGuardrailPricingOnlyKeepsTieredJudgeCostsExact: judge calls of a model
// with tiered rates keep one record each, so the reduced records reprice to
// what the calls did: their summed tokens would cross a tier.
func TestGuardrailPricingOnlyKeepsTieredJudgeCostsExact(t *testing.T) {
	p := &LoggerPlugin{pricingManager: newTestPricingManager(t), logger: testLogger{}}
	call := schemas.BifrostGuardrailJudgeCall{JudgeProvider: "anthropic", JudgeModel: "claude-sonnet-4-20250514", PromptTokens: 150000, CompletionTokens: 100, TotalTokens: 150100}
	g := &schemas.BifrostGuardrailMetadata{JudgeCalls: []schemas.BifrostGuardrailJudgeCall{call, call}}
	reduced := guardrailPricingOnly(g)
	if reduced == nil || len(reduced.JudgeCalls) != 2 {
		t.Fatalf("reduced to %+v, want the two calls apart: together they cross a pricing tier", reduced)
	}
	var costs [2]float64
	for i, metadata := range []*schemas.BifrostGuardrailMetadata{g, reduced} {
		e := makeTestLog("tiered-judge")
		e.Status, e.Object, e.Provider, e.Model = "success", "chat.completion", "openai", "gpt-4o"
		e.TokenUsageParsed = &schemas.BifrostLLMUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20}
		e.GuardrailDebugParsed = metadata
		var err error
		if costs[i], err = p.calculateCostForLog(e); err != nil {
			t.Fatal(err)
		}
	}
	if costs[0] != costs[1] {
		t.Fatalf("the reduced judge calls price %v, the calls %v", costs[1], costs[0])
	}
}

// TestCapacityStripClassifiesEveryLogField: every logstore.Log field is either
// kept or cleared by a capacity strip, and none is both, so a new column must
// be classified before the strip can run with it.
func TestCapacityStripClassifiesEveryLogField(t *testing.T) {
	kept, cleared := map[string]bool{}, map[string]bool{}
	for _, name := range capacityKeptLogFields {
		kept[name] = true
	}
	for _, name := range capacityClearedLogFields {
		if kept[name] {
			t.Errorf("%s is both kept and cleared", name)
		}
		cleared[name] = true
	}
	logType := reflect.TypeOf(logstore.Log{})
	for i := 0; i < logType.NumField(); i++ {
		if name := logType.Field(i).Name; !kept[name] && !cleared[name] {
			t.Errorf("logstore.Log.%s is not classified for the capacity strip (capacityKeptLogFields or capacityClearedLogFields)", name)
		}
	}
	if got, want := len(kept)+len(cleared), logType.NumField(); got != want {
		t.Errorf("%d fields classified, logstore.Log has %d", got, want)
	}
}

// stripAtAFullLimit parks entry, fills the limit and writes the row after
// redaction-carrying growth that does not fit, so it is stripped for capacity.
func stripAtAFullLimit(t *testing.T, p *LoggerPlugin, entry *logstore.Log) {
	t.Helper()
	row, outcome := p.parkRow(entry, nil)
	if outcome != admitQueued {
		t.Fatalf("parked outcome %v", outcome)
	}
	filler, _ := rowCharging(t, entry.ID+"-filler", int(minWriterQueueMaxBytes-p.writerCounters().ChargedBytes)/2-(3<<10))
	p.enqueueLogEntry(filler, nil)
	if len(p.writeQueue) != 1 {
		t.Fatal("the filler must be admitted")
	}
	entry.RedactionData = &schemas.RedactionData{LiteralReplacements: schemas.RedactionMapsByPhase{Input: map[string]string{"alex@example.com": "[EMAIL]" + strings.Repeat("x", 9000)}}}
	p.writeHeldRow(row)
	if p.writerCounters().StrippedForCapacity != 1 {
		t.Fatal("the row must be stripped for capacity")
	}
	drainAndWrite(p)
}

// TestCapacityStripStoresNoUnredactedContent: a guardrail-held row stripped for
// capacity loses its redaction data with every content column, short ones
// included, so nothing the redaction would have changed reaches the store.
func TestCapacityStripStoresNoUnredactedContent(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	entry := makeTestLog("strip-redaction")
	entry.RawRequest = "short secret alex@example.com"
	entry.ContentSummary = "alex@example.com asked"
	in, out := "input from alex@example.com", "output to alex@example.com"
	entry.InputHistoryParsed = []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &in}}}
	entry.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &out}}
	entry.InputHistory, entry.OutputMessage = in, out
	entry.Provider, entry.Model = "openai", "gpt-4o"
	usage := &schemas.BifrostLLMUsage{PromptTokens: 7, TotalTokens: 7, TruncatedQuestions: []string{"question from alex@example.com"}}
	entry.TokenUsageParsed = usage
	stripAtAFullLimit(t, p, entry)
	if usage.TruncatedQuestions == nil {
		t.Error("the strip changed the usage the row shared")
	}
	got, err := p.store.FindByID(context.Background(), "strip-redaction")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "alex@example.com") {
		t.Errorf("the stored row holds unredacted content after the strip: %s", stored)
	}
	// The JSON encoding omits these columns (json:"-").
	for name, value := range map[string]string{"InputHistory": got.InputHistory, "OutputMessage": got.OutputMessage, "RawRequest": got.RawRequest, "ContentSummary": got.ContentSummary} {
		if strings.Contains(value, "alex@example.com") {
			t.Errorf("the stored %s holds unredacted content after the strip: %q", name, value)
		}
	}
	if got.TokenUsageParsed == nil || got.TokenUsageParsed.PromptTokens != 7 {
		t.Errorf("the strip lost the usage numbers: %+v", got.TokenUsageParsed)
	}
	if got.ID != "strip-redaction" || got.Provider != "openai" || got.Model != "gpt-4o" {
		t.Errorf("the strip lost the row's identity: %q %q %q", got.ID, got.Provider, got.Model)
	}
}

// TestCapacityStrippedRowKeepsDerivedColumns: a row stripped for capacity is
// stored with the columns SerializeFields derives from its small parsed
// sources: governance memberships, tool call names, routing engines, cached
// tokens, the cost split and batch debug.
func TestCapacityStrippedRowKeepsDerivedColumns(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	entry := makeTestLog("strip-derived")
	entry.Status = "success"
	entry.BudgetIDsParsed = []string{"budget-1"}
	entry.RateLimitIDsParsed = []string{"limit-1"}
	entry.TeamIDsParsed, entry.TeamNamesParsed = []string{"team-1"}, []string{"Team"}
	entry.CustomerIDsParsed, entry.CustomerNamesParsed = []string{"customer-1"}, []string{"Customer"}
	entry.BusinessUnitIDsParsed, entry.BusinessUnitNamesParsed = []string{"unit-1"}, []string{"Unit"}
	entry.ToolCallNames = []string{"lookup"}
	entry.RoutingEnginesUsed = []string{"governance"}
	entry.BatchDebugParsed = &schemas.BifrostBatchDebug{BatchID: "batch_1", Status: "completed"}
	cost := 3.0
	entry.Cost = &cost
	entry.PromptTokens, entry.CompletionTokens, entry.TotalTokens = 100, 50, 150
	entry.TokenUsageParsed = &schemas.BifrostLLMUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 90},
		Cost:                &schemas.BifrostCost{InputCost: 1, OutputCost: 1.5, AdditionalCost: 0.5, TotalCost: 3}}
	stripAtAFullLimit(t, p, entry)
	got, err := p.store.FindByID(context.Background(), "strip-derived")
	if err != nil {
		t.Fatal(err)
	}
	for column, ok := range map[string]bool{
		"budget_ids":            got.BudgetIDs != nil && strings.Contains(*got.BudgetIDs, "budget-1"),
		"rate_limit_ids":        got.RateLimitIDs != nil && strings.Contains(*got.RateLimitIDs, "limit-1"),
		"team_ids":              got.TeamIDs != nil && strings.Contains(*got.TeamIDs, "team-1"),
		"customer_ids":          got.CustomerIDs != nil && strings.Contains(*got.CustomerIDs, "customer-1"),
		"business_unit_ids":     got.BusinessUnitIDs != nil && strings.Contains(*got.BusinessUnitIDs, "unit-1"),
		"tool_call_names":       got.ToolCallNamesStr != nil && strings.Contains(*got.ToolCallNamesStr, "lookup"),
		"routing_engines_used":  got.RoutingEnginesUsedStr != nil && strings.Contains(*got.RoutingEnginesUsedStr, "governance"),
		"cached_read_tokens":    got.CachedReadTokens == 90,
		"input/output/add cost": got.InputCost == 1 && got.OutputCost == 1.5 && got.AdditionalCost == 0.5,
		"batch_debug":           strings.Contains(got.BatchDebug, "batch_1"),
	} {
		if !ok {
			t.Errorf("%s was lost by the strip", column)
		}
	}
}

// blockingWarnLogger blocks its first Warn until release is closed, after
// signalling entered; later warnings return at once.
type blockingWarnLogger struct {
	testLogger
	once             sync.Once
	entered, release chan struct{}
}

// Warn blocks the first call until release.
func (l *blockingWarnLogger) Warn(string, ...any) {
	first := false
	l.once.Do(func() { first = true; close(l.entered) })
	if first {
		<-l.release
	}
}

// TestSealDoesNotWaitForALoggerInsideAnOffer: an offer whose warning blocks
// (a stripped row's warning, written by a slow log sink) has already left the
// region the final sweep waits for, so Cleanup's seal and sweep return.
func TestSealDoesNotWaitForALoggerInsideAnOffer(t *testing.T) {
	logger := &blockingWarnLogger{entered: make(chan struct{}), release: make(chan struct{})}
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	p.logger = logger
	offered := make(chan struct{})
	go func() { defer close(offered); p.enqueueLogEntry(unsizableRow("seal-blocked-warn"), nil) }()
	t.Cleanup(func() { close(logger.release); <-offered })
	select {
	case <-logger.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the stripped row's warning never ran")
	}
	p.closed.Store(true)
	swept := make(chan struct{})
	go func() { defer close(swept); p.sealAndSweep() }()
	select {
	case <-swept:
	case <-time.After(2 * time.Second):
		t.Fatal("the seal waited for a warning inside an offer")
	}
}

// TestCapacityStripKeepsPricingInputs: a row stripped for capacity is repriced
// to the same cost as before the strip, a direct cache hit and a row with a
// guardrail judge call alike, and a stripped cache hit stays known as free, so
// the missing-cost pass does not charge it.
func TestCapacityStripKeepsPricingInputs(t *testing.T) {
	for _, kind := range []string{"direct cache hit", "guardrail judge call"} {
		t.Run(kind, func(t *testing.T) {
			var costs [2]float64
			for i, strip := range []bool{false, true} {
				p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
				p.pricingManager = newTestPricingManager(t)
				e := makeTestLog("pricing-inputs")
				e.Status, e.Object, e.Provider, e.Model = "success", "chat.completion", "openai", "gpt-4o"
				e.TokenUsageParsed = &schemas.BifrostLLMUsage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
				if kind == "direct cache hit" {
					e.CacheDebugParsed = &schemas.BifrostCacheMetadata{CacheHit: true, HitType: schemas.Ptr("direct")}
				} else {
					e.GuardrailDebugParsed = &schemas.BifrostGuardrailMetadata{
						JudgeCalls: []schemas.BifrostGuardrailJudgeCall{{JudgeProvider: "openai", JudgeModel: "gpt-4o", PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500, Reason: "judge said alex@example.com"}},
						Detections: []schemas.BifrostGuardrailDetection{{Phase: "input", RuleName: "pii"}},
					}
				}
				if strip {
					stripAtAFullLimit(t, p, e)
				} else {
					p.enqueueLogEntry(e, nil)
					drainAndWrite(p)
				}
				got, err := p.store.FindByID(context.Background(), "pricing-inputs")
				if err != nil {
					t.Fatal(err)
				}
				if costs[i], err = p.calculateCostForLog(got); err != nil {
					t.Fatal(err)
				}
				if !strip && kind == "guardrail judge call" {
					// Control: the same row without its judge call must price lower.
					control := *got
					control.GuardrailDebugParsed, control.GuardrailDebug = nil, ""
					base, err := p.calculateCostForLog(&control)
					if err != nil {
						t.Fatal(err)
					}
					if costs[i] <= base {
						t.Fatalf("the judge call adds nothing to the price: %v with it, %v without", costs[i], base)
					}
				}
				if strip && kind == "direct cache hit" && !isKnownZeroCostLog(got) {
					t.Fatal("a stripped direct cache hit must stay known as free")
				}
				if strip && kind == "guardrail judge call" {
					if g := got.GuardrailDebugParsed; g == nil || len(g.Detections) != 0 || len(g.JudgeCalls) != 1 || g.JudgeCalls[0].Reason != "" {
						t.Fatalf("the stripped row must keep only the judge calls' pricing fields: %+v", g)
					}
				}
			}
			if costs[0] != costs[1] {
				t.Fatalf("repriced %v before the strip and %v after it", costs[0], costs[1])
			}
		})
	}
}

// TestKeptColumnGrowthAtAFullLimitIsCharged: when kept columns of a parked row
// grow and no room is left after the strip, the growth is charged anyway, so
// the recorded charge always equals a fresh walk of what the row holds.
func TestKeptColumnGrowthAtAFullLimitIsCharged(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 4)
	entry := makeTestLog("kept-growth")
	row, outcome := p.parkRow(entry, nil)
	if outcome != admitQueued {
		t.Fatalf("parked outcome %v", outcome)
	}
	filler, fillerCharge := rowCharging(t, "kept-growth-filler", int(minWriterQueueMaxBytes-p.writerCounters().ChargedBytes)/2-(8<<10))
	p.enqueueLogEntry(filler, nil)
	if len(p.writeQueue) != 1 {
		t.Fatal("the filler must be admitted")
	}
	session := strings.Repeat("s", 64<<10) // a kept column that grew past the room left
	entry.SessionID = &session
	entry.PluginLogs = strings.Repeat("l", 64<<10)
	p.writeHeldRow(row)
	if len(p.writeQueue) != 2 || p.droppedRequests.Load() != 0 {
		t.Fatalf("queued %d, dropped %d; the parked row must be written", len(p.writeQueue), p.droppedRequests.Load())
	}
	if entry.PluginLogs != "" || entry.SessionID == nil {
		t.Fatal("the strip must clear the plugin log lines and keep the session ID")
	}
	if want, _ := chargeWriteQueueEntry(&writeQueueEntry{log: entry}); row.charge != want {
		t.Fatalf("recorded charge %d, a fresh walk charges %d", row.charge, want)
	}
	if got := p.chargedBytes.Load(); got != int64(row.charge)+fillerCharge {
		t.Fatalf("charged %d, want the two rows' %d", got, int64(row.charge)+fillerCharge)
	}
}

// unsizableReplacements returns replacement data with more entries than the
// charge walk's node ceiling, so a row holding it cannot be sized.
func unsizableReplacements(secret string) *schemas.RedactionData {
	replacements := make(map[string]string, chargeDynamicNodes+2)
	for i := 0; i <= chargeDynamicNodes; i++ {
		replacements[fmt.Sprintf("k%d", i)] = "v"
	}
	replacements[secret] = "[REDACTED]"
	return &schemas.RedactionData{LiteralReplacements: schemas.RedactionMapsByPhase{Input: replacements, Output: replacements}}
}

// TestUnsizableRedactionClearsEverySummarySource: when a row's redaction data
// cannot be sized, the strip clears the whole content list, so a protected
// value held only in a source the store rebuilds the content summary from
// (rerank documents, OCR pages, a transcription, a video edit prompt) is
// nowhere in the stored row.
func TestUnsizableRedactionClearsEverySummarySource(t *testing.T) {
	cases := map[string]func(row *logstore.Log, secret string){
		"rerank document": func(row *logstore.Log, secret string) {
			row.RerankOutputParsed = []schemas.RerankResult{{Index: 0, Document: &schemas.RerankDocument{Text: "doc " + secret}}}
		},
		"ocr markdown": func(row *logstore.Log, secret string) {
			row.OCROutputParsed = &schemas.BifrostOCRResponse{Model: "ocr", Pages: []schemas.OCRPage{{Markdown: "page " + secret}}}
		},
		"transcription text": func(row *logstore.Log, secret string) {
			row.TranscriptionOutputParsed = &schemas.BifrostTranscriptionResponse{Text: "said " + secret}
		},
		"video edit prompt": func(row *logstore.Log, secret string) {
			row.VideoEditInputParsed = &schemas.VideoEditInput{Prompt: "edit " + secret}
		},
	}
	for name, seed := range cases {
		t.Run(name, func(t *testing.T) {
			p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
			secret := "protected-" + strings.ReplaceAll(name, " ", "-")
			row := makeTestLog("summary-source-" + strings.ReplaceAll(name, " ", "-"))
			seed(row, secret)
			row.RedactionData = unsizableReplacements(secret)
			p.enqueueLogEntry(row, nil)
			if len(p.writeQueue) != 1 {
				t.Fatal("the row must be admitted without what could not be sized")
			}
			drainAndWrite(p)
			got, err := p.store.FindByID(context.Background(), row.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(stored), secret) || strings.Contains(got.ContentSummary, secret) {
				t.Fatalf("the protected value from the %s reached the stored row: summary %q", name, got.ContentSummary)
			}
		})
	}
}

// TestStrippedRedactionKeepsIdentityOnEveryRowKind: an LLM row, a partial
// update and an MCP row whose redaction data cannot be sized go through real
// admission and the store without any of their protected input, output or
// summary values, and keep their identity and attribution.
func TestStrippedRedactionKeepsIdentityOnEveryRowKind(t *testing.T) {
	text := func(s string) *schemas.ChatMessageContent { return &schemas.ChatMessageContent{ContentStr: &s} }
	noSecret := func(t *testing.T, row any, secrets ...string) {
		t.Helper()
		stored, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range secrets {
			if strings.Contains(string(stored), secret) {
				t.Errorf("%s reached the stored row", secret)
			}
		}
	}
	t.Run("log insert", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
		row := makeTestLog("privacy-insert")
		row.Status, row.Provider, row.Model = "success", "openai", "gpt-4o"
		vk := "vk-privacy"
		row.VirtualKeyID = &vk
		row.TeamIDsParsed = []string{"team-privacy"}
		row.InputHistoryParsed = []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: text("input-secret")}}
		row.OutputMessageParsed = &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: text("output-secret")}
		row.RerankOutputParsed = []schemas.RerankResult{{Document: &schemas.RerankDocument{Text: "summary-secret"}}}
		row.RedactionData = unsizableReplacements("input-secret")
		p.enqueueLogEntry(row, nil)
		drainAndWrite(p)
		got, err := p.store.FindByID(context.Background(), "privacy-insert")
		if err != nil {
			t.Fatal(err)
		}
		noSecret(t, got, "input-secret", "output-secret", "summary-secret")
		if got.Status != "success" || got.Provider != "openai" || got.Model != "gpt-4o" || got.VirtualKeyID == nil || *got.VirtualKeyID != vk ||
			got.TeamIDs == nil || !strings.Contains(*got.TeamIDs, "team-privacy") {
			t.Fatalf("identity or attribution lost: status %q provider %q model %q vk %v teams %v", got.Status, got.Provider, got.Model, got.VirtualKeyID, got.TeamIDs)
		}
	})
	t.Run("partial update", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
		base := makeTestLog("privacy-update")
		base.Status = "processing"
		if err := p.store.Create(context.Background(), base); err != nil {
			t.Fatal(err)
		}
		update := &logstore.Log{ID: "privacy-update", Status: "success",
			OutputMessageParsed: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: text("update-output-secret")},
			RedactionData:       unsizableReplacements("update-output-secret")}
		p.enqueueLogUpdate(update, nil)
		drainAndWrite(p)
		got, err := p.store.FindByID(context.Background(), "privacy-update")
		if err != nil {
			t.Fatal(err)
		}
		noSecret(t, got, "update-output-secret")
		if got.Status != "success" {
			t.Fatalf("status %q, want the update's status applied", got.Status)
		}
	})
	t.Run("MCP row", func(t *testing.T) {
		p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
		row := &logstore.MCPToolLog{ID: "privacy-mcp", RequestID: "req-privacy-mcp", ToolName: "lookup", ServerLabel: "local", Status: "success",
			Timestamp: time.Now().UTC(), CreatedAt: time.Now().UTC(),
			ArgumentsParsed: map[string]any{"q": "mcp-arg-secret"}, ResultParsed: map[string]any{"r": "mcp-result-secret"},
			RedactionData: unsizableReplacements("mcp-arg-secret")}
		p.enqueueMCPToolLogEntry(row, nil)
		drainAndWrite(p)
		got, err := p.store.FindMCPToolLog(context.Background(), "privacy-mcp")
		if err != nil {
			t.Fatal(err)
		}
		noSecret(t, got, "mcp-arg-secret", "mcp-result-secret")
		if got.ToolName != "lookup" || got.ServerLabel != "local" || got.RequestID != "req-privacy-mcp" || got.Status != "success" {
			t.Fatalf("identity lost: %q %q %q %q", got.ToolName, got.ServerLabel, got.RequestID, got.Status)
		}
	})
}

// TestContentSummarySourcesAreClearedWithRedactionData: every field the store
// rebuilds a content summary from (BuildContentSummary, BuildInputContentSummary)
// is in the content list a strip clears with redaction data, so a summary
// cannot be rebuilt from content the redaction no longer covers.
func TestContentSummarySourcesAreClearedWithRedactionData(t *testing.T) {
	cleared := map[string]bool{}
	for _, name := range capacityClearedLogFields {
		cleared[name] = true
	}
	for _, name := range []string{
		"InputHistoryParsed", "ResponsesInputHistoryParsed", "OutputMessageParsed", "ResponsesOutputParsed",
		"EmbeddingInputParsed", "SpeechInputParsed", "ImageGenerationInputParsed", "ImageEditInputParsed",
		"VideoGenerationInputParsed", "VideoEditInputParsed", "RerankOutputParsed", "OCROutputParsed",
		"TranscriptionOutputParsed", "ErrorDetailsParsed", "ContentSummary",
	} {
		if !cleared[name] {
			t.Errorf("%s is a content summary source but the strip keeps it", name)
		}
	}
}

// TestUnsizableRedactionDataTakesItsContentWithIt: a row whose redaction data
// cannot be sized (more replacements than the node ceiling) loses that data
// and, in the same step, every content column it applies to, short ones
// included, so nothing it would have redacted reaches the store.
func TestUnsizableRedactionDataTakesItsContentWithIt(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	replacements := make(map[string]string, chargeDynamicNodes+1)
	for i := 0; i <= chargeDynamicNodes; i++ {
		replacements[fmt.Sprintf("k%d", i)] = "v"
	}
	replacements["alex@example.com"] = "[EMAIL]"
	row := makeTestLog("redaction-unsizable")
	row.RawRequest = "short secret alex@example.com"
	row.ContentSummary = "alex@example.com asked"
	row.RedactionData = &schemas.RedactionData{LiteralReplacements: schemas.RedactionMapsByPhase{Input: replacements}}
	p.enqueueLogEntry(row, nil)
	if len(p.writeQueue) != 1 {
		t.Fatal("the row must be admitted without what could not be sized")
	}
	drainAndWrite(p)
	got, err := p.store.FindByID(context.Background(), "redaction-unsizable")
	if err != nil {
		t.Fatal(err)
	}
	for column, value := range map[string]string{"raw_request": got.RawRequest, "content_summary": got.ContentSummary, "input_history": got.InputHistory} {
		if strings.Contains(value, "alex@example.com") {
			t.Errorf("%s holds unredacted content after its redaction data was stripped: %q", column, value)
		}
	}
}

// TestRedactedColumnsAreClearedWithTheirRedactionData: the columns the store's
// redaction wrapper applies RedactionData to, and the redaction data itself,
// are all cleared by a capacity strip, so the two lists cannot drift apart and
// leave content without the redaction meant for it.
func TestRedactedColumnsAreClearedWithTheirRedactionData(t *testing.T) {
	cleared := map[string]bool{}
	for _, name := range capacityClearedLogFields {
		cleared[name] = true
	}
	for _, name := range append(append([]string{}, redactedLogFields...), redactionLogFields...) {
		if !cleared[name] {
			t.Errorf("%s is redacted content or redaction data but a capacity strip keeps it", name)
		}
	}
}

// TestGuardrailResultCompletedBeforeRegistration: a result that landed before
// the row was parked writes the row at once, charged once and released once.
func TestGuardrailResultCompletedBeforeRegistration(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	deferred := schemas.NewDeferredGuardrailResult()
	metadata, redaction := monitorGuardrailResult()
	deferred.Complete(metadata, redaction, nil)
	ctx.SetValue(schemas.BifrostContextKeyDeferredGuardrail, deferred)
	p.storeOrEnqueueEntry(ctx, &logstore.Log{ID: "early-result"}, nil)
	if len(p.writeQueue) != 1 {
		t.Fatalf("expected the row queued at once, got %d", len(p.writeQueue))
	}
	drainAndWrite(p)
	if got := p.writerCounters().ChargedBytes; got != 0 {
		t.Fatalf("charged bytes after write = %d", got)
	}
}

// TestHeldRowsReleasedAfterClosedAreWrittenAtAFullLimit: shutdown releases
// held rows to the queue even when the limit is full; only sealing refuses.
func TestHeldRowsReleasedAfterClosedAreWrittenAtAFullLimit(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 16)
	deferredGuardrailRow(t, p)
	filler, _ := rowCharging(t, "held-filler", int(minWriterQueueMaxBytes)/2-(16<<10))
	p.enqueueLogEntry(filler, nil)
	p.closed.Store(true)
	p.releaseHeldGuardrailRows()
	if len(p.writeQueue) != 2 {
		t.Fatalf("the released row must be queued, queued %d", len(p.writeQueue))
	}
}

// TestSealAndSweepCountsLateEntries: entries left in the channel or the
// parked-row map after the drain are counted as dropped when Cleanup seals,
// and their charge is released.
func TestSealAndSweepCountsLateEntries(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
	row, _ := rowCharging(t, "late-queued", 16<<10)
	p.enqueueLogEntry(row, nil)
	deferredGuardrailRow(t, p)
	p.closed.Store(true)
	p.sealAndSweep()
	if got := p.droppedRequests.Load(); got != 2 {
		t.Fatalf("dropped_requests = %d, want the 2 late entries", got)
	}
	if got := p.writerCounters().ChargedBytes; got != 0 {
		t.Fatalf("charged bytes after the sweep = %d", got)
	}
	p.enqueueLogEntry(makeTestLog("after-seal"), nil)
	if len(p.writeQueue) != 0 {
		t.Fatal("nothing is accepted after sealing")
	}
}

// TestBatchByteTargetIsAQuarterOfTheLimitAtMost: batches close at
// min(max_batch_bytes, write_queue_max_bytes/4) charged bytes.
func TestBatchByteTargetIsAQuarterOfTheLimitAtMost(t *testing.T) {
	for _, c := range []struct{ maxBatch, limit, want int64 }{
		{300 << 20, 256 << 20, 64 << 20},
		{8 << 20, 256 << 20, 8 << 20},
		{300 << 20, 1 << 20, 256 << 10},
	} {
		p := limitedPlugin(t, newTestStore(t), c.limit, 1)
		p.writerConfig.MaxBatchBytes = int(c.maxBatch)
		if got := int64(p.batchByteTarget()); got != c.want {
			t.Errorf("max_batch_bytes %d, limit %d: target %d, want %d", c.maxBatch, c.limit, got, c.want)
		}
	}
}

// TestCompetingProducersNeverExceedTheLimit: producers on many goroutines,
// every kind, never take the charge past the limit; every refusal is counted.
// Run with -race.
func TestCompetingProducersNeverExceedTheLimit(t *testing.T) {
	const limit = 4 << 20
	p := limitedPlugin(t, newTestStore(t), limit, 100000)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				id := fmt.Sprintf("compete-%d-%d", g, i)
				switch i % 4 {
				case 0:
					row := makeTestLog(id)
					row.InputHistory = bigText(8 << 10)
					p.enqueueLogEntry(row, nil)
				case 1:
					p.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: id, Result: bigText(8 << 10)}, nil)
				case 2:
					p.enqueueLogUpdate(&logstore.Log{ID: id, OutputMessage: bigText(8 << 10)}, nil)
				default:
					p.enqueueEndpointLogEntry(&logstore.RelayLog{ID: id, PluginLogs: bigText(8 << 10)})
				}
			}
		}(g)
	}
	wg.Wait()
	c := p.writerCounters()
	if c.ChargedBytesHighWater > limit || c.ChargedBytes > limit {
		t.Fatalf("charge reached %d (high water %d), limit %d", c.ChargedBytes, c.ChargedBytesHighWater, limit)
	}
	if int64(len(p.writeQueue))+c.RefusedCapacity != 1600 || p.droppedRequests.Load() != c.RefusedCapacity {
		t.Fatalf("queued %d + refused %d != 1600 sent, or dropped %d != refused", len(p.writeQueue), c.RefusedCapacity, p.droppedRequests.Load())
	}
}

// TestBlockedSubscriberDoesNotStopWritesOrExceedItsShare: a subscriber that
// never returns does not stop rows being written; the callbacks waiting on it
// hold at most one eighth of the limit, the rest are shed and counted, and a
// shed callback is not a lost row.
func TestBlockedSubscriberDoesNotStopWritesOrExceedItsShare(t *testing.T) {
	store := newTestStore(t)
	p := limitedPlugin(t, store, minWriterQueueMaxBytes, 1000)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	var peak atomic.Int64
	callback := func(*logstore.Log) { <-block }
	for round := 0; round < 20; round++ {
		for i := 0; i < 5; i++ {
			row, _ := rowCharging(t, fmt.Sprintf("blocked-%d-%d", round, i), 8<<10)
			p.enqueueLogEntry(row, callback)
		}
		drainAndWrite(p)
		if c := p.callbackChargedBytes(); c > peak.Load() {
			peak.Store(c)
		}
		if c := p.chargedBytes.Load(); c > minWriterQueueMaxBytes {
			t.Fatalf("round %d: the writer holds %d charged bytes, limit %d", round, c, minWriterQueueMaxBytes)
		}
	}
	if got := p.writerCounters().RefusedCapacity; got != 0 {
		t.Fatalf("%d rows refused at the byte limit: callback-held charge must stay within its share", got)
	}
	if got := countLogs(t, store); got != 100 {
		t.Fatalf("rows written with a blocked subscriber = %d, want 100", got)
	}
	if peak.Load() > minWriterQueueMaxBytes/8 {
		t.Fatalf("callbacks held %d bytes, share is %d", peak.Load(), minWriterQueueMaxBytes/8)
	}
	if p.writerCounters().ShedCallbacks == 0 {
		t.Fatal("callbacks past the share must be shed and counted")
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("a shed callback is not a lost row, dropped %d", got)
	}
}

// TestCallbackPanicLogsNoPanicValue: a subscriber that panics with a value
// holding request content is recovered and logged with a fixed message, and its
// charge is released.
func TestCallbackPanicLogsNoPanicValue(t *testing.T) {
	const secret = "sk-callback-secret-value"
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	warnings := &warningLogger{}
	p.logger = warnings
	p.enqueueLogEntry(makeTestLog("panicking-callback"), func(*logstore.Log) { panic(secret) })
	drainAndWrite(p)
	waitFor(t, "the callback's charge released", func() bool { return p.chargedBytes.Load() == 0 })
	got := warnings.all()
	if len(got) != 1 {
		t.Fatalf("warnings = %q, want one for the panic", got)
	}
	if strings.Contains(got[0], secret) {
		t.Fatalf("the warning carries the panic value: %q", got[0])
	}
}

// TestShutdownShedsWaitingCallbacks: callbacks still waiting behind a blocked
// subscriber when the plugin shuts down are shed and counted, and their
// charge is released; only the running one keeps its charge until it returns.
func TestShutdownShedsWaitingCallbacks(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 8)
	p.writerConfig.BatchInterval = "5ms"
	p.done = make(chan struct{})
	entered, unblock := make(chan struct{}, 4), make(chan struct{})
	callback := func(*logstore.Log) { entered <- struct{}{}; <-unblock }
	for i := 0; i < 3; i++ {
		p.enqueueLogEntry(makeTestLog(fmt.Sprintf("waiting-callback-%d", i)), callback)
	}
	// The three rows are the same size, so each carries a third of the total.
	all := p.chargedBytes.Load()
	running := all / 3
	release := sync.OnceFunc(func() { close(unblock) })
	stop := runBatchWriter(p)
	t.Cleanup(func() { release(); stop() }) // stop returns at once after Cleanup stopped the writer
	waitForSignal(t, entered, "the first callback")
	waitFor(t, "all three callbacks submitted", func() bool { return p.callbackChargedBytes() == all })
	cleaned := make(chan struct{})
	go func() { _ = p.Cleanup(); close(cleaned) }()
	select {
	case <-cleaned:
	case <-time.After(callbackShutdownGrace + 10*time.Second):
		t.Fatal("Cleanup waited on a blocked subscriber past its grace")
	}
	if got := p.writerCounters().ShedCallbacks; got != 2 {
		t.Fatalf("shed %d callbacks, want the 2 waiting", got)
	}
	if got := p.chargedBytes.Load(); got != running {
		t.Fatalf("charged %d after shutdown, want only the running callback's charge %d", got, running)
	}
	release()
	waitFor(t, "the running callback's charge released", func() bool { return p.chargedBytes.Load() == 0 && p.callbackChargedBytes() == 0 })
}

// TestCallbacksKeepTheirOrderAcrossBatches: one worker runs callbacks, so a
// subscriber sees rows in write order across batches.
func TestCallbacksKeepTheirOrderAcrossBatches(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 16)
	var mu sync.Mutex
	var seen []string
	callback := func(l *logstore.Log) { mu.Lock(); seen = append(seen, l.ID); mu.Unlock() }
	var want []string
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("order-%02d", i)
		want = append(want, id)
		p.enqueueLogEntry(makeTestLog(id), callback)
		drainAndWrite(p)
	}
	waitFor(t, "every callback", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) == 50 })
	mu.Lock()
	defer mu.Unlock()
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("callback %d saw %s, want %s (order %v)", i, seen[i], want[i], seen)
		}
	}
}

// fakeWriterClock is a monotonic clock whose Sleep advances it at once and
// records each pause; onSleep, when set, runs before the pause is applied.
type fakeWriterClock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  []time.Duration
	onSleep func(d time.Duration)
}

// Now returns the fake time.
func (c *fakeWriterClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

// Sleep records d and advances the clock by it, or returns ctx's error.
func (c *fakeWriterClock) Sleep(ctx context.Context, d time.Duration) error {
	if c.onSleep != nil {
		c.onSleep(d)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

// advance moves the fake clock forward by d.
func (c *fakeWriterClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

// pauses returns the recorded pauses.
func (c *fakeWriterClock) pauses() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// pacedPlugin returns a plugin on store with the fake clock installed.
func pacedPlugin(t *testing.T, store logstore.LogStore) (*LoggerPlugin, *fakeWriterClock) {
	t.Helper()
	p := limitedPlugin(t, store, 256<<20, 1000)
	clock := &fakeWriterClock{now: time.Unix(1_800_000_000, 0)}
	p.setWriterClock(clock)
	return p, clock
}

// midFallbackStore rejects every insert of more than one row with a row-level
// error and refuses the one-row calls numbered failFrom to failTo with a
// transient error. It counts calls made without a deadline.
type midFallbackStore struct {
	logstore.LogStore
	mu               sync.Mutex
	calls, noDL      int
	failFrom, failTo int
}

// BatchCreateIfNotExists rejects batches and refuses the numbered calls.
func (s *midFallbackStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	s.calls++
	call := s.calls
	if _, ok := ctx.Deadline(); !ok {
		s.noDL++
	}
	s.mu.Unlock()
	if len(entries) > 1 {
		return errors.New("bad row")
	}
	if call >= s.failFrom && call <= s.failTo {
		return fmt.Errorf("write logs: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestPerRowFallbackRetriesTransientFailuresPaced: when a row-level error
// sends a batch to the per-row fallback and the store then fails
// transiently, every row is retried paced under the call cap, and written
// once the store is back; a written row resets the backoff.
func TestPerRowFallbackRetriesTransientFailuresPaced(t *testing.T) {
	store := &midFallbackStore{LogStore: newTestStore(t), failFrom: 12, failTo: 21}
	p, clock := pacedPlugin(t, store)
	for i := 0; i < 100; i++ {
		p.enqueueLogEntry(makeTestLog(fmt.Sprintf("fallback-%d", i)), nil)
	}
	drainAndWrite(p)
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d rows, want 0: the store came back well within retention", got)
	}
	if got := countLogs(t, store.LogStore); got != 100 {
		t.Fatalf("wrote %d rows, want 100", got)
	}
	if store.noDL != 0 {
		t.Fatalf("%d store calls ran without a deadline", store.noDL)
	}
	if p.pacer.step != 0 {
		t.Fatalf("backoff step %s after the store recovered, want reset", p.pacer.step)
	}
	// Ten failing calls, each followed by a pause doubling from the first step.
	pauses := clock.pauses()
	if len(pauses) != 10 {
		t.Fatalf("%d pauses, want one after each of the 10 transient failures: %v", len(pauses), pauses)
	}
	requireBackoffSteps(t, pauses)
}

// flakySearchStore fails the first fails searches with a refused connection
// and counts searches made without a deadline.
type flakySearchStore struct {
	logstore.LogStore
	fails, calls, noDL int
}

// SearchLogs fails the first searches transiently.
func (s *flakySearchStore) SearchLogs(ctx context.Context, filters logstore.SearchFilters, pagination logstore.PaginationOptions) (*logstore.SearchResult, error) {
	s.calls++
	if _, ok := ctx.Deadline(); !ok {
		s.noDL++
	}
	if s.calls <= s.fails {
		return nil, fmt.Errorf("search: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}
	return s.LogStore.SearchLogs(ctx, filters, pagination)
}

// TestRealtimeCorrectionGoesThroughWriterRecovery: a transcript correction
// whose store call fails transiently is sent to the back of the queue, under
// the call cap and without the writer waiting, and applied on a later attempt
// once the store is back; one whose batch is cancelled is handed back to the
// drain instead of being dropped.
func TestRealtimeCorrectionGoesThroughWriterRecovery(t *testing.T) {
	store := &flakySearchStore{LogStore: newTestStore(t), fails: 2}
	p, clock := pacedPlugin(t, store)
	turn := realtimeTranscriptFixture(t, p, "connection-flaky", "turn-flaky", false)
	if err := store.LogStore.BatchCreateIfNotExists(context.Background(), []*logstore.Log{turn}); err != nil {
		t.Fatal(err)
	}
	p.EnqueueRealtimeTranscript("connection-flaky", time.Now().Add(-time.Hour), "first", "late words", "")
	for attempt := 0; len(p.writeQueue) > 0; attempt++ {
		if attempt == realtimeRequeueAttempts {
			t.Fatalf("the correction is still queued after %d attempts", attempt)
		}
		clock.advance(time.Second) // past the correction's backoff, which the writer spaces its retries by
		if left := p.processBatch(context.Background(), []*writeQueueEntry{<-p.writeQueue}); len(left) != 0 {
			t.Fatalf("handed back %d entries", len(left))
		}
	}
	got, err := store.LogStore.FindByID(context.Background(), turn.ID)
	if err != nil || !strings.Contains(got.InputHistory, "late words") {
		t.Fatalf("correction not applied after transient failures (err %v)", err)
	}
	if p.droppedRequests.Load() != 0 || store.noDL != 0 || len(clock.pauses()) != 0 {
		t.Fatalf("dropped %d, %d searches without a deadline, %d pauses; want 0, 0 and no waits", p.droppedRequests.Load(), store.noDL, len(clock.pauses()))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.EnqueueRealtimeTranscript("connection-flaky", time.Now().Add(-time.Hour), "second", "more words", "")
	entry := <-p.writeQueue
	if left := p.processBatch(ctx, []*writeQueueEntry{entry}); len(left) != 1 || left[0] != entry {
		t.Fatalf("a cancelled batch handed back %d entries, want the correction", len(left))
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatal("a correction interrupted by cancellation was counted as dropped")
	}
}

// failNTimes returns a fail function that fails the first n calls with a
// refused connection.
func failNTimes(n int32) func(int) error {
	var calls atomic.Int32
	return func(int) error {
		if calls.Add(1) <= n {
			return fmt.Errorf("write logs: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
		}
		return nil
	}
}

// requireBackoffSteps checks each pause against 250ms doubling to 30s with 20% jitter.
func requireBackoffSteps(t *testing.T, pauses []time.Duration) {
	t.Helper()
	step := writeBackoffMin
	for i, d := range pauses {
		lo, hi := time.Duration(float64(step)*0.8), time.Duration(float64(step)*1.2)
		if d < lo || d > hi {
			t.Fatalf("pause %d = %s, want %s within 20%% (pauses %v)", i, d, step, pauses)
		}
		step = min(2*step, writeBackoffMax)
	}
}

// maxPacedAttempts is the most store attempts paced recovery can make for a
// row before it ages out: one, plus every pause that fits in the retention
// when each is as short as the jitter allows.
func maxPacedAttempts() int {
	attempts, elapsed, step := 1, time.Duration(0), time.Duration(0)
	for {
		if step == 0 {
			step = writeBackoffMin
		} else {
			step = min(2*step, writeBackoffMax)
		}
		elapsed += time.Duration(float64(step) * (1 - writeBackoffJitter))
		if elapsed > writeRowRetention {
			return attempts
		}
		attempts++
	}
}

// TestPacedRecoveryManyTransientFailuresLoseNothing: six transient failures and
// then a success lose no row; the pauses follow the backoff steps.
func TestPacedRecoveryManyTransientFailuresLoseNothing(t *testing.T) {
	store := &failingBatchStore{LogStore: newTestStore(t), fail: failNTimes(6)}
	p, clock := pacedPlugin(t, store)
	for i := 0; i < 10; i++ {
		p.enqueueLogEntry(makeTestLog(fmt.Sprintf("paced-%d", i)), nil)
	}
	drainAndWrite(p)
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d rows", got)
	}
	if got := countLogs(t, store.LogStore); got != 10 {
		t.Fatalf("persisted %d rows, want 10", got)
	}
	pauses := clock.pauses()
	if len(pauses) != 6 {
		t.Fatalf("expected one pause per failure, got %v", pauses)
	}
	requireBackoffSteps(t, pauses)
}

// TestRowOlderThanRetentionDroppedByAge: a row that waited in the queue longer
// than 10 minutes from admission is dropped by age before any attempt, and so
// are rows that age out while the store keeps failing; attempts stay paced.
func TestRowOlderThanRetentionDroppedByAge(t *testing.T) {
	t.Run("waited in the queue", func(t *testing.T) {
		store := &failingBatchStore{LogStore: newTestStore(t), fail: func(int) error { return nil }}
		p, clock := pacedPlugin(t, store)
		p.enqueueLogEntry(makeTestLog("aged-in-queue"), nil)
		clock.advance(writeRowRetention + time.Second)
		drainAndWrite(p)
		if len(store.sizes()) != 0 {
			t.Fatalf("an expired row must not be sent, attempts %v", store.sizes())
		}
		if p.writerCounters().DroppedByAge != 1 || p.droppedRequests.Load() != 1 {
			t.Fatalf("counters %+v, dropped %d; want one age drop", p.writerCounters(), p.droppedRequests.Load())
		}
	})
	t.Run("aged during failures", func(t *testing.T) {
		store := &failingBatchStore{LogStore: newTestStore(t), fail: failNTimes(1 << 30)}
		p, clock := pacedPlugin(t, store)
		for i := 0; i < 4; i++ {
			p.enqueueLogEntry(makeTestLog(fmt.Sprintf("aged-%d", i)), nil)
		}
		drainAndWrite(p)
		if p.writerCounters().DroppedByAge != 4 || p.droppedRequests.Load() != 4 {
			t.Fatalf("counters %+v, dropped %d; want 4 age drops", p.writerCounters(), p.droppedRequests.Load())
		}
		var waited time.Duration
		for _, d := range clock.pauses() {
			waited += d
		}
		// The last wait can be one backoff step longer than writeBackoffMax by its jitter.
		if waited > writeRowRetention+time.Duration(float64(writeBackoffMax)*(1+writeBackoffJitter)) || len(store.sizes()) > maxPacedAttempts() {
			t.Fatalf("waited %s over %d attempts; recovery must stay paced and end at retention", waited, len(store.sizes()))
		}
		if got := p.writerCounters().ChargedBytes; got != 0 {
			t.Fatalf("charged bytes after age drops = %d", got)
		}
	})
}

// deadlineRecordingStore fails its first call as if the store call cap had
// expired, recording the deadline it was given, then writes normally.
type deadlineRecordingStore struct {
	logstore.LogStore
	mu        sync.Mutex
	deadlines []time.Time // zero for a call without a deadline
	calledAt  []time.Time
}

// BatchCreateIfNotExists records ctx's deadline and when the call ran.
func (s *deadlineRecordingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	deadline, _ := ctx.Deadline()
	s.deadlines = append(s.deadlines, deadline)
	s.calledAt = append(s.calledAt, time.Now())
	first := len(s.deadlines) == 1
	s.mu.Unlock()
	if first {
		return context.DeadlineExceeded
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestStoreCallCapLeavesRowsOutstanding: each store call runs under a 60 s cap;
// when the cap expires the attempt counts as failed and its rows stay
// outstanding for the next attempt.
func TestStoreCallCapLeavesRowsOutstanding(t *testing.T) {
	store := &deadlineRecordingStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	p.enqueueLogEntry(makeTestLog("capped"), nil)
	started := time.Now()
	drainAndWrite(p)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.deadlines) != 2 {
		t.Fatalf("expected a failed and a successful attempt, got %d", len(store.deadlines))
	}
	// Each deadline is set between the start of the write and the call, so it
	// lies within the cap of both, however the test is scheduled.
	for i, deadline := range store.deadlines {
		if deadline.Before(started.Add(writeStoreCallLimit)) || deadline.After(store.calledAt[i].Add(writeStoreCallLimit)) {
			t.Fatalf("attempt %d: deadline %s, want the 60 s cap from a time between %s and %s", i+1, deadline.Format(time.StampMilli), started.Format(time.StampMilli), store.calledAt[i].Format(time.StampMilli))
		}
	}
	// The second attempt gets a deadline of its own, set after the first call.
	if !store.deadlines[1].After(store.calledAt[0].Add(writeStoreCallLimit)) {
		t.Fatalf("the second attempt's deadline %s was set before the first call ran", store.deadlines[1].Format(time.StampMilli))
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("an expired store call must not drop its rows, dropped %d", got)
	}
}

// TestBackoffPersistsAcrossBatches: while the store keeps failing, the next
// batch's first write waits for the next allowed time the previous batch set,
// instead of starting a fresh retry cycle, so attempts stay at one per backoff
// step. The first batch ends (Cleanup cancels it) right after a failure, with
// that time still ahead. The step persists too: the next batch's own failure
// waits the second step, not the first.
func TestBackoffPersistsAcrossBatches(t *testing.T) {
	var clock *fakeWriterClock
	var mu sync.Mutex
	var calls []time.Time
	failFirst := failNTimes(2)
	store := &failingBatchStore{LogStore: newTestStore(t), fail: func(size int) error {
		mu.Lock()
		calls = append(calls, clock.Now())
		mu.Unlock()
		return failFirst(size)
	}}
	p, c := pacedPlugin(t, store)
	clock = c
	ctx, cancel := context.WithCancel(context.Background())
	clock.onSleep = func(time.Duration) { cancel() }
	p.enqueueLogEntry(makeTestLog("across-a"), nil)
	if left := p.processBatch(ctx, []*writeQueueEntry{<-p.writeQueue}); len(left) != 1 {
		t.Fatalf("handed back %d entries, want the failed row", len(left))
	}
	next := p.pacer.nextAllowed
	if !next.After(clock.Now()) {
		t.Fatalf("next allowed %s is not after now %s", next, clock.Now())
	}
	clock.onSleep = nil
	p.enqueueLogEntry(makeTestLog("across-b"), nil)
	if left := p.processBatch(context.Background(), []*writeQueueEntry{<-p.writeQueue}); len(left) != 0 {
		t.Fatalf("handed back %d entries", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("store calls at %v, want one in the first batch and two in the next", calls)
	}
	if calls[1].Before(next) {
		t.Fatalf("the next batch's first store call ran at %s, before the next allowed time %s", calls[1], next)
	}
	if gap := calls[2].Sub(calls[1]); float64(gap) < float64(2*writeBackoffMin)*(1-writeBackoffJitter) {
		t.Fatalf("the next batch retried after %s, want the second backoff step (about %s)", gap, 2*writeBackoffMin)
	}
}

// TestParentCancellationHandsRowsToTheDrain: when Cleanup cancels the writer
// while it waits to retry, the rows not written yet are handed back for the
// drain; rows already written are not.
func TestParentCancellationHandsRowsToTheDrain(t *testing.T) {
	store := &failingBatchStore{LogStore: newTestStore(t), fail: func(int) error { return nil }, agentFail: failNTimes(1 << 30)}
	p, clock := pacedPlugin(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	clock.onSleep = func(time.Duration) { cancel() }
	p.enqueueLogEntry(makeTestLog("cancel-llm"), nil)
	p.enqueueAgentLogEntry(makeTestAgentLog("cancel-agent"))
	var batch []*writeQueueEntry
	for len(p.writeQueue) > 0 {
		batch = append(batch, <-p.writeQueue)
	}
	unwritten := p.processBatch(ctx, batch)
	if len(unwritten) != 1 || unwritten[0].agentLog == nil {
		t.Fatalf("expected only the agent row handed back, got %d entries", len(unwritten))
	}
	if _, err := store.LogStore.FindByID(context.Background(), "cancel-llm"); err != nil {
		t.Fatalf("the LLM row written before the cancellation is not stored: %v", err)
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("rows handed to the drain are not dropped, dropped %d", got)
	}
}

// relayFlakyStore confirms relay update "a" and refuses every other update
// once with a transient error before confirming it.
type relayFlakyStore struct {
	logstore.LogStore
	refused map[string]bool
}

// UpdateRelayLog confirms a, refuses the others once.
func (s *relayFlakyStore) UpdateRelayLog(ctx context.Context, id string, u map[string]any) error {
	if id == "a" || s.refused[id] {
		return nil
	}
	s.refused[id] = true
	return fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// TestRelayUpdateConfirmedResetsTheBackoff: a relay update a store call
// confirms resets the writer backoff, like any confirmed write, so the
// transient failure of the next update in the same chunk waits the first step
// again, not the step the failures before it reached.
func TestRelayUpdateConfirmedResetsTheBackoff(t *testing.T) {
	store := &relayFlakyStore{LogStore: newTestStore(t), refused: map[string]bool{}}
	p, clock := pacedPlugin(t, store)
	p.pacer.step = writeBackoffMax // the store was failing before
	for _, id := range []string{"a", "b"} {
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
	}
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	pauses := clock.pauses()
	if len(pauses) == 0 {
		t.Fatal("b's retry did not wait for the backoff")
	}
	if last := pauses[len(pauses)-1]; last > time.Duration(float64(writeBackoffMin)*(1+writeBackoffJitter)) {
		t.Fatalf("b's retry waited %s, want the first step (%s) after a's confirmed write", last, writeBackoffMin)
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d", got)
	}
}

// relayMissingStore answers ErrNotFound for every relay update: their rows
// were reaped.
type relayMissingStore struct{ logstore.LogStore }

// UpdateRelayLog reports the row missing.
func (relayMissingStore) UpdateRelayLog(context.Context, string, map[string]any) error {
	return logstore.ErrNotFound
}

// TestRelayChunkOfMissingRowsKeepsTheBackoff: a chunk whose relay updates all
// find their rows gone wrote nothing, so the writer's backoff stays where the
// failures before it left it, and the entries are settled.
func TestRelayChunkOfMissingRowsKeepsTheBackoff(t *testing.T) {
	p, _ := pacedPlugin(t, relayMissingStore{LogStore: newTestStore(t)})
	p.pacer.step = writeBackoffMax // the store was failing before
	for _, id := range []string{"gone-a", "gone-b"} {
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
	}
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if p.pacer.step != writeBackoffMax {
		t.Fatalf("backoff step %s after a chunk that wrote nothing, want %s kept", p.pacer.step, writeBackoffMax)
	}
	if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("charged %d, dropped %d; want both updates settled and not counted", p.chargedBytes.Load(), p.droppedRequests.Load())
	}
}

// relayMissingThenFlakyStore answers ErrNotFound for update "a" (its row was
// reaped) and refuses every other update once with a transient error.
type relayMissingThenFlakyStore struct {
	logstore.LogStore
	refused map[string]bool
}

// UpdateRelayLog reports a missing, refuses the others once.
func (s *relayMissingThenFlakyStore) UpdateRelayLog(ctx context.Context, id string, u map[string]any) error {
	if id == "a" {
		return logstore.ErrNotFound
	}
	if s.refused[id] {
		return nil
	}
	s.refused[id] = true
	return fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// TestRelayUpdateNotFoundKeepsTheBackoff: a relay update whose row is gone
// wrote nothing, so it settles its entry but leaves the writer's backoff as
// it was; the next update's transient failure waits from that step, not the
// first one.
func TestRelayUpdateNotFoundKeepsTheBackoff(t *testing.T) {
	store := &relayMissingThenFlakyStore{LogStore: newTestStore(t), refused: map[string]bool{}}
	p, clock := pacedPlugin(t, store)
	p.pacer.step = writeBackoffMax // the store was failing before
	for _, id := range []string{"a", "b"} {
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
	}
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	pauses := clock.pauses()
	if len(pauses) == 0 {
		t.Fatal("b's retry did not wait for the backoff")
	}
	if last := pauses[len(pauses)-1]; last < time.Duration(float64(writeBackoffMax)*(1-writeBackoffJitter)) {
		t.Fatalf("b's retry waited %s, want the backed-off step (%s): a missing row wrote nothing", last, writeBackoffMax)
	}
	if got := p.droppedRequests.Load(); got != 0 || p.chargedBytes.Load() != 0 {
		t.Fatalf("dropped %d, charged %d; want both updates settled", got, p.chargedBytes.Load())
	}
}

// relayScriptedStore answers each relay update call with the next error of
// script, then nil, and counts the calls.
type relayScriptedStore struct {
	logstore.LogStore
	script []error
	calls  int
}

// UpdateRelayLog returns the next scripted answer.
func (s *relayScriptedStore) UpdateRelayLog(context.Context, string, map[string]any) error {
	s.calls++
	if len(s.script) == 0 {
		return nil
	}
	err := s.script[0]
	s.script = s.script[1:]
	return err
}

// TestRelayFailureThenMissingKeepsTheLatestStep: an update that fails
// transiently and then finds its row gone wrote nothing, so the writer keeps
// the backoff step that failure reached rather than the step from before it.
func TestRelayFailureThenMissingKeepsTheLatestStep(t *testing.T) {
	transient := fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	store := &relayScriptedStore{LogStore: newTestStore(t), script: []error{transient, logstore.ErrNotFound}}
	p, _ := pacedPlugin(t, store)
	p.enqueueEndpointLogUpdate(&relayLogUpdate{id: "flaky-then-gone", updates: map[string]any{"status": "success"}})
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if store.calls != 2 {
		t.Fatalf("%d store calls, want the failure and the retry", store.calls)
	}
	if p.pacer.step != writeBackoffMin {
		t.Fatalf("backoff step %s, want %s from the failure before the missing row", p.pacer.step, writeBackoffMin)
	}
	if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("charged %d, dropped %d; want the update settled", p.chargedBytes.Load(), p.droppedRequests.Load())
	}
}

// relayPrefixThenFlakyStore writes update "first", fails "second" once
// transiently and then reports its row gone.
type relayPrefixThenFlakyStore struct {
	logstore.LogStore
	failed bool
}

// UpdateRelayLog answers as described on the type.
func (s *relayPrefixThenFlakyStore) UpdateRelayLog(_ context.Context, id string, _ map[string]any) error {
	if id == "first" {
		return nil
	}
	if !s.failed {
		s.failed = true
		return fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}
	return logstore.ErrNotFound
}

// TestRelayWriteBeforeAFailureDoesNotEraseItsStep: an update written before a
// later update fails transiently does not count once that update's retry
// finds its row gone, so the backoff keeps the failure's step.
func TestRelayWriteBeforeAFailureDoesNotEraseItsStep(t *testing.T) {
	store := &relayPrefixThenFlakyStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	for _, id := range []string{"first", "second"} {
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
	}
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if p.pacer.step != writeBackoffMin {
		t.Fatalf("backoff step %s, want %s from the failure after the written update", p.pacer.step, writeBackoffMin)
	}
	if p.chargedBytes.Load() != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("charged %d, dropped %d; want both updates settled", p.chargedBytes.Load(), p.droppedRequests.Load())
	}
}

// agentTimeoutRelayStore refuses agent inserts with a statement timeout and
// runs onRelay inside each relay insert.
type agentTimeoutRelayStore struct {
	logstore.LogStore
	onRelay func()
}

// BatchCreateAgentLogsIfNotExists fails with a statement timeout.
func (s *agentTimeoutRelayStore) BatchCreateAgentLogsIfNotExists(context.Context, []*logstore.AgentLog) ([]string, error) {
	return nil, fmt.Errorf("insert: %w", sqlStateErr("57014"))
}

// BatchCreateRelayLogsIfNotExists runs onRelay, then writes.
func (s *agentTimeoutRelayStore) BatchCreateRelayLogsIfNotExists(ctx context.Context, logs []*logstore.RelayLog) ([]string, error) {
	s.onRelay()
	return s.LogStore.BatchCreateRelayLogsIfNotExists(ctx, logs)
}

// TestAdmitReadsNothingOfAQueuedEntry: once a stripped row is queued, admit
// counts and names it from what it took before the send, so a writer that
// takes the entry at once and clears it (dropPayload) races with nothing
// (run with -race).
func TestAdmitReadsNothingOfAQueuedEntry(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 1)
	taken := make(chan struct{})
	go func() {
		defer close(taken)
		entry := <-p.writeQueue
		entry.dropPayload()
		entry.stripped, entry.capacityStripped = "", true
	}()
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	row := makeTestLog("raced")
	row.ParamsParsed = cyclic
	p.enqueueLogEntry(row, nil)
	<-taken
	if c := p.writerCounters(); c.RefusedUnsizable != 1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("counters %+v, dropped %d; want the stripped row counted once", c, p.droppedRequests.Load())
	}
}

// TestDroppedAgentRowsAreForgottenBeforeTheNextKind: an agent row dropped by
// its write is cleared from the batch before the relay rows are written, as
// the earlier kinds are.
func TestDroppedAgentRowsAreForgottenBeforeTheNextKind(t *testing.T) {
	store := &agentTimeoutRelayStore{LogStore: newTestStore(t)}
	p := limitedPlugin(t, store, 256<<20, 4)
	batch := []*writeQueueEntry{{agentLog: makeTestAgentLog("agent-dropped")}, {endpointLog: &logstore.RelayLog{ID: "relay-after", Timestamp: time.Now(), CreatedAt: time.Now()}}}
	held := true
	store.onRelay = func() { held = batch[0] != nil }
	p.processBatch(context.Background(), batch)
	if held {
		t.Fatal("the dropped agent row is still in the batch while the relay rows are written")
	}
	if p.droppedRequests.Load() != 1 {
		t.Fatalf("dropped %d, want the agent row", p.droppedRequests.Load())
	}
}

// TestRelayMissingRowDoesNotResetTheBackoffForTheNext: in the per-row
// fallback, an update whose row is gone wrote nothing, so the next update's
// transient failure advances from the backoff in effect before it.
func TestRelayMissingRowDoesNotResetTheBackoffForTheNext(t *testing.T) {
	rowLevel := errors.New("value out of range")
	transient := fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	// The batch call fails row-level; then the missing row, then the next
	// update fails once transiently and is written on its retry.
	store := &relayScriptedStore{LogStore: newTestStore(t), script: []error{rowLevel, logstore.ErrNotFound, transient}}
	p, clock := pacedPlugin(t, store)
	const before = 2 * time.Second
	p.pacer.step = before // the store was failing before
	for _, id := range []string{"missing", "next"} {
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
	}
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if len(clock.sleeps) != 1 || float64(clock.sleeps[0]) < float64(2*before)*(1-writeBackoffJitter) {
		t.Fatalf("waits %v before the retry, want one of about %s: the failure advances from %s", clock.sleeps, 2*before, before)
	}
	if p.pacer.step != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("backoff step %s, dropped %d; want the written retry to reset it and nothing dropped", p.pacer.step, p.droppedRequests.Load())
	}
}

// TestRelayPerRowConfirmedUpdateResetsTheBackoff: an update the per-row
// fallback writes is a confirmed write, so it resets the writer's backoff.
func TestRelayPerRowConfirmedUpdateResetsTheBackoff(t *testing.T) {
	rowLevel := errors.New("value out of range")
	store := &relayScriptedStore{LogStore: newTestStore(t), script: []error{rowLevel, rowLevel}}
	p, _ := pacedPlugin(t, store)
	p.pacer.step = writeBackoffMax // the store was failing before
	p.enqueueEndpointLogUpdate(&relayLogUpdate{id: "per-row", updates: map[string]any{"status": "success"}})
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if store.calls != 3 {
		t.Fatalf("%d store calls, want the batch, the single-row retry and the per-row write", store.calls)
	}
	if p.pacer.step != 0 {
		t.Fatalf("backoff step %s after the per-row write confirmed the update, want it reset", p.pacer.step)
	}
}

// migrationRecordingStore fails its first insert transiently, holds the
// migration lock until a gate probe has seen it held, and records whether the
// lock was held at each insert.
type migrationRecordingStore struct {
	logstore.LogStore
	migrating  atomic.Bool
	probedHeld atomic.Int32 // gate probes that saw the lock held
	mu         sync.Mutex
	heldAt     []bool
}

// MigrationInProgress reports the simulated migration lock and counts the
// probes that see it held.
func (s *migrationRecordingStore) MigrationInProgress(context.Context) bool {
	held := s.migrating.Load()
	if held {
		s.probedHeld.Add(1)
	}
	return held
}

// BatchCreateIfNotExists records the lock state; the first call fails and
// takes the lock, which it releases once a probe has seen it held (or after
// 10s, so a writer that never probes fails the test instead of hanging).
func (s *migrationRecordingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	s.heldAt = append(s.heldAt, s.migrating.Load())
	first := len(s.heldAt) == 1
	s.mu.Unlock()
	if first {
		s.migrating.Store(true)
		go func() {
			for deadline := time.Now().Add(10 * time.Second); s.probedHeld.Load() == 0 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			s.migrating.Store(false)
		}()
		return fmt.Errorf("write logs: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestPacedRecoveryWaitsForTheMigrationGate: a retry does not write while
// another node holds the migration lock; it resumes once the lock clears.
func TestPacedRecoveryWaitsForTheMigrationGate(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	store := &migrationRecordingStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	p.enqueueLogEntry(makeTestLog("gated-retry"), nil)
	drainAndWrite(p)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.heldAt) != 2 || store.heldAt[0] {
		t.Fatalf("writes with the lock held %v, want a failed first attempt and one retry after the lock cleared", store.heldAt)
	}
	if store.probedHeld.Load() == 0 {
		t.Fatal("the retry never probed the gate while the lock was held")
	}
	for i, held := range store.heldAt[1:] {
		if held {
			t.Fatalf("retry %d wrote while the migration lock was held", i+1)
		}
	}
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d", got)
	}
}

// gateStore reports a simulated migration lock and records, for each insert,
// whether the lock was held.
type gateStore struct {
	logstore.LogStore
	migrating atomic.Bool
	mu        sync.Mutex
	heldAt    []bool
}

// MigrationInProgress reports the simulated lock.
func (s *gateStore) MigrationInProgress(context.Context) bool { return s.migrating.Load() }

// BatchCreateIfNotExists records the lock state and writes the rows.
func (s *gateStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.mu.Lock()
	s.heldAt = append(s.heldAt, s.migrating.Load())
	s.mu.Unlock()
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestPacedWriteRechecksAfterEveryWait: a batch that waits for the backoff
// before its first attempt checks the migration gate, cancellation and its
// rows' age when the wait ends, never against the time it expects to write,
// and the drain checks age before it writes too.
func TestPacedWriteRechecksAfterEveryWait(t *testing.T) {
	t.Run("migration starting during the wait", func(t *testing.T) {
		shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
		store := &gateStore{LogStore: newTestStore(t)}
		p, clock := pacedPlugin(t, store)
		p.pacer.failed(clock.Now())
		clock.onSleep = func(time.Duration) {
			store.migrating.Store(true)
			go func() { time.Sleep(100 * time.Millisecond); store.migrating.Store(false) }()
		}
		p.enqueueLogEntry(makeTestLog("gated-first"), nil)
		drainAndWrite(p)
		store.mu.Lock()
		defer store.mu.Unlock()
		if len(store.heldAt) != 1 || store.heldAt[0] {
			t.Fatalf("writes while locked %v, want one write after the lock cleared", store.heldAt)
		}
	})
	t.Run("cancelled while waiting past retention", func(t *testing.T) {
		store := &failingBatchStore{LogStore: newTestStore(t), fail: func(int) error { return nil }}
		p, clock := pacedPlugin(t, store)
		p.pacer.step, p.pacer.nextAllowed = writeBackoffMax, clock.Now().Add(writeRowRetention+time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		clock.onSleep = func(time.Duration) { cancel() }
		p.enqueueLogEntry(makeTestLog("still-live"), nil)
		entry := <-p.writeQueue
		if left := p.processBatch(ctx, []*writeQueueEntry{entry}); len(left) != 1 {
			t.Fatalf("handed back %d entries, want the live row for the drain", len(left))
		}
		if got := p.droppedRequests.Load(); got != 0 {
			t.Fatalf("dropped %d: a row still within retention was dropped against a future time", got)
		}
	})
	t.Run("drain", func(t *testing.T) {
		store := &failingBatchStore{LogStore: newTestStore(t), fail: func(int) error { return nil }}
		p, clock := pacedPlugin(t, store)
		p.enqueueLogEntry(makeTestLog("aged-at-drain"), nil)
		clock.advance(writeRowRetention + time.Second)
		p.draining.Store(true)
		drainAndWrite(p)
		if len(store.sizes()) != 0 || p.writerCounters().DroppedByAge != 1 {
			t.Fatalf("attempts %v, counters %+v; the drain must not send an expired row", store.sizes(), p.writerCounters())
		}
	})
}

// TestPacerResetsAfterABatchIsWritten: once a batch is written after transient
// failures, the next failure starts again from the smallest step.
func TestPacerResetsAfterABatchIsWritten(t *testing.T) {
	store := &failingBatchStore{LogStore: newTestStore(t), fail: failNTimes(3)}
	p, _ := pacedPlugin(t, store)
	p.enqueueLogEntry(makeTestLog("reset-a"), nil)
	drainAndWrite(p)
	if p.pacer.step != 0 || !p.pacer.nextAllowed.IsZero() {
		t.Fatalf("pacer %+v after a written batch, want reset", p.pacer)
	}
}

// TestBackoffStepsAreJittered: the pauses of many failures at the same step
// differ from one another, so writers that failed together do not retry
// together.
func TestBackoffStepsAreJittered(t *testing.T) {
	var w writePacer
	now := time.Unix(1_800_000_000, 0)
	pauses := map[time.Duration]bool{}
	for i := 0; i < 50; i++ {
		w.succeeded()
		w.failed(now)
		pauses[w.nextAllowed.Sub(now)] = true
	}
	if len(pauses) < 2 {
		t.Fatalf("every pause was %v: no jitter", pauses)
	}
}

// TestRowAgingDuringTheMigrationWaitIsNotSent: a row that passes its retention
// while the writer waits for another node's migration lock is dropped by age,
// not sent.
func TestRowAgingDuringTheMigrationWaitIsNotSent(t *testing.T) {
	shrinkMaintenanceTimers(t, 10*time.Millisecond, time.Minute)
	store := &gateStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	p.pacer.failed(clock.Now())
	clock.onSleep = func(time.Duration) {
		store.migrating.Store(true)
		go func() {
			time.Sleep(50 * time.Millisecond)
			clock.advance(writeRowRetention + time.Minute)
			store.migrating.Store(false)
		}()
	}
	p.enqueueLogEntry(makeTestLog("aged-in-migration"), nil)
	drainAndWrite(p)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.heldAt) != 0 || p.writerCounters().DroppedByAge != 1 {
		t.Fatalf("writes %v, counters %+v; want no write and one age drop", store.heldAt, p.writerCounters())
	}
}

// nestedObjectSchema returns a JSON schema whose properties nest levels object
// levels deep; with anyOf, the innermost object is one branch of an anyOf.
func nestedObjectSchema(levels int, anyOf bool) string {
	schema := `{"type":"string","description":"leaf"}`
	for i := levels; i > 0; i-- {
		inner := schema
		if anyOf && i == levels {
			inner = `{"anyOf":[` + schema + `,{"type":"null"}]}`
		}
		schema = fmt.Sprintf(`{"type":"object","properties":{"level_%d":%s},"required":["level_%d"]}`, i, inner, i)
	}
	return schema
}

// nestedResult returns a tool result of depth pairs of nested objects and
// arrays, as a JSON document.
func nestedResult(depth int) string {
	result := `"leaf"`
	for i := depth; i > 0; i-- {
		result = fmt.Sprintf(`{"depth":%d,"children":[%s]}`, i, result)
	}
	return result
}

// assertNestedSchemasSurviveTheHooks sends a chat request and a Responses
// request whose tools carry nested schemas, and an MCP call whose result nests
// deeply, through the plugin hooks and the batch writer into store, and checks
// that parameters, tools, content and the tool result read back whole.
func assertNestedSchemasSurviveTheHooks(t *testing.T, store logstore.LogStore) {
	t.Helper()
	p, err := Init(context.Background(), &Config{Writer: &logstore.WriterConfig{BatchInterval: "10ms"}}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = p.Cleanup() }) // a failure below still stops the writer; Cleanup runs once
	const levels = 4
	schemaPlain, schemaAnyOf := nestedObjectSchema(levels, false), nestedObjectSchema(levels, true)
	newCtx := func(id string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
		return ctx
	}
	decode := func(body string, into any) {
		t.Helper()
		if err := sonic.Unmarshal([]byte(body), into); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
	}

	chatCtx := newCtx("nested-hooks-chat")
	var chatBody struct {
		Messages []schemas.ChatMessage `json:"messages"`
	}
	decode(`{"messages":[{"role":"user","content":"create the chat page"}]}`, &chatBody)
	chatParams := &schemas.ChatParameters{}
	decode(`{"temperature":0.2,"tools":[{"type":"function","function":{"name":"create_page","parameters":`+schemaPlain+`}},{"type":"function","function":{"name":"update_page","parameters":`+schemaAnyOf+`}}]}`, chatParams)
	if _, _, err := p.PreLLMHook(chatCtx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI, Model: "gpt-4o", Input: chatBody.Messages, Params: chatParams,
	}}); err != nil {
		t.Fatal(err)
	}
	var chatResp schemas.BifrostChatResponse
	decode(`{"id":"r1","model":"gpt-4o","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"chat page created"}}]}`, &chatResp)
	chatResp.ExtraFields.RequestType = schemas.ChatCompletionRequest
	chatResp.ExtraFields.Provider = schemas.OpenAI
	chatResp.ExtraFields.OriginalModelRequested = "gpt-4o"
	if _, _, err := p.PostLLMHook(chatCtx, &schemas.BifrostResponse{ChatResponse: &chatResp}, nil); err != nil {
		t.Fatal(err)
	}

	respCtx := newCtx("nested-hooks-responses")
	var respBody struct {
		Input []schemas.ResponsesMessage `json:"input"`
	}
	decode(`{"input":[{"type":"message","role":"user","content":"create the responses page"}]}`, &respBody)
	respParams := &schemas.ResponsesParameters{}
	decode(`{"temperature":0.2,"tools":[{"type":"function","name":"create_page","parameters":`+schemaPlain+`},{"type":"function","name":"update_page","parameters":`+schemaAnyOf+`}]}`, respParams)
	if _, _, err := p.PreLLMHook(respCtx, &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI, Model: "gpt-4o", Input: respBody.Input, Params: respParams,
	}}); err != nil {
		t.Fatal(err)
	}
	var responsesResp schemas.BifrostResponsesResponse
	decode(`{"id":"r2","model":"gpt-4o","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"responses page created"}]}]}`, &responsesResp)
	responsesResp.ExtraFields.RequestType = schemas.ResponsesRequest
	responsesResp.ExtraFields.Provider = schemas.OpenAI
	responsesResp.ExtraFields.OriginalModelRequested = "gpt-4o"
	if _, _, err := p.PostLLMHook(respCtx, &schemas.BifrostResponse{ResponsesResponse: &responsesResp}, nil); err != nil {
		t.Fatal(err)
	}

	const resultDepth = 40
	mcpCtx := newCtx("nested-hooks-mcp-request")
	mcpCtx.SetValue(schemas.BifrostContextKeyMCPLogID, "nested-hooks-mcp")
	toolName := "fetch_tree"
	arguments := `{"filter":` + nestedResult(8) + `}`
	if _, _, err := p.PreMCPHook(mcpCtx, &schemas.BifrostMCPRequest{RequestType: schemas.MCPRequestTypeChatToolCall, ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: arguments},
	}}); err != nil {
		t.Fatal(err)
	}
	result := nestedResult(resultDepth)
	if _, _, err := p.PostMCPHook(mcpCtx, &schemas.BifrostMCPResponse{
		ChatMessage: &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: &result}},
		ExtraFields: schemas.BifrostMCPResponseExtraFields{MCPRequestType: schemas.MCPRequestTypeChatToolCall, ClientName: "tree", ToolName: "fetch_tree"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if c := p.writerCounters(); c.RefusedUnsizable != 0 || p.droppedRequests.Load() != 0 {
		t.Fatalf("refused_unsizable %d, dropped %d; want every row stored whole", c.RefusedUnsizable, p.droppedRequests.Load())
	}

	ctx := context.Background()
	for _, want := range []struct{ id, input, output string }{
		{"nested-hooks-chat", "create the chat page", "chat page created"},
		{"nested-hooks-responses", "create the responses page", "responses page created"},
	} {
		got, err := store.FindByID(ctx, want.id)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", want.id, err)
		}
		for column, value := range map[string]string{"params": got.Params, "tools": got.Tools} {
			if !strings.Contains(value, "create_page") || !strings.Contains(value, "update_page") || !strings.Contains(value, "anyOf") ||
				strings.Count(value, `"properties"`) != 2*levels || !strings.Contains(value, "level_4") {
				t.Fatalf("%s: stored %s %q, want both tool schemas with every level", want.id, column, value)
			}
		}
		if !strings.Contains(got.Params, `"temperature":0.2`) {
			t.Fatalf("%s: stored params %q, want the temperature", want.id, got.Params)
		}
		content := got.InputHistory + got.ResponsesInputHistory + got.OutputMessage + got.ResponsesOutput
		if !strings.Contains(content, want.input) || !strings.Contains(content, want.output) {
			t.Fatalf("%s: stored content %q, want the request and the reply", want.id, content)
		}
	}

	mcpRow, err := store.FindMCPToolLog(ctx, "nested-hooks-mcp")
	if err != nil {
		t.Fatalf("FindMCPToolLog: %v", err)
	}
	var wantResult, wantArguments any
	decode(result, &wantResult)
	decode(arguments, &wantArguments)
	if !reflect.DeepEqual(mcpRow.ResultParsed, wantResult) {
		t.Fatalf("stored tool result %#v, want the %d-level result", mcpRow.ResultParsed, resultDepth)
	}
	gotArguments := mcpRow.ArgumentsParsed
	if raw, ok := gotArguments.(string); ok {
		decode(raw, &gotArguments)
	}
	if !reflect.DeepEqual(gotArguments, wantArguments) {
		t.Fatalf("stored tool arguments %#v, want the nested arguments", mcpRow.ArgumentsParsed)
	}
}

// TestNestedToolSchemasSurviveTheHooksIntoTheStore: requests whose tools nest
// object schemas, and a tool result that nests deeply, are stored whole when
// they go through the hooks and the batch writer into SQLite.
func TestNestedToolSchemasSurviveTheHooksIntoTheStore(t *testing.T) {
	assertNestedSchemasSurviveTheHooks(t, newTestStore(t))
}

// TestReportedHighWaterIsNeverBelowTheReportedCharge: a reservation that
// raised the charge but has not yet raised the high-water mark (the two are
// separate atomics) still shows a high-water mark at least the charge one
// response reports.
func TestReportedHighWaterIsNeverBelowTheReportedCharge(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), 256<<20, 4)
	p.chargedBytes.Store(5000) // the charge moved; noteHighWater has not run yet
	p.admissionStats.chargedHighWater.Store(3000)
	manager := &PluginLogManager{plugin: p}
	got := manager.GetWriterCounters(context.Background())
	if got["charged_bytes_high_water"] < got["charged_bytes"] {
		t.Fatalf("high water %d below the charge %d in one response", got["charged_bytes_high_water"], got["charged_bytes"])
	}
	// The peak one report showed is never lower in a later one, after the
	// charge it saw was released.
	p.chargedBytes.Store(1000)
	if later := manager.GetWriterCounters(context.Background()); later["charged_bytes_high_water"] < got["charged_bytes_high_water"] {
		t.Fatalf("high water fell from %d to %d between two reports", got["charged_bytes_high_water"], later["charged_bytes_high_water"])
	}
}

// TestWriterCountersReportedThroughLogManager: the log manager hands the
// handler every counter under its response field name.
func TestWriterCountersReportedThroughLogManager(t *testing.T) {
	p := limitedPlugin(t, newTestStore(t), minWriterQueueMaxBytes, 16)
	// A relay row whose plugin log lines alone, which no strip clears, pass the limit is refused.
	relay := &logstore.RelayLog{ID: "counted-oversize", PluginLogs: bigText(int(minWriterQueueMaxBytes))}
	oversize := int64(chargeOf(&writeQueueEntry{endpointLog: relay}))
	p.enqueueEndpointLogEntry(relay)
	manager := &PluginLogManager{plugin: p}
	if got := manager.GetWriterCounters(context.Background()); got["charged_bytes"] != 0 || got["charged_bytes_high_water"] != 0 {
		t.Fatalf("charged bytes %d, high water %d after a refused row, want 0", got["charged_bytes"], got["charged_bytes_high_water"])
	}
	admitted, charge := rowCharging(t, "counted-admitted", 4<<10)
	p.enqueueLogEntry(admitted, nil)
	if got := manager.GetWriterCounters(context.Background()); got["charged_bytes"] != charge || got["charged_bytes_high_water"] != charge {
		t.Fatalf("charged bytes %d, high water %d with one row queued, want its charge %d", got["charged_bytes"], got["charged_bytes_high_water"], charge)
	}
	drainAndWrite(p)
	got := manager.GetWriterCounters(context.Background())
	if got["charged_bytes"] != 0 || got["charged_bytes_high_water"] != charge {
		t.Fatalf("charged bytes %d, high water %d once the row was written, want 0 and %d", got["charged_bytes"], got["charged_bytes_high_water"], charge)
	}
	for _, field := range []string{"refused_capacity", "refused_capacity_bytes", "refused_oversize", "refused_oversize_bytes", "refused_unsizable", "refused_unsizable_bytes", "dropped_by_age", "shed_callbacks", "stripped_for_capacity", "charged_bytes", "charged_bytes_high_water"} {
		if _, ok := got[field]; !ok {
			t.Errorf("GetWriterCounters lacks %s", field)
		}
	}
	if got["refused_oversize"] != 1 || got["refused_oversize_bytes"] != oversize {
		t.Fatalf("refused_oversize = %d (%d bytes), want 1 (%d bytes)", got["refused_oversize"], got["refused_oversize_bytes"], oversize)
	}
}

// TestCallbacksRunOnlyForPersistedRows: a completion callback announces a
// written row, so it runs for the rows the store took and never for a row the
// writer dropped (here rejected by the store on every attempt).
func TestCallbacksRunOnlyForPersistedRows(t *testing.T) {
	store := &rowRejectingStore{LogStore: newTestStore(t), reject: map[string]bool{"cb-bad-1": true, "cb-bad-2": true}}
	plugin, err := Init(context.Background(), &Config{}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = plugin.Cleanup() })

	var mu sync.Mutex
	announced := map[string]int{}
	callback := func(l *logstore.Log) { mu.Lock(); announced[l.ID]++; mu.Unlock() }
	var batch []*writeQueueEntry
	for _, id := range []string{"cb-good-1", "cb-bad-1", "cb-good-2", "cb-bad-2"} {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(id), callback: callback})
	}
	plugin.processBatch(context.Background(), batch)

	// The callback worker runs every queued callback in order and stops once
	// the queue is empty, so an idle worker has run all of them.
	waitFor(t, "the callback worker to finish", func() bool {
		plugin.callbacks.mu.Lock()
		defer plugin.callbacks.mu.Unlock()
		return !plugin.callbacks.running && len(plugin.callbacks.jobs) == 0
	})
	mu.Lock()
	defer mu.Unlock()
	want := map[string]int{"cb-good-1": 1, "cb-good-2": 1}
	for _, id := range []string{"cb-good-1", "cb-bad-1", "cb-good-2", "cb-bad-2"} {
		if announced[id] != want[id] {
			t.Fatalf("callbacks ran %v, want once for each written row and never for a dropped one", announced)
		}
	}
	if got := plugin.droppedRequests.Load(); got != 2 {
		t.Fatalf("expected the 2 rejected rows dropped, got %d", got)
	}
}

// TestAgentReconciliationOnlyForPersistedRows: correlation reconciliation reads
// the agent rows back, so it runs for the rows the store took and never for a
// dropped row.
func TestAgentReconciliationOnlyForPersistedRows(t *testing.T) {
	store := &rowRejectingStore{LogStore: newTestStore(t), reject: map[string]bool{"agent-bad": true}}
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
	plugin.processBatch(context.Background(), []*writeQueueEntry{
		{agentLog: makeTestAgentLog("agent-good")},
		{agentLog: makeTestAgentLog("agent-bad")},
	})
	store.mu.Lock()
	defer store.mu.Unlock()
	if !reflect.DeepEqual(store.reconciled, []string{"agent-good"}) {
		t.Fatalf("reconciled %v, want only the persisted row [agent-good]", store.reconciled)
	}
}

// TestRelayUpdatePrefixNotReplayed: relay reconciles are written one by one;
// after a transient failure on the second, the retry resumes at the second and
// does not apply the first again.
func TestRelayUpdatePrefixNotReplayed(t *testing.T) {
	store := &relayUpdateCountingStore{LogStore: newTestStore(t), calls: map[string]int{}, failOnce: "relay-2"}
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
	var batch []*writeQueueEntry
	for _, id := range []string{"relay-1", "relay-2", "relay-3"} {
		batch = append(batch, &writeQueueEntry{endpointLogUpdate: &relayLogUpdate{id: id, updates: map[string]any{"status": "success"}}})
	}
	plugin.processBatch(context.Background(), batch)
	store.mu.Lock()
	defer store.mu.Unlock()
	want := map[string]int{"relay-1": 1, "relay-2": 2, "relay-3": 1}
	if !reflect.DeepEqual(store.calls, want) {
		t.Fatalf("UpdateRelayLog calls %v, want %v (a written prefix is not replayed)", store.calls, want)
	}
}

// TestProcessBatchClickHouseOverloadRetriedWhole: ClickHouse 252 (too many
// parts) and 241 (memory limit exceeded) describe the server, not a row, so a
// batch that hits one is retried whole and lands, never fanned out per row.
func TestProcessBatchClickHouseOverloadRetriedWhole(t *testing.T) {
	for _, c := range []struct {
		code int32
		name string
	}{{252, "TOO_MANY_PARTS"}, {241, "MEMORY_LIMIT_EXCEEDED"}} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			store := &failingBatchStore{
				LogStore: newTestStore(t),
				fail: func(int) error {
					if calls.Add(1) == 1 {
						return clickHouseCodeErr(c.code, c.name)
					}
					return nil
				},
			}
			plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
			const N = 10
			batch := make([]*writeQueueEntry, 0, N)
			for i := 0; i < N; i++ {
				batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("ch-%d-%d", c.code, i))})
			}
			plugin.processBatch(context.Background(), batch)
			if sizes := store.sizes(); !reflect.DeepEqual(sizes, []int{N, N}) {
				t.Fatalf("expected one failed and one successful whole-batch attempt, got attempts %v", sizes)
			}
			if got := plugin.droppedRequests.Load(); got != 0 {
				t.Fatalf("expected no drop, got %d", got)
			}
		})
	}
}

// TestProcessBatchTransientFailuresBeyondThreeAttemptsLoseNothing: a store that
// fails transiently four times and then recovers loses no row; recovery is
// paced and bounded by the rows' age, not by an attempt count.
func TestProcessBatchTransientFailuresBeyondThreeAttemptsLoseNothing(t *testing.T) {
	connRefused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	var calls atomic.Int32
	store := &failingBatchStore{
		LogStore: newTestStore(t),
		fail: func(int) error {
			if calls.Add(1) <= 4 {
				return fmt.Errorf("write logs: %w", connRefused)
			}
			return nil
		},
	}
	plugin := &LoggerPlugin{ctx: context.Background(), logger: testLogger{}, store: store, writeQueue: make(chan *writeQueueEntry, 1)}
	const N = 20
	batch := make([]*writeQueueEntry, 0, N)
	for i := 0; i < N; i++ {
		batch = append(batch, &writeQueueEntry{log: makeTestLog(fmt.Sprintf("recover-%d", i))})
	}
	if unwritten := plugin.processBatch(context.Background(), batch); len(unwritten) != 0 {
		t.Fatalf("expected every row written, %d handed back", len(unwritten))
	}
	if got := plugin.droppedRequests.Load(); got != 0 {
		t.Fatalf("a store that recovers after 4 transient failures must lose nothing, dropped %d", got)
	}
	if got := countLogs(t, store.LogStore); got != N {
		t.Fatalf("expected %d rows persisted, got %d", N, got)
	}
}

// outageStore refuses every insert with a transient error while its outage
// flag is set, then writes through and counts how often each row was written.
type outageStore struct {
	logstore.LogStore
	outage  atomic.Bool
	mu      sync.Mutex
	written map[string]int
	refused atomic.Int64
}

// down reports whether the store is still in its outage.
func (s *outageStore) down() bool { return s.outage.Load() }

// writes returns how many row writes the store has recorded.
func (s *outageStore) writes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.written {
		n += c
	}
	return n
}

// record counts one write of each row ID.
func (s *outageStore) record(ids []string) {
	s.mu.Lock()
	for _, id := range ids {
		s.written[id]++
	}
	s.mu.Unlock()
}

// BatchCreateIfNotExists refuses LLM rows during the outage and records them after it.
func (s *outageStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if s.down() {
		s.refused.Add(1)
		return sqlite3.Error{Code: sqlite3.ErrBusy}
	}
	if err := s.LogStore.BatchCreateIfNotExists(ctx, entries); err != nil {
		return err
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	s.record(ids)
	return nil
}

// BatchCreateMCPToolLogsIfNotExists refuses MCP rows during the outage and records them after it.
func (s *outageStore) BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*logstore.MCPToolLog) error {
	if s.down() {
		s.refused.Add(1)
		return sqlite3.Error{Code: sqlite3.ErrBusy}
	}
	if err := s.LogStore.BatchCreateMCPToolLogsIfNotExists(ctx, entries); err != nil {
		return err
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	s.record(ids)
	return nil
}

// TestWriterStaysWithinItsLimitThroughAStoreOutage runs many producers against
// a small byte limit while the store is down and then recovers. The charged
// bytes never pass the limit, the live heap stays within about twice the
// limit, every row is either written once or counted dropped once, callbacks
// run once per written row unless shed, and the charge returns to zero.
func TestWriterStaysWithinItsLimitThroughAStoreOutage(t *testing.T) {
	const (
		limit     = 8 << 20
		payload   = 16 << 10
		producers = 8
		sending   = 3 * time.Second
	)
	store := &outageStore{LogStore: newTestStore(t), written: map[string]int{}}
	store.outage.Store(true)
	cfg := &logstore.WriterConfig{MaxBatchSize: 200, BatchInterval: "20ms", WriteQueueCapacity: 100000, WriteQueueMaxBytes: limit}
	plugin, err := Init(context.Background(), &Config{Writer: cfg}, testLogger{}, store, nil, livestoretest.Loaded(t), nil, nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	// Teardown is registered before any worker starts, so a failed assertion
	// still stops the writer and the sampler; the normal path runs the same.
	var cleanupErr error
	cleanup := sync.OnceFunc(func() { cleanupErr = plugin.Cleanup() })
	t.Cleanup(cleanup)

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var maxCharged, maxHeap atomic.Int64
	stopSampling := make(chan struct{})
	sampled := make(chan struct{})
	stopSampler := sync.OnceFunc(func() { close(stopSampling); <-sampled })
	t.Cleanup(stopSampler)
	go func() {
		defer close(sampled)
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		lastHeap := time.Time{}
		for {
			select {
			case <-stopSampling:
				return
			case <-tick.C:
			}
			if c := plugin.writerCounters().ChargedBytes; c > maxCharged.Load() {
				maxCharged.Store(c)
			}
			if time.Since(lastHeap) >= 100*time.Millisecond {
				lastHeap = time.Now()
				runtime.GC()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if live := int64(m.HeapAlloc) - int64(base.HeapAlloc); live > maxHeap.Load() {
					maxHeap.Store(live)
				}
			}
		}
	}()

	// The store stays down until the writer has refused a write to it and the
	// limit has refused a row, then recovers; a separate bound fails the test
	// if that state is never reached.
	// Producers keep sending until the store recovers, then for sending more:
	// a slow run cannot stop them before the limit fills.
	released := make(chan struct{})
	var backpressure atomic.Bool
	var writtenAtRelease, sendUntil atomic.Int64
	go func() {
		defer close(released)
		defer func() {
			writtenAtRelease.Store(int64(store.writes()))
			store.outage.Store(false)
			sendUntil.Store(time.Now().Add(sending).UnixNano())
		}()
		bound := time.Now().Add(10 * time.Second)
		for time.Now().Before(bound) {
			if store.refused.Load() > 0 && plugin.writerCounters().RefusedCapacity > 0 {
				backpressure.Store(true)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	var sent atomic.Int64
	var callbacks sync.Map
	var wg sync.WaitGroup
	for g := 0; g < producers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; ; i++ {
				if until := sendUntil.Load(); until != 0 && time.Now().UnixNano() > until {
					return
				}
				if i%4 == 3 {
					id := fmt.Sprintf("soak-mcp-%d-%d", g, i)
					plugin.enqueueMCPToolLogEntry(&logstore.MCPToolLog{ID: id, RequestID: id, ToolName: "soak", Status: "success", Timestamp: time.Now(), CreatedAt: time.Now(), Result: strings.Repeat("r", payload)}, nil)
				} else {
					id := fmt.Sprintf("soak-llm-%d-%d", g, i)
					row := makeTestLog(id)
					row.InputHistory = strings.Repeat("i", payload)
					plugin.enqueueLogEntry(row, func(entry *logstore.Log) {
						n, _ := callbacks.LoadOrStore(entry.ID, new(atomic.Int64))
						n.(*atomic.Int64).Add(1)
					})
				}
				sent.Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
	<-released
	if !backpressure.Load() {
		t.Fatalf("the outage never refused a store write (%d) and a row at the limit (%d capacity refusals) together", store.refused.Load(), plugin.writerCounters().RefusedCapacity)
	}
	// The live writer resumes once the store recovers: rows were queued when
	// backpressure was seen, so it writes some before Cleanup's drain runs.
	for deadline := time.Now().Add(10 * time.Second); int64(store.writes()) <= writtenAtRelease.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the writer wrote nothing after the store recovered")
		}
	}
	if cleanup(); cleanupErr != nil {
		t.Fatalf("Cleanup() error = %v", cleanupErr)
	}
	// The callback worker may still be running the last callback it took.
	waitFor(t, "the last callback to finish", func() bool { return plugin.callbackChargedBytes() == 0 })
	stopSampler()

	c := plugin.writerCounters()
	if maxCharged.Load() > limit || c.ChargedBytesHighWater > limit {
		t.Fatalf("charged bytes reached %d (high water %d), limit %d", maxCharged.Load(), c.ChargedBytesHighWater, limit)
	}
	if heap := maxHeap.Load(); heap > 2*limit+(2<<20) {
		t.Fatalf("live heap grew by %d bytes, want at most about twice the limit (%d)", heap, 2*limit)
	}
	if store.refused.Load() == 0 || c.RefusedCapacity == 0 {
		t.Fatalf("the outage must refuse writes (%d) and fill the limit (%d capacity refusals)", store.refused.Load(), c.RefusedCapacity)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	llmWritten := 0
	for id, n := range store.written {
		if n != 1 {
			t.Fatalf("row %s written %d times", id, n)
		}
		if strings.HasPrefix(id, "soak-llm-") {
			llmWritten++
		}
	}
	dropped := plugin.droppedRequests.Load()
	if int64(len(store.written))+dropped != sent.Load() {
		t.Fatalf("written %d + dropped %d != sent %d", len(store.written), dropped, sent.Load())
	}
	if dropped != c.RefusedCapacity+c.RefusedOversize+c.RefusedUnsizable+c.DroppedByAge {
		t.Fatalf("dropped %d, but refusals and age drops add up to %d", dropped, c.RefusedCapacity+c.RefusedOversize+c.RefusedUnsizable+c.DroppedByAge)
	}
	ran := int64(0)
	callbacks.Range(func(key, value any) bool {
		if _, ok := store.written[key.(string)]; !ok {
			t.Errorf("callback ran for %s, which was not written", key)
		}
		if n := value.(*atomic.Int64).Load(); n != 1 {
			t.Errorf("callback for %s ran %d times", key, n)
		}
		ran++
		return true
	})
	if ran+c.ShedCallbacks != int64(llmWritten) {
		t.Fatalf("callbacks ran %d and %d were shed, want one per written LLM row (%d)", ran, c.ShedCallbacks, llmWritten)
	}
	if c := plugin.writerCounters(); c.ChargedBytes != 0 || plugin.callbackChargedBytes() != 0 {
		t.Fatalf("charged bytes after Cleanup = %d (callbacks %d), want 0", c.ChargedBytes, plugin.callbackChargedBytes())
	}
	t.Logf("sent %d, written %d, dropped %d (capacity %d), store refusals %d, callbacks %d, shed %d, max charged %d, max live heap %d, limit %d",
		sent.Load(), len(store.written), dropped, c.RefusedCapacity, store.refused.Load(), ran, c.ShedCallbacks, maxCharged.Load(), maxHeap.Load(), limit)
}

// splitBlockingStore times out every insert of more than one row, writes
// one-row calls, and holds the one-row call for blockID until release closes.
type splitBlockingStore struct {
	logstore.LogStore
	blockID string
	entered chan struct{}
	release chan struct{}
}

// BatchCreateIfNotExists splits by statement timeout and blocks on blockID.
func (s *splitBlockingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if len(entries) > 1 {
		return fmt.Errorf("insert: %w", sqlStateErr("57014"))
	}
	if entries[0].ID == s.blockID {
		close(s.entered)
		<-s.release
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// lastResortAgingStore rejects every multi-row insert and every insert of
// agedID with a row-level error, advancing the writer clock two minutes on
// agedID's last-resort call, and blocks siblingID's insert until release is
// closed.
type lastResortAgingStore struct {
	logstore.LogStore
	clock            *fakeWriterClock
	agedID           string
	siblingID        string
	agedCalls        int
	entered, release chan struct{}
}

// BatchCreateIfNotExists applies the rules above.
func (s *lastResortAgingStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if len(entries) > 1 {
		return errors.New("row rejected by the store")
	}
	switch entries[0].ID {
	case s.agedID:
		if s.agedCalls++; s.agedCalls == 2 {
			s.clock.advance(2 * time.Minute) // the last-resort call outlives the row's retention
		}
		return errors.New("row rejected by the store")
	case s.siblingID:
		close(s.entered)
		<-s.release
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestLastResortAgedRowIsCollectableWhileItsSiblingIsWritten: a row dropped by
// age before its last-resort salvage is no longer reachable from the writer
// while the next row of its batch is written.
func TestLastResortAgedRowIsCollectableWhileItsSiblingIsWritten(t *testing.T) {
	store := &lastResortAgingStore{LogStore: newTestStore(t), agedID: "aged-last-resort", siblingID: "aged-sibling", entered: make(chan struct{}), release: make(chan struct{})}
	p, clock := pacedPlugin(t, store)
	store.clock = clock
	row := makeTestLog("aged-last-resort")
	row.InputHistory = bigText(4 << 20)
	collected := make(chan struct{})
	runtime.SetFinalizer(row, func(*logstore.Log) { close(collected) })
	p.enqueueLogEntry(row, nil)
	row = nil
	clock.advance(writeRowRetention - time.Minute) // the sibling is admitted nine minutes later
	p.enqueueLogEntry(makeTestLog("aged-sibling"), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		drainAndWrite(p)
	}()
	waitForSignal(t, store.entered, "the sibling's insert")
	awaitCollected(t, "the row dropped by age before its last resort", collected, store.release, done)
	if got := p.writerCounters().DroppedByAge; got != 1 {
		t.Fatalf("dropped_by_age = %d, want 1", got)
	}
}

// TestConfirmedSubsetIsCollectableWhileItsSiblingIsWritten: once the first
// half of a split batch is confirmed, nothing in the writer keeps its rows
// while the second half of the same kind is still being written.
func TestConfirmedSubsetIsCollectableWhileItsSiblingIsWritten(t *testing.T) {
	store := &splitBlockingStore{LogStore: newTestStore(t), blockID: "subset-second", entered: make(chan struct{}), release: make(chan struct{})}
	p := limitedPlugin(t, store, 256<<20, 4)
	row := makeTestLog("subset-first")
	row.InputHistory = bigText(4 << 20)
	collected := make(chan struct{})
	runtime.SetFinalizer(row, func(*logstore.Log) { close(collected) })
	p.enqueueLogEntry(row, nil)
	p.enqueueLogEntry(makeTestLog("subset-second"), nil)
	row = nil
	done := make(chan struct{})
	go func() {
		defer close(done)
		drainAndWrite(p)
	}()
	awaitEntered(t, store.entered, store.release, done)
	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		select {
		case <-collected:
			close(store.release)
			<-done
			if p.chargedBytes.Load() != 0 {
				t.Fatalf("charged %d after the batch", p.chargedBytes.Load())
			}
			return
		default:
		}
		if time.Now().After(deadline) {
			close(store.release)
			<-done
			t.Fatal("the confirmed half is still reachable while its sibling of the same kind is written")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSameLogEnqueuedTwiceSettlesBothEntries: outcomes belong to queue
// entries, not row pointers, so one Log enqueued twice settles both entries
// after a split, and the charge returns to zero.
func TestSameLogEnqueuedTwiceSettlesBothEntries(t *testing.T) {
	p := limitedPlugin(t, &splitPanicStore{LogStore: newTestStore(t)}, 256<<20, 4)
	row := makeTestLog("twice")
	row.InputHistory = bigText(64 << 10)
	p.EnqueueLogEntry(row)
	p.EnqueueLogEntry(row)
	var batch []*writeQueueEntry
	for len(p.writeQueue) > 0 {
		batch = append(batch, <-p.writeQueue)
	}
	p.safeProcessBatch(context.Background(), batch)
	for i, entry := range batch {
		if entry != nil && !entry.settled.Load() {
			t.Errorf("entry %d is not settled", i)
		}
	}
	waitFor(t, "both charges released once their callbacks ran", func() bool { return p.chargedBytes.Load() == 0 })
	if got := p.droppedRequests.Load(); got != 0 {
		t.Fatalf("dropped %d", got)
	}
}

// relayConfirmingStore confirms the relay updates in ok and refuses the
// others with a transient error, counting the calls per update.
type relayConfirmingStore struct {
	logstore.LogStore
	ok    map[string]bool
	mu    sync.Mutex
	calls map[string]int
}

// UpdateRelayLog confirms the updates in ok and refuses the others.
func (s *relayConfirmingStore) UpdateRelayLog(ctx context.Context, id string, u map[string]any) error {
	s.mu.Lock()
	s.calls[id]++
	s.mu.Unlock()
	if s.ok[id] {
		return nil
	}
	return fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// TestConfirmedRelayUpdatesAreNotCountedAsLost: when three of four relay
// updates are confirmed and the fourth is given up (the drain's attempts run
// out, or it ages out in the writer), only the fourth is dropped, and the
// confirmed ones are not sent again.
func TestConfirmedRelayUpdatesAreNotCountedAsLost(t *testing.T) {
	for _, drain := range []bool{true, false} {
		t.Run(fmt.Sprintf("drain %v", drain), func(t *testing.T) {
			store := &relayConfirmingStore{LogStore: newTestStore(t), ok: map[string]bool{"a": true, "b": true, "c": true}, calls: map[string]int{}}
			p, _ := pacedPlugin(t, store)
			for _, id := range []string{"a", "b", "c", "d"} {
				p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
			}
			p.draining.Store(drain)
			drainAndWrite(p)
			if got := p.droppedRequests.Load(); got != 1 {
				t.Errorf("dropped_requests = %d, want 1", got)
			}
			if !drain {
				if got := p.writerCounters().DroppedByAge; got != 1 {
					t.Errorf("dropped_by_age = %d, want 1", got)
				}
			}
			for _, id := range []string{"a", "b", "c"} {
				if store.calls[id] != 1 {
					t.Errorf("update %s sent %d times, want once", id, store.calls[id])
				}
			}
			if got := p.chargedBytes.Load(); got != 0 {
				t.Errorf("charged %d, want 0", got)
			}
		})
	}
}

// panickingInsertStore panics on every LLM insert.
type panickingInsertStore struct{ logstore.LogStore }

// BatchCreateIfNotExists panics.
func (panickingInsertStore) BatchCreateIfNotExists(context.Context, []*logstore.Log) error {
	panic("store failed")
}

// TestAgedRowIsCountedOnceWhenTheBatchPanics: a row dropped by age is settled
// and counted when its expiry is decided, so a panic later in the batch counts
// only the rows still owned: two entries, two drops.
func TestAgedRowIsCountedOnceWhenTheBatchPanics(t *testing.T) {
	p, clock := pacedPlugin(t, panickingInsertStore{newTestStore(t)})
	p.enqueueLogEntry(makeTestLog("aged-panic-old"), nil)
	clock.advance(writeRowRetention + time.Minute)
	p.enqueueLogEntry(makeTestLog("aged-panic-new"), nil)
	drainAndWrite(p)
	if got := p.droppedRequests.Load(); got != 2 {
		t.Fatalf("dropped_requests = %d for two entries, want 2", got)
	}
	if got := p.writerCounters().DroppedByAge; got != 1 {
		t.Fatalf("dropped_by_age = %d, want 1", got)
	}
}

// agingSingleRowStore refuses every insert of more than one row with a
// row-level error and every single-row insert with a transient error, and
// moves clock past the row retention during the third single-row call.
type agingSingleRowStore struct {
	logstore.LogStore
	clock  *fakeWriterClock
	single int
}

// BatchCreateIfNotExists answers as described on the type.
func (s *agingSingleRowStore) BatchCreateIfNotExists(_ context.Context, entries []*logstore.Log) error {
	if len(entries) > 1 {
		return errors.New("row rejected by the store")
	}
	if s.single++; s.single == 3 {
		s.clock.advance(writeRowRetention + time.Second)
	}
	return fmt.Errorf("insert: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// TestRowThatAgesDuringItsLastFailedCallIsAnAgeDrop: in the drain, a row
// whose last single-row attempt fails transiently after the row passed its
// retention is counted as dropped by age, not as a generic drop.
func TestRowThatAgesDuringItsLastFailedCallIsAnAgeDrop(t *testing.T) {
	store := &agingSingleRowStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	store.clock = clock
	p.draining.Store(true)
	p.enqueueLogEntry(makeTestLog("aging-a"), nil)
	p.enqueueLogEntry(makeTestLog("aging-b"), nil)
	p.safeProcessBatch(context.Background(), p.takeQueued(nil))
	if c := p.writerCounters(); c.DroppedByAge != 2 || p.droppedRequests.Load() != 2 {
		t.Fatalf("dropped_by_age %d, dropped %d; want both rows dropped by age", c.DroppedByAge, p.droppedRequests.Load())
	}
}

// agingWarnLogger moves clock past the row retention when the writer warns
// that it retries a row without its payload, as a slow strip would.
type agingWarnLogger struct {
	testLogger
	clock *fakeWriterClock
}

// Warn ages the row at the salvage warning.
func (l agingWarnLogger) Warn(format string, _ ...any) {
	if strings.Contains(format, "retrying without payload fields") {
		l.clock.advance(writeRowRetention + time.Second)
	}
}

// TestSalvageChecksRetentionBeforeItsStoreCall: a row that passes its
// retention while its stripped salvage is prepared is dropped by age, and the
// stripped insert is not sent.
func TestSalvageChecksRetentionBeforeItsStoreCall(t *testing.T) {
	store := &lastResortStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	p.logger = agingWarnLogger{clock: clock}
	store.failThird = true
	p.enqueueLogEntry(makeTestLog("aging-salvage"), nil)
	drainAndWrite(p)
	if store.calls != 3 {
		t.Fatalf("%d store calls, want the batch, the paced row and the first last-resort insert, not the stripped one", store.calls)
	}
	if c := p.writerCounters(); c.DroppedByAge != 1 || p.droppedRequests.Load() != 1 {
		t.Fatalf("dropped_by_age %d, dropped %d; want the row dropped by age once", c.DroppedByAge, p.droppedRequests.Load())
	}
}

// unencodableParam is a parameter value the charge walk can size but JSON
// refuses to encode.
type unencodableParam struct{ Text string }

// MarshalJSON always fails.
func (unencodableParam) MarshalJSON() ([]byte, error) { return nil, errors.New("cannot encode") }

// salvageStore refuses every insert whose poisoned row still holds a value
// that cannot be serialized, fails the first insert of that row once salvage
// has stripped it with failure, and writes everything else.
type salvageStore struct {
	logstore.LogStore
	poisoned string
	failure  error
	mu       sync.Mutex
	failed   bool
}

// BatchCreateIfNotExists refuses the unstripped row, then its stripped row once.
func (s *salvageStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	for _, e := range entries {
		if e.ID != s.poisoned {
			continue
		}
		if _, err := json.Marshal(e.ParamsParsed); err != nil {
			return errors.New("row cannot be serialized")
		}
		s.mu.Lock()
		first := !s.failed
		s.failed = true
		s.mu.Unlock()
		if first {
			return s.failure
		}
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestSalvageWriteRetriesTransientFailures: the last-resort write of a row
// stripped of its payload goes through the writer's recovery, so a transient
// failure or its own deadline there is retried and the row is written, not
// dropped.
func TestSalvageWriteRetriesTransientFailures(t *testing.T) {
	for name, failure := range map[string]error{
		"transient": fmt.Errorf("insert: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}),
		"deadline":  context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			store := &salvageStore{LogStore: newTestStore(t), poisoned: "salvage-poisoned", failure: failure}
			p, _ := pacedPlugin(t, store)
			poisoned := makeTestLog("salvage-poisoned")
			// Sizable, so admission keeps it; JSON refuses it, so only salvage's strip makes the row writable.
			poisoned.ParamsParsed = map[string]any{"stream": unencodableParam{Text: "kept until salvage"}}
			p.enqueueLogEntry(poisoned, nil)
			p.enqueueLogEntry(makeTestLog("salvage-neighbor"), nil)
			drainAndWrite(p)
			for _, id := range []string{"salvage-poisoned", "salvage-neighbor"} {
				if _, err := store.FindByID(context.Background(), id); err != nil {
					t.Errorf("row %s not written: %v", id, err)
				}
			}
			if !store.failed {
				t.Fatal("the stripped row's first insert never ran: the retry did not follow the strip")
			}
			if row, err := store.FindByID(context.Background(), "salvage-poisoned"); err != nil || strings.Contains(row.Params, "kept until salvage") {
				t.Fatalf("the poisoned row must be stored stripped (err %v)", err)
			}
			if got := p.droppedRequests.Load(); got != 0 {
				t.Fatalf("dropped %d, want 0", got)
			}
		})
	}
}

// rowCountingRejectStore refuses every insert of more than one row with a
// row-level error and counts the one-row calls per ID.
type rowCountingRejectStore struct {
	logstore.LogStore
	onReject func()
	onRow    func(id string)       // called on each one-row insert, before it is written
	rowErr   func(id string) error // when set and non-nil for a row, its one-row insert fails with it
	mu       sync.Mutex
	calls    map[string]int
}

// BatchCreateIfNotExists refuses batches and counts single rows.
func (s *rowCountingRejectStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	if len(entries) > 1 {
		if s.onReject != nil {
			s.onReject()
		}
		return errors.New("row rejected by the store")
	}
	s.mu.Lock()
	s.calls[entries[0].ID]++
	s.mu.Unlock()
	if s.onRow != nil {
		s.onRow(entries[0].ID)
	}
	if s.rowErr != nil {
		if err := s.rowErr(entries[0].ID); err != nil {
			return err
		}
	}
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestDrainChecksAgeBeforeEachRowAttempt: in the drain, a row the per-row
// fallback reaches after its retention is dropped by age, not sent.
func TestDrainChecksAgeBeforeEachRowAttempt(t *testing.T) {
	store := &rowCountingRejectStore{LogStore: newTestStore(t), calls: map[string]int{}}
	p, clock := pacedPlugin(t, store)
	store.onReject = func() { clock.advance(2 * time.Second) } // the first row crosses its retention during the batch call
	p.enqueueLogEntry(makeTestLog("drain-row-old"), nil)
	clock.advance(writeRowRetention - time.Second)
	p.enqueueLogEntry(makeTestLog("drain-row-new"), nil)
	p.draining.Store(true)
	drainAndWrite(p)
	if store.calls["drain-row-old"] != 0 {
		t.Fatalf("the expired row was sent %d times", store.calls["drain-row-old"])
	}
	if _, err := store.FindByID(context.Background(), "drain-row-new"); err != nil {
		t.Fatalf("the fresh row was not written: %v", err)
	}
	if got := p.writerCounters().DroppedByAge; got != 1 {
		t.Fatalf("dropped_by_age = %d, want 1", got)
	}
	// The next row crosses its retention during the row before it, after the
	// batch call checked its age: only the per-row check stops it.
	t.Run("crossing during the previous row", func(t *testing.T) {
		store := &rowCountingRejectStore{LogStore: newTestStore(t), calls: map[string]int{}}
		p, clock := pacedPlugin(t, store)
		p.enqueueLogEntry(makeTestLog("drain-row-first"), nil)
		clock.advance(time.Second)
		p.enqueueLogEntry(makeTestLog("drain-row-next"), nil)
		clock.advance(writeRowRetention - 1500*time.Millisecond) // both fresh when the batch call fails
		store.onRow = func(id string) {
			if id == "drain-row-first" {
				clock.advance(2 * time.Second)
			}
		}
		p.draining.Store(true)
		drainAndWrite(p)
		if store.calls["drain-row-next"] != 0 {
			t.Fatalf("the row that expired during the previous row was sent %d times", store.calls["drain-row-next"])
		}
		if _, err := store.FindByID(context.Background(), "drain-row-first"); err != nil {
			t.Fatalf("the first row was not written: %v", err)
		}
		if got := p.writerCounters().DroppedByAge; got != 1 {
			t.Fatalf("dropped_by_age = %d, want 1", got)
		}
	})
	// A fresh row crosses its retention during its own one-row attempt, which
	// fails transiently: the age check before the retry stops it.
	t.Run("crossing during its own failed attempt", func(t *testing.T) {
		store := &rowCountingRejectStore{LogStore: newTestStore(t), calls: map[string]int{}}
		p, clock := pacedPlugin(t, store)
		p.enqueueLogEntry(makeTestLog("drain-row-retried"), nil)
		clock.advance(writeRowRetention - time.Second)
		p.enqueueLogEntry(makeTestLog("drain-row-later"), nil)
		store.onRow = func(id string) {
			if id == "drain-row-retried" {
				clock.advance(2 * time.Second)
			}
		}
		store.rowErr = func(id string) error {
			if id == "drain-row-retried" {
				return fmt.Errorf("insert: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
			}
			return nil
		}
		p.draining.Store(true)
		drainAndWrite(p)
		if got := store.calls["drain-row-retried"]; got != 1 {
			t.Fatalf("the row that expired during its failed attempt was sent %d times, want 1", got)
		}
		if _, err := store.FindByID(context.Background(), "drain-row-later"); err != nil {
			t.Fatalf("the later row was not written: %v", err)
		}
		if got := p.writerCounters().DroppedByAge; got != 1 {
			t.Fatalf("dropped_by_age = %d, want 1", got)
		}
	})
}

// lastResortStore refuses the first two inserts (the batch and the row's own
// paced write) with a row-level error and records the deadline of the third,
// the last-resort individual insert, which it writes.
type lastResortStore struct {
	logstore.LogStore
	calls       int
	budget      time.Duration // time left to the third call's deadline when it entered
	failThird   bool          // refuse the third call too (the last resort's first insert)
	hasDeadline bool
}

// BatchCreateIfNotExists refuses twice, then records and writes.
func (s *lastResortStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.calls++
	if s.calls <= 2 || (s.failThird && s.calls == 3) {
		return errors.New("row rejected by the store")
	}
	var deadline time.Time
	deadline, s.hasDeadline = ctx.Deadline()
	s.budget = time.Until(deadline)
	return s.LogStore.BatchCreateIfNotExists(ctx, entries)
}

// TestLastResortWriteIsCappedAndResetsThePacer: the last-resort individual
// insert runs under writeStoreCallLimit, and a row it writes resets the
// writer-wide backoff.
func TestLastResortWriteIsCappedAndResetsThePacer(t *testing.T) {
	store := &lastResortStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	p.pacer.failed(clock.Now())
	p.pacer.failed(clock.Now())
	p.enqueueLogEntry(makeTestLog("last-resort"), nil)
	drainAndWrite(p)
	if store.calls != 3 {
		t.Fatalf("%d store calls, want the batch, the paced row and the last resort", store.calls)
	}
	if !store.hasDeadline || store.budget <= 0 || store.budget > writeStoreCallLimit {
		t.Fatalf("the last-resort insert ran without the %s call cap (deadline set %v, %s left when it entered)", writeStoreCallLimit, store.hasDeadline, store.budget)
	}
	if p.pacer.step != 0 {
		t.Fatalf("backoff step %s after the last resort wrote the row, want it reset", p.pacer.step)
	}
}

// relayRowErrorStore confirms every relay update but bad, which it refuses
// with an error that is not transient (every time, or only the first time
// when failOnce is set), recording the updates it was sent.
type relayRowErrorStore struct {
	logstore.LogStore
	bad      string
	failOnce bool
	mu       sync.Mutex
	calls    []string
	refused  int
}

// UpdateRelayLog records id and refuses the bad update.
func (s *relayRowErrorStore) UpdateRelayLog(ctx context.Context, id string, u map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, id)
	if id == s.bad && (!s.failOnce || s.refused == 0) {
		s.refused++
		return errors.New("invalid byte sequence for encoding UTF8")
	}
	return nil
}

// TestRelayUpdateRowErrorKeepsItsNeighbours: when a relay update fails with
// a row-level error after earlier updates of its chunk were confirmed, only
// the outstanding updates go to the per-row fallback: the healthy ones after
// it are written, the bad one is dropped once, and nothing is resent.
func TestRelayUpdateRowErrorKeepsItsNeighbours(t *testing.T) {
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("drain %v", drain), func(t *testing.T) {
			store := &relayRowErrorStore{LogStore: newTestStore(t), bad: "b"}
			p, _ := pacedPlugin(t, store)
			for _, id := range []string{"a", "b", "c", "d"} {
				p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
			}
			p.draining.Store(drain)
			p.safeProcessBatch(context.Background(), p.takeQueued(nil))
			if got := strings.Join(store.calls, ""); strings.Count(got, "a") != 1 || strings.Count(got, "c") != 1 || strings.Count(got, "d") != 1 {
				t.Errorf("updates sent %q; want a, c and d once each", got)
			}
			if got := p.droppedRequests.Load(); got != 1 {
				t.Errorf("dropped_requests = %d, want 1", got)
			}
			if got := p.chargedBytes.Load(); got != 0 {
				t.Errorf("charged %d, want 0", got)
			}
		})
	}
	// The rejected update succeeds on its own attempt: a is not resent, b is
	// written by the per-row fallback, c and d follow, and nothing is dropped.
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected once, drain %v", drain), func(t *testing.T) {
			store := &relayRowErrorStore{LogStore: newTestStore(t), bad: "b", failOnce: true}
			p, _ := pacedPlugin(t, store)
			for _, id := range []string{"a", "b", "c", "d"} {
				p.enqueueEndpointLogUpdate(&relayLogUpdate{id: id, updates: map[string]any{"status": "success"}})
			}
			p.draining.Store(drain)
			p.safeProcessBatch(context.Background(), p.takeQueued(nil))
			if got := strings.Join(store.calls, ""); got != "abbcd" {
				t.Errorf("updates sent %q; want a once, b rejected then written alone, then c and d", got)
			}
			if got := p.droppedRequests.Load(); got != 0 {
				t.Errorf("dropped_requests = %d, want 0", got)
			}
			if got := p.chargedBytes.Load(); got != 0 {
				t.Errorf("charged %d, want 0", got)
			}
		})
	}
}

// relayBlockingStore confirms relay update "a", refuses "b" once with a
// transient error and blocks its second attempt until release is closed.
type relayBlockingStore struct {
	logstore.LogStore
	attempts         int
	entered, release chan struct{}
}

// UpdateRelayLog confirms a, then fails and blocks b.
func (s *relayBlockingStore) UpdateRelayLog(ctx context.Context, id string, u map[string]any) error {
	if id == "a" {
		return nil
	}
	s.attempts++
	if s.attempts == 1 {
		return fmt.Errorf("update: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	}
	close(s.entered)
	<-s.release
	return nil
}

// awaitEntered waits for a blocking store fixture to enter its held call. It
// fails the test when the write ends without entering it, or when it has not
// entered within ten seconds; release is closed first then, so a fixture
// that enters later is not left blocked.
func awaitEntered(t *testing.T, entered, release, done chan struct{}) {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-entered:
	case <-done:
		t.Fatal("the write ended without entering the held store call")
	case <-timer.C:
		close(release)
		t.Fatal("the held store call was not entered within 10s")
	}
}

// awaitCollected runs GC until collected is closed, then releases the store
// and waits for the write to end; it fails the test when the value stays
// reachable for two seconds.
func awaitCollected(t *testing.T, what string, collected, release, done chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		select {
		case <-collected:
			close(release)
			<-done
			return
		default:
		}
		if time.Now().After(deadline) {
			close(release)
			<-done
			t.Fatalf("%s is still reachable while its sibling of the same kind is written", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSettledRowsAreCollectableWhileTheirSiblingIsWritten: a row dropped by
// age, and a relay update a store call confirmed while its sibling of the
// same kind is retried, are no longer reachable from the writer once their
// charge is released.
func TestSettledRowsAreCollectableWhileTheirSiblingIsWritten(t *testing.T) {
	t.Run("expired row", func(t *testing.T) {
		store := &splitBlockingStore{LogStore: newTestStore(t), blockID: "expiry-fresh", entered: make(chan struct{}), release: make(chan struct{})}
		p, clock := pacedPlugin(t, store)
		row := makeTestLog("expiry-old")
		row.InputHistory = bigText(4 << 20)
		collected := make(chan struct{})
		runtime.SetFinalizer(row, func(*logstore.Log) { close(collected) })
		p.enqueueLogEntry(row, nil)
		row = nil
		clock.advance(writeRowRetention + time.Minute)
		p.enqueueLogEntry(makeTestLog("expiry-fresh"), nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			drainAndWrite(p)
		}()
		awaitEntered(t, store.entered, store.release, done)
		awaitCollected(t, "the expired row", collected, store.release, done)
		if got := p.writerCounters().DroppedByAge; got != 1 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped_by_age %d, charged %d; want 1, 0", got, p.chargedBytes.Load())
		}
	})
	t.Run("confirmed relay update", func(t *testing.T) {
		store := &relayBlockingStore{LogStore: newTestStore(t), entered: make(chan struct{}), release: make(chan struct{})}
		p, _ := pacedPlugin(t, store)
		update := &relayLogUpdate{id: "a", updates: map[string]any{"body": bigText(4 << 20)}}
		collected := make(chan struct{})
		runtime.SetFinalizer(update, func(*relayLogUpdate) { close(collected) })
		p.enqueueEndpointLogUpdate(update)
		p.enqueueEndpointLogUpdate(&relayLogUpdate{id: "b", updates: map[string]any{"status": "success"}})
		update = nil
		done := make(chan struct{})
		go func() {
			defer close(done)
			drainAndWrite(p)
		}()
		awaitEntered(t, store.entered, store.release, done)
		awaitCollected(t, "the confirmed relay update", collected, store.release, done)
		if p.droppedRequests.Load() != 0 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped %d, charged %d; want 0, 0", p.droppedRequests.Load(), p.chargedBytes.Load())
		}
	})
}

// agingRejectStore refuses every insert with a row-level error, counting the
// calls, and runs onCall with the number of each call.
type agingRejectStore struct {
	logstore.LogStore
	calls  int
	onCall func(n int)
}

// BatchCreateIfNotExists counts the call and refuses it.
func (s *agingRejectStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.calls++
	s.onCall(s.calls)
	return errors.New("row rejected by the store")
}

// lastResortPanicStore rejects every insert with a row-level error and panics
// on the third call, the last-resort write of a row whose batch and lone
// attempt were rejected.
type lastResortPanicStore struct {
	logstore.LogStore
	calls   int
	callCtx context.Context // the context of the call that panicked
}

// BatchCreateIfNotExists rejects inserts and panics on the third call.
func (s *lastResortPanicStore) BatchCreateIfNotExists(ctx context.Context, _ []*logstore.Log) error {
	s.calls++
	if s.calls == 3 {
		s.callCtx = ctx
		panic("store failure")
	}
	return errors.New("bad row")
}

// TestLastResortPanicLeavesNoEntryReferenced: a last-resort write that panics
// is recovered with its batch, and the writer keeps no reference to the entry
// it was writing.
func TestLastResortPanicLeavesNoEntryReferenced(t *testing.T) {
	store := &lastResortPanicStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	p.enqueueLogEntry(makeTestLog("last-resort-panic"), nil)
	p.safeProcessBatch(context.Background(), []*writeQueueEntry{<-p.writeQueue})
	if store.calls != 3 {
		t.Fatalf("%d store calls, want the batch, the lone attempt and the last resort", store.calls)
	}
	if p.lastResort != nil {
		t.Fatal("the entry of a last-resort write that panicked is still referenced")
	}
	if store.callCtx == nil || store.callCtx.Err() == nil {
		t.Fatal("the capped context of a last-resort write that panicked is still running")
	}
}

// TestLastResortChecksAgeBeforeEachCall: a row that reaches its retention
// during one of its last-resort calls (its own write, then the individual
// insert) is dropped by age, once, before the next call is sent: the
// individual insert and the stripped salvage are not tried for it.
func TestLastResortChecksAgeBeforeEachCall(t *testing.T) {
	// Calls for one rejected row: 1 the batch, 2 its own write, 3 the
	// individual insert, 4 the stripped salvage.
	for _, drain := range []bool{false, true} {
		for _, expiresDuring := range []int{2, 3} {
			t.Run(fmt.Sprintf("drain %v expires during call %d", drain, expiresDuring), func(t *testing.T) {
				store := &agingRejectStore{LogStore: newTestStore(t)}
				p, clock := pacedPlugin(t, store)
				store.onCall = func(n int) {
					if n == expiresDuring {
						clock.advance(writeRowRetention + time.Minute)
					}
				}
				p.enqueueLogEntry(makeTestLog("last-resort-aging"), nil)
				p.draining.Store(drain)
				drainAndWrite(p)
				if store.calls != expiresDuring {
					t.Errorf("%d calls, want %d: nothing is sent after the row expired", store.calls, expiresDuring)
				}
				if c := p.writerCounters(); c.DroppedByAge != 1 || p.droppedRequests.Load() != 1 || p.chargedBytes.Load() != 0 {
					t.Errorf("dropped_by_age %d, dropped %d, charged %d; want 1, 1, 0", c.DroppedByAge, p.droppedRequests.Load(), p.chargedBytes.Load())
				}
			})
		}
	}
}

// lastResortTransientStore refuses the batch and each of the row's own
// writes with a row-level error and fails each last-resort individual insert
// transiently: calls alternate between the two from the second on. It writes
// the row after 100 calls, so a recovery that never gives up still ends.
type lastResortTransientStore struct {
	logstore.LogStore
	calls   int
	clock   *fakeWriterClock // when set, unpaced counts retry rounds whose write no pause preceded
	paused  int              // pauses seen at the previous call
	unpaced int
	seen    [][]time.Duration // with clock, the pauses recorded when each call entered
}

// BatchCreateIfNotExists refuses as described on the type.
func (s *lastResortTransientStore) BatchCreateIfNotExists(ctx context.Context, entries []*logstore.Log) error {
	s.calls++
	if s.clock != nil {
		s.seen = append(s.seen, s.clock.pauses())
		paused := len(s.clock.pauses())
		if s.calls >= 4 && s.calls%2 == 0 && paused == s.paused {
			s.unpaced++ // a retry round's own write, sent with no pause since the round before
		}
		s.paused = paused
	}
	switch {
	case s.calls > 100:
		return s.LogStore.BatchCreateIfNotExists(ctx, entries)
	case s.calls == 1 || s.calls%2 == 0:
		return errors.New("row rejected by the store")
	}
	return fmt.Errorf("insert: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// endingClock ends the drain's context during a wait and still reports the
// wait finished, as a timer and a cancellation that are ready together can.
type endingClock struct {
	fakeWriterClock
	end context.CancelFunc
}

// Sleep ends the context and returns nil.
func (c *endingClock) Sleep(context.Context, time.Duration) error {
	c.end()
	return nil
}

// TestDrainRoundSendsNothingAfterItsContextEnds: a drain round whose wait
// returns as the drain's context ends sends no further store call; the row
// stays owned by the drain.
func TestDrainRoundSendsNothingAfterItsContextEnds(t *testing.T) {
	store := &lastResortTransientStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.setWriterClock(&endingClock{fakeWriterClock: fakeWriterClock{now: time.Unix(1_800_000_000, 0)}, end: cancel})
	p.enqueueLogEntry(makeTestLog("drain-ended"), nil)
	p.draining.Store(true)
	left := p.safeProcessBatch(ctx, p.takeQueued(nil))
	if store.calls != 3 {
		t.Fatalf("%d calls, want 3: nothing is sent after the drain's context ended", store.calls)
	}
	if len(left) != 1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("handed back %d, dropped %d; want the row kept by the drain", len(left), p.droppedRequests.Load())
	}
}

// transientBatchStore fails every insert transiently and counts the calls.
type transientBatchStore struct {
	logstore.LogStore
	calls int
}

// BatchCreateIfNotExists counts the call and fails it transiently.
func (s *transientBatchStore) BatchCreateIfNotExists(context.Context, []*logstore.Log) error {
	s.calls++
	return fmt.Errorf("insert: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
}

// TestDrainRetrySendsNothingAfterItsContextEnds: a drain retry whose wait
// returns as the drain's context ends sends no further store call; the rows
// stay owned by the drain.
func TestDrainRetrySendsNothingAfterItsContextEnds(t *testing.T) {
	store := &transientBatchStore{LogStore: newTestStore(t)}
	p, _ := pacedPlugin(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.setWriterClock(&endingClock{fakeWriterClock: fakeWriterClock{now: time.Unix(1_800_000_000, 0)}, end: cancel})
	p.enqueueLogEntry(makeTestLog("drain-retry-ended"), nil)
	p.draining.Store(true)
	left := p.safeProcessBatch(ctx, p.takeQueued(nil))
	if store.calls != 1 {
		t.Fatalf("%d calls, want 1: nothing is sent after the drain's context ended", store.calls)
	}
	if len(left) != 1 || p.droppedRequests.Load() != 0 {
		t.Fatalf("handed back %d, dropped %d; want the row kept by the drain", len(left), p.droppedRequests.Load())
	}
}

// TestIndividualOutcomeRetriesAPlainErrorOfAnEndedCall: a plain store error
// from a call whose own context ended, cancelled or past its own deadline
// under a live parent, is retried; the same error from a live call is final.
func TestIndividualOutcomeRetriesAPlainErrorOfAnEndedCall(t *testing.T) {
	plain := errors.New("row rejected by the store")
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if got := individualOutcome(ended, plain); got != rowRetry {
		t.Fatalf("an ended call's plain error gives %v, want a retry", got)
	}
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	expired, cancelExpired := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancelExpired()
	if parent.Err() != nil || !errors.Is(expired.Err(), context.DeadlineExceeded) {
		t.Fatalf("parent %v, child %v; want a live parent and an expired child", parent.Err(), expired.Err())
	}
	if got := individualOutcome(expired, plain); got != rowRetry {
		t.Fatalf("a plain error of a call past its own deadline gives %v, want a retry", got)
	}
	if got := individualOutcome(context.Background(), plain); got != rowDropped {
		t.Fatalf("a live call's plain error gives %v, want a drop", got)
	}
}

// TestLastResortRoundsArePacedAndBoundedInTheDrain: a row whose last-resort
// insert keeps failing transiently goes back through recovery: in the writer
// each round waits for the pacer and the row ends by age; in the drain it
// ends after drainWriteAttempts rounds, each after the first waiting
// drainWriteBackoff, doubled every round.
func TestLastResortRoundsArePacedAndBoundedInTheDrain(t *testing.T) {
	t.Run("writer", func(t *testing.T) {
		store := &lastResortTransientStore{LogStore: newTestStore(t)}
		p, clock := pacedPlugin(t, store)
		store.clock = clock
		p.enqueueLogEntry(makeTestLog("last-resort-rounds"), nil)
		drainAndWrite(p)
		if rounds := (store.calls - 1) / 2; rounds < 2 || store.unpaced != 0 {
			t.Fatalf("%d last-resort rounds, %d of them written with no pause; every round after the first waits for the pacer", rounds, store.unpaced)
		}
		if c := p.writerCounters(); c.DroppedByAge != 1 || p.droppedRequests.Load() != 1 {
			t.Fatalf("dropped_by_age %d, dropped %d; want the row to end by age", c.DroppedByAge, p.droppedRequests.Load())
		}
	})
	t.Run("drain", func(t *testing.T) {
		store := &lastResortTransientStore{LogStore: newTestStore(t)}
		p, clock := pacedPlugin(t, store)
		store.clock = clock
		p.enqueueLogEntry(makeTestLog("last-resort-rounds"), nil)
		p.draining.Store(true)
		drainAndWrite(p)
		if want := 1 + 2*drainWriteAttempts; store.calls != want {
			t.Fatalf("%d calls, want %d: the drain gives up after %d last-resort rounds", store.calls, want, drainWriteAttempts)
		}
		// Each round after the first starts (its own write, calls 4 and 6)
		// only after that round's wait.
		for round := 2; round <= drainWriteAttempts; round++ {
			var want []time.Duration
			for r := 1; r < round; r++ {
				want = append(want, drainWriteBackoff<<(r-1))
			}
			if call := 2 * round; !slices.Equal(store.seen[call-1], want) {
				t.Fatalf("pauses before call %d (round %d) %v, want %v", call, round, store.seen[call-1], want)
			}
		}
		var want []time.Duration
		for round := 1; round < drainWriteAttempts; round++ {
			want = append(want, drainWriteBackoff<<(round-1))
		}
		if got := clock.pauses(); !slices.Equal(got, want) {
			t.Fatalf("pauses between last-resort rounds %v, want %v", got, want)
		}
		if got := p.droppedRequests.Load(); got != 1 {
			t.Fatalf("dropped %d, want 1", got)
		}
	})
}

// failingLookupStore fails every realtime correction lookup with a transient
// error and counts them; inserts are healthy.
type failingLookupStore struct {
	logstore.LogStore
	lookups int
}

// SearchLogs fails the lookups of realtime corrections.
func (s *failingLookupStore) SearchLogs(ctx context.Context, f logstore.SearchFilters, pg logstore.PaginationOptions) (*logstore.SearchResult, error) {
	if f.RealtimeInputItemID != "" {
		s.lookups++
		return nil, fmt.Errorf("search: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT})
	}
	return s.LogStore.SearchLogs(ctx, f, pg)
}

// TestFailingCorrectionDoesNotHoldTheWriter: a transcript correction whose
// lookup keeps failing gets realtimeRequeueAttempts attempts, one per batch,
// going to the back of the queue between them; the writer never waits on it,
// its failures leave the writer-wide backoff alone, and the rows queued
// behind it are written.
func TestFailingCorrectionDoesNotHoldTheWriter(t *testing.T) {
	store := &failingLookupStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	p.EnqueueRealtimeTranscript("failing-lookup", clock.Now(), "item", "hello", "{}")
	for round := 0; round <= realtimeRequeueAttempts; round++ {
		id := fmt.Sprintf("behind-correction-%d", round)
		p.enqueueLogEntry(makeTestLog(id), nil)
		clock.advance(time.Second) // past the correction's own backoff; the writer does not wait for it
		drainAndWrite(p)
		// Checked before the next batch's ordinary write could reset it: the
		// batch writes its row before its correction.
		if p.pacer.step != 0 {
			t.Fatalf("round %d: the correction moved the writer-wide backoff to %s", round, p.pacer.step)
		}
		if _, err := store.FindByID(context.Background(), id); err != nil {
			t.Fatalf("round %d: the row behind the correction was not written: %v", round, err)
		}
		if want := min(round+1, realtimeRequeueAttempts); store.lookups != want {
			t.Fatalf("round %d: %d lookups, want one per batch (%d)", round, store.lookups, want)
		}
		if pending := round+1 < realtimeRequeueAttempts; (len(p.writeQueue) == 1) != pending {
			t.Fatalf("round %d: %d entries queued, want the correction queued only until its last attempt", round, len(p.writeQueue))
		}
	}
	if pauses := clock.pauses(); len(pauses) != 0 {
		t.Fatalf("the writer waited %v on the correction", pauses)
	}
	if p.pacer.step != 0 {
		t.Fatalf("the correction moved the writer-wide backoff to %s", p.pacer.step)
	}
	if store.lookups != realtimeRequeueAttempts {
		t.Fatalf("%d lookups, want %d attempts", store.lookups, realtimeRequeueAttempts)
	}
	if got := p.droppedRequests.Load(); got != 1 {
		t.Fatalf("dropped %d, want the correction once", got)
	}
	if got := p.chargedBytes.Load(); got != 0 {
		t.Fatalf("charged %d, want 0", got)
	}
}

// TestDrainChecksTheAgeOfACorrection: in the drain, an expired correction is
// dropped by age without a lookup.
func TestDrainChecksTheAgeOfACorrection(t *testing.T) {
	store := &failingLookupStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	p.EnqueueRealtimeTranscript("expired-lookup", clock.Now(), "item", "hello", "{}")
	clock.advance(writeRowRetention + time.Minute)
	p.draining.Store(true)
	drainAndWrite(p)
	if store.lookups != 0 {
		t.Fatalf("the expired correction made %d lookups", store.lookups)
	}
	if got := p.writerCounters().DroppedByAge; got != 1 {
		t.Fatalf("dropped_by_age = %d, want 1", got)
	}
}

// shutdownAgentStore holds the first relay insert until its context ends,
// and reconciles agent rows slowly, honoring its context and failing under
// one that already ended; it records the reconciled rows and the deadline of
// every later relay insert and reconciliation.
type shutdownAgentStore struct {
	logstore.LogStore
	plugin       *LoggerPlugin
	relayEntered chan struct{}
	once         sync.Once
	mu           sync.Mutex
	atHandoff    time.Time // the plugin's shutdown deadline when the writer's call ended
	reconciled   []string
	deadlines    []time.Time
}

// BatchCreateRelayLogsIfNotExists holds the first call until ctx ends and
// records the shutdown deadline set by then.
func (s *shutdownAgentStore) BatchCreateRelayLogsIfNotExists(ctx context.Context, logs []*logstore.RelayLog) ([]string, error) {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.relayEntered)
		<-ctx.Done()
		s.mu.Lock()
		s.atHandoff = s.plugin.shutdownDeadline
		s.mu.Unlock()
		return nil, ctx.Err()
	}
	deadline, _ := ctx.Deadline()
	s.mu.Lock()
	s.deadlines = append(s.deadlines, deadline)
	s.mu.Unlock()
	return s.LogStore.BatchCreateRelayLogsIfNotExists(ctx, logs)
}

// ReconcileAgentCorrelation takes a second unless ctx ends first.
func (s *shutdownAgentStore) ReconcileAgentCorrelation(ctx context.Context, logs []*logstore.AgentLog) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}
	deadline, _ := ctx.Deadline()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range logs {
		s.reconciled = append(s.reconciled, l.ID)
	}
	s.deadlines = append(s.deadlines, deadline)
	return nil
}

// TestShutdownReconcilesAgentRowsWithinOneDeadline: agent rows confirmed in a
// batch the shutdown interrupts are reconciled by the drain, under the one
// deadline Cleanup sets for the handoff and the drain, not under a fresh
// timeout of their own.
func TestShutdownReconcilesAgentRowsWithinOneDeadline(t *testing.T) {
	store := &shutdownAgentStore{LogStore: newTestStore(t), relayEntered: make(chan struct{})}
	p := limitedPlugin(t, store, 256<<20, 8)
	store.plugin = p
	// Both rows go in one batch, closed by its size; the timer never fires.
	p.writerConfig.MaxBatchSize = 2
	p.writerConfig.BatchInterval = "1h"
	p.done = make(chan struct{})
	p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "shutdown-agent", Timestamp: time.Now()})
	p.enqueueEndpointLogEntry(&logstore.RelayLog{ID: "shutdown-relay", Timestamp: time.Now()})
	runBatchWriter(p)
	t.Cleanup(func() { _ = p.Cleanup() })
	waitForSignal(t, store.relayEntered, "the writer's relay insert")
	started := time.Now()
	_ = p.Cleanup()
	if elapsed := time.Since(started); elapsed > cleanupDrainTimeout {
		t.Fatalf("Cleanup took %s, more than its %s deadline", elapsed, cleanupDrainTimeout)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := strings.Join(store.reconciled, ","); got != "shutdown-agent" {
		t.Fatalf("reconciled %q, want the confirmed agent row", got)
	}
	limit := started.Add(cleanupDrainTimeout + 500*time.Millisecond)
	if store.atHandoff.IsZero() || store.atHandoff.After(limit) {
		t.Fatalf("shutdown deadline %s when the writer's call ended, want one set before the handoff", store.atHandoff.Format(time.StampMilli))
	}
	if len(store.deadlines) == 0 {
		t.Fatal("the drain made no store call")
	}
	for _, deadline := range store.deadlines {
		if !deadline.Equal(store.atHandoff) {
			t.Fatalf("a drain call ran until %s, want the deadline set before the handoff %s", deadline.Format(time.StampMilli), store.atHandoff.Format(time.StampMilli))
		}
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatalf("dropped %d", p.droppedRequests.Load())
	}
}

// reconcileOnlyStore counts agent inserts per row, cancels the batch on
// cancelID's insert, and blocks the first reconciliation until its context
// ends when blockFirstReconcile is set (signalling reconcileEntered).
type reconcileOnlyStore struct {
	logstore.LogStore
	cancel              context.CancelFunc
	cancelID            string
	blockFirstReconcile bool
	reconcileEntered    chan struct{}
	mu                  sync.Mutex
	inserts             map[string]int
	reconcileCalls      int
	reconciled          []string
	deadlines           []time.Time
}

// BatchCreateAgentLogsIfNotExists counts the rows, cancels on cancelID and
// writes the rest one call per row.
func (s *reconcileOnlyStore) BatchCreateAgentLogsIfNotExists(ctx context.Context, logs []*logstore.AgentLog) ([]string, error) {
	if len(logs) > 1 {
		return nil, errors.New("row rejected")
	}
	s.mu.Lock()
	s.inserts[logs[0].ID]++
	s.mu.Unlock()
	if logs[0].ID == s.cancelID && s.cancel != nil {
		s.cancel()
		return nil, ctx.Err()
	}
	return s.LogStore.BatchCreateAgentLogsIfNotExists(ctx, logs)
}

// ReconcileAgentCorrelation records the rows and the call's deadline; the
// first call blocks until ctx ends when blockFirstReconcile is set.
func (s *reconcileOnlyStore) ReconcileAgentCorrelation(ctx context.Context, logs []*logstore.AgentLog) error {
	s.mu.Lock()
	s.reconcileCalls++
	first := s.reconcileCalls == 1
	s.mu.Unlock()
	if first && s.blockFirstReconcile {
		close(s.reconcileEntered)
		<-ctx.Done()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range logs {
		s.reconciled = append(s.reconciled, l.ID)
	}
	s.deadlines = append(s.deadlines, deadline)
	return nil
}

// TestConfirmedAgentRowsGoToTheDrainForReconciliationOnly: an agent row a
// store call confirmed in a batch that shutdown ends, before or during its
// reconciliation, is handed to the drain as reconciliation work only: it is
// not inserted again, not dropped by age, not counted as lost, and its charge
// is held until the reconciliation ends.
func TestConfirmedAgentRowsGoToTheDrainForReconciliationOnly(t *testing.T) {
	t.Run("ended before reconciliation, retention past", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		store := &reconcileOnlyStore{LogStore: newTestStore(t), cancel: cancel, cancelID: "agent-b", inserts: map[string]int{}}
		p, clock := pacedPlugin(t, store)
		p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-a", Timestamp: time.Now()})
		p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-b", Timestamp: time.Now()})
		left := p.processBatch(ctx, p.takeQueued(nil))
		if len(left) != 2 || p.chargedBytes.Load() == 0 {
			t.Fatalf("handed back %d entries holding %d charged bytes, want both rows still charged", len(left), p.chargedBytes.Load())
		}
		clock.advance(writeRowRetention + time.Minute)
		store.cancel = nil
		p.recoveredBatch = left
		p.drainPending()
		if store.inserts["agent-a"] != 1 {
			t.Errorf("the confirmed row was inserted %d times, want once", store.inserts["agent-a"])
		}
		if got := strings.Join(store.reconciled, ","); got != "agent-a" {
			t.Errorf("reconciled %q, want the confirmed row", got)
		}
		if c := p.writerCounters(); c.DroppedByAge != 1 || p.droppedRequests.Load() != 1 || p.chargedBytes.Load() != 0 {
			t.Errorf("dropped_by_age %d, dropped %d, charged %d; want only the unwritten row lost", c.DroppedByAge, p.droppedRequests.Load(), p.chargedBytes.Load())
		}
	})
	t.Run("ended during reconciliation, through Cleanup", func(t *testing.T) {
		store := &reconcileOnlyStore{LogStore: newTestStore(t), blockFirstReconcile: true, reconcileEntered: make(chan struct{}), inserts: map[string]int{}}
		p := limitedPlugin(t, store, 256<<20, 8)
		p.writerConfig.BatchInterval = "5ms"
		p.done = make(chan struct{})
		p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-mid", Timestamp: time.Now()})
		runBatchWriter(p)
		t.Cleanup(func() { _ = p.Cleanup() })
		waitForSignal(t, store.reconcileEntered, "the writer's reconciliation")
		started := time.Now()
		_ = p.Cleanup()
		store.mu.Lock()
		defer store.mu.Unlock()
		if got := strings.Join(store.reconciled, ","); got != "agent-mid" || store.inserts["agent-mid"] != 1 {
			t.Fatalf("reconciled %q after %d inserts, want the row reconciled by the drain and inserted once", got, store.inserts["agent-mid"])
		}
		for _, deadline := range store.deadlines {
			if deadline.IsZero() || deadline.After(started.Add(cleanupDrainTimeout+500*time.Millisecond)) {
				t.Fatalf("the drain's reconciliation ran until %s, past the shutdown deadline", deadline.Format(time.StampMilli))
			}
		}
		if p.droppedRequests.Load() != 0 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped %d, charged %d; want 0, 0", p.droppedRequests.Load(), p.chargedBytes.Load())
		}
	})
	t.Run("drain deadline during reconciliation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		store := &reconcileOnlyStore{LogStore: newTestStore(t), blockFirstReconcile: true, reconcileEntered: make(chan struct{}), inserts: map[string]int{}}
		p := limitedPlugin(t, store, 256<<20, 8)
		p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-late", Timestamp: time.Now()})
		testDone := make(chan struct{})
		defer close(testDone)
		go func() {
			select {
			case <-store.reconcileEntered:
				cancel()
			case <-testDone:
			}
		}()
		p.draining.Store(true)
		left := p.processBatch(ctx, p.takeQueued(nil))
		if len(left) != 1 || p.chargedBytes.Load() == 0 {
			t.Fatalf("handed back %d entries holding %d charged bytes, want the confirmed row still charged", len(left), p.chargedBytes.Load())
		}
		p.dropEntries(left) // what the drain does with what is left at its deadline
		if p.droppedRequests.Load() != 0 || p.chargedBytes.Load() != 0 {
			t.Fatalf("dropped %d, charged %d: a stored row whose reconciliation was abandoned is not lost", p.droppedRequests.Load(), p.chargedBytes.Load())
		}
	})
}

// cappedLookupStore answers every realtime correction lookup as a call that
// ran out its time cap, and counts them.
type cappedLookupStore struct {
	logstore.LogStore
	lookups int
}

// SearchLogs fails the lookups of realtime corrections with a deadline.
func (s *cappedLookupStore) SearchLogs(ctx context.Context, f logstore.SearchFilters, pg logstore.PaginationOptions) (*logstore.SearchResult, error) {
	if f.RealtimeInputItemID != "" {
		s.lookups++
		return nil, fmt.Errorf("search: %w", context.DeadlineExceeded)
	}
	return s.LogStore.SearchLogs(ctx, f, pg)
}

// TestCorrectionsAfterACappedCallAreRequeued: once one correction's call in
// a batch ran out its time cap, the other corrections of that batch are sent
// to the back of the queue without a call, so a hanging lookup holds the
// writer for one capped call per batch, not one per correction.
func TestCorrectionsAfterACappedCallAreRequeued(t *testing.T) {
	store := &cappedLookupStore{LogStore: newTestStore(t)}
	p, clock := pacedPlugin(t, store)
	for _, item := range []string{"first", "second", "third"} {
		p.EnqueueRealtimeTranscript("capped-lookup", clock.Now(), item, "hello", "{}")
	}
	p.processBatch(context.Background(), p.takeQueued(nil))
	if store.lookups != 1 {
		t.Fatalf("%d lookups in one batch, want 1", store.lookups)
	}
	if len(p.writeQueue) != 3 || p.droppedRequests.Load() != 0 {
		t.Fatalf("%d corrections requeued, %d dropped; want all 3 requeued", len(p.writeQueue), p.droppedRequests.Load())
	}
	// The capped call spent one attempt; the two sent back without a call
	// keep theirs. The capped one is requeued first, ahead of them.
	for i, want := range []int{1, 0, 0} {
		entry := <-p.writeQueue
		if entry.realtimeInput.itemID != []string{"first", "second", "third"}[i] || entry.realtimeInput.attempts != want {
			t.Fatalf("requeued %s with %d attempts, want %s with %d", entry.realtimeInput.itemID, entry.realtimeInput.attempts, []string{"first", "second", "third"}[i], want)
		}
	}
}

// cancelOnNowClock is a fake writer clock that, once armed, cancels a context
// the next time it is read.
type cancelOnNowClock struct {
	*fakeWriterClock
	armed  atomic.Bool
	cancel context.CancelFunc
}

// Now cancels the context when armed, then returns the fake time.
func (c *cancelOnNowClock) Now() time.Time {
	if c.armed.CompareAndSwap(true, false) {
		c.cancel()
	}
	return c.fakeWriterClock.Now()
}

// armingLookupStore ends every correction lookup at the call cap and arms the
// clock on the first, so the batch is cancelled right after that call.
type armingLookupStore struct {
	logstore.LogStore
	clock   *cancelOnNowClock
	lookups int
}

// SearchLogs ends correction lookups at the cap, arming the clock on the first.
func (s *armingLookupStore) SearchLogs(ctx context.Context, f logstore.SearchFilters, pg logstore.PaginationOptions) (*logstore.SearchResult, error) {
	if f.RealtimeInputItemID != "" {
		s.lookups++
		if s.lookups == 1 {
			s.clock.armed.Store(true)
		}
		return nil, fmt.Errorf("search: %w", context.DeadlineExceeded)
	}
	return s.LogStore.SearchLogs(ctx, f, pg)
}

// TestCorrectionsLeftWhenShutdownEndsTheBatchGoToTheDrain: a correction the
// batch did not attempt when shutdown cancelled it is handed back for the
// drain, not sent to a queue producers have filled, where it would be dropped.
func TestCorrectionsLeftWhenShutdownEndsTheBatchGoToTheDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &cancelOnNowClock{fakeWriterClock: &fakeWriterClock{now: time.Unix(1_800_000_000, 0)}, cancel: cancel}
	store := &armingLookupStore{LogStore: newTestStore(t), clock: clock}
	p := limitedPlugin(t, store, 256<<20, 2)
	p.setWriterClock(clock)
	p.EnqueueRealtimeTranscript("shutdown-lookup", clock.Now(), "first", "hello", "{}")
	p.EnqueueRealtimeTranscript("shutdown-lookup", clock.Now(), "second", "hello", "{}")
	batch := p.takeQueued(nil)
	second := batch[1]
	p.enqueueLogEntry(makeTestLog("filler-1"), nil)
	p.enqueueLogEntry(makeTestLog("filler-2"), nil)
	left := p.processBatch(ctx, batch)
	if store.lookups != 1 {
		t.Fatalf("%d lookups, want only the first correction's", store.lookups)
	}
	if len(left) != 1 || left[0] != second {
		t.Fatalf("handed back %d entries, want the correction the batch did not attempt", len(left))
	}
	if second.settled.Load() {
		t.Fatal("the correction handed back must stay owned for the drain")
	}
}

// TestDrainUsesTheShutdownDeadline: the drain's store calls run under the
// deadline Cleanup set for the handoff and the drain together, not under a
// fresh timeout of the drain's own.
func TestDrainUsesTheShutdownDeadline(t *testing.T) {
	store := &reconcileOnlyStore{LogStore: newTestStore(t), inserts: map[string]int{}}
	p := limitedPlugin(t, store, 256<<20, 8)
	p.shutdownDeadline = time.Now().Add(5 * time.Second)
	p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-deadline", Timestamp: time.Now()})
	p.drainPending()
	if len(store.deadlines) != 1 || !store.deadlines[0].Equal(p.shutdownDeadline) {
		t.Fatalf("drain call deadlines %v, want the shutdown deadline %v", store.deadlines, p.shutdownDeadline)
	}
}

// TestDrainWritesAfterTheParentContextEnds: a host may cancel the context the
// plugin was built with before it runs Cleanup; the drain still writes and
// reconciles what is left, bounded by the shutdown deadline alone.
func TestDrainWritesAfterTheParentContextEnds(t *testing.T) {
	store := &reconcileOnlyStore{LogStore: newTestStore(t), inserts: map[string]int{}}
	p := limitedPlugin(t, store, 256<<20, 8)
	parent, cancel := context.WithCancel(context.Background())
	p.ctx = parent
	cancel()
	p.shutdownDeadline = time.Now().Add(5 * time.Second)
	p.enqueueLogEntry(makeTestLog("drained-after-cancel"), nil)
	p.enqueueAgentLogEntry(&logstore.AgentLog{ID: "agent-after-cancel", Timestamp: time.Now()})
	p.drainPending()
	if _, err := store.FindByID(context.Background(), "drained-after-cancel"); err != nil {
		t.Fatalf("the drain did not write the row after the parent context ended: %v", err)
	}
	if got := strings.Join(store.reconciled, ","); got != "agent-after-cancel" {
		t.Fatalf("reconciled %q, want the agent row", got)
	}
	if p.droppedRequests.Load() != 0 {
		t.Fatalf("dropped %d", p.droppedRequests.Load())
	}
}
