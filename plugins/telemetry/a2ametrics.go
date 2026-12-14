package telemetry

import "github.com/maximhq/bifrost/core/schemas"

var a2aMetricLabelNames = []string{
	"operation", "method", "upstream_transport", "error_type",
	"virtual_key_id", "virtual_key_name", "team_id", "team_name",
	"customer_id", "customer_name", "business_unit_id", "business_unit_name",
	"project_id", "project_name",
}

// identityLabelAttrs maps the governance identity labels of the A2A and relay metrics to the
// span attributes that carry their values.
var identityLabelAttrs = map[string]string{
	"virtual_key_id": schemas.AttrBifrostVirtualKeyID, "virtual_key_name": schemas.AttrBifrostVirtualKeyName,
	"team_id": schemas.AttrBifrostTeamID, "team_name": schemas.AttrBifrostTeamName,
	"customer_id": schemas.AttrBifrostCustomerID, "customer_name": schemas.AttrBifrostCustomerName,
	"business_unit_id": schemas.AttrBifrostBusinessUnitID, "business_unit_name": schemas.AttrBifrostBusinessUnitName,
	"project_id": schemas.AttrBifrostProjectID, "project_name": schemas.AttrBifrostProjectName,
}

// recordA2AMetrics observes completed operation spans once, matching OTel's wire
// latency preference and keeping task, message and session IDs out of labels. The
// configured entity_<type> labels hold the span's record names. The
// configured entity_<type> labels follow the fixed ones.
func (p *PrometheusPlugin) recordA2AMetrics(trace *schemas.Trace) {
	for _, span := range trace.Spans {
		if span == nil || span.Kind != schemas.SpanKindA2AOperation {
			continue
		}
		operation := schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostA2AOperationName)
		if operation == "" {
			continue
		}
		values := make([]string, len(p.a2aLabels))
		var sets []schemas.EntityAttrSet
		if len(p.entityLabelTypes) > 0 {
			sets = spanEntitySets(span)
		}
		for i, name := range p.a2aLabels {
			switch name {
			case "operation":
				values[i] = operation
			case "method":
				values[i] = schemas.GetStringAttr(span.Attributes, schemas.AttrA2AMethodName)
			case "upstream_transport":
				values[i] = schemas.GetStringAttr(span.Attributes, schemas.AttrBifrostA2AUpstreamTransport)
			case "error_type":
				values[i] = spanErrorType(span)
			default:
				if value, ok := entityLabelValue(sets, name); ok {
					values[i] = value
					continue
				}
				values[i] = schemas.GetStringAttr(span.Attributes, identityLabelAttrs[name])
			}
		}
		var seconds float64
		if ms := schemas.GetIntAttr(span.Attributes, schemas.AttrBifrostA2AOperationDurationMs); ms > 0 {
			seconds = float64(ms) / 1000
		} else if !span.StartTime.IsZero() && !span.EndTime.IsZero() {
			seconds = span.EndTime.Sub(span.StartTime).Seconds()
		}
		p.A2AOperationDuration.WithLabelValues(values...).Observe(seconds)
	}
}

// spanErrorType is the error_type label of a span: empty unless it failed, "_OTHER" when the
// failure carries no type.
func spanErrorType(span *schemas.Span) string {
	if span.Status != schemas.SpanStatusError {
		return ""
	}
	if errorType := schemas.GetStringAttr(span.Attributes, schemas.AttrErrorTypeSpec); errorType != "" {
		return errorType
	}
	return "_OTHER"
}
