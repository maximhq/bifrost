package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestShutdownHooksFinishBeforeTheServerContextEnds pins that work registered with AddShutdownHook
// runs, in the order it was registered, before the server context is cancelled. The evals runner
// takes jobs on subscriptions bound to that context, so a hook waiting for a queued evaluation needs
// it alive; the client and the stores close later still, in the drain.
func TestShutdownHooksFinishBeforeTheServerContextEnds(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	serverCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &BifrostHTTPServer{}
	var ran []string
	s.cancel = func() {
		ran = append(ran, "cancel")
		cancel()
	}
	s.AddShutdownHook(func() {
		assert.NoError(t, serverCtx.Err(), "a hook runs while the server context is alive")
		ran = append(ran, "first")
	})
	s.AddShutdownHook(func() { ran = append(ran, "second") })
	s.endServerContext(context.Background())
	assert.Equal(t, []string{"first", "second", "cancel"}, ran)
}

// TestShutdownHooksAreBoundedByTheShutdownDeadline pins that a hook that never returns does not
// hold the shutdown: the server context is cancelled once the shutdown deadline passes.
func TestShutdownHooksAreBoundedByTheShutdownDeadline(t *testing.T) {
	prevLogger := logger
	logger = noopTestLogger{}
	defer func() { logger = prevLogger }()
	s := &BifrostHTTPServer{}
	cancelled := make(chan struct{})
	s.cancel = func() { close(cancelled) }
	block := make(chan struct{})
	defer close(block)
	s.AddShutdownHook(func() { <-block })
	ctx, cancelDeadline := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelDeadline()
	go s.endServerContext(ctx)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the server context was not cancelled after the shutdown deadline")
	}
}
