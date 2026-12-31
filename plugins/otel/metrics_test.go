package otel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

const footprintKeyPrefix = "0069d1f4-0000-4000-8000-"

// liveHeap is the heap still reachable after a collection.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// footprintMeasure runs f and returns the bytes it allocated and the peak heap above the starting
// live heap. The sampler collects before every reading, so the peak is what f keeps reachable.
func footprintMeasure(f func()) (allocated, peak uint64) {
	base := liveHeap()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	top := base
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		var m runtime.MemStats
		for {
			select {
			case <-done:
				return
			default:
			}
			runtime.GC()
			runtime.ReadMemStats(&m)
			top = max(top, m.HeapAlloc)
		}
	}()
	f()
	close(done)
	<-stopped
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, top - base
}

// footprintKeyCount is the number of virtual keys the footprint benchmarks record: BIFROST_TELEMETRY_BENCH_KEYS, default 7001.
func footprintKeyCount(b *testing.B) int {
	v := os.Getenv("BIFROST_TELEMETRY_BENCH_KEYS")
	if v == "" {
		return 7001
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		b.Fatalf("BIFROST_TELEMETRY_BENCH_KEYS = %q, want a positive integer", v)
	}
	return n
}

// footprintTrace is one completed request by virtual key i: an LLM call (unary or stream), an MCP
// tool call, an A2A operation or a relay call.
func footprintTrace(scenario string, i int) *schemas.Trace {
	now := time.Now()
	attrs := map[string]any{
		schemas.AttrBifrostVirtualKeyID:   fmt.Sprintf("%s%012d", footprintKeyPrefix, i),
		schemas.AttrBifrostVirtualKeyName: "user-" + strconv.Itoa(i) + "-key",
		schemas.AttrBifrostTeamID:         "22222222-0000-4000-8000-000000000002",
		schemas.AttrBifrostTeamName:       "engineering",
		schemas.AttrBifrostCustomerID:     "33333333-0000-4000-8000-000000000003",
		schemas.AttrBifrostCustomerName:   "example-co",
	}
	span := &schemas.Span{StartTime: now.Add(-750 * time.Millisecond), EndTime: now, Status: schemas.SpanStatusOk, Attributes: attrs}
	trace := &schemas.Trace{Spans: []*schemas.Span{span}}
	switch scenario {
	case "unary", "stream":
		span.Kind = schemas.SpanKindLLMCall
		attrs[schemas.AttrProviderName], attrs[schemas.AttrRequestModel] = "openai", "gpt-4o-mini"
		attrs[schemas.AttrLegacyRequestType] = "chat_completion"
		attrs[schemas.AttrBifrostSelectedKeyID], attrs[schemas.AttrBifrostSelectedKeyName] = "44444444-0000-4000-8000-000000000004", "openai-primary"
		attrs[schemas.AttrInputTokens], attrs[schemas.AttrOutputTokens], attrs[schemas.AttrUsageCost] = 120, 40, 0.000042
		attrs[schemas.AttrBifrostUserID], attrs[schemas.AttrBifrostUserName] = "user-"+strconv.Itoa(i), "User "+strconv.Itoa(i)
		if scenario == "stream" {
			attrs[schemas.AttrTimeToFirstChunk] = 0.2
		}
		trace.RootSpan = &schemas.Span{Attributes: map[string]any{schemas.AttrBifrostOverheadDurationMs: 3.0}}
	case "mcp":
		span.Kind = schemas.SpanKindMCPTool
		attrs[schemas.AttrMCPMethodName], attrs[schemas.AttrToolName] = "tools/call", "query-docs"
		attrs[schemas.AttrBifrostMCPToolDurationMs] = int64(250)
	case "a2a":
		span.Kind = schemas.SpanKindA2AOperation
		attrs[schemas.AttrBifrostA2AOperationName], attrs[schemas.AttrA2AMethodName] = "SendMessage", "SendMessage"
		attrs[schemas.AttrBifrostA2AUpstreamTransport], attrs[schemas.AttrBifrostA2AOperationDurationMs] = "GRPC", int64(250)
	case "relay":
		span.Kind = schemas.SpanKindRelay
		attrs[schemas.AttrBifrostRelayName], attrs[schemas.AttrHTTPRequestMethod] = "tavily", "POST"
		attrs[schemas.AttrBifrostRelayRoutePath], attrs[schemas.AttrHTTPResponseStatusCode] = "/search", 200
		attrs[schemas.AttrBifrostRelayUpstreamDurationMs], attrs[schemas.AttrBifrostRelayDurationMs] = 500.0, 750.0
		attrs[schemas.AttrBifrostRelayCost] = 0.002
		trace.RootSpan = &schemas.Span{Attributes: map[string]any{schemas.AttrBifrostOverheadDurationMs: 3.0}}
	}
	return trace
}

// footprintRecord records one trace against the exporter the way Inject does.
func footprintRecord(p *OtelPlugin, m *MetricsExporter, trace *schemas.Trace) {
	ctx := context.Background()
	p.recordMetricsFromTrace(ctx, m, trace, false, nil)
	p.recordMCPMetricsFromTrace(ctx, m, trace, nil)
	p.recordA2AMetricsFromTrace(ctx, m, trace, nil)
	p.recordRelayMetricsFromTrace(ctx, m, trace, nil)
}

// footprintCollector is an OTLP/HTTP metrics endpoint. It discards each export while counting its
// bytes; with decode set it also counts the data points, those naming a footprint key and those
// the SDK folded into its overflow series.
type footprintCollector struct {
	*httptest.Server
	mu                                       sync.Mutex
	decode                                   bool
	requests, bytes, points, keyed, overflow int
	encoding                                 string
	last                                     *metricspb.ExportMetricsServiceRequest
}

func newFootprintCollector() *footprintCollector {
	c := &footprintCollector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.requests++
		c.encoding = r.Header.Get("Content-Encoding")
		if !c.decode {
			n, _ := io.Copy(io.Discard, r.Body)
			c.bytes += int(n)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req metricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.last = &req
		count := func(attrs []*commonpb.KeyValue) {
			c.points++
			for _, kv := range attrs {
				if kv.Key == "virtual_key_id" && strings.HasPrefix(kv.Value.GetStringValue(), footprintKeyPrefix) {
					c.keyed++
				}
				if kv.Key == "otel.metric.overflow" {
					c.overflow++
				}
			}
		}
		for _, rm := range req.ResourceMetrics {
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					for _, dp := range m.GetSum().GetDataPoints() {
						count(dp.Attributes)
					}
					for _, dp := range m.GetHistogram().GetDataPoints() {
						count(dp.Attributes)
					}
				}
			}
		}
	}))
	return c
}

// footprintExporter is the exporter a profile gets, pointed at c and flushed only on demand.
func footprintExporter(tb testing.TB, c *footprintCollector, virtualKeyLabels, userLabels bool) *MetricsExporter {
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	m, err := NewMetricsExporter(context.Background(), &MetricsConfig{
		ServiceName: "bifrost", Endpoint: c.URL + "/v1/metrics", Protocol: ProtocolHTTP, PushInterval: 3600,
		VirtualKeyLabels: virtualKeyLabels, UserLabels: userLabels,
	})
	if err != nil {
		tb.Fatalf("NewMetricsExporter: %v", err)
	}
	return m
}

// exportedPoint is one data point of an export: its attributes and, for a counter, its value.
type exportedPoint struct {
	attrs  map[string]string
	value  float64
	bounds []float64
}

// exportedPoints records traces against an exporter with the given label settings, flushes it and
// returns the data points the collector received, by metric name.
func exportedPoints(t *testing.T, virtualKeyLabels, userLabels bool, traces ...*schemas.Trace) map[string][]exportedPoint {
	t.Helper()
	c := newFootprintCollector()
	defer c.Close()
	c.decode = true
	m := footprintExporter(t, c, virtualKeyLabels, userLabels)
	defer m.Shutdown(context.Background())
	for _, trace := range traces {
		footprintRecord(&OtelPlugin{}, m, trace)
	}
	return flushedPoints(t, c, m)
}

// flushedPoints flushes m and returns the data points c received, by metric name.
func flushedPoints(t *testing.T, c *footprintCollector, m *MetricsExporter) map[string][]exportedPoint {
	t.Helper()
	if err := m.provider.ForceFlush(context.Background()); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
	attrsOf := func(kvs []*commonpb.KeyValue) map[string]string {
		out := make(map[string]string, len(kvs))
		for _, kv := range kvs {
			out[kv.Key] = kv.Value.GetStringValue()
		}
		return out
	}
	out := map[string][]exportedPoint{}
	for _, rm := range c.last.GetResourceMetrics() {
		for _, sm := range rm.ScopeMetrics {
			for _, metric := range sm.Metrics {
				for _, dp := range metric.GetSum().GetDataPoints() {
					out[metric.Name] = append(out[metric.Name], exportedPoint{attrs: attrsOf(dp.Attributes), value: float64(dp.GetAsInt()) + dp.GetAsDouble()})
				}
				for _, dp := range metric.GetHistogram().GetDataPoints() {
					out[metric.Name] = append(out[metric.Name], exportedPoint{attrs: attrsOf(dp.Attributes), value: float64(dp.Count), bounds: dp.ExplicitBounds})
				}
			}
		}
	}
	return out
}

// The virtual key and user labels reach a profile's metrics only when its settings ask for them.
// Without them, requests that differ only by key or user share one series.
func TestMetricLabelsFollowTheProfileSettings(t *testing.T) {
	traces := func(scenario string) []*schemas.Trace {
		return []*schemas.Trace{footprintTrace(scenario, 1), footprintTrace(scenario, 2), footprintTrace(scenario, 3)}
	}
	perScenario := map[string]string{
		"unary": "bifrost_upstream_requests_total",
		"mcp":   "mcp.client.operation.duration",
		"a2a":   "a2a.client.operation.duration",
		"relay": "bifrost.relay.operation.duration",
	}
	for scenario, metric := range perScenario {
		t.Run(scenario+" without key labels", func(t *testing.T) {
			points := exportedPoints(t, false, false, traces(scenario)...)[metric]
			if len(points) != 1 || points[0].value != 3 {
				t.Fatalf("%s: want one series counting 3, got %+v", metric, points)
			}
			for _, label := range []string{"virtual_key_id", "virtual_key_name", "user_id", "user_name"} {
				if _, ok := points[0].attrs[label]; ok {
					t.Errorf("%s carries %s: %v", metric, label, points[0].attrs)
				}
			}
		})
		t.Run(scenario+" with key labels", func(t *testing.T) {
			points := exportedPoints(t, true, false, traces(scenario)...)[metric]
			if len(points) != 3 {
				t.Fatalf("%s: want one series per key, got %+v", metric, points)
			}
			for _, point := range points {
				if !strings.HasPrefix(point.attrs["virtual_key_id"], footprintKeyPrefix) || !strings.HasSuffix(point.attrs["virtual_key_name"], "-key") {
					t.Errorf("%s without its key: %v", metric, point.attrs)
				}
				if _, ok := point.attrs["user_id"]; ok {
					t.Errorf("%s carries user_id with user labels off: %v", metric, point.attrs)
				}
			}
		})
	}

	t.Run("user labels", func(t *testing.T) {
		all := exportedPoints(t, false, true, traces("unary")...)
		for _, metric := range []string{"bifrost_upstream_requests_total", "bifrost_input_tokens_total", "bifrost_upstream_latency_seconds"} {
			points := all[metric]
			if len(points) != 3 {
				t.Fatalf("%s: want one series per user, got %+v", metric, points)
			}
			for _, point := range points {
				if !strings.HasPrefix(point.attrs["user_id"], "user-") || !strings.HasPrefix(point.attrs["user_name"], "User ") {
					t.Errorf("%s without its user: %v", metric, point.attrs)
				}
				if _, ok := point.attrs["virtual_key_id"]; ok {
					t.Errorf("%s carries virtual_key_id with key labels off: %v", metric, point.attrs)
				}
			}
		}
	})

	t.Run("bucket boundaries are kept", func(t *testing.T) {
		points := exportedPoints(t, false, false, traces("unary")...)["bifrost_upstream_latency_seconds"]
		if len(points) != 1 || !slices.Equal(points[0].bounds, upstreamLatencyBuckets) {
			t.Fatalf("want one series with the upstream latency buckets, got %+v", points)
		}
	})
}

// A custom label may use a user label's name unless the profile emits that user label.
func TestCustomLabelsMayUseUserLabelNamesWhenUserLabelsAreOff(t *testing.T) {
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	labels := []string{"user_id", "user_name", "region"}
	if got := filterCustomLabels(0, labels, false); !slices.Equal(got, labels) {
		t.Errorf("user labels off: kept %v, want %v", got, labels)
	}
	if got, want := filterCustomLabels(0, labels, true), []string{"region"}; !slices.Equal(got, want) {
		t.Errorf("user labels on: kept %v, want %v", got, want)
	}
}

// A cache hit is counted once per profile, with the labels that profile's settings ask for, so
// profiles with different settings do not share or lose labels.
func TestCacheHitLabelsFollowEachProfile(t *testing.T) {
	type profile struct {
		keys, users bool
		c           *footprintCollector
		m           *MetricsExporter
	}
	profiles := []*profile{{keys: true}, {users: true}, {}, {keys: true, users: true}}
	p := &OtelPlugin{}
	for _, pr := range profiles {
		pr.c = newFootprintCollector()
		defer pr.c.Close()
		pr.c.decode = true
		pr.m = footprintExporter(t, pr.c, pr.keys, pr.users)
		defer pr.m.Shutdown(context.Background())
		// Every profile also carries one custom label, added after its own label settings.
		p.targets = append(p.targets, &otelTarget{metricsExporter: pr.m, customLabels: []string{"region"}})
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, "first-key")
	ctx.SetValue(schemas.BifrostContextKeyUserID, "user-1")
	ctx.SetValue(schemas.BifrostContextKeyUserName, "User 1")
	ctx.SetValue(schemas.BifrostContextKeyDimensions, map[string]string{"region": "eu"})
	hitType := "semantic"
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	resp.PopulateExtraFields(schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4o-mini", "gpt-4o-mini")
	resp.GetExtraFields().CacheDebug = &schemas.BifrostCacheDebug{CacheHit: true, HitType: &hitType}
	if _, _, err := p.PostLLMHook(ctx, resp, nil); err != nil {
		t.Fatalf("PostLLMHook: %v", err)
	}
	for _, pr := range profiles {
		points := flushedPoints(t, pr.c, pr.m)["bifrost_cache_hits_total"]
		if len(points) != 1 || points[0].value != 1 {
			t.Fatalf("keys %v users %v: want one series counting 1, got %+v", pr.keys, pr.users, points)
		}
		attrs := points[0].attrs
		if attrs["cache_type"] != "semantic" || attrs["provider"] != "openai" || attrs["region"] != "eu" {
			t.Errorf("keys %v users %v: cache_type %q provider %q region %q", pr.keys, pr.users, attrs["cache_type"], attrs["provider"], attrs["region"])
		}
		want := map[string]string{}
		if pr.keys {
			want["virtual_key_id"], want["virtual_key_name"] = "vk-1", "first-key"
		}
		if pr.users {
			want["user_id"], want["user_name"] = "user-1", "User 1"
		}
		for _, label := range []string{"virtual_key_id", "virtual_key_name", "user_id", "user_name"} {
			got, has := attrs[label]
			if wantValue, ok := want[label]; has != ok || got != wantValue {
				t.Errorf("keys %v users %v: %s = %q (present %v), want %q (present %v)", pr.keys, pr.users, label, got, has, wantValue, ok)
			}
		}
	}
}

// BenchmarkPerKeyFootprint measures what one more virtual key costs one profile's metrics exporter:
// heap retained by its series, the data points and bytes it adds to an export, and the memory and
// time one export needs. Run it with -benchtime=1x; ns/op is not reported because one iteration is
// the whole population. The SDK keeps 2000 series per metric by default.
func BenchmarkPerKeyFootprint(b *testing.B) {
	keys := footprintKeyCount(b)
	p := &OtelPlugin{}
	// unary-nokeys is unary with the virtual key labels off, the default: nothing grows with keys.
	for _, scenario := range []string{"unary", "stream", "mcp", "a2a", "relay", "unary-nokeys"} {
		b.Run(scenario, func(b *testing.B) {
			keyLabels := scenario != "unary-nokeys"
			var heap, points, keyed, overflow, sent, alloc, peak, exportTime float64
			for b.Loop() {
				c := newFootprintCollector()
				// The exporter registers itself globally, which would keep the previous run's series alive.
				otel.SetMeterProvider(noop.NewMeterProvider())
				before := liveHeap()
				m := footprintExporter(b, c, keyLabels, false)
				for i := range keys {
					footprintRecord(p, m, footprintTrace(strings.TrimSuffix(scenario, "-nokeys"), i))
				}
				heap += float64(liveHeap()) - float64(before)

				allocated, top := footprintMeasure(func() {
					if err := m.provider.ForceFlush(context.Background()); err != nil {
						b.Fatalf("ForceFlush: %v", err)
					}
				})
				sent += float64(c.bytes)
				alloc += float64(allocated)
				peak += float64(top)

				start := time.Now()
				if err := m.provider.ForceFlush(context.Background()); err != nil {
					b.Fatalf("ForceFlush: %v", err)
				}
				exportTime += float64(time.Since(start))

				c.decode = true
				if err := m.provider.ForceFlush(context.Background()); err != nil {
					b.Fatalf("ForceFlush: %v", err)
				}
				points += float64(c.points)
				keyed += float64(c.keyed)
				overflow += float64(c.overflow)
				runtime.KeepAlive(m)
				_ = m.Shutdown(context.Background())
				c.Close()
			}
			per := float64(b.N) * float64(keys)
			b.ReportMetric(0, "ns/op")
			b.ReportMetric(heap/float64(b.N), "heap-B")
			b.ReportMetric(heap/per, "heap-B/key")
			b.ReportMetric(points/float64(b.N), "points")
			b.ReportMetric(keyed/per, "keyed-points/key")
			b.ReportMetric(overflow/float64(b.N), "overflow-points")
			b.ReportMetric(sent/float64(b.N), "export-B")
			b.ReportMetric(sent/per, "export-B/key")
			b.ReportMetric(alloc/per, "export-alloc-B/key")
			b.ReportMetric(peak/float64(b.N), "export-peak-B")
			b.ReportMetric(peak/per, "export-peak-B/key")
			b.ReportMetric(exportTime/per, "export-ns/key")
		})
	}
}

// BenchmarkRecordPerKey measures recording one completed request with many keys present: for a
// virtual key that already has its series, and with the virtual key labels off, the default.
func BenchmarkRecordPerKey(b *testing.B) {
	keys := footprintKeyCount(b)
	p := &OtelPlugin{}
	for _, keyLabels := range []bool{true, false} {
		name := "keys"
		if !keyLabels {
			name = "nokeys"
		}
		b.Run(name, func(b *testing.B) {
			c := newFootprintCollector()
			defer c.Close()
			m := footprintExporter(b, c, keyLabels, false)
			defer m.Shutdown(context.Background())
			traces := make([]*schemas.Trace, keys)
			for i := range traces {
				traces[i] = footprintTrace("unary", i)
				footprintRecord(p, m, traces[i])
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				footprintRecord(p, m, traces[i%keys])
			}
		})
	}
}

// warnRecorder keeps the warnings logged through it.
type warnRecorder struct {
	testLogger
	mu       sync.Mutex
	warnings []string
}

func (l *warnRecorder) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}

// An export that carries the SDK's overflow series is reported once, naming the metrics, and an
// export under the limit is not reported at all.
func TestExportWarnsWhenLabelSetsOverflow(t *testing.T) {
	// The SDK keeps 2000 series per metric by default and folds the rest into its overflow series.
	const sdkCardinalityLimit = 2000
	for _, tc := range []struct {
		name string
		keys int
		want bool
	}{{"under the limit", 2, false}, {"over the limit", sdkCardinalityLimit + 5, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFootprintCollector()
			defer c.Close()
			m := footprintExporter(t, c, true, false)
			defer m.Shutdown(context.Background())
			recorder := &warnRecorder{}
			logger = recorder
			for i := range tc.keys {
				footprintRecord(&OtelPlugin{}, m, footprintTrace("mcp", i))
			}
			for range 3 {
				if err := m.provider.ForceFlush(context.Background()); err != nil {
					t.Fatalf("ForceFlush: %v", err)
				}
			}
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if !tc.want {
				if len(recorder.warnings) != 0 {
					t.Fatalf("warned under the limit: %v", recorder.warnings)
				}
				return
			}
			if len(recorder.warnings) != 1 || !strings.Contains(recorder.warnings[0], "mcp.client.operation.duration") {
				t.Fatalf("want one warning naming the MCP metric over three exports, got %v", recorder.warnings)
			}
		})
	}
}
