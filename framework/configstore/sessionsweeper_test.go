package configstore

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type recordingSessionExpiryStore struct {
	mu    sync.Mutex
	calls int
	seen  chan time.Duration
}

func (s *recordingSessionExpiryStore) DeleteOrphanedSessions(_ context.Context, retention time.Duration) (int64, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	select {
	case s.seen <- retention:
	default:
	}
	return 0, nil
}

func (s *recordingSessionExpiryStore) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestSessionSweepWorkerRunsImmediatelyAndStops(t *testing.T) {
	store := &recordingSessionExpiryStore{seen: make(chan time.Duration, 2)}
	worker := NewSessionSweepWorker(store, time.Hour, 30*24*time.Hour, nil)
	require.NotNil(t, worker)
	worker.Start(context.Background())

	select {
	case retention := <-store.seen:
		require.Equal(t, 30*24*time.Hour, retention)
	case <-time.After(time.Second):
		t.Fatal("expected an immediate session expiry sweep")
	}

	worker.Stop()
	worker.Stop()
	calls := store.callCount()
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, calls, store.callCount(), "worker must stop after Stop")
}

func TestSessionSweepWorkerRejectsNonPositiveInterval(t *testing.T) {
	worker := NewSessionSweepWorker(&recordingSessionExpiryStore{seen: make(chan time.Duration, 1)}, 0, 30*24*time.Hour, nil)
	require.Nil(t, worker)
}

func TestSessionSweepWorkerStopBeforeStart(t *testing.T) {
	store := &recordingSessionExpiryStore{seen: make(chan time.Duration, 1)}
	worker := NewSessionSweepWorker(store, time.Hour, 30*24*time.Hour, nil)
	worker.Stop()
	worker.Start(context.Background())
	require.Equal(t, 0, store.callCount())
}

func TestSessionSweepWorkerSweepGate(t *testing.T) {
	store := &recordingSessionExpiryStore{seen: make(chan time.Duration, 1)}
	worker := NewSessionSweepWorker(store, time.Hour, 30*24*time.Hour, nil)
	gateCalled := make(chan struct{}, 1)
	worker.SetShouldSweepGate(func(context.Context) bool {
		gateCalled <- struct{}{}
		return false
	})
	worker.Start(context.Background())
	select {
	case <-gateCalled:
	case <-time.After(time.Second):
		t.Fatal("expected sweep gate to be checked")
	}
	worker.Stop()
	require.Equal(t, 0, store.callCount())
}

func TestSessionSweepWorkerConcurrentStartStop(t *testing.T) {
	store := &recordingSessionExpiryStore{seen: make(chan time.Duration, 10)}
	worker := NewSessionSweepWorker(store, time.Hour, 30*24*time.Hour, nil)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); worker.Start(context.Background()) }()
		go func() { defer wg.Done(); worker.Stop() }()
	}
	wg.Wait()
	worker.Stop()
	worker.Start(context.Background())
	require.LessOrEqual(t, store.callCount(), 1)
}
