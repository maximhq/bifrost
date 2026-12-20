package utils

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// ErrStreamFirstTokenTimeout closes the socket of a stream attempt that missed
// its first-token deadline.
var ErrStreamFirstTokenTimeout = errors.New(schemas.ErrStreamFirstTokenTimeout)

// AttemptAbort cuts off one stream attempt that produces no output before its
// first-token deadline, without cancelling the request context the primary,
// retries and fallbacks share. Cancelling that context would end the whole
// request and block fallbacks (RequestCancelled).
//
// Bifrost stores it on the context under BifrostContextKeyStreamAttemptAbort
// for one attempt. The header-wait watcher (contextTransport), the body
// watcher (SetupStreamCancellation), net/http requests (DoHTTPRequest) and the
// first-chunk checks all select on Done. Disarm, called when the first output
// chunk arrives, releases them. Fired and Disarm race on one atomic, so
// exactly one of "timed out" and "first token arrived" wins.
type AttemptAbort struct {
	timeout time.Duration
	state   atomic.Int32 // attemptAbortArmed, attemptAbortFired or attemptAbortDisarmed
	done    chan struct{}
	stopped chan struct{}
	timer   *time.Timer
}

const (
	attemptAbortArmed int32 = iota
	attemptAbortFired
	attemptAbortDisarmed
)

// NewAttemptAbort arms a first-token deadline of d. It returns nil when d <= 0;
// every method is safe on a nil receiver and then never fires.
func NewAttemptAbort(d time.Duration) *AttemptAbort {
	if d <= 0 {
		return nil
	}
	a := &AttemptAbort{
		timeout: d,
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	a.timer = time.AfterFunc(d, a.fire)
	return a
}

func (a *AttemptAbort) fire() {
	if a.state.CompareAndSwap(attemptAbortArmed, attemptAbortFired) {
		close(a.done)
	}
}

// Expire fires the deadline now, as if it had elapsed, so every watcher cuts
// the attempt. A no-op once the deadline fired or was disarmed.
func (a *AttemptAbort) Expire() {
	if a == nil {
		return
	}
	a.timer.Stop()
	a.fire()
}

// Done closes when the deadline fires. A nil receiver returns a nil channel,
// which a select never picks.
func (a *AttemptAbort) Done() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.done
}

// Stopped closes when Disarm wins, so watchers can stop waiting on Done.
func (a *AttemptAbort) Stopped() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.stopped
}

// Disarm stops the deadline because the attempt produced output. It returns
// false when the deadline already fired: the attempt must then be treated as
// timed out even if a chunk is in hand. Idempotent.
func (a *AttemptAbort) Disarm() bool {
	if a == nil {
		return true
	}
	if a.state.CompareAndSwap(attemptAbortArmed, attemptAbortDisarmed) {
		a.timer.Stop()
		close(a.stopped)
		return true
	}
	return a.state.Load() == attemptAbortDisarmed
}

// Fired reports whether the deadline fired.
func (a *AttemptAbort) Fired() bool {
	return a != nil && a.state.Load() == attemptAbortFired
}

// Timeout returns the configured first-token deadline.
func (a *AttemptAbort) Timeout() time.Duration {
	if a == nil {
		return 0
	}
	return a.timeout
}

// AttemptAbortFromContext returns the abort handle for the current stream
// attempt, or nil when the attempt has no first-token deadline.
func AttemptAbortFromContext(ctx context.Context) *AttemptAbort {
	if ctx == nil {
		return nil
	}
	abort, _ := ctx.Value(schemas.BifrostContextKeyStreamAttemptAbort).(*AttemptAbort)
	return abort
}

// NewFirstTokenTimeoutError is the error for a stream attempt that missed its
// first-token deadline. IsBifrostError stops the retry loop on the same
// provider, and AllowFallbacks stays unset so the next fallback runs.
func NewFirstTokenTimeoutError(d time.Duration) *schemas.BifrostError {
	err := NewBifrostTimeoutError(fmt.Sprintf("%s of %s", schemas.ErrStreamFirstTokenTimeout, d), ErrStreamFirstTokenTimeout)
	err.Error.Code = new(schemas.FirstTokenTimeoutErrorCode)
	return err
}

const (
	maxStreamPreambleChunks = 64
	maxStreamPreambleBytes  = 256 * 1024
	// response.created and response.in_progress each echo the request's
	// instructions and tools, so a large request passes 256 KB on its second
	// startup event. Under a TTFT deadline a full buffer ends the attempt, so
	// the budget must fit that echo.
	maxStreamPreambleBytesUnderDeadline = 4 * 1024 * 1024
)

// Include the source channel to isolate attempts sharing a request ID.
type streamPreambleKey struct {
	requestID string
	source    chan *schemas.BifrostStreamChunk
}

type streamPreambleBuffer struct {
	chunks []*schemas.BifrostStreamChunk
	bytes  int
}

// Entries are owned by the startup checker, then its replay goroutine.
// The owner must delete its entry on error, cancellation, or replay completion.
var streamPreambles sync.Map // map[streamPreambleKey]*streamPreambleBuffer

// tryAppend returns false when the buffer cannot hold chunk within maxBytes
// or the chunk cap. On false, the chunk remains unbuffered; the caller either
// commits the stream (forwarding it after the buffered prefix) or, under a
// TTFT deadline, ends the attempt.
func (buffer *streamPreambleBuffer) tryAppend(chunk *schemas.BifrostStreamChunk, maxBytes int) bool {
	size, ok := fitStreamPreamble(len(buffer.chunks), buffer.bytes, chunk, maxBytes)
	if !ok {
		return false
	}
	buffer.chunks = append(buffer.chunks, chunk)
	buffer.bytes += size
	return true
}

// fitStreamPreamble reports whether chunk fits the startup buffer, and its encoded size.
func fitStreamPreamble(count, bytes int, chunk *schemas.BifrostStreamChunk, maxBytes int) (int, bool) {
	if count+1 >= maxStreamPreambleChunks {
		return 0, false
	}
	encoded, err := MarshalSorted(chunk)
	if err != nil || len(encoded) >= maxBytes-bytes {
		return 0, false
	}
	return len(encoded), true
}

// isStreamStartupError reports whether err fails a stream attempt not yet committed to the client.
func isStreamStartupError(err *schemas.BifrostError) bool {
	return err != nil && err.Error != nil &&
		(err.Error.Message != "" || err.Error.Code != nil || err.Error.Type != nil)
}

// StreamStartupState tracks whether the retry reader will hold an attempt's
// startup events or release its output. Only the attempt's producer uses it;
// it stores counters, never chunks, and needs no synchronization.
type StreamStartupState struct {
	isPreamble    func(*schemas.BifrostStreamChunk) bool
	maxBytes      int
	underDeadline bool
	count         int
	bytes         int
	committed     bool
	ended         bool
}

// NewStreamStartupState tracks one attempt; isPreamble is nil when only the first chunk is checked.
func NewStreamStartupState(isPreamble func(*schemas.BifrostStreamChunk) bool, underDeadline bool) *StreamStartupState {
	maxBytes := maxStreamPreambleBytes
	if underDeadline {
		maxBytes = maxStreamPreambleBytesUnderDeadline
	}
	return &StreamStartupState{isPreamble: isPreamble, maxBytes: maxBytes, underDeadline: underDeadline}
}

// IsStartupError reports whether the retry reader will reject err before
// returning the stream to the caller. Retry eligibility is decided separately.
func (c *StreamStartupState) IsStartupError(err *schemas.BifrostError) bool {
	return !c.committed && isStreamStartupError(err)
}

// ObserveResult records a post-hook result as ProcessAndSendResponse and
// ProcessAndSendBifrostError would send it. It reports true only for the
// result that commits the attempt.
func (c *StreamStartupState) ObserveResult(ctx context.Context, resp *schemas.BifrostResponse, err *schemas.BifrostError) bool {
	if c.committed || c.ended || isStreamControlSkip(err) {
		return false
	}
	chunk := BuildClientStreamChunk(ctx, resp, err)
	if isStreamStartupError(chunk.BifrostError) {
		return false
	}
	if c.isPreamble != nil && c.isPreamble(chunk) {
		if size, ok := fitStreamPreamble(c.count, c.bytes, chunk, c.maxBytes); ok {
			c.count++
			c.bytes += size
			return false
		}
		if c.underDeadline {
			// The checker ends this attempt rather than committing it.
			c.ended = true
			return false
		}
	}
	c.committed = true
	return true
}

// replayStreamPreamble transfers buffer ownership to the forwarding goroutine.
// first is the unbuffered chunk that committed the stream, or nil at EOF.
func replayStreamPreamble(
	ctx context.Context,
	key streamPreambleKey,
	buffer *streamPreambleBuffer,
	first *schemas.BifrostStreamChunk,
) (chan *schemas.BifrostStreamChunk, <-chan struct{}) {
	wrapped := make(chan *schemas.BifrostStreamChunk, max(cap(key.source), 1))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(wrapped)
		defer func() {
			buffer.chunks = nil
			buffer.bytes = 0
			streamPreambles.CompareAndDelete(key, buffer)
			// Unblock the producer if cancellation interrupted forwarding.
			for range key.source {
			}
		}()

		send := func(chunk *schemas.BifrostStreamChunk) bool {
			if ctx.Err() != nil {
				return false
			}
			select {
			case wrapped <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for i, chunk := range buffer.chunks {
			if !send(chunk) {
				return
			}
			buffer.chunks[i] = nil
		}
		buffer.chunks = nil
		buffer.bytes = 0
		if first != nil && !send(first) {
			return
		}
		first = nil

		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-key.source:
				if !ok {
					return
				}
				if schemas.IsStreamCommitMarker(chunk) {
					continue
				}
				if !send(chunk) {
					return
				}
			}
		}
	}()
	return wrapped, done
}

// CheckStreamPreambleForError checks for errors before meaningful output.
// On success, buffered startup events are replayed in their original order.
// Callers must await drainDone after an error before starting another attempt.
func CheckStreamPreambleForError(
	ctx context.Context,
	requestID string,
	stream chan *schemas.BifrostStreamChunk,
	isPreamble func(*schemas.BifrostStreamChunk) bool,
) (chan *schemas.BifrostStreamChunk, <-chan struct{}, *schemas.BifrostError) {
	if stream == nil {
		done := make(chan struct{})
		close(done)
		return nil, done, nil
	}
	if isPreamble == nil {
		isPreamble = func(*schemas.BifrostStreamChunk) bool { return false }
	}

	key := streamPreambleKey{requestID: requestID, source: stream}
	buffer := &streamPreambleBuffer{}
	streamPreambles.Store(key, buffer)
	release := func() {
		buffer.chunks = nil
		buffer.bytes = 0
		streamPreambles.CompareAndDelete(key, buffer)
	}
	drain := func() <-chan struct{} {
		release()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range stream {
			}
		}()
		return done
	}

	// A first-token deadline on this attempt fires abort. Startup chunks do not
	// disarm it; only the chunk that commits the stream does.
	abort := AttemptAbortFromContext(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil, drain(), newStreamContextError(ctx)

		case <-abort.Done():
			return nil, drain(), NewFirstTokenTimeoutError(abort.Timeout())

		case chunk, ok := <-stream:
			if !ok {
				if !abort.Disarm() {
					// The deadline fired as the provider closed the stream, which
					// cutting the socket can cause. Not an empty success.
					return nil, drain(), NewFirstTokenTimeoutError(abort.Timeout())
				}
				if len(buffer.chunks) == 0 {
					release()
					done := make(chan struct{})
					close(done)
					return nil, done, nil
				}
				wrapped, done := replayStreamPreamble(ctx, key, buffer, nil)
				return wrapped, done, nil
			}
			if chunk == nil {
				continue
			}
			if schemas.IsStreamCommitMarker(chunk) {
				// A plugin holds output the upstream already produced: the stream has
				// started, so commit it without waiting for the held chunks.
				if !abort.Disarm() {
					return nil, drain(), NewFirstTokenTimeoutError(abort.Timeout())
				}
				wrapped, done := replayStreamPreamble(ctx, key, buffer, nil)
				return wrapped, done, nil
			}
			if isStreamStartupError(chunk.BifrostError) {
				return nil, drain(), chunk.BifrostError
			}
			if isPreamble(chunk) {
				if abort == nil {
					if buffer.tryAppend(chunk, maxStreamPreambleBytes) {
						continue
					}
				} else {
					if buffer.tryAppend(chunk, maxStreamPreambleBytesUnderDeadline) {
						continue
					}
					// Committing would disarm the deadline with no output, and
					// buffering on would be unbounded. End the attempt as a TTFT
					// miss now; the next fallback runs.
					abort.Expire()
					return nil, drain(), NewFirstTokenTimeoutError(abort.Timeout())
				}
			}
			if !abort.Disarm() {
				// The deadline fired while this chunk was in flight.
				return nil, drain(), NewFirstTokenTimeoutError(abort.Timeout())
			}
			wrapped, done := replayStreamPreamble(ctx, key, buffer, chunk)
			return wrapped, done, nil
		}
	}
}

// newStreamContextError maps a done request context onto the error shape the
// retry loop already terminates on: RequestCancelled (499, fallbacks off) or
// RequestTimedOut (504, default fallback eligibility).
func newStreamContextError(ctx context.Context) *schemas.BifrostError {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, ctx.Err())
	}
	err := NewBifrostOperationError(schemas.ErrRequestCancelled, ctx.Err())
	err.StatusCode = new(499)
	err.Error.Type = new(schemas.RequestCancelled)
	err.AllowFallbacks = new(false)
	return err
}

// drainInBackground consumes stream until the producer closes it so a
// provider goroutine blocked on send can exit. The returned channel closes
// when the drain completes.
func drainInBackground(stream chan *schemas.BifrostStreamChunk) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range stream {
		}
	}()
	return done
}

// CheckFirstStreamChunkForError reads the first chunk from a streaming channel to detect
// errors returned inside HTTP 200 SSE streams (e.g., providers that send rate limit
// errors as SSE events instead of HTTP 429).
//
// If ctx ends before the first chunk arrives, it returns a RequestCancelled (499)
// or RequestTimedOut (504) error immediately and drains the source in the
// background, so the calling worker is released instead of waiting out the
// provider's stream idle timeout (maximhq/bifrost#6974). A chunk the producer
// already delivered takes precedence over ctx.
//
// If the first chunk is an error, it drains the source channel in the background
// (so the provider goroutine can exit cleanly) and returns the error for synchronous
// handling, enabling retries and fallbacks. The returned drainDone channel is closed
// once the drain completes — callers must wait on it before releasing any resources
// (e.g., plugin pipelines) that the provider goroutine's postHookRunner may still reference.
//
// If the first chunk is valid data, it returns a wrapped channel that re-emits
// the first chunk followed by all remaining chunks from the source. drainDone is
// closed when the wrapper goroutine finishes forwarding the source stream.
//
// If the source channel is closed immediately (empty stream), it returns a
// nil channel with nil error. drainDone is already closed. A nil source is
// treated the same way, matching CheckStreamPreambleForError, so no goroutine
// is ever parked on a channel that can never be ready or closed.
//
// The ctx argument cancels the background forwarding goroutine if the consumer
// abandons the returned wrapped channel. On ctx.Done the goroutine drains the
// source stream so the upstream provider's blocked send can exit cleanly.
func CheckFirstStreamChunkForError(
	ctx context.Context,
	stream chan *schemas.BifrostStreamChunk,
) (chan *schemas.BifrostStreamChunk, <-chan struct{}, *schemas.BifrostError) {
	if stream == nil {
		done := make(chan struct{})
		close(done)
		return nil, done, nil
	}
	abort := AttemptAbortFromContext(ctx)
	var firstChunk *schemas.BifrostStreamChunk
	var ok bool
	select {
	case firstChunk, ok = <-stream:
		// A chunk the producer already delivered wins over ctx: a provider
		// goroutine that saw the cancellation itself emits a richer
		// RequestCancelled chunk (billed usage, raw request) through
		// HandleStreamCancellation.
	default:
		select {
		case firstChunk, ok = <-stream:
		case <-ctx.Done():
			// The producer accepted the request but has emitted nothing and
			// the request is gone. Release the worker now instead of waiting
			// out the provider's stream idle timeout. Drain in the background
			// so the producer's eventual send and close still complete.
			return nil, drainInBackground(stream), newStreamContextError(ctx)
		case <-abort.Done():
			return nil, drainInBackground(stream), NewFirstTokenTimeoutError(abort.Timeout())
		}
	}
	if !ok {
		if !abort.Disarm() {
			// The deadline fired as the provider closed the stream, which
			// cutting the socket can cause. Not an empty success.
			return nil, drainInBackground(stream), NewFirstTokenTimeoutError(abort.Timeout())
		}
		// Channel closed immediately (empty stream) — return nil so callers
		// can distinguish this from a live stream channel.
		done := make(chan struct{})
		close(done)
		return nil, done, nil
	}

	// Check if first chunk is an error
	if isStreamStartupError(firstChunk.BifrostError) {
		// Drain source channel to let the provider goroutine exit cleanly
		return nil, drainInBackground(stream), firstChunk.BifrostError
	}

	if !abort.Disarm() {
		// The deadline fired while this chunk was in flight.
		return nil, drainInBackground(stream), NewFirstTokenTimeoutError(abort.Timeout())
	}

	// First chunk is valid data — wrap channel to re-inject it. A commit marker means a
	// plugin holds valid output (see schemas.StreamCommitMarker); it is consumed here and
	// never re-injected, nor forwarded if a late copy follows a real chunk.
	done := make(chan struct{})
	wrapped := make(chan *schemas.BifrostStreamChunk, max(cap(stream), 1))
	if !schemas.IsStreamCommitMarker(firstChunk) {
		wrapped <- firstChunk
	}
	go func() {
		defer close(done)
		defer close(wrapped)
		for chunk := range stream {
			if schemas.IsStreamCommitMarker(chunk) {
				continue
			}
			select {
			case wrapped <- chunk:
			case <-ctx.Done():
				// Consumer abandoned the wrapped channel. Drain the source so the
				// provider's blocked send unblocks and its goroutine can exit.
				for range stream {
				}
				return
			}
		}
	}()
	return wrapped, done, nil
}

// WrapConvertedStreamPostHookRunner converts events to the caller's format before running its post-hook.
// The fallback model identifies Chat chunks until a Responses event supplies the served model.
func WrapConvertedStreamPostHookRunner(postHookRunner schemas.PostHookRunner, targetType schemas.RequestType, fallbackModel string) schemas.PostHookRunner {
	roleSent := false
	identity := chatStreamIdentity{model: fallbackModel}
	var streamedInput map[string]struct{}
	var toolIndexes map[int]uint16
	var commentary *commentaryHold
	var heldOutputMark map[string]interface{}
	holdsOutput := false
	return func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if result != nil {
			switch targetType {
			case schemas.ChatCompletionRequest:
				if result.ChatResponse != nil {
					if converted := result.ChatResponse.ToBifrostTextCompletionResponse(); converted != nil {
						converted.ExtraFields.ConvertedRequestType = targetType
						result = &schemas.BifrostResponse{TextCompletionResponse: converted}
					}
				}
			case schemas.ResponsesRequest:
				if event := result.ResponsesStreamResponse; event != nil {
					event, streamedInput = normalizeChatStreamDelta(ctx, event, streamedInput)
					if converted := event.ToBifrostChatResponse(); converted != nil {
						commentary = holdCommentaryText(converted, event, commentary, &heldOutputMark)
						toolIndexes = setChatToolCallIndex(converted, event, toolIndexes)
						roleSent = setAssistantRoleOnce(converted, roleSent)
						identity.apply(converted)
						converted.ExtraFields.ConvertedRequestType = targetType
						result = &schemas.BifrostResponse{ChatResponse: converted}
					}
				}
			}
		}
		if commentary != nil && (bifrostErr != nil || ctx != nil && ctx.Value(schemas.BifrostContextKeyStreamEndIndicator) == true) {
			settleCommentaryAtStreamEnd(result, bifrostErr, commentary)
			commentary = nil
		}
		if held := commentary != nil; held != holdsOutput {
			SetStreamHoldsOutput(ctx, held)
			holdsOutput = held
		}
		return postHookRunner(ctx, result, bifrostErr)
	}
}

func settleCommentaryAtStreamEnd(result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError, hold *commentaryHold) {
	if bifrostErr != nil || result == nil || result.ChatResponse == nil {
		releaseCommentaryHold(hold)
		return
	}
	if hold.comparing {
		finishCommentaryComparison(result.ChatResponse, hold)
		return
	}
	flushCommentaryText(result.ChatResponse, hold)
	releaseCommentaryHold(hold)
}

func setChatToolCallIndex(chunk *schemas.BifrostChatResponse, event *schemas.BifrostResponsesStreamResponse, indexes map[int]uint16) map[int]uint16 {
	if event.OutputIndex == nil || len(chunk.Choices) == 0 {
		return indexes
	}
	choice := chunk.Choices[0].ChatStreamResponseChoice
	if choice == nil || choice.Delta == nil || len(choice.Delta.ToolCalls) == 0 {
		return indexes
	}
	index, ok := indexes[*event.OutputIndex]
	if !ok {
		if event.Type != schemas.ResponsesStreamResponseTypeOutputItemAdded {
			return indexes
		}
		if indexes == nil {
			indexes = make(map[int]uint16)
		}
		index = uint16(len(indexes))
		indexes[*event.OutputIndex] = index
	}
	choice.Delta.ToolCalls[0].Index = index
	return indexes
}

type commentaryHold struct {
	itemID      string
	outputIndex int
	text        []byte
	logprobs    []schemas.ContentLogProb

	comparing        bool
	finalItemID      string
	finalOutputIndex int
	matched          int
	finalText        []byte
	finalLogprobs    []schemas.ContentLogProb
}

const (
	maxPooledCommentaryTextBytes = 64 * 1024
	maxPooledCommentaryLogprobs  = 1024
)

var commentaryHoldPool = sync.Pool{
	New: func() interface{} {
		return &commentaryHold{outputIndex: -1, finalOutputIndex: -1}
	},
}

func acquireCommentaryHold() *commentaryHold {
	hold := commentaryHoldPool.Get().(*commentaryHold)
	hold.reset()
	return hold
}

func releaseCommentaryHold(hold *commentaryHold) {
	if hold == nil {
		return
	}
	hold.reset()
	commentaryHoldPool.Put(hold)
}

func (hold *commentaryHold) reset() {
	hold.itemID = ""
	hold.outputIndex = -1
	hold.text = reusableCommentaryText(hold.text)
	hold.logprobs = reusableCommentaryLogprobs(hold.logprobs)
	hold.comparing = false
	hold.finalItemID = ""
	hold.finalOutputIndex = -1
	hold.matched = 0
	hold.finalText = reusableCommentaryText(hold.finalText)
	hold.finalLogprobs = reusableCommentaryLogprobs(hold.finalLogprobs)
}

func reusableCommentaryText(buf []byte) []byte {
	if cap(buf) > maxPooledCommentaryTextBytes {
		return nil
	}
	return buf[:0]
}

func takeCommentaryText(buf *[]byte) string {
	text := string(*buf)
	if cap(*buf) > maxPooledCommentaryTextBytes {
		*buf = nil
	}
	return text
}

func reusableCommentaryLogprobs(lp []schemas.ContentLogProb) []schemas.ContentLogProb {
	if cap(lp) > maxPooledCommentaryLogprobs {
		return nil
	}
	clear(lp)
	return lp[:0]
}

func holdCommentaryText(chunk *schemas.BifrostChatResponse, event *schemas.BifrostResponsesStreamResponse, hold *commentaryHold, heldOutputMark *map[string]interface{}) *commentaryHold {
	switch event.Type {
	case schemas.ResponsesStreamResponseTypeOutputItemAdded:
		if hold != nil && hold.comparing {
			hold = finishCommentaryComparison(chunk, hold)
		}
		if hold != nil {
			if messageHasPhase(event.Item, "final_answer") {
				beginFinalComparison(hold, event)
			} else {
				flushCommentaryText(chunk, hold)
				releaseCommentaryHold(hold)
				hold = nil
			}
		}
		if hold == nil && messageHasPhase(event.Item, "commentary") {
			hold = acquireCommentaryHold()
			if event.Item.ID != nil {
				hold.itemID = *event.Item.ID
			}
			if event.OutputIndex != nil {
				hold.outputIndex = *event.OutputIndex
			}
		}
	case schemas.ResponsesStreamResponseTypeOutputTextDelta:
		if hold == nil {
			break
		}
		if hold.comparing {
			if finalOwnsDelta(hold, event) {
				hold = compareFinalDelta(chunk, hold, event, heldOutputMark)
			}
			break
		}
		if commentaryOwnsDelta(hold, event) {
			if event.Delta != nil {
				hold.text = append(hold.text, *event.Delta...)
			}
			if lp := takeChatDeltaText(chunk, heldOutputMark); len(lp) > 0 {
				hold.logprobs = append(hold.logprobs, lp...)
			}
		}
	case schemas.ResponsesStreamResponseTypeOutputItemDone:
		if hold != nil && hold.comparing {
			hold = finishCommentaryComparison(chunk, hold)
		}
	case schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesStreamResponseTypeIncomplete:
		if hold != nil {
			if hold.comparing {
				hold = finishCommentaryComparison(chunk, hold)
			} else {
				flushCommentaryText(chunk, hold)
				releaseCommentaryHold(hold)
				hold = nil
			}
		}
	}
	return hold
}

func beginFinalComparison(hold *commentaryHold, event *schemas.BifrostResponsesStreamResponse) {
	hold.comparing = true
	hold.finalOutputIndex = -1
	if event.Item != nil && event.Item.ID != nil {
		hold.finalItemID = *event.Item.ID
	}
	if event.OutputIndex != nil {
		hold.finalOutputIndex = *event.OutputIndex
	}
}

func compareFinalDelta(chunk *schemas.BifrostChatResponse, hold *commentaryHold, event *schemas.BifrostResponsesStreamResponse, heldOutputMark *map[string]interface{}) *commentaryHold {
	delta := ""
	if event.Delta != nil {
		delta = *event.Delta
	}
	if lp := takeChatDeltaText(chunk, heldOutputMark); len(lp) > 0 {
		hold.finalLogprobs = append(hold.finalLogprobs, lp...)
	}
	hold.finalText = append(hold.finalText, delta...)
	remaining := hold.text[hold.matched:]

	if len(delta) <= len(remaining) && string(remaining[:len(delta)]) == delta {
		hold.matched += len(delta)
		return hold
	}
	if len(delta) >= len(remaining) && delta[:len(remaining)] == string(remaining) {
		hold.matched = len(hold.text)
		writeFinalText(chunk, hold)
	} else {
		deliverCommentaryThenFinal(chunk, hold)
	}
	releaseCommentaryHold(hold)
	return nil
}

func finishCommentaryComparison(chunk *schemas.BifrostChatResponse, hold *commentaryHold) *commentaryHold {
	switch {
	case hold.matched == len(hold.text) && len(hold.finalText) == len(hold.text):
		writeFinalText(chunk, hold)
	case len(hold.text) > 0 && len(hold.finalText) == 0 && len(hold.finalLogprobs) > 0:
		deliverCommentaryThenFinal(chunk, hold)
	default:
		flushCommentaryText(chunk, hold)
	}
	releaseCommentaryHold(hold)
	return nil
}

func finalOwnsDelta(hold *commentaryHold, event *schemas.BifrostResponsesStreamResponse) bool {
	if event.ItemID != nil && hold.finalItemID != "" {
		return *event.ItemID == hold.finalItemID
	}
	if event.OutputIndex != nil && hold.finalOutputIndex >= 0 {
		return *event.OutputIndex == hold.finalOutputIndex
	}
	return true
}

const heldStreamOutputParam = "held_output"

func takeChatDeltaText(chunk *schemas.BifrostChatResponse, heldOutputMark *map[string]interface{}) []schemas.ContentLogProb {
	if chunk == nil || len(chunk.Choices) == 0 {
		return nil
	}
	var lp []schemas.ContentLogProb
	countsAsOutput := false
	if probs := chunk.Choices[0].LogProbs; probs != nil {
		lp = probs.Content
		chunk.Choices[0].LogProbs = nil
		countsAsOutput = true
	}
	if choice := chunk.Choices[0].ChatStreamResponseChoice; choice != nil && choice.Delta != nil {
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			countsAsOutput = true
		}
		choice.Delta.Content = nil
	}
	if countsAsOutput {
		noteHeldStreamOutput(chunk, heldOutputMark)
	}
	return lp
}

func noteHeldStreamOutput(chunk *schemas.BifrostChatResponse, heldOutputMark *map[string]interface{}) {
	if *heldOutputMark == nil {
		*heldOutputMark = map[string]interface{}{heldStreamOutputParam: true}
	}
	chunk.ExtraParams = *heldOutputMark
}

func deliverCommentaryThenFinal(chunk *schemas.BifrostChatResponse, hold *commentaryHold) {
	if len(chunk.Choices) == 0 {
		return
	}
	choice := chunk.Choices[0].ChatStreamResponseChoice
	if choice == nil || choice.Delta == nil {
		return
	}
	var sb strings.Builder
	sb.Grow(len(hold.text) + len(hold.finalText))
	sb.Write(hold.text)
	sb.Write(hold.finalText)
	text := sb.String()
	choice.Delta.Content = &text
	if len(hold.logprobs) == 0 && len(hold.finalLogprobs) == 0 {
		return
	}
	merged := append(hold.logprobs, hold.finalLogprobs...)
	hold.logprobs = nil
	chunk.Choices[0].LogProbs = &schemas.BifrostLogProbs{Content: merged}
}

func writeFinalText(chunk *schemas.BifrostChatResponse, hold *commentaryHold) {
	if len(chunk.Choices) == 0 {
		return
	}
	choice := chunk.Choices[0].ChatStreamResponseChoice
	if choice == nil || choice.Delta == nil {
		return
	}
	if len(hold.finalText) > 0 {
		text := takeCommentaryText(&hold.finalText)
		choice.Delta.Content = &text
	}
	if len(hold.finalLogprobs) > 0 {
		chunk.Choices[0].LogProbs = &schemas.BifrostLogProbs{Content: hold.finalLogprobs}
		hold.finalLogprobs = nil
	}
}

func messageHasPhase(item *schemas.ResponsesMessage, phase string) bool {
	return item != nil && item.Type != nil && *item.Type == schemas.ResponsesMessageTypeMessage &&
		item.Phase != nil && *item.Phase == phase
}

func commentaryOwnsDelta(hold *commentaryHold, event *schemas.BifrostResponsesStreamResponse) bool {
	if event.ItemID != nil && hold.itemID != "" {
		return *event.ItemID == hold.itemID
	}
	if event.OutputIndex != nil && hold.outputIndex >= 0 {
		return *event.OutputIndex == hold.outputIndex
	}
	return true
}

func flushCommentaryText(chunk *schemas.BifrostChatResponse, hold *commentaryHold) {
	if len(chunk.Choices) == 0 {
		return
	}
	choice := chunk.Choices[0].ChatStreamResponseChoice
	if choice == nil || choice.Delta == nil {
		return
	}
	if len(hold.text) > 0 {
		text := takeCommentaryText(&hold.text)
		choice.Delta.Content = &text
	}
	if len(hold.logprobs) > 0 {
		chunk.Choices[0].LogProbs = &schemas.BifrostLogProbs{Content: hold.logprobs}
		hold.logprobs = nil
	}
}

func normalizeChatStreamDelta(ctx *schemas.BifrostContext, event *schemas.BifrostResponsesStreamResponse, streamed map[string]struct{}) (*schemas.BifrostResponsesStreamResponse, map[string]struct{}) {
	switch event.Type {
	case schemas.ResponsesStreamResponseTypeRefusalDelta:
		if event.Delta != nil && schemas.IsVertexPublisher(ctx) {
			delta := *event
			delta.Refusal = event.Delta
			return &delta, streamed
		}
	case schemas.ResponsesStreamResponseTypeCustomToolCallInputDelta:
		if event.ItemID != nil {
			if streamed == nil {
				streamed = make(map[string]struct{})
			}
			streamed[*event.ItemID] = struct{}{}
		}
	case schemas.ResponsesStreamResponseTypeCustomToolCallInputDone:
		if event.Input == nil {
			break
		}
		if event.ItemID != nil {
			if _, ok := streamed[*event.ItemID]; ok {
				break
			}
		}
		delta := *event
		delta.Type = schemas.ResponsesStreamResponseTypeCustomToolCallInputDelta
		delta.Delta = event.Input
		return &delta, streamed
	}
	return event, streamed
}

type chatStreamIdentity struct {
	id      string
	model   string
	created int
}

func (s *chatStreamIdentity) apply(resp *schemas.BifrostChatResponse) {
	if resp.ID == "" {
		resp.ID = s.id
	} else {
		s.id = resp.ID
	}
	if resp.Model == "" {
		resp.Model = s.model
	} else {
		s.model = resp.Model
	}
	if resp.Created == 0 {
		resp.Created = s.created
	} else {
		s.created = resp.Created
	}
}

func setAssistantRoleOnce(resp *schemas.BifrostChatResponse, roleSent bool) bool {
	if len(resp.Choices) == 0 || resp.Choices[0].ChatStreamResponseChoice == nil || resp.Choices[0].Delta == nil {
		return roleSent
	}
	if roleSent {
		resp.Choices[0].Delta.Role = nil
	} else {
		resp.Choices[0].Delta.Role = schemas.Ptr(string(schemas.ChatMessageRoleAssistant))
	}
	return true
}
