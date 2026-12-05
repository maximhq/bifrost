// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains common utility functions used across all handlers.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// startTransportSpan opens a nil-safe "transport" internal span for edge
// (de)serialization: parsing the client request body in, marshalling the response
// out. The tracer is placed on the request context by TracingMiddleware and the
// span nests under the root http.request span. Both returns are nil when no trace
// is active; EndSpan is nil-safe, so callers guard only on the tracer. The name marks
// the transport phase ("request-unmarshal" for inbound parse, "response-marshal" for
// outbound serialization); spans sharing a name aggregate into a single bucket.
func startTransportSpan(ctx *fasthttp.RequestCtx, name string) (schemas.Tracer, schemas.SpanHandle) {
	t, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || t == nil {
		return nil, nil
	}
	_, h := t.StartSpanID(ctx, name, schemas.SpanKindInternal)
	return t, h
}

// transportPluginSpanName is the span name for an HTTP transport hook. The
// plugin.<name>.<phase> shape lets the overhead breakdown collapse it into the same
// plugin.<name> bucket as that plugin's core LLM hooks.
func transportPluginSpanName(pluginName, phase string) string {
	return "plugin." + pluginName + "." + phase
}

// startTransportPluginSpan opens a nil-safe SpanKindPlugin span for an HTTP transport
// hook, reading the tracer off the request context. Used on the synchronous paths
// (pre-hook, inline post-hook) where the fasthttp ctx is still live. Returns a nil
// handle when no trace is active; EndSpan is nil-safe.
func startTransportPluginSpan(ctx *fasthttp.RequestCtx, pluginName, phase string) (schemas.Tracer, schemas.SpanHandle) {
	t, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || t == nil {
		return nil, nil
	}
	_, h := t.StartSpanID(ctx, transportPluginSpanName(pluginName, phase), schemas.SpanKindPlugin)
	return t, h
}

// endTransportPluginSpan closes a transport-hook span, recording the hook's error.
func endTransportPluginSpan(t schemas.Tracer, h schemas.SpanHandle, err error) {
	if t == nil {
		return
	}
	if err != nil {
		t.EndSpan(h, schemas.SpanStatusError, err.Error())
	} else {
		t.EndSpan(h, schemas.SpanStatusOk, "")
	}
}

// TimedMiddleware wraps an inference auth/routing middleware so its own work — the
// time it spends before handing off — is recorded as a middleware.<name> overhead
// span instead of hiding in the "core" bucket. The span ends the instant the wrapped
// middleware invokes next (so the whole downstream request is excluded), or when it
// short-circuits without calling next. Named middleware.<name> so the breakdown groups
// these into a single "Middleware" category with a per-middleware drill-down. Applied
// at the middleware-composition site; the wrapped middleware's body is untouched.
func TimedMiddleware(name string, mw schemas.BifrostHTTPMiddleware) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			t, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
			if !ok || t == nil {
				// No trace on this request: run the middleware untimed.
				mw(next)(ctx)
				return
			}
			_, h := t.StartSpanID(ctx, "middleware."+name, schemas.SpanKindInternal)
			ended := false
			endOnce := func() {
				if !ended {
					ended = true
					t.EndSpan(h, schemas.SpanStatusOk, "")
				}
			}
			// End the span the moment the middleware hands off, so downstream time is
			// excluded; endOnce below covers the short-circuit (no-next) path.
			timedNext := func(c *fasthttp.RequestCtx) {
				endOnce()
				next(c)
			}
			mw(timedNext)(ctx)
			endOnce()
		}
	}
}

// ResolvePeriod converts a period string to concrete start/end time pointers computed from the
// current server time. Sliding periods ("1h","6h","24h","7d","30d") end now and are
// timezone-independent. Calendar periods ("today","this_week","this_month") start at midnight
// of the current day, week (Monday) or month in timezone, an IANA name; an empty or unknown
// timezone falls back to UTC. Returns nil, nil for unrecognised periods. When used in filter
// parsing, period takes precedence over any explicit start_time/end_time query parameters so
// every poll always covers the intended window.
func ResolvePeriod(period, timezone string) (start, end *time.Time) {
	return resolvePeriodAt(period, timezone, time.Now())
}

func resolvePeriodAt(period, timezone string, now time.Time) (start, end *time.Time) {
	now = now.UTC()
	var from time.Time
	switch period {
	case "1h":
		from = now.Add(-time.Hour)
	case "6h":
		from = now.Add(-6 * time.Hour)
	case "24h":
		from = now.Add(-24 * time.Hour)
	case "7d":
		from = now.AddDate(0, 0, -7)
	case "30d":
		from = now.AddDate(0, 0, -30)
	case "today", "this_week", "this_month":
		local := now.In(periodLocation(timezone))
		year, month, day := local.Date()
		switch period {
		case "this_week":
			day -= (int(local.Weekday()) + 6) % 7 // days since Monday
		case "this_month":
			day = 1
		}
		from = startOfLocalDay(year, month, day, local.Location()).UTC()
	default:
		return nil, nil
	}
	return &from, &now
}

// startOfLocalDay returns the first instant of the given calendar date in loc. Where
// DST starts at midnight (America/Havana, America/Santiago) the day has no 00:00,
// and time.Date normalizes it back to 23:00 on the previous day. In that case the
// day starts at the zone transition that skipped midnight, which ZoneBounds reports
// as the end of the offset in effect at that 23:00. Where DST ends just after
// midnight (Asia/Amman), 00:00 happens twice and time.Date may return the second
// one; the day starts at the first, the same wall clock in the offset in effect
// before the transition. day may be out of range (this week's Monday can be in the
// previous month); it is normalized like time.Date.
func startOfLocalDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	start := time.Date(year, month, day, 0, 0, 0, 0, loc)
	wantYear, wantMonth, wantDay := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Date()
	if gotYear, gotMonth, gotDay := start.Date(); gotYear != wantYear || gotMonth != wantMonth || gotDay != wantDay {
		if _, transition := start.ZoneBounds(); !transition.IsZero() {
			return transition
		}
		return start
	}
	if zoneStart, _ := start.ZoneBounds(); !zoneStart.IsZero() {
		_, offset := start.Zone()
		_, prevOffset := zoneStart.Add(-time.Nanosecond).Zone()
		if earlier := start.Add(-time.Duration(prevOffset-offset) * time.Second); earlier.Before(zoneStart) {
			return earlier
		}
	}
	return start
}

// periodLocations caches resolved IANA locations for calendar periods, since
// time.LoadLocation reads and parses zone data on every call. Only successful
// lookups are stored, so the map is bounded by the IANA zone list no matter
// what callers send.
var periodLocations sync.Map // string -> *time.Location

// periodLocation resolves the timezone a calendar period is measured in.
// Empty and unknown names resolve to UTC, and so does "Local", which
// time.LoadLocation would otherwise map to the server's own timezone.
func periodLocation(name string) *time.Location {
	if name == "" || name == "UTC" || name == "Local" {
		return time.UTC
	}
	if cached, ok := periodLocations.Load(name); ok {
		return cached.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	periodLocations.Store(name, loc)
	return loc
}

// pluginDisabledKey is a dedicated context key type for marking a plugin as disabled
// rather than removed. Using a named type instead of a raw string follows Go best practices.
type pluginDisabledKey struct{}

// PluginDisabledKey is the context key used to indicate a plugin is being disabled.
var PluginDisabledKey pluginDisabledKey

// badRequestError wraps a client input validation error so that outer handlers
// can distinguish it from internal server errors and return HTTP 400.
type badRequestError struct{ err error }

func (e *badRequestError) Error() string { return e.err.Error() }
func (e *badRequestError) Unwrap() error { return e.err }

// IsBadRequestError reports whether err is a validation failure the caller should answer with 400,
// as opposed to a store failure. Exported so builds that reuse this package's reconcilers can map
// their errors the same way its own handlers do.
func IsBadRequestError(err error) bool {
	var bad *badRequestError
	return errors.As(err, &bad)
}

// IsUniqueConstraintError reports whether err looks like a DB unique-constraint violation.
func IsUniqueConstraintError(err error, identifiers ...string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	hasUniqueSignal := strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "unique index") ||
		strings.Contains(msg, "unique_violation") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicated key")
	if !hasUniqueSignal {
		return false
	}
	if len(identifiers) == 0 {
		return true
	}
	for _, identifier := range identifiers {
		if strings.Contains(msg, strings.ToLower(identifier)) {
			return true
		}
	}
	return false
}

// SendJSON sends a JSON response with 200 OK status.
func SendJSON(ctx *fasthttp.RequestCtx, data interface{}) {
	ctx.SetContentType("application/json")
	body, err := sonic.ConfigStd.Marshal(data)
	if err != nil {
		logger.Warn(fmt.Sprintf("Failed to encode JSON response: %v", err))
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to encode response: %v", err))
		return
	}
	body = lib.StripExtraFieldsIfInHeaders(ctx, body)
	ctx.SetBody(append(body, '\n'))
}

// SendJSONWithStatus sends a JSON response with a custom status code.
func SendJSONWithStatus(ctx *fasthttp.RequestCtx, data interface{}, statusCode int) {
	ctx.SetContentType("application/json")
	ctx.SetStatusCode(statusCode)
	body, err := sonic.ConfigStd.Marshal(data)
	if err != nil {
		logger.Warn(fmt.Sprintf("Failed to encode JSON response: %v", err))
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to encode response: %v", err))
		return
	}
	body = lib.StripExtraFieldsIfInHeaders(ctx, body)
	ctx.SetBody(append(body, '\n'))
}

// SendError sends a BifrostError response
func SendError(ctx *fasthttp.RequestCtx, statusCode int, message string) {
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     &statusCode,
		Error: &schemas.ErrorField{
			Message: message,
		},
	}
	SendBifrostError(ctx, bifrostErr)
}

// SendBifrostError sends a BifrostError response
func SendBifrostError(ctx *fasthttp.RequestCtx, bifrostErr *schemas.BifrostError) {
	sendBifrostErrorWithContext(ctx, nil, bifrostErr)
}

// sendBifrostErrorWithContext is SendBifrostError for a caller that holds the request's Bifrost
// context, so the error headers are written once, the context-only ones (fallback index, upstream
// latency) included, as GenericRouter.sendError writes them.
func sendBifrostErrorWithContext(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, bifrostErr *schemas.BifrostError) {
	// Before sanitizing: the span keeps the unredacted detail core already stamps.
	stampRootSpanError(ctx, bifrostErr)
	bifrostErr = lib.SanitizeBifrostErrorForClient(bifrostErr)
	if bifrostErr == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, lib.ClientSafeInternalErrorMessage)
		return
	}

	ctx.SetStatusCode(bifrostErr.EffectiveHTTPStatus())

	// Routed-identity headers from the error itself (provider/model/request-type +
	// routing_info incl. is-fallback). Callers forward provider headers before this,
	// so bifrost identity wins. Without a bifrostCtx the ctx-only fallback-index /
	// upstream-latency headers are omitted on native errors — the routing_info-*
	// headers still carry which provider ran and whether a fallback fired.
	lib.ApplyBifrostErrorResponseHeaders(ctx, bifrostCtx, bifrostErr.ExtraFields)

	ctx.SetContentType("application/json")
	if lib.ExtraFieldsInHeaders(ctx) {
		body, encodeErr := json.Marshal(bifrostErr)
		if encodeErr != nil {
			logger.Warn(fmt.Sprintf("Failed to encode error response: %v", encodeErr))
			ctx.SetStatusCode(fasthttp.StatusInternalServerError)
			ctx.SetBodyString(fmt.Sprintf("Failed to encode error response: %v", encodeErr))
			return
		}
		ctx.SetBody(append(lib.StripExtraFields(body), '\n'))
		return
	}
	if encodeErr := json.NewEncoder(ctx).Encode(bifrostErr); encodeErr != nil {
		logger.Warn(fmt.Sprintf("Failed to encode error response: %v", encodeErr))
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		ctx.SetBodyString(fmt.Sprintf("Failed to encode error response: %v", encodeErr))
	}
}

// stampRootSpanError records the failure identity on the root span. A request
// rejected before dispatch has no llm.call span to carry it.
func stampRootSpanError(ctx *fasthttp.RequestCtx, bifrostErr *schemas.BifrostError) {
	if bifrostErr == nil {
		return
	}
	tracer, ok := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if !ok || tracer == nil {
		return
	}
	traceID, _ := ctx.UserValue(schemas.BifrostContextKeyTraceID).(string)
	if traceID == "" {
		return
	}
	// A nil span ID resolves to the root span.
	span := tracer.SpanFromHandle(tracer.GetSpanHandleByID(traceID, nil))
	if span == nil {
		return
	}
	span.SetAttributes(schemas.RootSpanErrorAttributes(bifrostErr,
		schemas.ClassifyErrorType(bifrostErr, bifrostErr.ExtraFields.RequestType)))

	// A request that reached a provider already propagated its resolved identity up.
	ef := bifrostErr.ExtraFields
	if _, exists := span.GetAttribute(schemas.AttrRequestModel); !exists && ef.OriginalModelRequested != "" {
		span.SetAttribute(schemas.AttrRequestModel, ef.OriginalModelRequested)
	}
	if _, exists := span.GetAttribute(schemas.AttrProviderName); !exists && ef.Provider != "" {
		span.SetAttribute(schemas.AttrProviderName, schemas.OTelProviderName(ef.Provider))
		span.SetAttribute(schemas.AttrBifrostProviderName, string(ef.Provider))
	}
}

// streamLargeResponseIfActive checks if large response mode was activated by the provider
// and streams the response directly to the client. Returns true if the response was handled
// (caller should return), false if normal response handling should continue.
func streamLargeResponseIfActive(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) bool {
	isLargeResponse, ok := bifrostCtx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool)
	if !ok || !isLargeResponse {
		return false
	}
	if !lib.StreamLargeResponseBody(ctx, bifrostCtx) {
		SendError(ctx, fasthttp.StatusInternalServerError, "Large response reader not available")
	}
	return true
}

// SendSSEError sends an error in Server-Sent Events format
func SendSSEError(ctx *fasthttp.RequestCtx, bifrostErr *schemas.BifrostError) {
	errorJSON, err := json.Marshal(map[string]interface{}{
		"error": bifrostErr,
	})
	if err != nil {
		logger.Error("failed to marshal error for SSE: %v", err)
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		return
	}

	if _, err := fmt.Fprintf(ctx, "data: %s\n\n", errorJSON); err != nil {
		logger.Warn(fmt.Sprintf("Failed to write SSE error: %v", err))
	}
}

// IsOriginAllowed checks if the given origin is allowed based on localhost rules and configured allowed origins.
// Localhost origins are always allowed. Additional origins can be configured in allowedOrigins.
// Supports wildcard patterns like *.example.com to match any subdomain.
func IsOriginAllowed(origin string, allowedOrigins []string) bool {
	// Always allow localhost origins
	if isLocalhostOrigin(origin) {
		return true
	}

	// Check configured allowed origins
	for _, allowedOrigin := range allowedOrigins {
		// Check for exact match first
		if allowedOrigin == origin {
			return true
		}

		if allowedOrigin == "*" {
			return true
		}

		// Check for wildcard pattern
		if strings.Contains(allowedOrigin, "*") {
			if matchesWildcardPattern(origin, allowedOrigin) {
				return true
			}
		}
	}

	return false
}

// isLocalhostOrigin checks if the given origin is a localhost origin.
// Covers hostname "localhost" plus IPv4/IPv6 loopback and unspecified
// literals (127.0.0.1, ::1, 0.0.0.0, ::), bracketed or not.
func isLocalhostOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	host := parsed.Hostname() // unwraps IPv6 brackets
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// wildcardRegexpCache caches compiled regexps for wildcard origin patterns.
// The set of patterns is small (typically 1-5) and append-only, making sync.Map
// ideal: lock-free reads on the hot path, no coordination with config reloads.
var wildcardRegexpCache sync.Map // map[string]*regexp.Regexp

// matchesWildcardPattern checks if an origin matches a wildcard pattern.
// Supports patterns like *.example.com, https://*.example.com, or http://*.example.com
func matchesWildcardPattern(origin string, pattern string) bool {
	if v, ok := wildcardRegexpCache.Load(pattern); ok {
		return v.(*regexp.Regexp).MatchString(origin)
	}

	// Convert wildcard pattern to regex pattern
	// Escape special regex characters except *
	regexPattern := regexp.QuoteMeta(pattern)
	// Replace escaped \* with regex pattern for subdomain matching
	// \* should match one or more characters that are not dots (to match a subdomain)
	regexPattern = strings.ReplaceAll(regexPattern, `\*`, `[^/.]+`)
	// Anchor the pattern to match the entire origin
	regexPattern = "^" + regexPattern + "$"

	re, err := regexp.Compile(regexPattern)
	if err != nil {
		return false
	}

	actual, _ := wildcardRegexpCache.LoadOrStore(pattern, re)
	return actual.(*regexp.Regexp).MatchString(origin)
}

// ParseModel parses a model string in the format "provider/model" or "provider/nested/model"
// Returns the provider and full model name after the first slash
func ParseModel(model string) (string, string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", "", fmt.Errorf("model cannot be empty")
	}

	parts := strings.SplitN(model, "/", 2)
	if len(parts) < 2 {
		return "", "", fmt.Errorf("model must be in the format 'provider/model'")
	}

	provider := strings.TrimSpace(parts[0])
	name := strings.TrimSpace(parts[1])
	if provider == "" || name == "" {
		return "", "", fmt.Errorf("model must be in the format 'provider/model' with non-empty provider and model")
	}
	return provider, name, nil
}

// ClampPaginationParams applies default/max bounds to limit and offset so that
// the handler response matches the values the store actually uses.
func ClampPaginationParams(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// fuzzyMatch checks if all characters in query appear in text in order (case-insensitive)
// Example: "gpt4" matches "gpt-4", "gpt-4-turbo", etc.
func fuzzyMatch(text, query string) bool {
	if query == "" {
		return true
	}

	text = strings.ToLower(text)
	query = strings.ToLower(query)

	queryIndex := 0
	queryRunes := []rune(query)

	for _, textChar := range text {
		if queryIndex < len(queryRunes) && textChar == queryRunes[queryIndex] {
			queryIndex++
		}
	}

	return queryIndex == len(queryRunes)
}

// isAuthBypassed reports whether ctx was let through the auth middleware's fail-open branch
// (dashboard auth disabled/unconfigured) rather than a genuine credential check. Handlers
// gating a capability that's fine for a real admin but dangerous for anyone on the network
// (e.g. pointing a dial destination somewhere new) should check this, not
// IsLocalAdminContextKey, which is also true for genuinely authenticated sessions.
func isAuthBypassed(ctx *fasthttp.RequestCtx) bool {
	bypassed, _ := ctx.UserValue(schemas.BifrostContextKeyAuthBypassed).(bool)
	return bypassed
}

// isSetupTokenAuthenticated reports whether the OSS setup-lock gate let ctx through because
// it carried the operator's setup token (see AuthMiddleware.SetupLockMiddleware). That is
// the same proof the body's auth_config.setup_token gives, so first-admin creation accepts
// either.
func isSetupTokenAuthenticated(ctx *fasthttp.RequestCtx) bool {
	authed, _ := ctx.UserValue(schemas.BifrostContextKeySetupTokenAuthenticated).(bool)
	return authed
}

// RequestWorkTimeout bounds store, object-store and outbound HTTP work started while
// serving an HTTP request.
const RequestWorkTimeout = 30 * time.Second

// RequestWorkContext returns the context to hand to stores and outbound clients for work
// started while serving an HTTP request.
//
// Never derive a cancellable context from the *fasthttp.RequestCtx itself. Its Done() is
// the server-wide fasthttp.Server.done, and ShutdownWithContext resets that field once
// connections drain, so Err() returns to nil while Done() stays closed. The watcher
// goroutine context.WithCancel/WithTimeout starts for such a parent then panics with
// "context: internal error: missing cancel error" and races the pooled RequestCtx as
// fasthttp recycles it. WithoutCancel drops Done()/Err() so no watcher is started, while
// request values stay readable for the handler's lifetime.
func RequestWorkContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// SavedNotAppliedCode is the error code SendReloadFailure's answer carries, so a client can tell a
// change that is saved but not yet applied from a write that failed.
const SavedNotAppliedCode = "saved_not_applied"

// SendReloadFailure answers a write whose rows are saved but whose in-memory reload failed with the
// 500 every such write answers: "<saved> in database but failed to reload in-memory state", where
// saved names the change ("Team updated"), with the code SavedNotAppliedCode. The answer carries no
// error text or ID; the failure itself is logged where it happened.
func SendReloadFailure(ctx *fasthttp.RequestCtx, saved string) {
	sendSaveFailures(ctx, []string{reloadFailure(saved)}, true)
}

// SendRestartNoticeFailure answers a write that is saved and needs a restart, but whose notice saying
// so could not be saved, with a 500 that tells the caller to restart. saved names the change ("Proxy
// config updated"). loaded is false when the in-memory reload after the write failed too: the answer
// then names that failure first and carries SavedNotAppliedCode, as SendReloadFailure's does.
func SendRestartNoticeFailure(ctx *fasthttp.RequestCtx, saved string, loaded bool) {
	failures := []string{restartNoticeFailure(saved)}
	if !loaded {
		failures = append([]string{reloadFailure(saved)}, failures...)
	}
	sendSaveFailures(ctx, failures, !loaded)
}

// reloadFailure is the sentence naming saved, a change written whose in-memory reload failed.
func reloadFailure(saved string) string {
	return saved + " in database but failed to reload in-memory state"
}

// restartNoticeFailure is the sentence naming saved, a change written that needs a restart, whose
// notice saying so could not be saved.
func restartNoticeFailure(saved string) string {
	return saved + ", but the restart notice could not be saved. Restart Bifrost for all changes to take effect"
}

// sendSaveFailures answers a write that saved what it was asked to but some of whose steps after a
// commit failed, with one 500 naming each failure in order, so none hides another. It carries
// SavedNotAppliedCode when notLoaded: memory did not follow a saved change. The answer carries no
// error text; each failure is logged where it happened.
func sendSaveFailures(ctx *fasthttp.RequestCtx, failures []string, notLoaded bool) {
	message := strings.Join(failures, "; ")
	if !notLoaded {
		SendError(ctx, fasthttp.StatusInternalServerError, message)
		return
	}
	code := SavedNotAppliedCode
	statusCode := fasthttp.StatusInternalServerError
	SendBifrostError(ctx, &schemas.BifrostError{
		StatusCode: &statusCode,
		Error:      &schemas.ErrorField{Code: &code, Message: message},
	})
}

// sendReadBackFailure answers a write whose rows are saved but whose read-back of them, made with
// lib.ReadDBRowWithRetries to answer the request, failed. A row no longer found
// (configstore.ErrNotFound) or stored in a form this version cannot read
// (configstore.ErrConfigUnreadable) gets sendLoadError, the answer the route gives that read, since
// the read says what the row is now; any other failure gets SendReloadFailure for saved.
func sendReadBackFailure(ctx *fasthttp.RequestCtx, err error, saved string, sendLoadError func(error)) {
	if errors.Is(err, configstore.ErrNotFound) || errors.Is(err, configstore.ErrConfigUnreadable) {
		sendLoadError(err)
		return
	}
	SendReloadFailure(ctx, saved)
}

// ErrMissingDependency is wrapped by every error a handler constructor returns for a required
// dependency passed as nil, so a caller can tell a wiring fault from any other construction failure
// with errors.Is.
var ErrMissingDependency = errors.New("missing required dependency")

// MissingDependency is the error a handler constructor returns for a required dependency passed as
// nil. It wraps ErrMissingDependency and names the handler and the parameter, so the boot log says
// which wiring is missing.
func MissingDependency(handler, param string) error {
	return fmt.Errorf("%s handler: %w: %s", handler, ErrMissingDependency, param)
}

// reloadGrantingVirtualKeys refreshes, in one batched reload through governanceManager, which is
// never nil, the virtual keys holding a grant that a create or update of what they grant (an MCP
// client, an agent) just touched; a delete's removal re-reads them through the live store's links.
// Each id is reloaded once and empty ids are skipped.
// The change itself is already saved, so the reload's error is returned for the caller to answer:
// the keys keep their previous records until it succeeds.
func reloadGrantingVirtualKeys(ctx context.Context, governanceManager GovernanceManager, idSets ...[]string) error {
	seen := make(map[string]struct{})
	var ids []string
	for _, set := range idSets {
		for _, id := range set {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return governanceManager.ReloadVirtualKeys(ctx, ids)
}
