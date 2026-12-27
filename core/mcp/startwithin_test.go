package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"
)

// TestStartWithin_AServerThatNeverAnswersFailsTheStart dials an SSE server that takes the request and
// sends nothing back: the start fails once its limit passes, with an error the dial does not retry.
func TestStartWithin_AServerThatNeverAnswersFailsTheStart(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(ts.Close)
	sse, err := transport.NewSSE(ts.URL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sse.Close() })

	done := make(chan error, 1)
	go func() { done <- startWithin(context.Background(), 50*time.Millisecond, sse.Start) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, isTransientError(err))
	case <-time.After(10 * time.Second):
		t.Fatal("the start still waits for the server")
	}
}

// TestStartWithin_AnErrorAfterTheLimitKeepsItsText checks that a start which fails by itself once its
// limit passed returns its own error, which the dial retries as it would have before the limit.
func TestStartWithin_AnErrorAfterTheLimitKeepsItsText(t *testing.T) {
	refused := errors.New("connection refused")
	err := startWithin(context.Background(), 10*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return refused
	})
	require.ErrorIs(t, err, refused)
	require.True(t, isTransientError(err))
}

// TestStartWithin_WhatItStartedOutlivesTheLimit checks that the context a finished start was given stays
// live past the limit, and ends with its parent.
func TestStartWithin_WhatItStartedOutlivesTheLimit(t *testing.T) {
	parent, stop := context.WithCancel(context.Background())
	defer stop()
	var started context.Context
	require.NoError(t, startWithin(parent, 20*time.Millisecond, func(ctx context.Context) error {
		started = ctx
		return nil
	}))
	time.Sleep(60 * time.Millisecond)
	require.NoError(t, started.Err())
	stop()
	require.Error(t, started.Err())
}
