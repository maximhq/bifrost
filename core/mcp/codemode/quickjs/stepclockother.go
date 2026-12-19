//go:build !linux && !tinygo && !wasm

package quickjs

import "time"

// lockThread is false: the step budget reads wall time, which needs no particular thread.
const lockThread = false

// threadClock is the clock a step budget slice reads: here always the wall clock.
type threadClock struct{ id int32 }

// currentThreadClock returns the wall clock: this platform has no CPU clock for one thread.
func currentThreadClock() threadClock { return wallClock() }

// read returns wall time, scaled down by wallAllowance (see wallTime).
func (c threadClock) read() time.Duration { return wallTime() }
