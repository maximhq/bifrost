// Package toolfanout runs the tool calls of one model turn concurrently with a
// bound on how many ordinary calls run at once.
package toolfanout

import (
	"context"
	"sync"
	"sync/atomic"
)

// MaxConcurrentCalls is how many ordinary calls of one turn run at once: 16.
// A turn with this many ordinary calls or fewer starts them all together.
// Exempt calls (code mode tools) never take a slot and never wait.
const MaxConcurrentCalls = 16

// Run executes every call and returns their results by index, so results[i]
// answers calls[i] whatever order they finish in. When there are
// MaxConcurrentCalls ordinary calls or fewer (isExempt false), every call gets
// its own goroutine, started in call order, with no limiter; a turn of
// MaxConcurrentCalls calls or fewer is not even classified. Past that, the
// exempt calls start first, each on its own goroutine, and then
// MaxConcurrentCalls workers take the ordinary calls in order. An ordinary call
// still queued when ctx is done is not run: its result is cancelled(call), so
// no call is left without a result. Run returns when every started call has
// finished.
//
// Each Run has its own bound, so a turn run from inside a running call gets
// its own MaxConcurrentCalls. Time is O(N) beyond the calls themselves; space
// is the N results, plus one index slice of the ordinary calls past the bound.
func Run[T, R any](ctx context.Context, calls []T, isExempt func(T) bool, exec func(T) R, cancelled func(T) R) []R {
	results := make([]R, len(calls))
	ordinary := 0
	if len(calls) > MaxConcurrentCalls {
		for i := range calls {
			if !isExempt(calls[i]) {
				ordinary++
			}
		}
	}
	// Plain go statements rather than WaitGroup.Go, which wraps each function
	// in a second closure: one allocation per call fewer.
	var wg sync.WaitGroup
	if ordinary <= MaxConcurrentCalls {
		wg.Add(len(calls))
		for i := range calls {
			go func() {
				defer wg.Done()
				results[i] = exec(calls[i])
			}()
		}
		wg.Wait()
		return results
	}
	queue := make([]int, 0, ordinary)
	for i := range calls {
		if isExempt(calls[i]) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = exec(calls[i])
			}()
			continue
		}
		queue = append(queue, i)
	}
	var next atomic.Int64
	wg.Add(MaxConcurrentCalls)
	for range MaxConcurrentCalls {
		go func() {
			defer wg.Done()
			for {
				n := int(next.Add(1)) - 1
				if n >= len(queue) {
					return
				}
				i := queue[n]
				if ctx.Err() != nil {
					results[i] = cancelled(calls[i])
					continue
				}
				results[i] = exec(calls[i])
			}
		}()
	}
	wg.Wait()
	return results
}
