package tracing

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/streamusage"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet/datasheettest"
	"github.com/stretchr/testify/require"
)

type testRealtimeObservabilityPlugin struct {
	injected        chan *schemas.Trace
	injectedPayload chan string
}

func (p *testRealtimeObservabilityPlugin) GetName() string { return "test-observability" }
func (p *testRealtimeObservabilityPlugin) Cleanup() error  { return nil }
func (p *testRealtimeObservabilityPlugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}
func (p *testRealtimeObservabilityPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *testRealtimeObservabilityPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}
func (p *testRealtimeObservabilityPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	if p.injectedPayload != nil {
		serialized, err := sonic.MarshalString(trace)
		if err != nil {
			return err
		}
		p.injectedPayload <- serialized
		return nil
	}
	if trace == nil {
		p.injected <- nil
		return nil
	}
	// SnapshotForExport, not `*trace`: Trace carries a sync.Mutex, so a struct
	// copy duplicates the lock (go vet: "assignment copies lock value") and
	// still shares the Spans slice and attribute maps with the original. The
	// helper takes the lock and deep-copies spans and maps, which is what a
	// snapshot handed across a channel actually needs.
	p.injected <- trace.SnapshotForExport()
	return nil
}

func TestTracer_CompleteAndFlushTraceInjectsObservabilityPlugins(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	plugin := &testRealtimeObservabilityPlugin{
		injected: make(chan *schemas.Trace, 1),
	}

	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)
	tracer.CompleteAndFlushTrace(traceID)

	select {
	case trace := <-plugin.injected:
		if trace == nil || trace.TraceID != traceID {
			t.Fatalf("injected trace = %+v, want trace %q", trace, traceID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for observability inject")
	}

	if got := tracer.store.GetTrace(traceID); got != nil {
		t.Fatalf("trace %q was not released after flush", traceID)
	}
}

// TestTracer_HoldTraceFlush verifies a held trace exports only on its last
// release, with the spans written while it was held, and that a hold never
// strands or duplicates a flush.
func TestTracer_HoldTraceFlush(t *testing.T) {
	newHeldTracer := func(t *testing.T) (*Tracer, *testRealtimeObservabilityPlugin, string) {
		t.Helper()
		store := NewTraceStore(5*time.Minute, nil)
		t.Cleanup(store.Stop)
		tracer := NewTracer(store, nil, nil)
		t.Cleanup(tracer.Stop)
		plugin := &testRealtimeObservabilityPlugin{injected: make(chan *schemas.Trace, 2)}
		tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)
		return tracer, plugin, tracer.CreateTrace("")
	}
	expectInject := func(t *testing.T, plugin *testRealtimeObservabilityPlugin) *schemas.Trace {
		t.Helper()
		select {
		case trace := <-plugin.injected:
			return trace
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for observability inject")
			return nil
		}
	}
	expectNoInject := func(t *testing.T, plugin *testRealtimeObservabilityPlugin) {
		t.Helper()
		select {
		case <-plugin.injected:
			t.Fatal("trace exported while held")
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Run("exports on release with spans written while held", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		release := tracer.HoldTraceFlush(traceID)
		tracer.CompleteAndFlushTrace(traceID)
		expectNoInject(t, plugin)

		ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
		_, handle := tracer.StartSpan(ctx, "late.span", schemas.SpanKindPlugin)
		require.NotNil(t, handle, "held trace must still accept spans")
		tracer.EndSpan(handle, schemas.SpanStatusOk, "")

		release()
		trace := expectInject(t, plugin)
		require.Equal(t, traceID, trace.TraceID)
		require.True(t, slices.ContainsFunc(trace.Spans, func(span *schemas.Span) bool { return span.Name == "late.span" }))
		release()
		expectNoInject(t, plugin)
	})

	t.Run("release before the flush leaves the flush untouched", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		tracer.HoldTraceFlush(traceID)()
		expectNoInject(t, plugin)
		tracer.CompleteAndFlushTrace(traceID)
		expectInject(t, plugin)
	})

	t.Run("flushes after the last of several holds", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		first, second := tracer.HoldTraceFlush(traceID), tracer.HoldTraceFlush(traceID)
		tracer.CompleteAndFlushTrace(traceID)
		first()
		expectNoInject(t, plugin)
		second()
		expectInject(t, plugin)
	})

	t.Run("hold on an ended trace is a no-op", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		tracer.CompleteAndFlushTrace(traceID)
		expectInject(t, plugin)
		tracer.HoldTraceFlush(traceID)()
		_, held := tracer.flushHolds.Load(traceID)
		require.False(t, held)
	})

	t.Run("expiry drops the hold", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		release := tracer.HoldTraceFlush(traceID)
		// The store removes an expired trace before handing it over.
		tracer.FlushExpiredTrace(tracer.store.CompleteTrace(traceID))
		expectInject(t, plugin)
		_, held := tracer.flushHolds.Load(traceID)
		require.False(t, held)
		release()
		expectNoInject(t, plugin)
	})

	t.Run("stop flushes a held trace whose flush was requested", func(t *testing.T) {
		tracer, plugin, traceID := newHeldTracer(t)
		release := tracer.HoldTraceFlush(traceID)
		tracer.CompleteAndFlushTrace(traceID)
		tracer.Stop()
		expectInject(t, plugin)
		release()
		expectNoInject(t, plugin)
	})
}

// TestTracer_TransformPausedStreamBufferForwardsToAccumulator verifies the production tracer exposes the gate transformation capability.
func TestTracer_TransformPausedStreamBufferForwardsToAccumulator(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	const traceID = "trace-transform-paused"
	tracer.PauseStream(traceID)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)

	called := false
	err := ctx.TransformPausedStreamBuffer(func(chunks []*schemas.BifrostStreamChunk) (schemas.PausedStreamBufferTransformResult, error) {
		called = true
		return schemas.PausedStreamBufferTransformResult{Chunks: chunks}, nil
	})
	if err != nil {
		t.Fatalf("TransformPausedStreamBuffer() error = %v", err)
	}
	if !called {
		t.Fatal("TransformPausedStreamBuffer() did not reach the streaming accumulator")
	}
}

func TestTracer_CompleteAndFlushTraceRedactsContentBeforeInject(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	plugin := &testRealtimeObservabilityPlugin{
		injectedPayload: make(chan string, 1),
	}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	// Store replacements before output attributes are populated. This mirrors
	// streaming, where the final accumulated output lands near trace completion.
	tracer.SetTraceRedactionReplacements(traceID, schemas.RedactionPhaseInput, map[string]string{
		"alex@example.com": "[EMAIL-INPUT]",
	})
	tracer.SetTraceRedactionReplacements(traceID, schemas.RedactionPhaseOutput, map[string]string{
		"alex@example.com": "[EMAIL-OUTPUT]",
	})

	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	rootCtx, rootHandle := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	tracer.SetAttribute(rootHandle, schemas.AttrInputMessages, `{"content":"email alex@example.com"}`)
	_, childHandle := tracer.StartSpan(rootCtx, "llm-call", schemas.SpanKindLLMCall)
	tracer.SetAttribute(childHandle, schemas.AttrOutputMessages, `{"content":"reply alex@example.com"}`)
	tracer.SetAttribute(childHandle, schemas.AttrRequestModel, "gpt-4o-mini")

	tracer.CompleteAndFlushTrace(traceID)

	select {
	case payload := <-plugin.injectedPayload:
		if strings.Contains(payload, "alex@example.com") {
			t.Fatalf("injected trace leaked raw content: %s", payload)
		}
		if !strings.Contains(payload, "[EMAIL-INPUT]") {
			t.Fatalf("injected trace missing input redacted placeholder: %s", payload)
		}
		if !strings.Contains(payload, "[EMAIL-OUTPUT]") {
			t.Fatalf("injected trace missing output redacted placeholder: %s", payload)
		}
		if !strings.Contains(payload, "gpt-4o-mini") {
			t.Fatalf("injected trace should retain non-content attributes: %s", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for observability inject")
	}
}

func TestTracer_SetTraceRedactionReplacementsSurvivesLaterObservabilityPlugins(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	tracer.SetTraceRedactionReplacements(traceID, schemas.RedactionPhaseInput, map[string]string{
		"alex@example.com": "[EMAIL-1]",
	})

	plugin := &testRealtimeObservabilityPlugin{
		injectedPayload: make(chan string, 1),
	}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)

	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	_, rootHandle := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	tracer.SetAttribute(rootHandle, schemas.AttrInputMessages, `{"content":"email alex@example.com"}`)
	tracer.CompleteAndFlushTrace(traceID)

	select {
	case payload := <-plugin.injectedPayload:
		if strings.Contains(payload, "alex@example.com") {
			t.Fatalf("trace redaction replacements should survive later observability plugin registration: %s", payload)
		}
		if !strings.Contains(payload, "[EMAIL-1]") {
			t.Fatalf("injected trace missing redacted placeholder: %s", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for observability inject")
	}
}

func TestTracer_StartSpan_RootSpanWithW3CParent(t *testing.T) {
	// This is the key test: verifies that when an incoming request has a W3C traceparent header,
	// the root span in Bifrost correctly links to the upstream service's span.
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	// Simulate incoming W3C traceparent: 00-{traceID}-{parentSpanID}-01
	inheritedTraceID := "69538b980000000079943934f90c1d40"
	externalParentSpanID := "aad09d1659b4c7e3"

	// Create trace with inherited trace ID. The returned value is a unique
	// per-request store key, not the inherited ID (issue #5256) — the W3C ID
	// lives on trace.TraceID for export.
	traceID := tracer.CreateTrace(inheritedTraceID)
	if traceID == inheritedTraceID {
		t.Errorf("CreateTrace() = %q, want a unique store key distinct from the inherited trace ID", traceID)
	}

	// Set up context with trace ID and parent span ID (as middleware would do)
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyParentSpanID, externalParentSpanID)

	// Create root span - this should link to the external parent
	newCtx, handle := tracer.StartSpan(ctx, "bifrost-http-request", schemas.SpanKindHTTPRequest)
	if handle == nil {
		t.Fatal("StartSpan() returned nil handle")
	}

	// Verify the span was created with correct parent
	trace := store.GetTrace(traceID)
	if trace == nil {
		t.Fatal("Trace not found in store")
	}

	if trace.RootSpan == nil {
		t.Fatal("Root span not set on trace")
	}

	// THE CRITICAL CHECK: Root span should have the external parent span ID
	if trace.RootSpan.ParentID != externalParentSpanID {
		t.Errorf("Root span ParentID = %q, want external parent span ID %q", trace.RootSpan.ParentID, externalParentSpanID)
	}

	// The exported W3C trace ID is preserved on both the trace and its spans;
	// only the store key returned by CreateTrace is the per-request handle.
	if trace.TraceID != inheritedTraceID {
		t.Errorf("trace.TraceID = %q, want inherited %q", trace.TraceID, inheritedTraceID)
	}
	if trace.RootSpan.TraceID != inheritedTraceID {
		t.Errorf("Root span TraceID = %q, want inherited %q", trace.RootSpan.TraceID, inheritedTraceID)
	}

	// Verify context has span ID for child span creation
	spanID, ok := newCtx.Value(schemas.BifrostContextKeySpanID).(string)
	if !ok || spanID == "" {
		t.Error("Context should have span ID after StartSpan()")
	}

	if spanID != trace.RootSpan.SpanID {
		t.Errorf("Context span ID = %q, want %q", spanID, trace.RootSpan.SpanID)
	}
}

func TestTracer_StartSpan_RootSpanWithoutW3CParent(t *testing.T) {
	// When there's no incoming W3C context, root span should have no parent
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	// Create new trace (no inherited trace ID)
	traceID := tracer.CreateTrace("")

	// Set up context with only trace ID (no parent span ID)
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)

	// Create root span
	_, handle := tracer.StartSpan(ctx, "local-request", schemas.SpanKindHTTPRequest)
	if handle == nil {
		t.Fatal("StartSpan() returned nil handle")
	}

	trace := store.GetTrace(traceID)
	if trace == nil {
		t.Fatal("Trace not found in store")
	}

	// Root span should have no parent
	if trace.RootSpan.ParentID != "" {
		t.Errorf("Root span ParentID = %q, want empty string (no W3C parent)", trace.RootSpan.ParentID)
	}
}

func TestTracer_StartSpan_ChildSpanLinking(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	inheritedTraceID := "69538b980000000079943934f90c1d40"
	externalParentSpanID := "aad09d1659b4c7e3"

	traceID := tracer.CreateTrace(inheritedTraceID)

	// Set up context with W3C parent span ID
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyParentSpanID, externalParentSpanID)

	// Create root span
	rootCtx, rootHandle := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	if rootHandle == nil {
		t.Fatal("StartSpan() returned nil handle for root span")
	}

	// Create child span using the context from root span
	childCtx, childHandle := tracer.StartSpan(rootCtx, "llm-call", schemas.SpanKindLLMCall)
	if childHandle == nil {
		t.Fatal("StartSpan() returned nil handle for child span")
	}

	trace := store.GetTrace(traceID)

	// Find the child span
	var childSpan *schemas.Span
	for _, span := range trace.Spans {
		if span.Name == "llm-call" {
			childSpan = span
			break
		}
	}

	if childSpan == nil {
		t.Fatal("Child span not found in trace")
	}

	// Child span should have root span as parent (not the external parent)
	if childSpan.ParentID != trace.RootSpan.SpanID {
		t.Errorf("Child span ParentID = %q, want root span ID %q", childSpan.ParentID, trace.RootSpan.SpanID)
	}

	// Create grandchild span
	_, grandchildHandle := tracer.StartSpan(childCtx, "plugin-call", schemas.SpanKindPlugin)
	if grandchildHandle == nil {
		t.Fatal("StartSpan() returned nil handle for grandchild span")
	}

	// Find the grandchild span
	var grandchildSpan *schemas.Span
	for _, span := range trace.Spans {
		if span.Name == "plugin-call" {
			grandchildSpan = span
			break
		}
	}

	if grandchildSpan == nil {
		t.Fatal("Grandchild span not found in trace")
	}

	// Grandchild should have child as parent
	if grandchildSpan.ParentID != childSpan.SpanID {
		t.Errorf("Grandchild span ParentID = %q, want child span ID %q", grandchildSpan.ParentID, childSpan.SpanID)
	}
}

func TestTracer_StartSpan_NoTraceID(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	// Context without trace ID
	ctx := context.Background()

	newCtx, handle := tracer.StartSpan(ctx, "operation", schemas.SpanKindHTTPRequest)
	if handle != nil {
		t.Error("StartSpan() should return nil handle when no trace ID in context")
	}

	// Context should be unchanged
	if newCtx != ctx {
		t.Error("Context should be unchanged when StartSpan() fails")
	}
}

func TestTracer_EndTrace_ReturnsTraceData(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	inheritedTraceID := "69538b980000000079943934f90c1d40"
	externalParentSpanID := "aad09d1659b4c7e3"

	traceID := tracer.CreateTrace(inheritedTraceID)

	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyParentSpanID, externalParentSpanID)

	_, rootHandle := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	tracer.EndSpan(rootHandle, schemas.SpanStatusOk, "")

	trace := tracer.EndTrace(traceID)
	if trace == nil {
		t.Fatal("EndTrace() returned nil")
	}

	if trace.TraceID != inheritedTraceID {
		t.Errorf("trace.TraceID = %q, want %q", trace.TraceID, inheritedTraceID)
	}

	if len(trace.Spans) != 1 {
		t.Errorf("len(trace.Spans) = %d, want 1", len(trace.Spans))
	}

	// Root span should still have external parent
	if trace.RootSpan.ParentID != externalParentSpanID {
		t.Errorf("Root span ParentID = %q, want %q", trace.RootSpan.ParentID, externalParentSpanID)
	}
}

func TestTracer_SetAttribute(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)

	_, handle := tracer.StartSpan(ctx, "operation", schemas.SpanKindHTTPRequest)

	tracer.SetAttribute(handle, "http.method", "POST")
	tracer.SetAttribute(handle, "http.status_code", 200)

	trace := store.GetTrace(traceID)
	span := trace.RootSpan

	if span.Attributes["http.method"] != "POST" {
		t.Errorf("span attribute http.method = %v, want POST", span.Attributes["http.method"])
	}

	if span.Attributes["http.status_code"] != 200 {
		t.Errorf("span attribute http.status_code = %v, want 200", span.Attributes["http.status_code"])
	}
}

// A span opened once its work has finished is backdated to when the work began, so it
// exports with the work's real duration; its end time is left as EndSpan sets it.
func TestTracer_MergeTraceDimensions(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	tracer.SetTraceAttribute(traceID, schemas.TraceAttrDimensions, map[string]string{"team": "header"})
	tracer.MergeTraceDimensions(traceID, map[string]string{"team": "vk", "cost_center": "cc-42"})
	tracer.MergeTraceDimensions("missing-trace", map[string]string{"team": "vk"})

	got := schemas.TraceDimensions(store.GetTrace(traceID).Attributes)
	if got["team"] != "vk" || got["cost_center"] != "cc-42" || len(got) != 2 {
		t.Errorf("dimensions = %v, want team=vk cost_center=cc-42", got)
	}
}

func TestTracer_SetSpanStartTime(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	_, handle := tracer.StartSpan(ctx, "plugin.guard.output", schemas.SpanKindPlugin)

	began := time.Now().Add(-2 * time.Second)
	tracer.SetSpanStartTime(handle, began)
	tracer.SetSpanStartTime(handle, time.Time{})
	tracer.EndSpan(handle, schemas.SpanStatusOk, "")

	span := store.GetTrace(traceID).RootSpan
	if !span.StartTime.Equal(began) {
		t.Errorf("StartTime = %v, want %v (a zero time must not overwrite it)", span.StartTime, began)
	}
	if d := span.EndTime.Sub(span.StartTime); d < 2*time.Second {
		t.Errorf("span duration = %v, want >= 2s", d)
	}
}

// A cancelled stream reaches PopulateLLMResponseAttributes with an accumulated
// response whose usage exists but reads zero (the final usage chunk never
// arrived) and an error carrying the authoritative BilledUsage. The response
// side's zero aggregates must not survive onto the span: PopulateErrorAttributes
// gates its emissions on > 0, so a details-only BilledUsage would otherwise
// leave a false zero in gen_ai.usage.*.
func TestTracer_PopulateLLMResponseAttributesDropsZeroAggregatesWhenBilled(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	_, handle := tracer.StartSpan(ctx, "llm.call", schemas.SpanKindLLMCall)

	resp := &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 0, CompletionTokens: 0, TotalTokens: 0},
		},
	}
	bifrostErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "client cancelled the stream"}}
	bifrostErr.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
	bifrostErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{
		PromptTokensDetails: &schemas.ChatPromptTokensDetails{
			CachedWriteTokenDetails: &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens5m: 120},
		},
	}

	bctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	tracer.PopulateLLMResponseAttributes(bctx, handle, resp, bifrostErr)

	span := store.GetTrace(traceID).RootSpan
	for _, key := range []string{schemas.AttrInputTokens, schemas.AttrOutputTokens, schemas.AttrTotalTokens} {
		if v, ok := span.Attributes[key]; ok {
			t.Errorf("zero-valued response aggregate %s = %v survived onto the billed failed span", key, v)
		}
	}
	if got := span.Attributes[schemas.AttrPromptTokenDetailsCachedWrite5m]; got != 120 {
		t.Errorf("attribute %s = %v, want 120", schemas.AttrPromptTokenDetailsCachedWrite5m, got)
	}
}

func TestTracer_PopulateLLMResponseAttributesRecordsComplexityScore(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceComplexityScore, 0.875)

	_, handle := tracer.StartSpan(ctx, "llm-call", schemas.SpanKindLLMCall)
	tracer.PopulateLLMResponseAttributes(ctx, handle, nil, nil)

	trace := store.GetTrace(traceID)
	require.NotNil(t, trace)
	require.Equal(t, 0.875, trace.RootSpan.Attributes[schemas.AttrBifrostComplexityScore])
}

func TestTracer_GetSpanHandleByID_RootSpan(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)

	rootCtx, rootHandle := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	_, childHandle := tracer.StartSpan(rootCtx, "llm-call", schemas.SpanKindLLMCall)

	tracer.SetAttribute(childHandle, "child.attr", "child-value")

	handle := tracer.GetSpanHandleByID(traceID, nil)
	if handle == nil {
		t.Fatal("GetSpanHandleByID(traceID, nil) returned nil")
	}
	tracer.SetAttribute(handle, "custom.root_attr", "root-value")

	trace := store.GetTrace(traceID)
	if trace.RootSpan.Attributes["custom.root_attr"] != "root-value" {
		t.Fatalf("root span custom attr = %v, want root-value", trace.RootSpan.Attributes["custom.root_attr"])
	}
	if trace.RootSpan.Attributes["child.attr"] != nil {
		t.Fatalf("child attr leaked to root span: %v", trace.RootSpan.Attributes["child.attr"])
	}

	childSpanID := childHandle.(*spanHandle).spanID
	childSpan := trace.GetSpan(childSpanID)
	if childSpan.Attributes["custom.root_attr"] != nil {
		t.Fatalf("root attr leaked to child span: %v", childSpan.Attributes["custom.root_attr"])
	}

	if rootHandle.(*spanHandle).spanID != trace.RootSpan.SpanID {
		t.Fatalf("root handle span ID = %q, want %q", rootHandle.(*spanHandle).spanID, trace.RootSpan.SpanID)
	}
}

func TestTracer_GetSpanHandleByID_ExplicitSpan(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)

	rootCtx, _ := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
	_, childHandle := tracer.StartSpan(rootCtx, "llm-call", schemas.SpanKindLLMCall)
	childSpanID := childHandle.(*spanHandle).spanID

	handle := tracer.GetSpanHandleByID(traceID, &childSpanID)
	if handle == nil {
		t.Fatal("GetSpanHandleByID(traceID, childSpanID) returned nil")
	}
	tracer.SetAttribute(handle, "custom.child_attr", "child-value")

	trace := store.GetTrace(traceID)
	childSpan := trace.GetSpan(childSpanID)
	if childSpan.Attributes["custom.child_attr"] != "child-value" {
		t.Fatalf("child span custom attr = %v, want child-value", childSpan.Attributes["custom.child_attr"])
	}
	if trace.RootSpan.Attributes["custom.child_attr"] != nil {
		t.Fatalf("child attr leaked to root span: %v", trace.RootSpan.Attributes["custom.child_attr"])
	}
}

func TestTracer_GetSpanHandleByID_MissingInputs(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	if handle := tracer.GetSpanHandleByID("", nil); handle != nil {
		t.Fatalf("empty trace ID handle = %v, want nil", handle)
	}
	if handle := tracer.GetSpanHandleByID("missing-trace", nil); handle != nil {
		t.Fatalf("missing trace handle = %v, want nil", handle)
	}

	traceID := tracer.CreateTrace("")
	if handle := tracer.GetSpanHandleByID(traceID, nil); handle != nil {
		t.Fatalf("trace with no root span handle = %v, want nil", handle)
	}

	missingSpanID := "missing-span"
	if handle := tracer.GetSpanHandleByID(traceID, &missingSpanID); handle != nil {
		t.Fatalf("missing span handle = %v, want nil", handle)
	}

	emptySpanID := ""
	if handle := tracer.GetSpanHandleByID(traceID, &emptySpanID); handle != nil {
		t.Fatalf("empty span ID handle = %v, want nil", handle)
	}
}

func TestTracer_AddEvent(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)

	_, handle := tracer.StartSpan(ctx, "operation", schemas.SpanKindHTTPRequest)

	tracer.AddEvent(handle, "request.received", map[string]any{
		"size": 1024,
	})

	trace := store.GetTrace(traceID)
	span := trace.RootSpan

	if len(span.Events) != 1 {
		t.Fatalf("len(span.Events) = %d, want 1", len(span.Events))
	}

	if span.Events[0].Name != "request.received" {
		t.Errorf("event name = %q, want request.received", span.Events[0].Name)
	}

	if span.Events[0].Attributes["size"] != 1024 {
		t.Errorf("event attribute size = %v, want 1024", span.Events[0].Attributes["size"])
	}
}

// TestIntegration_FullDistributedTraceFlow tests the complete flow of receiving
// a distributed trace from an upstream service and properly linking spans.
func TestIntegration_FullDistributedTraceFlow(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	// Simulating headers from user's actual Datadog request:
	// traceparent: 00-69538b980000000079943934f90c1d40-aad09d1659b4c7e3-01
	inheritedTraceID := "69538b980000000079943934f90c1d40"
	externalParentSpanID := "aad09d1659b4c7e3"

	// Step 1: Middleware extracts trace context and creates trace
	traceID := tracer.CreateTrace(inheritedTraceID)

	// Step 2: Middleware sets up context (simulating what TracingMiddleware does)
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyParentSpanID, externalParentSpanID)

	// Step 3: Middleware creates root span
	httpCtx, httpHandle := tracer.StartSpan(ctx, "/v1/chat/completions", schemas.SpanKindHTTPRequest)
	tracer.SetAttribute(httpHandle, "http.method", "POST")

	// Step 4: Bifrost creates LLM call span
	llmCtx, llmHandle := tracer.StartSpan(httpCtx, "openai.chat.completions", schemas.SpanKindLLMCall)
	tracer.SetAttribute(llmHandle, "llm.model", "gpt-4")
	tracer.SetAttribute(llmHandle, "llm.provider", "openai")

	// Step 5: Plugin creates its own span
	_, pluginHandle := tracer.StartSpan(llmCtx, "governance-plugin", schemas.SpanKindPlugin)
	tracer.SetAttribute(pluginHandle, "plugin.name", "governance")

	// Step 6: Complete spans (in reverse order)
	tracer.EndSpan(pluginHandle, schemas.SpanStatusOk, "")
	tracer.EndSpan(llmHandle, schemas.SpanStatusOk, "")
	tracer.EndSpan(httpHandle, schemas.SpanStatusOk, "")

	// Step 7: Complete trace
	trace := tracer.EndTrace(traceID)

	// Verify the trace structure for Datadog
	if trace.TraceID != inheritedTraceID {
		t.Errorf("Trace ID should match inherited ID from Datadog: got %q, want %q", trace.TraceID, inheritedTraceID)
	}

	// Find spans by name
	var httpSpan, llmSpan, pluginSpan *schemas.Span
	for _, span := range trace.Spans {
		switch span.Name {
		case "/v1/chat/completions":
			httpSpan = span
		case "openai.chat.completions":
			llmSpan = span
		case "governance-plugin":
			pluginSpan = span
		}
	}

	if httpSpan == nil || llmSpan == nil || pluginSpan == nil {
		t.Fatal("Not all spans found in trace")
	}

	// Verify span hierarchy for Datadog linking:
	// External Parent (aad09d1659b4c7e3) -> HTTP Span -> LLM Span -> Plugin Span

	// HTTP span should link to Datadog's parent span
	if httpSpan.ParentID != externalParentSpanID {
		t.Errorf("HTTP span should link to Datadog parent: got ParentID %q, want %q",
			httpSpan.ParentID, externalParentSpanID)
	}

	// LLM span should be child of HTTP span
	if llmSpan.ParentID != httpSpan.SpanID {
		t.Errorf("LLM span should be child of HTTP span: got ParentID %q, want %q",
			llmSpan.ParentID, httpSpan.SpanID)
	}

	// Plugin span should be child of LLM span
	if pluginSpan.ParentID != llmSpan.SpanID {
		t.Errorf("Plugin span should be child of LLM span: got ParentID %q, want %q",
			pluginSpan.ParentID, llmSpan.SpanID)
	}

	// All spans carry the inherited W3C trace identity; the store key returned
	// by CreateTrace is a separate per-request handle.
	if httpSpan.TraceID != inheritedTraceID || llmSpan.TraceID != inheritedTraceID || pluginSpan.TraceID != inheritedTraceID {
		t.Error("All spans should have the inherited trace ID")
	}
	if trace.TraceID != inheritedTraceID {
		t.Errorf("trace.TraceID = %q, want inherited %q", trace.TraceID, inheritedTraceID)
	}

	t.Logf("Trace structure (for Datadog):")
	t.Logf("  Trace ID: %s", trace.TraceID)
	t.Logf("  External Parent Span: %s (from Datadog)", externalParentSpanID)
	t.Logf("    -> HTTP Span: %s (ParentID: %s)", httpSpan.SpanID, httpSpan.ParentID)
	t.Logf("      -> LLM Span: %s (ParentID: %s)", llmSpan.SpanID, llmSpan.ParentID)
	t.Logf("        -> Plugin Span: %s (ParentID: %s)", pluginSpan.SpanID, pluginSpan.ParentID)
}

// Span-derived connectors read the classification off the span, so it must land there.
func TestTracer_PopulateLLMResponseAttributesStampsErrorType(t *testing.T) {
	newSpan := func(t *testing.T, requestType schemas.RequestType) (*Tracer, *TraceStore, string, schemas.SpanHandle, *schemas.BifrostContext) {
		t.Helper()
		store := NewTraceStore(5*time.Minute, nil)
		t.Cleanup(store.Stop)
		tracer := NewTracer(store, nil, nil)
		t.Cleanup(tracer.Stop)

		traceID := tracer.CreateTrace("")
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
		_, handle := tracer.StartSpan(ctx, "llm-call", schemas.SpanKindLLMCall)
		// Mirrors core/bifrost.go, which stamps request.type at span creation.
		tracer.SpanFromHandle(handle).SetAttribute(schemas.AttrLegacyRequestType, string(requestType))
		return tracer, store, traceID, handle, ctx
	}

	t.Run("provider 404 on an embedding", func(t *testing.T) {
		tracer, store, traceID, handle, ctx := newSpan(t, schemas.EmbeddingRequest)
		status := 404
		tracer.PopulateLLMResponseAttributes(ctx, handle, nil, &schemas.BifrostError{
			StatusCode: &status,
			// The raw provider type must not win over the classification.
			Error: &schemas.ErrorField{Type: schemas.Ptr("invalid_request_error")},
		})

		got := store.GetTrace(traceID).RootSpan.Attributes[schemas.AttrBifrostErrorType]
		if got != string(schemas.ErrorTypeCallerModelUnknown) {
			t.Errorf("attribute %s = %v, want %q", schemas.AttrBifrostErrorType, got, schemas.ErrorTypeCallerModelUnknown)
		}
	})

	t.Run("a declaration wins over the status", func(t *testing.T) {
		tracer, store, traceID, handle, ctx := newSpan(t, schemas.ChatCompletionRequest)
		status := 403
		bifrostErr := &schemas.BifrostError{StatusCode: &status}
		bifrostErr.ExtraFields.ErrorType = schemas.ErrorTypePolicyModelBlocked
		tracer.PopulateLLMResponseAttributes(ctx, handle, nil, bifrostErr)

		got := store.GetTrace(traceID).RootSpan.Attributes[schemas.AttrBifrostErrorType]
		if got != string(schemas.ErrorTypePolicyModelBlocked) {
			t.Errorf("attribute %s = %v, want %q", schemas.AttrBifrostErrorType, got, schemas.ErrorTypePolicyModelBlocked)
		}
	})

	t.Run("absent on success", func(t *testing.T) {
		tracer, store, traceID, handle, ctx := newSpan(t, schemas.ChatCompletionRequest)
		tracer.PopulateLLMResponseAttributes(ctx, handle, nil, nil)

		if _, ok := store.GetTrace(traceID).RootSpan.Attributes[schemas.AttrBifrostErrorType]; ok {
			t.Errorf("attribute %s present on a successful span", schemas.AttrBifrostErrorType)
		}
	})
}

// pluginSpanDemandStub declares its plugin-span and overhead demand explicitly.
type pluginSpanDemandStub struct {
	name           string
	wantsPlugin    bool
	statesPlugin   bool
	wantsOverhead  bool
	statesOverhead bool
}

func (p *pluginSpanDemandStub) GetName() string                                  { return p.name }
func (p *pluginSpanDemandStub) Inject(_ context.Context, _ *schemas.Trace) error { return nil }
func (p *pluginSpanDemandStub) Cleanup() error                                   { return nil }

// ConsumesPluginSpans is only consulted when statesPlugin is set; a stub that
// leaves it unset stands in for a connector predating the interface.
func (p *pluginSpanDemandStub) ConsumesPluginSpans() bool {
	if !p.statesPlugin {
		return true
	}
	return p.wantsPlugin
}

func (p *pluginSpanDemandStub) ConsumesOverheadSpans() bool {
	if !p.statesOverhead {
		return false
	}
	return p.wantsOverhead
}

// TestPluginSpanDemandGate pins when plugin hook spans are created. Skipping is
// irreversible, so the default in every ambiguous case must be to create them.
func TestPluginSpanDemandGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		plugins []schemas.ObservabilityPlugin
		want    bool
	}{
		{
			name:    "no connector attached",
			plugins: []schemas.ObservabilityPlugin{},
			want:    false,
		},
		{
			name:    "connector silent on plugin spans",
			plugins: []schemas.ObservabilityPlugin{&pluginSpanDemandStub{name: "silent"}},
			want:    true,
		},
		{
			name: "connector declines plugin spans",
			plugins: []schemas.ObservabilityPlugin{
				&pluginSpanDemandStub{name: "declines", statesPlugin: true, wantsPlugin: false},
			},
			want: false,
		},
		{
			name: "connector declines spans but consumes the overhead breakdown",
			plugins: []schemas.ObservabilityPlugin{
				&pluginSpanDemandStub{name: "overhead", statesPlugin: true, wantsPlugin: false,
					statesOverhead: true, wantsOverhead: true},
			},
			want: true,
		},
		{
			name: "one connector declines, another does not",
			plugins: []schemas.ObservabilityPlugin{
				&pluginSpanDemandStub{name: "declines", statesPlugin: true, wantsPlugin: false},
				&pluginSpanDemandStub{name: "silent"},
			},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewTraceStore(5*time.Minute, nil)
			tracer := NewTracer(store, nil, nil)
			defer tracer.Stop()
			tracer.SetObservabilityPlugins(tc.plugins, nil)

			traceID := tracer.CreateTrace("")
			ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
			ctx, root := tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
			if root == nil {
				t.Fatal("root span was skipped; only plugin spans are gated")
			}

			_, pluginHandle := tracer.StartSpanID(ctx, "plugin.governance.prehook", schemas.SpanKindPlugin)
			if got := pluginHandle != nil; got != tc.want {
				t.Errorf("plugin span created = %v, want %v", got, tc.want)
			}

			// An LLM span is never gated, whatever the demand.
			if _, llm := tracer.StartSpanID(ctx, "chat gpt-4o", schemas.SpanKindLLMCall); llm == nil {
				t.Error("LLM span was skipped; only plugin spans are gated")
			}
		})
	}
}

// TestPluginSpanDemandUnknownCreatesSpans covers the boot window: a tracer whose
// plugins have not been registered yet must create plugin spans, since unknown
// demand is not the same as no demand.
func TestPluginSpanDemandUnknownCreatesSpans(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	ctx, _ = tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)

	if _, handle := tracer.StartSpanID(ctx, "plugin.governance.prehook", schemas.SpanKindPlugin); handle == nil {
		t.Error("plugin span skipped before SetObservabilityPlugins ran; unknown demand must not drop spans")
	}
}

// TestPluginSpanDemandRecomputedOnReload covers adding a connector after boot:
// the transport calls SetObservabilityPlugins again (server.reloadObservabilityPlugins),
// which recomputes demand, so requests starting after that create plugin spans.
// Requests already in flight keep whatever the demand was when their spans were
// created, which is why an empty plugin set is only ever declared deliberately.
func TestPluginSpanDemandRecomputedOnReload(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	startPluginSpan := func() bool {
		traceID := tracer.CreateTrace("")
		ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
		ctx, _ = tracer.StartSpan(ctx, "http-request", schemas.SpanKindHTTPRequest)
		_, handle := tracer.StartSpanID(ctx, "plugin.governance.prehook", schemas.SpanKindPlugin)
		return handle != nil
	}

	// Boot with no connectors: plugin spans are skipped.
	tracer.SetObservabilityPlugins(nil, nil)
	if startPluginSpan() {
		t.Error("plugin span created with no connector attached")
	}

	// A connector is configured at runtime.
	tracer.SetObservabilityPlugins(
		[]schemas.ObservabilityPlugin{&pluginSpanDemandStub{name: "late"}}, nil)
	if !startPluginSpan() {
		t.Error("plugin span skipped after a connector was added; demand must be recomputed on reload")
	}

	// And removed again.
	tracer.SetObservabilityPlugins(nil, nil)
	if startPluginSpan() {
		t.Error("plugin span created after the last connector was removed")
	}
}

// A Responses API refusal must reach the llm.call span as both the spec'd
// gen_ai.response.finish_reasons list and the legacy singular
// gen_ai.response.finish_reason, exactly like a chat completion does. Before
// the fix the Responses populator never emitted the key, so the tracer had
// nothing to derive the singular from and both attributes were absent.
func TestTracer_PopulateLLMResponseAttributesEmitsResponsesFinishReason(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	_, handle := tracer.StartSpan(ctx, "llm.call", schemas.SpanKindLLMCall)

	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			ID:         schemas.Ptr("resp_refusal"),
			Model:      "gpt-4o-mini",
			StopReason: schemas.Ptr("refusal"),
		},
	}

	bctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	tracer.PopulateLLMResponseAttributes(bctx, handle, resp, nil)

	span := store.GetTrace(traceID).RootSpan
	require.Equal(t, []string{"refusal"}, span.Attributes[schemas.AttrFinishReasons])
	require.Equal(t, "refusal", span.Attributes[schemas.AttrFinishReason])
}

// The same refusal on a span whose request side says Responses, as every real
// /v1/responses call has. The test above leaves the request type empty, which
// renders through the chat branch and so never saw the Responses branch drop
// the finish reasons.
func TestTracer_PopulateLLMResponseAttributesEmitsResponsesFinishReasonForResponsesRequest(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()

	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	traceID := tracer.CreateTrace("")
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
	_, handle := tracer.StartSpan(ctx, "llm.call", schemas.SpanKindLLMCall)

	tracer.PopulateLLMRequestAttributes(handle, &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini"},
	})
	resp := &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			ID:         schemas.Ptr("resp_refusal"),
			Model:      "gpt-4o-mini",
			StopReason: schemas.Ptr("refusal"),
		},
	}

	bctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	tracer.PopulateLLMResponseAttributes(bctx, handle, resp, nil)

	span := store.GetTrace(traceID).RootSpan
	require.Equal(t, []string{"refusal"}, span.Attributes[schemas.AttrFinishReasons])
	require.Equal(t, "refusal", span.Attributes[schemas.AttrFinishReason])
}

// Before SetObservabilityPlugins runs, demand is unknown rather than absent. A
// request in flight during boot must still get its attributes; declaring an
// empty plugin set is what expresses "nothing is listening".
func TestDemandUnknownBeforeRegistrationIsFull(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	if d := tracer.Demand(); !d.Any || !d.Content {
		t.Errorf("unregistered tracer demand = %+v, want full", d)
	}

	// An explicit empty set is the opposite: nothing is listening.
	tracer.SetObservabilityPlugins(nil, nil)
	if d := tracer.Demand(); d.Any || d.Content {
		t.Errorf("empty plugin set demand = %+v, want zero", d)
	}
}

// Raw demand must be recomputed on reload, like plugin-span demand: a connector
// added after boot gets raw, and removing the last one stops building it.
func TestRawPayloadDemandRecomputedOnReload(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	// Before registration, demand is unknown — raw must stay off.
	if tracer.Demand().RawPayloads {
		t.Error("raw demanded before any connector registered")
	}

	tracer.SetObservabilityPlugins(
		[]schemas.ObservabilityPlugin{&rawDemandStub{name: "quiet", wants: false}}, nil)
	if tracer.Demand().RawPayloads {
		t.Error("raw demanded when the only connector declined")
	}

	tracer.SetObservabilityPlugins(
		[]schemas.ObservabilityPlugin{
			&rawDemandStub{name: "quiet", wants: false},
			&rawDemandStub{name: "loud", wants: true},
		}, nil)
	if !tracer.Demand().RawPayloads {
		t.Error("raw not demanded after a consuming connector was added")
	}

	tracer.SetObservabilityPlugins(nil, nil)
	if tracer.Demand().RawPayloads {
		t.Error("raw still demanded after the last connector was removed")
	}
}

type rawDemandStub struct {
	name  string
	wants bool
}

func (p *rawDemandStub) GetName() string                                  { return p.name }
func (p *rawDemandStub) Inject(_ context.Context, _ *schemas.Trace) error { return nil }
func (p *rawDemandStub) Cleanup() error                                   { return nil }
func (p *rawDemandStub) ConsumesRawPayloads() bool                        { return p.wants }

// A failed request whose provider is set to ignore_provider_cost must not fall
// back to the provider-reported BilledUsage.Cost when the catalog cannot price
// the model: that figure is exactly what the operator chose to discard (e.g.
// Cortecs credits read as dollars).
func TestPopulateLLMResponseAttributes_ErrorPathHonorsIgnoreProviderCost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ignore   bool
		wantCost bool
		legacy   bool
	}{
		{name: "provider cost trusted", ignore: false, wantCost: true},
		{name: "provider cost ignored", ignore: true, wantCost: false},
		{name: "legacy provider cost ignored", ignore: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogForTest(t, nil)
			catalog.SetIgnoreProviderCost("cortecs", tc.ignore)
			tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, nil)

			_, ctx := newHandleTestCtx(tracer)
			_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
			span := tracer.SpanFromHandle(handle)
			require.NotNil(t, span)
			span.LLM = &schemas.LLMSpanData{RequestType: schemas.ChatCompletionRequest}

			bifrostErr := &schemas.BifrostError{}
			bifrostErr.PopulateExtraFields(schemas.ChatCompletionRequest, "cortecs", "unpriced-model", "")
			if !tc.legacy {
				bifrostErr.PopulateRoutingInfo(schemas.RoutingInfo{Provider: "cortecs", Model: "unpriced-model"})
			}
			bifrostErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{
				PromptTokens: 100,
				TotalTokens:  100,
				Cost:         &schemas.BifrostCost{TotalCost: 1067},
			}

			tracer.PopulateLLMResponseAttributes(schemas.NewBifrostContext(ctx, time.Now()), handle, nil, bifrostErr)

			got, ok := span.GetAttribute(schemas.AttrUsageCost)
			if tc.wantCost {
				require.True(t, ok, "trusted provider cost should be recorded")
				require.Equal(t, 1067.0, got)
			} else {
				require.False(t, ok, "ignored provider cost leaked into the trace: %v", got)
			}
		})
	}
}

func TestPopulateLLMResponseAttributes_ErrorPathResolvesAliasViaRoutingInfo(t *testing.T) {
	ds := datasheetForTest(t, nil, bifrost.NewNoOpLogger(), datasheet.Config{})
	ds.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{
			Model:              "gpt-6-astra-2026-09-03",
			Provider:           string(schemas.Azure),
			Mode:               "chat",
			InputCostPerToken:  new(1e-5),
			OutputCostPerToken: new(3e-5),
		},
	})
	catalog := catalogWithDatasheetForTest(t, ds)
	tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, nil)

	_, ctx := newHandleTestCtx(tracer)
	_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
	span := tracer.SpanFromHandle(handle)
	require.NotNil(t, span)
	span.LLM = &schemas.LLMSpanData{RequestType: schemas.ChatCompletionStreamRequest}

	bifrostErr := &schemas.BifrostError{}
	bifrostErr.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
	bifrostErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}
	bifrostErr.PopulateRoutingInfo(schemas.RoutingInfo{
		Provider:         schemas.Azure,
		Model:            "gpt-6-astra-2026-09-03",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-6-astra-2026-09-03-global_standard"},
	})

	tracer.PopulateLLMResponseAttributes(schemas.NewBifrostContext(ctx, time.Now()), handle, nil, bifrostErr)

	got, ok := span.GetAttribute(schemas.AttrUsageCost)
	require.True(t, ok, "expected cost from alias fallback on cancelled request")
	require.InDelta(t, 1000*1e-5+500*3e-5, got, 1e-12)
}

// streamProviderCostChunks feeds a two-chunk chat stream for an uncatalogued model
// whose final chunk reports usage.cost in the provider's own units, and returns the
// accumulated result for the final chunk.
func streamProviderCostChunks(t *testing.T, tracer *Tracer, ctx *schemas.BifrostContext) *schemas.StreamAccumulatorResult {
	t.Helper()
	traceID := "trace-stream-provider-cost"
	tracer.GetAccumulator().CreateStreamAccumulator(traceID, time.Now())
	t.Cleanup(func() { tracer.ForceCleanupStreamAccumulator(traceID) })

	extra := schemas.BifrostResponseExtraFields{
		RequestType: schemas.ChatCompletionStreamRequest,
		RoutingInfo: schemas.RoutingInfo{Provider: "cortecs", Model: "unpriced-model"},
	}
	content := "hi"
	first := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
			Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content},
		}}},
		ExtraFields: extra,
	}}
	tracer.ProcessStreamingChunk(ctx, traceID, false, first, nil)

	extra.ChunkIndex = 1
	last := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Usage: &schemas.BifrostLLMUsage{
			PromptTokens:     1000,
			CompletionTokens: 500,
			TotalTokens:      1500,
			Cost:             &schemas.BifrostCost{TotalCost: 1067},
		},
		ExtraFields: extra,
	}}
	result := tracer.ProcessStreamingChunk(ctx, traceID, true, last, nil)
	require.NotNil(t, result)
	return result
}

// A chat stream with n>1 must come out of the tracer with every choice kept apart, so the plugins that rebuild a
// response from the accumulated result (Maxim) see each one instead of a single merged message.
func TestProcessStreamingChunk_CarriesEveryChoiceOfAnNStream(t *testing.T) {
	tracer := NewTracer(NewTraceStore(time.Hour, nil), nil, bifrost.NewNoOpLogger())
	t.Cleanup(tracer.Stop)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	traceID := "trace-stream-n-choices"
	tracer.GetAccumulator().CreateStreamAccumulator(traceID, time.Now())
	t.Cleanup(func() { tracer.ForceCleanupStreamAccumulator(traceID) })

	chunk := func(index, choice int, content string) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{
				Index:                    choice,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content}},
			}},
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionStreamRequest, ChunkIndex: index},
		}}
	}
	tracer.ProcessStreamingChunk(ctx, traceID, false, chunk(0, 0, "Hello "), nil)
	tracer.ProcessStreamingChunk(ctx, traceID, false, chunk(1, 1, "SECRET "), nil)
	tracer.ProcessStreamingChunk(ctx, traceID, false, chunk(2, 0, "world"), nil)
	result := tracer.ProcessStreamingChunk(ctx, traceID, true, chunk(3, 1, "PASSWORD"), nil)

	require.NotNil(t, result)
	require.Len(t, result.OutputChoices, 2)
	require.Equal(t, "Hello world", *result.OutputChoices[0].Message.Content.ContentStr)
	require.Equal(t, "SECRET PASSWORD", *result.OutputChoices[1].Message.Content.ContentStr)
	require.Equal(t, "Hello world", *result.OutputMessage.Content.ContentStr, "the top-level output stays choice 0")
}

func newAudioStreamTracer(t testing.TB) *Tracer {
	t.Helper()
	logger := bifrost.NewNoOpLogger()
	ds := datasheetForTest(t, nil, logger, datasheet.Config{})
	ds.SetPricingRowsForTest([]configstoreTables.TableModelPricing{
		{Model: "tts", Provider: "custom-audio", Mode: "audio_speech",
			InputCostPerCharacter: new(1e-5), OutputCostPerToken: new(2e-5)},
		{Model: "stt", Provider: "custom-audio", Mode: "audio_transcription",
			InputCostPerSecond: new(1e-4), InputCostPerAudioToken: new(3e-5),
			InputCostPerToken: new(1e-5), OutputCostPerToken: new(2e-5)},
	})
	catalog := catalogWithDatasheetForTest(t, ds)
	catalog.SetIgnoreProviderCost("custom-audio", true)
	tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, logger)
	t.Cleanup(tracer.Stop)
	return tracer
}

type audioStreamCase struct {
	name     string
	final    *schemas.BifrostResponse
	wantCost float64
}

func audioStreamCases() []audioStreamCase {
	speech := func() *schemas.BifrostResponse {
		return &schemas.BifrostResponse{SpeechStreamResponse: &schemas.BifrostSpeechStreamResponse{
			Type:        schemas.SpeechStreamResponseTypeDone,
			Usage:       &schemas.SpeechUsage{InputChars: 12, InputTokens: 4, OutputTokens: 3, TotalTokens: 7},
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.SpeechStreamRequest},
		}}
	}
	transcription := func(usage *schemas.TranscriptionUsage) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{TranscriptionStreamResponse: &schemas.BifrostTranscriptionStreamResponse{
			Type: schemas.TranscriptionStreamResponseTypeDone, Usage: usage,
			ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.TranscriptionStreamRequest},
		}}
	}
	plain, alias := speech(), speech()
	plain.PopulateRoutingInfo(schemas.RoutingInfo{Provider: "custom-audio", Model: "tts"})
	alias.PopulateRoutingInfo(schemas.RoutingInfo{Provider: "custom-audio", Model: "voice",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "deployment", ModelName: new("tts")}})
	duration := transcription(&schemas.TranscriptionUsage{Type: "duration", Seconds: new(7.5), Cost: &schemas.BifrostCost{TotalCost: 42}})
	tokens := transcription(&schemas.TranscriptionUsage{
		Type: "tokens", InputTokens: new(6), OutputTokens: new(2), TotalTokens: new(8),
		InputTokenDetails: &schemas.TranscriptionUsageInputTokenDetails{AudioTokens: 5, TextTokens: 1},
	})
	for _, resp := range []*schemas.BifrostResponse{duration, tokens} {
		resp.PopulateRoutingInfo(schemas.RoutingInfo{Provider: "custom-audio", Model: "stt"})
	}
	return []audioStreamCase{
		{"speech", plain, 12*1e-5 + 3*2e-5},
		{"speech alias", alias, 12*1e-5 + 3*2e-5},
		{"transcription by duration", duration, 7.5 * 1e-4},
		{"transcription by token", tokens, 5*3e-5 + 1e-5 + 2*2e-5},
	}
}

func TestProcessStreamingChunk_AudioSpanUsageAndCost(t *testing.T) {
	tracer := newAudioStreamTracer(t)
	for _, tc := range audioStreamCases() {
		t.Run(tc.name, func(t *testing.T) {
			traceID, parent := newHandleTestCtx(tracer)
			_, handle := tracer.StartSpanID(parent, "llm.call", schemas.SpanKindLLMCall)
			span := tracer.SpanFromHandle(handle)
			span.LLM = &schemas.LLMSpanData{RequestType: tc.final.GetExtraFields().RequestType}
			tracer.StoreDeferredSpan(traceID, handle)
			tracer.CreateStreamAccumulator(traceID, time.Now())
			t.Cleanup(func() { tracer.ForceCleanupStreamAccumulator(traceID) })
			ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)

			// Content arrives before the usage-only final event.
			first := &schemas.BifrostResponse{}
			if tc.final.SpeechStreamResponse != nil {
				first.SpeechStreamResponse = &schemas.BifrostSpeechStreamResponse{Type: schemas.SpeechStreamResponseTypeDelta, Audio: []byte("audio")}
			} else {
				first.TranscriptionStreamResponse = &schemas.BifrostTranscriptionStreamResponse{Type: schemas.TranscriptionStreamResponseTypeDelta, Delta: new("text")}
			}
			*first.GetExtraFields() = *tc.final.GetExtraFields()
			tracer.ProcessStreamingChunk(ctx, traceID, false, first, nil)
			tc.final.GetExtraFields().ChunkIndex = 1
			result := tracer.ProcessStreamingChunk(ctx, traceID, true, tc.final, nil)
			require.NotNil(t, result)
			require.NotNil(t, result.Cost)
			require.InDelta(t, tc.wantCost, *result.Cost, 1e-12)

			// Logging can release the accumulator before the core completes the span.
			tracer.CleanupStreamAccumulator(traceID)
			resp, _, _ := tracer.GetAccumulatedChunks(traceID)
			require.NotNil(t, resp)
			tracer.PopulateLLMResponseAttributes(ctx, handle, resp, nil)
			cost, ok := span.GetAttribute(schemas.AttrUsageCost)
			require.True(t, ok)
			require.InDelta(t, *result.Cost, cost, 1e-12)
			require.NotNil(t, span.LLM.Cost)
			require.InDelta(t, *result.Cost, span.LLM.Cost.TotalCost, 1e-12)
			if tc.final.SpeechStreamResponse != nil {
				require.Equal(t, []byte("audio"), resp.SpeechResponse.Audio)
				require.Equal(t, tc.final.SpeechStreamResponse.Usage, resp.SpeechResponse.Usage)
				require.Nil(t, result.AudioOutput.Usage)
			} else {
				require.Equal(t, "text", resp.TranscriptionResponse.Text)
				require.Equal(t, tc.final.TranscriptionStreamResponse.Usage, resp.TranscriptionResponse.Usage)
				require.Nil(t, result.TranscriptionOutput.Usage)
			}
			require.NotNil(t, result.TokenUsage)
			for key, want := range map[string]int{
				schemas.AttrInputTokens:  result.TokenUsage.PromptTokens,
				schemas.AttrOutputTokens: result.TokenUsage.CompletionTokens,
				schemas.AttrTotalTokens:  result.TokenUsage.TotalTokens,
			} {
				if want > 0 {
					got, ok := span.GetAttribute(key)
					require.True(t, ok, "missing %s", key)
					require.Equal(t, want, got, key)
				}
			}
		})
	}
}

func BenchmarkAudioStreamSpan(b *testing.B) {
	tracer := newAudioStreamTracer(b)
	for _, tc := range audioStreamCases() {
		b.Run(tc.name, func(b *testing.B) {
			traceID, parent := newHandleTestCtx(tracer)
			_, handle := tracer.StartSpanID(parent, "llm.call", schemas.SpanKindLLMCall)
			span := tracer.SpanFromHandle(handle)
			ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
			tracer.CreateStreamAccumulator(traceID, time.Now())
			b.Cleanup(func() { tracer.ForceCleanupStreamAccumulator(traceID) })
			b.ReportAllocs()
			for b.Loop() {
				span.LLM = &schemas.LLMSpanData{RequestType: tc.final.GetExtraFields().RequestType}
				tracer.StoreDeferredSpan(traceID, handle)
				tracer.ProcessStreamingChunk(ctx, traceID, true, tc.final, nil)
				resp, _, _ := tracer.GetAccumulatedChunks(traceID)
				tracer.PopulateLLMResponseAttributes(ctx, handle, resp, nil)
				tracer.ResetStreamAccumulator(traceID)
			}
		})
	}
}

// When the catalog cannot price a streamed model, the accumulated result falls back
// to the provider's reported cost, unless the provider is configured with
// ignore_provider_cost.
func TestProcessStreamingChunk_HonorsIgnoreProviderCost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ignore   bool
		wantCost bool
	}{
		{name: "provider cost trusted", ignore: false, wantCost: true},
		{name: "provider cost ignored", ignore: true, wantCost: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogForTest(t, nil)
			catalog.SetIgnoreProviderCost("cortecs", tc.ignore)
			tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, bifrost.NewNoOpLogger())

			result := streamProviderCostChunks(t, tracer, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))

			if tc.wantCost {
				require.NotNil(t, result.Cost)
				require.Equal(t, 1067.0, *result.Cost)
			} else if result.Cost != nil {
				require.Zero(t, *result.Cost, "ignored provider cost leaked into the accumulated stream cost")
			}
		})
	}
}

// The accumulated stream cost must be priced with the same scopes as the request,
// so a user-scoped pricing override applies to the streamed total just as it does
// to the per-category breakdown the logging plugin computes from the real context.
// The user comes from the request's grant; the deprecated context key still works
// for contexts built without one.
func TestProcessStreamingChunk_PricesWithRequestUserScope(t *testing.T) {
	const userID = "user-stream-pricing"
	for _, tc := range []struct {
		name     string
		identify func(ctx *schemas.BifrostContext)
	}{
		{
			name: "grant identity",
			identify: func(ctx *schemas.BifrostContext) {
				g := grant.New()
				g.SetIdentity(grant.NewIdentity(schemas.Credential{}, &schemas.UserRef{ID: userID}, nil, nil, nil, nil, nil))
				require.True(t, ctx.SetGrant(g))
			},
		},
		{
			name: "deprecated user id key",
			identify: func(ctx *schemas.BifrostContext) {
				ctx.SetValue(schemas.BifrostContextKeyUserID, userID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogForTest(t, nil)
			catalog.SetIgnoreProviderCost("cortecs", true)
			uid := userID
			require.NoError(t, catalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
				ID:               "user-scoped-override",
				ScopeKind:        "user",
				UserID:           &uid,
				MatchType:        "exact",
				Pattern:          "unpriced-model",
				RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest},
				PricingPatchJSON: `{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002}`,
			}}))
			tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, bifrost.NewNoOpLogger())

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			tc.identify(ctx)
			result := streamProviderCostChunks(t, tracer, ctx)

			// 1000*0.000001 + 500*0.000002
			require.NotNil(t, result.Cost)
			require.InDelta(t, 0.002, *result.Cost, 1e-12)
		})
	}
}

// The streamed total is billed at the request's start time, not the moment the
// stream finishes, so an off-peak request keeps its discount however late its
// final chunk lands.
func TestProcessStreamingChunk_PricesAtRequestStartTime(t *testing.T) {
	catalog := catalogForTest(t, nil)
	catalog.SetIgnoreProviderCost("cortecs", true)
	providerID := "cortecs"
	// Peak covers every day except the 6-hour gap from 00:00 to 06:00 UTC, so
	// "now" is only off-peak during that gap.
	require.NoError(t, catalog.SetPricingOverrides([]configstoreTables.TablePricingOverride{{
		ID:           "off-peak-override",
		ScopeKind:    "provider",
		ProviderID:   &providerID,
		MatchType:    "exact",
		Pattern:      "unpriced-model",
		RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest},
		PricingPatchJSON: `{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002,` +
			`"off_peak_cost_multiplier":0.5,` +
			`"peak_hours":{"timezone":"UTC","windows":[{"days":[0,1,2,3,4,5,6],"start":"06:00","end":"00:00"}]}}`,
	}}))
	tracer := NewTracer(NewTraceStore(time.Hour, nil), catalog, bifrost.NewNoOpLogger())

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	// 03:00 UTC is inside the off-peak gap.
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, time.Date(2026, 8, 17, 3, 0, 0, 0, time.UTC))
	result := streamProviderCostChunks(t, tracer, ctx)

	// (1000*0.000001 + 500*0.000002) * 0.5
	require.NotNil(t, result.Cost)
	require.InDelta(t, 0.001, *result.Cost, 1e-12)
}

// headerCapturingObservabilityPlugin opts into request-header capture with the given patterns.
type headerCapturingObservabilityPlugin struct {
	testRealtimeObservabilityPlugin
	patterns []string
}

func (p *headerCapturingObservabilityPlugin) RequestHeaderPatterns() []string { return p.patterns }

// TestTracer_SetTraceRequestHeadersRedactsVirtualKey pins the single capture point: under a
// connector's "*" pattern the virtual key header is stored with its value redacted, so no
// connector reading trace.RequestHeaders can export it, while neutral headers keep their value.
func TestTracer_SetTraceRequestHeadersRedactsVirtualKey(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, nil)
	defer tracer.Stop()

	plugin := &headerCapturingObservabilityPlugin{
		testRealtimeObservabilityPlugin: testRealtimeObservabilityPlugin{injected: make(chan *schemas.Trace, 1)},
		patterns:                        []string{"*"},
	}
	tracer.SetObservabilityPlugins([]schemas.ObservabilityPlugin{plugin}, nil)
	if !tracer.ShouldCaptureRequestHeaders() {
		t.Fatal("a '*' pattern must turn header capture on")
	}

	traceID := tracer.CreateTrace("")
	tracer.SetTraceRequestHeaders(traceID, map[string]string{
		"x-bf-vk":       "sk-bf-secret",
		"authorization": "Bearer sk-bf-secret",
		"x-app":         "cli",
	})

	trace := tracer.store.GetTrace(traceID)
	if trace == nil {
		t.Fatal("trace not found")
	}
	headers := trace.SnapshotForExport().RequestHeaders
	if got := headers["x-bf-vk"]; got != schemas.RedactedAttrValue {
		t.Errorf("x-bf-vk = %q, want %q", got, schemas.RedactedAttrValue)
	}
	if got := headers["authorization"]; got != schemas.RedactedAttrValue {
		t.Errorf("authorization = %q, want %q", got, schemas.RedactedAttrValue)
	}
	if got := headers["x-app"]; got != "cli" {
		t.Errorf("x-app = %q, want it preserved", got)
	}
}

// A trace-level dashboard reads the root span, where a failure marked only on the
// llm.call span leaves nothing but an HTTP status.
func TestTracer_PopulateLLMResponseAttributesPropagatesErrorToRootSpan(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	t.Cleanup(store.Stop)
	tracer := NewTracer(store, nil, nil)
	t.Cleanup(tracer.Stop)

	traceID := tracer.CreateTrace("")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)

	// The HTTP span is created first so it becomes the root, making the llm.call
	// span below a distinct child: the shape the transport produces.
	_, rootHandle := tracer.StartSpan(ctx, "/v1/chat/completions", schemas.SpanKindHTTPRequest)
	_, llmHandle := tracer.StartSpan(ctx, "chat gpt-4o-mini", schemas.SpanKindLLMCall)
	tracer.SpanFromHandle(llmHandle).SetAttribute(schemas.AttrLegacyRequestType, string(schemas.ChatCompletionRequest))

	status := 503
	tracer.PopulateLLMResponseAttributes(ctx, llmHandle, nil, &schemas.BifrostError{
		StatusCode: &status,
		Error: &schemas.ErrorField{
			Message: "upstream connect error",
			Type:    schemas.Ptr("connection_error"),
			Code:    schemas.Ptr("502"),
		},
	})

	root := tracer.SpanFromHandle(rootHandle)
	if root.SpanID == tracer.SpanFromHandle(llmHandle).SpanID {
		t.Fatal("root and llm.call resolved to the same span, so this would pass without any propagation")
	}
	for key, want := range map[string]any{
		schemas.AttrError:         "upstream connect error",
		schemas.AttrErrorTypeSpec: "connection_error",
		schemas.AttrErrorCode:     "502",
	} {
		if got, _ := root.GetAttribute(key); got != want {
			t.Errorf("root span %s = %v, want %v", key, got, want)
		}
	}
	if got, _ := root.GetAttribute(schemas.AttrBifrostErrorType); got != string(schemas.ErrorTypeProviderOverloaded) {
		t.Errorf("root span %s = %v, want %q", schemas.AttrBifrostErrorType, got, schemas.ErrorTypeProviderOverloaded)
	}
	// Same failure, same classification on both spans.
	llmType, _ := tracer.SpanFromHandle(llmHandle).GetAttribute(schemas.AttrBifrostErrorType)
	rootType, _ := root.GetAttribute(schemas.AttrBifrostErrorType)
	if llmType != rootType {
		t.Errorf("llm.call and root disagree on %s: %v vs %v", schemas.AttrBifrostErrorType, llmType, rootType)
	}
}

// A successful response must not leave error attributes on the root span.
func TestTracer_PopulateLLMResponseAttributesLeavesRootSpanCleanOnSuccess(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	t.Cleanup(store.Stop)
	tracer := NewTracer(store, nil, nil)
	t.Cleanup(tracer.Stop)

	traceID := tracer.CreateTrace("")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
	_, rootHandle := tracer.StartSpan(ctx, "/v1/chat/completions", schemas.SpanKindHTTPRequest)
	_, llmHandle := tracer.StartSpan(ctx, "chat gpt-4o-mini", schemas.SpanKindLLMCall)

	tracer.PopulateLLMResponseAttributes(ctx, llmHandle, nil, nil)

	root := tracer.SpanFromHandle(rootHandle)
	for _, key := range []string{schemas.AttrError, schemas.AttrErrorTypeSpec, schemas.AttrBifrostErrorType} {
		if got, ok := root.GetAttribute(key); ok {
			t.Errorf("root span carries %s = %v on a successful response", key, got)
		}
	}
}

// The end-to-end TTFT must cover the whole client wait, not just the provider's
// share, and must land on the root span where dashboards read it.
func TestTracer_StampsTimeToFirstTokenFromRequestReceipt(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	t.Cleanup(store.Stop)
	tracer := NewTracer(store, nil, nil)
	t.Cleanup(tracer.Stop)

	traceID := tracer.CreateTrace("")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
	_, rootHandle := tracer.StartSpan(ctx, "/v1/chat/completions", schemas.SpanKindHTTPRequest)
	_, llmHandle := tracer.StartSpan(ctx, "chat gpt-4o-mini", schemas.SpanKindLLMCall)

	// Gateway work before stream setup, which time_to_first_chunk starts after.
	gatewayWork := 25 * time.Millisecond
	time.Sleep(gatewayWork)
	tracer.StoreDeferredSpan(traceID, llmHandle)

	tracer.AddStreamingChunk(traceID, &schemas.BifrostResponse{})

	root := tracer.SpanFromHandle(rootHandle)
	raw, ok := root.GetAttribute(schemas.AttrBifrostTimeToFirstTokenMs)
	if !ok {
		t.Fatalf("root span is missing %s", schemas.AttrBifrostTimeToFirstTokenMs)
	}
	ms, isFloat := raw.(float64)
	if !isFloat {
		t.Fatalf("%s = %T, want float64", schemas.AttrBifrostTimeToFirstTokenMs, raw)
	}
	// Must include the pre-dispatch wait, which is the whole point of the attribute.
	if ms < float64(gatewayWork.Milliseconds()) {
		t.Errorf("%s = %vms, want >= %vms: the gateway wait before stream setup was excluded",
			schemas.AttrBifrostTimeToFirstTokenMs, ms, gatewayWork.Milliseconds())
	}
	// The llm.call span carries it too, next to time_to_first_chunk.
	if _, ok := tracer.SpanFromHandle(llmHandle).GetAttribute(schemas.AttrBifrostTimeToFirstTokenMs); !ok {
		t.Errorf("llm.call span is missing %s", schemas.AttrBifrostTimeToFirstTokenMs)
	}

	// Later chunks must not restamp it: TTFT is the first chunk, not the last.
	before, _ := root.GetAttribute(schemas.AttrBifrostTimeToFirstTokenMs)
	time.Sleep(10 * time.Millisecond)
	tracer.AddStreamingChunk(traceID, &schemas.BifrostResponse{})
	if after, _ := root.GetAttribute(schemas.AttrBifrostTimeToFirstTokenMs); after != before {
		t.Errorf("%s moved from %v to %v on a later chunk", schemas.AttrBifrostTimeToFirstTokenMs, before, after)
	}
}

// A cancelled stream's usage is estimated from the same accumulator the logging
// plugin feeds, read mid-stream before the accumulator is finalized.
func TestTracer_CancelledStreamEstimatedFromAccumulator(t *testing.T) {
	store := NewTraceStore(5*time.Minute, nil)
	defer store.Stop()
	tracer := NewTracer(store, nil, bifrost.NewNoOpLogger())
	defer tracer.Stop()

	const traceID = "trace-cancelled-estimate"
	tracer.CreateStreamAccumulator(traceID, time.Now())
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
	for i, text := range []string{"hello ", "world"} {
		chunk := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
			Choices: []schemas.BifrostResponseChoice{{ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: schemas.Ptr(text)}}}},
		}}
		chunk.PopulateExtraFields(schemas.ChatCompletionStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
		chunk.ChatResponse.ExtraFields.ChunkIndex = i
		tracer.ProcessStreamingChunk(ctx, traceID, false, chunk, nil)
	}

	request := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: &schemas.BifrostChatRequest{
		Model: "gpt-4o", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}}
	cancelled := &schemas.BifrostError{Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled)}}
	streamusage.Estimate(ctx, request, "gpt-4o", cancelled)

	usage := cancelled.ExtraFields.BilledUsage
	require.NotNil(t, usage, "no usage estimated from the accumulated output")
	require.Equal(t, 2, usage.CompletionTokens)
	require.Equal(t, 8, usage.PromptTokens)
	require.NotNil(t, usage.Estimation)
	require.Equal(t, "o200k_base", usage.Estimation.Tokenizer)
}

// The span of a cancelled stream carries the cost of its estimated usage, priced
// by the framework at the same catalog rates as reported usage.
func TestPopulateLLMResponseAttributes_PricesEstimatedCancelledUsage(t *testing.T) {
	abs, err := filepath.Abs("../modelcatalog/datasheet/testdata/pricing.json")
	require.NoError(t, err)
	ds := datasheetForTest(t, nil, bifrost.NewNoOpLogger(), datasheet.Config{URL: "file://" + abs})
	require.NoError(t, ds.LoadFromURLIntoMemory(context.Background()))
	tracer := NewTracer(NewTraceStore(time.Hour, nil), catalogWithDatasheetForTest(t, ds), bifrost.NewNoOpLogger())
	defer tracer.Stop()

	for _, tc := range []struct {
		name, requested, resolved string
		route                     schemas.RoutingInfo
	}{
		{"routing info wins", "alias", "deployment", schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"}},
		{"legacy resolved", "alias", "gpt-4o", schemas.RoutingInfo{}},
		{"legacy requested", "gpt-4o", "", schemas.RoutingInfo{Provider: schemas.OpenAI}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ctx := newHandleTestCtx(tracer)
			_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
			span := tracer.SpanFromHandle(handle)
			require.NotNil(t, span)
			span.LLM = &schemas.LLMSpanData{RequestType: schemas.ChatCompletionStreamRequest}
			cancelled := &schemas.BifrostError{Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled)}}
			cancelled.PopulateExtraFields(schemas.ChatCompletionStreamRequest, schemas.OpenAI, tc.requested, tc.resolved)
			cancelled.ExtraFields.RoutingInfo = tc.route
			cancelled.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{
				PromptTokens: 120, CompletionTokens: 40, TotalTokens: 160,
				Estimation: &schemas.TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "o200k_base"},
			}
			tracer.PopulateLLMResponseAttributes(schemas.NewBifrostContext(ctx, time.Now()), handle, nil, cancelled)
			got, ok := span.GetAttribute(schemas.AttrUsageCost)
			require.True(t, ok, "no cost recorded for the estimated usage")
			require.InDelta(t, 120*2.5e-6+40*1e-5, got, 1e-12)
			require.Equal(t, tc.route, cancelled.ExtraFields.RoutingInfo)
		})
	}
}

func BenchmarkPopulateBilledUsage(b *testing.B) {
	tracer := NewTracer(NewTraceStore(time.Hour, nil), catalogForTest(b, nil), nil)
	defer tracer.Stop()
	_, ctx := newHandleTestCtx(tracer)
	_, handle := tracer.StartSpanID(ctx, "llm", schemas.SpanKindLLMCall)
	tracer.SpanFromHandle(handle).LLM = &schemas.LLMSpanData{RequestType: schemas.ChatCompletionStreamRequest}
	bctx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	failure := &schemas.BifrostError{Error: &schemas.ErrorField{Type: schemas.Ptr(schemas.RequestCancelled)}}
	failure.PopulateExtraFields(schemas.ChatCompletionStreamRequest, schemas.OpenAI, "gpt-4o", "gpt-4o")
	failure.PopulateRoutingInfo(schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "gpt-4o"})
	failure.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{Cost: &schemas.BifrostCost{TotalCost: 0.01}}
	b.ReportAllocs()
	for b.Loop() {
		tracer.PopulateLLMResponseAttributes(bctx, handle, nil, failure)
	}
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// datasheetForTest returns a datasheet over a new live store closed when the test ends.
var datasheetForTest = datasheettest.New
