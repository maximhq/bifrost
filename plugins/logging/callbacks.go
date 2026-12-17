package logging

import (
	"sync"
	"time"
)

// callbackQueue is the FIFO of written entries whose completion callbacks are
// waiting to run. One worker at a time drains it (running), started when the
// first entry arrives and gone once it is empty, so subscribers see rows in
// write order and an idle plugin keeps no goroutine.
type callbackQueue struct {
	mu      sync.Mutex
	jobs    []*writeQueueEntry
	running bool
}

// endEntry ends an entry whose rows were written or dropped where they were
// dropped. An entry without a callback is settled. An entry with one hands
// its charge to the callback share without a gap (it stays inside the byte
// limit) and is queued for the callback worker; when the share, one eighth of
// write_queue_max_bytes, cannot take it, the callback is shed and counted and
// the charge released: a shed callback is not a lost row.
func (p *LoggerPlugin) endEntry(entry *writeQueueEntry) {
	if entry.callback == nil && entry.mcpCallback == nil {
		p.settle(entry)
		return
	}
	if !entry.settled.CompareAndSwap(false, true) {
		return
	}
	charge := int64(entry.charge)
	if !p.reserveCallbackShare(charge) {
		p.release(charge)
		p.admissionStats.shedCallbacks.Add(1)
		p.warnShedCallbacks()
		return
	}
	q := &p.callbacks
	q.mu.Lock()
	q.jobs = append(q.jobs, entry)
	start := !q.running
	q.running = true
	q.mu.Unlock()
	if start {
		go p.runCallbackQueue()
	}
}

// reserveCallbackShare adds n to the bytes held by queued and running
// callbacks if they fit in the share (write_queue_max_bytes / 8; no bound
// without a limit).
func (p *LoggerPlugin) reserveCallbackShare(n int64) bool {
	limit := p.writerConfig.WriteQueueMaxBytes
	if limit <= 0 {
		p.callbackBytes.Add(n)
		return true
	}
	share := limit / 8
	for {
		used := p.callbackBytes.Load()
		if used+n > share {
			return false
		}
		if p.callbackBytes.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

// callbackChargedBytes returns the charged bytes held by queued and running
// callbacks.
func (p *LoggerPlugin) callbackChargedBytes() int64 {
	return p.callbackBytes.Load()
}

// callbackShutdownGrace is how long Cleanup lets the callback worker run the
// callbacks of the rows its drain wrote before it sheds the ones still waiting.
// It runs after the drain's deadline, so Cleanup can take up to
// cleanupDrainTimeout plus this grace; no row is at risk by then.
const callbackShutdownGrace = 2 * time.Second

// shedWaitingCallbacks waits up to grace for the callback queue to empty, then
// sheds every callback still waiting, counting each and releasing its charge,
// so a subscriber that blocks at shutdown keeps only the callback it is
// running. Cleanup runs it last.
func (p *LoggerPlugin) shedWaitingCallbacks(grace time.Duration) {
	q := &p.callbacks
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		q.mu.Lock()
		empty := len(q.jobs) == 0
		q.mu.Unlock()
		if empty {
			return
		}
	}
	q.mu.Lock()
	waiting := q.jobs
	q.jobs = nil
	q.mu.Unlock()
	for _, entry := range waiting {
		charge := int64(entry.charge)
		p.callbackBytes.Add(-charge)
		p.release(charge)
		p.admissionStats.shedCallbacks.Add(1)
	}
}

// runCallbackQueue runs queued callbacks in order until the queue is empty,
// then marks the worker gone. Cleanup waits for it at most callbackShutdownGrace: a subscriber that
// blocks holds at most the callback share, never the writer or shutdown.
func (p *LoggerPlugin) runCallbackQueue() {
	q := &p.callbacks
	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.jobs = nil
			q.running = false
			q.mu.Unlock()
			return
		}
		entry := q.jobs[0]
		q.jobs[0] = nil
		q.jobs = q.jobs[1:]
		q.mu.Unlock()
		p.runCallback(entry)
	}
}

// runCallback runs entry's callback and then releases its charge from the
// share and the limit, also when the subscriber panics.
func (p *LoggerPlugin) runCallback(entry *writeQueueEntry) {
	defer func() {
		if r := recover(); r != nil {
			// The panic value can carry the row's content (tool arguments,
			// results, credentials), so it is never logged.
			p.logger.Warn("log callback panicked; the panic was recovered and its value withheld")
		}
		charge := int64(entry.charge)
		p.callbackBytes.Add(-charge)
		p.release(charge)
	}()
	switch {
	case entry.mcpCallback != nil:
		entry.mcpCallback(entry.mcpLog)
	case entry.log != nil:
		entry.callback(entry.log)
	default:
		entry.callback(entry.logUpdate)
	}
}

// warnShedCallbacks logs at most one warning per refusalWarnInterval while
// callbacks are being shed.
func (p *LoggerPlugin) warnShedCallbacks() {
	now := time.Now().UnixNano()
	last := p.admissionStats.lastShedWarn.Load()
	if now-last < int64(refusalWarnInterval) || !p.admissionStats.lastShedWarn.CompareAndSwap(last, now) {
		return
	}
	p.logger.Warn("log subscribers are behind (callback share of %d charged bytes in use); shedding completion callbacks, the rows are still written", p.writerConfig.WriteQueueMaxBytes/8)
}
