// Package otel is OpenTelemetry plugin for Bifrost
package otel

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/overhead"
	"go.opentelemetry.io/otel/attribute"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
)

// logger is the logger for the OTEL plugin
var logger schemas.Logger

// OTELResponseAttributesEnvKey is the environment variable key for the OTEL resource attributes
// We check if this is present in the environment variables and if so, we will use it to set the attributes for all spans at the resource level
const OTELResponseAttributesEnvKey = "OTEL_RESOURCE_ATTRIBUTES"

const PluginName = "otel"

// TraceType is the type of trace to use for the OTEL collector
type TraceType string

// TraceTypeGenAIExtension is the type of trace to use for the OTEL collector
const TraceTypeGenAIExtension TraceType = "genai_extension"

// Protocol is the protocol to use for the OTEL collector
type Protocol string

const (
	ProtocolHTTP Protocol = "http" // default
	ProtocolGRPC Protocol = "grpc"
)

const (
	// DefaultExportTimeout bounds a single trace export when export_timeout is unset.
	// Kept short deliberately: traces are best-effort telemetry, and a slow export
	// holds a goroutine plus a full trace snapshot for its whole duration.
	DefaultExportTimeout = 5 * time.Second
	// MaxExportTimeout caps what an operator may configure.
	MaxExportTimeout = 60 * time.Second

	// breakerFailureThreshold is how many consecutive export failures open the circuit.
	breakerFailureThreshold = 5
	// breakerCooldown is how long exports stay suppressed once the circuit is open.
	breakerCooldown = 30 * time.Second

	// exportLogThrottle limits how often repeated export failures are logged. A failing
	// collector fails once per request; logging each one makes the logging itself a load
	// source on top of the outage.
	exportLogThrottle = 500
)

// PluginSpanFilter, its mode type, and the include/exclude constants are shared across
// all observability connectors and live in core/schemas. They are re-exported here as
// aliases so existing OTEL config parsing, tests, and the UI keep their import paths.
type (
	PluginSpanFilterMode = schemas.PluginSpanFilterMode
	PluginSpanFilter     = schemas.PluginSpanFilter
)

const (
	PluginSpanFilterModeInclude = schemas.PluginSpanFilterModeInclude
	PluginSpanFilterModeExclude = schemas.PluginSpanFilterModeExclude
)

// Profile is a single OTEL export target: a collector endpoint and an optional
// metrics-push destination. A Config holds one or more profiles; each profile gets
// its own trace client and (when enabled) metrics exporter at runtime.
//
// Headers are plain strings using the "env.VAR_NAME" convention; they are resolved
// against the environment at Init time via injectEnvToHeaders.
type Profile struct {
	// Enabled gates whether this profile exports anything. The plugin itself is always on;
	// a disabled profile builds no trace client or metrics exporter, so no traces/metrics
	// are sent for it. Defaults to true when omitted.
	Enabled bool `json:"enabled"`

	// TracesEnabled gates trace export. When false, no trace client is built and
	// CollectorURL is not required: a metrics-only profile. Defaults to true when omitted.
	TracesEnabled bool `json:"traces_enabled"`

	ServiceName    string             `json:"service_name"`
	CollectorURL   *schemas.SecretVar `json:"collector_url"`
	Headers        map[string]string  `json:"headers,omitempty"`         // Shared between traces and metrics endpoints
	TraceHeaders   map[string]string  `json:"trace_headers,omitempty"`   // Traces only headers
	MetricsHeaders map[string]string  `json:"metrics_headers,omitempty"` // Metrics only headers
	TraceType      TraceType          `json:"trace_type"`
	Protocol       Protocol           `json:"protocol"`
	TLSCACert      string             `json:"tls_ca_cert,omitempty"`
	Insecure       bool               `json:"insecure"` // Skip TLS when true; ignored if TLSCACert is set. Defaults to true when omitted.

	// ExportTimeout bounds a single trace export, in seconds (default 5, max 60). When set,
	// it also bounds an HTTP metrics export including retries, which otherwise has 10 seconds.
	// For traces it is the only deadline on the export: the caller passes context.Background(),
	// and a gRPC export otherwise has no timeout at all, so an endpoint that completes
	// a TCP handshake but never replies would block forever.
	ExportTimeout int `json:"export_timeout,omitempty"`

	// Metrics push configuration
	MetricsEnabled      bool               `json:"metrics_enabled"`
	MetricsEndpoint     *schemas.SecretVar `json:"metrics_endpoint,omitempty"`
	MetricsPushInterval int                `json:"metrics_push_interval,omitempty"` // in seconds, default 15
	// Max data points per metrics export request; 0 sets no profile limit.
	MetricsMaxExportBatchSize int `json:"metrics_max_export_batch_size,omitempty"`

	// Exports bifrost_overhead_component_microseconds (split by overhead_component). Off by
	// default. Needs MetricsEnabled and tracing on (the breakdown comes from completed spans).
	OverheadBreakdownEnabled bool `json:"overhead_breakdown_enabled,omitempty"`

	// CustomLabels names extra metric labels, resolved per request from the x-bf-dim-*
	// dimensions or a context key of the same name. Needs MetricsEnabled.
	CustomLabels []string `json:"custom_labels,omitempty"`
	// Adds virtual_key_id and virtual_key_name to the metrics. Off by default: series then
	// grow with the number of virtual keys.
	VirtualKeyLabelsEnabled bool `json:"virtual_key_labels_enabled,omitempty"`
	// Adds user_id and user_name to the LLM metrics. Off by default: series then grow with
	// the number of users.
	UserLabelsEnabled bool `json:"user_labels_enabled,omitempty"`

	// RequestHeaders lists request-header name patterns (exact or wildcard like "x-custom-*"
	// or "*") whose captured values are attached to the root span as attributes.
	RequestHeaders []string `json:"request_headers,omitempty"`

	// DisableContentLogging controls whether message content is exported to the OTEL collector.
	// When true, only metadata (model, tokens, latency, etc.) is exported; input/output message
	// content, tool definitions, and tool call arguments/results are dropped from span attributes.
	DisableContentLogging bool `json:"disable_content_logging,omitempty"`

	ApplyTraceDimensionsToChildSpans bool `json:"apply_trace_dimensions_to_child_spans,omitempty"` // merge x-bf-dim-* onto every span; see convertTraceToResourceSpan

	// ExportRawPayloads attaches captured provider or agent bodies to operation
	// spans. Off by default; requires the corresponding raw-storage setting and
	// is suppressed by disable_content_logging.
	ExportRawPayloads bool `json:"export_raw_payloads,omitempty"`

	// ExcludedAttributes lists span-attribute names to drop before export, matched
	// exactly (e.g. "gen_ai.request.tools"). Unknown names are a no-op.
	ExcludedAttributes []string `json:"excluded_attributes,omitempty"`

	// GroupTracesBySession, when true, groups all requests sharing the same x-bf-session-id
	// header into a single OTEL trace: every span adopts a session-derived trace ID and each
	// request's root span becomes a top-level sibling under one synthetic session parent
	// (default: false). An inbound W3C traceparent always takes precedence, leaving that
	// request on its own distributed trace.
	GroupTracesBySession bool `json:"group_traces_by_session,omitempty"`

	// DisableRootSpanContent controls whether input/output message content is duplicated onto
	// the root span. The framework propagates a copy of the input/output onto the root span so
	// backends like Langfuse can show it at the trace level, but this duplicates the payload
	// already stored on the llm.call span and inflates downstream storage. When true, content
	// attributes are dropped from the root span only (child spans keep full content), so the
	// trace-level Input/Output goes empty while the generation observation retains everything.
	DisableRootSpanContent bool `json:"disable_root_span_content,omitempty"`
}

// UnmarshalJSON applies field defaults that the zero-value wouldn't capture.
// Specifically, Insecure defaults to true when the key is omitted so http://
// collectors work out-of-the-box without forcing users to set it explicitly.
func (p *Profile) UnmarshalJSON(data []byte) error {
	type alias Profile
	aux := struct {
		Enabled       *bool `json:"enabled"`
		Insecure      *bool `json:"insecure"`
		TracesEnabled *bool `json:"traces_enabled"`
		*alias
	}{
		alias: (*alias)(p),
	}
	if err := sonic.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Insecure == nil {
		p.Insecure = true
	} else {
		p.Insecure = *aux.Insecure
	}
	if aux.Enabled == nil {
		p.Enabled = true
	} else {
		p.Enabled = *aux.Enabled
	}
	// Default traces on so existing configs keep exporting spans.
	if aux.TracesEnabled == nil {
		p.TracesEnabled = true
	} else {
		p.TracesEnabled = *aux.TracesEnabled
	}
	return nil
}

// Config is the OTEL plugin configuration: a set of export profiles plus a single
// shared span filter. It accepts two JSON shapes (see UnmarshalJSON):
//   - the canonical wrapper {"profiles": [ ... ], "plugin_span_filter": { ... }}
//   - a legacy single profile object, which is normalized into a one-element Profiles slice.
type Config struct {
	Profiles []*Profile `json:"profiles"`

	// PluginSpanFilter is a single policy applied across every profile. In a legacy
	// single-object config it is read from the object; in a profiles wrapper it is read
	// from the top-level field (or hoisted from the first profile that carries one).
	PluginSpanFilter *PluginSpanFilter `json:"plugin_span_filter,omitempty"`

	// ExportOverheadSpans exports internal overhead/latency spans; nil/false drops them.
	ExportOverheadSpans *bool `json:"export_overhead_spans,omitempty"`
}

// UnmarshalJSON normalizes both supported config shapes into Profiles. A wrapper object
// (one with a "profiles" key) is read directly; any other object is treated as a single
// legacy profile, with its plugin_span_filter hoisted to the shared Config level.
func (c *Config) UnmarshalJSON(data []byte) error {
	// Canonical wrapper shape.
	if node, err := sonic.Get(data, "profiles"); err == nil && node.Exists() {
		type wrapper Config
		var w wrapper
		if err := sonic.Unmarshal(data, &w); err != nil {
			return err
		}
		*c = Config(w)
		// Allow plugin_span_filter / export_overhead_spans to live on the first profile
		// too; hoist them if the top-level field was omitted.
		if c.PluginSpanFilter == nil {
			c.PluginSpanFilter = hoistSpanFilter(data)
		}
		if c.ExportOverheadSpans == nil {
			c.ExportOverheadSpans = hoistExportOverhead(data)
		}
		return nil
	}

	// Legacy single-object shape: the whole object is one profile.
	var prof Profile
	if err := sonic.Unmarshal(data, &prof); err != nil {
		return err
	}
	c.Profiles = []*Profile{&prof}
	carrier := spanFilterFrom(data)
	c.PluginSpanFilter = carrier.PluginSpanFilter
	c.ExportOverheadSpans = carrier.ExportOverheadSpans
	return nil
}

// spanFilterCarrier captures only the span-filter fields from a config or profile object.
type spanFilterCarrier struct {
	PluginSpanFilter    *PluginSpanFilter `json:"plugin_span_filter,omitempty"`
	ExportOverheadSpans *bool             `json:"export_overhead_spans,omitempty"`
}

// spanFilterFrom extracts the top-level span-filter fields from a JSON object.
func spanFilterFrom(data []byte) spanFilterCarrier {
	var c spanFilterCarrier
	_ = sonic.Unmarshal(data, &c)
	return c
}

// hoistSpanFilter falls back to the first profile's plugin_span_filter.
func hoistSpanFilter(data []byte) *PluginSpanFilter {
	for _, p := range profileCarriers(data) {
		if p.PluginSpanFilter != nil {
			return p.PluginSpanFilter
		}
	}
	return nil
}

// hoistExportOverhead falls back to the first profile's export_overhead_spans.
func hoistExportOverhead(data []byte) *bool {
	for _, p := range profileCarriers(data) {
		if p.ExportOverheadSpans != nil {
			return p.ExportOverheadSpans
		}
	}
	return nil
}

// profileCarriers reads the span-filter fields off each profile of a wrapper-shaped config.
func profileCarriers(data []byte) []spanFilterCarrier {
	var w struct {
		Profiles []spanFilterCarrier `json:"profiles"`
	}
	if err := sonic.Unmarshal(data, &w); err != nil {
		return nil
	}
	return w.Profiles
}

// profileForStorage is the persisted form of a single profile: *SecretVar fields are
// flattened to plain strings ("env.VAR_NAME" or the literal value) for DB/config-file
// persistence.
type profileForStorage struct {
	Enabled                          bool              `json:"enabled"`
	TracesEnabled                    bool              `json:"traces_enabled"`
	ServiceName                      string            `json:"service_name"`
	CollectorURL                     string            `json:"collector_url"`
	Headers                          map[string]string `json:"headers,omitempty"`
	TraceHeaders                     map[string]string `json:"trace_headers,omitempty"`
	MetricsHeaders                   map[string]string `json:"metrics_headers,omitempty"`
	TraceType                        TraceType         `json:"trace_type"`
	Protocol                         Protocol          `json:"protocol"`
	TLSCACert                        string            `json:"tls_ca_cert,omitempty"`
	Insecure                         bool              `json:"insecure"`
	ExportTimeout                    int               `json:"export_timeout,omitempty"`
	MetricsEnabled                   bool              `json:"metrics_enabled"`
	MetricsEndpoint                  string            `json:"metrics_endpoint,omitempty"`
	MetricsPushInterval              int               `json:"metrics_push_interval,omitempty"`
	MetricsMaxExportBatchSize        int               `json:"metrics_max_export_batch_size,omitempty"`
	OverheadBreakdownEnabled         bool              `json:"overhead_breakdown_enabled,omitempty"`
	CustomLabels                     []string          `json:"custom_labels,omitempty"`
	VirtualKeyLabelsEnabled          bool              `json:"virtual_key_labels_enabled,omitempty"`
	UserLabelsEnabled                bool              `json:"user_labels_enabled,omitempty"`
	RequestHeaders                   []string          `json:"request_headers,omitempty"`
	DisableContentLogging            bool              `json:"disable_content_logging,omitempty"`
	ApplyTraceDimensionsToChildSpans bool              `json:"apply_trace_dimensions_to_child_spans,omitempty"`
	ExportRawPayloads                bool              `json:"export_raw_payloads,omitempty"`
	ExcludedAttributes               []string          `json:"excluded_attributes,omitempty"`
	GroupTracesBySession             bool              `json:"group_traces_by_session,omitempty"`
	DisableRootSpanContent           bool              `json:"disable_root_span_content,omitempty"`
}

// configForStorage is the persisted wrapper shape.
type configForStorage struct {
	Profiles            []profileForStorage `json:"profiles"`
	PluginSpanFilter    *PluginSpanFilter   `json:"plugin_span_filter,omitempty"`
	ExportOverheadSpans *bool               `json:"export_overhead_spans,omitempty"`
}

// MarshalForStorage serializes Config to JSON with *SecretVar fields as plain strings
// ("env.VAR_NAME" or the literal value) for database/config-file persistence. Output is
// always the canonical {"profiles": [...]} wrapper regardless of the input shape.
// For HTTP API responses use json.Marshal directly so clients receive full SecretVar objects.
func (c *Config) MarshalForStorage() ([]byte, error) {
	out := configForStorage{
		Profiles:            make([]profileForStorage, 0, len(c.Profiles)),
		PluginSpanFilter:    c.PluginSpanFilter,
		ExportOverheadSpans: c.ExportOverheadSpans,
	}
	for _, p := range c.Profiles {
		if p == nil {
			continue
		}
		out.Profiles = append(out.Profiles, profileForStorage{
			Enabled:                          p.Enabled,
			TracesEnabled:                    p.TracesEnabled,
			ServiceName:                      p.ServiceName,
			CollectorURL:                     schemas.SecretVarAsString(p.CollectorURL),
			Headers:                          p.Headers,
			TraceHeaders:                     p.TraceHeaders,
			MetricsHeaders:                   p.MetricsHeaders,
			TraceType:                        p.TraceType,
			Protocol:                         p.Protocol,
			TLSCACert:                        p.TLSCACert,
			Insecure:                         p.Insecure,
			ExportTimeout:                    p.ExportTimeout,
			MetricsEnabled:                   p.MetricsEnabled,
			MetricsEndpoint:                  schemas.SecretVarAsString(p.MetricsEndpoint),
			MetricsPushInterval:              p.MetricsPushInterval,
			MetricsMaxExportBatchSize:        p.MetricsMaxExportBatchSize,
			OverheadBreakdownEnabled:         p.OverheadBreakdownEnabled,
			CustomLabels:                     p.CustomLabels,
			VirtualKeyLabelsEnabled:          p.VirtualKeyLabelsEnabled,
			UserLabelsEnabled:                p.UserLabelsEnabled,
			RequestHeaders:                   p.RequestHeaders,
			DisableContentLogging:            p.DisableContentLogging,
			ApplyTraceDimensionsToChildSpans: p.ApplyTraceDimensionsToChildSpans,
			ExportRawPayloads:                p.ExportRawPayloads,
			ExcludedAttributes:               p.ExcludedAttributes,
			GroupTracesBySession:             p.GroupTracesBySession,
			DisableRootSpanContent:           p.DisableRootSpanContent,
		})
	}
	return sonic.Marshal(out)
}

// Redacted returns a copy of the config with sensitive fields redacted for API responses.
// URLs (CollectorURL, MetricsEndpoint) are not secrets and are returned unchanged so the UI
// can display and re-submit them without failing URL validation. For env var references on
// those fields, only the resolved value is hidden; the env_var name is preserved.
// Header values may carry auth tokens, so literal values are masked while "env." references
// are preserved.
func (c *Config) Redacted() *Config {
	if c == nil {
		return nil
	}
	redacted := &Config{PluginSpanFilter: c.PluginSpanFilter, ExportOverheadSpans: c.ExportOverheadSpans}
	if c.Profiles != nil {
		redacted.Profiles = make([]*Profile, 0, len(c.Profiles))
		for _, p := range c.Profiles {
			if p == nil {
				redacted.Profiles = append(redacted.Profiles, nil)
				continue
			}
			rp := *p
			rp.CollectorURL = hideResolvedEnvValue(p.CollectorURL)
			rp.MetricsEndpoint = hideResolvedEnvValue(p.MetricsEndpoint)
			rp.Headers = redactHeaderMap(p.Headers)
			rp.TraceHeaders = redactHeaderMap(p.TraceHeaders)
			rp.MetricsHeaders = redactHeaderMap(p.MetricsHeaders)
			redacted.Profiles = append(redacted.Profiles, &rp)
		}
	}
	return redacted
}

// redactHeaderValue masks a plain-string header value for API responses. "env." references
// are returned unchanged (they are not secrets), while literal values are masked using the
// same scheme as SecretVar.Redacted so the API surface stays consistent.
func redactHeaderValue(v string) string {
	if strings.HasPrefix(v, "env.") {
		return v
	}
	return schemas.SecretVarAsString(schemas.NewSecretVar(v).Redacted())
}

// redactHeaderMap redacts every value in a copy of h, returning nil for nil h.
func redactHeaderMap(h map[string]string) map[string]string {
	if h == nil {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = redactHeaderValue(v)
	}
	return out
}

// hideResolvedEnvValue returns v unchanged for literal values (URLs are not secrets).
// For env var references it replaces a resolved Val with a redaction marker so API
// consumers can tell the value exists without leaking env content. Unresolved env
// references keep an empty Val, while preserving env_var for round-trip edits.
func hideResolvedEnvValue(v *schemas.SecretVar) *schemas.SecretVar {
	if v == nil || !v.IsFromSecret() {
		return v
	}
	return v.Redacted()
}

// otelTarget is the runtime state for a single configured profile: one trace client
// plus an optional metrics exporter, along with the per-profile identity (service name)
// used when converting traces for this destination.
type otelTarget struct {
	serviceName                      string
	url                              string
	traceType                        TraceType
	client                           OtelClient
	metricsExporter                  *MetricsExporter
	requestHeaders                   []string
	disableContentLogging            bool
	applyTraceDimensionsToChildSpans bool
	exportRawPayloads                bool
	excludedAttributes               []string
	groupTracesBySession             bool
	disableRootSpanContent           bool
	overheadBreakdownEnabled         bool
	customLabels                     []string // extra metric labels, reserved names already dropped

	// exportTimeout bounds a single Emit. See Profile.ExportTimeout.
	exportTimeout time.Duration

	// Circuit breaker. A misconfigured endpoint fails identically for every trace, so
	// after breakerFailureThreshold consecutive failures the target stops dialling until
	// breakerCooldown has elapsed. Without this, a permanently wrong endpoint costs a
	// full exportTimeout on every single request forever.
	consecutiveFailures atomic.Int64
	breakerOpenUntil    atomic.Int64 // UnixNano; exports are skipped until this instant
	suppressedExports   atomic.Int64
	failedExports       atomic.Int64
}

// tripBreaker records a failed export and opens the circuit once the failure threshold
// is reached.
func (t *otelTarget) tripBreaker() {
	t.failedExports.Add(1)
	if t.consecutiveFailures.Add(1) >= breakerFailureThreshold {
		t.breakerOpenUntil.Store(time.Now().Add(breakerCooldown).UnixNano())
	}
}

// resetBreaker records a successful export, closing the circuit.
func (t *otelTarget) resetBreaker() {
	t.consecutiveFailures.Store(0)
	t.breakerOpenUntil.Store(0)
}

// breakerOpen reports whether exports to this target are currently suppressed.
// Exactly one probe is allowed through once the cooldown expires: the goroutine that
// wins the CAS pushes the window forward by another cooldown and dials for real, so
// concurrent callers and anyone arriving while that probe is in flight stay suppressed.
// The probe then resets the breaker on success or re-arms it on failure; if it somehow
// does neither, the pushed-forward window expires on its own and the next caller probes.
func (t *otelTarget) breakerOpen() bool {
	openUntil := t.breakerOpenUntil.Load()
	if openUntil == 0 {
		return false
	}
	if time.Now().UnixNano() >= openUntil {
		next := time.Now().Add(breakerCooldown).UnixNano()
		if t.breakerOpenUntil.CompareAndSwap(openUntil, next) {
			return false
		}
	}
	t.suppressedExports.Add(1)
	return true
}

// OtelPlugin is the plugin for OpenTelemetry.
// It implements the ObservabilityPlugin interface to receive completed traces
// from the tracing middleware and forward them to one or more OTEL collectors.
type OtelPlugin struct {
	ctx    context.Context
	cancel context.CancelFunc

	// targets holds one runtime per configured profile. Each completed trace is exported
	// to every target's collector, and metrics are recorded against every target's exporter.
	targets []*otelTarget

	bifrostVersion string

	attributesFromEnvironment []*commonpb.KeyValue
	instanceAttrs             []*commonpb.KeyValue // machine ID + pod labels, added only to root spans

	pricingManager *modelcatalog.ModelCatalog

	pluginSpanFilter    *PluginSpanFilter
	exportOverheadSpans bool

	customLabelKeys []string // union of every target's custom labels, bridged onto the trace in PostLLMHook
}

// Init function for the OTEL plugin
func Init(ctx context.Context, config *Config, _logger schemas.Logger, pricingManager *modelcatalog.ModelCatalog, bifrostVersion string) (*OtelPlugin, error) {
	if config == nil {
		return nil, fmt.Errorf("config is required")
	}
	logger = _logger
	if pricingManager == nil {
		logger.Warn("otel plugin requires model catalog to calculate cost, all cost calculations will be skipped.")
	}
	if len(config.Profiles) == 0 {
		return nil, fmt.Errorf("at least one otel profile is required")
	}
	if err := config.PluginSpanFilter.Validate(); err != nil {
		return nil, err
	}
	// Loading attributes from environment
	attributesFromEnvironment := make([]*commonpb.KeyValue, 0)
	if attributes, ok := os.LookupEnv(OTELResponseAttributesEnvKey); ok {
		// We will split the attributes by , and then split each attribute by =
		for attribute := range strings.SplitSeq(attributes, ",") {
			attributeParts := strings.Split(strings.TrimSpace(attribute), "=")
			if len(attributeParts) == 2 {
				attributesFromEnvironment = append(attributesFromEnvironment, kvStr(strings.TrimSpace(attributeParts[0]), strings.TrimSpace(attributeParts[1])))
			}
		}
	}

	// Build instance-level attrs (machine ID + pod labels) — added only to root spans
	instanceAttrs := make([]*commonpb.KeyValue, 0)
	if hostname, herr := os.Hostname(); herr == nil && hostname != "" {
		instanceAttrs = append(instanceAttrs, kvStr("service.instance.id", hostname))
	}
	if podName := firstNonEmpty(os.Getenv("MY_POD_NAME"), os.Getenv("POD_NAME")); podName != "" {
		instanceAttrs = append(instanceAttrs, kvStr("k8s.pod.name", podName))
	}
	if podNamespace := firstNonEmpty(os.Getenv("MY_POD_NAMESPACE"), os.Getenv("POD_NAMESPACE"), os.Getenv("NAMESPACE")); podNamespace != "" {
		instanceAttrs = append(instanceAttrs, kvStr("k8s.namespace.name", podNamespace))
	}
	if nodeName := firstNonEmpty(os.Getenv("MY_NODE_NAME"), os.Getenv("NODE_NAME")); nodeName != "" {
		instanceAttrs = append(instanceAttrs, kvStr("k8s.node.name", nodeName))
	}
	// Preparing the plugin
	p := &OtelPlugin{
		pricingManager:            pricingManager,
		bifrostVersion:            bifrostVersion,
		attributesFromEnvironment: attributesFromEnvironment,
		instanceAttrs:             instanceAttrs,
		pluginSpanFilter:          config.PluginSpanFilter,
		exportOverheadSpans:       config.ExportOverheadSpans != nil && *config.ExportOverheadSpans,
	}
	p.ctx, p.cancel = context.WithCancel(ctx)

	for i, profile := range config.Profiles {
		// A disabled profile exports nothing — skip building its client/exporter entirely.
		if profile != nil && !profile.Enabled {
			logger.Info("OTEL profile %d is disabled, skipping", i)
			continue
		}
		target, err := p.buildTarget(i, profile)
		if err != nil {
			// Tear down any targets already initialized so we don't leak clients/exporters.
			_ = p.Cleanup()
			return nil, err
		}
		p.targets = append(p.targets, target)
		for _, label := range target.customLabels {
			if !slices.Contains(p.customLabelKeys, label) {
				p.customLabelKeys = append(p.customLabelKeys, label)
			}
		}
	}

	return p, nil
}

// buildTarget constructs the runtime for a single profile: it resolves headers, validates
// the protocol, opens the trace client, and (when enabled) starts the metrics exporter.
func (p *OtelPlugin) buildTarget(index int, profile *Profile) (*otelTarget, error) {
	if profile == nil {
		return nil, fmt.Errorf("profile %d is nil", index)
	}

	serviceName := profile.ServiceName
	if serviceName == "" {
		serviceName = "bifrost"
	}

	// Both traces and metrics dial with this protocol, so validate it once. A profile
	// with neither enabled is a no-op, so skip the check.
	if profile.TracesEnabled || profile.MetricsEnabled {
		switch profile.Protocol {
		case ProtocolGRPC, ProtocolHTTP:
		default:
			return nil, fmt.Errorf("profile %d: invalid protocol type %q", index, profile.Protocol)
		}
	}

	// Common headers go to both endpoints; per-signal headers override on collision.
	var (
		traceHeaders   map[string]string
		metricsHeaders map[string]string
		err            error
	)
	if profile.TracesEnabled {
		traceHeaders, err = mergedResolvedHeaders(profile.Headers, profile.TraceHeaders)
		if err != nil {
			return nil, fmt.Errorf("profile %d: %w", index, err)
		}
	}
	if profile.MetricsEnabled {
		metricsHeaders, err = mergedResolvedHeaders(profile.Headers, profile.MetricsHeaders)
		if err != nil {
			return nil, fmt.Errorf("profile %d: %w", index, err)
		}
	}

	exportTimeout, err := resolveExportTimeout(profile.ExportTimeout)
	if err != nil {
		return nil, fmt.Errorf("profile %d: %w", index, err)
	}
	if profile.MetricsMaxExportBatchSize < 0 {
		return nil, fmt.Errorf("profile %d: metrics_max_export_batch_size must be 0 or greater, got %d", index, profile.MetricsMaxExportBatchSize)
	}

	// The breakdown needs the metrics exporter, built only when metrics_enabled; warn but keep the profile.
	if profile.OverheadBreakdownEnabled && !profile.MetricsEnabled {
		logger.Warn("otel profile %d: overhead_breakdown_enabled needs metrics_enabled; no overhead component metrics will be exported", index)
	}

	target := &otelTarget{
		serviceName:                      serviceName,
		traceType:                        profile.TraceType,
		requestHeaders:                   slices.Clone(profile.RequestHeaders),
		disableContentLogging:            profile.DisableContentLogging,
		applyTraceDimensionsToChildSpans: profile.ApplyTraceDimensionsToChildSpans,
		exportRawPayloads:                profile.ExportRawPayloads,
		excludedAttributes:               profile.ExcludedAttributes,
		groupTracesBySession:             profile.GroupTracesBySession,
		disableRootSpanContent:           profile.DisableRootSpanContent,
		overheadBreakdownEnabled:         profile.OverheadBreakdownEnabled,
		exportTimeout:                    exportTimeout,
	}

	// Custom labels only exist on metrics, so a profile without them keeps none.
	if profile.MetricsEnabled {
		target.customLabels = filterCustomLabels(index, profile.CustomLabels, profile.UserLabelsEnabled)
	} else if len(profile.CustomLabels) > 0 {
		logger.Warn("otel profile %d: custom_labels needs metrics_enabled; no custom labels will be exported", index)
	}

	// Build the trace client only when traces are enabled; Inject skips a nil client.
	if profile.TracesEnabled {
		if profile.CollectorURL == nil || profile.CollectorURL.GetValue() == "" {
			return nil, fmt.Errorf("profile %d: collector url is required when traces_enabled is true", index)
		}
		url := profile.CollectorURL.GetValue()
		target.url = url
		switch profile.Protocol {
		case ProtocolGRPC:
			// gRPC has no client-side timeout of its own; the per-export context deadline
			// applied in Inject is what bounds it.
			target.client, err = NewOtelClientGRPC(url, traceHeaders, profile.TLSCACert, profile.Insecure)
		case ProtocolHTTP:
			target.client, err = NewOtelClientHTTP(url, traceHeaders, profile.TLSCACert, profile.Insecure, exportTimeout)
		}
		if err != nil {
			return nil, fmt.Errorf("profile %d: %w", index, err)
		}
	}

	// Initialize metrics exporter if enabled
	if profile.MetricsEnabled {
		if profile.MetricsEndpoint.GetValue() == "" {
			if target.client != nil {
				target.client.Close()
			}
			return nil, fmt.Errorf("profile %d: metrics_endpoint is required when metrics_enabled is true", index)
		}
		pushInterval := profile.MetricsPushInterval
		if pushInterval <= 0 {
			pushInterval = 15 // default 15 seconds
		} else if pushInterval > 300 {
			if target.client != nil {
				target.client.Close()
			}
			return nil, fmt.Errorf("profile %d: metrics_push_interval must be between 1 and 300 seconds, got %d", index, pushInterval)
		}
		metricsConfig := &MetricsConfig{
			ServiceName:        serviceName,
			Endpoint:           profile.MetricsEndpoint.GetValue(),
			Headers:            metricsHeaders,
			Protocol:           profile.Protocol,
			TLSCACert:          profile.TLSCACert,
			Insecure:           profile.Insecure,
			PushInterval:       pushInterval,
			MaxExportBatchSize: profile.MetricsMaxExportBatchSize,

			VirtualKeyLabels: profile.VirtualKeyLabelsEnabled,
			UserLabels:       profile.UserLabelsEnabled,
		}
		// exportTimeout falls back to the trace default; metrics keep their own when unset.
		if profile.ExportTimeout > 0 {
			metricsConfig.ExportTimeout = exportTimeout
		}
		target.metricsExporter, err = NewMetricsExporter(p.ctx, metricsConfig)
		if err != nil {
			// Clean up trace client if metrics exporter fails
			if target.client != nil {
				target.client.Close()
			}
			return nil, fmt.Errorf("profile %d: failed to initialize metrics exporter: %w", index, err)
		}
		if target.client != nil {
			if err := target.metricsExporter.registerTraceExportMetrics(target, index); err != nil {
				_ = target.metricsExporter.Shutdown(context.Background())
				_ = target.client.Close()
				return nil, fmt.Errorf("profile %d: failed to register trace export metrics: %w", index, err)
			}
		}
		logger.Info("OTEL metrics push enabled for profile %d, pushing to %s every %d seconds", index, profile.MetricsEndpoint.GetValue(), pushInterval)
	}

	return target, nil
}

// mergedResolvedHeaders overlays overlay onto common (overlay wins) and resolves "env."
// references. Inputs are not mutated.
func mergedResolvedHeaders(common, overlay map[string]string) (map[string]string, error) {
	merged := make(map[string]string, len(common)+len(overlay))
	maps.Copy(merged, common)
	maps.Copy(merged, overlay)
	if err := injectEnvToHeaders(merged); err != nil {
		return nil, err
	}
	return merged, nil
}

// resolveExportTimeout validates a configured export_timeout (in seconds) and returns
// the duration to use, falling back to DefaultExportTimeout when unset.
func resolveExportTimeout(seconds int) (time.Duration, error) {
	if seconds == 0 {
		return DefaultExportTimeout, nil
	}
	if seconds < 0 || time.Duration(seconds)*time.Second > MaxExportTimeout {
		return 0, fmt.Errorf("export_timeout must be between 1 and %d seconds, got %d", int(MaxExportTimeout/time.Second), seconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// GetName function for the OTEL plugin
func (p *OtelPlugin) GetName() string {
	return PluginName
}

// MarshalConfigForStorage implements schemas.ConfigMarshallerPlugin.
func (p *OtelPlugin) MarshalConfigForStorage(raw map[string]any) (map[string]any, error) {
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
func (p *OtelPlugin) RedactConfig(raw map[string]any) (map[string]any, error) {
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
func (*OtelPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook is not used for this plugin
func (p *OtelPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPostHook is not used for this plugin
func (p *OtelPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return nil
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (p *OtelPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes through streaming chunks unchanged
func (p *OtelPlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// PreRequestHook implements schemas.LLMPlugin (no-op — required for plugin indexing).
func (p *OtelPlugin) PreRequestHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) error {
	return nil
}

// PreLLMHook is a no-op - tracing is handled via the Inject method.
// The OTEL plugin receives completed traces from TracingMiddleware.
func (p *OtelPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// exportsContent reports whether any profile exports message content on its spans.
func (p *OtelPlugin) exportsContent() bool {
	for _, t := range p.targets {
		if t.client != nil && !t.disableContentLogging {
			return true
		}
	}
	return false
}

// isTextOutputStream reports whether a request streams output that its span carries as
// text. Audio and image streams are left out: accumulating them would hold their bytes
// for a span that never shows them.
func isTextOutputStream(requestType schemas.RequestType) bool {
	switch requestType {
	case schemas.ChatCompletionStreamRequest, schemas.TextCompletionStreamRequest,
		schemas.ResponsesStreamRequest, schemas.ResponsesRetrieveStreamRequest:
		return true
	}
	return false
}

// accumulateStreamOutput feeds a stream chunk to the tracer's accumulator, which puts the
// whole reply on the LLM span when the stream ends. The accumulator is shared and keeps
// each chunk once, so other plugins may feed it too. It is not cleaned up here, since
// plugins whose hooks run after this one still read it: the tracer releases it once the
// span is complete. A stream without an open LLM span, such as a cache hit, has nothing
// to put the reply on and nothing to release it, so it is not accumulated.
func (p *OtelPlugin) accumulateStreamOutput(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	if ctx == nil || (resp == nil && bifrostErr == nil) || !p.exportsContent() {
		return
	}
	requestType, _, _, _ := bifrost.GetResponseFields(resp, bifrostErr)
	if !isTextOutputStream(requestType) {
		return
	}
	tracer, traceID, err := bifrost.GetTracerFromContext(ctx)
	if err != nil || tracer.GetDeferredSpanID(traceID) == "" {
		return
	}
	isFinalChunk := bifrost.IsFinalChunk(ctx) || (resp == nil && bifrostErr != nil)
	tracer.ProcessStreamingChunk(ctx, traceID, isFinalChunk, resp, bifrostErr)
}

// PostLLMHook accumulates streamed output for the LLM span and records the cache-hit
// metric. Every other metric is derived from the
// completed trace in recordMetricsFromTrace, but semantic-cache hits short-circuit the
// request in a PreHook before any llm.call span exists, so the cache signal never reaches
// a span. We therefore read cache metadata through the compatibility response field here, mirroring how the
// Prometheus telemetry plugin and the Datadog plugin emit this metric.
//
// This is the ONLY place RecordCacheHit is called — do not also emit it from
// recordMetricsFromTrace, or cache hits will double-count.
func (p *OtelPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.accumulateStreamOutput(ctx, resp, bifrostErr)
	// Once per request, not per stream chunk: the final (or only) call, or any error.
	if len(p.customLabelKeys) > 0 && ctx != nil {
		requestType, _, _, _ := bifrost.GetResponseFields(resp, bifrostErr)
		isFinalChunk, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool)
		if bifrostErr != nil || !bifrost.IsStreamRequestType(requestType) || isFinalChunk {
			p.bridgeCustomLabels(ctx)
		}
	}
	if resp == nil || !p.anyMetricsEnabled() {
		return resp, bifrostErr, nil
	}
	extra := resp.GetExtraFields()
	if extra == nil || extra.CacheDebug == nil || !extra.CacheDebug.CacheHit {
		return resp, bifrostErr, nil
	}

	cacheType := "unknown"
	if extra.CacheDebug.HitType != nil && *extra.CacheDebug.HitType != "" {
		cacheType = *extra.CacheDebug.HitType
	}

	// Same dimensions as the trace-derived metrics (so the cache-hit counter shares labels
	// with every other bifrost_* OTEL metric), but sourced from context — a short-circuited
	// cache hit has no span to read.
	// Built per target: each profile applies its own label settings and custom labels.
	for _, t := range p.targets {
		m := t.metricsExporter
		if m == nil {
			continue
		}
		attrs := m.userAttrs(m.labels(buildContextAttrs(ctx, resp, bifrostErr)),
			bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserID), bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserName))
		attrs = append(attrs, attribute.String("cache_type", cacheType))
		if len(t.customLabels) > 0 {
			attrs = append(attrs, customLabelAttrsFromContext(ctx, t.customLabels)...)
		}
		m.RecordCacheHit(ctx, attrs...)
	}

	return resp, bifrostErr, nil
}

// filterCustomLabels drops empty, duplicate and reserved names from a profile's custom_labels.
// The user label names are reserved only for a profile that emits them.
func filterCustomLabels(index int, labels []string, userLabels bool) []string {
	var userNames []string
	if userLabels {
		userNames = userLabelNames
	}
	kept, ignored := schemas.FilterCustomLabels(labels, reservedMetricLabels, userNames)
	for _, label := range ignored {
		logger.Info("otel profile %d: custom label %s is already a default label, it will be ignored", index, label)
	}
	return kept
}

// customLabelAttrs resolves labels from the trace's dimensions. An absent label is
// emitted empty so every datapoint of a metric carries the same label set.
func customLabelAttrs(trace *schemas.Trace, labels []string) []attribute.KeyValue {
	if trace == nil || len(labels) == 0 {
		return nil
	}
	dims := schemas.TraceDimensions(trace.Attributes)
	out := make([]attribute.KeyValue, len(labels))
	for i, label := range labels {
		out[i] = attribute.String(label, dims[label])
	}
	return out
}

// customLabelAttrsFromContext is customLabelAttrs for metrics recorded from the request
// context rather than a completed trace.
func customLabelAttrsFromContext(ctx *schemas.BifrostContext, labels []string) []attribute.KeyValue {
	out := make([]attribute.KeyValue, len(labels))
	dims := schemas.ContextDimensions(ctx)
	for i, label := range labels {
		value, _ := schemas.CustomLabelValue(ctx, dims, label)
		out[i] = attribute.String(label, value)
	}
	return out
}

// bridgeCustomLabels copies the custom labels found on the request context onto the
// trace's dimensions. Metrics are recorded in Inject from the completed trace, after the
// request context is gone, so a value a plugin set as a context key has to ride the trace.
func (p *OtelPlugin) bridgeCustomLabels(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	dims := schemas.ContextDimensions(ctx)
	var added map[string]string
	for _, label := range p.customLabelKeys {
		if value, _ := schemas.CustomLabelValue(ctx, dims, label); value != "" {
			if added == nil {
				added = make(map[string]string, len(p.customLabelKeys))
			}
			added[label] = value
		}
	}
	if added == nil {
		return
	}
	tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if tracer == nil || traceID == "" {
		return
	}
	tracer.MergeTraceDimensions(traceID, added)
}

// anyMetricsEnabled reports whether at least one profile has a metrics exporter running.
func (p *OtelPlugin) anyMetricsEnabled() bool {
	for _, t := range p.targets {
		if t.metricsExporter != nil {
			return true
		}
	}
	return false
}

// RecordHTTPMetrics records HTTP-layer metrics (request count, duration, request/response
// sizes) against every profile's metrics exporter. The HTTP transport's middleware calls
// this once per completed request; it is a no-op when no profile has metrics enabled.
// Non-positive sizes are skipped (fasthttp reports -1 when Content-Length is unknown).
func (p *OtelPlugin) RecordHTTPMetrics(ctx context.Context, path, method, status string, durationSeconds, requestSizeBytes, responseSizeBytes float64) {
	if !p.anyMetricsEnabled() {
		return
	}
	attrs := BuildHTTPAttributes(path, method, status)
	for _, t := range p.targets {
		if t.metricsExporter == nil {
			continue
		}
		t.metricsExporter.RecordHTTPRequest(ctx, attrs...)
		t.metricsExporter.RecordHTTPRequestDuration(ctx, durationSeconds, attrs...)
		if requestSizeBytes > 0 {
			t.metricsExporter.RecordHTTPRequestSize(ctx, requestSizeBytes, attrs...)
		}
		if responseSizeBytes > 0 {
			t.metricsExporter.RecordHTTPResponseSize(ctx, responseSizeBytes, attrs...)
		}
	}
}

// Inject receives a completed trace and sends it to the OTEL collector.
// Implements schemas.ObservabilityPlugin interface.
// This method is called asynchronously by TracingMiddleware after the response
// has been written to the client.
// ConsumesOverheadSpans opts into the internal breakdown spans (schemas.OverheadSpanConsumer)
// when any profile enables the histogram, so recordMetricsFromTrace can decompose overhead.
// Independent of trace export, which still drops those spans per export_overhead_spans.
func (p *OtelPlugin) ConsumesOverheadSpans() bool {
	for _, t := range p.targets {
		if t.overheadBreakdownEnabled {
			return true
		}
	}
	return false
}

// ConsumesRawPayloads opts in when any profile exports raw bodies.
// stripExcludedFromResourceSpan drops denied attributes from converted spans,
// matched exactly against the exported key.
func stripExcludedFromResourceSpan(rs *ResourceSpan, excluded []string) {
	if rs == nil || len(excluded) == 0 {
		return
	}
	denied := make(map[string]struct{}, len(excluded))
	for _, k := range excluded {
		if k != "" {
			denied[k] = struct{}{}
		}
	}
	if len(denied) == 0 {
		return
	}
	for _, ss := range rs.ScopeSpans {
		for _, span := range ss.Spans {
			if span == nil || len(span.Attributes) == 0 {
				continue
			}
			kept := span.Attributes[:0]
			for _, kv := range span.Attributes {
				if _, bad := denied[kv.GetKey()]; bad {
					continue
				}
				kept = append(kept, kv)
			}
			span.Attributes = kept
		}
	}
}

func (p *OtelPlugin) ConsumesRawPayloads() bool {
	for _, t := range p.targets {
		// Raw bodies ride spans: a nil client means metrics-only, and
		// disable_content_logging drops them at conversion.
		if t.client != nil && t.exportRawPayloads && !t.disableContentLogging {
			return true
		}
	}
	return false
}

func (p *OtelPlugin) Inject(ctx context.Context, trace *schemas.Trace) error {
	if trace == nil {
		return nil
	}
	// Emit the trace to every configured profile's collector, and record metrics against
	// each profile's exporter. Conversion is per-target because the resource service name
	// differs per profile; everything else (filter, instance attrs) is shared.
	var wg sync.WaitGroup
	for _, t := range p.targets {
		wg.Add(1)
		go func(t *otelTarget) {
			defer wg.Done()
			// Metrics first: they are SDK-buffered and never touch the network here, so
			// they still get recorded even when the trace endpoint is broken.
			if t.metricsExporter != nil {
				custom := customLabelAttrs(trace, t.customLabels)
				p.recordMetricsFromTrace(ctx, t.metricsExporter, trace, t.overheadBreakdownEnabled, custom)
				p.recordMCPMetricsFromTrace(ctx, t.metricsExporter, trace, custom)
				p.recordA2AMetricsFromTrace(ctx, t.metricsExporter, trace, custom)
				p.recordRelayMetricsFromTrace(ctx, t.metricsExporter, trace, custom)
			}
			if t.client == nil || t.breakerOpen() {
				return
			}
			// Free when unconfigured: an empty list returns the trace unchanged.
			disableContent := t.disableContentLogging || schemas.ContentLoggingDisabledForTrace(trace)
			traceForTarget := schemas.StripTraceAttributes(trace, t.excludedAttributes)
			resourceSpan := p.convertTraceToResourceSpan(t.serviceName, traceForTarget, convertOptions{
				requestHeaders:                   t.requestHeaders,
				disableContentLogging:            disableContent,
				applyTraceDimensionsToChildSpans: t.applyTraceDimensionsToChildSpans,
				exportRawPayloads:                t.exportRawPayloads,
				groupTracesBySession:             t.groupTracesBySession,
				disableRootSpanContent:           t.disableRootSpanContent,
			})
			// Again after conversion: it adds root-span attributes of its own
			// (session.id, request id, instance attrs, captured headers).
			stripExcludedFromResourceSpan(resourceSpan, t.excludedAttributes)
			// The caller passes context.Background(), so this deadline is the only bound
			// on the export — and the only bound at all on the gRPC path.
			emitCtx, cancel := context.WithTimeout(ctx, t.exportTimeout)
			defer cancel()
			if err := t.client.Emit(emitCtx, []*ResourceSpan{resourceSpan}); err != nil {
				t.tripBreaker()
				if n := t.failedExports.Load(); n == 1 || n%exportLogThrottle == 0 {
					logger.Error("failed to emit trace %s to %s: %v (%d failed exports so far)", trace.TraceID, t.url, err, n)
				}
				return
			}
			t.resetBreaker()
		}(t)
	}
	wg.Wait()
	return nil
}

// ExportStats reports per-target export health: how many exports failed and how many
// were suppressed by an open circuit breaker. A rising suppressed count means the
// target's endpoint is being treated as dead — usually a misconfigured collector URL.
func (p *OtelPlugin) ExportStats() map[string]struct{ Failed, Suppressed int64 } {
	stats := make(map[string]struct{ Failed, Suppressed int64 }, len(p.targets))
	for _, t := range p.targets {
		stats[t.url] = struct{ Failed, Suppressed int64 }{
			Failed:     t.failedExports.Load(),
			Suppressed: t.suppressedExports.Load(),
		}
	}
	return stats
}

// RequestHeaderPatterns returns the deduplicated union of request-header name patterns
// across all enabled profiles. The tracing middleware uses this to capture matching
// headers onto the trace; each profile filters to its own subset at conversion time.
func (p *OtelPlugin) RequestHeaderPatterns() []string {
	seen := make(map[string]struct{})
	var patterns []string
	for _, t := range p.targets {
		for _, h := range t.requestHeaders {
			normalized := strings.ToLower(strings.TrimSpace(h))
			if normalized == "" {
				continue
			}
			if _, ok := seen[normalized]; ok {
				continue
			}
			seen[normalized] = struct{}{}
			patterns = append(patterns, normalized)
		}
	}
	return patterns
}

// Helper functions for type-safe attribute extraction from trace spans

// getStringSliceAttr reads an array-valued span attribute ([]string or []any).
func getStringSliceAttr(attrs map[string]any, key string) []string {
	if attrs == nil {
		return nil
	}
	switch v := attrs[key].(type) {
	case []string:
		return v
	case []any:
		// Preserve index so id/name arrays stay aligned; non-strings become "".
		out := make([]string, len(v))
		for i, e := range v {
			out[i], _ = e.(string)
		}
		return out
	}
	return nil
}

// entitySetFromAttrs resolves one entity dimension from span attrs: plural arrays,
// else scalar as a set of one, canonicalized.
func entitySetFromAttrs(attrs map[string]any, idsKey, namesKey, scalarIDKey, scalarNameKey string) (idsCSV, namesCSV string) {
	ids := getStringSliceAttr(attrs, idsKey)
	names := getStringSliceAttr(attrs, namesKey)
	if len(ids) == 0 {
		if id := schemas.GetStringAttr(attrs, scalarIDKey); id != "" {
			ids = []string{id}
			names = []string{schemas.GetStringAttr(attrs, scalarNameKey)}
		}
	}
	return schemas.CanonicalEntitySet(ids, names)
}

// entitySetFromContext is entitySetFromAttrs for the request context path.
func entitySetFromContext(ctx context.Context, idsKey, namesKey, scalarIDKey, scalarNameKey schemas.BifrostContextKey) (idsCSV, namesCSV string) {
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

// getFloat64AttrOK is getFloat64Attr with presence reporting. Needed where zero
// is a meaningful value distinct from "absent": an upstream total of 0 (a cache
// hit, or a request rejected before any provider call) means all of the elapsed
// time was Bifrost's, whereas a missing attribute means it was never measured.

// overheadMicrosFromTrace reads Bifrost's own cost (in microseconds) off the root
// span, where the tracer stamps it as AttrBifrostOverheadDurationMs (root duration
// minus the upstream total, in ms). Reading the stamped value rather than recomputing
// keeps the overhead metric and the span attribute in lockstep. Returns false when the
// request carried no measurement; absent must not be reported as zero overhead.
func overheadMicrosFromTrace(trace *schemas.Trace) (float64, bool) {
	if trace == nil || trace.RootSpan == nil {
		return 0, false
	}
	overheadMs, ok := schemas.GetFloat64AttrOK(trace.RootSpan.Attributes, schemas.AttrBifrostOverheadDurationMs)
	if !ok {
		return 0, false
	}
	return overheadMs * 1000.0, true
}

// buildSpanAttrs extracts metric dimension attrs from a single attempt span.
//
// Reads the typed span payload where the span carries it, falling back to the
// attribute map for spans built by paths that do not populate it. Typed reads
// cannot silently return a zero value for a mistyped or misspelled key, which is
// how gen_ai.response.service_tier went missing here for as long as it did.
func buildSpanAttrs(span *schemas.Span) []attribute.KeyValue {
	attrs := span.Attributes

	provider := schemas.GetStringAttr(attrs, schemas.AttrProviderName)
	model := schemas.GetStringAttr(attrs, schemas.AttrRequestModel)
	method := schemas.GetStringAttr(attrs, schemas.AttrLegacyRequestType)
	if llm := span.LLM; llm != nil {
		if llm.Provider != "" {
			provider = schemas.OTelProviderName(llm.Provider)
		}
		if llm.RequestModel != "" {
			model = llm.RequestModel
		}
		if llm.RequestType != "" {
			method = string(llm.RequestType)
		}
	}
	if method == "" {
		method = span.Name
	}

	e := span.Enrichment
	teamIDs, teamNames := entitySet(e, attrs, entityTeam)
	customerIDs, customerNames := entitySet(e, attrs, entityCustomer)
	buIDs, buNames := entitySet(e, attrs, entityBusinessUnit)

	alias := schemas.GetStringAttr(attrs, schemas.AttrBifrostAlias)
	if span.LLM != nil && span.LLM.Alias != "" {
		alias = span.LLM.Alias
	}
	routingEngineUsed := schemas.GetStringAttr(attrs, schemas.AttrBifrostRoutingEngineUsed)
	if e != nil && len(e.RoutingEnginesUsed) > 0 {
		routingEngineUsed = strings.Join(e.RoutingEnginesUsed, ",")
	}

	return BuildBifrostAttributes(BifrostMetricLabels{
		Provider:            provider,
		Model:               schemas.NormalizeModelName(model),
		Method:              method,
		Alias:               alias,
		App:                 enrichedStr(e, attrs, schemas.AttrBifrostApp, func(e *schemas.SpanEnrichment) string { return e.App }),
		RoutingEngineUsed:   routingEngineUsed,
		VirtualKeyID:        enrichedStr(e, attrs, schemas.AttrBifrostVirtualKeyID, func(e *schemas.SpanEnrichment) string { return e.VirtualKeyID }),
		VirtualKeyName:      enrichedStr(e, attrs, schemas.AttrBifrostVirtualKeyName, func(e *schemas.SpanEnrichment) string { return e.VirtualKeyName }),
		SelectedKeyID:       enrichedStr(e, attrs, schemas.AttrBifrostSelectedKeyID, func(e *schemas.SpanEnrichment) string { return e.SelectedKeyID }),
		SelectedKeyName:     enrichedStr(e, attrs, schemas.AttrBifrostSelectedKeyName, func(e *schemas.SpanEnrichment) string { return e.SelectedKeyName }),
		ModelRouterID:       enrichedStr(e, attrs, schemas.AttrBifrostModelRouterID, func(e *schemas.SpanEnrichment) string { return e.ModelRouterID }),
		ModelRouterName:     enrichedStr(e, attrs, schemas.AttrBifrostModelRouterName, func(e *schemas.SpanEnrichment) string { return e.ModelRouterName }),
		ComplexityTier:      enrichedStr(e, attrs, schemas.AttrBifrostComplexityTier, func(e *schemas.SpanEnrichment) string { return e.ComplexityTier }),
		ComplexityMechanism: enrichedStr(e, attrs, schemas.AttrBifrostComplexityMechanism, func(e *schemas.SpanEnrichment) string { return e.ComplexityMechanism }),
		TeamIDs:             teamIDs,
		TeamNames:           teamNames,
		CustomerIDs:         customerIDs,
		CustomerNames:       customerNames,
		BusinessUnitIDs:     buIDs,
		BusinessUnitNames:   buNames,
		ProjectID:           enrichedStr(e, attrs, schemas.AttrBifrostProjectID, func(e *schemas.SpanEnrichment) string { return e.ProjectID }),
		ProjectName:         enrichedStr(e, attrs, schemas.AttrBifrostProjectName, func(e *schemas.SpanEnrichment) string { return e.ProjectName }),
		FallbackIndex:       fallbackIndex(e, attrs),
	})
}

// spanLabels is buildSpanAttrs with the exporter's label settings applied.
func (m *MetricsExporter) spanLabels(span *schemas.Span) []attribute.KeyValue {
	e, attrs := span.Enrichment, span.Attributes
	return m.userAttrs(m.labels(buildSpanAttrs(span)),
		enrichedStr(e, attrs, schemas.AttrBifrostUserID, func(e *schemas.SpanEnrichment) string { return e.UserID }),
		enrichedStr(e, attrs, schemas.AttrBifrostUserName, func(e *schemas.SpanEnrichment) string { return e.UserName }))
}

// enrichedStr prefers the typed dimension, falling back to the attribute key.
func enrichedStr(e *schemas.SpanEnrichment, attrs map[string]any, key string, pick func(*schemas.SpanEnrichment) string) string {
	if e != nil {
		if v := pick(e); v != "" {
			return v
		}
	}
	return schemas.GetStringAttr(attrs, key)
}

func fallbackIndex(e *schemas.SpanEnrichment, attrs map[string]any) int {
	if e != nil && e.FallbackIndex != nil {
		return *e.FallbackIndex
	}
	return schemas.GetIntAttr(attrs, schemas.AttrBifrostFallbackIndex)
}

// entityKind names one of the three multi-valued governance entity sets.
type entityKind int

const (
	entityTeam entityKind = iota
	entityCustomer
	entityBusinessUnit
)

// entitySet resolves a multi-valued entity set, preferring the typed dimensions.
// A set collapses to its scalar form when only the singular dimension is present.
func entitySet(e *schemas.SpanEnrichment, attrs map[string]any, kind entityKind) (idsCSV, namesCSV string) {
	var idsKey, namesKey, scalarIDKey, scalarNameKey string
	var ids, names []string
	var scalarID, scalarName string
	switch kind {
	case entityTeam:
		idsKey, namesKey = schemas.AttrBifrostTeamIDs, schemas.AttrBifrostTeamNames
		scalarIDKey, scalarNameKey = schemas.AttrBifrostTeamID, schemas.AttrBifrostTeamName
		if e != nil {
			ids, names, scalarID, scalarName = e.TeamIDs, e.TeamNames, e.TeamID, e.TeamName
		}
	case entityCustomer:
		idsKey, namesKey = schemas.AttrBifrostCustomerIDs, schemas.AttrBifrostCustomerNames
		scalarIDKey, scalarNameKey = schemas.AttrBifrostCustomerID, schemas.AttrBifrostCustomerName
		if e != nil {
			ids, names, scalarID, scalarName = e.CustomerIDs, e.CustomerNames, e.CustomerID, e.CustomerName
		}
	case entityBusinessUnit:
		idsKey, namesKey = schemas.AttrBifrostBusinessUnitIDs, schemas.AttrBifrostBusinessUnitNames
		scalarIDKey, scalarNameKey = schemas.AttrBifrostBusinessUnitID, schemas.AttrBifrostBusinessUnitName
		if e != nil {
			ids, names, scalarID, scalarName = e.BusinessUnitIDs, e.BusinessUnitNames, e.BusinessUnitID, e.BusinessUnitName
		}
	}
	if e == nil {
		return entitySetFromAttrs(attrs, idsKey, namesKey, scalarIDKey, scalarNameKey)
	}
	if len(ids) == 0 && scalarID != "" {
		ids, names = []string{scalarID}, []string{scalarName}
	}
	return schemas.CanonicalEntitySet(ids, names)
}

// buildContextAttrs builds the same metric dimension attrs as buildSpanAttrs, but sourced
// from the request context and response instead of a completed span. Used by hook-based
// metrics (e.g. cache hits) that fire without a provider-attempt span to read from.
func buildContextAttrs(ctx context.Context, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) []attribute.KeyValue {
	requestType, provider, originalModel, resolvedModel := bifrost.GetResponseFields(resp, bifrostErr)
	// alias keeps the raw requested name, as the span path and Prometheus do.
	model := originalModel
	alias := ""
	if resolvedModel != "" {
		model = resolvedModel
		if resolvedModel != originalModel {
			alias = originalModel
		}
	}
	routingEngines, _ := ctx.Value(schemas.BifrostContextKeyRoutingEnginesUsed).([]string)
	teamIDs, teamNames := entitySetFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamIDs, schemas.BifrostContextKeyGovernanceTeamNames, schemas.BifrostContextKeyGovernanceTeamID, schemas.BifrostContextKeyGovernanceTeamName)
	customerIDs, customerNames := entitySetFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs, schemas.BifrostContextKeyGovernanceCustomerNames, schemas.BifrostContextKeyGovernanceCustomerID, schemas.BifrostContextKeyGovernanceCustomerName)
	buIDs, buNames := entitySetFromContext(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitIDs, schemas.BifrostContextKeyGovernanceBusinessUnitNames, schemas.BifrostContextKeyGovernanceBusinessUnitID, schemas.BifrostContextKeyGovernanceBusinessUnitName)
	return BuildBifrostAttributes(BifrostMetricLabels{
		Provider:            string(provider),
		Model:               schemas.NormalizeModelName(model),
		Method:              string(requestType),
		Alias:               alias,
		App:                 schemas.DetectAppFromUserAgent(bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserAgent)),
		RoutingEngineUsed:   strings.Join(routingEngines, ","),
		VirtualKeyID:        bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID),
		VirtualKeyName:      bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyName),
		SelectedKeyID:       bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyID),
		SelectedKeyName:     bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeySelectedKeyName),
		ModelRouterID:       bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyModelRouterID),
		ModelRouterName:     bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyModelRouterName),
		ComplexityTier:      bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityTier),
		ComplexityMechanism: bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceComplexityMechanism),
		TeamIDs:             teamIDs,
		TeamNames:           teamNames,
		CustomerIDs:         customerIDs,
		CustomerNames:       customerNames,
		BusinessUnitIDs:     buIDs,
		BusinessUnitNames:   buNames,
		ProjectID:           bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID),
		ProjectName:         bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectName),
		FallbackIndex:       bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex),
	})
}

// buildMCPSpanAttrs builds the duration-metric dimensions: semconv attrs + governance
// identity. error.type is appended by the caller on failure. Empty optionals skipped.
func buildMCPSpanAttrs(span *schemas.Span) []attribute.KeyValue {
	attrs := span.Attributes
	out := []attribute.KeyValue{
		attribute.String(schemas.AttrMCPMethodName, schemas.GetStringAttr(attrs, schemas.AttrMCPMethodName)),
	}
	if tool := schemas.GetStringAttr(attrs, schemas.AttrToolName); tool != "" {
		out = append(out, attribute.String(schemas.AttrToolName, tool))
	}
	if transport := schemas.GetStringAttr(attrs, schemas.AttrNetworkTransport); transport != "" {
		out = append(out, attribute.String(schemas.AttrNetworkTransport, transport))
	}
	// Governance identity: bifrost.* span attrs → flat metric label names.
	for spanKey, labelKey := range mcpGovernanceLabelMap {
		if v := schemas.GetStringAttr(attrs, spanKey); v != "" {
			out = append(out, attribute.String(labelKey, v))
		}
	}
	return out
}

// mcpGovernanceLabelMap maps bifrost.* span attr keys to the flat metric label names.
var mcpGovernanceLabelMap = map[string]string{
	schemas.AttrBifrostVirtualKeyID:     "virtual_key_id",
	schemas.AttrBifrostVirtualKeyName:   "virtual_key_name",
	schemas.AttrBifrostTeamID:           "team_id",
	schemas.AttrBifrostTeamName:         "team_name",
	schemas.AttrBifrostCustomerID:       "customer_id",
	schemas.AttrBifrostCustomerName:     "customer_name",
	schemas.AttrBifrostBusinessUnitID:   "business_unit_id",
	schemas.AttrBifrostBusinessUnitName: "business_unit_name",
	schemas.AttrBifrostProjectID:        "project_id",
	schemas.AttrBifrostProjectName:      "project_name",
}

// recordMCPMetricsFromTrace records the duration metric once per MCP client span. Called
// from Inject alongside recordMetricsFromTrace.
func (p *OtelPlugin) recordMCPMetricsFromTrace(ctx context.Context, exporter *MetricsExporter, trace *schemas.Trace, custom []attribute.KeyValue) {
	if trace == nil || exporter == nil {
		return
	}
	for _, span := range trace.Spans {
		// Both MCP kinds are client operations for mcp.client.operation.duration:
		// SpanKindMCPTool (tool calls) and SpanKindMCPClient (ping/list_tools/connect).
		if span == nil || (span.Kind != schemas.SpanKindMCPClient && span.Kind != schemas.SpanKindMCPTool) {
			continue
		}
		// Skip un-enriched spans so we never emit an empty mcp.method.name dimension.
		if schemas.GetStringAttr(span.Attributes, schemas.AttrMCPMethodName) == "" {
			continue
		}
		mcpAttrs := append(exporter.labels(buildMCPSpanAttrs(span)), custom...)
		if span.Status == schemas.SpanStatusError {
			errorType := schemas.GetStringAttr(span.Attributes, schemas.AttrErrorTypeSpec)
			if errorType == "" {
				errorType = "_OTHER"
			}
			mcpAttrs = append(mcpAttrs, attribute.String(schemas.AttrErrorTypeSpec, errorType))
		}
		// Prefer tool-execution (CallTool) latency over span wall-time (which covers PostHooks).
		// Fall back to wall-time when it's absent (e.g. the op failed before returning one).
		var durationSeconds float64
		if toolMs := schemas.GetIntAttr(span.Attributes, schemas.AttrBifrostMCPToolDurationMs); toolMs > 0 {
			durationSeconds = float64(toolMs) / 1000.0
		} else if !span.StartTime.IsZero() && !span.EndTime.IsZero() {
			durationSeconds = span.EndTime.Sub(span.StartTime).Seconds()
		}
		exporter.RecordMCPOperationDuration(ctx, durationSeconds, mcpAttrs...)
	}
}

// buildA2ASpanAttrs builds the duration-metric dimensions for one Agent
// operation span. Every sample carries the Bifrost operation name; JSON-RPC
// operations additionally carry their strict-v1 method name.
func buildA2ASpanAttrs(span *schemas.Span) []attribute.KeyValue {
	attrs := span.Attributes
	out := []attribute.KeyValue{
		attribute.String(schemas.AttrBifrostA2AOperationName, schemas.GetStringAttr(attrs, schemas.AttrBifrostA2AOperationName)),
	}
	if method := schemas.GetStringAttr(attrs, schemas.AttrA2AMethodName); method != "" {
		out = append(out, attribute.String(schemas.AttrA2AMethodName, method))
	}
	if transport := schemas.GetStringAttr(attrs, schemas.AttrBifrostA2AUpstreamTransport); transport != "" {
		out = append(out, attribute.String(schemas.AttrBifrostA2AUpstreamTransport, transport))
	}
	// Governance identity: bifrost.* span attrs → flat metric label names.
	for spanKey, labelKey := range mcpGovernanceLabelMap {
		if v := schemas.GetStringAttr(attrs, spanKey); v != "" {
			out = append(out, attribute.String(labelKey, v))
		}
	}
	return out
}

// recordA2AMetricsFromTrace records the duration metric once per A2A op span.
// Called from Inject alongside recordMCPMetricsFromTrace.
func (p *OtelPlugin) recordA2AMetricsFromTrace(ctx context.Context, exporter *MetricsExporter, trace *schemas.Trace, custom []attribute.KeyValue) {
	if trace == nil || exporter == nil {
		return
	}
	for _, span := range trace.Spans {
		if span == nil || span.Kind != schemas.SpanKindA2AOperation {
			continue
		}
		// Skip un-enriched spans so we never emit an empty operation dimension.
		if schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostA2AOperationName) == "" {
			continue
		}
		a2aAttrs := append(exporter.labels(buildA2ASpanAttrs(span)), custom...)
		if span.Status == schemas.SpanStatusError {
			errorType := schemas.GetStringAttr(span.Attributes, schemas.AttrErrorTypeSpec)
			if errorType == "" {
				errorType = "_OTHER"
			}
			a2aAttrs = append(a2aAttrs, attribute.String(schemas.AttrErrorTypeSpec, errorType))
		}
		// Prefer the gateway-measured wire latency over span wall-time (which
		// covers the PostHooks). Fall back to wall-time when it's absent.
		var durationSeconds float64
		if opMs := schemas.GetIntAttr(span.Attributes, schemas.AttrBifrostA2AOperationDurationMs); opMs > 0 {
			durationSeconds = float64(opMs) / 1000.0
		} else if !span.StartTime.IsZero() && !span.EndTime.IsZero() {
			durationSeconds = span.EndTime.Sub(span.StartTime).Seconds()
		}
		exporter.RecordA2AOperationDuration(ctx, durationSeconds, a2aAttrs...)
	}
}

// buildRelaySpanAttrs builds the metric dimensions of one relay span: the relay, the HTTP
// method and matched route, the status code, and the governance identity. The path itself is
// not a dimension, since an unmatched path is caller input of unbounded cardinality.
func buildRelaySpanAttrs(span *schemas.Span) []attribute.KeyValue {
	attrs := span.Attributes
	out := []attribute.KeyValue{
		attribute.String(schemas.AttrBifrostRelayName, schemas.GetStringAttr(attrs, schemas.AttrBifrostRelayName)),
		attribute.String(schemas.AttrHTTPRequestMethod, schemas.RelayMethodLabel(schemas.GetStringAttr(attrs, schemas.AttrHTTPRequestMethod))),
	}
	if route := schemas.GetStringAttr(attrs, schemas.AttrBifrostRelayRoutePath); route != "" {
		out = append(out, attribute.String(schemas.AttrBifrostRelayRoutePath, route))
	}
	if code := schemas.GetIntAttr(attrs, schemas.AttrHTTPResponseStatusCode); code > 0 {
		out = append(out, attribute.Int(schemas.AttrHTTPResponseStatusCode, int(code)))
	}
	for spanKey, labelKey := range mcpGovernanceLabelMap {
		if v := schemas.GetStringAttr(attrs, spanKey); v != "" {
			out = append(out, attribute.String(labelKey, v))
		}
	}
	return out
}

// recordRelayMetricsFromTrace records the duration and cost metrics once per relay span.
// Called from Inject alongside recordMCPMetricsFromTrace and recordA2AMetricsFromTrace.
func (p *OtelPlugin) recordRelayMetricsFromTrace(ctx context.Context, exporter *MetricsExporter, trace *schemas.Trace, custom []attribute.KeyValue) {
	if trace == nil || exporter == nil {
		return
	}
	for _, span := range trace.Spans {
		if span == nil || span.Kind != schemas.SpanKindRelay {
			continue
		}
		if schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostRelayName) == "" {
			continue
		}
		relayAttrs := append(exporter.labels(buildRelaySpanAttrs(span)), custom...)
		// A settled job's charge counts toward relay cost, but it is no call: no duration or overhead.
		if settled, _ := span.Attributes[schemas.AttrBifrostRelayJobSettlement].(bool); settled {
			if cost, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayCost); ok && cost > 0 {
				exporter.RecordRelayCost(ctx, cost, relayAttrs...)
			}
			continue
		}
		if span.Status == schemas.SpanStatusError {
			errorType := schemas.GetStringAttr(span.Attributes, schemas.AttrErrorTypeSpec)
			if errorType == "" {
				errorType = "_OTHER"
			}
			relayAttrs = append(relayAttrs, attribute.String(schemas.AttrErrorTypeSpec, errorType))
		}
		exporter.RecordRelayOperationDuration(ctx, schemas.RelaySpanDurationSeconds(span), relayAttrs...)
		if upstreamMs, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayUpstreamDurationMs); ok && upstreamMs > 0 {
			exporter.RecordRelayUpstreamDuration(ctx, upstreamMs/1000, relayAttrs...)
		}
		if trace.RootSpan != nil {
			if overheadMs, ok := schemas.GetFloat64AttrOK(trace.RootSpan.Attributes, schemas.AttrBifrostOverheadDurationMs); ok && overheadMs >= 0 {
				exporter.RecordRelayOverheadLatency(ctx, overheadMs*1000, relayAttrs...)
			}
		}
		if cost, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayCost); ok && cost > 0 {
			exporter.RecordRelayCost(ctx, cost, relayAttrs...)
		}
	}
}

// hasRelaySpan reports whether the trace carries a relay call.
func hasRelaySpan(trace *schemas.Trace) bool {
	for _, span := range trace.Spans {
		if span != nil && span.Kind == schemas.SpanKindRelay {
			return true
		}
	}
	return false
}

// recordMetricsFromTrace extracts metrics data from a completed trace and records them
// via the OTEL metrics exporter. This is called from Inject after trace emission.
// custom holds the profile's resolved custom labels, appended to every datapoint.
//
// Per-attempt metrics (upstream_requests, errors, success, latency) are recorded once
// per llm.call/retry span so fallback attempts and failed retries are counted with
// their own provider/model/fallback_index labels. Per-trace metrics (tokens, cost,
// TTFT) are recorded once, keyed off the final (latest) attempt span.
func (p *OtelPlugin) recordMetricsFromTrace(ctx context.Context, exporter *MetricsExporter, trace *schemas.Trace, recordOverheadBreakdown bool, custom []attribute.KeyValue) {
	if trace == nil || exporter == nil {
		return
	}

	var finalSpan *schemas.Span
	for _, span := range trace.Spans {
		if span.Kind != schemas.SpanKindLLMCall && span.Kind != schemas.SpanKindRetry {
			continue
		}
		// Skip spans with no provider and no model (avoid empty-label series); also
		// excludes them from final-span selection below.
		if schemas.GetStringAttr(span.Attributes, schemas.AttrProviderName) == "" &&
			strings.TrimSpace(schemas.GetStringAttr(span.Attributes, schemas.AttrRequestModel)) == "" {
			continue
		}

		spanAttrs := append(exporter.spanLabels(span), custom...)

		exporter.RecordUpstreamRequest(ctx, spanAttrs...)

		if !span.StartTime.IsZero() && !span.EndTime.IsZero() {
			latencySeconds := span.EndTime.Sub(span.StartTime).Seconds()
			exporter.RecordUpstreamLatency(ctx, latencySeconds, spanAttrs...)
		}

		if span.Status == schemas.SpanStatusError {
			statusCode := "unknown"
			if code := schemas.GetIntAttr(span.Attributes, schemas.AttrHTTPResponseStatusCode); code != 0 {
				statusCode = strconv.Itoa(code)
			}
			// error_type mirrors Prometheus: status_code alone cannot attribute fault.
			errorType := schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostErrorType)
			if errorType == "" {
				errorType = string(schemas.ErrorTypeOther)
			}
			errorAttrs := append(spanAttrs[:len(spanAttrs):len(spanAttrs)],
				attribute.String("status_code", statusCode),
				attribute.String("error_type", errorType))
			exporter.RecordErrorRequest(ctx, errorAttrs...)
		} else {
			exporter.RecordSuccessRequest(ctx, spanAttrs...)
		}

		if finalSpan == nil || span.EndTime.After(finalSpan.EndTime) {
			finalSpan = span
		}
	}

	// Bifrost's own overhead. Derived once per trace from the root span, the only
	// span whose duration covers the whole request (queue wait, plugin hooks and
	// transport work no llm.call span sees). Labelled off the final attempt span so
	// provider/model dimensions match the other per-request metrics; the root span
	// carries only HTTP attributes.
	// A relay trace has no LLM attempt to label the overhead with: recorded here it would land in
	// the LLM overhead histogram with empty provider and model labels, keyed by the raw URL path.
	if overheadMicros, ok := overheadMicrosFromTrace(trace); ok && (finalSpan != nil || !hasRelaySpan(trace)) {
		labelSpan := finalSpan
		if labelSpan == nil {
			labelSpan = trace.RootSpan
		}
		exporter.RecordOverheadLatency(ctx, overheadMicros, append(exporter.spanLabels(labelSpan), custom...)...)

		// Same overhead, split by overhead_component. Same base attrs as the scalar above,
		// so the components sum to it per label set.
		if recordOverheadBreakdown {
			for component, micros := range overhead.ComputeForMetrics(trace) {
				attrs := append(append(exporter.spanLabels(labelSpan), custom...), attribute.String("overhead_component", component))
				exporter.RecordOverheadComponent(ctx, micros, attrs...)
			}
		}
	}

	if finalSpan == nil {
		finalSpan = trace.RootSpan
	}
	if finalSpan == nil {
		return
	}

	attrs := finalSpan.Attributes

	// Skip pre-dispatch rejections (no provider and no model) to avoid empty-label series.
	if schemas.GetStringAttr(attrs, schemas.AttrProviderName) == "" &&
		strings.TrimSpace(schemas.GetStringAttr(attrs, schemas.AttrRequestModel)) == "" {
		return
	}

	otelAttrs := append(exporter.spanLabels(finalSpan), custom...)

	// Record retries used for this request. Read off the final span (the last attempt's
	// attempt index) so the value is "total retries used", matching the Prometheus side.
	retries := schemas.GetIntAttr(attrs, schemas.AttrBifrostRetries)
	exporter.RecordRequestRetries(ctx, float64(retries), otelAttrs...)

	// Record token usage
	inputTokens := schemas.GetIntAttr(attrs, schemas.AttrInputTokens)
	if inputTokens > 0 {
		exporter.RecordInputTokens(ctx, int64(inputTokens), otelAttrs...)
	}

	outputTokens := schemas.GetIntAttr(attrs, schemas.AttrOutputTokens)
	if outputTokens > 0 {
		exporter.RecordOutputTokens(ctx, int64(outputTokens), otelAttrs...)
	}

	// Record cost if available
	cost := schemas.GetFloat64Attr(attrs, schemas.AttrUsageCost)
	if cost > 0 {
		exporter.RecordCost(ctx, cost, otelAttrs...)
	}

	// Record streaming latency metrics if available
	ttft := schemas.GetFloat64Attr(attrs, schemas.AttrTimeToFirstChunk)
	if ttft > 0 {
		exporter.RecordStreamFirstTokenLatency(ctx, ttft, otelAttrs...)
	}

	// Record provider-side prompt cache tokens (cache_read / cache_creation). Unlike the
	// cache-hit counter, these ride real upstream calls, so the values are on the final
	// attempt span just like input/output tokens. The read/write totals share unified
	// span-attr keys across the chat and responses APIs; the 5m/1h breakdown uses
	// API-family-specific keys that are mutually exclusive per request, so a fallback read
	// covers both.
	if n := schemas.GetIntAttr(attrs, schemas.AttrUsageCacheReadInputTokens); n > 0 {
		exporter.RecordCacheReadInputTokens(ctx, int64(n), otelAttrs...)
	}
	if n := schemas.GetIntAttr(attrs, schemas.AttrUsageCacheCreationInputTokens); n > 0 {
		exporter.RecordCacheWriteInputTokens(ctx, int64(n), otelAttrs...)
	}
	cacheWrite5m := schemas.GetIntAttr(attrs, schemas.AttrPromptTokenDetailsCachedWrite5m)
	if cacheWrite5m == 0 {
		cacheWrite5m = schemas.GetIntAttr(attrs, schemas.AttrInputTokenDetailsCachedWrite5m)
	}
	if cacheWrite5m > 0 {
		exporter.RecordCacheWriteInputTokens5m(ctx, int64(cacheWrite5m), otelAttrs...)
	}
	cacheWrite1h := schemas.GetIntAttr(attrs, schemas.AttrPromptTokenDetailsCachedWrite1h)
	if cacheWrite1h == 0 {
		cacheWrite1h = schemas.GetIntAttr(attrs, schemas.AttrInputTokenDetailsCachedWrite1h)
	}
	if cacheWrite1h > 0 {
		exporter.RecordCacheWriteInputTokens1h(ctx, int64(cacheWrite1h), otelAttrs...)
	}
}

// Cleanup function for the OTEL plugin. It shuts down every profile's metrics exporter
// and closes every trace client, returning the first client-close error encountered.
func (p *OtelPlugin) Cleanup() error {
	if p.cancel != nil {
		p.cancel()
	}
	var firstErr error
	for _, t := range p.targets {
		// Shutdown metrics exporter first
		if t.metricsExporter != nil {
			if err := t.metricsExporter.Shutdown(context.Background()); err != nil {
				logger.Error("failed to shutdown metrics exporter: %v", err)
			}
		}
		if t.client != nil {
			if err := t.client.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// GetMetricsExporter returns the first profile's metrics exporter for external use
// (e.g., by the telemetry plugin). Returns nil if no profile has metrics enabled.
func (p *OtelPlugin) GetMetricsExporter() *MetricsExporter {
	for _, t := range p.targets {
		if t.metricsExporter != nil {
			return t.metricsExporter
		}
	}
	return nil
}

// firstNonEmpty returns the first non-empty string from the provided values.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Compile-time check that OtelPlugin implements ObservabilityPlugin
var _ schemas.ObservabilityPlugin = (*OtelPlugin)(nil)
