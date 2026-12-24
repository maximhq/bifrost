// Package usageticket lets a governance usage sync freeze a small set of counters on a node without
// pausing the gateway.
//
// A request that is about to charge counters takes a Ticket from the node's Book. The ticket names the
// counters (budgets and rate limits by ID, and limits by ID and consumer) and has two parts: the charge (governance finished adding to the counters or decided not to)
// and the log row (logging queued the row that records the charge, or will never write one). The Book keeps
// outstanding tickets in one set. To commit a batch of counters the sync freezes their IDs: requests that
// touch a frozen ID wait before they take a ticket. Freeze only notes the tickets that already touch the
// batch and returns at once; the sync then calls WaitDrained, which returns once every one of them has both
// parts released, and commits only after that. From then on the counters and the logs agree for the batch,
// and no new charge can start until the thaw.
//
// A ticket that is never released makes a drain time out until it has gone leakAfter without a sign of life.
// From then on a freeze forgets it, and the drain can succeed without it: WaitDrained covers only the tickets
// the freeze kept and the ones admitted into its drain. Forgetting a ticket does not cancel its work; it assumes
// that work is no longer live.
package usageticket

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// DefaultMaxWaiters is the number of waiting requests after which a freeze reports an overflow.
const DefaultMaxWaiters = 2000

// leakAfter is how long a ticket may go without a sign of life before a freeze treats it as leaked and forgets
// it. A request holds its ticket from its charge to its queued row, which is milliseconds for most requests. A
// row the logging plugin parks, until its trace ends or a guardrail verdict arrives, holds the ticket for as
// long as it stays parked, so a freeze never forgets a ticket whose request has a row parked, and counts its age
// from the last time a row of the request parked or left the park (see Book.forgetIfLeakedLocked). Forgetting a ticket
// whose row is still on its way would let a sync commit before that row is written. A ticket this old was never
// released, and waiting on it would only stall every later batch.
const leakAfter = 20 * time.Minute

// drainPoll is how often a drain re-checks its tickets. The tickets are in flight for milliseconds, so a
// short poll is cheaper than a channel allocated for every request.
const drainPoll = 2 * time.Millisecond

// afterFunc arms a lease timer. Tests replace it to capture the callback a lease registers and run it at a
// chosen moment.
var afterFunc = time.AfterFunc

// enabledBooks counts the books that are enabled in this process, normally one while a node takes part in a
// sync and none otherwise. ClaimOf reads it so a request on a node outside a sync does no context lookup.
var enabledBooks atomic.Int32

// Part bits of a ticket that are still outstanding.
const (
	partCharge int32 = 1 << iota
	partLog
)

// Ticket is one request's claim on its counters, held from just before it charges them until its log row
// is queued. All methods are safe on a nil ticket and safe to call more than once. Its age, for the leak
// check in Freeze, counts from when the book registered it, after any wait on a freeze, or from the last park
// change of its claim when that is later. A freeze that captures the ticket records itself on it (under the
// book's lock), which is how Extend and later attempts know the freeze already waits for it.
type Ticket struct {
	book      *Book
	refs      []schemas.LimitRef // the counters it charges; a budget or rate limit is its ID alone
	pending   atomic.Int32
	started   time.Time             // when the book registered it; read and written under the book's mu
	drainedBy chan struct{}         // thawed channel of the freeze draining it, if any
	claim     atomic.Pointer[Claim] // the request's claim, set by Attach; nil for a job settlement
}

// Charged releases the charge part: governance has added the usage to the counters, or has decided it will not.
func (t *Ticket) Charged() { t.release(partCharge) }

// Logged releases the log part: the row that records the charge is in the writer queue, or will never be written.
func (t *Ticket) Logged() { t.release(partLog) }

// release clears one part, and takes the ticket out of the book when both parts are gone.
func (t *Ticket) release(part int32) {
	if t == nil {
		return
	}
	for {
		old := t.pending.Load()
		if old&part == 0 {
			return
		}
		if t.pending.CompareAndSwap(old, old&^part) {
			if old&^part == 0 {
				t.book.remove(t)
			}
			return
		}
	}
}

// Extend adds counters the request only learns about while it charges, such as the model-scoped limits of a
// job settlement. It waits while any of them is frozen, so the ticket never touches a counter that is being
// committed. It admits the same way Enter does: when the current freeze drains this ticket, or a ticket of
// claim, that is still held, it adds them at once and the ticket joins the drain, since the drain waits for
// that held ticket and a wait here would only stall the drain until the lease ends. ids are the
// budgets and rate limits and limits the counters of limits with windows. claim is the request's claim (ClaimOf),
// or nil for work outside a request. It does nothing on a nil ticket.
func (t *Ticket) Extend(claim *Claim, ids []string, limits schemas.LimitRefs) {
	if t == nil || len(ids)+len(limits) == 0 {
		return
	}
	t.book.extend(claim, t, append(CounterRefs(ids...), limits...))
}

// Stats is what a freeze saw from its start to its thaw.
type Stats struct {
	Waited      int  // requests that waited for the thaw
	PeakWaiters int  // most requests waiting at once
	Overflowed  bool // PeakWaiters went past the freeze's cap
}

// Book is a node's set of outstanding tickets and its freeze gate. The zero value is not usable; use NewBook.
type Book struct {
	enabled atomic.Bool

	mu      sync.Mutex
	tickets map[*Ticket]struct{}

	frozen        map[schemas.LimitRef]struct{} // counters of the batch being committed, nil when idle
	thawed        chan struct{}                 // closed when the current freeze ends
	lease         *time.Timer
	leaseArm      uint64 // numbers each arming of the lease (see armLease)
	maxWaiters    int
	waiters       int
	stats         Stats
	draining      []*Ticket // tickets that touched the frozen IDs when the freeze began
	disableAtThaw bool      // Disable ran during the freeze (see Disable)
}

// NewBook returns a disabled book. While disabled, Enter returns no ticket and costs one atomic load.
func NewBook() *Book {
	return &Book{tickets: make(map[*Ticket]struct{})}
}

// Enable turns ticket accounting on. A node enables its book when it joins a usage sync run and disables it
// when it leaves, so a node outside a sync pays nothing per request. A request that took no ticket before
// Enable, because its charge or its parked log row was already under way, is not tracked, and a freeze cannot
// wait for it. The caller leaves a grace period between Enable and the first freeze that covers them. A ticket
// has a charge part and a log part, so a charge that writes no log row must release the log part itself with
// Logged.
func (b *Book) Enable() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.enableLocked()
}

// enableLocked is Enable with mu held.
func (b *Book) enableLocked() {
	if b.enabled.Swap(true) {
		// Still enabled, possibly with a Disable waiting for the thaw, which this cancels.
		b.disableAtThaw = false
		return
	}
	enabledBooks.Add(1)
}

// Disable stops taking tickets. While a freeze is in place the disable waits for the thaw: the book stays
// enabled and counted for ClaimOf, so requests on frozen counters keep waiting at the gate and the requests
// the freeze drains can still release their tickets; the thaw then finishes the disable. With no freeze the
// tickets are forgotten at once: once no book is enabled ClaimOf answers nil, so a request still in flight
// never releases its ticket, and a ticket left in the book would stall the drain of the next run.
func (b *Book) Disable() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled.Load() {
		return
	}
	if b.frozen != nil {
		b.disableAtThaw = true
		return
	}
	b.enabled.Store(false)
	enabledBooks.Add(-1)
	clear(b.tickets)
}

// Enabled reports whether tickets are being taken. A book disabled during a freeze stays enabled until the thaw.
func (b *Book) Enabled() bool { return b != nil && b.enabled.Load() }

// CounterRefs names budgets and rate limits the way a ticket and a freeze hold them: a budget or rate limit has
// one counter, so its ID names it, with no consumer. IDs of different kinds are not told apart: a freeze
// that names one also holds the requests of the other, which only makes them wait.
func CounterRefs(ids ...string) []schemas.LimitRef {
	refs := make([]schemas.LimitRef, len(ids))
	for i, id := range ids {
		refs[i].ID = id
	}
	return refs
}

// Enter takes a ticket for the budgets, rate limits and limits with windows a request charges. While any of them is frozen it
// waits for the thaw. The lease bounds each freeze, not the wait: a sync that renews its lease keeps the freeze
// longer, and a freeze that follows the thaw can hold the request again. It returns nil when the book is disabled or there are no
// counters, so callers hold the result without checking. The slices are joined only when the book is
// enabled, so a node that never syncs allocates nothing here. The wait is not cancellable on purpose: the
// caller is a post-hook that must go on to charge. A waiting request takes its ticket against the book as it
// finds it when it wakes: one disabled meanwhile returns nil, since nothing would release a ticket registered in
// it, and one disabled and enabled again takes the ticket, since the request releases it through ClaimOf like
// any other request of the new run. A freeze in place when it wakes still holds it at the gate.
//
// claim is the request's claim (ClaimOf), or nil for a charge outside a request. When the current freeze
// drains a ticket of the same claim that is still held, the new ticket does not wait: it joins the drain at
// once. A fallback attempt is the case this covers. The failed attempt's ticket stays held until the request's
// one log row is written at the end of its trace, which comes only after the fallback charges, so a fallback
// that waited for the thaw would hold up the very drain the thaw waits on.
func (b *Book) Enter(claim *Claim, budgetIDs, rateLimitIDs []string, limits schemas.LimitRefs) *Ticket {
	if !b.Enabled() || len(budgetIDs)+len(rateLimitIDs)+len(limits) == 0 {
		return nil
	}
	refs := append(append(CounterRefs(budgetIDs...), CounterRefs(rateLimitIDs...)...), limits...)
	t := &Ticket{book: b, refs: refs}
	t.pending.Store(partCharge | partLog)
	// The claim's tickets only grow, and every earlier attempt attached its ticket before this one entered.
	held := claim.ticketsSnapshot()
	// Disable clears enabled under mu, so checking it where the ticket is registered is exact.
	registered := false
	b.waitUntilClear(refs, func() bool { return b.drainsHeldLocked(held) }, func() {
		if b.enabled.Load() {
			t.started = time.Now()
			b.tickets[t] = struct{}{}
			registered = true
			// Only a ticket let through by its claim can touch a frozen counter here. The drain waits for it
			// too, and its own Extend and later attempts see it as drained.
			if b.frozen != nil && t.touches(b.frozen) {
				t.drainedBy = b.thawed
				b.draining = append(b.draining, t)
			}
		}
	})
	if !registered {
		return nil
	}
	return t
}

// extend adds refs to t once none of them is frozen, or at once when the current freeze still waits for t or
// for a ticket of claim. A released ticket waits like a new charge, even when its claim holds another ticket in
// the drain: its own drain may have completed, and nothing would add it to the current one, so its new counters
// would charge unseen.
func (b *Book) extend(claim *Claim, t *Ticket, refs []schemas.LimitRef) {
	held := append(claim.ticketsSnapshot(), t)
	b.waitUntilClear(refs, func() bool { return t.pending.Load() != 0 && b.drainsHeldLocked(held) }, func() {
		t.refs = append(t.refs, refs...)
		// The ticket starts a new leak window, since the work on its new counters just began. Disable forgets
		// every ticket, so one held across a Disable and Enable also goes back in the book here, where a later
		// freeze sees the counters it now charges. A released ticket stays out: release clears pending before
		// it takes mu to remove the ticket.
		if b.enabled.Load() && t.pending.Load() != 0 {
			t.started = time.Now()
			b.tickets[t] = struct{}{}
			// A ticket let through by its claim now touches a frozen counter. The drain waits for it too, as
			// for a ticket Enter lets through.
			if b.frozen != nil && t.drainedBy != b.thawed && t.touches(b.frozen) {
				t.drainedBy = b.thawed
				b.draining = append(b.draining, t)
			}
		}
	})
}

// waitUntilClear runs register under the lock at a moment when none of refs is frozen. Checking and
// registering under one lock is what makes the freeze exact: a request is either registered before the
// freeze, and the freeze drains it, or it sees the freeze and waits. A request the current freeze already
// drains (drained reports it, under the lock) does not wait: the freeze waits for its release anyway, and
// waiting for the thaw here would hold up the very drain the thaw waits on.
func (b *Book) waitUntilClear(refs []schemas.LimitRef, drained func() bool, register func()) {
	// counted is the freeze this request is counted as a waiter of. Freeze resets the count, so a request
	// still counted in an earlier freeze is counted again, and uncounted, only in the one that holds it now.
	var counted chan struct{}
	for {
		b.mu.Lock()
		if counted != nil && counted != b.thawed {
			counted = nil
		}
		if !b.touchesFrozen(refs) || drained() {
			register()
			if counted != nil {
				b.waiters--
			}
			b.mu.Unlock()
			return
		}
		if counted == nil {
			counted = b.thawed
			b.waiters++
			b.stats.Waited++
			if b.waiters > b.stats.PeakWaiters {
				b.stats.PeakWaiters = b.waiters
			}
			if b.maxWaiters > 0 && b.waiters > b.maxWaiters {
				b.stats.Overflowed = true
			}
		}
		thawed := b.thawed
		b.mu.Unlock()
		<-thawed
	}
}

// touchesFrozen reports whether any of refs is frozen. The caller holds mu.
func (b *Book) touchesFrozen(refs []schemas.LimitRef) bool {
	if b.frozen == nil {
		return false
	}
	for _, ref := range refs {
		if _, ok := b.frozen[ref]; ok {
			return true
		}
	}
	return false
}

// drainsHeldLocked reports whether the current freeze drains one of tickets that is still held. A held ticket
// means the drain has not completed, so a ticket added to it now is still waited for: WaitDrained checks the
// tickets and reads the drain list under the same lock. The caller holds mu.
func (b *Book) drainsHeldLocked(tickets []*Ticket) bool {
	if b.frozen == nil {
		return false
	}
	for _, t := range tickets {
		// A claim can hold a ticket of another book, whose drainedBy that book's lock guards, not this one's.
		if t.book == b && t.drainedBy == b.thawed && t.pending.Load() != 0 {
			return true
		}
	}
	return false
}

// remove takes a fully released ticket out of the set.
func (b *Book) remove(t *Ticket) {
	b.mu.Lock()
	delete(b.tickets, t)
	b.mu.Unlock()
}

// forgetIfLeakedLocked takes t out of the book and reports true when it went longer than leakAfter without a
// sign of life: since the book registered it, or since a row of its claim last parked or left the park,
// whichever is later. A ticket whose claim has a row parked is never leaked, since the row still has to reach
// the writer or be dropped, either of which releases it. The claim stays locked from the check to the removal,
// so a row that parks meanwhile keeps the ticket. The caller holds the book's mu, which is taken before the
// claim's.
func (b *Book) forgetIfLeakedLocked(t *Ticket, now time.Time) bool {
	since := t.started
	if c := t.claim.Load(); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.parked > 0 {
			return false
		}
		if c.parkChanged.After(since) {
			since = c.parkChanged
		}
	}
	if now.Sub(since) <= leakAfter {
		return false
	}
	delete(b.tickets, t)
	return true
}

// Outstanding is how many tickets are held.
func (b *Book) Outstanding() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.tickets)
}

// Freeze makes requests that touch refs wait (see CounterRefs for budgets and rate limits), and notes the tickets that already do. Call WaitDrained next.
// The freeze thaws on its own when lease passes without a Renew, so a coordinator that dies leaves nothing
// frozen. maxWaiters is the number of waiting requests after which Stats reports an overflow; zero uses the default.
// It fails when a freeze is already in place: one batch is committed at a time.
func (b *Book) Freeze(refs []schemas.LimitRef, lease time.Duration, maxWaiters int) error {
	if len(refs) == 0 {
		return fmt.Errorf("a freeze needs at least one counter")
	}
	if maxWaiters <= 0 {
		maxWaiters = DefaultMaxWaiters
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.freezeLocked(refs, lease, maxWaiters)
}

// freezeLocked is Freeze with mu held and maxWaiters already defaulted.
func (b *Book) freezeLocked(refs []schemas.LimitRef, lease time.Duration, maxWaiters int) error {
	if b.frozen != nil {
		return fmt.Errorf("a batch is already frozen on this node")
	}
	if !b.enabled.Load() || b.disableAtThaw {
		return fmt.Errorf("the book is disabled, so it tracks no charges to drain")
	}
	b.frozen = make(map[schemas.LimitRef]struct{}, len(refs))
	for _, ref := range refs {
		b.frozen[ref] = struct{}{}
	}
	b.thawed = make(chan struct{})
	b.maxWaiters = maxWaiters
	b.waiters = 0
	b.stats = Stats{}
	clear(b.draining)
	b.draining = b.draining[:0]
	now := time.Now()
	for t := range b.tickets {
		if b.forgetIfLeakedLocked(t, now) {
			continue
		}
		if t.touches(b.frozen) {
			t.drainedBy = b.thawed
			b.draining = append(b.draining, t)
		}
	}
	b.armLease(lease)
	return nil
}

// armLease starts a new lease timer for the current freeze and retires the previous one. The caller holds mu.
func (b *Book) armLease(lease time.Duration) {
	if b.lease != nil {
		b.lease.Stop()
	}
	b.leaseArm++
	arm := b.leaseArm
	b.lease = afterFunc(lease, func() { b.leaseExpired(arm) })
}

// leaseExpired thaws the freeze when arm is still its current lease. A callback that fired and then waited on
// mu while the lease was renewed, or while its freeze ended and the next one began, thaws nothing.
func (b *Book) leaseExpired(arm uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen != nil && b.leaseArm == arm {
		b.thawLocked()
	}
}

// touches reports whether any counter of the ticket is in set. The caller holds the book's lock, which
// also guards refs against Extend.
func (t *Ticket) touches(set map[schemas.LimitRef]struct{}) bool {
	for _, ref := range t.refs {
		if _, ok := set[ref]; ok {
			return true
		}
	}
	return false
}

// Renew pushes the thaw of the current freeze lease from now. It does nothing when idle. Like Thaw, it acts on
// whichever freeze is current, so a caller that runs freezes one after another must not renew or thaw one
// after starting the next.
func (b *Book) Renew(lease time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen != nil {
		b.armLease(lease)
	}
}

// errFreezeEnded is what WaitDrained returns when its freeze ended, by lease or thaw, before the drain completed.
var errFreezeEnded = errors.New("the freeze ended before its tickets drained")

// WaitDrained returns once every ticket that touched the frozen counters when the freeze began, other than those
// the freeze forgot as leaked (see leakAfter), has both parts released, along with every ticket that joined the
// drain since (see Enter), or ctx ends. The error names the
// oldest ticket still held, which is how a leak shows. It also fails as soon as the freeze it waits for ends,
// by lease or thaw, before the drain completed, since the counters are open again by then.
func (b *Book) WaitDrained(ctx context.Context) error {
	b.mu.Lock()
	freeze := b.thawed
	frozen := b.frozen != nil
	b.mu.Unlock()
	if !frozen {
		return errors.New("no freeze is in place to drain")
	}
	// check reads the drain list afresh under the lock on every poll, since Enter can add to it while the drain
	// runs. It returns when the oldest ticket still held was registered, and whether any is held.
	check := func() (oldest time.Time, held bool, err error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.frozen == nil || b.thawed != freeze {
			return time.Time{}, false, errFreezeEnded
		}
		for _, t := range b.draining {
			if t.pending.Load() != 0 && (!held || t.started.Before(oldest)) {
				oldest, held = t.started, true
			}
		}
		return oldest, held, nil
	}
	for {
		_, held, err := check()
		if err != nil || !held {
			return err
		}
		select {
		case <-ctx.Done():
			// The tickets may have drained since the last poll. A drain that completed succeeds even when ctx
			// ended before the next poll saw it.
			oldest, held, err := check()
			if err != nil || !held {
				return err
			}
			return fmt.Errorf("a request has held its ticket for %s (%w)", time.Since(oldest).Round(time.Millisecond), context.Cause(ctx))
		case <-freeze:
			return errFreezeEnded
		case <-time.After(drainPoll):
		}
	}
}

// Overflowed reports whether more requests wait on the freeze than it allows.
func (b *Book) Overflowed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stats.Overflowed
}

// Frozen reports whether a freeze is in place.
func (b *Book) Frozen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.frozen != nil
}

// WhileFrozen runs fn and returns true if a freeze is still in place, or returns false without running fn
// once it has ended. fn runs under the book's lock, so neither the lease nor a Thaw can end the freeze until
// fn returns: work fn does counts as done during the freeze. fn must be short and must not call back into the
// Book, which would deadlock.
func (b *Book) WhileFrozen(fn func()) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen == nil {
		return false
	}
	fn()
	return true
}

// Thaw ends the freeze, wakes every waiting request, and returns what the freeze saw. It does nothing
// when idle, so the coordinator's thaw and the lease's can both run.
func (b *Book) Thaw() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.thawLocked()
}

// thawLocked ends the freeze and finishes a Disable that ran during it. The caller holds mu.
func (b *Book) thawLocked() Stats {
	if b.frozen == nil {
		return Stats{}
	}
	stats := b.stats
	b.frozen = nil
	// Cleared, not only shortened, so an idle book does not keep the drained tickets alive.
	clear(b.draining)
	b.draining = b.draining[:0]
	if b.lease != nil {
		b.lease.Stop()
		b.lease = nil
	}
	if b.disableAtThaw {
		// Before waking the waiters, so a request that waited registers no ticket in the disabled book.
		b.disableAtThaw = false
		b.enabled.Store(false)
		enabledBooks.Add(-1)
		clear(b.tickets)
	}
	close(b.thawed)
	return stats
}

// Claim is the tickets one request holds, shared by every plugin that handles the request. A request that
// charges more than once, such as a fallback chain that bills each attempt, still logs one row, and that row
// releases the log part of all the tickets.
//
// The logging plugin's hook calls End when it returns. A row the hook queued has been handed to the
// writer by then, so End releases the log part at once. A row that is parked, waiting for its trace to end
// or for a guardrail verdict, holds the claim with Park. The logging plugin calls Unpark when the row reaches
// the writer queue, or when it drops the row without writing it, as the stale sweep and shutdown do.
//
// Once the hook has returned (Done), the log part is released whenever no row is parked: by Done itself or
// by the last Unpark. Done releases every ticket attached so far, so the attempts of one request must not
// overlap: each attempt's hooks, governance's attach and logging's End, finish before the next attempt starts.
// Bifrost runs a request's fallbacks one after another, which keeps that rule. A ticket attached after an End, by a later attempt of the request, waits for the End of
// its own attempt, which by the hook order always comes: governance's post-hook attaches before the same
// attempt's logging hook returns. A ticket that never got one would be caught by the leak timer.
//
// A freeze reads parked under the book's lock, so mu is always taken after the book's mu, never before it.
type Claim struct {
	mu          sync.Mutex
	tickets     []*Ticket
	parked      int
	parkChanged time.Time // last Park or Unpark, where the leak check counts a ticket's age from
	done        bool      // the logging hook returned, and no ticket was attached since
}

// Park records that a row holds the claim until Unpark. It is safe on a nil claim.
func (c *Claim) Park() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.parked++
	c.parkChanged = time.Now()
	c.mu.Unlock()
}

// Unpark ends one Park. If the logging hook has already returned and no other row is parked, the log part is released.
func (c *Claim) Unpark() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.parked--
	c.parkChanged = time.Now()
	release := c.done && c.parked <= 0
	tickets := c.tickets
	c.mu.Unlock()
	if release {
		releaseLogged(tickets)
	}
}

// Done says the logging hook for this request has returned. The log part is released now unless a row is
// still parked, in which case the last Unpark releases it. It is safe on a nil claim.
func (c *Claim) Done() {
	if c == nil {
		return
	}
	c.mu.Lock()
	release := c.parked <= 0
	c.done = true
	tickets := c.tickets
	c.mu.Unlock()
	if release {
		releaseLogged(tickets)
	}
}

// ticketsSnapshot returns the tickets attached so far. It is safe on a nil claim.
func (c *Claim) ticketsSnapshot() []*Ticket {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*Ticket(nil), c.tickets...)
}

// releaseLogged releases the log part of every ticket.
func releaseLogged(tickets []*Ticket) {
	for _, t := range tickets {
		t.Logged()
	}
}

// ctxKey is the context key of a request's claim.
type ctxKey struct{}

// attachMu serializes creating a request's claim. Attach runs only while a book is enabled, so a node outside
// a sync never takes it.
var attachMu sync.Mutex

// Attach adds the ticket to the request's claim, which a later plugin in the same request takes with
// ClaimOf to release the log part. A nil ticket is ignored.
func Attach(ctx *schemas.BifrostContext, t *Ticket) {
	if t == nil {
		return
	}
	// One lock over the lookup and the store, so two first attachments on one request cannot each install a
	// claim and leave the first ticket on a claim End never sees.
	attachMu.Lock()
	claim, _ := ctx.Value(ctxKey{}).(*Claim)
	if claim == nil {
		claim = &Claim{}
		ctx.SetValue(ctxKey{}, claim)
	}
	attachMu.Unlock()
	t.claim.Store(claim)
	claim.mu.Lock()
	claim.tickets = append(claim.tickets, t)
	claim.done = false // a new ticket waits for the End of its own attempt
	claim.mu.Unlock()
}

// ClaimOf returns the claim of the request, or nil when it holds none. While no book on the node is enabled
// no request holds a claim, so it answers nil from one load without looking in ctx, which is what keeps a node
// outside a sync at the cost it had before tickets existed.
func ClaimOf(ctx context.Context) *Claim {
	if enabledBooks.Load() == 0 {
		return nil
	}
	claim, _ := ctx.Value(ctxKey{}).(*Claim)
	return claim
}

// End says the logging hook for the request has returned: it calls Done on the request's claim, if any.
func End(ctx context.Context) {
	ClaimOf(ctx).Done()
}

// ticketKey is the context key of the ticket a job settlement holds.
type ticketKey struct{}

// ContextWith returns a plain context carrying the ticket, for work that outlives a request such as a job settlement.
func ContextWith(ctx context.Context, t *Ticket) context.Context {
	return context.WithValue(ctx, ticketKey{}, t)
}

// From returns the ticket ContextWith put in the context, or nil.
func From(ctx context.Context) *Ticket {
	t, _ := ctx.Value(ticketKey{}).(*Ticket)
	return t
}
