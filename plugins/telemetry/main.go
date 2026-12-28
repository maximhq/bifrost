// Package telemetry provides Prometheus metrics collection and monitoring functionality
// for the Bifrost HTTP service. It includes middleware for HTTP request tracking
// and a plugin for tracking upstream provider metrics.
package telemetry

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	liveregistry "github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/overhead"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/valyala/fasthttp"
)

const (
	PluginName = "telemetry"
)

const (
	startTimeKey         schemas.BifrostContextKey = "bf-prom-start-time"
	activeRequestTypeKey schemas.BifrostContextKey = "bf-prom-active-req-type"
	mcpStartTimeKey      schemas.BifrostContextKey = "bf-prom-mcp-start-time"
	mcpClientNameKey     schemas.BifrostContextKey = "bf-prom-mcp-client-name"
	mcpToolNameKey       schemas.BifrostContextKey = "bf-prom-mcp-tool-name"

	// Overhead is measured across the transport hooks rather than the LLM hooks,
	// so the window matches the OTEL root span. Holds an *overheadSlot.
	overheadSlotKey schemas.BifrostContextKey = "bf-prom-overhead-slot"
)

// overheadSlot hands the LLM hooks' labels and held ActiveRequests slot to HTTPTransportPostHook.
// The transport and handler run on separate BifrostContexts, so it travels as a shared pointer.
type overheadSlot struct {
	start   time.Time
	capture atomic.Pointer[overheadCapture]
	active  atomic.Pointer[schemas.RequestType]    // request type holding an ActiveRequests slot
	owner   atomic.Pointer[schemas.BifrostContext] // root context that claimed active
}

// ownedBy reports whether root holds the slot's active field, claiming it first when claim is set.
func (s *overheadSlot) ownedBy(root *schemas.BifrostContext, claim bool) bool {
	if claim && s.owner.CompareAndSwap(nil, root) {
		return true
	}
	return s.owner.Load() == root
}

type overheadCapture struct {
	labels []string
	root   *schemas.BifrostContext // request root; outlives the hook's pooled scoped context
}

// PushGatewayConfig holds the configuration for pushing metrics to a Prometheus Push Gateway.
// This enables accurate metrics aggregation in multi-node cluster deployments where
// traditional /metrics scraping may miss nodes behind load balancers.
type PushGatewayConfig struct {
	// Enabled controls whether pushing metrics to the Push Gateway is active
	Enabled bool `json:"enabled"`
	// PushGatewayURL is the URL of the Prometheus Push Gateway (e.g., http://pushgateway:9091). Supports env.VAR_NAME.
	PushGatewayURL *schemas.SecretVar `json:"push_gateway_url"`
	// JobName is the job label for pushed metrics (default: "bifrost")
	JobName string `json:"job_name"`
	// InstanceID is the instance label for grouping metrics. If empty, hostname is used.
	InstanceID string `json:"instance_id"`
	// PushInterval is how often to push metrics in seconds (default: 15)
	PushInterval int `json:"push_interval"`
	// BasicAuth credentials for the Push Gateway
	BasicAuth *BasicAuthConfig `json:"basic_auth"`
}

// BasicAuthConfig holds basic authentication credentials for the Push Gateway
type BasicAuthConfig struct {
	Username *schemas.SecretVar `json:"username"`
	Password *schemas.SecretVar `json:"password"`
}

// MarshalForStorage serializes Config to JSON with *SecretVar fields as plain strings
// ("env.VAR_NAME" or the literal value) for database/config-file persistence.
// For HTTP API responses use json.Marshal directly so clients receive full SecretVar objects.
func (c *Config) MarshalForStorage() ([]byte, error) {
	type basicAuthStorage struct {
		Username string `json:"username,omitempty"`
		Password string `json:"password,omitempty"`
	}
	type pushGatewayStorage struct {
		Enabled        bool              `json:"enabled"`
		PushGatewayURL string            `json:"push_gateway_url,omitempty"`
		JobName        string            `json:"job_name,omitempty"`
		InstanceID     string            `json:"instance_id,omitempty"`
		PushInterval   int               `json:"push_interval,omitempty"`
		BasicAuth      *basicAuthStorage `json:"basic_auth,omitempty"`
	}
	type configStorage struct {
		CustomLabels             []string            `json:"custom_labels,omitempty"`
		MetricsEnabled           *bool               `json:"metrics_enabled,omitempty"`
		OverheadBreakdownEnabled *bool               `json:"overhead_breakdown_enabled,omitempty"`
		UserLabelsEnabled        *bool               `json:"user_labels_enabled,omitempty"`
		VirtualKeyLabelsEnabled  *bool               `json:"virtual_key_labels_enabled,omitempty"`
		PushGateway              *pushGatewayStorage `json:"push_gateway,omitempty"`
	}
	storage := configStorage{
		CustomLabels:             c.CustomLabels,
		MetricsEnabled:           c.MetricsEnabled,
		OverheadBreakdownEnabled: c.OverheadBreakdownEnabled,
		UserLabelsEnabled:        c.UserLabelsEnabled,
		VirtualKeyLabelsEnabled:  c.VirtualKeyLabelsEnabled,
	}
	if c.PushGateway != nil {
		pgw := &pushGatewayStorage{
			Enabled:        c.PushGateway.Enabled,
			PushGatewayURL: schemas.SecretVarAsString(c.PushGateway.PushGatewayURL),
			JobName:        c.PushGateway.JobName,
			InstanceID:     c.PushGateway.InstanceID,
			PushInterval:   c.PushGateway.PushInterval,
		}
		if c.PushGateway.BasicAuth != nil {
			pgw.BasicAuth = &basicAuthStorage{
				Username: schemas.SecretVarAsString(c.PushGateway.BasicAuth.Username),
				Password: schemas.SecretVarAsString(c.PushGateway.BasicAuth.Password),
			}
		}
		storage.PushGateway = pgw
	}
	return sonic.Marshal(storage)
}

// Redacted returns a copy of the config with sensitive SecretVar fields redacted for API responses.
// PushGatewayURL is not a secret and is returned unchanged so the UI can display and re-submit
// it without failing URL validation. For env var references on that field, only the resolved
// value is hidden; the env_var name is preserved. Basic auth credentials are masked.
func (c *Config) Redacted() *Config {
	if c == nil {
		return nil
	}
	redacted := *c
	if c.PushGateway != nil {
		pg := *c.PushGateway
		pg.PushGatewayURL = hideResolvedEnvValue(c.PushGateway.PushGatewayURL)
		if c.PushGateway.BasicAuth != nil {
			ba := *c.PushGateway.BasicAuth
			ba.Username = c.PushGateway.BasicAuth.Username.Redacted()
			ba.Password = c.PushGateway.BasicAuth.Password.FullyRedacted()
			pg.BasicAuth = &ba
		}
		redacted.PushGateway = &pg
	}
	return &redacted
}

// hideResolvedEnvValue returns v unchanged for literal values (URLs are not secrets).
// For env var references it zeroes out the resolved Val so the actual env content is
// not leaked in API responses, while keeping the env_var name for round-trip edits.
func hideResolvedEnvValue(v *schemas.SecretVar) *schemas.SecretVar {
	if v == nil || !v.IsFromSecret() {
		return v
	}
	return v.Redacted()
}

// PrometheusPlugin implements the schemas.LLMPlugin interface for Prometheus metrics.
// It tracks metrics for upstream provider requests, including:
//   - Total number of requests
//   - Request latency
//   - Error counts
type PrometheusPlugin struct {
	pricingManager *modelcatalog.ModelCatalog
	registry       *prometheus.Registry // Bifrost metrics only — used for push gateway
	systemRegistry *prometheus.Registry // Go/process collectors — /metrics scraping only

	logger                schemas.Logger
	virtualKeys           *livestore.Collection[liveregistry.VirtualKey]
	virtualKeyDeletions   atomic.Uint64 // bumped by the subscriber before it queues a key's series for deletion
	virtualKeyUnsubscribe func()
	virtualKeyLabels      virtualKeyIndexes // from the final label lists; set with virtualKeys

	// Removed keys whose series the background worker has yet to delete.
	virtualKeyDeleteMu      sync.Mutex
	virtualKeyDeletePending []string           // may repeat an id; duplicates collapse when the batch is deleted
	virtualKeyDeleteWake    chan struct{}      // capacity 1; a send means pending may be non-empty
	virtualKeyDeleteFlush   chan chan struct{} // tests: the worker drains, then closes the reply
	virtualKeyDeleteStop    chan struct{}
	virtualKeyDeleteWG      sync.WaitGroup
	virtualKeyGroups        []*metricGroup // distinct groups with virtual key labels
	virtualKeyPlain         []interface{ DeletePartialMatch(prometheus.Labels) int }
	virtualKeyDeleteClosed  bool // guarded by virtualKeyDeleteMu; set by Cleanup's last drain, after which a delete runs inline

	// Shutdown barrier. Subscriber callbacks, detached observations and, with a virtual key store,
	// the synchronous writers register as in-flight work while Cleanup has not started; Cleanup
	// closes closing, waits for what registered, and only then stops the delete worker. closing
	// exists whether or not there is a virtual key store, so detached observations are refused after
	// Cleanup either way; synchronous ones only with a store. See Cleanup.
	closingMu sync.Mutex
	closing   chan struct{} // closed by Cleanup
	inflight  sync.WaitGroup

	// Built-in collectors registered by this plugin
	GoCollector      prometheus.Collector
	ProcessCollector prometheus.Collector

	// Metrics are defined using promauto for automatic registration
	HTTPRequestsTotal              *prometheus.CounterVec
	HTTPRequestDuration            *prometheus.HistogramVec
	HTTPRequestSizeBytes           *prometheus.HistogramVec
	HTTPResponseSizeBytes          *prometheus.HistogramVec
	UpstreamRequestsTotal          *groupCounter
	UpstreamLatencySeconds         *groupHistogram
	QueueWaitSeconds               *groupHistogram
	OverheadLatencyMicros          *groupHistogram
	OverheadComponentMicros        *groupHistogram
	SuccessRequestsTotal           *groupCounter
	ErrorRequestsTotal             *groupCounter
	InputTokensTotal               *groupCounter
	OutputTokensTotal              *groupCounter
	CacheHitsTotal                 *groupCounter
	CacheReadInputTokensTotal      *groupCounter
	CacheWriteInputTokensTotal     *groupCounter
	CacheWriteInputTokens5mTotal   *groupCounter
	CacheWriteInputTokens1hTotal   *groupCounter
	CostTotal                      *groupCounter
	RoutingEmbeddingRequestsTotal  *prometheus.CounterVec
	RoutingEmbeddingCostTotal      *prometheus.CounterVec
	RoutingLLMRequestsTotal        *prometheus.CounterVec
	RoutingLLMCostTotal            *prometheus.CounterVec
	StreamInterTokenLatencySeconds *groupHistogram
	StreamFirstTokenLatencySeconds *groupHistogram
	RequestRetries                 *groupHistogram
	KeyRotationEventsTotal         *prometheus.CounterVec
	ActiveRequests                 *prometheus.GaugeVec
	ProviderKeyUp                  *prometheus.GaugeVec
	MCPToolDuration                *groupHistogram
	A2AOperationDuration           *groupHistogram
	RelayOperationDuration         *groupHistogram
	RelayUpstreamDuration          *groupHistogram
	RelayOverheadLatency           *groupHistogram
	RelayCostTotal                 *groupCounter
	a2aLabels                      []string // labels on the A2A metric
	relayLabels                    []string // labels on the relay metrics, before the custom ones
	relayCustomLabels              []string // custom labels on the relay metrics, after the relay labels
	customLabels                   []string

	defaultHTTPLabels    []string
	defaultBifrostLabels []string
	defaultMCPLabels     []string
	bifrostLabelNames    []string // default then custom labels, read by every request
	mcpLabelNames        []string // MCP then custom labels, read by every tool call

	// Push gateway fields
	pushConfig *PushGatewayConfig
	pushTarget *pushTarget
	pushCtx    context.Context
	pushCancel context.CancelFunc
	pushWg     sync.WaitGroup
	pushMu     sync.RWMutex
	pushActive bool

	// MetricsEnabled gates the /metrics scrape endpoint.
	metricsEnabled atomic.Bool

	// gates bifrost_overhead_component_microseconds. Off by default.
	overheadBreakdownEnabled atomic.Bool
	userLabelsEnabled        atomic.Bool
	// PostLLMHook-resolved labels handed to Inject, keyed by trace ID (values are
	// *pendingOverheadEntry). Inject drains them; sweepPendingOverheadLabels bounds it.
	pendingOverheadLabels sync.Map
	overheadSweepTicker   *time.Ticker
	overheadSweepStop     chan struct{}
	overheadSweepWG       sync.WaitGroup
	cleanupOnce           sync.Once // The plugin is registered under multiple types.

	scrapeFamilies []scrapeFamily // the plugin's metrics by name; nil when Config.Registry was supplied
}

type pendingOverheadEntry struct {
	labels    []string
	createdAt time.Time // for the sweeper's staleness check
}

type Config struct {
	CustomLabels []string `json:"custom_labels"`
	Registry     *prometheus.Registry
	PushGateway  *PushGatewayConfig `json:"push_gateway"`
	// VirtualKeys is runtime-only and makes collected metrics follow key deletion.
	VirtualKeys *livestore.Collection[liveregistry.VirtualKey] `json:"-"`
	// MetricsEnabled controls whether the /metrics scrape endpoint is served.
	MetricsEnabled *bool `json:"metrics_enabled,omitempty"`
	// Exports bifrost_overhead_component_microseconds. Off by default. Needs tracing on
	// (the breakdown comes from completed trace spans).
	OverheadBreakdownEnabled *bool `json:"overhead_breakdown_enabled,omitempty"`
	// Adds user_id and user_name labels. Off by default: unbounded values
	// multiply series, and Prometheus cannot drop a label afterwards.
	UserLabelsEnabled *bool `json:"user_labels_enabled,omitempty"`
	// Adds virtual_key_id and virtual_key_name labels. Off by default: series
	// then grow with the number of virtual keys.
	VirtualKeyLabelsEnabled *bool `json:"virtual_key_labels_enabled,omitempty"`
}

// Keep in sync with plugins/otel/metrics.go's identical arrays so the Prometheus
// and OTel exporters report the same quantile estimates for the same metric.
var (
	// upstreamLatencyBuckets: end-to-end / upstream LLM call latency. Top end (900s)
	// covers reasoning-model and long-context outliers; without these buckets p99
	// collapses to the highest finite bucket boundary.
	upstreamLatencyBuckets = []float64{
		.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5,
		10, 15, 30, 45, 60, 90, 120, 180, 300, 600, 900,
	}

	// queueWaitBuckets: time a request waits for a provider worker. Healthy is
	// microseconds to a few milliseconds, saturation is seconds, and the top end is
	// the default 300s request timeout, so the fine low buckets that upstreamLatencyBuckets
	// lacks are what separate "idle" from "starting to queue".
	queueWaitBuckets = []float64{
		.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1,
		.25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300,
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
	// over prometheus.DefBuckets so historical le-label queries remain valid.
	firstTokenLatencyBuckets = []float64{
		.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5,
		10, 20, 30, 60, 120, 300,
	}

	// interTokenLatencyBuckets: inter-token latency. Typically single-digit ms to ~1s.
	// Adds .001 below DefBuckets for fast models (Haiku) and keeps 10 at the top so
	// the array is purely additive over the previous DefBuckets fallback.
	interTokenLatencyBuckets = []float64{
		.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10,
	}
)

// Compile-time checks that PrometheusPlugin implements the hook interfaces it
// registers metrics for (MCP hooks are auto-discovered by rebuildInterfaceCaches).
var (
	_ schemas.LLMPlugin = (*PrometheusPlugin)(nil)
	_ schemas.MCPPlugin = (*PrometheusPlugin)(nil)
)

// Init creates a new PrometheusPlugin with initialized metrics.
// userLabelNames are the unbounded dimensions, added when user_labels_enabled is
// set. Derived, so promoting a dimension to that tier needs no edit here.
var userLabelNames = func() []string {
	safe := map[string]bool{}
	for _, n := range schemas.MetricSafeEnrichmentDimNames() {
		safe[n] = true
	}
	var out []string
	for _, n := range schemas.HighCardinalityMetricEnrichmentDimNames() {
		if !safe[n] {
			out = append(out, n)
		}
	}
	return out
}()

// defaultBifrostLabelNames is derived from schemas.EnrichmentDims, not hand-listed
// — the registry used to be advisory and each connector kept its own copy, which
// is how Splunk fell 2 dimensions behind. Bounded dimensions only; the unbounded
// ones are opt-in via user_labels_enabled.
var defaultBifrostLabelNames = schemas.MetricSafeEnrichmentDimNames()

// perKeyLabelNames are the labels whose values are close to unique per label set, which a
// metric group stores apart from the values many label sets share.
var perKeyLabelNames = append(append([]string(nil), virtualKeyLabelNames...), userLabelNames...)

// virtualKeyLabelNames are the labels added when virtual_key_labels_enabled is set.
var virtualKeyLabelNames = []string{"virtual_key_id", "virtual_key_name"}

// defaultMCPLabelNames is the label set for bifrost_mcp_* metrics: the MCP semconv
// dimensions available in the hook plus the governance identity. No network_transport
// (core stamps it on the span, not context) and no provider/model.
// perMetricLabelNames are the labels that individual bifrost_* metrics add on top of
// the default set. A custom label repeating one of these makes Prometheus reject the
// descriptor, so Init drops them like any other reserved name.
var perMetricLabelNames = []string{"is_success", "status_code", "error_type", "cache_type"}

var defaultMCPLabelNames = []string{
	"mcp_client",
	"mcp_tool_name",
	"mcp_method",
	"error_type",
	"virtual_key_id",
	"virtual_key_name",
	"team_id",
	"team_name",
	"customer_id",
	"customer_name",
	"business_unit_id",
	"business_unit_name",
	"project_id",
	"project_name",
}

type virtualKeyLabelIndexes struct {
	id, name int
}

func findVirtualKeyLabelIndexes(names []string) virtualKeyLabelIndexes {
	return virtualKeyLabelIndexes{
		id:   slices.Index(names, "virtual_key_id"),
		name: slices.Index(names, "virtual_key_name"),
	}
}

// virtualKeyIndexes are the positions of the virtual key labels in each metric family's final
// label list. They are set only when virtual_key_labels_enabled is on; with it off the plugin has no
// virtual key store, and the guard returns before it reads them.
type virtualKeyIndexes struct {
	bifrost, mcp, a2a, relay virtualKeyLabelIndexes
}

// mcpOperationDurationBuckets: the OTel MCP semconv boundaries, matching plugins/otel
// so both exporters report the same quantiles for the same operation.
var mcpOperationDurationBuckets = []float64{0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30, 60, 120, 300}

// Values of the phase label on bifrost_routing_embedding_* counters: "request"
// is a per-request classification embed (recorded through the routing metadata response
// stamp), "warmup" is a boot/config-change exemplar embed (recorded via
// ObserveWarmupRoutingEmbedding — no request or response exists for those).
const (
	routingEmbeddingPhaseRequest = "request"
	routingEmbeddingPhaseWarmup  = "warmup"
)

func Init(config *Config, pricingManager *modelcatalog.ModelCatalog, logger schemas.Logger) (promPlugin *PrometheusPlugin, err error) {
	defer func() {
		if r := recover(); r != nil {
			promPlugin, err = nil, fmt.Errorf("metric registration failed: %v", r)
		}
	}()

	if config == nil {
		return nil, fmt.Errorf("config is required")
	}

	if pricingManager == nil {
		logger.Warn("telemetry plugin requires model catalog to calculate cost, all cost calculations will be skipped.")
	}

	registry := config.Registry
	// If config has no registry, create a new one
	if registry == nil {
		registry = prometheus.NewRegistry()
	}

	// GoCollector and ProcessCollector go into a separate registry so they are served
	// on /metrics but never pushed to the push gateway (the gateway itself registers
	// the same metric names and conflicts/spams warnings when they collide).
	systemRegistry := prometheus.NewRegistry()
	goCollector := collectors.NewGoCollector()
	if err := systemRegistry.Register(goCollector); err != nil {
		return nil, fmt.Errorf("failed to register Go collector: %v", err)
	}

	processCollector := collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})
	if err := systemRegistry.Register(processCollector); err != nil {
		return nil, fmt.Errorf("failed to register process collector: %v", err)
	}

	defaultHTTPLabels := []string{"path", "method", "status"}
	defaultBifrostLabels := append([]string(nil), defaultBifrostLabelNames...)
	mcpLabelNames, a2aLabels, relayLabelNames := defaultMCPLabelNames, a2aMetricLabelNames, relayMetricLabelNames
	virtualKeyLabelsEnabled := config.VirtualKeyLabelsEnabled != nil && *config.VirtualKeyLabelsEnabled
	if virtualKeyLabelsEnabled {
		logger.Warn("telemetry plugin: virtual_key_labels_enabled multiplies metric series by virtual key count; monitor Prometheus memory")
	} else {
		defaultBifrostLabels = withoutLabels(defaultBifrostLabels, virtualKeyLabelNames)
		mcpLabelNames = withoutLabels(mcpLabelNames, virtualKeyLabelNames)
		a2aLabels = withoutLabels(a2aLabels, virtualKeyLabelNames)
		relayLabelNames = withoutLabels(relayLabelNames, virtualKeyLabelNames)
	}
	userLabelsEnabled := config.UserLabelsEnabled != nil && *config.UserLabelsEnabled
	if userLabelsEnabled {
		defaultBifrostLabels = append(defaultBifrostLabels, userLabelNames...)
		logger.Warn("telemetry plugin: user_labels_enabled multiplies metric series by end-user count; monitor Prometheus memory")
	}

	filteredCustomLabels, ignoredCustomLabels := schemas.FilterCustomLabels(config.CustomLabels, defaultBifrostLabels, virtualKeyLabelNames, defaultHTTPLabels, defaultMCPLabelNames, perMetricLabelNames)
	for _, label := range ignoredCustomLabels {
		logger.Info("custom label %s is already a default label, it will be ignored", label)
	}

	// bifrostLabels returns a freshly allocated base+extra+custom label set. Fresh
	// every call: appending to a shared base writes into its spare capacity, so two
	// metrics built from it would overwrite each other's names.
	bifrostLabels := func(extra ...string) []string {
		out := make([]string, 0, len(defaultBifrostLabels)+len(extra)+len(filteredCustomLabels))
		out = append(out, defaultBifrostLabels...)
		out = append(out, extra...)
		return append(out, filteredCustomLabels...)
	}

	factory := newMetricFactory(registry)
	// The bifrost_* metrics share one label list, so they share one record per label set.
	bifrostGroup := newMetricGroup(bifrostLabels(), len(defaultBifrostLabels), perKeyLabelNames...)

	httpRequestsTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests.",
		},
		append(defaultHTTPLabels, filteredCustomLabels...),
	)

	// httpRequestDuration tracks the duration of HTTP requests
	httpRequestDuration := factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Duration of HTTP requests.",
			Buckets: upstreamLatencyBuckets,
		},
		append(defaultHTTPLabels, filteredCustomLabels...),
	)

	// httpRequestSizeBytes tracks the size of incoming HTTP requests
	httpRequestSizeBytes := factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_size_bytes",
			Help:    "Size of HTTP requests.",
			Buckets: prometheus.ExponentialBuckets(100, 10, 8), // 100B to 1GB
		},
		append(defaultHTTPLabels, filteredCustomLabels...),
	)

	// httpResponseSizeBytes tracks the size of outgoing HTTP responses
	httpResponseSizeBytes := factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_response_size_bytes",
			Help:    "Size of HTTP responses.",
			Buckets: prometheus.ExponentialBuckets(100, 10, 8), // 100B to 1GB
		},
		append(defaultHTTPLabels, filteredCustomLabels...),
	)

	// Bifrost Upstream Metrics
	bifrostUpstreamRequestsTotal := factory.GroupCounter(bifrostGroup, "bifrost_upstream_requests_total", "Total number of requests forwarded to upstream providers by Bifrost.")

	bifrostUpstreamLatencySeconds := factory.GroupHistogram(bifrostGroup, "bifrost_upstream_latency_seconds", "Time one attempt spent in outbound HTTP calls and in reading the provider's stream, in seconds, retries included. Media URL fetches made for the request count too. Excludes provider queue wait (see bifrost_provider_queue_wait_seconds), retry backoff, key selection, plugin hooks and cost calculation. Not observed for an attempt that made no such call. WebSocket and realtime turns, which skip the provider queue, are timed from the pre-hook to the post-hook.", upstreamLatencyBuckets, "is_success")

	// Labelled without is_success: the wait ends before the provider answers, so it
	// cannot depend on the outcome.
	bifrostQueueWaitSeconds := factory.GroupHistogram(bifrostGroup, "bifrost_provider_queue_wait_seconds", "Time one attempt waited for a provider worker, in seconds: from the start of its enqueue (which blocks while the provider queue is full) until a worker took it. Not observed for an attempt that never reached a worker.", queueWaitBuckets)

	// Labelled without is_success: unlike upstream latency, overhead is dominated by
	// payload marshalling and is not expected to differ between success and failure,
	// and a failed request often has no response to marshal at all.
	bifrostOverheadLatencyMicros := factory.GroupHistogram(bifrostGroup, "bifrost_overhead_latency_microseconds", "Latency added by Bifrost itself, in microseconds: total request time minus time blocked on upstream providers.", overheadLatencyBuckets)

	// Same overhead as above, split by overhead_component (the UI's categories; see
	// framework/overhead). Same base labels + buckets, so the components sum to
	// bifrost_overhead_latency_microseconds per label set. Observed only when enabled
	// and the request is traced.
	bifrostOverheadComponentMicros := factory.GroupHistogram(bifrostGroup, "bifrost_overhead_component_microseconds", "Bifrost overhead latency broken down by internal component (overhead_component label), in microseconds. Off by default; enable with overhead_breakdown_enabled. Requires tracing to be active.", overheadLatencyBuckets, "overhead_component")

	bifrostSuccessRequestsTotal := factory.GroupCounter(bifrostGroup, "bifrost_success_requests_total", "Total number of successful requests forwarded to upstream providers by Bifrost.")

	// status_code is the status the failure resolves to, not always the wire status:
	// an error sent inside a committed stream reached the caller as a 200.
	// Cardinality is bounded: error_type is near-determined by status_code for
	// upstream failures, so it splits few series that were not already split.
	bifrostErrorRequestsTotal := factory.GroupCounter(bifrostGroup, "bifrost_error_requests_total", "Total number of failed requests, by effective status_code and normalized error_type.", "status_code", "error_type")

	bifrostInputTokensTotal := factory.GroupCounter(bifrostGroup, "bifrost_input_tokens_total", "Total number of input tokens forwarded to upstream providers by Bifrost.")

	bifrostOutputTokensTotal := factory.GroupCounter(bifrostGroup, "bifrost_output_tokens_total", "Total number of output tokens forwarded to upstream providers by Bifrost.")

	bifrostCacheHitsTotal := factory.GroupCounter(bifrostGroup, "bifrost_cache_hits_total", "Total number of cache hits forwarded to upstream providers by Bifrost, separated by cache type (direct/semantic).", "cache_type")

	// Provider-side prompt cache tokens (Anthropic/OpenAI/Gemini prompt caching). Distinct
	// from bifrost_cache_hits_total, which counts Bifrost's own semantic-cache hits.
	bifrostCacheReadInputTokensTotal := factory.GroupCounter(bifrostGroup, "bifrost_cache_read_input_tokens_total", "Total provider-side prompt-cache read (cached) input tokens. Billed at a reduced rate by the provider.")

	bifrostCacheWriteInputTokensTotal := factory.GroupCounter(bifrostGroup, "bifrost_cache_write_input_tokens_total", "Total provider-side prompt-cache creation (write) input tokens.")

	bifrostCacheWriteInputTokens5mTotal := factory.GroupCounter(bifrostGroup, "bifrost_cache_write_input_tokens_5m_total", "Provider-side prompt-cache write input tokens with a 5-minute TTL (Anthropic only). Subset of bifrost_cache_write_input_tokens_total — do not sum with it.")

	bifrostCacheWriteInputTokens1hTotal := factory.GroupCounter(bifrostGroup, "bifrost_cache_write_input_tokens_1h_total", "Provider-side prompt-cache write input tokens with a 1-hour TTL (Anthropic only). Subset of bifrost_cache_write_input_tokens_total — do not sum with it.")

	bifrostCostTotal := factory.GroupCounter(bifrostGroup, "bifrost_cost_total", "Total cost in USD for requests to upstream providers.")

	// Routing-classification overhead (semantic complexity router embeddings).
	// Standalone label set on purpose: these count Bifrost's own routing
	// overhead, keyed by the embedding provider/model — not the request's — so
	// the canonical defaultBifrostLabelNames (conformance-checked against
	// schemas.EnrichmentDims) don't apply. phase distinguishes per-request
	// classification embeds from warmup/boot exemplar embeds; summing over
	// phase gives total routing overhead.
	bifrostRoutingEmbeddingRequestsTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "bifrost_routing_embedding_requests_total",
			Help: "Total number of embedding calls made by semantic routing, labeled by the embedding provider/model and phase (request classification vs warmup).",
		},
		[]string{"provider", "model", "phase"},
	)

	bifrostRoutingEmbeddingCostTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "bifrost_routing_embedding_cost_total",
			Help: "Total cost in USD of semantic routing embeddings, labeled by the embedding provider/model and phase (request classification vs warmup). Recorded regardless of whether the cost counts toward budgets.",
		},
		[]string{"provider", "model", "phase"},
	)

	// The llm classifier's counters are separate rather than a phase or
	// mechanism label on the embedding pair above: they count chat
	// completions, not embeddings, and folding them into embedding-named
	// metrics would silently misdescribe what the provider billed. No phase
	// label either — the llm classifier has no warmup.
	bifrostRoutingLLMRequestsTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "bifrost_routing_llm_requests_total",
			Help: "Total number of chat completions made by llm complexity routing, labeled by the classifier provider/model.",
		},
		[]string{"provider", "model"},
	)

	bifrostRoutingLLMCostTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "bifrost_routing_llm_cost_total",
			Help: "Total cost in USD of llm complexity routing completions, labeled by the classifier provider/model. Recorded regardless of whether the cost counts toward budgets.",
		},
		[]string{"provider", "model"},
	)

	bifrostStreamInterTokenLatencySeconds := factory.GroupHistogram(bifrostGroup, "bifrost_stream_inter_token_latency_seconds", "Latency of the intermediate tokens of a stream response.", interTokenLatencyBuckets)

	bifrostStreamFirstTokenLatencySeconds := factory.GroupHistogram(bifrostGroup, "bifrost_stream_first_token_latency_seconds", "Latency of the first token of a stream response.", firstTokenLatencyBuckets)

	bifrostRequestRetries := factory.GroupHistogram(bifrostGroup, "bifrost_request_retries", "Number of retries used per request (observed once per request).", []float64{0, 1, 2, 3, 5, 10})

	// bifrostKeyRotationEventsTotal counts key-swap events from the attempt trail.
	// One observation is emitted only when a failed attempt triggered rotation to a different key
	// on the next retry (TriggeredRotation == true, fail_reason non-nil). Use this to track actual
	// key-rotation pressure per provider/key/failure reason.

	bifrostKeyRotationEventsTotal := factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "bifrost_key_rotation_events_total",
			Help: "Number of key rotations, broken down by provider, key, and failure reason. One increment per per-key failure (rate limit, rejected credential, exhausted quota, model access, retired model, region block) that triggered a switch to a different key on the next retry.",
		},
		[]string{"provider", "requested_model", "key_id", "key_name", "fail_reason"},
	)

	bifrostActiveRequests := factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "bifrost_active_requests",
			Help: "Number of LLM requests currently in-flight.",
		},
		[]string{"method"},
	)

	bifrostProviderKeyUp := factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "bifrost_provider_key_up",
			Help: "Health of a provider key. 1 = last attempt succeeded, 0 = last attempt failed.",
		},
		[]string{"provider", "key_id", "key_name"},
	)

	// Mirrors the OTel semconv metric mcp.client.operation.duration. _count gives
	// tool-call volume and error_type the error rate, so no separate MCP counters.
	defaultMCPLabels := append([]string(nil), mcpLabelNames...)
	mcpLabels := append(append([]string(nil), defaultMCPLabels...), filteredCustomLabels...)
	mcpGroup := newMetricGroup(mcpLabels, len(mcpLabels), perKeyLabelNames...)
	bifrostMCPToolDuration := factory.GroupHistogram(mcpGroup,
		"bifrost_mcp_client_operation_duration_seconds",
		"Duration of an MCP tool call as observed by Bifrost (the MCP client).",
		mcpOperationDurationBuckets,
	)

	a2aGroup := newMetricGroup(a2aLabels, len(a2aLabels), perKeyLabelNames...)
	a2aDuration := factory.GroupHistogram(a2aGroup,
		"bifrost_a2a_client_operation_duration_seconds",
		"Duration of an A2A operation as observed by Bifrost.",
		mcpOperationDurationBuckets,
	)

	// Relay calls are plain HTTP round trips; _count gives volume and error_type the error rate.
	// They carry the custom labels (x-bf-dim-* dimensions) as the LLM metrics do, except one that
	// would repeat a relay label.
	var relayCustomLabels []string
	for _, label := range filteredCustomLabels {
		if !schemas.MetricLabelIn(relayMetricLabelNames, label) {
			relayCustomLabels = append(relayCustomLabels, label)
		}
	}
	relayLabels := append(append(make([]string, 0, len(relayLabelNames)+len(relayCustomLabels)), relayLabelNames...), relayCustomLabels...)
	// The relay latency metrics use the LLM latency buckets, as a passthrough call's metrics do, so a
	// long stream (a speech or a report) is not folded into a 300s top bucket.
	relayGroup := newMetricGroup(relayLabels, len(relayLabels), perKeyLabelNames...)
	relayDuration := factory.GroupHistogram(relayGroup,
		"bifrost_relay_operation_duration_seconds",
		"Duration of a relay call to a non-LLM upstream API as observed by Bifrost, from the gateway to the end of the reply.",
		upstreamLatencyBuckets,
	)
	relayUpstreamDuration := factory.GroupHistogram(relayGroup,
		"bifrost_relay_upstream_socket_duration_seconds",
		"Time a relay call spent blocked on its upstream API's socket (the upstream half of the overhead split).",
		upstreamLatencyBuckets,
	)
	relayOverhead := factory.GroupHistogram(relayGroup,
		"bifrost_relay_overhead_latency_microseconds",
		"Latency Bifrost added to a relay call, in microseconds: total call time minus time blocked on the upstream, as bifrost_overhead_latency_microseconds measures it for LLM calls.",
		overheadLatencyBuckets,
	)
	relayCost := factory.GroupCounter(relayGroup, "bifrost_relay_cost_total", "USD charged for relay calls.")

	plugin := &PrometheusPlugin{
		logger:                         logger,
		closing:                        make(chan struct{}),
		pricingManager:                 pricingManager,
		registry:                       registry,
		systemRegistry:                 systemRegistry,
		GoCollector:                    goCollector,
		ProcessCollector:               processCollector,
		HTTPRequestsTotal:              httpRequestsTotal,
		HTTPRequestDuration:            httpRequestDuration,
		HTTPRequestSizeBytes:           httpRequestSizeBytes,
		HTTPResponseSizeBytes:          httpResponseSizeBytes,
		UpstreamRequestsTotal:          bifrostUpstreamRequestsTotal,
		UpstreamLatencySeconds:         bifrostUpstreamLatencySeconds,
		QueueWaitSeconds:               bifrostQueueWaitSeconds,
		OverheadLatencyMicros:          bifrostOverheadLatencyMicros,
		OverheadComponentMicros:        bifrostOverheadComponentMicros,
		SuccessRequestsTotal:           bifrostSuccessRequestsTotal,
		ErrorRequestsTotal:             bifrostErrorRequestsTotal,
		InputTokensTotal:               bifrostInputTokensTotal,
		OutputTokensTotal:              bifrostOutputTokensTotal,
		CacheHitsTotal:                 bifrostCacheHitsTotal,
		CacheReadInputTokensTotal:      bifrostCacheReadInputTokensTotal,
		CacheWriteInputTokensTotal:     bifrostCacheWriteInputTokensTotal,
		CacheWriteInputTokens5mTotal:   bifrostCacheWriteInputTokens5mTotal,
		CacheWriteInputTokens1hTotal:   bifrostCacheWriteInputTokens1hTotal,
		CostTotal:                      bifrostCostTotal,
		RoutingEmbeddingRequestsTotal:  bifrostRoutingEmbeddingRequestsTotal,
		RoutingEmbeddingCostTotal:      bifrostRoutingEmbeddingCostTotal,
		RoutingLLMRequestsTotal:        bifrostRoutingLLMRequestsTotal,
		RoutingLLMCostTotal:            bifrostRoutingLLMCostTotal,
		StreamInterTokenLatencySeconds: bifrostStreamInterTokenLatencySeconds,
		StreamFirstTokenLatencySeconds: bifrostStreamFirstTokenLatencySeconds,
		RequestRetries:                 bifrostRequestRetries,
		KeyRotationEventsTotal:         bifrostKeyRotationEventsTotal,
		ActiveRequests:                 bifrostActiveRequests,
		ProviderKeyUp:                  bifrostProviderKeyUp,
		MCPToolDuration:                bifrostMCPToolDuration,
		A2AOperationDuration:           a2aDuration,
		RelayOperationDuration:         relayDuration,
		RelayUpstreamDuration:          relayUpstreamDuration,
		RelayOverheadLatency:           relayOverhead,
		RelayCostTotal:                 relayCost,
		a2aLabels:                      a2aLabels,
		relayLabels:                    relayLabelNames,
		relayCustomLabels:              relayCustomLabels,
		customLabels:                   filteredCustomLabels,
		defaultHTTPLabels:              defaultHTTPLabels,
		defaultBifrostLabels:           defaultBifrostLabels,
		defaultMCPLabels:               defaultMCPLabels,
		bifrostLabelNames:              bifrostLabels(),
		mcpLabelNames:                  mcpLabels,
	}

	// Default /metrics scraping to on when the config omits the field — preserves
	// behavior for existing connectors written before metrics_enabled existed.
	metricsEnabled := true
	if config.MetricsEnabled != nil {
		metricsEnabled = *config.MetricsEnabled
	}
	plugin.metricsEnabled.Store(metricsEnabled)

	// A caller's registry may hold collectors the plugin does not know, so it is gathered whole.
	if config.Registry == nil {
		plugin.scrapeFamilies = factory.sorted()
	}

	// Opt-in: the per-component histogram multiplies overhead cardinality by component count.
	if config.OverheadBreakdownEnabled != nil {
		plugin.overheadBreakdownEnabled.Store(*config.OverheadBreakdownEnabled)
	}
	// Must match the label set built above, or Prometheus rejects every observation.
	plugin.userLabelsEnabled.Store(userLabelsEnabled)
	// Sweep the label handoff only when the breakdown is on (otherwise the map stays empty).
	if plugin.overheadBreakdownEnabled.Load() {
		plugin.overheadSweepStop = make(chan struct{})
		plugin.overheadSweepTicker = time.NewTicker(time.Minute)
		plugin.overheadSweepWG.Add(1)
		go plugin.sweepPendingOverheadLabels()
	}

	// Start push gateway if configured
	if config.PushGateway != nil && config.PushGateway.Enabled && config.PushGateway.PushGatewayURL.IsSet() {
		if err := plugin.EnablePushGateway(config.PushGateway); err != nil {
			return nil, fmt.Errorf("failed to start push gateway: %w", err)
		}
	}

	// With the labels off no series carries a key id, so there is nothing to guard or delete.
	if config.VirtualKeys != nil && virtualKeyLabelsEnabled {
		plugin.virtualKeys = config.VirtualKeys
		// The indexes come from the final lists, so they hold with every label setting.
		plugin.virtualKeyLabels = virtualKeyIndexes{
			bifrost: findVirtualKeyLabelIndexes(plugin.bifrostLabelNames),
			mcp:     findVirtualKeyLabelIndexes(plugin.mcpLabelNames),
			a2a:     findVirtualKeyLabelIndexes(plugin.a2aLabels),
			relay:   findVirtualKeyLabelIndexes(plugin.relayLabels),
		}
		plugin.virtualKeyGroups, plugin.virtualKeyPlain = plugin.virtualKeyVectors()
		plugin.virtualKeyDeleteWake = make(chan struct{}, 1)
		plugin.virtualKeyDeleteFlush = make(chan chan struct{})
		plugin.virtualKeyDeleteStop = make(chan struct{})
		plugin.virtualKeyDeleteWG.Add(1)
		go plugin.runVirtualKeyDeletes()
		plugin.virtualKeyUnsubscribe = plugin.virtualKeys.Subscribe(plugin.clearDeletedVirtualKeyMetrics)
	}

	return plugin, nil
}

// IsMetricsEnabled reports whether the /metrics scrape endpoint should serve
// metrics on this instance. Safe to call from request-handling goroutines.
func (p *PrometheusPlugin) IsMetricsEnabled() bool {
	return p.metricsEnabled.Load()
}

// IsOverheadBreakdownEnabled reports whether bifrost_overhead_component_microseconds is observed.
func (p *PrometheusPlugin) IsOverheadBreakdownEnabled() bool {
	return p.overheadBreakdownEnabled.Load()
}

// ConsumesOverheadSpans opts into the internal breakdown spans (schemas.OverheadSpanConsumer)
// when enabled, so Inject can decompose overhead. When off, we take the stripped trace.
func (p *PrometheusPlugin) ConsumesOverheadSpans() bool {
	return p.overheadBreakdownEnabled.Load()
}

func (p *PrometheusPlugin) GetRegistry() *prometheus.Registry {
	return p.registry
}

// GetMetricsGatherer returns a combined gatherer for the /metrics endpoint,
// including both Bifrost metrics and Go/process runtime collectors.
func (p *PrometheusPlugin) GetMetricsGatherer() prometheus.Gatherer {
	return prometheus.Gatherers{p.registry, p.systemRegistry}
}

// virtualKeyMetricCheck is what virtualKeyMetricLabels hands to settleVirtualKeyMetrics: the key
// the observation was labelled with (empty when there is nothing to check) and the deletion count
// read before the key was looked up.
type virtualKeyMetricCheck struct {
	id          string
	deletionGen uint64
}

// virtualKeyMetricLabels is the pre-check for an observation labelled with a virtual key. When the
// key is gone from the live store the labels are cloned with the key id and name blanked, so the
// observation lands in the no-key series. When the key is present the returned check carries its
// id, and the caller passes it to settleVirtualKeyMetrics after its last observation.
//
// Neither step takes a lock. The collection applies a removal before it notifies subscribers, and
// the subscriber bumps virtualKeyDeletions before it returns, and queues the key for a background
// worker to delete its series. The deletion count is read before the key is looked up, so the two
// checks bracket the writes:
//   - if no deletion was counted by the time settleVirtualKeyMetrics runs, the writes happened
//     before the subscriber call, and the worker's delete, queued by that call, clears them if
//     their key is the one removed;
//   - if one was counted, the key is looked up again and, when it is gone, it is queued again. The
//     worker's earlier delete may have run before the write, but this later one runs after it, so
//     the series the writes created are removed by a later worker pass.
//
// An observation inside the delete window is dropped, not moved to the no-key series. In steady
// state, with no deletions, an observation costs one lookup and two atomic loads.
func (p *PrometheusPlugin) virtualKeyMetricLabels(labels []string, indexes virtualKeyLabelIndexes) ([]string, virtualKeyMetricCheck) {
	if p.virtualKeys == nil || indexes.id < 0 || indexes.id >= len(labels) || labels[indexes.id] == "" {
		return labels, virtualKeyMetricCheck{}
	}
	id := labels[indexes.id]
	deletionGen := p.virtualKeyDeletions.Load()
	if _, exists := p.virtualKeys.Get(id); exists {
		return labels, virtualKeyMetricCheck{id: id, deletionGen: deletionGen}
	}
	labels = slices.Clone(labels)
	labels[indexes.id] = ""
	if indexes.name >= 0 && indexes.name < len(labels) {
		labels[indexes.name] = ""
	}
	return labels, virtualKeyMetricCheck{}
}

// settleVirtualKeyMetrics is the post-check for virtualKeyMetricLabels. It looks the key up again
// when a deletion was counted since the pre-check, and always once Cleanup has begun: Cleanup
// refuses new observations before it unsubscribes from the store, so a removal after the
// unsubscribe is never counted, and the unchanged count says nothing about it.
func (p *PrometheusPlugin) settleVirtualKeyMetrics(check virtualKeyMetricCheck) {
	if check.id == "" {
		return
	}
	if !p.observationsClosed() && p.virtualKeyDeletions.Load() == check.deletionGen {
		return
	}
	if _, exists := p.virtualKeys.Get(check.id); !exists {
		p.enqueueVirtualKeyDelete(check.id)
	}
}

// enqueueVirtualKeyDelete queues a key id for the delete worker. It is a slice append and a
// non-blocking send, so neither the live store's publish nor a request waits on a series walk.
// An id queued more than once is collapsed when its batch is deleted.
//
// Once Cleanup has run its last drain nothing is left to take the id, so it is deleted inline.
func (p *PrometheusPlugin) enqueueVirtualKeyDelete(id string) {
	p.virtualKeyDeleteMu.Lock()
	if p.virtualKeyDeleteClosed {
		p.virtualKeyDeleteMu.Unlock()
		p.deleteVirtualKeyMetrics(id)
		return
	}
	p.virtualKeyDeletePending = append(p.virtualKeyDeletePending, id)
	p.virtualKeyDeleteMu.Unlock()
	select {
	case p.virtualKeyDeleteWake <- struct{}{}:
	default:
	}
}

// runVirtualKeyDeletes deletes the series of queued keys until stopped, then drains once more.
func (p *PrometheusPlugin) runVirtualKeyDeletes() {
	defer p.virtualKeyDeleteWG.Done()
	for {
		select {
		case <-p.virtualKeyDeleteWake:
			p.drainVirtualKeyDeletes()
		case reply := <-p.virtualKeyDeleteFlush:
			p.drainVirtualKeyDeletes()
			close(reply)
		case <-p.virtualKeyDeleteStop:
			p.drainVirtualKeyDeletes()
			return
		}
	}
}

func (p *PrometheusPlugin) drainVirtualKeyDeletes() {
	p.virtualKeyDeleteMu.Lock()
	ids := p.virtualKeyDeletePending
	p.virtualKeyDeletePending = nil
	p.virtualKeyDeleteMu.Unlock()
	p.deleteVirtualKeyMetrics(ids...)
}

// closeVirtualKeyDeletes is Cleanup's last drain, run after the worker has exited. It marks the
// queue closed in the same critical section that takes the pending ids, so an id is either in
// the batch deleted here or deleted inline by the enqueue that found the queue closed.
func (p *PrometheusPlugin) closeVirtualKeyDeletes() {
	p.virtualKeyDeleteMu.Lock()
	ids := p.virtualKeyDeletePending
	p.virtualKeyDeletePending = nil
	p.virtualKeyDeleteClosed = true
	p.virtualKeyDeleteMu.Unlock()
	p.deleteVirtualKeyMetrics(ids...)
}

// beginObservation registers one piece of in-flight work and reports whether it was accepted; the
// caller calls inflight.Done when it finishes. Detached observations and store callbacks call it
// directly, synchronous writers through beginSyncObservation. It is refused once Cleanup has begun,
// so Cleanup's wait never races an Add. The barrier exists with or without a virtual key store.
func (p *PrometheusPlugin) beginObservation() bool {
	p.closingMu.Lock()
	defer p.closingMu.Unlock()
	select {
	case <-p.closing:
		return false
	default:
	}
	p.inflight.Add(1)
	return true
}

// beginSyncObservation registers a writer that records on its caller's goroutine (the transport
// overhead, Inject and PostMCPHook) and reports whether it may record. A writer calls it before its
// virtual key pre-check and defers endSyncObservation before it defers the settlement, so Cleanup
// waits for the settlement too. Without a virtual key store no series is ever deleted, so there is
// nothing for Cleanup to wait for: every writer is accepted and no lock is taken.
func (p *PrometheusPlugin) beginSyncObservation() bool {
	return p.virtualKeys == nil || p.beginObservation()
}

// endSyncObservation ends the work an accepted beginSyncObservation registered.
func (p *PrometheusPlugin) endSyncObservation() {
	if p.virtualKeys != nil {
		p.inflight.Done()
	}
}

// refuseObservations makes beginObservation refuse from now on.
func (p *PrometheusPlugin) refuseObservations() {
	p.closingMu.Lock()
	defer p.closingMu.Unlock()
	select {
	case <-p.closing:
	default:
		close(p.closing)
	}
}

// observationsClosed reports whether Cleanup has begun refusing observations.
func (p *PrometheusPlugin) observationsClosed() bool {
	select {
	case <-p.closing:
		return true
	default:
		return false
	}
}

// flushVirtualKeyDeletes blocks until every id queued before the call has been deleted. It does
// nothing when the worker is not running. Tests use it to assert right after a store publish.
func (p *PrometheusPlugin) flushVirtualKeyDeletes() {
	if p.virtualKeyDeleteFlush == nil {
		return
	}
	reply := make(chan struct{})
	select {
	case p.virtualKeyDeleteFlush <- reply:
		<-reply
	case <-p.virtualKeyDeleteStop:
	}
}

// clearDeletedVirtualKeyMetrics is the store subscriber. The collection copies its subscriber list
// before it notifies, so a callback it captured can run after Cleanup has unsubscribed; it
// registers as in-flight work so Cleanup waits for it to queue its ids. One that starts after
// Cleanup began is not waited for, and its enqueue is deleted inline once the queue is closed.
func (p *PrometheusPlugin) clearDeletedVirtualKeyMetrics(_ context.Context, changes []livestore.Change[liveregistry.VirtualKey]) {
	if p.beginObservation() {
		defer p.inflight.Done()
	}
	for _, change := range changes {
		if change.New == nil {
			p.virtualKeyDeletions.Add(1)
			p.enqueueVirtualKeyDelete(change.ID)
		}
	}
}

// virtualKeyVectors splits the metrics that carry virtual key labels into the distinct groups
// and the plain client_golang vectors. The metrics of a group share their records, so deleting a
// key through each of them would walk the same records once per metric.
func (p *PrometheusPlugin) virtualKeyVectors() (groups []*metricGroup, plain []interface{ DeletePartialMatch(prometheus.Labels) int }) {
	for _, vec := range []interface{ DeletePartialMatch(prometheus.Labels) int }{
		p.UpstreamRequestsTotal, p.UpstreamLatencySeconds, p.QueueWaitSeconds,
		p.OverheadLatencyMicros, p.OverheadComponentMicros, p.SuccessRequestsTotal,
		p.ErrorRequestsTotal, p.InputTokensTotal, p.OutputTokensTotal, p.CacheHitsTotal,
		p.CacheReadInputTokensTotal, p.CacheWriteInputTokensTotal, p.CacheWriteInputTokens5mTotal,
		p.CacheWriteInputTokens1hTotal, p.CostTotal, p.StreamInterTokenLatencySeconds,
		p.StreamFirstTokenLatencySeconds, p.RequestRetries, p.MCPToolDuration,
		p.A2AOperationDuration, p.RelayOperationDuration, p.RelayUpstreamDuration,
		p.RelayOverheadLatency, p.RelayCostTotal,
	} {
		var g *metricGroup
		switch v := vec.(type) {
		case *groupCounter:
			g = v.m.group
		case *groupHistogram:
			g = v.m.group
		default:
			plain = append(plain, vec)
			continue
		}
		if !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	return groups, plain
}

// deleteVirtualKeyMetrics removes every series of the given keys: one walk per group for the whole
// batch, and one delete per key for each plain vector.
func (p *PrometheusPlugin) deleteVirtualKeyMetrics(ids ...string) {
	if len(ids) == 0 {
		return
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	for _, g := range p.virtualKeyGroups {
		g.deleteLabelValues("virtual_key_id", set)
	}
	for _, vec := range p.virtualKeyPlain {
		for id := range set {
			vec.DeletePartialMatch(prometheus.Labels{"virtual_key_id": id})
		}
	}
}

// sweepDeletedVirtualKeyMetrics deletes the series of keys the live store no longer holds. Cleanup
// runs it before the final push: a store callback copied before the unsubscribe can run after the
// push, and the store removes a key before it notifies, so a key removed before this gather is
// caught here whether or not its notification was delivered.
func (p *PrometheusPlugin) sweepDeletedVirtualKeyMetrics() {
	families, err := p.registry.Gather()
	if err != nil {
		p.logger.Warn("telemetry plugin: virtual key sweep could not gather metrics: %v", err)
		return
	}
	seen := map[string]struct{}{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "virtual_key_id" && label.GetValue() != "" {
					seen[label.GetValue()] = struct{}{}
				}
			}
		}
	}
	var gone []string
	for id := range seen {
		if _, exists := p.virtualKeys.Get(id); !exists {
			gone = append(gone, id)
		}
	}
	p.deleteVirtualKeyMetrics(gone...)
}

// GetName returns the name of the plugin.
func (p *PrometheusPlugin) GetName() string {
	return PluginName
}

// MarshalConfigForStorage implements schemas.ConfigMarshallerPlugin.
func (p *PrometheusPlugin) MarshalConfigForStorage(raw map[string]any) (map[string]any, error) {
	b, err := sonic.Marshal(raw)
	if err != nil {
		return raw, err
	}
	var c Config
	if err := sonic.Unmarshal(b, &c); err != nil {
		return raw, err
	}
	normalized, err := c.MarshalForStorage()
	if err != nil {
		return raw, err
	}
	var out map[string]any
	if err := sonic.Unmarshal(normalized, &out); err != nil {
		return raw, err
	}
	return out, nil
}

// RedactConfig implements schemas.ConfigMarshallerPlugin.
func (p *PrometheusPlugin) RedactConfig(raw map[string]any) (map[string]any, error) {
	b, err := sonic.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := sonic.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	out, err := sonic.Marshal(c.Redacted())
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := sonic.Unmarshal(out, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// HTTPTransportPreAuthHook is a no-op: this plugin does no credential work, so it has
// nothing to do before the transport authenticates the request (HTTPTransportPlugin interface).
func (*PrometheusPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook stamps the start of the transport window used to measure
// Bifrost's overhead. See HTTPTransportPostHook.
func (p *PrometheusPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	ctx.SetValue(overheadSlotKey, &overheadSlot{start: time.Now()})
	return nil, nil
}

// HTTPTransportPostHook records Bifrost's own overhead.
//
// This is the widest window the plugin can see: the middleware order is
// Tracing.pre -> TransportInterceptor.pre -> handler -> TransportInterceptor.post
// -> Tracing.defer, so it brackets request parsing, the full core pipeline and
// response marshalling, matching what OTEL derives from the root span. Measuring
// across PreLLMHook/PostLLMHook instead would miss the transport work, and
// marshalling a large response body is a real part of the cost.
//
// Running here also makes the observation once-per-request rather than
// once-per-attempt, so a retried request no longer contributes several times.
func (p *PrometheusPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	// Once-per-HTTP-request safety net for ActiveRequests, in case no LLM post hook
	// ended the request. This runs after a stream drains.
	slot, ok := ctx.Value(overheadSlotKey).(*overheadSlot)
	if !ok {
		p.releaseActiveRequest(ctx)
		return nil
	}
	if held := slot.active.Swap(nil); held != nil {
		p.ActiveRequests.WithLabelValues(string(*held)).Dec()
	}
	// Nil when no LLM hook completed; !ok when upstream was never measured, since the full duration would be wrong.
	c := slot.capture.Load()
	if c == nil || len(c.labels) == 0 {
		return nil
	}
	if overhead, ok := schemas.CalculateOverhead(c.root, time.Since(slot.start)); ok {
		p.observeOverhead(c.labels, overhead)
	}
	return nil
}

// observeOverhead records one overhead sample under the virtual key pre-check and post-check, or
// nothing when Cleanup refuses it.
func (p *PrometheusPlugin) observeOverhead(labels []string, overhead time.Duration) {
	if !p.beginSyncObservation() {
		return
	}
	defer p.endSyncObservation()
	labels, pending := p.virtualKeyMetricLabels(labels, p.virtualKeyLabels.bifrost)
	defer p.settleVirtualKeyMetrics(pending)
	p.recordOverhead(labels, overhead)
}

// recordOverhead records one overhead sample, clamped at zero like schemas.CalculateOverhead. The
// caller has already run labels through virtualKeyMetricLabels and settles them itself.
func (p *PrometheusPlugin) recordOverhead(labels []string, overhead time.Duration) {
	if overhead < 0 {
		overhead = 0
	}
	p.OverheadLatencyMicros.WithLabelValues(labels...).Observe(float64(overhead) / float64(time.Microsecond))
}

// Inject (schemas.ObservabilityPlugin) records the per-component overhead histogram from
// the completed trace, using labels PostLLMHook stashed in pendingOverheadLabels (so it
// shares the scalar metric's labels plus overhead_component). The breakdown needs the
// finalized span tree, which only exists here; the scalar overhead is recorded in HTTPTransportPostHook.
func (p *PrometheusPlugin) Inject(_ context.Context, trace *schemas.Trace) error {
	if trace == nil {
		return nil
	}
	// Always drain the handoff entry so a toggle flip mid-request or a refusal can't leak it.
	joinKey := trace.InternalID
	if joinKey == "" {
		joinKey = trace.TraceID
	}
	labelsVal, ok := p.pendingOverheadLabels.LoadAndDelete(joinKey)
	// One registration covers everything recorded below, the A2A and relay metrics included.
	if !p.beginSyncObservation() {
		return nil
	}
	defer p.endSyncObservation()
	p.recordA2AMetrics(trace)
	p.recordRelayMetrics(trace)
	if !ok || !p.overheadBreakdownEnabled.Load() {
		return nil
	}
	entry, ok := labelsVal.(*pendingOverheadEntry)
	if !ok || len(entry.labels) == 0 {
		return nil
	}
	components := overhead.ComputeForMetrics(trace)
	if len(components) == 0 {
		return nil
	}
	baseLabels, pending := p.virtualKeyMetricLabels(entry.labels, p.virtualKeyLabels.bifrost)
	defer p.settleVirtualKeyMetrics(pending)
	for component, micros := range components {
		labels := spliceLabelValues(baseLabels, len(p.defaultBifrostLabels), component)
		p.OverheadComponentMicros.WithLabelValues(labels...).Observe(micros)
	}
	return nil
}

// Compile-time check that PrometheusPlugin implements ObservabilityPlugin, so
// CollectObservabilityPlugins picks it up and the tracer delivers completed traces.
var _ schemas.ObservabilityPlugin = (*PrometheusPlugin)(nil)

// sweepPendingOverheadLabels evicts entries Inject never drained (the tracer drops a trace
// when this plugin's inject semaphore is saturated), which would otherwise grow the map unbounded.
func (p *PrometheusPlugin) sweepPendingOverheadLabels() {
	defer p.overheadSweepWG.Done()
	const ttl = 5 * time.Minute
	for {
		select {
		case <-p.overheadSweepTicker.C:
			cutoff := time.Now().Add(-ttl)
			p.pendingOverheadLabels.Range(func(k, v any) bool {
				if e, ok := v.(*pendingOverheadEntry); ok && e.createdAt.Before(cutoff) {
					p.pendingOverheadLabels.Delete(k)
				}
				return true
			})
		case <-p.overheadSweepStop:
			return
		}
	}
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (p *PrometheusPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes through streaming chunks unchanged
func (p *PrometheusPlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// PreRequestHook implements schemas.LLMPlugin (no-op — required for plugin indexing).
func (p *PrometheusPlugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}

// ObserveWarmupRoutingEmbedding records one warmup/boot embedding call made by
// semantic routing (exemplar warmup has no request or response, so it cannot
// ride the routing metadata stamp path that request-phase embeds use). The HTTP
// server wires this into the governance plugin's warmup embed usage observer.
// This method is telemetry-only; budget attribution for warmup (provider/model-
// level budgets, gated on count_toward_budgets) happens inside governance.
func (p *PrometheusPlugin) ObserveWarmupRoutingEmbedding(provider, model string, inputTokens int) {
	p.RoutingEmbeddingRequestsTotal.WithLabelValues(provider, model, routingEmbeddingPhaseWarmup).Inc()
	if p.pricingManager == nil {
		return
	}
	call := schemas.BifrostRoutingCall{
		ProviderUsed: &provider,
		ModelUsed:    &model,
		InputTokens:  &inputTokens,
	}
	if cost := p.pricingManager.CalculateRoutingCallCost(call, nil); cost > 0 {
		p.RoutingEmbeddingCostTotal.WithLabelValues(provider, model, routingEmbeddingPhaseWarmup).Add(cost)
	}
}

// PreLLMHook records the start time of the request in the context.
// PostLLMHook uses it as the LLM-hook window for the SDK-path overhead metric.
func (p *PrometheusPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	ctx.SetValue(startTimeKey, time.Now())
	p.acquireActiveRequest(ctx, req.RequestType)
	return req, nil, nil
}

// acquireActiveRequest increments ActiveRequests unless this request already holds a
// slot. The held request type lives on the request's shared state (see swapActiveRequest),
// so a hook that runs twice for the same in-flight attempt cannot count it twice. If the held type differs,
// the slot moves to the new label so release decrements the label that was counted.
func (p *PrometheusPlugin) acquireActiveRequest(ctx *schemas.BifrostContext, requestType schemas.RequestType) {
	if heldType, held := swapActiveRequest(ctx, requestType, false); held {
		if heldType != requestType {
			p.ActiveRequests.WithLabelValues(string(heldType)).Dec()
			p.ActiveRequests.WithLabelValues(string(requestType)).Inc()
		}
		return
	}
	p.ActiveRequests.WithLabelValues(string(requestType)).Inc()
}

// isDroppedRequest reports whether core dropped the request on a full provider queue.
func isDroppedRequest(bifrostErr *schemas.BifrostError) bool {
	return bifrostErr != nil && bifrostErr.Error != nil && bifrostErr.Error.Type != nil && *bifrostErr.Error.Type == schemas.RequestDropped
}

// releaseActiveRequest decrements ActiveRequests if this request holds a slot and clears
// it, so every terminal path can call it and the gauge drops exactly once. A later
// fallback attempt re-acquires through PreLLMHook, keeping per-attempt inc/dec balanced.
func (p *PrometheusPlugin) releaseActiveRequest(ctx *schemas.BifrostContext) {
	if method, held := swapActiveRequest(ctx, "", true); held {
		p.ActiveRequests.WithLabelValues(string(method)).Dec()
	}
}

// swapActiveRequest stores requestType (or clears it) as the held slot and returns the
// previous one. The first root context to acquire on an HTTP request keeps it on the
// overheadSlot, so HTTPTransportPostHook on the transport context can release it. Other
// contexts derived from that request (e.g. ListAllModels fan-out) keep their own slot.
func swapActiveRequest(ctx *schemas.BifrostContext, requestType schemas.RequestType, clear bool) (schemas.RequestType, bool) {
	if slot, ok := ctx.Value(overheadSlotKey).(*overheadSlot); ok && slot.ownedBy(ctx.Root(), !clear) {
		var next *schemas.RequestType
		if !clear {
			held := requestType // copied here so only the slot path allocates
			next = &held
		}
		if prev := slot.active.Swap(next); prev != nil {
			return *prev, true
		}
		return "", false
	}
	var value any
	if !clear {
		value = requestType
	}
	held, ok := ctx.GetAndSetValue(activeRequestTypeKey, value).(schemas.RequestType)
	return held, ok
}

// applyCustomLabels resolves each configured custom label into labelValues.
// Resolution order (first match wins):
//  1. x-bf-dim-* headers (canonical; BifrostContextKeyDimensions)
//  2. Direct BifrostContextKey lookup (Go SDK usage — documented API)
func (p *PrometheusPlugin) applyCustomLabels(ctx *schemas.BifrostContext, labelValues map[string]string) {
	dims := schemas.ContextDimensions(ctx)
	for _, key := range p.customLabels {
		if value, ok := schemas.CustomLabelValue(ctx, dims, key); ok {
			labelValues[key] = value
		}
	}
}

// PreMCPHook stashes the tool-call start time so PostMCPHook has a wall-time
// fallback on the error path (where the response — and its latency — is absent).
func (p *PrometheusPlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	if ctx != nil && req != nil && (req.RequestType.IsExecuteTool() || req.RequestType.IsPromptOrResourceRead()) {
		ctx.SetValue(mcpStartTimeKey, time.Now())
		// Stash identity so the error path (resp == nil) still has tool/client
		// for codemode filtering and metric labels.
		ctx.SetValue(mcpClientNameKey, req.ClientName)
		ctx.SetValue(mcpToolNameKey, mcpMetricName(req))
	}
	return req, nil, nil
}

// PostMCPHook records the MCP tool-call duration. Only execute-tool calls are
// recorded (codemode tools skipped); ping/list_tools are lifecycle, not tool calls.
// The gate stamps MCPRequestType on both the success response and the error.
func (p *PrometheusPlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		return resp, bifrostErr, nil
	}
	mcpReqType := schemas.MCPRequestType("")
	toolName, clientName := "", ""
	if resp != nil {
		mcpReqType = resp.ExtraFields.MCPRequestType
		toolName = resp.ExtraFields.ToolName
		clientName = resp.ExtraFields.ClientName
	} else if bifrostErr != nil {
		mcpReqType = bifrostErr.ExtraFields.MCPRequestType
		// No response on the error path — recover identity stashed in PreMCPHook.
		clientName = bifrost.GetStringFromContext(ctx, mcpClientNameKey)
		toolName = bifrost.GetStringFromContext(ctx, mcpToolNameKey)
	}
	if mcpReqType.IsPromptOrResourceRead() {
		// Core may move a read to another server after the pre-hooks; the response names the one that answered.
		if clientName == "" {
			clientName = bifrost.GetStringFromContext(ctx, mcpClientNameKey)
		}
		toolName = bifrost.GetStringFromContext(ctx, mcpToolNameKey)
	} else if !mcpReqType.IsExecuteTool() || bifrost.IsCodemodeTool(toolName) {
		return resp, bifrostErr, nil
	}

	// Prefer the wire tool-call latency; fall back to wall-time on the error path.
	var durationSeconds float64
	if resp != nil && resp.ExtraFields.Latency > 0 {
		durationSeconds = float64(resp.ExtraFields.Latency) / 1000.0
	} else if start, ok := ctx.Value(mcpStartTimeKey).(time.Time); ok {
		durationSeconds = time.Since(start).Seconds()
	}

	errorType := ""
	if bifrostErr != nil {
		errorType = mcpErrorType(bifrostErr)
	}

	labelValues := map[string]string{
		"mcp_client":         clientName,
		"mcp_tool_name":      toolName,
		"mcp_method":         mcpReqType.OTelMethodName(),
		"error_type":         errorType,
		"virtual_key_id":     bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID),
		"virtual_key_name":   bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyName),
		"team_id":            bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamID),
		"team_name":          bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamName),
		"customer_id":        bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerID),
		"customer_name":      bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerName),
		"business_unit_id":   bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitID),
		"business_unit_name": bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitName),
		"project_id":         bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID),
		"project_name":       bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectName),
	}
	p.applyCustomLabels(ctx, labelValues)

	if !p.beginSyncObservation() {
		return resp, bifrostErr, nil
	}
	defer p.endSyncObservation()
	promLabelValues := getPrometheusLabelValues(p.mcpLabelNames, labelValues)
	promLabelValues, pending := p.virtualKeyMetricLabels(promLabelValues, p.virtualKeyLabels.mcp)
	defer p.settleVirtualKeyMetrics(pending)
	p.MCPToolDuration.WithLabelValues(promLabelValues...).Observe(durationSeconds)

	return resp, bifrostErr, nil
}

// mcpMetricName is the mcp_tool_name label: the tool, or the prompt a prompts/get reads. A resource
// read has none, since URIs are unbounded.
func mcpMetricName(req *schemas.BifrostMCPRequest) string {
	switch req.RequestType {
	case schemas.MCPRequestTypeGetPrompt:
		return req.ReadTarget()
	case schemas.MCPRequestTypeReadResource:
		return ""
	}
	return req.GetToolName()
}

// mcpErrorType classifies an MCP tool-call failure into a low-cardinality error_type.
// Coarse by design: timeout/tool_error granularity (which the OTel/Datadog span path
// derives from error.type) would require core's error sentinels here.
func mcpErrorType(bifrostErr *schemas.BifrostError) string {
	if bifrostErr != nil && bifrostErr.ExtraFields.MCPAuthRequired != nil {
		return "auth_required"
	}
	return "_OTHER"
}

// extractProviderCacheTokens returns provider-side prompt-cache token counts from a
// response's usage: cache-read (cached) input tokens, cache-write (creation) input tokens,
// and the Anthropic-only 5m/1h TTL breakdown of the write total. Chat/text-completion carry
// these on Usage.PromptTokensDetails; the Responses API carries them on
// Usage.InputTokensDetails. Mirrors the response-type switch used for input/output tokens.
func extractProviderCacheTokens(result *schemas.BifrostResponse) (read, write, write5m, write1h int) {
	var promptDetails *schemas.ChatPromptTokensDetails
	var inputDetails *schemas.ResponsesResponseInputTokens

	switch {
	case result.TextCompletionResponse != nil && result.TextCompletionResponse.Usage != nil:
		promptDetails = result.TextCompletionResponse.Usage.PromptTokensDetails
	case result.ChatResponse != nil && result.ChatResponse.Usage != nil:
		promptDetails = result.ChatResponse.Usage.PromptTokensDetails
	case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
		inputDetails = result.ResponsesResponse.Usage.InputTokensDetails
	case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
		inputDetails = result.ResponsesStreamResponse.Response.Usage.InputTokensDetails
	}

	switch {
	case promptDetails != nil:
		read, write = promptDetails.CachedReadTokens, promptDetails.CachedWriteTokens
		if d := promptDetails.CachedWriteTokenDetails; d != nil {
			write5m, write1h = d.CachedWriteTokens5m, d.CachedWriteTokens1h
		}
	case inputDetails != nil:
		read, write = inputDetails.CachedReadTokens, inputDetails.CachedWriteTokens
		if d := inputDetails.CachedWriteTokenDetails; d != nil {
			write5m, write1h = d.CachedWriteTokens5m, d.CachedWriteTokens1h
		}
	}
	return
}

// PostLLMHook calculates duration and records upstream metrics for successful requests.
// It records:
//   - Request latency
//   - Total request count
//
// canonicalEntitySet resolves one entity dimension from context: plural arrays,
// else scalar as a set of one, canonicalized.
func canonicalEntitySet(ctx context.Context, idsKey, namesKey, scalarIDKey, scalarNameKey schemas.BifrostContextKey) (idsCSV, namesCSV string) {
	ids, _ := ctx.Value(idsKey).([]string)
	names, _ := ctx.Value(namesKey).([]string)
	if len(ids) == 0 {
		if id := bifrost.GetStringFromContext(ctx, scalarIDKey); id != "" {
			ids = []string{id}
			names = []string{bifrost.GetStringFromContext(ctx, scalarNameKey)}
		}
	}
	return schemas.CanonicalEntitySet(ids, names)
}

func (p *PrometheusPlugin) PostLLMHook(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	requestType, provider, originalModel, resolvedModel := bifrost.GetResponseFields(result, bifrostErr)

	// Effective model + alias (mirrors logging's applyModelAlias). model is normalized
	// so it doesn't split across series; alias keeps the raw requested name.
	model := originalModel
	alias := ""
	if resolvedModel != "" {
		model = resolvedModel
		if resolvedModel != originalModel {
			alias = originalModel
		}
	}
	model = schemas.NormalizeModelName(model)

	// Skip pre-dispatch rejections (no provider and no model) to avoid empty-label
	// series. Decrement ActiveRequests first, since PreLLMHook incremented it.
	if provider == "" && model == "" {
		p.releaseActiveRequest(ctx)
		return result, bifrostErr, nil
	}

	startTime, ok := ctx.Value(startTimeKey).(time.Time)
	if !ok {
		p.logger.Warn("Warning: startTime not found in context for Prometheus PostLLMHook")
		p.releaseActiveRequest(ctx)
		return result, bifrostErr, nil
	}
	// Capture the LLM-hook window synchronously, before the goroutine below and its
	// cost/metric work can inflate it. Used for the SDK-path overhead metric.
	llmHookWindow := time.Since(startTime)

	virtualKeyID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID)
	virtualKeyName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyName)
	modelRouterID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyModelRouterID)
	modelRouterName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyModelRouterName)
	complexityTier := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityTier)
	complexityMechanism := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityMechanism)

	selectedKeyID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyID)
	selectedKeyName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyName)

	numberOfRetries := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyNumberOfRetries)
	fallbackIndex := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex)
	attemptTrail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	// Get routing engines array and join into comma-separated string
	routingEngines := []string{}
	if engines, ok := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string); ok {
		routingEngines = engines
	}
	routingEngineUsed := strings.Join(routingEngines, ",")

	// Team/customer/BU sets: plural arrays, else scalar as a set of one. Emitted
	// under the singular label names for dashboard compatibility.
	teamIDs, teamNames := canonicalEntitySet(ctx, schemas.BifrostContextKeyGovernanceTeamIDs, schemas.BifrostContextKeyGovernanceTeamNames, schemas.BifrostContextKeyGovernanceTeamID, schemas.BifrostContextKeyGovernanceTeamName)
	customerID, customerName := canonicalEntitySet(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs, schemas.BifrostContextKeyGovernanceCustomerNames, schemas.BifrostContextKeyGovernanceCustomerID, schemas.BifrostContextKeyGovernanceCustomerName)
	businessUnitID, businessUnitName := canonicalEntitySet(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitIDs, schemas.BifrostContextKeyGovernanceBusinessUnitNames, schemas.BifrostContextKeyGovernanceBusinessUnitID, schemas.BifrostContextKeyGovernanceBusinessUnitName)
	// A request is scoped to at most one project, so there is no plural form to canonicalize.
	projectID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID)
	projectName := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectName)
	app := schemas.DetectAppFromUserAgent(bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserAgent))

	// Extract ALL context values BEFORE spawning the goroutine.
	labelValues := map[string]string{
		"provider":             string(provider),
		"app":                  app,
		"model":                model,
		"alias":                alias,
		"method":               string(requestType),
		"virtual_key_id":       virtualKeyID,
		"virtual_key_name":     virtualKeyName,
		"routing_engine_used":  routingEngineUsed,
		"model_router_id":      modelRouterID,
		"model_router_name":    modelRouterName,
		"complexity_tier":      complexityTier,
		"complexity_mechanism": complexityMechanism,
		"selected_key_id":      selectedKeyID,
		"selected_key_name":    selectedKeyName,
		"fallback_index":       strconv.Itoa(fallbackIndex),
		"team_id":              teamIDs,
		"team_name":            teamNames,
		"customer_id":          customerID,
		"customer_name":        customerName,
		"business_unit_id":     businessUnitID,
		"business_unit_name":   businessUnitName,
		"project_id":           projectID,
		"project_name":         projectName,
	}
	if p.userLabelsEnabled.Load() {
		labelValues["user_id"] = bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserID)
		labelValues["user_name"] = bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserName)
	}

	// Get all custom prometheus labels from context BEFORE the goroutine.
	p.applyCustomLabels(ctx, labelValues)

	// Get label values in the correct order (cache_type will be handled separately for cache hits)
	promLabelValues := getPrometheusLabelValues(p.bifrostLabelNames, labelValues)

	// Extract stream end indicator BEFORE the goroutine
	streamEndIndicatorValue := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator)
	isFinalChunk, hasFinalChunkIndicator := streamEndIndicatorValue.(bool)

	// Decrement active requests on the final (or only) call for this request. An error
	// ends a stream attempt even when the end indicator was not set (e.g. a plugin
	// short-circuit rejecting a stream request before dispatch).
	isStreamFinal := !bifrost.IsStreamRequestType(requestType) || (hasFinalChunkIndicator && isFinalChunk)
	if isStreamFinal || bifrostErr != nil {
		p.releaseActiveRequest(ctx)
	}

	// Read before the goroutine: an agent loop's next turn re-marks the window. Not read
	// for intermediate stream chunks, which record nothing here.
	var upstream, queueWait time.Duration
	hasWindow := false
	if isStreamFinal {
		var window schemas.AttemptWindow
		window, hasWindow = schemas.GetAttemptWindow(ctx)
		upstream, queueWait = window.Upstream(), window.QueueWait
	}

	pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(provider))

	// Admission comes before either handoff below, so a refused observation publishes nothing.
	// Cleanup joins the goroutines it accepted before it stops the delete worker, so a settlement
	// that queues a deletion is drained; one that starts after Cleanup began records nothing.
	if !p.beginObservation() {
		return result, bifrostErr, nil
	}

	// Labels for HTTPTransportPostHook, which observes overhead. Published before
	// the goroutine launches so the transport hook can't race it; on a retry the
	// final attempt's labels win.
	slot, viaTransport := ctx.Value(overheadSlotKey).(*overheadSlot)
	if viaTransport && (isStreamFinal || bifrostErr != nil) {
		slot.capture.Store(&overheadCapture{labels: slices.Clone(promLabelValues), root: ctx.Root()})
	}
	if isStreamFinal {
		// Hand these labels to Inject (keyed by trace ID) for the breakdown histogram.
		// Only when enabled and traced, so nothing is stored (or leaks) otherwise.
		if p.overheadBreakdownEnabled.Load() {
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
				p.pendingOverheadLabels.Store(traceID, &pendingOverheadEntry{labels: slices.Clone(promLabelValues), createdAt: time.Now()})
			}
		}
	}

	// Calculate cost and record metrics in a separate goroutine to avoid blocking the main thread.
	go func() {
		defer p.inflight.Done()
		// For streaming requests, handle per-token metrics for intermediate chunks
		if bifrost.IsStreamRequestType(requestType) {
			// For intermediate chunks, record per-token metrics and exit.
			// The final chunk will fall through to record full request metrics.
			if !hasFinalChunkIndicator || !isFinalChunk {
				// Record metrics for the first token
				if result != nil {
					extraFields := result.GetExtraFields()
					promLabelValues, pending := p.virtualKeyMetricLabels(promLabelValues, p.virtualKeyLabels.bifrost)
					if extraFields.ChunkIndex == 0 {
						p.StreamFirstTokenLatencySeconds.WithLabelValues(promLabelValues...).Observe(float64(extraFields.Latency) / 1000.0)
					} else {
						p.StreamInterTokenLatencySeconds.WithLabelValues(promLabelValues...).Observe(float64(extraFields.Latency) / 1000.0)
					}
					p.settleVirtualKeyMetrics(pending)
				}
				return // Exit goroutine for intermediate chunks
			}
		}

		// A failed/cancelled request has no result but may carry usage the provider already billed.
		var billedUsage *schemas.BifrostLLMUsage
		if result == nil && bifrostErr != nil {
			billedUsage = bifrostErr.ExtraFields.BilledUsage
		}

		cost := 0.0
		if p.pricingManager != nil {
			if result != nil {
				cost = p.pricingManager.CalculateCost(result, pricingScopes)
			} else if billedUsage != nil {
				// Price the wire model like logging does; the requested one may be an alias or a fallback's primary.
				pricingModel := resolvedModel
				if pricingModel == "" {
					pricingModel = originalModel
				}
				cost = p.pricingManager.CalculateCostForUsage(billedUsage, provider, pricingModel, requestType, pricingScopes)
			}
		}
		promLabelValues, pending := p.virtualKeyMetricLabels(promLabelValues, p.virtualKeyLabels.bifrost)
		defer p.settleVirtualKeyMetrics(pending)

		// Emit one rotation counter increment per attempt that actually caused a key swap on the
		// next try (a per-key failure with a key left to move to). Mark the key unhealthy on any
		// failure, since key health is per-failure not per-rotation, except when the failure says
		// nothing about the key's health: a request for a model this key cannot reach, or a
		// region block that may be the gateway's own location. The walk past those would
		// otherwise mark every key in the pool down on one caller's typo or one blocked egress.
		for _, record := range attemptTrail {
			if record.TriggeredRotation && record.FailReason != nil {
				p.KeyRotationEventsTotal.WithLabelValues(
					string(provider), model, record.KeyID, record.KeyName, *record.FailReason,
				).Inc()
			}
			if record.FailReason != nil && record.FailureClass != schemas.FailureClassModelAccess && record.FailureClass != schemas.FailureClassModelGone && record.FailureClass != schemas.FailureClassRegionBlocked {
				p.ProviderKeyUp.WithLabelValues(string(provider), record.KeyID, record.KeyName).Set(0)
			}
		}
		// Mark the selected key healthy if the request ultimately succeeded
		if bifrostErr == nil && selectedKeyID != "" {
			p.ProviderKeyUp.WithLabelValues(string(provider), selectedKeyID, selectedKeyName).Set(1)
		}

		// A request dropped on a full queue never reached a provider, so it only counts as an error.
		if !isDroppedRequest(bifrostErr) {
			p.UpstreamRequestsTotal.WithLabelValues(promLabelValues...).Inc()

			// Default labels, then is_success, then custom labels.
			latencyLabelValues := spliceLabelValues(promLabelValues, len(p.defaultBifrostLabels), strconv.FormatBool(bifrostErr == nil))
			// WebSocket and realtime turns open no attempt window and skip the provider queue,
			// so the hook window is the closest measure they have. With a window, zero means the
			// attempt made no outbound call (cache hit, plugin short-circuit, rejected before
			// dispatch), so there is no provider latency to report.
			if !hasWindow && isStreamFinal {
				upstream = llmHookWindow
			}
			if upstream > 0 {
				p.UpstreamLatencySeconds.WithLabelValues(latencyLabelValues...).Observe(upstream.Seconds())
			}
			if queueWait > 0 {
				p.QueueWaitSeconds.WithLabelValues(promLabelValues...).Observe(queueWait.Seconds())
			}

			// Record retries used for this request. Observed once per request (per the goroutine
			// guarding around isStreamFinal), so .Sum/.Count map cleanly to "total retry attempts"
			// and "total requests"; bucket le="0" gives "requests that succeeded on the first try".
			p.RequestRetries.WithLabelValues(promLabelValues...).Observe(float64(numberOfRetries))
		}
		// SDK caller: no transport hooks fire, so this LLM-hook window is all there
		// is to measure overhead against.
		if !viaTransport {
			if overhead, ok := schemas.CalculateOverhead(ctx, llmHookWindow); ok {
				p.recordOverhead(promLabelValues, overhead)
			}
		}

		// Record cost using the dedicated cost counter
		if cost > 0 {
			p.CostTotal.WithLabelValues(promLabelValues...).Add(cost)
		}

		// Record error and success counts
		if bifrostErr != nil {
			// Effective, not raw: an internal error has no StatusCode but still returns 500.
			statusCode := strconv.Itoa(bifrostErr.EffectiveHTTPStatus())
			// Same requestType that fills the `method` label, so verdict and labels
			// cannot disagree. Never empty: bifrostErr is non-nil in this branch.
			errorType := schemas.ClassifyErrorType(bifrostErr, requestType)

			// Default labels, then status_code and error_type, then custom labels.
			errorPromLabelValues := spliceLabelValues(promLabelValues, len(p.defaultBifrostLabels), statusCode, string(errorType))

			p.ErrorRequestsTotal.WithLabelValues(errorPromLabelValues...).Inc()
		} else {
			p.SuccessRequestsTotal.WithLabelValues(promLabelValues...).Inc()
		}

		if result != nil {
			// Record routing-classification overhead (always-on: independent of
			// each call's count_toward_budgets flag, which only controls whether
			// that call's cost also folds into bifrost_cost_total via
			// CalculateCost). A request can carry both a semantic embed and an
			// llm classification call, so every call is recorded rather than
			// only the first or last.
			extraFields := result.GetExtraFields()
			if rd := extraFields.RoutingMetadata; rd != nil {
				for _, call := range rd.Calls {
					if call.ProviderUsed == nil || call.ModelUsed == nil {
						continue
					}
					// A call carrying OutputTokens is an llm classification chat
					// completion; without it, a semantic classification embed. The
					// cost calculation branches on the same signal.
					if call.OutputTokens != nil {
						p.RoutingLLMRequestsTotal.WithLabelValues(*call.ProviderUsed, *call.ModelUsed).Inc()
						if p.pricingManager != nil {
							if llmCost := p.pricingManager.CalculateRoutingCallCost(call, pricingScopes); llmCost > 0 {
								p.RoutingLLMCostTotal.WithLabelValues(*call.ProviderUsed, *call.ModelUsed).Add(llmCost)
							}
						}
					} else {
						p.RoutingEmbeddingRequestsTotal.WithLabelValues(*call.ProviderUsed, *call.ModelUsed, routingEmbeddingPhaseRequest).Inc()
						if p.pricingManager != nil {
							if embeddingCost := p.pricingManager.CalculateRoutingCallCost(call, pricingScopes); embeddingCost > 0 {
								p.RoutingEmbeddingCostTotal.WithLabelValues(*call.ProviderUsed, *call.ModelUsed, routingEmbeddingPhaseRequest).Add(embeddingCost)
							}
						}
					}
				}
			}

			// Record input and output tokens
			var inputTokens, outputTokens int

			switch {
			case result.TextCompletionResponse != nil && result.TextCompletionResponse.Usage != nil:
				inputTokens = result.TextCompletionResponse.Usage.PromptTokens
				outputTokens = result.TextCompletionResponse.Usage.CompletionTokens
			case result.ChatResponse != nil && result.ChatResponse.Usage != nil:
				inputTokens = result.ChatResponse.Usage.PromptTokens
				outputTokens = result.ChatResponse.Usage.CompletionTokens
			case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
				inputTokens = result.ResponsesResponse.Usage.InputTokens
				outputTokens = result.ResponsesResponse.Usage.OutputTokens
			case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
				inputTokens = result.ResponsesStreamResponse.Response.Usage.InputTokens
				outputTokens = result.ResponsesStreamResponse.Response.Usage.OutputTokens
			case result.EmbeddingResponse != nil && result.EmbeddingResponse.Usage != nil:
				inputTokens = result.EmbeddingResponse.Usage.PromptTokens
				outputTokens = result.EmbeddingResponse.Usage.CompletionTokens
			case result.SpeechStreamResponse != nil && result.SpeechStreamResponse.Usage != nil:
				inputTokens = result.SpeechStreamResponse.Usage.InputTokens
				outputTokens = result.SpeechStreamResponse.Usage.OutputTokens
			case result.TranscriptionResponse != nil && result.TranscriptionResponse.Usage != nil:
				if result.TranscriptionResponse.Usage.InputTokens != nil {
					inputTokens = *result.TranscriptionResponse.Usage.InputTokens
				}
				if result.TranscriptionResponse.Usage.OutputTokens != nil {
					outputTokens = *result.TranscriptionResponse.Usage.OutputTokens
				}
			case result.TranscriptionStreamResponse != nil && result.TranscriptionStreamResponse.Usage != nil:
				if result.TranscriptionStreamResponse.Usage.InputTokens != nil {
					inputTokens = *result.TranscriptionStreamResponse.Usage.InputTokens
				}
				if result.TranscriptionStreamResponse.Usage.OutputTokens != nil {
					outputTokens = *result.TranscriptionStreamResponse.Usage.OutputTokens
				}
			case result.CompactionResponse != nil && result.CompactionResponse.Usage != nil:
				if u := result.CompactionResponse.Usage.ToBifrostLLMUsage(); u != nil {
					inputTokens = u.PromptTokens
					outputTokens = u.CompletionTokens
				}
			case result.ImageGenerationResponse != nil && result.ImageGenerationResponse.Usage != nil:
				inputTokens = result.ImageGenerationResponse.Usage.InputTokens
				outputTokens = result.ImageGenerationResponse.Usage.OutputTokens
			case result.PassthroughResponse != nil && result.PassthroughResponse.PassthroughUsage != nil && result.PassthroughResponse.PassthroughUsage.LLMUsage != nil:
				inputTokens = result.PassthroughResponse.PassthroughUsage.LLMUsage.PromptTokens
				outputTokens = result.PassthroughResponse.PassthroughUsage.LLMUsage.CompletionTokens
			}

			p.InputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(inputTokens))
			p.OutputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(outputTokens))

			// Record provider-side prompt cache tokens (Anthropic/OpenAI/Gemini prompt
			// caching). Distinct from the cache-hit counter below, which tracks Bifrost's
			// own semantic cache. 5m/1h are an Anthropic-only TTL breakdown of the write total.
			cacheRead, cacheWrite, cacheWrite5m, cacheWrite1h := extractProviderCacheTokens(result)
			if cacheRead > 0 {
				p.CacheReadInputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(cacheRead))
			}
			if cacheWrite > 0 {
				p.CacheWriteInputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(cacheWrite))
			}
			if cacheWrite5m > 0 {
				p.CacheWriteInputTokens5mTotal.WithLabelValues(promLabelValues...).Add(float64(cacheWrite5m))
			}
			if cacheWrite1h > 0 {
				p.CacheWriteInputTokens1hTotal.WithLabelValues(promLabelValues...).Add(float64(cacheWrite1h))
			}

			// Record cache hits with cache type
			if extraFields.CacheDebug != nil && extraFields.CacheDebug.CacheHit {
				cacheType := "unknown"
				if extraFields.CacheDebug.HitType != nil {
					cacheType = *extraFields.CacheDebug.HitType
				}

				// Default labels, then cache_type, then custom labels (clone so the original is untouched).
				cacheHitLabelValues := spliceLabelValues(promLabelValues, len(p.defaultBifrostLabels), cacheType)

				p.CacheHitsTotal.WithLabelValues(cacheHitLabelValues...).Inc()
			}
		} else if billedUsage != nil {
			p.InputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(billedUsage.PromptTokens))
			p.OutputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(billedUsage.CompletionTokens))
			if d := billedUsage.PromptTokensDetails; d != nil {
				if d.CachedReadTokens > 0 {
					p.CacheReadInputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(d.CachedReadTokens))
				}
				if d.CachedWriteTokens > 0 {
					p.CacheWriteInputTokensTotal.WithLabelValues(promLabelValues...).Add(float64(d.CachedWriteTokens))
				}
				if w := d.CachedWriteTokenDetails; w != nil {
					if w.CachedWriteTokens5m > 0 {
						p.CacheWriteInputTokens5mTotal.WithLabelValues(promLabelValues...).Add(float64(w.CachedWriteTokens5m))
					}
					if w.CachedWriteTokens1h > 0 {
						p.CacheWriteInputTokens1hTotal.WithLabelValues(promLabelValues...).Add(float64(w.CachedWriteTokens1h))
					}
				}
			}
		}
	}()

	return result, bifrostErr, nil
}

// HTTPMiddleware wraps a FastHTTP handler to collect Prometheus metrics.
// It tracks:
//   - Total number of requests
//   - Request duration
//   - Request and response sizes
//   - HTTP status codes
//   - Bifrost upstream requests and errors
func (p *PrometheusPlugin) HTTPMiddleware(handler fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		start := time.Now()

		// Collect request metrics and headers
		promKeyValues := collectPrometheusKeyValues(ctx)
		reqSize := float64(ctx.Request.Header.ContentLength())

		// Process the request
		handler(ctx)

		// Record metrics after request completion
		duration := time.Since(start).Seconds()
		status := strconv.Itoa(ctx.Response.StatusCode())
		respSize := float64(ctx.Response.Header.ContentLength())

		// Add status to the label values
		promKeyValues["status"] = status

		// Get label values in the correct order
		promLabelValues := getPrometheusLabelValues(append([]string{"path", "method", "status"}, p.customLabels...), promKeyValues)

		// Record all metrics with prometheus labels
		p.HTTPRequestsTotal.WithLabelValues(promLabelValues...).Inc()
		p.HTTPRequestDuration.WithLabelValues(promLabelValues...).Observe(duration)
		if reqSize >= 0 {
			safeObserve(p.HTTPRequestSizeBytes, reqSize, promLabelValues...)
		}
		if respSize >= 0 {
			safeObserve(p.HTTPResponseSizeBytes, respSize, promLabelValues...)
		}
	}
}

// EnablePushGateway starts pushing metrics to a Prometheus Push Gateway.
// If push gateway is already active, it stops the existing one first.
func (p *PrometheusPlugin) EnablePushGateway(config *PushGatewayConfig) error {
	if config == nil || config.PushGatewayURL.GetValue() == "" {
		return fmt.Errorf("push_gateway_url is required")
	}

	// Stop existing push gateway if running
	p.DisablePushGateway()

	// Apply defaults
	if config.JobName == "" {
		config.JobName = "bifrost"
	}
	if config.PushInterval <= 0 {
		config.PushInterval = 15
	}
	if config.InstanceID == "" {
		hostname, err := os.Hostname()
		if err != nil {
			config.InstanceID = "unknown"
		} else {
			config.InstanceID = hostname
		}
	}

	target := &pushTarget{
		url:     pushGatewayURL(config.PushGatewayURL.GetValue(), config.JobName, config.InstanceID),
		timeout: max(time.Duration(config.PushInterval)*time.Second, minPushTimeout),
	}
	if config.BasicAuth != nil && config.BasicAuth.Username.IsSet() && config.BasicAuth.Password.IsSet() {
		target.basicAuth = true
		target.username, target.password = config.BasicAuth.Username.GetValue(), config.BasicAuth.Password.GetValue()
	}

	ctx, cancel := context.WithCancel(context.Background())

	p.pushMu.Lock()
	p.pushConfig = config
	p.pushTarget = target
	p.pushCtx = ctx
	p.pushCancel = cancel
	p.pushActive = true
	p.pushWg.Add(1)
	p.pushMu.Unlock()

	go p.pushLoop()

	p.logger.Info("push gateway started, pushing to %s every %d seconds",
		config.PushGatewayURL.GetValue(), config.PushInterval)

	return nil
}

// DisablePushGateway stops the push gateway loop if active
func (p *PrometheusPlugin) DisablePushGateway() {
	p.pushMu.Lock()
	if !p.pushActive {
		p.pushMu.Unlock()
		return
	}
	p.pushActive = false
	p.pushCancel()
	p.pushMu.Unlock()

	p.pushWg.Wait()
	p.logger.Info("push gateway stopped")
}

// GetPushGatewayConfig returns the current push gateway configuration
func (p *PrometheusPlugin) GetPushGatewayConfig() *PushGatewayConfig {
	p.pushMu.RLock()
	defer p.pushMu.RUnlock()
	return p.pushConfig
}

// IsPushGatewayRunning returns whether the push gateway loop is active
func (p *PrometheusPlugin) IsPushGatewayRunning() bool {
	p.pushMu.RLock()
	defer p.pushMu.RUnlock()
	return p.pushActive
}

// pushLoop periodically pushes metrics to the Push Gateway
func (p *PrometheusPlugin) pushLoop() {
	defer p.pushWg.Done()

	p.pushMu.RLock()
	interval := p.pushConfig.PushInterval
	p.pushMu.RUnlock()

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	// Initial push
	p.doPush(p.pushCtx)

	for {
		select {
		case <-p.pushCtx.Done():
			// Final push before shutdown. pushCtx is done, so it gets a context of its own.
			p.logger.Info("push gateway shutting down, performing final push")
			p.doPush(context.Background())
			return
		case <-ticker.C:
			p.doPush(p.pushCtx)
		}
	}
}

// doPush performs a single push to the Push Gateway
func (p *PrometheusPlugin) doPush(ctx context.Context) {
	p.pushMu.RLock()
	target := p.pushTarget
	p.pushMu.RUnlock()

	if target == nil {
		return
	}

	if err := p.push(ctx, target); err != nil {
		p.logger.Error("failed to push metrics to push gateway: %v", err)
	}
}

// minPushTimeout is the shortest deadline a push gets, whatever the push interval.
const minPushTimeout = 30 * time.Second

// pushTarget is where one push is sent and how long it may take.
type pushTarget struct {
	url                string
	basicAuth          bool
	username, password string
	timeout            time.Duration
}

// pushGatewayURL is the Push Gateway URL that replaces the metrics of one job and instance. A
// value with a slash, or an empty one, is base64-encoded, as client_golang's pusher encodes it.
func pushGatewayURL(base, job, instance string) string {
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	pair := func(name, value string) string {
		switch {
		case value == "":
			return name + "@base64/="
		case strings.Contains(value, "/"):
			return name + "@base64/" + base64.RawURLEncoding.EncodeToString([]byte(value))
		}
		return name + "/" + url.QueryEscape(value)
	}
	return strings.TrimSuffix(base, "/") + "/metrics/" + pair("job", job) + "/" + pair("instance", instance)
}

// push sends the plugin's metrics to the Push Gateway as gzip-compressed text, streamed, so the
// payload is never held whole in memory. The Go and process collectors are not pushed. Text, not
// protobuf: the gateway keeps only the last protobuf message of a family, and a streamed family
// spans several. A 307 or 308 answer is followed with a new stream. ctx ends a push in flight.
func (p *PrometheusPlugin) push(ctx context.Context, target *pushTarget) error {
	ctx, cancel := context.WithTimeout(ctx, target.timeout)
	defer cancel()
	format := expfmt.NewFormat(expfmt.TypeTextPlain)
	var bodies []*io.PipeReader
	defer func() {
		for _, pr := range bodies {
			pr.Close() // ends the encoder if the request stopped reading
		}
	}()
	// body starts one stream of the payload; the client asks for another when it is redirected.
	body := func() (io.ReadCloser, error) {
		var mfs []*dto.MetricFamily
		if p.scrapeFamilies == nil { // a caller's registry is gathered whole, as a scrape of it is
			var err error
			if mfs, err = p.registry.Gather(); err != nil {
				return nil, err
			}
		}
		pr, pw := io.Pipe()
		bodies = append(bodies, pr)
		go func() {
			_, err := encodeMetrics(pw, mfs, p.scrapeFamilies, format, true)
			_ = pw.CloseWithError(err) // nil ends the body normally
		}()
		return pr, nil
	}
	first, err := body()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.url, first)
	if err != nil {
		return err
	}
	req.GetBody = body
	req.Header.Set("Content-Type", string(format))
	req.Header.Set("Content-Encoding", "gzip")
	if target.basicAuth {
		req.SetBasicAuth(target.username, target.password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Depending on its version and configuration, the gateway answers 200 or 202.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("unexpected status code %d while pushing to %s: %s", resp.StatusCode, target.url, body)
	}
	return nil
}

func (p *PrometheusPlugin) Cleanup() error {
	p.cleanupOnce.Do(func() {
		// Order matters. Observations are refused first, so a settlement that starts later knows it
		// can no longer trust an unchanged deletion count; then the subscriber goes; then the
		// callbacks it had already handed out and the accepted observations, detached and
		// synchronous, finish and queue what they owe; then the worker stops and drains, and a last
		// drain closes the queue. Nothing queues after that without being deleted inline.
		p.refuseObservations()
		if p.virtualKeyUnsubscribe != nil {
			p.virtualKeyUnsubscribe()
		}
		p.inflight.Wait()
		if p.virtualKeyDeleteStop != nil {
			close(p.virtualKeyDeleteStop)
			p.virtualKeyDeleteWG.Wait()
			p.closeVirtualKeyDeletes()
			p.sweepDeletedVirtualKeyMetrics()
		}
		if p.overheadSweepTicker != nil {
			p.overheadSweepTicker.Stop()
			close(p.overheadSweepStop)
			p.overheadSweepWG.Wait()
		}
	})
	// The final push must see the registry after queued deletions have drained.
	p.DisablePushGateway()
	return nil
}
