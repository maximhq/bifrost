package toolfanout

import (
	"context"
	"sync"
	"testing"
	"time"
)

// gauge counts calls running at once and keeps the peak.
type gauge struct {
	mu        sync.Mutex
	cur, peak int
}

// enter records one more running call.
func (g *gauge) enter() { g.mu.Lock(); g.cur++; g.peak = max(g.peak, g.cur); g.mu.Unlock() }

// leave records one call finishing.
func (g *gauge) leave() { g.mu.Lock(); g.cur--; g.mu.Unlock() }

// reached returns the peak so far.
func (g *gauge) reached() int { g.mu.Lock(); defer g.mu.Unlock(); return g.peak }

// waitUntil polls cond until it holds or the timeout passes.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

// never is an isExempt that exempts no call.
func never(int) bool { return false }

// cancelledResult marks a call that was cancelled while queued.
func cancelledResult(c int) int { return -1 - c }

// sequence returns 0..n-1.
func sequence(n int) []int {
	calls := make([]int, n)
	for i := range calls {
		calls[i] = i
	}
	return calls
}

// TestRunBoundsOrdinaryCallsAndAnswersEveryIndex: past 16 ordinary calls at
// most 16 run at once, results come back by index, and exempt calls never wait.
func TestRunBoundsOrdinaryCallsAndAnswersEveryIndex(t *testing.T) {
	calls := sequence(40)
	g := &gauge{}
	results := Run(context.Background(), calls, func(i int) bool { return i == 39 }, func(c int) int {
		if c != 39 {
			g.enter()
			defer g.leave()
			time.Sleep(10 * time.Millisecond)
		}
		return c * 2
	}, cancelledResult)
	if g.peak > MaxConcurrentCalls {
		t.Errorf("%d ordinary calls ran at once", g.peak)
	}
	for i, r := range results {
		if r != i*2 {
			t.Fatalf("results[%d] = %d", i, r)
		}
	}
}

// TestRunSixteenOrFewerStartTogether: 16 or fewer ordinary calls all start at once.
func TestRunSixteenOrFewerStartTogether(t *testing.T) {
	g := &gauge{}
	Run(context.Background(), make([]int, MaxConcurrentCalls), never, func(int) int {
		g.enter()
		defer g.leave()
		waitUntil(2*time.Second, func() bool { return g.reached() >= MaxConcurrentCalls })
		return 0
	}, cancelledResult)
	if g.peak != MaxConcurrentCalls {
		t.Errorf("peak %d, want %d", g.peak, MaxConcurrentCalls)
	}
}

// TestRunExemptCallsStartBeforeQueuedOrdinaryCalls: an exempt call listed
// after many ordinary calls starts while every ordinary slot is held.
func TestRunExemptCallsStartBeforeQueuedOrdinaryCalls(t *testing.T) {
	calls := sequence(30)
	exemptDone := make(chan struct{})
	timedOut := false
	var mu sync.Mutex
	Run(context.Background(), calls, func(c int) bool { return c == 29 }, func(c int) int {
		if c == 29 {
			close(exemptDone)
			return c
		}
		select {
		case <-exemptDone:
		case <-time.After(2 * time.Second):
			mu.Lock()
			timedOut = true
			mu.Unlock()
		}
		return c
	}, cancelledResult)
	if timedOut {
		t.Error("ordinary calls waited out their timeout: the exempt call did not start first")
	}
}

// TestRunCancelledQueueAnswersEveryCall: when ctx is done while ordinary calls
// are still queued, those calls are not run and each gets the cancelled
// result; the calls already running finish with their own result.
func TestRunCancelledQueueAnswersEveryCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := sequence(40)
	var mu sync.Mutex
	ran := 0
	results := Run(ctx, calls, never, func(c int) int {
		mu.Lock()
		ran++
		started := ran
		mu.Unlock()
		if started == MaxConcurrentCalls {
			cancel()
		}
		return c
	}, cancelledResult)
	if ran >= len(calls) {
		t.Fatalf("every call ran although ctx was cancelled after %d started", MaxConcurrentCalls)
	}
	cancelledCount := 0
	for i, r := range results {
		switch r {
		case i:
		case cancelledResult(i):
			cancelledCount++
		default:
			t.Fatalf("results[%d] = %d: neither its own nor the cancelled result", i, r)
		}
	}
	if cancelledCount+ran != len(calls) {
		t.Errorf("%d ran and %d cancelled, want %d results", ran, cancelledCount, len(calls))
	}
}

// TestRunNestedRunHasItsOwnBound: a Run started from inside a running call has
// its own 16 slots, even while the outer Run holds all of its own.
func TestRunNestedRunHasItsOwnBound(t *testing.T) {
	outer := &gauge{}
	inner := &gauge{}
	Run(context.Background(), sequence(20), never, func(c int) int {
		outer.enter()
		defer outer.leave()
		waitUntil(2*time.Second, func() bool { return outer.reached() >= MaxConcurrentCalls })
		if c == 0 {
			Run(context.Background(), sequence(20), never, func(int) int {
				inner.enter()
				defer inner.leave()
				waitUntil(2*time.Second, func() bool { return inner.reached() >= MaxConcurrentCalls })
				return 0
			}, cancelledResult)
		}
		return c
	}, cancelledResult)
	if outer.reached() != MaxConcurrentCalls {
		t.Errorf("outer peak %d, want %d", outer.reached(), MaxConcurrentCalls)
	}
	if inner.reached() != MaxConcurrentCalls {
		t.Errorf("inner peak %d, want %d while the outer run held all its slots", inner.reached(), MaxConcurrentCalls)
	}
}

// TestRunNoCalls: an empty turn returns an empty result slice.
func TestRunNoCalls(t *testing.T) {
	if got := Run(context.Background(), nil, never, func(c int) int { return c }, cancelledResult); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}
