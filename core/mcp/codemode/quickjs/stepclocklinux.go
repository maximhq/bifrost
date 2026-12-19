//go:build linux && !tinygo && !wasm

package quickjs

import (
	"time"

	"golang.org/x/sys/unix"
)

// lockThread is true: the budget reads the script's thread's CPU clock, so the runner is locked.
const lockThread = true

// threadClock is the CPU clock of one OS thread, readable from any thread of the process.
type threadClock struct{ id int32 }

// currentThreadClock returns the calling thread's CPU clock, MAKE_THREAD_CPUCLOCK(tid, CPUCLOCK_SCHED), or the
// wall clock when it cannot be read. The caller must stay locked to the thread.
func currentThreadClock() threadClock {
	clock := threadClock{id: int32((^unix.Gettid())<<3 | 6)}
	var ts unix.Timespec
	if unix.ClockGettime(clock.id, &ts) != nil {
		return wallClock()
	}
	return clock
}

// read returns the thread's CPU time, or wall time for a wall clock.
func (c threadClock) read() time.Duration {
	if c.id == wallClockID {
		return wallTime()
	}
	var ts unix.Timespec
	if unix.ClockGettime(c.id, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}
