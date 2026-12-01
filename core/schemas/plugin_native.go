//go:build !tinygo && !wasm

package schemas

import (
	"github.com/valyala/fasthttp"
)

// BifrostHTTPMiddleware is a middleware function for the Bifrost HTTP transport.
// It follows the standard pattern: receives the next handler and returns a new handler.
// Used internally for CORS, Auth, Tracing middleware. Plugins use HTTPTransportIntercept instead.
type BifrostHTTPMiddleware func(next fasthttp.RequestHandler) fasthttp.RequestHandler

// EventBroadcaster is a generic callback for broadcasting typed events to connected clients (e.g., via WebSocket).
// Any plugin or subsystem can use this to push real-time updates to the frontend.
// eventType identifies the message (e.g., "governance_update"), data is the JSON-serializable payload.
type EventBroadcaster func(eventType string, data interface{})

// LLMPluginShortCircuit represents a plugin's decision to short-circuit the normal flow.
// It can contain either a response (success short-circuit), a stream (streaming short-circuit), or an error (error short-circuit).
// A plugin that supplies Stream owns the channel and must close it when its producer exits.
// The producer must observe request cancellation both while waiting for input and while sending chunks.
// A channel close carries no termination cause. Publish a terminal error chunk to
// report a producer-side failure, subject to cancellation of the send.
type LLMPluginShortCircuit struct {
	Response *BifrostResponse         // If set, short-circuit with this response (skips provider call)
	Stream   chan *BifrostStreamChunk // If set, short-circuit with this stream (skips provider call)
	Error    *BifrostError            // If set, short-circuit with this error (can set AllowFallbacks field)
}

// MCPPluginShortCircuit represents a plugin's decision to short-circuit the normal flow.
// It can contain either a response (success short-circuit), or an error (error short-circuit).
type MCPPluginShortCircuit struct {
	Response *BifrostMCPResponse // If set, short-circuit with this response (skips MCP call)
	Error    *BifrostError       // If set, short-circuit with this error (can set AllowFallbacks field)
}

// A2APluginShortCircuit represents an A2A plugin's decision to short-circuit the normal flow.
// It can contain either a response (success short-circuit), or an error (error short-circuit).
type A2APluginShortCircuit struct {
	Response *BifrostA2AResponse // If set, short-circuit with this response (skips the upstream agent call)
	Error    *BifrostError       // If set, short-circuit with this error (e.g. an authorization denial)
}

// MCPConnectionShortCircuit is the typed short-circuit for MCPConnectionPlugin.
// It carries a typed Connect response (instead of the generic envelope) so plugin
// authors don't have to wrap responses in BifrostMCPResponse.
type MCPConnectionShortCircuit struct {
	Response *BifrostMCPConnectResponse // If set, short-circuit with this synthetic Connect outcome
	Error    *BifrostError              // If set, short-circuit with this error
}

// PluginShortCircuit is the legacy name for LLMPluginShortCircuit (v1.3.x compatibility).
// Deprecated: Use LLMPluginShortCircuit instead.
type PluginShortCircuit = LLMPluginShortCircuit
