package bifrost

import (
	"context"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// TestDrainAbandonedStream_UnblocksProducer covers the stream the caller never
// receives: the worker's 5s delivery timeout fires, or the client context is
// done, and the stream is dropped.
//
// The provider goroutine on the other end is still sending. GateSendChunk only
// escapes on ctx.Done(), so on the timeout path, where the context is very much
// alive, it blocks forever on a channel nobody reads. It never reaches its
// deferred ReleaseStreamingResponse, so its upstream connection is never
// returned and one slot of MaxConnsPerHost is burned permanently.
func TestDrainAbandonedStream_UnblocksProducer(t *testing.T) {
	t.Parallel()

	// Buffer smaller than the number of chunks, so the producer blocks unless
	// something consumes. This is the provider goroutine's shape.
	stream := make(chan *schemas.BifrostStreamChunk, 2)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer close(stream)
		for range 10 {
			stream <- &schemas.BifrostStreamChunk{}
		}
	}()

	(&Bifrost{}).drainAbandonedStream(nil, stream)

	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("provider goroutine still blocked on an abandoned stream; " +
			"its connection would never be released")
	}
}

// TestDrainAbandonedStream_NilIsSafe guards the delivery path, which can reach
// the abandonment branches with no stream to drain.
func TestDrainAbandonedStream_NilIsSafe(t *testing.T) {
	t.Parallel()
	(&Bifrost{}).drainAbandonedStream(nil, nil)
}

// abandonedUpstreamProvider is a schemas.Provider whose ChatCompletion ignores the
// request context: it parks until the test releases it, then returns a result (or an
// error when fail is set). It models an upstream that completes after the caller has
// gone (#6972). Every other method comes from the embedded real OpenAI provider.
type abandonedUpstreamProvider struct {
	schemas.Provider
	started chan struct{} // one send per ChatCompletion entry
	release chan struct{} // ChatCompletion returns after one receive
	fail    bool
}

func (p *abandonedUpstreamProvider) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.started <- struct{}{}
	<-p.release
	if p.fail {
		return nil, &schemas.BifrostError{
			StatusCode: new(500),
			Error:      &schemas.ErrorField{Message: "upstream failed after the caller left"},
		}
	}
	return &schemas.BifrostChatResponse{
		ID:     "chatcmpl-abandoned",
		Object: "chat.completion",
		Model:  "gpt-4o-mini",
		Choices: []schemas.BifrostResponseChoice{{
			FinishReason: new("stop"),
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
				Message: &schemas.ChatMessage{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentStr: new("ok")},
				},
			},
		}},
		Usage: &schemas.BifrostLLMUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}, nil
}

// terminalHookCounter counts PostLLMHook invocations, split by result vs error, so a
// test can assert that every abandoned request was billed exactly once. Error
// messages are kept so a test can assert WHICH error was billed, not just that one
// was: the worker's shutdown drain also bills abandoned messages, and a test that
// only counts could be satisfied by that path instead of the one under test.
type terminalHookCounter struct {
	pre     atomic.Int64
	results atomic.Int64
	errors  atomic.Int64

	mu       sync.Mutex
	errorMsg []string
}

// errorMessages returns a copy of every billed error message, in hook order.
func (c *terminalHookCounter) errorMessages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.errorMsg...)
}

func (c *terminalHookCounter) GetName() string { return "terminal-hook-counter" }
func (c *terminalHookCounter) Cleanup() error  { return nil }
func (c *terminalHookCounter) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}
func (c *terminalHookCounter) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	c.pre.Add(1)
	return req, nil, nil
}
func (c *terminalHookCounter) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if bifrostErr != nil {
		if bifrostErr.Error != nil {
			c.mu.Lock()
			c.errorMsg = append(c.errorMsg, bifrostErr.Error.Message)
			c.mu.Unlock()
		}
		c.errors.Add(1)
	} else {
		c.results.Add(1)
	}
	return resp, bifrostErr, nil
}

// runAbandonedRequests drives the real requestWorker with an upstream that finishes
// after the caller has gone. Each iteration: enqueue, wait for the upstream call to
// start, cancel and abandon the handoff exactly as tryRequest does on ctx.Done, then
// release the upstream. Without the handoff claim the worker's delivery select has
// both a ready send (cap-1 channel, drained on acquire) and a ready ctx.Done(); Go
// picks uniformly among ready cases, so n iterations expose that with probability
// 1 - 2^-n.
func runAbandonedRequests(t *testing.T, n int, fail bool, tracerOverride ...schemas.Tracer) *terminalHookCounter {
	t.Helper()

	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, n)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID:     "abandoned-key",
		Value:  *schemas.NewSecretVar("sk-test"),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{counter},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider: %v", err)
	}
	cfg.NetworkConfig.MaxRetries = 0

	upstream := &abandonedUpstreamProvider{
		Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()),
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		fail:     fail,
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, n), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	for i := 0; i < n; i++ {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		// tryRequest stamps the tracer before enqueue; the retry loop refuses a context without one.
		tracer := client.getTracer()
		if len(tracerOverride) > 0 && tracerOverride[0] != nil {
			tracer = tracerOverride[0]
		}
		ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
		// A real request always carries one, and trace completion needs it.
		ctx.SetValue(schemas.BifrostContextKeyTraceID, tracer.CreateTrace(""))
		msg := client.getChannelMessage(schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o-mini",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: new("hi")},
				}},
			},
		})
		msg.Context = ctx
		msg.prePlugins = []schemas.LLMPlugin{counter}
		pq.queue <- msg

		select {
		case <-upstream.started: // the upstream call is in flight
		case e := <-msg.Err:
			t.Fatalf("iteration %d: worker replied with error before the provider: %+v / %+v", i, e, e.Error)
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: worker never reached the provider", i)
		}
		cancel() // the caller disconnects...
		// ...and tryRequest's ctx.Done branch abandons the handoff. The upstream is
		// still parked, so the worker cannot have claimed yet.
		if !msg.abandonDelivery() {
			t.Fatalf("iteration %d: worker claimed delivery before the caller left", i)
		}
		upstream.release <- struct{}{} // the upstream completes anyway
	}
	pq.signalClosing()
	wg.Wait() // every delivery is synchronous inside the worker loop
	return counter
}

// TestRequestWorkerBillsEveryAbandonedResult locks #6972 on the success-delivery path:
// a caller that disconnected must still get its completed upstream result billed and
// logged exactly once. Without a ctx check before the delivery select, roughly half of
// these sends win the race into a buffer nobody reads and the terminal hooks never run.
func TestRequestWorkerBillsEveryAbandonedResult(t *testing.T) {
	const n = 64
	c := runAbandonedRequests(t, n, false)
	if got := c.results.Load(); got != n {
		t.Fatalf("PostLLMHook ran for %d of %d abandoned results; every completed upstream call must be billed once", got, n)
	}
	if got := c.errors.Load(); got != 0 {
		t.Fatalf("PostLLMHook saw %d errors for successful upstream calls, want 0", got)
	}
}

// TestRequestWorkerBillsEveryAbandonedError is the same contract on the error-delivery
// path, which is the common production path once the transport cancels the context on
// a client socket close: the upstream call is cut with a 499 and that error must still
// reach the terminal hooks exactly once.
func TestRequestWorkerBillsEveryAbandonedError(t *testing.T) {
	const n = 64
	c := runAbandonedRequests(t, n, true)
	if got := c.errors.Load(); got != n {
		t.Fatalf("PostLLMHook ran for %d of %d abandoned errors; every failed upstream call must be logged once", got, n)
	}
	if got := c.results.Load(); got != 0 {
		t.Fatalf("PostLLMHook saw %d results for failed upstream calls, want 0", got)
	}
}

// TestRequestWorkerDeliversWhenCallerClaimsLate pins the other order of the handoff:
// the worker claims delivery first, so a caller whose context ends afterwards must
// receive the value itself (tryRequest does exactly that) and the worker must not
// bill it. Otherwise a disconnect landing between the worker's claim and its send
// would be billed twice or not at all.
func TestRequestWorkerDeliversWhenCallerClaimsLate(t *testing.T) {
	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{counter},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	upstream := &abandonedUpstreamProvider{
		Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()),
		started:  make(chan struct{}), release: make(chan struct{}),
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyTracer, client.getTracer())
	msg := client.getChannelMessage(schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}},
	})
	msg.Context = ctx
	msg.prePlugins = []schemas.LLMPlugin{counter}
	pq.queue <- msg
	<-upstream.started
	upstream.release <- struct{}{}

	// The caller is still listening: the worker claims and delivers.
	select {
	case got := <-msg.Response:
		if got == nil {
			t.Fatal("worker delivered a nil result")
		}
	case e := <-msg.Err:
		t.Fatalf("worker delivered an error: %+v", e.Error)
	case <-time.After(5 * time.Second):
		t.Fatal("worker never delivered the result")
	}
	// A late ctx.Done in tryRequest must lose the handoff and receive instead.
	cancel()
	if msg.abandonDelivery() {
		t.Fatal("caller abandoned a message the worker had already claimed")
	}
	pq.signalClosing()
	wg.Wait()
	if got := counter.results.Load() + counter.errors.Load(); got != 0 {
		t.Fatalf("worker ran terminal hooks %d times for a delivered result; the caller owns that", got)
	}
}

// runClaimedDeliveriesWithDeadCaller drives the real requestWorker into the third
// handoff interleaving (#7308): the worker claims delivery FIRST and the caller's
// context is already done when the delivery select runs. tryRequest models this
// caller exactly: its ctx.Done branch loses the abandon CAS and then commits to an
// inner receive with no ctx escape (core/bifrost.go tryRequest ctx.Done branch), so
// the worker's claimed send must be unconditional. A ctx.Done arm in that select is
// a uniform coin flip against the always-ready cap-1 send: n iterations expose a
// discarded value, and the caller it strands, with probability 1 - 2^-n.
func runClaimedDeliveriesWithDeadCaller(t *testing.T, n int, fail bool) {
	t.Helper()

	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, n)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID:     "claimed-key",
		Value:  *schemas.NewSecretVar("sk-test"),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{counter},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)

	cfg, err := account.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider: %v", err)
	}
	cfg.NetworkConfig.MaxRetries = 0

	upstream := &abandonedUpstreamProvider{
		Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()),
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		fail:     fail,
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, n), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	for i := 0; i < n; i++ {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		ctx.SetValue(schemas.BifrostContextKeyTracer, client.getTracer())
		msg := client.getChannelMessage(schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o-mini",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: new("hi")},
				}},
			},
		})
		msg.Context = ctx
		msg.prePlugins = []schemas.LLMPlugin{counter}
		pq.queue <- msg

		select {
		case <-upstream.started: // the upstream call is in flight; the worker cannot have claimed yet
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: worker never reached the provider", i)
		}
		cancel()                       // the caller's context ends...
		upstream.release <- struct{}{} // ...and the upstream completes at that same instant

		// The caller has NOT abandoned: this models tryRequest losing the CAS race.
		// Wait until the worker's claim lands so every iteration deterministically
		// enters the claimed-send window with a dead context.
		deadline := time.Now().Add(5 * time.Second)
		for msg.handoff.Load() == handoffOpen {
			if time.Now().After(deadline) {
				t.Fatalf("iteration %d: worker never claimed delivery", i)
			}
			time.Sleep(50 * time.Microsecond)
		}
		if msg.abandonDelivery() {
			t.Fatalf("iteration %d: caller abandoned a message the worker had claimed", i)
		}

		// Commit to the receive exactly as tryRequest does after a failed abandon:
		// an inner select over Response/Err with no ctx arm. The timeout stands in
		// for the goroutine that production leaks permanently.
		select {
		case got := <-msg.Response:
			if fail {
				t.Fatalf("iteration %d: got a result from a failing upstream: %+v", i, got)
			}
			client.releaseChannelMessage(msg)
		case e := <-msg.Err:
			if !fail {
				t.Fatalf("iteration %d: got an error from a succeeding upstream: %+v", i, e.Error)
			}
			client.releaseChannelMessage(msg)
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d: worker claimed delivery, then discarded the value; "+
				"the committed caller would block forever (#7308)", i)
		}
	}
	pq.signalClosing()
	wg.Wait()
	if got := counter.results.Load() + counter.errors.Load(); got != 0 {
		t.Fatalf("worker ran terminal hooks %d times for claimed deliveries; the caller owns those", got)
	}
}

// TestRequestWorkerDeliversClaimedResultAfterCallerCtxEnds pins #7308 on the result
// path (core/bifrost.go requestWorker claimed result send): once the worker claims,
// the caller is committed and the send must be unconditional even though ctx.Done()
// is also ready.
func TestRequestWorkerDeliversClaimedResultAfterCallerCtxEnds(t *testing.T) {
	runClaimedDeliveriesWithDeadCaller(t, 24, false)
}

// TestRequestWorkerDeliversClaimedErrorAfterCallerCtxEnds is the same contract on
// the error path, the common production shape once the transport cancels the
// context on a client socket close and the provider returns its terminal error in
// that same window.
func TestRequestWorkerDeliversClaimedErrorAfterCallerCtxEnds(t *testing.T) {
	runClaimedDeliveriesWithDeadCaller(t, 24, true)
}

// TestChannelMessageHandoffIsExclusive pins the claim/abandon state machine: exactly
// one side wins, and a fresh message from the pool starts open again.
func TestChannelMessageHandoffIsExclusive(t *testing.T) {
	t.Parallel()
	m := &ChannelMessage{}
	if !m.claimDelivery() || m.abandonDelivery() || m.claimDelivery() {
		t.Fatal("claim must win once and block a later abandon or second claim")
	}
	m = &ChannelMessage{}
	if !m.abandonDelivery() || m.claimDelivery() || m.abandonDelivery() {
		t.Fatal("abandon must win once and block a later claim or second abandon")
	}
	b := &Bifrost{}
	b.responseChannelPool = sync.Pool{New: func() any { return make(chan *schemas.BifrostResponse, 1) }}
	b.errorChannelPool = sync.Pool{New: func() any { return make(chan schemas.BifrostError, 1) }}
	b.responseStreamPool = sync.Pool{New: func() any { return make(chan chan *schemas.BifrostStreamChunk, 1) }}
	b.channelMessagePool = sync.Pool{New: func() any { return &ChannelMessage{} }}
	msg := b.getChannelMessage(schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest})
	msg.abandonDelivery()
	b.releaseChannelMessage(msg)
	reused := b.getChannelMessage(schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest})
	if !reused.claimDelivery() {
		t.Fatal("a pooled message must come back with an open handoff")
	}
}

// TestRequestWorkerBillsAbandonedKeySelectionError covers the errors the worker
// produces before any provider call (here: no key serves the model). They are
// sent on the same channel as terminal errors and must obey the same ownership
// rule: a caller that already abandoned the handoff gets its terminal post-hooks
// run by the worker instead of a send into a buffer nobody reads.
func TestRequestWorkerBillsAbandonedKeySelectionError(t *testing.T) {
	const n = 8
	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, n)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "other", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"some-other-model"}, Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{counter},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	upstream := &abandonedUpstreamProvider{
		Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()),
		started:  make(chan struct{}, n), release: make(chan struct{}, n),
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, n), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)

	for i := 0; i < n; i++ {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		ctx.SetValue(schemas.BifrostContextKeyTracer, client.getTracer())
		msg := client.getChannelMessage(schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}},
		})
		msg.Context = ctx
		msg.prePlugins = []schemas.LLMPlugin{counter}
		// The caller has already left by the time the worker dequeues.
		cancel()
		if !msg.abandonDelivery() {
			t.Fatalf("iteration %d: message claimed before it was even enqueued", i)
		}
		pq.queue <- msg
	}
	// Wait for every message to be billed BEFORE signalling shutdown. The worker's
	// dequeue select picks uniformly between a ready queue and a closed done channel,
	// so closing early would let the shutdown drain bill some messages with
	// "provider is shutting down" instead of the key-selection error under test.
	deadline := time.Now().Add(5 * time.Second)
	for counter.errors.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d abandoned key-selection errors were billed within 5s", counter.errors.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
	pq.signalClosing()
	wg.Wait()
	if len(upstream.started) != 0 {
		t.Fatalf("provider was called %d times although no key serves the model", len(upstream.started))
	}
	if got := counter.errors.Load(); got != n {
		t.Fatalf("PostLLMHook ran for %d of %d abandoned key-selection errors; each must be logged once", got, n)
	}
	for i, msg := range counter.errorMessages() {
		if !strings.Contains(msg, "no keys found that support model: gpt-4o-mini") {
			t.Fatalf("billed error %d is %q, want the key-selection error", i, msg)
		}
	}
}

// A caller that disconnects leaves its worker still writing the response attributes and
// plugin logs, so the transport defers completion and the worker must complete the trace
// itself. Without this every abandoned request exports a trace missing its cost and model.
func TestRequestWorkerCompletesEveryAbandonedTrace(t *testing.T) {
	const n = 64
	tracer := newRecordingTracer()
	runAbandonedRequests(t, n, false, tracer)

	if got := tracer.deferred.Load(); got != n {
		t.Errorf("completion deferred for %d of %d abandoned requests; the transport would flush an incomplete trace for the rest", got, n)
	}
	if got := tracer.completed.Load(); got != n {
		t.Errorf("worker completed %d of %d abandoned traces; the rest are never exported", got, n)
	}
	if got := tracer.cleared.Load(); got != n {
		t.Errorf("deferral marker cleared %d of %d times; leftovers would strand later traces", got, n)
	}
}

type abandonedTimingTracer struct {
	*recordingTracer
	exported chan map[string]any
}

func (r *abandonedTimingTracer) CompleteAndFlushTrace(traceID string) {
	r.mu.Lock()
	attrs := maps.Clone(r.attrs)
	r.mu.Unlock()
	r.recordingTracer.CompleteAndFlushTrace(traceID)
	select {
	case r.exported <- attrs:
	default:
	}
}

const abandonedTimingModel = "claude-sonnet-4-6"

type abandonedTimingProvider struct {
	*abandonedUpstreamProvider
	stream chan *schemas.BifrostStreamChunk
}

func (p *abandonedTimingProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	response, requestErr := p.abandonedUpstreamProvider.ChatCompletion(ctx, key, req)
	schemas.AddUpstreamLatency(ctx, 5*time.Second)
	return response, requestErr
}

func (p *abandonedTimingProvider) ChatCompletionStream(ctx *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, _ *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	// A previous attempt can publish partial timing before startup is cancelled.
	schemas.AddStreamParse(ctx, time.Millisecond)
	ctx.StampStreamOverhead()
	p.started <- struct{}{}
	<-p.release
	if p.stream != nil {
		return p.stream, nil
	}
	recordAbandonedStreamTail(ctx)
	return nil, newBifrostCtxDoneError(ctx, "before the first stream chunk")
}

func recordAbandonedStreamTail(ctx *schemas.BifrostContext) {
	schemas.AddUpstreamLatency(ctx, 5*time.Second)
	schemas.AddStreamParse(ctx, 4*time.Millisecond)
	schemas.AddStreamConvert(ctx, 2*time.Millisecond)
	schemas.AddStreamBackpressure(ctx, 3*time.Millisecond)
}

func abandonedTimingRequest() *schemas.BifrostChatRequest {
	req := chatRequest()
	req.Provider = schemas.Anthropic
	req.Model = abandonedTimingModel
	return req
}

func startAbandonedTimingWorker(t testing.TB, tracer schemas.Tracer, stream chan *schemas.BifrostStreamChunk, fail bool) (*Bifrost, <-chan struct{}, func(), func() <-chan struct{}) {
	t.Helper()
	account := NewMockAccount()
	account.AddProvider(schemas.Anthropic, 1, 1)
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{{
		ID: "test-key", Value: *schemas.NewSecretVar("sk-test"),
		Models: schemas.WhiteList{abandonedTimingModel}, Weight: 1,
	}})
	logger := NewNoOpLogger()
	client, err := Init(t.Context(), schemas.BifrostConfig{Account: account, Logger: logger, Tracer: tracer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Shutdown)
	originalQueue, err := client.getProviderQueue(schemas.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := account.GetConfigForProvider(schemas.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	provider := &abandonedTimingProvider{
		abandonedUpstreamProvider: &abandonedUpstreamProvider{
			Provider: anthropic.NewAnthropicProvider(cfg, logger),
			started:  make(chan struct{}, 1),
			release:  make(chan struct{}),
			fail:     fail,
		},
		stream: stream,
	}
	queue := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	client.requestQueues.Store(schemas.Anthropic, queue)
	var workers sync.WaitGroup
	workers.Add(1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		client.requestWorker(provider, cfg, queue, &workers)
	}()
	release := sync.OnceFunc(func() { close(provider.release) })
	stopWorker := func() <-chan struct{} {
		queue.signalClosing()
		return stopped
	}
	t.Cleanup(func() {
		release()
		<-stopWorker()
		client.requestQueues.Store(schemas.Anthropic, originalQueue)
	})
	return client, provider.started, release, stopWorker
}

func TestAbandonedSDKRequestExportsWorkerTiming(t *testing.T) {
	for _, tc := range []struct {
		name      string
		streaming bool
		drains    bool
		fail      bool
	}{
		{name: "unary"},
		{name: "unary_provider_error", fail: true},
		{name: "stream_before_first_chunk", streaming: true},
		{name: "stream_drained_after_cancellation", streaming: true, drains: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stream chan *schemas.BifrostStreamChunk
				var closeStream func()
				if tc.drains {
					// A buffered first chunk wins over cancellation in the generic first-chunk check.
					stream = make(chan *schemas.BifrostStreamChunk, 1)
					stream <- &schemas.BifrostStreamChunk{}
					closeStream = sync.OnceFunc(func() { close(stream) })
					defer closeStream()
				}
				// The recording tracer inherits a no-op AwaitTransportHandoff.
				tracer := &abandonedTimingTracer{recordingTracer: newRecordingTracer(), exported: make(chan map[string]any, 1)}
				client, started, release, stopWorker := startAbandonedTimingWorker(t, tracer, stream, tc.fail)

				ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
				defer cancel()
				ctx.SetValue(schemas.BifrostContextKeyTraceID, tracer.CreateTrace(""))
				if !tc.streaming {
					// A reused context can still hold measurements from an earlier stream.
					ctx.ResetStreamOverhead()
					schemas.AddStreamParse(ctx, time.Millisecond)
				}
				returned := make(chan *schemas.BifrostError, 1)
				go func() {
					req := abandonedTimingRequest()
					if tc.streaming {
						_, requestErr := client.ChatCompletionStreamRequest(ctx, req)
						returned <- requestErr
						return
					}
					_, requestErr := client.ChatCompletionRequest(ctx, req)
					returned <- requestErr
				}()
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("provider did not start")
				}
				cancel()
				select {
				case requestErr := <-returned:
					if requestErr == nil || requestErr.StatusCode == nil || *requestErr.StatusCode != 499 {
						t.Fatalf("expected 499 while provider still parked, got %v", requestErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("caller did not return on cancellation")
				}
				if value, ok := tracer.get(schemas.AttrBifrostUpstreamDurationMs); ok {
					t.Errorf("abandoned caller wrote upstream latency = %v ms", value)
				}

				release()
				if tc.drains {
					stopped := stopWorker()
					synctest.Wait()
					select {
					case <-stopped:
					default:
						t.Fatal("worker did not hand off the open stream to the drainer")
					}
					select {
					case <-tracer.exported:
						t.Fatal("worker exported timing before the provider stream closed")
					default:
					}
					recordAbandonedStreamTail(ctx)
					closeStream()
				}

				var attrs map[string]any
				select {
				case attrs = <-tracer.exported:
				case <-time.After(5 * time.Second):
					t.Fatal("worker did not export the trace")
				}
				if value := attrs[schemas.AttrBifrostUpstreamDurationMs]; value != float64(5000) {
					t.Errorf("upstream latency at export = %v, want 5000 ms", value)
				}
				for _, timing := range []struct {
					attribute string
					want      float64
				}{
					{schemas.AttrBifrostStreamParseMs, 5},
					{schemas.AttrBifrostStreamConvertMs, 2},
					{schemas.AttrBifrostStreamBackpressureMs, 3},
				} {
					value, ok := attrs[timing.attribute]
					if tc.streaming && value != timing.want {
						t.Errorf("%s at export = %v, want %v ms", timing.attribute, value, timing.want)
					}
					if !tc.streaming && ok {
						t.Errorf("unary trace contains %s = %v ms", timing.attribute, value)
					}
				}
			})
		})
	}
}

func BenchmarkChatCompletionRequestWithTracing(b *testing.B) {
	tracer := newRecordingTracer()
	client, started, release, _ := startAbandonedTimingWorker(b, tracer, nil, false)
	release()

	parent := b.Context()
	traceID := tracer.CreateTrace("")
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
		_, err := client.ChatCompletionRequest(ctx, abandonedTimingRequest())
		ctx.Cancel()
		if err != nil {
			b.Fatal(err)
		}
		<-started
	}
}

// TestDroppedRequestRunsPostHooks pins that a request rejected before it reaches a worker
// (dropExcessRequests on a full queue) still runs the post-hooks its pre-hooks paired with.
// Without them, plugin state opened in PreLLMHook (e.g. bifrost_active_requests) leaks per drop.
func TestDroppedRequestRunsPostHooks(t *testing.T) {
	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{counter}, DropExcessRequests: true,
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)

	// Swap in a full queue with no worker so every enqueue hits the drop branch.
	realPq, err := client.getProviderQueue(schemas.OpenAI)
	if err != nil {
		t.Fatalf("getProviderQueue: %v", err)
	}
	full := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	full.queue <- &ChannelMessage{}
	client.requestQueues.Store(schemas.OpenAI, full)
	t.Cleanup(func() { client.requestQueues.Store(schemas.OpenAI, realPq) })

	newReq := func() *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	}
	assertDropped := func(t *testing.T, bifrostErr *schemas.BifrostError) {
		t.Helper()
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 503 {
			t.Fatalf("want 503 queue-full error, got %+v", bifrostErr)
		}
	}

	const n = 5
	for range n {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, bifrostErr := client.ChatCompletionRequest(ctx, newReq())
		assertDropped(t, bifrostErr)
	}
	for range n {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, newReq())
		if stream != nil {
			t.Fatal("dropped stream request returned a stream")
		}
		assertDropped(t, bifrostErr)
	}

	if pre, post := counter.pre.Load(), counter.errors.Load()+counter.results.Load(); pre != 2*n || post != pre {
		t.Fatalf("PreLLMHook ran %d times, PostLLMHook %d; every dropped request must run its post-hooks", pre, post)
	}
	for _, msg := range counter.errorMessages() {
		if !strings.Contains(msg, "queue is full") {
			t.Fatalf("PostLLMHook saw %q, want the queue-full error", msg)
		}
	}
}

// slowFirstByteStreamProvider parks each stream call until the test releases it, modelling
// an upstream that has not sent its headers when the client disconnects. It then fails the
// call (fail) or opens a stream whose goroutine ends the request for plugins once drained.
type slowFirstByteStreamProvider struct {
	schemas.Provider
	started chan struct{}
	release chan struct{}
	fail    bool
}

func (p *slowFirstByteStreamProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return p.stream(ctx, postHookRunner, postHookSpanFinalizer)
}

func (p *slowFirstByteStreamProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return p.stream(ctx, postHookRunner, postHookSpanFinalizer)
}

func (p *slowFirstByteStreamProvider) stream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context)) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.started <- struct{}{}
	<-p.release
	if p.fail {
		return nil, &schemas.BifrostError{StatusCode: new(499), Error: &schemas.ErrorField{Message: "upstream cancelled before headers"}}
	}
	stream := make(chan *schemas.BifrostStreamChunk)
	go func() {
		defer postHookSpanFinalizer(ctx)
		defer close(stream)
		stream <- &schemas.BifrostStreamChunk{} // blocks until someone reads the stream
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		postHookRunner(ctx, nil, &schemas.BifrostError{StatusCode: new(499), Error: &schemas.ErrorField{Message: "stream cancelled"}})
	}()
	return stream, nil
}

// TestStreamCancelledBeforeFirstByteRunsPostHooks pins that a stream whose client leaves
// before the upstream answers still runs the post-hooks its pre-hooks paired with, whether
// the upstream then fails or opens a stream. Without them, state opened in PreLLMHook
// (bifrost_active_requests, pending log rows) leaks once per disconnect.
func TestStreamCancelledBeforeFirstByteRunsPostHooks(t *testing.T) {
	chatReq := func() *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	}
	responsesReq := func() *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
			Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}}}
	}
	for _, tc := range []struct {
		name string
		fail bool
		call func(*Bifrost, *schemas.BifrostContext) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError)
	}{
		{"chat_upstream_fails", true, func(c *Bifrost, ctx *schemas.BifrostContext) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return c.ChatCompletionStreamRequest(ctx, chatReq())
		}},
		{"responses_upstream_fails", true, func(c *Bifrost, ctx *schemas.BifrostContext) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return c.ResponsesStreamRequest(ctx, responsesReq())
		}},
		// The *_upstream_streams cases also pass on the old code; they guard the new claim-or-drain handoff.
		{"chat_upstream_streams", false, func(c *Bifrost, ctx *schemas.BifrostContext) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return c.ChatCompletionStreamRequest(ctx, chatReq())
		}},
		{"responses_upstream_streams", false, func(c *Bifrost, ctx *schemas.BifrostContext) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			return c.ResponsesStreamRequest(ctx, responsesReq())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const n = 16
			counter := &terminalHookCounter{}
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
				ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
			}})
			client, err := Init(context.Background(), schemas.BifrostConfig{
				Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{counter},
			})
			if err != nil {
				t.Fatalf("Init failed: %v", err)
			}
			t.Cleanup(client.Shutdown)
			cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
			cfg.NetworkConfig.MaxRetries = 0
			upstream := &slowFirstByteStreamProvider{
				Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger()),
				started:  make(chan struct{}), release: make(chan struct{}), fail: tc.fail,
			}
			// Route the public API through a worker serving the parked provider.
			realPq, err := client.getProviderQueue(schemas.OpenAI)
			if err != nil {
				t.Fatalf("getProviderQueue: %v", err)
			}
			pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
			client.requestQueues.Store(schemas.OpenAI, pq)
			t.Cleanup(func() { client.requestQueues.Store(schemas.OpenAI, realPq) })
			var wg sync.WaitGroup
			wg.Add(1)
			go client.requestWorker(upstream, cfg, pq, &wg)

			for i := range n {
				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				returned := make(chan *schemas.BifrostError, 1)
				go func() {
					stream, bifrostErr := tc.call(client, ctx)
					if stream != nil {
						t.Errorf("iteration %d: a cancelled caller got a stream", i)
					}
					returned <- bifrostErr
				}()
				select {
				case <-upstream.started:
				case <-time.After(5 * time.Second):
					t.Fatalf("iteration %d: worker never reached the provider", i)
				}
				cancel() // the client disconnects before the first byte
				select {
				case bifrostErr := <-returned:
					if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 499 {
						t.Fatalf("iteration %d: want a 499 for the cancelled caller, got %+v", i, bifrostErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("iteration %d: caller did not return on cancel", i)
				}
				upstream.release <- struct{}{} // the upstream answers after the caller left
			}

			deadline := time.Now().Add(5 * time.Second)
			for counter.errors.Load()+counter.results.Load() < n && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			pq.signalClosing()
			wg.Wait()
			if pre, post := counter.pre.Load(), counter.errors.Load()+counter.results.Load(); pre != n || post != n {
				t.Fatalf("PreLLMHook ran %d times, PostLLMHook %d; want %d each", pre, post, n)
			}
		})
	}
}

// TestAbandonedRequestFinishesOnThePluginsItStartedWith pins the same pairing for a request whose
// caller has left: the worker ends it for the plugins that saw it start, though the plugin list
// changed while the upstream still held the call.
func TestAbandonedRequestFinishesOnThePluginsItStartedWith(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stream, fail bool
	}{
		{name: "unary reply"},
		{name: "unary error", fail: true},
		{name: "stream error", stream: true, fail: true},
		{name: "stream opened", stream: true, fail: false},
	} {
		for _, change := range pluginChanges {
			t.Run(tc.name+"/"+change.name, func(t *testing.T) {
				order := &hookOrder{}
				account := oneWorkerOpenAIAccount("", 0)
				client := newStreamTestClient(t, account, newOrderedPlugin("a", "a", order), newOrderedPlugin("b", "b", order), newOrderedPlugin("c", "c", order))
				cfg, err := account.GetConfigForProvider(schemas.OpenAI)
				if err != nil {
					t.Fatalf("GetConfigForProvider: %v", err)
				}
				started, release := make(chan struct{}), make(chan struct{})
				var releaseOnce sync.Once
				base := openai.NewOpenAIProvider(cfg, NewNoOpLogger())
				var upstream schemas.Provider = &abandonedUpstreamProvider{Provider: base, started: started, release: release, fail: tc.fail}
				if tc.stream {
					upstream = &slowFirstByteStreamProvider{Provider: base, started: started, release: release, fail: tc.fail}
				}
				realPq, err := client.getProviderQueue(schemas.OpenAI)
				if err != nil {
					t.Fatalf("getProviderQueue: %v", err)
				}
				pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
				client.requestQueues.Store(schemas.OpenAI, pq)
				var wg sync.WaitGroup
				wg.Add(1)
				go client.requestWorker(upstream, cfg, pq, &wg)
				t.Cleanup(func() {
					releaseOnce.Do(func() { close(release) })
					pq.signalClosing()
					wg.Wait()
					client.requestQueues.Store(schemas.OpenAI, realPq)
				})

				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					if tc.stream {
						_, _ = client.ChatCompletionStreamRequest(ctx, chatRequest())
					} else {
						_, _ = client.ChatCompletionRequest(ctx, chatRequest())
					}
				}()
				<-started
				cancel()
				<-returned // the caller has abandoned the message to the worker
				if err := change.apply(client, order); err != nil {
					t.Fatalf("changing the plugins: %v", err)
				}
				releaseOnce.Do(func() { close(release) })
				pq.signalClosing()
				wg.Wait() // the worker runs these hooks itself (or hands off an opened stream to drainAbandonedStream)
				if tc.stream && !tc.fail {
					deadline := time.Now().Add(5 * time.Second)
					for order.terminalCount() < 3 && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
				}
				order.requirePaired(t)
			})
		}
	}
}

// billedStartupErrorStreamProvider opens a stream whose goroutine ends the request for
// plugins with a billed startup error, then sends that error as the first chunk. A billed
// error is not held back, so the provider goroutine runs the terminal post-hooks itself.
type billedStartupErrorStreamProvider struct{ schemas.Provider }

func (p *billedStartupErrorStreamProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	stream := make(chan *schemas.BifrostStreamChunk, 1)
	go func() {
		defer postHookSpanFinalizer(ctx)
		defer close(stream)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		bifrostErr := &schemas.BifrostError{StatusCode: new(500), Error: &schemas.ErrorField{Message: "failed after billing input"}}
		bifrostErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{PromptTokens: 5, TotalTokens: 5}
		_, bifrostErr = postHookRunner(ctx, nil, bifrostErr)
		stream <- &schemas.BifrostStreamChunk{BifrostError: bifrostErr}
	}()
	return stream, nil
}

// TestClaimedStreamErrorAlreadyEndedRunsPostHooksOnce pins that a stream error the provider
// goroutine already ended for plugins is not ended again by the caller when the worker wins
// the handoff claim and delivers it.
func TestClaimedStreamErrorAlreadyEndedRunsPostHooksOnce(t *testing.T) {
	counter := &terminalHookCounter{}
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
	}})
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{counter},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	realPq, err := client.getProviderQueue(schemas.OpenAI)
	if err != nil {
		t.Fatalf("getProviderQueue: %v", err)
	}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	client.requestQueues.Store(schemas.OpenAI, pq)
	t.Cleanup(func() { client.requestQueues.Store(schemas.OpenAI, realPq) })
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(&billedStartupErrorStreamProvider{Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger())}, cfg, pq, &wg)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}})
	if stream != nil || bifrostErr == nil {
		t.Fatalf("want the billed startup error, got stream=%v err=%+v", stream, bifrostErr)
	}
	pq.signalClosing()
	wg.Wait()
	if pre, post := counter.pre.Load(), counter.errors.Load()+counter.results.Load(); pre != 1 || post != 1 {
		t.Fatalf("PreLLMHook ran %d times, PostLLMHook %d; want 1 each", pre, post)
	}
}

// instantStreamProvider answers ChatCompletionStream with an already-closed
// stream, so a benchmark measures the worker's per-attempt setup and nothing else.
type instantStreamProvider struct{ schemas.Provider }

func (p *instantStreamProvider) ChatCompletionStream(ctx *schemas.BifrostContext, _ schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, _ *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	stream := make(chan *schemas.BifrostStreamChunk)
	close(stream)
	// A completed provider stream releases the attempt's plugin pipeline through this.
	postHookSpanFinalizer(ctx)
	return stream, nil
}

// BenchmarkRequestWorkerStreamAttempt drives one stream attempt through the real
// requestWorker: dequeue, key selection, post-hook runner setup and stream handoff.
func BenchmarkRequestWorkerStreamAttempt(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100}})
	client, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if err != nil {
		b.Fatalf("Init failed: %v", err)
	}
	b.Cleanup(client.Shutdown)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	upstream := &instantStreamProvider{Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger())}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)
	request := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	tracer := client.getTracer()
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
		msg := client.getChannelMessage(schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: request})
		msg.Context = ctx
		pq.queue <- msg
		select {
		case stream := <-msg.ResponseStream:
			for range stream {
			}
		case e := <-msg.Err:
			b.Fatalf("stream attempt failed: %+v", e.Error)
		}
		client.releaseChannelMessage(msg)
	}
	pq.signalClosing()
	wg.Wait()
}

// BenchmarkRequestWorkerStreamAttemptWithPlugins measures the stream worker path
// with populated LLM plugins and a terminal post-hook invocation per attempt.
func BenchmarkRequestWorkerStreamAttemptWithPlugins(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{ID: "k", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100}})
	plugins := []schemas.LLMPlugin{
		&fakeRoutingPlugin{name: "p1"},
		&fakeRoutingPlugin{name: "p2"},
		&fakeRoutingPlugin{name: "p3"},
	}
	client, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger(), LLMPlugins: plugins})
	if err != nil {
		b.Fatalf("Init failed: %v", err)
	}
	b.Cleanup(client.Shutdown)
	cfg, _ := account.GetConfigForProvider(schemas.OpenAI)
	cfg.NetworkConfig.MaxRetries = 0
	upstream := &instantStreamProvider{Provider: openai.NewOpenAIProvider(cfg, NewNoOpLogger())}
	pq := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go client.requestWorker(upstream, cfg, pq, &wg)
	request := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	tracer := client.getTracer()
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
		msg := client.getChannelMessage(schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: request})
		msg.Context = ctx
		msg.prePlugins = plugins
		pq.queue <- msg
		select {
		case stream := <-msg.ResponseStream:
			for range stream {
			}
		case e := <-msg.Err:
			b.Fatalf("stream attempt failed: %+v", e.Error)
		}
		client.releaseChannelMessage(msg)
	}
	pq.signalClosing()
	wg.Wait()
}
