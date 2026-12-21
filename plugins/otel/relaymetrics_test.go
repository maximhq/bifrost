package otel

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/tracing"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// refusingRelayPipeline is the narrowest real pipeline: its pre-hook refuses every call the way
// governance refuses a key without a grant (a 403 classified as policy_access_denied), and its
// post-hook passes the refusal through.
type refusingRelayPipeline struct{}

func (refusingRelayPipeline) RunRelayPreHooks(_ *schemas.BifrostContext, req *schemas.BifrostRelayRequest, entered func(int)) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, int) {
	entered(1)
	status := http.StatusForbidden
	return req, &schemas.RelayPluginShortCircuit{Error: &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Message: "virtual key has no grant for relay tavily"}, ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypePolicyAccessDenied}}}, 1
}

func (refusingRelayPipeline) RunRelayPostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostRelayResponse, *schemas.BifrostError) {
	return resp, bifrostErr
}

// oneRelayAccount serves one relay, as an account serves the relays configured in it.
type oneRelayAccount struct {
	schemas.Account
	relay *schemas.RelayConfig
}

// GetConfiguredRelays returns the name of the one relay.
func (a oneRelayAccount) GetConfiguredRelays() ([]string, error) {
	return []string{a.relay.Name}, nil
}

// GetConfigForRelay returns the one relay, or an error for any other name.
func (a oneRelayAccount) GetConfigForRelay(name string) (*schemas.RelayConfig, error) {
	if name != a.relay.Name {
		return nil, fmt.Errorf("relay %q not found", name)
	}
	return a.relay, nil
}

// refusedRelayTrace relays one call through a real manager whose pre-hook refuses it, and returns
// the trace that reaches the observability plugins, so the test covers the manager's refusal path
// rather than a hand-built span.
func refusedRelayTrace(t *testing.T) *schemas.Trace {
	t.Helper()
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	tracer := tracing.NewTracer(tracing.NewTraceStore(time.Minute, log), nil, log)
	t.Cleanup(tracer.Stop)
	manager := relay.NewManager(oneRelayAccount{relay: &schemas.RelayConfig{
		Name: "tavily", BaseURL: "https://search.example.com", SkipRouteCheck: true,
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer}, Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-endpoint")},
	}}, log)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	manager.SetPluginPipeline(func() relay.PluginPipeline { return refusingRelayPipeline{} }, func(relay.PluginPipeline) {})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	id := tracer.CreateTrace("")
	ctx.SetValue(schemas.BifrostContextKeyTraceID, id)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	_, root := tracer.StartSpan(ctx, "request", schemas.SpanKindHTTPRequest)
	ctx.SetValue(schemas.BifrostContextKeySpanID, tracer.SpanFromHandle(root).SpanID)
	_, bifrostErr := manager.Serve(ctx, relay.Request{Endpoint: "tavily", Method: "POST", Path: "/search", Headers: map[string]string{}})
	if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden {
		t.Fatalf("got %+v, want the 403 refusal", bifrostErr)
	}
	tracer.EndSpan(root, schemas.SpanStatusError, "")
	trace := tracer.EndTrace(id)
	if trace == nil {
		t.Fatal("no trace")
	}
	t.Cleanup(func() { tracer.ReleaseTrace(trace) })
	return trace
}

// TestRecordRelayMetricsCountRefusedCalls pins the same for the OTel exporter: the refusal the
// manager records on the operation span reaches bifrost.relay.operation.duration with its status
// and error type, and records no cost.
func TestRecordRelayMetricsCountRefusedCalls(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()

	(&OtelPlugin{}).recordRelayMetricsFromTrace(context.Background(), m, refusedRelayTrace(t), nil)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var durations int
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			switch metric.Name {
			case "bifrost.relay.operation.duration":
				hist, ok := metric.Data.(metricdata.Histogram[float64])
				if !ok {
					t.Fatalf("duration data = %T, want a float64 histogram", metric.Data)
				}
				for _, dp := range hist.DataPoints {
					durations++
					status, _ := dp.Attributes.Value(attribute.Key(schemas.AttrHTTPResponseStatusCode))
					errType, _ := dp.Attributes.Value(attribute.Key(schemas.AttrErrorTypeSpec))
					name, _ := dp.Attributes.Value(attribute.Key(schemas.AttrBifrostRelayName))
					if name.AsString() != "tavily" || status.AsInt64() != http.StatusForbidden || errType.AsString() != string(schemas.ErrorTypePolicyAccessDenied) || dp.Count != 1 {
						t.Fatalf("refused call point = %v (count %d)", dp.Attributes, dp.Count)
					}
				}
			case "bifrost.relay.cost":
				t.Fatal("a refused call must record no cost")
			}
		}
	}
	if durations != 1 {
		t.Fatalf("want the refused call in bifrost.relay.operation.duration, got %d points", durations)
	}
}

// TestRecordRelayUpstreamAndNoLLMOverhead pins that a relay call records its upstream time and its
// whole-call duration on the relay metrics, and that a relay trace never lands in the LLM overhead
// histogram, where it would carry empty provider and model labels.
func TestRecordRelayUpstreamAndNoLLMOverhead(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()
	start := time.Now()
	trace := &schemas.Trace{
		RootSpan: &schemas.Span{Attributes: map[string]any{schemas.AttrBifrostOverheadDurationMs: 3.0}},
		Spans: []*schemas.Span{{Kind: schemas.SpanKindRelay, Status: schemas.SpanStatusOk, StartTime: start, EndTime: start.Add(time.Millisecond), Attributes: map[string]any{
			schemas.AttrBifrostRelayName: "tavily", schemas.AttrHTTPRequestMethod: "POST", schemas.AttrHTTPResponseStatusCode: 200,
			schemas.AttrBifrostRelayUpstreamDurationMs: 500.0, schemas.AttrBifrostRelayDurationMs: 750.0,
		}}},
	}
	p := &OtelPlugin{}
	p.recordRelayMetricsFromTrace(context.Background(), m, trace, nil)
	p.recordMetricsFromTrace(context.Background(), m, trace, true, nil)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	sums := map[string]float64{}
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if hist, ok := metric.Data.(metricdata.Histogram[float64]); ok {
				for _, dp := range hist.DataPoints {
					sums[metric.Name] += dp.Sum
				}
			}
		}
	}
	if got := sums["bifrost.relay.upstream_socket.duration"]; got < 0.499 || got > 0.501 {
		t.Fatalf("relay upstream duration = %v, want 0.5s", got)
	}
	if got := sums["bifrost.relay.operation.duration"]; got < 0.749 || got > 0.751 {
		t.Fatalf("relay duration = %v, want the whole call's 0.75s", got)
	}
	if got := sums["bifrost.relay.overhead_latency"]; got < 2999 || got > 3001 {
		t.Fatalf("relay overhead = %v, want the root span's 3ms in microseconds", got)
	}
	if _, recorded := sums["bifrost_overhead_latency_microseconds"]; recorded {
		t.Fatal("a relay trace was recorded in the LLM overhead histogram")
	}
}

// A settled async job's span adds its charge to relay cost but is never counted as a relay call: no
// operation duration, upstream time or overhead.
func TestRecordRelaySettlementCountsCostOnly(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	m := &MetricsExporter{provider: provider, meter: provider.Meter("test")}
	m.initMetrics()
	now := time.Now()
	trace := &schemas.Trace{TraceID: "settlement", Spans: []*schemas.Span{{
		SpanID: "s", Name: "relay.textract", Kind: schemas.SpanKindRelay, StartTime: now, EndTime: now.Add(time.Second),
		Attributes: map[string]any{
			schemas.AttrBifrostRelayName: "textract", schemas.AttrBifrostRelayJobSettlement: true, schemas.AttrBifrostRelayCost: 0.3,
		},
	}}}
	(&OtelPlugin{}).recordRelayMetricsFromTrace(context.Background(), m, trace, nil)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var cost float64
	for _, scope := range rm.ScopeMetrics {
		for _, metric := range scope.Metrics {
			switch metric.Name {
			case "bifrost.relay.operation.duration", "bifrost.relay.upstream_socket.duration", "bifrost.relay.overhead_latency":
				t.Fatalf("a settlement is no call, but it recorded %s", metric.Name)
			case "bifrost.relay.cost":
				sum, ok := metric.Data.(metricdata.Sum[float64])
				if !ok {
					t.Fatalf("cost data = %T, want a float64 sum", metric.Data)
				}
				for _, dp := range sum.DataPoints {
					cost += dp.Value
				}
			}
		}
	}
	if cost != 0.3 {
		t.Fatalf("relay cost = %v, want the job's 0.3", cost)
	}
}
