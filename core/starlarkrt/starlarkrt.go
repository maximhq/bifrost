// Package starlarkrt holds the pieces of Bifrost's Starlark sandbox that do not depend on what a
// script is for: metered threads, the modules every script may use, conversion between Starlark
// and Go values under a size budget, and traceback rendering. MCP code mode and Starlark plugins
// both run on it.
//
// Every thread requires CPU, memory and time safety, so only builtins declared safe can run, and
// every conversion charges the thread's step and allocation budget. The accounting is
// cooperative: it bounds what a script can make the interpreter and its builtins do, not the
// memory of the process as an operating system would.
package starlarkrt

import (
	"errors"
	"fmt"
	"math"
	"strings"

	starlarkjson "github.com/canonical/starlark/lib/json"
	starlarkmath "github.com/canonical/starlark/lib/math"
	"github.com/canonical/starlark/starlark"
)

// Safety is the safety every thread requires and every builtin exposed to a script declares.
const Safety = starlark.CPUSafe | starlark.MemSafe | starlark.TimeSafe

// Modules are the library modules a script may use: json parses and encodes strings, math covers
// arithmetic the builtins lack. Every function in both is declared safe under Safety.
var Modules = starlark.StringDict{
	"json": starlarkjson.Module,
	"math": starlarkmath.Module,
}

// NewThread returns a thread that requires Safety and stops a script once it has run maxSteps
// steps or claimed maxAllocs bytes. A limit of zero or less leaves that resource unbounded.
func NewThread(name string, maxSteps, maxAllocs int64) *starlark.Thread {
	thread := &starlark.Thread{Name: name}
	thread.SetMaxSteps(maxSteps)
	thread.SetMaxAllocs(maxAllocs)
	thread.RequireSafety(Safety)
	return thread
}

// Arm gives a thread that already ran a fresh budget of steps and allocs for its next call. A
// thread counts steps and allocs over its whole life, so the limits are set relative to what it
// has used so far. It reports false for a thread that can no longer run: one that was cancelled,
// hit a limit, whose counters overflowed, or whose new ceiling would not fit in an int64. Such
// a thread must be discarded.
func Arm(thread *starlark.Thread, steps, allocs int64) bool {
	usedSteps, ok := thread.Steps()
	if !ok {
		return false
	}
	usedAllocs, ok := thread.Allocs()
	if !ok {
		return false
	}
	if thread.CheckSteps(starlark.SafeInt(0)) != nil {
		return false
	}
	if steps > math.MaxInt64-usedSteps || allocs > math.MaxInt64-usedAllocs {
		return false
	}
	thread.SetMaxSteps(usedSteps + steps)
	thread.SetMaxAllocs(usedAllocs + allocs)
	return true
}

// Traceback renders a runtime error with the script lines that led to it, in Python's traceback
// layout. The last line is the error's own message, unchanged. An error raised before the script
// runs (a syntax error, an undefined name) already carries its position and is returned as it is.
// At most maxFrames frames are shown: the outermost one, then the innermost ones.
func Traceback(err error, maxFrames int) string {
	var evalErr *starlark.EvalError
	if !errors.As(err, &evalErr) {
		return err.Error()
	}
	frames := evalErr.CallStack
	// A builtin on top (fail, a host function) has no script position, and the message names it.
	if n := len(frames); n > 0 && frames[n-1].Pos.Filename() == "<builtin>" {
		frames = frames[:n-1]
	}
	if len(frames) == 0 {
		return err.Error()
	}
	var sb strings.Builder
	sb.WriteString("Traceback (most recent call last):\n")
	writeFrame := func(frame starlark.CallFrame) {
		fmt.Fprintf(&sb, "  %s: in %s\n", frame.Pos, frame.Name)
	}
	if maxFrames >= 1 && len(frames) > maxFrames {
		writeFrame(frames[0])
		fmt.Fprintf(&sb, "  ... %d more frames ...\n", len(frames)-maxFrames)
		frames = frames[len(frames)-(maxFrames-1):]
	}
	for _, frame := range frames {
		writeFrame(frame)
	}
	sb.WriteString("Error: ")
	sb.WriteString(err.Error())
	return sb.String()
}
