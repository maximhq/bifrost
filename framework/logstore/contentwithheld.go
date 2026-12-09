package logstore

import (
	"maps"

	"github.com/maximhq/bifrost/core/schemas"
)

// WithholdContent strips request and response content from a log read by a caller
// who may see its metrics but not its messages. Token usage, cost, cache and routing
// metadata, plugin and routing logs and the error message stay; raw bodies and previews go.
func (l *Log) WithholdContent() {
	if l == nil {
		return
	}
	tokenUsage, tokenUsageParsed := l.TokenUsage, l.TokenUsageParsed
	cacheDebug, cacheDebugParsed := l.CacheDebug, l.CacheDebugParsed
	routingMetadata, routingMetadataParsed := l.RoutingMetadata, l.RoutingMetadataParsed
	routingEngineLogs, pluginLogs := l.RoutingEngineLogs, l.PluginLogs
	errorDetails, errorDetailsParsed := l.ErrorDetails, l.ErrorDetailsParsed

	ClearPayload(l)

	l.TokenUsage, l.TokenUsageParsed = tokenUsage, tokenUsageParsed
	l.CacheDebug, l.CacheDebugParsed = cacheDebug, cacheDebugParsed
	l.RoutingMetadata, l.RoutingMetadataParsed = routingMetadata, routingMetadataParsed
	l.RoutingEngineLogs, l.PluginLogs = routingEngineLogs, pluginLogs
	l.ErrorDetails = withoutErrorRawBodies(errorDetails)
	l.ErrorDetailsParsed = withoutParsedErrorRawBodies(errorDetailsParsed)
	l.ContentSummary = ""
	l.RevealRedactionMapping = nil
	l.ContentWithheld = true
}

// WithholdContent strips tool arguments and results from an MCP log read by a caller
// who may see its metrics but not its content.
func (l *MCPToolLog) WithholdContent() {
	if l == nil {
		return
	}
	l.Arguments, l.ArgumentsParsed = "", nil
	l.Result, l.ResultParsed = "", nil
	if _, ok := l.MetadataParsed["input_responses"]; ok {
		metadata := maps.Clone(l.MetadataParsed)
		delete(metadata, "input_responses")
		l.MetadataParsed = metadata
	}
	l.ErrorDetails = withoutErrorRawBodies(l.ErrorDetails)
	l.ErrorDetailsParsed = withoutParsedErrorRawBodies(l.ErrorDetailsParsed)
	l.RevealRedactionMapping = nil
	l.ContentWithheld = true
}

// withoutParsedErrorRawBodies returns a copy of err without the provider raw bodies,
// leaving the caller's error untouched.
func withoutParsedErrorRawBodies(err *schemas.BifrostError) *schemas.BifrostError {
	if err == nil || (err.ExtraFields.RawRequest == nil && err.ExtraFields.RawResponse == nil) {
		return err
	}
	stripped := *err
	stripped.ExtraFields.RawRequest = nil
	stripped.ExtraFields.RawResponse = nil
	return &stripped
}
