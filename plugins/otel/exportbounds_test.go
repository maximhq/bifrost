package otel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	metricscollector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// blackholeListener accepts TCP connections and then never speaks. This is the shape of a
// realistic misconfiguration — a wrong port, or an ingress that terminates the connection
// but routes nowhere — and it is strictly worse than a closed port, which fails fast.
func blackholeListener(t *testing.T) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	var conns atomic.Value
	conns.Store([]net.Conn{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				close(done)
				return
			}
			// Hold the connection open without reading or writing.
			existing, _ := conns.Load().([]net.Conn)
			conns.Store(append(existing, c))
		}
	}()
	return ln.Addr().String(), func() {
		_ = ln.Close()
		<-done
		if held, ok := conns.Load().([]net.Conn); ok {
			for _, c := range held {
				_ = c.Close()
			}
		}
	}
}

func testTarget(t *testing.T, client traceExporter, timeout time.Duration) *otelTarget {
	t.Helper()
	return &otelTarget{
		serviceName:   "test-svc",
		url:           "test://target",
		traceType:     TraceTypeGenAIExtension,
		client:        client,
		exportTimeout: timeout,
	}
}

// TestInject_GRPCExportHonoursTimeout is the regression for the outage. gRPC exports
// carried no deadline of their own and the caller passes context.Background(), so an
// endpoint that completed a TCP handshake but never replied blocked the flush goroutine
// forever — leaking a goroutine and a full trace snapshot per request.
func TestInject_GRPCExportHonoursTimeout(t *testing.T) {
	addr, stop := blackholeListener(t)
	defer stop()

	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)

	client, err := NewOtelClientGRPC(addr, nil, "", true)
	if err != nil {
		t.Fatalf("NewOtelClientGRPC: %v", err)
	}
	defer client.Close()

	const timeout = 400 * time.Millisecond
	plugin := &OtelPlugin{targets: []*otelTarget{testTarget(t, client, timeout)}}

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- plugin.Inject(context.Background(), &schemas.Trace{TraceID: "trace-grpc-timeout"}) }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Inject never returned against a black-holed gRPC endpoint")
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Inject took %v against a black-holed endpoint, expected it bounded near %v", elapsed, timeout)
	}
}

// TestInject_HTTPExportHonoursTimeout covers the same bound on the HTTP path, which
// previously relied on a hardcoded 30s client timeout.
func TestInject_HTTPExportHonoursTimeout(t *testing.T) {
	addr, stop := blackholeListener(t)
	defer stop()

	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)

	const timeout = 400 * time.Millisecond
	client, err := NewOtelClientHTTP("http://"+addr, nil, "", true, timeout)
	if err != nil {
		t.Fatalf("NewOtelClientHTTP: %v", err)
	}
	defer client.Close()

	plugin := &OtelPlugin{targets: []*otelTarget{testTarget(t, client, timeout)}}

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- plugin.Inject(context.Background(), &schemas.Trace{TraceID: "trace-http-timeout"}) }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Inject never returned against a black-holed HTTP endpoint")
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Inject took %v against a black-holed endpoint, expected it bounded near %v", elapsed, timeout)
	}
}

// failingClient always errors, standing in for a permanently misconfigured collector.
type failingClient struct{ calls atomic.Int64 }

func (c *failingClient) emit(_ context.Context, _ []*ResourceSpan) (traceExportResult, error) {
	c.calls.Add(1)
	return traceExportResult{}, errors.New("collector unreachable")
}
func (c *failingClient) Close() error { return nil }

// TestTraceExportMetrics verifies registration, per-profile totals and recovery
// through Init -> Inject -> OTLP, including collection without new requests.
func TestTraceExportMetrics(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "cumulative")
	var recovered atomic.Bool
	var traceCalls atomic.Int64
	var mu sync.Mutex
	var received []*metricspb.Metric
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/failing-traces":
			traceCalls.Add(1)
			if !recovered.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		case "/healthy-traces":
		case "/v1/metrics":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read metrics: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req metricscollector.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Errorf("decode OTLP metrics: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			for _, rm := range req.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					received = append(received, sm.Metrics...)
				}
			}
			mu.Unlock()
		default:
			t.Errorf("unexpected collector path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(collector.Close)

	// Profiles sharing a service and destination must still have distinct series.
	profiles := []*Profile{{Enabled: false}}
	for _, path := range []string{"/failing-traces", "/healthy-traces"} {
		profiles = append(profiles, &Profile{
			Enabled: true, TracesEnabled: true, MetricsEnabled: true,
			ServiceName: "same-service", Protocol: ProtocolHTTP, Insecure: true,
			CollectorURL:        schemas.NewSecretVar(collector.URL + path),
			MetricsEndpoint:     schemas.NewSecretVar(collector.URL + "/v1/metrics"),
			MetricsPushInterval: 300,
		})
	}
	metricsOnly, tracesOnly := *profiles[2], *profiles[2]
	metricsOnly.TracesEnabled, metricsOnly.CollectorURL = false, nil
	tracesOnly.MetricsEnabled, tracesOnly.MetricsEndpoint = false, nil
	profiles = append(profiles, &metricsOnly, &tracesOnly)
	plugin, err := Init(context.Background(), &Config{Profiles: profiles}, testLogger{}, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Cleanup() })

	check := func(wantFailed, wantSuppressed int64) {
		t.Helper()
		mu.Lock()
		received = nil
		mu.Unlock()
		for _, target := range plugin.targets {
			if target.metricsExporter != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := target.metricsExporter.provider.ForceFlush(ctx)
				cancel()
				require.NoError(t, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		want := map[string]map[int64]int64{
			"bifrost_otel_trace_exports_failed_total":     {1: wantFailed, 2: 0},
			"bifrost_otel_trace_exports_suppressed_total": {1: wantSuppressed, 2: 0},
		}
		seen := make(map[string]map[int64]int64)
		for _, m := range received {
			if _, ok := want[m.Name]; !ok {
				continue
			}
			sum := m.GetSum()
			require.NotNil(t, sum, m.Name)
			require.True(t, sum.IsMonotonic, m.Name)
			require.Equal(t, metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, sum.AggregationTemporality)
			require.Len(t, sum.DataPoints, 1)
			dp := sum.DataPoints[0]
			index, instance := int64(-1), ""
			for _, attr := range dp.Attributes {
				switch attr.Key {
				case "otel_profile_index":
					index = attr.Value.GetIntValue()
				case "bifrost_instance_id":
					instance = attr.Value.GetStringValue()
				}
			}
			require.Len(t, dp.Attributes, 2)
			require.Equal(t, serviceInstanceID, instance)
			if seen[m.Name] == nil {
				seen[m.Name] = make(map[int64]int64)
			}
			require.NotContains(t, seen[m.Name], index, "duplicate series for %s", m.Name)
			seen[m.Name][index] = dp.GetAsInt()
		}
		require.Equal(t, want, seen)
	}

	check(0, 0)
	trace := &schemas.Trace{TraceID: "export-health"}
	for range breakerFailureThreshold + 3 {
		require.NoError(t, plugin.Inject(context.Background(), trace))
	}
	require.EqualValues(t, breakerFailureThreshold, traceCalls.Load())
	check(breakerFailureThreshold, 3)
	check(breakerFailureThreshold, 3) // Idle collection must not reset or re-add totals.

	recovered.Store(true)
	plugin.targets[0].breakerOpenUntil.Store(time.Now().Add(-time.Second).UnixNano())
	require.NoError(t, plugin.Inject(context.Background(), trace))
	require.Zero(t, plugin.targets[0].breakerOpenUntil.Load())
	check(breakerFailureThreshold, 3) // Recovery keeps the lifetime totals.
}

// Initialization and final metrics export are outside the timed loop. Trace export
// is stubbed to isolate Inject from network I/O, with an empty trace in each case.
func BenchmarkInjectExportHealth(b *testing.B) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	b.Cleanup(collector.Close)
	for _, tc := range []struct {
		name           string
		metricsEnabled bool
		breakerOpen    bool
	}{
		{"metrics_disabled/healthy", false, false},
		{"metrics_disabled/breaker_open", false, true},
		{"metrics_enabled/healthy", true, false},
		{"metrics_enabled/breaker_open", true, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			plugin, err := Init(context.Background(), &Config{Profiles: []*Profile{{
				Enabled: true, TracesEnabled: true, MetricsEnabled: tc.metricsEnabled,
				Protocol: ProtocolHTTP, Insecure: true,
				CollectorURL:        schemas.NewSecretVar(collector.URL + "/v1/traces"),
				MetricsEndpoint:     schemas.NewSecretVar(collector.URL + "/v1/metrics"),
				MetricsPushInterval: 300,
			}}}, testLogger{}, nil, "")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = plugin.Cleanup() })
			target := plugin.targets[0]
			_ = target.client.Close()
			target.client = stubOtelClient{}
			if tc.breakerOpen {
				target.breakerOpenUntil.Store(time.Now().Add(time.Hour).UnixNano())
			}
			trace := &schemas.Trace{TraceID: "bench"}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_ = plugin.Inject(context.Background(), trace)
			}
		})
	}
}

// TestInject_CircuitBreakerStopsDialling verifies that a permanently bad endpoint stops
// costing an export attempt per request. Without the breaker, every request pays the full
// export timeout for as long as the misconfiguration lasts.
func TestInject_CircuitBreakerStopsDialling(t *testing.T) {
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)

	client := &failingClient{}
	target := testTarget(t, client, time.Second)
	plugin := &OtelPlugin{targets: []*otelTarget{target}}

	// Drive well past the threshold.
	const attempts = breakerFailureThreshold + 50
	for i := range attempts {
		if err := plugin.Inject(context.Background(), &schemas.Trace{TraceID: "trace-breaker"}); err != nil {
			t.Fatalf("Inject returned an error on attempt %d: %v", i, err)
		}
	}

	if calls := client.calls.Load(); calls > breakerFailureThreshold {
		t.Fatalf("breaker did not open: %d export attempts for %d injects (threshold %d)", calls, attempts, breakerFailureThreshold)
	}
	if suppressed := target.suppressedExports.Load(); suppressed == 0 {
		t.Fatal("expected suppressed exports once the breaker opened, got 0")
	}
}

// TestBreakerRecoversAfterCooldown verifies the breaker lets a probe through once the
// cooldown elapses, so a collector that comes back is picked up again.
func TestBreakerRecoversAfterCooldown(t *testing.T) {
	target := &otelTarget{url: "test://recover"}

	for range breakerFailureThreshold {
		target.tripBreaker()
	}
	if !target.breakerOpen() {
		t.Fatal("breaker should be open after reaching the failure threshold")
	}

	// Expire the cooldown.
	target.breakerOpenUntil.Store(time.Now().Add(-time.Millisecond).UnixNano())
	if target.breakerOpen() {
		t.Fatal("breaker should allow a probe once the cooldown has elapsed")
	}

	target.resetBreaker()
	if target.breakerOpen() {
		t.Fatal("breaker should stay closed after a successful export")
	}
	if got := target.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("consecutiveFailures = %d after reset, want 0", got)
	}
}

// TestBreakerAllowsSingleProbeUnderConcurrency locks in the half-open guarantee. A batch of
// traces flushing at the instant the cooldown expires races on the same transition, and only
// one of them may dial a collector that is probably still dead. If every racer got through,
// each would block for a full exportTimeout, which is the cost the breaker exists to avoid.
func TestBreakerAllowsSingleProbeUnderConcurrency(t *testing.T) {
	target := &otelTarget{url: "test://concurrent-probe"}

	for range breakerFailureThreshold {
		target.tripBreaker()
	}
	// Expire the cooldown so every goroutine below sees the breaker as probe-ready.
	target.breakerOpenUntil.Store(time.Now().Add(-time.Millisecond).UnixNano())

	const callers = 64
	var allowed atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			if !target.breakerOpen() {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 1 {
		t.Fatalf("breaker allowed %d probes through, want exactly 1", got)
	}
	if got := target.suppressedExports.Load(); got != callers-1 {
		t.Fatalf("suppressedExports = %d, want %d", got, callers-1)
	}
}

func TestResolveExportTimeout(t *testing.T) {
	cases := []struct {
		name    string
		seconds int
		want    time.Duration
		wantErr bool
	}{
		{name: "unset uses default", seconds: 0, want: DefaultExportTimeout},
		{name: "explicit value", seconds: 12, want: 12 * time.Second},
		{name: "at max", seconds: int(MaxExportTimeout / time.Second), want: MaxExportTimeout},
		{name: "negative rejected", seconds: -1, wantErr: true},
		{name: "above max rejected", seconds: int(MaxExportTimeout/time.Second) + 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveExportTimeout(tc.seconds)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %d seconds", tc.seconds)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveExportTimeout(%d) = %v, want %v", tc.seconds, got, tc.want)
			}
		})
	}
}

type partialSuccessLogger struct {
	testLogger
	warnings []string
}

func (l *partialSuccessLogger) Warn(format string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

func TestInjectObservesPartialSuccess(t *testing.T) {
	const diagnostic = `deprecated credential "example-credential": collector span limit`
	response := &collectorpb.ExportTraceServiceResponse{
		PartialSuccess: &collectorpb.ExportTracePartialSuccess{
			RejectedSpans: 1,
			ErrorMessage:  diagnostic,
		},
	}
	for _, protocol := range []Protocol{ProtocolHTTP, ProtocolGRPC} {
		t.Run(string(protocol), func(t *testing.T) {
			log := &partialSuccessLogger{}
			oldLogger := logger
			logger = log
			t.Cleanup(func() { logger = oldLogger })
			var client traceExporter
			var calls *atomic.Int64
			switch protocol {
			case ProtocolHTTP:
				payload, err := proto.Marshal(response)
				require.NoError(t, err)
				httpCalls := &atomic.Int64{}
				calls = httpCalls
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					httpCalls.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/x-protobuf")
					_, _ = w.Write(payload)
				}))
				t.Cleanup(server.Close)
				client, err = NewOtelClientHTTP(server.URL, map[string]string{"Authorization": "Bearer  example-credential"}, "", false, time.Second)
				require.NoError(t, err)
			case ProtocolGRPC:
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				receiver := &partialSuccessCollector{response: response}
				calls = &receiver.calls
				server := grpc.NewServer()
				collectorpb.RegisterTraceServiceServer(server, receiver)
				go func() { _ = server.Serve(listener) }()
				t.Cleanup(server.Stop)
				client, err = NewOtelClientGRPC(listener.Addr().String(), map[string]string{"Authorization": "Bearer  example-credential"}, "", true)
				require.NoError(t, err)
			}
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			target := testTarget(t, client, time.Second)
			target.profileIndex = 3
			target.consecutiveFailures.Store(2)
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			target.metricsExporter = &MetricsExporter{meter: provider.Meter("test")}
			target.metricsExporter.initMetrics()

			plugin := &OtelPlugin{targets: []*otelTarget{target}}
			trace := &schemas.Trace{
				TraceID: "0af7651916cd43dd8448eb211c80319c",
				Spans: []*schemas.Span{
					{SpanID: "b7ad6b7169203331", Name: "first"},
					{SpanID: "b7ad6b7169203332", Name: "second"},
				},
			}
			for range breakerFailureThreshold + 1 {
				require.NoError(t, plugin.Inject(t.Context(), trace))
			}
			require.EqualValues(t, breakerFailureThreshold+1, calls.Load())
			stats := plugin.ExportStats()[target.profileIndex]
			require.Zero(t, stats.Failed)
			require.Zero(t, stats.Suppressed)
			require.Zero(t, target.consecutiveFailures.Load())
			require.EqualValues(t, breakerFailureThreshold+1, stats.RejectedSpans)
			require.EqualValues(t, breakerFailureThreshold+1, stats.PartialExports)
			require.Len(t, log.warnings, 1)
			require.Contains(t, log.warnings[0], fmt.Sprintf("%q", `deprecated credential "[redacted]": collector span limit`))
			require.NotContains(t, log.warnings[0], "example-credential")
			var collected metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &collected))
			counters := map[string]int64{}
			for _, scope := range collected.ScopeMetrics {
				for _, instrument := range scope.Metrics {
					if sum, ok := instrument.Data.(metricdata.Sum[int64]); ok {
						for _, point := range sum.DataPoints {
							if index, ok := point.Attributes.Value(attribute.Key("otel_profile_index")); ok {
								require.EqualValues(t, 3, index.AsInt64())
								instanceID, hasInstance := point.Attributes.Value(attribute.Key("bifrost_instance_id"))
								require.True(t, hasInstance)
								require.Equal(t, serviceInstanceID, instanceID.AsString())
								counters[instrument.Name] = point.Value
							}
						}
					}
				}
			}
			require.Equal(t, map[string]int64{
				"bifrost_otel_trace_rejected_spans_total":  breakerFailureThreshold + 1,
				"bifrost_otel_trace_partial_exports_total": breakerFailureThreshold + 1,
			}, counters)
		})
	}
}

func TestInject_NonProtobuf2xxAckDoesNotFailOrOpenBreaker(t *testing.T) {
	log := &partialSuccessLogger{}
	oldLogger := logger
	logger = log
	t.Cleanup(func() { logger = oldLogger })

	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)

	client, err := NewOtelClientHTTP(server.URL, nil, "", false, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	target := testTarget(t, client, time.Second)
	target.consecutiveFailures.Store(2)
	plugin := &OtelPlugin{targets: []*otelTarget{target}}
	trace := &schemas.Trace{
		TraceID: "0af7651916cd43dd8448eb211c80319c",
		Spans:   []*schemas.Span{{SpanID: "b7ad6b7169203331", Name: "first"}},
	}
	const totalExports = breakerFailureThreshold + 5
	for range totalExports {
		require.NoError(t, plugin.Inject(t.Context(), trace))
	}
	require.EqualValues(t, totalExports, calls.Load())
	stats := plugin.ExportStats()[target.profileIndex]
	require.Zero(t, stats.Failed)
	require.Zero(t, stats.Suppressed)
	require.Zero(t, stats.RejectedSpans)
	require.Zero(t, stats.PartialExports)
	require.Zero(t, target.consecutiveFailures.Load())
	require.Len(t, log.warnings, 1)
}

func TestWarningOnlyAcknowledgement(t *testing.T) {
	log := &partialSuccessLogger{}
	oldLogger := logger
	logger = log
	t.Cleanup(func() { logger = oldLogger })
	target := &otelTarget{}
	message := "collector warning for example-value " + strings.Repeat("界", 100)
	result := traceExportResult{
		partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: message},
		headers:        map[string]string{"Authorization": "Bearer example-value"},
	}
	for range exportLogThrottle + 1 {
		target.recordPartialSuccess(t.Context(), result)
	}
	require.Zero(t, target.partialExports.Load())
	require.Zero(t, target.rejectedSpans.Load())
	require.Len(t, log.warnings, 2)
	require.Contains(t, log.warnings[0], "collector warning")
	require.NotContains(t, log.warnings[0], "example-value")
	require.True(t, utf8.ValidString(result.diagnostic()))
	require.LessOrEqual(t, len(result.diagnostic()), maxCollectorDiagnosticBytes+3)
	require.True(t, strings.HasSuffix(result.diagnostic(), "..."))
}

func TestDiagnosticRedactsOverlappingValues(t *testing.T) {
	for _, tenant := range []string{"acme", "token acme"} {
		result := traceExportResult{
			partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: "invalid token acme-live-example"},
			headers:        map[string]string{"X-Tenant": tenant, "Authorization": "Bearer acme-live-example"},
		}
		for range 100 {
			diagnostic := result.diagnostic()
			require.NotContains(t, diagnostic, "live-example")
			require.NotContains(t, diagnostic, "acme")
			require.Contains(t, diagnostic, "[redacted]")
		}
	}
}

func TestDiagnosticRedactsAuthorizationWhitespace(t *testing.T) {
	for _, headerName := range []string{"authorization", "Proxy-Authorization"} {
		for _, authorization := range []string{
			"Bearer example-credential",
			"Bearer  example-credential",
			"Bearer   example-credential ",
			"Basic  example-credential",
		} {
			t.Run(headerName+"/"+authorization, func(t *testing.T) {
				result := traceExportResult{
					partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: `deprecated credential "example-credential"; tenant example`},
					headers:        map[string]string{headerName: authorization, "X-Tenant": "example"},
				}
				for range 100 {
					require.Equal(t, `deprecated credential "[redacted]"; tenant [redacted]`, result.diagnostic())
				}
			})
		}
	}
}

func TestDiagnosticRedactsDecodedBasicAuthAndProxyAuthorization(t *testing.T) {
	encodedWithPassword := base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-password"))
	encodedUsernameOnly := base64.StdEncoding.EncodeToString([]byte("fixture-token:"))
	for _, tc := range []struct {
		name    string
		headers map[string]string
		raw     string
		want    string
	}{
		{
			name:    "proxy_authorization_bearer_bare_token",
			headers: map[string]string{"Proxy-Authorization": "Bearer  fixture-token"},
			raw:     "invalid token fixture-token",
			want:    "invalid token [redacted]",
		},
		{
			name:    "authorization_basic_decoded_password",
			headers: map[string]string{"Authorization": "Basic " + encodedWithPassword},
			raw:     "invalid password fixture-password and encoded " + encodedWithPassword,
			want:    "invalid password [redacted] and encoded [redacted]",
		},
		{
			name:    "proxy_authorization_basic_decoded_password_overlapping",
			headers: map[string]string{"Proxy-Authorization": "basic  " + encodedWithPassword, "X-Overlap": "password fixture"},
			raw:     "invalid password fixture-password",
			want:    "invalid [redacted]",
		},
		{
			name:    "authorization_basic_username_only_token",
			headers: map[string]string{"Authorization": "Basic " + encodedUsernameOnly},
			raw:     "invalid token fixture-token",
			want:    "invalid token [redacted]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := traceExportResult{
				partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: tc.raw},
				headers:        tc.headers,
			}
			for range 100 {
				got := result.diagnostic()
				require.Equal(t, tc.want, got)
				require.NotContains(t, got, "fixture-password")
				require.NotContains(t, got, "fixture-token")
				require.NotContains(t, got, encodedWithPassword)
			}
		})
	}
}

func TestDiagnosticBoundsLargeMessageBeforeMatching(t *testing.T) {
	large := strings.Repeat("1", 4<<20)
	result := traceExportResult{
		partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: large},
		headers:        map[string]string{"X-Scope-OrgID": "1"},
	}
	start := time.Now()
	got := result.diagnostic()
	require.Less(t, time.Since(start), 50*time.Millisecond)
	require.Equal(t, "[redacted]...", got)

	// A secret straddling byte 256 is still redacted cleanly before truncation.
	prefix := strings.Repeat("a", maxCollectorDiagnosticBytes-4)
	secret := "super-secret-boundary-token"
	straddling := traceExportResult{
		partialSuccess: &collectorpb.ExportTracePartialSuccess{ErrorMessage: prefix + secret + "-tail-padding-beyond-limit"},
		headers:        map[string]string{"Authorization": "Bearer " + secret},
	}
	gotStraddle := straddling.diagnostic()
	require.NotContains(t, gotStraddle, "super-secret")
	require.NotContains(t, gotStraddle, "boundary-token")
	require.True(t, strings.HasSuffix(gotStraddle, "..."))
}

func TestDiagnosticRedactsRepeatedSecretsAcrossScanBoundary(t *testing.T) {
	secret := "K" + strings.Repeat("x", 98) + "Z"
	largeSecret := "K" + strings.Repeat("x", 4998) + "Z"
	for _, tc := range []struct {
		secret  string
		message string
	}{
		{secret: secret, message: strings.Repeat(secret, 4)},
		{secret: secret, message: strings.Repeat(secret, 40)},
		{secret: secret, message: strings.Repeat(secret+" ", 40)},
		{secret: largeSecret, message: strings.Repeat(largeSecret, 21) + largeSecret[:3000]},
	} {
		got := (traceExportResult{
			partialSuccess: &collectorpb.ExportTracePartialSuccess{
				RejectedSpans: 1,
				ErrorMessage:  tc.message,
			},
			headers: map[string]string{"X-API-Key": tc.secret},
		}).diagnostic()
		require.NotContains(t, got, "K")
		require.NotContains(t, got, "xx")
		require.NotContains(t, got, "Z")
		require.LessOrEqual(t, len(got), maxCollectorDiagnosticBytes+len("..."))
	}
}

func TestExportStatsPreservesProfilesSharingCollectorURL(t *testing.T) {
	firstAck, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{
		PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 2},
	})
	require.NoError(t, err)
	secondAck, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{
		PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 5},
	})
	require.NoError(t, err)

	var secondCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.Header.Get("X-Profile") {
		case "zero":
			w.Header().Set("Content-Type", "application/x-protobuf")
			_, _ = w.Write(firstAck)
		case "one":
			if secondCalls.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/x-protobuf")
				_, _ = w.Write(secondAck)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	rawCfg := fmt.Sprintf(`{"profiles":[
		{"collector_url":%q,"trace_type":"genai_extension","protocol":"http","headers":{"X-Profile":"zero"}},
		{"collector_url":%q,"trace_type":"genai_extension","protocol":"http","headers":{"X-Profile":"one"}}
	]}`, server.URL, server.URL)
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(rawCfg), &cfg))

	plugin, err := Init(t.Context(), &cfg, testLogger{}, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	trace := &schemas.Trace{
		TraceID: "0af7651916cd43dd8448eb211c80319c",
		Spans:   []*schemas.Span{{SpanID: "b7ad6b7169203331", Name: "first"}},
	}
	require.NoError(t, plugin.Inject(t.Context(), trace))
	require.NoError(t, plugin.Inject(t.Context(), trace))

	stats := plugin.ExportStats()
	require.Len(t, stats, 2)
	require.EqualValues(t, 0, stats[0].Failed)
	require.EqualValues(t, 0, stats[0].Suppressed)
	require.EqualValues(t, 4, stats[0].RejectedSpans)
	require.EqualValues(t, 2, stats[0].PartialExports)
	require.EqualValues(t, 1, stats[1].Failed)
	require.EqualValues(t, 0, stats[1].Suppressed)
	require.EqualValues(t, 5, stats[1].RejectedSpans)
	require.EqualValues(t, 1, stats[1].PartialExports)
}

func TestHTTPPartialSuccessDiagnosticRedactsEndpointCredentials(t *testing.T) {
	oldLogger := logger
	logger = bifrost.NewDefaultLogger(schemas.LogLevelError)
	t.Cleanup(func() { logger = oldLogger })
	password := "fixture-password/x"
	values := []string{"fixture-query-one", "fixture/query+two"}
	header := "fixture-header"
	basic := base64.StdEncoding.EncodeToString([]byte("fixture-user:" + password))
	raw := strings.Join([]string{password, values[0], values[1], header, url.QueryEscape(values[1]), basic}, " ")
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Equal(t, values, req.URL.Query()["credential"])
		body, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: raw}})
		require.NoError(t, err)
		_, _ = w.Write(body)
	}))
	defer collector.Close()
	endpoint, err := url.Parse(collector.URL)
	require.NoError(t, err)
	endpoint.User = url.UserPassword("fixture-user", password)
	query := url.Values{"credential": values, "empty": {""}}
	endpoint.RawQuery = query.Encode()
	client, err := NewOtelClientHTTP(endpoint.String(), map[string]string{"X-Fixture": header}, "", false, time.Second)
	require.NoError(t, err)
	defer client.Close()
	result, err := client.emit(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.partialSuccess.GetRejectedSpans())
	got := result.diagnostic()
	for _, secret := range []string{password, values[0], values[1], header, url.QueryEscape(values[1]), basic} {
		require.NotContains(t, got, secret)
	}
	require.Equal(t, strings.TrimSpace(strings.Repeat("[redacted] ", 6)), got)
}

func TestHTTPDiagnosticRedactsRawQueryAndUsernameOnlyCredentials(t *testing.T) {
	oldLogger := logger
	logger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	t.Cleanup(func() { logger = oldLogger })
	const rawToken = "fixture/token+secret"
	for _, tc := range []struct {
		name, username, suffix, echo string
	}{
		{"username_only_basic", "fixture-token", "", base64.StdEncoding.EncodeToString([]byte("fixture-token:"))},
		{"username_only_raw", "fixture-token", "", "fixture-token"},
		{"username_only_escaped", rawToken, "", strings.Join([]string{rawToken, url.QueryEscape(rawToken), url.User(rawToken).String()}, " ")},
		{"raw_query", "", "?credential=fixture%20query%2fvalue", "fixture%20query%2fvalue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tc.username != "" {
					username, password, ok := req.BasicAuth()
					require.True(t, ok)
					require.Equal(t, tc.username, username)
					require.Empty(t, password)
				}
				body, err := proto.Marshal(&collectorpb.ExportTraceServiceResponse{PartialSuccess: &collectorpb.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: "collector echoed " + tc.echo}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			}))
			defer collector.Close()
			endpoint := collector.URL + tc.suffix
			if tc.username != "" {
				u, err := url.Parse(endpoint)
				require.NoError(t, err)
				u.User = url.User(tc.username)
				endpoint = u.String()
			}
			client, err := NewOtelClientHTTP(endpoint, nil, "", false, time.Second)
			require.NoError(t, err)
			defer client.Close()
			result, err := client.emit(context.Background(), nil)
			require.NoError(t, err)
			got := result.diagnostic()
			if tc.name == "username_only_escaped" {
				require.Equal(t, "collector echoed [redacted] [redacted] [redacted]", got)
			} else {
				require.Equal(t, "collector echoed [redacted]", got)
			}
		})
	}
}
