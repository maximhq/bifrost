// Package tracing provides distributed tracing infrastructure for Bifrost
package tracing

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/streaming"
)

const (
	// defaultSemaphoreSize bounds how many traces may sit inside a single observability
	// connector's Inject at once when its PluginConfig doesn't set semaphore_size. A
	// connector pointed at a wrong or black-holed endpoint blocks on network I/O while
	// pinning a full trace snapshot; uncapped that is one goroutine and one snapshot per
	// request, whose heap and scheduler pressure starves the rest of the process —
	// notably the logging plugin's single DB batch writer, whose queue then drops rows
	// silently.
	// Each connector gets its own budget so a stalled one cannot crowd out a healthy one.
	defaultSemaphoreSize = 10000

	// defaultInjectTimeout bounds a single Inject call when its PluginConfig doesn't set
	// inject_timeout. Paired with the per-plugin semaphore, this is what actually
	// releases a slot when a connector hangs — the semaphore alone only limits how many
	// hung calls can pile up, not how long each does.
	defaultInjectTimeout = 5 * time.Second

	// flushStopTimeout bounds how long Stop waits for in-flight trace exports, so a
	// hung collector cannot block shutdown or a config reload.
	flushStopTimeout = 10 * time.Second
)

// obsPluginSlot pairs an observability plugin with its own concurrency budget, inject
// timeout, and drop counter. Isolating the budget per connector is what keeps a
// misconfigured exporter from consuming the capacity that healthy connectors need.
type obsPluginSlot struct {
	plugin        schemas.ObservabilityPlugin
	name          string
	sem           chan struct{}
	injectTimeout time.Duration
	dropped       atomic.Int64
}

// resolveObservabilityLimits applies the tracer defaults to whatever limits a plugin's
// generic PluginConfig declared (see schemas.PluginConfig.SemaphoreSize/InjectTimeout).
// A zero field means "unset", not "zero" — it falls back to the default rather than
// producing a zero-size semaphore or an immediately-expiring timeout.
func resolveObservabilityLimits(limits schemas.ObservabilityLimits) (semSize int, injectTimeout time.Duration) {
	semSize, injectTimeout = defaultSemaphoreSize, defaultInjectTimeout
	if limits.SemaphoreSize > 0 {
		semSize = limits.SemaphoreSize
	}
	if limits.InjectTimeout > 0 {
		injectTimeout = limits.InjectTimeout
	}
	return semSize, injectTimeout
}

// Tracer implements schemas.Tracer using TraceStore.
// It provides the bridge between the core Tracer interface and the
// framework's TraceStore implementation.
// It also embeds a streaming.Accumulator for centralized streaming chunk accumulation.
type Tracer struct {
	store             *TraceStore
	accumulator       *streaming.Accumulator
	pricingManager    *modelcatalog.ModelCatalog
	logger            schemas.Logger
	obsPlugins        atomic.Pointer[[]*obsPluginSlot]
	cachedHdrPatterns atomic.Pointer[[]string]
	cachedDemand      atomic.Pointer[TraceDemand]
	flushWG           sync.WaitGroup
	// Trace IDs whose completion the HTTP side must skip because a worker still owns them.
	deferredCompletions sync.Map
	// Trace IDs whose export waits for background writers (see HoldTraceFlush).
	// Changes take flushHoldsMu; CompleteAndFlushTrace reads lock-free and locks
	// only when a hold exists.
	flushHolds   sync.Map // traceID -> *flushHold
	flushHoldsMu sync.Mutex
}

// flushHold counts a trace's background writers and records whether its flush
// was requested while they were still writing.
type flushHold struct {
	count     int
	requested bool
}

// NewTracer creates a new Tracer wrapping the given TraceStore.
// The accumulator is embedded for centralized streaming chunk accumulation.
// The pricingManager is used for cost calculation in span attributes.
func NewTracer(store *TraceStore, pricingManager *modelcatalog.ModelCatalog, logger schemas.Logger) *Tracer {
	t := &Tracer{
		store:          store,
		accumulator:    streaming.NewAccumulator(pricingManager, logger),
		pricingManager: pricingManager,
		logger:         logger,
		obsPlugins:     atomic.Pointer[[]*obsPluginSlot]{},
	}
	// The store sweeps expired traces but cannot export them; route them here so a
	// completion that never arrived still reaches the connectors.
	if store != nil {
		store.onExpire = t.FlushExpiredTrace
	}
	return t
}

// SetObservabilityPlugins updates the plugins that receive completed traces. limits is
// keyed by plugin name (GetName()), sourced from each plugin's generic PluginConfig
// (schemas.PluginConfig.SemaphoreSize/InjectTimeout) — a plugin absent from the map, or
// with unset fields, gets the tracer's defaults.
// It also precomputes the deduplicated, normalized union of request-header patterns
// requested by those plugins so the per-request capture path is a single atomic load.
func (t *Tracer) SetObservabilityPlugins(obsPlugins []schemas.ObservabilityPlugin, limits map[string]schemas.ObservabilityLimits) {
	if t == nil {
		return
	}
	// Build one slot per distinct plugin, each with its own concurrency budget.
	// Deduplication by name happens here rather than on every flush, so the hot
	// path does not rebuild a map per trace.
	slots := make([]*obsPluginSlot, 0, len(obsPlugins))
	seenPlugins := make(map[string]struct{}, len(obsPlugins))
	for _, plugin := range obsPlugins {
		if plugin == nil {
			continue
		}
		name := plugin.GetName()
		if _, exists := seenPlugins[name]; exists {
			continue
		}
		seenPlugins[name] = struct{}{}
		semSize, injectTimeout := resolveObservabilityLimits(limits[name])
		slots = append(slots, &obsPluginSlot{
			plugin:        plugin,
			name:          name,
			sem:           make(chan struct{}, semSize),
			injectTimeout: injectTimeout,
		})
	}
	t.obsPlugins.Store(&slots)

	seen := make(map[string]struct{})
	var patterns []string
	for _, plugin := range obsPlugins {
		if w, ok := plugin.(interface{ RequestHeaderPatterns() []string }); ok {
			for _, p := range w.RequestHeaderPatterns() {
				normalized := strings.ToLower(strings.TrimSpace(p))
				if normalized == "" {
					continue
				}
				if _, exists := seen[normalized]; !exists {
					seen[normalized] = struct{}{}
					patterns = append(patterns, normalized)
				}
			}
		}
	}
	t.cachedHdrPatterns.Store(&patterns)

	demand := TraceDemand{Any: len(slots) > 0}
	for _, plugin := range obsPlugins {
		if plugin == nil {
			continue
		}
		// Unstated demand is full demand: a connector that says nothing is
		// assumed to read everything, so adding this cannot silently starve one.
		if c, ok := plugin.(interface{ ConsumesContent() bool }); !ok || c.ConsumesContent() {
			demand.Content = true
		}
		// Plugin spans reach a connector either as exported spans or through the
		// overhead breakdown. A connector that declares neither is assumed to
		// export them.
		if c, ok := plugin.(interface{ ConsumesPluginSpans() bool }); !ok || c.ConsumesPluginSpans() {
			demand.PluginSpans = true
		} else if c, ok := plugin.(schemas.OverheadSpanConsumer); ok && c.ConsumesOverheadSpans() {
			demand.PluginSpans = true
		}
		if c, ok := plugin.(schemas.RawPayloadConsumer); ok && c.ConsumesRawPayloads() {
			demand.RawPayloads = true
		}
	}
	t.cachedDemand.Store(&demand)
}

// spanBuildOptions derives the per-request build options from connector demand,
// so message content is summarized and marshalled only when something reads it.
func (t *Tracer) spanBuildOptions() SpanBuildOptions {
	d := t.Demand()
	return SpanBuildOptions{WantContent: d.Content, WantRawPayloads: d.RawPayloads}
}

// A2AContentDemand lets the core gateway avoid retaining content that no
// connector consumes without depending on this framework package.
func (t *Tracer) A2AContentDemand() (content, raw bool) {
	d := t.Demand()
	return d.Content, d.RawPayloads
}

// wantsSpanKind reports whether any connector consumes spans of this kind. A
// plugin hook span is ~12 of the 14 spans a request creates and exists only to
// be exported, so it is not worth creating when nothing reads it.
//
// Callers already handle the ("", nil) return that an absent trace produces, so
// skipping here needs no change at the call sites.
func (t *Tracer) wantsSpanKind(kind schemas.SpanKind) bool {
	if kind != schemas.SpanKindPlugin {
		return true
	}
	return t.Demand().PluginSpans
}

// TraceDemand is the union of what the attached connectors read. It is computed
// once at registration and loaded atomically, so the per-request path never
// rebuilds it.
//
// Producing what nobody consumes is the single largest cost in the tracing path:
// with no connector attached the trace was still deep-cloned for export, and
// message content was still summarized and marshalled.
type TraceDemand struct {
	// Any is false when no observability plugin is attached at all.
	Any bool
	// Content is true when at least one connector reads message content.
	Content bool
	// PluginSpans is true when at least one connector exports plugin hook spans
	// or decomposes them into an overhead breakdown.
	PluginSpans bool
	// RawPayloads is true only when a connector explicitly asks; unstated means false.
	RawPayloads bool
}

// Demand returns the connector demand union.
//
// Before SetObservabilityPlugins has run, demand is unknown rather than absent,
// so full demand is returned: a request in flight during boot must not lose
// attributes or spans that a connector registered a moment later would have
// wanted. Declaring an empty plugin set is what expresses "nothing is listening".
func (t *Tracer) Demand() TraceDemand {
	if t == nil {
		return fullTraceDemand
	}
	if d := t.cachedDemand.Load(); d != nil {
		return *d
	}
	return fullTraceDemand
}

// fullTraceDemand is the fail-safe: produce everything when demand is unknown.
// RawPayloads stays false: opt-in, so "unknown" cannot mean "build them".
var fullTraceDemand = TraceDemand{Any: true, Content: true, PluginSpans: true}

// ShouldCaptureRequestHeaders reports whether any observability plugin has opted into
// request-header capture (by implementing RequestHeaderPatterns). Derived from the cached
// pattern union computed in SetObservabilityPlugins, so there is no per-request recompute.
func (t *Tracer) ShouldCaptureRequestHeaders() bool {
	cached := t.cachedHdrPatterns.Load()
	return cached != nil && len(*cached) > 0
}

// CollectRequestHeaderPatterns returns the deduplicated union of header patterns
// requested by all observability plugins. The middleware uses this to capture only
// matched headers onto the trace, keeping the trace lean. The union is precomputed in
// SetObservabilityPlugins; this is a single atomic load.
func (t *Tracer) CollectRequestHeaderPatterns() []string {
	cached := t.cachedHdrPatterns.Load()
	if cached == nil {
		return nil
	}
	return *cached
}

// SetTraceRequestHeaders filters the given request headers down to the union of
// patterns requested by observability plugins and stores the matched subset on the
// trace. Header keys are expected to be lowercased by the caller.
func (t *Tracer) SetTraceRequestHeaders(traceID string, headers map[string]string) {
	if len(headers) == 0 {
		return
	}
	patterns := t.CollectRequestHeaderPatterns()
	// Redact credential-bearing headers once, here at the single capture point, so
	// every connector reading trace.RequestHeaders (Datadog, OTEL, BigQuery, Kafka,
	// Pub/Sub) exports redacted values even under a broad pattern like "*".
	matched := schemas.RedactSensitiveHeaders(schemas.FilterHeaders(headers, patterns))
	if len(matched) == 0 {
		return
	}
	t.store.SetRequestHeaders(traceID, matched)
}

// SetTraceAttribute sets a trace-level attribute. Trace attributes are never
// exported as OTEL/Datadog span attributes; observability connectors read them
// directly off the completed trace.
func (t *Tracer) SetTraceAttribute(traceID string, key string, value any) {
	t.store.SetTraceAttribute(traceID, key, value)
}

// MergeTraceDimensions adds dims to the trace's dimensions, overwriting a name already there.
func (t *Tracer) MergeTraceDimensions(traceID string, dims map[string]string) {
	if len(dims) == 0 {
		return
	}
	t.store.GetTrace(traceID).MergeDimensions(dims)
}

// SetTraceRedactionReplacements stores phase-scoped connector-facing replacements on a trace.
func (t *Tracer) SetTraceRedactionReplacements(traceID string, phase schemas.RedactionPhase, replacements map[string]string) {
	if t == nil || t.store == nil || strings.TrimSpace(traceID) == "" || len(replacements) == 0 {
		return
	}
	trace := t.store.GetTrace(strings.TrimSpace(traceID))
	if trace == nil {
		return
	}
	trace.SetRedactionReplacements(phase, replacements)
}

// CreateTrace creates a new trace with optional parent ID and returns the trace ID.
func (t *Tracer) CreateTrace(parentID string, requestID ...string) string {
	return t.store.CreateTrace(parentID, requestID...)
}

// EndTrace completes a trace and returns the trace data for observation/export.
// The returned trace should be released after use by calling ReleaseTrace.
func (t *Tracer) EndTrace(traceID string) *schemas.Trace {
	trace := t.store.CompleteTrace(traceID)
	if trace == nil {
		return nil
	}
	// Note: Caller is responsible for releasing the trace after plugin processing
	// by calling ReleaseTrace on the store or letting GC handle it
	return trace
}

// ReleaseTrace returns the trace to the pool for reuse.
// Should be called after EndTrace when the trace data is no longer needed.
func (t *Tracer) ReleaseTrace(trace *schemas.Trace) {
	t.store.ReleaseTrace(trace)
}

// spanHandle is the concrete implementation of schemas.SpanHandle for Tracer.
// It carries the trace and span IDs plus a direct pointer to the span. The pointer
// lets EndSpan/SetAttribute/SpanFromHandle skip the GetTrace + linear GetSpan lookup
// on the hot path (a request creates dozens of spans, and the scan was O(n) per end,
// i.e. O(n^2) per request). The ID fields remain as a fallback for handles created
// without a span pointer, and so the handle stays valid if the pointer is ever nil.
type spanHandle struct {
	traceID string
	spanID  string
	span    *schemas.Span
}

// StartSpan creates a new span as a child of the current span in context.
// It reads the trace ID and parent span ID from context, creates the span,
// and returns an updated context with the new span ID.
//
// Parent span resolution order:
// 1. BifrostContextKeySpanID - existing span in this service (for child spans)
// 2. BifrostContextKeyParentSpanID - incoming parent from W3C traceparent (for root spans)
// 3. No parent - creates a root span with no parent
func (t *Tracer) StartSpan(ctx context.Context, name string, kind schemas.SpanKind) (context.Context, schemas.SpanHandle) {
	spanID, handle := t.StartSpanID(ctx, name, kind)
	if handle == nil {
		return ctx, nil
	}
	// Update context with new span ID for child-span linking.
	return context.WithValue(ctx, schemas.BifrostContextKeySpanID, spanID), handle
}

// StartSpanID creates a span exactly like StartSpan but returns the new span's ID
// instead of wrapping ctx in a context.WithValue node. Callers that only need the
// ID (e.g. to mirror it into a *BifrostContext via SetValue, as the plugin-hook
// pipeline does) use this to avoid a valueCtx allocation per span. Returns
// ("", nil) when there is no trace in ctx or span creation fails.
func (t *Tracer) StartSpanID(ctx context.Context, name string, kind schemas.SpanKind) (string, schemas.SpanHandle) {
	traceID := GetTraceID(ctx)
	if traceID == "" {
		return "", nil
	}
	if !t.wantsSpanKind(kind) {
		return "", nil
	}

	// Get parent span ID from context - first check for existing span in this service
	parentSpanID, _ := ctx.Value(schemas.BifrostContextKeySpanID).(string)

	// If no existing span, check for incoming parent span ID from W3C traceparent header
	// This links the root span of this service to the upstream service's span
	if parentSpanID == "" {
		parentSpanID, _ = ctx.Value(schemas.BifrostContextKeyParentSpanID).(string)
	}

	var span *schemas.Span
	if parentSpanID != "" {
		span = t.store.StartChildSpan(traceID, parentSpanID, name, kind)
	} else {
		span = t.store.StartSpan(traceID, name, kind)
	}
	if span == nil {
		return "", nil
	}
	return span.SpanID, &spanHandle{traceID: traceID, spanID: span.SpanID, span: span}
}

// EndSpan completes a span with the given status and message.
func (t *Tracer) EndSpan(handle schemas.SpanHandle, status schemas.SpanStatus, statusMsg string) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	// Fast path: end via the cached pointer, skipping the trace + linear span lookup.
	// EndIfMatch guards against a pooled span that ReleaseTrace/TTL cleanup recycled
	// out from under this handle; on a miss we fall back to the by-ID lookup, which
	// no-ops safely when the trace is gone.
	if h.span != nil && h.span.EndIfMatch(h.spanID, status, statusMsg) {
		return
	}
	t.store.EndSpan(h.traceID, h.spanID, status, statusMsg, nil)
}

// SetAttribute sets an attribute on the span identified by the handle.
func (t *Tracer) SetAttribute(handle schemas.SpanHandle, key string, value any) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	// Fast path: the cached pointer avoids the trace + linear span lookup.
	// SetAttributeIfMatch guards against a recycled pooled span; on a miss we fall
	// back to the by-ID lookup, which no-ops safely when the trace is gone.
	if h.span != nil && h.span.SetAttributeIfMatch(h.spanID, key, value) {
		return
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return
	}
	span := trace.GetSpan(h.spanID)
	if span != nil {
		span.SetAttribute(key, value)
	}
}

// SetSpanStartTime moves the start time of the span identified by the handle.
func (t *Tracer) SetSpanStartTime(handle schemas.SpanHandle, start time.Time) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	if h.span != nil && h.span.SetStartTimeIfMatch(h.spanID, start) {
		return
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return
	}
	trace.GetSpan(h.spanID).SetStartTimeIfMatch(h.spanID, start)
}

// SpanFromHandle resolves the *Span for a handle once. Callers writing many
// attributes use it to avoid a trace+span lookup per attribute; span.SetAttribute
// is nil-safe, so a nil return is fine to write against.
func (t *Tracer) SpanFromHandle(handle schemas.SpanHandle) *schemas.Span {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return nil
	}
	// Return the cached pointer only if it still refers to this handle's span;
	// MatchesID rejects a span the pool recycled to another trace, falling back to
	// the by-ID lookup (nil when the trace is gone).
	if h.span != nil && h.span.MatchesID(h.spanID) {
		return h.span
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return nil
	}
	return trace.GetSpan(h.spanID)
}

// GetSpanHandleByID retrieves a span handle for the given trace and span ID.
// If spanID is nil, it returns a handle for the trace's root span.
func (t *Tracer) GetSpanHandleByID(traceID string, spanID *string) schemas.SpanHandle {
	if traceID == "" {
		return nil
	}
	trace := t.store.GetTrace(traceID)
	if trace == nil {
		return nil
	}
	if spanID == nil {
		if trace.RootSpan == nil {
			return nil
		}
		return &spanHandle{traceID: traceID, spanID: trace.RootSpan.SpanID, span: trace.RootSpan}
	}
	if *spanID == "" {
		return nil
	}
	span := trace.GetSpan(*spanID)
	if span == nil {
		return nil
	}
	return &spanHandle{traceID: traceID, spanID: *spanID, span: span}
}

// AddEvent adds a timestamped event to the span identified by the handle.
func (t *Tracer) AddEvent(handle schemas.SpanHandle, name string, attrs map[string]any) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return
	}
	span := trace.GetSpan(h.spanID)
	if span != nil {
		span.AddEvent(schemas.SpanEvent{
			Name:       name,
			Timestamp:  time.Now(),
			Attributes: attrs,
		})
	}
}

// PopulateLLMRequestAttributes populates all LLM-specific request attributes on the span.
func (t *Tracer) PopulateLLMRequestAttributes(handle schemas.SpanHandle, req *schemas.BifrostRequest) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil || req == nil {
		return
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return
	}
	span := trace.GetSpan(h.spanID)
	if span == nil {
		return
	}

	// The typed record is the source of truth; the attribute map is rendered
	// from it so both paths cannot drift. Connectors read span.LLM directly as
	// they migrate off the map.
	llm := BuildLLMSpanData(req, nil, nil, t.spanBuildOptions())
	span.LLM = llm
	// Rendering the record into the attribute map is only worth doing when a
	// connector will read it; it is the single largest allocation left on the
	// path. The typed record is always attached, so a connector registered
	// mid-flight still finds the data, just not the map form.
	var attrs map[string]any
	if t.Demand().Any {
		attrs = llm.Attributes()
		span.SetAttributes(attrs)
	}

	// Propagate input messages and request model to root span so observability backends (e.g. Langfuse)
	// can display Input and model name at the top-level trace without requiring users to drill into llm.call.
	if rootSpan := trace.RootSpan; rootSpan != nil && rootSpan.SpanID != span.SpanID {
		var inputText string
		switch req.RequestType {
		case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
			if req.ChatRequest != nil && len(req.ChatRequest.Input) > 0 {
				last := req.ChatRequest.Input[len(req.ChatRequest.Input)-1]
				inputText = extractMessageContent(last.Content)
			}
		case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
			if req.ResponsesRequest != nil && len(req.ResponsesRequest.Input) > 0 {
				last := req.ResponsesRequest.Input[len(req.ResponsesRequest.Input)-1]
				inputText = extractResponsesMessageTextContent(&last)
			}
		}
		if inputText != "" {
			rootSpan.SetAttribute(schemas.AttrInputMessages, inputText)
		} else if v, ok := attrs[schemas.AttrInputMessages]; ok {
			rootSpan.SetAttribute(schemas.AttrInputMessages, v)
		}
		if v, ok := attrs[schemas.AttrRequestModel]; ok {
			rootSpan.SetAttribute(schemas.AttrRequestModel, v)
		}
		if v, ok := attrs[schemas.AttrProviderName]; ok {
			rootSpan.SetAttribute(schemas.AttrProviderName, v)
		}
	}
}

// PopulateLLMResponseAttributes populates all LLM-specific response attributes on the span.
func (t *Tracer) PopulateLLMResponseAttributes(ctx *schemas.BifrostContext, handle schemas.SpanHandle, resp *schemas.BifrostResponse, err *schemas.BifrostError) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	trace := t.store.GetTrace(h.traceID)
	if trace == nil {
		return
	}
	span := trace.GetSpan(h.spanID)
	if span == nil {
		return
	}
	// Hold the payload rather than re-reading span.LLM below: ReleaseTrace resets a
	// pooled span mid-call, nils the field, and the later derefs would panic.
	llm := span.EnsureLLMIfMatch(h.spanID)
	if llm == nil {
		return
	}
	ApplyResponse(llm, resp, err, t.spanBuildOptions())
	var respAttrs map[string]any
	if t.Demand().Any {
		respAttrs = llm.ResponseAttributes()
	}
	// A cancelled stream arrives here with an accumulated response whose usage
	// is missing the final chunk, so its aggregate token counts read zero. When
	// the error carries the authoritative BilledUsage, drop those zeros from
	// the response side: PopulateErrorAttributes gates its own emissions on
	// > 0, so a zero stamped here would survive the merge and turn "not
	// recorded" into a false zero on the span.
	billed := err != nil && err.ExtraFields.BilledUsage != nil
	// The billed usage carries the provider-reported usage.cost. When the
	// provider is configured with ignore_provider_cost, keep it off the span so
	// only Bifrost's own pricing below can set the cost attributes.
	dropProviderCost := billed && t.pricingManager.IsProviderCostIgnored(err.ExtraFields.Provider)
	for k, v := range respAttrs {
		if billed && (k == schemas.AttrInputTokens || k == schemas.AttrOutputTokens || k == schemas.AttrTotalTokens) {
			if n, ok := v.(int); ok && n == 0 {
				continue
			}
		}
		if dropProviderCost && (k == schemas.AttrUsageCost || strings.HasPrefix(k, "bifrost.cost.")) {
			continue
		}
		if k == schemas.AttrFinishReasons {
			// Spec: gen_ai.response.finish_reasons (string[]) belongs on the GenAI (llm.call) span.
			span.SetAttribute(schemas.AttrFinishReasons, v)
			// legacy: also expose the singular scalar finish_reason (first element) for back-compat.
			if reasons, ok := v.([]string); ok && len(reasons) > 0 {
				span.SetAttribute(schemas.AttrFinishReason, reasons[0])
			}
			continue
		}
		span.SetAttribute(k, v)
	}
	span.SetAttributes(PopulateErrorAttributes(err))

	// Not in PopulateErrorAttributes: that sees only the error, whose
	// ExtraFields.RequestType is empty until the request settles.
	// Prefer the typed record; fall back to the attribute for spans whose request
	// side was never populated (a failure before dispatch).
	requestType := string(llm.RequestType)
	if requestType == "" {
		if raw, ok := span.GetAttribute(schemas.AttrLegacyRequestType); ok {
			requestType, _ = raw.(string)
		}
	}
	var errorType schemas.ErrorType
	if requestType != "" {
		if errorType = schemas.ClassifyErrorType(err, schemas.RequestType(requestType)); errorType != "" {
			// Plain string: readers assert .(string); a defined type is dropped.
			span.SetAttribute(schemas.AttrBifrostErrorType, string(errorType))
			// Mirrored onto the typed record the attribute map renders from.
			if llm.Error != nil {
				llm.Error.Type = string(errorType)
			}
		}
	}

	// Enrichment dimensions derivable only post-response, attached here so every
	// connector reads them from one place (see core/schemas EnrichmentDims):
	//   - alias: the originally requested model when it differs from the resolved
	//     model (an alias was matched or a fallback swapped the model).
	//   - routing_engine_used: the comma-joined set of routing engines that handled
	//     the request; the context list is only complete once routing has run.
	if resp != nil {
		ef := resp.GetExtraFields()
		if ef.ResolvedModelUsed != "" && ef.ResolvedModelUsed != ef.OriginalModelRequested && ef.OriginalModelRequested != "" {
			span.SetAttribute(schemas.AttrBifrostAlias, ef.OriginalModelRequested)
		}
	}
	// Recorded on the typed dimensions as well as the attribute keys, so a
	// connector reading span.Enrichment sees the same post-response values.
	if engines, ok := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string); ok && len(engines) > 0 {
		span.EnsureEnrichment().RoutingEnginesUsed = engines
		span.SetAttribute(schemas.AttrBifrostRoutingEngineUsed, strings.Join(engines, ","))
	}
	if tier, ok := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityTier).(string); ok && tier != "" {
		span.EnsureEnrichment().ComplexityTier = tier
		span.SetAttribute(schemas.AttrBifrostComplexityTier, tier)
	}
	if mechanism, ok := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityMechanism).(string); ok && mechanism != "" {
		span.EnsureEnrichment().ComplexityMechanism = mechanism
		span.SetAttribute(schemas.AttrBifrostComplexityMechanism, mechanism)
	}
	if score, ok := ctx.Value(schemas.BifrostContextKeyGovernanceComplexityScore).(float64); ok {
		span.EnsureEnrichment().ComplexityScore = &score
		span.SetAttribute(schemas.AttrBifrostComplexityScore, score)
	}

	// Populate cost using the pricing manager. BilledUsage wins when it is
	// present: it is what the provider actually charged for a failed or cancelled
	// turn. A cancelled stream still yields a non-nil accumulated response (see
	// providers/utils, which passes both accumulatedResp and err), but that
	// response is missing the final usage chunk, so pricing it would report 0.
	priceable := t.pricingManager != nil && t.Demand().Any
	if priceable && err != nil && err.ExtraFields.BilledUsage != nil {
		// Core calls BifrostError.PopulateExtraFields around RunPostLLMHooks, so
		// Provider / RequestType / the model fields are always set here.
		ef := err.ExtraFields
		model := ef.ResolvedModelUsed
		if model == "" {
			model = ef.OriginalModelRequested
		}
		cost := t.pricingManager.CalculateCostForUsage(
			ef.BilledUsage,
			ef.Provider,
			model,
			ef.RequestType,
			modelcatalog.PricingLookupScopesFromContext(ctx, string(ef.Provider)),
		)
		// When the catalog cannot price the model, fall back to the cost the
		// provider itself reported (deep-copied into BilledUsage by
		// attachBilledUsageFromContext) rather than discarding it, unless the
		// provider is configured with ignore_provider_cost.
		if cost == 0 && ef.BilledUsage.Cost != nil && !t.pricingManager.IsProviderCostIgnored(ef.Provider) {
			cost = ef.BilledUsage.Cost.TotalCost
		}
		// Guarded write: a resp == nil failure emitted no cost attribute before
		// this path existed, and consumers rely on distinguishing "no cost
		// recorded" from a genuine zero (see plugins/logging, which guards the
		// same way).
		if cost > 0 {
			span.SetAttribute(schemas.AttrUsageCost, cost)
		}
	} else if priceable && resp != nil {
		scopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(resp.GetExtraFields().Provider))
		if breakdown := t.pricingManager.CalculateCostBreakdown(resp, scopes); breakdown != nil {
			llm.Cost = breakdown
			span.SetAttributes(schemas.CostAttributes(breakdown))
		} else {
			span.SetAttribute(schemas.AttrUsageCost, 0.0)
		}
	}

	// Propagate output messages, response model, and finish reasons to root span so observability backends (e.g. Langfuse)
	// can display Output and model name at the top-level trace without requiring users to drill into llm.call.
	if rootSpan := trace.RootSpan; rootSpan != nil && rootSpan.SpanID != span.SpanID {
		var outputText string
		if resp != nil {
			if resp.ChatResponse != nil && len(resp.ChatResponse.Choices) > 0 {
				choice := resp.ChatResponse.Choices[0]
				if choice.ChatNonStreamResponseChoice != nil && choice.ChatNonStreamResponseChoice.Message != nil {
					outputText = extractMessageContent(choice.ChatNonStreamResponseChoice.Message.Content)
				}
			} else if resp.ResponsesResponse != nil {
				for _, msg := range extractResponsesOutputMessages(resp.ResponsesResponse) {
					if msg.Content != "" {
						outputText = msg.Content
						break
					}
				}
			}
		}
		if outputText != "" {
			rootSpan.SetAttribute(schemas.AttrOutputMessages, outputText)
		} else if v, ok := respAttrs[schemas.AttrOutputMessages]; ok {
			rootSpan.SetAttribute(schemas.AttrOutputMessages, v)
		}
		if v, ok := respAttrs[schemas.AttrResponseModel]; ok {
			rootSpan.SetAttribute(schemas.AttrResponseModel, v)
		}
		if v, ok := respAttrs[schemas.AttrFinishReasons]; ok {
			rootSpan.SetAttribute(schemas.AttrFinishReasons, v)
		}
		// Only an HTTP status here cannot tell a model refusal from a provider outage.
		rootSpan.SetAttributes(schemas.RootSpanErrorAttributes(err, errorType))
	}
}

// Marks a trace as still being written by a worker, so the HTTP side skips
// CompleteAndFlushTrace. The stored channel closes once the transport has attached its
// own logs, which the worker waits for.
func (t *Tracer) DeferTraceCompletion(traceID string) {
	if t == nil || traceID == "" {
		return
	}
	t.deferredCompletions.LoadOrStore(traceID, make(chan struct{}))
}

// Reports that the transport is done, releasing the worker to complete the trace.
// Idempotent: the defer can run more than once.
func (t *Tracer) SignalTransportHandoff(traceID string) {
	if t == nil || traceID == "" {
		return
	}
	if v, ok := t.deferredCompletions.Load(traceID); ok {
		if ch, ok := v.(chan struct{}); ok {
			select {
			case <-ch: // already signalled
			default:
				close(ch)
			}
		}
	}
}

// AwaitTransportHandoff blocks until the transport has handed the trace over.
func (t *Tracer) AwaitTransportHandoff(traceID string) {
	if t == nil || traceID == "" {
		return
	}
	t.awaitTransportHandoff(traceID, transportHandoffBudget)
}

// Only has to cover a transport that died before reaching its defer.
const transportHandoffBudget = 5 * time.Second

// Normally already closed, since the transport defer runs as soon as the handler returns.
func (t *Tracer) awaitTransportHandoff(traceID string, budget time.Duration) {
	v, ok := t.deferredCompletions.Load(traceID)
	if !ok {
		return
	}
	ch, ok := v.(chan struct{})
	if !ok {
		return
	}
	select {
	case <-ch:
	case <-time.After(budget):
		if t.logger != nil {
			t.logger.Warn("tracing: transport never handed off trace %s; completing without its plugin logs", traceID)
		}
	}
}

// Reports whether a worker still owns this trace.
func (t *Tracer) IsTraceCompletionDeferred(traceID string) bool {
	if t == nil || traceID == "" {
		return false
	}
	_, ok := t.deferredCompletions.Load(traceID)
	return ok
}

// Drops the marker once the worker has completed the trace.
func (t *Tracer) ClearTraceCompletionDeferral(traceID string) {
	if t == nil || traceID == "" {
		return
	}
	t.deferredCompletions.Delete(traceID)
}

// HoldTraceFlush keeps CompleteAndFlushTrace from exporting the trace until the
// returned release runs, so a background writer (e.g. an output guardrail
// evaluating after the response was delivered) can still add spans to it. A
// flush requested while held runs on the last release. Unlike
// DeferTraceCompletion, the transport still completes the trace as usual; only
// the export waits. A trace that already ended gets a no-op release.
//
// Take the hold while the request is still being handled (e.g. from a plugin
// hook), before the trace completes. A hold taken once completion has started
// does not delay the export, and spans written under it may be dropped.
// Closing that window would serialize every request's completion with
// admission, so it is left to the caller's ordering instead.
func (t *Tracer) HoldTraceFlush(traceID string) func() {
	traceID = strings.TrimSpace(traceID)
	if t == nil || traceID == "" || t.store == nil || t.store.GetTrace(traceID) == nil {
		return func() {}
	}
	t.flushHoldsMu.Lock()
	hold, _ := t.flushHolds.LoadOrStore(traceID, &flushHold{})
	hold.(*flushHold).count++
	t.flushHoldsMu.Unlock()
	return sync.OnceFunc(func() { t.releaseTraceFlush(traceID) })
}

// releaseTraceFlush drops one hold and, on the last one, runs the flush that
// was requested while the trace was held.
func (t *Tracer) releaseTraceFlush(traceID string) {
	t.flushHoldsMu.Lock()
	value, ok := t.flushHolds.Load(traceID)
	if !ok {
		t.flushHoldsMu.Unlock()
		return
	}
	hold := value.(*flushHold)
	hold.count--
	if hold.count > 0 {
		t.flushHoldsMu.Unlock()
		return
	}
	t.flushHolds.Delete(traceID)
	t.flushHoldsMu.Unlock()
	if hold.requested {
		t.CompleteAndFlushTrace(traceID)
	}
}

// deferHeldFlush records a flush requested while the trace is held and reports
// whether it was held, in which case the last release runs the flush.
func (t *Tracer) deferHeldFlush(traceID string) bool {
	if _, ok := t.flushHolds.Load(traceID); !ok {
		return false
	}
	t.flushHoldsMu.Lock()
	defer t.flushHoldsMu.Unlock()
	value, ok := t.flushHolds.Load(traceID)
	if !ok {
		return false
	}
	value.(*flushHold).requested = true
	return true
}

// flushHeldTraces runs every flush still waiting on a hold, so shutdown exports
// those traces without the late spans instead of losing them.
func (t *Tracer) flushHeldTraces() {
	var requested []string
	t.flushHoldsMu.Lock()
	t.flushHolds.Range(func(key, value any) bool {
		t.flushHolds.Delete(key)
		if value.(*flushHold).requested {
			requested = append(requested, key.(string))
		}
		return true
	})
	t.flushHoldsMu.Unlock()
	for _, traceID := range requested {
		t.CompleteAndFlushTrace(traceID)
	}
}

// StoreDeferredSpan stores a span handle for later completion (used for streaming requests).
// The span handle is stored keyed by trace ID so it can be retrieved when the stream completes.
func (t *Tracer) StoreDeferredSpan(traceID string, handle schemas.SpanHandle) {
	h, ok := handle.(*spanHandle)
	if !ok || h == nil {
		return
	}
	t.store.StoreDeferredSpan(traceID, h.spanID)
}

// GetDeferredSpanHandle retrieves a deferred span handle by trace ID.
// Returns nil if no deferred span exists for the given trace ID.
func (t *Tracer) GetDeferredSpanHandle(traceID string) schemas.SpanHandle {
	info := t.store.GetDeferredSpan(traceID)
	if info == nil {
		return nil
	}
	return &spanHandle{traceID: traceID, spanID: info.SpanID}
}

// ClearDeferredSpan removes the deferred span handle for a trace ID.
// Should be called after the deferred span has been completed.
func (t *Tracer) ClearDeferredSpan(traceID string) {
	t.store.ClearDeferredSpan(traceID)
}

// GetDeferredSpanID returns the span ID for the deferred span.
// Returns empty string if no deferred span exists.
func (t *Tracer) GetDeferredSpanID(traceID string) string {
	info := t.store.GetDeferredSpan(traceID)
	if info == nil {
		return ""
	}
	return info.SpanID
}

// AddStreamingChunk tracks TTFT and chunk count for the deferred span.
// Chunk contents are no longer stored here; full content accumulation is handled
// by the embedded streaming.Accumulator (via ProcessStreamingChunk) for plugins.
func (t *Tracer) AddStreamingChunk(traceID string, response *schemas.BifrostResponse) {
	if traceID == "" || response == nil {
		return
	}
	if firstChunk := t.store.appendStreamingChunk(traceID, response); !firstChunk.IsZero() {
		t.stampTimeToFirstToken(traceID, firstChunk)
	}
}

// stampTimeToFirstToken records request receipt to first chunk on the llm.call and
// root spans. Measured from trace creation, so it covers the whole client wait.
func (t *Tracer) stampTimeToFirstToken(traceID string, firstChunk time.Time) {
	trace := t.store.GetTrace(traceID)
	if trace == nil || trace.StartTime.IsZero() {
		return
	}
	ms := float64(firstChunk.Sub(trace.StartTime).Nanoseconds()) / 1e6
	if ms <= 0 {
		return
	}
	if spanID := t.GetDeferredSpanID(traceID); spanID != "" {
		trace.GetSpan(spanID).SetAttribute(schemas.AttrBifrostTimeToFirstTokenMs, ms)
	}
	trace.RootSpan.SetAttribute(schemas.AttrBifrostTimeToFirstTokenMs, ms)
}

// GetAccumulatedChunks returns the accumulated response, TTFT, and chunk count for the deferred span.
// The response is built from the streaming accumulator during the final ProcessStreamingChunk call
// and stored on the DeferredSpanInfo. Returns nil response if no accumulated data is available
// (e.g., when no plugin calls ProcessStreamingChunk).
func (t *Tracer) GetAccumulatedChunks(traceID string) (*schemas.BifrostResponse, int64, int) {
	ttftNs, chunkCount := t.store.GetAccumulatedData(traceID)
	resp := t.store.GetAccumulatedResponse(traceID)
	return resp, ttftNs, chunkCount
}

// CreateStreamAccumulator creates a new stream accumulator for the given trace ID.
// This should be called at the start of a streaming request.
func (t *Tracer) CreateStreamAccumulator(traceID string, startTime time.Time) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.CreateStreamAccumulator(traceID, startTime)
}

// PauseStream marks the active streaming response identified by traceID as paused.
// While paused, post-processed chunks are buffered (not delivered to the client) but
// PostLLMHooks continue to fire. Idempotent. No-op if no accumulator is associated.
func (t *Tracer) PauseStream(traceID string) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.PauseStream(traceID)
}

// ResumeStream resumes a previously paused stream. Buffered chunks are flushed to
// the client in order, then live streaming continues. Idempotent.
func (t *Tracer) ResumeStream(traceID string) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.ResumeStream(traceID)
}

// ResumeStreamWithReplayInterval arms fixed-interval replay after the in-flight chunk reaches the core gate.
func (t *Tracer) ResumeStreamWithReplayInterval(traceID string, eventInterval time.Duration) bool {
	if traceID == "" || t.accumulator == nil {
		return false
	}
	return t.accumulator.ResumeStreamWithReplayInterval(traceID, eventInterval)
}

// ClearPausedStreamBuffer drops chunks buffered while traceID is paused.
func (t *Tracer) ClearPausedStreamBuffer(traceID string) error {
	if traceID == "" || t.accumulator == nil {
		return nil
	}
	return t.accumulator.ClearPausedStreamBuffer(traceID)
}

// TransformPausedStreamBuffer forwards atomic rewrites of paused client chunks to the streaming accumulator.
func (t *Tracer) TransformPausedStreamBuffer(traceID string, transform schemas.PausedStreamBufferTransform) error {
	if t == nil || t.accumulator == nil {
		return errors.New("stream accumulator is not configured")
	}
	return t.accumulator.TransformPausedStreamBuffer(traceID, transform)
}

// EndStream terminates the streaming response. Any buffered chunks are flushed
// first; if err is non-nil it is then delivered as a terminal error chunk. After
// EndStream, all further provider chunks are dropped (PostLLMHook still fires).
func (t *Tracer) EndStream(traceID string, err *schemas.BifrostError) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.EndStream(traceID, err)
}

// WaitForFlusher blocks until the gate flusher for traceID has finished
// delivering buffered chunks (or aborted via ctx cancellation). Used by
// provider close paths to coordinate with paused streams. See
// schemas.Tracer.WaitForFlusher for full semantics.
func (t *Tracer) WaitForFlusher(traceID string) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.WaitForFlusher(traceID)
}

// IsStreamEnded reports whether the gate for traceID is in the Ended state.
// See schemas.Tracer.IsStreamEnded for full semantics.
func (t *Tracer) IsStreamEnded(traceID string) bool {
	if traceID == "" || t.accumulator == nil {
		return false
	}
	return t.accumulator.IsStreamEnded(traceID)
}

// IsStreamPaused reports whether the gate for traceID is currently Paused.
// See schemas.Tracer.IsStreamPaused for full semantics.
func (t *Tracer) IsStreamPaused(traceID string) bool {
	if traceID == "" || t.accumulator == nil {
		return false
	}
	return t.accumulator.IsStreamPaused(traceID)
}

// GetAccumulatedResponse returns a snapshot BifrostResponse built on demand
// from the accumulator's current chunks. See schemas.Tracer.GetAccumulatedResponse
// for full semantics.
func (t *Tracer) GetAccumulatedResponse(traceID string) *schemas.BifrostResponse {
	if traceID == "" || t.accumulator == nil {
		return nil
	}
	return t.accumulator.GetAccumulatedResponse(traceID)
}

// GateSend delivers a stream chunk through the pause/resume/end gate. Replaces
// direct channel sends in provider helpers so plugin-driven pause/resume can
// take effect. See schemas.Tracer.GateSend for full semantics.
func (t *Tracer) GateSend(traceID string, chunk *schemas.BifrostStreamChunk, isFinal, isHardErr bool, ch chan *schemas.BifrostStreamChunk, ctx *schemas.BifrostContext) (ok bool) {
	if t.accumulator == nil || traceID == "" {
		// Fallback to direct send when no accumulator is wired (defensive).
		// Recover from "send on closed channel" so a closed consumer cannot
		// crash the provider goroutine — matches NoOpTracer.GateSend and
		// GateSendChunk's non-gated fast path.
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		if ctx == nil {
			ch <- chunk
			return true
		}
		select {
		case ch <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}
	return t.accumulator.GateSend(traceID, chunk, isFinal, isHardErr, ch, ctx)
}

// CleanupStreamAccumulator removes the stream accumulator for the given trace ID.
// This should be called after the streaming request is complete.
func (t *Tracer) CleanupStreamAccumulator(traceID string) {
	if traceID == "" || t.accumulator == nil {
		if t.store != nil && t.store.logger != nil {
			t.store.logger.Error("traceID or accumulator is nil in CleanupStreamAccumulator")
		}
		return
	}
	if err := t.accumulator.CleanupStreamAccumulator(traceID); err != nil {
		if t.store != nil && t.store.logger != nil {
			t.store.logger.Error("error in CleanupStreamAccumulator: %v", err)
		}
	}
}

// ResetStreamAccumulator drops the chunks accumulated for the given trace ID so a
// retried stream attempt starts clean.
func (t *Tracer) ResetStreamAccumulator(traceID string) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.ResetStreamAccumulator(traceID)
}

// ForceCleanupStreamAccumulator reaps the stream accumulator for the given trace
// ID regardless of its reference counter. It is the guaranteed end-of-stream
// backstop, called from the transport's trace completer once the stream has fully
// drained, so an aborted or otherwise non-cleanly-terminated stream (or a
// multi-plugin refcount imbalance) cannot leak its accumulator.
func (t *Tracer) ForceCleanupStreamAccumulator(traceID string) {
	if traceID == "" || t.accumulator == nil {
		return
	}
	t.accumulator.ForceCleanupStreamAccumulator(traceID)
}

// ProcessStreamingChunk processes a streaming chunk and accumulates it.
// Returns the accumulated result when isFinalChunk is true and the stream is complete;
// returns nil for non-final chunks.
// This method is used by plugins to access accumulated streaming data.
// Set isFinalChunk to indicate whether the current chunk is the last in the stream.
func (t *Tracer) ProcessStreamingChunk(ctx *schemas.BifrostContext, traceID string, isFinalChunk bool, result *schemas.BifrostResponse, err *schemas.BifrostError) *schemas.StreamAccumulatorResult {
	if traceID == "" || t.accumulator == nil {
		return nil
	}

	// Create a new context for accumulator that sets the traceID as the accumulator lookup ID.
	accumCtx := schemas.NewBifrostContext(context.Background(), time.Time{})
	accumCtx.SetValue(schemas.BifrostContextKeyAccumulatorID, traceID)
	accumCtx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, isFinalChunk)

	// Forward everything PricingLookupScopesFromContext reads, so the streamed
	// total is priced with the same scopes as the request's cost breakdown. The
	// grant carries the user; the deprecated key covers contexts built without one.
	if ctx != nil {
		if g := ctx.Grant(); g != nil {
			accumCtx.SetGrant(g)
		}
		accumCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, ctx.Value(schemas.BifrostContextKeySelectedKeyID))
		accumCtx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID))
		accumCtx.SetValue(schemas.BifrostContextKeyUserID, ctx.Value(schemas.BifrostContextKeyUserID))
		accumCtx.SetValue(schemas.BifrostContextKeyRequestStartTime, ctx.Value(schemas.BifrostContextKeyRequestStartTime))
	}

	processedResp, processErr := t.accumulator.ProcessStreamingResponse(accumCtx, result, err)
	if processErr != nil || processedResp == nil {
		return nil
	}

	// On final chunk, store the accumulated BifrostResponse on the deferred span
	// so that completeDeferredSpan can populate span attributes (e.g., gen_ai.output.messages)
	if isFinalChunk {
		if bifrostResp := processedResp.ToBifrostResponse(); bifrostResp != nil &&
			(bifrostResp.ChatResponse != nil ||
				bifrostResp.TextCompletionResponse != nil ||
				bifrostResp.SpeechResponse != nil ||
				bifrostResp.TranscriptionResponse != nil ||
				bifrostResp.ImageGenerationResponse != nil ||
				bifrostResp.ResponsesResponse != nil) {
			t.store.SetAccumulatedResponse(traceID, bifrostResp)
		}
	}

	// Convert ProcessedStreamResponse to StreamAccumulatorResult
	accResult := &schemas.StreamAccumulatorResult{
		RequestID:      processedResp.RequestID,
		RequestedModel: processedResp.RequestedModel,
		ResolvedModel:  processedResp.ResolvedModel,
		Provider:       processedResp.Provider,
	}

	if processedResp.Data != nil {
		accResult.Status = processedResp.Data.Status
		accResult.Latency = processedResp.Data.Latency
		accResult.TimeToFirstToken = processedResp.Data.TimeToFirstToken
		accResult.OutputMessage = processedResp.Data.OutputMessage
		accResult.OutputChoices = processedResp.Data.OutputChoices
		accResult.OutputMessages = processedResp.Data.OutputMessages
		accResult.TokenUsage = processedResp.Data.TokenUsage
		// Speed and InferenceGeo ride along inside TokenUsage (providers set them on
		// BifrostLLMUsage for exactly that reason), but service_tier lives on the
		// response envelope, so it has to be copied across explicitly or the tier the
		// accumulator resolved across chunks is lost and the row reprices at standard
		// rates.
		accResult.ServiceTier = processedResp.Data.ServiceTier
		accResult.Cost = processedResp.Data.Cost
		accResult.CacheDebug = processedResp.Data.CacheDebug
		accResult.GuardrailDebug = processedResp.Data.GuardrailDebug
		accResult.ErrorDetails = processedResp.Data.ErrorDetails
		accResult.AudioOutput = processedResp.Data.AudioOutput
		accResult.TranscriptionOutput = processedResp.Data.TranscriptionOutput
		accResult.ImageGenerationOutput = processedResp.Data.ImageGenerationOutput
		accResult.PassthroughOutput = processedResp.Data.PassthroughOutput
		accResult.FinishReason = processedResp.Data.FinishReason
		accResult.RawResponse = processedResp.Data.RawResponse
		accResult.RawResponseFormat = processedResp.Data.RawResponseFormat

		// Fall back to the provider-reported cost when the catalog could not price
		// the stream, unless the provider is configured with ignore_provider_cost.
		// Key the check on the routed provider, as pricing does.
		provider := processedResp.Provider
		if result != nil {
			if ef := result.GetExtraFields(); ef != nil && ef.RoutingInfo.Provider != "" {
				provider = ef.RoutingInfo.Provider
			}
		}
		if (accResult.Cost == nil || *accResult.Cost == 0.0) && accResult.TokenUsage != nil && accResult.TokenUsage.Cost != nil &&
			!t.pricingManager.IsProviderCostIgnored(provider) {
			accResult.Cost = &accResult.TokenUsage.Cost.TotalCost
		}
	}

	if processedResp.RawRequest != nil {
		accResult.RawRequest = *processedResp.RawRequest
	}

	return accResult
}

// GetAccumulator returns the embedded streaming accumulator.
// This is useful for plugins that need direct access to accumulator methods.
func (t *Tracer) GetAccumulator() *streaming.Accumulator {
	return t.accumulator
}

// AttachPluginLogs appends plugin log entries to the trace identified by traceID.
func (t *Tracer) AttachPluginLogs(traceID string, logs []schemas.PluginLogEntry) {
	if len(logs) == 0 || traceID == "" {
		return
	}
	trace := t.store.GetTrace(traceID)
	if trace == nil {
		return
	}
	trace.AppendPluginLogs(logs)
}

// Stop stops the tracer and releases its resources.
// This stops the internal TraceStore's cleanup goroutine.
func (t *Tracer) Stop() {
	// Bounded wait: a connector blocked on an unreachable collector would otherwise
	// hold up shutdown and config reload indefinitely (gRPC exports carry no deadline
	// of their own).
	t.flushHeldTraces()
	t.waitForFlushes(flushStopTimeout)
	if t.store != nil {
		t.store.Stop()
	}
	if t.accumulator != nil {
		t.accumulator.Cleanup()
	}
}

// waitForFlushes waits for in-flight trace exports, giving up after timeout.
// Returns true if every flush completed within the budget.
func (t *Tracer) waitForFlushes(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		t.flushWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		if t.logger != nil {
			t.logger.Warn("timed out after %s waiting for in-flight trace exports; continuing shutdown", timeout)
		}
		return false
	}
}

// CompleteAndFlushTrace ends a trace and forwards it to any observability
// plugins asynchronously. Realtime transports need this explicit flush because
// they bypass the HTTP tracing middleware that normally injects completed traces.
func (t *Tracer) CompleteAndFlushTrace(traceID string) {
	if t == nil {
		return
	}
	if strings.TrimSpace(traceID) == "" {
		return
	}
	traceID = strings.TrimSpace(traceID)
	if t.deferHeldFlush(traceID) {
		return
	}

	// Nothing is listening: end the trace and return it to the pool, skipping the
	// redaction pass, the export snapshot and the flush goroutine. The snapshot
	// alone is ~half of all allocations in the process, and it used to run
	// whether or not a connector existed to receive it.
	var slots []*obsPluginSlot
	if loaded := t.obsPlugins.Load(); loaded != nil {
		slots = *loaded
	}
	if len(slots) == 0 {
		if completedTrace := t.EndTrace(traceID); completedTrace != nil {
			t.ReleaseTrace(completedTrace)
		}
		return
	}

	t.flushWG.Go(func() {
		completedTrace := t.EndTrace(traceID)
		if completedTrace == nil {
			return
		}
		t.exportAndRelease(completedTrace, slots)
	})
}

// exportAndRelease snapshots an ended trace, fans it out to every connector, and
// returns it to the pool. Shared by the normal completion path and the TTL sweep.
func (t *Tracer) exportAndRelease(completedTrace *schemas.Trace, slots []*obsPluginSlot) {
	{
		// Defer release so the pooled trace is returned even if a plugin panics;
		// otherwise an unrecovered panic in this detached goroutine leaks the
		// trace object and takes down the whole process.
		defer t.ReleaseTrace(completedTrace)

		completedTrace.ApplyRedactionReplacements()

		// Give every connector a private, lock-safe snapshot. Late writers may
		// still mutate the pooled spans under the span lock (streaming
		// finalization, redaction), and connectors iterate the attribute maps
		// (directly or via Marshal) — racing them fatals with "concurrent map
		// iteration and map write", which recover() can't catch. One snapshot
		// here covers all connectors.
		exportTrace := completedTrace.SnapshotForExport()

		// Stamp Bifrost's overhead onto the snapshot's root span now that it has
		// ended. Done here — one write, before any connector reads the snapshot —
		// so every trace connector sees the same value on the root span.
		exportTrace.StampOverheadDuration()

		// Connectors receive a copy with the internal overhead-breakdown spans stripped
		// so they don't inflate span volume in OTEL/Datadog/etc.; only plugins that opt
		// in via OverheadSpanConsumer (the logging plugin, which needs them to compute
		// the breakdown) get the full trace. Computed once; returns exportTrace unchanged
		// when there are no breakdown spans to strip.
		connectorTrace := exportTrace.WithoutOverheadBreakdownSpans()

		// A gateway export is detached from the request that produced it.
		t.injectAll(context.Background(), slots, exportTrace.TraceID, false, func(slot *obsPluginSlot) *schemas.Trace {
			// Opt-in consumers (the logging plugin) get the full trace incl. overhead
			// breakdown spans; every other connector gets the stripped copy.
			if consumer, ok := slot.plugin.(schemas.OverheadSpanConsumer); ok && consumer.ConsumesOverheadSpans() {
				return exportTrace
			}
			return connectorTrace
		})

		// injectAll joins before the deferred ReleaseTrace runs: connectors read exportTrace,
		// and the pooled trace it was snapshotted from must not be recycled underneath them.

		// Every connector has returned, so the snapshot's spans can be recycled.
		// This assumes Inject does not retain the trace past its return; the
		// built-in connectors all convert or marshal synchronously.
		exportTrace.ReleaseSnapshot()
	}
}

// injectAll hands a trace to every connector, each on its own goroutine, and waits for all of them.
// traceFor picks the trace a connector receives; nil skips it. It may call the plugin (a capability
// check), so it runs on that connector's goroutine after its slot is taken, under the same panic
// isolation as Inject. A connector at its cap is skipped and counted before its check runs. Each
// connector's inject timeout is derived from ctx, so a caller's deadline bounds every connector.
// With boundedChoice, the choice is bounded by that same timeout: past it the connector is skipped
// and injectAll does not wait for it, the connector keeps its slot until its check returns, and a
// late answer starts no inject. That costs a goroutine and a channel per connector, so only a caller
// whose checks may block (an SDK export, whose plugins answer GatewayTraceConsumer) sets it.
//
// Fan out rather than iterate: a connector doing blocking network I/O can never delay another. This
// used to be a sequential loop, where only the builtin plugin ordering (logging before otel) kept a
// stalled exporter from sitting in front of the logging plugin's DB enqueue - accidental protection
// that any custom or reordered connector would have removed.
func (t *Tracer) injectAll(ctx context.Context, slots []*obsPluginSlot, traceID string, boundedChoice bool, traceFor func(slot *obsPluginSlot) *schemas.Trace) {
	var wg sync.WaitGroup
	for _, slot := range slots {
		// Non-blocking acquire. A saturated connector is skipped and counted; parking
		// yet another goroutine on it is exactly the failure this cap exists to stop.
		select {
		case slot.sem <- struct{}{}:
		default:
			// Throttled: at saturation this fires once per request, which would make
			// the logging itself a second source of load.
			if n := slot.dropped.Add(1); (n == 1 || n%1000 == 0) && t.logger != nil {
				t.logger.Warn("observability plugin %s saturated at %d concurrent injects, skipped trace %s (%d skipped so far)",
					slot.name, cap(slot.sem), traceID, n)
			}
			continue
		}
		wg.Add(1)
		go func(slot *obsPluginSlot) {
			defer wg.Done()
			releaseSlot := true
			defer func() {
				if releaseSlot {
					<-slot.sem
				}
			}()
			// Isolate each plugin callback - one bad observability backend should
			// not crash the server or prevent other plugins from receiving the trace.
			defer func() {
				if r := recover(); r != nil && t.logger != nil {
					t.logger.Error("observability plugin %s panicked during trace injection: %v", slot.name, r)
				}
			}()
			injectCtx, cancel := context.WithTimeout(ctx, slot.injectTimeout)
			defer cancel()
			// The trace is chosen here, on the connector's own goroutine and under its slot, so a
			// capability check that blocks holds only this connector.
			var traceForPlugin *schemas.Trace
			if boundedChoice {
				chosen := make(chan *schemas.Trace, 1)
				go func() { chosen <- t.safeTraceFor(slot, traceFor) }()
				select {
				case traceForPlugin = <-chosen:
				case <-injectCtx.Done():
					releaseSlot = false
					go func() {
						<-chosen
						<-slot.sem
					}()
					if t.logger != nil {
						t.logger.Warn("observability plugin %s did not say whether it takes trace %s within %s, skipped it", slot.name, traceID, slot.injectTimeout)
					}
					return
				}
			} else {
				traceForPlugin = t.safeTraceFor(slot, traceFor)
			}
			if traceForPlugin == nil {
				return
			}
			if err := slot.plugin.Inject(injectCtx, traceForPlugin); err != nil && t.logger != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					t.logger.Warn("observability plugin %s timed out injecting trace %s after %s", slot.name, traceID, slot.injectTimeout)
				} else {
					t.logger.Warn("observability plugin %s failed to inject trace: %v", slot.name, err)
				}
			}
		}(slot)
	}
	wg.Wait()
}

// safeTraceFor runs traceFor for one connector, treating a panic in it as a skipped connector.
func (t *Tracer) safeTraceFor(slot *obsPluginSlot, traceFor func(slot *obsPluginSlot) *schemas.Trace) (trace *schemas.Trace) {
	defer func() {
		if r := recover(); r != nil {
			trace = nil
			if t.logger != nil {
				t.logger.Error("observability plugin %s panicked while choosing its trace: %v", slot.name, r)
			}
		}
	}()
	return traceFor(slot)
}

// ExportTrace hands a trace that did not come from a gateway request - one received from an
// observability SDK - to the same connectors gateway traffic goes to, with the same per-connector
// concurrency cap and inject timeout. Plugins that record gateway requests only are skipped (see
// schemas.GatewayTraceConsumer). It returns once every connector has returned. The trace is the
// caller's and is not pooled or changed.
func (t *Tracer) ExportTrace(ctx context.Context, trace *schemas.Trace) {
	if t == nil || trace == nil {
		return
	}
	var slots []*obsPluginSlot
	if loaded := t.obsPlugins.Load(); loaded != nil {
		slots = *loaded
	}
	t.injectAll(ctx, slots, trace.TraceID, true, func(slot *obsPluginSlot) *schemas.Trace {
		if consumer, ok := slot.plugin.(schemas.GatewayTraceConsumer); ok && consumer.ConsumesGatewayTracesOnly() {
			return nil
		}
		return trace
	})
}

// FlushExpiredTrace exports a trace the TTL sweep is about to discard. A trace only
// expires when its completion never arrived, so dropping it unexported would hide the
// request from every connector while billing still recorded it.
func (t *Tracer) FlushExpiredTrace(trace *schemas.Trace) {
	if t == nil || trace == nil {
		return
	}
	t.deferredCompletions.Delete(trace.TraceID)
	t.flushHoldsMu.Lock()
	t.flushHolds.Delete(trace.TraceID)
	t.flushHoldsMu.Unlock()
	// Spans left open would export with a zero EndTime, so close them as timed out.
	now := time.Now()
	if trace.EndTime.IsZero() {
		trace.EndTime = now
	}
	for _, span := range trace.Spans {
		if span != nil {
			span.EndIfOpen(now, schemas.SpanStatusError, "trace expired before completion")
		}
	}
	var slots []*obsPluginSlot
	if loaded := t.obsPlugins.Load(); loaded != nil {
		slots = *loaded
	}
	if len(slots) == 0 {
		t.ReleaseTrace(trace)
		return
	}
	t.flushWG.Go(func() { t.exportAndRelease(trace, slots) })
}

// ObservabilityDropCounts returns, per observability plugin name, how many traces were
// skipped because that plugin was already at its concurrency cap. A non-zero and rising
// count means the connector's backend is unreachable or too slow to keep up.
func (t *Tracer) ObservabilityDropCounts() map[string]int64 {
	if t == nil {
		return nil
	}
	loaded := t.obsPlugins.Load()
	if loaded == nil {
		return nil
	}
	counts := make(map[string]int64, len(*loaded))
	for _, slot := range *loaded {
		counts[slot.name] = slot.dropped.Load()
	}
	return counts
}

// Ensure Tracer implements schemas.Tracer at compile time
var _ schemas.Tracer = (*Tracer)(nil)
