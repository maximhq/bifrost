package logging

import (
	"runtime"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/framework/logstore"
)

// admitOutcome says what happened to an entry offered to the write queue.
type admitOutcome int

const (
	admitQueued     admitOutcome = iota // the entry is in the queue and the writer owns its charge
	admitClosed                         // the plugin is closed or sealed; the entry was not offered
	admitFull                           // the queue is at its entry count cap
	admitSendFailed                     // the channel was closed under the producer
	admitCapacity                       // the entry does not fit under the byte limit next to what the writer owns
	admitOversize                       // the entry alone is larger than the byte limit
	admitUnsizable                      // a value in the entry cannot be sized, and its kind has no salvage
)

// refusalWarnInterval is the least time between two warnings for the same
// refusal reason; the counters count every refusal.
const refusalWarnInterval = 10 * time.Second

// admissionStats holds the counters writerCounters reports. Every field is
// atomic, so a zero value is ready to use.
type admissionStats struct {
	refusedCapacity, refusedCapacityBytes   atomic.Int64
	refusedOversize, refusedOversizeBytes   atomic.Int64
	refusedUnsizable, refusedUnsizableBytes atomic.Int64
	droppedByAge, shedCallbacks             atomic.Int64
	chargedHighWater                        atomic.Int64
	lastWarn                                [admitUnsizable + 1]atomic.Int64 // unix nanos of the last warning per outcome
}

// WriterCounters is a snapshot of the writer's admission counters. The
// Refused* counters count rows lost at admission (each also counted once in
// dropped_requests), except RefusedUnsizable, which also counts LLM rows
// admitted through the scalar-only salvage. ChargedBytes is what the writer
// owns now and ChargedBytesHighWater the most it has owned.
type WriterCounters struct {
	RefusedCapacity, RefusedCapacityBytes   int64
	RefusedOversize, RefusedOversizeBytes   int64
	RefusedUnsizable, RefusedUnsizableBytes int64
	DroppedByAge, ShedCallbacks             int64
	ChargedBytes, ChargedBytesHighWater     int64
}

// writerCounters returns a snapshot of the admission counters.
func (p *LoggerPlugin) writerCounters() WriterCounters {
	s := &p.admissionStats
	return WriterCounters{
		RefusedCapacity: s.refusedCapacity.Load(), RefusedCapacityBytes: s.refusedCapacityBytes.Load(),
		RefusedOversize: s.refusedOversize.Load(), RefusedOversizeBytes: s.refusedOversizeBytes.Load(),
		RefusedUnsizable: s.refusedUnsizable.Load(), RefusedUnsizableBytes: s.refusedUnsizableBytes.Load(),
		DroppedByAge: s.droppedByAge.Load(), ShedCallbacks: s.shedCallbacks.Load(),
		ChargedBytes: p.chargedBytes.Load(), ChargedBytesHighWater: s.chargedHighWater.Load(),
	}
}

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
// charge reserved under the byte limit before the send (see reserve); a send
// that fails releases that reservation, so the charge of a refused new entry
// is never held. An entry with a value that cannot be sized is admitted only
// when it is an LLM row, charged for what could be sized and counted as
// unsizable: such a value cannot be serialized either, so the writer's
// scalar-only salvage (insertLogIndividually) stores the row without it. A held or requeued entry already owns
// its charge and keeps it whatever the outcome; its caller settles it on a
// refusal. The send never blocks: a full queue is a refusal (drop newest). It
// adds no lock: loads, a compare-and-swap for the reservation, and the
// channel send. The caller counts a refusal (countRefusal) when it is the
// entry's last owner. The send goes
// through publish.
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
		charge, sizable := chargeWriteQueueEntry(entry)
		entry.charge = charge
		if !sizable {
			if entry.log == nil {
				return admitUnsizable
			}
			p.admissionStats.refusedUnsizable.Add(1)
			p.admissionStats.refusedUnsizableBytes.Add(int64(charge))
		}
		if outcome := p.reserve(int64(charge)); outcome != admitQueued {
			return outcome
		}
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

// reserve adds n charged bytes to what the writer owns if they fit under
// write_queue_max_bytes (0 means no limit). An entry larger than the limit is
// admitOversize; one that does not fit next to what is owned is admitCapacity,
// which also wakes the writer so it flushes what it holds.
func (p *LoggerPlugin) reserve(n int64) admitOutcome {
	limit := p.writerConfig.WriteQueueMaxBytes
	if limit <= 0 {
		p.forceReserve(n)
		return admitQueued
	}
	if n > limit {
		return admitOversize
	}
	for {
		used := p.chargedBytes.Load()
		if used+n > limit {
			p.wake()
			return admitCapacity
		}
		if p.chargedBytes.CompareAndSwap(used, used+n) {
			p.noteHighWater(used + n)
			return admitQueued
		}
	}
}

// forceReserve adds n charged bytes without a limit check: the growth of a
// parked row whose verdicts added content, which is charged with the row.
func (p *LoggerPlugin) forceReserve(n int64) {
	p.noteHighWater(p.chargedBytes.Add(n))
}

// noteHighWater raises the high-water mark of charged bytes to used.
func (p *LoggerPlugin) noteHighWater(used int64) {
	for {
		high := p.admissionStats.chargedHighWater.Load()
		if used <= high || p.admissionStats.chargedHighWater.CompareAndSwap(high, used) {
			return
		}
	}
}

// wake asks the writer to flush what it holds, without blocking: one wake
// waits at most, later ones coalesce into it until the writer takes it
// (takeWake).
func (p *LoggerPlugin) wake() {
	if !p.wakeRequested.CompareAndSwap(false, true) {
		return
	}
	select {
	case p.writerWake <- struct{}{}:
	default:
	}
}

// takeWake consumes a waiting wake, so the next capacity refusal sends one.
func (p *LoggerPlugin) takeWake() {
	p.wakeRequested.Store(false)
}

// wakePending reports whether a wake is waiting for the writer, without
// consuming it.
func (p *LoggerPlugin) wakePending() bool {
	return p.wakeRequested.Load()
}

// batchByteTarget is the charged bytes at which the writer closes a batch:
// max_batch_bytes, or a quarter of write_queue_max_bytes when that is smaller,
// so a batch never holds most of what the limit allows.
func (p *LoggerPlugin) batchByteTarget() int {
	target := p.writerConfig.MaxBatchBytes
	if limit := p.writerConfig.WriteQueueMaxBytes; limit > 0 && limit/4 < int64(target) {
		target = int(limit / 4)
	}
	return max(target, 1)
}

// countRefusal counts an entry the write queue refused, for the send site
// that is its last owner: every refusal but a closed plugin is one lost row in
// dropped_requests. A full queue or a capacity refusal is attributed to a
// migration pause when the writer is paused; capacity, oversize and unsizable
// refusals also count in their class with the entry's charge. A warning is
// logged at most once per reason per refusalWarnInterval.
func (p *LoggerPlugin) countRefusal(outcome admitOutcome, entry *writeQueueEntry, kind, id string) {
	s := &p.admissionStats
	charge := int64(entry.charge)
	switch outcome {
	case admitFull:
		p.countDrop()
	case admitSendFailed:
		p.droppedRequests.Add(1)
	case admitCapacity:
		s.refusedCapacity.Add(1)
		s.refusedCapacityBytes.Add(charge)
		p.countDrop()
	case admitOversize:
		s.refusedOversize.Add(1)
		s.refusedOversizeBytes.Add(charge)
		p.droppedRequests.Add(1)
	case admitUnsizable:
		s.refusedUnsizable.Add(1)
		s.refusedUnsizableBytes.Add(charge)
		p.droppedRequests.Add(1)
	default:
		return
	}
	if outcome == admitSendFailed {
		return
	}
	now := time.Now().UnixNano()
	last := s.lastWarn[outcome].Load()
	if now-last < int64(refusalWarnInterval) || !s.lastWarn[outcome].CompareAndSwap(last, now) {
		return
	}
	switch outcome {
	case admitFull:
		p.logger.Warn("log write queue full (%d entries), dropping %s %s; further drops are counted in dropped_requests", p.writerConfig.WriteQueueCapacity, kind, id)
	case admitCapacity:
		p.logger.Warn("log writer holds its byte limit (%d charged bytes), dropping %s %s of %d bytes; further refusals are counted", p.writerConfig.WriteQueueMaxBytes, kind, id, charge)
	case admitOversize:
		p.logger.Warn("%s %s of %d charged bytes is larger than the log writer byte limit (%d), dropping it; further refusals are counted", kind, id, charge, p.writerConfig.WriteQueueMaxBytes)
	case admitUnsizable:
		p.logger.Warn("%s %s holds a value that cannot be sized or stored, dropping it; further refusals are counted", kind, id)
	}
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
// that charge under the byte limit, so a parked row is owned by the writer
// like a queued one; it is refused as an LLM row would be at admission. The
// row is released to the queue by writeHeldRow, or swept by sealAndSweep. A
// refused row is returned with its outcome for the caller to count.
func (p *LoggerPlugin) parkRow(entry *logstore.Log, callback func(entry *logstore.Log)) (*writeQueueEntry, admitOutcome) {
	row := &writeQueueEntry{log: entry, callback: callback}
	charge, sizable := chargeWriteQueueEntry(row)
	row.charge = charge
	if !sizable {
		p.admissionStats.refusedUnsizable.Add(1)
		p.admissionStats.refusedUnsizableBytes.Add(int64(charge))
	}
	return row, p.reserve(int64(charge))
}

// regrowHeldRow recharges a parked row whose verdicts may have added content
// (metadata, redaction data, plugin log lines) and reserves the growth without
// a limit check: the row was accepted before, and its growth is a function of
// its own content. The new charge is released with the row.
func (p *LoggerPlugin) regrowHeldRow(row *writeQueueEntry) {
	charge, _ := chargeWriteQueueEntry(row)
	if delta := int64(charge - row.charge); delta != 0 {
		row.charge = charge
		p.forceReserve(delta)
	}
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
