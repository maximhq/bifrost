package logging

import (
	"runtime"

	"github.com/maximhq/bifrost/framework/logstore"
)

// admitOutcome says what happened to an entry offered to the write queue.
type admitOutcome int

const (
	admitQueued     admitOutcome = iota // the entry is in the queue and the writer owns its charge
	admitClosed                         // the plugin is closed or sealed; the entry was not offered
	admitFull                           // the queue is at its entry count cap
	admitSendFailed                     // the channel was closed under the producer
)

// admitMode says which checks an offer skips and whether it reserves a charge.
type admitMode int

const (
	admitNew     admitMode = iota // a new entry: refused once closed, charged and reserved
	admitHeld                     // a parked row released to the queue: refused only once sealed, keeps its reservation
	admitRequeue                  // an entry the writer sends back: refused only once sealed, keeps its charge
)

// admit is the one path every producer takes into the write queue. A new
// entry is refused once the plugin is closed; every entry is refused once
// Cleanup sealed it. A new entry is charged (chargeWriteQueueEntry) and its
// charge reserved before the send; a send that fails releases that
// reservation, so the charge of a refused new entry is never held. A held or
// requeued entry already owns its charge and keeps it whatever the outcome;
// its caller settles it on a refusal. The send never blocks: a full queue is
// a refusal (drop newest). It adds no lock: a load per check, an atomic add
// for the reservation, and the channel send (publish).
func (p *LoggerPlugin) admit(entry *writeQueueEntry, mode admitMode) admitOutcome {
	if p.sealed.Load() || (mode == admitNew && p.closed.Load()) {
		return admitClosed
	}
	if mode == admitNew {
		// A queue at its count cap refuses the entry before it is charged, so
		// refused producers do not walk their rows; the send below still
		// settles a race with the writer taking an entry.
		if len(p.writeQueue) == cap(p.writeQueue) {
			return admitFull
		}
		entry.charge, _ = chargeWriteQueueEntry(entry)
		p.reserve(int64(entry.charge))
	}
	outcome := p.publish(entry)
	if outcome != admitQueued && mode == admitNew {
		p.release(int64(entry.charge))
	}
	return outcome
}

// publish sends entry to the write queue unless Cleanup sealed it. Only the
// seal check and the non-blocking send are counted in admitting, so
// sealAndSweep waits for an offer that passed the check for two atomic
// operations and a channel offer at most: no charge walk, logger or callback
// runs inside, and an offer that starts after the seal leaves at once.
func (p *LoggerPlugin) publish(entry *writeQueueEntry) admitOutcome {
	p.admitting.Add(1)
	if p.sealed.Load() {
		p.admitting.Add(-1)
		return admitClosed
	}
	outcome := p.send(entry)
	p.admitting.Add(-1)
	return outcome
}

// send pushes entry to the write queue without blocking. A send on a channel
// Cleanup closed under the producer is absorbed and reported as admitSendFailed.
func (p *LoggerPlugin) send(entry *writeQueueEntry) (outcome admitOutcome) {
	defer func() {
		if recover() != nil {
			outcome = admitSendFailed
		}
	}()
	select {
	case p.writeQueue <- entry:
		return admitQueued
	default:
		return admitFull
	}
}

// reserve adds n charged bytes to what the writer owns.
func (p *LoggerPlugin) reserve(n int64) {
	p.chargedBytes.Add(n)
}

// release returns n charged bytes the writer no longer owns.
func (p *LoggerPlugin) release(n int64) {
	p.chargedBytes.Add(-n)
}

// settle ends entry: its charge is released exactly once, whoever calls it
// first. It reports whether this call settled it, so a caller counting losses
// counts only entries still owned.
func (p *LoggerPlugin) settle(entry *writeQueueEntry) bool {
	if entry == nil || !entry.settled.CompareAndSwap(false, true) {
		return false
	}
	p.release(int64(entry.charge))
	return true
}

// dropEntries settles every entry still owned and counts each of them once as
// dropped. Entries already settled (written, dropped, or settled by an earlier
// path) are neither released nor counted again.
func (p *LoggerPlugin) dropEntries(entries []*writeQueueEntry) {
	var lost int64
	for _, entry := range entries {
		if p.settle(entry) {
			lost++
		}
	}
	if lost > 0 {
		p.droppedRequests.Add(lost)
	}
}

// parkRow charges a completed row held until its verdicts land and reserves
// that charge, so a parked row is owned by the writer like a queued one. The
// row is released to the queue by writeHeldRow, or swept by sealAndSweep.
func (p *LoggerPlugin) parkRow(entry *logstore.Log, callback func(entry *logstore.Log)) *writeQueueEntry {
	row := &writeQueueEntry{log: entry, callback: callback}
	row.charge, _ = chargeWriteQueueEntry(row)
	p.reserve(int64(row.charge))
	return row
}

// requeue sends an entry the writer took back to the queue, keeping its
// charge (a transfer, not a settle). An entry the queue refuses is settled
// and counted as dropped. While drainPending runs, the entry goes to the
// drain's own pending work instead, which no queue capacity bounds. It
// reports whether the entry was queued.
func (p *LoggerPlugin) requeue(entry *writeQueueEntry) bool {
	if p.drainTakesRequeues.Load() && !p.sealed.Load() {
		p.drainRequeued = append(p.drainRequeued, entry)
		return true
	}
	if p.admit(entry, admitRequeue) == admitQueued {
		return true
	}
	if p.settle(entry) {
		p.countDrop()
	}
	return false
}

// sealAndSweep ends admission for good and settles what is left: Cleanup runs
// it after the drain, so it sets sealed (every later offer is refused, held and
// requeued entries included) and then takes every entry still in the channel
// and every row still parked, counting each as dropped once and releasing its
// charge. It first waits for the offers that passed their sealed check
// before it was set (publish): such an offer is a channel offer, so the wait
// is short, and a row it queues is swept too. A row parked after the sweep is
// settled by holdRow.
func (p *LoggerPlugin) sealAndSweep() {
	p.sealed.Store(true)
	for p.admitting.Load() != 0 {
		runtime.Gosched()
	}
	var late []*writeQueueEntry
sweep:
	for {
		select {
		case entry, ok := <-p.writeQueue:
			if !ok {
				break sweep
			}
			late = append(late, entry)
		default:
			break sweep
		}
	}
	p.heldGuardrailRows.Range(func(key, _ any) bool {
		if value, held := p.heldGuardrailRows.LoadAndDelete(key); held {
			late = append(late, value.(*writeQueueEntry))
		}
		return true
	})
	if len(late) > 0 {
		p.logger.Warn("logging plugin sealed with %d entries still pending; dropping them", len(late))
		p.dropEntries(late)
	}
}
