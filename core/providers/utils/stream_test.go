package utils

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

func TestCheckStreamPreambleNilClassifierCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := make(chan *schemas.BifrostStreamChunk)
	closeSource := sync.OnceFunc(func() { close(source) })
	defer closeSource()
	result := make(chan *schemas.BifrostError, 1)
	cleanup := make(chan (<-chan struct{}), 1)
	go func() {
		_, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, nil)
		cleanup <- done
		result <- err
	}()
	cancel()

	select {
	case err := <-result:
		if err == nil || err.Error == nil || err.Error.Type == nil ||
			*err.Error.Type != schemas.RequestCancelled {
			t.Fatalf("expected cancellation error, got %v", err)
		}
		if err.AllowFallbacks == nil || *err.AllowFallbacks {
			t.Fatal("cancellation must block fallbacks")
		}
	case <-time.After(time.Second):
		t.Fatal("nil classifier blocked cancellation")
	}
	done := <-cleanup
	select {
	case <-done:
		t.Fatal("cleanup completed before upstream closed")
	default:
	}
	closeSource()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled stream failed to drain")
	}
}

func TestCheckStreamPreambleDeadlineAllowsFallbacks(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	source := make(chan *schemas.BifrostStreamChunk)
	closeSource := sync.OnceFunc(func() { close(source) })
	defer closeSource()

	wrapped, done, err := CheckStreamPreambleForError(
		ctx, t.Name(), source,
		func(*schemas.BifrostStreamChunk) bool { return true },
	)
	if wrapped != nil || err == nil || err.Error == nil ||
		err.Error.Type == nil || *err.Error.Type != schemas.RequestTimedOut {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if err.StatusCode == nil || *err.StatusCode != 504 {
		t.Fatalf("expected status 504, got %v", err.StatusCode)
	}
	if err.AllowFallbacks != nil {
		t.Fatal("timeout must preserve default fallback eligibility")
	}
	closeSource()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed-out stream failed to drain")
	}
}

func TestCheckStreamPreambleCancellation(t *testing.T) {
	for _, phase := range []string{"startup", "replay"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			source := make(chan *schemas.BifrostStreamChunk, 2)
			closeSource := sync.OnceFunc(func() { close(source) })
			defer closeSource()
			preamble := &schemas.BifrostStreamChunk{
				BifrostChatResponse: &schemas.BifrostChatResponse{ID: "metadata"},
			}
			output := &schemas.BifrostStreamChunk{
				BifrostChatResponse: &schemas.BifrostChatResponse{ID: "output"},
			}
			source <- preamble
			if phase == "replay" {
				source <- output
			}

			wrapped, done, err := CheckStreamPreambleForError(
				ctx, t.Name(), source,
				func(chunk *schemas.BifrostStreamChunk) bool {
					if phase == "startup" {
						cancel()
					}
					return chunk == preamble
				},
			)
			if phase == "startup" {
				if wrapped != nil || err == nil || err.Error == nil ||
					err.Error.Type == nil || *err.Error.Type != schemas.RequestCancelled {
					t.Fatalf("expected cancellation error, got %v", err)
				}
				if err.AllowFallbacks == nil || *err.AllowFallbacks {
					t.Fatal("cancelled request must not allow fallbacks")
				}
			} else {
				if wrapped == nil || err != nil {
					t.Fatalf("expected replay stream, got %v", err)
				}
				// Abandon the returned channel without consuming its chunks.
				cancel()
			}

			select {
			case <-done:
				t.Fatal("cleanup completed before upstream closed")
			default:
			}
			// The drain must accept remaining upstream chunks after cancellation.
			source <- preamble
			closeSource()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("cancelled stream failed to drain")
			}
			key := streamPreambleKey{requestID: t.Name(), source: source}
			if _, exists := streamPreambles.Load(key); exists {
				t.Fatal("cancelled stream retained preamble storage")
			}
		})
	}
}

func TestCheckStreamPreambleForError(t *testing.T) {
	preamble := &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "metadata"},
	}
	output := &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "output"},
	}
	oversized := &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID: strings.Repeat("x", maxStreamPreambleBytes),
		},
	}
	failure := &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{Message: "rate limit exceeded"},
		},
	}
	atLimit := make([]*schemas.BifrostStreamChunk, maxStreamPreambleChunks+1)
	for i := 0; i < maxStreamPreambleChunks; i++ {
		atLimit[i] = preamble
	}
	atLimit[maxStreamPreambleChunks] = failure

	tests := []struct {
		name  string
		input []*schemas.BifrostStreamChunk
		want  []*schemas.BifrostStreamChunk
		err   *schemas.BifrostError
	}{
		{"empty", nil, nil, nil},
		{"preamble then EOF",
			[]*schemas.BifrostStreamChunk{preamble},
			[]*schemas.BifrostStreamChunk{preamble}, nil},
		{"error after three preambles",
			[]*schemas.BifrostStreamChunk{preamble, preamble, preamble, failure},
			nil, failure.BifrostError},
		{"output then error stays in stream",
			[]*schemas.BifrostStreamChunk{preamble, output, failure},
			[]*schemas.BifrostStreamChunk{preamble, output, failure}, nil},
		{"chunk limit commits", atLimit, atLimit, nil},
		{"byte limit commits",
			[]*schemas.BifrostStreamChunk{preamble, oversized, failure},
			[]*schemas.BifrostStreamChunk{preamble, oversized, failure}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			source := make(chan *schemas.BifrostStreamChunk, len(tt.input))
			for _, chunk := range tt.input {
				source <- chunk
			}
			close(source)

			wrapped, done, err := CheckStreamPreambleForError(
				ctx, t.Name(), source,
				func(chunk *schemas.BifrostStreamChunk) bool {
					return chunk == preamble || chunk == oversized
				},
			)
			if err != tt.err {
				t.Fatalf("error = %v, want %v", err, tt.err)
			}
			if (wrapped == nil) != (tt.want == nil) {
				t.Fatalf("unexpected stream presence: %v", wrapped != nil)
			}
			if wrapped != nil {
				count := 0
			read:
				for {
					select {
					case chunk, ok := <-wrapped:
						if !ok {
							break read
						}
						if count >= len(tt.want) || chunk != tt.want[count] {
							t.Fatalf("unexpected chunk at position %d", count)
						}
						count++
					case <-ctx.Done():
						t.Fatal("timed out reading replay")
					}
				}
				if count != len(tt.want) {
					t.Fatalf("received %d chunks, want %d", count, len(tt.want))
				}
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("timed out waiting for cleanup")
			}
			key := streamPreambleKey{requestID: t.Name(), source: source}
			if _, exists := streamPreambles.Load(key); exists {
				t.Fatal("preamble storage survived cleanup")
			}
		})
	}
}

func TestCheckFirstStreamChunk_ErrorInFirstChunk(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk, 2)
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Code:    schemas.Ptr("limit_burst_rate"),
				Message: "Request rate increased too quickly",
			},
		},
	}
	close(stream)

	_, drainDone, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	<-drainDone
	if err.Error.Message != "Request rate increased too quickly" {
		t.Errorf("unexpected error message: %s", err.Error.Message)
	}
	if err.Error.Code == nil || *err.Error.Code != "limit_burst_rate" {
		t.Errorf("unexpected error code: %v", err.Error.Code)
	}
}

func TestCheckFirstStreamChunk_ValidFirstChunk(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk, 3)
	chunk1 := &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID: "chatcmpl-123",
		},
	}
	chunk2 := &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID: "chatcmpl-123",
		},
	}
	stream <- chunk1
	stream <- chunk2
	close(stream)

	wrapped, _, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// First chunk should be re-injected
	got1 := <-wrapped
	if got1.BifrostChatResponse == nil || got1.BifrostChatResponse.ID != "chatcmpl-123" {
		t.Error("first chunk not re-injected correctly")
	}

	// Second chunk should follow
	got2 := <-wrapped
	if got2.BifrostChatResponse == nil || got2.BifrostChatResponse.ID != "chatcmpl-123" {
		t.Error("second chunk not forwarded correctly")
	}

	// Channel should be closed
	_, ok := <-wrapped
	if ok {
		t.Error("expected wrapped channel to be closed")
	}
}

func TestCheckFirstStreamChunk_NilStream(t *testing.T) {
	// A nil source must return immediately with a closed drainDone, matching
	// CheckStreamPreambleForError. Without the guard the initial receive blocks
	// until ctx ends and the drain goroutine never exits.
	ctx := context.Background()
	type result struct {
		stream chan *schemas.BifrostStreamChunk
		done   <-chan struct{}
		err    *schemas.BifrostError
	}
	out := make(chan result, 1)
	go func() {
		s, d, e := CheckFirstStreamChunkForError(ctx, nil)
		out <- result{s, d, e}
	}()
	select {
	case r := <-out:
		if r.stream != nil || r.err != nil {
			t.Fatalf("expected nil stream and nil error, got stream=%v err=%v", r.stream != nil, r.err)
		}
		select {
		case <-r.done:
		default:
			t.Fatal("expected drainDone to be closed for a nil stream")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CheckFirstStreamChunkForError blocked on a nil stream")
	}
}

func TestCheckFirstStreamChunk_EmptyStream(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk)
	close(stream)

	wrapped, drainDone, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Empty stream should return nil channel
	if wrapped != nil {
		t.Error("expected nil channel for empty stream")
	}

	// drainDone should be already closed
	select {
	case <-drainDone:
	default:
		t.Error("expected drainDone to be closed for empty stream")
	}
}

func TestCheckFirstStreamChunk_ErrorInSecondChunk(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk, 3)
	stream <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID: "chatcmpl-123",
		},
	}
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Message: "some error in second chunk",
			},
		},
	}
	close(stream)

	// Should NOT return error — only first chunk matters for retry
	wrapped, _, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Read all chunks
	got1 := <-wrapped
	if got1.BifrostChatResponse == nil {
		t.Error("first chunk should be valid data")
	}
	got2 := <-wrapped
	if got2.BifrostError == nil {
		t.Error("second chunk should be the error")
	}

	_, ok := <-wrapped
	if ok {
		t.Error("expected wrapped channel to be closed")
	}
}

func TestCheckFirstStreamChunk_ErrorDrainsSource(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk, 5)
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Message: "rate limit error",
			},
		},
	}
	// Add more chunks that should be drained
	stream <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "1"},
	}
	stream <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "2"},
	}
	close(stream)

	_, drainDone, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	<-drainDone
	if err.Error.Message != "rate limit error" {
		t.Errorf("unexpected error message: %s", err.Error.Message)
	}
	if drainDone == nil {
		t.Fatal("expected drainDone channel, got nil")
	}
	// Wait for drain to complete — verifies the channel signals properly
	<-drainDone
}

func TestCheckFirstStreamChunk_ErrorWithEmptyMessage(t *testing.T) {
	// Error with empty message and no code/type should NOT be treated as an error
	stream := make(chan *schemas.BifrostStreamChunk, 2)
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Message: "",
			},
		},
	}
	close(stream)

	wrapped, _, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err != nil {
		t.Fatalf("unexpected error for empty message: %v", err)
	}
	// Should be treated as valid chunk
	<-wrapped
}

func TestCheckFirstStreamChunk_CtxCancelUnblocksWrapper(t *testing.T) {
	// Source with cap=1 so wrapped also has cap=1. wrapped is left full by
	// the re-injected first chunk, which makes the forwarder goroutine block
	// on its next send — the exact leak condition this test guards against.
	src := make(chan *schemas.BifrostStreamChunk, 1)
	src <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "1"},
	}

	ctx, cancel := context.WithCancel(context.Background())

	wrapped, drainDone, err := CheckFirstStreamChunkForError(ctx, src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wrapped == nil {
		t.Fatal("expected wrapped channel, got nil")
	}

	// Push a second chunk; forwarder will read it from src and then block
	// trying to send into the full wrapped channel (we intentionally never
	// read from wrapped).
	src <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "2"},
	}

	// Cancel — forwarder must stop trying to send to wrapped and drain src.
	cancel()

	// Simulate the upstream producer still emitting, then closing. The
	// drain loop should consume these and terminate.
	src <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "3"},
	}
	close(src)

	select {
	case <-drainDone:
	case <-time.After(time.Second):
		t.Fatal("drainDone did not close after ctx cancel; forwarder goroutine leaked")
	}
}

func TestAttachBilledUsageFromContext_KeepsUsageWithOnlyDetails(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	usage := &schemas.BifrostLLMUsage{
		// top-level counters all zero, but cache details are present
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{CachedReadTokens: 5},
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)

	bifrostErr := &schemas.BifrostError{}
	attachBilledUsageFromContext(ctx, bifrostErr)

	if bifrostErr.ExtraFields.BilledUsage == nil {
		t.Fatal("BilledUsage should be attached when cache details are present")
	}
	if bifrostErr.ExtraFields.BilledUsage.PromptTokensDetails == nil ||
		bifrostErr.ExtraFields.BilledUsage.PromptTokensDetails.CachedReadTokens != 5 {
		t.Fatalf("cached read tokens not preserved: %+v", bifrostErr.ExtraFields.BilledUsage)
	}
}

func TestAttachBilledUsageFromContext_CopiesUsage(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 10,
		TotalTokens:  10,
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedReadTokens: 3,
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: 4,
			},
		},
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)

	bifrostErr := &schemas.BifrostError{}
	attachBilledUsageFromContext(ctx, bifrostErr)

	// Mutating the original (top-level AND nested pointers) must not change the
	// billed snapshot - BilledUsage is meant to be a fully decoupled record.
	usage.PromptTokens = 999
	usage.PromptTokensDetails.CachedReadTokens = 999
	usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m = 999

	billed := bifrostErr.ExtraFields.BilledUsage
	if billed.PromptTokens != 10 {
		t.Fatalf("BilledUsage aliases the context handle: got %d, want 10", billed.PromptTokens)
	}
	if billed.PromptTokensDetails.CachedReadTokens != 3 {
		t.Fatalf("BilledUsage aliases nested details: got %d, want 3", billed.PromptTokensDetails.CachedReadTokens)
	}
	if billed.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m != 4 {
		t.Fatalf("BilledUsage aliases deeply-nested details: got %d, want 4", billed.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m)
	}
}

func TestAttachBilledUsageFromContext_CopiesIterations(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	usage := &schemas.BifrostLLMUsage{
		PromptTokens: 10,
		TotalTokens:  10,
		Iterations: []schemas.ResponsesResponseUsage{
			{Type: schemas.Ptr("advisor_message"), Model: schemas.Ptr("claude-opus-4-8"), InputTokens: 2000, OutputTokens: 900},
		},
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)

	bifrostErr := &schemas.BifrostError{}
	attachBilledUsageFromContext(ctx, bifrostErr)
	usage.Iterations[0].InputTokens = 999

	billed := bifrostErr.ExtraFields.BilledUsage
	if billed == nil || len(billed.Iterations) != 1 {
		t.Fatalf("BilledUsage dropped the advisor pass: %+v", billed)
	}
	if billed.Iterations[0].InputTokens != 2000 {
		t.Fatalf("BilledUsage aliases the accumulator's iterations: got %d, want 2000", billed.Iterations[0].InputTokens)
	}
}

func TestAttachBilledUsageFromContext_NoOpWhenEmpty(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, &schemas.BifrostLLMUsage{})
	bifrostErr := &schemas.BifrostError{}
	attachBilledUsageFromContext(ctx, bifrostErr)
	if bifrostErr.ExtraFields.BilledUsage != nil {
		t.Fatal("BilledUsage should stay nil when nothing measurable accumulated")
	}
}

// A stream that goes silent, or sends a line over the reader's limit, ends because
// Bifrost stops reading, as a cancel does, so the error the post-hooks see bills the
// usage the provider already reported through its accumulated handle. Any other read error is the provider's failure
// (a dropped connection) and bills nothing; with nothing accumulated nothing is
// billed either way.
func TestProcessAndSendError_BillsAccumulatedUsageOnlyWhenBifrostStopsReading(t *testing.T) {
	reported := func() *schemas.BifrostLLMUsage {
		return &schemas.BifrostLLMUsage{PromptTokens: 125, CompletionTokens: 7, TotalTokens: 132}
	}
	for name, tc := range map[string]struct {
		err    error
		handle *schemas.BifrostLLMUsage
		want   *schemas.BifrostLLMUsage
	}{
		"idle timeout bills reported usage":                       {err: ErrStreamIdleTimeout, handle: reported(), want: reported()},
		"wrapped idle timeout bills reported usage":               {err: fmt.Errorf("read: %w", ErrStreamIdleTimeout), handle: reported(), want: reported()},
		"idle timeout with nothing accumulated":                   {err: ErrStreamIdleTimeout, handle: &schemas.BifrostLLMUsage{}},
		"line over the reader limit bills reported usage":         {err: bufio.ErrTooLong, handle: reported(), want: reported()},
		"wrapped line over the reader limit bills reported usage": {err: fmt.Errorf("scan: %w", bufio.ErrTooLong), handle: reported(), want: reported()},
		"connection reset bills nothing":                          {err: syscall.ECONNRESET, handle: reported()},
		"unexpected EOF bills nothing":                            {err: io.ErrUnexpectedEOF, handle: reported()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, tc.handle)
			var seen *schemas.BifrostError
			hook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				seen = err
				return resp, err
			}
			responseChan := make(chan *schemas.BifrostStreamChunk, 1)
			ProcessAndSendError(ctx, hook, tc.err, responseChan, nil, nil)
			if seen == nil {
				t.Fatal("the post-hook saw no error")
			}
			got := seen.ExtraFields.BilledUsage
			if tc.want == nil {
				if got != nil {
					t.Fatalf("billed %+v for %v", got, tc.err)
				}
				return
			}
			if got == nil || got.PromptTokens != tc.want.PromptTokens || got.CompletionTokens != tc.want.CompletionTokens || got.TotalTokens != tc.want.TotalTokens {
				t.Fatalf("read error billed %+v, want %+v", got, tc.want)
			}
			if got == tc.handle {
				t.Fatal("billed usage aliases the provider's live handle")
			}
		})
	}
}

// carriedStreamError is a reader error that already carries a classified
// BifrostError, as Bedrock's InvokeModel exception frames do.
type carriedStreamError struct{ err *schemas.BifrostError }

func (e *carriedStreamError) Error() string                       { return e.err.Error.Message }
func (e *carriedStreamError) BifrostError() *schemas.BifrostError { return e.err }

// A pre-classified stream error is the provider failing the turn (a throttling or
// service-unavailable exception frame after usage was reported), so the
// accumulated usage is not billed. The error keeps its own classification and any
// billed usage it already carries.
func TestProcessAndSendError_CarriedErrorBillsNoAccumulatedUsage(t *testing.T) {
	carried := func(status int, billed *schemas.BifrostLLMUsage) *schemas.BifrostError {
		return &schemas.BifrostError{IsBifrostError: false, StatusCode: schemas.Ptr(status),
			Error:       &schemas.ErrorField{Message: "upstream exception"},
			ExtraFields: schemas.BifrostErrorExtraFields{BilledUsage: billed}}
	}
	for name, tc := range map[string]struct {
		carried *schemas.BifrostError
		status  int
		want    int // billed prompt tokens; 0 means nothing billed
	}{
		"503 bills nothing":     {carried: carried(503, nil), status: 503},
		"500 bills nothing":     {carried: carried(500, nil), status: 500},
		"429 bills nothing":     {carried: carried(429, nil), status: 429},
		"carried usage is kept": {carried: carried(503, &schemas.BifrostLLMUsage{PromptTokens: 9, TotalTokens: 9}), status: 503, want: 9},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, &schemas.BifrostLLMUsage{PromptTokens: 125, CompletionTokens: 7, TotalTokens: 132})
			var seen *schemas.BifrostError
			hook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				seen = err
				return resp, err
			}
			ProcessAndSendError(ctx, hook, &carriedStreamError{err: tc.carried}, make(chan *schemas.BifrostStreamChunk, 1), nil, nil)
			if seen == nil {
				t.Fatal("the post-hook saw no error")
			}
			if seen.IsBifrostError || seen.StatusCode == nil || *seen.StatusCode != tc.status {
				t.Fatalf("carried classification changed: IsBifrostError=%v status=%v", seen.IsBifrostError, seen.StatusCode)
			}
			got := seen.ExtraFields.BilledUsage
			if tc.want == 0 {
				if got != nil {
					t.Fatalf("a %d exception frame billed %+v", tc.status, got)
				}
				return
			}
			if got == nil || got.PromptTokens != tc.want {
				t.Fatalf("carried error billed %+v, want prompt %d", got, tc.want)
			}
		})
	}
}

// A stored run a background create started goes on without its stream and is
// settled once by job accounting, so every terminal error hands it over, including
// the provider failures that bill no usage; the run's usage is not billed here.
func TestStreamTerminalErrorsHandOverTheStoredRun(t *testing.T) {
	for name, send := range map[string]func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk){
		"connection reset": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendError(ctx, hook, syscall.ECONNRESET, out, nil, nil)
		},
		"carried exception frame": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendError(ctx, hook, &carriedStreamError{err: &schemas.BifrostError{StatusCode: schemas.Ptr(503), Error: &schemas.ErrorField{Message: "unavailable"}}}, out, nil, nil)
		},
		"truncated upstream stream": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			SendStreamTruncatedError(ctx, hook, out, nil, nil, nil)
		},
		"non-SSE upstream body": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendNonSSEStreamError(ctx, hook, &NonSSEStreamBody{Kind: StreamBodyNonSSE, ContentType: "application/json"}, out, nil, nil)
		},
		"idle timeout": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendError(ctx, hook, ErrStreamIdleTimeout, out, nil, nil)
		},
		"client cancellation": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			HandleStreamCancellation(ctx, hook, out, nil, nil, nil)
		},
		"provider error event": func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendBifrostError(ctx, hook, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "stream failed"}}, out, nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, &schemas.BifrostLLMUsage{PromptTokens: 125, CompletionTokens: 7, TotalTokens: 132})
			job := &schemas.BifrostPassthroughJob{ID: "run-1", Created: true}
			ctx.SetValue(schemas.BifrostContextKeyStreamProviderJob, job)
			var seen *schemas.BifrostError
			hook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				seen = err
				return resp, err
			}
			send(ctx, hook, make(chan *schemas.BifrostStreamChunk, 1))
			if seen == nil {
				t.Fatal("the post-hook saw no error")
			}
			if seen.ExtraFields.ProviderJob != job {
				t.Fatalf("the stored run was not handed over: %+v", seen.ExtraFields.ProviderJob)
			}
			if seen.ExtraFields.BilledUsage != nil {
				t.Fatalf("the run's stream billed %+v beside the run", seen.ExtraFields.BilledUsage)
			}
		})
	}
}

// Every terminal error a provider stream can end with, and whether it bills the
// usage the provider already reported. The provider bills a turn Bifrost walked
// away from (the client cancelled, the deadline passed, the stream went silent,
// Bifrost itself failed), so those bill; it does not bill a turn it failed
// itself (a truncated stream, a body that is not SSE), so those bill nothing.
func TestStreamTerminalErrorsBillOnlyWhenBifrostEndedTheStream(t *testing.T) {
	for name, tc := range map[string]struct {
		send   func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk)
		status int
		bills  bool
	}{
		"client cancellation": {status: 499, bills: true, send: func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			HandleStreamCancellation(ctx, hook, out, nil, nil, nil)
		}},
		"deadline timeout": {status: 504, bills: true, send: func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			HandleStreamTimeout(ctx, hook, out, nil, nil, nil)
		}},
		"truncated upstream stream": {status: 502, send: func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			SendStreamTruncatedError(ctx, hook, out, nil, nil, nil)
		}},
		"non-SSE upstream body": {status: 502, send: func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendNonSSEStreamError(ctx, hook, &NonSSEStreamBody{Kind: StreamBodyNonSSE, ContentType: "application/json", Sample: []byte(`{"error":{"message":"overloaded"}}`)}, out, nil, nil)
		}},
		"idle before any SSE data": {status: 502, bills: true, send: func(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, out chan *schemas.BifrostStreamChunk) {
			ProcessAndSendNonSSEStreamError(ctx, hook, &NonSSEStreamBody{Kind: StreamBodyIdleTimeout, ContentType: "text/event-stream"}, out, nil, nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, &schemas.BifrostLLMUsage{PromptTokens: 125, CompletionTokens: 7, TotalTokens: 132})
			var seen *schemas.BifrostError
			hook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				seen = err
				return resp, err
			}
			tc.send(ctx, hook, make(chan *schemas.BifrostStreamChunk, 1))
			if seen == nil {
				t.Fatal("the post-hook saw no error")
			}
			if seen.StatusCode == nil || *seen.StatusCode != tc.status {
				t.Fatalf("status: got %v, want %d", seen.StatusCode, tc.status)
			}
			got := seen.ExtraFields.BilledUsage
			if !tc.bills {
				if got != nil {
					t.Fatalf("billed %+v for a turn the provider failed", got)
				}
				return
			}
			if got == nil || got.TotalTokens != 132 {
				t.Fatalf("billed %+v, want the 132 reported tokens", got)
			}
		})
	}
}

func TestCheckFirstStreamChunk_CodeOnlyError(t *testing.T) {
	// Error with code but no message should be treated as an error
	stream := make(chan *schemas.BifrostStreamChunk, 2)
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Code: schemas.Ptr("limit_burst_rate"),
			},
		},
	}
	close(stream)

	_, drainDone, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err == nil {
		t.Fatal("expected error for code-only error, got nil")
	}
	<-drainDone
	if err.Error.Code == nil || *err.Error.Code != "limit_burst_rate" {
		t.Errorf("unexpected error code: %v", err.Error.Code)
	}
}

// Regression tests for maximhq/bifrost#6974: the first-chunk peek must observe
// the request context so a cancelled or expired request releases its worker
// slot instead of waiting out the provider's stream idle timeout.

type firstChunkResult struct {
	wrapped chan *schemas.BifrostStreamChunk
	done    <-chan struct{}
	err     *schemas.BifrostError
}

// peekAsync runs CheckFirstStreamChunkForError on its own goroutine so the
// test can bound how long the peek blocks.
func peekAsync(ctx context.Context, src chan *schemas.BifrostStreamChunk) <-chan firstChunkResult {
	results := make(chan firstChunkResult, 1)
	go func() {
		wrapped, done, err := CheckFirstStreamChunkForError(ctx, src)
		results <- firstChunkResult{wrapped: wrapped, done: done, err: err}
	}()
	return results
}

func TestCheckFirstStreamChunk_CtxCancelUnblocksPeek(t *testing.T) {
	// A producer that accepted the request but never emits a chunk and does
	// not watch ctx itself. Only the peek's own ctx handling can release the
	// worker goroutine that is blocked inside CheckFirstStreamChunkForError.
	src := make(chan *schemas.BifrostStreamChunk, 1)
	closeSrc := sync.OnceFunc(func() { close(src) })
	defer closeSrc()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := peekAsync(ctx, src)

	cancel()

	var got firstChunkResult
	select {
	case got = <-results:
	case <-time.After(2 * time.Second):
		t.Fatal("CheckFirstStreamChunkForError did not return after ctx cancellation; worker stays pinned until the stream idle timeout")
	}
	if got.wrapped != nil || got.err == nil || got.err.Error == nil ||
		got.err.Error.Type == nil || *got.err.Error.Type != schemas.RequestCancelled {
		t.Fatalf("expected cancellation error, got wrapped=%v err=%v", got.wrapped, got.err)
	}
	if got.err.StatusCode == nil || *got.err.StatusCode != 499 {
		t.Fatalf("expected status 499, got %v", got.err.StatusCode)
	}
	if got.err.AllowFallbacks == nil || *got.err.AllowFallbacks {
		t.Fatal("cancelled request must not allow fallbacks")
	}

	// The drain must keep accepting late producer chunks so the provider
	// goroutine's blocked send can exit, then finish once the source closes.
	select {
	case <-got.done:
		t.Fatal("drain completed before the producer closed the source")
	default:
	}
	src <- &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{ID: "late"},
	}
	closeSrc()
	select {
	case <-got.done:
	case <-time.After(time.Second):
		t.Fatal("cancelled peek failed to drain the source")
	}
}

func TestCheckFirstStreamChunk_DeadlineAllowsFallbacks(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	src := make(chan *schemas.BifrostStreamChunk)
	closeSrc := sync.OnceFunc(func() { close(src) })
	defer closeSrc()

	var got firstChunkResult
	select {
	case got = <-peekAsync(ctx, src):
	case <-time.After(2 * time.Second):
		t.Fatal("CheckFirstStreamChunkForError did not return after the request deadline passed")
	}
	if got.wrapped != nil || got.err == nil || got.err.Error == nil ||
		got.err.Error.Type == nil || *got.err.Error.Type != schemas.RequestTimedOut {
		t.Fatalf("expected timeout error, got wrapped=%v err=%v", got.wrapped, got.err)
	}
	if got.err.StatusCode == nil || *got.err.StatusCode != 504 {
		t.Fatalf("expected status 504, got %v", got.err.StatusCode)
	}
	if got.err.AllowFallbacks != nil {
		t.Fatal("timeout must preserve default fallback eligibility")
	}
	closeSrc()
	select {
	case <-got.done:
	case <-time.After(time.Second):
		t.Fatal("timed-out peek failed to drain the source")
	}
}

// Guard: when the provider goroutine already delivered its own cancellation
// chunk (HandleStreamCancellation carries billed usage and the raw request),
// that richer chunk must win over the peek's synthetic cancellation error even
// though ctx is already done.
func TestCheckFirstStreamChunk_BufferedChunkWinsOverCancelledCtx(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := make(chan *schemas.BifrostStreamChunk, 1)
	src <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			StatusCode: new(499),
			Error: &schemas.ErrorField{
				Type:    schemas.Ptr(schemas.RequestCancelled),
				Message: "Request cancelled: client disconnected",
			},
		},
	}
	close(src)

	wrapped, done, err := CheckFirstStreamChunkForError(ctx, src)
	if wrapped != nil || err == nil || err.Error == nil ||
		err.Error.Message != "Request cancelled: client disconnected" {
		t.Fatalf("expected the producer's own cancellation chunk, got wrapped=%v err=%v", wrapped, err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("closed source failed to drain")
	}
}

// withAttemptAbort returns a context carrying a first-token deadline of d, the
// way executeRequestWithRetries arms one stream attempt.
func withAttemptAbort(t *testing.T, d time.Duration) (context.Context, *AttemptAbort) {
	t.Helper()
	abort := NewAttemptAbort(d)
	t.Cleanup(func() { abort.Disarm() })
	return context.WithValue(context.Background(), schemas.BifrostContextKeyStreamAttemptAbort, abort), abort
}

func assertFirstTokenTimeoutError(t *testing.T, err *schemas.BifrostError) {
	t.Helper()
	if err == nil || err.Error == nil {
		t.Fatalf("expected a TTFT timeout error, got %v", err)
	}
	if err.StatusCode == nil || *err.StatusCode != 504 {
		t.Fatalf("status = %v, want 504", err.StatusCode)
	}
	if err.Error.Type == nil || *err.Error.Type != schemas.RequestTimedOut {
		t.Fatalf("type = %v, want %s", err.Error.Type, schemas.RequestTimedOut)
	}
	if err.Error.Code == nil || *err.Error.Code != schemas.FirstTokenTimeoutErrorCode {
		t.Fatalf("code = %v, want %s", err.Error.Code, schemas.FirstTokenTimeoutErrorCode)
	}
	if !strings.Contains(err.Error.Message, "TTFT") {
		t.Fatalf("message %q must name TTFT", err.Error.Message)
	}
	if !err.IsBifrostError {
		t.Fatal("a TTFT miss must skip same-provider retries (IsBifrostError)")
	}
	if err.AllowFallbacks != nil && !*err.AllowFallbacks {
		t.Fatal("a TTFT miss must allow fallbacks")
	}
	if !errors.Is(err.Error.Error, ErrStreamFirstTokenTimeout) {
		t.Fatalf("wrapped error = %v, want ErrStreamFirstTokenTimeout", err.Error.Error)
	}
}

func preambleChunk() *schemas.BifrostStreamChunk {
	return &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "preamble"}}
}

func contentChunk() *schemas.BifrostStreamChunk {
	return &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "content"}}
}

func isTestPreamble(chunk *schemas.BifrostStreamChunk) bool {
	return chunk.BifrostChatResponse != nil && chunk.BifrostChatResponse.ID == "preamble"
}

func TestAttemptAbort_NilIsInert(t *testing.T) {
	var abort *AttemptAbort
	if NewAttemptAbort(0) != nil || NewAttemptAbort(-time.Second) != nil {
		t.Fatal("a non-positive deadline must not arm an abort")
	}
	if abort.Done() != nil || abort.Stopped() != nil || abort.Fired() || !abort.Disarm() || abort.Timeout() != 0 {
		t.Fatal("a nil abort must never fire and always disarm")
	}
	if AttemptAbortFromContext(context.Background()) != nil {
		t.Fatal("a context without an abort must return nil")
	}
}

// Expire fires an armed deadline at once, and never flips one the first token
// already disarmed: that stream has committed and must not be cut.
func TestAttemptAbort_Expire(t *testing.T) {
	armed := NewAttemptAbort(time.Hour)
	armed.Expire()
	select {
	case <-armed.Done():
	default:
		t.Fatal("Expire did not fire an armed deadline")
	}
	if !armed.Fired() || armed.Disarm() {
		t.Fatal("an expired deadline must read as fired and refuse to disarm")
	}
	armed.Expire() // idempotent

	disarmed := NewAttemptAbort(time.Hour)
	if !disarmed.Disarm() {
		t.Fatal("setup: disarm failed")
	}
	disarmed.Expire()
	if disarmed.Fired() {
		t.Fatal("Expire fired a deadline the first token had already disarmed")
	}
	var nilAbort *AttemptAbort
	nilAbort.Expire()
}

// Exactly one of "deadline fired" and "first token arrived" wins, however
// close together they land.
func TestAttemptAbort_FireAndDisarmHaveOneWinner(t *testing.T) {
	for i := 0; i < 2000; i++ {
		abort := NewAttemptAbort(time.Microsecond)
		disarmed := abort.Disarm()
		if disarmed == abort.Fired() {
			t.Fatalf("iteration %d: disarmed=%v fired=%v, want exactly one", i, disarmed, abort.Fired())
		}
		if disarmed {
			select {
			case <-abort.Stopped():
			default:
				t.Fatal("Disarm won but Stopped is open")
			}
			select {
			case <-abort.Done():
				t.Fatal("Disarm won but Done closed")
			default:
			}
		} else {
			<-abort.Done()
		}
		if abort.Disarm() != disarmed {
			t.Fatal("Disarm is not idempotent")
		}
	}
}

// A provider that sends only startup events and then stalls is cut off at the
// deadline, and its source still drains once the provider closes it.
func TestCheckStreamPreamble_FirstTokenDeadlineCutsOffStartupOnlyStream(t *testing.T) {
	ctx, abort := withAttemptAbort(t, 100*time.Millisecond)
	source := make(chan *schemas.BifrostStreamChunk, 1)
	closeSource := sync.OnceFunc(func() { close(source) })
	defer closeSource()
	source <- preambleChunk()

	start := time.Now()
	wrapped, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, isTestPreamble)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("deadline took %v to fire", elapsed)
	}
	if wrapped != nil {
		t.Fatal("a cut-off attempt must not return a stream")
	}
	assertFirstTokenTimeoutError(t, err)
	if !abort.Fired() {
		t.Fatal("abort did not record the miss")
	}
	closeSource()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cut-off stream failed to drain")
	}
}

// bigPreambleChunk is a startup event the size of response.created or
// response.in_progress echoing a large request's instructions and tools.
func bigPreambleChunk(size int) *schemas.BifrostStreamChunk {
	return &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{
		ID:    "preamble",
		Model: strings.Repeat("x", size),
	}}
}

// Two startup events that together pass the byte cap must not commit the
// stream while a TTFT deadline is armed: that would disarm the deadline with
// no output, and a stall after them would never be cut off.
func TestCheckStreamPreamble_ByteOverflowKeepsFirstTokenDeadline(t *testing.T) {
	ctx, abort := withAttemptAbort(t, 100*time.Millisecond)
	source := make(chan *schemas.BifrostStreamChunk, 2)
	closeSource := sync.OnceFunc(func() { close(source) })
	defer closeSource()
	source <- bigPreambleChunk(150 * 1024)
	source <- bigPreambleChunk(150 * 1024)

	wrapped, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, isTestPreamble)
	if wrapped != nil {
		t.Fatal("oversized startup events committed the stream and disarmed the TTFT deadline")
	}
	assertFirstTokenTimeoutError(t, err)
	if !abort.Fired() {
		t.Fatal("abort did not record the miss")
	}
	closeSource()
	<-done
}

// A full preamble buffer under an armed deadline ends the attempt as an early
// TTFT miss: it must neither commit the stream (the deadline would be lost)
// nor keep buffering (memory would be unbounded). Both caps are covered, and
// the long deadline proves the cap, not the timer, ended the attempt.
func TestCheckStreamPreamble_FullBufferUnderDeadlineIsAnEarlyMiss(t *testing.T) {
	for name, chunks := range map[string][]*schemas.BifrostStreamChunk{
		"chunk cap": func() []*schemas.BifrostStreamChunk {
			out := make([]*schemas.BifrostStreamChunk, maxStreamPreambleChunks)
			for i := range out {
				out[i] = preambleChunk()
			}
			return out
		}(),
		"byte budget": func() []*schemas.BifrostStreamChunk {
			out := make([]*schemas.BifrostStreamChunk, 5)
			for i := range out {
				out[i] = bigPreambleChunk(1024 * 1024)
			}
			return out
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, abort := withAttemptAbort(t, 5*time.Second)
			source := make(chan *schemas.BifrostStreamChunk, len(chunks))
			closeSource := sync.OnceFunc(func() { close(source) })
			defer closeSource()
			for _, chunk := range chunks {
				source <- chunk
			}

			start := time.Now()
			wrapped, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, isTestPreamble)
			if wrapped != nil {
				t.Fatal("a full preamble buffer committed the stream and disarmed the TTFT deadline")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("attempt ended after %v: the buffer limit did not end it, the deadline did", elapsed)
			}
			assertFirstTokenTimeoutError(t, err)
			if !abort.Fired() {
				t.Fatal("the abort must fire so the socket watchers cut the attempt")
			}
			closeSource()
			<-done
		})
	}
}

// Without a TTFT deadline the byte cap still bounds the buffer: an oversized
// startup event commits the stream and every event replays in order.
func TestCheckStreamPreamble_ByteOverflowCommitsWithoutDeadline(t *testing.T) {
	source := make(chan *schemas.BifrostStreamChunk, 2)
	first, second := bigPreambleChunk(150*1024), bigPreambleChunk(150*1024)
	source <- first
	source <- second
	close(source)

	wrapped, done, err := CheckStreamPreambleForError(context.Background(), t.Name(), source, isTestPreamble)
	if err != nil || wrapped == nil {
		t.Fatalf("expected a committed stream, got wrapped=%v err=%v", wrapped, err)
	}
	var got []*schemas.BifrostStreamChunk
	for chunk := range wrapped {
		got = append(got, chunk)
	}
	<-done
	if len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("replayed %d chunks, want both startup events in order", len(got))
	}
}

// Output before the deadline commits the stream: startup events replay in
// order ahead of it and the abort is disarmed for good.
func TestCheckStreamPreamble_ContentBeforeDeadlineCommits(t *testing.T) {
	ctx, abort := withAttemptAbort(t, time.Second)
	source := make(chan *schemas.BifrostStreamChunk, 3)
	source <- preambleChunk()
	source <- contentChunk()
	close(source)

	wrapped, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, isTestPreamble)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var ids []string
	for chunk := range wrapped {
		ids = append(ids, chunk.BifrostChatResponse.ID)
	}
	<-done
	if strings.Join(ids, ",") != "preamble,content" {
		t.Fatalf("replayed %v, want [preamble content]", ids)
	}
	select {
	case <-abort.Stopped():
	default:
		t.Fatal("the first content chunk must disarm the abort")
	}
	if abort.Fired() {
		t.Fatal("abort fired after the stream committed")
	}
}

// A chunk that arrives after the deadline fired loses: the attempt is still a
// TTFT miss, so a fallback never races a half-committed stream.
func TestCheckFirstStreamChunk_ChunkAfterFiredDeadlineIsAMiss(t *testing.T) {
	ctx, abort := withAttemptAbort(t, time.Millisecond)
	<-abort.Done()
	source := make(chan *schemas.BifrostStreamChunk, 1)
	source <- contentChunk()
	close(source)

	wrapped, done, err := CheckFirstStreamChunkForError(ctx, source)
	if wrapped != nil {
		t.Fatal("a stream past its deadline must not be committed")
	}
	assertFirstTokenTimeoutError(t, err)
	<-done
}

// Cutting the socket at the deadline can make the provider close its channel
// with nothing sent. That close must not read as an empty success: the
// attempt is a TTFT miss, or the fallback never runs.
func TestCheckFirstStreamChunk_EmptyCloseAfterFiredDeadlineIsAMiss(t *testing.T) {
	for i := 0; i < 200; i++ {
		ctx, abort := withAttemptAbort(t, time.Millisecond)
		<-abort.Done()
		source := make(chan *schemas.BifrostStreamChunk)
		close(source)

		wrapped, done, err := CheckFirstStreamChunkForError(ctx, source)
		if wrapped != nil {
			t.Fatalf("iteration %d: a stream past its deadline must not be committed", i)
		}
		assertFirstTokenTimeoutError(t, err)
		<-done
	}
}

// Same race on the preamble path, whether the source closed empty or after
// startup events only. The select sees the fired abort and the closed source
// together, so repeat until both orders have been taken.
func TestCheckStreamPreamble_CloseAfterFiredDeadlineIsAMiss(t *testing.T) {
	for _, withPreamble := range []bool{false, true} {
		for i := 0; i < 200; i++ {
			ctx, abort := withAttemptAbort(t, time.Millisecond)
			<-abort.Done()
			source := make(chan *schemas.BifrostStreamChunk, 1)
			if withPreamble {
				source <- preambleChunk()
			}
			close(source)

			wrapped, done, err := CheckStreamPreambleForError(ctx, t.Name(), source, isTestPreamble)
			if wrapped != nil {
				t.Fatalf("withPreamble=%v iteration %d: a stream past its deadline must not be committed", withPreamble, i)
			}
			assertFirstTokenTimeoutError(t, err)
			<-done
		}
	}
}

func TestCheckFirstStreamChunk_FirstTokenDeadlineCutsOffSilentStream(t *testing.T) {
	ctx, _ := withAttemptAbort(t, 50*time.Millisecond)
	source := make(chan *schemas.BifrostStreamChunk)
	closeSource := sync.OnceFunc(func() { close(source) })
	defer closeSource()

	wrapped, done, err := CheckFirstStreamChunkForError(ctx, source)
	if wrapped != nil {
		t.Fatal("a silent stream past its deadline must not be committed")
	}
	assertFirstTokenTimeoutError(t, err)
	closeSource()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cut-off stream failed to drain")
	}
}

func TestCheckFirstStreamChunk_FirstChunkBeforeDeadlineDisarms(t *testing.T) {
	ctx, abort := withAttemptAbort(t, time.Second)
	source := make(chan *schemas.BifrostStreamChunk, 1)
	source <- contentChunk()
	close(source)

	wrapped, done, err := CheckFirstStreamChunkForError(ctx, source)
	if err != nil || wrapped == nil {
		t.Fatalf("expected a committed stream, got wrapped=%v err=%v", wrapped, err)
	}
	for range wrapped {
	}
	<-done
	if abort.Fired() || !abort.Disarm() {
		t.Fatal("the first chunk must disarm the abort")
	}
}

// StreamStartupState must agree with the startup checks on every sequence: an error it
// reports as failing the attempt is one the checker returns to the retry loop,
// and one it lets through is one the checker forwards to the client. Disagreeing
// the first way would hide from plugins an error the client received.
func TestStreamStartupStateAgreesWithStartupChecks(t *testing.T) {
	failure := &schemas.BifrostStreamChunk{BifrostError: &schemas.BifrostError{
		Error: &schemas.ErrorField{Message: "rate limit exceeded"},
	}}
	startupEvents := func(n int) []*schemas.BifrostStreamChunk {
		out := make([]*schemas.BifrostStreamChunk, n)
		for i := range out {
			out[i] = preambleChunk()
		}
		return out
	}
	cases := map[string]struct {
		before        []*schemas.BifrostStreamChunk
		isPreamble    func(*schemas.BifrostStreamChunk) bool
		underDeadline bool
	}{
		"error as first chunk":                {},
		"error after first chunk":             {before: []*schemas.BifrostStreamChunk{contentChunk()}},
		"error after startup event":           {before: []*schemas.BifrostStreamChunk{preambleChunk()}, isPreamble: isTestPreamble},
		"error after output":                  {before: []*schemas.BifrostStreamChunk{preambleChunk(), contentChunk()}, isPreamble: isTestPreamble},
		"error after startup byte overflow":   {before: []*schemas.BifrostStreamChunk{bigPreambleChunk(150 * 1024), bigPreambleChunk(150 * 1024)}, isPreamble: isTestPreamble},
		"error after startup chunk cap":       {before: startupEvents(maxStreamPreambleChunks), isPreamble: isTestPreamble},
		"error after overflow under deadline": {before: []*schemas.BifrostStreamChunk{bigPreambleChunk(3 * 1024 * 1024), bigPreambleChunk(3 * 1024 * 1024)}, isPreamble: isTestPreamble, underDeadline: true},
		"error after output under deadline":   {before: []*schemas.BifrostStreamChunk{preambleChunk(), contentChunk()}, isPreamble: isTestPreamble, underDeadline: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if tc.underDeadline {
				ctx, _ = withAttemptAbort(t, 5*time.Second)
			}
			source := make(chan *schemas.BifrostStreamChunk, len(tc.before)+1)
			for _, chunk := range tc.before {
				source <- chunk
			}
			source <- failure
			close(source)

			var (
				wrapped chan *schemas.BifrostStreamChunk
				done    <-chan struct{}
				err     *schemas.BifrostError
			)
			if tc.isPreamble != nil {
				wrapped, done, err = CheckStreamPreambleForError(ctx, t.Name(), source, tc.isPreamble)
			} else {
				wrapped, done, err = CheckFirstStreamChunkForError(ctx, source)
			}
			if wrapped != nil {
				for range wrapped {
				}
			}
			<-done
			committed := err == nil

			startup := NewStreamStartupState(tc.isPreamble, tc.underDeadline)
			commits := 0
			for _, chunk := range tc.before {
				if startup.ObserveResult(ctx, &schemas.BifrostResponse{ChatResponse: chunk.BifrostChatResponse}, nil) {
					commits++
				}
			}
			if fails := startup.IsStartupError(failure.BifrostError); fails == committed {
				t.Fatalf("checker committed the stream = %v, but StreamStartupState.IsStartupError = %v", committed, fails)
			}
			// The pause/resume gate commits a held stream on this report, so it must match the checker.
			if want := map[bool]int{true: 1, false: 0}[committed]; commits != want {
				t.Fatalf("ObserveResult reported a commit %d times, want %d (checker committed = %v)", commits, want, committed)
			}
		})
	}
}

// Results a plugin drops from the stream never reach the checker, so they must not commit.
func TestStreamStartupStateIgnoresSkippedChunks(t *testing.T) {
	startup := NewStreamStartupState(nil, false)
	skip := &schemas.BifrostError{StreamControl: &schemas.StreamControl{SkipStream: new(true)}}
	if startup.ObserveResult(context.Background(), nil, skip) {
		t.Fatal("a skipped chunk reported a commit")
	}
	failure := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "rate limit exceeded"}}
	if !startup.IsStartupError(failure) {
		t.Fatal("a skipped chunk committed the stream")
	}
	if !startup.ObserveResult(context.Background(), &schemas.BifrostResponse{ChatResponse: contentChunk().BifrostChatResponse}, nil) {
		t.Fatal("output did not report a commit")
	}
	if startup.IsStartupError(failure) {
		t.Fatal("output did not commit the stream")
	}
	if startup.ObserveResult(context.Background(), &schemas.BifrostResponse{ChatResponse: contentChunk().BifrostChatResponse}, nil) {
		t.Fatal("a commit was reported twice")
	}
}

// collectStream drains ch, failing the test if it does not close in time.
func collectStream(t *testing.T, ch chan *schemas.BifrostStreamChunk) []*schemas.BifrostStreamChunk {
	t.Helper()
	var out []*schemas.BifrostStreamChunk
	timeout := time.After(2 * time.Second)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, c)
		case <-timeout:
			t.Fatal("stream did not close")
		}
	}
}

// A commit marker first (a plugin holds valid output) commits the stream at once: the marker
// is consumed, never re-injected, and a late copy behind real chunks is dropped too.
func TestCheckFirstStreamChunk_CommitMarkerCommitsWithoutForwarding(t *testing.T) {
	output := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "output"}}
	stream := make(chan *schemas.BifrostStreamChunk, 4)
	stream <- schemas.StreamCommitMarker()
	stream <- output
	stream <- schemas.StreamCommitMarker()
	close(stream)

	wrapped, _, err := CheckFirstStreamChunkForError(context.Background(), stream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := collectStream(t, wrapped)
	if len(got) != 1 || got[0] != output {
		t.Fatalf("expected only the real chunk, got %d chunks: %+v", len(got), got)
	}
}

// The preamble check treats a commit marker as the stream having started: it replays the
// startup events it held and forwards the rest, dropping every marker.
func TestCheckStreamPreamble_CommitMarkerCommitsAndReplaysPreamble(t *testing.T) {
	preamble := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "metadata"}}
	output := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "output"}}
	stream := make(chan *schemas.BifrostStreamChunk, 4)
	stream <- preamble
	stream <- schemas.StreamCommitMarker()
	stream <- output
	stream <- schemas.StreamCommitMarker()
	close(stream)

	isPreamble := func(c *schemas.BifrostStreamChunk) bool { return c == preamble }
	wrapped, _, err := CheckStreamPreambleForError(context.Background(), "req-commit-marker", stream, isPreamble)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := collectStream(t, wrapped)
	if len(got) != 2 || got[0] != preamble || got[1] != output {
		t.Fatalf("expected [preamble output], got %d chunks: %+v", len(got), got)
	}
}

// BenchmarkCheckFirstStreamChunkForwarding measures the first-chunk check plus forwarding a
// 64-chunk stream through its wrapper, the path every non-gated stream takes.
func BenchmarkCheckFirstStreamChunkForwarding(b *testing.B) {
	chunk := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "c"}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		stream := make(chan *schemas.BifrostStreamChunk, 64)
		for j := 0; j < 64; j++ {
			stream <- chunk
		}
		close(stream)
		wrapped, _, _ := CheckFirstStreamChunkForError(context.Background(), stream)
		for range wrapped {
		}
	}
}
