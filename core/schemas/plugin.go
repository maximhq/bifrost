// Package schemas defines the core schemas and types used by the Bifrost system.
package schemas

import (
	"context"
	"fmt"
	"math"
	"net/textproto"
	"reflect"
	"strings"
	"sync"
	"time"
)

// PluginStatus constants
const (
	PluginStatusActive        = "active"
	PluginStatusError         = "error"
	PluginStatusDisabled      = "disabled"
	PluginStatusLoading       = "loading"
	PluginStatusUninitialized = "uninitialized"
	PluginStatusUnloaded      = "unloaded"
	PluginStatusLoaded        = "loaded"
)

// PluginStatus represents the status of a plugin.
type PluginStatus struct {
	Name   string       `json:"name"` // Display name of the plugin
	Status string       `json:"status"`
	Logs   []string     `json:"logs"`
	Types  []PluginType `json:"types"` // Plugin types (LLM, MCP, HTTP)
}

// PluginType represents the type of plugin.
type PluginType string

const (
	PluginTypeLLM  PluginType = "llm"
	PluginTypeMCP  PluginType = "mcp"
	PluginTypeA2A  PluginType = "a2a"
	PluginTypeHTTP PluginType = "http"

	PluginTypeRelay PluginType = "relay"
)

// HTTPRequest is a serializable representation of an HTTP request.
// Used for plugin HTTP transport interception (supports both native .so and WASM plugins).
// This type is pooled for allocation control - use AcquireHTTPRequest and ReleaseHTTPRequest.
//
// Body holds a copy of the request body. For a multipart/form-data request (a file upload)
// the transport does not copy the body: Body is nil and BodySource streams the form instead,
// valid only during the hook call. A plugin that replaces the body sets Body, which the
// transport then writes over the original request body.
type HTTPRequest struct {
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Headers         map[string]string `json:"headers"`
	Query           map[string]string `json:"query"`
	Body            []byte            `json:"body"`
	BodySource      BodySource        `json:"-"`           // Read-only body handle, set instead of Body for bodies too large to copy
	PathParams      map[string]string `json:"path_params"` // Path variables extracted from the URL pattern (e.g., {model})
	combinedHeaders map[string]struct{}
}

// MarkHeaderCombined records that multiple wire values were combined into one Headers value.
func (req *HTTPRequest) MarkHeaderCombined(key string) {
	if req.combinedHeaders == nil {
		req.combinedHeaders = make(map[string]struct{})
	}
	req.combinedHeaders[textproto.CanonicalMIMEHeaderKey(key)] = struct{}{}
}

// HeaderWasCombined reports whether a Headers value represents multiple wire values.
func (req *HTTPRequest) HeaderWasCombined(key string) bool {
	if len(req.combinedHeaders) == 0 {
		return false
	}
	_, ok := req.combinedHeaders[textproto.CanonicalMIMEHeaderKey(key)]
	return ok
}

// CaseInsensitiveHeaderLookup looks up a header key in a case-insensitive manner
func (req *HTTPRequest) CaseInsensitiveHeaderLookup(key string) string {
	return caseInsensitiveLookup(req.Headers, key)
}

// CaseInsensitiveQueryLookup looks up a query key in a case-insensitive manner
func (req *HTTPRequest) CaseInsensitiveQueryLookup(key string) string {
	return caseInsensitiveLookup(req.Query, key)
}

// CaseInsensitivePathParamLookup looks up a path parameter key in a case-insensitive manner
func (req *HTTPRequest) CaseInsensitivePathParamLookup(key string) string {
	return caseInsensitiveLookup(req.PathParams, key)
}

// CaseInsensitiveLookup looks up a key in a case-insensitive manner for a map of strings
// Returns the value if found, otherwise an empty string
func caseInsensitiveLookup(data map[string]string, key string) string {
	if data == nil || key == "" {
		return ""
	}
	// exact match
	if v, ok := data[key]; ok {
		return v
	}
	// lower key checks
	lowerKey := strings.ToLower(key)
	if v, ok := data[lowerKey]; ok {
		return v
	}
	// case-insensitive iteration
	for k, v := range data {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// HTTPResponse is a serializable representation of an HTTP response.
// Used for short-circuit responses in plugin HTTP transport interception.
// This type is pooled for allocation control - use AcquireHTTPResponse and ReleaseHTTPResponse.
type HTTPResponse struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
	Body       []byte            `json:"body"`
}

// HTTPResponseMetadata is the body-free portion of an HTTP response exposed to
// response-header plugins immediately before the transport commits the headers.
// StatusCode is informational; HTTPTransportResponseHeadersHook implementations
// may add, replace, or delete entries in Headers.
type HTTPResponseMetadata struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
}

// Header returns a response header value using a case-insensitive lookup.
func (resp *HTTPResponseMetadata) Header(key string) string {
	if resp == nil {
		return ""
	}
	return caseInsensitiveLookup(resp.Headers, key)
}

// SetHeader sets a response header without leaving a duplicate key with different casing.
func (resp *HTTPResponseMetadata) SetHeader(key, value string) {
	if resp == nil || key == "" {
		return
	}
	if resp.Headers == nil {
		resp.Headers = make(map[string]string)
	}
	resp.DeleteHeader(key)
	resp.Headers[key] = value
}

// DeleteHeader removes a response header using a case-insensitive match.
func (resp *HTTPResponseMetadata) DeleteHeader(key string) {
	if resp == nil || key == "" {
		return
	}
	for existingKey := range resp.Headers {
		if strings.EqualFold(existingKey, key) {
			delete(resp.Headers, existingKey)
		}
	}
}

var httpResponseMetadataPool = sync.Pool{
	New: func() any {
		return &HTTPResponseMetadata{Headers: make(map[string]string, 8)}
	},
}

// AcquireHTTPResponseMetadata gets reusable response metadata for a pre-commit hook.
func AcquireHTTPResponseMetadata() *HTTPResponseMetadata {
	return httpResponseMetadataPool.Get().(*HTTPResponseMetadata)
}

// ReleaseHTTPResponseMetadata resets and returns response metadata to its pool.
// Do not use resp after calling this function.
func ReleaseHTTPResponseMetadata(resp *HTTPResponseMetadata) {
	if resp == nil {
		return
	}
	resp.StatusCode = 0
	if resp.Headers == nil {
		resp.Headers = make(map[string]string, 8)
	} else {
		clear(resp.Headers)
	}
	httpResponseMetadataPool.Put(resp)
}

// httpRequestPool is the pool for HTTPRequest objects to reduce allocations.
var httpRequestPool = sync.Pool{
	New: func() any {
		return &HTTPRequest{
			Headers:    make(map[string]string, 16),
			Query:      make(map[string]string, 8),
			PathParams: make(map[string]string, 4),
		}
	},
}

// AcquireHTTPRequest gets an HTTPRequest from the pool.
// The returned HTTPRequest is ready to use with pre-allocated maps.
// Call ReleaseHTTPRequest when done to return it to the pool.
func AcquireHTTPRequest() *HTTPRequest {
	return httpRequestPool.Get().(*HTTPRequest)
}

// ReleaseHTTPRequest returns an HTTPRequest to the pool.
// The HTTPRequest is reset before being returned to the pool.
// Do not use the HTTPRequest after calling this function.
func ReleaseHTTPRequest(req *HTTPRequest) {
	if req == nil {
		return
	}
	// Clear the maps
	clear(req.Headers)
	clear(req.Query)
	clear(req.PathParams)
	clear(req.combinedHeaders)
	// Reset fields
	req.Method = ""
	req.Path = ""
	req.Body = nil
	req.BodySource = nil
	httpRequestPool.Put(req)
}

// httpResponsePool is the pool for HTTPResponse objects to reduce allocations.
var httpResponsePool = sync.Pool{
	New: func() any {
		return &HTTPResponse{
			Headers: make(map[string]string, 8),
		}
	},
}

// AcquireHTTPResponse gets an HTTPResponse from the pool.
// The returned HTTPResponse is ready to use with a pre-allocated Headers map.
// Call ReleaseHTTPResponse when done to return it to the pool.
func AcquireHTTPResponse() *HTTPResponse {
	return httpResponsePool.Get().(*HTTPResponse)
}

// ReleaseHTTPResponse returns an HTTPResponse to the pool.
// The HTTPResponse is reset before being returned to the pool.
// Do not use the HTTPResponse after calling this function.
func ReleaseHTTPResponse(resp *HTTPResponse) {
	if resp == nil {
		return
	}
	// Clear the map
	clear(resp.Headers)
	// Reset fields
	resp.StatusCode = 0
	resp.Body = nil
	httpResponsePool.Put(resp)
}

// Plugin defines the interface for Bifrost plugins.
// Plugins can intercept and modify requests and responses at different stages
// of the processing pipeline.
// User can provide multiple plugins in the BifrostConfig.
// PreHooks are executed in the order they are registered.
// PostHooks are executed in the reverse order of PreHooks.
//
// Execution order:
// 0. HTTPTransportPreAuthHook (HTTP transport only, once per request, executed in registration order,
//    before the transport's authentication middlewares)
// 1. HTTPTransportPreHook (HTTP transport only, once per request, executed in registration order,
//    after the transport's authentication middlewares)
// 2. PreRequestHook (once per request, executed in registration order)
// 3. PreLLMHook (executed in registration order, runs again on each fallback attempt)
// 4. Provider call
// 5. PostLLMHook (executed in reverse order of PreHooks, runs on each fallback attempt)
// 6. HTTPTransportPostHook (HTTP transport only, once per request, executed in reverse order)
// 6a. HTTPTransportResponseHeadersHook (HTTP transport only, once immediately before headers commit,
//     executed in reverse order)
// 6b. HTTPTransportStreamChunkHook (for streaming responses, called per-chunk in reverse order)
//
// Per-request vs per-attempt phases:
// - HTTPTransportPreAuthHook, HTTPTransportPreHook, PreRequestHook, HTTPTransportPostHook run
//   ONCE per top-level request.
// - PreLLMHook, PostLLMHook run ONCE PER ATTEMPT: the primary provider call, plus once per
//   fallback attempt. Mutations a PreLLMHook makes to the request only carry to later
//   fallbacks where prepareFallbackRequest happens to share pointers (shallow copy) —
//   visibility across fallbacks is incidental. PreRequestHook is the explicit phase whose
//   mutations are committed to the request before any fan-out and are observed by every
//   subsequent plugin, every PreLLMHook invocation, the provider call, and every fallback.
//
// Common use cases: rate limiting, caching, logging, monitoring, request transformation, governance.
//
// Plugin error handling:
// - No Plugin errors are returned to the caller; they are logged as warnings by the Bifrost instance.
// - PreLLMHook and PostLLMHook can both modify the request/response and the error. Plugins can recover from errors (set error to nil and provide a response), or invalidate a response (set response to nil and provide an error).
// - PostLLMHook is always called with both the current response and error, and should handle either being nil.
// - Only truly empty errors (no message, no error, no status code, no type) are treated as recoveries by the pipeline.
// - If a PreLLMHook returns a LLMPluginShortCircuit, the provider call may be skipped and only the PostLLMHook methods of plugins that had their PreLLMHook executed are called in reverse order.
// - The plugin pipeline ensures symmetry: for every PreLLMHook executed, the corresponding PostLLMHook will be called in reverse order.
//
// IMPORTANT: When returning BifrostError from PreLLMHook or PostLLMHook:
// - You can set the AllowFallbacks field to control fallback behavior
// - AllowFallbacks = &true: Allow Bifrost to try fallback providers
// - AllowFallbacks = &false: Do not try fallbacks, return error immediately
// - AllowFallbacks = nil: Treated as true by default (allow fallbacks for resilience)
//
// Plugin authors should ensure their hooks are robust to both response and error being nil, and should not assume either is always present.

type BasePlugin interface {
	// GetName returns the name of the plugin.
	GetName() string

	// Cleanup is called on bifrost shutdown.
	// It allows plugins to clean up any resources they have allocated.
	// Returns any error that occurred during cleanup, which will be logged as a warning by the Bifrost instance.
	Cleanup() error
}

type HTTPTransportPlugin interface {
	BasePlugin

	// HTTPTransportPreAuthHook is called at the HTTP transport layer before the transport's
	// authentication middlewares run, so mutations made here are visible to authentication.
	// Implement it with a body only when the plugin's job is to supply or translate the
	// credentials authentication reads — deriving a virtual key from an upstream identity
	// header, say. Every other kind of work belongs in HTTPTransportPreHook, which runs after
	// authentication and can therefore see the resolved caller identity. Plugins with nothing
	// to do before authentication return (nil, nil).
	// Only invoked when using HTTP transport (bifrost-http), not when using Bifrost as a Go SDK
	// directly. Like the other transport hooks it takes serializable types; native .so plugins
	// join the phase by exporting an HTTPTransportPreAuthHook symbol.
	//
	// req carries the same fields HTTPTransportPreHook receives — Method, Path, Headers, Query,
	// PathParams and Body — and the same mutations apply, so moving a hook between the two
	// phases is a rename. Note the cost: the body is snapshotted before the caller is known, so
	// a request authentication goes on to reject has already been copied.
	//
	// Mutating Method or Path is rejected (the request is failed with 409) — routing has
	// already been resolved by the time this runs.
	//
	// This hook has no post-hook counterpart: HTTPTransportPostHook pairs with
	// HTTPTransportPreHook, and a request rejected by authentication runs neither. A plugin
	// that must observe every request, including rejected ones, should not rely on this phase
	// for its bookkeeping.
	//
	// Return values:
	// - (nil, nil): Continue to authentication, request modifications are applied
	// - (*HTTPResponse, nil): Short-circuit with this response, skip authentication and the handler
	// - (nil, error): Short-circuit with error response
	HTTPTransportPreAuthHook(ctx *BifrostContext, req *HTTPRequest) (*HTTPResponse, error)

	// HTTPTransportPreHook is called at the HTTP transport layer before requests enter Bifrost core,
	// after the transport has authenticated the request — so the resolved caller identity is already
	// on ctx. A plugin that needs to run BEFORE authentication (typically to supply the credentials
	// authentication reads) belongs in HTTPTransportPreAuthHook instead.
	// It receives a serializable HTTPRequest and allows plugins to modify it in-place.
	// Only invoked when using HTTP transport (bifrost-http), not when using Bifrost as a Go SDK directly.
	// Works with both native .so plugins and WASM plugins due to serializable types.
	//
	// Return values:
	// - (nil, nil): Continue to next plugin/handler, request modifications are applied
	// - (*HTTPResponse, nil): Short-circuit with this response, skip remaining plugins and provider call
	// - (nil, error): Short-circuit with error response
	//
	// Return nil for both values if the plugin doesn't need HTTP transport interception.
	HTTPTransportPreHook(ctx *BifrostContext, req *HTTPRequest) (*HTTPResponse, error)

	// HTTPTransportPostHook is called at the HTTP transport layer after requests exit Bifrost core.
	// It receives a serializable HTTPRequest and HTTPResponse and allows plugins to modify it in-place.
	// Only invoked when using HTTP transport (bifrost-http), not when using Bifrost as a Go SDK directly.
	// Works with both native .so plugins and WASM plugins due to serializable types.
	// NOTE: Do not use this hook to modify streaming response headers. Streaming post-processing
	// may run after the headers are committed, so mutations cannot reach the client. Use
	// HTTPTransportResponseHeadersHook for headers and HTTPTransportStreamChunkHook for payloads.
	// NOTE: For large streamed responses (non-streaming APIs that switch to body streaming for memory safety),
	// resp.Body may be nil by design while StatusCode and Headers remain populated.
	//
	// Return values:
	// - nil: Continue to next plugin/handler, response modifications are applied
	// - error: Short-circuit with error response and skip remaining plugins
	//
	// Return nil if the plugin doesn't need HTTP transport interception.
	HTTPTransportPostHook(ctx *BifrostContext, req *HTTPRequest, resp *HTTPResponse) error

	// HTTPTransportResponseHeadersHook is called once for both streaming and non-streaming
	// responses at the last safe point before response headers are committed. For a buffered
	// response it runs after the handler and transport post-hooks finalize the response. For a
	// streaming response it runs after stream setup, but before fasthttp writes the response
	// headers to the client. Hooks execute in reverse plugin registration order.
	//
	// StatusCode is read-only. Plugins may mutate Headers in place. Adding or replacing a map
	// entry sets the corresponding response header; deleting an entry removes it. Framing headers
	// controlled by the transport (Content-Length, Transfer-Encoding, and Connection) cannot be
	// changed by this hook. The metadata is pooled and must not be retained after the hook returns.
	//
	// Return values:
	// - nil: Continue to the next plugin and apply the header mutations
	// - error: Log a warning, keep mutations already made, and skip remaining header hooks
	HTTPTransportResponseHeadersHook(ctx *BifrostContext, req *HTTPRequest, resp *HTTPResponseMetadata) error

	// HTTPTransportStreamChunkHook is called for each chunk during streaming responses.
	// It receives the BifrostStreamChunk BEFORE they are written to the client.
	// Only invoked for streaming responses when using HTTP transport (bifrost-http).
	// Works with both native .so plugins and WASM plugins due to serializable types.
	//
	// Plugins can modify the chunk by returning a different BifrostStreamChunk.
	// Return the original chunk unchanged if no modification is needed.
	//
	// Return values:
	// - (*BifrostStreamChunk, nil): Continue with the (potentially modified) BifrostStreamChunk
	// - (nil, nil): Skip this BifrostStreamChunk entirely (don't send to client)
	// - (*BifrostStreamChunk, error): Log warning and continue with the BifrostStreamChunk
	// - (nil, error): Send back error to the client and stop the streaming
	//
	// Return (*BifrostStreamChunk, nil) unchanged if the plugin doesn't need streaming chunk interception.
	HTTPTransportStreamChunkHook(ctx *BifrostContext, req *HTTPRequest, chunk *BifrostStreamChunk) (*BifrostStreamChunk, error)
}

// StreamInterceptionError carries a structured client error when an HTTP stream plugin terminates a stream.
type StreamInterceptionError struct {
	BifrostError *BifrostError
}

// Error returns the best available client message for callers that only understand Go errors.
func (e *StreamInterceptionError) Error() string {
	if e != nil && e.BifrostError != nil && e.BifrostError.Error != nil && e.BifrostError.Error.Message != "" {
		return e.BifrostError.Error.Message
	}
	return "stream interception failed"
}

type LLMPlugin interface {
	BasePlugin

	// PreRequestHook is called once per top-level request, after HTTPTransportPreHook and before
	// PreLLMHook. It is the canonical phase for deciding which provider/model/fallbacks the
	// request should be sent to. Plugins are free to mutate any field on req (Provider, Model,
	// Fallbacks, Input, Params, Tools, ...) — unlike PreLLMHook, mutations made here are
	// committed to the request and are observed by all subsequent plugins, the provider call,
	// and every fallback attempt.
	//
	// Error semantics match PreLLMHook: a non-nil error is non-blocking — it is logged as a
	// warning, the request continues, and the pipeline moves on to the next plugin. PreRequestHook
	// CANNOT abort the request via error return. Plugins that need to gate or reject a request
	// (e.g., authorization, content policy) must do so in HTTPTransportPreHook or via a
	// short-circuit response in PreLLMHook — not by returning an error here.
	//
	// Plugins that don't participate in routing should return nil.
	PreRequestHook(ctx *BifrostContext, req *BifrostRequest) error

	PreLLMHook(ctx *BifrostContext, req *BifrostRequest) (*BifrostRequest, *LLMPluginShortCircuit, error)
	PostLLMHook(ctx *BifrostContext, resp *BifrostResponse, bifrostErr *BifrostError) (*BifrostResponse, *BifrostError, error)
}

type MCPPlugin interface {
	BasePlugin

	PreMCPHook(ctx *BifrostContext, req *BifrostMCPRequest) (*BifrostMCPRequest, *MCPPluginShortCircuit, error)
	PostMCPHook(ctx *BifrostContext, resp *BifrostMCPResponse, bifrostErr *BifrostError) (*BifrostMCPResponse, *BifrostError, error)
}

// A2APlugin is the typed hook surface for Agent Gateway (A2A) traffic. It
// mirrors MCPPlugin exactly: PreA2AHook runs in registration order and may
// mutate the envelope or short-circuit it, PostA2AHook runs in reverse order for
// the plugins whose pre-hook ran, and a returned Go error is non-blocking (it is
// logged and execution continues).
//
// The Agent Gateway is where agent authorization is decided: PreA2AHook is the
// phase in which a plugin (governance) denies an ungranted (virtual key, agent)
// pair by returning a short-circuit Error, before any upstream effect.
type A2APlugin interface {
	BasePlugin

	PreA2AHook(ctx *BifrostContext, req *BifrostA2ARequest) (*BifrostA2ARequest, *A2APluginShortCircuit, error)
	PostA2AHook(ctx *BifrostContext, resp *BifrostA2AResponse, bifrostErr *BifrostError) (*BifrostA2AResponse, *BifrostError, error)
}

// RelayPlugin is the internal hook surface for Relays traffic
// (/passthrough/{endpoint}/{path}); it is not a plugin users configure. It mirrors A2APlugin:
// PreRelayHook runs in registration order and may mutate the envelope or short-circuit
// it (governance denies an ungranted endpoint or an exhausted budget here, before any upstream
// effect), PostRelayHook runs in reverse order for the plugins whose pre-hook ran, and
// a returned Go error is non-blocking. For a streamed call the post-hook runs once the stream has
// ended, with the final usage.
type RelayPlugin interface {
	BasePlugin

	PreRelayHook(ctx *BifrostContext, req *BifrostRelayRequest) (*BifrostRelayRequest, *RelayPluginShortCircuit, error)
	PostRelayHook(ctx *BifrostContext, resp *BifrostRelayResponse, bifrostErr *BifrostError) (*BifrostRelayResponse, *BifrostError, error)
}

// MCPConnectionPlugin is an optional, typed extension interface for handling MCP
// Connect events. Connect is morally separate from the other MCP lifecycle ops
// (Ping/ListTools/ExecuteTool) — it establishes the transport before a usable
// client exists, and carries transport-level inputs (URL, headers, stdio args)
// that don't apply post-connection. Plugins implementing this interface receive
// Connect events via the typed methods; their generic PreMCPHook/PostMCPHook
// (if also implemented) is NOT called for Connect requests.
//
// Plugins registered via MCPPlugins must still satisfy MCPPlugin. To write a
// plugin that only handles Connect events, embed MCPPluginNoOpHooks for free
// no-op implementations of the generic Pre/PostMCPHook.
//
// NOTE (backwards compat): keeping the Connect hooks on a separate optional
// interface — and the MCPPluginNoOpHooks helper — is purely a backwards-compat
// shim so existing MCPPlugin implementations don't break with the addition of
// Connect hooks. In a future major release these two methods will move onto
// MCPPlugin directly and every MCP plugin will be required to implement them.
type MCPConnectionPlugin interface {
	MCPPlugin

	PreMCPConnectionHook(ctx *BifrostContext, req *BifrostMCPConnectRequest) (*BifrostMCPConnectRequest, *MCPConnectionShortCircuit, error)
	PostMCPConnectionHook(ctx *BifrostContext, resp *BifrostMCPConnectResponse, bifrostErr *BifrostError) (*BifrostMCPConnectResponse, *BifrostError, error)
}

// MCPPluginNoOpHooks provides no-op implementations of PreMCPHook and PostMCPHook.
// Embed this in plugins that only want to implement an extension interface
// (e.g. MCPConnectionPlugin) and don't need to observe the generic hook surface.
//
// The plugin must still provide its own GetName and Cleanup (from BasePlugin).
type MCPPluginNoOpHooks struct{}

// PreMCPHook returns the request unchanged with no short-circuit.
func (MCPPluginNoOpHooks) PreMCPHook(_ *BifrostContext, req *BifrostMCPRequest) (*BifrostMCPRequest, *MCPPluginShortCircuit, error) {
	return req, nil, nil
}

// PostMCPHook returns the response and error unchanged.
func (MCPPluginNoOpHooks) PostMCPHook(_ *BifrostContext, resp *BifrostMCPResponse, bifrostErr *BifrostError) (*BifrostMCPResponse, *BifrostError, error) {
	return resp, bifrostErr, nil
}

// Plugin placement constants control where custom plugins execute relative to built-in plugins.
type PluginPlacement string

const (
	PluginPlacementPostBuiltin PluginPlacement = "post_builtin"
	PluginPlacementPreBuiltin  PluginPlacement = "pre_builtin"
	PluginPlacementBuiltin     PluginPlacement = "builtin"
	PluginPlacementDefault     PluginPlacement = PluginPlacementPostBuiltin
)

// PluginConfig is the configuration for a plugin.
// It contains the name of the plugin, whether it is enabled, and the configuration for the plugin.
type PluginConfig struct {
	Enabled   bool             `json:"enabled"`
	Name      string           `json:"name"`
	Path      *string          `json:"path,omitempty"`
	Version   *int16           `json:"version,omitempty"` // TODO: remove in v3.0
	Config    any              `json:"config,omitempty"`
	Placement *PluginPlacement `json:"placement,omitempty"` // "pre_builtin" or "post_builtin". Default: "post_builtin"
	Order     *int             `json:"order,omitempty"`     // Position within placement group. Lower = earlier. Default: 0

	// SemaphoreSize caps concurrent in-flight Inject calls the tracer will send this
	// plugin, if it implements ObservabilityPlugin. Generic (like Enabled) rather than
	// part of each plugin's own Config, since the tracer holds one semaphore per plugin
	// regardless of that plugin's internal shape. Zero/unset falls back to the tracer's
	// default (10000). Ignored by plugins that don't implement ObservabilityPlugin.
	SemaphoreSize *int `json:"semaphore_size,omitempty"`
	// InjectTimeout bounds a single Inject call, as a Go duration string (e.g. "5s").
	// Generic for the same reason as SemaphoreSize. Zero/unset falls back to the
	// tracer's default (5s). Ignored by plugins that don't implement ObservabilityPlugin.
	InjectTimeout *string `json:"inject_timeout,omitempty"`

	Type           *CustomPluginType     `json:"type,omitempty"`            // "go" (the default for a path) or "starlark"
	Source         *string               `json:"source,omitempty"`          // a Starlark plugin's script, inline
	SHA256         *string               `json:"sha256,omitempty"`          // hex digest a Starlark script loaded from path must match
	StarlarkLimits *StarlarkPluginLimits `json:"starlark_limits,omitempty"` // per-hook-call limits of a Starlark plugin
}

// CustomSource returns where the plugin's code comes from, or nil for a built-in plugin.
func (c *PluginConfig) CustomSource() *PluginSource {
	if c == nil || (c.Path == nil && c.Source == nil && c.Type == nil) {
		return nil
	}
	return &PluginSource{Type: c.Type, Path: c.Path, Source: c.Source, SHA256: c.SHA256, StarlarkLimits: c.StarlarkLimits}
}

// CustomPluginType is the kind of code a custom plugin is written in.
type CustomPluginType string

const (
	CustomPluginTypeGo       CustomPluginType = "go"       // a Go plugin built as a .so, loaded from path
	CustomPluginTypeStarlark CustomPluginType = "starlark" // a Starlark script, inline or loaded from path
)

// PluginSource is where a custom plugin's code comes from.
type PluginSource struct {
	Type           *CustomPluginType
	Path           *string // a .so or .star file, or an http(s) URL
	Source         *string // a Starlark script, inline
	SHA256         *string
	StarlarkLimits *StarlarkPluginLimits
}

// Kind returns the source's plugin type: the one set, else starlark for inline source and go for
// a path.
func (s *PluginSource) Kind() CustomPluginType {
	switch {
	case s.Type != nil:
		return *s.Type
	case s.Source != nil:
		return CustomPluginTypeStarlark
	}
	return CustomPluginTypeGo
}

// Validate checks that the source's fields fit its type.
func (s *PluginSource) Validate() error {
	switch s.Kind() {
	case CustomPluginTypeGo:
		if s.Path == nil || *s.Path == "" {
			return fmt.Errorf("a go plugin needs a path")
		}
		if s.Source != nil || s.SHA256 != nil || s.StarlarkLimits != nil {
			return fmt.Errorf("source, sha256 and starlark_limits apply to starlark plugins only")
		}
	case CustomPluginTypeStarlark:
		hasPath := s.Path != nil && *s.Path != ""
		if hasPath == (s.Source != nil) {
			return fmt.Errorf("a starlark plugin needs exactly one of source or path")
		}
		if s.SHA256 != nil && !hasPath {
			return fmt.Errorf("sha256 applies to a starlark script loaded from path")
		}
		if s.StarlarkLimits != nil {
			if err := s.StarlarkLimits.Validate(); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown plugin type %q: use go or starlark", s.Kind())
	}
	return nil
}

// ConfigMarshallerPlugin is optionally implemented by plugins that need custom
// config serialization. If a loaded plugin implements this interface, the server
// calls MarshalConfigForStorage before writing config to the DB, and RedactConfig
// when building API responses. Plugins that don't implement it are passed through
// unchanged — no registration or factory required.
type ConfigMarshallerPlugin interface {
	BasePlugin

	// MarshalConfigForStorage converts the raw config map (as received from the API)
	// into the canonical DB-storage format (e.g. *SecretVar fields as plain strings).
	MarshalConfigForStorage(config map[string]any) (map[string]any, error)
	// RedactConfig converts a stored config map into the API-response format,
	// masking sensitive literal values.
	// Returns an error if the config cannot be safely redacted; callers must not
	// return the raw map on error (fail-closed).
	RedactConfig(config map[string]any) (map[string]any, error)
}

// ObservabilityPlugin is an interface for plugins that receive completed traces
// for forwarding to observability backends (e.g., OTEL collectors, Datadog, etc.)
//
// ObservabilityPlugins are called asynchronously after the HTTP response has been
// written to the wire, ensuring they don't add latency to the client response.
//
// Plugins implementing this interface will:
// 1. Continue to work as regular plugins via PreLLMHook/PostLLMHook
// 2. Additionally receive completed traces via the Inject method
//
// Example backends: OpenTelemetry collectors, Datadog, Jaeger, Maxim, etc.
//
// Note: Go type assertion (plugin.(ObservabilityPlugin)) is used to identify
// plugins implementing this interface - no marker method is needed.
type ObservabilityPlugin interface {
	BasePlugin

	// Inject receives a completed trace for forwarding to observability backends.
	// This method is called asynchronously after the response has been written to the client.
	// The trace contains all spans that were added during request processing.
	//
	// Implementations should:
	// - Convert the trace to their backend's format
	// - Send the trace to the backend (can be async, but see retention note below)
	// - Handle errors gracefully (log and continue)
	//
	// The context passed is derived from a fresh background context (not the request
	// context), bounded by the plugin's inject timeout (see ObservabilityLimits).
	// Implementations that perform network I/O should propagate ctx into their client
	// calls so a hung backend is actually unblocked when the timeout fires, rather than
	// leaking the goroutine and its concurrency-budget slot indefinitely.
	//
	// Retention: implementations MUST NOT retain the *Trace pointer after Inject
	// returns. The caller releases the underlying trace back to a sync.Pool
	// immediately after Inject completes. If a plugin needs to forward the trace
	// asynchronously, it must copy the data it needs before returning.
	Inject(ctx context.Context, trace *Trace) error
}

// ObservabilityLimits configures how the tracer bounds a single observability plugin's
// Inject calls: how many may run concurrently, and how long any one call is allowed to take.
// Resolved from the plugin's generic PluginConfig.SemaphoreSize/InjectTimeout — plugins
// themselves have no say in this, the same way they don't decide their own Enabled state.
type ObservabilityLimits struct {
	// SemaphoreSize caps concurrent in-flight Inject calls for this plugin. A trace is
	// dropped for this plugin (not process-wide) when the cap is already saturated.
	// Zero/unset falls back to the tracer's default (10000).
	SemaphoreSize int
	// InjectTimeout bounds a single Inject call. Zero/unset falls back to the tracer's
	// default (5s).
	InjectTimeout time.Duration
}

// OverheadSpanConsumer is an optional interface an ObservabilityPlugin may implement
// to opt into receiving the internal overhead-breakdown spans (see
// IsOverheadBreakdownSpan). By default those spans are stripped from the trace before
// it reaches a connector, so they feed the log-detail overhead breakdown without
// inflating span volume in OTEL/Datadog/etc. The logging plugin implements this and
// returns true because it computes the breakdown from those spans; connectors that do
// not implement it receive the stripped trace. Type-asserted by the tracer, so no
// change is required of existing plugins.
type OverheadSpanConsumer interface {
	ConsumesOverheadSpans() bool
}

// RawPayloadConsumer opts a connector into raw provider bodies. Unimplemented means no.
type RawPayloadConsumer interface {
	ConsumesRawPayloads() bool
}

// Kinds of plugin a PluginTypeDeclarer can decline besides the pipeline PluginType values.
// Neither is ever reported in PluginStatus.Types. PluginTypeMCPConnection only counts together
// with PluginTypeMCP, since connection hooks run through the MCP pipeline.
const (
	PluginTypeObservability PluginType = "observability"
	PluginTypeMCPConnection PluginType = "mcp_connection"
)

// PluginTypeDeclarer is implemented by a plugin whose Go type has every hook method but whose
// hooks are only known at load time, such as a scripted plugin. DeclaresPluginType reports
// whether the plugin has any hook of kind t; a plugin that does not is left out of that kind's
// pipeline entirely instead of being called with a hook that does nothing. A plugin that does
// not implement PluginTypeDeclarer belongs to every kind whose interface its Go type satisfies.
//
// Use the As*Plugin functions below, never a bare type assertion, to decide whether a plugin
// joins a pipeline.
type PluginTypeDeclarer interface {
	DeclaresPluginType(t PluginType) bool
}

// declines reports whether p is a PluginTypeDeclarer that has no hook of kind t.
func declines(p BasePlugin, t PluginType) bool {
	d, ok := p.(PluginTypeDeclarer)
	return ok && !d.DeclaresPluginType(t)
}

// SamePluginInstance reports whether a and b are the same plugin instance. Pointers compare by
// address. A value-receiver plugin is the same instance when every map, slice, pointer, channel
// and function it holds is the same one and its other fields hold the same bits: a copy of a
// value is the same instance, and a value built separately, with maps of its own, is not.
// Functions compare by their code, so two values that differ only in what their closures capture
// count as one instance; a plugin whose instances must be told apart is a pointer.
func SamePluginInstance(a, b BasePlugin) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) {
		return false
	}
	if ta.Kind() == reflect.Pointer {
		return a == b
	}
	// A value is compared field by field, never with ==: a value holding a NaN does not equal
	// itself, and one holding a map, slice or function cannot be compared at all.
	return sameReferences(reflect.ValueOf(a), reflect.ValueOf(b))
}

// sameReferences compares two values of one type field by field, comparing maps, slices,
// pointers, channels and functions by what they point at rather than by their contents.
func sameReferences(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return a.Pointer() == b.Pointer()
	case reflect.Slice:
		return a.Pointer() == b.Pointer() && a.Len() == b.Len() && a.Cap() == b.Cap()
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() && b.IsNil()
		}
		return a.Elem().Type() == b.Elem().Type() && sameReferences(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if !sameReferences(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := 0; i < a.Len(); i++ {
			if !sameReferences(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Bool:
		return a.Bool() == b.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() == b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return a.Uint() == b.Uint()
	case reflect.Float32, reflect.Float64:
		return math.Float64bits(a.Float()) == math.Float64bits(b.Float())
	case reflect.Complex64, reflect.Complex128:
		x, y := a.Complex(), b.Complex()
		return math.Float64bits(real(x)) == math.Float64bits(real(y)) && math.Float64bits(imag(x)) == math.Float64bits(imag(y))
	case reflect.String:
		return a.String() == b.String()
	}
	return false
}

// AsLLMPlugin returns p as an LLMPlugin when it implements one and has not declined LLM hooks.
func AsLLMPlugin(p BasePlugin) (LLMPlugin, bool) {
	llm, ok := p.(LLMPlugin)
	if !ok || declines(p, PluginTypeLLM) {
		return nil, false
	}
	return llm, true
}

// AsMCPPlugin returns p as an MCPPlugin when it implements one and has not declined MCP hooks.
func AsMCPPlugin(p BasePlugin) (MCPPlugin, bool) {
	mcp, ok := p.(MCPPlugin)
	if !ok || declines(p, PluginTypeMCP) {
		return nil, false
	}
	return mcp, true
}

// AsA2APlugin returns p as an A2APlugin when it implements one and has not declined A2A hooks.
func AsA2APlugin(p BasePlugin) (A2APlugin, bool) {
	a2a, ok := p.(A2APlugin)
	if !ok || declines(p, PluginTypeA2A) {
		return nil, false
	}
	return a2a, true
}

// AsRelayPlugin returns p as a RelayPlugin when it implements one and has not declined relay hooks.
func AsRelayPlugin(p BasePlugin) (RelayPlugin, bool) {
	relay, ok := p.(RelayPlugin)
	if !ok || declines(p, PluginTypeRelay) {
		return nil, false
	}
	return relay, true
}

// AsHTTPTransportPlugin returns p as an HTTPTransportPlugin when it implements one and has not
// declined HTTP transport hooks.
func AsHTTPTransportPlugin(p BasePlugin) (HTTPTransportPlugin, bool) {
	http, ok := p.(HTTPTransportPlugin)
	if !ok || declines(p, PluginTypeHTTP) {
		return nil, false
	}
	return http, true
}

// AsObservabilityPlugin returns p as an ObservabilityPlugin when it implements one and has not
// declined Inject.
func AsObservabilityPlugin(p BasePlugin) (ObservabilityPlugin, bool) {
	obs, ok := p.(ObservabilityPlugin)
	if !ok || declines(p, PluginTypeObservability) {
		return nil, false
	}
	return obs, true
}

// AsMCPConnectionPlugin returns p as an MCPConnectionPlugin when it implements one and has
// declined neither MCP connection hooks nor MCP hooks. Connection hooks run only for the plugins
// in the MCP pipeline, so a declarer with connection hooks must declare PluginTypeMCP as well.
func AsMCPConnectionPlugin(p BasePlugin) (MCPConnectionPlugin, bool) {
	conn, ok := p.(MCPConnectionPlugin)
	if !ok || declines(p, PluginTypeMCPConnection) || declines(p, PluginTypeMCP) {
		return nil, false
	}
	return conn, true
}

// StarlarkPluginLimits bound what one hook call of a Starlark plugin may do. A zero field takes
// code mode's default for the same limit.
type StarlarkPluginLimits struct {
	MaxSteps        int `json:"max_steps,omitempty"`         // interpreter steps per hook call
	MaxMemoryBytes  int `json:"max_memory_bytes,omitempty"`  // memory a hook call may claim
	MaxValueBytes   int `json:"max_value_bytes,omitempty"`   // largest value converted into or out of a script
	MaxNestingDepth int `json:"max_nesting_depth,omitempty"` // deepest value converted into or out of a script
}

// WithDefaults fills every zero limit with code mode's default.
func (l StarlarkPluginLimits) WithDefaults() StarlarkPluginLimits {
	orDefault := func(value, fallback int) int {
		if value == 0 {
			return fallback
		}
		return value
	}
	return StarlarkPluginLimits{
		MaxSteps:        orDefault(l.MaxSteps, DefaultCodeModeMaxSteps),
		MaxMemoryBytes:  orDefault(l.MaxMemoryBytes, DefaultCodeModeMaxMemoryBytes),
		MaxValueBytes:   orDefault(l.MaxValueBytes, DefaultCodeModeMaxValueBytes),
		MaxNestingDepth: orDefault(l.MaxNestingDepth, DefaultCodeModeMaxNestingDepth),
	}
}

// Validate rejects negative limits and values outside the bounds code mode enforces.
func (l StarlarkPluginLimits) Validate() error {
	for _, field := range []struct {
		name  string
		value int
	}{
		{"max_steps", l.MaxSteps},
		{"max_memory_bytes", l.MaxMemoryBytes},
		{"max_value_bytes", l.MaxValueBytes},
		{"max_nesting_depth", l.MaxNestingDepth},
	} {
		if field.value < 0 {
			return fmt.Errorf("starlark plugin limit %s must not be negative", field.name)
		}
	}
	if l.MaxValueBytes != 0 && l.MaxValueBytes < MinCodeModeValueBytes {
		return fmt.Errorf("starlark plugin limit max_value_bytes must be at least %d", MinCodeModeValueBytes)
	}
	if l.MaxNestingDepth > MaxCodeModeNestingDepth {
		return fmt.Errorf("starlark plugin limit max_nesting_depth must be at most %d", MaxCodeModeNestingDepth)
	}
	return nil
}
