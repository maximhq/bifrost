// Package lib provides core functionality for the Bifrost HTTP service,
// including context propagation, header management, and integration with monitoring systems.
//
// This package handles the conversion of FastHTTP request contexts to Bifrost contexts,
// ensuring that important metadata and tracking information is preserved across the system.
// It supports propagation of both Prometheus metrics and Maxim tracing data through HTTP headers.
package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/valyala/fasthttp"
)

// requestTimeoutOverrideMax bounds the per-request x-bf-request-timeout
// override so a client cannot set a pathologically long deadline. Independent
// of any clamp on x-bf-stream-idle-timeout (#4805) -- the two headers are
// orthogonal, so their ceilings are set independently too. Tunable.
const requestTimeoutOverrideMax = 30 * time.Minute

// streamIdleTimeoutOverrideMax bounds the per-request x-bf-stream-idle-timeout
// override so a client cannot disable idle detection (or set a pathologically
// long window). For streaming, the per-chunk idle timer is the SOLE liveness
// governor -- the providers' streaming HTTP client carries no ReadTimeout (see
// the openai/vllm streamingClient field comments), so this clamp is the
// effective ceiling. Independent of requestTimeoutOverrideMax -- the two
// headers are orthogonal, so their ceilings are set independently too. Tunable.
const streamIdleTimeoutOverrideMax = 30 * time.Minute

const (
	// FastHTTPUserValueBifrostContext stores the active *schemas.BifrostContext on fasthttp.RequestCtx.
	// This allows transport middleware and request handlers to share the same context instance.
	FastHTTPUserValueBifrostContext = "__bifrost_context"
	// FastHTTPUserValueBifrostCancel stores the cancel func for the active shared Bifrost context.
	FastHTTPUserValueBifrostCancel = "__bifrost_context_cancel"
	// FastHTTPUserValueExtraFieldsInHeaders marks requests whose responses carry extra_fields as
	// x-bifrost-* headers instead of in the body (client.extra_fields_placement = "headers").
	FastHTTPUserValueExtraFieldsInHeaders = "__bifrost_extra_fields_in_headers"
	// FastHTTPUserValueLargeResponseMode marks requests that streamed a large response body.
	// It is used by transport middleware to avoid re-buffering response bodies for post-hooks.
	FastHTTPUserValueLargeResponseMode = "__bifrost_large_response_mode"
	// FastHTTPUserValueModelCatalogResolution stores model catalog resolution metadata
	// set by prepare*Request functions (and inline realtime catalog lookups) when a
	// provider was auto-resolved. Picked up centrally in ConvertToBifrostContext to
	// add the routing engine log via EmitModelCatalogRoutingLog.
	FastHTTPUserValueModelCatalogResolution = "__bifrost_model_catalog_resolution"
)

// ModelCatalogResolution carries the result of an automatic provider lookup so
// that ConvertToBifrostContext can emit the routing engine log in one place.
type ModelCatalogResolution struct {
	Model            string
	ResolvedProvider schemas.ModelProvider
	AllProviders     []schemas.ModelProvider
}

// EmitModelCatalogRoutingLog appends a RoutingEngineModelCatalog log entry and
// engines-used marker to bifrostCtx for an inline catalog resolution. Used by
// DirectKeyFromHeaders builds the caller's own provider key from the request headers, under the
// same gate on every route: the server setting and the x-bf-direct-key: true header. The key is
// the bearer token, else x-api-key, else x-goog-api-key; a virtual key is never a direct key.
func DirectKeyFromHeaders(store HandlerStore, directKey, authorization, xAPIKey, xGoogAPIKey string) (schemas.Key, bool) {
	if store == nil || !store.ShouldAllowDirectKeys() || directKey != "true" {
		return schemas.Key{}, false
	}
	isProviderKey := func(v string) bool {
		return v != "" && !strings.HasPrefix(strings.ToLower(v), governance.VirtualKeyPrefix)
	}
	var apiKey string
	if strings.HasPrefix(strings.ToLower(authorization), "bearer ") {
		if v := strings.TrimSpace(authorization[7:]); isProviderKey(v) {
			apiKey = v
		}
	}
	if apiKey == "" {
		if v := strings.TrimSpace(xAPIKey); isProviderKey(v) {
			apiKey = v
		} else if v := strings.TrimSpace(xGoogAPIKey); isProviderKey(v) {
			apiKey = v
		}
	}
	if apiKey == "" {
		return schemas.Key{}, false
	}
	return schemas.Key{
		ID:     "header-provided",
		Name:   "header-provided",
		Value:  schemas.SecretVar{Val: apiKey},
		Models: []string{},
		Weight: 1.0,
	}, true
}

// ConvertToBifrostContext (normal HTTP path) and by realtime handlers that
// bypass it (WebRTC, realtime client_secrets) so all paths emit observability
// in the same shape regardless of which routing layer did the lookup.
func EmitModelCatalogRoutingLog(bifrostCtx *schemas.BifrostContext, res *ModelCatalogResolution) {
	if bifrostCtx == nil || res == nil {
		return
	}
	providerStrs := make([]string, len(res.AllProviders))
	for i, p := range res.AllProviders {
		providerStrs[i] = string(p)
	}
	bifrostCtx.AppendRoutingEngineLog(schemas.RoutingEngineModelCatalog, schemas.LogLevelInfo, fmt.Sprintf(
		"No provider specified for model %s, found %d options in model catalog: [%s], selected: %s",
		res.Model, len(res.AllProviders), strings.Join(providerStrs, ", "), res.ResolvedProvider,
	))
	schemas.AppendToContextList(bifrostCtx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineModelCatalog)
}

// ParseSessionIDFromBaggage extracts the session-id baggage member value.
// It supports simple W3C baggage parsing sufficient for log grouping.
func ParseSessionIDFromBaggage(header string) string {
	for _, member := range strings.Split(header, ",") {
		member = strings.TrimSpace(member)
		if member == "" {
			continue
		}

		parts := strings.SplitN(member, ";", 2)
		kv := strings.SplitN(strings.TrimSpace(parts[0]), "=", 2)
		if len(kv) != 2 {
			continue
		}

		key := strings.ToLower(strings.TrimSpace(kv[0]))
		value := strings.TrimSpace(kv[1])
		if key != "session-id" || value == "" {
			continue
		}
		sessionID, ok := schemas.NormalizeSessionID(value)
		if !ok {
			if logger != nil {
				// Length only, never the value: baggage is caller-controlled.
				logger.Warn("baggage session-id exceeds %d runes, ignoring: length=%d", schemas.MaxSessionIDLength, utf8.RuneCountInString(value))
			}
			continue
		}
		return sessionID
	}
	return ""
}

// ResolveHarnessSessionID returns the first non-empty header from
// schemas.HarnessSessionHeaders, in that list's priority order. Coding harnesses
// (Claude Code, Codex CLI, OpenCode) already send a session identifier on every
// request under their own header name; honoring it means their traffic gets key
// stickiness and OTEL session grouping without the caller setting x-bf-session-id.
//
// headers must be keyed by lowercased header name. Values are trimmed and
// rejected past schemas.MaxSessionIDLength so no ingestion path can plant an
// oversized KV lookup key or trace attribute. Callers are responsible for
// preferring an explicit x-bf-session-id over this result.
func ResolveHarnessSessionID(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	for _, name := range schemas.HarnessSessionHeaders {
		raw := headers[name]
		if strings.TrimSpace(raw) == "" {
			continue
		}
		sessionID, ok := schemas.NormalizeSessionID(raw)
		if !ok {
			if logger != nil {
				// Don't echo the value: harness session headers are caller-controlled.
				logger.Warn("%s exceeds %d runes, ignoring: length=%d", name, schemas.MaxSessionIDLength, utf8.RuneCountInString(strings.TrimSpace(raw)))
			}
			continue
		}
		return sessionID
	}
	return ""
}

// ResolveSessionIDFromHeaders returns the session ID for a request from a
// lowercased header map. An explicit x-bf-session-id decides the outcome
// whenever the caller sends one: if it is valid it wins, and if it is oversized
// the request gets no session at all rather than silently adopting a harness
// header, because substituting a different session identity for the one the
// caller asked for is worse than having none. Only when no explicit header is
// present do the harness headers apply.
func ResolveSessionIDFromHeaders(headers map[string]string) string {
	if raw := headers["x-bf-session-id"]; strings.TrimSpace(raw) != "" {
		sessionID, ok := schemas.NormalizeSessionID(raw)
		if !ok {
			if logger != nil {
				// Length only, never the value: x-bf-session-id is caller-controlled.
				logger.Warn("x-bf-session-id exceeds %d runes, ignoring: length=%d", schemas.MaxSessionIDLength, utf8.RuneCountInString(strings.TrimSpace(raw)))
			}
			return ""
		}
		return sessionID
	}
	return ResolveHarnessSessionID(headers)
}

// ApplySessionTTLHeader applies an x-bf-session-ttl value to ctx: a Go
// duration or a whole number of seconds. A value that is neither, is not
// positive, or is more seconds than a duration holds is ignored so the default
// session TTL applies. HTTP requests and WebSocket session setup both read the
// header through this function.
func ApplySessionTTLHeader(ctx *schemas.BifrostContext, value string) {
	value = strings.TrimSpace(value)
	ttl, err := time.ParseDuration(value)
	if err != nil {
		seconds, parseErr := strconv.ParseInt(value, 10, 64)
		if parseErr != nil || seconds <= 0 || seconds > int64(math.MaxInt64/time.Second) {
			return
		}
		ttl = time.Duration(seconds) * time.Second
	}
	if ttl > 0 {
		ctx.SetValue(schemas.BifrostContextKeySessionTTL, ttl)
	}
}

// ApplySessionAffinityHeader applies an x-bf-session-affinity value to ctx:
// on/true/1 or off/false/0 in any case. Off keeps the session id for logs
// without letting it pin the request; anything else is ignored. HTTP requests
// and WebSocket session setup both read the header through this function.
func ApplySessionAffinityHeader(ctx *schemas.BifrostContext, value string) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "1":
		ctx.SetValue(schemas.BifrostContextKeySessionAffinity, true)
	case "off", "false", "0":
		ctx.SetValue(schemas.BifrostContextKeySessionAffinity, false)
	default:
		if logger != nil {
			logger.Warn("x-bf-session-affinity is not on or off, ignoring")
		}
	}
}

// ResolveSessionIDFromRequest is ResolveSessionIDFromHeaders for callers that
// hold a fasthttp header rather than the lowercased header map
// ConvertToBifrostContext builds, notably the tracing middleware, which runs
// before context conversion.
//
// Keys are lowercased during iteration rather than read with Peek so the result
// never depends on fasthttp header-name normalization, which does not fold the
// underscore forms Codex CLI still sends.
func ResolveSessionIDFromRequest(h *fasthttp.RequestHeader) string {
	if h == nil {
		return ""
	}
	headers := make(map[string]string, h.Len())
	h.All()(func(key, value []byte) bool {
		headers[strings.ToLower(string(key))] = string(value)
		return true
	})
	return ResolveSessionIDFromHeaders(headers)
}

// ExtraFieldsInHeaders reports whether this request's responses carry extra_fields as headers
// instead of in the body. ConvertToBifrostContext marks the request from client config.
func ExtraFieldsInHeaders(ctx *fasthttp.RequestCtx) bool {
	if ctx == nil {
		return false
	}
	inHeaders, _ := ctx.UserValue(FastHTTPUserValueExtraFieldsInHeaders).(bool)
	return inHeaders
}

// ConvertToBifrostContext converts a FastHTTP RequestCtx to a Bifrost context,
// preserving important header values for monitoring and tracing purposes.
//
// The function processes several types of special headers:
// 1. Dimension Headers (x-bf-dim-*):
//   - All headers prefixed with 'x-bf-dim-' are collected into a map[string]string stored under
//     schemas.BifrostContextKeyDimensions and are forwarded to all observability integrations
//     (internal logs, OTEL spans, Prometheus custom labels, Datadog, etc.).
//   - The prefix is stripped and the remainder becomes the dimension key.
//   - Example: 'x-bf-dim-environment' with value 'production' stores {"environment": "production"}.
//
// 1a. Prometheus Headers (x-bf-prom-*) [REMOVED — use x-bf-dim-* instead]:
//   - No longer consumed by anything. Still swallowed here so they neither leak
//     into unified dimensions nor get forwarded to the provider.
//
// 2. Maxim Tracing Headers (x-bf-maxim-*):
//   - Specifically handles 'x-bf-maxim-traceID' and 'x-bf-maxim-generationID'
//   - These headers enable trace correlation across service boundaries
//   - Values are stored using Maxim's context keys for consistency
//
// 3. MCP Headers (x-bf-mcp-*):
//   - Specifically handles 'x-bf-mcp-include-clients' and 'x-bf-mcp-include-tools' (include-only filtering)
//   - These headers enable MCP client and tool filtering
//   - Values are stored using MCP context keys for consistency
//
// 4. Governance Headers:
//   - x-bf-vk: Virtual key for governance (required for governance to work)
//
// 5. API Key Headers:
//   - Authorization: Bearer token format only (e.g., "Bearer sk-...") - OpenAI style
//   - x-api-key: Direct API key value - Anthropic style
//   - x-goog-api-key: Direct API key value - Google Gemini style
// 	 - x-bf-api-key references a stored API key name rather than the raw secret.
//   - Keys are extracted and stored in the context using schemas.BifrostContextKey
//   - This enables explicit key usage for requests via headers
//
// 6. Cancellable Context:
//   - Creates a cancellable context that can be used to cancel upstream requests when clients disconnect
//   - A watcher peeks at the client socket and cancels the context when the client closes it
//     before anything was written back (silent upstream, retry backoff), see clientdisconnect.go
//   - Streaming handlers additionally cancel when an SSE write fails
//   - Also useful for non-streaming requests to allow provider-level cancellation
//
// 7. Extra Headers (x-bf-eh-*):
//   - Any header starting with 'x-bf-eh-' is collected and added to the map stored under schemas.BifrostContextKeyExtraHeaders
//   - The prefix is stripped, the remainder is lower-cased, and duplicate names append values
//   - This allows callers to send arbitrary context metadata without needing to extend the public schema
//
// 8. Session Stickiness Headers:
//   - x-bf-session-id: Session identifier for key binding (reuse same key across requests).
//     When absent, falls back to the coding-harness session headers listed in
//     schemas.HarnessSessionHeaders (Claude Code, Codex CLI, OpenCode).
//   - x-bf-session-ttl: Per-request TTL override (duration string e.g. "30m" or seconds integer)
//
// 9. Raw Capture Headers (per-request override of provider config; accepts "true" or "false"):
//   - x-bf-send-back-raw-request: include raw provider request in the BifrostResponse returned to the caller
//   - x-bf-prompt-cache-auto-inject: override prompt_cache.auto_inject for this request
//   - x-bf-send-back-raw-response: include raw provider response in the BifrostResponse returned to the caller
//   - x-bf-store-raw-request-response: capture raw request/response for logging only (stripped from client response)
//
// 10. Request Timeout Header:
//   - x-bf-request-timeout: per-request total request/stream deadline (duration string e.g. "5m" or
//     seconds integer). Independent of x-bf-stream-idle-timeout -- setting one does not affect the
//     other. Clamped to requestTimeoutOverrideMax.
//
// 10a. Stream Idle Timeout Header:
//   - x-bf-stream-idle-timeout: per-request override of the per-chunk stream idle timeout
//     (duration string e.g. "540s"/"9m" or a seconds integer). Lets one consumer widen the
//     idle window without changing the provider's global stream_idle_timeout_in_seconds
//     (which affects every consumer of that provider). Independent of x-bf-request-timeout --
//     setting one does not affect the other. Clamped to streamIdleTimeoutOverrideMax.

// Parameters:
//   - ctx: The FastHTTP request context containing the original headers
//   - store: HandlerStore providing per-request policy flags and header matchers
//
// Returns:
//   - *schemas.BifrostContext: A new cancellable context containing the propagated values
//   - context.CancelFunc: Function to cancel the context (should be called when request completes)
//
// Example Usage:
//
//	fastCtx := &fasthttp.RequestCtx{...}
//	bifrostCtx, cancel := ConvertToBifrostContext(fastCtx, handlerStore)
//	defer cancel() // Ensure cleanup
//	// bifrostCtx now contains propagated header values including Prometheus metrics,
//	// Maxim tracing data, MCP filters, governance keys, API keys, cache settings,
//	// session stickiness, and extra headers

// ClientForwardedIP returns the leftmost X-Forwarded-For entry, else X-Real-IP, else "".
// Both headers are caller-controlled and not verified unless a trusted proxy overwrites them.
func ClientForwardedIP(ctx *fasthttp.RequestCtx) string {
	if xff := strings.TrimSpace(string(ctx.Request.Header.Peek("X-Forwarded-For"))); xff != "" {
		if first, _, found := strings.Cut(xff, ","); found {
			return strings.TrimSpace(first)
		}
		return xff
	}
	return strings.TrimSpace(string(ctx.Request.Header.Peek("X-Real-IP")))
}

// matchMCPHeaderAllowlist reports how the MCP clients' combined allowed_extra_headers covers
// header: named when an entry other than "*" matches it, allowed when any entry does.
func matchMCPHeaderAllowlist(allowlist schemas.WhiteList, header string) (named, allowed bool) {
	for _, entry := range allowlist {
		if entry == "*" {
			allowed = true
			continue
		}
		if schemas.MatchEntry(entry, header) {
			return true, true
		}
	}
	return false, allowed
}

func ConvertToBifrostContext(ctx *fasthttp.RequestCtx, store HandlerStore) (*schemas.BifrostContext, context.CancelFunc) {
	// "transport-context" overhead phase: building the request-scoped BifrostContext —
	// child-context alloc, request-id resolution, and the full request-header iteration
	// that populates dimensions/tags/mcp-header maps. It runs inside the root http.request
	// span but on no phase span, so it would otherwise fold into the residual "core"
	// bucket. The tracer + root span live on the fasthttp ctx (set by TracingMiddleware),
	// so this parents to the root span. Nil-safe when no trace is active.
	if t, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok && t != nil {
		if _, h := t.StartSpanID(ctx, "transport-context", schemas.SpanKindInternal); h != nil {
			defer t.EndSpan(h, schemas.SpanStatusOk, "")
		}
	}

	var matcher *HeaderMatcher
	mcpHeaderCombinedAllowlist := schemas.WhiteList{}
	allowPerRequestStorageOverride := false
	allowPerRequestRawOverride := false
	if store != nil {
		matcher = store.GetHeaderMatcher()
		mcpHeaderCombinedAllowlist = store.GetMCPHeaderCombinedAllowlist()
		allowPerRequestStorageOverride = store.ShouldAllowPerRequestStorageOverride()
		allowPerRequestRawOverride = store.ShouldAllowPerRequestRawOverride()
		if store.ShouldSendExtraFieldsInHeaders() {
			ctx.SetUserValue(FastHTTPUserValueExtraFieldsInHeaders, true)
		}
	}
	// Reuse a shared request-scoped context when available.
	var bifrostCtx *schemas.BifrostContext
	var cancel context.CancelFunc
	if existing, ok := ctx.UserValue(FastHTTPUserValueBifrostContext).(*schemas.BifrostContext); ok && existing != nil {
		if existingCancel, ok := ctx.UserValue(FastHTTPUserValueBifrostCancel).(context.CancelFunc); ok && existingCancel != nil {
			bifrostCtx = existing
			cancel = existingCancel
		} else {
			// Create one cancellable child context and promote it as the shared context.
			// A context seeded by a transport hook (large-payload detection) takes this
			// path, so the client socket is watched here too; the branch above, where a
			// cancel func already exists, means a watcher is already running.
			bifrostCtx, cancel = schemas.NewBifrostContextWithCancel(existing)
			startClientDisconnectWatcher(ctx.Conn(), bifrostCtx, cancel)
			ctx.SetUserValue(FastHTTPUserValueBifrostContext, bifrostCtx)
			ctx.SetUserValue(FastHTTPUserValueBifrostCancel, cancel)
		}
	}
	if bifrostCtx == nil {
		// Create cancellable context for requests that don't have a shared context yet.
		parent := context.Context(ctx)
		func() {
			// Zero-value fasthttp.RequestCtx can panic on Done(); fall back safely.
			defer func() {
				if recover() != nil {
					parent = context.Background()
				}
			}()
			_ = ctx.Done()
		}()
		bifrostCtx, cancel = schemas.NewBifrostContextWithCancel(parent)
		// Cancel the request when the client closes its socket while the handler
		// is still waiting on core; fasthttp offers no per-request Done (#7035).
		startClientDisconnectWatcher(ctx.Conn(), bifrostCtx, cancel)
		ctx.SetUserValue(FastHTTPUserValueBifrostContext, bifrostCtx)
		ctx.SetUserValue(FastHTTPUserValueBifrostCancel, cancel)
	}

	// Preserve existing request-id if already present on the shared context.
	if existingRequestID, ok := bifrostCtx.Value(schemas.BifrostContextKeyRequestID).(string); !ok || existingRequestID == "" {
		// First, check if x-request-id header exists
		requestID := string(ctx.Request.Header.Peek("x-request-id"))
		if requestID == "" {
			requestID = uuid.New().String()
		}
		bifrostCtx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	}
	// The request-id above may be caller-supplied (x-request-id), so it cannot be
	// trusted as a billing-idempotency identity: two unrelated requests sharing a
	// chosen ID would collide on the billing key and the second would settle for
	// free. The nonce is minted here, never read from any header, and mixed into
	// the governance billing key so that key is unforgeable. Preserved when
	// already present so both terminal paths of one physical call (success vs
	// cancellation) read the same value and still dedupe against each other.
	if existingNonce, ok := bifrostCtx.Value(schemas.BifrostContextKeyBillingNonce).(string); !ok || existingNonce == "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyBillingNonce, uuid.New().String())
	}
	// Populating all user values from the request context
	ctx.VisitUserValuesAll(func(key, value any) {
		bifrostCtx.SetValue(key, value)
	})

	// When a prepare*Request function resolved a provider via the model catalog,
	// it stores the resolution info on the fasthttp context. Emit the routing
	// engine log and mark the engine as used centrally here.
	if res, ok := ctx.UserValue(FastHTTPUserValueModelCatalogResolution).(*ModelCatalogResolution); ok && res != nil {
		EmitModelCatalogRoutingLog(bifrostCtx, res)
	}

	// Initialize tags map for collecting maxim tags
	maximTags := make(map[string]string)
	// Initialize dimensions map for x-bf-dim-* headers
	dimensions := make(map[string]string)
	// Initialize extra headers map for headers prefixed with x-bf-eh-
	extraHeaders := make(map[string][]string)
	// Initialize extra headers map for headers in the mcp header combined allowlist
	mcpExtraHeaders := make(map[string][]string)
	// Security denylist of header names that should never be accepted (case-insensitive)
	// This denylist is always enforced regardless of user configuration
	securityDenylist := map[string]bool{
		"proxy-authorization": true,
		"cookie":              true,
		"host":                true,
		"content-length":      true,
		"connection":          true,
		"transfer-encoding":   true,

		// prevent auth/key overrides via x-bf-eh-*
		"x-api-key":       true,
		"x-goog-api-key":  true,
		"xi-api-key":      true,
		"x-bf-api-key":    true,
		"x-bf-api-key-id": true,
		"x-bf-vk":         true,
		"x-bf-direct-key": true,
	}

	// Debug: Log header matcher state
	if logger != nil {
		if matcher != nil {
			logger.Debug("headerMatcher hasAllowlist=%v, hasDenylist=%v", matcher.HasAllowlist(), matcher.hasDenylist)
		} else {
			logger.Debug("headerMatcher is nil (allow all)")
		}
	}

	// Then process other headers
	ctx.Request.Header.All()(func(key, value []byte) bool {
		keyStr := strings.ToLower(string(key))
		if keyStr == "baggage" {
			if sessionID := ParseSessionIDFromBaggage(string(value)); sessionID != "" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyParentRequestID, sessionID)
			}
			return true
		}
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-dim-"); ok && labelName != "" {
			if labelName != "path" && labelName != "method" {
				dimensions[labelName] = string(value)
			}
			return true
		}
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-prom-"); ok && labelName != "" {
			// x-bf-prom-* is a removed legacy prefix. Swallow it so it neither flows
			// into unified dimensions (logs/OTEL/Maxim/etc) nor is forwarded upstream.
			return true
		}
		// Checking for maxim headers
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-maxim-"); ok {
			switch labelName {
			case string(maxim.GenerationIDKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			case string(maxim.TraceIDKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			case string(maxim.SessionIDKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			case string(maxim.TraceNameKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			case string(maxim.GenerationNameKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			case string(maxim.LogRepoIDKey):
				bifrostCtx.SetValue(schemas.BifrostContextKey(labelName), string(value))
			default:
				// apart from these all headers starting with x-bf-maxim- are keys for tags
				// collect them in the maximTags map
				maximTags[labelName] = string(value)
			}
			return true
		}
		// MCP control headers (include-only filtering)
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-mcp-"); ok {
			switch labelName {
			case "include-clients":
				fallthrough
			case "include-tools":
				// Parse comma-separated values into []string
				valueStr := string(value)
				var parsedValues []string
				if valueStr != "" {
					// Split by comma and trim whitespace
					for _, v := range strings.Split(valueStr, ",") {
						if trimmed := strings.TrimSpace(v); trimmed != "" {
							parsedValues = append(parsedValues, trimmed)
						}
					}
				} else {
					parsedValues = []string{""}
				}
				bifrostCtx.SetValue(schemas.BifrostContextKey("mcp-"+labelName), parsedValues)
				return true
			}
		}
		// Handle MCP session ID header (x-bf-mcp-session-id): a client-issued
		// opaque identifier used for session-mode per-user OAuth flows. Any
		// non-empty string the caller can re-present on subsequent /mcp calls.
		// schemas.NormalizeSessionID applies the same cap as every other session
		// ingestion path, so none of them can accept a lookup key the others reject.
		if keyStr == "x-bf-mcp-session-id" {
			if raw := strings.TrimSpace(string(value)); raw != "" {
				v, ok := schemas.NormalizeSessionID(raw)
				if !ok {
					// Don't echo any of the value: x-bf-mcp-session-id is a
					// re-presentable lookup key for session-mode OAuth; the
					// length alone is enough for debugging.
					if logger != nil {
						logger.Warn("x-bf-mcp-session-id exceeds %d runes, ignoring: length=%d", schemas.MaxSessionIDLength, utf8.RuneCountInString(raw))
					}
					return true
				}
				bifrostCtx.SetValue(schemas.BifrostContextKeyMCPSessionID, v)
			}
			return true
		}
		// Handle virtual key header (x-bf-vk, authorization, x-api-key, x-goog-api-key, api-key, xi-api-key headers)
		if keyStr == string(schemas.BifrostContextKeyVirtualKey) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		if keyStr == "authorization" {
			valueStr := string(value)
			// Only accept Bearer token format: "Bearer ..."
			if strings.HasPrefix(strings.ToLower(valueStr), "bearer ") {
				authHeaderValue := strings.TrimSpace(valueStr[7:]) // Remove "Bearer " prefix
				if authHeaderValue != "" && strings.HasPrefix(strings.ToLower(authHeaderValue), governance.VirtualKeyPrefix) {
					bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, authHeaderValue)
					return true
				}
			}
		}
		if keyStr == "x-api-key" && strings.HasPrefix(strings.ToLower(string(value)), governance.VirtualKeyPrefix) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		if keyStr == "x-goog-api-key" && strings.HasPrefix(strings.ToLower(string(value)), governance.VirtualKeyPrefix) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		if keyStr == "api-key" && strings.HasPrefix(strings.ToLower(string(value)), governance.VirtualKeyPrefix) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		if keyStr == "xi-api-key" && strings.HasPrefix(strings.ToLower(string(value)), governance.VirtualKeyPrefix) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		// Azure AI Speech clients send their key as Ocp-Apim-Subscription-Key.
		if keyStr == "ocp-apim-subscription-key" && strings.HasPrefix(strings.ToLower(string(value)), governance.VirtualKeyPrefix) {
			bifrostCtx.SetValue(schemas.BifrostContextKeyVirtualKey, string(value))
			return true
		}
		if keyStr == "x-bf-api-key" {
			if keyName := strings.TrimSpace(string(value)); keyName != "" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyAPIKeyName, keyName)
			}
			return true
		}
		if keyStr == "x-bf-api-key-id" {
			if keyID := strings.TrimSpace(string(value)); keyID != "" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyAPIKeyID, keyID)
			}
			return true
		}
		// Handle cache key header (x-bf-cache-key)
		if keyStr == "x-bf-cache-key" {
			bifrostCtx.SetValue(semanticcache.CacheKey, string(value))
			return true
		}
		// Handle cache TTL header (x-bf-cache-ttl)
		if keyStr == "x-bf-cache-ttl" {
			valueStr := string(value)
			var ttlDuration time.Duration
			var err error

			// First try to parse as duration (e.g., "30s", "5m", "1h")
			if ttlDuration, err = time.ParseDuration(valueStr); err != nil {
				// If that fails, try to parse as plain number and treat as seconds
				if seconds, parseErr := strconv.Atoi(valueStr); parseErr == nil && seconds > 0 {
					ttlDuration = time.Duration(seconds) * time.Second
					err = nil // Reset error since we successfully parsed as seconds
				}
			}

			if err == nil {
				bifrostCtx.SetValue(semanticcache.CacheTTLKey, ttlDuration)
			}
			// If both parsing attempts fail, we silently ignore the header and use default TTL
			return true
		}
		// Cache threshold header
		if keyStr == "x-bf-cache-threshold" {
			threshold, err := strconv.ParseFloat(string(value), 64)
			if err == nil {
				// Clamp threshold to the inclusive range [0.0, 1.0]
				if threshold < 0.0 {
					threshold = 0.0
				} else if threshold > 1.0 {
					threshold = 1.0
				}
				bifrostCtx.SetValue(semanticcache.CacheThresholdKey, threshold)
			}
			// If parsing fails, silently ignore the header (no context value set)
			return true
		}
		// Cache type header
		if keyStr == "x-bf-cache-type" {
			bifrostCtx.SetValue(semanticcache.CacheTypeKey, semanticcache.CacheType(string(value)))
			return true
		}
		// Cache no store header
		if keyStr == "x-bf-cache-no-store" {
			// A boolean header: "true" in any casing, with surrounding space ignored.
			if strings.EqualFold(strings.TrimSpace(string(value)), "true") {
				bifrostCtx.SetValue(semanticcache.CacheNoStoreKey, true)
			}
			return true
		}
		// Session stickiness: session ID for key binding. Consumed here so the
		// header is not forwarded to the provider by the direct-forwarding path
		// below; the value itself is resolved once after this loop, by the same
		// function the tracing middleware calls, so the two cannot disagree.
		if keyStr == "x-bf-session-id" {
			return true
		}
		// Session stickiness: per-request TTL override (duration string or seconds integer)
		if keyStr == "x-bf-session-ttl" {
			ApplySessionTTLHeader(bifrostCtx, string(value))
			return true
		}
		// Session affinity: whether this request lets its session decide where it goes.
		if keyStr == "x-bf-session-affinity" {
			ApplySessionAffinityHeader(bifrostCtx, string(value))
			return true
		}
		// Per-request total request/stream deadline override (duration string or
		// seconds integer). Independent of x-bf-stream-idle-timeout -- setting one
		// does not affect the other; a caller wanting both dimensions extended
		// must set both headers. Enforced in core (see armRequestTimeout).
		if keyStr == "x-bf-request-timeout" {
			valueStr := strings.TrimSpace(string(value))
			var reqDuration time.Duration
			var err error
			if reqDuration, err = time.ParseDuration(valueStr); err != nil {
				if seconds, parseErr := strconv.Atoi(valueStr); parseErr == nil && seconds > 0 {
					// Clamp in seconds, before converting: seconds*time.Second
					// overflows int64 past ~292 years and wraps, so a large
					// value can land back on a small positive duration (or a
					// negative one) that the clamp below would accept as-is.
					if maxSeconds := int(requestTimeoutOverrideMax / time.Second); seconds > maxSeconds {
						seconds = maxSeconds
					}
					reqDuration = time.Duration(seconds) * time.Second
					err = nil
				}
			}
			if err == nil && reqDuration > 0 {
				if reqDuration > requestTimeoutOverrideMax {
					reqDuration = requestTimeoutOverrideMax
				}
				bifrostCtx.SetValue(schemas.BifrostContextKeyRequestTimeout, reqDuration)
			}
			return true
		}
		// Per-request stream idle-timeout override (duration string e.g. "540s"/"9m"
		// or a seconds integer). Lets one consumer -- scoped by the virtual key that
		// selects sending this header -- widen the per-chunk idle window WITHOUT
		// changing the provider's global stream_idle_timeout_in_seconds (which
		// affects every consumer of that provider). Picked up downstream by
		// providerUtils.GetStreamIdleTimeout, because SetStreamIdleTimeoutIfEmpty
		// yields to a value already present on the context. Independent of
		// x-bf-request-timeout -- setting one does not affect the other. Clamped
		// to streamIdleTimeoutOverrideMax so a client cannot disable idle detection.
		if keyStr == "x-bf-stream-idle-timeout" {
			valueStr := strings.TrimSpace(string(value))
			var idleDuration time.Duration
			var err error
			if idleDuration, err = time.ParseDuration(valueStr); err != nil {
				if seconds, parseErr := strconv.Atoi(valueStr); parseErr == nil && seconds > 0 {
					// Clamp in seconds, before converting -- see the identical
					// overflow note on x-bf-request-timeout above.
					if maxSeconds := int(streamIdleTimeoutOverrideMax / time.Second); seconds > maxSeconds {
						seconds = maxSeconds
					}
					idleDuration = time.Duration(seconds) * time.Second
					err = nil
				}
			}
			if err == nil && idleDuration > 0 {
				if idleDuration > streamIdleTimeoutOverrideMax {
					idleDuration = streamIdleTimeoutOverrideMax
				}
				bifrostCtx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleDuration)
			}
			return true
		}
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-eh-"); ok {
			// Skip empty header names after prefix removal
			if labelName == "" {
				return true
			}
			// Normalize header name to lowercase
			labelName = strings.ToLower(labelName)
			// Validate against security denylist (always enforced)
			if securityDenylist[labelName] {
				return true
			}
			// Apply configurable header filter
			if matcher != nil && !matcher.ShouldAllow(labelName) {
				return true
			}
			// Append header value (allow multiple values for the same header)
			extraHeaders[labelName] = append(extraHeaders[labelName], string(value))
			return true
		}
		// Async webhook header: names the webhook endpoint to notify when the
		// async job finishes. Carried as-is; the submit path validates it.
		// Handled before direct forwarding: an allowlist that matches this
		// reserved header would otherwise forward-and-return below, dropping the
		// endpoint name so the job runs with no notification.
		if keyStr == "x-bf-async-webhook" {
			valueStr := strings.TrimSpace(string(value))
			if valueStr != "" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyAsyncWebhookEndpoint, valueStr)
			}
			return true
		}
		mcpNamed, mcpAllowed := matchMCPHeaderAllowlist(mcpHeaderCombinedAllowlist, keyStr)
		// A header an MCP client names always goes to MCP servers, and to providers
		// only when the global allowlist names it too and the global filter passes it.
		if mcpNamed {
			mcpExtraHeaders[keyStr] = append(mcpExtraHeaders[keyStr], string(value))
			if !matcher.NamesAllow(keyStr) {
				return true
			}
		}
		// Direct header forwarding: when allowlist is configured, any header explicitly
		// in the allowlist can be forwarded directly without the x-bf-eh- prefix.
		// This enables forwarding arbitrary headers like "anthropic-beta" directly.
		// Only applies when allowlist is non-empty (backward compatible).
		if matcher != nil && matcher.HasAllowlist() {
			if matcher.MatchesAllow(keyStr) {
				// Skip reserved x-bf-* headers (handled separately)
				if strings.HasPrefix(keyStr, "x-bf-") {
					return true
				}
				// Validate against security denylist (always enforced)
				if securityDenylist[keyStr] {
					return true
				}
				// Check denylist
				if matcher.MatchesDeny(keyStr) {
					return true
				}
				// Forward the header directly with its original name
				if logger != nil {
					logger.Debug("forwarding header via allowlist: %s", keyStr)
				}
				extraHeaders[keyStr] = append(extraHeaders[keyStr], string(value))
				if mcpAllowed && !mcpNamed {
					mcpExtraHeaders[keyStr] = append(mcpExtraHeaders[keyStr], string(value))
				}
				return true
			}
		}
		// Handle MCP extra headers
		if mcpAllowed {
			mcpExtraHeaders[keyStr] = append(mcpExtraHeaders[keyStr], string(value))
			return true
		}
		// Raw capture headers — all three support "true"/"false" to fully override the
		// provider-level config for this request.
		if keyStr == "x-bf-send-back-raw-request" {
			if b, err := strconv.ParseBool(string(value)); err == nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawRequest, b)
			}
			return true
		}
		// Per-request override of prompt_cache.auto_inject. Fully overrides the
		// provider config for this request in both directions, so a caller can opt a
		// single request in without changing config, or opt one out when the provider
		// has it on. The model capability gate still applies.
		if keyStr == "x-bf-prompt-cache-auto-inject" {
			if b, err := strconv.ParseBool(string(value)); err == nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeyPromptCacheAutoInject, b)
			}
			return true
		}
		if keyStr == "x-bf-send-back-raw-response" {
			if b, err := strconv.ParseBool(string(value)); err == nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawResponse, b)
			}
			return true
		}
		if keyStr == "x-bf-store-raw-request-response" {
			if b, err := strconv.ParseBool(string(value)); err == nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeyStoreRawRequestResponse, b)
			}
			return true
		}
		if keyStr == "x-bf-disable-content-logging" {
			if b, err := strconv.ParseBool(string(value)); err == nil {
				bifrostCtx.SetValue(schemas.BifrostContextKeyDisableContentLogging, b)
			}
			return true
		}
		// Parent request ID header (for linking MCP tool calls to parent LLM requests)
		if keyStr == "x-bf-parent-request-id" {
			if valueStr := strings.TrimSpace(string(value)); valueStr != "" {
				bifrostCtx.SetValue(schemas.BifrostMCPAgentOriginalRequestID, valueStr)
			}
			return true
		}
		// Add passthrough extra params header support
		if keyStr == "x-bf-passthrough-extra-params" {
			if valueStr := string(value); valueStr == "true" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
			}
			return true
		}
		// Compat header: per-request override of compat plugin settings.
		// Accepts: "true" (enable all), JSON array of feature names, or ["*"] (enable all).
		// An empty array [] or absent header means no overrides.
		if keyStr == "x-bf-compat" {
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatConvertTextToChat)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatConvertChatToResponses)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatShouldDropParams)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatShouldConvertParams)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatAzureDeepseek)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatForceReasoningOnlyToResponses)
			bifrostCtx.ClearValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses)
			valueStr := strings.TrimSpace(string(value))
			if valueStr == "true" {
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertTextToChat, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertChatToResponses, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldDropParams, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldConvertParams, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatAzureDeepseek, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatForceReasoningOnlyToResponses, true)
				bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, true)
			} else if strings.HasPrefix(valueStr, "[") {
				var features []string
				if err := json.Unmarshal([]byte(valueStr), &features); err == nil {
					if len(features) == 1 && features[0] == "*" {
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertTextToChat, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertChatToResponses, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldDropParams, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldConvertParams, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatAzureDeepseek, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatForceReasoningOnlyToResponses, true)
						bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, true)
					} else {
						for _, f := range features {
							switch f {
							case "convert_text_to_chat":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertTextToChat, true)
							case "convert_chat_to_responses":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertChatToResponses, true)
							case "should_drop_params":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldDropParams, true)
							case "should_convert_params":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatShouldConvertParams, true)
							case "azure_deepseek":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatAzureDeepseek, true)
							case "force_reasoning_only_models_to_responses":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatForceReasoningOnlyToResponses, true)
							case "convert_decision_to_responses":
								bifrostCtx.SetValue(schemas.BifrostContextKeyCompatConvertDecisionToResponses, true)
							}
						}
					}
				}
			}
			return true
		}
		return true
	})

	// Store the collected maxim tags in the context
	if len(maximTags) > 0 {
		bifrostCtx.SetValue(schemas.BifrostContextKey(maxim.TagsKey), maximTags)
	}

	// Store collected dimensions (x-bf-dim-* only) in the context
	if len(dimensions) > 0 {
		bifrostCtx.SetValue(schemas.BifrostContextKeyDimensions, dimensions)
	}

	// Store collected extra headers in the context if any were found
	if len(extraHeaders) > 0 {
		bifrostCtx.SetValue(schemas.BifrostContextKeyExtraHeaders, extraHeaders)
	}

	// Store collected MCP extra headers in the context if any were found
	if len(mcpExtraHeaders) > 0 {
		bifrostCtx.SetValue(schemas.BifrostContextKeyMCPExtraHeaders, mcpExtraHeaders)
	}

	// Collect all request headers for downstream use (e.g., governance required headers check)
	// Keys are lowercased for case-insensitive lookup
	allHeaders := make(map[string]string)
	ctx.Request.Header.All()(func(key, value []byte) bool {
		allHeaders[strings.ToLower(string(key))] = string(value)
		return true
	})
	bifrostCtx.SetValue(schemas.BifrostContextKeyRequestHeaders, allHeaders)

	// Same order as enterprise audit logs: the forwarding headers first, then the TCP peer.
	if store != nil && store.ShouldCaptureClientIP() {
		if clientIP := ClientForwardedIP(ctx); clientIP != "" {
			bifrostCtx.SetValue(schemas.BifrostContextKeyClientIP, clientIP)
		} else if ip := ctx.RemoteIP(); ip != nil && !ip.IsUnspecified() {
			bifrostCtx.SetValue(schemas.BifrostContextKeyClientIP, ip.String())
		}
	}

	// Session stickiness: an explicit x-bf-session-id wins, otherwise the
	// harness's own session header applies, so Claude Code / Codex CLI /
	// OpenCode traffic gets key stickiness without the caller renaming anything.
	//
	// This deliberately runs after the header loop rather than inside it: that
	// loop is a single pass with early returns, and header order is not
	// guaranteed, so a harness header arriving first would otherwise beat
	// x-bf-session-id. allHeaders is already built and already lowercased, so
	// this costs no extra header iteration, and routing both the explicit and
	// the harness case through one resolver keeps stickiness and the OTEL
	// session.id trace attribute in agreement.
	if sessionID := ResolveSessionIDFromHeaders(allHeaders); sessionID != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeySessionID, sessionID)
	}

	// Collect all request query params for downstream use (e.g., governance routing CEL rules
	// that read params["..."]). Keys are lowercased for case-insensitive lookup.
	queryArgs := ctx.Request.URI().QueryArgs()
	if queryArgs.Len() > 0 {
		allQuery := make(map[string]string, queryArgs.Len())
		queryArgs.All()(func(key, value []byte) bool {
			allQuery[strings.ToLower(string(key))] = string(value)
			return true
		})
		bifrostCtx.SetValue(schemas.BifrostContextKeyRequestQuery, allQuery)
	}

	// Build and set the MCP callback base URL. Used by per-user OAuth (appends
	// /api/oauth/callback) and per-user headers (appends the workspace submit
	// path) resolvers when initiating their respective auth flows. Bifrost is
	// acting as the OAuth client to upstream MCP servers here, so the client-
	// side override applies.
	var externalClientURL string
	if store != nil {
		externalClientURL = store.GetMCPExternalClientURL()
	}
	baseURL := BuildBaseURL(ctx, externalClientURL)
	if baseURL != "" {
		bifrostCtx.SetValue(schemas.BifrostContextKeyMCPCallbackBaseURL, baseURL)
	}

	bifrostCtx.SetValue(schemas.BifrostContextKeyAllowPerRequestStorageOverride, allowPerRequestStorageOverride)
	bifrostCtx.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, allowPerRequestRawOverride)

	// Direct key bypass: requires both the server-side AllowDirectKeys setting and the
	// per-request x-bf-direct-key: true header. The server setting is the admin opt-in;
	// the header is the per-request opt-in from the caller.
	// Enterprise SCIM inference auth runs before this context conversion, so it mirrors
	// this config/header gate separately to avoid validating provider bearer tokens as
	// SCIM user JWTs before direct-key extraction can happen here.
	if key, ok := DirectKeyFromHeaders(store, string(ctx.Request.Header.Peek("x-bf-direct-key")), string(ctx.Request.Header.Peek("Authorization")), string(ctx.Request.Header.Peek("x-api-key")), string(ctx.Request.Header.Peek("x-goog-api-key"))); ok {
		bifrostCtx.SetValue(schemas.BifrostContextKeyDirectKey, key)
	}

	// Everything the middlewares and the headers can say about who this request is now sits on the
	// context, so this is where it is settled onto the request's grant.
	SettleIdentity(bifrostCtx)

	return bifrostCtx, cancel
}

// BuildBaseURL returns the effective base URL for OAuth callbacks and metadata discovery.
// When externalBaseURL is non-empty (set via config/UI/API), it takes priority so that
// deployments behind a reverse proxy advertise the proxy's public URL rather than the
// internal Host header seen by Bifrost.
// Otherwise it is derived from the request's scheme and Host, plus server.base_path,
// since the browser reached Bifrost under that prefix even when the proxy strips it.
func BuildBaseURL(ctx *fasthttp.RequestCtx, externalBaseURL string) string {
	if override := strings.TrimRight(strings.TrimSpace(externalBaseURL), "/"); override != "" {
		if configstore.ValidatePublicBaseURL(override) == nil {
			return override
		}
	}
	scheme := "http"
	if RequestIsHTTPS(ctx) {
		scheme = "https"
	}
	host := string(ctx.Host())
	if host == "" {
		return ""
	}
	return scheme + "://" + host + BasePath()
}

// RequestIsHTTPS reports whether the client reached Bifrost over HTTPS: directly
// over TLS, or through a proxy that says so in a forwarded-proto header (first
// value of a comma-separated chain). x-bf-forwarded-proto exists for setups where
// a managed LB overwrites the standard header (e.g. AWS L4 NLB -> ALB hops); the
// edge injects it with the scheme the client really used, so when it is present
// it decides, and X-Forwarded-Proto is only consulted without it. Every
// scheme-dependent decision (public URLs, HSTS, cookie Secure, trace attributes)
// goes through here so they cannot disagree.
func RequestIsHTTPS(ctx *fasthttp.RequestCtx) bool {
	if ctx.IsTLS() {
		return true
	}
	if edge := ctx.Request.Header.Peek("x-bf-forwarded-proto"); len(edge) > 0 {
		return forwardedProtoIsHTTPS(edge)
	}
	return forwardedProtoIsHTTPS(ctx.Request.Header.Peek("X-Forwarded-Proto"))
}

// forwardedProtoIsHTTPS reports whether the first value of a forwarded-proto header is https.
func forwardedProtoIsHTTPS(value []byte) bool {
	proto := strings.TrimSpace(string(value))
	if comma := strings.IndexByte(proto, ','); comma >= 0 {
		proto = strings.TrimSpace(proto[:comma])
	}
	return strings.EqualFold(proto, "https")
}

// BuildHTTPRequestFromFastHTTP creates an HTTPRequest from fasthttp context for streaming handlers.
// The returned request should be released with schemas.ReleaseHTTPRequest when done.
// Note: Body is not copied for streaming (body was already consumed for the request).
func BuildHTTPRequestFromFastHTTP(ctx *fasthttp.RequestCtx) *schemas.HTTPRequest {
	req := schemas.AcquireHTTPRequest()
	req.Method = string(ctx.Method())
	req.Path = string(ctx.Request.URI().PathOriginal())

	// Copy headers
	for key, value := range ctx.Request.Header.All() {
		req.Headers[string(key)] = string(value)
	}

	// Copy query params
	for key, value := range ctx.Request.URI().QueryArgs().All() {
		req.Query[string(key)] = string(value)
	}

	// Copy path parameters from user values
	ctx.VisitUserValuesAll(func(key, value any) {
		keyStr, keyIsString := key.(string)
		valueStr, valueIsString := value.(string)
		if !keyIsString || !valueIsString {
			return
		}
		if strings.HasPrefix(keyStr, "bifrost-") ||
			keyStr == "BifrostContextKeyRequestID" ||
			keyStr == "trace_id" ||
			keyStr == "span_id" {
			return
		}
		req.PathParams[keyStr] = valueStr
	})

	// Note: Body not copied - for streaming, body was already consumed
	return req
}

// BuildHTTPResponseFromFastHTTP creates an HTTPResponse snapshot from fasthttp context.
// Only captures status code and headers — body is skipped because for streaming
// responses it is an active io.Reader that cannot be materialized.
// The returned response should be released with schemas.ReleaseHTTPResponse when done.
func BuildHTTPResponseFromFastHTTP(ctx *fasthttp.RequestCtx) *schemas.HTTPResponse {
	resp := schemas.AcquireHTTPResponse()
	resp.StatusCode = ctx.Response.StatusCode()
	for key, value := range ctx.Response.Header.All() {
		resp.Headers[string(key)] = string(value)
	}
	return resp
}
