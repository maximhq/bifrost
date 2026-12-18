package bifrost

import (
	"sync"
	"time"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
)

// requestTimeoutFired reports whether ctx's declared x-bf-request-timeout
// deadline has fired. nil-safe for callers that may pass no ctx.
func requestTimeoutFired(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	fired, _ := ctx.Value(schemas.BifrostContextKeyRequestTimeoutFired).(bool)
	return fired
}

// asRequestTimeoutError reports a request that failed after its declared
// x-bf-request-timeout fired as the timeout it is. Once the deadline fires,
// whatever the last attempt returned is not the caller's answer: a provider
// call cut off mid-flight maps the cancellation to 499 RequestCancelled, and an
// ordinary provider error that lands after the deadline stopped the fallbacks
// that would otherwise have run. The attempt's extra fields and message are
// kept for debugging. A success is never rewritten, and neither is an error
// when the deadline has not fired.
func asRequestTimeoutError(ctx *schemas.BifrostContext, err *schemas.BifrostError) *schemas.BifrostError {
	if err == nil || !requestTimeoutFired(ctx) {
		return err
	}
	if err.Error != nil && err.Error.Type != nil && *err.Error.Type == schemas.RequestTimedOut {
		return err
	}
	timeoutErr := newBifrostCtxDoneError(ctx, "before the request finished")
	timeoutErr.ExtraFields = err.ExtraFields
	if err.Error != nil && err.Error.Message != "" {
		timeoutErr.Error.Message += "; last attempt failed: " + err.Error.Message
	}
	return timeoutErr
}

// finishAgentCall reports an MCP agent call whose declared x-bf-request-timeout
// fired before it returned. An error becomes the timeout. A result the loop
// built after the deadline (tool results gathered past it, possibly cut short
// by the cancellation) is not delivered as a success either. first is the
// first-turn response: when the loop hands it back untouched, no agent work ran
// and it is the provider's in-time result, which is delivered as for any
// request.
func finishAgentCall[T any](ctx *schemas.BifrostContext, requestType schemas.RequestType, provider schemas.ModelProvider, model string, first, result *T, err *schemas.BifrostError) (*T, *schemas.BifrostError) {
	if !requestTimeoutFired(ctx) {
		return result, err
	}
	if err != nil {
		return nil, asRequestTimeoutError(ctx, err)
	}
	if result == first {
		return result, nil
	}
	timeoutErr := newBifrostCtxDoneError(ctx, "during MCP agent execution")
	timeoutErr.PopulateExtraFields(requestType, provider, model, model)
	return nil, timeoutErr
}

// requestTimeoutArmedKey holds the *requestTimeoutArm live on a ctx.
type requestTimeoutArmedKey struct{}

// requestTimeoutArm is one timer shared by every armRequestTimeout call on a
// ctx; the last stop stops it. The lock armLockFor(owner) guards refs and the
// get-or-create, so concurrent first arms cannot each start a timer. owner is
// the ctx the arm was stored on. A derived child sees it through Value but
// never joins it, see armRequestTimeout.
type requestTimeoutArm struct {
	owner *schemas.BifrostContext
	refs  int
	timer *time.Timer
}

// requestTimeoutArmLocks shards the arm lock by ctx. The lock cannot live on
// the arm alone: the first arm on a ctx must be created atomically, and
// BifrostContext has no get-or-store for it. Sharding keeps arms on different
// contexts from contending, while two arms on one ctx still share a lock.
// Each shard is padded to a cache line so neighbouring shards do not contend.
var requestTimeoutArmLocks [64]struct {
	sync.Mutex
	_ [56]byte
}

func armLockFor(ctx *schemas.BifrostContext) *sync.Mutex {
	h := uint64(uintptr(unsafe.Pointer(ctx))) * 0x9E3779B97F4A7C15
	return &requestTimeoutArmLocks[h>>58].Mutex
}

// armRequestTimeout arms a timer for the total request/stream deadline
// declared via the x-bf-request-timeout header (schemas.BifrostContextKeyRequestTimeout),
// if any, and returns a stop function that must be called exactly once when
// the request (handleRequest) or the whole stream across every attempt and
// fallback (handleStreamRequest) truly completes, plus whether a deadline was
// actually armed. stop is a no-op when armed is false. Callers that
// conditionally wrap a stream (see wrapStreamForRequestTimeout) use armed to
// skip wrapping when there is nothing to enforce.
//
// On expiry the timer sets BifrostContextKeyRequestTimeoutFired before
// cancelling ctx, so PostLLMHook plugins can distinguish a declared deadline
// firing from an arbitrary caller-disconnect or network cancellation -- the
// same distinction BifrostContextKeyStreamEndIndicator makes for the
// terminal-chunk case.
//
// ctx here is the context handleRequest/handleStreamRequest runs on: the
// caller's (Go SDK or the HTTP transport's ConvertToBifrostContext), or for a
// nil ctx the one newRequestContext made, before any plugin hook has run -- WithPluginScope
// wrapping only happens later, when core calls into an individual plugin's
// hook method -- so ctx.Cancel() here needs no Root() indirection.
//
// Calls nest: while a timer armed on ctx is live, a further call on the same
// ctx shares it instead of starting a fresh one, and the timer stops only when
// the last of those calls stops. The MCP agent loop depends on this:
// ChatCompletionRequest and ResponsesRequest arm once around the whole call,
// and each turn's handleRequest inside it must not restart the caller's
// budget. Two concurrent calls on one caller ctx share the budget too, measured
// from the first arm; they cannot have independent ones, since either timer
// firing cancels the ctx both run on. What the count prevents is the first
// call's stop leaving the second with no deadline at all.
//
// Only an arm stored on this exact ctx is shared. A ctx derived from one that
// is armed reads the parent's arm through Value, but it may declare a shorter
// timeout of its own, so it arms its own timer. The parent's deadline still
// reaches it, because cancelling the parent cancels the child, so the child
// ends at whichever deadline comes first.
func armRequestTimeout(ctx *schemas.BifrostContext) (stop func(), armed bool) {
	d, _ := ctx.Value(schemas.BifrostContextKeyRequestTimeout).(time.Duration)
	if d <= 0 {
		return func() {}, false
	}
	mu := armLockFor(ctx)
	mu.Lock()
	arm, _ := ctx.Value(requestTimeoutArmedKey{}).(*requestTimeoutArm)
	if arm == nil || arm.owner != ctx {
		fresh := &requestTimeoutArm{owner: ctx}
		// The callback takes the arm's lock and acts only while the arm has
		// live refs. Timer.Stop cannot stop a callback that has already begun,
		// so without this a deadline expiring as the last stop runs would
		// cancel the caller's ctx after its request finished.
		fresh.timer = time.AfterFunc(d, func() {
			mu.Lock()
			defer mu.Unlock()
			if fresh.refs == 0 {
				return
			}
			ctx.SetValue(schemas.BifrostContextKeyRequestTimeoutFired, true)
			ctx.Cancel()
		})
		arm = fresh
		ctx.SetValue(requestTimeoutArmedKey{}, arm)
	}
	arm.refs++
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		arm.refs--
		if arm.refs == 0 {
			arm.timer.Stop()
			arm.owner.SetValue(requestTimeoutArmedKey{}, (*requestTimeoutArm)(nil))
		}
	}, true
}

// wrapStreamForRequestTimeout proxies ch so stop runs once ch is fully
// drained (closed by the producer), rather than as soon as
// handleStreamRequest returns the channel to its caller -- the caller may
// still be reading chunks long after handleStreamRequest itself has
// returned, and the deadline must keep the whole stream, not just its setup,
// in scope.
//
// Returns ch unwrapped when armed is false (no deadline was declared): stop
// is a no-op in that case too, so there is nothing to enforce, and every
// successful stream would otherwise pay for an extra channel and forwarding
// goroutine it never needed.
//
// The forwarding send checks ctx.Done() before each send, and again
// alongside it in the select: a consumer that abandons the stream (e.g. an
// SDK caller returning on its own ctx cancellation instead of finishing the
// range loop) would otherwise leave `out <- chunk` blocked forever, so
// close(out)/stop() would never run. The leading check also keeps a chunk
// from being forwarded in the same instant cancellation fires -- select does
// not otherwise prefer one ready case over another, so without it a chunk
// could still win the race against an already-closed ctx.Done(). The receive
// from ch selects on ctx.Done() too, so a source that goes silent without
// closing cannot keep the timeout from being reported. Once cancelled, the
// goroutine stops forwarding, drains ch (see drainAfterCancel), and only then
// sends the timeout chunk: the router's stream loop returns on the first error
// chunk and completes the trace, so the producer's cancellation hooks must
// have finished by the time that chunk arrives.
func wrapStreamForRequestTimeout(ctx *schemas.BifrostContext, ch chan *schemas.BifrostStreamChunk, stop func(), armed bool) chan *schemas.BifrostStreamChunk {
	return wrapStreamWithDrainBounds(ctx, ch, stop, armed, defaultDrainBounds)
}

func wrapStreamWithDrainBounds(ctx *schemas.BifrostContext, ch chan *schemas.BifrostStreamChunk, stop func(), armed bool, bounds drainBounds) chan *schemas.BifrostStreamChunk {
	if ch == nil {
		stop()
		return ch
	}
	if !armed {
		return ch
	}
	out := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer close(out)
		defer stop()
		for {
			var chunk *schemas.BifrostStreamChunk
			var ok bool
			select {
			case <-ctx.Done():
				drainAfterCancel(ch, bounds)
				forwardTimeoutChunkIfFired(ctx, out, bounds.send)
				return
			case chunk, ok = <-ch:
			}
			if !ok {
				// ch closed without either cancellation check observing
				// ctx.Done(): the deadline can still have fired in the same
				// instant the producer finished, or the caller sees a
				// truncated response close like any successful stream.
				forwardTimeoutChunkIfFired(ctx, out, bounds.send)
				return
			}
			select {
			case <-ctx.Done():
				drainAfterCancel(ch, bounds)
				forwardTimeoutChunkIfFired(ctx, out, bounds.send)
				return
			default:
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				drainAfterCancel(ch, bounds)
				forwardTimeoutChunkIfFired(ctx, out, bounds.send)
				return
			}
		}
	}()
	return out
}

// drainBounds bounds the wrapper's work after cancellation. grace is how long
// drainAfterCancel holds the wrapped stream open waiting for the producer to
// close ch. background is how much longer a detached goroutine keeps draining
// after that, so a producer that sends late is not left blocked. send is how
// long forwardTimeoutChunkIfFired waits for the consumer to take the terminal
// chunk.
type drainBounds struct {
	grace      time.Duration
	background time.Duration
	send       time.Duration
}

var defaultDrainBounds = drainBounds{grace: 5 * time.Second, background: time.Minute, send: time.Minute}

// drainAfterCancel discards what is left on ch after cancellation so the
// producer is never left blocked writing into it. A provider closes ch
// promptly once ctx is cancelled, so the drain normally finishes in place,
// before the timeout chunk is sent, and the transport still sees the
// producer's cancellation post-hook and log land before it completes the
// trace. A source that neither
// sends nor closes (a plugin short-circuit stream that ignores ctx) must not
// hold the caller's stream open, so after bounds.grace the rest of the drain
// moves to a background goroutine. That goroutine also stops after
// bounds.background: a short-circuit stream can be a bare channel nothing ever
// writes to or closes, and an unbounded drain would then leave one goroutine
// behind per timed-out request.
func drainAfterCancel(ch chan *schemas.BifrostStreamChunk, bounds drainBounds) {
	timer := time.NewTimer(bounds.grace)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timer.C:
			go func() {
				giveUp := time.NewTimer(bounds.background)
				defer giveUp.Stop()
				for {
					select {
					case _, ok := <-ch:
						if !ok {
							return
						}
					case <-giveUp.C:
						return
					}
				}
			}()
			return
		}
	}
}

// forwardTimeoutChunkIfFired sends a schemas.NewRequestTimeoutStreamError
// chunk on out, but only when ctx was cancelled because the request-timeout
// deadline actually fired (BifrostContextKeyRequestTimeoutFired), never for an
// arbitrary cancellation such as a client disconnect, where there is no caller
// left to report to.
//
// out is unbuffered, so the send waits for the consumer, which can be
// mid-write to a slow client. The wait is bounded so a consumer that never
// comes back (an SDK caller that abandons the stream) cannot hold the
// goroutine. An HTTP handler that comes back after the bound sees out close
// without the chunk and reads the fired marker itself.
func forwardTimeoutChunkIfFired(ctx *schemas.BifrostContext, out chan<- *schemas.BifrostStreamChunk, wait time.Duration) {
	if !requestTimeoutFired(ctx) {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case out <- &schemas.BifrostStreamChunk{BifrostError: schemas.NewRequestTimeoutStreamError()}:
	case <-timer.C:
	}
}
