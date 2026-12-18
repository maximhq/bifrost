package utils

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// syncedPanicBody is a controlled io.ReadCloser used to deterministically
// reproduce the race in SetupStreamCancellation.
//
// Read blocks until Close() is called, then panics — simulating what fasthttp's
// streaming body does when the underlying TCP connection is force-closed.
//
// Close() triggers the panic (by closing panicTrigger) and then blocks on
// allowReturn until the test signals it. This keeps SetupStreamCancellation
// inside Close() while idleTimeoutReader.Read unwinds, exercising the ownership
// claim that must be visible before the body is closed.
type syncedPanicBody struct {
	panicTrigger chan struct{}
	abortRead    chan struct{} // test-only escape hatch; does not count as a close
	allowReturn  chan struct{}
	closeOnce    sync.Once
	closes       atomic.Int32
}

// closeCount reports how many times the stream was closed, so a test can assert
// that nothing closed it rather than only that a read stayed blocked.
func (s *syncedPanicBody) closeCount() int { return int(s.closes.Load()) }

func newSyncedPanicBody() *syncedPanicBody {
	return &syncedPanicBody{
		panicTrigger: make(chan struct{}),
		abortRead:    make(chan struct{}),
		allowReturn:  make(chan struct{}),
	}
}

func (s *syncedPanicBody) Read(_ []byte) (int, error) {
	select {
	case <-s.panicTrigger:
		panic("use of closed network connection")
	case <-s.abortRead:
		return 0, io.ErrClosedPipe
	}
}

func (s *syncedPanicBody) Close() error {
	s.closes.Add(1)
	s.closeOnce.Do(func() { close(s.panicTrigger) })
	<-s.allowReturn
	return nil
}

var errPanicReader = errors.New("panic reader called")

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) {
	panic(errPanicReader)
}

// timerPanicCloser mimics fasthttp's streaming body when the underlying
// connection has already been released to / reused from the pool: CloseWithError
// nil-derefs in (*HostClient).CloseConn and panics. It implements
// streamCloserWithError (not io.Closer) so closeBodyStream takes the
// CloseWithError branch — the path the idle timer hits.
//
// called is closed the instant CloseWithError is entered (just before the
// panic), so a test can deterministically wait for the guarded path to be
// exercised rather than rely on a fixed sleep — which a slow runner could
// outrun, letting cleanup stop the timer before it ever fired and passing the
// test without touching the recover.
type timerPanicCloser struct {
	called chan struct{}
}

func newTimerPanicCloser() *timerPanicCloser {
	return &timerPanicCloser{called: make(chan struct{})}
}

func (*timerPanicCloser) Read([]byte) (int, error) { return 0, io.EOF }

func (c *timerPanicCloser) CloseWithError(error) error {
	close(c.called)
	panic("simulated fasthttp CloseConn nil-deref")
}

// captureLogger records Debug messages so a test can assert that a recovered
// panic value is logged (not silently swallowed). It embeds noopLogger to
// satisfy the rest of the schemas.Logger interface.
type captureLogger struct {
	noopLogger
	mu   sync.Mutex
	msgs []string
}

func (c *captureLogger) Debug(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, fmt.Sprintf(format, args...))
}

func (c *captureLogger) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

type blockingCloserSpy struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingCloserSpy() *blockingCloserSpy {
	return &blockingCloserSpy{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *blockingCloserSpy) Read([]byte) (int, error) { return 0, io.EOF }

func (c *blockingCloserSpy) Close() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return nil
}

func (c *blockingCloserSpy) unblock() {
	close(c.release)
}

// readCloserSpy implements io.ReadCloser and records how many times Close() was called.
type readCloserSpy struct {
	mu     sync.Mutex
	closed int
}

func (c *readCloserSpy) Read([]byte) (int, error) { return 0, io.EOF }

func (c *readCloserSpy) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed++
	return nil
}

func (c *readCloserSpy) closeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// zeroThenBlockReader returns (0, nil) on the first read, then blocks forever.
type zeroThenBlockReader struct {
	first  atomic.Bool
	pipeRd *io.PipeReader
}

func (r *zeroThenBlockReader) Read(p []byte) (int, error) {
	if r.first.CompareAndSwap(false, true) {
		return 0, nil // zero-byte read
	}
	// block until pipe is closed
	return r.pipeRd.Read(p)
}

type idleReadFunc func([]byte) (int, error)

func (f idleReadFunc) Read(p []byte) (int, error) { return f(p) }

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

func TestIdleTimeoutReader_NormalRead(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pr.Close()

	// Use pr as bodyStream — closing pr unblocks reads.
	wrapped, cleanup := NewIdleTimeoutReader(pr, pr, 500*time.Millisecond, nil)
	defer cleanup()

	// Writer sends 5 chunks quickly.
	go func() {
		for i := 0; i < 5; i++ {
			time.Sleep(10 * time.Millisecond)
			pw.Write([]byte("chunk"))
		}
		pw.Close()
	}()

	buf := make([]byte, 64)
	var totalBytes int
	for {
		n, err := wrapped.Read(buf)
		totalBytes += n
		if err != nil {
			if err != io.EOF {
				t.Fatalf("unexpected error: %v", err)
			}
			break
		}
	}

	if totalBytes != 5*len("chunk") {
		t.Fatalf("expected %d bytes, got %d", 5*len("chunk"), totalBytes)
	}
}

// Regression for https://github.com/maximhq/bifrost/issues/10165: consumer
// processing between successful reads must not count as upstream idleness.
func TestIdleTimeoutReader_ConsumerPauseDoesNotTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		upstream := strings.NewReader("firstsecond")
		body := &readCloserSpy{}
		reader, cleanup := NewIdleTimeoutReader(upstream, body, timeout, ctx)
		defer cleanup()

		buf := make([]byte, len("first"))
		n, err := reader.Read(buf)
		if err != nil || string(buf[:n]) != "first" {
			t.Fatalf("first read: got %q, %v; want first, nil", buf[:n], err)
		}

		// The upstream already has more data. No Read is pending while the
		// consumer processes the first chunk for longer than the idle timeout.
		time.Sleep(3 * timeout)
		synctest.Wait()
		t.Logf("after consumer pause: upstream bytes available=%d, body close calls=%d", upstream.Len(), body.closeCount())
		if got := body.closeCount(); got != 0 {
			t.Errorf("body closed %d time(s) with no upstream Read pending; want 0", got)
		}

		buf = make([]byte, len("second"))
		n, err = reader.Read(buf)
		if err != nil || string(buf[:n]) != "second" {
			t.Errorf("read after consumer pause: got %q, %v; want second, nil", buf[:n], err)
		}
	})
}

func TestIdleTimeoutReader_TimeoutClosesStream(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pw.Close()

	// 100ms timeout, write nothing — should timeout and close the pipe reader.
	wrapped, cleanup := NewIdleTimeoutReader(pr, pr, 100*time.Millisecond, nil)
	defer cleanup()

	start := time.Now()
	buf := make([]byte, 64)
	_, err := wrapped.Read(buf)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error from timed-out read, got nil")
	}

	// Should complete within ~200ms (100ms timeout + margin), not hang.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("read took %v, expected ~100ms timeout", elapsed)
	}
}

func TestIdleTimeoutReader_TimeoutAfterPartialData(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()

	// 200ms idle timeout.
	wrapped, cleanup := NewIdleTimeoutReader(pr, pr, 200*time.Millisecond, nil)
	defer cleanup()

	// Writer sends 3 chunks then stops.
	go func() {
		for i := 0; i < 3; i++ {
			time.Sleep(20 * time.Millisecond)
			pw.Write([]byte("data"))
		}
		// stop writing — idle timeout should fire after 200ms and close pr
	}()

	buf := make([]byte, 64)
	chunksRead := 0
	for {
		n, err := wrapped.Read(buf)
		if n > 0 {
			chunksRead++
		}
		if err != nil {
			break
		}
	}

	if chunksRead != 3 {
		t.Fatalf("expected 3 chunks before timeout, got %d", chunksRead)
	}

	pw.Close()
}

func TestIdleTimeoutReader_ResetOnData(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()

	// 200ms timeout, but data arrives every 150ms — should never timeout.
	wrapped, cleanup := NewIdleTimeoutReader(pr, pr, 200*time.Millisecond, nil)
	defer cleanup()

	go func() {
		for i := 0; i < 5; i++ {
			time.Sleep(150 * time.Millisecond)
			pw.Write([]byte("ok"))
		}
		pw.Close()
	}()

	buf := make([]byte, 64)
	chunksRead := 0
	for {
		n, err := wrapped.Read(buf)
		if n > 0 {
			chunksRead++
		}
		if err != nil {
			if err != io.EOF {
				t.Fatalf("expected EOF after all chunks, got: %v", err)
			}
			break
		}
	}

	if chunksRead != 5 {
		t.Fatalf("expected 5 chunks (timer should reset), got %d", chunksRead)
	}
}

func TestIdleTimeoutReader_CleanupStopsTimer(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	spy := &readCloserSpy{}

	_, cleanup := NewIdleTimeoutReader(pr, spy, 100*time.Millisecond, nil)
	// Call cleanup immediately — timer should be stopped.
	cleanup()

	// Wait well past the timeout duration.
	time.Sleep(250 * time.Millisecond)

	if spy.closeCount() != 0 {
		t.Fatalf("expected closer to NOT be called after cleanup, but was called %d times", spy.closeCount())
	}
}

func TestIdleTimeoutReader_DoubleCloseIsSafe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := newSyncedPanicBody()
		close(body.allowReturn)
		reader, cleanup := NewIdleTimeoutReader(body, body, 50*time.Millisecond, nil)
		defer cleanup()
		for i := 0; i < 2; i++ {
			if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, ErrStreamIdleTimeout) {
				t.Fatalf("read %d: got %v, want idle timeout", i, err)
			}
		}
		cleanup()
		cleanup()
		if got := body.closeCount(); got != 1 {
			t.Fatalf("body closed %d times, want 1", got)
		}
	})
}

func TestIdleTimeoutReader_ZeroByteReadThenStallTimesOut(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pw.Close()

	// Use pr as bodyStream — when idle timeout fires, it closes pr,
	// which causes reads on pr to return io.ErrClosedPipe.
	zr := &zeroThenBlockReader{pipeRd: pr}
	wrapped, cleanup := NewIdleTimeoutReader(zr, pr, 100*time.Millisecond, nil)
	defer cleanup()

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		// First read returns (0, nil), second read blocks until pipe is closed.
		for {
			_, err := wrapped.Read(buf)
			if err != nil {
				done <- err
				return
			}
		}
	}()

	select {
	case <-done:
		// Timer fired and closed the pipe — Read() returned an error. Good.
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected idle timeout to fire, but read is still blocking")
	}
}

func TestIdleTimeoutReader_ErrorFromClosedPipe(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer pw.Close()

	// Use pr as bodyStream — when idle timeout fires, it closes pr,
	// which makes Read return io.ErrClosedPipe.
	wrapped, cleanup := NewIdleTimeoutReader(pr, pr, 50*time.Millisecond, nil)
	defer cleanup()

	buf := make([]byte, 64)
	_, err := wrapped.Read(buf)

	if err == nil {
		t.Fatal("expected error from closed pipe")
	}
	// The error should indicate the pipe was closed.
	if !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, io.EOF) {
		// Some implementations return io.ErrClosedPipe, others EOF.
		t.Logf("got error: %v (acceptable)", err)
	}
}

func TestIdleTimeoutReader_NilContextDoesNotPanic(t *testing.T) {
	t.Parallel()
	wrapped, cleanup := NewIdleTimeoutReader(&readCloserSpy{}, &readCloserSpy{}, time.Second, nil)
	defer cleanup()

	_, err := wrapped.Read(make([]byte, 1))
	if err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestIdleTimeoutReader_ClosedContextReturnsError(t *testing.T) {
	t.Parallel()
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(schemas.BifrostContextKeyConnectionClosed, true)
	wrapped, cleanup := NewIdleTimeoutReader(panicReader{}, &readCloserSpy{}, time.Second, ctx)
	defer cleanup()

	_, err := wrapped.Read(make([]byte, 1))
	if !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("expected ErrStreamClosed, got %v", err)
	}
}

func TestIdleTimeoutReader_RecoversReadPanicAfterTimeout(t *testing.T) {
	t.Parallel()
	body := newSyncedPanicBody()
	close(body.allowReturn)
	wrapped, cleanup := NewIdleTimeoutReader(body, body, 10*time.Millisecond, nil)
	defer cleanup()
	_, err := wrapped.Read(make([]byte, 1))
	if !errors.Is(err, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout, got %v", err)
	}
}

// TestIdleTimeoutReader_RecoversCloseStreamPanicOnTimerFire verifies that a
// panic raised by closeBodyStream WHEN THE IDLE TIMER FIRES — e.g. fasthttp's
// CloseWithError nil-dereffing in (*HostClient).CloseConn because the stream's
// connection was already released to / reused from the pool (an orphaned timer
// on a completed stream) — is recovered inside the timer goroutine and does not
// crash the process.
//
// This is the timer-callback counterpart to RecoversReadPanicAfterTimeout
// (#3677), which guarded the Read() path but not the AfterFunc's own
// closeBodyStream call. Without the recover in the AfterFunc, the panic runs in
// the timer goroutine, is unrecoverable by callers, and takes the whole process
// down (observed crashing a router under sustained streaming load).
func TestIdleTimeoutReader_RecoversCloseStreamPanicOnTimerFire(t *testing.T) {
	t.Parallel()
	body := newTimerPanicCloser()
	source := idleReadFunc(func([]byte) (int, error) {
		<-body.called
		return 0, io.ErrClosedPipe
	})
	reader, cleanup := NewIdleTimeoutReader(source, body, 10*time.Millisecond, nil)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		reader.Read(make([]byte, 1))
	}()

	// Wait until the timer goroutine has actually entered CloseWithError (about to
	// panic). This proves the guarded path was exercised; a fixed sleep could be
	// outrun by a slow runner, letting cleanup stop the timer before it fired and
	// passing the test without ever touching the recover.
	select {
	case <-body.called:
	case <-time.After(2 * time.Second):
		t.Fatal("idle timer never fired CloseWithError within 2s")
	}

	// cleanup() waits for the recovered timer callback to return. Reaching
	// the end proves the panic did not escape the timer goroutine.
	cleanup()
	<-readDone
}

// TestIdleTimeoutReader_LogsRecoveredTimerPanic verifies that the recovered
// panic value is logged (not silently swallowed), so an unexpected future
// panic on this path leaves a forensic trace. Not parallel: it swaps the
// package-global logger and restores it via t.Cleanup before parallel tests
// resume.
func TestIdleTimeoutReader_LogsRecoveredTimerPanic(t *testing.T) {
	capLog := &captureLogger{}
	prev := getLogger()
	SetLogger(capLog)
	t.Cleanup(func() { SetLogger(prev) })

	body := newTimerPanicCloser()
	source := idleReadFunc(func([]byte) (int, error) {
		<-body.called
		return 0, io.ErrClosedPipe
	})
	reader, cleanup := NewIdleTimeoutReader(source, body, 10*time.Millisecond, nil)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		reader.Read(make([]byte, 1))
	}()
	select {
	case <-body.called:
	case <-time.After(2 * time.Second):
		t.Fatal("idle timer never fired CloseWithError within 2s")
	}
	cleanup() // blocks until the timer callback (recover + log) has returned
	<-readDone

	if !capLog.contains("idle-timeout timer") || !capLog.contains("nil-deref") {
		t.Fatalf("expected recovered panic to be logged; got %v", capLog.msgs)
	}
}

func TestIdleTimeoutReader_CleanupWaitsForRunningTimerCallback(t *testing.T) {
	t.Parallel()
	body := newBlockingCloserSpy()
	source := idleReadFunc(func([]byte) (int, error) {
		<-body.started
		return 0, io.ErrClosedPipe
	})
	reader, cleanup := NewIdleTimeoutReader(source, body, 10*time.Millisecond, nil)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		reader.Read(make([]byte, 1))
	}()

	select {
	case <-body.started:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected idle timeout callback to start closing the body")
	}

	cleanupDone := make(chan struct{})
	go func() {
		cleanup()
		close(cleanupDone)
	}()

	select {
	case <-cleanupDone:
		t.Fatal("cleanup returned before the running timer callback finished")
	case <-time.After(50 * time.Millisecond):
	}

	body.unblock()

	select {
	case <-cleanupDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cleanup did not return after timer callback finished")
	}
	<-readDone
}

// TestSetupStreamCancellation_NoPanicOnCancelledContext verifies that
// cancelling a context unblocks a read that is already in flight, and that the
// reader surfaces ErrStreamClosed rather than letting a panic escape.
//
// The body's Close() blocks on allowReturn, so the flag is guaranteed to be
// unset when idleTimeoutReader.Read's recover block runs - the worst-case
// ordering.
//
// Closing under an active reader is only safe on a fasthttp carrying upstream
// commit fb3b29e (#2353), where clientStreamBody waits on its readLock before
// pooling the *requestStream and the connection's *bufio.Reader. See
// TestStreamCloseUnderActiveReaderIsSafe, which fails under -race on any
// fasthttp without that fix, and maximhq/bifrost#6143 for what it cost.
func TestSetupStreamCancellation_NoPanicOnCancelledContext(t *testing.T) {
	t.Parallel()

	body := newSyncedPanicBody()
	goCtx, cancel := context.WithCancel(context.Background())
	bifrostCtx := schemas.NewBifrostContext(goCtx, time.Time{})

	reader, cleanupReader := NewIdleTimeoutReader(body, body, time.Minute, bifrostCtx)
	// Defers run LIFO: allowReturn first, then stopCancel, then cleanupReader.
	// This order lets Close() return before we wait for the goroutine.
	defer cleanupReader()
	stopCancel := SetupStreamCancellation(bifrostCtx, body, getLogger())
	defer stopCancel()
	defer close(body.allowReturn)

	type readResult struct {
		err      error
		panicked any
	}
	resultCh := make(chan readResult, 1)
	go func() {
		var res readResult
		defer func() {
			if r := recover(); r != nil {
				res.panicked = r
			}
			resultCh <- res
		}()
		buf := make([]byte, 1)
		_, res.err = reader.Read(buf)
	}()

	cancel()

	select {
	case res := <-resultCh:
		if res.panicked != nil {
			t.Errorf("Read re-panicked instead of reporting a closed stream: %v", res.panicked)
			return
		}
		if !errors.Is(res.err, ErrStreamClosed) {
			t.Errorf("expected ErrStreamClosed, got: %v", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Read goroutine did not unblock after context cancellation")
	}
}

// TestSetupStreamCancellation_RecoversCloseStreamPanic verifies that a panic
// raised by closeBodyStream inside the cancellation goroutine (fasthttp's
// CloseWithError nil-dereffing in (*HostClient).CloseConn once the connection is
// gone) is recovered and logged rather than taking the process down. This is the
// cancellation-goroutine counterpart to
// TestIdleTimeoutReader_RecoversCloseStreamPanicOnTimerFire. Not parallel: it
// swaps the package-global logger.
func TestSetupStreamCancellation_RecoversCloseStreamPanic(t *testing.T) {
	capLog := &captureLogger{}
	prev := getLogger()
	SetLogger(capLog)
	t.Cleanup(func() { SetLogger(prev) })

	body := newTimerPanicCloser()
	goCtx, cancel := context.WithCancel(context.Background())
	bifrostCtx := schemas.NewBifrostContext(goCtx, time.Time{})

	stopCancel := SetupStreamCancellation(bifrostCtx, body, getLogger())
	cancel()
	select {
	case <-body.called:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation goroutine never called CloseWithError within 2s")
	}
	stopCancel() // blocks until the goroutine (recover + log) has returned

	if !capLog.contains("stream cancellation") || !capLog.contains("nil-deref") {
		t.Fatalf("expected recovered panic to be logged; got %v", capLog.msgs)
	}
}

// TestSetupStreamCancellation_ClosesExactlyOnce guards the ownership claim: the
// cancellation goroutine, the idle-timeout timer and ReleaseStreamingResponse
// all close the same stream, and only one of them may drive it.
func TestSetupStreamCancellation_ClosesExactlyOnce(t *testing.T) {
	t.Parallel()

	body := newSyncedPanicBody()
	close(body.allowReturn) // let Close() return immediately
	goCtx, cancel := context.WithCancel(context.Background())
	bifrostCtx := schemas.NewBifrostContext(goCtx, time.Time{})

	stopCancel := SetupStreamCancellation(bifrostCtx, body, getLogger())
	cancel()
	// BifrostContext propagates its parent's cancellation through a watcher
	// goroutine, so cancel() alone does not guarantee ctx.Err() is set yet.
	// Waiting here keeps the assertion about close ownership rather than about
	// how fast that propagation happens.
	<-bifrostCtx.Done()
	stopCancel()

	if got := body.closeCount(); got != 1 {
		t.Errorf("body stream closed %d times, want exactly 1", got)
	}
}

// countingStreamCloser models fasthttp's non-idempotent streaming body handle:
// it implements streamCloserWithError (CloseWithError) and io.Reader, counting
// closes and reads. The whole point of the atomic-claim fix is that the
// underlying close runs at most once across the cancellation goroutine, the
// idle-timeout timer, and ReleaseStreamingResponse — a second close would
// re-run fasthttp's releaseRequestStream and double-Put the pooled struct.
type countingStreamCloser struct {
	closeCount atomic.Int32
	readCount  atomic.Int32
}

func (c *countingStreamCloser) Read([]byte) (int, error) {
	c.readCount.Add(1)
	return 0, io.EOF
}

func (c *countingStreamCloser) CloseWithError(error) error {
	c.closeCount.Add(1)
	return nil
}

// TestStreamClose_ExactlyOnceAcrossOwners drives the idle-timeout timer and the
// cancellation goroutine concurrently against one shared stream + context and
// asserts the underlying CloseWithError fires exactly once. Before the fix the
// two owners used a racy Value-then-SetValue guard and could both close, which
// double-released the pooled fasthttp requestStream and poisoned another
// request (the `slice bounds out of range [:-680]` crash). Run with -race.
func TestStreamClose_ExactlyOnceAcrossOwners(t *testing.T) {
	t.Parallel()

	for i := 0; i < 100; i++ {
		body := newSyncedPanicBody()
		close(body.allowReturn)
		goCtx, cancel := context.WithCancel(context.Background())
		ctx := schemas.NewBifrostContext(goCtx, time.Time{})

		// Tiny idle timeout so the timer races the cancellation.
		reader, cleanup := NewIdleTimeoutReader(body, body, time.Millisecond, ctx)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			reader.Read(make([]byte, 1))
		}()
		stop := SetupStreamCancellation(ctx, body, getLogger())

		go cancel() // fire cancellation concurrently with the idle timer

		// Wait (bounded) until at least one owner has performed the close, rather
		// than relying on a fixed sleep that can miss both close paths on slow CI.
		deadline := time.Now().Add(2 * time.Second)
		for body.closeCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Microsecond)
		}
		stop()
		cleanup()
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			t.Errorf("iteration %d: read did not exit after cancellation/timeout", i)
			close(body.abortRead) // unblock without masking a missing owner close
			select {
			case <-readDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("iteration %d: test reader did not exit after forced unblock", i)
			}
		}

		if got := body.closeCount(); got != 1 {
			t.Fatalf("iteration %d: CloseWithError called %d times, want exactly 1", i, got)
		}
	}
}

// TestConnectionClosedClaim_SerializesOwners verifies the primitive the fix
// relies on: GetAndSetValue on BifrostContextKeyConnectionClosed is an atomic
// compare-and-claim, so exactly one of many concurrent owners observes the
// prior `false` and is permitted to perform the underlying close.
func TestConnectionClosedClaim_SerializesOwners(t *testing.T) {
	t.Parallel()

	const owners = 64
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})

	var winners atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < owners; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if prev, _ := ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true).(bool); !prev {
				winners.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("expected exactly 1 owner to win the close claim, got %d", got)
	}
}

// TestReleaseStreamingResponse_SkipsWhenAlreadyClaimed asserts that once a
// cancel/timeout owner has claimed the close, ReleaseStreamingResponse neither
// drains nor releases the body stream — preventing fasthttp.ReleaseResponse
// from triggering a second releaseRequestStream on an already-relinquished
// pooled struct.
func TestReleaseStreamingResponse_SkipsWhenAlreadyClaimed(t *testing.T) {
	t.Parallel()

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	// A prior owner already claimed + closed the stream.
	ctx.GetAndSetValue(schemas.BifrostContextKeyConnectionClosed, true)

	body := &countingStreamCloser{}
	resp := fasthttp.AcquireResponse()
	resp.SetBodyStream(body, -1)

	ReleaseStreamingResponse(ctx, resp)

	if got := body.readCount.Load(); got != 0 {
		t.Fatalf("ReleaseStreamingResponse drained the body despite a prior close claim (read %d times)", got)
	}
	if got := body.closeCount.Load(); got != 0 {
		t.Fatalf("ReleaseStreamingResponse closed an already-claimed stream (%d times)", got)
	}

	// The claim was lost, so resp was intentionally not released (the
	// production GC-leak trade-off). Release it here to keep the test clean.
	fasthttp.ReleaseResponse(resp)
}

// TestReleaseStreamingResponse_NoBodyDoesNotClaimConnection covers the
// pre-response error path: fasthttp.Do can fail before installing a body stream.
// Releasing that empty response must not mark the request context as
// connection-closed, because retries/fallbacks reuse the same BifrostContext.
func TestReleaseStreamingResponse_NoBodyDoesNotClaimConnection(t *testing.T) {
	t.Parallel()

	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	resp := fasthttp.AcquireResponse()

	ReleaseStreamingResponse(ctx, resp)

	if closed, _ := ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool); closed {
		t.Fatal("ReleaseStreamingResponse claimed connection ownership without a body stream")
	}
}

type closeRecorder struct {
	closed chan struct{}
	once   sync.Once
}

func (c *closeRecorder) Read([]byte) (int, error) { <-c.closed; return 0, io.EOF }
func (c *closeRecorder) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// A missed first-token deadline closes the attempt's body and claims the
// connection, while the request context stays live for the fallback.
func TestSetupStreamCancellation_FirstTokenDeadlineClosesBody(t *testing.T) {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), time.Time{})
	abort := NewAttemptAbort(50 * time.Millisecond)
	bifrostCtx.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, abort)
	body := &closeRecorder{closed: make(chan struct{})}

	stop := SetupStreamCancellation(bifrostCtx, body, getLogger())
	defer stop()
	select {
	case <-body.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("first-token deadline never closed the body")
	}
	if claimed, _ := bifrostCtx.Value(schemas.BifrostContextKeyConnectionClosed).(bool); !claimed {
		t.Fatal("the abort must claim connection_closed so ReleaseStreamingResponse does not drain")
	}
	if bifrostCtx.Err() != nil {
		t.Fatal("a TTFT miss must not cancel the request context")
	}
}

// After the first token (Disarm) the body stays open, and ctx cancellation
// still closes it.
func TestSetupStreamCancellation_DisarmedDeadlineStillHonoursCtx(t *testing.T) {
	goCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bifrostCtx := schemas.NewBifrostContext(goCtx, time.Time{})
	abort := NewAttemptAbort(50 * time.Millisecond)
	bifrostCtx.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, abort)
	body := &closeRecorder{closed: make(chan struct{})}

	stop := SetupStreamCancellation(bifrostCtx, body, getLogger())
	defer stop()
	if !abort.Disarm() {
		t.Fatal("disarm lost to a 50ms deadline")
	}
	select {
	case <-body.closed:
		t.Fatal("a disarmed deadline closed the body")
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	select {
	case <-body.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx cancellation no longer closes the body after disarm")
	}
}

func BenchmarkIdleTimeoutReaderRead(b *testing.B) {
	for _, withContext := range []bool{false, true} {
		b.Run(fmt.Sprintf("context=%t", withContext), func(b *testing.B) {
			var ctx *schemas.BifrostContext
			if withContext {
				ctx = schemas.NewBifrostContext(context.Background(), time.Time{})
			}
			source := strings.NewReader("chunk")
			reader, cleanup := NewIdleTimeoutReader(source, nil, time.Minute, ctx)
			defer cleanup()
			buf := make([]byte, 5)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				source.Reset("chunk")
				if _, err := reader.Read(buf); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkIdleTimeoutReaderLifecycle(b *testing.B) {
	source := strings.NewReader("chunk")
	buf := make([]byte, 5)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		source.Reset("chunk")
		reader, cleanup := NewIdleTimeoutReader(source, nil, time.Minute, nil)
		if _, err := reader.Read(buf); err != nil {
			b.Fatal(err)
		}
		cleanup()
	}
}

func TestIdleTimeoutReader_OnlyPendingReadsCanTimeout(t *testing.T) {
	for _, withContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("context=%t", withContext), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ctx *schemas.BifrostContext
				if withContext {
					ctx = schemas.NewBifrostContext(context.Background(), time.Time{})
				}
				const timeout = 100 * time.Millisecond
				body := &readCloserSpy{}
				source := strings.NewReader("ab")
				reader, cleanup := NewIdleTimeoutReader(source, body, timeout, ctx)
				defer cleanup()
				buf := make([]byte, 1)
				for _, want := range []string{"a", "b", ""} {
					// Includes the delay before the very first Read.
					time.Sleep(3 * timeout)
					n, err := reader.Read(buf)
					if string(buf[:n]) != want || (want != "" && err != nil) || (want == "" && err != io.EOF) {
						t.Fatalf("got %q, %v; want %q", buf[:n], err, want)
					}
				}
				time.Sleep(3 * timeout) // EOF must also disarm the timer.
				synctest.Wait()
				if got := body.closeCount(); got != 0 {
					t.Fatalf("body closed %d times without a pending Read", got)
				}
			})
		})
	}
}

func TestIdleTimeoutReader_ReadExitDisarmsTimer(t *testing.T) {
	for _, outcome := range []string{"zero", "error", "panic"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := &readCloserSpy{}
				source := idleReadFunc(func([]byte) (int, error) {
					switch outcome {
					case "panic":
						panic(errPanicReader)
					case "error":
						return 0, io.ErrUnexpectedEOF
					default:
						return 0, nil
					}
				})
				reader, cleanup := NewIdleTimeoutReader(source, body, time.Millisecond, nil)
				defer cleanup()
				func() {
					defer func() {
						rec := recover()
						if outcome == "panic" && rec != errPanicReader {
							t.Errorf("got panic %v, want %v", rec, errPanicReader)
						} else if outcome != "panic" && rec != nil {
							t.Errorf("unexpected panic: %v", rec)
						}
					}()
					_, err := reader.Read(make([]byte, 1))
					if outcome == "error" && err != io.ErrUnexpectedEOF {
						t.Errorf("got %v, want unexpected EOF", err)
					}
				}()
				time.Sleep(10 * time.Millisecond)
				synctest.Wait()
				if got := body.closeCount(); got != 0 {
					t.Fatalf("body closed %d times after Read exited", got)
				}
			})
		})
	}
}

func TestIdleTimeoutReader_StaleCallbackCannotCloseNextRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		body := &readCloserSpy{}
		calls := 0
		var wrapped io.Reader
		source := idleReadFunc(func(p []byte) (int, error) {
			calls++
			if calls == 2 {
				// Simulate a callback queued by the previous Read's timer,
				// delivered after the next Read has armed a fresh deadline.
				wrapped.(*idleTimeoutReader).onTimeout()
				time.Sleep(timeout / 2)
			}
			return copy(p, "x"), nil
		})
		var cleanup func()
		wrapped, cleanup = NewIdleTimeoutReader(source, body, timeout, nil)
		defer cleanup()
		for i := 0; i < 2; i++ {
			if _, err := wrapped.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * timeout)
		}
		if got := body.closeCount(); got != 0 {
			t.Fatalf("stale callback closed the body %d times", got)
		}
	})
}

func TestIdleTimeoutReader_CancelAndTimeoutOverlap(t *testing.T) {
	for _, cancelAfter := range []time.Duration{90 * time.Millisecond, 100 * time.Millisecond, 110 * time.Millisecond} {
		t.Run(cancelAfter.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := newSyncedPanicBody()
				close(body.allowReturn)
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx := schemas.NewBifrostContext(parent, time.Time{})
				reader, cleanup := NewIdleTimeoutReader(body, body, 100*time.Millisecond, ctx)
				defer cleanup()
				stop := SetupStreamCancellation(ctx, body, getLogger())
				defer stop()
				go func() {
					time.Sleep(cancelAfter)
					cancel()
				}()
				_, err := reader.Read(make([]byte, 1))
				if !errors.Is(err, ErrStreamClosed) && !errors.Is(err, ErrStreamIdleTimeout) {
					t.Fatalf("unexpected read error: %v", err)
				}
				if cancelAfter < 100*time.Millisecond && !errors.Is(err, ErrStreamClosed) {
					t.Fatalf("cancellation misclassified: %v", err)
				}
				if cancelAfter > 100*time.Millisecond && !errors.Is(err, ErrStreamIdleTimeout) {
					t.Fatalf("timeout misclassified: %v", err)
				}
				time.Sleep(200 * time.Millisecond)
				synctest.Wait()
				if got := body.closeCount(); got != 1 {
					t.Fatalf("body closed %d times, want 1", got)
				}
			})
		})
	}
}

func TestIdleTimeoutReader_HTTPConsumerPause(t *testing.T) {
	t.Parallel()
	nextChunk := make(chan struct{})
	secondWritten := make(chan struct{})
	var sendOnce sync.Once
	sendNext := func() { sendOnce.Do(func() { close(nextChunk) }) }
	srv := newScriptedServer(t, func(conn net.Conn, br *bufio.Reader) {
		if !readRequest(br) {
			return
		}
		writeAll(t, conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nfirst\r\n")
		<-nextChunk
		writeAll(t, conn, "6\r\nsecond\r\n0\r\n\r\n")
		close(secondWritten)
	})
	defer sendNext()
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	req, resp := streamGet(t, BuildStreamingClient(srv.client(time.Second)), "GET")
	defer fasthttp.ReleaseRequest(req)
	defer ReleaseStreamingResponse(ctx, resp)
	defer sendNext() // release the producer before deferred draining on assertion failure
	reader, cleanup := NewIdleTimeoutReader(resp.BodyStream(), resp.BodyStream(), 100*time.Millisecond, ctx)
	defer cleanup()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != "first" {
		t.Fatalf("first HTTP chunk: %q, %v", buf, err)
	}
	time.Sleep(300 * time.Millisecond)
	sendNext()
	select {
	case <-secondWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not write second HTTP chunk")
	}
	buf = make([]byte, 6)
	if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != "second" {
		t.Fatalf("HTTP chunk after consumer pause: %q, %v", buf, err)
	}
}

func TestIdleTimeoutReader_CancellationBetweenReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx := schemas.NewBifrostContext(parent, time.Time{})
		body := &readCloserSpy{}
		reader, cleanup := NewIdleTimeoutReader(strings.NewReader("ab"), body, time.Millisecond, ctx)
		defer cleanup()
		stop := SetupStreamCancellation(ctx, body, getLogger())
		defer stop()
		if _, err := reader.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		cancel()
		synctest.Wait()
		if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, ErrStreamClosed) {
			t.Fatalf("cancellation between reads: got %v, want ErrStreamClosed", err)
		}
		if got := body.closeCount(); got != 1 {
			t.Fatalf("body closed %d times, want 1", got)
		}
	})
}

func TestIdleTimeoutReader_CleanupPreventsRearming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := &readCloserSpy{}
		reader, cleanup := NewIdleTimeoutReader(strings.NewReader("ab"), body, time.Millisecond, nil)
		if _, err := reader.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		cleanup()
		cleanup()
		if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, ErrStreamClosed) {
			t.Fatalf("read after cleanup: got %v, want ErrStreamClosed", err)
		}
		time.Sleep(10 * time.Millisecond)
		reader.(*idleTimeoutReader).onTimeout() // queued callback after cleanup
		if got := body.closeCount(); got != 0 {
			t.Fatalf("body closed %d times after cleanup", got)
		}
	})
}

// The body remains open until CloseWithError interrupts its read. unblock lets
// a failing test release the reader without counting it as a close.
type parkedDrainBody struct {
	started    chan struct{}
	closed     chan struct{}
	unblock    chan struct{}
	closeCount int
	closeErr   error
}

func (b *parkedDrainBody) Read([]byte) (int, error) {
	close(b.started)
	select {
	case <-b.closed:
		return 0, io.ErrClosedPipe
	case <-b.unblock:
		return 0, io.EOF
	}
}

func (b *parkedDrainBody) CloseWithError(err error) error {
	b.closeCount++
	if b.closeCount == 1 {
		b.closeErr = err
		close(b.closed)
	}
	return nil
}

func TestReleaseStreamingResponseBoundsDrain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		want   error
	}{
		{name: "timeout", want: errStreamDrainIncomplete},
		{name: "cancellation", cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 100*time.Millisecond)
				body := &parkedDrainBody{started: make(chan struct{}), closed: make(chan struct{}), unblock: make(chan struct{})}
				response := fasthttp.AcquireResponse()
				response.SetBodyStream(body, -1)
				released := make(chan struct{})
				go func() {
					ReleaseStreamingResponse(ctx, response)
					close(released)
				}()
				<-body.started
				if tc.cancel {
					cancel()
				}
				limit := 200 * time.Millisecond
				if tc.cancel {
					limit = 50 * time.Millisecond
				}
				select {
				case <-released:
				case <-time.After(limit):
					close(body.unblock)
					<-released
					t.Fatal("release did not interrupt the parked drain")
				}
				if body.closeCount != 1 || !errors.Is(body.closeErr, tc.want) {
					t.Fatalf("close count=%d error=%v, want one close with %v", body.closeCount, body.closeErr, tc.want)
				}
			})
		})
	}
}

func BenchmarkReleaseStreamingResponse(b *testing.B) {
	for _, exhausted := range []bool{true, false} {
		b.Run(fmt.Sprintf("exhausted=%t", exhausted), func(b *testing.B) {
			b.ReportAllocs()
			body := &countingStreamCloser{}
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if exhausted {
					ctx.SetValue(schemas.BifrostContextKeyStreamBodyExhausted, true)
				}
				resp := fasthttp.AcquireResponse()
				resp.SetBodyStream(body, -1)
				ReleaseStreamingResponse(ctx, resp)
			}
		})
	}
}

// A caller's requested idle timeout can shorten the provider's configured one
// but never lengthen it, so one client cannot hold an upstream stream open past
// what the gateway allows.
func TestSetStreamIdleTimeoutIfEmpty_RequestedOnlyShortens(t *testing.T) {
	for _, tc := range []struct {
		name          string
		requested     time.Duration
		configSeconds int
		want          time.Duration
		set           bool
	}{
		{"shorter than config", 30 * time.Second, 300, 30 * time.Second, true},
		{"longer than config", 30 * time.Minute, 300, 300 * time.Second, true},
		{"equal to config", 300 * time.Second, 300, 300 * time.Second, true},
		{"no config, shorter than default", 30 * time.Second, 0, 30 * time.Second, true},
		{"no config, longer than default", 30 * time.Minute, 0, 0, false},
		{"none requested", 0, 300, 300 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.requested > 0 {
				ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeoutRequested, tc.requested)
			}
			SetStreamIdleTimeoutIfEmpty(ctx, tc.configSeconds)
			got, ok := ctx.Value(schemas.BifrostContextKeyStreamIdleTimeout).(time.Duration)
			if ok != tc.set || got != tc.want {
				t.Fatalf("got %v (set %v), want %v (set %v)", got, ok, tc.want, tc.set)
			}
			if !tc.set && GetStreamIdleTimeout(ctx) != DefaultStreamIdleTimeout {
				t.Fatalf("unset timeout must fall back to the default, got %v", GetStreamIdleTimeout(ctx))
			}
		})
	}
}
