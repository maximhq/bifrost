package telemetry

import (
	"strconv"

	"github.com/maximhq/bifrost/core/schemas"
)

// relayMetricLabelNames is the label set of the bifrost_relay_* metrics: the relay, the HTTP
// method and matched route, the status code and failure class, and the governance identity.
// The request path is not a label: an unmatched path is caller input of unbounded cardinality.
var relayMetricLabelNames = []string{
	"relay_name", "method", "route_path", "status_code", "error_type",
	"virtual_key_id", "virtual_key_name", "team_id", "team_name",
	"customer_id", "customer_name", "business_unit_id", "business_unit_name",
	"project_id", "project_name",
}

// recordRelayMetrics observes completed relay spans once, as recordA2AMetrics does for Agent
// operations: one duration sample per call, and the USD charged for a counted one.
func (p *PrometheusPlugin) recordRelayMetrics(trace *schemas.Trace) {
	for _, span := range trace.Spans {
		if span == nil || span.Kind != schemas.SpanKindRelay {
			continue
		}
		relayName := schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostRelayName)
		if relayName == "" {
			continue
		}
		values := make([]string, len(p.relayLabels), len(p.relayLabels)+len(p.relayCustomLabels))
		for i, name := range p.relayLabels {
			switch name {
			case "relay_name":
				values[i] = relayName
			case "method":
				values[i] = schemas.RelayMethodLabel(schemas.GetStringAttr(span.Attributes, schemas.AttrHTTPRequestMethod))
			case "route_path":
				values[i] = schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostRelayRoutePath)
			case "status_code":
				if code := schemas.GetIntAttr(span.Attributes, schemas.AttrHTTPResponseStatusCode); code > 0 {
					values[i] = strconv.Itoa(code)
				}
			case "error_type":
				values[i] = spanErrorType(span)
			default:
				values[i] = schemas.GetStringAttr(span.Attributes, identityLabelAttrs[name])
			}
		}
		// Custom labels are read from the trace's dimensions (x-bf-dim-*): relay metrics are
		// recorded from the completed trace, where no request context is left.
		if len(p.relayCustomLabels) > 0 {
			dims := schemas.TraceDimensions(trace.Attributes)
			for _, key := range p.relayCustomLabels {
				values = append(values, dims[key])
			}
		}
		// A settled job's charge counts toward relay cost, but it is no call: no duration or overhead.
		if settled, _ := span.Attributes[schemas.AttrBifrostRelayJobSettlement].(bool); settled {
			if cost, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayCost); ok && cost > 0 {
				values, pending := p.virtualKeyMetricLabels(values, p.virtualKeyLabels.relay)
				p.RelayCostTotal.WithLabelValues(values...).Add(cost)
				p.settleVirtualKeyMetrics(pending)
			}
			continue
		}
		values, pending := p.virtualKeyMetricLabels(values, p.virtualKeyLabels.relay)
		p.RelayOperationDuration.WithLabelValues(values...).Observe(schemas.RelaySpanDurationSeconds(span))
		if upstreamMs, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayUpstreamDurationMs); ok && upstreamMs > 0 && p.RelayUpstreamDuration != nil {
			p.RelayUpstreamDuration.WithLabelValues(values...).Observe(upstreamMs / 1000)
		}
		// Bifrost's own time on the call, from the root span the tracer stamps it on, as the LLM
		// overhead histogram takes it.
		if trace.RootSpan != nil && p.RelayOverheadLatency != nil {
			if overheadMs, ok := schemas.GetFloat64AttrOK(trace.RootSpan.Attributes, schemas.AttrBifrostOverheadDurationMs); ok && overheadMs >= 0 {
				p.RelayOverheadLatency.WithLabelValues(values...).Observe(overheadMs * 1000)
			}
		}
		if cost, ok := schemas.GetFloat64AttrOK(span.Attributes, schemas.AttrBifrostRelayCost); ok && cost > 0 {
			p.RelayCostTotal.WithLabelValues(values...).Add(cost)
		}
		p.settleVirtualKeyMetrics(pending)
	}
}
