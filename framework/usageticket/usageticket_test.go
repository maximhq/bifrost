package usageticket

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// enabledBook returns a book that takes tickets with a log part. It is thawed and disabled when tb ends, so
// enabledBooks goes back to what it was and a later benchmark of a disabled book measures the fast path.
func enabledBook(tb testing.TB) *Book {
	b := NewBook()
	b.Enable()
	tb.Cleanup(func() {
		b.Thaw()
		b.Disable()
	})
	return b
}

// drainCtx bounds a drain the test expects to complete, so a drain that waits on the wrong ticket fails at
// its own assertion instead of at the suite timeout.
func drainCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestDisabledBookTakesNoTickets checks that a node that cannot run a usage sync pays nothing per request.
func TestDisabledBookTakesNoTickets(t *testing.T) {
	b := NewBook()
	require.Nil(t, b.Enter(nil, []string{"a"}, nil, nil))
	require.Zero(t, b.Outstanding())
	// A nil ticket and a nil claim are safe to release.
	var ticket *Ticket
	ticket.Charged()
	ticket.Logged()
	ticket.Extend(nil, []string{"a"}, nil)
	var claim *Claim
	claim.Park()
	claim.Unpark()
	claim.Done()
}

// TestDisableStopsTakingTicketsAndForgetsTheOnesTaken checks that a book switched off between syncs takes no
// ticket and forgets the ones taken, which no request can release once no book is enabled.
func TestDisableStopsTakingTicketsAndForgetsTheOnesTaken(t *testing.T) {
	b := enabledBook(t)
	held := b.Enter(nil, []string{"a"}, nil, nil)
	require.NotNil(t, held)
	b.Disable()
	require.False(t, b.Enabled())
	require.Nil(t, b.Enter(nil, []string{"a"}, nil, nil))
	require.Zero(t, b.Outstanding())
	held.Charged()
	held.Logged()
	b.Enable()
	require.NotNil(t, b.Enter(nil, []string{"a"}, nil, nil))
	b.Disable()
}

// TestDisableDuringFreezeStillDrains checks that a book disabled while a batch is frozen still lets the
// requests it is draining release their tickets through their claims, and that the thaw finishes the disable.
func TestDisableDuringFreezeStillDrains(t *testing.T) {
	base := enabledBooks.Load()
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	Attach(ctx, ticket)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	b.Disable()
	require.True(t, b.Enabled(), "a disable during a freeze waits for the thaw")
	require.Equal(t, 1, b.Outstanding(), "a freeze in place keeps draining")

	// A new request on the frozen counter still waits at the gate.
	late := make(chan *Ticket, 1)
	go func() { late <- b.Enter(nil, []string{"a"}, nil, nil) }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)

	ticket.Charged()
	End(ctx)
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, b.WaitDrained(drainCtx), "the claim released the log part after Disable")

	require.Equal(t, base+1, enabledBooks.Load(), "counted until the thaw")
	b.Thaw()
	require.Equal(t, base, enabledBooks.Load(), "the thaw finished the disable")
	require.False(t, b.Enabled())
	require.Nil(t, receiveWithin(t, late, "the waiting request to wake"), "the request that waited takes no ticket in the disabled book")
	require.Zero(t, b.Outstanding())
	require.Error(t, b.Freeze(CounterRefs("a"), time.Minute, 0), "a disabled book cannot be frozen")
}

// TestEnterAfterDisableTakesNoTicket checks that a request waiting on a frozen counter when the book is
// disabled gets no ticket once the thaw wakes it, since nothing would release one.
func TestEnterAfterDisableTakesNoTicket(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	entered := make(chan *Ticket, 1)
	go func() { entered <- b.Enter(nil, []string{"a"}, nil, nil) }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)
	b.Disable()
	b.Thaw()
	require.Nil(t, receiveWithin(t, entered, "the waiting request to wake"))
	require.Zero(t, b.Outstanding())
}

// TestTicketAttachedAfterDoneWaitsForItsEnd checks that a ticket a later attempt attaches after the first
// attempt's logging hook returned keeps its log part until the later attempt's own End.
func TestTicketAttachedAfterDoneWaitsForItsEnd(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := b.Enter(nil, []string{"a"}, nil, nil)
	Attach(ctx, first)
	first.Charged()
	End(ctx)
	require.Zero(t, b.Outstanding())

	second := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, second)
	Attach(ctx, second)
	second.Charged()
	require.Equal(t, 1, b.Outstanding(), "the second attempt's row is not queued until its own End")
	End(ctx)
	require.Zero(t, b.Outstanding(), "the second attempt's End released its ticket")
}

// leaseArming is one lease timer a book armed, captured instead of scheduled.
type leaseArming struct {
	after time.Duration
	fire  func()
}

// captureLeases makes the books of the test arm no real lease timers and returns the armings in order, so the
// test runs each registered callback when it chooses.
func captureLeases(t *testing.T) *[]leaseArming {
	var armed []leaseArming
	previous := afterFunc
	afterFunc = func(d time.Duration, f func()) *time.Timer {
		armed = append(armed, leaseArming{after: d, fire: f})
		return time.NewTimer(time.Hour)
	}
	t.Cleanup(func() { afterFunc = previous })
	return &armed
}

// TestStaleLeaseCallbackLeavesTheNextFreeze checks that the lease callback of a freeze that already ended,
// run after the next freeze began as a callback that fired and then waited on the lock would, thaws nothing.
func TestStaleLeaseCallbackLeavesTheNextFreeze(t *testing.T) {
	armed := captureLeases(t)
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	b.Thaw()
	require.NoError(t, b.Freeze(CounterRefs("b"), time.Minute, 0))
	require.Len(t, *armed, 2)
	(*armed)[0].fire()
	require.True(t, b.Frozen(), "the first freeze's callback ended the second freeze")
	(*armed)[1].fire()
	require.False(t, b.Frozen(), "the second freeze's own callback did not end it")
}

// TestDrainedTicketExtendsWithoutWaiting checks that a ticket the freeze is draining can take a frozen counter
// it learns about while it charges, since the freeze waits for it anyway, and that the counter is really added:
// a later freeze of that counter alone drains the ticket.
func TestDrainedTicketExtendsWithoutWaiting(t *testing.T) {
	b := enabledBook(t)
	settlement := b.Enter(nil, []string{"a"}, nil, nil)
	require.NoError(t, b.Freeze(CounterRefs("a", "m"), time.Minute, 0))
	extended := make(chan struct{})
	go func() {
		settlement.Extend(nil, []string{"m"}, nil)
		close(extended)
	}()
	select {
	case <-extended:
	case <-time.After(5 * time.Second):
		t.Fatal("a drained ticket waited for the thaw its own drain holds up")
	}
	// The ticket now charges m too, so a freeze of m alone, with the ticket still held, drains it.
	holdUntilCleanup(t, settlement)
	b.Thaw()
	require.NoError(t, b.Freeze(CounterRefs("m"), time.Minute, 0))
	_, drained := startDrain(t, b)
	settlement.Charged()
	settlement.Logged()
	require.NoError(t, awaitDrain(t, drained))
	b.Thaw()
}

// TestFallbackOfDrainedClaimJoinsDrain checks that a fallback attempt does not wait on a counter frozen by a
// freeze that drains its request's earlier attempt. The earlier ticket stays held until the request's log row
// is written at trace end, after the fallback charges, so a wait would stall the drain until the lease ends.
// The fallback's ticket joins the running drain instead, which then waits for it as well.
func TestFallbackOfDrainedClaimJoinsDrain(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
	Attach(ctx, first)
	first.Charged()
	ClaimOf(ctx).Park() // the row waits for the trace to end
	ClaimOf(ctx).Done()
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	poll, drained := startDrain(t, b)

	entered := make(chan *Ticket, 1)
	go func() { entered <- b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil) }()
	fallback := receiveWithin(t, entered, "the fallback attempt to enter past the freeze")
	require.NotNil(t, fallback)
	Attach(ctx, fallback)

	// The trace ends: the row is queued and releases the log part of both tickets. The fallback still holds
	// its charge, and the drain, which started before the fallback entered, must wait for it.
	ClaimOf(ctx).Done()
	ClaimOf(ctx).Unpark()
	polls := poll.polls.Load()
	require.Eventually(t, func() bool { return poll.polls.Load() > polls+2 }, 5*time.Second, time.Millisecond)
	select {
	case err := <-drained:
		t.Fatalf("the drain returned %v while the fallback's charge was held", err)
	default:
	}
	fallback.Charged()
	require.NoError(t, awaitDrain(t, drained))
	require.Zero(t, b.Thaw().Waited)
}

// TestExtendOfDrainedClaimJoinsDrain checks that a ticket whose request holds a ticket the freeze drains can
// extend onto a frozen counter without waiting, as a fallback's Enter can, and that the drain then waits for
// it. Waiting would stall the drain, since the drained ticket stays held until the request's row is written.
func TestExtendOfDrainedClaimJoinsDrain(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
	Attach(ctx, first)
	first.Charged()
	ClaimOf(ctx).Park() // the row waits for the trace to end
	ClaimOf(ctx).Done()
	second := b.Enter(ClaimOf(ctx), []string{"b"}, nil, nil)
	holdUntilCleanup(t, second)
	Attach(ctx, second)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	poll, drained := startDrain(t, b)

	extended := make(chan struct{})
	go func() {
		second.Extend(ClaimOf(ctx), []string{"a"}, nil)
		close(extended)
	}()
	receiveWithin(t, extended, "the extend to pass the freeze through its claim")

	// The row is queued and releases the log part of both tickets. The second ticket still holds its charge,
	// and the drain must wait for it.
	ClaimOf(ctx).Done()
	ClaimOf(ctx).Unpark()
	polls := poll.polls.Load()
	require.Eventually(t, func() bool { return poll.polls.Load() > polls+2 }, 5*time.Second, time.Millisecond)
	select {
	case err := <-drained:
		t.Fatalf("the drain returned %v while the extended ticket's charge was held", err)
	default:
	}
	second.Charged()
	require.NoError(t, awaitDrain(t, drained))
	require.Zero(t, b.Thaw().Waited)
}

// TestDrainWaitsForATicketOfAFrozenRateLimit checks that a ticket tracks the rate limits it was entered with,
// not only its budgets: a freeze of the rate limit alone drains it, until both parts are released.
func TestDrainWaitsForATicketOfAFrozenRateLimit(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"b"}, []string{"r"}, nil)
	holdUntilCleanup(t, ticket)
	require.NoError(t, b.Freeze(CounterRefs("r"), time.Minute, 0))
	poll, drained := startDrain(t, b)
	ticket.Charged()
	polls := poll.polls.Load()
	require.Eventually(t, func() bool { return poll.polls.Load() > polls+2 }, 5*time.Second, time.Millisecond)
	select {
	case err := <-drained:
		t.Fatalf("the drain returned %v while the ticket's log part was held", err)
	default:
	}
	ticket.Logged()
	require.NoError(t, awaitDrain(t, drained))
	b.Thaw()
}

// TestReleasedTicketExtendWaitsDespiteItsClaim checks that a released ticket waits for the thaw to extend onto a
// frozen counter even when its claim holds another ticket the freeze drains: nothing would add the released
// ticket to the drain, so its new counter would charge unseen.
func TestReleasedTicketExtendWaitsDespiteItsClaim(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	held := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
	holdUntilCleanup(t, held)
	Attach(ctx, held)
	released := b.Enter(ClaimOf(ctx), []string{"b"}, nil, nil)
	Attach(ctx, released)
	released.Charged()
	released.Logged()
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))

	extended := make(chan struct{})
	go func() {
		released.Extend(ClaimOf(ctx), []string{"a"}, nil)
		close(extended)
	}()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond,
		"the released ticket extended onto a frozen counter through its claim")
	b.Thaw()
	receiveWithin(t, extended, "the extend to finish after the thaw")
}

// TestWaiterTakesATicketFromABookEnabledAgain checks that a request waiting on a freeze while the book is
// disabled, then enabled again before it wakes, takes its ticket from the enabled book.
func TestWaiterTakesATicketFromABookEnabledAgain(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	entered := make(chan *Ticket, 1)
	go func() { entered <- b.Enter(nil, []string{"a"}, nil, nil) }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)
	b.Disable()
	// The thaw finishes the disable, and the book is enabled again before the waiter can take the lock.
	b.mu.Lock()
	b.thawLocked()
	b.enableLocked()
	b.mu.Unlock()
	ticket := receiveWithin(t, entered, "the waiting request to wake")
	require.NotNil(t, ticket, "the waiter took no ticket from the book enabled again")
	holdUntilCleanup(t, ticket)
	require.Equal(t, 1, b.Outstanding())
}

// TestAgedParkedTicketIsNotForgotten checks that a freeze never forgets a ticket whose request has a row
// parked, however old the ticket and the park are, and that a ticket's age counts from its last park change,
// so one whose row left the park recently is not forgotten either.
func TestAgedParkedTicketIsNotForgotten(t *testing.T) {
	aged := time.Now().Add(-2 * leakAfter)
	cases := []struct {
		name   string
		unpark bool      // the row left the park before the freeze, with the hook not yet returned
		change time.Time // when the claim last parked or left the park
	}{
		{name: "parked long ago", change: aged},
		{name: "left the park recently", unpark: true, change: time.Now()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := enabledBook(t)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ticket := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
			holdUntilCleanup(t, ticket)
			Attach(ctx, ticket)
			ticket.Charged()
			claim := ClaimOf(ctx)
			claim.Park()
			if tc.unpark {
				claim.Unpark()
			}
			b.mu.Lock()
			ticket.started = aged
			claim.mu.Lock()
			claim.parkChanged = tc.change
			claim.mu.Unlock()
			b.mu.Unlock()

			require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
			require.Equal(t, 1, b.Outstanding(), "the freeze forgot a ticket whose row is on its way")
			_, drained := startDrain(t, b)
			if !tc.unpark {
				claim.Unpark()
			}
			claim.Done()
			require.NoError(t, awaitDrain(t, drained))
			b.Thaw()
		})
	}
}

// TestUnparkedAgedTicketIsForgotten checks that a ticket whose row left the park long ago, and that was never
// released, is still forgotten as leaked.
func TestUnparkedAgedTicketIsForgotten(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ticket := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
	holdUntilCleanup(t, ticket)
	Attach(ctx, ticket)
	claim := ClaimOf(ctx)
	claim.Park()
	claim.Unpark()
	b.mu.Lock()
	ticket.started = time.Now().Add(-2 * leakAfter)
	claim.mu.Lock()
	claim.parkChanged = time.Now().Add(-2 * leakAfter)
	claim.mu.Unlock()
	b.mu.Unlock()
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	require.NoError(t, b.WaitDrained(drainCtx(t)))
	require.Zero(t, b.Outstanding())
	b.Thaw()
}

// TestReleasedClaimDoesNotPassFreeze checks that a request whose drained ticket is already released waits for
// the thaw like any other: its drain may have completed, so a charge now would land in the batch being committed.
func TestReleasedClaimDoesNotPassFreeze(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil)
	Attach(ctx, first)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	first.Charged()
	first.Logged()
	require.NoError(t, b.WaitDrained(drainCtx(t)))

	entered := make(chan *Ticket, 1)
	go func() { entered <- b.Enter(ClaimOf(ctx), []string{"a"}, nil, nil) }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)
	b.Thaw()
	later := receiveWithin(t, entered, "the waiting request to wake")
	require.NotNil(t, later)
	later.Charged()
	later.Logged()
}

// TestReleasedTicketExtendWaitsForThaw checks that a ticket the freeze captured but that is already released
// waits for the thaw to extend to a frozen counter: its drain may have completed, so a charge now would land in
// the batch being committed.
func TestReleasedTicketExtendWaitsForThaw(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	require.NoError(t, b.Freeze(CounterRefs("a", "m"), time.Minute, 0))
	ticket.Charged()
	ticket.Logged()
	require.NoError(t, b.WaitDrained(drainCtx(t)))

	extended := make(chan struct{})
	go func() {
		ticket.Extend(nil, []string{"m"}, nil)
		close(extended)
	}()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)
	select {
	case <-extended:
		t.Fatal("a released ticket extended to a frozen counter during the freeze")
	default:
	}
	b.Thaw()
	receiveWithin(t, extended, "the extend to finish after the thaw")
}

// TestAFreezeHoldsOneConsumersCounterOfALimit checks that a freeze of a limit's counter holds the requests of the
// consumer it names, whether the ticket is new, extended or already held, and none of another consumer's.
func TestAFreezeHoldsOneConsumersCounterOfALimit(t *testing.T) {
	ref := func(consumer string) schemas.LimitRef {
		return schemas.LimitRef{ID: "l", ConsumerType: "consumer", ConsumerID: consumer}
	}
	b := enabledBook(t)
	settlement := b.Enter(nil, []string{"b"}, nil, nil)
	require.NoError(t, b.Freeze([]schemas.LimitRef{ref("ana")}, time.Minute, 0))
	b.Enter(nil, nil, nil, schemas.LimitRefs{ref("bo")})
	b.Enter(nil, []string{"l"}, nil, nil)
	require.NoError(t, b.WaitDrained(context.Background()), "neither another consumer nor the limit's owner is held")
	entered := make(chan struct{}, 2)
	go func() { b.Enter(nil, nil, nil, schemas.LimitRefs{ref("ana")}); entered <- struct{}{} }()
	go func() { settlement.Extend(nil, nil, schemas.LimitRefs{ref("ana")}); entered <- struct{}{} }()
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 2 }, 5*time.Second, time.Millisecond)
	require.Empty(t, entered)
	b.Thaw()
	<-entered
	<-entered
	require.NoError(t, b.Freeze([]schemas.LimitRef{ref("ana")}, time.Minute, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.Error(t, b.WaitDrained(ctx), "both charges are still held")
}

// TestWaitersCountInTheFreezeThatHoldsThem checks that a request still counted as a waiter of an ended freeze
// does not count toward the next freeze unless that freeze holds it, and is counted again when it does. The
// test thaws and starts the second freeze under one hold of the book's lock, so the waiter cannot resume in
// between and always wakes into the second freeze.
func TestWaitersCountInTheFreezeThatHoldsThem(t *testing.T) {
	cases := []struct {
		name   string
		second []schemas.LimitRef // the counters of the second freeze
		held   bool               // the second freeze holds the waiter
	}{
		{name: "another counter", second: CounterRefs("b"), held: false},
		{name: "the same counter", second: CounterRefs("a"), held: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := enabledBook(t)
			require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 1))
			entered := make(chan *Ticket, 1)
			go func() { entered <- b.Enter(nil, []string{"a"}, nil, nil) }()
			require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond)
			b.mu.Lock()
			b.thawLocked()
			err := b.freezeLocked(tc.second, time.Minute, 1)
			b.mu.Unlock()
			require.NoError(t, err)

			if !tc.held {
				ticket := receiveWithin(t, entered, "the waiting request to wake")
				require.NotNil(t, ticket)
				holdUntilCleanup(t, ticket)
				b.mu.Lock()
				waiters := b.waiters
				b.mu.Unlock()
				require.Zero(t, waiters, "the first freeze's waiter counted toward the second")
				stats := b.Thaw()
				require.Zero(t, stats.Waited)
				require.False(t, stats.Overflowed)
				return
			}
			// The waiter wakes into the second freeze, sees its counter still frozen and is counted there once.
			require.Eventually(t, func() bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				return b.waiters == 1 && b.stats.Waited == 1
			}, 5*time.Second, time.Millisecond, "the second freeze did not count the waiter it holds")
			stats := b.Thaw()
			require.Equal(t, 1, stats.Waited)
			require.Equal(t, 1, stats.PeakWaiters)
			require.False(t, stats.Overflowed)
			ticket := receiveWithin(t, entered, "the waiting request to wake")
			require.NotNil(t, ticket)
			holdUntilCleanup(t, ticket)
			b.mu.Lock()
			waiters := b.waiters
			b.mu.Unlock()
			require.Zero(t, waiters, "the waiter was not uncounted when it took its ticket")
		})
	}
}

// pollingCtx tells the test when WaitDrained waits. WaitDrained calls Done only after it has read its freeze
// and found a ticket still held, so each call is one poll of a held ticket.
type pollingCtx struct {
	context.Context
	once    sync.Once
	polling chan struct{} // closed at the first poll
	polls   atomic.Int64
}

// Done counts a poll and signals the first, then behaves as the wrapped context.
func (c *pollingCtx) Done() <-chan struct{} {
	c.polls.Add(1)
	c.once.Do(func() { close(c.polling) })
	return c.Context.Done()
}

// startDrain runs WaitDrained in the background and returns once it polls a held ticket, with its context and
// the channel its result arrives on. It fails the test if the drain returns first. The test's cleanup cancels
// the drain and waits for it, so a failed assertion leaves no worker behind.
func startDrain(t *testing.T, b *Book) (*pollingCtx, <-chan error) {
	t.Helper()
	base, cancel := context.WithCancel(context.Background())
	ctx := &pollingCtx{Context: base, polling: make(chan struct{})}
	drained := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		drained <- b.WaitDrained(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("WaitDrained ignored the cancellation of its context")
		}
	})
	select {
	case <-ctx.polling:
	case err := <-drained:
		t.Fatalf("WaitDrained returned %v before it polled a held ticket", err)
	case <-time.After(5 * time.Second):
		t.Fatal("WaitDrained never polled a held ticket")
	}
	return ctx, drained
}

// receiveWithin returns the next value from ch, failing the test if none arrives within five seconds.
func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// waitWithin waits for wg, failing the test if it takes longer than five seconds.
func waitWithin(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	receiveWithin(t, done, what)
}

// awaitDrain returns the drain's result, failing the test if it takes longer than five seconds.
func awaitDrain(t *testing.T, drained <-chan error) error {
	t.Helper()
	select {
	case err := <-drained:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("WaitDrained did not return")
		return nil
	}
}

// holdUntilCleanup releases both parts of the ticket when the test ends, so a failed assertion leaves no
// ticket held. Releasing twice is harmless.
func holdUntilCleanup(t *testing.T, ticket *Ticket) {
	t.Cleanup(func() {
		ticket.Charged()
		ticket.Logged()
	})
}

// TestWaitDrainedFailsWhenTheFreezeEnds checks that a drain that began under a freeze reports the freeze's end,
// also once a newer freeze is in place and the ticket was released.
func TestWaitDrainedFailsWhenTheFreezeEnds(t *testing.T) {
	b := enabledBook(t)
	held := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, held)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	_, drained := startDrain(t, b)
	b.mu.Lock()
	arm := b.leaseArm
	b.mu.Unlock()
	b.leaseExpired(arm)
	require.NoError(t, b.Freeze(CounterRefs("b"), time.Minute, 0))
	held.Charged()
	held.Logged()
	require.ErrorIs(t, awaitDrain(t, drained), errFreezeEnded)
}

// releasingCtx is a cancelled context that releases its ticket when WaitDrained first polls it, so the
// ticket drains between WaitDrained's check and its noticing the cancellation.
type releasingCtx struct {
	context.Context
	ticket *Ticket
}

// Done releases the ticket, then behaves as the wrapped, cancelled context.
func (c *releasingCtx) Done() <-chan struct{} {
	c.ticket.Charged()
	c.ticket.Logged()
	return c.Context.Done()
}

// TestWaitDrainedSucceedsWhenTheDrainBeatsTheCancellation checks that a drain whose tickets released before it
// noticed its context ended reports success, not the cancellation.
func TestWaitDrainedSucceedsWhenTheDrainBeatsTheCancellation(t *testing.T) {
	b := enabledBook(t)
	held := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, held)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, b.WaitDrained(&releasingCtx{Context: cancelled, ticket: held}))
}

// TestWaitDrainedNeedsAFreeze checks that a drain with no freeze in place fails instead of reporting success.
func TestWaitDrainedNeedsAFreeze(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	b.Thaw()
	require.ErrorContains(t, b.WaitDrained(drainCtx(t)), "no freeze is in place")
}

// TestRenewReschedulesTheLease checks that a renewal arms a timer for the renewed lease, and that the timer
// it replaced, firing late, leaves the renewed freeze in place while the renewed one ends it.
func TestRenewReschedulesTheLease(t *testing.T) {
	armed := captureLeases(t)
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Hour, 0))
	b.Renew(20 * time.Millisecond)
	require.Len(t, *armed, 2)
	require.Equal(t, time.Hour, (*armed)[0].after)
	require.Equal(t, 20*time.Millisecond, (*armed)[1].after, "the renewal did not arm the renewed lease")
	(*armed)[0].fire()
	require.True(t, b.Frozen(), "the replaced lease ended a renewed freeze")
	(*armed)[1].fire()
	require.False(t, b.Frozen(), "the renewed lease did not end the freeze")
}

// TestWaitDrainedReturnsWhenTheFreezeEndsWithTicketsHeld checks that a drain whose freeze ends while a ticket
// is still held returns at once, instead of polling until the ticket is released or its context ends.
func TestWaitDrainedReturnsWhenTheFreezeEndsWithTicketsHeld(t *testing.T) {
	armed := captureLeases(t)
	b := enabledBook(t)
	held := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, held)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	_, drained := startDrain(t, b)
	(*armed)[0].fire()
	// The ticket stays held until cleanup, so only the end of the freeze can wake the drain.
	require.ErrorIs(t, awaitDrain(t, drained), errFreezeEnded)
}

// TestUnparkWaitsForTheLaterAttemptsEnd checks that with a row of the first attempt parked, a ticket a later
// attempt attaches holds the claim open: the Unpark releases nothing until the later attempt's End.
func TestUnparkWaitsForTheLaterAttemptsEnd(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, first)
	Attach(ctx, first)
	first.Charged()
	claim := ClaimOf(ctx)
	claim.Park()
	End(ctx)
	require.Equal(t, 1, b.Outstanding(), "the parked row holds the first ticket")

	second := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, second)
	Attach(ctx, second)
	second.Charged()
	claim.Unpark()
	require.Equal(t, 2, b.Outstanding(), "the second attempt has not reached its End, so the Unpark releases nothing")
	End(ctx)
	require.Zero(t, b.Outstanding(), "the second attempt's End released both tickets")
}

// TestTicketNeedsBothPartsReleased checks that a ticket stays outstanding until its charge and its log row
// are both released, in either order, and that releasing a part twice does nothing.
func TestTicketNeedsBothPartsReleased(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a", "b"}, nil, nil)
	require.Equal(t, 1, b.Outstanding())
	ticket.Charged()
	ticket.Charged()
	require.Equal(t, 1, b.Outstanding(), "the log part is still held")
	ticket.Logged()
	ticket.Logged()
	require.Zero(t, b.Outstanding())

	other := b.Enter(nil, []string{"a"}, nil, nil)
	other.Logged()
	require.Equal(t, 1, b.Outstanding())
	other.Charged()
	require.Zero(t, b.Outstanding())
}

// TestFreezeDrainsOnlyTicketsOfTheBatch checks that a freeze waits for the tickets that touch its counters,
// and not for a ticket on other counters, and that a request on other counters is never made to wait.
func TestFreezeDrainsOnlyTicketsOfTheBatch(t *testing.T) {
	b := enabledBook(t)
	touching := b.Enter(nil, []string{"a", "x"}, nil, nil)
	holdUntilCleanup(t, touching)
	elsewhere := b.Enter(nil, []string{"y"}, nil, nil)
	holdUntilCleanup(t, elsewhere)
	require.NoError(t, b.Freeze(CounterRefs("a", "b"), time.Minute, 0))

	// startDrain fails unless the drain polls the held ticket instead of returning.
	ctx, drained := startDrain(t, b)
	touching.Charged()
	// A poll that starts after Charged has seen the charge released. The second poll counted from here is one.
	after := ctx.polls.Load()
	require.Eventually(t, func() bool { return ctx.polls.Load() >= after+2 }, 5*time.Second, time.Millisecond,
		"the drain returned while the log row of a ticket was not queued")
	touching.Logged()
	require.NoError(t, awaitDrain(t, drained), "the ticket on y was never waited for")

	// A request on counters outside the batch does not wait for the thaw.
	entered := make(chan *Ticket, 1)
	go func() { entered <- b.Enter(nil, []string{"z"}, nil, nil) }()
	var free *Ticket
	select {
	case free = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("a request outside the batch waited on the freeze")
	}
	require.NotNil(t, free, "a request outside the batch took no ticket")
	free.Charged()
	free.Logged()
	elsewhere.Charged()
	elsewhere.Logged()
	require.EqualValues(t, 0, b.Thaw().Waited, "nobody waited")
}

// TestDrainWaitsForTheChargeAfterTheLogRow checks that a drain also waits for a ticket whose log row is queued
// but whose charge is not done, and succeeds once the charge is released.
func TestDrainWaitsForTheChargeAfterTheLogRow(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, ticket)
	ticket.Logged()
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	// startDrain fails unless the drain polls the ticket whose charge is still held.
	_, drained := startDrain(t, b)
	ticket.Charged()
	require.NoError(t, awaitDrain(t, drained))
	b.Thaw()
}

// TestExtendRenewsTheLeakWindow checks that a tracked ticket extended onto a new counter gets a new leak
// window, so a freeze of that counter drains it instead of forgetting it as leaked.
func TestExtendRenewsTheLeakWindow(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, ticket)
	b.mu.Lock()
	ticket.started = time.Now().Add(-leakAfter - time.Minute)
	b.mu.Unlock()
	ticket.Extend(nil, []string{"m"}, nil)
	require.NoError(t, b.Freeze(CounterRefs("m"), time.Minute, 0))
	require.Equal(t, 1, b.Outstanding(), "the freeze forgot the extended ticket as leaked")
	_, drained := startDrain(t, b)
	ticket.Charged()
	ticket.Logged()
	require.NoError(t, awaitDrain(t, drained))
	b.Thaw()
}

// TestFrozenRequestsWaitUntilThaw checks that requests on a frozen counter wait for the thaw, that they are
// counted, and that they take their ticket afterwards.
func TestFrozenRequestsWaitUntilThaw(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	var entered atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticket := b.Enter(nil, []string{"a"}, nil, nil)
			entered.Add(1)
			ticket.Charged()
			ticket.Logged()
		}()
	}
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 20 }, time.Second, time.Millisecond)
	require.Zero(t, entered.Load(), "nobody enters while frozen")
	require.True(t, b.Frozen())
	stats := b.Thaw()
	waitWithin(t, &wg, "the waiting requests to wake")
	require.EqualValues(t, 20, entered.Load())
	require.Equal(t, 20, stats.Waited)
	require.Equal(t, 20, stats.PeakWaiters)
	require.False(t, stats.Overflowed)
	require.Zero(t, b.Outstanding())
	require.False(t, b.Frozen())
	require.Equal(t, Stats{}, b.Thaw(), "a second thaw does nothing")
}

// TestWaiterCapReportsOverflow checks that more waiters than the cap are reported while they keep waiting.
func TestWaiterCapReportsOverflow(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 3))
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := b.Enter(nil, []string{"a"}, nil, nil)
			t.Charged()
			t.Logged()
		}()
	}
	// Wait until all five goroutines are blocked inside Enter, not just until the cap is crossed.
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.waiters == 5
	}, 5*time.Second, time.Millisecond)
	stats := b.Thaw()
	waitWithin(t, &wg, "the waiting requests to wake")
	require.True(t, stats.Overflowed)
	require.Equal(t, 5, stats.PeakWaiters)
}

// TestLeaseExpiryThaws checks that a freeze nobody renews ends by itself on the real timer.
func TestLeaseExpiryThaws(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), 20*time.Millisecond, 0))

	done := make(chan struct{})
	go func() {
		b.Enter(nil, []string{"a"}, nil, nil).Charged()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the lease did not expire")
	}
	require.False(t, b.Frozen())
}

// TestOneFreezeAtATime checks that a second freeze is refused while one is in place, and allowed after the thaw.
func TestOneFreezeAtATime(t *testing.T) {
	b := enabledBook(t)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	require.Error(t, b.Freeze(CounterRefs("b"), time.Minute, 0))
	b.Thaw()
	require.NoError(t, b.Freeze(CounterRefs("b"), time.Minute, 0))
	b.Thaw()
	require.Error(t, b.Freeze(nil, time.Minute, 0), "an empty batch is not a freeze")
}

// TestWaitDrainedNamesAStuckTicket checks that a drain that times out says a ticket is held, which is how a leak shows.
func TestWaitDrainedNamesAStuckTicket(t *testing.T) {
	b := enabledBook(t)
	b.Enter(nil, []string{"a"}, nil, nil)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := b.WaitDrained(ctx)
	require.ErrorContains(t, err, "held its ticket")
	b.Thaw()
}

// TestLeakedTicketsAreForgotten checks that a ticket held far longer than any request is not waited for.
func TestLeakedTicketsAreForgotten(t *testing.T) {
	b := enabledBook(t)
	leaked := b.Enter(nil, []string{"a"}, nil, nil)
	leaked.started = time.Now().Add(-2 * leakAfter)
	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	require.NoError(t, b.WaitDrained(drainCtx(t)))
	require.Zero(t, b.Outstanding())
	b.Thaw()
}

// TestExtendWaitsOnFrozenCounters checks that a ticket that learns of more counters while it charges takes
// them in only when they are not frozen.
func TestExtendWaitsOnFrozenCounters(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, ticket)
	require.NoError(t, b.Freeze(CounterRefs("m"), time.Minute, 0))
	extended := make(chan struct{})
	go func() {
		ticket.Extend(nil, []string{"m"}, nil)
		close(extended)
	}()
	// A blocked Extend counts as a waiter; one that skipped the gate never does.
	require.Eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.waiters == 1 }, 5*time.Second, time.Millisecond,
		"the ticket took a frozen counter without waiting")
	b.Thaw()
	select {
	case <-extended:
	case <-time.After(5 * time.Second):
		t.Fatal("Extend kept waiting after the thaw")
	}
	// The ticket now touches m, so a freeze of m waits for it.
	require.NoError(t, b.Freeze(CounterRefs("m"), time.Minute, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	require.Error(t, b.WaitDrained(ctx))
	ticket.Charged()
	ticket.Logged()
	require.NoError(t, b.WaitDrained(drainCtx(t)))
	b.Thaw()
}

// TestWhileFrozenHoldsOffTheLease checks that WhileFrozen runs fn only during a freeze, and that a lease
// expiry that fires while fn runs ends the freeze only after fn returns.
func TestWhileFrozenHoldsOffTheLease(t *testing.T) {
	armed := captureLeases(t)
	b := enabledBook(t)
	require.False(t, b.WhileFrozen(func() { t.Fatal("fn ran with no freeze in place") }))

	require.NoError(t, b.Freeze(CounterRefs("a"), time.Minute, 0))
	expired := make(chan struct{})
	ran := b.WhileFrozen(func() {
		// Probed before anything else could hold the lock, so a failed TryLock means fn holds it.
		if b.mu.TryLock() {
			b.mu.Unlock()
			t.Fatal("fn ran without the book's lock")
		}
		started := make(chan struct{})
		go func() {
			close(started)
			(*armed)[0].fire()
			close(expired)
		}()
		<-started
		// fn holds the lock, so the expiry cannot have thawed yet, however far its goroutine got.
		require.NotNil(t, b.frozen, "the lease ended the freeze while fn ran")
		select {
		case <-expired:
			t.Fatal("the lease expiry finished while fn ran")
		default:
		}
	})
	require.True(t, ran)
	select {
	case <-expired:
	case <-time.After(5 * time.Second):
		t.Fatal("the lease expiry never ran after fn returned")
	}
	require.False(t, b.Frozen())
	require.False(t, b.WhileFrozen(func() { t.Fatal("fn ran after the lease ended the freeze") }))
}

// TestExtendTracksATicketHeldAcrossADisable checks that a ticket Disable forgot, extended once the book is
// enabled again, is back in the book with a new leak window, so a freeze of the counter it now charges drains
// it even when the ticket was first taken long ago, and that a released ticket is not put back.
func TestExtendTracksATicketHeldAcrossADisable(t *testing.T) {
	b := enabledBook(t)
	held := b.Enter(nil, []string{"a"}, nil, nil)
	holdUntilCleanup(t, held)
	b.mu.Lock()
	held.started = time.Now().Add(-leakAfter - time.Minute)
	b.mu.Unlock()
	released := b.Enter(nil, []string{"a"}, nil, nil)
	released.Charged()
	released.Logged()
	b.Disable()
	b.Enable()
	require.Zero(t, b.Outstanding())
	held.Extend(nil, []string{"m"}, nil)
	released.Extend(nil, []string{"m"}, nil)
	require.Equal(t, 1, b.Outstanding(), "only the held ticket is tracked again")
	require.NoError(t, b.Freeze(CounterRefs("m"), time.Minute, 0))
	_, drained := startDrain(t, b)
	held.Charged()
	held.Logged()
	require.NoError(t, awaitDrain(t, drained))
	b.Thaw()
}

// TestClaimReleasesLogPartWhenTheHookReturns checks the three ways a row leaves the logging hook: queued
// inside the hook, parked and written after the hook returned, and parked and written before it returned.
func TestClaimReleasesLogPartWhenTheHookReturns(t *testing.T) {
	newRequest := func() (*Book, *schemas.BifrostContext, *Ticket) {
		b := enabledBook(t)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ticket := b.Enter(nil, []string{"a"}, nil, nil)
		Attach(ctx, ticket)
		ticket.Charged()
		return b, ctx, ticket
	}

	b, ctx, _ := newRequest()
	require.Equal(t, 1, b.Outstanding())
	ClaimOf(ctx).Done()
	require.Zero(t, b.Outstanding(), "no row parked: released at once")

	b, ctx, _ = newRequest()
	claim := ClaimOf(ctx)
	claim.Park()
	claim.Done()
	require.Equal(t, 1, b.Outstanding(), "a parked row still holds the request")
	claim.Unpark()
	require.Zero(t, b.Outstanding(), "released when the parked row reached the queue")

	b, ctx, _ = newRequest()
	claim = ClaimOf(ctx)
	claim.Park()
	claim.Unpark()
	require.Equal(t, 1, b.Outstanding(), "the hook has not returned yet")
	claim.Done()
	require.Zero(t, b.Outstanding())

	// Two rows from one request, as a fan-out of list calls writes.
	b, ctx, _ = newRequest()
	claim = ClaimOf(ctx)
	claim.Park()
	claim.Park()
	claim.Done()
	claim.Unpark()
	require.Equal(t, 1, b.Outstanding())
	claim.Unpark()
	require.Zero(t, b.Outstanding())
}

// TestClaimCoversEveryAttemptOfARequest checks that a request that charges twice, such as a fallback, has
// both tickets released by the one row it logs.
func TestClaimCoversEveryAttemptOfARequest(t *testing.T) {
	b := enabledBook(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for i := 0; i < 2; i++ {
		ticket := b.Enter(nil, []string{"a"}, nil, nil)
		Attach(ctx, ticket)
		ticket.Charged()
	}
	require.Equal(t, 2, b.Outstanding())
	ClaimOf(ctx).Done()
	require.Zero(t, b.Outstanding())
}

// TestJobSettlementTicketThroughContext checks the plain-context path a job settlement uses.
func TestJobSettlementTicketThroughContext(t *testing.T) {
	b := enabledBook(t)
	ticket := b.Enter(nil, []string{"a"}, nil, nil)
	ticket.Logged()
	ctx := ContextWith(context.Background(), ticket)
	require.Same(t, ticket, From(ctx))
	require.Nil(t, From(context.Background()))
	ticket.Charged()
	require.Zero(t, b.Outstanding())
}

// TestEnabledBooksFollowEnableAndDisable checks the count ClaimOf reads: a book counts once however often it is
// enabled, and not at all once disabled.
func TestEnabledBooksFollowEnableAndDisable(t *testing.T) {
	base := enabledBooks.Load()
	b := NewBook()
	b.Enable()
	b.Enable()
	require.Equal(t, base+1, enabledBooks.Load())
	b.Disable()
	b.Disable()
	require.Equal(t, base, enabledBooks.Load())
}

// BenchmarkTicketPath measures what one charging request pays the book on top of what 2.9.2 paid, which
// had no book at all. "2.9.2" does nothing. "book off" is a node outside a sync, which is every node but the
// ones in a run: Enter, Attach, the charge release and the logging hook's End, on a context made before the
// loop so only the book's own cost shows. "in a sync" is a node in a run, where every request takes a ticket,
// so its context is made per request, as is "request context only", which is what that variant adds to. Run
// it with -run xxx: a test that enabled a book would make "book off" look claims up.
func BenchmarkTicketPath(b *testing.B) {
	budgetIDs := []string{"budget-vk", "budget-team", "budget-customer", "budget-provider"}
	rateLimitIDs := []string{"rl-vk", "rl-team", "rl-provider"}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	b.Run("2.9.2", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
			}
		})
	})
	b.Run("book off", func(b *testing.B) {
		book := NewBook()
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			ctx := newCtx()
			for pb.Next() {
				ticket := book.Enter(nil, budgetIDs, rateLimitIDs, nil)
				Attach(ctx, ticket)
				ticket.Charged()
				End(ctx)
			}
		})
	})
	b.Run("request context only", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_ = newCtx()
			}
		})
	})
	b.Run("in a sync", func(b *testing.B) {
		book := enabledBook(b)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ctx := newCtx()
				ticket := book.Enter(nil, budgetIDs, rateLimitIDs, nil)
				Attach(ctx, ticket)
				ticket.Charged()
				End(ctx)
			}
		})
	})
}
