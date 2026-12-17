package otel

import (
	"context"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/tracing"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// attrMap collapses a []attribute.KeyValue into a lookup for assertions.
func attrMap(kvs []attribute.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		out[string(kv.Key)] = kv.Value.AsString()
	}
	return out
}

// TestBuildMCPSpanAttrsSemconvAndGovernance asserts the MCP metric attribute set carries
// the OTel semconv dimensions plus the flat-named governance labels, and that absent
// optional dimensions are omitted (no empty-value label churn).
func TestBuildMCPSpanAttrsSemconvAndGovernance(t *testing.T) {
	span := &schemas.Span{
		Kind: schemas.SpanKindMCPTool, // a tools/call is a tool invocation
		Attributes: map[string]any{
			schemas.AttrMCPMethodName:       "tools/call",
			schemas.AttrToolName:            "search",
			schemas.AttrNetworkTransport:    "pipe",
			schemas.AttrBifrostVirtualKeyID: "vk_123",
			schemas.AttrBifrostTeamName:     "platform",
			// business unit / customer intentionally absent
		},
	}

	got := attrMap(buildMCPSpanAttrs(span))

	want := map[string]string{
		schemas.AttrMCPMethodName:    "tools/call",
		schemas.AttrToolName:         "search",
		schemas.AttrNetworkTransport: "pipe",
		"virtual_key_id":             "vk_123",
		"team_name":                  "platform",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("attr %q = %q, want %q", k, got[k], v)
		}
	}
	// error.type is added by the recorder only on failure, never by buildMCPSpanAttrs.
	if _, ok := got[schemas.AttrErrorTypeSpec]; ok {
		t.Error("error.type must not be present on a non-error span's attrs")
	}
	// Absent optional governance dims must not appear as empty labels.
	for _, absent := range []string{"customer_id", "business_unit_id", "project_id", "team_id"} {
		if _, ok := got[absent]; ok {
			t.Errorf("absent dimension %q should be omitted, got %q", absent, got[absent])
		}
	}
}

// TestRecordMCPMetricsFromTraceRecordsBothKinds asserts the recorder emits one
// mcp.client.operation.duration sample per MCP span — for BOTH SpanKindMCPTool (tool
// calls) and SpanKindMCPClient (lifecycle) — preferring the wire latency over wall-time,
// tagging error.type on failures, and skipping un-enriched and non-MCP spans.
func TestRecordMCPMetricsFromTraceRecordsBothKinds(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()

	now := time.Now()
	trace := &schemas.Trace{
		Spans: []*schemas.Span{
			{ // tool call → MCPTool; duration from the 2000ms wire latency, not 5s wall-time
				Kind:      schemas.SpanKindMCPTool,
				StartTime: now, EndTime: now.Add(5 * time.Second),
				Status: schemas.SpanStatusOk,
				Attributes: map[string]any{
					schemas.AttrMCPMethodName:            "tools/call",
					schemas.AttrToolName:                 "search",
					schemas.AttrBifrostMCPToolDurationMs: int64(2000),
				},
			},
			{ // lifecycle → MCPClient; wall-time fallback (1s) + error.type
				Kind:      schemas.SpanKindMCPClient,
				StartTime: now, EndTime: now.Add(1 * time.Second),
				Status: schemas.SpanStatusError,
				Attributes: map[string]any{
					schemas.AttrMCPMethodName: "tools/list",
					schemas.AttrErrorTypeSpec: "timeout",
				},
			},
			{ // un-enriched MCP span (no mcp.method.name) → skipped
				Kind:       schemas.SpanKindMCPClient,
				Attributes: map[string]any{},
			},
			{ // non-MCP span → ignored even with an mcp attr present
				Kind:       schemas.SpanKindLLMCall,
				Attributes: map[string]any{schemas.AttrMCPMethodName: "tools/call"},
			},
		},
	}

	(&OtelPlugin{}).recordMCPMetricsFromTrace(context.Background(), m, trace, nil)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	hist := findMCPHistogram(t, &rm)
	if len(hist.DataPoints) != 2 {
		t.Fatalf("data points = %d, want 2 (MCPTool + MCPClient; un-enriched + LLM skipped)", len(hist.DataPoints))
	}

	sawToolCall, sawListTools := false, false
	for _, dp := range hist.DataPoints {
		method, _ := dp.Attributes.Value(attribute.Key(schemas.AttrMCPMethodName))
		switch method.AsString() {
		case "tools/call":
			sawToolCall = true
			if dp.Count != 1 || dp.Sum != 2.0 {
				t.Errorf("tools/call: count=%d sum=%v, want 1 and 2.0 (wire latency)", dp.Count, dp.Sum)
			}
			if _, ok := dp.Attributes.Value(attribute.Key(schemas.AttrErrorTypeSpec)); ok {
				t.Error("tools/call: error.type must be absent on success")
			}
		case "tools/list":
			sawListTools = true
			if dp.Count != 1 || dp.Sum != 1.0 {
				t.Errorf("tools/list: count=%d sum=%v, want 1 and 1.0 (wall-time)", dp.Count, dp.Sum)
			}
			et, ok := dp.Attributes.Value(attribute.Key(schemas.AttrErrorTypeSpec))
			if !ok || et.AsString() != "timeout" {
				t.Errorf("tools/list: error.type = %q (present=%v), want timeout", et.AsString(), ok)
			}
		default:
			t.Errorf("unexpected mcp.method.name %q", method.AsString())
		}
	}
	if !sawToolCall || !sawListTools {
		t.Fatalf("missing data points: tools/call=%v tools/list=%v", sawToolCall, sawListTools)
	}
}

// findMCPHistogram returns the mcp.client.operation.duration histogram from collected metrics.
func findMCPHistogram(t *testing.T, rm *metricdata.ResourceMetrics) metricdata.Histogram[float64] {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, mtr := range sm.Metrics {
			if mtr.Name != "mcp.client.operation.duration" {
				continue
			}
			hist, ok := mtr.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("metric %q is %T, want Histogram[float64]", mtr.Name, mtr.Data)
			}
			return hist
		}
	}
	t.Fatal("mcp.client.operation.duration metric not found")
	return metricdata.Histogram[float64]{}
}

// TestMCPRequestTypeOTelMethodName pins the semconv method-name mapping used to stamp
// mcp.method.name onto the span.
func TestMCPRequestTypeOTelMethodName(t *testing.T) {
	cases := map[schemas.MCPRequestType]string{
		schemas.MCPRequestTypeExecuteTool:       "tools/call",
		schemas.MCPRequestTypeChatToolCall:      "tools/call",
		schemas.MCPRequestTypeResponsesToolCall: "tools/call",
		schemas.MCPRequestTypeListTools:         "tools/list",
		schemas.MCPRequestTypePing:              "ping",
	}
	for in, want := range cases {
		if got := in.OTelMethodName(); got != want {
			t.Errorf("OTelMethodName(%q) = %q, want %q", in, got, want)
		}
	}
	// Unknown types fall back to the raw string rather than being dropped.
	if got := schemas.MCPRequestType("custom").OTelMethodName(); got != "custom" {
		t.Errorf("unknown fallback = %q, want %q", got, "custom")
	}
}

// TestMCPConnectionTypeOTelNetworkTransport pins the transport mapping.
func TestMCPConnectionTypeOTelNetworkTransport(t *testing.T) {
	cases := map[schemas.MCPConnectionType]string{
		schemas.MCPConnectionTypeSTDIO:     "pipe",
		schemas.MCPConnectionTypeHTTP:      "tcp",
		schemas.MCPConnectionTypeSSE:       "tcp",
		schemas.MCPConnectionTypeInProcess: "", // no network transport
	}
	for in, want := range cases {
		if got := in.OTelNetworkTransport(); got != want {
			t.Errorf("OTelNetworkTransport(%q) = %q, want %q", in, got, want)
		}
	}
}

// The error counter must carry both status_code and error_type: status alone cannot
// attribute fault.
func TestRecordErrorRequestCarriesStatusAndErrorType(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()

	now := time.Now()
	errSpan := func(model string, attrs map[string]any) *schemas.Span {
		attrs[schemas.AttrProviderName] = "openai"
		attrs[schemas.AttrRequestModel] = model
		return &schemas.Span{
			Kind:      schemas.SpanKindLLMCall,
			StartTime: now, EndTime: now.Add(time.Second),
			Status:     schemas.SpanStatusError,
			Attributes: attrs,
		}
	}

	trace := &schemas.Trace{
		Spans: []*schemas.Span{
			// Internally-raised failure: resolves to 500, attributed to Bifrost.
			errSpan("gpt-image-1", map[string]any{
				schemas.AttrHTTPResponseStatusCode: 500,
				schemas.AttrBifrostErrorType:       string(schemas.ErrorTypeBifrostInternal),
			}),
			// Provider 500: same status, different fault.
			errSpan("gpt-4o", map[string]any{
				schemas.AttrHTTPResponseStatusCode: 500,
				schemas.AttrBifrostErrorType:       string(schemas.ErrorTypeProviderServerError),
			}),
			// Unclassified failure still gets a label rather than an empty one.
			errSpan("gpt-4o-mini", map[string]any{}),
		},
	}

	(&OtelPlugin{}).recordMetricsFromTrace(context.Background(), m, trace, false, nil)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	got := make(map[string]string, 3)
	for _, sm := range rm.ScopeMetrics {
		for _, mtr := range sm.Metrics {
			if mtr.Name != "bifrost_error_requests_total" {
				continue
			}
			sum, ok := mtr.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("metric %q is %T, want Sum[int64]", mtr.Name, mtr.Data)
			}
			for _, dp := range sum.DataPoints {
				model, _ := dp.Attributes.Value("model")
				status, _ := dp.Attributes.Value("status_code")
				errorType, hasErrorType := dp.Attributes.Value("error_type")
				if !hasErrorType {
					t.Errorf("model %q: error_type dimension missing", model.AsString())
				}
				got[model.AsString()] = status.AsString() + "/" + errorType.AsString()
			}
		}
	}

	want := map[string]string{
		"gpt-image-1": "500/" + string(schemas.ErrorTypeBifrostInternal),
		"gpt-4o":      "500/" + string(schemas.ErrorTypeProviderServerError),
		"gpt-4o-mini": "unknown/" + string(schemas.ErrorTypeOther),
	}
	for model, wantLabels := range want {
		if got[model] != wantLabels {
			t.Errorf("model %q: status_code/error_type = %q, want %q", model, got[model], wantLabels)
		}
	}
}

// The replica id is emitted twice on purpose, under DIFFERENT names: service.instance.id
// on the resource, for backends that read it natively, and bifrost_instance_id as a
// datapoint label, for per-replica breakdown. They must never share a name: a collector
// with resource_to_telemetry_conversion renders the resource attribute as
// service_instance_id, and a datapoint label of that name would duplicate it and make
// the Prometheus exporter drop the whole metric.
func TestReplicaIDLabelCannotCollideWithTheConvertedResourceAttribute(t *testing.T) {
	attrs := BuildBifrostAttributes(BifrostMetricLabels{Provider: "openai", Model: "gpt-4o", Method: "chat"})

	var replicaLabel string
	for _, kv := range attrs {
		if kv.Key == "service_instance_id" {
			t.Error("datapoint label is named service_instance_id, which is exactly what resource_to_telemetry_conversion produces from service.instance.id; the duplicate drops the metric")
		}
		if kv.Key == "bifrost_instance_id" {
			replicaLabel = kv.Value.Emit()
		}
	}
	if replicaLabel == "" {
		t.Error("bifrost_instance_id missing from the datapoint attributes; per-replica breakdown needs it on every exporter")
	}

	res, err := newMetricsResource("bifrost-test")
	if err != nil {
		t.Fatalf("newMetricsResource: %v", err)
	}
	var sawInstance, sawServiceName bool
	for _, kv := range res.Attributes() {
		switch kv.Key {
		case "service.instance.id":
			sawInstance = true
			if kv.Value.Emit() != replicaLabel {
				t.Errorf("resource %q = %q but label = %q; both must identify the same replica", kv.Key, kv.Value.Emit(), replicaLabel)
			}
		case "service.name":
			sawServiceName = true
		}
	}
	if !sawInstance {
		t.Error("service.instance.id missing from the resource; OTLP-native backends read instance identity from there")
	}
	if !sawServiceName {
		t.Error("service.name missing from the resource")
	}
}

// custom_labels reach the metric datapoints from both sources: an x-bf-dim-* dimension
// already on the trace, and a context key a plugin set, which PostLLMHook carries onto
// the trace. A label with no value is still emitted, empty.
func TestCustomLabelsReachMetricDatapoints(t *testing.T) {
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	logger = log
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, log), nil, log)
	t.Cleanup(tracer.Stop)

	labels := filterCustomLabels(0, []string{"app_id", " environment ", "app_id", "", "model", "status-code", "service_name", "service-instance-id", "unset"}, false)
	if want := []string{"app_id", "environment", "unset"}; len(labels) != len(want) || labels[0] != want[0] || labels[1] != want[1] || labels[2] != want[2] {
		t.Fatalf("filterCustomLabels = %v, want %v", labels, want)
	}
	p := &OtelPlugin{customLabelKeys: labels}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	id := tracer.CreateTrace("")
	ctx.SetValue(schemas.BifrostContextKeyTraceID, id)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	tracer.MergeTraceDimensions(id, map[string]string{"environment": "prod"})
	ctx.SetValue(schemas.BifrostContextKey("app_id"), "billing")

	if _, _, err := p.PostLLMHook(ctx, nil, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}

	trace := tracer.EndTrace(id)
	if trace == nil {
		t.Fatal("no trace")
	}
	t.Cleanup(func() { tracer.ReleaseTrace(trace) })
	now := time.Now()
	trace.Spans = append(trace.Spans, &schemas.Span{
		Kind:      schemas.SpanKindLLMCall,
		StartTime: now, EndTime: now.Add(time.Second),
		Status:     schemas.SpanStatusOk,
		Attributes: map[string]any{schemas.AttrProviderName: "openai", schemas.AttrRequestModel: "gpt-4o"},
	})

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()
	p.recordMetricsFromTrace(context.Background(), m, trace, false, customLabelAttrs(trace, labels))
	// The cache-hit counter is recorded from the request context instead.
	m.RecordCacheHit(ctx, customLabelAttrsFromContext(ctx, labels)...)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	want := map[string]map[string]string{
		"bifrost_upstream_requests_total": {"app_id": "billing", "environment": "prod", "unset": ""},
		// The context carries no x-bf-dim-* map here, so only the plugin-set key resolves.
		"bifrost_cache_hits_total": {"app_id": "billing", "environment": "", "unset": ""},
	}
	seen := 0
	for _, sm := range rm.ScopeMetrics {
		for _, mtr := range sm.Metrics {
			wantLabels, ok := want[mtr.Name]
			if !ok {
				continue
			}
			sum, ok := mtr.Data.(metricdata.Sum[int64])
			if !ok || len(sum.DataPoints) != 1 {
				t.Fatalf("metric %q = %T with unexpected datapoints", mtr.Name, mtr.Data)
			}
			seen++
			for label, wantValue := range wantLabels {
				got, present := sum.DataPoints[0].Attributes.Value(attribute.Key(label))
				if !present || got.AsString() != wantValue {
					t.Errorf("%s: label %s = %q (present %v), want %q", mtr.Name, label, got.AsString(), present, wantValue)
				}
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("saw %d of %d metrics", seen, len(want))
	}

	// With no custom labels configured nothing is appended.
	if got := customLabelAttrs(trace, nil); got != nil {
		t.Fatalf("customLabelAttrs with no labels = %v, want nil", got)
	}
}

// mergeCountingTracer counts the dimension merges a request makes.
type mergeCountingTracer struct {
	schemas.NoOpTracer
	merges int
}

func (t *mergeCountingTracer) MergeTraceDimensions(_ string, _ map[string]string) { t.merges++ }

// Plugin-set custom labels are carried onto the trace once per request: intermediate
// stream chunks skip the copy, and the final chunk, an error, or a unary call make it.
func TestCustomLabelsBridgeOncePerStream(t *testing.T) {
	p := &OtelPlugin{customLabelKeys: []string{"app_id"}}
	chunk := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	chunk.ChatResponse.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
	streamErr := &schemas.BifrostError{}
	streamErr.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest

	newCtx := func() (*schemas.BifrostContext, *mergeCountingTracer) {
		tracer := &mergeCountingTracer{}
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		t.Cleanup(ctx.Cancel)
		ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
		ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
		ctx.SetValue(schemas.BifrostContextKey("app_id"), "billing")
		return ctx, tracer
	}

	ctx, tracer := newCtx()
	for range 5 {
		_, _, _ = p.PostLLMHook(ctx, chunk, nil)
	}
	if tracer.merges != 0 {
		t.Fatalf("intermediate chunks merged %d times, want 0", tracer.merges)
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, _, _ = p.PostLLMHook(ctx, chunk, nil)
	if tracer.merges != 1 {
		t.Fatalf("final chunk merged %d times, want 1", tracer.merges)
	}

	ctx, tracer = newCtx()
	_, _, _ = p.PostLLMHook(ctx, nil, streamErr)
	if tracer.merges != 1 {
		t.Fatalf("a stream error merged %d times, want 1", tracer.merges)
	}

	ctx, tracer = newCtx()
	_, _, _ = p.PostLLMHook(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}, nil)
	if tracer.merges != 1 {
		t.Fatalf("a unary response merged %d times, want 1", tracer.merges)
	}
}

// A trace received from an observability SDK is exported as spans but records no request metrics:
// a model call this gateway served is counted by its gateway trace, and one it did not serve is not
// gateway traffic.
func TestSDKTracesRecordNoRequestMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()
	now := time.Now()
	trace := &schemas.Trace{
		Attributes: map[string]any{"bifrost.trace.origin": "sdk"},
		Spans: []*schemas.Span{{
			Kind: schemas.SpanKindLLMCall, StartTime: now, EndTime: now.Add(time.Second), Status: schemas.SpanStatusOk,
			Attributes: map[string]any{schemas.AttrProviderName: "openai", schemas.AttrRequestModel: "gpt-4o", schemas.AttrInputTokens: 12},
		}},
	}
	(&OtelPlugin{}).recordMetricsFromTrace(context.Background(), m, trace, false, nil)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, mtr := range sm.Metrics {
			t.Errorf("an SDK trace recorded metric %q", mtr.Name)
		}
	}
}
