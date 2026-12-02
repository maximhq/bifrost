package otel

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// MetricsConfig holds configuration for the OTEL metrics exporter
type MetricsConfig struct {
	ServiceName        string
	Endpoint           string
	Headers            map[string]string
	Protocol           Protocol
	TLSCACert          string
	Insecure           bool // Skip TLS when true; ignored if TLSCACert is set
	PushInterval       int  // in seconds
	MaxExportBatchSize int  // data points per export request; 0 sets no profile limit
	// ExportTimeout bounds an HTTP metrics export including retries; zero uses the default.
	ExportTimeout time.Duration

	VirtualKeyLabels bool // keep virtual_key_id and virtual_key_name on the metrics
	UserLabels       bool // keep user_id and user_name on the metrics
}

// MetricsExporter handles OTEL metrics export
type MetricsExporter struct {
	provider *sdkmetric.MeterProvider
	meter    metric.Meter

	virtualKeyLabels bool // keep virtual_key_id and virtual_key_name
	userLabels       bool // add user_id and user_name to the LLM metrics

	// Bifrost metrics - counters
	upstreamRequestsTotal *syncInt64Counter
	successRequestsTotal  *syncInt64Counter
	errorRequestsTotal    *syncInt64Counter
	inputTokensTotal      *syncInt64Counter
	outputTokensTotal     *syncInt64Counter
	cacheHitsTotal        *syncInt64Counter

	// Provider-side prompt cache token counters (distinct from cacheHitsTotal, which
	// counts Bifrost's own semantic-cache hits).
	cacheReadInputTokensTotal    *syncInt64Counter
	cacheWriteInputTokensTotal   *syncInt64Counter
	cacheWriteInputTokens5mTotal *syncInt64Counter
	cacheWriteInputTokens1hTotal *syncInt64Counter

	// Bifrost metrics - float counters (for cost)
	costTotal *syncFloat64Counter

	// Bifrost metrics - histograms
	upstreamLatencySeconds         *syncFloat64Histogram
	overheadLatencyMicros          *syncFloat64Histogram
	overheadComponentMicros        *syncFloat64Histogram
	streamFirstTokenLatencySeconds *syncFloat64Histogram
	streamInterTokenLatencySeconds *syncFloat64Histogram
	requestRetries                 *syncFloat64Histogram

	// OTel MCP semconv duration histogram. _count gives call volume and error.type gives
	// the error rate, so no separate MCP counters are needed.
	mcpClientOperationDuration *syncFloat64Histogram

	// A2A (Agent Gateway) metrics
	a2aClientOperationDuration *syncFloat64Histogram
	relayOperationDuration     *syncFloat64Histogram
	relayUpstreamDuration      *syncFloat64Histogram
	relayOverheadLatency       *syncFloat64Histogram
	relayCostTotal             *syncFloat64Counter

	// HTTP metrics
	httpRequestsTotal     *syncInt64Counter
	httpRequestDuration   *syncFloat64Histogram
	httpRequestSizeBytes  *syncFloat64Histogram
	httpResponseSizeBytes *syncFloat64Histogram
}

// syncInt64Counter wraps metric.Int64Counter with thread-safe lazy initialization
type syncInt64Counter struct {
	counter metric.Int64Counter
	once    sync.Once
	name    string
	desc    string
	unit    string
	meter   metric.Meter
}

func (c *syncInt64Counter) Add(ctx context.Context, value int64, opts ...metric.AddOption) {
	c.once.Do(func() {
		var err error
		c.counter, err = c.meter.Int64Counter(c.name,
			metric.WithDescription(c.desc),
			metric.WithUnit(c.unit),
		)
		if err != nil {
			logger.Error("failed to create counter %s: %v", c.name, err)
		}
	})
	if c.counter != nil {
		c.counter.Add(ctx, value, opts...)
	}
}

// syncFloat64Counter wraps metric.Float64Counter with thread-safe lazy initialization
type syncFloat64Counter struct {
	counter metric.Float64Counter
	once    sync.Once
	name    string
	desc    string
	unit    string
	meter   metric.Meter
}

func (c *syncFloat64Counter) Add(ctx context.Context, value float64, opts ...metric.AddOption) {
	c.once.Do(func() {
		var err error
		c.counter, err = c.meter.Float64Counter(c.name,
			metric.WithDescription(c.desc),
			metric.WithUnit(c.unit),
		)
		if err != nil {
			logger.Error("failed to create float counter %s: %v", c.name, err)
		}
	})
	if c.counter != nil {
		c.counter.Add(ctx, value, opts...)
	}
}

// Keep in sync with plugins/telemetry/main.go's identical arrays so the Prometheus
// and OTel exporters report the same quantile estimates for the same metric.
var (
	// upstreamLatencyBuckets: end-to-end / upstream LLM call latency. Top end (900s)
	// covers reasoning-model and long-context outliers; without these buckets p99
	// collapses to the highest finite bucket boundary.
	upstreamLatencyBuckets = []float64{
		.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5,
		10, 15, 30, 45, 60, 90, 120, 180, 300, 600, 900,
	}

	// overheadLatencyBuckets: Bifrost's own processing cost, i.e. total minus time
	// blocked on upstream sockets, in microseconds. A different scale entirely from
	// upstream latency: healthy values run from sub-millisecond to low tens of ms,
	// dominated by request and response marshalling. Microseconds keep the fast,
	// sub-millisecond common case as clean integers instead of tiny fractions. The
	// tail up to 30_000_000us catches queue saturation and pathological payloads.
	overheadLatencyBuckets = []float64{
		100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000,
		250000, 500000, 1000000, 2500000, 5000000, 10000000, 30000000,
	}

	// firstTokenLatencyBuckets: TTFT. Bimodal - sub-second for fast streaming
	// providers, tens to hundreds of seconds for reasoning models. Purely additive
	// over the prior SDK-default fallback so historical queries remain valid.
	firstTokenLatencyBuckets = []float64{
		.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5,
		10, 20, 30, 60, 120, 300,
	}

	// interTokenLatencyBuckets: inter-token latency. Typically single-digit ms to ~1s.
	// Adds .001 for fast models (Haiku) and keeps 10 at the top so the array is
	// purely additive over the prior SDK-default fallback.
	interTokenLatencyBuckets = []float64{
		.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10,
	}

	// httpBodySizeBuckets: HTTP request/response body sizes, 100B to 1GB
	// (matches prometheus.ExponentialBuckets(100, 10, 8) on the Prometheus side).
	// The SDK default boundaries top out at 10,000, which would collapse any
	// payload over 10KB into +Inf.
	httpBodySizeBuckets = []float64{
		100, 1_000, 10_000, 100_000, 1_000_000, 10_000_000, 100_000_000, 1_000_000_000,
	}

	// mcpOperationDurationBuckets: boundaries recommended by the MCP semconv.
	mcpOperationDurationBuckets = []float64{
		0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30, 60, 120, 300,
	}
)

// syncFloat64Histogram wraps metric.Float64Histogram with thread-safe lazy initialization
type syncFloat64Histogram struct {
	histogram  metric.Float64Histogram
	once       sync.Once
	name       string
	desc       string
	unit       string
	meter      metric.Meter
	boundaries []float64
}

func (h *syncFloat64Histogram) Record(ctx context.Context, value float64, opts ...metric.RecordOption) {
	h.once.Do(func() {
		// Explicit boundaries must be set at histogram-creation time; the SDK
		// default is calibrated for milliseconds and silently collapses our
		// seconds-valued latencies into +Inf above ~10s without this.
		histOpts := []metric.Float64HistogramOption{
			metric.WithDescription(h.desc),
			metric.WithUnit(h.unit),
		}
		if len(h.boundaries) > 0 {
			histOpts = append(histOpts, metric.WithExplicitBucketBoundaries(h.boundaries...))
		}
		var err error
		h.histogram, err = h.meter.Float64Histogram(h.name, histOpts...)
		if err != nil {
			logger.Error("failed to create histogram %s: %v", h.name, err)
		}
	})
	if h.histogram != nil {
		h.histogram.Record(ctx, value, opts...)
	}
}

// newMetricsResource builds the metrics resource. service.instance.id stays here because
// OTLP-native backends read instance identity off the resource with no conversion; the
// per-replica datapoint label is named bifrost_instance_id so that a collector with
// resource_to_telemetry_conversion, which turns this attribute into a service_instance_id
// label, cannot collide with it and drop the metric.
func newMetricsResource(serviceName string) (*resource.Resource, error) {
	return resource.Merge(
		resource.Default(),
		resource.NewSchemaless(
			semconv.ServiceName(serviceName),
			semconv.ServiceInstanceID(serviceInstanceID),
		),
	)
}

// NewMetricsExporter creates a new OTEL metrics exporter
func NewMetricsExporter(ctx context.Context, config *MetricsConfig) (*MetricsExporter, error) {
	res, err := newMetricsResource(config.ServiceName)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource: %w", err)
	}

	// Create exporter based on protocol
	var exporter sdkmetric.Exporter
	readerOpts := []sdkmetric.PeriodicReaderOption{sdkmetric.WithInterval(time.Duration(config.PushInterval) * time.Second)}
	if config.Protocol == ProtocolGRPC {
		exporter, err = createGRPCExporter(ctx, config)
	} else {
		exporter, err = createHTTPExporter(ctx, config)
		readerOpts = append(readerOpts, sdkmetric.WithTimeout(httpMetricsExportTimeout(config)))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create exporter: %w", err)
	}

	// Create meter provider with periodic reader
	// Unset leaves the SDK default, which honours OTEL_METRIC_EXPORT_MAX_BATCH_SIZE.
	if config.MaxExportBatchSize > 0 {
		readerOpts = append(readerOpts, sdkmetric.WithMaxExportBatchSize(config.MaxExportBatchSize))
	}
	provider := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(&overflowWarner{Exporter: exporter, serviceName: config.ServiceName}, readerOpts...)),
	)

	// Set as global provider
	otel.SetMeterProvider(provider)

	// Create meter
	meter := provider.Meter("bifrost",
		metric.WithInstrumentationVersion("1.0.0"),
	)

	// Create metrics exporter
	m := &MetricsExporter{
		provider:         provider,
		meter:            meter,
		virtualKeyLabels: config.VirtualKeyLabels,
		userLabels:       config.UserLabels,
	}

	// Initialize metrics with lazy loading wrappers
	m.initMetrics()

	return m, nil
}

// defaultMetricsExportTimeout bounds an HTTP metrics export when export_timeout is unset.
// It matches the OTLP SDK default, which stops applying once WithHTTPClient supplies the client.
const defaultMetricsExportTimeout = 10 * time.Second

func httpMetricsExportTimeout(config *MetricsConfig) time.Duration {
	if config.ExportTimeout > 0 {
		return config.ExportTimeout
	}
	return defaultMetricsExportTimeout
}

// boundedHTTPMetricsExporter caps direct exports and shutdown flushes even when
// the reader is not supplying the export deadline. Client.Timeout only caps an attempt.
type boundedHTTPMetricsExporter struct {
	sdkmetric.Exporter
	timeout time.Duration
}

func (e boundedHTTPMetricsExporter) Export(ctx context.Context, data *metricdata.ResourceMetrics) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= e.timeout {
		return e.Exporter.Export(ctx, data)
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	return e.Exporter.Export(ctx, data)
}

// registerTraceExportMetrics observes the existing per-target totals without adding
// work to Inject. Each target retains two instruments, one callback and a fixed label
// set for its MeterProvider's lifetime; Cleanup shuts down its collection reader.
func (m *MetricsExporter) registerTraceExportMetrics(target *otelTarget, profileIndex int) error {
	failed, err := m.meter.Int64ObservableCounter("bifrost_otel_trace_exports_failed_total",
		metric.WithDescription("Trace export attempts that returned an error"),
		metric.WithUnit("{trace}"),
	)
	if err != nil {
		return err
	}
	suppressed, err := m.meter.Int64ObservableCounter("bifrost_otel_trace_exports_suppressed_total",
		metric.WithDescription("Traces skipped while the export circuit breaker was open"),
		metric.WithUnit("{trace}"),
	)
	if err != nil {
		return err
	}
	// Profiles can share both service.name and a metrics endpoint. Use the config
	// index to distinguish them without exposing collector URLs or credentials.
	opts := []metric.ObserveOption{metric.WithAttributeSet(attribute.NewSet(
		attribute.Int("otel_profile_index", profileIndex),
		attribute.String("bifrost_instance_id", serviceInstanceID),
	))}
	_, err = m.meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		observer.ObserveInt64(failed, target.failedExports.Load(), opts...)
		observer.ObserveInt64(suppressed, target.suppressedExports.Load(), opts...)
		return nil
	}, failed, suppressed)
	return err
}

func createHTTPExporter(ctx context.Context, config *MetricsConfig) (sdkmetric.Exporter, error) {
	client, err := newMetricsHTTPClient(config)
	if err != nil {
		return nil, err
	}

	opts := []otlpmetrichttp.Option{
		otlpmetrichttp.WithEndpointURL(config.Endpoint),
		otlpmetrichttp.WithHTTPClient(client),
	}
	if len(config.Headers) > 0 {
		opts = append(opts, otlpmetrichttp.WithHeaders(config.Headers))
	}

	exporter, err := otlpmetrichttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return boundedHTTPMetricsExporter{Exporter: exporter, timeout: client.Timeout}, nil
}

func newMetricsHTTPClient(config *MetricsConfig) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The global proxy when it is enabled for API traffic, else the environment.
	transport.Proxy = network.DefaultProxyFunc(network.ClientPurposeAPI)

	// The endpoint scheme decides the transport, so Insecure only relaxes certificate
	// verification.
	if u, err := url.Parse(config.Endpoint); err == nil && u.Scheme == "https" {
		tlsConfig, err := buildTLSConfig(config.TLSCACert, config.Insecure)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tlsConfig
	}

	return newExportClient(transport, httpMetricsExportTimeout(config)), nil
}

func createGRPCExporter(ctx context.Context, config *MetricsConfig) (sdkmetric.Exporter, error) {
	opts := []otlpmetricgrpc.Option{
		// passthrough hands the host name to the proxy dialer unresolved (see
		// network.GRPCPassthroughTarget); the dialer uses the global proxy when it is
		// enabled for API traffic, else the environment's HTTPS proxy as gRPC reads it.
		otlpmetricgrpc.WithEndpoint(network.GRPCPassthroughTarget(config.Endpoint)),
		otlpmetricgrpc.WithDialOption(grpc.WithContextDialer(network.DefaultGRPCDialer(network.ClientPurposeAPI))),
	}

	if len(config.Headers) > 0 {
		opts = append(opts, otlpmetricgrpc.WithHeaders(config.Headers))
	}

	// gRPC insecure mode uses plaintext (no TLS at all). buildTLSConfig is bypassed for that case.
	if config.TLSCACert == "" && config.Insecure {
		opts = append(opts, otlpmetricgrpc.WithTLSCredentials(insecure.NewCredentials()))
	} else {
		tlsConfig, err := buildTLSConfig(config.TLSCACert, false)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetricgrpc.WithTLSCredentials(credentials.NewTLS(tlsConfig)))
	}

	return otlpmetricgrpc.New(ctx, opts...)
}

func (m *MetricsExporter) initMetrics() {
	// Bifrost upstream metrics
	m.upstreamRequestsTotal = &syncInt64Counter{
		name:  "bifrost_upstream_requests_total",
		desc:  "Total number of requests forwarded to upstream providers by Bifrost",
		unit:  "{request}",
		meter: m.meter,
	}

	m.successRequestsTotal = &syncInt64Counter{
		name:  "bifrost_success_requests_total",
		desc:  "Total number of successful requests forwarded to upstream providers by Bifrost",
		unit:  "{request}",
		meter: m.meter,
	}

	m.errorRequestsTotal = &syncInt64Counter{
		name:  "bifrost_error_requests_total",
		desc:  "Total number of error requests forwarded to upstream providers by Bifrost",
		unit:  "{request}",
		meter: m.meter,
	}

	m.inputTokensTotal = &syncInt64Counter{
		name:  "bifrost_input_tokens_total",
		desc:  "Total number of input tokens forwarded to upstream providers by Bifrost",
		unit:  "{token}",
		meter: m.meter,
	}

	m.outputTokensTotal = &syncInt64Counter{
		name:  "bifrost_output_tokens_total",
		desc:  "Total number of output tokens forwarded to upstream providers by Bifrost",
		unit:  "{token}",
		meter: m.meter,
	}

	m.cacheHitsTotal = &syncInt64Counter{
		name:  "bifrost_cache_hits_total",
		desc:  "Total number of cache hits forwarded to upstream providers by Bifrost",
		unit:  "{hit}",
		meter: m.meter,
	}

	m.cacheReadInputTokensTotal = &syncInt64Counter{
		name:  "bifrost_cache_read_input_tokens_total",
		desc:  "Total provider-side prompt-cache read (cached) input tokens. Billed at a reduced rate by the provider",
		unit:  "{token}",
		meter: m.meter,
	}

	m.cacheWriteInputTokensTotal = &syncInt64Counter{
		name:  "bifrost_cache_write_input_tokens_total",
		desc:  "Total provider-side prompt-cache creation (write) input tokens",
		unit:  "{token}",
		meter: m.meter,
	}

	m.cacheWriteInputTokens5mTotal = &syncInt64Counter{
		name:  "bifrost_cache_write_input_tokens_5m_total",
		desc:  "Provider-side prompt-cache write input tokens with a 5-minute TTL (Anthropic only). Subset of bifrost_cache_write_input_tokens_total — do not sum with it",
		unit:  "{token}",
		meter: m.meter,
	}

	m.cacheWriteInputTokens1hTotal = &syncInt64Counter{
		name:  "bifrost_cache_write_input_tokens_1h_total",
		desc:  "Provider-side prompt-cache write input tokens with a 1-hour TTL (Anthropic only). Subset of bifrost_cache_write_input_tokens_total — do not sum with it",
		unit:  "{token}",
		meter: m.meter,
	}

	m.costTotal = &syncFloat64Counter{
		name:  "bifrost_cost_total",
		desc:  "Total cost in USD for requests to upstream providers",
		unit:  "USD",
		meter: m.meter,
	}

	m.upstreamLatencySeconds = &syncFloat64Histogram{
		name:       "bifrost_upstream_latency_seconds",
		desc:       "Latency of requests forwarded to upstream providers by Bifrost",
		unit:       "s",
		meter:      m.meter,
		boundaries: upstreamLatencyBuckets,
	}

	m.overheadLatencyMicros = &syncFloat64Histogram{
		name:       "bifrost_overhead_latency_microseconds",
		desc:       "Latency added by Bifrost itself, in microseconds: total request time minus time blocked on upstream providers",
		unit:       "us",
		meter:      m.meter,
		boundaries: overheadLatencyBuckets,
	}

	m.overheadComponentMicros = &syncFloat64Histogram{
		name:       "bifrost_overhead_component_microseconds",
		desc:       "Bifrost overhead latency broken down by internal component (overhead_component attribute), in microseconds. Off by default; enable with overhead_breakdown_enabled. Requires tracing to be active",
		unit:       "us",
		meter:      m.meter,
		boundaries: overheadLatencyBuckets,
	}

	m.streamFirstTokenLatencySeconds = &syncFloat64Histogram{
		name:       "bifrost_stream_first_token_latency_seconds",
		desc:       "Latency of the first token of a stream response",
		unit:       "s",
		meter:      m.meter,
		boundaries: firstTokenLatencyBuckets,
	}

	m.streamInterTokenLatencySeconds = &syncFloat64Histogram{
		name:       "bifrost_stream_inter_token_latency_seconds",
		desc:       "Latency of the intermediate tokens of a stream response",
		unit:       "s",
		meter:      m.meter,
		boundaries: interTokenLatencyBuckets,
	}

	m.requestRetries = &syncFloat64Histogram{
		name:       "bifrost_request_retries",
		desc:       "Number of retries used per request (observed once per request)",
		unit:       "{retry}",
		meter:      m.meter,
		boundaries: []float64{0, 1, 2, 3, 5, 10},
	}

	// Dotted name is intentional: the exact semconv metric name, not a bifrost_* metric.
	m.mcpClientOperationDuration = &syncFloat64Histogram{
		name:       "mcp.client.operation.duration",
		desc:       "Duration of an MCP request as observed by the client (Bifrost) from send until the response is received",
		unit:       "s",
		meter:      m.meter,
		boundaries: mcpOperationDurationBuckets,
	}

	// Mirrors mcp.client.operation.duration; there is no A2A semconv metric yet.
	m.a2aClientOperationDuration = &syncFloat64Histogram{
		name:       "a2a.client.operation.duration",
		desc:       "Duration of an A2A operation as observed by the gateway (Bifrost) from send until the response is received",
		unit:       "s",
		meter:      m.meter,
		boundaries: mcpOperationDurationBuckets,
	}

	// Relay calls use the LLM latency buckets, as a passthrough call's metrics do, so a long stream
	// is not folded into a 300s top bucket.
	m.relayOperationDuration = &syncFloat64Histogram{
		name:       "bifrost.relay.operation.duration",
		desc:       "Duration of a relay call to a non-LLM upstream API as observed by Bifrost, from the gateway to the end of the reply",
		unit:       "s",
		meter:      m.meter,
		boundaries: upstreamLatencyBuckets,
	}
	// The part of a relay call spent blocked on the upstream socket (the upstream half of the
	// overhead split), so a slow API is told apart from Bifrost's own time.
	m.relayUpstreamDuration = &syncFloat64Histogram{
		name:       "bifrost.relay.upstream_socket.duration",
		desc:       "Time a relay call spent blocked on its upstream API's socket",
		unit:       "s",
		meter:      m.meter,
		boundaries: upstreamLatencyBuckets,
	}
	// Bifrost's own time on a relay call, as bifrost_overhead_latency_microseconds measures it for
	// LLM calls.
	m.relayOverheadLatency = &syncFloat64Histogram{
		name:       "bifrost.relay.overhead_latency",
		desc:       "Latency Bifrost added to a relay call, in microseconds: total call time minus time blocked on the upstream",
		unit:       "us",
		meter:      m.meter,
		boundaries: overheadLatencyBuckets,
	}
	m.relayCostTotal = &syncFloat64Counter{
		name:  "bifrost.relay.cost",
		desc:  "USD charged for relay calls",
		unit:  "{USD}",
		meter: m.meter,
	}

	// HTTP metrics
	m.httpRequestsTotal = &syncInt64Counter{
		name:  "http_requests_total",
		desc:  "Total number of HTTP requests",
		unit:  "{request}",
		meter: m.meter,
	}

	m.httpRequestDuration = &syncFloat64Histogram{
		name:       "http_request_duration_seconds",
		desc:       "Duration of HTTP requests",
		unit:       "s",
		meter:      m.meter,
		boundaries: upstreamLatencyBuckets,
	}

	m.httpRequestSizeBytes = &syncFloat64Histogram{
		name:       "http_request_size_bytes",
		desc:       "Size of HTTP requests",
		unit:       "By",
		meter:      m.meter,
		boundaries: httpBodySizeBuckets,
	}

	m.httpResponseSizeBytes = &syncFloat64Histogram{
		name:       "http_response_size_bytes",
		desc:       "Size of HTTP responses",
		unit:       "By",
		meter:      m.meter,
		boundaries: httpBodySizeBuckets,
	}
}

// Shutdown gracefully shuts down the metrics exporter
func (m *MetricsExporter) Shutdown(ctx context.Context) error {
	if m.provider != nil {
		return m.provider.Shutdown(ctx)
	}
	return nil
}

// RecordUpstreamRequest records an upstream request metric
func (m *MetricsExporter) RecordUpstreamRequest(ctx context.Context, attrs ...attribute.KeyValue) {
	m.upstreamRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// RecordSuccessRequest records a successful request metric
func (m *MetricsExporter) RecordSuccessRequest(ctx context.Context, attrs ...attribute.KeyValue) {
	m.successRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// RecordErrorRequest records an error request metric
func (m *MetricsExporter) RecordErrorRequest(ctx context.Context, attrs ...attribute.KeyValue) {
	m.errorRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// RecordInputTokens records input tokens metric
func (m *MetricsExporter) RecordInputTokens(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.inputTokensTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordOutputTokens records output tokens metric
func (m *MetricsExporter) RecordOutputTokens(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.outputTokensTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordCacheHit records a cache hit metric
func (m *MetricsExporter) RecordCacheHit(ctx context.Context, attrs ...attribute.KeyValue) {
	m.cacheHitsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// RecordCacheReadInputTokens records provider-side prompt-cache read (cached) input tokens.
func (m *MetricsExporter) RecordCacheReadInputTokens(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.cacheReadInputTokensTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordCacheWriteInputTokens records provider-side prompt-cache creation (write) input tokens.
func (m *MetricsExporter) RecordCacheWriteInputTokens(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.cacheWriteInputTokensTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordCacheWriteInputTokens5m records the 5-minute-TTL subset of cache-write input tokens.
func (m *MetricsExporter) RecordCacheWriteInputTokens5m(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.cacheWriteInputTokens5mTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordCacheWriteInputTokens1h records the 1-hour-TTL subset of cache-write input tokens.
func (m *MetricsExporter) RecordCacheWriteInputTokens1h(ctx context.Context, count int64, attrs ...attribute.KeyValue) {
	m.cacheWriteInputTokens1hTotal.Add(ctx, count, metric.WithAttributes(attrs...))
}

// RecordCost records cost metric
func (m *MetricsExporter) RecordCost(ctx context.Context, cost float64, attrs ...attribute.KeyValue) {
	m.costTotal.Add(ctx, cost, metric.WithAttributes(attrs...))
}

// RecordUpstreamLatency records upstream latency metric
func (m *MetricsExporter) RecordUpstreamLatency(ctx context.Context, latencySeconds float64, attrs ...attribute.KeyValue) {
	m.upstreamLatencySeconds.Record(ctx, latencySeconds, metric.WithAttributes(attrs...))
}

// RecordOverheadLatency records the latency Bifrost itself added to a request, in
// microseconds. Recorded once per trace (off the root span), not once per attempt:
// the underlying accumulator already spans every retry and fallback.
func (m *MetricsExporter) RecordOverheadLatency(ctx context.Context, overheadMicros float64, attrs ...attribute.KeyValue) {
	m.overheadLatencyMicros.Record(ctx, overheadMicros, metric.WithAttributes(attrs...))
}

// RecordOverheadComponent records one component's share of overhead (µs). Caller passes
// overhead_component plus the same base attrs as RecordOverheadLatency.
func (m *MetricsExporter) RecordOverheadComponent(ctx context.Context, overheadMicros float64, attrs ...attribute.KeyValue) {
	m.overheadComponentMicros.Record(ctx, overheadMicros, metric.WithAttributes(attrs...))
}

// RecordStreamFirstTokenLatency records first token latency metric
func (m *MetricsExporter) RecordStreamFirstTokenLatency(ctx context.Context, latencySeconds float64, attrs ...attribute.KeyValue) {
	m.streamFirstTokenLatencySeconds.Record(ctx, latencySeconds, metric.WithAttributes(attrs...))
}

// RecordStreamInterTokenLatency records inter-token latency metric
func (m *MetricsExporter) RecordStreamInterTokenLatency(ctx context.Context, latencySeconds float64, attrs ...attribute.KeyValue) {
	m.streamInterTokenLatencySeconds.Record(ctx, latencySeconds, metric.WithAttributes(attrs...))
}

// RecordRequestRetries records the number of retries used for a single request.
// Recorded once per request (off the final span), not once per attempt.
func (m *MetricsExporter) RecordRequestRetries(ctx context.Context, retries float64, attrs ...attribute.KeyValue) {
	m.requestRetries.Record(ctx, retries, metric.WithAttributes(attrs...))
}

// RecordMCPOperationDuration records the mcp.client.operation.duration metric for one op.
func (m *MetricsExporter) RecordMCPOperationDuration(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	m.mcpClientOperationDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordA2AOperationDuration records the duration of one A2A (Agent Gateway) operation
func (m *MetricsExporter) RecordA2AOperationDuration(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	m.a2aClientOperationDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordRelayOperationDuration records the duration of one relay call.
func (m *MetricsExporter) RecordRelayOperationDuration(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	m.relayOperationDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordRelayUpstreamDuration records the upstream time of one relay call.
func (m *MetricsExporter) RecordRelayUpstreamDuration(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	m.relayUpstreamDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordRelayOverheadLatency records Bifrost's own time on one relay call, in microseconds.
func (m *MetricsExporter) RecordRelayOverheadLatency(ctx context.Context, micros float64, attrs ...attribute.KeyValue) {
	m.relayOverheadLatency.Record(ctx, micros, metric.WithAttributes(attrs...))
}

// RecordRelayCost adds the USD charged for one relay call.
func (m *MetricsExporter) RecordRelayCost(ctx context.Context, cost float64, attrs ...attribute.KeyValue) {
	m.relayCostTotal.Add(ctx, cost, metric.WithAttributes(attrs...))
}

// RecordHTTPRequest records an HTTP request metric
func (m *MetricsExporter) RecordHTTPRequest(ctx context.Context, attrs ...attribute.KeyValue) {
	m.httpRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// RecordHTTPRequestDuration records HTTP request duration metric
func (m *MetricsExporter) RecordHTTPRequestDuration(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	m.httpRequestDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordHTTPRequestSize records HTTP request size metric
func (m *MetricsExporter) RecordHTTPRequestSize(ctx context.Context, sizeBytes float64, attrs ...attribute.KeyValue) {
	m.httpRequestSizeBytes.Record(ctx, sizeBytes, metric.WithAttributes(attrs...))
}

// RecordHTTPResponseSize records HTTP response size metric
func (m *MetricsExporter) RecordHTTPResponseSize(ctx context.Context, sizeBytes float64, attrs ...attribute.KeyValue) {
	m.httpResponseSizeBytes.Record(ctx, sizeBytes, metric.WithAttributes(attrs...))
}

// BuildBifrostAttributes builds common Bifrost metric attributes.
// Retry depth is intentionally NOT included here; it is reported via the dedicated
// bifrost_request_retries histogram (recorded once per request) rather than as a label
// on every per-attempt counter.
// serviceInstanceID is this replica's id (hostname, timestamped fallback). Emitted as the
// service.instance.id resource attribute and, under the distinct name
// bifrost_instance_id, as a datapoint label, so per-replica breakdown works whether or
// not the collector forwards resource attributes. The names differ deliberately: a
// collector with resource_to_telemetry_conversion renders the resource attribute as
// service_instance_id, and a datapoint label of that name would duplicate it and make
// the Prometheus exporter drop the metric.
var serviceInstanceID = resolveServiceInstanceID()

func resolveServiceInstanceID() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return fmt.Sprintf("bifrost-%d", time.Now().UnixNano())
}

// BifrostMetricLabels holds the metric-safe dimensions of schemas.EnrichmentDims.
// Team/customer/business-unit values are canonical comma-joined sets under the
// singular label names, for dashboard compatibility.
type BifrostMetricLabels struct {
	Provider            string
	Model               string
	Method              string
	Alias               string
	App                 string
	RoutingEngineUsed   string
	VirtualKeyID        string
	VirtualKeyName      string
	SelectedKeyID       string
	SelectedKeyName     string
	ModelRouterID       string
	ModelRouterName     string
	ComplexityTier      string
	ComplexityMechanism string
	TeamIDs             string
	TeamNames           string
	CustomerIDs         string
	CustomerNames       string
	BusinessUnitIDs     string
	BusinessUnitNames   string
	ProjectID           string
	ProjectName         string
	FallbackIndex       int
	// Entities are the request's records by type, each emitted as an entity.<type> and
	// entity.<type>.id pair of canonical comma-joined sets.
	Entities []schemas.EntityAttrSet
}

// BuildBifrostAttributes returns the labels in registry order, plus the replica id and one
// entity.<type> pair per type the request has records of.
func BuildBifrostAttributes(l BifrostMetricLabels) []attribute.KeyValue {
	return append([]attribute.KeyValue{
		attribute.String("provider", l.Provider),
		attribute.String("model", l.Model),
		attribute.String("method", l.Method),
		attribute.String("alias", l.Alias),
		attribute.String("app", l.App),
		attribute.String("routing_engine_used", l.RoutingEngineUsed),
		attribute.String("virtual_key_id", l.VirtualKeyID),
		attribute.String("virtual_key_name", l.VirtualKeyName),
		attribute.String("selected_key_id", l.SelectedKeyID),
		attribute.String("selected_key_name", l.SelectedKeyName),
		attribute.String("model_router_id", l.ModelRouterID),
		attribute.String("model_router_name", l.ModelRouterName),
		attribute.String("complexity_tier", l.ComplexityTier),
		attribute.String("complexity_mechanism", l.ComplexityMechanism),
		attribute.String("team_id", l.TeamIDs),
		attribute.String("team_name", l.TeamNames),
		attribute.String("customer_id", l.CustomerIDs),
		attribute.String("customer_name", l.CustomerNames),
		attribute.String("business_unit_id", l.BusinessUnitIDs),
		attribute.String("business_unit_name", l.BusinessUnitNames),
		attribute.String("project_id", l.ProjectID),
		attribute.String("project_name", l.ProjectName),
		attribute.Int("fallback_index", l.FallbackIndex),
		attribute.String("bifrost_instance_id", serviceInstanceID),
	}, entityMetricAttrs(l.Entities)...)
}

// entityMetricAttrs is one entity.<type> (record names) and entity.<type>.id (record ids) pair per
// type, each a canonical comma-joined set like the team_name and team_id labels. Types are bounded
// by the deployment's type list, so the label set stays bounded too.
func entityMetricAttrs(sets []schemas.EntityAttrSet) []attribute.KeyValue {
	if len(sets) == 0 {
		return nil
	}
	out := make([]attribute.KeyValue, 0, 2*len(sets))
	for _, set := range sets {
		ids, names := schemas.CanonicalEntitySet(set.IDs, set.Names)
		out = append(out,
			attribute.String(schemas.EntityAttrKey(set.Type), names),
			attribute.String(schemas.EntityIDAttrKey(set.Type), ids),
		)
	}
	return out
}

// reservedMetricLabels holds every label name Bifrost emits on some metric; a custom
// label of the same name would shadow it.
var reservedMetricLabels = func() []string {
	reserved := []string{
		"status_code", "error_type", "cache_type", "overhead_component",
		// Resource attributes as a collector's resource_to_telemetry_conversion renders them.
		"service_name", "service_instance_id",
		schemas.AttrErrorTypeSpec, schemas.AttrNetworkTransport, schemas.AttrToolName,
		schemas.AttrMCPMethodName,
		schemas.AttrBifrostA2AOperationName, schemas.AttrA2AMethodName, schemas.AttrBifrostA2AUpstreamTransport,
		schemas.AttrBifrostRelayName, schemas.AttrBifrostRelayRoutePath,
		schemas.AttrHTTPRequestMethod, schemas.AttrHTTPResponseStatusCode,
	}
	for _, kv := range BuildBifrostAttributes(BifrostMetricLabels{}) {
		reserved = append(reserved, string(kv.Key))
	}
	for _, kv := range BuildHTTPAttributes("", "", "") {
		reserved = append(reserved, string(kv.Key))
	}
	return reserved
}()

// overflowWarnEvery is how many overflowing exports pass between repeated warnings.
const overflowWarnEvery = 240

// overflowWarner wraps a metrics exporter and logs when the SDK has reached its limit on label
// sets for a metric, after which it merges every new label set into one series with no labels.
type overflowWarner struct {
	sdkmetric.Exporter
	serviceName string
	overflowing atomic.Int64 // exports that carried an overflow series
}

func (w *overflowWarner) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if names := overflowedMetrics(rm); len(names) > 0 && w.overflowing.Add(1)%overflowWarnEvery == 1 {
		logger.Warn("otel metrics for service %s: %d metrics reached the SDK limit on label sets (%s); further label sets are merged into one series with no labels. Turning off virtual_key_labels_enabled or user_labels_enabled on the profile reduces the label sets",
			w.serviceName, len(names), strings.Join(names, ", "))
	}
	return w.Exporter.Export(ctx, rm)
}

// overflowedMetrics names the metrics in rm that carry the SDK's overflow series.
func overflowedMetrics(rm *metricdata.ResourceMetrics) []string {
	const overflowKey = "otel.metric.overflow"
	var names []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			overflowed := false
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				overflowed = slices.ContainsFunc(data.DataPoints, func(dp metricdata.DataPoint[int64]) bool { return dp.Attributes.HasValue(overflowKey) })
			case metricdata.Sum[float64]:
				overflowed = slices.ContainsFunc(data.DataPoints, func(dp metricdata.DataPoint[float64]) bool { return dp.Attributes.HasValue(overflowKey) })
			case metricdata.Histogram[float64]:
				overflowed = slices.ContainsFunc(data.DataPoints, func(dp metricdata.HistogramDataPoint[float64]) bool { return dp.Attributes.HasValue(overflowKey) })
			}
			if overflowed {
				names = append(names, m.Name)
			}
		}
	}
	return names
}

// labels returns attrs as this exporter records them: without the virtual key labels unless the
// profile enabled them. It reuses attrs, so the caller must own it.
func (m *MetricsExporter) labels(attrs []attribute.KeyValue) []attribute.KeyValue {
	if m.virtualKeyLabels {
		return attrs
	}
	return slices.DeleteFunc(attrs, func(kv attribute.KeyValue) bool {
		return kv.Key == "virtual_key_id" || kv.Key == "virtual_key_name"
	})
}

// userLabelNames are the labels user_labels_enabled adds to the LLM metrics.
var userLabelNames = []string{"user_id", "user_name"}

// userAttrs appends the user labels to attrs when the profile enabled them.
func (m *MetricsExporter) userAttrs(attrs []attribute.KeyValue, userID, userName string) []attribute.KeyValue {
	if !m.userLabels {
		return attrs
	}
	return append(attrs, attribute.String("user_id", userID), attribute.String("user_name", userName))
}

// BuildHTTPAttributes builds common HTTP metric attributes
func BuildHTTPAttributes(path, method, status string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("path", path),
		attribute.String("method", method),
		attribute.String("status", status),
	}
}
